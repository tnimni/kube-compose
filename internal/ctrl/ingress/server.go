// Package ingress is kc-ctrl's L7 HTTP/HTTPS Ingress proxy. It routes by
// Host and path (Exact and Prefix), proxies WebSockets, sets
// X-Forwarded-* headers, and terminates TLS with dev self-signed
// certificates, certificates from a materialized Secret, or ACME
// (autocert). Routing tables are swapped atomically, so reloads never
// interrupt in-flight requests.
package ingress

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"

	"github.com/kube-compose/kube-compose/internal/ctrl/backend"
	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

// Options configure a Server.
type Options struct {
	// HTTPAddr and HTTPSAddr are the listen addresses; "" disables one.
	HTTPAddr  string
	HTTPSAddr string
	// Ready filters endpoints; nil treats all as ready.
	Ready backend.ReadyFunc
	// Dial dials backends; nil uses backend.DefaultDial.
	Dial backend.DialFunc
	// ACMECacheDir is a writable directory for ACME account keys and
	// certificates; "" keeps them in memory only.
	ACMECacheDir string
	// ACMEEmail is the ACME account contact.
	ACMEEmail string
	// ACMEDirectoryURL overrides the ACME directory (e.g. staging).
	ACMEDirectoryURL string
	// Logger receives operational messages; nil discards.
	Logger *slog.Logger
}

type table struct {
	router *Router
	idx    *backend.Index
	tls    *tlsTable
}

// Server is the Ingress proxy.
type Server struct {
	opts  Options
	table atomic.Pointer[table]
	rr    sync.Map // backend.Key -> *backend.RoundRobin

	selfSigned selfSigned
	acmeOnce   sync.Once
	acme       atomic.Pointer[autocert.Manager]

	proxy *httputil.ReverseProxy

	mu      sync.Mutex
	servers []*http.Server
	addrs   map[string]net.Addr
}

// NewServer returns a Server with an empty routing table.
func NewServer(opts Options) *Server {
	if opts.Ready == nil {
		opts.Ready = backend.AlwaysReady
	}
	if opts.Dial == nil {
		opts.Dial = backend.DefaultDial
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	s := &Server{opts: opts, addrs: map[string]net.Addr{}}
	s.table.Store(&table{router: &Router{}, idx: backend.NewIndex(nil, ""), tls: &tlsTable{}})
	base := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := opts.Dial(ctx, network, addr)
			if err != nil {
				return nil, &dialError{err: err}
			}
			return c, nil
		},
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 0,
		ExpectContinueTimeout: time.Second,
		ForceAttemptHTTP2:     false,
	}
	s.proxy = &httputil.ReverseProxy{
		Rewrite:       s.rewrite,
		Transport:     &pickTransport{s: s, base: base},
		FlushInterval: 100 * time.Millisecond,
		ErrorHandler:  s.proxyError,
		ErrorLog:      slog.NewLogLogger(opts.Logger.Handler(), slog.LevelDebug),
	}
	return s
}

// Update atomically swaps the routing and TLS tables. idx must be built
// from the same config.
func (s *Server) Update(cfg *ctrlv1.Config, idx *backend.Index) error {
	ns := cfg.Namespace
	if ns == "" {
		ns = "default"
	}
	tt := &tlsTable{hosts: map[string]tlsHost{}, acmeHosts: map[string]struct{}{}}
	var errs []error
	for _, ing := range cfg.Ingresses {
		if !ing.TLSEnabled {
			continue
		}
		h := tlsHost{mode: ing.TLSMode}
		switch ing.TLSMode {
		case TLSModeSecret:
			c, err := loadKeyPair(ing.TLSCertPath, ing.TLSKeyPath)
			if err != nil {
				errs = append(errs, fmt.Errorf("ingress %s/%s: %w (falling back to self-signed)", ns, ing.Name, err))
				h.mode = TLSModeSelfSigned
			} else {
				h.cert = c
			}
		case TLSModeACME, TLSModeSelfSigned:
		case "":
			h.mode = TLSModeSelfSigned
		default:
			errs = append(errs, fmt.Errorf("ingress %s/%s: unknown tlsMode %q (using self-signed)", ns, ing.Name, ing.TLSMode))
			h.mode = TLSModeSelfSigned
		}
		for _, r := range ing.Rules {
			host := strings.ToLower(strings.TrimSuffix(r.Host, "."))
			if _, dup := tt.hosts[host]; !dup {
				tt.hosts[host] = h
			}
			if h.mode == TLSModeACME && host != "" && !strings.HasPrefix(host, "*.") {
				tt.acmeHosts[host] = struct{}{}
			}
		}
	}
	if len(tt.acmeHosts) > 0 {
		s.acmeOnce.Do(func() {
			s.acme.Store(newACMEManager(&s.opts, func() map[string]struct{} { return s.table.Load().tls.acmeHosts }))
		})
	}
	s.table.Store(&table{router: NewRouter(cfg.Ingresses, ns), idx: idx, tls: tt})
	for _, err := range errs {
		s.opts.Logger.Warn("ingress TLS config", "err", err)
	}
	return errors.Join(errs...)
}

// Start binds the configured listeners and serves in the background.
func (s *Server) Start() error {
	var errs []error
	if s.opts.HTTPAddr != "" {
		if err := s.listen("http", s.opts.HTTPAddr, nil); err != nil {
			errs = append(errs, err)
		}
	}
	if s.opts.HTTPSAddr != "" {
		tc := &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: s.getCertificate,
			NextProtos:     []string{"h2", "http/1.1", acme.ALPNProto},
		}
		if err := s.listen("https", s.opts.HTTPSAddr, tc); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Server) listen(name, addr string, tc *tls.Config) error {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", addr)
	if err != nil {
		return fmt.Errorf("ingress %s listener on %s: %w%s", name, addr, err, privilegedPortHint(addr, err))
	}
	srv := &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
		TLSConfig:         tc,
		ErrorLog:          slog.NewLogLogger(s.opts.Logger.Handler(), slog.LevelDebug),
	}
	s.mu.Lock()
	s.servers = append(s.servers, srv)
	s.addrs[name] = ln.Addr()
	s.mu.Unlock()
	go func() {
		var err error
		if tc != nil {
			err = srv.ServeTLS(ln, "", "")
		} else {
			err = srv.Serve(ln)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.opts.Logger.Error("ingress server stopped", "listener", name, "err", err)
		}
	}()
	return nil
}

// privilegedPortHint explains EACCES on low ports (AGENTS.md edge case 2).
func privilegedPortHint(addr string, err error) string {
	_, port, _ := net.SplitHostPort(addr)
	if !strings.Contains(strings.ToLower(err.Error()), "permission denied") || port == "" {
		return ""
	}
	return fmt.Sprintf("; port %s is privileged: run kc-ctrl with sysctl net.ipv4.ip_unprivileged_port_start=0 "+
		"or use --ingress-http-port/--ingress-https-port", port)
}

// Addr returns the bound address of the "http" or "https" listener.
func (s *Server) Addr(name string) net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addrs[name]
}

// Shutdown gracefully stops the listeners, waiting for in-flight requests
// until ctx is done.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	servers := s.servers
	s.servers = nil
	s.mu.Unlock()
	var errs []error
	for _, srv := range servers {
		if err := srv.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Server) getCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	sni := strings.ToLower(strings.TrimSuffix(hello.ServerName, "."))
	t := s.table.Load()
	h, ok := t.tls.lookup(sni)
	if !ok {
		name := sni
		if name == "" {
			name = defaultCertName
		}
		return s.selfSigned.get(name)
	}
	switch h.mode {
	case TLSModeSecret:
		return h.cert, nil
	case TLSModeACME:
		if m := s.acme.Load(); m != nil && sni != "" {
			if _, ok := t.tls.acmeHosts[sni]; ok {
				return m.GetCertificate(hello)
			}
		}
	}
	name := sni
	if name == "" {
		name = defaultCertName
	}
	return s.selfSigned.get(name)
}

type ctxKey struct{}

type decision struct {
	svc        *backend.Service
	targetPort int32
	rr         *backend.RoundRobin
}

// ServeHTTP routes one request.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if m := s.acme.Load(); m != nil && r.TLS == nil && strings.HasPrefix(r.URL.Path, "/.well-known/acme-challenge/") {
		m.HTTPHandler(nil).ServeHTTP(w, r)
		return
	}
	t := s.table.Load()
	route, ok := t.router.Match(r.Host, r.URL.Path)
	if !ok {
		http.Error(w, "404 page not found (no Ingress rule matches)", http.StatusNotFound)
		return
	}
	svc, ok := t.idx.Lookup(route.Service)
	if !ok {
		http.Error(w, fmt.Sprintf("503 service %s not found", route.Service), http.StatusServiceUnavailable)
		return
	}
	tp, ok := resolveTargetPort(svc, route.ServicePort)
	if !ok {
		http.Error(w, fmt.Sprintf("503 service %s has no port %d", route.Service, route.ServicePort), http.StatusServiceUnavailable)
		return
	}
	rrAny, _ := s.rr.LoadOrStore(route.Service, &backend.RoundRobin{})
	d := &decision{svc: svc, targetPort: tp, rr: rrAny.(*backend.RoundRobin)} //nolint:forcetypeassert // only *RoundRobin is stored
	s.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, d)))
}

func resolveTargetPort(svc *backend.Service, servicePort int32) (int32, bool) {
	for _, p := range svc.Ports {
		if backend.NormalizeProtocol(p.Protocol) != "TCP" {
			continue
		}
		if p.Port == servicePort || (servicePort == 0 && len(svc.Ports) == 1) {
			if p.TargetPort != 0 {
				return p.TargetPort, true
			}
			return p.Port, true
		}
	}
	return 0, false
}

func (s *Server) rewrite(pr *httputil.ProxyRequest) {
	pr.SetXForwarded()
	if la, ok := pr.In.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		if _, port, err := net.SplitHostPort(la.String()); err == nil {
			pr.Out.Header.Set("X-Forwarded-Port", port)
		}
	}
	pr.Out.URL.Scheme = "http"
	pr.Out.URL.Host = "backend.invalid" // replaced per attempt by pickTransport
	pr.Out.Host = pr.In.Host            // preserve the client Host, like ingress-nginx
}

var errNoEndpoints = errors.New("no ready endpoints")

func (s *Server) proxyError(w http.ResponseWriter, r *http.Request, err error) {
	status := http.StatusBadGateway
	if errors.Is(err, errNoEndpoints) {
		status = http.StatusServiceUnavailable
	} else if errors.Is(err, context.Canceled) {
		return // client went away
	}
	s.opts.Logger.Debug("ingress proxy error", "host", r.Host, "path", r.URL.Path, "err", err)
	w.WriteHeader(status)
}

type dialError struct{ err error }

func (e *dialError) Error() string { return "dial backend: " + e.err.Error() }
func (e *dialError) Unwrap() error { return e.err }

// pickTransport chooses a ready backend per attempt. A request that failed
// to connect was never sent, so it is retried on the next endpoint; this
// hides endpoints that died between probe intervals.
type pickTransport struct {
	s    *Server
	base http.RoundTripper
}

func (t *pickTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	d, ok := req.Context().Value(ctxKey{}).(*decision)
	if !ok {
		return nil, errors.New("ingress: missing routing decision")
	}
	targets := d.rr.Order(d.svc, d.targetPort, t.s.opts.Ready)
	if len(targets) == 0 {
		return nil, fmt.Errorf("service %s: %w", d.svc.Key, errNoEndpoints)
	}
	replayable := req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
	var lastErr error
	for i, target := range targets {
		out := req
		if i > 0 {
			out = req.Clone(req.Context())
			if req.GetBody != nil {
				body, err := req.GetBody()
				if err != nil {
					return nil, err
				}
				out.Body = body
			}
		}
		u := *req.URL
		u.Host = target.Addr
		out.URL = &u
		resp, err := t.base.RoundTrip(out)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		d.rr.Skip()
		var de *dialError
		if !errors.As(err, &de) || !replayable {
			return nil, err
		}
	}
	return nil, lastErr
}
