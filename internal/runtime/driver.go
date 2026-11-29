// Package runtime defines the frozen container runtime Driver contract shared
// by the reconciler and the Podman and Docker drivers.
//
// Do not alter the semantics of Driver or Capabilities without updating every
// implementation in the same commit (see PLAN.md §5.1).
package runtime

import (
	"context"
	"io"
	"time"
)

// Ownership label keys carried by every runtime resource kube-compose creates.
// Resources lacking these labels must never be modified or deleted.
const (
	LabelManaged   = "io.kube-compose.managed"
	LabelRelease   = "io.kube-compose.release"
	LabelNamespace = "io.kube-compose.namespace"
	LabelWorkload  = "io.kube-compose.workload"
	LabelSpecHash  = "io.kube-compose.spec-hash"
)

// Capabilities describes the detected host container runtime.
type Capabilities struct {
	RuntimeName            string // "podman" | "docker"
	Version                string
	Rootless               bool
	CgroupV2               bool
	UnprivilegedPortStart  int
	SupportsNetavarkRoutes bool
	SELinuxEnforcing       bool
}

// Driver is implemented by every container runtime backend.
type Driver interface {
	Name() string
	DetectCapabilities(ctx context.Context) (Capabilities, error)

	// Network & Volumes
	EnsureNetwork(ctx context.Context, spec NetworkSpec) (NetworkInfo, error)
	RemoveNetwork(ctx context.Context, name string) error
	EnsureVolume(ctx context.Context, spec VolumeSpec) error
	RemoveVolume(ctx context.Context, name string) error

	// Pod Lifecycle (Native Podman Pod or Docker pause-linked group)
	CreatePod(ctx context.Context, spec PodSpec) (PodStatus, error)
	StartPod(ctx context.Context, podID string) error
	StopPod(ctx context.Context, podID string, graceSeconds int) error
	RemovePod(ctx context.Context, podID string, force bool) error
	ListPods(ctx context.Context, release string) ([]PodStatus, error)

	// One-shot Jobs & InitContainers (blocks until exit or context cancel).
	// The exited container stays in the Pod, for its logs.
	RunOneShot(ctx context.Context, podID string, spec ContainerSpec) (int, error)

	// Inspection & Operations
	StreamLogs(ctx context.Context, podID, container string, opts LogOpts, out io.Writer) error
	Exec(ctx context.Context, podID, container string, cmd []string, opts ExecOpts) (int, error)
}

// Route is a static route injected into a project network.
type Route struct {
	Destination string // CIDR, e.g. "10.96.0.0/16"
	Gateway     string // next hop, e.g. kc-ctrl's bridge IP
}

// NetworkSpec describes an isolated project bridge network.
type NetworkSpec struct {
	Name     string
	Subnet   string // optional CIDR; runtime chooses when empty
	Gateway  string // optional
	Internal bool
	// IPRange restricts dynamic address allocation to "start-end" inside
	// Subnet, leaving the rest for static addresses (kc-ctrl, Service IPs).
	IPRange string
	Routes  []Route
	Labels  map[string]string
}

// NetworkInfo is the realized state of a network.
type NetworkInfo struct {
	ID      string
	Name    string
	Subnet  string
	Gateway string
	Labels  map[string]string
}

// VolumeSpec describes a named volume (e.g. a PVC or StatefulSet ordinal volume).
type VolumeSpec struct {
	Name   string
	Labels map[string]string
	// Medium "Memory" creates a RAM-backed (tmpfs) volume, as for an
	// emptyDir with medium: Memory.
	Medium string
	// SizeBytes caps a Memory volume; 0 means the runtime default.
	SizeBytes int64
}

// Mount kinds.
const (
	MountBind   = "bind"
	MountVolume = "volume"
	MountTmpfs  = "tmpfs"
)

// Mount attaches storage to a container.
type Mount struct {
	Type        string // MountBind | MountVolume | MountTmpfs
	Source      string // host path or volume name; empty for tmpfs
	Destination string
	SubPath     string
	ReadOnly    bool
	// SELinuxLabel is "", "z" (shared) or "Z" (private).
	SELinuxLabel string
}

// PortMapping publishes a container port on the host.
type PortMapping struct {
	HostIP        string
	HostPort      int32
	ContainerPort int32
	Protocol      string // "TCP" | "UDP"
}

// HealthCheck is a native runtime healthcheck derived from a livenessProbe.
type HealthCheck struct {
	Test        []string // e.g. ["CMD-SHELL", "wget -q -O- http://127.0.0.1:8080/healthz"]
	Interval    time.Duration
	Timeout     time.Duration
	StartPeriod time.Duration
	Retries     int
	OnFailure   string // e.g. "restart"
}

// Resources are cgroup limits for a container.
type Resources struct {
	CPUQuota    int64 // microseconds per CPUPeriod
	CPUPeriod   uint64
	MemoryLimit int64 // bytes
}

// SecurityContext is the normalized container securityContext.
type SecurityContext struct {
	User                   string // "uid[:gid]"
	ReadOnlyRootFilesystem bool
	CapAdd                 []string
	CapDrop                []string
	SeccompProfile         string
	NoNewPrivileges        bool
	Privileged             bool
}

// ContainerSpec describes one container inside a Pod.
type ContainerSpec struct {
	Name        string
	Image       string
	Command     []string
	Args        []string
	Env         map[string]string
	WorkingDir  string
	Mounts      []Mount
	HealthCheck *HealthCheck
	Resources   Resources
	Security    SecurityContext
	PullPolicy  string // "Always" | "IfNotPresent" | "Never"
	Labels      map[string]string
}

// PodSpec describes a Pod (native Podman Pod or Docker pause-linked group).
type PodSpec struct {
	Name           string
	Hostname       string
	Network        string
	StaticIP       string
	DNSServers     []string
	DNSSearch      []string
	Ports          []PortMapping
	InitContainers []ContainerSpec
	Containers     []ContainerSpec
	RestartPolicy  string // "Always" | "OnFailure" | "Never"
	UserNS         string // e.g. "keep-id"
	// Sysctls are namespaced (net.*) sysctls applied to the Pod.
	Sysctls map[string]string
	Labels  map[string]string
}

// ContainerStatus is the observed state of a container.
type ContainerStatus struct {
	ID       string
	Name     string
	State    string // "created" | "running" | "exited" | ...
	ExitCode int
	Health   string // "" | "starting" | "healthy" | "unhealthy"
	// Init marks an initContainer.
	Init       bool
	StartedAt  time.Time
	FinishedAt time.Time
}

// PodStatus is the observed state of a Pod.
type PodStatus struct {
	ID         string
	Name       string
	State      string
	IP         string
	Labels     map[string]string
	Containers []ContainerStatus
	CreatedAt  time.Time
}

// LogOpts controls log streaming.
type LogOpts struct {
	Follow     bool
	Timestamps bool
	Since      time.Time
	Tail       int // <0 means all
}

// ExecOpts controls command execution in a running container.
type ExecOpts struct {
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
	TTY     bool
	Env     map[string]string
	User    string
	WorkDir string
}
