package reconcile

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kube-compose/kube-compose/internal/ctrl/status"
	"github.com/kube-compose/kube-compose/internal/runtime"
	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

// fakeRuntime is an in-memory Runtime. Exec of `kc-ctrl -status` on the
// kc-ctrl Pod answers from the ctrl-config.json the deployer published,
// with Pod readiness decided by ready. It checks the zero-downtime
// invariants: kc-ctrl never routes to a Pod that is not Ready, and a Pod
// is never stopped while the newest config kc-ctrl has applied still
// routes to it.
type fakeRuntime struct {
	// applyWarning is what the fake kc-ctrl reports for every config.
	applyWarning string
	t            *testing.T

	mu       sync.Mutex
	nextID   int
	nextIP   int
	networks map[string]runtime.NetworkInfo
	volumes  map[string]map[string]string
	pods     map[string]*fakePod // by ID
	events   []string
	// ready reports whether a probed Pod passes its probes.
	ready func(p runtime.PodStatus) bool
	// oneShot returns the exit code of a one-shot container.
	oneShot func(pod, container string) int
	// oneShotSpecs records every one-shot container that ran.
	oneShotSpecs []runtime.ContainerSpec
	// applied is the newest config generation kc-ctrl reported.
	applied *ctrlv1.Config
	// violations collects broken invariants.
	violations []string
	// execs counts one-shot `kc-ctrl -status` execs, watches streams.
	execs, watches int
	// noWatch makes `-watch` fail like a kc-ctrl image without it.
	noWatch bool
}

type fakePod struct {
	status runtime.PodStatus
	spec   runtime.PodSpec
}

func newFakeRuntime(t *testing.T) *fakeRuntime {
	return &fakeRuntime{
		t: t, networks: map[string]runtime.NetworkInfo{}, volumes: map[string]map[string]string{},
		pods: map[string]*fakePod{}, nextIP: 3,
		ready:   func(runtime.PodStatus) bool { return true },
		oneShot: func(string, string) int { return 0 },
	}
}

func (f *fakeRuntime) event(format string, args ...any) {
	f.events = append(f.events, fmt.Sprintf(format, args...))
}

func (f *fakeRuntime) Events() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...)
}

func (f *fakeRuntime) Violations() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.violations...)
}

func (f *fakeRuntime) Name() string { return "fake" }

func (f *fakeRuntime) DetectCapabilities(context.Context) (runtime.Capabilities, error) {
	return runtime.Capabilities{RuntimeName: "podman", Version: "6.0", Rootless: true, CgroupV2: true,
		UnprivilegedPortStart: 1024, SupportsNetavarkRoutes: true}, nil
}

func (f *fakeRuntime) EnsureNetwork(_ context.Context, spec runtime.NetworkSpec) (runtime.NetworkInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	info := runtime.NetworkInfo{ID: spec.Name, Name: spec.Name, Subnet: spec.Subnet, Gateway: spec.Gateway, Labels: spec.Labels}
	f.networks[spec.Name] = info
	return info, nil
}

func (f *fakeRuntime) RemoveNetwork(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.networks, name)
	return nil
}

func (f *fakeRuntime) InspectNetwork(_ context.Context, name string) (runtime.NetworkInfo, []runtime.Route, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.networks[name]
	if !ok {
		return runtime.NetworkInfo{}, nil, runtime.ErrNotFound
	}
	return n, nil, nil
}

func (f *fakeRuntime) UsedSubnets(context.Context) ([]netip.Prefix, error) { return nil, nil }

func (f *fakeRuntime) EnsureVolume(_ context.Context, spec runtime.VolumeSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := runtime.ValidateLabels(spec.Labels); err != nil {
		return err
	}
	f.volumes[spec.Name] = spec.Labels
	return nil
}

func (f *fakeRuntime) RemoveVolume(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.volumes, name)
	return nil
}

func (f *fakeRuntime) ListVolumes(_ context.Context, release string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for n, l := range f.volumes {
		if l[runtime.LabelRelease] == release {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (f *fakeRuntime) VolumeLabels(_ context.Context, name string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l, ok := f.volumes[name]
	if !ok {
		return nil, runtime.ErrNotFound
	}
	return l, nil
}

func (f *fakeRuntime) find(idOrName string) *fakePod {
	if p, ok := f.pods[idOrName]; ok {
		return p
	}
	for _, p := range f.pods {
		if p.status.Name == idOrName {
			return p
		}
	}
	return nil
}

func (f *fakeRuntime) CreatePod(_ context.Context, spec runtime.PodSpec) (runtime.PodStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := runtime.ValidateLabels(spec.Labels); err != nil {
		return runtime.PodStatus{}, err
	}
	if f.find(spec.Name) != nil {
		return runtime.PodStatus{}, fmt.Errorf("pod %s already exists", spec.Name)
	}
	f.nextID++
	id := fmt.Sprintf("pod%03d", f.nextID)
	ip := spec.StaticIP
	if ip == "" {
		ip = fmt.Sprintf("10.90.0.%d", f.nextIP)
		f.nextIP++
	}
	st := runtime.PodStatus{ID: id, Name: spec.Name, State: "Created", IP: ip, Labels: spec.Labels}
	for _, c := range spec.Containers {
		st.Containers = append(st.Containers, runtime.ContainerStatus{Name: c.Name, State: "created"})
	}
	f.pods[id] = &fakePod{status: st, spec: spec}
	f.event("create %s", podLabel(st))
	return st, nil
}

func (f *fakeRuntime) StartPod(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.find(id)
	if p == nil {
		return runtime.ErrNotFound
	}
	if p.status.State != "Running" {
		p.status.State = "Running"
		f.event("start %s", podLabel(p.status))
	}
	return nil
}

func (f *fakeRuntime) StopPod(_ context.Context, id string, grace int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.find(id)
	if p == nil {
		return runtime.ErrNotFound
	}
	if p.status.State == "Running" && f.applied != nil {
		for _, svc := range f.applied.Services {
			for _, ep := range svc.Endpoints {
				if ep.PodID == p.status.ID {
					f.violations = append(f.violations, fmt.Sprintf(
						"pod %s stopped while kc-ctrl generation %d still routes Service %s to it",
						podLabel(p.status), f.applied.Generation, svc.Name))
				}
			}
		}
	}
	if p.status.State == "Running" {
		f.event("stop %s grace=%d", podLabel(p.status), grace)
	}
	p.status.State = "Exited"
	return nil
}

func (f *fakeRuntime) RemovePod(_ context.Context, id string, _ bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.find(id)
	if p == nil {
		return nil
	}
	delete(f.pods, p.status.ID)
	f.event("remove %s", podLabel(p.status))
	return nil
}

func (f *fakeRuntime) ListPods(_ context.Context, release string) ([]runtime.PodStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []runtime.PodStatus
	for _, p := range f.pods {
		if runtime.Owned(p.status.Labels, release) {
			out = append(out, p.status)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (f *fakeRuntime) InspectPod(_ context.Context, id string) (runtime.PodStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.find(id)
	if p == nil {
		return runtime.PodStatus{}, runtime.ErrNotFound
	}
	return p.status, nil
}

func (f *fakeRuntime) RunOneShot(_ context.Context, id string, spec runtime.ContainerSpec) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.find(id)
	if p == nil {
		return -1, runtime.ErrNotFound
	}
	code := f.oneShot(podLabel(p.status), spec.Name)
	f.oneShotSpecs = append(f.oneShotSpecs, spec)
	f.event("run %s/%s exit=%d", podLabel(p.status), spec.Name, code)
	return code, nil
}

func (f *fakeRuntime) StreamLogs(context.Context, string, string, runtime.LogOpts, io.Writer) error {
	return nil
}

// Exec answers `kc-ctrl -status` from the published config.
func (f *fakeRuntime) Exec(ctx context.Context, id, ctr string, cmd []string, opts runtime.ExecOpts) (int, error) {
	if !contains(cmd, "-watch") {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.execs++
		return f.statusLocked(id, cmd, opts.Stdout)
	}
	// `kc-ctrl -status -watch`: one report per line until stdin closes.
	f.mu.Lock()
	f.watches++
	noWatch := f.noWatch
	f.mu.Unlock()
	if noWatch {
		// An older kc-ctrl: flag parsing fails.
		return 2, nil
	}
	eof := make(chan struct{})
	go func() {
		if opts.Stdin != nil {
			_, _ = io.Copy(io.Discard, opts.Stdin)
		}
		close(eof)
	}()
	for {
		var line bytes.Buffer
		f.mu.Lock()
		code, err := f.statusLocked(id, cmd, &line)
		f.mu.Unlock()
		if err != nil || code != 0 {
			return code, err
		}
		if _, err := opts.Stdout.Write(line.Bytes()); err != nil {
			return 1, nil
		}
		select {
		case <-ctx.Done():
			return -1, ctx.Err()
		case <-eof:
			return 0, nil
		case <-time.After(time.Millisecond):
		}
	}
}

// statusLocked answers `kc-ctrl -status` once; f.mu must be held.
func (f *fakeRuntime) statusLocked(id string, cmd []string, stdout io.Writer) (int, error) {
	p := f.find(id)
	if p == nil {
		return -1, runtime.ErrNotFound
	}
	if p.status.Labels[runtime.LabelRole] != "ctrl" || !contains(cmd, "-status") {
		return 127, nil
	}
	if p.status.State != "Running" {
		return -1, fmt.Errorf("kc-ctrl is not running")
	}
	dir := p.spec.Containers[0].Mounts[0].Source
	b, err := os.ReadFile(filepath.Join(dir, ctrlv1.ConfigFileName)) //nolint:gosec // test fake reading its own temp dir
	if err != nil {
		return 1, nil //nolint:nilerr // like kc-ctrl, exit 1 without a config
	}
	var cfg ctrlv1.Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		f.t.Errorf("kc-ctrl config is not valid JSON: %v", err)
		return 1, nil
	}
	rep := status.Report{Generation: cfg.Generation, Release: cfg.Release}
	rep.Config.Loaded = true
	rep.Config.ApplyWarning = f.applyWarning
	readyByID := map[string]bool{}
	for _, t := range cfg.Probes {
		fp := f.pods[t.PodID]
		ready := fp != nil && fp.status.State == "Running" && f.ready(fp.status)
		if prev, ok := readyByID[t.PodID]; ok {
			ready = ready && prev
		}
		readyByID[t.PodID] = ready
	}
	for pid, r := range readyByID {
		rep.Pods = append(rep.Pods, status.Pod{PodID: pid, Ready: r})
	}
	for _, svc := range cfg.Services {
		for _, ep := range svc.Endpoints {
			fp := f.pods[ep.PodID]
			switch {
			case fp == nil:
				f.violations = append(f.violations, fmt.Sprintf("generation %d: Service %s routes to removed pod %s", cfg.Generation, svc.Name, ep.PodName))
			case fp.status.State != "Running":
				f.violations = append(f.violations, fmt.Sprintf("generation %d: Service %s routes to stopped pod %s", cfg.Generation, svc.Name, ep.PodName))
			case readyByID[ep.PodID] == false && hasKey(readyByID, ep.PodID):
				f.violations = append(f.violations, fmt.Sprintf("generation %d: Service %s routes to unready pod %s", cfg.Generation, svc.Name, ep.PodName))
			}
		}
	}
	c := cfg
	f.applied = &c
	_ = json.NewEncoder(stdout).Encode(rep)
	return 0, nil
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func hasKey(m map[string]bool, k string) bool {
	_, ok := m[k]
	return ok
}

// workloadPods returns running workload Pods of release by Pod name.
func (f *fakeRuntime) workloadPods(release string) map[string]runtime.PodStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]runtime.PodStatus{}
	for _, p := range f.pods {
		if p.status.Labels[runtime.LabelRelease] == release && p.status.Labels[runtime.LabelRole] == "workload" {
			out[p.status.Labels[runtime.LabelPod]] = p.status
		}
	}
	return out
}

func (f *fakeRuntime) podsWithRole(release, role string) []runtime.PodStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []runtime.PodStatus
	for _, p := range f.pods {
		if p.status.Labels[runtime.LabelRelease] == release && p.status.Labels[runtime.LabelRole] == role {
			out = append(out, p.status)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func indexOf(events []string, prefix string) int {
	for i, e := range events {
		if strings.HasPrefix(e, prefix) {
			return i
		}
	}
	return -1
}
