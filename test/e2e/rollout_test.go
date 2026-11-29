//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kube-compose/kube-compose/internal/reconcile"
	"github.com/kube-compose/kube-compose/internal/runtime"
)

// freePort returns a host TCP port that is currently unused.
func freePort(t *testing.T) int {
	t.Helper()
	var lc net.ListenConfig
	l, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

// ingressGet sends one request through kc-ctrl's published Ingress on a
// fresh connection and returns the status and trimmed body.
func ingressGet(ctx context.Context, port int, host string) (int, string, error) {
	c := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/", port), http.NoBody)
	if err != nil {
		return 0, "", err
	}
	req.Host = host
	resp, err := c.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b)), err
}

// load sends requests at a fixed rate until stopped and tallies the
// outcomes.
type load struct {
	port int
	host string
	stop context.CancelFunc
	done chan struct{}

	mu     sync.Mutex
	codes  map[int]int
	bodies map[string]int
	errs   []string
	// lastBody is the body of the most recently completed 200.
	lastBody string
}

func startLoad(port int, host string, rate int) *load {
	ctx, cancel := context.WithCancel(context.Background())
	l := &load{port: port, host: host, stop: cancel, done: make(chan struct{}), codes: map[int]int{}, bodies: map[string]int{}}
	go func() {
		defer close(l.done)
		var wg sync.WaitGroup
		tick := time.NewTicker(time.Second / time.Duration(rate))
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				wg.Wait()
				return
			case <-tick.C:
			}
			wg.Go(func() {
				// Requests in flight when the load stops still complete.
				code, body, err := ingressGet(context.WithoutCancel(ctx), port, host)
				l.mu.Lock()
				defer l.mu.Unlock()
				if err != nil {
					l.errs = append(l.errs, time.Now().Format("15:04:05.000")+" "+err.Error())
					return
				}
				l.codes[code]++
				if code == http.StatusOK {
					l.bodies[body]++
					l.lastBody = body
				}
			})
		}
	}()
	return l
}

// finish stops the load and returns the total number of requests.
func (l *load) finish() int {
	l.stop()
	<-l.done
	l.mu.Lock()
	defer l.mu.Unlock()
	n := len(l.errs)
	for _, c := range l.codes {
		n += c
	}
	return n
}

func (l *load) summary() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return fmt.Sprintf("codes %v, bodies %v, %d transport errors %v", l.codes, l.bodies, len(l.errs), l.errs)
}

// assertNoFailures fails on any 5xx (or non-200) response or transport
// error: either means traffic was dropped.
func (l *load) assertNoFailures(t *testing.T, minRequests int) {
	t.Helper()
	n := l.finish()
	t.Logf("load %s at 10 req/s: %d requests: %s", l.host, n, l.summary())
	if n < minRequests {
		t.Errorf("only %d requests were sent (want >= %d)", n, minRequests)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for code, c := range l.codes {
		if code >= 500 {
			t.Errorf("%d HTTP %d responses during the transition (want 0 5xx)", c, code)
		} else if code != http.StatusOK {
			t.Errorf("%d HTTP %d responses during the transition", c, code)
		}
	}
	if len(l.errs) > 0 {
		t.Errorf("%d requests failed without a response (dropped connections): %v", len(l.errs), l.errs)
	}
}

// waitBody waits until the Ingress serves body with 200 consistently.
func (h *harness) waitBody(port int, host, body string) {
	h.t.Helper()
	h.eventually(60*time.Second, "Ingress "+host+" to serve "+body, func() error {
		for i := 0; i < 5; i++ {
			code, got, err := ingressGet(context.Background(), port, host)
			if err != nil {
				return err
			}
			if code != http.StatusOK || got != body {
				return fmt.Errorf("HTTP %d %q", code, got)
			}
		}
		return nil
	})
}

func (h *harness) ctrlPod(release string) runtime.PodStatus {
	h.t.Helper()
	list, err := h.drv.ListPods(context.Background(), release)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, p := range list {
		if p.Labels[runtime.LabelRole] == "ctrl" {
			return p
		}
	}
	h.t.Fatalf("release %s has no kc-ctrl pod", release)
	return runtime.PodStatus{}
}

// readyPods returns kc-ctrl's readiness per Kubernetes Pod name.
func (h *harness) readyPods(release string) map[string]bool {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r, err := reconcile.CtrlStatus(ctx, h.drv, h.ctrlPod(release).ID)
	if err != nil {
		h.t.Fatal(err)
	}
	out := map[string]bool{}
	for _, p := range r.Pods {
		out[p.PodName] = p.Ready
	}
	return out
}

type historyRow struct {
	Revision    int    `json:"revision"`
	Status      string `json:"status"`
	Description string `json:"description"`
}

func (h *harness) history(release string) []historyRow {
	h.t.Helper()
	var rows []historyRow
	if err := json.Unmarshal([]byte(h.mustRun("history", release, "-o", "json")), &rows); err != nil {
		h.t.Fatalf("history -o json: %v", err)
	}
	return rows
}

func statusesOf(rows []historyRow) string {
	s := make([]string, len(rows))
	for i, r := range rows {
		s[i] = strconv.Itoa(r.Revision) + ":" + r.Status
	}
	return strings.Join(s, ",")
}

func podIDs(pods []runtime.PodStatus) map[string]string {
	out := map[string]string{}
	for _, p := range pods {
		out[p.Labels[runtime.LabelPod]] = p.ID
	}
	return out
}

func specHashes(pods []runtime.PodStatus) []string {
	var out []string
	for _, p := range pods {
		out = append(out, p.Labels[runtime.LabelSpecHash])
	}
	sort.Strings(out)
	return out
}

// TestIngressProbesRollout: a rolling upgrade of ingress-probes under
// continuous 10 req/s Ingress traffic answers every request with 200.
// Surge Pods must pass startup and readiness probes in kc-ctrl before
// endpoints move, and old Pods drain before SIGTERM. pre-upgrade hooks
// run in weight order and honor hook-delete-policy.
func TestIngressProbesRollout(t *testing.T) {
	h := newHarness(t)
	rel := releaseName("roll")
	port := freePort(t)
	const host = "api.localtest.me"
	h.up("ingress-probes", rel, "--ingress-http-port", strconv.Itoa(port), "--wait")
	h.waitBody(port, host, "v1")

	before := h.podsOf(rel, "api-")
	if len(before) != 2 {
		t.Fatalf("want 2 api pods, got %d", len(before))
	}
	for name, ready := range h.readyPods(rel) {
		if !ready {
			t.Errorf("pod %s not Ready after up --wait", name)
		}
	}
	ctrl := h.ctrlPod(rel)
	// migrate (before-hook-creation) is kept; seed (hook-succeeded) is gone.
	hooks := map[string]bool{}
	list, _ := h.drv.ListPods(context.Background(), rel)
	for _, p := range list {
		if p.Labels[runtime.LabelRole] == "hook" {
			hooks[p.Labels[runtime.LabelPod]] = true
			if p.State != "Exited" {
				t.Errorf("finished hook pod %s is %s, want Exited", p.Name, p.State)
			}
		}
	}
	if !hooks["api-migrate"] || hooks["api-seed"] {
		t.Errorf("hook pods after install: %v (want api-migrate kept, api-seed deleted)", keysOf(hooks))
	}

	// A finished hook's logs stay readable.
	if out := h.mustRun("logs", "job/api-migrate", "--release", rel); !strings.Contains(out, "migrating to v1") {
		t.Errorf("logs of the finished hook Job:\n%s", out)
	}

	ld := startLoad(port, host, 10)
	time.Sleep(2 * time.Second)
	// The Ingress port flag is not repeated: the upgrade must keep kc-ctrl.
	out := h.mustRun("upgrade", rel, chart("ingress-probes"), "--timeout", "3m", "--set", "appVersion=v2")
	time.Sleep(2 * time.Second)
	ld.assertNoFailures(t, 100)

	if i, j := strings.Index(out, "hook api-migrate"), strings.Index(out, "hook api-seed"); i < 0 || j < 0 || i > j {
		t.Errorf("pre-upgrade hooks must run migrate (-5) before seed (5):\n%s", out)
	}
	if !strings.Contains(out, "rolling update deployment/api") || !strings.Contains(out, "Ready; shifting endpoints") {
		t.Errorf("upgrade output lacks the rolling update:\n%s", out)
	}
	if ld.bodies["v1"] == 0 || ld.bodies["v2"] == 0 || ld.lastBody != "v2" {
		t.Errorf("traffic should move from v1 to v2: %s (last %q)", ld.summary(), ld.lastBody)
	}
	if got := h.ctrlPod(rel); got.ID != ctrl.ID {
		t.Errorf("kc-ctrl was replaced during the upgrade (%s -> %s)", ctrl.ID, got.ID)
	}
	after := h.podsOf(rel, "api-")
	if len(after) != 2 {
		t.Fatalf("after upgrade: want 2 api pods, got %v", keysOf(podIDs(after)))
	}
	for name := range podIDs(after) {
		if _, old := podIDs(before)[name]; old {
			t.Errorf("old pod %s survived the rollout", name)
		}
	}
	if a, b := specHashes(after), specHashes(before); a[0] == b[0] || a[0] != a[1] {
		t.Errorf("spec hashes before %v after %v", b, a)
	}
	for name, ready := range h.readyPods(rel) {
		if !ready {
			t.Errorf("pod %s not Ready after upgrade", name)
		}
	}
	h.waitBody(port, host, "v2")
	if s := statusesOf(h.history(rel)); s != "1:superseded,2:deployed" {
		t.Errorf("history %s", s)
	}
	if out := h.mustRun("diff", "upgrade", rel, chart("ingress-probes"), "--set", "appVersion=v2"); !strings.Contains(out, "0 to create, 0 to update, 0 to delete, 2 unchanged") {
		t.Errorf("diff after upgrade should be empty:\n%s", out)
	}
	h.assertOwnership(rel)
}

// TestBadRolloutAtomic: an upgrade whose readiness probe never passes
// fails after progressDeadlineSeconds, and --atomic rolls the release
// back to revision 1. Traffic keeps being served by the revision 1 Pods
// throughout, and the surge Pod is removed.
func TestBadRolloutAtomic(t *testing.T) {
	h := newHarness(t)
	rel := releaseName("bad")
	port := freePort(t)
	const host = "bad.localtest.me"
	h.up("bad-rollout", rel, "--ingress-http-port", strconv.Itoa(port), "--rollback-on-failure")
	h.waitBody(port, host, "v1")
	before := h.podsOf(rel, "bad-")
	if len(before) != 2 {
		t.Fatalf("want 2 bad pods, got %d", len(before))
	}

	ld := startLoad(port, host, 10)
	time.Sleep(time.Second)
	out, err := h.run("upgrade", rel, chart("bad-rollout"), "--timeout", "3m", "--rollback-on-failure",
		"--set", "failReadiness=true", "--set", "appVersion=v2")
	time.Sleep(2 * time.Second)
	ld.assertNoFailures(t, 300)
	if err == nil {
		t.Fatalf("upgrade --rollback-on-failure with a failing readiness probe must fail:\n%s", out)
	}
	if !strings.Contains(out, "rolled back") || !strings.Contains(out, "not Ready") {
		t.Errorf("error should report the unready pod and the rollback:\n%s", out)
	}
	if ld.bodies["v2"] != 0 {
		t.Errorf("the never-ready revision received traffic: %s", ld.summary())
	}

	hist := h.history(rel)
	if s := statusesOf(hist); s != "1:superseded,2:failed,3:deployed" {
		t.Fatalf("history %s", s)
	}
	if hist[2].Description != "Rollback to 1" {
		t.Errorf("revision 3 description %q", hist[2].Description)
	}
	after := h.podsOf(rel, "bad-")
	if fmt.Sprint(podIDs(after)) != fmt.Sprint(podIDs(before)) {
		t.Errorf("revision 1 pods were disturbed or the surge pod is left: before %v after %v", podIDs(before), podIDs(after))
	}
	for _, p := range after {
		if !strings.EqualFold(p.State, "running") {
			t.Errorf("pod %s is %s", p.Labels[runtime.LabelPod], p.State)
		}
	}
	ready := h.readyPods(rel)
	if len(ready) != 2 {
		t.Errorf("kc-ctrl probes %v, want exactly the 2 revision 1 pods", ready)
	}
	for name, ok := range ready {
		if !ok {
			t.Errorf("pod %s not Ready after rollback", name)
		}
	}
	h.waitBody(port, host, "v1")

	// An explicit rollback to revision 1 is a no-op rollout and a new revision.
	h.mustRun("rollback", rel, "1", "--timeout", "3m")
	if s := statusesOf(h.history(rel)); s != "1:superseded,2:failed,3:superseded,4:deployed" {
		t.Errorf("history after rollback: %s", s)
	}
	if got := podIDs(h.podsOf(rel, "bad-")); fmt.Sprint(got) != fmt.Sprint(podIDs(before)) {
		t.Errorf("rollback to the running revision replaced pods: %v", got)
	}
	h.waitBody(port, host, "v1")
	h.assertOwnership(rel)
}
