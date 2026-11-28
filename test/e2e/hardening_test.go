//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestLivenessRestart: a failing livenessProbe restarts the container
// through the runtime (Podman HealthOnFailure=restart; on Docker the
// healthcheck itself signals the container's init), keeping the Pod.
func TestLivenessRestart(t *testing.T) {
	h := newHarness(t)
	rel := releaseName("live")
	h.up("ingress-probes", rel, "--wait", "--set", "replicas=1")
	pods := h.podsOf(rel, "api-")
	if len(pods) != 1 {
		t.Fatalf("want 1 api pod, got %d", len(pods))
	}
	p := pods[0]
	started := container(p, "api").StartedAt
	// /healthz is what the liveness probe GETs; the container's command
	// writes it again when it restarts.
	h.mustExec(p.ID, "api", "rm /www/healthz")
	h.eventually(3*time.Minute, "the api container to be restarted by its livenessProbe", func() error {
		cur := h.pods(rel)[p.Labels["io.kube-compose.pod"]]
		if cur.ID != p.ID {
			return fmt.Errorf("pod was replaced (%s -> %s); only the container should restart", p.ID, cur.ID)
		}
		c := container(cur, "api")
		if !c.StartedAt.After(started) || c.State != "running" {
			return fmt.Errorf("api state %s started %s (before %s)", c.State, c.StartedAt, started)
		}
		return nil
	})
	h.eventually(30*time.Second, "healthz after the restart", func() error {
		_, err := h.exec(p.ID, "api", "test -f /www/healthz")
		return err
	})
}

// syncBuffer is a bytes.Buffer safe for a writing process and a reader.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestInterruptAndLockContention: while an upgrade waits for a surge Pod
// that never becomes Ready, a second command fails fast on the release
// lock. SIGINT then stops the upgrade cleanly: exit code 130, the surge
// Pod removed, the serving Pods untouched, the revision failed and the
// lock released.
func TestInterruptAndLockContention(t *testing.T) {
	h := newHarness(t)
	rel := releaseName("intr")
	h.up("ingress-probes", rel, "--wait", "--set", "hooks.enabled=false")
	before := podIDs(h.podsOf(rel, "api-"))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, h.bin, "upgrade", rel, chart("ingress-probes"), "--timeout", "4m", //nolint:gosec // binary under test
		"--set", "hooks.enabled=false", "--set", "appVersion=v2", "--set", "readyDelaySeconds=900")
	cmd.Env = h.env()
	var out syncBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h.eventually(2*time.Minute, "the surge pod to start", func() error {
		o := out.String()
		i := strings.Index(o, "rolling update deployment/api")
		if i < 0 || !strings.Contains(o[i:], "started (deployment/api)") {
			return fmt.Errorf("output so far:\n%s", o)
		}
		return nil
	})

	locked, err := h.run("uninstall", rel, "--grace", "1")
	if err == nil || !strings.Contains(locked, "is locked by") || !strings.Contains(locked, "--lock-timeout") {
		t.Errorf("uninstall during upgrade must fail on the lock: err=%v\n%s", err, locked)
	}

	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	t.Logf("$ kube-compose upgrade (interrupted)\n%s", out.String())
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 130 {
		t.Fatalf("interrupted upgrade: want exit code 130, got %v", err)
	}
	if o := out.String(); !strings.Contains(o, "interrupt received") || !strings.Contains(o, "removing 1 surge pod") {
		t.Errorf("interrupted upgrade output lacks the cleanup")
	}
	after := podIDs(h.podsOf(rel, "api-"))
	if len(after) != len(before) {
		t.Fatalf("pods after interrupt %v, want %v", keysOf(after), keysOf(before))
	}
	for name, id := range before {
		if after[name] != id {
			t.Errorf("serving pod %s was replaced", name)
		}
	}
	hist := h.mustRun("history", rel)
	if !strings.Contains(hist, "failed") || !strings.Contains(hist, "interrupted") {
		t.Errorf("history must record the interrupted revision as failed:\n%s", hist)
	}
	// The lock was released: an immediate command succeeds.
	h.mustRun("upgrade", rel, chart("ingress-probes"), "--timeout", "3m", "--set", "hooks.enabled=false")
}
