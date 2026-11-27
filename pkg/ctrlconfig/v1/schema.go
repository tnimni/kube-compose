// Package v1 defines the frozen JSON contract between kube-compose and kc-ctrl.
//
// kube-compose writes a temporary file and atomically calls os.Rename to
// /etc/kc-ctrl/config/ctrl-config.json (mounted read-only inside kc-ctrl).
// kc-ctrl watches the parent directory and applies reloads atomically without
// dropping active connections.
//
// Do not alter the semantics of these types without updating both sides in
// the same commit (see PLAN.md §5.2).
package v1

// ConfigDir is the directory kc-ctrl watches for configuration changes.
const ConfigDir = "/etc/kc-ctrl/config"

// ConfigFileName is the name of the configuration file inside ConfigDir.
const ConfigFileName = "ctrl-config.json"

// ConfigPath is the absolute path of the kc-ctrl configuration file.
const ConfigPath = ConfigDir + "/" + ConfigFileName

// Config is the complete kc-ctrl configuration for one release.
type Config struct {
	Generation  int64           `json:"generation"`
	Release     string          `json:"release"`
	Namespace   string          `json:"namespace"`
	UpstreamDNS []string        `json:"upstreamDNS"`
	AdminAddr   string          `json:"adminAddr"` // e.g., ":19090" for /status polling
	Services    []ServiceConfig `json:"services"`
	Ingresses   []IngressConfig `json:"ingresses"`
	Probes      []ProbeTarget   `json:"probes"`
}

// ServiceConfig describes a Kubernetes Service served by kc-ctrl.
type ServiceConfig struct {
	Name      string        `json:"name"`
	Namespace string        `json:"namespace"`
	ClusterIP string        `json:"clusterIP"` // Virtual IP on kc-ctrl or "None" (headless)
	Ports     []ServicePort `json:"ports"`
	Endpoints []Endpoint    `json:"endpoints"`
}

// ServicePort maps a Service port to a Pod target port.
type ServicePort struct {
	Name       string `json:"name,omitempty"`
	Protocol   string `json:"protocol"` // "TCP" | "UDP"
	Port       int32  `json:"port"`
	TargetPort int32  `json:"targetPort"`
	NodePort   int32  `json:"nodePort,omitempty"`
}

// Endpoint is a Pod backing a Service.
type Endpoint struct {
	PodID   string `json:"podID"`
	PodIP   string `json:"podIP"`
	PodName string `json:"podName"`
}

// IngressConfig describes an Ingress served by kc-ctrl's L7 proxy.
type IngressConfig struct {
	Name        string        `json:"name"`
	Namespace   string        `json:"namespace"`
	TLSEnabled  bool          `json:"tlsEnabled"`
	TLSMode     string        `json:"tlsMode"` // "selfsigned" | "acme" | "secret"
	TLSCertPath string        `json:"tlsCertPath,omitempty"`
	TLSKeyPath  string        `json:"tlsKeyPath,omitempty"`
	Rules       []IngressRule `json:"rules"`
}

// IngressRule routes a host/path to a Service port.
type IngressRule struct {
	Host        string `json:"host"`
	Path        string `json:"path"`
	PathType    string `json:"pathType"` // "Prefix" | "Exact"
	ServiceName string `json:"serviceName"`
	ServicePort int32  `json:"servicePort"`
}

// ProbeTarget lists the probes kc-ctrl evaluates for one Pod container.
type ProbeTarget struct {
	PodID         string     `json:"podID"`
	PodIP         string     `json:"podIP"`
	ContainerName string     `json:"containerName"`
	Startup       *ProbeSpec `json:"startup,omitempty"`
	Readiness     *ProbeSpec `json:"readiness,omitempty"`
}

// ProbeSpec is a normalized Kubernetes probe.
type ProbeSpec struct {
	Type                string            `json:"type"` // "httpGet" | "tcpSocket" | "grpc"
	Host                string            `json:"host,omitempty"`
	Port                int32             `json:"port"`
	Path                string            `json:"path,omitempty"`
	Scheme              string            `json:"scheme,omitempty"` // "HTTP" | "HTTPS"
	HTTPHeaders         map[string]string `json:"httpHeaders,omitempty"`
	GRPCService         string            `json:"grpcService,omitempty"`
	InitialDelaySeconds int32             `json:"initialDelaySeconds"`
	PeriodSeconds       int32             `json:"periodSeconds"`
	TimeoutSeconds      int32             `json:"timeoutSeconds"`
	SuccessThreshold    int32             `json:"successThreshold"`
	FailureThreshold    int32             `json:"failureThreshold"`
}
