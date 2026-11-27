package podman

import "time"

// These structs mirror the subset of the libpod REST API (v5) used by the
// driver. They describe Podman's API, not Kubernetes objects.

type namespace struct {
	NSMode string `json:"nsmode,omitempty"`
	Value  string `json:"value,omitempty"`
}

type perNetworkOptions struct {
	StaticIPs []string `json:"static_ips,omitempty"`
	Aliases   []string `json:"aliases,omitempty"`
}

type portMapping struct {
	HostIP        string `json:"host_ip,omitempty"`
	ContainerPort uint16 `json:"container_port"`
	HostPort      uint16 `json:"host_port,omitempty"`
	Protocol      string `json:"protocol,omitempty"`
}

type podCreateRequest struct {
	Name         string                       `json:"name"`
	Labels       map[string]string            `json:"labels,omitempty"`
	Hostname     string                       `json:"hostname,omitempty"`
	NetNS        namespace                    `json:"netns"`
	Networks     map[string]perNetworkOptions `json:"Networks,omitempty"`
	DNSServer    []string                     `json:"dns_server,omitempty"`
	DNSSearch    []string                     `json:"dns_search,omitempty"`
	DNSOption    []string                     `json:"dns_option,omitempty"`
	PortMappings []portMapping                `json:"portmappings,omitempty"`
	Sysctl       map[string]string            `json:"sysctl,omitempty"`
	Userns       *namespace                   `json:"userns,omitempty"`
	Share        []string                     `json:"shared_namespaces,omitempty"`
	ExitPolicy   string                       `json:"exit_policy,omitempty"`
}

type idResponse struct {
	ID string `json:"Id"`
}

type ociMount struct {
	Destination string   `json:"destination"`
	Type        string   `json:"type,omitempty"`
	Source      string   `json:"source,omitempty"`
	Options     []string `json:"options,omitempty"`
}

type namedVolume struct {
	Name    string   `json:"Name"`
	Dest    string   `json:"Dest"`
	Options []string `json:"Options,omitempty"`
	SubPath string   `json:"SubPath,omitempty"`
}

type healthConfig struct {
	Test        []string      `json:"Test,omitempty"`
	Interval    time.Duration `json:"Interval,omitempty"`
	Timeout     time.Duration `json:"Timeout,omitempty"`
	StartPeriod time.Duration `json:"StartPeriod,omitempty"`
	Retries     int           `json:"Retries,omitempty"`
}

// libpod define.HealthCheckOnFailureAction values.
const (
	healthActionNone    = 1
	healthActionKill    = 2
	healthActionRestart = 3
	healthActionStop    = 4
)

type cpuLimits struct {
	Quota  int64  `json:"quota,omitempty"`
	Period uint64 `json:"period,omitempty"`
}

type memoryLimits struct {
	Limit int64 `json:"limit,omitempty"`
}

type resourceLimits struct {
	CPU    *cpuLimits    `json:"cpu,omitempty"`
	Memory *memoryLimits `json:"memory,omitempty"`
}

type containerCreateRequest struct {
	Name               string            `json:"name"`
	Pod                string            `json:"pod,omitempty"`
	Image              string            `json:"image"`
	Entrypoint         []string          `json:"entrypoint,omitempty"`
	Command            []string          `json:"command,omitempty"`
	Env                map[string]string `json:"env,omitempty"`
	WorkDir            string            `json:"work_dir,omitempty"`
	Labels             map[string]string `json:"labels,omitempty"`
	User               string            `json:"user,omitempty"`
	ReadOnly           bool              `json:"read_only_filesystem,omitempty"`
	CapAdd             []string          `json:"cap_add,omitempty"`
	CapDrop            []string          `json:"cap_drop,omitempty"`
	NoNewPrivileges    bool              `json:"no_new_privileges,omitempty"`
	Privileged         bool              `json:"privileged,omitempty"`
	SeccompProfilePath string            `json:"seccomp_profile_path,omitempty"`
	RestartPolicy      string            `json:"restart_policy,omitempty"`
	Mounts             []ociMount        `json:"mounts,omitempty"`
	Volumes            []namedVolume     `json:"volumes,omitempty"`
	HealthConfig       *healthConfig     `json:"healthconfig,omitempty"`
	HealthOnFailure    int               `json:"health_check_on_failure_action,omitempty"`
	ResourceLimits     *resourceLimits   `json:"resource_limits,omitempty"`
	StopTimeout        *uint             `json:"stop_timeout,omitempty"`
}

type podInspect struct {
	ID               string            `json:"Id"`
	Name             string            `json:"Name"`
	Created          time.Time         `json:"Created"`
	State            string            `json:"State"`
	Labels           map[string]string `json:"Labels"`
	InfraContainerID string            `json:"InfraContainerID"`
	Containers       []struct {
		ID    string `json:"Id"`
		Name  string `json:"Name"`
		State string `json:"State"`
	} `json:"Containers"`
}

type podListEntry struct {
	ID      string            `json:"Id"`
	Name    string            `json:"Name"`
	Status  string            `json:"Status"`
	Labels  map[string]string `json:"Labels"`
	Created time.Time         `json:"Created"`
	InfraID string            `json:"InfraId"`
}

type containerInspect struct {
	ID      string    `json:"Id"`
	Name    string    `json:"Name"`
	Created time.Time `json:"Created"`
	Pod     string    `json:"Pod"`
	IsInfra bool      `json:"IsInfra"`
	State   struct {
		Status     string    `json:"Status"`
		Running    bool      `json:"Running"`
		ExitCode   int       `json:"ExitCode"`
		StartedAt  time.Time `json:"StartedAt"`
		FinishedAt time.Time `json:"FinishedAt"`
		Health     *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	NetworkSettings struct {
		Networks map[string]struct {
			IPAddress string `json:"IPAddress"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

type leaseRange struct {
	StartIP string `json:"start_ip,omitempty"`
	EndIP   string `json:"end_ip,omitempty"`
}

type subnet struct {
	Subnet     string      `json:"subnet"`
	Gateway    string      `json:"gateway,omitempty"`
	LeaseRange *leaseRange `json:"lease_range,omitempty"`
}

type route struct {
	Destination string `json:"destination"`
	Gateway     string `json:"gateway"`
}

type network struct {
	Name       string            `json:"name"`
	ID         string            `json:"id,omitempty"`
	Driver     string            `json:"driver,omitempty"`
	Subnets    []subnet          `json:"subnets,omitempty"`
	Routes     []route           `json:"routes,omitempty"`
	Internal   bool              `json:"internal"`
	DNSEnabled bool              `json:"dns_enabled"`
	Labels     map[string]string `json:"labels,omitempty"`
}

type volumeCreateRequest struct {
	Name    string            `json:"Name"`
	Driver  string            `json:"Driver,omitempty"`
	Labels  map[string]string `json:"Labels,omitempty"`
	Options map[string]string `json:"Options,omitempty"`
}

type volumeInspect struct {
	Name   string            `json:"Name"`
	Labels map[string]string `json:"Labels"`
}

type execCreateRequest struct {
	AttachStdin  bool     `json:"AttachStdin"`
	AttachStdout bool     `json:"AttachStdout"`
	AttachStderr bool     `json:"AttachStderr"`
	Tty          bool     `json:"Tty"`
	Cmd          []string `json:"Cmd"`
	Env          []string `json:"Env,omitempty"`
	User         string   `json:"User,omitempty"`
	WorkingDir   string   `json:"WorkingDir,omitempty"`
}

type execInspect struct {
	Running  bool `json:"Running"`
	ExitCode int  `json:"ExitCode"`
}

type infoResponse struct {
	Host struct {
		CgroupsVersion    string   `json:"cgroupVersion"`
		CgroupControllers []string `json:"cgroupControllers"`
		NetworkBackend    string   `json:"networkBackend"`
		NetworkInfo       struct {
			Version string `json:"version"`
		} `json:"networkBackendInfo"`
		Pasta struct {
			Executable string `json:"executable"`
		} `json:"pasta"`
		Security struct {
			Rootless       bool `json:"rootless"`
			SELinuxEnabled bool `json:"selinuxEnabled"`
		} `json:"security"`
		OS string `json:"os"`
	} `json:"host"`
	Version struct {
		Version string `json:"Version"`
	} `json:"version"`
}
