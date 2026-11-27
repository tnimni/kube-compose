package probe

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

func hostPort(t *testing.T, addr string) (string, int32) {
	t.Helper()
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	n, _ := strconv.Atoi(p)
	return h, int32(n) //nolint:gosec // test ports
}

func TestCheckHTTP(t *testing.T) {
	var gotHost, gotHeader atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost.Store(r.Host)
		gotHeader.Store(r.Header.Get("X-Probe"))
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(http.StatusOK)
		case "/redirect":
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	ip, port := hostPort(t, srv.Listener.Addr().String())
	c := &Checker{}
	ctx := context.Background()

	spec := &ctrlv1.ProbeSpec{Type: TypeHTTPGet, Port: port, Path: "ok",
		HTTPHeaders: map[string]string{"X-Probe": "1", "Host": "app.example"}}
	if err := c.Check(ctx, ip, spec); err != nil {
		t.Fatalf("200: %v", err)
	}
	if gotHost.Load() != "app.example" || gotHeader.Load() != "1" {
		t.Fatalf("headers not sent: host=%v x-probe=%v", gotHost.Load(), gotHeader.Load())
	}
	if err := c.Check(ctx, ip, &ctrlv1.ProbeSpec{Type: TypeHTTPGet, Port: port, Path: "/redirect"}); err != nil {
		t.Fatalf("3xx must count as success: %v", err)
	}
	if err := c.Check(ctx, ip, &ctrlv1.ProbeSpec{Type: TypeHTTPGet, Port: port, Path: "/fail"}); err == nil {
		t.Fatal("503 must fail")
	}

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer tlsSrv.Close()
	tip, tport := hostPort(t, tlsSrv.Listener.Addr().String())
	if err := c.Check(ctx, tip, &ctrlv1.ProbeSpec{Type: TypeHTTPGet, Port: tport, Scheme: "HTTPS"}); err != nil {
		t.Fatalf("HTTPS with self-signed cert must pass (no verification): %v", err)
	}
}

func TestCheckTCP(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	ip, port := hostPort(t, ln.Addr().String())
	c := &Checker{}
	if err := c.Check(context.Background(), ip, &ctrlv1.ProbeSpec{Type: TypeTCPSocket, Port: port}); err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()
	if err := c.Check(context.Background(), ip, &ctrlv1.ProbeSpec{Type: TypeTCPSocket, Port: port}); err == nil {
		t.Fatal("closed port must fail")
	}
	if err := c.Check(context.Background(), ip, &ctrlv1.ProbeSpec{Type: "exec", Port: port}); err == nil {
		t.Fatal("unknown type must fail")
	}
}

func TestCheckGRPC(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	hs := health.NewServer()
	healthpb.RegisterHealthServer(gs, hs)
	go func() { _ = gs.Serve(ln) }()
	defer gs.Stop()
	ip, port := hostPort(t, ln.Addr().String())
	c := &Checker{}
	ctx := context.Background()

	if err := c.Check(ctx, ip, &ctrlv1.ProbeSpec{Type: TypeGRPC, Port: port}); err != nil {
		t.Fatalf("overall health SERVING: %v", err)
	}
	hs.SetServingStatus("api", healthpb.HealthCheckResponse_NOT_SERVING)
	if err := c.Check(ctx, ip, &ctrlv1.ProbeSpec{Type: TypeGRPC, Port: port, GRPCService: "api"}); err == nil {
		t.Fatal("NOT_SERVING must fail")
	}
	hs.SetServingStatus("api", healthpb.HealthCheckResponse_SERVING)
	if err := c.Check(ctx, ip, &ctrlv1.ProbeSpec{Type: TypeGRPC, Port: port, GRPCService: "api"}); err != nil {
		t.Fatalf("SERVING: %v", err)
	}
	if err := c.Check(ctx, ip, &ctrlv1.ProbeSpec{Type: TypeGRPC, Port: port, GRPCService: "unknown"}); err == nil {
		t.Fatal("unknown service (NOT_FOUND) must fail")
	}
}

func TestParseHealthStatus(t *testing.T) {
	// field 2 (bytes "x"), field 1 = 1
	if st, err := parseHealthStatus([]byte{0x12, 0x01, 'x', 0x08, 0x01}); err != nil || st != 1 {
		t.Fatalf("got %d, %v", st, err)
	}
	if _, err := parseHealthStatus([]byte{0x12, 0x05, 'x'}); err == nil {
		t.Fatal("truncated field must fail")
	}
}

// toggle is an HTTP backend whose health endpoints can be flipped.
type toggle struct {
	started atomic.Bool
	ready   atomic.Bool
	srv     *httptest.Server
}

func newToggle(t *testing.T) *toggle {
	tg := &toggle{}
	tg.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ok := (r.URL.Path == "/startz" && tg.started.Load()) || (r.URL.Path == "/readyz" && tg.ready.Load())
		if !ok {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(tg.srv.Close)
	return tg
}

func waitFor(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting: " + msg)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestStartupGatesReadiness(t *testing.T) {
	tg := newToggle(t)
	ip, port := hostPort(t, tg.srv.Listener.Addr().String())
	tg.ready.Store(true) // readiness would pass, but startup has not
	m := NewManager(Options{Unit: 10 * time.Millisecond})
	defer m.Close()
	target := ctrlv1.ProbeTarget{
		PodID: "p1", PodIP: ip, ContainerName: "app",
		Startup:   &ctrlv1.ProbeSpec{Type: TypeHTTPGet, Port: port, Path: "/startz", PeriodSeconds: 1, FailureThreshold: 2},
		Readiness: &ctrlv1.ProbeSpec{Type: TypeHTTPGet, Port: port, Path: "/readyz", PeriodSeconds: 1},
	}
	if !m.Ready("p1") {
		t.Fatal("unknown pods are ready")
	}
	m.Apply([]ctrlv1.ProbeTarget{target})
	if m.Ready("p1") {
		t.Fatal("pod must start not ready")
	}
	waitFor(t, func() bool {
		s := m.Snapshot()
		return len(s) == 1 && s[0].StartupFailed
	}, "startupFailed after failureThreshold")
	time.Sleep(100 * time.Millisecond)
	if m.Ready("p1") {
		t.Fatal("readiness must not be evaluated before startup succeeds")
	}
	tg.started.Store(true)
	waitFor(t, func() bool { return m.Ready("p1") }, "ready after startup")
	s := m.Snapshot()[0]
	if !s.Started || s.StartupFailed {
		t.Fatalf("status = %+v", s)
	}
}

func TestReadinessThresholds(t *testing.T) {
	tg := newToggle(t)
	ip, port := hostPort(t, tg.srv.Listener.Addr().String())
	tg.ready.Store(true)
	var changes atomic.Int32
	m := NewManager(Options{Unit: 20 * time.Millisecond, OnChange: func() { changes.Add(1) }})
	defer m.Close()
	target := ctrlv1.ProbeTarget{PodID: "p1", PodIP: ip, ContainerName: "app",
		Readiness: &ctrlv1.ProbeSpec{Type: TypeHTTPGet, Port: port, Path: "/readyz", PeriodSeconds: 1,
			SuccessThreshold: 2, FailureThreshold: 3}}
	start := time.Now()
	m.Apply([]ctrlv1.ProbeTarget{target})
	waitFor(t, func() bool { return m.Ready("p1") }, "ready")
	if el := time.Since(start); el < 20*time.Millisecond {
		t.Fatalf("successThreshold=2 needs two probes one period apart, ready after %v", el)
	}
	tg.ready.Store(false)
	flip := time.Now()
	waitFor(t, func() bool { return !m.Ready("p1") }, "not ready")
	if el := time.Since(flip); el < 40*time.Millisecond {
		t.Fatalf("failureThreshold=3 must tolerate two failures, flipped after %v", el)
	}
	if changes.Load() < 2 {
		t.Fatalf("OnChange called %d times", changes.Load())
	}
}

func TestApplyReconciles(t *testing.T) {
	tg := newToggle(t)
	ip, port := hostPort(t, tg.srv.Listener.Addr().String())
	tg.ready.Store(true)
	m := NewManager(Options{Unit: 10 * time.Millisecond})
	defer m.Close()
	rd := &ctrlv1.ProbeSpec{Type: TypeHTTPGet, Port: port, Path: "/readyz", PeriodSeconds: 1}
	a := ctrlv1.ProbeTarget{PodID: "a", PodIP: ip, ContainerName: "app", Readiness: rd}
	b := ctrlv1.ProbeTarget{PodID: "b", PodIP: ip, ContainerName: "app", Readiness: rd}
	bSide := ctrlv1.ProbeTarget{PodID: "b", PodIP: ip, ContainerName: "side",
		Readiness: &ctrlv1.ProbeSpec{Type: TypeTCPSocket, Port: 1, Host: "127.0.0.1", PeriodSeconds: 1}}
	m.Apply([]ctrlv1.ProbeTarget{a, b, bSide})
	waitFor(t, func() bool { return m.Ready("a") }, "a ready")
	time.Sleep(50 * time.Millisecond)
	if m.Ready("b") {
		t.Fatal("pod b has a failing container and must not be ready")
	}

	// Same spec for a: worker and readiness survive. Changed spec keeps
	// readiness until the new worker decides. b is dropped entirely.
	a2 := a
	a2.Readiness = &ctrlv1.ProbeSpec{Type: TypeHTTPGet, Port: port, Path: "/readyz", PeriodSeconds: 2}
	m.Apply([]ctrlv1.ProbeTarget{a2})
	if !m.Ready("a") {
		t.Fatal("changing a probe spec must not drop readiness")
	}
	if !m.Ready("b") {
		t.Fatal("pods without targets are ready")
	}
	if n := len(m.Snapshot()); n != 1 {
		t.Fatalf("snapshot has %d targets, want 1", n)
	}
	m.Close()
	m.Apply([]ctrlv1.ProbeTarget{a}) // no-op after Close
}

func TestNoProbesMeansReady(t *testing.T) {
	m := NewManager(Options{Unit: 10 * time.Millisecond})
	defer m.Close()
	m.Apply([]ctrlv1.ProbeTarget{{PodID: "p", PodIP: "192.0.2.1", ContainerName: "c"}})
	waitFor(t, func() bool { return m.Ready("p") }, "target without probes becomes ready")
}
