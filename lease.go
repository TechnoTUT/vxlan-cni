package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/containernetworking/cni/pkg/invoke"
	"github.com/containernetworking/cni/pkg/skel"
	current "github.com/containernetworking/cni/pkg/types/100"
)

// The dhcp daemon keeps its leases in memory only. After a restart it stops renewing the leases of
// running pods, and the DHCP server can give their addresses to another host. The plugin therefore
// records each dhcp attachment, and "vxlan restore" makes the daemon take the leases again.

// leaseDir is under /run: after a reboot there are no pods left to restore.
var leaseDir = "/run/vxlan-cni/leases"

// leaseRecord is what is needed to run the IPAM plugin again for a pod interface.
type leaseRecord struct {
	ContainerID string          `json:"containerId"`
	Netns       string          `json:"netns"`
	IfName      string          `json:"ifName"`
	Args        string          `json:"args,omitempty"`
	Path        string          `json:"path"`
	Config      json.RawMessage `json:"config"`
	Addresses   []string        `json:"addresses"`
}

func leaseFile(containerID, ifName string) string {
	return filepath.Join(leaseDir, containerID+"-"+ifName+".json")
}

func addresses(ips []*current.IPConfig) []string {
	out := make([]string, 0, len(ips))
	for _, ip := range ips {
		out = append(out, ip.Address.String())
	}
	slices.Sort(out)
	return out
}

func saveLease(args *skel.CmdArgs, ips []*current.IPConfig) error {
	b, err := json.Marshal(leaseRecord{
		ContainerID: args.ContainerID,
		Netns:       args.Netns,
		IfName:      args.IfName,
		Args:        args.Args,
		Path:        args.Path,
		Config:      args.StdinData,
		Addresses:   addresses(ips),
	})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(leaseDir, 0o700); err != nil {
		return err
	}
	file := leaseFile(args.ContainerID, args.IfName)
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

// lockLease opens and locks a record, so that DEL and restore do not handle the same interface at
// the same time. It returns nil when there is no record. Closing the file releases the lock.
func lockLease(file string) (*os.File, error) {
	f, err := os.Open(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	// DEL may have removed the record while this call waited for the lock.
	if _, err := os.Stat(file); err != nil {
		f.Close()
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return f, nil
}

// cmdRestore is "vxlan restore". It retries until the deadline, because the daemon may still be
// starting.
func cmdRestore(timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	files, err := filepath.Glob(filepath.Join(leaseDir, "*.json"))
	if err != nil {
		return err
	}
	restored := 0
	var permanent []error // retrying does not help
	for {
		errs := slices.Clone(permanent)
		var retry []string
		for _, file := range files {
			ok, err := restoreLease(ctx, file)
			var mismatch *addressError
			switch {
			case errors.As(err, &mismatch):
				permanent = append(permanent, err)
				errs = append(errs, err)
			case err != nil:
				errs = append(errs, err)
				retry = append(retry, file)
			case ok:
				restored++
			}
		}
		files = retry
		if len(errs) == 0 {
			fmt.Printf("vxlan: %d leases restored\n", restored)
			return nil
		}
		if len(retry) == 0 {
			return errors.Join(errs...)
		}
		select {
		case <-ctx.Done():
			return errors.Join(errs...)
		case <-time.After(time.Second):
		}
	}
}

// addressError reports that the DHCP server gave another address than the pod has.
type addressError struct{ msg string }

func (e *addressError) Error() string { return e.msg }

// restoreLease runs the IPAM ADD again for one record. It does nothing in the daemon when the
// daemon still has the lease. ok is false when there was nothing to restore.
func restoreLease(ctx context.Context, file string) (ok bool, err error) {
	f, err := lockLease(file)
	if f == nil || err != nil {
		return false, err
	}
	defer f.Close()
	var r leaseRecord
	if err := json.NewDecoder(f).Decode(&r); err != nil {
		return false, fmt.Errorf("%s: %w", file, err)
	}
	name := r.ContainerID + "/" + r.IfName
	if _, err := os.Stat(r.Netns); errors.Is(err, os.ErrNotExist) {
		return false, os.Remove(file) // the pod is gone
	}
	n, err := loadConf(r.Config)
	if err != nil {
		return false, fmt.Errorf("%s: %w", name, err)
	}

	// The IPAM plugin reads its arguments from the environment.
	for k, v := range map[string]string{
		"CNI_CONTAINERID": r.ContainerID,
		"CNI_NETNS":       r.Netns,
		"CNI_IFNAME":      r.IfName,
		"CNI_ARGS":        r.Args,
		"CNI_PATH":        r.Path,
	} {
		if err := os.Setenv(k, v); err != nil {
			return false, err
		}
	}
	res, err := invoke.DelegateAdd(ctx, n.IPAM.Type, r.Config, nil)
	if err != nil {
		return false, fmt.Errorf("%s: %w", name, err)
	}
	got, err := current.NewResultFromResult(res)
	if err != nil {
		return false, fmt.Errorf("%s: %w", name, err)
	}
	if a := addresses(got.IPs); !slices.Equal(a, r.Addresses) {
		// The pod still uses the old address. Do not renew a lease for another one.
		_ = invoke.DelegateDel(ctx, n.IPAM.Type, r.Config, nil)
		return false, &addressError{fmt.Sprintf("%s: the DHCP server gave %s instead of %s; recreate the pod",
			name, strings.Join(a, ","), strings.Join(r.Addresses, ","))}
	}
	return true, nil
}
