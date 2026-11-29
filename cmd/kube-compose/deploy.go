package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/kube-compose/kube-compose/internal/materializer"
	"github.com/kube-compose/kube-compose/internal/reconcile"
	"github.com/kube-compose/kube-compose/internal/runtime"
	"github.com/kube-compose/kube-compose/internal/runtime/podman"
	"github.com/kube-compose/kube-compose/internal/runtime/quadlet"
	"github.com/kube-compose/kube-compose/internal/state"
	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

type systemdFlags struct {
	target    string
	outputDir string
	// daemonReload is nil until set; see runDeploy and runUndeploy.
	daemonReload     *bool
	start            bool
	volumes          bool
	keepHistory      bool
	podmanPath       string
	socket           string
	ctrlImage        string
	allowDiskSecrets bool
	secretDir        string
	strict           bool
	vipMode          string
	serviceCIDR      string
	ingressHTTP      int32
	ingressTLS       int32
}

func newDeployCmd() *cobra.Command {
	var (
		cf           chartFlags
		sf           systemdFlags
		vf           valueFlags
		daemonReload bool
	)
	cmd := &cobra.Command{
		Use:   "deploy RELEASE CHART --target systemd",
		Short: "Install or upgrade a release as Podman Quadlet units (production)",
		Long: `Compile a rendered chart and its kc-ctrl management Pod into Podman Quadlet
units and install them for systemd:

  <release>.network                project bridge network (Service IP route)
  <release>-<pvc>.volume           PersistentVolumeClaims and emptyDirs
  <release>-kc-ctrl.pod/.container kc-ctrl (read-only, all capabilities
                                   dropped, Restart=always)
  <release>-<workload>-<n>.pod     one per replica, with one .container per
                                   container (After=<release>-kc-ctrl.service,
                                   cgroup limits, native healthchecks)

initContainers run in order as ExecStartPost commands of their .pod unit,
before any container of the Pod starts. StatefulSet ordinals start in order.

Units go to /etc/containers/systemd (root) or ~/.config/containers/systemd
(rootless), followed by systemctl [--user] daemon-reload. With --output-dir
the units are written there and daemon-reload is skipped unless
--daemon-reload is given. --start then starts every Pod and restarts the
ones whose units changed.

ConfigMap volumes, Secret volumes (tmpfs, fail closed on disk) and kc-ctrl's
configuration are written to the host on deploy. A reboot empties tmpfs, so
releases with Secrets run ` + "`kube-compose systemd-prepare`" + ` before the network starts.
Helm hooks and Jobs are not compiled into units; they are listed instead.

Values are reused as by upgrade. Remove the release with "uninstall".`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if sf.target != "systemd" {
				return fmt.Errorf("--target %q: only \"systemd\" is supported (use `kube-compose install` for the runtime API)", sf.target)
			}
			reload := daemonReload
			if !cmd.Flags().Changed("daemon-reload") {
				reload = sf.outputDir == ""
			}
			sf.daemonReload = &reload
			cf.strategy = vf.strategy()
			return runDeploy(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), args[0], args[1], &cf, &sf)
		},
	}
	cf.register(cmd.Flags())
	vf.register(cmd)
	fs := cmd.Flags()
	fs.StringVar(&sf.target, "target", "", "deployment target: systemd (Podman Quadlet units)")
	fs.StringVar(&sf.outputDir, "output-dir", "", "write units here instead of the systemd Quadlet directory")
	fs.BoolVar(&daemonReload, "daemon-reload", true, "run systemctl [--user] daemon-reload (default: true unless --output-dir)")
	fs.BoolVar(&sf.start, "start", false, "start the release's Pods and restart those whose units changed")
	fs.StringVar(&sf.podmanPath, "podman", quadlet.DefaultPodmanPath, "podman binary used by initContainer commands")
	fs.StringVar(&sf.socket, "socket", "", "Podman API socket used to detect host capabilities (optional)")
	fs.StringVar(&sf.ctrlImage, "ctrl-image", envOr("KUBE_COMPOSE_CTRL_IMAGE", defaultCtrlImage()), ctrlImageUsage)
	fs.BoolVar(&sf.allowDiskSecrets, "allow-disk-secrets", false, "allow Secret files on a non-tmpfs filesystem")
	fs.StringVar(&sf.secretDir, "secret-dir", "", "directory for Secret files (default: tmpfs under $XDG_RUNTIME_DIR or /run)")
	fs.BoolVar(&sf.strict, "strict", false, "fail if the chart uses unsupported resources or fields")
	fs.StringVar(&sf.vipMode, "vip-mode", string(reconcile.VIPModeAuto),
		"how Pods reach Service IPs: auto, route (Netavark static route) or secondary (secondary IPs on kc-ctrl)")
	fs.StringVar(&sf.serviceCIDR, "service-cidr", state.DefaultServiceCIDR, "Service virtual IP CIDR (route mode)")
	fs.Int32Var(&sf.ingressHTTP, "ingress-http-port", 0, "publish kc-ctrl's HTTP Ingress on this host port (0 = not published)")
	fs.Int32Var(&sf.ingressTLS, "ingress-https-port", 0, "publish kc-ctrl's HTTPS Ingress on this host port (0 = not published)")
	return cmd
}

// systemdScope describes where units go and how systemctl is called.
type systemdScope struct {
	user    bool
	unitDir string
}

func defaultScope() (systemdScope, error) {
	if os.Geteuid() == 0 {
		return systemdScope{unitDir: "/etc/containers/systemd"}, nil
	}
	cfg := os.Getenv("XDG_CONFIG_HOME")
	if cfg == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return systemdScope{}, err
		}
		cfg = filepath.Join(home, ".config")
	}
	return systemdScope{user: true, unitDir: filepath.Join(cfg, "containers", "systemd")}, nil
}

func (s systemdScope) systemctl(ctx context.Context, out io.Writer, args ...string) error {
	if s.user {
		args = append([]string{"--user"}, args...)
	}
	cmd := exec.CommandContext(ctx, "systemctl", args...) //nolint:gosec // fixed binary, generated unit names
	var errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = out, &errb
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return nil
}

// resetFailed clears the failed state systemd keeps for stopped units,
// one at a time: it errors on units systemd has already forgotten.
func (s systemdScope) resetFailed(ctx context.Context, services []string) {
	for _, svc := range services {
		_ = s.systemctl(ctx, io.Discard, "reset-failed", svc)
	}
}

// hostCaps detects the local host. A reachable Podman API gives the
// full picture; otherwise /proc and /sys are read directly.
func hostCaps(ctx context.Context, socket string) (runtime.Capabilities, *podman.Driver) {
	caps := runtime.Capabilities{
		RuntimeName: "podman", Rootless: os.Geteuid() != 0, UnprivilegedPortStart: -1,
	}
	if goruntime.GOOS == "linux" {
		caps.UnprivilegedPortStart = readIntFile("/proc/sys/net/ipv4/ip_unprivileged_port_start", -1)
		caps.SELinuxEnforcing = readIntFile("/sys/fs/selinux/enforce", 0) == 1
	}
	drv, err := podman.New(podman.Options{Socket: socket, Logger: slog.Default()})
	if err != nil {
		return caps, nil
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	detected, err := drv.DetectCapabilities(cctx)
	if err != nil {
		slog.Debug("podman API not reachable; using local host detection", "err", err)
		return caps, nil
	}
	return detected, drv
}

func readIntFile(path string, def int) int {
	b, err := os.ReadFile(path) //nolint:gosec // fixed /proc and /sys paths
	if err != nil {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return def
	}
	return n
}

func runDeploy(ctx context.Context, out, errOut io.Writer, release, ref string, cf *chartFlags, sf *systemdFlags) error {
	if goruntime.GOOS != "linux" && sf.outputDir == "" {
		return errors.New("--target systemd installs units only on Linux; pass --output-dir to just generate them")
	}
	rec, err := lookupRelease(release)
	if err != nil {
		return err
	}
	if rec.live() && rec.base.Target != state.TargetSystemd {
		return fmt.Errorf("release %s (revision %d) is running through the runtime API; run `kube-compose uninstall %s` first",
			release, rec.base.Number, release)
	}
	p, err := prepare(ctx, errOut, ref, cf, sf.strict, rec)
	if err != nil {
		return err
	}
	rel := p.l.release
	store, err := openStore()
	if err != nil {
		return err
	}
	lock, err := store.TryLock(rel.Name, state.LockOptions{Owner: "kube-compose deploy"})
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	if err := rec.unchanged(); err != nil {
		return err
	}
	var prevCfg *quadlet.Config
	if prev, err := store.DeployedRevision(rel.Name); err == nil && prev.Target == state.TargetSystemd {
		var c quadlet.Config
		if err := json.Unmarshal(prev.TargetConfig, &c); err == nil {
			prevCfg = &c
		}
	}

	scope, err := defaultScope()
	if err != nil {
		return err
	}
	if sf.outputDir != "" {
		if scope.unitDir, err = filepath.Abs(sf.outputDir); err != nil {
			return err
		}
	}
	caps, drv := hostCaps(ctx, sf.socket)
	if err := reconcile.CheckHostPorts(caps, sf.ingressHTTP, sf.ingressTLS); err != nil {
		return err
	}
	data, err := dataDir()
	if err != nil {
		return err
	}
	cfg, err := systemdConfig(ctx, rel.Name, sf, caps, drv, prevCfg, data, scope)
	if err != nil {
		return err
	}
	l, err := reconcile.NewLayout(reconcile.NetworkName(rel.Name), netip.MustParsePrefix(cfg.Subnet),
		reconcile.VIPMode(cfg.VIPMode), netip.MustParsePrefix(cfg.ServiceCIDR))
	if err != nil {
		return err
	}
	vips, err := store.AllocateVIPs(rel.Name, l.ServiceCIDR.String(), reconcile.ServiceKeys(rel))
	if errors.Is(err, state.ErrCIDRChanged) {
		return fmt.Errorf("%w: run `kube-compose uninstall %s` to change the VIP mode", err, rel.Name)
	} else if err != nil {
		return err
	}
	res, err := quadlet.Compile(&quadlet.Input{
		Release: rel, VIPs: vips, Config: cfg,
		Warn: func(msg string, args ...any) { slog.Warn(msg, args...) },
	})
	if err != nil {
		return err
	}
	for _, s := range res.Skipped {
		fmt.Fprintf(errOut, "WARN skipped %s\n", s)
	}
	if err := quadlet.Materialize(res, rel, cfg); err != nil {
		if errors.Is(err, materializer.ErrSecretsOnDisk) {
			return fmt.Errorf("%w\nhint: Secrets need a tmpfs directory (--secret-dir); pass --allow-disk-secrets to accept disk storage", err)
		}
		return err
	}
	gen, err := reconcile.ReadGeneration(filepath.Join(cfg.CtrlConfigDir, ctrlv1.ConfigFileName))
	if err != nil {
		return err
	}
	res.CtrlConfig.Generation = gen + 1
	if err := reconcile.WriteCtrlConfig(cfg.CtrlConfigDir, res.CtrlConfig); err != nil {
		return err
	}
	wr, err := quadlet.WriteUnits(scope.unitDir, rel.Name, res.Units)
	if err != nil {
		return err
	}

	rev := reconcile.NewRevision(&reconcile.Input{Rendered: p.l.rendered, Release: rel, Plan: p.plan, Upgrade: p.upgrade})
	rev.Target = state.TargetSystemd
	if rev.TargetConfig, err = json.Marshal(cfg); err != nil {
		return err
	}
	if rev.CtrlConfig, err = json.Marshal(res.CtrlConfig); err != nil {
		return err
	}
	created, err := store.CreateRevision(rev)
	if err != nil {
		return err
	}
	desc := "Install complete (systemd)"
	if p.upgrade {
		desc = "Upgrade complete (systemd)"
	}
	if err := store.SetStatus(rel.Name, created.Number, state.StatusDeployed, desc); err != nil {
		return err
	}
	if _, err := store.PruneVIPs(rel.Name, keysOf(vips)); err != nil {
		return err
	}

	fmt.Fprintf(out, "release %s revision %d: %d units in %s (%d created, %d updated, %d unchanged, %d removed)\n",
		rel.Name, created.Number, len(res.Units), scope.unitDir, len(wr.Created), len(wr.Updated), len(wr.Unchanged), len(wr.Removed))
	for _, n := range wr.Removed {
		fmt.Fprintf(out, "  removed %s\n", n)
	}
	services := res.Services()
	if *sf.daemonReload {
		// Pods and containers whose units were removed keep running
		// until stopped: Pods first, which stops their containers.
		var gone []string
		for _, ext := range []string{".pod", ".container"} {
			for _, n := range wr.Removed {
				if filepath.Ext(n) == ext {
					gone = append(gone, quadlet.ServiceName(n))
				}
			}
		}
		for _, svc := range gone {
			if err := scope.systemctl(ctx, io.Discard, "stop", svc); err != nil {
				fmt.Fprintf(errOut, "warning: %v\n", err)
			}
		}
		if err := scope.systemctl(ctx, out, "daemon-reload"); err != nil {
			return err
		}
		// Containers killed after their grace period end "failed".
		scope.resetFailed(ctx, gone)
	} else {
		fmt.Fprintf(out, "next: systemctl %sdaemon-reload\n", userFlag(scope))
	}
	if sf.start {
		if !*sf.daemonReload {
			return errors.New("--start needs --daemon-reload")
		}
		restart := res.ChangedPods(wr.Updated)
		for _, svc := range services {
			verb := "start"
			if restart[svc] {
				verb = "restart"
			}
			if err := scope.systemctl(ctx, out, verb, svc); err != nil {
				return err
			}
		}
		fmt.Fprintf(out, "started %d Pods (kc-ctrl %s)\n", len(services), l.CtrlIP)
	} else {
		fmt.Fprintf(out, "next: systemctl %sstart %s\n", userFlag(scope), strings.Join(services, " "))
	}
	if scope.user && sf.outputDir == "" && !lingering() {
		fmt.Fprintf(out, "hint: run `loginctl enable-linger %s` so the units start at boot without a login session\n", currentUser())
	}
	return nil
}

// lingering reports whether systemd starts this user's manager at boot.
func lingering() bool {
	_, err := os.Stat(filepath.Join("/var/lib/systemd/linger", currentUser()))
	return err == nil
}

func userFlag(s systemdScope) string {
	if s.user {
		return "--user "
	}
	return ""
}

func currentUser() string {
	if u := os.Getenv("USER"); u != "" {
		return u
	}
	return strconv.Itoa(os.Getuid())
}

func keysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// systemdConfig resolves the compiler configuration. The subnet and VIP
// mode of an existing deployment are kept, so Pod and Service IPs stay
// stable across upgrades.
func systemdConfig(ctx context.Context, release string, sf *systemdFlags, caps runtime.Capabilities, drv *podman.Driver,
	prev *quadlet.Config, data string, scope systemdScope) (quadlet.Config, error) {
	secretRoot := sf.secretDir
	if secretRoot == "" {
		secretRoot = materializer.DefaultSecretRoot()
	}
	secretRoot, err := filepath.Abs(secretRoot)
	if err != nil {
		return quadlet.Config{}, err
	}
	exe, err := os.Executable()
	if err != nil {
		return quadlet.Config{}, err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return quadlet.Config{}, err
	}
	dbPath, err := statePath()
	if err != nil {
		return quadlet.Config{}, err
	}
	sysDir := filepath.Join(data, "systemd", release)
	cfg := quadlet.Config{
		ServiceCIDR:      sf.serviceCIDR,
		CtrlImage:        sf.ctrlImage,
		CtrlConfigDir:    filepath.Join(sysDir, "ctrl"),
		ConfigRoot:       filepath.Join(sysDir, "volumes"),
		SecretRoot:       secretRoot,
		AllowDiskSecrets: sf.allowDiskSecrets,
		PodmanPath:       sf.podmanPath,
		PrepareCommand:   []string{exe, "systemd-prepare", release, "--state", dbPath},
		SELinux:          caps.SELinuxEnforcing,
		Rootless:         caps.Rootless,
		IngressHTTPPort:  sf.ingressHTTP,
		IngressHTTPSPort: sf.ingressTLS,
		UnitDir:          scope.unitDir,
	}
	if _, err := netip.ParsePrefix(cfg.ServiceCIDR); err != nil {
		return cfg, fmt.Errorf("--service-cidr: %w", err)
	}
	mode := reconcile.VIPMode(sf.vipMode)
	switch mode {
	case reconcile.VIPModeAuto, reconcile.VIPModeRoute, reconcile.VIPModeSecondary:
	default:
		return cfg, fmt.Errorf("--vip-mode %q: want auto, route or secondary", sf.vipMode)
	}
	if prev != nil && prev.Subnet != "" {
		if mode != reconcile.VIPModeAuto && string(mode) != prev.VIPMode {
			return cfg, fmt.Errorf("release %s uses --vip-mode=%s; uninstall it first to change the mode", release, prev.VIPMode)
		}
		cfg.Subnet, cfg.VIPMode = prev.Subnet, prev.VIPMode
		if prev.ServiceCIDR != "" {
			cfg.ServiceCIDR = prev.ServiceCIDR
		}
		return cfg, nil
	}
	cfg.VIPMode = string(reconcile.ResolveMode(mode, caps))
	if mode == reconcile.VIPModeRoute && !caps.SupportsNetavarkRoutes && drv != nil {
		return cfg, errors.New("--vip-mode=route needs Netavark static route support; use --vip-mode=secondary")
	}
	used := []netip.Prefix{netip.MustParsePrefix(cfg.ServiceCIDR)}
	if drv != nil {
		subnets, err := drv.UsedSubnets(ctx)
		if err != nil {
			return cfg, err
		}
		used = append(used, subnets...)
	}
	subnet, err := reconcile.PickSubnet(reconcile.DefaultSubnetPool, release, used)
	if err != nil {
		return cfg, err
	}
	cfg.Subnet = subnet.String()
	return cfg, nil
}

func runUndeploy(ctx context.Context, out io.Writer, release string, sf *systemdFlags) error {
	store, err := openStore()
	if err != nil {
		return err
	}
	lock, err := store.TryLock(release, state.LockOptions{Owner: "kube-compose uninstall"})
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	rev, err := store.DeployedRevision(release)
	if err != nil {
		return fmt.Errorf("release %s: %w", release, err)
	}
	if rev.Target != state.TargetSystemd {
		return fmt.Errorf("release %s is not deployed as systemd units", release)
	}
	var cfg quadlet.Config
	if err := json.Unmarshal(rev.TargetConfig, &cfg); err != nil {
		return fmt.Errorf("release %s revision %d: %w", release, rev.Number, err)
	}
	scope, err := defaultScope()
	if err != nil {
		return err
	}
	// systemd only reads the default directory: units written elsewhere
	// (--output-dir) are removed without calling systemctl.
	reload := cfg.UnitDir == "" || cfg.UnitDir == scope.unitDir
	if sf.daemonReload != nil {
		reload = *sf.daemonReload
	}
	if cfg.UnitDir != "" {
		scope.unitDir = cfg.UnitDir
	}
	// Stop Pods (their containers are BindsTo= them) before the units
	// go: applications first, kc-ctrl, then the network and volumes.
	var all []string
	if reload {
		var pods, rest []string
		entries, _ := os.ReadDir(scope.unitDir)
		for _, e := range entries {
			if owner, _ := quadlet.UnitRelease(filepath.Join(scope.unitDir, e.Name())); owner != release {
				continue
			}
			svc := quadlet.ServiceName(e.Name())
			all = append(all, svc)
			switch filepath.Ext(e.Name()) {
			case ".pod":
				pods = append(pods, svc)
			case ".network", ".volume":
				rest = append(rest, svc)
			}
		}
		quadlet.CtrlFirst(pods)
		slices.Reverse(pods)
		for _, svc := range append(pods, rest...) {
			if err := scope.systemctl(ctx, io.Discard, "stop", svc); err != nil {
				fmt.Fprintf(out, "warning: %v\n", err)
			}
		}
	}
	removed, err := quadlet.RemoveUnits(scope.unitDir, release)
	if err != nil {
		return err
	}
	if reload {
		if err := scope.systemctl(ctx, out, "daemon-reload"); err != nil {
			return err
		}
		// Containers killed after their grace period end "failed";
		// forget them with their units.
		scope.resetFailed(ctx, all)
	}
	m, err := materializer.New(materializer.Options{ConfigRoot: cfg.ConfigRoot, SecretRoot: cfg.SecretRoot, AllowDiskSecrets: true})
	if err != nil {
		return err
	}
	if err := m.RemoveRelease(release); err != nil {
		return err
	}
	if cfg.CtrlConfigDir != "" {
		if err := os.RemoveAll(filepath.Dir(cfg.CtrlConfigDir)); err != nil {
			return err
		}
	}
	// Runtime leftovers (the network and volumes outlive their units).
	if _, drv := hostCaps(ctx, sf.socket); drv != nil {
		vols, err := drv.ListVolumes(ctx, release)
		if err != nil {
			return err
		}
		for _, v := range vols {
			labels, err := drv.VolumeLabels(ctx, v)
			if err != nil || labels[quadlet.LabelTarget] != quadlet.TargetSystemd {
				continue
			}
			if labels[runtime.LabelRole] == "pvc" && !sf.volumes {
				continue
			}
			if err := drv.RemoveVolume(ctx, v); err != nil {
				return err
			}
		}
		if err := drv.RemoveNetwork(ctx, reconcile.NetworkName(release)); err != nil && !errors.Is(err, runtime.ErrNotFound) {
			return err
		}
	} else {
		fmt.Fprintf(out, "note: Podman API not reachable; network %s and volumes were left in place\n", reconcile.NetworkName(release))
	}
	if _, err := store.PruneVIPs(release, nil); err != nil {
		return err
	}
	if sf.keepHistory {
		err = store.SetStatus(release, rev.Number, state.StatusUninstalled, "Uninstallation complete (systemd)")
	} else {
		err = store.DeleteRelease(release)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "release %q uninstalled: %d units removed from %s\n", release, len(removed), scope.unitDir)
	return nil
}

func newSystemdPrepareCmd() *cobra.Command {
	var dbPath string
	cmd := &cobra.Command{
		Use:    "systemd-prepare <release>",
		Short:  "Rebuild a systemd release's ConfigMap and Secret files (run by its .network unit at boot)",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if dbPath == "" {
				p, err := statePath()
				if err != nil {
					return err
				}
				dbPath = p
			}
			store, err := state.Open(dbPath, state.Options{})
			if err != nil {
				return err
			}
			return systemdPrepare(store, args[0])
		},
	}
	cmd.Flags().StringVar(&dbPath, "state", "", "state database path")
	return cmd
}

// systemdPrepare re-materializes the deployed systemd revision's host
// files from the state database.
func systemdPrepare(store *state.Store, release string) error {
	rev, err := store.DeployedRevision(release)
	if err != nil {
		return fmt.Errorf("release %s: %w", release, err)
	}
	if rev.Target != state.TargetSystemd {
		return fmt.Errorf("release %s revision %d is not a systemd deployment", release, rev.Number)
	}
	var cfg quadlet.Config
	if err := json.Unmarshal(rev.TargetConfig, &cfg); err != nil {
		return fmt.Errorf("release %s revision %d: %w", release, rev.Number, err)
	}
	_, rel, err := reconcile.DecodeRevision(rev)
	if err != nil {
		return err
	}
	_, vips, err := store.VIPs(release)
	if err != nil {
		return err
	}
	res, err := quadlet.Compile(&quadlet.Input{Release: rel, VIPs: vips, Config: cfg})
	if err != nil {
		return err
	}
	return quadlet.Materialize(res, rel, cfg)
}
