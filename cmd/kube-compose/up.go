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
}

func (f *runtimeFlags) register(fs *pflag.FlagSet) {
	fs.StringVar(&f.runtime, "runtime", envOr("KUBE_COMPOSE_RUNTIME", "podman"), "container runtime: podman")
	fs.StringVar(&f.socket, "socket", "", "runtime API socket (default: auto-detect, honoring CONTAINER_HOST)")
	fs.StringVar(&f.ctrlImage, "ctrl-image", envOr("KUBE_COMPOSE_CTRL_IMAGE", defaultCtrlImage()), "kc-ctrl image")
	fs.BoolVar(&f.allowDiskSecrets, "allow-disk-secrets", false, "allow Secret volumes on a non-tmpfs filesystem")
	fs.StringVar(&f.secretDir, "secret-dir", "", "directory for Secret volumes (default: tmpfs under $XDG_RUNTIME_DIR)")
	fs.DurationVar(&f.timeout, "timeout", 5*time.Minute, "timeout for each readiness wait")
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func defaultCtrlImage() string { return "localhost/kube-compose/kc-ctrl:" + version.Version }

// dataDir is $XDG_DATA_HOME/kube-compose (or the root equivalent).
func dataDir() (string, error) {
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
}

func (f *deployFlags) register(fs *pflag.FlagSet) {
	fs.StringVar(&f.vipMode, "vip-mode", string(reconcile.VIPModeAuto),
		"how Pods reach Service IPs: auto, route (Netavark static route) or secondary (secondary IPs on kc-ctrl)")
	fs.StringVar(&f.serviceCIDR, "service-cidr", state.DefaultServiceCIDR, "Service virtual IP CIDR (route mode)")
	fs.StringArrayVar(&f.devMounts, "dev-mount", nil, "bind a host path into a container: <workload>/<container>=<host>:<dest> (repeatable)")
	fs.BoolVar(&f.strict, "strict", false, "fail if the chart uses unsupported resources or fields")
}

// newDeployer builds a Deployer for the selected runtime.
func newDeployer(rf *runtimeFlags, df *deployFlags, out io.Writer) (*reconcile.Deployer, error) {
	if rf.runtime != "podman" {
		return nil, fmt.Errorf("--runtime %q is not supported yet (available: podman)", rf.runtime)
	}
	drv, err := podman.New(podman.Options{Socket: rf.socket, Logger: slog.Default()})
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
	dbPath, err := state.DefaultPath()
	if err != nil {
		return nil, err
	}
	store, err := state.Open(dbPath, state.Options{})
	if err != nil {
		return nil, err
	}
	opts := reconcile.Options{
		Runtime: drv, Store: store, Materializer: m, CtrlImage: rf.ctrlImage,
		CtrlConfigRoot: filepath.Join(data, "ctrl"), Timeout: rf.timeout, Logger: slog.Default(), Out: out,
	}
	if df != nil {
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
	p, err := state.DefaultPath()
	if err != nil {
		return false
	}
	s, err := state.Open(p, state.Options{})
	if err != nil {
		return false
	}
	_, err = s.DeployedRevision(release)
	return err == nil
}

func newUpCmd() *cobra.Command {
	var (
		cf chartFlags
		rf runtimeFlags
		df deployFlags
	)
	cmd := &cobra.Command{
		Use:   "up <chart>",
		Short: "Deploy a chart as Pods on the local container runtime",
		Long: `Render a chart and run it: a project bridge network, the kc-ctrl management
Pod (Service DNS, Service IPs, Ingress, probes), PVC volumes, Helm hooks and
every Deployment, StatefulSet, DaemonSet and Pod. initContainers run in order
before the main containers; StatefulSet Pods start in ordinal order.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runUp(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), args[0], &cf, &rf, &df)
		},
	}
	cf.register(cmd.Flags())
	rf.register(cmd.Flags())
	df.register(cmd.Flags())
	return cmd
}

func runUp(ctx context.Context, out, errOut io.Writer, ref string, cf *chartFlags, rf *runtimeFlags, df *deployFlags) error {
	l, err := cf.load(ctx, ref, errOut)
	if err != nil {
		return err
	}
	if !cf.upgrade && releaseDeployed(l.rendered.ReleaseName) {
		cf.upgrade = true
		if l, err = cf.load(ctx, ref, errOut); err != nil {
			return err
		}
	}
	plan, err := k8s.BuildPlan(l.release, k8s.PlanOptions{Upgrade: cf.upgrade})
	if err != nil {
		return err
	}
	report := k8s.Lint(l.release, plan)
	for _, d := range report.Diagnostics {
		if d.Severity != k8s.SeverityInfo {
			fmt.Fprintln(errOut, d.String())
		}
	}
	if err := report.Err(df.strict); err != nil {
		return err
	}
	dep, err := newDeployer(rf, df, out)
	if err != nil {
		return err
	}
	res, err := dep.Up(ctx, &reconcile.Input{Rendered: l.rendered, Release: l.release, Plan: plan, Upgrade: cf.upgrade})
	if errors.Is(err, materializer.ErrSecretsOnDisk) {
		return fmt.Errorf("%w\nhint: Secret volumes need a tmpfs directory (--secret-dir); pass --allow-disk-secrets to accept disk storage", err)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "release %s revision %d deployed: %d pods, kc-ctrl %s\n",
		l.release.Name, res.Revision, len(res.Pods), res.Layout.CtrlIP)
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
