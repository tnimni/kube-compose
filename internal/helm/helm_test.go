package helm

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	chartutil "helm.sh/helm/v4/pkg/chart/v2/util"
)

var fixtures = []string{"minimal-web", "init-and-sidecar", "stateful-headless", "ingress-probes", "bad-rollout"}

func fixtureDir(name string) string {
	return filepath.Join("..", "..", "test", "charts", name)
}

func render(t *testing.T, ref string, opts RenderOptions) *Rendered {
	t.Helper()
	ch, src, err := LoadChart(ref, LoadOptions{})
	if err != nil {
		t.Fatalf("load %s: %v", ref, err)
	}
	r, err := Render(context.Background(), ch, src, opts)
	if err != nil {
		t.Fatalf("render %s: %v", ref, err)
	}
	return r
}

// copyChart copies a fixture chart to a temp dir so tests can add files.
func copyChart(t *testing.T, name string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), name)
	if err := os.CopyFS(dst, os.DirFS(fixtureDir(name))); err != nil {
		t.Fatal(err)
	}
	return dst
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func manifestContaining(r *Rendered, path string) string {
	for _, m := range r.Manifests {
		if m.Path == path {
			return m.Content
		}
	}
	return ""
}

func TestRenderAllFixtures(t *testing.T) {
	want := map[string]struct{ manifests, hooks int }{
		"minimal-web":       {4, 0},
		"init-and-sidecar":  {2, 0},
		"stateful-headless": {2, 0},
		"ingress-probes":    {3, 2},
		"bad-rollout":       {3, 0},
	}
	for _, name := range fixtures {
		t.Run(name, func(t *testing.T) {
			r := render(t, fixtureDir(name), RenderOptions{ReleaseName: "rel", Namespace: "ns1"})
			if got := len(r.Manifests); got != want[name].manifests {
				t.Errorf("manifests = %d, want %d", got, want[name].manifests)
			}
			if got := len(r.Hooks); got != want[name].hooks {
				t.Errorf("hooks = %d, want %d", got, want[name].hooks)
			}
			if r.ReleaseName != "rel" || r.Namespace != "ns1" {
				t.Errorf("release metadata = %s/%s", r.ReleaseName, r.Namespace)
			}
			if len(r.Templates) == 0 {
				t.Error("raw templates not collected")
			}
			for _, m := range r.Manifests {
				if strings.Contains(m.Content, "helm.sh/hook") {
					t.Errorf("hook leaked into manifests: %s", m.Path)
				}
			}
		})
	}
}

func TestReleaseMetadataInTemplates(t *testing.T) {
	r := render(t, fixtureDir("minimal-web"), RenderOptions{ReleaseName: "shop"})
	if r.Namespace != DefaultNamespace {
		t.Errorf("namespace defaulted to %q", r.Namespace)
	}
	svc := manifestContaining(r, "minimal-web/templates/service.yaml")
	for _, s := range []string{"app.kubernetes.io/instance: shop", "app.kubernetes.io/managed-by: Helm", "helm.sh/chart: minimal-web-0.1.0"} {
		if !strings.Contains(svc, s) {
			t.Errorf("service missing %q:\n%s", s, svc)
		}
	}
	// Release name defaults to the chart name.
	r = render(t, fixtureDir("minimal-web"), RenderOptions{})
	if r.ReleaseName != "minimal-web" {
		t.Errorf("default release name = %q", r.ReleaseName)
	}
}

func TestRenderRejectsBadReleaseName(t *testing.T) {
	ch, src, err := LoadChart(fixtureDir("minimal-web"), LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Render(context.Background(), ch, src, RenderOptions{ReleaseName: "Bad_Name"}); err == nil {
		t.Fatal("expected invalid release name error")
	}
}

func TestLoadArchive(t *testing.T) {
	ch, _, err := LoadChart(fixtureDir("stateful-headless"), LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	tgz, err := chartutil.Save(ch, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(tgz, ".tgz") {
		t.Fatalf("unexpected archive name %s", tgz)
	}
	ch2, src, err := LoadChart(tgz, LoadOptions{})
	if err != nil {
		t.Fatalf("load archive: %v", err)
	}
	if src.Kind != "archive" || src.Dir != "" {
		t.Errorf("source = %+v", src)
	}
	r, err := Render(context.Background(), ch2, src, RenderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Manifests) != 2 {
		t.Errorf("archive manifests = %d, want 2", len(r.Manifests))
	}
}

func TestLoadMissingChart(t *testing.T) {
	if _, _, err := LoadChart(filepath.Join(t.TempDir(), "nope"), LoadOptions{}); err == nil {
		t.Fatal("expected error for missing chart")
	}
}

func TestOCIReference(t *testing.T) {
	if !hasTag("registry.example.com:5000/charts/web:1.2.3") {
		t.Error("tag not detected")
	}
	if hasTag("registry.example.com:5000/charts/web") {
		t.Error("registry port mistaken for a tag")
	}
	got, err := resolveOCIRef(nil, "oci://registry.example.com/charts/web", "1.2.3")
	if err != nil || got != "registry.example.com/charts/web:1.2.3" {
		t.Errorf("resolve with --version = %q, %v", got, err)
	}
	got, err = resolveOCIRef(nil, "oci://registry.example.com/charts/web:0.9.0", "")
	if err != nil || got != "registry.example.com/charts/web:0.9.0" {
		t.Errorf("resolve tagged = %q, %v", got, err)
	}
	if _, err := resolveOCIRef(nil, "oci://registry.example.com/charts/web:0.9.0", "1.0.0"); err == nil {
		t.Error("expected conflict between tag and --version")
	}
	// An unreachable registry fails cleanly instead of panicking.
	if _, _, err := LoadChart("oci://127.0.0.1:1/charts/web:1.0.0", LoadOptions{PlainHTTP: true}); err == nil {
		t.Error("expected pull error from unreachable registry")
	}
}

func TestValuesPrecedence(t *testing.T) {
	dir := copyChart(t, "minimal-web")
	cmPath := "minimal-web/templates/configmap.yaml"

	// Chart defaults only.
	r := render(t, dir, RenderOptions{})
	if !strings.Contains(manifestContaining(r, cmPath), "hello from minimal-web") {
		t.Fatal("chart default not rendered")
	}

	// values.local.yaml is auto-detected and overrides values.yaml.
	writeFile(t, filepath.Join(dir, LocalValuesName), "greeting: from-local\nreplicas: 3\n")
	r = render(t, dir, RenderOptions{})
	if !strings.Contains(manifestContaining(r, cmPath), "from-local") {
		t.Error("values.local.yaml not merged")
	}
	if !reflect.DeepEqual(r.ValueFiles, []string{filepath.Join(dir, LocalValuesName)}) {
		t.Errorf("value files = %v", r.ValueFiles)
	}

	// --no-local-values disables it.
	r = render(t, dir, RenderOptions{Values: ValueOptions{NoLocalValues: true}})
	if strings.Contains(manifestContaining(r, cmPath), "from-local") || len(r.ValueFiles) != 0 {
		t.Error("--no-local-values did not skip values.local.yaml")
	}

	// -f overrides values.local.yaml; later -f overrides earlier.
	f1 := filepath.Join(t.TempDir(), "values.prod.yaml")
	f2 := filepath.Join(t.TempDir(), "values.extra.yaml")
	writeFile(t, f1, "greeting: from-f1\nreplicas: 4\n")
	writeFile(t, f2, "greeting: from-f2\n")
	r = render(t, dir, RenderOptions{Values: ValueOptions{ValueFiles: []string{f1, f2}}})
	cm := manifestContaining(r, cmPath)
	if !strings.Contains(cm, "from-f2") {
		t.Errorf("later -f did not win:\n%s", cm)
	}
	if !strings.Contains(manifestContaining(r, "minimal-web/templates/deployment.yaml"), "replicas: 4") {
		t.Error("-f replicas not applied over values.local.yaml")
	}

	// --set beats every file; --set-string keeps strings.
	r = render(t, dir, RenderOptions{Values: ValueOptions{
		ValueFiles:   []string{f1},
		Values:       []string{"greeting=from-set", "replicas=5"},
		StringValues: []string{"apiToken=12345"},
	}})
	if !strings.Contains(manifestContaining(r, cmPath), "from-set") {
		t.Error("--set did not override -f")
	}
	if !strings.Contains(manifestContaining(r, "minimal-web/templates/deployment.yaml"), "replicas: 5") {
		t.Error("--set replicas not applied")
	}
	if !strings.Contains(manifestContaining(r, "minimal-web/templates/secret.yaml"), `API_TOKEN: "12345"`) {
		t.Error("--set-string not applied")
	}
	if r.Values["replicas"] != int64(5) {
		t.Errorf("merged replicas = %#v", r.Values["replicas"])
	}
}

func TestValuesFileMissing(t *testing.T) {
	ch, src, err := LoadChart(fixtureDir("minimal-web"), LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = Render(context.Background(), ch, src, RenderOptions{Values: ValueOptions{ValueFiles: []string{"/nonexistent/values.yaml"}}})
	if err == nil {
		t.Fatal("expected error for missing values file")
	}
}

func TestHookParsingAndWeightOrder(t *testing.T) {
	r := render(t, fixtureDir("ingress-probes"), RenderOptions{})

	// The chart declares seed (weight 5) before migrate (weight -5).
	pre := r.HooksFor(HookPreInstall)
	var names []string
	for _, h := range pre {
		names = append(names, h.Name)
	}
	if !reflect.DeepEqual(names, []string{"api-migrate", "api-seed"}) {
		t.Fatalf("pre-install order = %v, want [api-migrate api-seed]", names)
	}
	migrate, seed := pre[0], pre[1]
	if migrate.Weight != -5 || seed.Weight != 5 {
		t.Errorf("weights = %d, %d", migrate.Weight, seed.Weight)
	}
	if migrate.Kind != "Job" || migrate.Path != "ingress-probes/templates/hooks.yaml" {
		t.Errorf("migrate = %+v", migrate)
	}
	if !reflect.DeepEqual(seed.Events, []string{HookPreInstall, HookPreUpgrade}) {
		t.Errorf("seed events = %v", seed.Events)
	}
	if !reflect.DeepEqual(seed.DeletePolicies, []string{DeleteBeforeHookCreation, DeleteHookSucceeded}) {
		t.Errorf("seed delete policies = %v", seed.DeletePolicies)
	}
	if !seed.HasDeletePolicy(DeleteHookSucceeded) || migrate.HasDeletePolicy(DeleteHookSucceeded) {
		t.Error("HasDeletePolicy mismatch")
	}
	if !reflect.DeepEqual(migrate.DeletePolicies, []string{DeleteBeforeHookCreation}) {
		t.Errorf("migrate delete policies = %v", migrate.DeletePolicies)
	}
	if got := r.HooksFor(HookPreUpgrade); len(got) != 2 || got[0].Name != "api-migrate" {
		t.Errorf("pre-upgrade hooks = %+v", got)
	}
	if got := r.HooksFor(HookPostInstall); len(got) != 0 {
		t.Errorf("post-install hooks = %+v", got)
	}

	// Hooks disabled by value.
	r = render(t, fixtureDir("ingress-probes"), RenderOptions{Values: ValueOptions{Values: []string{"hooks.enabled=false"}}})
	if len(r.Hooks) != 0 {
		t.Errorf("hooks rendered while disabled: %d", len(r.Hooks))
	}
}

func TestSortHooksTieBreak(t *testing.T) {
	hooks := []Hook{
		{Name: "c", Kind: "Job", Weight: 1},
		{Name: "b", Kind: "Job", Weight: 1},
		{Name: "a", Kind: "Job", Weight: 2},
		{Name: "z", Kind: "Job", Weight: -10},
		{Name: "b", Kind: "ConfigMap", Weight: 1},
	}
	SortHooks(hooks)
	var got []string
	for _, h := range hooks {
		got = append(got, h.Kind+"/"+h.Name)
	}
	want := []string{"Job/z", "ConfigMap/b", "Job/b", "Job/c", "Job/a"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

const hookChartYAML = "apiVersion: v2\nname: hooky\nversion: 0.1.0\n"

func TestHookDefaultsAndValidation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "hooky")
	writeFile(t, filepath.Join(dir, "Chart.yaml"), hookChartYAML)
	writeFile(t, filepath.Join(dir, "templates", "hook.yaml"), `apiVersion: v1
kind: Pod
metadata:
  name: post
  annotations:
    helm.sh/hook: post-install
    helm.sh/hook-weight: " 3 "
spec:
  restartPolicy: Never
  containers: [{name: c, image: busybox}]
`)
	r := render(t, dir, RenderOptions{})
	if len(r.Hooks) != 1 {
		t.Fatalf("hooks = %d", len(r.Hooks))
	}
	h := r.Hooks[0]
	if h.Weight != 3 {
		t.Errorf("weight = %d, want 3", h.Weight)
	}
	if !reflect.DeepEqual(h.DeletePolicies, []string{DeleteBeforeHookCreation}) {
		t.Errorf("default delete policy = %v", h.DeletePolicies)
	}

	for name, ann := range map[string]string{
		"bad-weight": `helm.sh/hook-weight: "heavy"`,
		"bad-policy": `helm.sh/hook-delete-policy: "sometimes"`,
	} {
		t.Run(name, func(t *testing.T) {
			d := filepath.Join(t.TempDir(), "hooky")
			writeFile(t, filepath.Join(d, "Chart.yaml"), hookChartYAML)
			writeFile(t, filepath.Join(d, "templates", "hook.yaml"), "apiVersion: batch/v1\nkind: Job\nmetadata:\n  name: j\n  annotations:\n    helm.sh/hook: pre-install\n    "+ann+"\n")
			ch, src, err := LoadChart(d, LoadOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Render(context.Background(), ch, src, RenderOptions{}); err == nil {
				t.Fatal("expected hook annotation validation error")
			}
		})
	}
}

func TestLookupRendersEmptyOffline(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "lk")
	writeFile(t, filepath.Join(dir, "Chart.yaml"), "apiVersion: v2\nname: lk\nversion: 0.1.0\n")
	writeFile(t, filepath.Join(dir, "templates", "cm.yaml"), `{{- $s := lookup "v1" "Secret" .Release.Namespace "existing" }}
apiVersion: v1
kind: ConfigMap
metadata:
  name: lk
data:
  found: {{ if $s }}"yes"{{ else }}"no"{{ end }}
`)
	r := render(t, dir, RenderOptions{})
	if !strings.Contains(manifestContaining(r, "lk/templates/cm.yaml"), `found: "no"`) {
		t.Fatalf("lookup did not return empty offline:\n%+v", r.Manifests)
	}
}

func TestNotesExtracted(t *testing.T) {
	dir := copyChart(t, "init-and-sidecar")
	writeFile(t, filepath.Join(dir, "templates", "NOTES.txt"), "Installed {{ .Release.Name }}")
	r := render(t, dir, RenderOptions{ReleaseName: "demo"})
	if r.Notes != "Installed demo" {
		t.Errorf("notes = %q", r.Notes)
	}
	for _, m := range r.Manifests {
		if strings.HasSuffix(m.Path, "NOTES.txt") {
			t.Error("NOTES.txt leaked into manifests")
		}
	}
}

func TestSubchartDependencies(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "parent")
	writeFile(t, filepath.Join(dir, "Chart.yaml"), `apiVersion: v2
name: parent
version: 0.1.0
dependencies:
  - name: child
    version: 0.1.0
    condition: child.enabled
`)
	writeFile(t, filepath.Join(dir, "values.yaml"), "child:\n  enabled: true\n  msg: hi\n")
	writeFile(t, filepath.Join(dir, "charts", "child", "Chart.yaml"), "apiVersion: v2\nname: child\nversion: 0.1.0\n")
	writeFile(t, filepath.Join(dir, "charts", "child", "templates", "cm.yaml"),
		"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: child\ndata:\n  msg: {{ .Values.msg }}\n")

	r := render(t, dir, RenderOptions{})
	if len(r.Manifests) != 1 || r.Manifests[0].Path != "parent/charts/child/templates/cm.yaml" {
		t.Fatalf("manifests = %+v", r.Manifests)
	}
	if _, ok := r.Templates["parent/charts/child/templates/cm.yaml"]; !ok {
		t.Errorf("subchart template source missing: %v", r.Templates)
	}
	r = render(t, dir, RenderOptions{Values: ValueOptions{Values: []string{"child.enabled=false"}}})
	if len(r.Manifests) != 0 {
		t.Errorf("disabled subchart still rendered: %+v", r.Manifests)
	}
}

func TestRejectsLibraryChart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "lib")
	writeFile(t, filepath.Join(dir, "Chart.yaml"), "apiVersion: v2\nname: lib\nversion: 0.1.0\ntype: library\n")
	ch, src, err := LoadChart(dir, LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Render(context.Background(), ch, src, RenderOptions{}); err == nil {
		t.Fatal("library chart must not be installable")
	}
}
