package dns

import (
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"sync/atomic"
	"testing"

	mdns "github.com/miekg/dns"

	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

func testConfig(upstream string) *ctrlv1.Config {
	return &ctrlv1.Config{
		Generation: 1, Release: "r", Namespace: "default",
		UpstreamDNS: []string{"127.0.0.1", "::1", upstream},
		Services: []ctrlv1.ServiceConfig{
			{Name: "web", Namespace: "default", ClusterIP: "10.96.0.10",
				Ports: []ctrlv1.ServicePort{{Name: "http", Protocol: "TCP", Port: 80, TargetPort: 8080}}},
			{Name: "web6", Namespace: "default", ClusterIP: "fd00::10",
				Ports: []ctrlv1.ServicePort{{Protocol: "TCP", Port: 80, TargetPort: 8080}}},
			{Name: "db", Namespace: "data", ClusterIP: "None",
				Ports: []ctrlv1.ServicePort{{Name: "pg", Protocol: "TCP", Port: 5432, TargetPort: 5432}},
				Endpoints: []ctrlv1.Endpoint{
					{PodID: "db-0", PodIP: "10.89.0.20", PodName: "db-0"},
					{PodID: "db-1", PodIP: "10.89.0.21", PodName: "db-1"},
				}},
		},
	}
}

// fakeUpstream answers every A query with 198.51.100.7.
func fakeUpstream(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := &mdns.Server{Addr: "127.0.0.1:0", Net: "udp", Handler: mdns.HandlerFunc(func(w mdns.ResponseWriter, r *mdns.Msg) {
		hits.Add(1)
		m := new(mdns.Msg)
		m.SetReply(r)
		m.Answer = []mdns.RR{addrRR(r.Question[0].Name, netip.MustParseAddr("198.51.100.7"))}
		_ = w.WriteMsg(m)
	})}
	started := make(chan struct{})
	srv.NotifyStartedFunc = func() { close(started) }
	go func() { _ = srv.ListenAndServe() }()
	<-started
	t.Cleanup(func() { _ = srv.Shutdown() })
	return srv.PacketConn.LocalAddr().String(), &hits
}

// startServer serves cfg. Upstream filtering always strips loopback, so the
// loopback fake upstream (cfg.UpstreamDNS[2]) is injected into the view
// after Update; TestFilterUpstreams covers the filtering itself.
func startServer(t *testing.T, ready func(string) bool, cfg *ctrlv1.Config) (*Server, string) {
	t.Helper()
	s := NewServer(Options{Ready: ready, SelfAddrs: func() []netip.Addr { return nil }})
	s.Update(cfg)
	if got := s.Upstreams(); len(got) != 0 {
		t.Fatalf("loopback upstreams must be stripped, got %v", got)
	}
	injectUpstream(s, cfg.UpstreamDNS[len(cfg.UpstreamDNS)-1])
	addr, err := s.Serve("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, addr.String()
}

func injectUpstream(s *Server, up string) {
	v := *s.view.Load()
	v.upstreams = []string{up}
	s.view.Store(&v)
}

func query(t *testing.T, addr, name string, qtype uint16, network string) *mdns.Msg {
	t.Helper()
	c := &mdns.Client{Net: network}
	m := new(mdns.Msg)
	m.SetQuestion(mdns.Fqdn(name), qtype)
	r, _, err := c.Exchange(m, addr)
	if err != nil {
		t.Fatalf("query %s over %s: %v", name, network, err)
	}
	return r
}

func ips(m *mdns.Msg) []string {
	var out []string
	for _, rr := range m.Answer {
		switch v := rr.(type) {
		case *mdns.A:
			out = append(out, v.A.String())
		case *mdns.AAAA:
			out = append(out, v.AAAA.String())
		}
	}
	sort.Strings(out)
	return out
}

func TestServiceNames(t *testing.T) {
	up, _ := fakeUpstream(t)
	_, addr := startServer(t, nil, testConfig(up))
	for _, network := range []string{"udp", "tcp"} {
		for _, name := range []string{"web", "web.default", "web.default.svc", "web.default.svc.cluster.local", "WEB.Default.SVC.Cluster.Local."} {
			r := query(t, addr, name, mdns.TypeA, network)
			if r.Rcode != mdns.RcodeSuccess || !reflect.DeepEqual(ips(r), []string{"10.96.0.10"}) {
				t.Errorf("%s/%s: rcode=%d ips=%v", network, name, r.Rcode, ips(r))
			}
			if r.Answer[0].Header().Name != mdns.Fqdn(name) {
				t.Errorf("answer name %q must echo question %q", r.Answer[0].Header().Name, name)
			}
		}
	}
	if r := query(t, addr, "web6.default.svc.cluster.local", mdns.TypeAAAA, "udp"); !reflect.DeepEqual(ips(r), []string{"fd00::10"}) {
		t.Errorf("AAAA web6 = %v", ips(r))
	}
	if r := query(t, addr, "web6.default.svc.cluster.local", mdns.TypeA, "udp"); r.Rcode != mdns.RcodeSuccess || len(r.Answer) != 0 || len(r.Ns) != 1 {
		t.Errorf("A for an IPv6-only service must be NODATA with SOA: %v", r)
	}
	if r := query(t, addr, "nope.default.svc.cluster.local", mdns.TypeA, "udp"); r.Rcode != mdns.RcodeNameError || !r.Authoritative {
		t.Errorf("unknown service must be authoritative NXDOMAIN: %v", r)
	}
	if r := query(t, addr, "google.com.default.svc.cluster.local", mdns.TypeA, "udp"); r.Rcode != mdns.RcodeNameError {
		t.Errorf("search-path expansion must be NXDOMAIN: rcode=%d", r.Rcode)
	}
}

func TestHeadlessOnlyReadyPods(t *testing.T) {
	up, _ := fakeUpstream(t)
	var notReady atomic.Value
	notReady.Store("")
	ready := func(id string) bool { return id != notReady.Load().(string) } //nolint:forcetypeassert // test
	_, addr := startServer(t, ready, testConfig(up))

	r := query(t, addr, "db.data.svc.cluster.local", mdns.TypeA, "udp")
	if !reflect.DeepEqual(ips(r), []string{"10.89.0.20", "10.89.0.21"}) {
		t.Fatalf("headless A = %v", ips(r))
	}
	notReady.Store("db-1")
	r = query(t, addr, "db.data", mdns.TypeA, "udp")
	if !reflect.DeepEqual(ips(r), []string{"10.89.0.20"}) {
		t.Fatalf("headless must drop unready db-1, got %v", ips(r))
	}
	if r := query(t, addr, "db-0.db.data.svc.cluster.local", mdns.TypeA, "udp"); !reflect.DeepEqual(ips(r), []string{"10.89.0.20"}) {
		t.Fatalf("pod hostname record = %v", ips(r))
	}
	if r := query(t, addr, "db-1.db.data.svc.cluster.local", mdns.TypeA, "udp"); r.Rcode != mdns.RcodeNameError {
		t.Fatalf("unready pod hostname must be NXDOMAIN, rcode=%d", r.Rcode)
	}
}

func TestSRV(t *testing.T) {
	up, _ := fakeUpstream(t)
	_, addr := startServer(t, nil, testConfig(up))

	r := query(t, addr, "_http._tcp.web.default.svc.cluster.local", mdns.TypeSRV, "udp")
	if len(r.Answer) != 1 {
		t.Fatalf("SRV web: %v", r)
	}
	srv := r.Answer[0].(*mdns.SRV) //nolint:forcetypeassert // test
	if srv.Port != 80 || srv.Target != "web.default.svc.cluster.local." {
		t.Fatalf("SRV web = %v", srv)
	}
	r = query(t, addr, "_pg._tcp.db.data.svc.cluster.local", mdns.TypeSRV, "tcp")
	if len(r.Answer) != 2 || len(r.Extra) != 2 {
		t.Fatalf("SRV headless: %v", r)
	}
	targets := []string{r.Answer[0].(*mdns.SRV).Target, r.Answer[1].(*mdns.SRV).Target} //nolint:forcetypeassert // test
	sort.Strings(targets)
	if targets[0] != "db-0.db.data.svc.cluster.local." || r.Answer[0].(*mdns.SRV).Port != 5432 { //nolint:forcetypeassert // test
		t.Fatalf("SRV headless targets = %v", targets)
	}
	if r := query(t, addr, "_nope._tcp.web.default.svc.cluster.local", mdns.TypeSRV, "udp"); r.Rcode != mdns.RcodeNameError {
		t.Fatalf("unknown port name must be NXDOMAIN, rcode=%d", r.Rcode)
	}
}

func TestForwardingAndLoopStripping(t *testing.T) {
	up, hits := fakeUpstream(t)
	s, addr := startServer(t, nil, testConfig(up))
	r := query(t, addr, "example.com", mdns.TypeA, "udp")
	if !reflect.DeepEqual(ips(r), []string{"198.51.100.7"}) || hits.Load() != 1 {
		t.Fatalf("forwarded answer = %v (hits %d)", ips(r), hits.Load())
	}
	// A bare name that is not a Service is forwarded, not NXDOMAINed.
	if r := query(t, addr, "intranet", mdns.TypeA, "udp"); !reflect.DeepEqual(ips(r), []string{"198.51.100.7"}) {
		t.Fatalf("bare non-service name = %v", ips(r))
	}
	// Two labels whose second label is not a namespace go upstream too.
	if r := query(t, addr, "web.example", mdns.TypeA, "udp"); !reflect.DeepEqual(ips(r), []string{"198.51.100.7"}) {
		t.Fatalf("web.example = %v", ips(r))
	}

	cfg := testConfig("")
	cfg.UpstreamDNS = []string{"127.0.0.1"}
	s.Update(cfg)
	if r := query(t, addr, "example.com", mdns.TypeA, "udp"); r.Rcode != mdns.RcodeServerFailure {
		t.Fatalf("no usable upstream must SERVFAIL, rcode=%d", r.Rcode)
	}
	if r := query(t, addr, "web", mdns.TypeA, "udp"); !reflect.DeepEqual(ips(r), []string{"10.96.0.10"}) {
		t.Fatalf("cluster names still resolve without upstreams: %v", ips(r))
	}
}

func TestFilterUpstreams(t *testing.T) {
	self := []netip.Addr{netip.MustParseAddr("10.89.0.2")}
	in := []string{"127.0.0.1", "127.0.0.53:53", "::1", "[::1]:53", "0.0.0.0", "10.89.0.2", "10.89.0.1",
		"10.89.0.1:53", "1.1.1.1:5353", "[2606:4700::1111]:53", "fe80::1%eth0", "bogus", "8.8.8.8:99999", "127.0.0.11"}
	want := []string{"10.89.0.1:53", "1.1.1.1:5353", "[2606:4700::1111]:53", "[fe80::1%eth0]:53", "127.0.0.11:53"}
	if got := FilterUpstreams(in, self); !reflect.DeepEqual(got, want) {
		t.Fatalf("FilterUpstreams = %v, want %v", got, want)
	}
}

func TestResolvConfDiscoveryStripsSelf(t *testing.T) {
	dir := t.TempDir()
	rc := filepath.Join(dir, "resolv.conf")
	if err := os.WriteFile(rc, []byte("nameserver 127.0.0.53\nnameserver 127.0.0.11\nnameserver 10.89.0.2\nnameserver 10.89.0.1\nsearch default.svc.cluster.local\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := NewServer(Options{ResolvConf: rc, SelfAddrs: func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("10.89.0.2")} }})
	cfg := testConfig("")
	cfg.UpstreamDNS = nil
	s.Update(cfg)
	if got := s.Upstreams(); !reflect.DeepEqual(got, []string{"127.0.0.11:53", "10.89.0.1:53"}) {
		t.Fatalf("discovered upstreams = %v", got)
	}
}

func TestFormErr(t *testing.T) {
	up, _ := fakeUpstream(t)
	_, addr := startServer(t, nil, testConfig(up))
	m := new(mdns.Msg)
	m.Id = mdns.Id()
	r, _, err := new(mdns.Client).Exchange(m, addr)
	if err != nil {
		t.Fatal(err)
	}
	if r.Rcode != mdns.RcodeFormatError {
		t.Fatalf("empty question rcode = %d", r.Rcode)
	}
}
