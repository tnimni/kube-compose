package materializer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/kube-compose/kube-compose/internal/helm"
	"github.com/kube-compose/kube-compose/internal/k8s"
)

func readLink(t *testing.T, p string) string {
	t.Helper()
	s, err := os.Readlink(p)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p) //nolint:gosec // test path
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func perm(t *testing.T, p string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

// layouts returns the publication strategies testable on this platform.
func layouts() []bool {
	if platformSwapLayout {
		return []bool{false, true}
	}
	return []bool{false}
}

func layoutName(swap bool) string {
	if swap {
		return "dir-exchange"
	}
	return "symlink"
}

func newWriter(dir string, swap bool) *AtomicWriter {
	w := NewAtomicWriter(dir, 0o755)
	w.swap = swap
	return w
}

// assertLayout checks the ..data entry for the writer's strategy and
// returns the name of the current payload directory.
func assertLayout(t *testing.T, w *AtomicWriter) string {
	t.Helper()
	data := filepath.Join(w.Dir, "..data")
	fi, err := os.Lstat(data)
	if err != nil {
		t.Fatal(err)
	}
	if w.swap {
		if !fi.IsDir() {
			t.Fatalf("..data mode %v; want directory", fi.Mode())
		}
		return "..data"
	}
	if fi.Mode()&fs.ModeSymlink == 0 {
		t.Fatalf("..data mode %v; want symlink", fi.Mode())
	}
	gen := readLink(t, data)
	if !strings.HasPrefix(gen, "..") || strings.Contains(gen, "/") {
		t.Fatalf("..data target %q", gen)
	}
	if _, err := time.Parse(genTimeLayout, gen[:len(genTimeLayout)]); err != nil {
		t.Fatalf("..data target %q is not a timestamped generation: %v", gen, err)
	}
	return gen
}

func TestAtomicWriterLayout(t *testing.T) {
	for _, swap := range layouts() {
		t.Run(layoutName(swap), func(t *testing.T) { testLayout(t, swap) })
	}
}

func testLayout(t *testing.T, swap bool) {
	dir := filepath.Join(t.TempDir(), "vol")
	w := newWriter(dir, swap)
	changed, err := w.Write(Payload{
		"a.txt":      {Data: []byte("A1"), Mode: 0o644},
		"sub/b.txt":  {Data: []byte("B1"), Mode: 0o640},
		"sub/c/d.sh": {Data: []byte("#!/bin/sh"), Mode: 0o755},
	})
	if err != nil || !changed {
		t.Fatalf("first write: changed=%v err=%v", changed, err)
	}
	gen1 := assertLayout(t, w)
	gens1, err := w.generations()
	if err != nil {
		t.Fatal(err)
	}
	if got := readLink(t, filepath.Join(dir, "a.txt")); got != "..data/a.txt" {
		t.Errorf("a.txt -> %q", got)
	}
	if got := readLink(t, filepath.Join(dir, "sub")); got != "..data/sub" {
		t.Errorf("sub -> %q", got)
	}
	if mustRead(t, filepath.Join(dir, "sub", "b.txt")) != "B1" || mustRead(t, filepath.Join(dir, "a.txt")) != "A1" {
		t.Error("content mismatch")
	}
	if perm(t, filepath.Join(dir, "sub", "c", "d.sh")) != 0o755 || perm(t, filepath.Join(dir, "sub", "b.txt")) != 0o640 {
		t.Error("file modes not applied")
	}

	// Identical payload: no new generation.
	changed, err = w.Write(Payload{
		"a.txt":      {Data: []byte("A1"), Mode: 0o644},
		"sub/b.txt":  {Data: []byte("B1"), Mode: 0o640},
		"sub/c/d.sh": {Data: []byte("#!/bin/sh"), Mode: 0o755},
	})
	if err != nil || changed || assertLayout(t, w) != gen1 {
		t.Fatalf("identical write: changed=%v err=%v", changed, err)
	}
	if gens, _ := w.generations(); len(gens) != len(gens1) {
		t.Fatalf("identical write created a generation: %v -> %v", gens1, gens)
	}
	// Mode-only change is a change.
	changed, err = w.Write(Payload{
		"a.txt":      {Data: []byte("A1"), Mode: 0o600},
		"sub/b.txt":  {Data: []byte("B1"), Mode: 0o640},
		"sub/c/d.sh": {Data: []byte("#!/bin/sh"), Mode: 0o755},
	})
	if err != nil || !changed {
		t.Fatalf("mode change: changed=%v err=%v", changed, err)
	}

	// Drop a.txt and sub/, add new.txt.
	changed, err = w.Write(Payload{"new.txt": {Data: []byte("N"), Mode: 0o644}})
	if err != nil || !changed {
		t.Fatalf("update: changed=%v err=%v", changed, err)
	}
	assertLayout(t, w)
	for _, gone := range []string{"a.txt", "sub"} {
		if _, err := os.Lstat(filepath.Join(dir, gone)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s still present: %v", gone, err)
		}
	}
	if mustRead(t, filepath.Join(dir, "new.txt")) != "N" {
		t.Error("new.txt content")
	}
	// A foreign file in the directory is left alone.
	if err := os.WriteFile(filepath.Join(dir, "foreign"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(Payload{"new.txt": {Data: []byte("N2"), Mode: 0o644}}); err != nil {
		t.Fatal(err)
	}
	if mustRead(t, filepath.Join(dir, "foreign")) != "x" {
		t.Error("foreign file touched")
	}
	// A user-visible name colliding with a regular file is refused.
	if _, err := w.Write(Payload{"foreign": {Data: []byte("y"), Mode: 0o644}}); err == nil {
		t.Error("overwrote a non-symlink entry")
	}
}

func TestValidatePaths(t *testing.T) {
	w := NewAtomicWriter(filepath.Join(t.TempDir(), "v"), 0o755)
	for _, p := range []string{"", "/abs", "../x", "a/../../x", "..data", "..hidden", "a//b", "a/", "./a", `a\b`} {
		if _, err := w.Write(Payload{p: {Data: []byte("x"), Mode: 0o644}}); err == nil {
			t.Errorf("path %q accepted", p)
		}
	}
	if _, err := w.Write(Payload{"a": {Mode: 0o644}, "a/b": {Mode: 0o644}}); err == nil {
		t.Error("file/dir conflict accepted")
	}
	if err := ValidatePath("ok/..ish/file"); err != nil {
		t.Errorf("nested dot-dot-prefixed segment rejected: %v", err)
	}
}

// TestConcurrentReadersNeverENOENT hammers the symlink swap with readers
// resolving paths through the user-visible links and through ..data
// while old generations are garbage-collected underneath them.
func TestConcurrentReadersNeverENOENT(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vol")
	w := NewAtomicWriter(dir, 0o755)
	w.Grace = 50 * time.Millisecond
	payload := func(v int) Payload {
		s := []byte(fmt.Sprintf("v%06d", v))
		return Payload{
			"config.json":    {Data: s, Mode: 0o644},
			"nested/value":   {Data: s, Mode: 0o644},
			"nested/deep/id": {Data: s, Mode: 0o644},
		}
	}
	if _, err := w.Write(payload(0)); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var (
		wg       sync.WaitGroup
		reads    atomic.Int64
		writes   atomic.Int64
		failMu   sync.Mutex
		failures []string
	)
	// Run for at least 1.5s and until readers and the writer have contended
	// enough, which takes longer on a slow machine.
	enough := func() bool { return reads.Load() >= 1000 && writes.Load() >= 50 }
	go func() {
		defer cancel()
		for start := time.Now(); time.Since(start) < 30*time.Second; time.Sleep(20 * time.Millisecond) {
			if time.Since(start) >= 1500*time.Millisecond && enough() {
				return
			}
		}
	}()
	fail := func(format string, args ...any) {
		failMu.Lock()
		defer failMu.Unlock()
		if len(failures) < 20 {
			failures = append(failures, fmt.Sprintf(format, args...))
		}
	}
	paths := []string{
		filepath.Join(dir, "config.json"),
		filepath.Join(dir, "nested", "value"),
		filepath.Join(dir, "nested", "deep", "id"),
		filepath.Join(dir, "..data", "config.json"),
	}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for ctx.Err() == nil {
				p := paths[i%len(paths)]
				b, err := os.ReadFile(p) //nolint:gosec // test path
				if err != nil {
					fail("read %s: %v", p, err)
					return
				}
				if len(b) != 7 || b[0] != 'v' {
					fail("torn read %s: %q", p, b)
					return
				}
				reads.Add(1)
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for v := 1; ctx.Err() == nil; v++ {
			if _, err := w.Write(payload(v)); err != nil {
				fail("write %d: %v", v, err)
				return
			}
			writes.Add(1)
		}
	}()
	wg.Wait()
	for _, f := range failures {
		t.Error(f)
	}
	if !enough() {
		t.Fatalf("insufficient contention: %d reads, %d writes", reads.Load(), writes.Load())
	}
	// Garbage collection ran during the test: far fewer generations remain
	// than were written.
	gens, err := w.generations()
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(gens)) >= writes.Load()/2 {
		t.Fatalf("%d generations left after %d writes; GC did not run", len(gens), writes.Load())
	}
	t.Logf("%d reads, %d writes, %d generations retained", reads.Load(), writes.Load(), len(gens))
}

func TestGenerationGC(t *testing.T) {
	for _, swap := range layouts() {
		t.Run(layoutName(swap), func(t *testing.T) { testGC(t, swap) })
	}
}

func testGC(t *testing.T, swap bool) {
	dir := filepath.Join(t.TempDir(), "vol")
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	w := newWriter(dir, swap)
	w.Grace = time.Second
	w.now = func() time.Time { return now }
	write := func(v string) {
		t.Helper()
		if _, err := w.Write(Payload{"k": {Data: []byte(v), Mode: 0o644}}); err != nil {
			t.Fatal(err)
		}
		if got := mustRead(t, filepath.Join(dir, "k")); got != v {
			t.Fatalf("k = %q after writing %q", got, v)
		}
	}
	// retained returns the payload versions still on disk, sorted.
	retained := func() string {
		t.Helper()
		gens, err := w.generations()
		if err != nil {
			t.Fatal(err)
		}
		set := map[string]bool{mustRead(t, filepath.Join(dir, "..data", "k")): true}
		for _, g := range gens {
			b, err := os.ReadFile(filepath.Join(dir, g.name, "k")) //nolint:gosec // test path
			if err != nil {
				set["<"+g.name+">"] = true
				continue
			}
			set[string(b)] = true
		}
		return strings.Join(sortedSet(set), ",")
	}
	write("1")
	now = now.Add(10 * time.Millisecond)
	write("2")
	now = now.Add(10 * time.Millisecond)
	write("3")
	if got := retained(); got != "1,2,3" {
		t.Fatalf("within grace: retained %s; want 1,2,3", got)
	}
	now = now.Add(2 * time.Second)
	write("4")
	// 1 and 2 were superseded > grace ago; 3 is the latest superseded.
	if got := retained(); got != "3,4" {
		t.Fatalf("after grace: retained %s; want 3,4", got)
	}
	// An interrupted write leaves an unpublished generation behind.
	orphan := now.Add(time.Millisecond).Format(genTimeLayout) + "_orphan"
	if err := os.Mkdir(filepath.Join(dir, orphan), 0o750); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	write("4") // unchanged payload, but GC still runs
	if gens, _ := w.generations(); len(gens) == 0 || strings.Contains(fmt.Sprint(gens), "orphan") {
		t.Fatalf("orphan handling: generations %v", gens)
	}
	if got := retained(); got != "3,4" {
		t.Fatalf("after orphan GC: retained %s; want 3,4", got)
	}
	if err := w.Prune(); err != nil {
		t.Fatal(err)
	}
	if got := retained(); got != "4" {
		t.Fatalf("after Prune: retained %s; want 4", got)
	}
}

type fakeResolver struct {
	cms     map[string]*corev1.ConfigMap
	secrets map[string]*corev1.Secret
}

func (f fakeResolver) ConfigMap(n string) *corev1.ConfigMap { return f.cms[n] }
func (f fakeResolver) Secret(n string) *corev1.Secret       { return f.secrets[n] }

func i32(v int32) *int32 { return &v }
func bptr(v bool) *bool  { return &v }

func TestBuildPayload(t *testing.T) {
	r := fakeResolver{
		cms: map[string]*corev1.ConfigMap{"cfg": {
			Data:       map[string]string{"a": "1", "b": "2"},
			BinaryData: map[string][]byte{"bin": {0, 1}},
		}},
		secrets: map[string]*corev1.Secret{"sec": {
			Data:       map[string][]byte{"user": []byte("old"), "pass": []byte("p")},
			StringData: map[string]string{"user": "admin"},
		}},
	}
	cases := []struct {
		name string
		vol  corev1.Volume
		want map[string]string
		mode map[string]os.FileMode
		err  string
	}{
		{name: "configmap all keys", vol: corev1.Volume{Name: "v", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "cfg"}}}},
			want: map[string]string{"a": "1", "b": "2", "bin": "\x00\x01"}, mode: map[string]os.FileMode{"a": 0o644}},
		{name: "configmap items and modes", vol: corev1.Volume{Name: "v", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "cfg"}, DefaultMode: i32(0o640),
			Items: []corev1.KeyToPath{{Key: "a", Path: "x/a.conf"}, {Key: "b", Path: "b", Mode: i32(0o600)}}}}},
			want: map[string]string{"x/a.conf": "1", "b": "2"}, mode: map[string]os.FileMode{"x/a.conf": 0o640, "b": 0o600}},
		{name: "configmap missing key", vol: corev1.Volume{Name: "v", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "cfg"}, Items: []corev1.KeyToPath{{Key: "zz", Path: "z"}}}}},
			err: `key "zz" not found`},
		{name: "configmap missing optional", vol: corev1.Volume{Name: "v", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "nope"}, Optional: bptr(true)}}},
			want: map[string]string{}},
		{name: "configmap missing required", vol: corev1.Volume{Name: "v", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "nope"}}}},
			err: `ConfigMap "nope" not found`},
		{name: "secret stringData merge, mode capped", vol: corev1.Volume{Name: "v", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: "sec", DefaultMode: i32(0o755)}}},
			want: map[string]string{"user": "admin", "pass": "p"}, mode: map[string]os.FileMode{"user": 0o600}},
		{name: "secret 0400 honored", vol: corev1.Volume{Name: "v", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: "sec", DefaultMode: i32(0o400)}}},
			want: map[string]string{"user": "admin", "pass": "p"}, mode: map[string]os.FileMode{"pass": 0o400}},
		{name: "projected mixed is secret", vol: corev1.Volume{Name: "v", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
			Sources: []corev1.VolumeProjection{
				{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "cfg"}, Items: []corev1.KeyToPath{{Key: "a", Path: "a"}}}},
				{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "sec"}, Items: []corev1.KeyToPath{{Key: "pass", Path: "p"}}}},
			}}}},
			want: map[string]string{"a": "1", "p": "p"}, mode: map[string]os.FileMode{"a": 0o600, "p": 0o600}},
		{name: "projected duplicate path", vol: corev1.Volume{Name: "v", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
			Sources: []corev1.VolumeProjection{
				{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "cfg"}, Items: []corev1.KeyToPath{{Key: "a", Path: "x"}}}},
				{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "cfg"}, Items: []corev1.KeyToPath{{Key: "b", Path: "x"}}}},
			}}}},
			err: "duplicate path"},
		{name: "projected downwardAPI unsupported", vol: corev1.Volume{Name: "v", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
			Sources: []corev1.VolumeProjection{{DownwardAPI: &corev1.DownwardAPIProjection{}}}}}},
			err: "only configMap and secret"},
		{name: "path traversal", vol: corev1.Volume{Name: "v", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "cfg"}, Items: []corev1.KeyToPath{{Key: "a", Path: "../etc/passwd"}}}}},
			err: "must not contain"},
		{name: "emptyDir", vol: corev1.Volume{Name: "v", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			err: "not a ConfigMap"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := BuildPayload(&c.vol, r)
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("err = %v; want %q", err, c.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(p) != len(c.want) {
				t.Fatalf("payload keys %v; want %v", sortedKeys(p), c.want)
			}
			for k, v := range c.want {
				if string(p[k].Data) != v {
					t.Errorf("%s = %q; want %q", k, p[k].Data, v)
				}
			}
			for k, m := range c.mode {
				if p[k].Mode != m {
					t.Errorf("%s mode %o; want %o", k, p[k].Mode, m)
				}
			}
		})
	}
}

func TestDefaultRoots(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	home := func() (string, error) { return "/home/u", nil }
	if got := defaultSecretRoot(0, env(nil)); got != "/run/kube-compose" {
		t.Errorf("root secret root %q", got)
	}
	if got := defaultSecretRoot(1000, env(map[string]string{"XDG_RUNTIME_DIR": "/run/user/1000"})); got != "/run/user/1000/kube-compose" {
		t.Errorf("xdg secret root %q", got)
	}
	if got := defaultSecretRoot(1000, env(nil)); got != "/run/user/1000/kube-compose" {
		t.Errorf("fallback secret root %q", got)
	}
	if got, _ := defaultConfigRoot(0, env(nil), home); got != "/var/lib/kube-compose/volumes" {
		t.Errorf("root config root %q", got)
	}
	if got, _ := defaultConfigRoot(1000, env(map[string]string{"XDG_DATA_HOME": "/d"}), home); got != "/d/kube-compose/volumes" {
		t.Errorf("xdg config root %q", got)
	}
	if got, _ := defaultConfigRoot(1000, env(nil), home); got != "/home/u/.local/share/kube-compose/volumes" {
		t.Errorf("fallback config root %q", got)
	}
}

func loadMinimalWeb(t *testing.T, sets ...string) (*k8s.Release, *corev1.PodTemplateSpec) {
	t.Helper()
	ch, src, err := helm.LoadChart(filepath.Join("..", "..", "test", "charts", "minimal-web"), helm.LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := helm.Render(context.Background(), ch, src, helm.RenderOptions{Values: helm.ValueOptions{Values: sets}})
	if err != nil {
		t.Fatal(err)
	}
	rel, err := k8s.DecodeRendered(r)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range rel.Objects {
		if o.Key() == "Deployment/default/web" {
			return rel, k8s.PodTemplate(o)
		}
	}
	t.Fatal("web deployment not found")
	return nil, nil
}

func ramFS(string) (string, bool, error)  { return "tmpfs", true, nil }
func diskFS(string) (string, bool, error) { return "apfs", false, nil }

func materializeAll(t *testing.T, m *Materializer, rel *k8s.Release, tpl *corev1.PodTemplateSpec) (map[string]string, error) {
	t.Helper()
	dirs := map[string]string{}
	res := ReleaseResolver{Release: rel, Namespace: "default"}
	for i := range tpl.Spec.Volumes {
		v := &tpl.Spec.Volumes[i]
		d, err := m.Materialize(VolumeRef{Release: "rel", Namespace: "default", Pod: "web", Volume: v.Name}, v, res)
		if err != nil {
			return dirs, err
		}
		dirs[v.Name] = d
	}
	return dirs, nil
}

func TestMaterializeFixture(t *testing.T) {
	base := t.TempDir()
	m, err := New(Options{ConfigRoot: filepath.Join(base, "cfg"), SecretRoot: filepath.Join(base, "run"), FSType: ramFS})
	if err != nil {
		t.Fatal(err)
	}
	rel, tpl := loadMinimalWeb(t)
	dirs, err := materializeAll(t, m, rel, tpl)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(dirs["content"], filepath.Join(base, "cfg")) || !strings.HasPrefix(dirs["credentials"], filepath.Join(base, "run")) {
		t.Fatalf("volume roots: %v", dirs)
	}
	if got := mustRead(t, filepath.Join(dirs["content"], "index.html")); got != "hello from minimal-web\n" {
		t.Errorf("index.html = %q", got)
	}
	tok := filepath.Join(dirs["credentials"], "API_TOKEN")
	if got := mustRead(t, tok); got != "s3cr3t-token" {
		t.Errorf("API_TOKEN = %q", got)
	}
	// Fixture defaultMode 0400 is honored; directories are 0700.
	if p := perm(t, tok); p != 0o400 {
		t.Errorf("secret file mode %o", p)
	}
	for d := dirs["credentials"]; d != filepath.Join(base, "run"); d = filepath.Dir(d) {
		if p := perm(t, d); p != 0o700 {
			t.Errorf("secret dir %s mode %o", d, p)
		}
	}
	if p := perm(t, filepath.Join(dirs["credentials"], "..data")); p != 0o700 {
		t.Errorf("secret generation dir mode %o", p)
	}

	// Rotating the Secret atomically updates the same directory.
	rel2, tpl2 := loadMinimalWeb(t, "apiToken=rotated")
	dirs2, err := materializeAll(t, m, rel2, tpl2)
	if err != nil {
		t.Fatal(err)
	}
	if dirs2["credentials"] != dirs["credentials"] || mustRead(t, tok) != "rotated" {
		t.Error("secret rotation not applied in place")
	}

	if err := m.RemovePod("rel", "default", "web"); err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		if _, err := os.Stat(d); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s survived RemovePod", d)
		}
	}
	if _, err := materializeAll(t, m, rel, tpl); err != nil {
		t.Fatal(err)
	}
	if err := m.RemoveRelease("rel"); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{"cfg", "run"} {
		if _, err := os.Stat(filepath.Join(base, root, "rel")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s/rel survived RemoveRelease", root)
		}
	}
}

func TestSecretsFailClosedOnDisk(t *testing.T) {
	base := t.TempDir()
	rel, tpl := loadMinimalWeb(t)
	m, err := New(Options{ConfigRoot: filepath.Join(base, "cfg"), SecretRoot: filepath.Join(base, "run"), FSType: diskFS})
	if err != nil {
		t.Fatal(err)
	}
	_, err = materializeAll(t, m, rel, tpl)
	if !errors.Is(err, ErrSecretsOnDisk) || !strings.Contains(err.Error(), "--allow-disk-secrets") {
		t.Fatalf("err = %v; want ErrSecretsOnDisk mentioning --allow-disk-secrets", err)
	}
	// No secret byte reached the disk.
	_ = filepath.WalkDir(filepath.Join(base, "run"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			t.Errorf("secret material written to disk: %s", p)
		}
		return nil
	})
	if err := m.CheckSecretRoot(); !errors.Is(err, ErrSecretsOnDisk) {
		t.Errorf("CheckSecretRoot = %v", err)
	}

	// ConfigMap-only volumes are unaffected.
	cm := &tpl.Spec.Volumes[0]
	if cm.ConfigMap == nil {
		t.Fatal("fixture volume 0 is not a ConfigMap")
	}
	if _, err := m.Materialize(VolumeRef{Release: "rel", Namespace: "default", Pod: "web", Volume: cm.Name}, cm,
		ReleaseResolver{Release: rel, Namespace: "default"}); err != nil {
		t.Fatalf("ConfigMap volume blocked: %v", err)
	}

	allow, err := New(Options{ConfigRoot: filepath.Join(base, "cfg"), SecretRoot: filepath.Join(base, "run"), FSType: diskFS, AllowDiskSecrets: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := materializeAll(t, allow, rel, tpl); err != nil {
		t.Fatalf("--allow-disk-secrets: %v", err)
	}
}

// TestRealFilesystemDetection exercises the platform statfs check with no
// override: a regular temp dir must fail closed unless it is RAM-backed,
// and a RAM-backed path (Linux /dev/shm) must be accepted.
func TestRealFilesystemDetection(t *testing.T) {
	tmp := t.TempDir()
	name, ram, err := fsType(tmp)
	if err != nil {
		t.Fatal(err)
	}
	m, err := New(Options{ConfigRoot: filepath.Join(tmp, "cfg"), SecretRoot: filepath.Join(tmp, "run")})
	if err != nil {
		t.Fatal(err)
	}
	err = m.CheckSecretRoot()
	if ram && err != nil {
		t.Fatalf("%s is %s (RAM) but rejected: %v", tmp, name, err)
	}
	if !ram && !errors.Is(err, ErrSecretsOnDisk) {
		t.Fatalf("%s is %s (disk) but CheckSecretRoot = %v", tmp, name, err)
	}
	if fi, err := os.Stat("/dev/shm"); err == nil && fi.IsDir() {
		n, ram, err := fsType("/dev/shm")
		if err != nil || !ram {
			t.Errorf("/dev/shm detected as %q ram=%v err=%v", n, ram, err)
		}
	}
}

func TestVolumeRefValidation(t *testing.T) {
	m, err := New(Options{ConfigRoot: t.TempDir(), SecretRoot: t.TempDir(), FSType: ramFS})
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []VolumeRef{
		{Release: "", Namespace: "d", Pod: "p", Volume: "v"},
		{Release: "r", Namespace: "..", Pod: "p", Volume: "v"},
		{Release: "r", Namespace: "d", Pod: "a/b", Volume: "v"},
		{Release: "r", Namespace: "d", Pod: "p", Volume: "..data"},
	} {
		if _, err := m.Dir(ref, false); err == nil {
			t.Errorf("ref %+v accepted", ref)
		}
	}
}
