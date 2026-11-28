package reconcile

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kube-compose/kube-compose/internal/runtime"
	"github.com/kube-compose/kube-compose/internal/state"
)

// otherRuntime is the fake under another runtime name.
type otherRuntime struct{ *fakeRuntime }

func (otherRuntime) Name() string { return "other" }

// TestRuntimeMismatch: a release applied by one runtime is refused by
// another, so a second copy never starts on the wrong engine.
func TestRuntimeMismatch(t *testing.T) {
	f := newFakeRuntime(t)
	d, store := newTestDeployer(t, f)
	ctx := context.Background()
	if _, err := d.Up(ctx, input(t, chartDir("init-and-sidecar"), "rm", false)); err != nil {
		t.Fatal(err)
	}
	rev, err := store.DeployedRevision("rm")
	if err != nil || rev.Runtime != "fake" {
		t.Fatalf("revision runtime %q (%v)", rev.Runtime, err)
	}
	d.opts.Runtime = otherRuntime{f}
	if _, err := d.Up(ctx, input(t, chartDir("init-and-sidecar"), "rm", true)); !errors.Is(err, ErrRuntimeMismatch) ||
		!strings.Contains(err.Error(), "--runtime fake") {
		t.Fatalf("up on another runtime: %v", err)
	}
	if err := d.Down(ctx, "rm", DownOptions{}); !errors.Is(err, ErrRuntimeMismatch) {
		t.Fatalf("down on another runtime: %v", err)
	}
	if _, err := d.Rollback(ctx, "rm", 1); !errors.Is(err, ErrRuntimeMismatch) {
		t.Fatalf("rollback on another runtime: %v", err)
	}
	d.opts.Runtime = f
	if err := d.Down(ctx, "rm", DownOptions{}); err != nil {
		t.Fatal(err)
	}
	// Once uninstalled, any runtime may install it.
	d.opts.Runtime = otherRuntime{f}
	if _, err := d.Up(ctx, input(t, chartDir("init-and-sidecar"), "rm", false)); err != nil {
		t.Fatalf("install after down: %v", err)
	}
}

// TestLockContention: a held release lock fails fast with a hint, or is
// waited for with LockTimeout.
func TestLockContention(t *testing.T) {
	f := newFakeRuntime(t)
	d, store := newTestDeployer(t, f)
	ctx := context.Background()
	held, err := store.TryLock("lk", state.LockOptions{Owner: "kube-compose upgrade", NoRefresh: true})
	if err != nil {
		t.Fatal(err)
	}
	in := input(t, chartDir("init-and-sidecar"), "lk", false)
	if _, err := d.Up(ctx, in); !errors.Is(err, state.ErrLocked) || !strings.Contains(err.Error(), "--lock-timeout") {
		t.Fatalf("contended up: %v", err)
	}
	d.opts.LockTimeout = 50 * time.Millisecond
	if _, err := d.Up(ctx, in); !errors.Is(err, state.ErrLocked) || !strings.Contains(err.Error(), "timed out after 50ms") {
		t.Fatalf("lock timeout: %v", err)
	}
	d.opts.LockTimeout = 10 * time.Second
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = held.Unlock()
	}()
	start := time.Now()
	if _, err := d.Up(ctx, in); err != nil {
		t.Fatalf("up after the lock was released: %v", err)
	}
	if time.Since(start) < 250*time.Millisecond {
		t.Fatal("up did not wait for the lock")
	}
}

// TestInterruptRemovesSurgePods: cancelling Up mid-rollout (SIGINT)
// removes the surge Pod that never got traffic, keeps the serving Pods,
// marks the revision failed as interrupted and releases the lock.
func TestInterruptRemovesSurgePods(t *testing.T) {
	f := newFakeRuntime(t)
	d, store := newTestDeployer(t, f)
	d.opts.Timeout = 30 * time.Second
	if _, err := d.Up(context.Background(), input(t, chartDir("ingress-probes"), "ir", false)); err != nil {
		t.Fatal(err)
	}
	old := f.workloadPods("ir")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var once sync.Once
	f.mu.Lock()
	f.ready = func(p runtime.PodStatus) bool {
		if _, ok := old[p.Labels[runtime.LabelPod]]; ok {
			return true
		}
		once.Do(cancel) // the signal arrives while the surge Pod starts
		return false
	}
	f.mu.Unlock()
	_, err := d.Up(ctx, input(t, chartDir("ingress-probes"), "ir", true, "appVersion=v2"))
	if !errors.Is(err, ErrInterrupted) {
		t.Fatalf("interrupted up: %v", err)
	}
	now := f.workloadPods("ir")
	if len(now) != len(old) {
		t.Fatalf("pods after interrupt: %v, want only %v", keys(now), keys(old))
	}
	for name, p := range old {
		if now[name].ID != p.ID {
			t.Errorf("serving pod %s was replaced", name)
		}
	}
	assertNoViolations(t, f)
	if got := strings.Join(statuses(t, store, "ir"), ","); got != "deployed,failed" {
		t.Fatalf("history %s", got)
	}
	rev, _ := store.LatestRevision("ir")
	if !strings.Contains(rev.Description, "interrupted") {
		t.Errorf("description %q", rev.Description)
	}
	if _, held, _ := store.CurrentLock("ir"); held {
		t.Error("lock not released")
	}
}
