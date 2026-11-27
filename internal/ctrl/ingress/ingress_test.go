package ingress

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kube-compose/kube-compose/internal/ctrl/backend"
	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

func TestRouterPrecedence(t *testing.T) {
	ings := []ctrlv1.IngressConfig{{
		Name: "ing",
		Rules: []ctrlv1.IngressRule{
			{Host: "", Path: "/", PathType: "Prefix", ServiceName: "catchall", ServicePort: 80},
			{Host: "app.test", Path: "/", PathType: "Prefix", ServiceName: "root", ServicePort: 80},
			{Host: "app.test", Path: "/api", PathType: "Prefix", ServiceName: "api", ServicePort: 80},
			{Host: "app.test", Path: "/api/v2/", PathType: "Prefix", ServiceName: "api2", ServicePort: 80},
			{Host: "app.test", Path: "/api/exact", PathType: "Exact", ServiceName: "exact", ServicePort: 80},
			{Host: "*.wild.test", Path: "/", PathType: "Prefix", ServiceName: "wild", ServicePort: 80},
			{Host: "only.test", Path: "/x", PathType: "Exact", ServiceName: "onlyx", ServicePort: 80},
		},
	}}
	rt := NewRouter(ings, "default")
	cases := []struct {
		host, path, want string
	}{
		{"app.test", "/", "root"},
		{"APP.test:8080", "/index.html", "root"},
		{"app.test", "/api", "api"},
		{"app.test", "/api/", "api"},
		{"app.test", "/api/users", "api"},
		{"app.test", "/apiary", "root"}, // element-wise prefix
		{"app.test", "/api/v2", "api2"},
		{"app.test", "/api/v2/x", "api2"},
		{"app.test", "/api/exact", "exact"},
		{"app.test", "/api/exact/sub", "api"},
		{"a.wild.test", "/z", "wild"},
		{"a.b.wild.test", "/z", "catchall"}, // wildcard covers one label only
		{"wild.test", "/", "catchall"},
		{"other.test", "/", "catchall"},
		{"only.test", "/x", "onlyx"},
		{"only.test", "/x/y", "catchall"},
	}
	for _, c := range cases {
		r, ok := rt.Match(c.host, c.path)
		if !ok {
			t.Errorf("Match(%q, %q): no route, want %s", c.host, c.path, c.want)
			continue
		}
		if r.Service.Name != c.want || r.Service.Namespace != "default" {
			t.Errorf("Match(%q, %q) = %s, want default/%s", c.host, c.path, r.Service, c.want)
		}
	}

	only := NewRouter([]ctrlv1.IngressConfig{{Name: "i", Rules: []ctrlv1.IngressRule{
		{Host: "h.test", Path: "/", PathType: "Prefix", ServiceName: "s"},
	}}}, "ns")
	if _, ok := only.Match("nope.test", "/"); ok {
		t.Fatal("unmatched host must not route")
	}
}

// podNet maps fake Pod IPs onto loopback listeners.
type podNet struct {
	mu    sync.Mutex
	addrs map[string]string
}

func (n *podNet) set(podAddr, real string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.addrs == nil {
		n.addrs = map[string]string{}
	}
	n.addrs[podAddr] = real
}

func (n *podNet) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	n.mu.Lock()
	real, ok := n.addrs[addr]
	n.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("dial %s %s: connection refused", network, addr)
	}
	return backend.DefaultDial(ctx, network, real)
}

// httpBackend serves name plus the received forwarding headers, and
// echoes bytes after a WebSocket upgrade.
func httpBackend(t *testing.T, name string) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", http.StatusInternalServerError)
				return
			}
			c, brw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer c.Close()
			_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
			_ = brw.Flush()
			for {
				line, err := brw.ReadString('\n')
				if err != nil {
					return
				}
				_, _ = brw.WriteString(name + ":" + line)
				_ = brw.Flush()
			}
		}
		fmt.Fprintf(w, "%s host=%s xff=%s proto=%s xfhost=%s port=%s path=%s", //nolint:gosec // test backend echoes headers as text/plain
			name, r.Host, r.Header.Get("X-Forwarded-For"), r.Header.Get("X-Forwarded-Proto"),
			r.Header.Get("X-Forwarded-Host"), r.Header.Get("X-Forwarded-Port"), r.URL.Path)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String()
}

func ingressConfig(tlsEnabled bool, mode, certPath, keyPath string) *ctrlv1.Config {
	return &ctrlv1.Config{
		Generation: 1, Namespace: "default",
		Services: []ctrlv1.ServiceConfig{
			{Name: "web", ClusterIP: "10.96.0.10",
				Ports: []ctrlv1.ServicePort{{Protocol: "TCP", Port: 80, TargetPort: 8080}},
				Endpoints: []ctrlv1.Endpoint{
					{PodID: "a", PodIP: "192.0.2.1"}, {PodID: "dead", PodIP: "192.0.2.9"}, {PodID: "b", PodIP: "192.0.2.2"},
				}},
			{Name: "empty", ClusterIP: "10.96.0.11", Ports: []ctrlv1.ServicePort{{Protocol: "TCP", Port: 80, TargetPort: 8080}}},
		},
		Ingresses: []ctrlv1.IngressConfig{{
			Name: "web", TLSEnabled: tlsEnabled, TLSMode: mode, TLSCertPath: certPath, TLSKeyPath: keyPath,
			Rules: []ctrlv1.IngressRule{
				{Host: "web.test", Path: "/", PathType: "Prefix", ServiceName: "web", ServicePort: 80},
				{Host: "web.test", Path: "/empty", PathType: "Prefix", ServiceName: "empty", ServicePort: 80},
				{Host: "web.test", Path: "/missing", PathType: "Exact", ServiceName: "missing", ServicePort: 80},
			},
		}},
	}
}

func startIngress(t *testing.T, ready backend.ReadyFunc, cfg *ctrlv1.Config) *Server {
	t.Helper()
	pn := &podNet{}
	pn.set("192.0.2.1:8080", httpBackend(t, "a"))
	pn.set("192.0.2.2:8080", httpBackend(t, "b"))
	s := NewServer(Options{HTTPAddr: "127.0.0.1:0", HTTPSAddr: "127.0.0.1:0", Ready: ready, Dial: pn.dial})
	if err := s.Update(cfg, backend.NewIndex(cfg.Services, cfg.Namespace)); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	return s
}

func get(t *testing.T, client *http.Client, url, host string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestHTTPRoutingHeadersAndFailover(t *testing.T) {
	var unready atomic.Value
	unready.Store("")
	ready := func(id string) bool { return id != unready.Load().(string) } //nolint:forcetypeassert // test
	s := startIngress(t, ready, ingressConfig(false, "", "", ""))
	base := "http://" + s.Addr("http").String()
	_, port, _ := net.SplitHostPort(s.Addr("http").String())
	client := &http.Client{Timeout: 5 * time.Second}

	counts := map[string]int{}
	for range 20 {
		code, body := get(t, client, base+"/hello", "web.test")
		if code != http.StatusOK {
			t.Fatalf("status %d: %s", code, body)
		}
		counts[body[:1]]++
		want := fmt.Sprintf("host=web.test xff=127.0.0.1 proto=http xfhost=web.test port=%s path=/hello", port)
		if !strings.HasSuffix(body, want) {
			t.Fatalf("body %q, want suffix %q", body, want)
		}
	}
	if counts["a"] != 10 || counts["b"] != 10 {
		t.Fatalf("want even split with failover past the dead endpoint, got %v", counts)
	}

	unready.Store("a")
	for range 6 {
		if _, body := get(t, client, base+"/", "web.test"); body[:1] != "b" {
			t.Fatalf("unready a still receives traffic: %q", body)
		}
	}

	if code, _ := get(t, client, base+"/empty", "web.test"); code != http.StatusServiceUnavailable {
		t.Fatalf("no endpoints: status %d, want 503", code)
	}
	if code, _ := get(t, client, base+"/missing", "web.test"); code != http.StatusServiceUnavailable {
		t.Fatalf("missing service: status %d, want 503", code)
	}
	if code, _ := get(t, client, base+"/", "other.test"); code != http.StatusNotFound {
		t.Fatalf("unmatched host: status %d, want 404", code)
	}
}

func TestWebSocketUpgrade(t *testing.T) {
	s := startIngress(t, nil, ingressConfig(false, "", "", ""))
	c, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", s.Addr("http").String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprint(c, "GET /ws HTTP/1.1\r\nHost: web.test\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n"+
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status %d, want 101", resp.StatusCode)
	}
	for _, msg := range []string{"one", "two"} {
		fmt.Fprintln(c, msg)
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(line); !strings.HasSuffix(got, ":"+msg) {
			t.Fatalf("echo %q, want suffix %q", got, ":"+msg)
		}
	}
}

func TestTLSSelfSigned(t *testing.T) {
	s := startIngress(t, nil, ingressConfig(true, "selfsigned", "", ""))
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: "web.test"}, //nolint:gosec // self-signed test cert
	}}
	code, body := get(t, client, "https://"+s.Addr("https").String()+"/", "web.test")
	if code != http.StatusOK || !strings.Contains(body, "proto=https") {
		t.Fatalf("status %d body %q", code, body)
	}

	conn, err := tlsDial(s.Addr("https").String(), &tls.Config{
		InsecureSkipVerify: true, ServerName: "web.test", //nolint:gosec // inspecting the self-signed cert
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	leaf := conn.ConnectionState().PeerCertificates[0]
	if err := leaf.VerifyHostname("web.test"); err != nil {
		t.Fatalf("self-signed cert does not cover SNI host: %v", err)
	}
}

func TestTLSFromSecret(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath, pool := writeKeyPair(t, dir, "web.test")
	s := startIngress(t, nil, ingressConfig(true, "secret", certPath, keyPath))
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "web.test", MinVersion: tls.VersionTLS12},
	}}
	code, body := get(t, client, "https://"+s.Addr("https").String()+"/", "web.test")
	if code != http.StatusOK {
		t.Fatalf("status %d body %q", code, body)
	}

	// A broken Secret falls back to self-signed and reports the problem.
	bad := ingressConfig(true, "secret", filepath.Join(dir, "nope.crt"), keyPath)
	if err := s.Update(bad, backend.NewIndex(bad.Services, "default")); err == nil {
		t.Fatal("missing cert file must be reported")
	}
	conn, err := tlsDial(s.Addr("https").String(), &tls.Config{
		InsecureSkipVerify: true, ServerName: "web.test", //nolint:gosec // fallback cert is self-signed
	})
	if err != nil {
		t.Fatalf("self-signed fallback handshake: %v", err)
	}
	_ = conn.Close()
}

func TestACMEHostPolicy(t *testing.T) {
	cfg := ingressConfig(true, "acme", "", "")
	s := NewServer(Options{})
	if err := s.Update(cfg, backend.NewIndex(cfg.Services, "default")); err != nil {
		t.Fatal(err)
	}
	m := s.acme.Load()
	if m == nil {
		t.Fatal("acme manager not created for tlsMode acme")
	}
	if err := m.HostPolicy(context.Background(), "web.test"); err != nil {
		t.Fatalf("configured host rejected: %v", err)
	}
	if err := m.HostPolicy(context.Background(), "evil.test"); err == nil {
		t.Fatal("unconfigured host must be rejected")
	}
}

func TestPrivilegedPortHint(t *testing.T) {
	err := fmt.Errorf("listen tcp :80: bind: permission denied")
	if h := privilegedPortHint(":80", err); !strings.Contains(h, "ip_unprivileged_port_start") ||
		!strings.Contains(h, "--ingress-http-port") {
		t.Fatalf("hint = %q", h)
	}
	if h := privilegedPortHint(":8080", fmt.Errorf("address already in use")); h != "" {
		t.Fatalf("unexpected hint %q", h)
	}
}

func writeKeyPair(t *testing.T, dir, host string) (certPath, keyPath string, pool *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(42), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, IsCA: true, BasicConstraintsValid: true,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPath, keyPath = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool = x509.NewCertPool()
	pool.AddCert(cert)
	return certPath, keyPath, pool
}

func tlsDial(addr string, cfg *tls.Config) (*tls.Conn, error) {
	c, err := (&tls.Dialer{Config: cfg}).DialContext(context.Background(), "tcp", addr)
	if err != nil {
		return nil, err
	}
	return c.(*tls.Conn), nil //nolint:forcetypeassert // tls.Dialer always returns *tls.Conn
}
