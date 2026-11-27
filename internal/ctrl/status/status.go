// Package status serves kc-ctrl's admin endpoints on Config.AdminAddr:
//
//	GET /status   JSON Report (per-Pod readiness, active config generation)
//	GET /healthz  200 while the process serves (runtime liveness)
//	GET /readyz   200 once a config generation is active, else 503
//
// kube-compose polls /status during rollouts to wait for replacement Pods
// to pass their startup and readiness probes.
package status

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/kube-compose/kube-compose/internal/ctrl/probe"
	"github.com/kube-compose/kube-compose/internal/ctrl/proxy"
	"github.com/kube-compose/kube-compose/internal/ctrl/reload"
)

// Report is the /status document.
type Report struct {
	Generation int64                  `json:"generation"`
	Release    string                 `json:"release"`
	Namespace  string                 `json:"namespace"`
	Config     reload.Status          `json:"config"`
	Pods       []Pod                  `json:"pods"`
	Services   []Service              `json:"services"`
	Listeners  []proxy.ListenerStatus `json:"listeners"`
	Ingress    Ingress                `json:"ingress"`
	DNS        DNS                    `json:"dns"`
}

// Pod is the readiness of one Pod.
type Pod struct {
	PodID      string               `json:"podID"`
	PodIP      string               `json:"podIP,omitempty"`
	PodName    string               `json:"podName,omitempty"`
	Ready      bool                 `json:"ready"`
	Containers []probe.TargetStatus `json:"containers,omitempty"`
}

// Service lists the endpoints currently receiving traffic.
type Service struct {
	Name           string   `json:"name"`
	Namespace      string   `json:"namespace"`
	ClusterIP      string   `json:"clusterIP"`
	Endpoints      int      `json:"endpoints"`
	ReadyEndpoints []string `json:"readyEndpoints"`
}

// Ingress reports the L7 listeners.
type Ingress struct {
	HTTPAddr  string `json:"httpAddr,omitempty"`
	HTTPSAddr string `json:"httpsAddr,omitempty"`
	Error     string `json:"error,omitempty"`
}

// DNS reports the DNS server.
type DNS struct {
	Addr      string   `json:"addr,omitempty"`
	Upstreams []string `json:"upstreams"`
}

// Source produces a Report.
type Source func() Report

// Handler returns the admin HTTP handler.
func Handler(src Source) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(src())
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !src().Config.Loaded {
			http.Error(w, "no config loaded", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	return mux
}

// Server serves the admin handler and can move to a new address without
// downtime (the new listener is bound before the old one closes).
type Server struct {
	handler http.Handler
	logger  *slog.Logger

	mu   sync.Mutex
	addr string
	srv  *http.Server
	ln   net.Listener
}

// NewServer returns an unbound Server.
func NewServer(h http.Handler, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Server{handler: h, logger: logger}
}

// Listen binds addr, replacing any previous listener. Rebinding the same
// address is a no-op.
func (s *Server) Listen(addr string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.srv != nil && addr == s.addr {
		return nil
	}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: s.handler, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logger.Error("admin server stopped", "err", err)
		}
	}()
	old := s.srv
	s.srv, s.ln, s.addr = srv, ln, addr
	if old != nil {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = old.Shutdown(ctx)
		}()
	}
	return nil
}

// Addr returns the bound address, or nil.
func (s *Server) Addr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln == nil {
		return nil
	}
	return s.ln.Addr()
}

// Shutdown stops the server.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	srv := s.srv
	s.srv, s.ln = nil, nil
	s.mu.Unlock()
	if srv == nil {
		return nil
	}
	return srv.Shutdown(ctx)
}
