package quadlet

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strings"
	"testing"

	"github.com/kube-compose/kube-compose/internal/helm"
	"github.com/kube-compose/kube-compose/internal/k8s"
	"github.com/kube-compose/kube-compose/internal/materializer"
	"github.com/kube-compose/kube-compose/internal/reconcile"
	"github.com/kube-compose/kube-compose/internal/runtime"
	"github.com/kube-compose/kube-compose/internal/state"
)

var update = flag.Bool("update", false, "rewrite golden files")

const (
	testRelease = "demo"
	testBin     = "/usr/local/bin/kube-compose"
)

type goldenCase struct {
	name     string
	chart    string // path relative to the repository root
	vipMode  string
	rootless bool
	selinux  bool
	ingress  [2]int32
}

var cases = []goldenCase{
	{name: "minimal-web", chart: "test/charts/minimal-web", vipMode: "route", rootless: true, selinux: true},
	{name: "init-and-sidecar", chart: "test/charts/init-and-sidecar", vipMode: "secondary"},
	{name: "stateful-headless", chart: "test/charts/stateful-headless", vipMode: "route", rootless: true},
	{name: "ingress-probes", chart: "test/charts/ingress-probes", vipMode: "route", rootless: true, ingress: [2]int32{8080, 8443}},
	{name: "bad-rollout", chart: "test/charts/bad-rollout", vipMode: "secondary", rootless: true},
	{name: "edge", chart: "internal/runtime/quadlet/testdata/charts/edge", vipMode: "secondary", selinux: true},
}

func repoPath(p string) string { return filepath.Join("..", "..", "..", p) }

func loadRelease(t *testing.T, chart string) *k8s.Release {
	t.Helper()
	ch, src, err := helm.LoadChart(repoPath(chart), helm.LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := helm.Render(context.Background(), ch, src, helm.RenderOptions{ReleaseName: testRelease})
	if err != nil {
		t.Fatal(err)
	}
	rel, err := k8s.DecodeRendered(r)
	if err != nil {
		t.Fatal(err)
	}
	return rel
}

func testConfig(gc goldenCase) Config {
	data, secrets := "/var/lib/kube-compose", "/run/kube-compose" //nolint:gosec // directory paths, not credentials
	if gc.rootless {
		data, secrets = //nolint:gosec // directory paths, not credentials
			"/home/app/.local/share/kube-compose", "/run/user/1000/kube-compose"
	}
	return Config{
		Subnet:           "10.90.7.0/24",
		VIPMode:          gc.vipMode,
		ServiceCIDR:      state.DefaultServiceCIDR,
		CtrlImage:        "localhost/kube-compose/kc-ctrl:v0.6.0",
		CtrlConfigDir:    data + "/systemd/" + testRelease + "/ctrl",
		ConfigRoot:       data + "/systemd/" + testRelease + "/volumes",
		SecretRoot:       secrets,
		PrepareCommand:   []string{testBin, "systemd-prepare", testRelease, "--state", data + "/state.db"},
		SELinux:          gc.selinux,
		Rootless:         gc.rootless,
		IngressHTTPPort:  gc.ingress[0],
		IngressHTTPSPort: gc.ingress[1],
	}
}

func compileCase(t *testing.T, gc goldenCase) (*Result, *k8s.Release) {
	t.Helper()
	rel := loadRelease(t, gc.chart)
	cfg := testConfig(gc)
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"), state.Options{})
	if err != nil {
		t.Fatal(err)
	}
	cidr := cfg.ServiceCIDR
	if gc.vipMode == "secondary" {
		cidr = "10.90.7.128/25"
	}
	vips, err := store.AllocateVIPs(rel.Name, cidr, reconcile.ServiceKeys(rel))
	if err != nil {
		t.Fatal(err)
	}
	res, err := Compile(&Input{Release: rel, VIPs: vips, Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	res.CtrlConfig.Generation = 1
	return res, rel
}

// goldenFiles renders a compile result as the files of its golden
// directory: every unit plus kc-ctrl's static ctrl-config.json.
func goldenFiles(t *testing.T, res *Result) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	for _, u := range res.Units {
		files[u.Name] = u.Data
	}
	b, err := json.MarshalIndent(res.CtrlConfig, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	files["ctrl-config.json"] = append(b, '\n')
	return files
}

func goldenDir(name string) string { return filepath.Join("testdata", "golden", name) }

func TestGolden(t *testing.T) {
	for _, gc := range cases {
		t.Run(gc.name, func(t *testing.T) {
			res, _ := compileCase(t, gc)
			files := goldenFiles(t, res)
			dir := goldenDir(gc.name)
			if *update {
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(dir, 0o750); err != nil {
					t.Fatal(err)
				}
				for name, data := range files {
					if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil { //nolint:gosec // test fixtures
						t.Fatal(err)
					}
				}
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatalf("%v (run `go test ./internal/runtime/quadlet/ -update` to create golden files)", err)
			}
			onDisk := map[string]bool{}
			for _, e := range entries {
				onDisk[e.Name()] = true
				if _, ok := files[e.Name()]; !ok {
					t.Errorf("golden file %s is no longer generated", e.Name())
				}
			}
			for _, name := range sortedKeys(files) {
				if !onDisk[name] {
					t.Errorf("generated %s has no golden file", name)
					continue
				}
				want, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // test fixtures
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(want, files[name]) {
					t.Errorf("%s differs from its golden file (rerun with -update and review the diff):\n--- got ---\n%s", name, files[name])
				}
			}
		})
	}
}

// quadletRunner runs Podman's Quadlet generator in dry-run mode over a
// directory of units.
type quadletRunner func(dir string, user bool) (stdout, stderr string, err error)

// findQuadlet locates the quadlet generator: $KC_QUADLET, the standard
// Linux install paths, or (on macOS, where Quadlet does not exist) the
// one inside a running Podman Machine, which shares /Users and $TMPDIR.
func findQuadlet(t *testing.T) (quadletRunner, string) {
	t.Helper()
	candidates := []string{os.Getenv("KC_QUADLET"), "/usr/libexec/podman/quadlet", "/usr/lib/podman/quadlet"}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if _, err := os.Stat(c); err != nil { //nolint:gosec // candidate quadlet binaries
			continue
		}
		bin := c
		return func(dir string, user bool) (string, string, error) {
			args := []string{"-dryrun"}
			if user {
				args = append(args, "-user")
			}
			cmd := exec.CommandContext(context.Background(), bin, args...) //nolint:gosec // test helper
			cmd.Env = append(os.Environ(), "QUADLET_UNIT_DIRS="+dir)
			var out, errb bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &errb
			err := cmd.Run()
			return out.String(), errb.String(), err
		}, bin
	}
	if goruntime.GOOS == "darwin" {
		if machine := runningMachine(); machine != "" {
			return func(dir string, user bool) (string, string, error) {
				remote := "QUADLET_UNIT_DIRS=" + dir + " /usr/libexec/podman/quadlet -dryrun"
				if user {
					remote += " -user"
				}
				cmd := exec.CommandContext(context.Background(), "podman", "machine", "ssh", machine, remote) //nolint:gosec // test helper
				var out, errb bytes.Buffer
				cmd.Stdout, cmd.Stderr = &out, &errb
				err := cmd.Run()
				return out.String(), errb.String(), err
			}, "podman machine ssh " + machine
		}
	}
	return nil, ""
}

// runningMachine returns $KC_PODMAN_MACHINE or the first running
// Podman Machine.
func runningMachine() string {
	if m := os.Getenv("KC_PODMAN_MACHINE"); m != "" {
		return m
	}
	if _, err := exec.LookPath("podman"); err != nil {
		return ""
	}
	out, err := exec.CommandContext(context.Background(), "podman", "machine", "list", "--format", "{{.Name}}|{{.Running}}").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		name, running, _ := strings.Cut(strings.TrimSpace(line), "|")
		if running == "true" {
			return strings.TrimSuffix(name, "*")
		}
	}
	return ""
}

// TestQuadletDryRun feeds every golden directory to Podman's own
// generator and requires a clean conversion: exit 0, no warning or error
// on stderr, and a generated service for every unit.
func TestQuadletDryRun(t *testing.T) {
	run, where := findQuadlet(t)
	if run == nil {
		if os.Getenv("KC_REQUIRE_QUADLET") == "1" {
			t.Fatal("quadlet generator not found (set KC_QUADLET, install podman, or start a Podman Machine)")
		}
		t.Skip("quadlet generator not found; set KC_REQUIRE_QUADLET=1 to make this fatal")
	}
	t.Logf("quadlet: %s", where)
	for _, gc := range cases {
		t.Run(gc.name, func(t *testing.T) {
			dir, err := filepath.Abs(goldenDir(gc.name))
			if err != nil {
				t.Fatal(err)
			}
			stdout, stderr, err := run(dir, gc.rootless)
			if err != nil {
				t.Fatalf("quadlet -dryrun failed: %v\n%s", err, stderr)
			}
			for _, line := range strings.Split(strings.TrimSpace(stderr), "\n") {
				if line == "" || strings.Contains(line, "Loading source unit file") {
					continue
				}
				t.Errorf("quadlet reported: %s", line)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if !unitExts[filepath.Ext(e.Name())] {
					continue
				}
				if svc := ServiceName(e.Name()); !strings.Contains(stdout, "---"+svc+"---") {
					t.Errorf("quadlet generated no %s for %s", svc, e.Name())
				}
			}
			if t.Failed() {
				t.Logf("quadlet stdout:\n%s", stdout)
			}
		})
	}
}

func unit(t *testing.T, res *Result, name string) string {
	t.Helper()
	for _, u := range res.Units {
		if u.Name == name {
			return string(u.Data)
		}
	}
	var names []string
	for _, u := range res.Units {
		names = append(names, u.Name)
	}
	t.Fatalf("no unit %s (have %v)", name, names)
	return ""
}

func TestUnitNamesAndOwnership(t *testing.T) {
	res, _ := compileCase(t, cases[2]) // stateful-headless
	var names []string
	for _, u := range res.Units {
		names = append(names, u.Name)
	}
	want := []string{
		"demo-data-db-0.volume", "demo-data-db-1.volume",
		"demo-db-0-db.container", "demo-db-0.pod", "demo-db-1-db.container", "demo-db-1.pod",
		"demo-kc-ctrl.container", "demo-kc-ctrl.pod", "demo.network",
	}
	if strings.Join(names, " ") != strings.Join(want, " ") {
		t.Fatalf("units = %v, want %v", names, want)
	}
	for _, u := range res.Units {
		s := string(u.Data)
		if !strings.HasPrefix(s, HeaderPrefix+testRelease+". ") {
			t.Errorf("%s lacks the ownership header", u.Name)
		}
		for _, l := range []string{runtime.LabelManaged + "=true", runtime.LabelRelease + "=demo",
			runtime.LabelNamespace + "=default", runtime.LabelWorkload + "=", runtime.LabelSpecHash + "="} {
			if !strings.Contains(s, "Label="+l) && !strings.Contains(s, `Label="`+l) {
				t.Errorf("%s lacks ownership label %s", u.Name, l)
			}
		}
	}
	// Ordinal order: db-1 starts after db-0's container.
	if s := unit(t, res, "demo-db-1.pod"); !strings.Contains(s, "After=demo-db-0-db.service") {
		t.Errorf("db-1 is not ordered after db-0:\n%s", s)
	}
	if s := unit(t, res, "demo-db-0.pod"); strings.Contains(s, "After=demo-db-") {
		t.Errorf("db-0 must not wait for another ordinal:\n%s", s)
	}
	// Stable per-ordinal volumes.
	if s := unit(t, res, "demo-db-1-db.container"); !strings.Contains(s, "Volume=demo-data-db-1.volume:/data") {
		t.Errorf("db-1 does not mount its ordinal volume:\n%s", s)
	}
}

func TestCtrlAndWorkloadUnits(t *testing.T) {
	res, _ := compileCase(t, cases[3]) // ingress-probes
	ctrlPod := unit(t, res, "demo-kc-ctrl.pod")
	ctrl := unit(t, res, "demo-kc-ctrl.container")
	for _, want := range []string{"ReadOnly=true", "DropCapability=ALL", "User=65532:65532", "NoNewPrivileges=true",
		"Restart=always", "HealthOnFailure=restart", `HealthCmd=["CMD","/kc-ctrl","-healthcheck","-admin-addr","127.0.0.1:19090"]`,
		"Volume=/home/app/.local/share/kube-compose/systemd/demo/ctrl:/etc/kc-ctrl/config:ro"} {
		if !strings.Contains(ctrl, want+"\n") {
			t.Errorf("kc-ctrl container lacks %q:\n%s", want, ctrl)
		}
	}
	if strings.Contains(ctrl, "podman.sock") || strings.Contains(ctrl, "docker.sock") {
		t.Errorf("kc-ctrl must not mount a runtime socket:\n%s", ctrl)
	}
	for _, want := range []string{"IP=10.90.7.2", "PublishPort=8080:8080/tcp", "PublishPort=8443:8443/tcp",
		"PodmanArgs=--sysctl=net.ipv4.ip_unprivileged_port_start=0", "--cap-add CAP_NET_ADMIN", "-net-setup"} {
		if !strings.Contains(ctrlPod, want) {
			t.Errorf("kc-ctrl pod lacks %q:\n%s", want, ctrlPod)
		}
	}
	api := unit(t, res, "demo-api-0-api.container")
	for _, want := range []string{"After=demo-kc-ctrl.service", "Memory=33554432", "PodmanArgs=--cpu-quota=20000 --cpu-period=100000",
		"HealthOnFailure=restart", "HealthInterval=5s", "HealthRetries=3", "ReadOnly=true", "User=65534:65534", "StopTimeout=10"} {
		if !strings.Contains(api, want+"\n") {
			t.Errorf("api container lacks %q:\n%s", want, api)
		}
	}
	if s := unit(t, res, "demo-api-0.pod"); !strings.Contains(s, "After=demo-kc-ctrl.service") || !strings.Contains(s, "DNS=10.90.7.2") {
		t.Errorf("api pod is not wired to kc-ctrl:\n%s", s)
	}
	if s := unit(t, res, "demo.network"); !strings.Contains(s, "PodmanArgs=--route=10.96.0.0/16,10.90.7.2") {
		t.Errorf("route mode network lacks the Service CIDR route:\n%s", s)
	}
	// Helm hooks are reported, not compiled.
	if len(res.Skipped) == 0 {
		t.Error("ingress-probes hooks are not reported as skipped")
	}
	// kc-ctrl's static config lists both replicas as endpoints and probes.
	var eps int
	for _, s := range res.CtrlConfig.Services {
		eps += len(s.Endpoints)
	}
	if eps != 2 || len(res.CtrlConfig.Probes) != 2 {
		t.Errorf("ctrl config: %d endpoints, %d probe targets; want 2 and 2", eps, len(res.CtrlConfig.Probes))
	}
}

func TestInitContainersRunInOrder(t *testing.T) {
	res, _ := compileCase(t, cases[1]) // init-and-sidecar
	pod := unit(t, res, "demo-app-0.pod")
	i1 := strings.Index(pod, "ExecStartPost=/usr/bin/podman run --rm --replace --name demo_default_app-0_init-1 ")
	i2 := strings.Index(pod, "ExecStartPost=/usr/bin/podman run --rm --replace --name demo_default_app-0_init-2 ")
	if i1 < 0 || i2 < 0 || i2 < i1 {
		t.Fatalf("initContainers are not sequential ExecStartPost commands:\n%s", pod)
	}
	if !strings.Contains(pod, "Requires=demo-app-0-work-volume.service") {
		t.Errorf("init containers' emptyDir volume is not required by the pod:\n%s", pod)
	}
	for _, c := range []string{"server", "sidecar"} {
		s := unit(t, res, "demo-app-0-"+c+".container")
		if !strings.Contains(s, "Pod=demo-app-0.pod") || !strings.Contains(s, "Volume=demo-app-0-work.volume:/work") {
			t.Errorf("%s is not in the pod with the shared emptyDir:\n%s", c, s)
		}
	}
	if s := unit(t, res, "demo.network"); strings.Contains(s, "--route") {
		t.Errorf("secondary mode network must not carry a route:\n%s", s)
	}
	if s := unit(t, res, "demo-kc-ctrl.pod"); !strings.Contains(s, "-secondary-cidr 10.90.7.128/25") {
		t.Errorf("secondary mode kc-ctrl lacks secondary IP setup:\n%s", s)
	}
	if s := unit(t, res, "demo-app-0.pod"); !strings.Contains(s, "WantedBy=multi-user.target") {
		t.Errorf("rootful units must be wanted by multi-user.target:\n%s", s)
	}
}

func TestSecretsStayOutOfUnits(t *testing.T) {
	res, rel := compileCase(t, cases[5]) // edge
	secrets := []string{"s3cr3t-P@ss", "tok-$(not-expanded)-42"}
	if rel.Lookup("Secret", "default", "creds") == nil {
		t.Fatal("edge chart lost its Secret")
	}
	for _, u := range res.Units {
		for _, s := range secrets {
			if strings.Contains(string(u.Data), s) || strings.Contains(string(u.Data), escapeSpecifiers(s)) {
				t.Errorf("unit %s contains Secret data %q", u.Name, s)
			}
		}
	}
	w := unit(t, res, "demo-worker-0-main.container")
	env := "/run/kube-compose/demo/default/worker-0/..env/main.env"
	if !strings.Contains(w, "EnvironmentFile="+env+"\n") {
		t.Fatalf("worker lacks its Secret env file:\n%s", w)
	}
	if len(res.EnvFiles) != 1 || res.EnvFiles[0].Path != env {
		t.Fatalf("env files = %+v", res.EnvFiles)
	}
	got := string(res.EnvFiles[0].Data)
	for _, want := range []string{"PASSWORD=s3cr3t-P@ss\n", "CREDS_password=s3cr3t-P@ss\n", "CREDS_token=tok-$(not-expanded)-42\n", "DSN=user:s3cr3t-P@ss@db\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("env file lacks %q:\n%s", want, got)
		}
	}
	for _, want := range []string{"Environment=LEVEL=debug", `Environment="LITERAL=cost $$5 and 50%% off"`} {
		if !strings.Contains(w, want+"\n") {
			t.Errorf("worker lacks %q:\n%s", want, w)
		}
	}
	if !res.NeedsPrepare || !strings.Contains(unit(t, res, "demo.network"), "ExecStartPre="+testBin+" systemd-prepare demo") {
		t.Error("Secret env must be rebuilt at boot by systemd-prepare")
	}
	for _, want := range []string{"Mount=type=volume,source=demo-shared.volume,destination=/srv/data,subpath=worker",
		"Volume=demo-worker-0-scratch.volume:/scratch", "SeccompProfile=unconfined", "AddCapability=CAP_NET_BIND_SERVICE",
		`HealthCmd=["CMD","sh","-c","test -e /srv"]`, "Image=docker.io/library/busybox:1.36.1", "WorkingDir=/srv",
		`Exec=-c "echo \"home=$$HOME pct=100%% quote='x' \\back\"\nexec sleep 3600\n"`, "Entrypoint=sh"} {
		if !strings.Contains(w, want+"\n") {
			t.Errorf("worker lacks %q:\n%s", want, w)
		}
	}
	if s := unit(t, res, "demo-worker-0.pod"); !strings.Contains(s, "PublishPort=19000:9000/tcp") {
		t.Errorf("hostPort not published:\n%s", s)
	}
	if s := unit(t, res, "demo-worker-0-scratch.volume"); !strings.Contains(s, "Type=tmpfs\nDevice=tmpfs\nOptions=size=16777216\n") {
		t.Errorf("memory emptyDir is not tmpfs:\n%s", s)
	}
	if s := unit(t, res, "demo-oneoff-0-app.container"); !strings.Contains(s, "Restart=on-failure\n") ||
		!strings.Contains(s, "Pull=always\n") || !strings.Contains(s, "Image=quay.io/prometheus/busybox:latest\n") {
		t.Errorf("bare Pod restart/pull policy wrong:\n%s", s)
	}
	sort.Strings(res.Skipped)
	if len(res.Skipped) != 2 || !strings.HasPrefix(res.Skipped[0], "Job/default/migrate") || !strings.HasPrefix(res.Skipped[1], "Job/default/report") {
		t.Errorf("skipped = %v", res.Skipped)
	}
}

func TestQuoting(t *testing.T) {
	for in, want := range map[string]string{
		"plain":        "plain",
		"two words":    `"two words"`,
		`a"b\c`:        `"a\"b\\c"`,
		"x\ny":         `"x\ny"`,
		"$HOME 100%":   `"$$HOME 100%%"`,
		"semi;colon":   `"semi;colon"`,
		"":             `""`,
		"it's":         `"it's"`,
		"--flag=a=b,c": "--flag=a=b,c",
	} {
		if got := quoteWord(in); got != want {
			t.Errorf("quoteWord(%q) = %s, want %s", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"busybox:1.36.1":            "docker.io/library/busybox:1.36.1",
		"library/busybox":           "docker.io/library/busybox",
		"bitnami/redis:7":           "docker.io/bitnami/redis:7",
		"quay.io/x/y:1":             "quay.io/x/y:1",
		"localhost/kc:dev":          "localhost/kc:dev",
		"registry:5000/team/app:v1": "registry:5000/team/app:v1",
	} {
		if got := QualifyImage(in); got != want {
			t.Errorf("QualifyImage(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestWriteUnitsOwnership(t *testing.T) {
	dir := t.TempDir()
	foreign := filepath.Join(dir, "other.container")
	if err := os.WriteFile(foreign, []byte("[Container]\nImage=x\n"), 0o644); err != nil { //nolint:gosec // test
		t.Fatal(err)
	}
	otherRel := filepath.Join(dir, "else-web-0.pod")
	if err := os.WriteFile(otherRel, newUnit("else").bytes(), 0o644); err != nil { //nolint:gosec // test
		t.Fatal(err)
	}
	mk := func(name, body string) Unit {
		u := newUnit("demo")
		u.section("Pod").add("PodName", body)
		return Unit{Name: name, Data: u.bytes()}
	}
	res, err := WriteUnits(dir, "demo", []Unit{mk("demo-a-0.pod", "a"), mk("demo-b-0.pod", "b")})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Created) != 2 || res.Changed() == false {
		t.Fatalf("first write: %+v", res)
	}
	res, err = WriteUnits(dir, "demo", []Unit{mk("demo-a-0.pod", "a2")})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.Updated, ",") != "demo-a-0.pod" || strings.Join(res.Removed, ",") != "demo-b-0.pod" {
		t.Fatalf("second write: %+v", res)
	}
	for _, p := range []string{foreign, otherRel} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("unowned file %s was touched: %v", p, err)
		}
	}
	if _, err := WriteUnits(dir, "demo", []Unit{{Name: "other.container", Data: mk("x", "x").Data}}); err == nil {
		t.Error("overwriting a file without the kube-compose header must fail")
	}
	if _, err := WriteUnits(dir, "demo", []Unit{{Name: "else-web-0.pod", Data: mk("x", "x").Data}}); err == nil {
		t.Error("overwriting another release's unit must fail")
	}
	removed, err := RemoveUnits(dir, "demo")
	if err != nil || strings.Join(removed, ",") != "demo-a-0.pod" {
		t.Fatalf("RemoveUnits = %v, %v", removed, err)
	}
}

func TestMaterialize(t *testing.T) {
	gc := cases[5] // edge: Secret env
	_, rel := compileCase(t, gc)
	root := t.TempDir()
	cfg := testConfig(gc)
	cfg.ConfigRoot, cfg.SecretRoot = filepath.Join(root, "volumes"), filepath.Join(root, "secrets")
	cfg.AllowDiskSecrets = true
	// Recompile with the temporary roots so paths point into root.
	again, err := Compile(&Input{Release: rel, VIPs: map[string]netip.Addr{}, Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if err := Materialize(again, rel, cfg); err != nil {
		t.Fatal(err)
	}
	f := again.EnvFiles[0].Path
	st, err := os.Stat(f)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("env file mode %v, want 0600", st.Mode().Perm())
	}
	if d, err := os.Stat(filepath.Dir(f)); err != nil || d.Mode().Perm() != materializer.SecretDirMode {
		t.Errorf("env dir mode %v (%v), want %v", d.Mode().Perm(), err, materializer.SecretDirMode)
	}
	if goruntime.GOOS == "darwin" {
		// macOS has no tmpfs: without --allow-disk-secrets this fails closed.
		cfg.AllowDiskSecrets = false
		if err := Materialize(again, rel, cfg); err == nil {
			t.Error("Secret env files on disk must fail closed without AllowDiskSecrets")
		}
	}
}
