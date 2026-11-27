package podman

import (
	"path"
	"strings"

	"github.com/kube-compose/kube-compose/internal/runtime"
)

// ContainerName returns the runtime name of a container in a pod.
func ContainerName(pod, container string) string { return pod + "_" + container }

func podRequest(spec *runtime.PodSpec) *podCreateRequest {
	req := &podCreateRequest{
		Name:      spec.Name,
		Labels:    spec.Labels,
		Hostname:  spec.Hostname,
		DNSServer: spec.DNSServers,
		DNSSearch: spec.DNSSearch,
		Sysctl:    spec.Sysctls,
	}
	if len(spec.DNSServers) > 0 {
		// Kubernetes ClusterFirst resolution: short Service names expand
		// through the search domains first.
		req.DNSOption = []string{"ndots:5"}
	}
	if spec.Network != "" {
		req.NetNS = namespace{NSMode: "bridge"}
		opts := perNetworkOptions{}
		if spec.StaticIP != "" {
			opts.StaticIPs = []string{spec.StaticIP}
		}
		req.Networks = map[string]perNetworkOptions{spec.Network: opts}
	}
	if spec.UserNS != "" {
		mode, val, _ := strings.Cut(spec.UserNS, ":")
		req.Userns = &namespace{NSMode: mode, Value: val}
	}
	for _, p := range spec.Ports {
		req.PortMappings = append(req.PortMappings, portMapping{
			HostIP: p.HostIP, HostPort: uint16(p.HostPort), ContainerPort: uint16(p.ContainerPort), //nolint:gosec // ports validated by translation
			Protocol: strings.ToLower(p.Protocol),
		})
	}
	return req
}

func restartPolicy(p string) string {
	switch p {
	case "OnFailure":
		return "on-failure"
	case "Never":
		return "no"
	default:
		return "always"
	}
}

func healthAction(s string) int {
	switch s {
	case "restart":
		return healthActionRestart
	case "kill":
		return healthActionKill
	case "stop":
		return healthActionStop
	case "", "none":
		return healthActionNone
	}
	return healthActionNone
}

func containerRequest(pod *runtime.PodSpec, c *runtime.ContainerSpec, podID string, info *HostInfo) *containerCreateRequest {
	labels := runtime.MergeLabels(pod.Labels, c.Labels, map[string]string{runtime.LabelContainer: c.Name})
	req := &containerCreateRequest{
		Name:               ContainerName(pod.Name, c.Name),
		Pod:                podID,
		Image:              c.Image,
		Env:                c.Env,
		WorkDir:            c.WorkingDir,
		Labels:             labels,
		User:               c.Security.User,
		ReadOnly:           c.Security.ReadOnlyRootFilesystem,
		CapAdd:             c.Security.CapAdd,
		CapDrop:            c.Security.CapDrop,
		NoNewPrivileges:    c.Security.NoNewPrivileges,
		Privileged:         c.Security.Privileged,
		SeccompProfilePath: c.Security.SeccompProfile,
		RestartPolicy:      restartPolicy(pod.RestartPolicy),
	}
	// Kubernetes semantics: command replaces ENTRYPOINT (and drops CMD),
	// args replace CMD.
	if len(c.Command) > 0 {
		req.Entrypoint = c.Command
	}
	if len(c.Args) > 0 {
		req.Command = c.Args
	}
	for _, m := range c.Mounts {
		switch m.Type {
		case runtime.MountVolume:
			nv := namedVolume{Name: m.Source, Dest: m.Destination, SubPath: m.SubPath}
			if m.ReadOnly {
				nv.Options = append(nv.Options, "ro")
			}
			req.Volumes = append(req.Volumes, nv)
		case runtime.MountTmpfs:
			req.Mounts = append(req.Mounts, ociMount{Destination: m.Destination, Type: "tmpfs", Source: "tmpfs",
				Options: []string{"rw", "nosuid", "nodev"}})
		default:
			src := m.Source
			if m.SubPath != "" {
				src = path.Join(src, m.SubPath)
			}
			opts := []string{"rbind"}
			if m.ReadOnly {
				opts = append(opts, "ro")
			} else {
				opts = append(opts, "rw")
			}
			if m.SELinuxLabel == "z" || m.SELinuxLabel == "Z" {
				opts = append(opts, m.SELinuxLabel)
			}
			req.Mounts = append(req.Mounts, ociMount{Destination: m.Destination, Type: "bind", Source: src, Options: opts})
		}
	}
	if hc := c.HealthCheck; hc != nil && len(hc.Test) > 0 {
		req.HealthConfig = &healthConfig{
			Test: hc.Test, Interval: hc.Interval, Timeout: hc.Timeout, StartPeriod: hc.StartPeriod, Retries: hc.Retries,
		}
		req.HealthOnFailure = healthAction(hc.OnFailure)
	}
	var rl resourceLimits
	if c.Resources.CPUQuota > 0 && info.HasController("cpu") {
		period := c.Resources.CPUPeriod
		if period == 0 {
			period = 100000
		}
		rl.CPU = &cpuLimits{Quota: c.Resources.CPUQuota, Period: period}
	}
	if c.Resources.MemoryLimit > 0 && info.HasController("memory") {
		rl.Memory = &memoryLimits{Limit: c.Resources.MemoryLimit}
	}
	if rl.CPU != nil || rl.Memory != nil {
		req.ResourceLimits = &rl
	}
	return req
}
