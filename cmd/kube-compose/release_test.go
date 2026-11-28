package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/pflag"

	"github.com/kube-compose/kube-compose/internal/reconcile"
	"github.com/kube-compose/kube-compose/internal/state"
)

// isolate points every command at an empty state database and no runtime.
func isolate(t *testing.T) *state.Store {
	t.Helper()
	root := t.TempDir()
	t.Setenv(dataDirEnv, root)
	t.Setenv("CONTAINER_HOST", "unix://"+filepath.Join(root, "missing.sock"))
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(root, "missing.sock"))
	store, err := openStore()
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func parseChartFlags(t *testing.T, cf *chartFlags, args ...string) {
	t.Helper()
	fs := pflag.NewFlagSet("chart", pflag.ContinueOnError)
	cf.register(fs)
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
}

// valuesChart writes a chart whose ConfigMap shows the values it got.
func valuesChart(t *testing.T, defaults string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "demo")
	files := map[string]string{
		"Chart.yaml":  "apiVersion: v2\nname: demo\nversion: 0.1.0\n",
		"values.yaml": defaults,
		"README.md":   "# demo readme\n",
		"templates/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}\ndata:\n" +
			"  all: {{ printf \"a=%v b=%v c=%v num=%v upgrade=%v\" .Values.a .Values.b .Values.c .Values.num .Release.IsUpgrade | quote }}\n",
		"templates/NOTES.txt": "installed {{ .Release.Name }}\n",
	}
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

// record renders a release as install or upgrade would and stores it as
// deployed, standing in for a runtime.
func record(t *testing.T, store *state.Store, release, ref string, strategy func(*chartFlags), args ...string) string {
	t.Helper()
	var cf chartFlags
	parseChartFlags(t, &cf, args...)
	if strategy != nil {
		strategy(&cf)
	}
	rec, err := lookupRelease(release)
	if err != nil {
		t.Fatal(err)
	}
	var errOut strings.Builder
	p, err := prepare(t.Context(), &errOut, ref, &cf, false, rec)
	if err != nil {
		t.Fatalf("prepare: %v\n%s", err, errOut.String())
	}
	rev := newTestRevision(p)
	created, err := store.CreateRevision(rev)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetStatus(release, created.Number, state.StatusDeployed, "test"); err != nil {
		t.Fatal(err)
	}
	return created.Manifest
}

func TestUpgradeReusesValuesLikeHelm(t *testing.T) {
	store := isolate(t)
	chart := valuesChart(t, "a: default\nb: default\nc: default\nnum: 0\n")
	check := func(manifest, want string) {
		t.Helper()
		if !strings.Contains(manifest, want) {
			t.Errorf("manifest lacks %q:\n%s", want, manifest)
		}
	}
	with := func(s valueFlags) func(*chartFlags) {
		return func(cf *chartFlags) { cf.strategy = s.strategy() }
	}

	check(record(t, store, "r", chart, nil, "--set", "a=one,num=1000000", "-n", "team"), "a=one b=default c=default num=1000000 upgrade=false")
	// No new values: the previous ones and the namespace are kept.
	check(record(t, store, "r", chart, nil), "a=one b=default c=default num=1000000 upgrade=true")
	if rev, err := store.DeployedRevision("r"); err != nil || rev.Namespace != "team" {
		t.Errorf("namespace = %q, %v; want team", rev.Namespace, err)
	}
	// New values replace the previous ones.
	check(record(t, store, "r", chart, nil, "--set", "b=two"), "a=default b=two c=default num=0")
	// --reset-then-reuse-values merges them over the new chart defaults.
	changed := valuesChart(t, "a: new\nb: new\nc: new\nnum: 0\n")
	check(record(t, store, "r", changed, with(valueFlags{resetThenReuse: true}), "--set", "a=three"), "a=three b=two c=new")
	// --reuse-values keeps the previous chart defaults.
	newer := valuesChart(t, "a: newer\nb: newer\nc: newer\nnum: 0\n")
	check(record(t, store, "r", newer, with(valueFlags{reuse: true})), "a=three b=two c=new")
	// --reset-values returns to the chart.
	check(record(t, store, "r", newer, with(valueFlags{reset: true})), "a=newer b=newer c=newer")

	// values.local.yaml is read on every render and loses to reused values.
	local := filepath.Join(chart, "values.local.yaml")
	if err := os.WriteFile(local, []byte("a: local\nc: local\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check(record(t, store, "l", chart, nil, "--set", "a=flag"), "a=flag b=default c=local")
	check(record(t, store, "l", chart, nil), "a=flag b=default c=local")
	if err := os.WriteFile(local, []byte("c: edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check(record(t, store, "l", chart, nil), "a=flag b=default c=edited")

	// A different namespace names a different release in Helm.
	var cf chartFlags
	parseChartFlags(t, &cf, "-n", "other")
	rec, err := lookupRelease("r")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prepare(t.Context(), &strings.Builder{}, chart, &cf, false, rec); err == nil || !strings.Contains(err.Error(), `namespace "team"`) {
		t.Errorf("upgrade into another namespace: %v", err)
	}
}

func TestInstallAndUpgradeGuards(t *testing.T) {
	store := isolate(t)
	chart := valuesChart(t, "a: x\n")

	if out, err := run(t, "upgrade", "r", chart); err == nil || !strings.Contains(err.Error(), "no deployed releases") {
		t.Errorf("upgrade of a missing release: %v\n%s", err, out)
	}
	out, err := run(t, "upgrade", "--install", "r", chart, "--dry-run")
	if err != nil || !strings.Contains(out, "pending-install (dry run") || !strings.Contains(out, "kind: ConfigMap") {
		t.Errorf("dry run: %v\n%s", err, out)
	}
	if _, err := store.History("r"); !errors.Is(err, state.ErrNotFound) {
		t.Errorf("dry run recorded a revision: %v", err)
	}

	record(t, store, "r", chart, nil)
	if _, err := run(t, "install", "r", chart); err == nil || !strings.Contains(err.Error(), "still in use") {
		t.Errorf("install over a live release: %v", err)
	}
	if err := store.SetStatus("r", 1, state.StatusUninstalled, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, "install", "r", chart); err == nil || !strings.Contains(err.Error(), "--replace") {
		t.Errorf("install over a kept history: %v", err)
	}
	if out, err := run(t, "install", "r", chart, "--replace", "--dry-run"); err != nil {
		t.Errorf("install --replace: %v\n%s", err, out)
	}
	if _, err := run(t, "install", "only-one-argument"); err == nil {
		t.Error("install needs a release and a chart")
	}
}

func TestListGetAndShow(t *testing.T) {
	store := isolate(t)
	chart := valuesChart(t, "a: x\n")
	record(t, store, "one", chart, nil, "--set", "a=y")
	record(t, store, "two", chart, nil, "-n", "team")
	if err := store.SetStatus("two", 1, state.StatusUninstalled, "test"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args         []string
		want, absent string
	}{
		{[]string{"list"}, "one", "two"},
		{[]string{"ls", "--all", "-q"}, "one\ntwo\n", "NAME"},
		{[]string{"list", "--all", "-n", "team"}, "two", "one"},
		{[]string{"get", "values", "one"}, "USER-SUPPLIED VALUES:\na: \"y\"\n", "COMPUTED"},
		{[]string{"get", "values", "two", "--all", "-o", "yaml"}, "a: x\n", "COMPUTED"},
		{[]string{"get", "manifest", "one"}, "kind: ConfigMap", "NOTES"},
		{[]string{"get", "notes", "one"}, "installed one", "kind:"},
		{[]string{"get", "all", "one", "--revision", "1"}, "MANIFEST:", "pending"},
		{[]string{"hist", "one"}, "deployed", "uninstalled"},
		{[]string{"show", "chart", chart}, "name: demo", "a: x"},
		{[]string{"inspect", "values", chart}, "a: x", "name: demo"},
		{[]string{"show", "all", chart}, "# demo readme", "kind:"},
		{[]string{"template", chart}, "name: release-name", "name: demo\n"},
		{[]string{"lint", chart, "--ignored"}, "0 ignored item(s)", "supported,"},
	} {
		out, err := run(t, tc.args...)
		if err != nil || !strings.Contains(out, tc.want) || strings.Contains(out, tc.absent) {
			t.Errorf("%v: err=%v, want %q without %q:\n%s", tc.args, err, tc.want, tc.absent, out)
		}
	}
	for _, old := range []string{"up", "down", "ps"} {
		if _, err := run(t, old); err == nil || !strings.Contains(err.Error(), "unknown command") {
			t.Errorf("%q must no longer exist: %v", old, err)
		}
	}
}

func newTestRevision(p *prepared) state.Revision {
	return reconcile.NewRevision(&reconcile.Input{Rendered: p.l.rendered, Release: p.l.release, Plan: p.plan, Upgrade: p.upgrade})
}
