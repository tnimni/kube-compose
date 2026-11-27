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
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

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

// CtrlAdminAddr is kc-ctrl's admin listener.
const CtrlAdminAddr = ":19090"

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
	// Timeout bounds each wait (kc-ctrl ready, StatefulSet ordinals).
	Timeout time.Duration
	Logger  *slog.Logger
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
}

// Result summarizes an applied release.
type Result struct {
	Revision int
	Layout   *Layout
	Pods     []RunningPod
	Config   *ctrlv1.Config
}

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

	mu      sync.Mutex
	pods    map[string]RunningPod // runtime pod name -> pod
	desired map[string]bool       // runtime pod names to keep
	cfg     *ctrlv1.Config
}

// Up deploys a release: project network, kc-ctrl, PVCs, hooks and
// workloads in plan order, then records a revision.
func (d *Deployer) Up(ctx context.Context, in *Input) (*Result, error) {
	rel := in.Release
	lock, err := d.opts.Store.TryLock(rel.Name, state.LockOptions{Owner: "kube-compose up"})
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Unlock() }()

	rev, err := d.opts.Store.CreateRevision(d.revision(in))
	if err != nil {
		return nil, err
	}
	res, err := d.up(ctx, in)
	if err != nil {
		_ = d.opts.Store.SetStatus(rel.Name, rev.Number, state.StatusFailed, err.Error())
		return nil, err
	}
	res.Revision = rev.Number
	if err := d.recordDeployed(rel.Name, rev.Number, res); err != nil {
		return nil, err
	}
	return res, nil
}

func (d *Deployer) revision(in *Input) state.Revision {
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
		var m, h strings.Builder
		for _, x := range r.Manifests {
			fmt.Fprintf(&m, "---\n# Source: %s\n%s\n", x.Path, strings.TrimSpace(x.Content))
		}
		for _, x := range r.Hooks {
			fmt.Fprintf(&h, "---\n# Source: %s\n%s\n", x.Path, strings.TrimSpace(x.Manifest))
		}
		rev.Manifest, rev.Hooks = m.String(), h.String()
	}
	if hashes, err := k8s.SpecHashes(in.Release); err == nil {
		rev.SpecHashes = hashes
	}
	return rev
}

func (d *Deployer) recordDeployed(release string, n int, res *Result) error {
	hist, err := d.opts.Store.History(release)
	if err != nil {
		return err
	}
	for _, h := range hist {
		if h.Number != n && h.Status == state.StatusDeployed {
			if err := d.opts.Store.SetStatus(release, h.Number, state.StatusSuperseded, ""); err != nil {
				return err
			}
		}
	}
	return d.opts.Store.SetStatus(release, n, state.StatusDeployed, fmt.Sprintf("%d pods", len(res.Pods)))
}

func (d *Deployer) up(ctx context.Context, in *Input) (*Result, error) {
	rel := in.Release
	rt := d.opts.Runtime
	caps, err := rt.DetectCapabilities(ctx)
	if err != nil {
		return nil, err
	}
	s := &session{d: d, in: in, caps: caps, pods: map[string]RunningPod{}, desired: map[string]bool{}}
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
	if s.gen, err = readGeneration(filepath.Join(s.cfgDir, ctrlv1.ConfigFileName)); err != nil {
		return nil, err
	}
	existing, err := rt.ListPods(ctx, rel.Name)
	if err != nil {
		return nil, err
	}
	// Seed endpoints with Pods that are kept unchanged, so the first
	// config already routes to them.
	if err := s.adoptExisting(ctx, existing); err != nil {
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
	if err := s.writeConfig(); err != nil {
		return nil, err
	}
	if err := s.waitCtrlGeneration(ctx); err != nil {
		return nil, err
	}
	if _, err := d.opts.Store.PruneVIPs(rel.Name, keys(s.vips)); err != nil {
		return nil, err
	}
	res := &Result{Layout: s.layout, Config: s.cfg}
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
		// requires `down` first.
		existingMode := VIPMode(info.Labels[LabelVIPMode])
		if existingMode == "" {
			existingMode = mode
		}
		if d.opts.VIPMode != "" && d.opts.VIPMode != VIPModeAuto && d.opts.VIPMode != existingMode {
			return nil, fmt.Errorf("network %s uses --vip-mode=%s; run `kube-compose down %s` to change it", name, existingMode, rel.Name)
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
	var svcKeys []string
	for _, o := range rel.Objects {
		if svc, ok := o.Obj.(*corev1.Service); ok && !IsHeadless(svc) {
			svcKeys = append(svcKeys, ServiceKey(o.Namespace, o.Name))
		}
	}
	vips, err := d.opts.Store.AllocateVIPs(rel.Name, l.ServiceCIDR.String(), svcKeys)
	if errors.Is(err, state.ErrCIDRChanged) {
		return nil, fmt.Errorf("%w: release %s has Service IPs from another CIDR (VIP mode changed?); "+
			"run `kube-compose down %s` first", err, rel.Name, rel.Name)
	}
	return vips, err
}

// ---- kc-ctrl ----

func (s *session) ctrlSpec() runtime.PodSpec {
	l, rel := s.layout, s.in.Release
	hash := k8s.ShortHash(hashJSON([]any{s.d.opts.CtrlImage, l, s.cfgDir}))
	labels := runtime.MergeLabels(
		runtime.OwnerLabels(rel.Name, rel.Namespace, "ctrl/"+CtrlPodName, hash),
		map[string]string{runtime.LabelRole: "ctrl", runtime.LabelPod: CtrlPodName},
	)
	img := s.d.opts.CtrlImage
	return runtime.PodSpec{
		Name:          RuntimeName(rel.Name, rel.Namespace, CtrlPodName),
		Hostname:      CtrlPodName,
		Network:       l.Network,
		StaticIP:      l.CtrlIP.String(),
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
			Args:       []string{"-admin-addr", CtrlAdminAddr},
			PullPolicy: "IfNotPresent",
			Mounts: []runtime.Mount{{
				Type: runtime.MountBind, Source: s.cfgDir, Destination: ctrlv1.ConfigDir, ReadOnly: true,
				SELinuxLabel: selinux(s.env, "Z"),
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
		if err := s.removePod(ctx, p, 5); err != nil {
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

func (s *session) pollCtrl(ctx context.Context, what string, done func(*status.Report) bool) error {
	ctx, cancel := context.WithTimeout(ctx, s.d.opts.Timeout)
	defer cancel()
	var last error
	for {
		r, err := CtrlStatus(ctx, s.d.opts.Runtime, s.ctrlPod)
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
			if last != nil {
				return fmt.Errorf("timed out waiting for %s: %w", what, last)
			}
			return fmt.Errorf("timed out waiting for %s", what)
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (s *session) waitCtrlGeneration(ctx context.Context) error {
	want := s.gen
	return s.pollCtrl(ctx, fmt.Sprintf("kc-ctrl to apply config generation %d", want), func(r *status.Report) bool {
		return r.Generation >= want
	})
}

// ---- config ----

func readGeneration(path string) (int64, error) {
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

// ---- workloads ----

func (s *session) instances(o *k8s.Object) ([]*PodInstance, error) {
	hash, err := PodSpecHash(s.in.Release, o, s.d.opts.DevMounts)
	if err != nil {
		return nil, err
	}
	var out []*PodInstance
	for i, name := range PodNames(o, hash) {
		ord := -1
		if o.Kind() == "StatefulSet" {
			ord = i
		}
		inst, err := TranslatePod(s.env, s.in.Release, o, name, ord, hash)
		if err != nil {
			return nil, err
		}
		out = append(out, inst)
	}
	return out, nil
}

// adoptExisting registers running Pods whose spec is unchanged, so they
// keep receiving traffic while the rest of the release is applied.
func (s *session) adoptExisting(ctx context.Context, existing []runtime.PodStatus) error {
	for _, o := range s.in.Release.Objects {
		if !IsPodWorkload(o) {
			continue
		}
		insts, err := s.instances(o)
		if err != nil {
			return err
		}
		for _, inst := range insts {
			for _, p := range existing {
				if p.Name == inst.Spec.Name && p.Labels[runtime.LabelSpecHash] == inst.SpecHash && p.IP != "" {
					s.pods[p.Name] = RunningPod{Instance: inst, ID: p.ID, IP: p.IP}
				}
			}
		}
	}
	_ = ctx
	return nil
}

func (s *session) applyNode(ctx context.Context, n *k8s.Node, existing []runtime.PodStatus) error {
	o := n.Object
	switch o.Kind() {
	case "PersistentVolumeClaim":
		pvc, ok := o.Obj.(*corev1.PersistentVolumeClaim)
		if !ok {
			return nil
		}
		name := RuntimeName(s.in.Release.Name, o.Namespace, o.Name)
		labels := runtime.MergeLabels(
			runtime.OwnerLabels(s.in.Release.Name, o.Namespace, "persistentvolumeclaim/"+o.Name, k8s.ShortHash(hashJSON(pvc.Spec))),
			map[string]string{runtime.LabelRole: "pvc"},
		)
		return s.d.opts.Runtime.EnsureVolume(ctx, runtime.VolumeSpec{Name: name, Labels: labels})
	case "Job":
		return s.runJob(ctx, o)
	case "CronJob":
		s.d.log.Warn("CronJob scheduling is not implemented yet; skipped", "cronjob", o.Key())
		return nil
	}
	if IsPodWorkload(o) {
		return s.applyWorkload(ctx, o, existing)
	}
	return nil
}

func gracePeriod(tpl *corev1.PodTemplateSpec) int {
	if tpl != nil && tpl.Spec.TerminationGracePeriodSeconds != nil {
		return int(*tpl.Spec.TerminationGracePeriodSeconds)
	}
	return 30
}

func orderedReady(o *k8s.Object) bool {
	sts, ok := o.Obj.(*appsv1.StatefulSet)
	return ok && sts.Spec.PodManagementPolicy != appsv1.ParallelPodManagement
}

func (s *session) applyWorkload(ctx context.Context, o *k8s.Object, existing []runtime.PodStatus) error {
	insts, err := s.instances(o)
	if err != nil {
		return err
	}
	ref := WorkloadRef(o)
	byName := map[string]runtime.PodStatus{}
	for _, p := range existing {
		if p.Labels[runtime.LabelWorkload] == ref && p.Labels[runtime.LabelNamespace] == o.Namespace {
			byName[p.Name] = p
		}
	}
	for _, inst := range insts {
		s.desired[inst.Spec.Name] = true
		if cur, ok := byName[inst.Spec.Name]; ok {
			if cur.Labels[runtime.LabelSpecHash] == inst.SpecHash {
				if err := s.d.opts.Runtime.StartPod(ctx, cur.ID); err != nil {
					return err
				}
				if err := s.track(ctx, inst, cur.ID); err != nil {
					return err
				}
				if err := s.waitOrdinal(ctx, o, inst); err != nil {
					return err
				}
				continue
			}
			// Same name, new spec (StatefulSet ordinal): replace in place.
			if err := s.removePod(ctx, cur, gracePeriod(inst.Template)); err != nil {
				return err
			}
		}
		if err := s.createAndStart(ctx, inst); err != nil {
			return err
		}
		if err := s.waitOrdinal(ctx, o, inst); err != nil {
			return err
		}
	}
	// Remove superseded Pods of this workload (e.g. old Deployment hash).
	for name, p := range byName {
		if !s.desired[name] {
			s.d.progress("removing superseded pod %s", p.Labels[runtime.LabelPod])
			if err := s.removePod(ctx, p, gracePeriod(k8s.PodTemplate(o))); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *session) createAndStart(ctx context.Context, inst *PodInstance) error {
	rt := s.d.opts.Runtime
	for _, v := range inst.Volumes {
		if err := rt.EnsureVolume(ctx, v); err != nil {
			return err
		}
	}
	res := materializer.ReleaseResolver{Release: s.in.Release, Namespace: inst.Workload.Namespace}
	for _, mv := range inst.Materialized {
		if _, err := s.d.opts.Materializer.Materialize(mv.Ref, mv.Volume, res); err != nil {
			return err
		}
	}
	st, err := rt.CreatePod(ctx, inst.Spec)
	if err != nil {
		return err
	}
	if err := rt.StartPod(ctx, st.ID); err != nil {
		return err
	}
	s.d.progress("pod %s started (%s)", inst.PodName, WorkloadRef(inst.Workload))
	return s.track(ctx, inst, st.ID)
}

// track records a started Pod's IP and publishes it to kc-ctrl.
func (s *session) track(ctx context.Context, inst *PodInstance, id string) error {
	st, err := s.d.opts.Runtime.InspectPod(ctx, id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.pods[inst.Spec.Name] = RunningPod{Instance: inst, ID: st.ID, IP: st.IP}
	s.mu.Unlock()
	return s.writeConfig()
}

// waitOrdinal blocks until a StatefulSet Pod is Ready (OrderedReady).
func (s *session) waitOrdinal(ctx context.Context, o *k8s.Object, inst *PodInstance) error {
	if !orderedReady(o) {
		return nil
	}
	id := s.pods[inst.Spec.Name].ID
	want := s.gen
	return s.pollCtrl(ctx, "pod "+inst.PodName+" to become Ready", func(r *status.Report) bool {
		if r.Generation < want {
			return false
		}
		for _, p := range r.Pods {
			if p.PodID == id {
				return p.Ready
			}
		}
		// Pods without probes are not listed and count as ready.
		return true
	})
}

func (s *session) removePod(ctx context.Context, p runtime.PodStatus, grace int) error {
	rt := s.d.opts.Runtime
	s.mu.Lock()
	delete(s.pods, p.Name)
	s.mu.Unlock()
	if s.ctrlPod != "" && p.Labels[runtime.LabelRole] != "ctrl" {
		if err := s.writeConfig(); err != nil {
			return err
		}
	}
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

func (s *session) removeOrphans(ctx context.Context, existing []runtime.PodStatus) error {
	for _, p := range existing {
		role := p.Labels[runtime.LabelRole]
		if role == "ctrl" || s.desired[p.Name] {
			continue
		}
		if role == "job" {
			continue
		}
		s.d.progress("removing pod %s (no longer in the chart)", p.Labels[runtime.LabelPod])
		if err := s.removePod(ctx, p, 10); err != nil {
			return err
		}
	}
	return nil
}

// ---- Jobs and hooks ----

func (s *session) runJob(ctx context.Context, o *k8s.Object) error {
	job, ok := o.Obj.(*batchv1.Job)
	if !ok {
		return nil
	}
	rt := s.d.opts.Runtime
	hash, err := PodSpecHash(s.in.Release, o, nil)
	if err != nil {
		return err
	}
	inst, err := TranslatePod(s.env, s.in.Release, o, o.Name, -1, hash)
	if err != nil {
		return err
	}
	inst.Spec.Labels[runtime.LabelRole] = "job"
	inits, mains := inst.Spec.InitContainers, inst.Spec.Containers
	inst.Spec.InitContainers, inst.Spec.Containers = nil, nil

	attempts := 7
	if job.Spec.BackoffLimit != nil {
		attempts = int(*job.Spec.BackoffLimit) + 1
	}
	var runErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		runErr = s.runJobOnce(ctx, inst, inits, mains)
		if runErr == nil || ctx.Err() != nil {
			break
		}
		s.d.log.Warn("job attempt failed", "job", o.Key(), "attempt", attempt, "err", runErr)
	}
	// The Job's Pod is removed after it completes; per-container output of
	// failures is logged by the runtime driver.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if p, err := rt.InspectPod(rctx, inst.Spec.Name); err == nil {
		_ = s.removePod(rctx, p, 0)
	}
	if runErr != nil {
		kind := "Job"
		if o.Hook != nil {
			kind = "hook"
		}
		return fmt.Errorf("%s %s failed: %w", kind, o.Name, runErr)
	}
	s.d.progress("job %s completed", o.Name)
	return nil
}

func (s *session) runJobOnce(ctx context.Context, inst *PodInstance, inits, mains []runtime.ContainerSpec) error {
	rt := s.d.opts.Runtime
	if p, err := rt.InspectPod(ctx, inst.Spec.Name); err == nil {
		if err := s.removePod(ctx, p, 0); err != nil {
			return err
		}
	}
	for _, v := range inst.Volumes {
		if err := rt.EnsureVolume(ctx, v); err != nil {
			return err
		}
	}
	res := materializer.ReleaseResolver{Release: s.in.Release, Namespace: inst.Workload.Namespace}
	for _, mv := range inst.Materialized {
		if _, err := s.d.opts.Materializer.Materialize(mv.Ref, mv.Volume, res); err != nil {
			return err
		}
	}
	st, err := rt.CreatePod(ctx, inst.Spec)
	if err != nil {
		return err
	}
	if err := rt.StartPod(ctx, st.ID); err != nil {
		return err
	}
	for _, c := range inits {
		code, err := rt.RunOneShot(ctx, st.ID, c)
		if err != nil {
			return err
		}
		if code != 0 {
			return fmt.Errorf("initContainer %s exited with code %d", c.Name, code)
		}
	}
	errs := make([]error, len(mains))
	var wg sync.WaitGroup
	for i, c := range mains {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, err := rt.RunOneShot(ctx, st.ID, c)
			if err == nil && code != 0 {
				err = fmt.Errorf("container %s exited with code %d", c.Name, code)
			}
			errs[i] = err
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// ---- down ----

// DownOptions control Down.
type DownOptions struct {
	// RemoveVolumes also deletes PersistentVolumeClaim volumes.
	RemoveVolumes bool
	Grace         int
}

// Down stops and removes every runtime resource of a release, keeping
// PVC volumes unless RemoveVolumes is set.
func (d *Deployer) Down(ctx context.Context, release string, opts DownOptions) error {
	lock, err := d.opts.Store.TryLock(release, state.LockOptions{Owner: "kube-compose down"})
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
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
	if latest, err := d.opts.Store.LatestRevision(release); err == nil {
		_ = d.opts.Store.SetStatus(release, latest.Number, state.StatusUninstalled, "down")
	}
	// The network is gone, so no Pod references the Service IPs; the
	// next `up` may even pick another VIP mode. Allocations are
	// hash-preferred, so the same IPs come back when the CIDR is reused.
	_, err = d.opts.Store.PruneVIPs(release, nil)
	return err
}
