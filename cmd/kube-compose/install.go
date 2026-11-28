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
	"path/filepath"
	goruntime "runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/kube-compose/kube-compose/internal/helm"
	"github.com/kube-compose/kube-compose/internal/k8s"
	"github.com/kube-compose/kube-compose/internal/materializer"
	"github.com/kube-compose/kube-compose/internal/reconcile"
	"github.com/kube-compose/kube-compose/internal/runtime/docker"
	"github.com/kube-compose/kube-compose/internal/runtime/podman"
	"github.com/kube-compose/kube-compose/internal/state"
	"github.com/kube-compose/kube-compose/internal/version"
)

// runtimeFlags select and configure the container runtime.
type runtimeFlags struct {
	runtime          string
	socket           string
	ctrlImage        string
	allowDiskSecrets bool
	secretDir        string
	timeout          time.Duration
	lockTimeout      time.Duration
}

func (f *runtimeFlags) register(fs *pflag.FlagSet) {
	fs.StringVar(&f.runtime, "runtime", envOr("KUBE_COMPOSE_RUNTIME", "podman"), "container runtime: podman or docker (env KUBE_COMPOSE_RUNTIME)")
	fs.StringVar(&f.socket, "socket", "", "runtime API socket (default: auto-detect, honoring CONTAINER_HOST for podman and DOCKER_HOST for docker)")
	fs.StringVar(&f.ctrlImage, "ctrl-image", envOr("KUBE_COMPOSE_CTRL_IMAGE", defaultCtrlImage()), ctrlImageUsage)
	fs.BoolVar(&f.allowDiskSecrets, "allow-disk-secrets", false, "allow Secret volumes on a non-tmpfs filesystem")
	fs.StringVar(&f.secretDir, "secret-dir", "", "directory for Secret volumes (default: tmpfs under $XDG_RUNTIME_DIR)")
	fs.DurationVar(&f.timeout, "timeout", 5*time.Minute, "timeout for each readiness wait")
	fs.DurationVar(&f.lockTimeout, "lock-timeout", 0,
		"wait this long for another kube-compose command holding the release lock (0 = fail at once)")
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func defaultCtrlImage() string { return version.CtrlImage }

// ctrlImageUsage describes --ctrl-image.
const ctrlImageUsage = "kc-ctrl image; pulled if the runtime does not have it, " +
	"or name a locally built one (env KUBE_COMPOSE_CTRL_IMAGE)"

// dataDirEnv relocates the data directory (state database, ConfigMap
// volumes, kc-ctrl configuration).
const dataDirEnv = "KUBE_COMPOSE_DATA_DIR"

// dataDir is $KUBE_COMPOSE_DATA_DIR, else $XDG_DATA_HOME/kube-compose
// (or /var/lib/kube-compose as root).
func dataDir() (string, error) {
	if d := os.Getenv(dataDirEnv); d != "" {
		return filepath.Abs(d)
	}
	root, err := materializer.DefaultConfigRoot()
	if err != nil {
		return "", err
	}
	return filepath.Dir(root), nil
}

// secretRoot picks the Secret volume directory. macOS has no tmpfs and
// /run is not shared with Podman Machine, so Secrets there live under the
// (VM-shared) data directory and need --allow-disk-secrets.
func (f *runtimeFlags) secretRoot(data string) string {
	if f.secretDir != "" {
		return f.secretDir
	}
	if goruntime.GOOS == "darwin" && os.Getenv("XDG_RUNTIME_DIR") == "" {
		return filepath.Join(data, "secrets")
	}
	return materializer.DefaultSecretRoot()
}

type deployFlags struct {
	vipMode     string
	serviceCIDR string
	devMounts   []string
	strict      bool
	ingressHTTP int32
	ingressTLS  int32
	// ingressFlags is the flag set holding the Ingress port flags, to
	// tell an explicit 0 from "not given".
	ingressFlags *pflag.FlagSet
}

func (f *deployFlags) register(fs *pflag.FlagSet) {
	fs.StringVar(&f.vipMode, "vip-mode", string(reconcile.VIPModeAuto),
		"how Pods reach Service IPs: auto, route (Netavark static route) or secondary (secondary IPs on kc-ctrl)")
	fs.StringVar(&f.serviceCIDR, "service-cidr", state.DefaultServiceCIDR, "Service virtual IP CIDR (route mode)")
	fs.StringArrayVar(&f.devMounts, "dev-mount", nil, "bind a host path into a container: <workload>/<container>=<host>:<dest> (repeatable)")
	fs.BoolVar(&f.strict, "strict", false, "fail if the chart uses unsupported resources or fields")
	f.registerIngress(fs)
}

func (f *deployFlags) registerIngress(fs *pflag.FlagSet) {
	f.ingressFlags = fs
	fs.Int32Var(&f.ingressHTTP, "ingress-http-port", 0,
		"publish kc-ctrl's HTTP Ingress on this host port (0 = not published; default: keep the running release's port)")
	fs.Int32Var(&f.ingressTLS, "ingress-https-port", 0,
		"publish kc-ctrl's HTTPS Ingress on this host port (0 = not published; default: keep the running release's port)")
}

// ingressPorts returns the Ingress host ports for reconcile.Options;
// a flag that was not given keeps the running kc-ctrl's port.
func (f *deployFlags) ingressPorts() (int32, int32) {
	port := func(name string, v int32) int32 {
		if f.ingressFlags != nil && !f.ingressFlags.Changed(name) {
			return reconcile.IngressPortKeep
		}
		return v
	}
	return port("ingress-http-port", f.ingressHTTP), port("ingress-https-port", f.ingressTLS)
}

// openDriver connects to the selected runtime.
func (f *runtimeFlags) openDriver() (reconcile.Runtime, error) {
	return openRuntime(f.runtime, f.socket)
}

// openRuntime returns the driver for a runtime name.
func openRuntime(name, socket string) (reconcile.Runtime, error) {
	switch name {
	case "podman":
		return podman.New(podman.Options{Socket: socket, Logger: slog.Default()})
	case "docker":
		return docker.New(docker.Options{Socket: socket, Logger: slog.Default()})
	}
	return nil, fmt.Errorf("--runtime %q: want podman or docker", name)
}

// statePath is the release state database location.
func statePath() (string, error) {
	if d := os.Getenv(dataDirEnv); d != "" {
		abs, err := filepath.Abs(d)
		return filepath.Join(abs, state.DBFileName), err
	}
	return state.DefaultPath()
}

// openStore opens the release state database.
func openStore() (*state.Store, error) {
	dbPath, err := statePath()
	if err != nil {
		return nil, err
	}
	return state.Open(dbPath, state.Options{})
}

// newDeployer builds a Deployer for the selected runtime.
func newDeployer(rf *runtimeFlags, df *deployFlags, out io.Writer) (*reconcile.Deployer, error) {
	drv, err := rf.openDriver()
	if err != nil {
		return nil, err
	}
	data, err := dataDir()
	if err != nil {
		return nil, err
	}
	m, err := materializer.New(materializer.Options{
		ConfigRoot: filepath.Join(data, "volumes"), SecretRoot: rf.secretRoot(data), AllowDiskSecrets: rf.allowDiskSecrets,
	})
	if err != nil {
		return nil, err
	}
	store, err := openStore()
	if err != nil {
		return nil, err
	}
	opts := reconcile.Options{
		Runtime: drv, Store: store, Materializer: m, CtrlImage: rf.ctrlImage,
		CtrlConfigRoot: filepath.Join(data, "ctrl"), Timeout: rf.timeout, LockTimeout: rf.lockTimeout,
		Logger: slog.Default(), Out: out,
	}
	if df != nil {
		opts.IngressHTTPPort, opts.IngressHTTPSPort = df.ingressPorts()
	}
	if df != nil && df.vipMode != "" {
		opts.VIPMode = reconcile.VIPMode(df.vipMode)
		switch opts.VIPMode {
		case reconcile.VIPModeAuto, reconcile.VIPModeRoute, reconcile.VIPModeSecondary:
		default:
			return nil, fmt.Errorf("--vip-mode %q: want auto, route or secondary", df.vipMode)
		}
		if opts.ServiceCIDR, err = netip.ParsePrefix(df.serviceCIDR); err != nil {
			return nil, fmt.Errorf("--service-cidr: %w", err)
		}
		for _, s := range df.devMounts {
			dm, err := reconcile.ParseDevMount(s)
			if err != nil {
				return nil, err
			}
			opts.DevMounts = append(opts.DevMounts, dm)
		}
	}
	return reconcile.New(opts)
}

// releaseRecord is what the state database knows about a release before
// a command changes it.
type releaseRecord struct {
	name string
	// latest is the newest revision, nil when there is no history.
	latest *state.Revision
	// base is the revision an upgrade builds on (the deployed one, else
	// the latest); nil unless the release is live.
	base *state.Revision
}

// live reports whether the release is installed (possibly failed).
func (r releaseRecord) live() bool {
	return r.latest != nil && r.latest.Status != state.StatusUninstalled
}

func lookupRelease(name string) (releaseRecord, error) {
	rec := releaseRecord{name: name}
	store, err := openStore()
	if err != nil {
		return rec, err
	}
	latest, err := store.LatestRevision(name)
	if errors.Is(err, state.ErrNotFound) {
		return rec, nil
	} else if err != nil {
		return rec, err
	}
	rec.latest = &latest
	if !rec.live() {
		return rec, nil
	}
	base, err := store.DeployedRevision(name)
	if errors.Is(err, state.ErrNotFound) {
		base = latest
	} else if err != nil {
		return rec, err
	}
	rec.base = &base
	return rec, nil
}

// unchanged fails if another command added or removed a revision since r
// was read; it runs under the release lock.
func (r releaseRecord) unchanged() error {
	now, err := lookupRelease(r.name)
	if err != nil {
		return err
	}
	number := func(x releaseRecord) int {
		if x.latest == nil {
			return 0
		}
		return x.latest.Number
	}
	if number(now) != number(r) || now.live() != r.live() {
		return fmt.Errorf("release %s changed while the chart was rendering; run the command again", r.name)
	}
	return nil
}

// decodeValues reads recorded values, keeping integers integral.
func decodeValues(raw json.RawMessage) (map[string]any, error) {
	var m map[string]any
	if len(raw) == 0 {
		return m, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("decode recorded values: %w", err)
	}
	var walk func(any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case map[string]any:
			for k, e := range x {
				x[k] = walk(e)
			}
		case []any:
			for i, e := range x {
				x[i] = walk(e)
			}
		case json.Number:
			if n, err := x.Int64(); err == nil {
				return n
			}
			if f, err := x.Float64(); err == nil {
				return f
			}
		}
		return v
	}
	walk(m)
	return m, nil
}

func previousValues(rev state.Revision) (*helm.PreviousValues, error) {
	explicit := rev.ExplicitValues
	if len(explicit) == 0 {
		// Revisions recorded before explicit values were kept.
		explicit = rev.Values
	}
	var (
		p   helm.PreviousValues
		err error
	)
	if p.Explicit, err = decodeValues(explicit); err != nil {
		return nil, err
	}
	p.Computed, err = decodeValues(rev.ComputedValues)
	return &p, err
}

// prepared is a chart rendered and planned for apply.
type prepared struct {
	l       *loaded
	plan    *k8s.Plan
	upgrade bool
}

// prepare renders a chart for the release described by rec (as an
// upgrade, with the previous values and namespace, when it is live),
// plans it and prints lint findings.
func prepare(ctx context.Context, errOut io.Writer, ref string, cf *chartFlags, strict bool, rec releaseRecord) (*prepared, error) {
	cf.release, cf.upgrade = rec.name, rec.live()
	if rec.live() {
		if ns := rec.base.Namespace; ns != "" {
			if cf.flags != nil && cf.flags.Changed("namespace") && cf.namespace != ns {
				return nil, fmt.Errorf("release %s is in namespace %q, not %q", rec.name, ns, cf.namespace)
			}
			cf.namespace = ns
		}
		var err error
		if cf.previous, err = previousValues(*rec.base); err != nil {
			return nil, err
		}
	}
	l, err := cf.load(ctx, ref, errOut)
	if err != nil {
		return nil, err
	}
	plan, err := k8s.BuildPlan(l.release, k8s.PlanOptions{Upgrade: cf.upgrade})
	if err != nil {
		return nil, err
	}
	report := k8s.Lint(l.release, plan)
	for _, d := range report.Diagnostics {
		if d.Severity != k8s.SeverityInfo {
			fmt.Fprintln(errOut, d.String())
		}
	}
	if err := report.Err(strict); err != nil {
		return nil, err
	}
	return &prepared{l: l, plan: plan, upgrade: cf.upgrade}, nil
}

// valueFlags are the value reuse options of an upgrade.
type valueFlags struct {
	reset, reuse, resetThenReuse bool
}

func (f *valueFlags) register(cmd *cobra.Command) {
	fs := cmd.Flags()
	fs.BoolVar(&f.reset, "reset-values", false, "use only the chart's values and those given now")
	fs.BoolVar(&f.reuse, "reuse-values", false, "merge the given values over the previous release's values and chart defaults")
	fs.BoolVar(&f.resetThenReuse, "reset-then-reuse-values", false,
		"take the chart's new defaults, then merge the previous and given values")
	cmd.MarkFlagsMutuallyExclusive("reset-values", "reuse-values", "reset-then-reuse-values")
}

func (f *valueFlags) strategy() helm.ValueStrategy {
	switch {
	case f.reset:
		return helm.ResetValues
	case f.reuse:
		return helm.ReuseValues
	case f.resetThenReuse:
		return helm.ResetThenReuseValues
	}
	return helm.ReuseIfNoneGiven
}

// releaseFlags are the options shared by install and upgrade.
type releaseFlags struct {
	cf              chartFlags
	rf              runtimeFlags
	df              deployFlags
	atomic          bool
	wait            bool
	dryRun          bool
	createNamespace bool
}

func (f *releaseFlags) register(fs *pflag.FlagSet) {
	f.cf.register(fs)
	f.rf.register(fs)
	f.df.register(fs)
	fs.BoolVar(&f.atomic, "rollback-on-failure", false,
		"roll back (or, for an install, uninstall) if the release fails; implies --wait")
	fs.BoolVar(&f.atomic, "atomic", false, "alias of --rollback-on-failure")
	fs.BoolVar(&f.wait, "wait", false, "wait until every Pod is Ready (bounded by --timeout)")
	fs.BoolVar(&f.dryRun, "dry-run", false, "render and print the manifests without changing anything")
	fs.BoolVar(&f.createNamespace, "create-namespace", false, "accepted for Helm compatibility; namespaces need no creation")
}

const rolloutHelp = `Changed Deployments roll out without downtime: up to maxSurge new Pods
start, kc-ctrl must report them past their startup and readiness probes,
then Service and Ingress endpoints move to them and the old Pods are drained
and sent SIGTERM (terminationGracePeriodSeconds). Hooks run in weight order
and honor helm.sh/hook-delete-policy.`

func newInstallCmd() *cobra.Command {
	var (
		f       releaseFlags
		replace bool
	)
	cmd := &cobra.Command{
		Use:   "install RELEASE CHART",
		Short: "Install a chart as a new release",
		Long: `Render a chart and run it: a project bridge network, the kc-ctrl management
Pod (Service DNS, Service IPs, Ingress, probes), PVC volumes, Helm hooks and
every Deployment, StatefulSet, DaemonSet and Pod. initContainers run in order
before the main containers; StatefulSet Pods start in ordinal order.

Use upgrade to change an installed release.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			rec, err := lookupRelease(args[0])
			if err != nil {
				return err
			}
			switch {
			case rec.live():
				return fmt.Errorf("cannot re-use a name that is still in use: release %s is %s; "+
					"use `kube-compose upgrade` or `kube-compose uninstall %s`", rec.name, rec.latest.Status, rec.name)
			case rec.latest != nil && !replace:
				return fmt.Errorf("cannot re-use a name that is still in use: release %s was uninstalled "+
					"with --keep-history; pass --replace", rec.name)
			}
			return deployRelease(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), args[1], &f, rec)
		},
	}
	f.register(cmd.Flags())
	cmd.Flags().BoolVar(&replace, "replace", false, "re-use the name of a release uninstalled with --keep-history")
	return cmd
}

func newUpgradeCmd() *cobra.Command {
	var (
		f       releaseFlags
		vf      valueFlags
		install bool
	)
	cmd := &cobra.Command{
		Use:   "upgrade RELEASE CHART",
		Short: "Upgrade a release",
		Long: `Render a chart and apply it to an installed release.

` + rolloutHelp + `

Without -f or --set flags the values given for the previous revision are
reused; with them, only the new ones apply (see --reuse-values and
--reset-then-reuse-values).`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			rec, err := lookupRelease(args[0])
			if err != nil {
				return err
			}
			if !rec.live() {
				if !install {
					return fmt.Errorf("%q has no deployed releases; use `kube-compose install` or pass --install", rec.name)
				}
				if !f.dryRun {
					fmt.Fprintf(cmd.OutOrStdout(), "Release %q does not exist. Installing it now.\n", rec.name)
				}
			}
			f.cf.strategy = vf.strategy()
			return deployRelease(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), args[1], &f, rec)
		},
	}
	f.register(cmd.Flags())
	vf.register(cmd)
	cmd.Flags().BoolVarP(&install, "install", "i", false, "install the release if it does not exist")
	return cmd
}

// deployRelease installs or upgrades the release of rec from a chart.
func deployRelease(ctx context.Context, out, errOut io.Writer, ref string, f *releaseFlags, rec releaseRecord) error {
	p, err := prepare(ctx, errOut, ref, &f.cf, f.df.strict, rec)
	if err != nil {
		return err
	}
	l := p.l
	if f.dryRun {
		status := state.StatusPendingInstall
		if p.upgrade {
			status = state.StatusPendingUpgrade
		}
		fmt.Fprintf(out, "NAME: %s\nNAMESPACE: %s\nSTATUS: %s (dry run: nothing was changed)\nMANIFEST:\n",
			l.release.Name, l.release.Namespace, status)
		return writeManifests(out, l.rendered, true)
	}
	dep, err := newDeployer(&f.rf, &f.df, out)
	if err != nil {
		return err
	}
	res, err := dep.Up(ctx, &reconcile.Input{
		Rendered: l.rendered, Release: l.release, Plan: p.plan, Upgrade: p.upgrade, Atomic: f.atomic, Wait: f.wait,
		Check: rec.unchanged,
	})
	if errors.Is(err, materializer.ErrSecretsOnDisk) {
		return fmt.Errorf("%w\nhint: Secret volumes need a tmpfs directory (--secret-dir); pass --allow-disk-secrets to accept disk storage", err)
	}
	if err != nil {
		return err
	}
	if p.upgrade {
		fmt.Fprintf(out, "Release %q has been upgraded.\n", l.release.Name)
	}
	store, err := openStore()
	if err != nil {
		return err
	}
	rev, err := store.GetRevision(l.release.Name, res.Revision)
	if err != nil {
		return err
	}
	writeSummary(out, rev)
	fmt.Fprintf(out, "PODS: %d (kc-ctrl %s)\n", len(res.Pods), res.Layout.CtrlIP)
	if p := res.IngressPorts; p[0] > 0 || p[1] > 0 {
		fmt.Fprintf(out, "INGRESS: published on host ports http=%d https=%d\n", p[0], p[1])
	}
	if notes := strings.TrimSpace(rev.Notes); notes != "" {
		fmt.Fprintf(out, "NOTES:\n%s\n", notes)
	}
	return nil
}

// writeSummary prints a revision as `helm status` heads it.
func writeSummary(w io.Writer, rev state.Revision) {
	fmt.Fprintf(w, "NAME: %s\nLAST DEPLOYED: %s\nNAMESPACE: %s\nSTATUS: %s\nREVISION: %d\nDESCRIPTION: %s\n",
		rev.Release, rev.UpdatedAt.Local().Format(time.ANSIC), rev.Namespace, rev.Status, rev.Number, oneLine(rev.Description))
}

func newUninstallCmd() *cobra.Command {
	var (
		rf             runtimeFlags
		opts           reconcile.DownOptions
		ignoreNotFound bool
		wait           bool
		daemonReload   bool
	)
	cmd := &cobra.Command{
		Use:     "uninstall RELEASE [RELEASE...]",
		Aliases: []string{"del", "delete", "un"},
		Short:   "Uninstall releases",
		Long: `Remove every runtime resource owned by a release and delete its history.
PersistentVolumeClaim volumes are kept unless --volumes is given. Resources
without kube-compose ownership labels are never touched.

A release deployed with "deploy --target systemd" has its units stopped and
removed.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var errs []error
			for _, name := range args {
				err := uninstall(cmd, name, &rf, opts, daemonReload)
				if ignoreNotFound && errors.Is(err, reconcile.ErrReleaseNotFound) {
					continue
				}
				errs = append(errs, err)
			}
			return errors.Join(errs...)
		},
	}
	fs := cmd.Flags()
	rf.register(fs)
	fs.BoolVar(&opts.KeepHistory, "keep-history", false, "keep the release history, marked uninstalled")
	fs.BoolVar(&ignoreNotFound, "ignore-not-found", false, "treat a missing release as success")
	fs.BoolVar(&wait, "wait", false, "accepted for Helm compatibility; uninstall always waits")
	fs.BoolVar(&opts.RemoveVolumes, "volumes", false, "also remove PersistentVolumeClaim volumes")
	fs.IntVar(&opts.Grace, "grace", -1, "seconds to wait for Pods to stop (default 10)")
	fs.BoolVar(&daemonReload, "daemon-reload", true,
		"systemd releases: stop units and run systemctl [--user] daemon-reload (default: true unless deployed with --output-dir)")
	return cmd
}

func uninstall(cmd *cobra.Command, name string, rf *runtimeFlags, opts reconcile.DownOptions, daemonReload bool) error {
	out := cmd.OutOrStdout()
	rec, err := lookupRelease(name)
	if err != nil {
		return err
	}
	if rec.live() && rec.base.Target == state.TargetSystemd {
		sf := systemdFlags{socket: rf.socket, volumes: opts.RemoveVolumes, keepHistory: opts.KeepHistory}
		if cmd.Flags().Changed("daemon-reload") {
			sf.daemonReload = &daemonReload
		}
		return runUndeploy(cmd.Context(), out, name, &sf)
	}
	dep, err := newDeployer(rf, nil, out)
	if err != nil {
		return err
	}
	if err := dep.Down(cmd.Context(), name, opts); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "release %q uninstalled\n", name)
	return err
}
