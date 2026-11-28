package proxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kube-compose/kube-compose/internal/ctrl/backend"
	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

// podNet maps fake Pod IPs (192.0.2.x) onto loopback listeners so several
// "Pods" can share one targetPort.
type podNet struct {
	mu    sync.Mutex
	addrs map[string]string // "192.0.2.1:8080" -> "127.0.0.1:NNNN"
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

// tcpBackend answers each line with "<name>:<line>".
func tcpBackend(t *testing.T, name string) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					if _, err := fmt.Fprintf(c, "%s:%s\n", name, sc.Text()); err != nil {
						return
					}
				}
			}()
		}
	}()
	return ln.Addr().String()
}

func udpBackend(t *testing.T, name string) string {
	t.Helper()
	pc, err := (&net.ListenConfig{}).ListenPacket(context.Background(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = pc.WriteTo([]byte(name+":"+string(buf[:n])), from)
		}
	}()
	return pc.LocalAddr().String()
}

func freePort(t *testing.T, network string) int32 {
	t.Helper()
	var addr string
	if network == "udp" {
		pc, err := (&net.ListenConfig{}).ListenPacket(context.Background(), "udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr = pc.LocalAddr().String()
		_ = pc.Close()
	} else {
		ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr = ln.Addr().String()
		_ = ln.Close()
	}
	_, p, _ := net.SplitHostPort(addr)
	n, _ := strconv.Atoi(p)
	return int32(n) //nolint:gosec // test ports
}

func service(name string, port int32, proto string, pods ...string) ctrlv1.ServiceConfig {
	s := ctrlv1.ServiceConfig{Name: name, Namespace: "default", ClusterIP: "127.0.0.1",
		Ports: []ctrlv1.ServicePort{{Protocol: proto, Port: port, TargetPort: 8080}}}
	for i, p := range pods {
		s.Endpoints = append(s.Endpoints, ctrlv1.Endpoint{PodID: p, PodName: p, PodIP: "192.0.2." + strconv.Itoa(i+1)})
	}
	return s
}

func roundTrip(t *testing.T, c net.Conn, msg string) string {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := fmt.Fprintln(c, msg); err != nil {
		t.Fatalf("write: %v", err)
	}
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return line[:len(line)-1]
}

func dialOnce(t *testing.T, addr, msg string) string {
	t.Helper()
	c, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return roundTrip(t, c, msg)
}

func TestTCPRoundRobinReadinessAndFailover(t *testing.T) {
	pn := &podNet{}
	pn.set("192.0.2.1:8080", tcpBackend(t, "a"))
	pn.set("192.0.2.2:8080", tcpBackend(t, "b"))
	// 192.0.2.3 is "ready" but refuses connections: must fail over.
	var unready atomic.Value
	unready.Store("")
	ready := func(id string) bool { return id != unready.Load().(string) } //nolint:forcetypeassert // test
	p := New(Options{Dial: pn.dial, Ready: ready, DrainTimeout: time.Second})
	defer p.Close(context.Background())

	port := freePort(t, "tcp")
	cfg := []ctrlv1.ServiceConfig{service("web", port, "TCP", "a", "b", "dead")}
	if err := p.Apply(backend.NewIndex(cfg, "default")); err != nil {
		t.Fatal(err)
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
	counts := map[string]int{}
	for i := range 30 {
		reply := dialOnce(t, addr, strconv.Itoa(i))
		counts[reply[:1]]++
	}
	if counts["a"] != 15 || counts["b"] != 15 {
		t.Fatalf("want even split over a and b with failover past dead endpoint, got %v", counts)
	}

	unready.Store("b")
	for i := range 10 {
		if r := dialOnce(t, addr, strconv.Itoa(i)); r[:1] != "a" {
			t.Fatalf("unready b still receives traffic: %q", r)
		}
	}

	st := p.Status()
	if len(st) != 1 || st[0].Service != "default/web" || st[0].Error != "" {
		t.Fatalf("status = %+v", st)
	}
}

func TestNoEndpointsResets(t *testing.T) {
	p := New(Options{Dial: (&podNet{}).dial})
	defer p.Close(context.Background())
	port := freePort(t, "tcp")
	if err := p.Apply(backend.NewIndex([]ctrlv1.ServiceConfig{service("empty", port, "TCP")}, "default")); err != nil {
		t.Fatal(err)
	}
	c, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
	if errors.Is(err, syscall.ECONNRESET) {
		// Linux can deliver the reset before connect(2) completes.
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, err = c.Read(make([]byte, 1))
	var ne net.Error
	if err == nil || (errors.As(err, &ne) && ne.Timeout()) {
		t.Fatalf("connection to a Service without endpoints must be closed, got %v", err)
	}
}

func TestReloadKeepsConnectionsAndDrainsRemoved(t *testing.T) {
	pn := &podNet{}
	pn.set("192.0.2.1:8080", tcpBackend(t, "a"))
	pn.set("192.0.2.2:8080", tcpBackend(t, "b"))
	p := New(Options{Dial: pn.dial, DrainTimeout: 300 * time.Millisecond})
	defer p.Close(context.Background())

	webPort, oldPort, newPort := freePort(t, "tcp"), freePort(t, "tcp"), freePort(t, "tcp")
	gen1 := []ctrlv1.ServiceConfig{service("web", webPort, "TCP", "a"), service("old", oldPort, "TCP", "a")}
	if err := p.Apply(backend.NewIndex(gen1, "default")); err != nil {
		t.Fatal(err)
	}
	webAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(webPort)))
	oldAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(oldPort)))
	persistent, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", webAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer persistent.Close()
	if r := roundTrip(t, persistent, "1"); r != "a:1" {
		t.Fatalf("got %q", r)
	}
	oldConn, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", oldAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer oldConn.Close()
	if r := roundTrip(t, oldConn, "x"); r != "a:x" {
		t.Fatalf("got %q", r)
	}

	// gen2: web moves to pod b, "old" is removed, "new" is added.
	gen2 := []ctrlv1.ServiceConfig{service("web", webPort, "TCP", "b"), service("new", newPort, "TCP", "a")}
	gen2[0].Endpoints[0].PodIP = "192.0.2.2"
	if err := p.Apply(backend.NewIndex(gen2, "default")); err != nil {
		t.Fatal(err)
	}
	if r := roundTrip(t, persistent, "2"); r != "a:2" {
		t.Fatalf("established connection must survive reload on its original backend, got %q", r)
	}
	if r := dialOnce(t, webAddr, "3"); r != "b:3" {
		t.Fatalf("new connections must use the new endpoints, got %q", r)
	}
	if r := dialOnce(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(int(newPort))), "4"); r != "a:4" {
		t.Fatalf("new service: %q", r)
	}
	// The removed listener stops accepting at once; its connection drains.
	if r := roundTrip(t, oldConn, "y"); r != "a:y" {
		t.Fatalf("draining connection must keep working, got %q", r)
	}
	if c, err := (&net.Dialer{Timeout: time.Second}).DialContext(context.Background(), "tcp", oldAddr); err == nil {
		_ = c.SetReadDeadline(time.Now().Add(time.Second))
		_, rerr := c.Read(make([]byte, 1))
		_ = c.Close()
		if rerr == nil {
			t.Fatal("removed listener still serving")
		}
	}
	time.Sleep(600 * time.Millisecond)
	_ = oldConn.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := fmt.Fprintln(oldConn, "z"); err == nil {
		if _, err := bufio.NewReader(oldConn).ReadString('\n'); err == nil {
			t.Fatal("connection of removed listener must be closed after DrainTimeout")
		}
	}
}

func TestUDP(t *testing.T) {
	pn := &podNet{}
	pn.set("192.0.2.1:8080", udpBackend(t, "a"))
	p := New(Options{Dial: pn.dial, UDPIdleTimeout: 200 * time.Millisecond})
	defer p.Close(context.Background())
	port := freePort(t, "udp")
	if err := p.Apply(backend.NewIndex([]ctrlv1.ServiceConfig{service("dns", port, "UDP", "a")}, "default")); err != nil {
		t.Fatal(err)
	}
	c, err := (&net.Dialer{}).DialContext(context.Background(), "udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	buf := make([]byte, 64)
	for i := range 3 {
		msg := "ping" + strconv.Itoa(i)
		if _, err := c.Write([]byte(msg)); err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, err := c.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		if string(buf[:n]) != "a:"+msg {
			t.Fatalf("got %q", buf[:n])
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for p.Status()[0].Active != 0 {
		if time.Now().After(deadline) {
			t.Fatal("idle UDP session not expired")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestBindFailureReportedAndRetried(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	p := New(Options{Listen: func(network, addr string) (io.Closer, error) {
		if fail.Load() {
			return nil, fmt.Errorf("bind %s: cannot assign requested address", addr)
		}
		return (&net.ListenConfig{}).Listen(context.Background(), network, addr)
	}})
	defer p.Close(context.Background())
	port := freePort(t, "tcp")
	idx := backend.NewIndex([]ctrlv1.ServiceConfig{service("web", port, "TCP", "a"),
		{Name: "headless", ClusterIP: "None", Ports: []ctrlv1.ServicePort{{Port: 1}}}}, "default")
	if err := p.Apply(idx); err == nil {
		t.Fatal("bind failure must be returned")
	}
	if st := p.Status(); len(st) != 1 || st[0].Error == "" {
		t.Fatalf("failed listener must be in status (headless has none): %+v", st)
	}
	fail.Store(false)
	if err := p.Apply(idx); err != nil {
		t.Fatalf("retry on next apply: %v", err)
	}
	if st := p.Status(); len(st) != 1 || st[0].Error != "" {
		t.Fatalf("status after retry = %+v", st)
	}
}
