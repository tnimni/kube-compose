package podman

import (
	"context"
	"os"
	goruntime "runtime"
	"strconv"
	"strings"

	"github.com/kube-compose/kube-compose/internal/runtime"
)

// minNetavarkRoutes is the first netavark release supporting static
// network routes (podman network create --route).
var minNetavarkRoutes = [3]int{1, 9, 0}

// DetectCapabilities inspects the Podman host: rootless mode, cgroup v2,
// SELinux, Netavark static route support, pasta and the unprivileged
// port floor.
//
// /proc and /sys are read only when the API socket is on this Linux host.
// For a remote engine (Podman Machine on macOS) UnprivilegedPortStart is
// -1 (unknown) and SELinux enforcement follows `podman info`.
func (d *Driver) DetectCapabilities(ctx context.Context) (runtime.Capabilities, error) {
	h, err := d.Info(ctx)
	if err != nil {
		return runtime.Capabilities{}, err
	}
	caps := runtime.Capabilities{
		RuntimeName:            "podman",
		Version:                h.Version,
		Rootless:               h.Rootless,
		CgroupV2:               h.CgroupV2,
		UnprivilegedPortStart:  -1,
		SupportsNetavarkRoutes: SupportsRoutes(h),
		SELinuxEnforcing:       h.SELinuxEnabled,
	}
	if goruntime.GOOS == "linux" {
		caps.UnprivilegedPortStart = readUnprivilegedPortStart("/proc/sys/net/ipv4/ip_unprivileged_port_start")
		if h.SELinuxEnabled {
			caps.SELinuxEnforcing = readSELinuxEnforce("/sys/fs/selinux/enforce")
		}
	}
	if h.Rootless && h.Pasta == "" {
		d.logger.Warn("pasta not found; rootless networking falls back to slirp4netns or fails on Podman >= 5")
	}
	return caps, nil
}

// SupportsRoutes reports whether the network backend can inject static
// routes into container namespaces.
func SupportsRoutes(h *HostInfo) bool {
	if h == nil || h.NetworkBackend != "netavark" {
		return false
	}
	v, ok := parseVersion(h.NetavarkVersion)
	if !ok {
		// Podman 5+ requires a netavark with route support.
		pv, pok := parseVersion(h.Version)
		return pok && pv[0] >= 5
	}
	for i := range v {
		if v[i] != minNetavarkRoutes[i] {
			return v[i] > minNetavarkRoutes[i]
		}
	}
	return true
}

// parseVersion extracts major.minor.patch from strings such as
// "1.12.2", "v5.4.0" or "netavark 1.9.0-dev".
func parseVersion(s string) ([3]int, bool) {
	var out [3]int
	f := strings.Fields(s)
	if len(f) == 0 {
		return out, false
	}
	v := strings.TrimPrefix(f[len(f)-1], "v")
	if i := strings.IndexAny(v, "-+~"); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) < 2 {
		return out, false
	}
	for i := 0; i < 3 && i < len(parts); i++ {
		n, err := strconv.Atoi(parts[i])
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

func readUnprivilegedPortStart(path string) int {
	b, err := os.ReadFile(path) //nolint:gosec // fixed procfs path
	if err != nil {
		return -1
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return -1
	}
	return n
}

func readSELinuxEnforce(path string) bool {
	b, err := os.ReadFile(path) //nolint:gosec // fixed sysfs path
	return err == nil && strings.TrimSpace(string(b)) == "1"
}
