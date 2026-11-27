// Command kc-ctrl is the unprivileged kube-compose management pod. It serves
// Service DNS, L4/L7 proxying, Ingress and readiness probing, configured
// only through the read-only file /etc/kc-ctrl/config/ctrl-config.json.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/kube-compose/kube-compose/internal/ctrl"
	"github.com/kube-compose/kube-compose/internal/version"
	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "kc-ctrl:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	fset := flag.NewFlagSet("kc-ctrl", flag.ContinueOnError)
	fset.SetOutput(stderr)
	var opts ctrl.Options
	fset.StringVar(&opts.ConfigPath, "config", ctrlv1.ConfigPath, "path to ctrl-config.json (its directory is watched)")
	fset.StringVar(&opts.DNSAddr, "dns-addr", ctrl.DefaultDNSAddr, "DNS listen address (UDP and TCP); empty disables")
	fset.StringVar(&opts.HTTPAddr, "http-addr", ctrl.DefaultHTTPAddr, "Ingress HTTP listen address; empty disables")
	fset.StringVar(&opts.HTTPSAddr, "https-addr", ctrl.DefaultHTTPSAddr, "Ingress HTTPS listen address; empty disables")
	fset.StringVar(&opts.AdminAddr, "admin-addr", ctrl.DefaultAdminAddr, "admin /status address until the config sets adminAddr")
	fset.StringVar(&opts.ResolvConf, "resolv-conf", "/etc/resolv.conf", "resolver file used when the config has no upstreamDNS")
	fset.DurationVar(&opts.PollInterval, "poll-interval", 2*time.Second, "config polling interval (fallback for missed fsnotify events)")
	fset.DurationVar(&opts.DrainTimeout, "drain-timeout", 30*time.Second, "grace period for connections of removed Service ports")
	fset.StringVar(&opts.ACMECacheDir, "acme-cache-dir", "", "writable directory for ACME state (empty: in memory)")
	fset.StringVar(&opts.ACMEEmail, "acme-email", "", "ACME account contact email")
	fset.StringVar(&opts.ACMEDirectoryURL, "acme-directory", "", "ACME directory URL (default: Let's Encrypt production)")
	logLevel := fset.String("log-level", "info", "log level: debug, info, warn, error")
	showVersion := fset.Bool("version", false, "print version and exit")
	healthcheck := fset.Bool("healthcheck", false, "probe the local admin /healthz endpoint and exit (for runtime healthchecks)")
	if err := fset.Parse(args); err != nil {
		return err
	}
	if *showVersion {
		_, err := fmt.Fprintln(stdout, "kc-ctrl", version.String())
		return err
	}
	if *healthcheck {
		return checkHealth(opts.AdminAddr)
	}

	var level slog.Level
	if err := level.UnmarshalText([]byte(*logLevel)); err != nil {
		return fmt.Errorf("invalid -log-level %q", *logLevel)
	}
	opts.Logger = slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: level}))
	opts.Logger.Info("starting kc-ctrl", "version", version.String(), "config", opts.ConfigPath,
		"dns", opts.DNSAddr, "http", opts.HTTPAddr, "https", opts.HTTPSAddr, "admin", opts.AdminAddr)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := ctrl.Run(ctx, opts)
	opts.Logger.Info("kc-ctrl stopped")
	return err
}

// checkHealth GETs /healthz on the admin address. It exists because the
// scratch image has no curl or wget for runtime healthchecks.
func checkHealth(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(host, port)+"/healthz", http.NoBody)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode != http.StatusOK {
		return errors.New("unhealthy: " + strings.TrimSpace(string(body)))
	}
	return nil
}
