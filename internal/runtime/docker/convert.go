package docker

import (
	"fmt"
	"net/netip"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/kube-compose/kube-compose/internal/runtime"
)

// Labels the Docker driver adds to emulate Pods.
const (
	// LabelInfra marks a Pod's pause container.
	LabelInfra = "io.kube-compose.infra"
	// LabelPodID is the pause container ID on every member container.
	LabelPodID = "io.kube-compose.pod-id"
)

// DefaultPauseImage is the Pod infra image.
const DefaultPauseImage = "registry.k8s.io/pause:3.10"

// ContainerName returns the runtime name of a container in a pod, as in
// the Podman driver.
func ContainerName(pod, container string) string { return pod + "_" + container }

func restartPolicyName(p string) string {
	switch p {
	case "OnFailure":
		return "on-failure"
	case "Never":
		return "no"
	default:
		// "always" would also restart containers that StopPod stopped
		// when the daemon restarts.
		return "unless-stopped"
	}
}

func sortedEnv(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+env[k])
	}
	return out
}

// pauseRequest builds the infra container of a Pod. It owns the
// network namespace, so the hostname, DNS settings, published ports,
// sysctls and the static IP are all set here; members inherit them.
func pauseRequest(spec *runtime.PodSpec, image string) *containerCreateRequest {
	labels := runtime.MergeLabels(spec.Labels, map[string]string{LabelInfra: "true"})
	pol := "unless-stopped"
	if spec.RestartPolicy == "Never" {
		pol = "no"
	}
	req := &containerCreateRequest{
		name:     spec.Name,
		Image:    image,
		Hostname: spec.Hostname,
		Labels:   labels,
		HostConfig: hostConfig{
			IpcMode:       "shareable",
			RestartPolicy: restartPolicy{Name: pol},
			DNS:           spec.DNSServers,
			DNSSearch:     spec.DNSSearch,
			Sysctls:       spec.Sysctls,
			// pause needs nothing.
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges:true"},
			ReadonlyRootfs: true,
		},
	}
	if len(spec.DNSServers) > 0 {
		// Kubernetes ClusterFirst resolution: short Service names expand
		// through the search domains first.
		req.HostConfig.DNSOptions = []string{"ndots:5"}
	}
	if spec.Network != "" {
		req.HostConfig.NetworkMode = spec.Network
		ep := endpointSettings{}
		if spec.StaticIP != "" {
			ep.IPAMConfig = &endpointIPAM{IPv4Address: spec.StaticIP}
		}
		req.NetworkingConfig = &networkingConfig{EndpointsConfig: map[string]endpointSettings{spec.Network: ep}}
	}
	for _, p := range spec.Ports {
		key := strconv.Itoa(int(p.ContainerPort)) + "/" + strings.ToLower(protocolOr(p.Protocol))
		if req.ExposedPorts == nil {
			req.ExposedPorts = map[string]struct{}{}
			req.HostConfig.PortBindings = map[string][]portBinding{}
		}
		req.ExposedPorts[key] = struct{}{}
		req.HostConfig.PortBindings[key] = append(req.HostConfig.PortBindings[key],
			portBinding{HostIP: p.HostIP, HostPort: strconv.Itoa(int(p.HostPort))})
	}
	return req
}

func protocolOr(p string) string {
	if p == "" {
		return "TCP"
	}
	return p
}

// memberOptions are host features that change how a member is created.
type memberOptions struct {
	// noCPU / noMemory drop limits whose cgroup controller is missing.
	noCPU, noMemory bool
	// readFile reads a Localhost seccomp profile (tests override it).
	readFile func(string) ([]byte, error)
}

// memberRequest builds an init, app or one-shot container that joins
// the Pod's pause container.
func memberRequest(podName string, podLabels map[string]string, pauseID string, c *runtime.ContainerSpec,
	podRestart string, mo memberOptions) (*containerCreateRequest, error) {
	labels := runtime.MergeLabels(podLabels, c.Labels, map[string]string{
		runtime.LabelContainer: c.Name, LabelPodID: pauseID,
	})
	delete(labels, LabelInfra)
	req := &containerCreateRequest{
		name:       ContainerName(podName, c.Name),
		Image:      c.Image,
		Env:        sortedEnv(c.Env),
		WorkingDir: c.WorkingDir,
		Labels:     labels,
		User:       c.Security.User,
		HostConfig: hostConfig{
			NetworkMode:    "container:" + pauseID,
			IpcMode:        "container:" + pauseID,
			RestartPolicy:  restartPolicy{Name: restartPolicyName(podRestart)},
			CapAdd:         c.Security.CapAdd,
			CapDrop:        c.Security.CapDrop,
			ReadonlyRootfs: c.Security.ReadOnlyRootFilesystem,
			Privileged:     c.Security.Privileged,
		},
	}
	// Kubernetes semantics: command replaces ENTRYPOINT (and drops the
	// image CMD, which the daemon does when Entrypoint is set), args
	// replace CMD.
	if len(c.Command) > 0 {
		req.Entrypoint = c.Command
	}
	if len(c.Args) > 0 {
		req.Cmd = c.Args
	}
	if c.Security.NoNewPrivileges {
		req.HostConfig.SecurityOpt = append(req.HostConfig.SecurityOpt, "no-new-privileges:true")
	}
	if sp := c.Security.SeccompProfile; sp != "" {
		opt, err := seccompOpt(sp, mo.readFile)
		if err != nil {
			return nil, fmt.Errorf("container %s: %w", c.Name, err)
		}
		req.HostConfig.SecurityOpt = append(req.HostConfig.SecurityOpt, opt)
	}
	for _, m := range c.Mounts {
		switch m.Type {
		case runtime.MountVolume:
			dm := mount{Type: "volume", Source: m.Source, Target: m.Destination, ReadOnly: m.ReadOnly}
			if m.SubPath != "" {
				dm.VolumeOptions = &volumeOptions{Subpath: m.SubPath}
			}
			req.HostConfig.Mounts = append(req.HostConfig.Mounts, dm)
		case runtime.MountTmpfs:
			req.HostConfig.Mounts = append(req.HostConfig.Mounts, mount{Type: "tmpfs", Target: m.Destination})
		default:
			// Binds (not Mounts) carry SELinux relabel options.
			src := m.Source
			if m.SubPath != "" {
				src = path.Join(src, m.SubPath)
			}
			opts := []string{"rw"}
			if m.ReadOnly {
				opts[0] = "ro"
			}
			if m.SELinuxLabel == "z" || m.SELinuxLabel == "Z" {
				opts = append(opts, m.SELinuxLabel)
			}
			req.HostConfig.Binds = append(req.HostConfig.Binds, src+":"+m.Destination+":"+strings.Join(opts, ","))
		}
	}
	if hc := c.HealthCheck; hc != nil && len(hc.Test) > 0 {
		h, init := healthcheck(hc)
		req.Healthcheck = h
		if init {
			t := true
			req.HostConfig.Init = &t
		}
	}
	if c.Resources.CPUQuota > 0 && !mo.noCPU {
		period := int64(c.Resources.CPUPeriod) //nolint:gosec // CFS periods are far below MaxInt64
		if period == 0 {
			period = 100000
		}
		req.HostConfig.CPUQuota, req.HostConfig.CPUPeriod = c.Resources.CPUQuota, period
	}
	if c.Resources.MemoryLimit > 0 && !mo.noMemory {
		req.HostConfig.Memory = c.Resources.MemoryLimit
	}
	return req, nil
}

// seccompOpt maps a seccomp profile to a SecurityOpt. The Engine API
// takes the profile JSON itself, not a path, so a Localhost profile is
// read here.
func seccompOpt(profile string, readFile func(string) ([]byte, error)) (string, error) {
	switch profile {
	case "unconfined", "builtin":
		return "seccomp=" + profile, nil
	}
	if readFile == nil {
		readFile = os.ReadFile
	}
	b, err := readFile(profile)
	if err != nil {
		return "", fmt.Errorf("seccomp profile %s: %w", profile, err)
	}
	return "seccomp=" + string(b), nil
}

// leaseCIDR converts the "start-end" lease range of runtime.NetworkSpec
// into the largest CIDR block inside it, because Docker's IPRange is a
// CIDR. Static addresses outside the block (kc-ctrl, secondary Service
// IPs) stay assignable. The kube-compose layout .3-.127 yields .64/26.
func leaseCIDR(r string) (string, error) {
	s, e, ok := strings.Cut(r, "-")
	if !ok {
		return "", fmt.Errorf("IPRange %q must be start-end", r)
	}
	start, err1 := netip.ParseAddr(strings.TrimSpace(s))
	end, err2 := netip.ParseAddr(strings.TrimSpace(e))
	if err1 != nil || err2 != nil || !start.Is4() || !end.Is4() || end.Less(start) {
		return "", fmt.Errorf("IPRange %q: want two IPv4 addresses start-end", r)
	}
	lo, hi := u32(start), u32(end)
	best, bestBits := uint32(0), -1
	for bits := 32; bits >= 0; bits-- {
		size := uint64(1) << (32 - bits)
		// First aligned block of this size at or after lo.
		base := (uint64(lo) + size - 1) / size * size
		if base+size-1 <= uint64(hi) {
			best, bestBits = uint32(base), bits //nolint:gosec // base < 2^32
			continue
		}
		break
	}
	if bestBits < 0 {
		return "", fmt.Errorf("IPRange %q holds no CIDR block", r)
	}
	b := [4]byte{byte(best >> 24), byte(best >> 16), byte(best >> 8), byte(best)}
	return netip.PrefixFrom(netip.AddrFrom4(b), bestBits).String(), nil
}

func u32(a netip.Addr) uint32 {
	b := a.As4()
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}
