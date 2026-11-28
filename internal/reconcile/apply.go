package reconcile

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
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kube-compose/kube-compose/internal/ctrl/status"
	"github.com/kube-compose/kube-compose/internal/helm"
	"github.com/kube-compose/kube-compose/internal/k8s"
	"github.com/kube-compose/kube-compose/internal/materializer"
	"github.com/kube-compose/kube-compose/internal/runtime"
	"github.com/kube-compose/kube-compose/internal/state"
	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

// Runtime is a Driver plus the inspection helpers the deployer needs.
type Runtime interface {
	runtime.Driver
	InspectPod(ctx context.Context, podID string) (runtime.PodStatus, error)
	InspectNetwork(ctx context.Context, name string) (runtime.NetworkInfo, []runtime.Route, error)
	UsedSubnets(ctx context.Context) ([]netip.Prefix, error)
	ListVolumes(ctx context.Context, release string) ([]string, error)
	VolumeLabels(ctx context.Context, name string) (map[string]string, error)
}

// CtrlPodName is the Kubernetes-style name of the kc-ctrl Pod.
const CtrlPodName = "kc-ctrl"

// CtrlAdminAddr is kc-ctrl's admin listener. It is on loopback, where the
// runtime's exec API and healthcheck reach it.
const CtrlAdminAddr = "127.0.0.1:19090"

// Options configure a Deployer.
type Options struct {
	Runtime      Runtime
	Store        *state.Store
	Materializer *materializer.Materializer
	// CtrlImage is the kc-ctrl image reference.
	CtrlImage string
	// CtrlConfigRoot holds one ctrl-config directory per release.
	CtrlConfigRoot string
	VIPMode        VIPMode
	ServiceCIDR    netip.Prefix
	SubnetPool     netip.Prefix
	DevMounts      []DevMount
	// IngressHTTPPort and IngressHTTPSPort publish kc-ctrl's Ingress
	// listeners on the host. 0 means not published; IngressPortKeep
	// keeps the running kc-ctrl's port (none on a first install), so an
	// upgrade or rollback does not replace kc-ctrl just because the
	// flags were not repeated.
	IngressHTTPPort  int32
	IngressHTTPSPort int32
	// Timeout bounds each wait (kc-ctrl ready, Pod readiness). A
	// Deployment's progressDeadlineSeconds overrides it for its rollout.
	Timeout time.Duration
	// DrainDelay is how long a Pod removed from Service endpoints keeps
	// running before it is sent SIGTERM, so in-flight requests finish.
	DrainDelay time.Duration
	// PollInterval is how often kc-ctrl /status is polled.
	PollInterval time.Duration
	// LockTimeout is how long a command waits for the release lock held
	// by another kube-compose process; 0 fails at once.
	LockTimeout time.Duration
	Logger      *slog.Logger
	// Out receives human-readable progress.
	Out io.Writer
}

// Deployer applies releases to a runtime.
type Deployer struct {
	opts Options
	log  *slog.Logger
	out  io.Writer
}

// New returns a Deployer with defaults applied.
func New(opts Options) (*Deployer, error) {
	if opts.Runtime == nil || opts.Store == nil || opts.Materializer == nil {
		return nil, errors.New("reconcile: Runtime, Store and Materializer are required")
	}
	if opts.CtrlImage == "" || opts.CtrlConfigRoot == "" {
		return nil, errors.New("reconcile: CtrlImage and CtrlConfigRoot are required")
	}
	if !opts.ServiceCIDR.IsValid() {
		opts.ServiceCIDR = DefaultServiceCIDR
	}
	if !opts.SubnetPool.IsValid() {
		opts.SubnetPool = DefaultSubnetPool
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 5 * time.Minute
	}
	if opts.DrainDelay < 0 {
		opts.DrainDelay = 0
	} else if opts.DrainDelay == 0 {
		opts.DrainDelay = 2 * time.Second
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 250 * time.Millisecond
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Out == nil {
		opts.Out = io.Discard
	}
	return &Deployer{opts: opts, log: opts.Logger, out: opts.Out}, nil
}

func (d *Deployer) progress(format string, args ...any) {
	fmt.Fprintf(d.out, format+"\n", args...)
}

// Input is a rendered, decoded and planned release.
type Input struct {
	Rendered *helm.Rendered
	Release  *k8s.Release
	Plan     *k8s.Plan
	Upgrade  bool
	// Atomic rolls back to the previous deployed revision (or uninstalls
	// a first install) when the release fails. It implies Wait.
	Atomic bool
	// Wait blocks until every workload Pod is Ready.
	Wait bool
	// Check, if set, runs once the release lock is held; an error aborts
	// before anything changes.
	Check func() error
}

// Result summarizes an applied release.
type Result struct {
	Revision int
	Layout   *Layout
	// IngressPorts are kc-ctrl's published host ports (http, https; 0 =
	// not published).
	IngressPorts [2]int32
	Pods         []RunningPod
	Config       *ctrlv1.Config
	Diff         *DiffResult
}

// ErrRolledBack is wrapped by Up when --atomic rolled a failed release back.
var ErrRolledBack = errors.New("release failed and was rolled back")

// session is the state of one Up call.
type session struct {
	d       *Deployer
	in      *Input
	env     *Env
	layout  *Layout
	vips    map[string]netip.Addr
	caps    runtime.Capabilities
	gen     int64
	ctrlPod string
	cfgDir  string
	ingress [2]int32 // host ports: http, https

	// known maps "<runtime pod name>@<spec hash>" to the instance of the
	// current or a recent revision, so running Pods of older revisions
	// keep serving until they are replaced.
	known map[string]*PodInstance

	// ctx is the context of the whole Up call; watch streams kc-ctrl
	// /status within it.
	ctx   context.Context
	watch *ctrlWatch

	mu      sync.Mutex
	pods    map[string]RunningPod // runtime pod name -> pod
	desired map[string]bool       // runtime pod names to keep
	removed map[string]bool       // runtime pod names removed in this session
	cfg     *ctrlv1.Config
}

// Up deploys a release: project network, kc-ctrl, PVCs, hooks and
// workloads in plan order, then records a revision. Changed Deployments
// are rolled out without downtime: surge Pods must pass their startup and
// readiness probes in kc-ctrl before Service endpoints move to them and
// the old Pods are drained and stopped.
func (d *Deployer) Up(ctx context.Context, in *Input) (*Result, error) {
	rel := in.Release
	owner := "kube-compose install"
	if in.Upgrade {
		owner = "kube-compose upgrade"
	}
	lock, err := d.lock(ctx, rel.Name, owner)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Unlock() }()
	if in.Check != nil {
		if err := in.Check(); err != nil {
			return nil, err
		}
	}
	if err := CheckRuntimeTarget(d.opts.Store, rel.Name); err != nil {
		return nil, err
	}
	if err := d.checkRuntime(rel.Name); err != nil {
		return nil, err
	}
	if in.Atomic {
		in.Wait = true
	}

	prev, prevErr := d.opts.Store.DeployedRevision(rel.Name)
	newRev := NewRevision(in)
	newRev.Runtime = d.opts.Runtime.Name()
	rev, err := d.opts.Store.CreateRevision(newRev)
	if err != nil {
		return nil, err
	}
	res, err := d.up(ctx, in)
	if err == nil {
		err = lock.Lost()
	}
	if err == nil {
		res.Revision = rev.Number
		desc := "Install complete"
		if in.Upgrade {
			desc = "Upgrade complete"
		}
		if err := d.recordDeployed(rel.Name, rev.Number, res, desc); err != nil {
			return nil, err
		}
		return res, nil
	}
	verb := "Install"
	if in.Upgrade {
		verb = "Upgrade"
	}
	if ctx.Err() != nil {
		err = fmt.Errorf("%w: %w", ErrInterrupted, err)
	}
	_ = d.opts.Store.SetStatus(rel.Name, rev.Number, state.StatusFailed, fmt.Sprintf("%s failed: %v", verb, err))
	if !in.Atomic {
		return nil, err
	}
	// The failed rollout may have been interrupted; recovery must run to
	// completion regardless.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*d.opts.Timeout+time.Minute)
	defer cancel()
	if prevErr == nil {
		d.progress("release %s revision %d failed: %v", rel.Name, rev.Number, err)
		d.progress("rolling back to revision %d (--rollback-on-failure)", prev.Number)
		rb, rbErr := d.rollbackLocked(rctx, rel.Name, prev.Number)
		if rbErr != nil {
			return nil, fmt.Errorf("%w; rollback to revision %d also failed: %w", err, prev.Number, rbErr)
		}
		return nil, fmt.Errorf("%w: revision %d failed, revision %d restores revision %d: %w",
			ErrRolledBack, rev.Number, rb.Revision, prev.Number, err)
	}
	d.progress("release %s failed on install: %v; uninstalling (--rollback-on-failure)", rel.Name, err)
	if derr := d.down(rctx, rel.Name, DownOptions{Grace: 5}); derr != nil {
		return nil, fmt.Errorf("%w; uninstall also failed: %w", err, derr)
	}
	// Like Helm, a rolled-back install leaves no release behind.
	if derr := d.opts.Store.DeleteRelease(rel.Name); derr != nil {
		return nil, fmt.Errorf("%w; removing the release record also failed: %w", err, derr)
	}
	return nil, fmt.Errorf("%w (uninstalled): %w", ErrRolledBack, err)
}

// ErrInterrupted is wrapped by Up when its context was cancelled (SIGINT
// or SIGTERM) before the release finished.
var ErrInterrupted = errors.New("interrupted")

// lock takes the release lock. With Options.LockTimeout it waits for a
// concurrent kube-compose command to finish, reporting the holder once.
func (d *Deployer) lock(ctx context.Context, release, owner string) (*state.Lock, error) {
	opts := state.LockOptions{Owner: owner}
	l, err := d.opts.Store.TryLock(release, opts)
	var le *state.LockedError
	if err == nil || !errors.As(err, &le) {
		return l, err
	}
	if d.opts.LockTimeout <= 0 {
		return nil, fmt.Errorf("%w\nhint: pass --lock-timeout <duration> to wait for it", err)
	}
	d.progress("release %s is locked by %q (pid %d on %s); waiting up to %s",
		release, le.Holder.Owner, le.Holder.PID, le.Holder.Hostname, d.opts.LockTimeout)
	wctx, cancel := context.WithTimeout(ctx, d.opts.LockTimeout)
	defer cancel()
	l, err = d.opts.Store.Lock(wctx, release, opts)
	if err != nil && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) && errors.As(err, &le) {
		return nil, fmt.Errorf("timed out after %s waiting for the release lock: %w", d.opts.LockTimeout, le)
	}
	return l, err
}

// ErrRuntimeMismatch is returned when a command targets a release that
// another container runtime runs.
var ErrRuntimeMismatch = errors.New("release runs on another container runtime")

// checkRuntime fails when the latest live revision of release was
// applied by a different runtime: its Pods, network and volumes live
// there, and this runtime would start a second copy.
func (d *Deployer) checkRuntime(release string) error {
	rev, err := d.opts.Store.LatestRevision(release)
	if err != nil || rev.Target != "" || rev.Status == state.StatusUninstalled {
		return nil //nolint:nilerr // no live revision on a runtime API
	}
	have := rev.Runtime
	if have == "" {
		have = "podman" // revisions recorded before Docker support
	}
	if want := d.opts.Runtime.Name(); have != want {
		return fmt.Errorf("%w: %s (revision %d) runs on %s, not %s; pass --runtime %s, or `kube-compose uninstall %s --runtime %s` first",
			ErrRuntimeMismatch, release, rev.Number, have, want, have, release, have)
	}
	return nil
}

// ErrSystemdRelease is returned when a runtime-API command targets a
// release deployed as systemd Quadlet units.
var ErrSystemdRelease = errors.New("release is deployed as systemd units")

// CheckRuntimeTarget fails when release is deployed with
// `deploy --target systemd`: systemd owns its Pods and would restart
// whatever upgrade, rollback or uninstall changed through the runtime API.
func CheckRuntimeTarget(store *state.Store, release string) error {
	rev, err := store.DeployedRevision(release)
	if err != nil || rev.Target != state.TargetSystemd {
		return nil //nolint:nilerr // no deployed revision: nothing to protect
	}
	return fmt.Errorf("%w: %s (revision %d) is managed by systemd; use `kube-compose deploy --target systemd` "+
		"to change it or `kube-compose uninstall %s` to remove it", ErrSystemdRelease, release, rev.Number, release)
}

// NewRevision builds the pending revision record of a rendered release:
// chart metadata, values, manifests, spec hashes and the structured
// render that rollback and systemd-prepare decode again.
func NewRevision(in *Input) state.Revision {
	r := in.Rendered
	rev := state.Revision{Release: in.Release.Name, Namespace: in.Release.Namespace, Status: state.StatusPendingInstall}
	if in.Upgrade {
		rev.Status = state.StatusPendingUpgrade
	}
	if r != nil {
		if r.Chart != nil && r.Chart.Metadata != nil {
			rev.Chart, rev.ChartVersion, rev.AppVersion = r.Chart.Metadata.Name, r.Chart.Metadata.Version, r.Chart.Metadata.AppVersion
		}
		if b, err := json.Marshal(r.Values); err == nil {
			rev.Values = b
		}
		if b, err := json.Marshal(r.ExplicitValues); err == nil {
			rev.ExplicitValues = b
		}
		if b, err := json.Marshal(r.ComputedValues); err == nil {
			rev.ComputedValues = b
		}
		rev.Notes = r.Notes
		var m, h strings.Builder
		for _, x := range r.Manifests {
			fmt.Fprintf(&m, "---\n# Source: %s\n%s\n", x.Path, strings.TrimSpace(x.Content))
		}
		for _, x := range r.Hooks {
			fmt.Fprintf(&h, "---\n# Source: %s\n%s\n", x.Path, strings.TrimSpace(x.Manifest))
		}
		rev.Manifest, rev.Hooks = m.String(), h.String()
		if b, err := encodeRendered(r); err == nil {
			rev.Rendered = b
		}
	}
	if hashes, err := k8s.SpecHashes(in.Release); err == nil {
		rev.SpecHashes = hashes
	}
	return rev
}

func (d *Deployer) recordDeployed(release string, n int, res *Result, desc string) error {
	if res.Config != nil {
		if b, err := json.Marshal(res.Config); err == nil {
			if err := d.opts.Store.UpdateRevision(release, n, func(r *state.Revision) { r.CtrlConfig = b }); err != nil {
				return err
			}
		}
	}
	// SetStatus(deployed) supersedes every other deployed revision.
	return d.opts.Store.SetStatus(release, n, state.StatusDeployed, desc)
}

func (d *Deployer) up(ctx context.Context, in *Input) (_ *Result, retErr error) {
	rel := in.Release
	rt := d.opts.Runtime
	caps, err := rt.DetectCapabilities(ctx)
	if err != nil {
		return nil, err
	}
	s := &session{
		d: d, in: in, caps: caps, pods: map[string]RunningPod{}, desired: map[string]bool{},
		removed: map[string]bool{}, known: map[string]*PodInstance{}, ctx: ctx,
	}
	defer s.stopWatch()
	defer func() {
		if retErr != nil && ctx.Err() != nil {
			s.cleanupInterrupted()
		}
	}()
	existing, err := rt.ListPods(ctx, rel.Name)
	if err != nil {
		return nil, err
	}
	if err := s.resolveIngressPorts(existing); err != nil {
		return nil, err
	}
	if s.layout, err = d.ensureNetwork(ctx, rel, caps); err != nil {
		return nil, err
	}
	if s.vips, err = d.allocateVIPs(rel, s.layout); err != nil {
		return nil, err
	}
	s.env = &Env{
		Release: rel.Name, Namespace: rel.Namespace, Network: s.layout.Network, CtrlIP: s.layout.CtrlIP.String(),
		SELinux: caps.SELinuxEnforcing, Rootless: caps.Rootless, DevMounts: d.opts.DevMounts,
		Materializer: d.opts.Materializer,
		Warn:         func(msg string, args ...any) { d.log.Warn(msg, args...) },
	}
	s.cfgDir = filepath.Join(d.opts.CtrlConfigRoot, rel.Name)
	if s.gen, err = ReadGeneration(filepath.Join(s.cfgDir, ctrlv1.ConfigFileName)); err != nil {
		return nil, err
	}
	diff, err := ComputeDiff(rel, in.Plan, existing, d.opts.DevMounts)
	if err != nil {
		return nil, err
	}
	d.progress("plan: %s", diff.Summary())
	// Running Pods of this or a recent revision keep serving while the
	// rest of the release is applied.
	if err := s.seedRunning(existing); err != nil {
		return nil, err
	}
	if err := s.writeConfig(); err != nil {
		return nil, err
	}
	if err := s.ensureCtrl(ctx, existing); err != nil {
		return nil, err
	}
	for _, n := range in.Plan.Order() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := s.applyNode(ctx, n, existing); err != nil {
			return nil, err
		}
	}
	if err := s.removeOrphans(ctx, existing); err != nil {
		return nil, err
	}
	if err := s.publish(ctx); err != nil {
		return nil, err
	}
	if in.Wait {
		if err := s.waitAllReady(ctx); err != nil {
			return nil, err
		}
	}
	if _, err := d.opts.Store.PruneVIPs(rel.Name, keys(s.vips)); err != nil {
		return nil, err
	}
	res := &Result{Layout: s.layout, IngressPorts: s.ingress, Config: s.cfg, Diff: diff}
	for _, p := range s.pods {
		res.Pods = append(res.Pods, p)
	}
	sort.Slice(res.Pods, func(i, j int) bool { return res.Pods[i].Instance.PodName < res.Pods[j].Instance.PodName })
	return res, nil
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// cleanupInterrupted runs when Up's context was cancelled mid-rollout.
// Surge Pods that never became Service endpoints are removed and kc-ctrl
// gets a config without them, so the release keeps serving from the Pods
// it served before. Pods already receiving traffic are kept; the next
// `upgrade` reconciles them.
func (s *session) cleanupInterrupted() {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), time.Minute)
	defer cancel()
	s.mu.Lock()
	var pending []RunningPod
	for _, p := range s.pods {
		if p.Pending {
			pending = append(pending, p)
		}
	}
	s.mu.Unlock()
	if len(pending) == 0 {
		return
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].Instance.PodName < pending[j].Instance.PodName })
	s.d.progress("interrupted: removing %d surge pod(s) that never received traffic", len(pending))
	for _, p := range pending {
		st, err := s.d.opts.Runtime.InspectPod(ctx, p.ID)
		if errors.Is(err, runtime.ErrNotFound) {
			continue
		} else if err != nil {
			s.d.log.Warn("inspect surge pod", "pod", p.Instance.PodName, "err", err)
			continue
		}
		if err := s.destroy(ctx, st, 0); err != nil {
			s.d.log.Warn("remove surge pod", "pod", p.Instance.PodName, "err", err)
		}
	}
	if s.cfgDir != "" && s.layout != nil {
		if err := s.writeConfig(); err != nil {
			s.d.log.Warn("restore kc-ctrl config", "err", err)
		}
	}
}

// ---- network & VIPs ----

func (d *Deployer) ensureNetwork(ctx context.Context, rel *k8s.Release, caps runtime.Capabilities) (*Layout, error) {
	rt := d.opts.Runtime
	name := NetworkName(rel.Name)
	mode := ResolveMode(d.opts.VIPMode, caps)
	if mode == VIPModeRoute && !caps.SupportsNetavarkRoutes && d.opts.VIPMode == VIPModeRoute {
		return nil, errors.New("--vip-mode=route needs Netavark static route support; use --vip-mode=secondary")
	}
	info, _, err := rt.InspectNetwork(ctx, name)
	switch {
	case err == nil:
		if !runtime.Owned(info.Labels, rel.Name) {
			return nil, fmt.Errorf("network %s exists but is not owned by release %s: %w", name, rel.Name, runtime.ErrNotOwned)
		}
		subnet, perr := netip.ParsePrefix(info.Subnet)
		if perr != nil {
			return nil, fmt.Errorf("network %s: subnet %q: %w", name, info.Subnet, perr)
		}
		// The VIP mode of an existing network is fixed; changing it
		// requires `uninstall` first.
		existingMode := VIPMode(info.Labels[LabelVIPMode])
		if existingMode == "" {
			existingMode = mode
		}
		if d.opts.VIPMode != "" && d.opts.VIPMode != VIPModeAuto && d.opts.VIPMode != existingMode {
			return nil, fmt.Errorf("network %s uses --vip-mode=%s; run `kube-compose uninstall %s` to change it", name, existingMode, rel.Name)
		}
		return NewLayout(name, subnet, existingMode, d.opts.ServiceCIDR)
	case !errors.Is(err, runtime.ErrNotFound):
		return nil, err
	}
	used, err := rt.UsedSubnets(ctx)
	if err != nil {
		return nil, err
	}
	used = append(used, d.opts.ServiceCIDR)
	subnet, err := PickSubnet(d.opts.SubnetPool, rel.Name, used)
	if err != nil {
		return nil, err
	}
	l, err := NewLayout(name, subnet, mode, d.opts.ServiceCIDR)
	if err != nil {
		return nil, err
	}
	labels := runtime.OwnerLabels(rel.Name, rel.Namespace, "network/"+name, k8s.ShortHash(hashJSON(l)))
	if _, err := rt.EnsureNetwork(ctx, l.NetworkSpec(labels)); err != nil {
		return nil, err
	}
	d.progress("network %s %s (Service IPs: %s, mode %s)", name, subnet, l.ServiceCIDR, l.Mode)
	return l, nil
}

func (d *Deployer) allocateVIPs(rel *k8s.Release, l *Layout) (map[string]netip.Addr, error) {
	vips, err := d.opts.Store.AllocateVIPs(rel.Name, l.ServiceCIDR.String(), ServiceKeys(rel))
	if errors.Is(err, state.ErrCIDRChanged) {
		return nil, fmt.Errorf("%w: release %s has Service IPs from another CIDR (VIP mode changed?); "+
			"run `kube-compose uninstall %s` first", err, rel.Name, rel.Name)
	}
	return vips, err
}

// ---- kc-ctrl ----

// Labels recording kc-ctrl's published Ingress host ports.
const (
	LabelIngressHTTPPort  = "io.kube-compose.ingress-http-port"
	LabelIngressHTTPSPort = "io.kube-compose.ingress-https-port"
)

// IngressPortKeep in Options.IngressHTTPPort/IngressHTTPSPort keeps the
// running kc-ctrl's published host port.
const IngressPortKeep int32 = -1

// kc-ctrl's DNS and Ingress ports inside its Pod (kc-ctrl defaults).
const (
	ctrlDNSPort          = 53
	ctrlIngressHTTPPort  = 8080
	ctrlIngressHTTPSPort = 8443
)

// resolveIngressPorts picks the Ingress host ports and checks them
// against the host's unprivileged port start before anything is created.
func (s *session) resolveIngressPorts(existing []runtime.PodStatus) error {
	o := s.d.opts
	s.ingress = [2]int32{o.IngressHTTPPort, o.IngressHTTPSPort}
	var ctrl map[string]string
	for _, p := range existing {
		if p.Labels[runtime.LabelRole] == "ctrl" {
			ctrl = p.Labels
		}
	}
	for i, l := range []string{LabelIngressHTTPPort, LabelIngressHTTPSPort} {
		if s.ingress[i] != IngressPortKeep {
			continue
		}
		s.ingress[i] = 0
		if n, err := strconv.ParseInt(ctrl[l], 10, 32); err == nil {
			s.ingress[i] = int32(n)
		}
	}
	return CheckHostPorts(s.caps, s.ingress[0], s.ingress[1])
}

// CheckHostPorts fails early, with the exact sysctl to run, when a
// rootless runtime cannot bind a requested privileged host port.
func CheckHostPorts(caps runtime.Capabilities, ports ...int32) error {
	for _, p := range ports {
		if p < 0 || p > 65535 {
			return fmt.Errorf("invalid Ingress host port %d", p)
		}
		if p == 0 || !caps.Rootless || caps.UnprivilegedPortStart < 0 || int(p) >= caps.UnprivilegedPortStart {
			continue
		}
		return fmt.Errorf("rootless %s cannot publish host port %d: net.ipv4.ip_unprivileged_port_start is %d\n"+
			"hint: run `sudo sysctl -w net.ipv4.ip_unprivileged_port_start=%d` (persist it in /etc/sysctl.d/), "+
			"or pick an unprivileged port with --ingress-http-port/--ingress-https-port (e.g. 8080/8443)",
			caps.RuntimeName, p, caps.UnprivilegedPortStart, p)
	}
	return nil
}

func (s *session) ctrlSpec() runtime.PodSpec {
	return CtrlPodSpec(CtrlPodInput{
		Release: s.in.Release.Name, Namespace: s.in.Release.Namespace, Layout: s.layout,
		Image: s.d.opts.CtrlImage, ConfigDir: s.cfgDir, Ingress: s.ingress, SELinux: s.env.SELinux,
	})
}

// CtrlPodInput parameterizes the kc-ctrl Pod of a release.
type CtrlPodInput struct {
	Release   string
	Namespace string
	Layout    *Layout
	Image     string
	// ConfigDir is the host directory holding ctrl-config.json, mounted
	// read-only at /etc/kc-ctrl/config.
	ConfigDir string
	// Ingress are the published HTTP and HTTPS host ports (0 = none).
	Ingress [2]int32
	SELinux bool
	// ExtraLabels are added to the Pod labels (not to the spec hash).
	ExtraLabels map[string]string
}

// CtrlPodSpec returns the kc-ctrl Pod: a net-setup initContainer that
// installs the Service IP route or secondary IPs with only CAP_NET_ADMIN,
// then kc-ctrl itself as UID 65532 with a read-only root filesystem, all
// capabilities dropped, no runtime socket and a native healthcheck that
// restarts it.
func CtrlPodSpec(in CtrlPodInput) runtime.PodSpec {
	l := in.Layout
	// DNS and the Ingress listen on kc-ctrl's own address only. A wildcard
	// listener would also take that port on every Service IP, which then
	// reaches kc-ctrl instead of the Service's Pods.
	listen := func(port uint16) string { return netip.AddrPortFrom(l.CtrlIP, port).String() }
	args := []string{
		"-admin-addr", CtrlAdminAddr, "-dns-addr", listen(ctrlDNSPort),
		"-http-addr", listen(ctrlIngressHTTPPort), "-https-addr", listen(ctrlIngressHTTPSPort),
	}
	hash := k8s.ShortHash(hashJSON([]any{in.Image, l, in.ConfigDir, in.Ingress, args}))
	labels := runtime.MergeLabels(
		runtime.OwnerLabels(in.Release, in.Namespace, "ctrl/"+CtrlPodName, hash),
		map[string]string{runtime.LabelRole: "ctrl", runtime.LabelPod: CtrlPodName},
		in.ExtraLabels,
	)
	var ports []runtime.PortMapping
	if p := in.Ingress[0]; p > 0 {
		labels[LabelIngressHTTPPort] = strconv.Itoa(int(p))
		ports = append(ports, runtime.PortMapping{HostPort: p, ContainerPort: ctrlIngressHTTPPort, Protocol: "TCP"})
	}
	if p := in.Ingress[1]; p > 0 {
		labels[LabelIngressHTTPSPort] = strconv.Itoa(int(p))
		ports = append(ports, runtime.PortMapping{HostPort: p, ContainerPort: ctrlIngressHTTPSPort, Protocol: "TCP"})
	}
	img := in.Image
	label := ""
	if in.SELinux {
		label = "Z"
	}
	return runtime.PodSpec{
		Name:          RuntimeName(in.Release, in.Namespace, CtrlPodName),
		Hostname:      CtrlPodName,
		Network:       l.Network,
		StaticIP:      l.CtrlIP.String(),
		Ports:         ports,
		RestartPolicy: "Always",
		// Lets the unprivileged kc-ctrl bind :53 and Service ports < 1024
		// inside its own network namespace only.
		Sysctls: map[string]string{"net.ipv4.ip_unprivileged_port_start": "0"},
		Labels:  labels,
		InitContainers: []runtime.ContainerSpec{{
			Name: "net-setup", Image: img, Command: []string{"/kc-ctrl"}, Args: l.NetSetupArgs(), PullPolicy: "IfNotPresent",
			Security: runtime.SecurityContext{
				User: "0:0", ReadOnlyRootFilesystem: true, CapDrop: []string{"ALL"}, CapAdd: []string{"CAP_NET_ADMIN"},
				NoNewPrivileges: true,
			},
		}},
		Containers: []runtime.ContainerSpec{{
			Name: CtrlPodName, Image: img, Command: []string{"/kc-ctrl"},
			Args:       args,
			PullPolicy: "IfNotPresent",
			Mounts: []runtime.Mount{{
				Type: runtime.MountBind, Source: in.ConfigDir, Destination: ctrlv1.ConfigDir, ReadOnly: true,
				SELinuxLabel: label,
			}},
			Security: runtime.SecurityContext{
				User: "65532:65532", ReadOnlyRootFilesystem: true, CapDrop: []string{"ALL"}, NoNewPrivileges: true,
			},
			HealthCheck: &runtime.HealthCheck{
				Test: []string{"CMD", "/kc-ctrl", "-healthcheck", "-admin-addr", CtrlAdminAddr}, Interval: 10 * time.Second,
				Timeout: 3 * time.Second, StartPeriod: 5 * time.Second, Retries: 3, OnFailure: "restart",
			},
		}},
	}
}

func (s *session) ensureCtrl(ctx context.Context, existing []runtime.PodStatus) error {
	rt := s.d.opts.Runtime
	spec := s.ctrlSpec()
	for _, p := range existing {
		if p.Labels[runtime.LabelRole] != "ctrl" {
			continue
		}
		if p.Labels[runtime.LabelSpecHash] == spec.Labels[runtime.LabelSpecHash] {
			s.ctrlPod = p.ID
			if err := rt.StartPod(ctx, p.ID); err != nil {
				return err
			}
			return s.waitCtrlGeneration(ctx)
		}
		s.d.progress("replacing kc-ctrl (spec changed)")
		if err := s.destroy(ctx, p, 5); err != nil {
			return err
		}
	}
	st, err := rt.CreatePod(ctx, spec)
	if err != nil {
		return fmt.Errorf("create kc-ctrl: %w", err)
	}
	s.ctrlPod = st.ID
	if err := rt.StartPod(ctx, st.ID); err != nil {
		return fmt.Errorf("start kc-ctrl: %w", err)
	}
	s.d.progress("kc-ctrl %s on %s", spec.Name, s.layout.CtrlIP)
	return s.waitCtrlGeneration(ctx)
}

// CtrlStatus reads kc-ctrl's /status through the runtime exec API.
func CtrlStatus(ctx context.Context, rt runtime.Driver, ctrlPodID string) (*status.Report, error) {
	var out, errb bytes.Buffer
	code, err := rt.Exec(ctx, ctrlPodID, CtrlPodName, []string{"/kc-ctrl", "-status", "-admin-addr", CtrlAdminAddr},
		runtime.ExecOpts{Stdout: &out, Stderr: &errb})
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("kc-ctrl -status exited %d: %s", code, strings.TrimSpace(errb.String()))
	}
	var r status.Report
	if err := json.Unmarshal(out.Bytes(), &r); err != nil {
		return nil, fmt.Errorf("decode kc-ctrl status: %w", err)
	}
	return &r, nil
}

// ctrlReport returns a current kc-ctrl /status report: the latest one
// streamed by the session's watch (restarted when kc-ctrl was replaced),
// or a one-shot exec when the stream is silent.
func (s *session) ctrlReport(ctx context.Context) (*status.Report, error) {
	if s.watch == nil || s.watch.podID != s.ctrlPod {
		s.stopWatch()
		s.watch = startCtrlWatch(s.ctx, s.d.opts.Runtime, s.ctrlPod, s.d.opts.PollInterval, s.d.log)
	}
	if r, ok := s.watch.latest(ctx); ok {
		return r, nil
	}
	return CtrlStatus(ctx, s.d.opts.Runtime, s.ctrlPod)
}

func (s *session) stopWatch() {
	if s.watch != nil {
		s.watch.stop()
		s.watch = nil
	}
}

// pollCtrl polls kc-ctrl /status until done reports true or timeout.
func (s *session) pollCtrl(ctx context.Context, timeout time.Duration, what string, done func(*status.Report) bool) error {
	if timeout <= 0 {
		timeout = s.d.opts.Timeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var last error
	for {
		r, err := s.ctrlReport(ctx)
		if err == nil && done(r) {
			return nil
		}
		if err != nil {
			last = err
		} else if r.Config.LastError != "" {
			last = errors.New(r.Config.LastError)
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.Canceled) {
				return fmt.Errorf("stopped waiting for %s: %w", what, ctx.Err())
			}
			if last != nil {
				return fmt.Errorf("timed out after %s waiting for %s: %w", timeout, what, last)
			}
			return fmt.Errorf("timed out after %s waiting for %s", timeout, what)
		case <-time.After(s.d.opts.PollInterval):
		}
	}
}

func (s *session) waitCtrlGeneration(ctx context.Context) error {
	s.mu.Lock()
	want := s.gen
	s.mu.Unlock()
	return s.pollCtrl(ctx, 0, fmt.Sprintf("kc-ctrl to apply config generation %d", want), func(r *status.Report) bool {
		return r.Generation >= want
	})
}

// waitReady blocks until kc-ctrl reports every Pod in ids Ready. Pods
// without startup/readiness probes are not listed and count as Ready.
func (s *session) waitReady(ctx context.Context, timeout time.Duration, what string, ids []string) error {
	s.mu.Lock()
	want := s.gen
	s.mu.Unlock()
	var pending []string
	err := s.pollCtrl(ctx, timeout, what, func(r *status.Report) bool {
		if r.Generation < want {
			return false
		}
		ready := map[string]bool{}
		for _, p := range r.Pods {
			ready[p.PodID] = p.Ready
		}
		pending = pending[:0]
		for _, id := range ids {
			if v, ok := ready[id]; ok && !v {
				pending = append(pending, id)
			}
		}
		return len(pending) == 0
	})
	if err != nil && len(pending) > 0 {
		names := make([]string, 0, len(pending))
		s.mu.Lock()
		for _, id := range pending {
			for _, p := range s.pods {
				if p.ID == id {
					names = append(names, p.Instance.PodName)
				}
			}
		}
		s.mu.Unlock()
		sort.Strings(names)
		return fmt.Errorf("%w (not Ready: %s)", err, strings.Join(names, ", "))
	}
	return err
}

// waitAllReady waits for every serving workload Pod (--wait/--atomic).
func (s *session) waitAllReady(ctx context.Context) error {
	s.mu.Lock()
	var ids []string
	for _, p := range s.pods {
		ids = append(ids, p.ID)
	}
	s.mu.Unlock()
	if len(ids) > 0 {
		sort.Strings(ids)
		if err := s.waitReady(ctx, 0, "all Pods to become Ready", ids); err != nil {
			return err
		}
	}
	return s.checkCtrlApplied(ctx)
}

// checkCtrlApplied fails if kc-ctrl could not apply all of the current
// configuration, e.g. a Service or Ingress listener it could not open.
// Ready Pods behind a missing listener would otherwise look healthy.
func (s *session) checkCtrlApplied(ctx context.Context) error {
	s.mu.Lock()
	want := s.gen
	s.mu.Unlock()
	var problem string
	err := s.pollCtrl(ctx, 0, fmt.Sprintf("kc-ctrl to apply config generation %d", want), func(r *status.Report) bool {
		if r.Generation < want {
			return false
		}
		problem = r.Config.ApplyWarning
		if problem == "" {
			problem = r.Ingress.Error
		}
		return true
	})
	if err != nil {
		return err
	}
	if problem != "" {
		return fmt.Errorf("kc-ctrl could not apply the configuration: %s", problem)
	}
	return nil
}

// ---- config ----

// ReadGeneration returns the generation of the kc-ctrl config at path,
// or 0 when it does not exist or cannot be parsed.
func ReadGeneration(path string) (int64, error) {
	b, err := os.ReadFile(path) //nolint:gosec // path is under the kube-compose state directory
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	var c struct {
		Generation int64 `json:"generation"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return 0, nil //nolint:nilerr // a corrupt file is simply replaced
	}
	return c.Generation, nil
}

// writeConfig renders and atomically publishes the next generation.
func (s *session) writeConfig() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gen++
	pods := make([]RunningPod, 0, len(s.pods))
	for _, p := range s.pods {
		pods = append(pods, p)
	}
	sort.Slice(pods, func(i, j int) bool { return pods[i].Instance.PodName < pods[j].Instance.PodName })
	s.cfg = BuildCtrlConfig(&CtrlInput{
		Generation: s.gen, Release: s.in.Release, VIPs: s.vips, Pods: pods, AdminAddr: CtrlAdminAddr,
		Warn: s.env.Warn,
	})
	return WriteCtrlConfig(s.cfgDir, s.cfg)
}

// publish writes the next config generation and waits until kc-ctrl
// serves it.
func (s *session) publish(ctx context.Context) error {
	if err := s.writeConfig(); err != nil {
		return err
	}
	if s.ctrlPod == "" {
		return nil
	}
	return s.waitCtrlGeneration(ctx)
}

// WriteCtrlConfig writes cfg to dir/ctrl-config.json through a temporary
// file and os.Rename, so kc-ctrl never reads a partial file.
func WriteCtrlConfig(dir string, cfg *ctrlv1.Config) error {
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // kc-ctrl (UID 65532) must read it
		return err
	}
	// MkdirAll keeps an existing mode; kc-ctrl needs traverse access.
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // see above
		return err
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".ctrl-config-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if err := tmp.Chmod(0o644); err != nil { //nolint:gosec // contains no secrets; read by kc-ctrl
		return errors.Join(err, tmp.Close())
	}
	if err := tmp.Sync(); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, ctrlv1.ConfigFileName))
}

// ---- Pod removal ----

// retire takes Pods out of Service endpoints, waits until kc-ctrl stops
// routing to them plus DrainDelay for in-flight requests, then stops them
// (SIGTERM, terminationGracePeriodSeconds) and removes them.
func (s *session) retire(ctx context.Context, pods ...runtime.PodStatus) error {
	if len(pods) == 0 {
		return nil
	}
	serving := false
	graces := make([]int, len(pods))
	s.mu.Lock()
	for i, p := range pods {
		graces[i] = 30
		if rp, ok := s.pods[p.Name]; ok {
			graces[i] = gracePeriod(rp.Instance.Template)
			serving = serving || !rp.Pending
			delete(s.pods, p.Name)
		} else if o := s.workloadOf(p); o != nil {
			graces[i] = gracePeriod(k8s.PodTemplate(o))
		}
	}
	s.mu.Unlock()
	if s.ctrlPod != "" {
		if err := s.publish(ctx); err != nil {
			return err
		}
		if serving && s.d.opts.DrainDelay > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(s.d.opts.DrainDelay):
			}
		}
	}
	for i, p := range pods {
		s.d.progress("stopping pod %s (grace %ds)", podLabel(p), graces[i])
		if err := s.destroy(ctx, p, graces[i]); err != nil {
			return err
		}
	}
	return nil
}

// workloadOf returns the current release's workload owning p, if any.
func (s *session) workloadOf(p runtime.PodStatus) *k8s.Object {
	for _, o := range s.in.Release.Objects {
		if WorkloadRef(o) == p.Labels[runtime.LabelWorkload] && o.Namespace == p.Labels[runtime.LabelNamespace] {
			return o
		}
	}
	return nil
}

func podLabel(p runtime.PodStatus) string {
	if n := p.Labels[runtime.LabelPod]; n != "" {
		return n
	}
	return p.Name
}

// destroy stops and removes a Pod and its emptyDir and materialized
// volumes without touching kc-ctrl's config.
func (s *session) destroy(ctx context.Context, p runtime.PodStatus, grace int) error {
	rt := s.d.opts.Runtime
	s.mu.Lock()
	delete(s.pods, p.Name)
	s.removed[p.Name] = true
	s.mu.Unlock()
	if err := rt.StopPod(ctx, p.ID, grace); err != nil && !errors.Is(err, runtime.ErrNotFound) {
		return err
	}
	if err := rt.RemovePod(ctx, p.ID, true); err != nil {
		return err
	}
	return removePodVolumes(ctx, rt, s.d.opts.Materializer, s.in.Release.Name, p)
}

// removePodVolumes deletes a removed Pod's emptyDir volumes and
// materialized ConfigMap/Secret directories.
func removePodVolumes(ctx context.Context, rt Runtime, m *materializer.Materializer, release string, p runtime.PodStatus) error {
	vols, err := rt.ListVolumes(ctx, release)
	if err != nil {
		return err
	}
	prefix := p.Name + "_"
	for _, v := range vols {
		if !strings.HasPrefix(v, prefix) {
			continue
		}
		labels, err := rt.VolumeLabels(ctx, v)
		if err != nil {
			continue
		}
		if labels[runtime.LabelRole] == "emptydir" {
			if err := rt.RemoveVolume(ctx, v); err != nil {
				return err
			}
		}
	}
	if pod := p.Labels[runtime.LabelPod]; pod != "" && p.Labels[runtime.LabelNamespace] != "" {
		return m.RemovePod(release, p.Labels[runtime.LabelNamespace], pod)
	}
	return nil
}

// removeOrphans removes workload Pods and Job Pods whose objects left the
// chart. Hook Pods are governed by their hook-delete-policy.
func (s *session) removeOrphans(ctx context.Context, existing []runtime.PodStatus) error {
	var stale []runtime.PodStatus
	for _, p := range existing {
		if s.desired[p.Name] || s.removed[p.Name] {
			continue
		}
		switch p.Labels[runtime.LabelRole] {
		case "workload":
			s.d.progress("removing pod %s (no longer in the chart)", podLabel(p))
			stale = append(stale, p)
		case "job":
			s.d.progress("removing job pod %s (no longer in the chart)", podLabel(p))
			if err := s.destroy(ctx, p, 0); err != nil {
				return err
			}
		}
	}
	return s.retire(ctx, stale...)
}

// ---- uninstall ----

// DownOptions control Down.
type DownOptions struct {
	// RemoveVolumes also deletes PersistentVolumeClaim volumes.
	RemoveVolumes bool
	// KeepHistory records the release as uninstalled instead of deleting
	// its history.
	KeepHistory bool
	Grace       int
}

// ErrReleaseNotFound is returned when there is nothing to uninstall.
var ErrReleaseNotFound = errors.New("release: not found")

// Down uninstalls a release: it stops and removes every runtime resource,
// keeping PVC volumes unless RemoveVolumes is set, then deletes the
// release history unless KeepHistory is set.
func (d *Deployer) Down(ctx context.Context, release string, opts DownOptions) error {
	lock, err := d.lock(ctx, release, "kube-compose uninstall")
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	if err := CheckRuntimeTarget(d.opts.Store, release); err != nil {
		return err
	}
	if err := d.checkRuntime(release); err != nil {
		return err
	}
	latest, err := d.opts.Store.LatestRevision(release)
	recorded := err == nil
	switch {
	case errors.Is(err, state.ErrNotFound):
		if err := d.checkLeftovers(ctx, release, opts.RemoveVolumes); err != nil {
			return err
		}
	case err != nil:
		return err
	case latest.Status == state.StatusUninstalled && opts.KeepHistory:
		return fmt.Errorf("release %s is already uninstalled", release)
	}
	if err := d.down(ctx, release, opts); err != nil {
		return err
	}
	switch {
	case !recorded:
		return nil
	case opts.KeepHistory:
		return d.opts.Store.SetStatus(release, latest.Number, state.StatusUninstalled, "Uninstallation complete")
	}
	return d.opts.Store.DeleteRelease(release)
}

// checkLeftovers reports whether a release without any history still has
// something to remove: Pods (e.g. after losing the state database), or
// volumes when they are to be removed.
func (d *Deployer) checkLeftovers(ctx context.Context, release string, volumes bool) error {
	pods, err := d.opts.Runtime.ListPods(ctx, release)
	if err != nil || len(pods) > 0 {
		return err
	}
	vols, err := d.opts.Runtime.ListVolumes(ctx, release)
	if err != nil {
		return err
	}
	switch {
	case len(vols) == 0:
		return fmt.Errorf("uninstall %s: %w", release, ErrReleaseNotFound)
	case !volumes:
		return fmt.Errorf("uninstall %s: %w (%d volume(s) remain; pass --volumes to delete them)",
			release, ErrReleaseNotFound, len(vols))
	}
	return nil
}

func (d *Deployer) down(ctx context.Context, release string, opts DownOptions) error {
	rt := d.opts.Runtime
	pods, err := rt.ListPods(ctx, release)
	if err != nil {
		return err
	}
	// Workloads first, kc-ctrl last, so DNS keeps working while apps stop.
	sort.SliceStable(pods, func(i, j int) bool {
		return pods[i].Labels[runtime.LabelRole] != "ctrl" && pods[j].Labels[runtime.LabelRole] == "ctrl"
	})
	for _, p := range pods {
		grace := opts.Grace
		if grace < 0 {
			grace = 10
		}
		if err := rt.StopPod(ctx, p.ID, grace); err != nil && !errors.Is(err, runtime.ErrNotFound) {
			return err
		}
		if err := rt.RemovePod(ctx, p.ID, true); err != nil {
			return err
		}
		d.progress("removed pod %s", p.Name)
	}
	vols, err := rt.ListVolumes(ctx, release)
	if err != nil {
		return err
	}
	for _, v := range vols {
		labels, err := rt.VolumeLabels(ctx, v)
		if err != nil {
			continue
		}
		if labels[runtime.LabelRole] == "pvc" && !opts.RemoveVolumes {
			continue
		}
		if err := rt.RemoveVolume(ctx, v); err != nil {
			return err
		}
		d.progress("removed volume %s", v)
	}
	if err := rt.RemoveNetwork(ctx, NetworkName(release)); err != nil {
		return err
	}
	if err := d.opts.Materializer.RemoveRelease(release); err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(d.opts.CtrlConfigRoot, release)); err != nil {
		return err
	}
	// The network is gone, so no Pod references the Service IPs; the
	// next install may even pick another VIP mode. Allocations are
	// hash-preferred, so the same IPs come back when the CIDR is reused.
	_, err = d.opts.Store.PruneVIPs(release, nil)
	return err
}
