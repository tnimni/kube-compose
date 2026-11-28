// Package dns is kc-ctrl's embedded Service DNS server. It answers A, AAAA
// and SRV queries for <svc>, <svc>.<ns>, <svc>.<ns>.svc and
// <svc>.<ns>.svc.cluster.local (plus <pod>.<svc>.<ns>.svc.cluster.local for
// headless Services) and forwards everything else to upstream resolvers.
// Headless Services resolve only to ready Pod IPs.
package dns

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mdns "github.com/miekg/dns"

	"github.com/kube-compose/kube-compose/internal/ctrl/backend"
	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

// DefaultDomain is the cluster DNS domain.
const DefaultDomain = "cluster.local"

// DefaultResolvConf is where upstream resolvers are discovered when the
// config lists none.
const DefaultResolvConf = "/etc/resolv.conf"

// defaultTTL is short so that readiness changes propagate quickly.
const defaultTTL = 5

// Options configure a Server.
type Options struct {
	// Ready filters headless Service endpoints; nil treats all as ready.
	Ready backend.ReadyFunc
	// Domain is the cluster domain; "" means DefaultDomain.
	Domain string
	// ResolvConf is read when Config.UpstreamDNS is empty; "" means
	// DefaultResolvConf.
	ResolvConf string
	// SelfAddrs returns kc-ctrl's own addresses, which are never used as
	// upstreams. nil uses the addresses of all local interfaces.
	SelfAddrs func() []netip.Addr
	// ForwardTimeout bounds one upstream exchange; 0 means 2s.
	ForwardTimeout time.Duration
	// Logger receives operational messages; nil discards.
	Logger *slog.Logger
}

type view struct {
	idx       *backend.Index
	namespace string
	upstreams []string
}

// Server is a UDP+TCP DNS server whose records are swapped atomically on
// Update; in-flight queries keep using the view they started with.
type Server struct {
	opts   Options
	domain string // lower-case, no trailing dot
	view   atomic.Pointer[view]

	mu      sync.Mutex
	servers []*mdns.Server
}

// NewServer returns a Server with an empty view.
func NewServer(opts Options) *Server {
	if opts.Ready == nil {
		opts.Ready = backend.AlwaysReady
	}
	if opts.Domain == "" {
		opts.Domain = DefaultDomain
	}
	if opts.ResolvConf == "" {
		opts.ResolvConf = DefaultResolvConf
	}
	if opts.SelfAddrs == nil {
		opts.SelfAddrs = LocalAddrs
	}
	if opts.ForwardTimeout <= 0 {
		opts.ForwardTimeout = 2 * time.Second
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	s := &Server{opts: opts, domain: strings.ToLower(strings.TrimSuffix(opts.Domain, "."))}
	s.view.Store(&view{idx: backend.NewIndex(nil, "")})
	return s
}

// Update atomically replaces the served records and upstreams.
func (s *Server) Update(cfg *ctrlv1.Config) {
	ns := cfg.Namespace
	if ns == "" {
		ns = "default"
	}
	upstreams := cfg.UpstreamDNS
	if len(upstreams) == 0 {
		upstreams = s.discoverUpstreams()
	}
	self := s.opts.SelfAddrs()
	for _, svc := range cfg.Services {
		if ip, err := netip.ParseAddr(svc.ClusterIP); err == nil {
			self = append(self, ip)
		}
	}
	filtered := FilterUpstreams(upstreams, self)
	if len(upstreams) > 0 && len(filtered) == 0 {
		s.opts.Logger.Warn("all upstream DNS servers were loopback or self addresses; external names will not resolve",
			"upstreams", upstreams)
	}
	s.view.Store(&view{idx: backend.NewIndex(cfg.Services, ns), namespace: ns, upstreams: filtered})
}

// Upstreams returns the upstream resolvers currently in use.
func (s *Server) Upstreams() []string {
	return append([]string(nil), s.view.Load().upstreams...)
}

func (s *Server) discoverUpstreams() []string {
	cc, err := mdns.ClientConfigFromFile(s.opts.ResolvConf)
	if err != nil {
		s.opts.Logger.Warn("cannot read resolv.conf", "path", s.opts.ResolvConf, "err", err)
		return nil
	}
	out := make([]string, 0, len(cc.Servers))
	for _, srv := range cc.Servers {
		out = append(out, net.JoinHostPort(srv, cc.Port))
	}
	return out
}

// Serve listens on addr for both UDP and TCP and serves until Close. It
// returns the bound UDP address (useful with port 0) once both listeners
// are up.
func (s *Server) Serve(addr string) (net.Addr, error) {
	var lc net.ListenConfig
	pc, err := lc.ListenPacket(context.Background(), "udp", addr)
	if err != nil {
		return nil, fmt.Errorf("dns: listen udp %s: %w", addr, err)
	}
	// Bind TCP to the same port as UDP when an ephemeral port was asked for.
	tcpAddr := pc.LocalAddr().String()
	ln, err := lc.Listen(context.Background(), "tcp", tcpAddr)
	if err != nil {
		_ = pc.Close()
		return nil, fmt.Errorf("dns: listen tcp %s: %w", tcpAddr, err)
	}
	return pc.LocalAddr(), s.ServeListeners(pc, ln)
}

// ServeListeners serves on already-bound listeners until Close.
func (s *Server) ServeListeners(pc net.PacketConn, ln net.Listener) error {
	udp := &mdns.Server{PacketConn: pc, Handler: s}
	tcp := &mdns.Server{Listener: ln, Handler: s}
	var wg sync.WaitGroup
	wg.Add(2)
	udp.NotifyStartedFunc = wg.Done
	tcp.NotifyStartedFunc = wg.Done
	s.mu.Lock()
	s.servers = append(s.servers, udp, tcp)
	s.mu.Unlock()
	for _, srv := range []*mdns.Server{udp, tcp} {
		go func() {
			if err := srv.ActivateAndServe(); err != nil {
				s.opts.Logger.Error("dns server stopped", "err", err)
			}
		}()
	}
	wg.Wait()
	return nil
}

// Close stops all listeners.
func (s *Server) Close() error {
	s.mu.Lock()
	servers := s.servers
	s.servers = nil
	s.mu.Unlock()
	var errs []error
	for _, srv := range servers {
		if err := srv.Shutdown(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ServeDNS implements mdns.Handler.
func (s *Server) ServeDNS(w mdns.ResponseWriter, r *mdns.Msg) {
	if len(r.Question) != 1 || r.Opcode != mdns.OpcodeQuery {
		m := new(mdns.Msg)
		m.SetRcode(r, mdns.RcodeFormatError)
		_ = w.WriteMsg(m)
		return
	}
	v := s.view.Load()
	if m, ok := s.answer(v, r); ok {
		_ = w.WriteMsg(m)
		return
	}
	network := "udp"
	if _, isTCP := w.RemoteAddr().(*net.TCPAddr); isTCP {
		network = "tcp"
	}
	_ = w.WriteMsg(s.forward(v, r, network))
}

func (s *Server) forward(v *view, r *mdns.Msg, network string) *mdns.Msg {
	c := &mdns.Client{Net: network, Timeout: s.opts.ForwardTimeout}
	for _, up := range v.upstreams {
		ctx, cancel := context.WithTimeout(context.Background(), s.opts.ForwardTimeout)
		resp, _, err := c.ExchangeContext(ctx, r, up)
		cancel()
		if err == nil && resp != nil {
			resp.Id = r.Id
			return resp
		}
		s.opts.Logger.Debug("upstream DNS exchange failed", "upstream", up, "err", err)
	}
	m := new(mdns.Msg)
	m.SetRcode(r, mdns.RcodeServerFailure)
	return m
}

// answer resolves cluster names. ok is false when the query must be
// forwarded.
func (s *Server) answer(v *view, r *mdns.Msg) (*mdns.Msg, bool) {
	q := r.Question[0]
	if q.Qclass != mdns.ClassINET && q.Qclass != mdns.ClassANY {
		return nil, false
	}
	name := strings.ToLower(strings.TrimSuffix(q.Name, "."))
	labels := mdns.SplitDomainName(name)
	var rel []string
	inZone := false
	switch {
	case name == s.domain || strings.HasSuffix(name, "."+s.domain):
		inZone = true
		rel = labels[:len(labels)-len(mdns.SplitDomainName(s.domain))]
		if len(rel) == 0 || rel[len(rel)-1] != "svc" {
			if len(rel) == 0 {
				return s.reply(r, mdns.RcodeSuccess, nil, nil), true
			}
			return s.reply(r, mdns.RcodeNameError, nil, nil), true
		}
		rel = rel[:len(rel)-1]
		if len(rel) == 0 {
			return s.reply(r, mdns.RcodeSuccess, nil, nil), true
		}
	case len(labels) == 3 && labels[2] == "svc" && v.idx.HasNamespace(labels[1]):
		rel = labels[:2]
	case len(labels) == 2 && v.idx.HasNamespace(labels[1]):
		rel = labels
	case len(labels) == 1:
		rel = []string{labels[0], v.namespace}
	default:
		return nil, false
	}

	m, found := s.resolve(v, r, q, rel)
	if found || inZone {
		return m, true
	}
	return nil, false // short names that are not Services go upstream
}

// resolve answers rel = [svc ns], [host svc ns], [_port _proto svc ns] or
// [_port _proto svc ns] relative to <domain>.svc.
func (s *Server) resolve(v *view, r *mdns.Msg, q mdns.Question, rel []string) (*mdns.Msg, bool) {
	nx := s.reply(r, mdns.RcodeNameError, nil, nil)
	switch len(rel) {
	case 2:
		svc, ok := v.idx.Lookup(backend.Key{Namespace: rel[1], Name: rel[0]})
		if !ok {
			return nx, false
		}
		return s.serviceRecords(r, q, svc), true
	case 3:
		svc, ok := v.idx.Lookup(backend.Key{Namespace: rel[2], Name: rel[1]})
		if !ok || !svc.Headless {
			return nx, false
		}
		var ips []netip.Addr
		for _, ep := range svc.ReadyEndpoints(s.opts.Ready) {
			if strings.EqualFold(ep.PodName, rel[0]) {
				ips = append(ips, netip.MustParseAddr(ep.PodIP).Unmap())
			}
		}
		if len(ips) == 0 {
			return nx, true
		}
		return s.reply(r, mdns.RcodeSuccess, addrRecords(q, ips), nil), true
	case 4:
		if !strings.HasPrefix(rel[0], "_") || !strings.HasPrefix(rel[1], "_") {
			return nx, false
		}
		svc, ok := v.idx.Lookup(backend.Key{Namespace: rel[3], Name: rel[2]})
		if !ok {
			return nx, false
		}
		ports := matchPorts(svc, rel[0][1:], rel[1][1:])
		if len(ports) == 0 {
			return nx, true
		}
		if q.Qtype != mdns.TypeSRV && q.Qtype != mdns.TypeANY {
			return s.reply(r, mdns.RcodeSuccess, nil, nil), true
		}
		ans, extra := s.srvRecords(q.Name, svc, ports)
		return s.reply(r, mdns.RcodeSuccess, ans, extra), true
	default:
		return nx, false
	}
}

func matchPorts(svc *backend.Service, name, proto string) []ctrlv1.ServicePort {
	var out []ctrlv1.ServicePort
	for _, p := range svc.Ports {
		if strings.EqualFold(p.Name, name) && strings.EqualFold(backend.NormalizeProtocol(p.Protocol), proto) {
			out = append(out, p)
		}
	}
	return out
}

func (s *Server) serviceRecords(r *mdns.Msg, q mdns.Question, svc *backend.Service) *mdns.Msg {
	switch q.Qtype {
	case mdns.TypeSRV:
		ans, extra := s.srvRecords(q.Name, svc, svc.Ports)
		return s.reply(r, mdns.RcodeSuccess, ans, extra)
	case mdns.TypeA, mdns.TypeAAAA, mdns.TypeANY:
	default:
		return s.reply(r, mdns.RcodeSuccess, nil, nil)
	}
	var ips []netip.Addr
	if svc.Headless {
		for _, ep := range svc.ReadyEndpoints(s.opts.Ready) {
			ips = append(ips, netip.MustParseAddr(ep.PodIP).Unmap())
		}
	} else {
		ips = []netip.Addr{svc.ClusterIP}
	}
	return s.reply(r, mdns.RcodeSuccess, addrRecords(q, ips), nil)
}

func (s *Server) fqdn(parts ...string) string {
	return strings.Join(parts, ".") + ".svc." + s.domain + "."
}

// srvRecords builds SRV answers. ClusterIP Services point at the Service
// name and Service port; headless Services list each ready Pod hostname
// with the target port, plus glue address records.
func (s *Server) srvRecords(qname string, svc *backend.Service, ports []ctrlv1.ServicePort) (ans, extra []mdns.RR) {
	hdr := mdns.RR_Header{Name: qname, Rrtype: mdns.TypeSRV, Class: mdns.ClassINET, Ttl: defaultTTL}
	for _, p := range ports {
		if !svc.Headless {
			ans = append(ans, &mdns.SRV{Hdr: hdr, Priority: 0, Weight: 100, Port: uint16(p.Port), //nolint:gosec // ports are 16-bit
				Target: s.fqdn(svc.Key.Name, svc.Key.Namespace)})
			continue
		}
		port := p.TargetPort
		if port == 0 {
			port = p.Port
		}
		for _, ep := range svc.ReadyEndpoints(s.opts.Ready) {
			host := ep.PodName
			if host == "" {
				host = strings.ReplaceAll(ep.PodIP, ".", "-")
				host = strings.ReplaceAll(host, ":", "-")
			}
			target := s.fqdn(strings.ToLower(host), svc.Key.Name, svc.Key.Namespace)
			ans = append(ans, &mdns.SRV{Hdr: hdr, Priority: 0, Weight: 100, Port: uint16(port), Target: target}) //nolint:gosec // ports are 16-bit
			ip := netip.MustParseAddr(ep.PodIP).Unmap()
			extra = append(extra, addrRR(target, ip))
		}
	}
	if !svc.Headless && len(ans) > 0 {
		extra = append(extra, addrRR(s.fqdn(svc.Key.Name, svc.Key.Namespace), svc.ClusterIP))
	}
	return ans, extra
}

func addrRecords(q mdns.Question, ips []netip.Addr) []mdns.RR {
	var out []mdns.RR
	for _, ip := range ips {
		if (ip.Is4() && (q.Qtype == mdns.TypeA || q.Qtype == mdns.TypeANY)) ||
			(ip.Is6() && (q.Qtype == mdns.TypeAAAA || q.Qtype == mdns.TypeANY)) {
			out = append(out, addrRR(q.Name, ip))
		}
	}
	return out
}

func addrRR(name string, ip netip.Addr) mdns.RR {
	if ip.Is4() {
		return &mdns.A{Hdr: mdns.RR_Header{Name: name, Rrtype: mdns.TypeA, Class: mdns.ClassINET, Ttl: defaultTTL}, A: ip.AsSlice()}
	}
	return &mdns.AAAA{Hdr: mdns.RR_Header{Name: name, Rrtype: mdns.TypeAAAA, Class: mdns.ClassINET, Ttl: defaultTTL}, AAAA: ip.AsSlice()}
}

func (s *Server) reply(r *mdns.Msg, rcode int, ans, extra []mdns.RR) *mdns.Msg {
	m := new(mdns.Msg)
	m.SetRcode(r, rcode)
	m.Authoritative = true
	m.RecursionAvailable = true
	m.Answer = ans
	m.Extra = extra
	if len(ans) == 0 {
		zone := s.domain + "."
		m.Ns = []mdns.RR{&mdns.SOA{
			Hdr:     mdns.RR_Header{Name: zone, Rrtype: mdns.TypeSOA, Class: mdns.ClassINET, Ttl: defaultTTL},
			Ns:      "ns.dns." + zone,
			Mbox:    "hostmaster." + zone,
			Serial:  1,
			Refresh: 7200, Retry: 1800, Expire: 86400, Minttl: defaultTTL,
		}}
	}
	return m
}

// dockerResolver is Docker's embedded DNS. Though a loopback address, the
// Docker daemon serves it inside kc-ctrl's network namespace and forwards
// to the host's resolvers, so queries cannot loop back to kc-ctrl.
var dockerResolver = netip.MustParseAddr("127.0.0.11")

// FilterUpstreams normalizes resolver addresses to host:port (default port
// 53) and drops loopback (except Docker's resolver), unspecified,
// unparseable and self
// addresses, so kc-ctrl never forwards to itself. Order is preserved and
// duplicates removed.
func FilterUpstreams(servers []string, self []netip.Addr) []string {
	selfSet := make(map[netip.Addr]struct{}, len(self))
	for _, a := range self {
		selfSet[a.Unmap()] = struct{}{}
	}
	seen := map[string]struct{}{}
	var out []string
	for _, srv := range servers {
		host, port := strings.TrimSpace(srv), "53"
		if h, p, err := net.SplitHostPort(host); err == nil {
			host, port = h, p
		}
		host = strings.Trim(host, "[]")
		zone := ""
		if i := strings.IndexByte(host, '%'); i >= 0 {
			host, zone = host[:i], host[i:]
		}
		ip, err := netip.ParseAddr(host)
		if err != nil {
			continue
		}
		ip = ip.Unmap()
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			continue
		}
		if ip.IsUnspecified() || (ip.IsLoopback() && ip != dockerResolver) {
			continue
		}
		if _, isSelf := selfSet[ip]; isSelf {
			continue
		}
		addr := net.JoinHostPort(ip.String()+zone, port)
		if _, dup := seen[addr]; dup {
			continue
		}
		seen[addr] = struct{}{}
		out = append(out, addr)
	}
	return out
}

// LocalAddrs returns the IP addresses of all local interfaces.
func LocalAddrs() []netip.Addr {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	out := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		if pfx, err := netip.ParsePrefix(a.String()); err == nil {
			out = append(out, pfx.Addr().Unmap())
		}
	}
	return out
}
