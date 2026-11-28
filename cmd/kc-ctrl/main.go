// Command kc-ctrl is the unprivileged kube-compose management pod. It serves
// Service DNS, L4/L7 proxying, Ingress and readiness probing, configured
// only through the read-only file /etc/kc-ctrl/config/ctrl-config.json.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/kube-compose/kube-compose/internal/ctrl"
	"github.com/kube-compose/kube-compose/internal/ctrl/netsetup"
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
	live := liveness{check: func(t time.Duration) error { return checkHealth(opts.AdminAddr, t) },
		uptime: containerUptime, kill: killPID1, sleep: time.Sleep, log: stderr}
	fset.IntVar(&live.retries, "liveness-retries", 0,
		"with -healthcheck: probe this many times and SIGTERM PID 1 when all fail (runtimes without restart-on-unhealthy)")
	fset.DurationVar(&live.interval, "liveness-interval", 10*time.Second, "with -liveness-retries: delay between attempts")
	fset.DurationVar(&live.timeout, "liveness-timeout", 3*time.Second, "with -liveness-retries: timeout of one attempt")
	fset.DurationVar(&live.startPeriod, "liveness-start-period", 0, "with -liveness-retries: never restart before this container uptime")
	printStatus := fset.Bool("status", false, "print the local admin /status JSON and exit")
	watch := fset.Duration("watch", 0, "with -status: print one compact /status JSON line per interval until stdin closes")
	watchFor := fset.Duration("watch-for", 5*time.Minute, "with -status -watch: exit after this long even if stdin stays open")
	netSetup := fset.Bool("net-setup", false, "configure Service IPs in this network namespace and exit (needs CAP_NET_ADMIN)")
	localCIDRs := fset.String("local-cidr", "", "with -net-setup: comma-separated CIDRs routed locally on lo (route mode)")
	secondaryCIDR := fset.String("secondary-cidr", "", "with -net-setup: CIDR whose addresses are added as /32 secondary IPs")
	iface := fset.String("iface", "eth0", "with -net-setup: interface for secondary IPs")
	if err := fset.Parse(args); err != nil {
		return err
	}
	if *netSetup {
		return runNetSetup(stdout, *localCIDRs, *secondaryCIDR, *iface)
	}
	if *printStatus && *watch > 0 {
		return watchStatus(opts.AdminAddr, *watch, *watchFor, os.Stdin, stdout)
	}
	if *printStatus {
		return fetchAdmin(opts.AdminAddr, "/status", stdout)
	}
	if *showVersion {
		_, err := fmt.Fprintln(stdout, "kc-ctrl", version.String())
		return err
	}
	if *healthcheck && live.retries > 0 {
		return live.run()
	}
	if *healthcheck {
		return checkHealth(opts.AdminAddr, 3*time.Second)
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
func checkHealth(addr string, timeout time.Duration) error {
	var body strings.Builder
	err := fetchAdminTimeout(addr, "/healthz", &body, timeout)
	if errors.Is(err, errHTTPStatus) {
		return errors.New("unhealthy: " + strings.TrimSpace(body.String()))
	}
	return err
}

var errHTTPStatus = errors.New("unexpected HTTP status")

// fetchAdmin GETs path on the local admin server and copies the body to
// out. kube-compose runs `kc-ctrl -status` through the runtime's exec API
// to read /status without publishing the admin port.
func fetchAdmin(addr, path string, out io.Writer) error {
	return fetchAdminTimeout(addr, path, out, 3*time.Second)
}

func fetchAdminTimeout(addr, path string, out io.Writer, timeout time.Duration) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(host, port)+path, http.NoBody)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if _, err := io.Copy(out, io.LimitReader(resp.Body, 16<<20)); err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w %d", errHTTPStatus, resp.StatusCode)
	}
	return nil
}

// watchStatus streams /status as one compact JSON document per line
// every interval. kube-compose keeps a single exec session running it
// while it waits for rollouts, instead of one exec per poll (each exec
// keeps a conmon process alive for minutes in Podman). It returns when
// stdin reaches EOF (the client finished), when stdout breaks, or after
// max, so a vanished client cannot leave it running. Failed fetches are
// skipped; the client treats a silent stream as stale.
func watchStatus(addr string, interval, maxRun time.Duration, stdin io.Reader, stdout io.Writer) error {
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, stdin)
		close(done)
	}()
	deadline := time.NewTimer(maxRun)
	defer deadline.Stop()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	var body, line bytes.Buffer
	for {
		body.Reset()
		line.Reset()
		if err := fetchAdmin(addr, "/status", &body); err == nil && json.Compact(&line, body.Bytes()) == nil {
			line.WriteByte('\n')
			if _, err := stdout.Write(line.Bytes()); err != nil {
				return nil //nolint:nilerr // the client went away
			}
		}
		select {
		case <-done:
			return nil
		case <-deadline.C:
			return nil
		case <-tick.C:
		}
	}
}

// runNetSetup applies netsetup.Plan in the current network namespace.
func runNetSetup(stdout io.Writer, localCIDRs, secondaryCIDR, iface string) error {
	var plan netsetup.Plan
	for _, c := range strings.Split(localCIDRs, ",") {
		if c = strings.TrimSpace(c); c == "" {
			continue
		}
		p, err := netip.ParsePrefix(c)
		if err != nil {
			return fmt.Errorf("-local-cidr: %w", err)
		}
		plan.LocalCIDRs = append(plan.LocalCIDRs, p)
	}
	if secondaryCIDR != "" {
		p, err := netip.ParsePrefix(secondaryCIDR)
		if err != nil {
			return fmt.Errorf("-secondary-cidr: %w", err)
		}
		ips, err := netsetup.ExpandRange(p)
		if err != nil {
			return err
		}
		plan.SecondaryIPs, plan.Interface = ips, iface
	}
	if len(plan.LocalCIDRs) == 0 && len(plan.SecondaryIPs) == 0 {
		return errors.New("-net-setup needs -local-cidr or -secondary-cidr")
	}
	if err := netsetup.Apply(plan); err != nil {
		return err
	}
	_, err := fmt.Fprintf(stdout, "kc-ctrl net-setup: %d local routes, %d secondary IPs on %s\n",
		len(plan.LocalCIDRs), len(plan.SecondaryIPs), iface)
	return err
}
