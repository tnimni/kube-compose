package ctrl

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mdns "github.com/miekg/dns"

	"github.com/kube-compose/kube-compose/internal/ctrl/backend"
	"github.com/kube-compose/kube-compose/internal/ctrl/status"
	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

// probeUnit is one probe "second" in this test; periodSeconds is 1, so a
// probe interval is probeUnit.
const probeUnit = 100 * time.Millisecond

// mockPod is an HTTP backend with a switchable /readyz.
type mockPod struct {
	name  string
	addr  string
	ready atomic.Bool
}

func startPod(t *testing.T, name string) *mockPod {
	t.Helper()
	p := &mockPod{name: name}
	p.ready.Store(true)
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p.addr = ln.Addr().String()
	mux := http.NewServeMux()
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !p.ready.Load() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		d, _ := time.ParseDuration(r.URL.Query().Get("d"))
		time.Sleep(d)
		_, _ = io.WriteString(w, name)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, name)
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return p
}

// podNetwork routes fake Pod IPs (192.0.2.x:8080) to mock Pods, standing
// in for the project bridge network.
type podNetwork struct {
	mu   sync.Mutex
	pods map[string]string
}

func (n *podNetwork) add(podIP string, p *mockPod) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.pods == nil {
		n.pods = map[string]string{}
	}
	n.pods[net.JoinHostPort(podIP, "8080")] = p.addr
}

func (n *podNetwork) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	n.mu.Lock()
	real, ok := n.pods[addr]
	n.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("dial %s %s: connection refused", network, addr)
	}
	return backend.DefaultDial(ctx, network, real)
}

func freePort(t *testing.T) int32 {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return int32(ln.Addr().(*net.TCPAddr).Port) //nolint:forcetypeassert,gosec // TCP listener, port fits
}

func readiness() *ctrlv1.ProbeSpec {
	return &ctrlv1.ProbeSpec{Type: "httpGet", Port: 8080, Path: "/readyz", PeriodSeconds: 1,
		TimeoutSeconds: 1, SuccessThreshold: 1, FailureThreshold: 1}
}

func endpoint(id, ip string) ctrlv1.Endpoint {
	return ctrlv1.Endpoint{PodID: id, PodIP: ip, PodName: id}
}

func probeFor(id, ip string) ctrlv1.ProbeTarget {
	return ctrlv1.ProbeTarget{PodID: id, PodIP: ip, ContainerName: "app", Readiness: readiness()}
}

func writeConfig(t *testing.T, path string, cfg *ctrlv1.Config) {
	t.Helper()
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".ctrl-config-*.tmp")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tmp.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func lookup(t *testing.T, dnsAddr, name string, qtype uint16) []string {
	t.Helper()
	c := &mdns.Client{Net: "udp", Timeout: 2 * time.Second}
	m := new(mdns.Msg)
	m.SetQuestion(mdns.Fqdn(name), qtype)
	r, _, err := c.Exchange(m, dnsAddr)
	if err != nil {
		t.Fatalf("dns %s: %v", name, err)
	}
	if r.Rcode != mdns.RcodeSuccess {
		t.Fatalf("dns %s: rcode %s", name, mdns.RcodeToString[r.Rcode])
	}
	var out []string
	for _, rr := range r.Answer {
		switch v := rr.(type) {
		case *mdns.A:
			out = append(out, v.A.String())
		case *mdns.SRV:
			out = append(out, fmt.Sprintf("%d %s", v.Port, v.Target))
		}
	}
	sort.Strings(out)
	return out
}

func fetchStatus(t *testing.T, c *Controller) status.Report {
	t.Helper()
	resp, err := http.Get("http://" + c.AdminAddr().String() + "/status") //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var r status.Report
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		t.Fatal(err)
	}
	return r
}

// TestIntegration is the Phase 3 gate scenario: kc-ctrl against mock
// backends, covering DNS, probe-driven endpoint removal from L4 and L7
// routing within two probe intervals, and a live config reload that adds a
// Service while traffic is in flight.
func TestIntegration(t *testing.T) {
	pods := map[string]*mockPod{"web-a": startPod(t, "web-a"), "web-b": startPod(t, "web-b"), "api-0": startPod(t, "api-0")}
	pn := &podNetwork{}
	pn.add("192.0.2.1", pods["web-a"])
	pn.add("192.0.2.2", pods["web-b"])
	pn.add("192.0.2.3", pods["api-0"])

	webPort, apiPort := freePort(t), freePort(t)
	gen1 := &ctrlv1.Config{
		Generation: 1, Release: "demo", Namespace: "default",
		Services: []ctrlv1.ServiceConfig{
			{Name: "svc", Namespace: "default", ClusterIP: "127.0.0.1",
				Ports:     []ctrlv1.ServicePort{{Name: "http", Protocol: "TCP", Port: webPort, TargetPort: 8080}},
				Endpoints: []ctrlv1.Endpoint{endpoint("web-a", "192.0.2.1"), endpoint("web-b", "192.0.2.2")}},
			{Name: "svc-headless", Namespace: "default", ClusterIP: "None",
				Ports:     []ctrlv1.ServicePort{{Name: "http", Protocol: "TCP", Port: 8080, TargetPort: 8080}},
				Endpoints: []ctrlv1.Endpoint{endpoint("web-a", "192.0.2.1"), endpoint("web-b", "192.0.2.2")}},
		},
		Ingresses: []ctrlv1.IngressConfig{{Name: "web", Namespace: "default", Rules: []ctrlv1.IngressRule{
			{Host: "web.test", Path: "/", PathType: "Prefix", ServiceName: "svc", ServicePort: webPort},
		}}},
		Probes: []ctrlv1.ProbeTarget{probeFor("web-a", "192.0.2.1"), probeFor("web-b", "192.0.2.2")},
	}

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config", ctrlv1.ConfigFileName)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o750); err != nil {
		t.Fatal(err)
	}
	resolv := filepath.Join(dir, "resolv.conf")
	if err := os.WriteFile(resolv, []byte("nameserver 127.0.0.1\nnameserver ::1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, cfgPath, gen1)

	c, err := Start(t.Context(), Options{
		ConfigPath: cfgPath, DNSAddr: "127.0.0.1:0", HTTPAddr: "127.0.0.1:0", AdminAddr: "127.0.0.1:0",
		ResolvConf: resolv, PollInterval: time.Hour, // fsnotify must drive the reload
		DrainTimeout: 2 * time.Second, Dial: pn.dial, ProbeUnit: probeUnit,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := c.Shutdown(ctx); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	}()
	if c.Config() == nil || c.Config().Generation != 1 {
		t.Fatal("initial config not applied at start")
	}
	waitFor(t, 5*time.Second, "web pods ready", func() bool { return c.Ready("web-a") && c.Ready("web-b") })

	dnsAddr := c.DNSAddr().String()
	l4URL := fmt.Sprintf("http://127.0.0.1:%d/", webPort)
	l7URL := "http://" + c.IngressAddr("http").String() + "/"
	pooled := &http.Client{Timeout: 5 * time.Second}
	// L4 balances per connection, so distribution checks use a fresh
	// connection per request.
	fresh := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	hitWith := func(client *http.Client, url, host string) (string, error) {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, http.NoBody)
		if err != nil {
			return "", err
		}
		req.Host = host
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			return "", err
		}
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("%s: status %d: %s", url, resp.StatusCode, b)
		}
		return string(b), nil
	}
	hit := func(url, host string) (string, error) { return hitWith(fresh, url, host) }
	spread := func(url, host string, n int) map[string]int {
		out := map[string]int{}
		for range n {
			b, err := hit(url, host)
			if err != nil {
				t.Fatal(err)
			}
			out[b]++
		}
		return out
	}

	t.Run("DNS", func(t *testing.T) {
		for _, name := range []string{"svc.default.svc.cluster.local", "svc.default", "svc"} {
			if got := lookup(t, dnsAddr, name, mdns.TypeA); len(got) != 1 || got[0] != "127.0.0.1" {
				t.Fatalf("A %s = %v, want [127.0.0.1]", name, got)
			}
		}
		got := lookup(t, dnsAddr, "svc-headless.default.svc.cluster.local", mdns.TypeA)
		if strings.Join(got, ",") != "192.0.2.1,192.0.2.2" {
			t.Fatalf("headless A = %v", got)
		}
		srv := lookup(t, dnsAddr, "_http._tcp.svc.default.svc.cluster.local", mdns.TypeSRV)
		if len(srv) != 1 || srv[0] != fmt.Sprintf("%d svc.default.svc.cluster.local.", webPort) {
			t.Fatalf("SRV = %v", srv)
		}
		if up := c.Report().DNS.Upstreams; len(up) != 0 {
			t.Fatalf("loopback upstreams must be stripped, got %v", up)
		}
	})

	t.Run("UnhealthyBackendRemoved", func(t *testing.T) {
		for _, u := range []string{l4URL, l7URL} {
			if got := spread(u, "web.test", 4); got["web-a"] != 2 || got["web-b"] != 2 {
				t.Fatalf("%s: want both pods before the flip, got %v", u, got)
			}
		}
		pods["web-b"].ready.Store(false)
		flipped := time.Now()
		// web-b still serves "/", so any request routed to it shows up.
		// Round-robin over two endpoints means 4 consecutive requests per
		// path without web-b prove it is out of rotation.
		var removedAfter time.Duration
		for {
			l4, l7 := spread(l4URL, "web.test", 4), spread(l7URL, "web.test", 4)
			if l4["web-b"] == 0 && l7["web-b"] == 0 {
				removedAfter = time.Since(flipped)
				break
			}
			if time.Since(flipped) > 10*probeUnit {
				t.Fatalf("web-b still routed %s after /readyz returned 503", time.Since(flipped))
			}
			time.Sleep(probeUnit / 20)
		}
		if limit := 2 * probeUnit; removedAfter > limit {
			t.Fatalf("unhealthy backend removed after %s, want within 2 probe intervals (%s)", removedAfter, limit)
		}
		t.Logf("unhealthy backend removed from L4 and L7 after %s (probe interval %s)", removedAfter, probeUnit)

		if got := lookup(t, dnsAddr, "svc-headless.default.svc.cluster.local", mdns.TypeA); strings.Join(got, ",") != "192.0.2.1" {
			t.Fatalf("headless A after flip = %v, want only the ready pod", got)
		}
		r := fetchStatus(t, c)
		if r.Generation != 1 {
			t.Fatalf("status generation %d", r.Generation)
		}
		for _, p := range r.Pods {
			if want := p.PodID != "web-b"; p.Ready != want {
				t.Fatalf("status pod %s ready=%v, want %v", p.PodID, p.Ready, want)
			}
		}

		pods["web-b"].ready.Store(true)
		waitFor(t, 2*time.Second, "web-b ready again", func() bool { return c.Ready("web-b") })
	})

	t.Run("LiveReloadZeroDrops", func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		var ok, failed atomic.Int64
		var firstErr atomic.Value
		record := func(err error) {
			if err != nil {
				failed.Add(1)
				firstErr.CompareAndSwap(nil, err.Error())
				return
			}
			ok.Add(1)
		}
		// Steady load through L4 and L7 on fresh and pooled connections.
		for _, u := range []string{l4URL, l7URL} {
			for _, client := range []*http.Client{pooled, fresh} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for ctx.Err() == nil {
						_, err := hitWith(client, u, "web.test")
						record(err)
					}
				}()
			}
		}
		// Requests that are in flight while the reload happens.
		inflight := make(chan error, 2)
		for _, u := range []string{l4URL, l7URL} {
			go func() {
				_, err := hit(u+"slow?d=600ms", "web.test")
				inflight <- err
			}()
		}
		// A long-lived L4 connection used across the reload.
		conn, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", fmt.Sprintf("127.0.0.1:%d", webPort))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		keepAlive := func() error {
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
			if _, err := fmt.Fprint(conn, "GET / HTTP/1.1\r\nHost: web.test\r\n\r\n"); err != nil {
				return err
			}
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				return err
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("status %d", resp.StatusCode)
			}
			return nil
		}
		if err := keepAlive(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(150 * time.Millisecond)

		gen2 := *gen1
		gen2.Generation = 2
		gen2.Services = append(append([]ctrlv1.ServiceConfig{}, gen1.Services...), ctrlv1.ServiceConfig{
			Name: "api", Namespace: "default", ClusterIP: "127.0.0.1",
			Ports:     []ctrlv1.ServicePort{{Name: "http", Protocol: "TCP", Port: apiPort, TargetPort: 8080}},
			Endpoints: []ctrlv1.Endpoint{endpoint("api-0", "192.0.2.3")},
		})
		gen2.Ingresses = []ctrlv1.IngressConfig{{Name: "web", Namespace: "default", Rules: []ctrlv1.IngressRule{
			{Host: "web.test", Path: "/", PathType: "Prefix", ServiceName: "svc", ServicePort: webPort},
			{Host: "api.test", Path: "/", PathType: "Prefix", ServiceName: "api", ServicePort: apiPort},
		}}}
		gen2.Probes = append(append([]ctrlv1.ProbeTarget{}, gen1.Probes...), probeFor("api-0", "192.0.2.3"))
		writeConfig(t, cfgPath, &gen2)

		waitFor(t, 5*time.Second, "generation 2 applied", func() bool {
			cfg := c.Config()
			return cfg != nil && cfg.Generation == 2
		})
		waitFor(t, 5*time.Second, "api pod ready", func() bool { return c.Ready("api-0") })
		if got := lookup(t, dnsAddr, "api.default.svc.cluster.local", mdns.TypeA); len(got) != 1 || got[0] != "127.0.0.1" {
			t.Fatalf("new service A = %v", got)
		}
		if b, err := hit(fmt.Sprintf("http://127.0.0.1:%d/", apiPort), "api.test"); err != nil || b != "api-0" {
			t.Fatalf("new service via L4: %q %v", b, err)
		}
		if b, err := hit(l7URL, "api.test"); err != nil || b != "api-0" {
			t.Fatalf("new service via Ingress: %q %v", b, err)
		}
		if err := keepAlive(); err != nil {
			t.Fatalf("long-lived L4 connection broken by reload: %v", err)
		}
		time.Sleep(200 * time.Millisecond) // keep load running after the reload
		stop()
		wg.Wait()
		for range 2 {
			if err := <-inflight; err != nil {
				t.Fatalf("in-flight request dropped by reload: %v", err)
			}
		}
		if n := failed.Load(); n != 0 {
			t.Fatalf("%d of %d requests failed across the reload; first: %v", n, n+ok.Load(), firstErr.Load())
		}
		if ok.Load() < 50 {
			t.Fatalf("load generator too slow to be meaningful: %d requests", ok.Load())
		}
		t.Logf("%d requests across the reload, 0 failed", ok.Load())

		r := fetchStatus(t, c)
		if r.Generation != 2 || r.Config.Reloads != 2 || r.Config.LastError != "" {
			t.Fatalf("status config = gen %d %+v", r.Generation, r.Config)
		}
		found := false
		for _, s := range r.Services {
			if s.Name == "api" && strings.Join(s.ReadyEndpoints, ",") == "192.0.2.3" {
				found = true
			}
		}
		if !found {
			t.Fatalf("status lacks ready api service: %+v", r.Services)
		}
		if len(r.Listeners) != 2 {
			t.Fatalf("want 2 service listeners, got %+v", r.Listeners)
		}
	})
}
