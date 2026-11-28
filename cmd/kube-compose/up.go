package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	goruntime "runtime"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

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
	fs.StringVar(&f.ctrlImage, "ctrl-image", envOr("KUBE_COMPOSE_CTRL_IMAGE", defaultCtrlImage()), "kc-ctrl image")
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

func defaultCtrlImage() string { return "localhost/kube-compose/kc-ctrl:" + version.Version }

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

// releaseDeployed reports whether release has a deployed revision.
func releaseDeployed(release string) bool {
	s, err := openStore()
	if err != nil {
		return false
	}
	_, err = s.DeployedRevision(release)
	return err == nil
}

// upFlags are the rollout options of `up`.
type upFlags struct {
	atomic bool
	wait   bool
}

func newUpCmd() *cobra.Command {
	var (
		cf chartFlags
		rf runtimeFlags
		df deployFlags
		uf upFlags
	)
	cmd := &cobra.Command{
		Use:   "up <chart>",
		Short: "Deploy a chart as Pods on the local container runtime",
		Long: `Render a chart and run it: a project bridge network, the kc-ctrl management
Pod (Service DNS, Service IPs, Ingress, probes), PVC volumes, Helm hooks and
every Deployment, StatefulSet, DaemonSet and Pod. initContainers run in order
before the main containers; StatefulSet Pods start in ordinal order.

Running an existing release again upgrades it. Changed Deployments roll
out without downtime: up to maxSurge new Pods start, kc-ctrl must report
them past their startup and readiness probes, then Service and Ingress
endpoints move to them and the old Pods are drained and sent SIGTERM
(terminationGracePeriodSeconds). pre-/post-install and -upgrade hooks run
in weight order and honor helm.sh/hook-delete-policy.

With --atomic a failed upgrade (probe timeout, hook failure) is rolled back
to the previous revision, and a failed install is uninstalled.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runUp(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), args[0], &cf, &rf, &df, &uf)
		},
	}
	cf.register(cmd.Flags())
	rf.register(cmd.Flags())
	df.register(cmd.Flags())
	cmd.Flags().BoolVar(&uf.atomic, "atomic", false, "roll back (or uninstall) automatically if the release fails; implies --wait")
	cmd.Flags().BoolVar(&uf.wait, "wait", false, "wait until every Pod is Ready (bounded by --timeout)")
	return cmd
}

// prepared is a chart rendered and planned for apply.
type prepared struct {
	l       *loaded
	plan    *k8s.Plan
	upgrade bool
}

// prepare renders a chart (as an upgrade when the release is deployed),
// plans it and prints lint findings.
func prepare(ctx context.Context, errOut io.Writer, ref string, cf *chartFlags, strict bool) (*prepared, error) {
	l, err := cf.load(ctx, ref, errOut)
	if err != nil {
		return nil, err
	}
	upgrade := cf.upgrade
	if !upgrade && releaseDeployed(l.rendered.ReleaseName) {
		upgrade = true
		c := *cf
		c.upgrade = true
		if l, err = c.load(ctx, ref, errOut); err != nil {
			return nil, err
		}
	}
	plan, err := k8s.BuildPlan(l.release, k8s.PlanOptions{Upgrade: upgrade})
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
	return &prepared{l: l, plan: plan, upgrade: upgrade}, nil
}

func runUp(ctx context.Context, out, errOut io.Writer, ref string, cf *chartFlags, rf *runtimeFlags, df *deployFlags, uf *upFlags) error {
	p, err := prepare(ctx, errOut, ref, cf, df.strict)
	if err != nil {
		return err
	}
	l := p.l
	dep, err := newDeployer(rf, df, out)
	if err != nil {
		return err
	}
	res, err := dep.Up(ctx, &reconcile.Input{
		Rendered: l.rendered, Release: l.release, Plan: p.plan, Upgrade: p.upgrade, Atomic: uf.atomic, Wait: uf.wait,
	})
	if errors.Is(err, materializer.ErrSecretsOnDisk) {
		return fmt.Errorf("%w\nhint: Secret volumes need a tmpfs directory (--secret-dir); pass --allow-disk-secrets to accept disk storage", err)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "release %s revision %d deployed: %d pods, kc-ctrl %s\n",
		l.release.Name, res.Revision, len(res.Pods), res.Layout.CtrlIP)
	if p := res.IngressPorts; p[0] > 0 || p[1] > 0 {
		fmt.Fprintf(out, "ingress published on host ports http=%d https=%d\n", p[0], p[1])
	}
	return nil
}

func newDownCmd() *cobra.Command {
	var (
		rf      runtimeFlags
		volumes bool
		grace   int
	)
	cmd := &cobra.Command{
		Use:   "down <release>",
		Short: "Stop and remove a release's Pods, network and kc-ctrl",
		Long: `Remove every runtime resource owned by a release. PersistentVolumeClaim
volumes are kept unless --volumes is given. Resources without kube-compose
ownership labels are never touched.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dep, err := newDeployer(&rf, nil, cmd.OutOrStdout())
			if err != nil {
				return err
			}
			return dep.Down(cmd.Context(), args[0], reconcile.DownOptions{RemoveVolumes: volumes, Grace: grace})
		},
	}
	rf.register(cmd.Flags())
	cmd.Flags().BoolVar(&volumes, "volumes", false, "also remove PersistentVolumeClaim volumes")
	cmd.Flags().IntVar(&grace, "grace", -1, "seconds to wait for Pods to stop (default 10)")
	return cmd
}
