// Package backend holds the Service model shared by kc-ctrl's DNS server,
// L4 proxy and Ingress proxy: an immutable index of Services built from one
// config generation, readiness-filtered endpoint selection and round-robin
// balancing.
package backend

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"

	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

// HeadlessClusterIP is the ClusterIP value of a headless Service.
const HeadlessClusterIP = "None"

// ReadyFunc reports whether the Pod with the given ID may receive traffic.
type ReadyFunc func(podID string) bool

// AlwaysReady is a ReadyFunc that treats every Pod as ready.
func AlwaysReady(string) bool { return true }

// DialFunc dials a backend address. It matches net.Dialer.DialContext.
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// DefaultDial dials with a zero net.Dialer.
func DefaultDial(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

// Key identifies a Service by namespace and name.
type Key struct {
	Namespace string
	Name      string
}

// String returns "namespace/name".
func (k Key) String() string { return k.Namespace + "/" + k.Name }

// Service is one Service of a config generation.
type Service struct {
	Key       Key
	ClusterIP netip.Addr // invalid for headless Services
	Headless  bool
	Ports     []ctrlv1.ServicePort
	Endpoints []ctrlv1.Endpoint
}

// Port returns the Service port with the given port number and protocol
// (case-insensitive, "" matches TCP).
func (s *Service) Port(port int32, protocol string) (ctrlv1.ServicePort, bool) {
	proto := NormalizeProtocol(protocol)
	for _, p := range s.Ports {
		if p.Port == port && NormalizeProtocol(p.Protocol) == proto {
			return p, true
		}
	}
	return ctrlv1.ServicePort{}, false
}

// ReadyEndpoints returns the endpoints whose Pods are ready, in config order.
// Endpoints without a valid Pod IP are skipped.
func (s *Service) ReadyEndpoints(ready ReadyFunc) []ctrlv1.Endpoint {
	out := make([]ctrlv1.Endpoint, 0, len(s.Endpoints))
	for _, ep := range s.Endpoints {
		if _, err := netip.ParseAddr(ep.PodIP); err != nil {
			continue
		}
		if ready(ep.PodID) {
			out = append(out, ep)
		}
	}
	return out
}

// Index is an immutable lookup table over the Services of one config.
type Index struct {
	services   map[Key]*Service
	namespaces map[string]struct{}
}

// NewIndex builds an Index. Services with an empty namespace inherit
// defaultNamespace. Unparseable ClusterIPs are treated as headless so that
// DNS still serves their endpoints.
func NewIndex(services []ctrlv1.ServiceConfig, defaultNamespace string) *Index {
	idx := &Index{services: map[Key]*Service{}, namespaces: map[string]struct{}{}}
	for i := range services {
		sc := &services[i]
		ns := sc.Namespace
		if ns == "" {
			ns = defaultNamespace
		}
		svc := &Service{
			Key:       Key{Namespace: ns, Name: sc.Name},
			Ports:     sc.Ports,
			Endpoints: sc.Endpoints,
		}
		if ip, err := netip.ParseAddr(sc.ClusterIP); err == nil && sc.ClusterIP != HeadlessClusterIP {
			svc.ClusterIP = ip.Unmap()
		} else {
			svc.Headless = true
		}
		idx.services[svc.Key] = svc
		idx.namespaces[ns] = struct{}{}
	}
	return idx
}

// Lookup returns the Service with the given key.
func (idx *Index) Lookup(k Key) (*Service, bool) {
	if idx == nil {
		return nil, false
	}
	s, ok := idx.services[k]
	return s, ok
}

// HasNamespace reports whether any Service lives in ns.
func (idx *Index) HasNamespace(ns string) bool {
	if idx == nil {
		return false
	}
	_, ok := idx.namespaces[ns]
	return ok
}

// Services returns all Services in unspecified order.
func (idx *Index) Services() []*Service {
	if idx == nil {
		return nil
	}
	out := make([]*Service, 0, len(idx.services))
	for _, s := range idx.services {
		out = append(out, s)
	}
	return out
}

// NormalizeProtocol upper-cases a protocol and defaults "" to TCP.
func NormalizeProtocol(p string) string {
	if p == "" {
		return "TCP"
	}
	return strings.ToUpper(p)
}

// Network maps a Service protocol to a Go network name ("tcp" or "udp").
func Network(protocol string) string {
	if NormalizeProtocol(protocol) == "UDP" {
		return "udp"
	}
	return "tcp"
}

// Target is one dialable backend.
type Target struct {
	PodID string
	Addr  string // host:port
}

// RoundRobin rotates over a changing candidate list. It is safe for
// concurrent use; the zero value is ready to use.
type RoundRobin struct {
	next atomic.Uint64
}

// Order returns the ready endpoints of svc as Targets on targetPort, rotated
// so that successive calls start at successive endpoints. Callers try the
// targets in order, falling back on dial errors, and call Skip after each
// failed attempt so a dead endpoint's share is spread evenly over the rest.
func (rr *RoundRobin) Order(svc *Service, targetPort int32, ready ReadyFunc) []Target {
	eps := svc.ReadyEndpoints(ready)
	if len(eps) == 0 {
		return nil
	}
	start := int((rr.next.Add(1) - 1) % uint64(len(eps))) //nolint:gosec // modulo bounds it by len
	out := make([]Target, 0, len(eps))
	port := strconv.Itoa(int(targetPort))
	for i := range eps {
		ep := eps[(start+i)%len(eps)]
		out = append(out, Target{PodID: ep.PodID, Addr: net.JoinHostPort(ep.PodIP, port)})
	}
	return out
}

// Skip advances the rotation by one slot. Callers invoke it after a failed
// attempt so that the endpoint they failed over to does not also receive
// its own next turn, which would double its share.
func (rr *RoundRobin) Skip() { rr.next.Add(1) }
