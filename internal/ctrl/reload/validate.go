package reload

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"

	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

// Validate checks a config for values kc-ctrl cannot serve. All problems
// are reported together.
func Validate(cfg *ctrlv1.Config) error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if cfg.Generation < 0 {
		add("generation must be >= 0")
	}
	if cfg.AdminAddr != "" {
		if _, _, err := net.SplitHostPort(cfg.AdminAddr); err != nil {
			add("adminAddr %q: %v", cfg.AdminAddr, err)
		}
	}
	seen := map[string]bool{}
	for i, s := range cfg.Services {
		where := fmt.Sprintf("services[%d] %s/%s", i, s.Namespace, s.Name)
		if s.Name == "" {
			add("%s: name is required", where)
		}
		key := s.Namespace + "/" + s.Name
		if seen[key] {
			add("%s: duplicate service", where)
		}
		seen[key] = true
		if s.ClusterIP != "" && s.ClusterIP != "None" {
			if _, err := netip.ParseAddr(s.ClusterIP); err != nil {
				add("%s: clusterIP %q is not an IP or \"None\"", where, s.ClusterIP)
			}
		}
		for j, p := range s.Ports {
			switch strings.ToUpper(p.Protocol) {
			case "", "TCP", "UDP":
			default:
				add("%s: ports[%d]: unsupported protocol %q", where, j, p.Protocol)
			}
			if !validPort(p.Port) {
				add("%s: ports[%d]: port %d out of range", where, j, p.Port)
			}
			if p.TargetPort != 0 && !validPort(p.TargetPort) {
				add("%s: ports[%d]: targetPort %d out of range", where, j, p.TargetPort)
			}
		}
		for j, ep := range s.Endpoints {
			if _, err := netip.ParseAddr(ep.PodIP); err != nil && ep.PodIP != "" {
				add("%s: endpoints[%d]: podIP %q is not an IP", where, j, ep.PodIP)
			}
		}
	}
	for i, ing := range cfg.Ingresses {
		where := fmt.Sprintf("ingresses[%d] %s/%s", i, ing.Namespace, ing.Name)
		switch ing.TLSMode {
		case "", "selfsigned", "acme", "secret":
		default:
			add("%s: unsupported tlsMode %q", where, ing.TLSMode)
		}
		for j, r := range ing.Rules {
			switch r.PathType {
			case "", "Prefix", "Exact", "ImplementationSpecific":
			default:
				add("%s: rules[%d]: unsupported pathType %q", where, j, r.PathType)
			}
			if r.ServiceName == "" {
				add("%s: rules[%d]: serviceName is required", where, j)
			}
		}
	}
	for i, p := range cfg.Probes {
		where := fmt.Sprintf("probes[%d] %s/%s", i, p.PodID, p.ContainerName)
		if p.PodID == "" {
			add("%s: podID is required", where)
		}
		for _, np := range []struct {
			name string
			spec *ctrlv1.ProbeSpec
		}{{"startup", p.Startup}, {"readiness", p.Readiness}} {
			name, spec := np.name, np.spec
			if spec == nil {
				continue
			}
			switch spec.Type {
			case "httpGet", "tcpSocket", "grpc":
			default:
				add("%s: %s: unsupported type %q", where, name, spec.Type)
			}
			if !validPort(spec.Port) {
				add("%s: %s: port %d out of range", where, name, spec.Port)
			}
			if spec.Host == "" && p.PodIP == "" {
				add("%s: %s: podIP or host is required", where, name)
			}
		}
	}
	return errors.Join(errs...)
}

func validPort(p int32) bool { return p > 0 && p <= 65535 }
