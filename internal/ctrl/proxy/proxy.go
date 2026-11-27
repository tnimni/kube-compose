// Package proxy is kc-ctrl's L4 Service proxy. It binds one TCP or UDP
// listener per <ClusterIP>:<port> and forwards to ready Pod target ports
// with round-robin balancing.
//
// Reloads are zero-downtime: listeners whose address survives a reload are
// kept (only their backend set is swapped atomically), and established
// connections are never closed by a reload. Listeners that disappear stop
// accepting immediately and their connections drain for a grace period.
package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kube-compose/kube-compose/internal/ctrl/backend"
)

// Options configure a Proxy.
type Options struct {
	// Ready filters endpoints; nil treats all as ready.
	Ready backend.ReadyFunc
	// Dial dials backends; nil uses backend.DefaultDial.
	Dial backend.DialFunc
	// DialTimeout bounds one backend dial; 0 means 3s.
	DialTimeout time.Duration
	// DrainTimeout is how long connections of a removed listener may keep
	// running; 0 means 30s.
	DrainTimeout time.Duration
	// UDPIdleTimeout expires idle UDP sessions; 0 means 60s.
	UDPIdleTimeout time.Duration
	// Listen overrides how listeners are bound (tests); nil uses net.Listen
	// and net.ListenPacket.
	Listen func(network, addr string) (io.Closer, error)
	// Logger receives operational messages; nil discards.
	Logger *slog.Logger
}

// ListenerStatus reports one Service listener.
type ListenerStatus struct {
	Service  string `json:"service"`
	Protocol string `json:"protocol"`
	Addr     string `json:"addr"`
	Active   int64  `json:"activeConnections"`
	Error    string `json:"error,omitempty"`
}

type route struct {
	svc        *backend.Service
	targetPort int32
}

type listenerKey struct {
	network string
	addr    string
}

type listener struct {
	p       *Proxy
	key     listenerKey
	service string
	route   atomic.Pointer[route]
	rr      backend.RoundRobin
	active  atomic.Int64

	closer io.Closer
	conns  sync.Map // net.Conn -> struct{} (TCP) or *udpSession (UDP)
	done   chan struct{}
}

// Proxy manages the set of Service listeners.
type Proxy struct {
	opts Options

	mu        sync.Mutex
	listeners map[listenerKey]*listener
	failed    map[listenerKey]ListenerStatus
	closed    bool
	wg        sync.WaitGroup
}

// New returns a Proxy without listeners.
func New(opts Options) *Proxy {
	if opts.Ready == nil {
		opts.Ready = backend.AlwaysReady
	}
	if opts.Dial == nil {
		opts.Dial = backend.DefaultDial
	}
	if opts.DialTimeout <= 0 {
		opts.DialTimeout = 3 * time.Second
	}
	if opts.DrainTimeout <= 0 {
		opts.DrainTimeout = 30 * time.Second
	}
	if opts.UDPIdleTimeout <= 0 {
		opts.UDPIdleTimeout = 60 * time.Second
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	return &Proxy{opts: opts, listeners: map[listenerKey]*listener{}, failed: map[listenerKey]ListenerStatus{}}
}

// Apply reconciles listeners with the Services of idx. It returns an error
// joining all bind failures; successfully bound listeners stay active and
// failed ones are retried on the next Apply.
func (p *Proxy) Apply(idx *backend.Index) error {
	want := map[listenerKey]route{}
	names := map[listenerKey]string{}
	for _, svc := range idx.Services() {
		if svc.Headless || !svc.ClusterIP.IsValid() {
			continue
		}
		for _, port := range svc.Ports {
			tp := port.TargetPort
			if tp == 0 {
				tp = port.Port
			}
			k := listenerKey{
				network: backend.Network(port.Protocol),
				addr:    net.JoinHostPort(svc.ClusterIP.String(), strconv.Itoa(int(port.Port))),
			}
			want[k] = route{svc: svc, targetPort: tp}
			names[k] = svc.Key.String()
		}
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return errors.New("proxy closed")
	}
	var removed []*listener
	for k, l := range p.listeners {
		if _, ok := want[k]; !ok {
			removed = append(removed, l)
			delete(p.listeners, k)
		}
	}
	p.failed = map[listenerKey]ListenerStatus{}
	var errs []error
	keys := make([]listenerKey, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].addr+keys[i].network < keys[j].addr+keys[j].network })
	for _, k := range keys {
		r := want[k]
		if l, ok := p.listeners[k]; ok {
			l.service = names[k]
			l.route.Store(&r)
			continue
		}
		l, err := p.start(k, names[k], r)
		if err != nil {
			errs = append(errs, err)
			p.failed[k] = ListenerStatus{Service: names[k], Protocol: k.network, Addr: k.addr, Error: err.Error()}
			p.opts.Logger.Error("service listener bind failed", "service", names[k], "addr", k.addr, "network", k.network, "err", err)
			continue
		}
		p.listeners[k] = l
	}
	p.mu.Unlock()

	for _, l := range removed {
		go l.drain(p.opts.DrainTimeout)
	}
	return errors.Join(errs...)
}

// Status lists active and failed listeners sorted by address.
func (p *Proxy) Status() []ListenerStatus {
	p.mu.Lock()
	out := make([]ListenerStatus, 0, len(p.listeners)+len(p.failed))
	for k, l := range p.listeners {
		out = append(out, ListenerStatus{Service: l.service, Protocol: k.network, Addr: k.addr, Active: l.active.Load()})
	}
	for _, f := range p.failed {
		out = append(out, f)
	}
	p.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Addr+out[i].Protocol < out[j].Addr+out[j].Protocol })
	return out
}

// Close stops all listeners and drains their connections for at most
// DrainTimeout (or until ctx is done).
func (p *Proxy) Close(ctx context.Context) error {
	p.mu.Lock()
	p.closed = true
	ls := make([]*listener, 0, len(p.listeners))
	for _, l := range p.listeners {
		ls = append(ls, l)
	}
	p.listeners = map[listenerKey]*listener{}
	p.mu.Unlock()
	timeout := p.opts.DrainTimeout
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < timeout {
		timeout = time.Until(dl)
	}
	var wg sync.WaitGroup
	for _, l := range ls {
		wg.Add(1)
		go func() { defer wg.Done(); l.drain(timeout) }()
	}
	wg.Wait()
	p.wg.Wait()
	return nil
}

func (p *Proxy) bind(network, addr string) (io.Closer, error) {
	if p.opts.Listen != nil {
		return p.opts.Listen(network, addr)
	}
	var lc net.ListenConfig
	if network == "udp" {
		return lc.ListenPacket(context.Background(), network, addr)
	}
	return lc.Listen(context.Background(), network, addr)
}

func (p *Proxy) start(k listenerKey, name string, r route) (*listener, error) {
	c, err := p.bind(k.network, k.addr)
	if err != nil {
		return nil, fmt.Errorf("listen %s %s for %s: %w", k.network, k.addr, name, err)
	}
	l := &listener{p: p, key: k, service: name, closer: c, done: make(chan struct{})}
	l.route.Store(&r)
	p.wg.Add(1)
	switch c := c.(type) {
	case net.Listener:
		go l.serveTCP(c)
	case net.PacketConn:
		go l.serveUDP(c)
	default:
		p.wg.Done()
		_ = c.Close()
		return nil, fmt.Errorf("listen %s %s: unsupported listener type %T", k.network, k.addr, c)
	}
	return l, nil
}

// drain stops accepting and waits for active connections, force-closing
// whatever is left after timeout.
func (l *listener) drain(timeout time.Duration) {
	_ = l.closer.Close()
	<-l.done
	deadline := time.Now().Add(timeout)
	for l.active.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	l.conns.Range(func(k, _ any) bool {
		if c, ok := k.(io.Closer); ok {
			_ = c.Close()
		}
		return true
	})
}

func (l *listener) targets() []backend.Target {
	r := l.route.Load()
	return l.rr.Order(r.svc, r.targetPort, l.p.opts.Ready)
}

func (l *listener) dialBackend(network string) (net.Conn, error) {
	ts := l.targets()
	if len(ts) == 0 {
		return nil, fmt.Errorf("service %s has no ready endpoints", l.service)
	}
	var errs []error
	for _, t := range ts {
		ctx, cancel := context.WithTimeout(context.Background(), l.p.opts.DialTimeout)
		c, err := l.p.opts.Dial(ctx, network, t.Addr)
		cancel()
		if err == nil {
			return c, nil
		}
		errs = append(errs, err)
		l.rr.Skip()
	}
	return nil, errors.Join(errs...)
}

func (l *listener) serveTCP(ln net.Listener) {
	defer l.p.wg.Done()
	defer close(l.done)
	var tempDelay time.Duration
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// Back off on transient errors such as EMFILE.
			if tempDelay == 0 {
				tempDelay = 5 * time.Millisecond
			} else if tempDelay *= 2; tempDelay > time.Second {
				tempDelay = time.Second
			}
			l.p.opts.Logger.Warn("accept failed", "addr", l.key.addr, "err", err)
			time.Sleep(tempDelay)
			continue
		}
		tempDelay = 0
		l.active.Add(1)
		l.p.wg.Add(1)
		go l.handleTCP(c)
	}
}

func (l *listener) handleTCP(client net.Conn) {
	defer l.p.wg.Done()
	defer l.active.Add(-1)
	l.conns.Store(client, struct{}{})
	defer l.conns.Delete(client)
	defer client.Close()

	upstream, err := l.dialBackend("tcp")
	if err != nil {
		l.p.opts.Logger.Debug("no backend for connection", "service", l.service, "err", err)
		if tc, ok := client.(*net.TCPConn); ok {
			_ = tc.SetLinger(0) // reset, like kube-proxy with no endpoints
		}
		return
	}
	l.conns.Store(upstream, struct{}{})
	defer l.conns.Delete(upstream)
	defer upstream.Close()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); pipe(upstream, client) }()
	go func() { defer wg.Done(); pipe(client, upstream) }()
	wg.Wait()
}

type closeWriter interface{ CloseWrite() error }

// pipe copies src to dst and half-closes dst when src reaches EOF.
func pipe(dst, src net.Conn) {
	_, err := io.Copy(dst, src)
	if cw, ok := dst.(closeWriter); ok && err == nil {
		_ = cw.CloseWrite()
		return
	}
	_ = dst.Close()
	_ = src.Close()
}

type udpSession struct {
	upstream net.Conn
	lastSeen atomic.Int64
}

func (s *udpSession) Close() error { return s.upstream.Close() }

func (l *listener) serveUDP(pc net.PacketConn) {
	defer l.p.wg.Done()
	defer close(l.done)
	buf := make([]byte, 64<<10)
	var mu sync.Mutex
	sessions := map[netip.AddrPort]*udpSession{}
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		ua, ok := from.(*net.UDPAddr)
		if !ok {
			continue
		}
		key := ua.AddrPort()
		mu.Lock()
		s := sessions[key]
		if s == nil {
			up, err := l.dialBackend("udp")
			if err != nil {
				mu.Unlock()
				continue
			}
			s = &udpSession{upstream: up}
			s.lastSeen.Store(time.Now().UnixNano())
			sessions[key] = s
			l.conns.Store(s, struct{}{})
			l.active.Add(1)
			l.p.wg.Add(1)
			go func() {
				defer l.p.wg.Done()
				l.udpReplies(pc, from, s)
				mu.Lock()
				delete(sessions, key)
				mu.Unlock()
				l.conns.Delete(s)
				l.active.Add(-1)
			}()
		}
		mu.Unlock()
		s.lastSeen.Store(time.Now().UnixNano())
		_, _ = s.upstream.Write(buf[:n])
	}
}

// udpReplies relays backend datagrams to the client until the session has
// been idle for UDPIdleTimeout or is closed.
func (l *listener) udpReplies(pc net.PacketConn, client net.Addr, s *udpSession) {
	defer s.upstream.Close()
	buf := make([]byte, 64<<10)
	idle := l.p.opts.UDPIdleTimeout
	for {
		_ = s.upstream.SetReadDeadline(time.Now().Add(idle))
		n, err := s.upstream.Read(buf)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() &&
				time.Since(time.Unix(0, s.lastSeen.Load())) < idle {
				continue // client still active
			}
			return
		}
		s.lastSeen.Store(time.Now().UnixNano())
		if _, err := pc.WriteTo(buf[:n], client); err != nil && errors.Is(err, net.ErrClosed) {
			return
		}
	}
}

// Listeners returns the bound addresses of active listeners (for tests and
// status), keyed by "network/addr".
func (p *Proxy) Listeners() map[string]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]string{}
	for k, l := range p.listeners {
		var a net.Addr
		switch c := l.closer.(type) {
		case net.Listener:
			a = c.Addr()
		case net.PacketConn:
			a = c.LocalAddr()
		}
		if a != nil {
			out[k.network+"/"+k.addr] = a.String()
		}
	}
	return out
}
