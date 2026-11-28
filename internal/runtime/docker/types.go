package docker

import "time"

// Docker Engine API request and response subsets.

type idResponse struct {
	ID       string   `json:"Id"`
	Warnings []string `json:"Warnings,omitempty"`
}

type ipamConfig struct {
	Subnet  string `json:"Subnet,omitempty"`
	IPRange string `json:"IPRange,omitempty"`
	Gateway string `json:"Gateway,omitempty"`
}

type ipam struct {
	Driver string       `json:"Driver,omitempty"`
	Config []ipamConfig `json:"Config"`
}

type networkCreateRequest struct {
	Name     string            `json:"Name"`
	Driver   string            `json:"Driver"`
	Internal bool              `json:"Internal"`
	IPAM     ipam              `json:"IPAM"`
	Options  map[string]string `json:"Options,omitempty"`
	Labels   map[string]string `json:"Labels"`
}

type network struct {
	Name     string            `json:"Name"`
	ID       string            `json:"Id"`
	Driver   string            `json:"Driver"`
	Internal bool              `json:"Internal"`
	IPAM     ipam              `json:"IPAM"`
	Labels   map[string]string `json:"Labels"`
}

type volumeCreateRequest struct {
	Name       string            `json:"Name"`
	Driver     string            `json:"Driver"`
	DriverOpts map[string]string `json:"DriverOpts,omitempty"`
	Labels     map[string]string `json:"Labels"`
}

type volume struct {
	Name   string            `json:"Name"`
	Driver string            `json:"Driver"`
	Labels map[string]string `json:"Labels"`
}

type volumeList struct {
	Volumes []volume `json:"Volumes"`
}

type healthConfig struct {
	Test        []string      `json:"Test,omitempty"`
	Interval    time.Duration `json:"Interval,omitempty"`
	Timeout     time.Duration `json:"Timeout,omitempty"`
	StartPeriod time.Duration `json:"StartPeriod,omitempty"`
	Retries     int           `json:"Retries,omitempty"`
}

type restartPolicy struct {
	Name string `json:"Name"`
}

type portBinding struct {
	HostIP   string `json:"HostIp,omitempty"`
	HostPort string `json:"HostPort"`
}

type volumeOptions struct {
	Subpath string `json:"Subpath,omitempty"`
}

type mount struct {
	Type          string         `json:"Type"`
	Source        string         `json:"Source,omitempty"`
	Target        string         `json:"Target"`
	ReadOnly      bool           `json:"ReadOnly,omitempty"`
	VolumeOptions *volumeOptions `json:"VolumeOptions,omitempty"`
}

type hostConfig struct {
	NetworkMode    string                   `json:"NetworkMode,omitempty"`
	IpcMode        string                   `json:"IpcMode,omitempty"`
	Binds          []string                 `json:"Binds,omitempty"`
	Mounts         []mount                  `json:"Mounts,omitempty"`
	PortBindings   map[string][]portBinding `json:"PortBindings,omitempty"`
	RestartPolicy  restartPolicy            `json:"RestartPolicy"`
	DNS            []string                 `json:"Dns,omitempty"`
	DNSSearch      []string                 `json:"DnsSearch,omitempty"`
	DNSOptions     []string                 `json:"DnsOptions,omitempty"`
	Sysctls        map[string]string        `json:"Sysctls,omitempty"`
	CapAdd         []string                 `json:"CapAdd,omitempty"`
	CapDrop        []string                 `json:"CapDrop,omitempty"`
	SecurityOpt    []string                 `json:"SecurityOpt,omitempty"`
	ReadonlyRootfs bool                     `json:"ReadonlyRootfs,omitempty"`
	Privileged     bool                     `json:"Privileged,omitempty"`
	Memory         int64                    `json:"Memory,omitempty"`
	CPUQuota       int64                    `json:"CpuQuota,omitempty"`
	CPUPeriod      int64                    `json:"CpuPeriod,omitempty"`
	Init           *bool                    `json:"Init,omitempty"`
}

type endpointIPAM struct {
	IPv4Address string `json:"IPv4Address,omitempty"`
}

type endpointSettings struct {
	IPAMConfig *endpointIPAM `json:"IPAMConfig,omitempty"`
}

type networkingConfig struct {
	EndpointsConfig map[string]endpointSettings `json:"EndpointsConfig,omitempty"`
}

type containerCreateRequest struct {
	// name is sent as the ?name= query parameter.
	name             string
	Hostname         string              `json:"Hostname,omitempty"`
	User             string              `json:"User,omitempty"`
	Env              []string            `json:"Env,omitempty"`
	Cmd              []string            `json:"Cmd,omitempty"`
	Entrypoint       []string            `json:"Entrypoint,omitempty"`
	Image            string              `json:"Image"`
	WorkingDir       string              `json:"WorkingDir,omitempty"`
	Labels           map[string]string   `json:"Labels"`
	ExposedPorts     map[string]struct{} `json:"ExposedPorts,omitempty"`
	Healthcheck      *healthConfig       `json:"Healthcheck,omitempty"`
	HostConfig       hostConfig          `json:"HostConfig"`
	NetworkingConfig *networkingConfig   `json:"NetworkingConfig,omitempty"`
}

type containerState struct {
	Status     string    `json:"Status"`
	Running    bool      `json:"Running"`
	ExitCode   int       `json:"ExitCode"`
	StartedAt  time.Time `json:"StartedAt"`
	FinishedAt time.Time `json:"FinishedAt"`
	Health     *struct {
		Status string `json:"Status"`
	} `json:"Health"`
}

type containerInspect struct {
	ID      string         `json:"Id"`
	Name    string         `json:"Name"`
	Created time.Time      `json:"Created"`
	State   containerState `json:"State"`
	Config  struct {
		Labels map[string]string `json:"Labels"`
		Image  string            `json:"Image"`
	} `json:"Config"`
	HostConfig struct {
		NetworkMode string `json:"NetworkMode"`
	} `json:"HostConfig"`
	NetworkSettings struct {
		Networks map[string]struct {
			IPAddress string `json:"IPAddress"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
	RestartCount int `json:"RestartCount"`
}

type containerListEntry struct {
	ID         string            `json:"Id"`
	Names      []string          `json:"Names"`
	Labels     map[string]string `json:"Labels"`
	State      string            `json:"State"`
	HostConfig struct {
		NetworkMode string `json:"NetworkMode"`
	} `json:"HostConfig"`
}

type waitResponse struct {
	StatusCode int `json:"StatusCode"`
	Error      *struct {
		Message string `json:"Message"`
	} `json:"Error"`
}

type infoResponse struct {
	ServerVersion   string   `json:"ServerVersion"`
	CgroupVersion   string   `json:"CgroupVersion"`
	CgroupDriver    string   `json:"CgroupDriver"`
	SecurityOptions []string `json:"SecurityOptions"`
	OperatingSystem string   `json:"OperatingSystem"`
	OSType          string   `json:"OSType"`
	Name            string   `json:"Name"`
	MemoryLimit     bool     `json:"MemoryLimit"`
	CPUCfsQuota     bool     `json:"CpuCfsQuota"`
}

type versionResponse struct {
	Version       string `json:"Version"`
	APIVersion    string `json:"ApiVersion"`
	MinAPIVersion string `json:"MinAPIVersion"`
}
