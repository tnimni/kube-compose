package reload

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

// writeAtomic mimics kube-compose: temp file in the same directory, then
// os.Rename over the config.
func writeAtomic(t *testing.T, path string, data []byte) {
	t.Helper()
	tmp, err := os.CreateTemp(filepath.Dir(path), ".ctrl-config-*.tmp")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tmp.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		t.Fatal(err)
	}
}

func configJSON(t *testing.T, gen int64, services ...string) []byte {
	t.Helper()
	cfg := ctrlv1.Config{Generation: gen, Release: "r", Namespace: "default"}
	for _, s := range services {
		cfg.Services = append(cfg.Services, ctrlv1.ServiceConfig{Name: s, ClusterIP: "10.96.0.10",
			Ports: []ctrlv1.ServicePort{{Protocol: "TCP", Port: 80, TargetPort: 8080}}})
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type recorder struct {
	mu   sync.Mutex
	gens []int64
}

func (r *recorder) apply(c *ctrlv1.Config) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gens = append(r.gens, c.Generation)
	return nil
}

func (r *recorder) last() (int64, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.gens) == 0 {
		return -1, 0
	}
	return r.gens[len(r.gens)-1], len(r.gens)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWatcherAppliesAtomicRenames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ctrl-config.json")
	rec := &recorder{}
	// A long poll interval proves fsnotify drives reloads.
	w := New(Options{Path: path, PollInterval: time.Hour, Apply: rec.apply})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = w.Run(ctx) }()
	defer func() { cancel(); <-done }()

	time.Sleep(50 * time.Millisecond) // let the watch register
	writeAtomic(t, path, configJSON(t, 1, "web"))
	waitFor(t, "generation 1", func() bool { g, _ := rec.last(); return g == 1 })

	writeAtomic(t, path, configJSON(t, 2, "web", "api"))
	waitFor(t, "generation 2", func() bool { g, _ := rec.last(); return g == 2 })

	// Rewriting identical content is a no-op.
	writeAtomic(t, path, configJSON(t, 2, "web", "api"))
	time.Sleep(200 * time.Millisecond)
	if _, n := rec.last(); n != 2 {
		t.Fatalf("identical content re-applied: %d applies", n)
	}

	// Invalid JSON and stale generations are rejected; gen 2 keeps serving.
	writeAtomic(t, path, []byte(`{"generation": 3, "services": [`))
	waitFor(t, "parse error", func() bool { return strings.Contains(w.Status().LastError, "parse config") })
	writeAtomic(t, path, configJSON(t, 1, "web"))
	waitFor(t, "stale error", func() bool { return strings.Contains(w.Status().LastError, "stale config generation") })
	if g, n := rec.last(); g != 2 || n != 2 {
		t.Fatalf("rejected config applied: last gen %d after %d applies", g, n)
	}
	st := w.Status()
	if !st.Loaded || st.Generation != 2 || st.Reloads != 2 {
		t.Fatalf("status = %+v", st)
	}

	writeAtomic(t, path, configJSON(t, 3, "web"))
	waitFor(t, "generation 3", func() bool { g, _ := rec.last(); return g == 3 })
	if st := w.Status(); st.LastError != "" || st.Generation != 3 {
		t.Fatalf("status after recovery = %+v", st)
	}
}

func TestWatcherPollingFallback(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ctrl-config.json")
	rec := &recorder{}
	w := New(Options{Path: path, PollInterval: 20 * time.Millisecond, Apply: rec.apply})
	// Reload without Run models a missed fsnotify event: only polling and
	// explicit reloads see the change.
	if w.Reload() {
		t.Fatal("missing file must not apply")
	}
	writeAtomic(t, path, configJSON(t, 5, "web"))
	if !w.Reload() {
		t.Fatal("new file not applied")
	}
	if w.Reload() {
		t.Fatal("unchanged file re-applied")
	}
	if g, _ := rec.last(); g != 5 {
		t.Fatalf("gen %d", g)
	}
}

func TestValidate(t *testing.T) {
	bad := `{
	  "generation": 1,
	  "adminAddr": "nope",
	  "services": [
	    {"name": "", "clusterIP": "x", "ports": [{"protocol": "SCTP", "port": 0, "targetPort": 70000}],
	     "endpoints": [{"podID": "p", "podIP": "bad"}]},
	    {"name": "dup", "clusterIP": "None"}, {"name": "dup", "clusterIP": "None"}
	  ],
	  "ingresses": [{"name": "i", "tlsMode": "magic", "rules": [{"pathType": "Regex"}]}],
	  "probes": [{"podID": "", "readiness": {"type": "exec", "port": 0}}]
	}`
	_, err := Parse([]byte(bad))
	if err == nil {
		t.Fatal("invalid config accepted")
	}
	for _, want := range []string{
		"adminAddr", "name is required", "clusterIP", "unsupported protocol", "port 0 out of range",
		"targetPort 70000", "podIP \"bad\"", "duplicate service", "tlsMode", "pathType", "serviceName is required",
		"podID is required", "unsupported type", "podIP or host is required",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error missing %q:\n%v", want, err)
		}
	}
	if _, err := Parse([]byte(`{"generation":1}{"generation":2}`)); err == nil {
		t.Fatal("trailing document accepted")
	}
	if _, err := Parse(configJSON(t, 1, "web")); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
}
