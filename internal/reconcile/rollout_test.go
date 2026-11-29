package reconcile

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/kube-compose/kube-compose/internal/helm"
	"github.com/kube-compose/kube-compose/internal/k8s"
	"github.com/kube-compose/kube-compose/internal/materializer"
	"github.com/kube-compose/kube-compose/internal/runtime"
	"github.com/kube-compose/kube-compose/internal/state"
)

func chartDir(name string) string { return filepath.Join("..", "..", "test", "charts", name) }

// input renders, decodes and plans a chart directory.
func input(t *testing.T, dir, release string, upgrade bool, sets ...string) *Input {
	t.Helper()
	ch, src, err := helm.LoadChart(dir, helm.LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := helm.Render(context.Background(), ch, src, helm.RenderOptions{
		ReleaseName: release, IsUpgrade: upgrade, Values: helm.ValueOptions{Values: sets},
	})
	if err != nil {
		t.Fatal(err)
	}
	rel, err := k8s.DecodeRendered(r)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := k8s.BuildPlan(rel, k8s.PlanOptions{Upgrade: upgrade})
	if err != nil {
		t.Fatal(err)
	}
	return &Input{Rendered: r, Release: rel, Plan: plan, Upgrade: upgrade}
}

func newTestDeployer(t *testing.T, f *fakeRuntime) (*Deployer, *state.Store) {
	t.Helper()
	dir := t.TempDir()
	store, err := state.Open(filepath.Join(dir, "state.db"), state.Options{})
	if err != nil {
		t.Fatal(err)
	}
	m, err := materializer.New(materializer.Options{
		ConfigRoot: filepath.Join(dir, "volumes"), SecretRoot: filepath.Join(dir, "secrets"),
		FSType: func(string) (string, bool, error) { return "tmpfs", true, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	d, err := New(Options{
		Runtime: f, Store: store, Materializer: m, CtrlImage: "kc-ctrl:test", CtrlConfigRoot: filepath.Join(dir, "ctrl"),
		Timeout: time.Second, DrainDelay: -1, PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	return d, store
}

func newPodNames(t *testing.T, in *Input, kind, name string) []string {
	t.Helper()
	o := in.Release.Lookup(kind, in.Release.Namespace, name)
	hash, err := PodSpecHash(in.Release, o, nil)
	if err != nil {
		t.Fatal(err)
	}
	return PodNames(o, hash)
}

func statuses(t *testing.T, store *state.Store, release string) []string {
	t.Helper()
	hist, err := store.History(release)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, h := range hist {
		out = append(out, string(h.Status))
	}
	return out
}

func assertNoViolations(t *testing.T, f *fakeRuntime) {
	t.Helper()
	for _, v := range f.Violations() {
		t.Error("zero-downtime invariant broken: " + v)
	}
}

func TestRollingUpdateZeroDowntime(t *testing.T) {
	f := newFakeRuntime(t)
	d, store := newTestDeployer(t, f)
	ctx := context.Background()
	v1 := input(t, chartDir("ingress-probes"), "r", false)
	res, err := d.Up(ctx, v1)
	if err != nil {
		t.Fatal(err)
	}
	if res.Revision != 1 || len(res.Pods) != 2 {
		t.Fatalf("install: revision %d, %d pods", res.Revision, len(res.Pods))
	}
	// hook-succeeded deleted the seed hook; migrate (before-hook-creation
	// only) is kept as a stopped Pod.
	hooks := f.podsWithRole("r", roleHook)
	if len(hooks) != 1 || hooks[0].Labels[runtime.LabelPod] != "api-migrate" || hooks[0].State != "Exited" {
		t.Fatalf("hook pods after install: %+v", hooks)
	}
	oldPods := f.workloadPods("r")
	if len(oldPods) != 2 {
		t.Fatalf("want 2 api pods, got %d", len(oldPods))
	}

	v2 := input(t, chartDir("ingress-probes"), "r", true, "appVersion=v2")
	diff, err := d.Diff(ctx, v2)
	if err != nil {
		t.Fatal(err)
	}
	if diff.Count(ActionUpdate) != 2 || diff.Count(ActionCreate) != 0 || diff.Count(ActionDelete) != 0 || diff.Count(ActionRun) != 2 {
		t.Fatalf("diff before upgrade: %s\n%+v", diff.Summary(), diff.Changes)
	}
	f.mu.Lock()
	f.events = nil
	f.mu.Unlock()
	res, err = d.Up(ctx, v2)
	if err != nil {
		t.Fatal(err)
	}
	if res.Revision != 2 {
		t.Fatalf("upgrade revision %d", res.Revision)
	}
	assertNoViolations(t, f)
	ev := f.Events()
	want := newPodNames(t, v2, "Deployment", "api")
	iMigrate, iSeed := indexOf(ev, "run api-migrate/"), indexOf(ev, "run api-seed/")
	iNew0, iNew1 := indexOf(ev, "create "+want[0]), indexOf(ev, "create "+want[1])
	if iMigrate < 0 || iSeed < iMigrate || iNew0 < iSeed {
		t.Errorf("hooks must run by weight before the rollout: %v", ev)
	}
	if indexOf(ev, "remove api-migrate") > iMigrate {
		t.Errorf("before-hook-creation must delete the previous hook pod first: %v", ev)
	}
	var stops []int
	for i, e := range ev {
		for name := range oldPods {
			if strings.HasPrefix(e, "stop "+name) {
				stops = append(stops, i)
			}
		}
	}
	if len(stops) != 2 || iNew0 >= stops[0] || stops[0] >= iNew1 || iNew1 >= stops[1] {
		t.Errorf("want surge create -> old stop -> create -> stop (maxSurge 1, maxUnavailable 0): %v", ev)
	}
	if !strings.Contains(ev[stops[0]], "grace=10") {
		t.Errorf("terminationGracePeriodSeconds not honored: %s", ev[stops[0]])
	}
	got := f.workloadPods("r")
	if len(got) != 2 || got[want[0]].ID == "" || got[want[1]].ID == "" {
		t.Errorf("after upgrade: pods %v, want %v", keysOf(got), want)
	}
	if s := statuses(t, store, "r"); strings.Join(s, ",") != "superseded,deployed" {
		t.Errorf("history %v", s)
	}
	diff, err = d.Diff(ctx, v2)
	if err != nil || diff.Count(ActionUnchanged) != 2 || diff.Count(ActionUpdate) != 0 {
		t.Errorf("diff after upgrade: %v %+v", err, diff)
	}
	// A re-run with the same spec keeps every Pod.
	f.mu.Lock()
	f.events = nil
	f.mu.Unlock()
	if _, err := d.Up(ctx, input(t, chartDir("ingress-probes"), "r", true, "appVersion=v2")); err != nil {
		t.Fatal(err)
	}
	for _, e := range f.Events() {
		if strings.HasPrefix(e, "create api-") && !strings.HasPrefix(e, "create api-migrate") && !strings.HasPrefix(e, "create api-seed") {
			t.Errorf("unchanged re-run recreated a pod: %s", e)
		}
	}
	assertNoViolations(t, f)
}

func TestAtomicRollbackOnProbeTimeout(t *testing.T) {
	f := newFakeRuntime(t)
	d, store := newTestDeployer(t, f)
	ctx := context.Background()
	if _, err := d.Up(ctx, input(t, chartDir("bad-rollout"), "b", false)); err != nil {
		t.Fatal(err)
	}
	before := f.workloadPods("b")
	var v1hash string
	for _, p := range before {
		v1hash = p.Labels[runtime.LabelSpecHash]
	}
	f.mu.Lock()
	f.ready = func(p runtime.PodStatus) bool { return p.Labels[runtime.LabelSpecHash] == v1hash }
	f.mu.Unlock()

	bad := input(t, chartDir("bad-rollout"), "b", true, "failReadiness=true", "appVersion=v2")
	bad.Atomic = true
	_, err := d.Up(ctx, bad)
	if !errors.Is(err, ErrRolledBack) {
		t.Fatalf("want ErrRolledBack, got %v", err)
	}
	if !strings.Contains(err.Error(), "not Ready") {
		t.Errorf("error should name the unready pod: %v", err)
	}
	assertNoViolations(t, f)
	hist, _ := store.History("b")
	if s := statuses(t, store, "b"); strings.Join(s, ",") != "superseded,failed,deployed" {
		t.Fatalf("history %v", s)
	}
	if hist[2].Description != "Rollback to 1" || hist[2].SpecHashes["Deployment/default/bad"] != hist[0].SpecHashes["Deployment/default/bad"] {
		t.Errorf("revision 3: %q hashes %v vs %v", hist[2].Description, hist[2].SpecHashes, hist[0].SpecHashes)
	}
	after := f.workloadPods("b")
	if len(after) != 2 {
		t.Fatalf("after rollback: %v (surge pods must be removed)", keysOf(after))
	}
	for name, p := range before {
		if after[name].ID != p.ID || after[name].State != "Running" {
			t.Errorf("old pod %s was disturbed: %+v", name, after[name])
		}
	}
	// The surge Pod was created and then removed by the rollback.
	ev := f.Events()
	surge := newPodNames(t, bad, "Deployment", "bad")[0]
	if indexOf(ev, "create "+surge) < 0 || indexOf(ev, "remove "+surge) < 0 {
		t.Errorf("surge pod lifecycle missing: %v", ev)
	}

	// Explicit rollback of the rolled-back release goes to revision 1 again.
	res, err := d.Rollback(ctx, "b", 0)
	if err != nil || res.Revision != 4 {
		t.Fatalf("rollback: %v %+v", err, res)
	}
	if s := statuses(t, store, "b"); strings.Join(s, ",") != "superseded,failed,superseded,deployed" {
		t.Errorf("history %v", s)
	}
	assertNoViolations(t, f)
}

func TestAtomicInstallFailureUninstalls(t *testing.T) {
	f := newFakeRuntime(t)
	f.ready = func(runtime.PodStatus) bool { return false }
	d, store := newTestDeployer(t, f)
	in := input(t, chartDir("bad-rollout"), "c", false, "failReadiness=true")
	in.Atomic = true
	if _, err := d.Up(context.Background(), in); !errors.Is(err, ErrRolledBack) {
		t.Fatalf("want ErrRolledBack, got %v", err)
	}
	if pods, _ := f.ListPods(context.Background(), "c"); len(pods) != 0 {
		t.Errorf("atomic install failure left %d pods", len(pods))
	}
	if _, _, err := f.InspectNetwork(context.Background(), NetworkName("c")); !errors.Is(err, runtime.ErrNotFound) {
		t.Error("network left behind")
	}
	// As with Helm, a rolled-back install leaves no release behind.
	if h, err := store.History("c"); !errors.Is(err, state.ErrNotFound) {
		t.Errorf("history %v, %v", h, err)
	}
}

func writeChart(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

const hookChartJob = `apiVersion: batch/v1
kind: Job
metadata:
  name: once
spec:
  backoffLimit: 0
  template:
    spec:
      restartPolicy: Never
      containers: [{name: c, image: busybox, command: ["true"]}]
`

const hookChartHook = `{{- if .Values.hook }}
apiVersion: batch/v1
kind: Job
metadata:
  name: keep
  annotations:
    helm.sh/hook: pre-install,pre-upgrade
    helm.sh/hook-delete-policy: hook-failed
spec:
  backoffLimit: 0
  template:
    spec:
      restartPolicy: Never
      containers: [{name: c, image: busybox, command: ["true"]}]
{{- end }}
`

func TestHookDeletePolicyAndJobs(t *testing.T) {
	dir := writeChart(t, map[string]string{
		"Chart.yaml":          "apiVersion: v2\nname: hooks\nversion: 0.1.0\n",
		"values.yaml":         "hook: true\n",
		"templates/job.yaml":  hookChartJob,
		"templates/hook.yaml": hookChartHook,
	})
	f := newFakeRuntime(t)
	d, _ := newTestDeployer(t, f)
	ctx := context.Background()
	if _, err := d.Up(ctx, input(t, dir, "h", false)); err != nil {
		t.Fatal(err)
	}
	if h := f.podsWithRole("h", roleHook); len(h) != 1 || h[0].State != "Exited" {
		t.Fatalf("hook-failed only: a succeeded hook keeps its pod: %+v", h)
	}
	if j := f.podsWithRole("h", roleJob); len(j) != 1 || j[0].State != "Exited" {
		t.Fatalf("completed job pod must be kept: %+v", j)
	}

	// Without the hook, the completed, unchanged Job does not run again.
	f.mu.Lock()
	f.events = nil
	f.mu.Unlock()
	if _, err := d.Up(ctx, input(t, dir, "h", true, "hook=false")); err != nil {
		t.Fatal(err)
	}
	if indexOf(f.Events(), "run once/") >= 0 {
		t.Errorf("unchanged completed Job ran again: %v", f.Events())
	}

	// The kept hook pod blocks a re-run (no before-hook-creation).
	_, err := d.Up(ctx, input(t, dir, "h", true))
	if err == nil || !strings.Contains(err.Error(), "still exists") {
		t.Fatalf("want 'still exists' error, got %v", err)
	}

	// A failing hook with hook-failed is deleted and fails the release.
	f2 := newFakeRuntime(t)
	f2.oneShot = func(pod, _ string) int {
		if pod == "keep" {
			return 3
		}
		return 0
	}
	d2, _ := newTestDeployer(t, f2)
	_, err = d2.Up(ctx, input(t, dir, "h2", false))
	if err == nil || !strings.Contains(err.Error(), "pre-install hook keep failed") {
		t.Fatalf("want hook failure, got %v", err)
	}
	if h := f2.podsWithRole("h2", roleHook); len(h) != 0 {
		t.Errorf("hook-failed must delete the failed hook pod: %+v", h)
	}
	if indexOf(f2.Events(), "run once/") >= 0 {
		t.Error("workloads must not be applied after a failed pre-install hook")
	}
}

// A Job's finished containers stay in its Pod, so its initContainers
// must be marked as such: `logs job/<name>` shows the main container.
func TestJobInitContainersAreMarked(t *testing.T) {
	dir := writeChart(t, map[string]string{
		"Chart.yaml": "apiVersion: v2\nname: initjob\nversion: 0.1.0\n",
		"templates/job.yaml": `apiVersion: batch/v1
kind: Job
metadata:
  name: migrate
spec:
  template:
    spec:
      restartPolicy: Never
      initContainers:
        - {name: wait, image: "busybox:1.36", command: ["true"]}
        - {name: fetch, image: "busybox:1.36", command: ["true"]}
      containers:
        - {name: run, image: "busybox:1.36", command: ["true"]}
`,
	})
	f := newFakeRuntime(t)
	d, _ := newTestDeployer(t, f)
	if _, err := d.Up(context.Background(), input(t, dir, "ij", false)); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, c := range f.oneShotSpecs {
		if i, ok := c.Labels[runtime.LabelInit]; ok {
			got[c.Name] = i
		}
	}
	if want := map[string]string{"wait": "0", "fetch": "1"}; !maps.Equal(got, want) {
		t.Errorf("init labels = %v, want %v", got, want)
	}
}

func TestDiffScaleAndDelete(t *testing.T) {
	f := newFakeRuntime(t)
	d, _ := newTestDeployer(t, f)
	ctx := context.Background()
	if _, err := d.Up(ctx, input(t, chartDir("ingress-probes"), "s", false)); err != nil {
		t.Fatal(err)
	}
	diff, err := d.Diff(ctx, input(t, chartDir("ingress-probes"), "s", true, "appVersion=v2", "replicas=3"))
	if err != nil {
		t.Fatal(err)
	}
	if diff.Count(ActionUpdate) != 2 || diff.Count(ActionCreate) != 1 {
		t.Errorf("scale up + change: %s", diff.Summary())
	}
	diff, err = d.Diff(ctx, input(t, chartDir("ingress-probes"), "s", true, "replicas=1"))
	if err != nil {
		t.Fatal(err)
	}
	// replicas is not part of the Pod template hash.
	if diff.Count(ActionUnchanged) != 1 || diff.Count(ActionUpdate) != 0 || diff.Count(ActionDelete) != 1 {
		t.Errorf("scale down: %s", diff.Summary())
	}
	diff, err = d.Diff(ctx, input(t, chartDir("minimal-web"), "s", true))
	if err != nil {
		t.Fatal(err)
	}
	if diff.Count(ActionDelete) != 2 || diff.Count(ActionCreate) != 2 {
		t.Errorf("other chart: %s", diff.Summary())
	}
	var b strings.Builder
	if err := diff.Write(&b, false); err != nil || !strings.Contains(b.String(), "no longer in the chart") {
		t.Errorf("diff output:\n%s", b.String())
	}

	// Scaling down without a spec change deletes the highest-named Pod
	// and keeps the rest.
	if _, err := d.Up(ctx, input(t, chartDir("ingress-probes"), "s", true, "replicas=1")); err != nil {
		t.Fatal(err)
	}
	if got := f.workloadPods("s"); len(got) != 1 {
		t.Errorf("after scale down: %v", keysOf(got))
	}
	assertNoViolations(t, f)
}

func TestRolloutParams(t *testing.T) {
	rel := load(t, "ingress-probes", "r")
	o := rel.Lookup("Deployment", "default", "api")
	if p := Rollout(o); p.Recreate || p.MaxSurge != 1 || p.MaxUnavailable != 0 {
		t.Errorf("ingress-probes: %+v", p)
	}
	dep := o.Obj.(*appsv1.Deployment)
	dep.Spec.Strategy.RollingUpdate = nil
	r := int32(10)
	dep.Spec.Replicas = &r
	if p := Rollout(o); p.MaxSurge != 3 || p.MaxUnavailable != 2 {
		t.Errorf("defaults for 10 replicas: %+v (want 25%% -> surge 3, unavailable 2)", p)
	}
	zero := intstr.FromInt32(0)
	dep.Spec.Strategy.RollingUpdate = &appsv1.RollingUpdateDeployment{MaxSurge: &zero, MaxUnavailable: &zero}
	if p := Rollout(o); p.MaxSurge != 1 {
		t.Errorf("0/0 must not stall: %+v", p)
	}
	dep.Spec.Strategy = appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}
	if p := Rollout(o); !p.Recreate {
		t.Errorf("Recreate: %+v", p)
	}
	bad := load(t, "bad-rollout", "r").Lookup("Deployment", "default", "bad")
	if p := Rollout(bad); p.Deadline != 30*time.Second {
		t.Errorf("progressDeadlineSeconds: %+v", p)
	}
}

func TestCheckHostPorts(t *testing.T) {
	caps := runtime.Capabilities{RuntimeName: "podman", Rootless: true, UnprivilegedPortStart: 1024}
	err := CheckHostPorts(caps, 80)
	if err == nil || !strings.Contains(err.Error(), "sudo sysctl -w net.ipv4.ip_unprivileged_port_start=80") ||
		!strings.Contains(err.Error(), "--ingress-http-port") {
		t.Fatalf("port 80: %v", err)
	}
	if err := CheckHostPorts(caps, 0, 8080, 8443); err != nil {
		t.Errorf("unprivileged ports: %v", err)
	}
	caps.UnprivilegedPortStart = -1
	if err := CheckHostPorts(caps, 80); err != nil {
		t.Errorf("unknown port start (remote engine) must not fail: %v", err)
	}
	caps.UnprivilegedPortStart, caps.Rootless = 1024, false
	if err := CheckHostPorts(caps, 80); err != nil {
		t.Errorf("rootful: %v", err)
	}
}

func TestDecodeRevisionRoundTrip(t *testing.T) {
	in := input(t, chartDir("ingress-probes"), "rt", false)
	b, err := encodeRendered(in.Rendered)
	if err != nil {
		t.Fatal(err)
	}
	_, rel, err := DecodeRevision(state.Revision{Release: "rt", Number: 1, Rendered: b})
	if err != nil {
		t.Fatal(err)
	}
	h1, _ := k8s.SpecHashes(in.Release)
	h2, _ := k8s.SpecHashes(rel)
	if len(h1) == 0 || strings.Join(keysOf(h1), ",") != strings.Join(keysOf(h2), ",") || h1["Deployment/default/api"] != h2["Deployment/default/api"] {
		t.Errorf("spec hashes differ after round trip: %v vs %v", h1, h2)
	}
	if len(rel.Hooks) != 2 || rel.Hooks[0].Hook.Weight != -5 {
		t.Errorf("hooks: %d", len(rel.Hooks))
	}
	if _, _, err := DecodeRevision(state.Revision{Release: "rt", Number: 2}); !errors.Is(err, ErrNoRenderedState) {
		t.Errorf("legacy revision: %v", err)
	}
}

func keysOf[V any](m map[string]V) []string { return keys(m) }

// TestIngressPortsKeptAcrossUpgrade: an upgrade that does not repeat the
// Ingress port flags keeps kc-ctrl (and its published ports) instead of
// replacing it, while an explicit 0 unpublishes.
func TestIngressPortsKeptAcrossUpgrade(t *testing.T) {
	f := newFakeRuntime(t)
	d, _ := newTestDeployer(t, f)
	ctx := context.Background()
	ctrlPod := func() runtime.PodStatus {
		t.Helper()
		pods := f.podsWithRole("ip", "ctrl")
		if len(pods) != 1 {
			t.Fatalf("want 1 kc-ctrl pod, got %d", len(pods))
		}
		return pods[0]
	}
	d.opts.IngressHTTPPort, d.opts.IngressHTTPSPort = 18080, IngressPortKeep
	res, err := d.Up(ctx, input(t, chartDir("ingress-probes"), "ip", false))
	if err != nil {
		t.Fatal(err)
	}
	if res.IngressPorts != [2]int32{18080, 0} {
		t.Fatalf("install ports %v", res.IngressPorts)
	}
	first := ctrlPod()
	if first.Labels[LabelIngressHTTPPort] != "18080" {
		t.Fatalf("kc-ctrl labels %v", first.Labels)
	}

	d.opts.IngressHTTPPort = IngressPortKeep
	res, err = d.Up(ctx, input(t, chartDir("ingress-probes"), "ip", true, "appVersion=v2"))
	if err != nil {
		t.Fatal(err)
	}
	if got := ctrlPod(); got.ID != first.ID || res.IngressPorts != [2]int32{18080, 0} {
		t.Fatalf("upgrade without port flags replaced kc-ctrl (%s -> %s) or lost ports %v", first.ID, got.ID, res.IngressPorts)
	}

	d.opts.IngressHTTPPort = 0
	res, err = d.Up(ctx, input(t, chartDir("ingress-probes"), "ip", true, "appVersion=v3"))
	if err != nil {
		t.Fatal(err)
	}
	if got := ctrlPod(); got.ID == first.ID || got.Labels[LabelIngressHTTPPort] != "" || res.IngressPorts != [2]int32{} {
		t.Fatalf("explicit 0 must unpublish: pod %s labels %v ports %v", got.ID, got.Labels, res.IngressPorts)
	}
}

// TestCtrlStatusIsStreamed: waiting for rollouts reads kc-ctrl /status
// from one streaming exec per session instead of one exec per poll, and
// still works through one-shot execs with a kc-ctrl lacking -watch.
func TestCtrlStatusIsStreamed(t *testing.T) {
	for _, noWatch := range []bool{false, true} {
		t.Run(fmt.Sprintf("noWatch=%v", noWatch), func(t *testing.T) {
			f := newFakeRuntime(t)
			f.noWatch = noWatch
			d, _ := newTestDeployer(t, f)
			ctx := context.Background()
			in := input(t, chartDir("ingress-probes"), "s", false)
			in.Wait = true
			if _, err := d.Up(ctx, in); err != nil {
				t.Fatal(err)
			}
			up := input(t, chartDir("ingress-probes"), "s", true, "appVersion=v2")
			if _, err := d.Up(ctx, up); err != nil {
				t.Fatal(err)
			}
			assertNoViolations(t, f)
			f.mu.Lock()
			execs, watches := f.execs, f.watches
			f.mu.Unlock()
			t.Logf("one-shot execs %d, watch streams %d", execs, watches)
			if watches == 0 {
				t.Fatal("no status stream was started")
			}
			if !noWatch && (execs > 2 || watches > 4) {
				t.Errorf("status should be streamed: %d one-shot execs, %d streams", execs, watches)
			}
			if noWatch && execs == 0 {
				t.Error("without -watch, one-shot execs must be used")
			}
		})
	}
}
