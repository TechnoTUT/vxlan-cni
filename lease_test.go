package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/containernetworking/cni/pkg/skel"
	current "github.com/containernetworking/cni/pkg/types/100"
)

// fakeIPAM installs a "dhcp" plugin that answers ADD with addr and logs the commands it gets.
func fakeIPAM(t *testing.T, addr string) (dir, log string) {
	t.Helper()
	dir = t.TempDir()
	log = filepath.Join(dir, "log")
	script := `#!/bin/sh
cat >/dev/null
echo "$CNI_COMMAND $CNI_CONTAINERID $CNI_IFNAME" >>` + log + `
[ -e ` + dir + `/down ] && { echo '{"code":999,"msg":"daemon down"}'; exit 1; }
[ "$CNI_COMMAND" = ADD ] && echo '{"cniVersion":"1.0.0","ips":[{"address":"` + addr + `"}]}'
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "dhcp"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir, log
}

func record(t *testing.T, path, netns string) string {
	t.Helper()
	leaseDir = t.TempDir()
	ip, n, _ := net.ParseCIDR("10.10.20.5/20")
	n.IP = ip
	args := &skel.CmdArgs{
		ContainerID: "c1", Netns: netns, IfName: "net1", Path: path,
		StdinData: []byte(`{` + base + `,"allowedVlans":[20],"ipam":{"type":"dhcp"}}`),
	}
	if err := saveLease(args, []*current.IPConfig{{Address: *n}}); err != nil {
		t.Fatal(err)
	}
	return leaseFile("c1", "net1")
}

func TestRestore(t *testing.T) {
	dir, log := fakeIPAM(t, "10.10.20.5/20")
	file := record(t, dir, t.TempDir())
	if err := cmdRestore(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(log); string(b) != "ADD c1 net1\n" {
		t.Errorf("commands: %q", b)
	}
	if _, err := os.Stat(file); err != nil {
		t.Error("the record must stay")
	}
}

func TestRestoreWaitsForDaemon(t *testing.T) {
	dir, _ := fakeIPAM(t, "10.10.20.5/20")
	record(t, dir, t.TempDir())
	down := filepath.Join(dir, "down")
	_ = os.WriteFile(down, nil, 0o600)
	time.AfterFunc(500*time.Millisecond, func() { os.Remove(down) })
	if err := cmdRestore(10 * time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreOtherAddress(t *testing.T) {
	dir, log := fakeIPAM(t, "10.10.20.9/20")
	record(t, dir, t.TempDir())
	start := time.Now()
	err := cmdRestore(10 * time.Second)
	var mismatch *addressError
	if !errors.As(err, &mismatch) {
		t.Fatalf("got %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Error("retried a permanent error")
	}
	if b, _ := os.ReadFile(log); string(b) != "ADD c1 net1\nDEL c1 net1\n" {
		t.Errorf("commands: %q", b)
	}
}

func TestRestorePodGone(t *testing.T) {
	dir, log := fakeIPAM(t, "10.10.20.5/20")
	file := record(t, dir, "/nonexistent/netns")
	if err := cmdRestore(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Error("the record of a pod that is gone must be removed")
	}
	if _, err := os.Stat(log); err == nil {
		t.Error("the IPAM plugin must not run")
	}
}

// A record removed by DEL while restore waits for the lock must not be restored.
func TestRestoreDuringDel(t *testing.T) {
	dir, log := fakeIPAM(t, "10.10.20.5/20")
	file := record(t, dir, t.TempDir())
	f, err := lockLease(file)
	if f == nil || err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := restoreLease(context.Background(), file)
		done <- err
	}()
	time.Sleep(200 * time.Millisecond)
	_ = os.Remove(file)
	f.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(log); err == nil {
		t.Error("the IPAM plugin must not run")
	}
}

func TestNoRecords(t *testing.T) {
	leaseDir = filepath.Join(t.TempDir(), "none")
	if err := cmdRestore(time.Second); err != nil {
		t.Fatal(err)
	}
}
