package reconcile

import (
	"context"
	"net/netip"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/kube-compose/kube-compose/internal/helm"
	"github.com/kube-compose/kube-compose/internal/k8s"
	"github.com/kube-compose/kube-compose/internal/materializer"
	"github.com/kube-compose/kube-compose/internal/runtime"
)

func load(t *testing.T, name string, release string) *k8s.Release {
	t.Helper()
	ch, src, err := helm.LoadChart(filepath.Join("..", "..", "test", "charts", name), helm.LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := helm.Render(context.Background(), ch, src, helm.RenderOptions{ReleaseName: release})
	if err != nil {
		t.Fatal(err)
	}
	rel, err := k8s.DecodeRendered(r)
	if err != nil {
		t.Fatal(err)
	}
	return rel
}

func testEnv(t *testing.T, rel *k8s.Release) *Env {
	t.Helper()
	m, err := materializer.New(materializer.Options{
		ConfigRoot: filepath.Join(t.TempDir(), "cfg"), SecretRoot: "/run/test-secrets",
		FSType: func(string) (string, bool, error) { return "tmpfs", true, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return &Env{Release: rel.Name, Namespace: rel.Namespace, Network: "kc-" + rel.Name, CtrlIP: "10.90.1.2",
		SELinux: true, Rootless: true, Materializer: m}
}

func translateAll(t *testing.T, env *Env, rel *k8s.Release, kind, name string) []*PodInstance {
	t.Helper()
	o := rel.Lookup(kind, rel.Namespace, name)
	if o == nil {
		t.Fatalf("%s/%s not found", kind, name)
	}
	hash, err := PodSpecHash(rel, o, env.DevMounts)
	if err != nil {
		t.Fatal(err)
	}
	var out []*PodInstance
	for i, pn := range PodNames(o, hash) {
		ord := -1
		if kind == "StatefulSet" {
			ord = i
		}
		inst, err := TranslatePod(env, rel, o, pn, ord, hash)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, inst)
	}
	return out
}

func TestTranslateMinimalWeb(t *testing.T) {
	rel := load(t, "minimal-web", "r1")
	env := testEnv(t, rel)
	pods := translateAll(t, env, rel, "Deployment", "web")
	if len(pods) != 2 || pods[0].PodName == pods[1].PodName {
		t.Fatalf("want 2 distinct pods, got %v", pods)
	}
	p := pods[0]
	if !strings.HasPrefix(p.PodName, "web-"+p.SpecHash[:10]+"-") || len(p.PodName) != len("web-")+10+1+5 {
		t.Errorf("pod name %q", p.PodName)
	}
	s := p.Spec
	if s.Name != "r1_default_"+p.PodName || s.Hostname != p.PodName || s.Network != "kc-r1" {
		t.Errorf("pod identity: %+v", s)
	}
	if err := runtime.ValidateLabels(s.Labels); err != nil || s.Labels[runtime.LabelWorkload] != "deployment/web" {
		t.Errorf("labels %v: %v", s.Labels, err)
	}
	if !reflect.DeepEqual(s.DNSServers, []string{"10.90.1.2"}) ||
		!reflect.DeepEqual(s.DNSSearch, []string{"default.svc.cluster.local", "svc.cluster.local", "cluster.local"}) {
		t.Errorf("dns %v %v", s.DNSServers, s.DNSSearch)
	}
	c := s.Containers[0]
	if c.Env["API_TOKEN"] != "s3cr3t-token" {
		t.Errorf("secret env: %v", c.Env)
	}
	if c.Resources.CPUQuota != 10000 || c.Resources.CPUPeriod != 100000 || c.Resources.MemoryLimit != 32<<20 {
		t.Errorf("resources %+v", c.Resources)
	}
	if c.PullPolicy != "IfNotPresent" {
		t.Errorf("pull policy %q", c.PullPolicy)
	}
	if len(c.Mounts) != 2 || len(p.Materialized) != 2 {
		t.Fatalf("mounts %+v materialized %d", c.Mounts, len(p.Materialized))
	}
	for _, m := range c.Mounts {
		if m.Type != runtime.MountBind || !m.ReadOnly || m.SELinuxLabel != "Z" {
			t.Errorf("mount %+v", m)
		}
		if m.Destination == "/etc/credentials" && !strings.HasPrefix(m.Source, "/run/test-secrets/r1/default/") {
			t.Errorf("secret mount not under secret root: %s", m.Source)
		}
	}
	if s.UserNS != "" {
		t.Errorf("userns without dev mounts: %q", s.UserNS)
	}
}

func TestTranslateInitAndSidecar(t *testing.T) {
	rel := load(t, "init-and-sidecar", "r1")
	p := translateAll(t, testEnv(t, rel), rel, "Deployment", "app")[0]
	if len(p.Spec.InitContainers) != 2 || p.Spec.InitContainers[0].Name != "init-1" || p.Spec.InitContainers[1].Name != "init-2" {
		t.Fatalf("init containers %+v", p.Spec.InitContainers)
	}
	if len(p.Volumes) != 1 || p.Volumes[0].Name != p.Spec.Name+"_work" || p.Volumes[0].Labels[runtime.LabelRole] != "emptydir" {
		t.Fatalf("emptyDir volume %+v", p.Volumes)
	}
	for _, c := range append(p.Spec.InitContainers, p.Spec.Containers...) {
		if len(c.Mounts) != 1 || c.Mounts[0].Source != p.Volumes[0].Name || c.Mounts[0].Type != runtime.MountVolume {
			t.Errorf("%s mounts %+v", c.Name, c.Mounts)
		}
	}
	if got := p.Spec.Containers[0].Command; !reflect.DeepEqual(got, []string{"httpd", "-f", "-v", "-p", "8080", "-h", "/work"}) {
		t.Errorf("command %v", got)
	}
}

func TestTranslateStatefulSet(t *testing.T) {
	rel := load(t, "stateful-headless", "r1")
	pods := translateAll(t, testEnv(t, rel), rel, "StatefulSet", "db")
	if len(pods) != 2 {
		t.Fatal(len(pods))
	}
	for i, p := range pods {
		want := "db-" + string(rune('0'+i))
		if p.PodName != want || p.Ordinal != i || p.Spec.Labels[runtime.LabelOrdinal] != string(rune('0'+i)) {
			t.Errorf("pod %d: %s ordinal %d", i, p.PodName, p.Ordinal)
		}
		vol := "r1_default_data-" + want
		if len(p.Volumes) != 1 || p.Volumes[0].Name != vol || p.Volumes[0].Labels[runtime.LabelWorkload] != "persistentvolumeclaim/data-"+want {
			t.Errorf("ordinal volume %+v", p.Volumes)
		}
		if m := p.Spec.Containers[0].Mounts; len(m) != 1 || m[0].Source != vol || m[0].Destination != "/data" {
			t.Errorf("mounts %+v", m)
		}
	}
}

func TestTranslateProbesAndSecurity(t *testing.T) {
	rel := load(t, "ingress-probes", "r1")
	p := translateAll(t, testEnv(t, rel), rel, "Deployment", "api")[0]
	c := p.Spec.Containers[0]
	hc := c.HealthCheck
	if hc == nil || hc.OnFailure != "restart" || hc.Interval != 5*time.Second || hc.Timeout != 2*time.Second || hc.Retries != 3 {
		t.Fatalf("healthcheck %+v", hc)
	}
	if hc.Test[0] != "CMD-SHELL" || !strings.Contains(hc.Test[1], "http://127.0.0.1:8080/healthz") {
		t.Errorf("healthcheck test %v", hc.Test)
	}
	// Startup budget: 30 failures x 1s period.
	if hc.StartPeriod != 30*time.Second {
		t.Errorf("start period %s", hc.StartPeriod)
	}
	sec := c.Security
	if sec.User != "65534:65534" || !sec.ReadOnlyRootFilesystem || !sec.NoNewPrivileges || !reflect.DeepEqual(sec.CapDrop, []string{"ALL"}) {
		t.Errorf("security %+v", sec)
	}
	if len(p.Volumes) != 1 || p.Volumes[0].Medium != "Memory" {
		t.Errorf("memory emptyDir %+v", p.Volumes)
	}
	if c.Env["APP_VERSION"] != "v1" {
		t.Errorf("env %v", c.Env)
	}
}

func TestDevMount(t *testing.T) {
	dm, err := ParseDevMount("app/server=./src:/app/src")
	if err != nil {
		t.Fatal(err)
	}
	if dm.Workload != "app" || dm.Container != "server" || !filepath.IsAbs(dm.HostPath) || dm.Dest != "/app/src" {
		t.Errorf("parsed %+v", dm)
	}
	for _, bad := range []string{"app=./x:/y", "app/server", "app/server=./x", "app/server=./x:rel", "/server=./x:/y"} {
		if _, err := ParseDevMount(bad); err == nil {
			t.Errorf("%q: expected error", bad)
		}
	}
	rel := load(t, "init-and-sidecar", "r1")
	env := testEnv(t, rel)
	base := translateAll(t, env, rel, "Deployment", "app")[0]
	env.DevMounts = []DevMount{dm, {Workload: "deployment/app", Container: "sidecar", HostPath: "/h", Dest: "/work"}}
	p := translateAll(t, env, rel, "Deployment", "app")[0]
	if p.SpecHash == base.SpecHash {
		t.Error("dev mounts must change the spec hash")
	}
	if p.Spec.UserNS != "keep-id" {
		t.Errorf("userns %q", p.Spec.UserNS)
	}
	srv, side := p.Spec.Containers[0], p.Spec.Containers[1]
	last := srv.Mounts[len(srv.Mounts)-1]
	if last.Source != dm.HostPath || last.Destination != "/app/src" || last.SELinuxLabel != "z" || last.ReadOnly {
		t.Errorf("dev mount %+v", last)
	}
	// A dev mount on an existing mountPath replaces that volume.
	if len(side.Mounts) != 1 || side.Mounts[0].Source != "/h" {
		t.Errorf("sidecar mounts %+v", side.Mounts)
	}
}

func TestExpand(t *testing.T) {
	vars := map[string]string{"A": "1", "B": "two"}
	for in, want := range map[string]string{
		"$(A)-$(B)": "1-two", "$$(A)": "$(A)", "$(C)": "$(C)", "x$": "x$", "$(A": "$(A", "plain": "plain", "$x": "$x",
	} {
		if got := expand(in, vars); got != want {
			t.Errorf("expand(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLayout(t *testing.T) {
	l, err := NewLayout("kc-r", netip.MustParsePrefix("10.90.7.0/24"), VIPModeRoute, DefaultServiceCIDR)
	if err != nil {
		t.Fatal(err)
	}
	spec := l.NetworkSpec(runtime.OwnerLabels("r", "default", "network/kc-r", "h"))
	if spec.Gateway != "10.90.7.1" || spec.IPRange != "10.90.7.3-10.90.7.127" || l.CtrlIP.String() != "10.90.7.2" {
		t.Errorf("layout %+v", spec)
	}
	if len(spec.Routes) != 1 || spec.Routes[0] != (runtime.Route{Destination: "10.96.0.0/16", Gateway: "10.90.7.2"}) {
		t.Errorf("routes %+v", spec.Routes)
	}
	if spec.Labels[LabelVIPMode] != "route" || runtime.ValidateLabels(spec.Labels) != nil {
		t.Errorf("labels %v", spec.Labels)
	}
	if got := l.NetSetupArgs(); !reflect.DeepEqual(got, []string{"-net-setup", "-local-cidr", "10.96.0.0/16"}) {
		t.Errorf("net-setup %v", got)
	}

	s, err := NewLayout("kc-r", netip.MustParsePrefix("10.90.7.0/24"), VIPModeSecondary, DefaultServiceCIDR)
	if err != nil {
		t.Fatal(err)
	}
	if s.ServiceCIDR.String() != "10.90.7.128/25" || len(s.NetworkSpec(nil).Routes) != 0 {
		t.Errorf("secondary layout %+v", s)
	}
	if got := s.NetSetupArgs(); !reflect.DeepEqual(got, []string{"-net-setup", "-secondary-cidr", "10.90.7.128/25", "-iface", "eth0"}) {
		t.Errorf("net-setup %v", got)
	}
	if _, err := NewLayout("x", netip.MustParsePrefix("10.96.1.0/24"), VIPModeRoute, DefaultServiceCIDR); err == nil {
		t.Error("overlapping service CIDR must fail")
	}
	if _, err := NewLayout("x", netip.MustParsePrefix("10.90.0.0/16"), VIPModeRoute, DefaultServiceCIDR); err == nil {
		t.Error("non-/24 subnet must fail")
	}
}

func TestPickSubnet(t *testing.T) {
	pool := netip.MustParsePrefix("10.90.0.0/16")
	a, err := PickSubnet(pool, "rel", nil)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := PickSubnet(pool, "rel", nil); a != b {
		t.Errorf("not deterministic: %s vs %s", a, b)
	}
	c, err := PickSubnet(pool, "rel", []netip.Prefix{a})
	if err != nil || c == a || !pool.Contains(c.Addr()) || c.Bits() != 24 {
		t.Errorf("probe past used: %s (%v)", c, err)
	}
	small := netip.MustParsePrefix("10.90.0.0/23")
	if _, err := PickSubnet(small, "x", []netip.Prefix{small}); err == nil {
		t.Error("exhausted pool must fail")
	}
}

func TestResolveMode(t *testing.T) {
	if ResolveMode(VIPModeAuto, runtime.Capabilities{SupportsNetavarkRoutes: true}) != VIPModeRoute ||
		ResolveMode("", runtime.Capabilities{}) != VIPModeSecondary ||
		ResolveMode(VIPModeSecondary, runtime.Capabilities{SupportsNetavarkRoutes: true}) != VIPModeSecondary {
		t.Error("ResolveMode")
	}
}

func TestBuildCtrlConfig(t *testing.T) {
	rel := load(t, "ingress-probes", "r1")
	env := testEnv(t, rel)
	pods := translateAll(t, env, rel, "Deployment", "api")
	in := &CtrlInput{
		Generation: 4, Release: rel, AdminAddr: CtrlAdminAddr,
		VIPs: map[string]netip.Addr{"default/api": netip.MustParseAddr("10.96.3.4")},
		Pods: []RunningPod{{Instance: pods[0], ID: "id0", IP: "10.90.1.3"}, {Instance: pods[1], ID: "id1", IP: ""}},
	}
	cfg := BuildCtrlConfig(in)
	if cfg.Generation != 4 || cfg.Release != "r1" || len(cfg.Services) != 1 {
		t.Fatalf("config %+v", cfg)
	}
	svc := cfg.Services[0]
	if svc.ClusterIP != "10.96.3.4" || len(svc.Ports) != 1 || svc.Ports[0].Port != 80 || svc.Ports[0].TargetPort != 8080 || svc.Ports[0].Protocol != "TCP" {
		t.Errorf("service %+v", svc)
	}
	if len(svc.Endpoints) != 1 || svc.Endpoints[0].PodIP != "10.90.1.3" || svc.Endpoints[0].PodName != pods[0].PodName {
		t.Errorf("endpoints %+v (pods without IP are skipped)", svc.Endpoints)
	}
	if len(cfg.Ingresses) != 1 || len(cfg.Ingresses[0].Rules) != 1 {
		t.Fatalf("ingresses %+v", cfg.Ingresses)
	}
	r := cfg.Ingresses[0].Rules[0]
	if r.Host != "api.localtest.me" || r.Path != "/" || r.PathType != "Prefix" || r.ServiceName != "api" || r.ServicePort != 80 {
		t.Errorf("ingress rule %+v", r)
	}
	if len(cfg.Probes) != 1 {
		t.Fatalf("probes %+v", cfg.Probes)
	}
	pt := cfg.Probes[0]
	if pt.PodID != "id0" || pt.Startup == nil || pt.Readiness == nil || pt.Readiness.Port != 8080 || pt.Readiness.Path != "/readyz" ||
		pt.Startup.FailureThreshold != 30 || pt.Readiness.Scheme != "HTTP" {
		t.Errorf("probe target %+v startup %+v readiness %+v", pt, pt.Startup, pt.Readiness)
	}

	// Headless Service keeps clusterIP None and resolves named targetPort
	// from the workload template even before any Pod runs.
	srel := load(t, "stateful-headless", "r1")
	scfg := BuildCtrlConfig(&CtrlInput{Release: srel})
	if s := scfg.Services[0]; s.ClusterIP != "None" || s.Ports[0].TargetPort != 8080 {
		t.Errorf("headless %+v", s)
	}
}

func TestLivenessMapping(t *testing.T) {
	c := &corev1.Container{Name: "c", Ports: []corev1.ContainerPort{{Name: "p", ContainerPort: 9000}}}
	hc, err := livenessHealthCheck(c, &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromString("p")}}})
	if err != nil || hc.Test[1] != "nc -z -w 1 127.0.0.1 9000" || hc.Interval != 10*time.Second || hc.Retries != 3 {
		t.Errorf("tcp: %+v %v", hc, err)
	}
	hc, err = livenessHealthCheck(c, &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}})
	if err != nil || !reflect.DeepEqual(hc.Test, []string{"CMD", "true"}) {
		t.Errorf("exec: %+v %v", hc, err)
	}
	if _, err := livenessHealthCheck(c, &corev1.Probe{ProbeHandler: corev1.ProbeHandler{GRPC: &corev1.GRPCAction{Port: 1}}}); err == nil {
		t.Error("grpc liveness should be reported as unmapped")
	}
	if _, err := livenessHealthCheck(c, &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Port: intstr.FromString("nope")}}}); err == nil {
		t.Error("unknown named port must fail")
	}
}

func TestWriteCtrlConfigAtomic(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "r")
	cfg := BuildCtrlConfig(&CtrlInput{Generation: 7, Release: load(t, "minimal-web", "r")})
	if err := WriteCtrlConfig(dir, cfg); err != nil {
		t.Fatal(err)
	}
	gen, err := readGeneration(filepath.Join(dir, "ctrl-config.json"))
	if err != nil || gen != 7 {
		t.Fatalf("generation %d %v", gen, err)
	}
	m, _ := filepath.Glob(filepath.Join(dir, ".ctrl-config-*"))
	if len(m) != 0 {
		t.Errorf("temp files left: %v", m)
	}
}
