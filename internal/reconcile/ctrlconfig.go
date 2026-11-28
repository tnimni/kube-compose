package reconcile

import (
	"fmt"
	"net/netip"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/kube-compose/kube-compose/internal/k8s"
	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

// RunningPod is a started Pod instance with its runtime ID and IP.
type RunningPod struct {
	Instance *PodInstance
	ID       string
	IP       string
	// Pending Pods are probed by kc-ctrl but are not Service endpoints
	// yet (rollout surge Pods awaiting readiness).
	Pending bool
}

// CtrlInput is everything needed to render kc-ctrl's configuration.
type CtrlInput struct {
	Generation int64
	Release    *k8s.Release
	VIPs       map[string]netip.Addr // "namespace/name" -> ClusterIP
	Pods       []RunningPod
	AdminAddr  string
	Warn       func(msg string, args ...any)
}

func (in *CtrlInput) warn(msg string, args ...any) {
	if in.Warn != nil {
		in.Warn(msg, args...)
	}
}

// ServiceKey is the VIP allocation key of a Service.
func ServiceKey(namespace, name string) string { return namespace + "/" + name }

// ServiceKeys returns the VIP allocation keys of a release's
// non-headless Services.
func ServiceKeys(rel *k8s.Release) []string {
	var out []string
	for _, o := range rel.Objects {
		if svc, ok := o.Obj.(*corev1.Service); ok && !IsHeadless(svc) {
			out = append(out, ServiceKey(o.Namespace, o.Name))
		}
	}
	return out
}

// IsHeadless reports whether a Service has clusterIP: None.
func IsHeadless(svc *corev1.Service) bool { return svc.Spec.ClusterIP == corev1.ClusterIPNone }

// BuildCtrlConfig renders the kc-ctrl config: Services with their VIPs
// and endpoints, Ingress rules and startup/readiness probe targets.
func BuildCtrlConfig(in *CtrlInput) *ctrlv1.Config {
	rel := in.Release
	cfg := &ctrlv1.Config{
		Generation: in.Generation,
		Release:    rel.Name,
		Namespace:  rel.Namespace,
		AdminAddr:  in.AdminAddr,
		Services:   []ctrlv1.ServiceConfig{},
		Ingresses:  []ctrlv1.IngressConfig{},
		Probes:     []ctrlv1.ProbeTarget{},
	}
	for _, o := range rel.Objects {
		svc, ok := o.Obj.(*corev1.Service)
		if !ok {
			continue
		}
		sc := ctrlv1.ServiceConfig{Name: o.Name, Namespace: o.Namespace, Ports: []ctrlv1.ServicePort{}, Endpoints: []ctrlv1.Endpoint{}}
		if IsHeadless(svc) {
			sc.ClusterIP = corev1.ClusterIPNone
		} else if ip, ok := in.VIPs[ServiceKey(o.Namespace, o.Name)]; ok {
			sc.ClusterIP = ip.String()
		}
		var selected []RunningPod
		for _, p := range in.Pods {
			if k8s.SelectsWorkload(svc, o.Namespace, p.Instance.Workload) {
				selected = append(selected, p)
			}
		}
		for _, sp := range svc.Spec.Ports {
			port := ctrlv1.ServicePort{Name: sp.Name, Protocol: protocol(sp.Protocol), Port: sp.Port, NodePort: sp.NodePort}
			port.TargetPort = sp.Port
			if sp.TargetPort.Type == intstr.Int && sp.TargetPort.IntVal != 0 {
				port.TargetPort = sp.TargetPort.IntVal
			} else if sp.TargetPort.Type == intstr.String && sp.TargetPort.StrVal != "" {
				n, err := namedTargetPort(selected, rel, o, sp.TargetPort.StrVal)
				if err != nil {
					in.warn("cannot resolve Service targetPort", "service", o.Key(), "port", sp.Name, "err", err.Error())
					continue
				}
				port.TargetPort = n
			}
			sc.Ports = append(sc.Ports, port)
		}
		for _, p := range selected {
			if p.IP == "" || p.Pending {
				continue
			}
			sc.Endpoints = append(sc.Endpoints, ctrlv1.Endpoint{PodID: p.ID, PodIP: p.IP, PodName: p.Instance.PodName})
		}
		sort.Slice(sc.Endpoints, func(i, j int) bool { return sc.Endpoints[i].PodName < sc.Endpoints[j].PodName })
		cfg.Services = append(cfg.Services, sc)
	}
	for _, o := range rel.Objects {
		ing, ok := o.Obj.(*networkingv1.Ingress)
		if !ok {
			continue
		}
		cfg.Ingresses = append(cfg.Ingresses, ingressConfig(in, rel, o, ing))
	}
	for _, p := range in.Pods {
		if p.IP == "" {
			continue
		}
		for i := range p.Instance.Template.Spec.Containers {
			c := &p.Instance.Template.Spec.Containers[i]
			t := ctrlv1.ProbeTarget{PodID: p.ID, PodIP: p.IP, ContainerName: c.Name}
			var err error
			if c.StartupProbe != nil {
				if t.Startup, err = probeSpec(c, c.StartupProbe); err != nil {
					in.warn("startupProbe not evaluated", "pod", p.Instance.PodName, "container", c.Name, "reason", err.Error())
				}
			}
			if c.ReadinessProbe != nil {
				if t.Readiness, err = probeSpec(c, c.ReadinessProbe); err != nil {
					in.warn("readinessProbe not evaluated", "pod", p.Instance.PodName, "container", c.Name, "reason", err.Error())
				}
			}
			if t.Startup != nil || t.Readiness != nil {
				cfg.Probes = append(cfg.Probes, t)
			}
		}
	}
	return cfg
}

func namedTargetPort(selected []RunningPod, rel *k8s.Release, svcObj *k8s.Object, name string) (int32, error) {
	tpls := []*corev1.PodTemplateSpec{}
	for _, p := range selected {
		tpls = append(tpls, p.Instance.Template)
	}
	if len(tpls) == 0 {
		svc := svcObj.Obj.(*corev1.Service)
		for _, w := range rel.Objects {
			if IsPodWorkload(w) && k8s.SelectsWorkload(svc, svcObj.Namespace, w) {
				tpls = append(tpls, k8s.PodTemplate(w))
			}
		}
	}
	for _, t := range tpls {
		for i := range t.Spec.Containers {
			if n, err := containerPort(&t.Spec.Containers[i], intstr.FromString(name)); err == nil {
				return n, nil
			}
		}
	}
	return 0, fmt.Errorf("no selected container declares port %q", name)
}

func ingressConfig(in *CtrlInput, rel *k8s.Release, o *k8s.Object, ing *networkingv1.Ingress) ctrlv1.IngressConfig {
	ic := ctrlv1.IngressConfig{Name: o.Name, Namespace: o.Namespace, Rules: []ctrlv1.IngressRule{}}
	if len(ing.Spec.TLS) > 0 {
		ic.TLSEnabled = true
		ic.TLSMode = "selfsigned"
	}
	add := func(host string, path networkingv1.HTTPIngressPath) {
		b := path.Backend.Service
		if b == nil {
			in.warn("Ingress backend without a Service is not supported", "ingress", o.Key())
			return
		}
		port := b.Port.Number
		if port == 0 && b.Port.Name != "" {
			if s := rel.Lookup("Service", o.Namespace, b.Name); s != nil {
				if svc, ok := s.Obj.(*corev1.Service); ok {
					for _, sp := range svc.Spec.Ports {
						if sp.Name == b.Port.Name {
							port = sp.Port
						}
					}
				}
			}
		}
		pt := "Prefix"
		if path.PathType != nil {
			pt = string(*path.PathType)
		}
		p := path.Path
		if p == "" {
			p = "/"
		}
		ic.Rules = append(ic.Rules, ctrlv1.IngressRule{Host: host, Path: p, PathType: pt, ServiceName: b.Name, ServicePort: port})
	}
	if db := ing.Spec.DefaultBackend; db != nil {
		add("", networkingv1.HTTPIngressPath{Path: "/", Backend: *db})
	}
	for _, r := range ing.Spec.Rules {
		if r.HTTP == nil {
			continue
		}
		for _, p := range r.HTTP.Paths {
			add(r.Host, p)
		}
	}
	return ic
}

// probeSpec converts a startup or readiness probe for kc-ctrl.
func probeSpec(c *corev1.Container, p *corev1.Probe) (*ctrlv1.ProbeSpec, error) {
	ps := &ctrlv1.ProbeSpec{
		InitialDelaySeconds: p.InitialDelaySeconds,
		PeriodSeconds:       p.PeriodSeconds,
		TimeoutSeconds:      p.TimeoutSeconds,
		SuccessThreshold:    p.SuccessThreshold,
		FailureThreshold:    p.FailureThreshold,
	}
	if ps.PeriodSeconds <= 0 {
		ps.PeriodSeconds = 10
	}
	if ps.TimeoutSeconds <= 0 {
		ps.TimeoutSeconds = 1
	}
	if ps.SuccessThreshold <= 0 {
		ps.SuccessThreshold = 1
	}
	if ps.FailureThreshold <= 0 {
		ps.FailureThreshold = 3
	}
	var err error
	switch {
	case p.HTTPGet != nil:
		ps.Type = "httpGet"
		if ps.Port, err = containerPort(c, p.HTTPGet.Port); err != nil {
			return nil, err
		}
		ps.Host, ps.Path = p.HTTPGet.Host, p.HTTPGet.Path
		ps.Scheme = strings.ToUpper(string(p.HTTPGet.Scheme))
		if ps.Scheme == "" {
			ps.Scheme = "HTTP"
		}
		if len(p.HTTPGet.HTTPHeaders) > 0 {
			ps.HTTPHeaders = map[string]string{}
			for _, h := range p.HTTPGet.HTTPHeaders {
				ps.HTTPHeaders[h.Name] = h.Value
			}
		}
	case p.TCPSocket != nil:
		ps.Type = "tcpSocket"
		if ps.Port, err = containerPort(c, p.TCPSocket.Port); err != nil {
			return nil, err
		}
		ps.Host = p.TCPSocket.Host
	case p.GRPC != nil:
		ps.Type = "grpc"
		ps.Port = p.GRPC.Port
		if p.GRPC.Service != nil {
			ps.GRPCService = *p.GRPC.Service
		}
	default:
		return nil, fmt.Errorf("exec probes are not evaluated by kc-ctrl (the Pod counts as ready)")
	}
	return ps, nil
}
