// Package ctrl assembles kc-ctrl: the probe manager, Service DNS, the L4
// Service proxy, the L7 Ingress proxy, the admin /status server and the
// config reload watcher.
//
// kc-ctrl never talks to a container runtime. Everything it knows arrives
// through the read-only config file, and every reload is applied in place:
// probes first (so new Pods start not-ready), then DNS, L4 and L7 tables,
// each swapped atomically without touching established connections.
package ctrl

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kube-compose/kube-compose/internal/ctrl/backend"
	"github.com/kube-compose/kube-compose/internal/ctrl/dns"
	"github.com/kube-compose/kube-compose/internal/ctrl/ingress"
	"github.com/kube-compose/kube-compose/internal/ctrl/probe"
	"github.com/kube-compose/kube-compose/internal/ctrl/proxy"
	"github.com/kube-compose/kube-compose/internal/ctrl/reload"
	"github.com/kube-compose/kube-compose/internal/ctrl/status"
	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

// Default listen addresses.
const (
	DefaultDNSAddr   = ":53"
	DefaultHTTPAddr  = ":8080"
	DefaultHTTPSAddr = ":8443"
	DefaultAdminAddr = ":19090"
)

// Options configure a Controller.
type Options struct {
	ConfigPath   string
	DNSAddr      string // "" disables DNS
	HTTPAddr     string // "" disables the HTTP Ingress listener
	HTTPSAddr    string // "" disables the HTTPS Ingress listener
	AdminAddr    string // used until a config sets adminAddr
	ResolvConf   string
	PollInterval time.Duration
	DrainTimeout time.Duration

	ACMECacheDir     string
	ACMEEmail        string
	ACMEDirectoryURL string

	// Dial dials Pod addresses for probes and proxies; nil dials directly.
	// Tests use it to map Pod IPs onto loopback backends.
	Dial backend.DialFunc
	// ProbeUnit is the length of one probe "second"; 0 means time.Second.
	ProbeUnit time.Duration

	Logger *slog.Logger
}

// Controller is a running kc-ctrl instance.
type Controller struct {
	opts Options
	log  *slog.Logger

	probes  *probe.Manager
	dns     *dns.Server
	proxy   *proxy.Proxy
	ingress *ingress.Server
	admin   *status.Server
	watcher *reload.Watcher

	cfg        atomic.Pointer[ctrlv1.Config]
	dnsAddr    net.Addr
	ingressErr atomic.Value // string

	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
}

// Start binds all listeners, loads the config if present and begins
// watching for changes. It returns once kc-ctrl is serving.
func Start(ctx context.Context, opts Options) (*Controller, error) {
	if opts.ConfigPath == "" {
		opts.ConfigPath = ctrlv1.ConfigPath
	}
	if opts.AdminAddr == "" {
		opts.AdminAddr = DefaultAdminAddr
	}
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	c := &Controller{opts: opts, log: log, done: make(chan struct{})}
	c.ingressErr.Store("")
	c.probes = probe.NewManager(probe.Options{Dial: opts.Dial, Unit: opts.ProbeUnit, Logger: log.With("component", "probe")})
	c.dns = dns.NewServer(dns.Options{Ready: c.probes.Ready, ResolvConf: opts.ResolvConf, Logger: log.With("component", "dns")})
	c.proxy = proxy.New(proxy.Options{
		Ready: c.probes.Ready, Dial: opts.Dial, DrainTimeout: opts.DrainTimeout,
		Logger: log.With("component", "proxy"),
	})
	c.ingress = ingress.NewServer(ingress.Options{
		HTTPAddr: opts.HTTPAddr, HTTPSAddr: opts.HTTPSAddr,
		Ready: c.probes.Ready, Dial: opts.Dial,
		ACMECacheDir: opts.ACMECacheDir, ACMEEmail: opts.ACMEEmail, ACMEDirectoryURL: opts.ACMEDirectoryURL,
		Logger: log.With("component", "ingress"),
	})
	c.admin = status.NewServer(status.Handler(c.Report), log.With("component", "admin"))
	c.watcher = reload.New(reload.Options{
		Path: opts.ConfigPath, PollInterval: opts.PollInterval, Apply: c.apply,
		Logger: log.With("component", "reload"),
	})

	fail := func(err error) (*Controller, error) {
		_ = c.shutdown(context.Background())
		return nil, err
	}
	if opts.DNSAddr != "" {
		addr, err := c.dns.Serve(opts.DNSAddr)
		if err != nil {
			return fail(err)
		}
		c.dnsAddr = addr
	}
	if err := c.admin.Listen(opts.AdminAddr); err != nil {
		return fail(fmt.Errorf("admin listener on %s: %w", opts.AdminAddr, err))
	}
	// Ingress bind failures are reported in /status rather than fatal, so
	// DNS and Service proxying keep working (e.g. privileged ports).
	if err := c.ingress.Start(); err != nil {
		c.ingressErr.Store(err.Error())
		log.Error("ingress listeners unavailable", "err", err)
	}

	c.watcher.Reload() // apply an existing config before reporting started
	wctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	c.cancel = cancel
	go func() {
		defer close(c.done)
		_ = c.watcher.Run(wctx)
	}()
	return c, nil
}

// Run starts kc-ctrl and serves until ctx is done, then shuts down
// gracefully.
func Run(ctx context.Context, opts Options) error {
	c, err := Start(ctx, opts)
	if err != nil {
		return err
	}
	<-ctx.Done()
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return c.Shutdown(sctx)
}

// Shutdown stops watching, closes listeners and drains connections.
func (c *Controller) Shutdown(ctx context.Context) error {
	return c.shutdown(ctx)
}

func (c *Controller) shutdown(ctx context.Context) error {
	var err error
	c.once.Do(func() {
		if c.cancel != nil {
			c.cancel()
			<-c.done
		}
		err = errors.Join(
			c.ingress.Shutdown(ctx),
			c.proxy.Close(ctx),
			c.dns.Close(),
			c.admin.Shutdown(ctx),
		)
		c.probes.Close()
	})
	return err
}

// apply installs a validated config generation.
func (c *Controller) apply(cfg *ctrlv1.Config) error {
	ns := cfg.Namespace
	if ns == "" {
		ns = "default"
	}
	idx := backend.NewIndex(cfg.Services, ns)
	c.probes.Apply(cfg.Probes)
	c.dns.Update(cfg)
	var errs []error
	if err := c.proxy.Apply(idx); err != nil {
		errs = append(errs, err)
	}
	if err := c.ingress.Update(cfg, idx); err != nil {
		errs = append(errs, err)
	}
	if cfg.AdminAddr != "" {
		if err := c.admin.Listen(cfg.AdminAddr); err != nil {
			errs = append(errs, fmt.Errorf("admin listener on %s: %w", cfg.AdminAddr, err))
		}
	}
	c.cfg.Store(cfg)
	return errors.Join(errs...)
}

// Config returns the active config, or nil.
func (c *Controller) Config() *ctrlv1.Config { return c.cfg.Load() }

// Reload re-reads the config file immediately.
func (c *Controller) Reload() bool { return c.watcher.Reload() }

// Ready reports whether a Pod currently receives traffic.
func (c *Controller) Ready(podID string) bool { return c.probes.Ready(podID) }

// DNSAddr returns the bound DNS address, or nil.
func (c *Controller) DNSAddr() net.Addr { return c.dnsAddr }

// AdminAddr returns the bound admin address, or nil.
func (c *Controller) AdminAddr() net.Addr { return c.admin.Addr() }

// IngressAddr returns the bound "http" or "https" Ingress address, or nil.
func (c *Controller) IngressAddr(name string) net.Addr { return c.ingress.Addr(name) }

// Report builds the /status document.
func (c *Controller) Report() status.Report {
	r := status.Report{
		Config:    c.watcher.Status(),
		Listeners: c.proxy.Status(),
		DNS:       status.DNS{Upstreams: c.dns.Upstreams()},
		Ingress:   status.Ingress{Error: c.ingressErr.Load().(string)}, //nolint:forcetypeassert // only strings are stored
		Pods:      []status.Pod{},
		Services:  []status.Service{},
	}
	if a := c.dnsAddr; a != nil {
		r.DNS.Addr = a.String()
	}
	if a := c.ingress.Addr("http"); a != nil {
		r.Ingress.HTTPAddr = a.String()
	}
	if a := c.ingress.Addr("https"); a != nil {
		r.Ingress.HTTPSAddr = a.String()
	}
	cfg := c.cfg.Load()
	if cfg == nil {
		return r
	}
	r.Generation, r.Release, r.Namespace = cfg.Generation, cfg.Release, cfg.Namespace

	pods := map[string]*status.Pod{}
	podFor := func(id, ip, name string) *status.Pod {
		p, ok := pods[id]
		if !ok {
			p = &status.Pod{PodID: id}
			pods[id] = p
		}
		if p.PodIP == "" {
			p.PodIP = ip
		}
		if p.PodName == "" {
			p.PodName = name
		}
		return p
	}
	for _, ts := range c.probes.Snapshot() {
		p := podFor(ts.PodID, ts.PodIP, "")
		p.Containers = append(p.Containers, ts)
	}
	for _, svc := range cfg.Services {
		s := status.Service{Name: svc.Name, Namespace: svc.Namespace, ClusterIP: svc.ClusterIP,
			Endpoints: len(svc.Endpoints), ReadyEndpoints: []string{}}
		if s.Namespace == "" {
			s.Namespace = cfg.Namespace
		}
		for _, ep := range svc.Endpoints {
			podFor(ep.PodID, ep.PodIP, ep.PodName)
			if c.probes.Ready(ep.PodID) {
				s.ReadyEndpoints = append(s.ReadyEndpoints, ep.PodIP)
			}
		}
		r.Services = append(r.Services, s)
	}
	for id, p := range pods {
		p.Ready = c.probes.Ready(id)
		r.Pods = append(r.Pods, *p)
	}
	sort.Slice(r.Pods, func(i, j int) bool { return r.Pods[i].PodID < r.Pods[j].PodID })
	sort.Slice(r.Services, func(i, j int) bool {
		return r.Services[i].Namespace+"/"+r.Services[i].Name < r.Services[j].Namespace+"/"+r.Services[j].Name
	})
	return r
}
