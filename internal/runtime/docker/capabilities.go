package docker

import (
	"context"
	"fmt"
	"net/http"
	"os"
	goruntime "runtime"
	"strconv"
	"strings"

	"github.com/kube-compose/kube-compose/internal/runtime"
	"github.com/kube-compose/kube-compose/internal/runtime/engineapi"
)

// HostInfo is the subset of `docker info` and `docker version` the driver
// uses.
type HostInfo struct {
	Version         string
	APIVersion      string
	Rootless        bool
	CgroupV2        bool
	SELinuxEnabled  bool
	OperatingSystem string
	// Desktop is true for Docker Desktop (the engine runs in a VM).
	Desktop     bool
	MemoryLimit bool
	CPUQuota    bool
}

// Info queries and caches host information. It fails when the engine
// cannot serve APIVersion.
func (d *Driver) Info(ctx context.Context) (*HostInfo, error) {
	// /version is unversioned, so it answers even when APIVersion is
	// outside the engine's supported range.
	var v versionResponse
	raw := engineapi.New("docker", d.c.Socket(), "")
	if err := raw.Do(ctx, http.MethodGet, "/version", nil, nil, &v); err != nil {
		return nil, err
	}
	if v.APIVersion != "" && !versionAtLeast(v.APIVersion, APIVersion) {
		return nil, fmt.Errorf("docker %s serves Engine API %s; kube-compose needs API %s (Docker 26 or newer)",
			v.Version, v.APIVersion, APIVersion)
	}
	if v.MinAPIVersion != "" && !versionAtLeast(APIVersion, v.MinAPIVersion) {
		return nil, fmt.Errorf("docker %s no longer serves Engine API %s (minimum %s)", v.Version, APIVersion, v.MinAPIVersion)
	}
	var r infoResponse
	if err := d.c.Do(ctx, http.MethodGet, "/info", nil, nil, &r); err != nil {
		return nil, err
	}
	h := &HostInfo{
		Version:         r.ServerVersion,
		APIVersion:      v.APIVersion,
		CgroupV2:        r.CgroupVersion == "2",
		OperatingSystem: r.OperatingSystem,
		Desktop:         strings.Contains(r.OperatingSystem, "Docker Desktop"),
		MemoryLimit:     r.MemoryLimit,
		CPUQuota:        r.CPUCfsQuota,
	}
	for _, o := range r.SecurityOptions {
		switch {
		case strings.Contains(o, "name=rootless"):
			h.Rootless = true
		case strings.Contains(o, "name=selinux"):
			h.SELinuxEnabled = true
		}
	}
	d.mu.Lock()
	d.info = h
	d.mu.Unlock()
	return h, nil
}

func (d *Driver) cachedInfo() *HostInfo {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.info
}

// DetectCapabilities inspects the Docker host. Docker networks cannot
// carry static routes, so SupportsNetavarkRoutes is always false and
// Service IPs use the secondary-IP mode.
//
// /proc and /sys are read only when the engine runs on this Linux host.
// For Docker Desktop (a VM) UnprivilegedPortStart is -1 (unknown).
func (d *Driver) DetectCapabilities(ctx context.Context) (runtime.Capabilities, error) {
	h, err := d.Info(ctx)
	if err != nil {
		return runtime.Capabilities{}, err
	}
	caps := runtime.Capabilities{
		RuntimeName:           "docker",
		Version:               h.Version,
		Rootless:              h.Rootless,
		CgroupV2:              h.CgroupV2,
		UnprivilegedPortStart: -1,
		SELinuxEnforcing:      h.SELinuxEnabled,
	}
	if goruntime.GOOS == "linux" && !h.Desktop {
		caps.UnprivilegedPortStart = readInt("/proc/sys/net/ipv4/ip_unprivileged_port_start")
		if h.SELinuxEnabled {
			caps.SELinuxEnforcing = readInt("/sys/fs/selinux/enforce") == 1
		}
	}
	return caps, nil
}

func readInt(path string) int {
	b, err := os.ReadFile(path) //nolint:gosec // fixed procfs/sysfs paths
	if err != nil {
		return -1
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return -1
	}
	return n
}
