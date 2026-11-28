//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/kube-compose/kube-compose/internal/reconcile"
	"github.com/kube-compose/kube-compose/internal/runtime"
	"github.com/kube-compose/kube-compose/internal/runtime/docker"
	"github.com/kube-compose/kube-compose/internal/runtime/podman"
)

// suiteRuntime is what the harness needs from either driver.
type suiteRuntime interface {
	reconcile.Runtime
	ListNetworks(ctx context.Context, release string) ([]runtime.NetworkInfo, error)
}

// harness runs the kube-compose binary against a real runtime with an
// isolated state/data directory. KUBE_COMPOSE_RUNTIME selects podman
// (default) or docker; the binary under test inherits it.
type harness struct {
	t       *testing.T
	bin     string
	dataDir string
	runtime string
	socket  string
	prefix  string // raw API path prefix
	drv     suiteRuntime
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	rt := os.Getenv("KUBE_COMPOSE_RUNTIME")
	if rt == "" {
		rt = "podman"
	}
	bin := os.Getenv("KUBE_COMPOSE_BIN")
	if bin == "" {
		t.Fatal("KUBE_COMPOSE_BIN is not set; run `make test-e2e`")
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	h := &harness{t: t, bin: bin, runtime: rt}
	switch rt {
	case "podman":
		drv, err := podman.New(podman.Options{Logger: logger})
		if err != nil {
			t.Fatalf("podman driver: %v", err)
		}
		h.drv, h.socket, h.prefix = drv, drv.Client().Socket(), podman.APIPrefix
	case "docker":
		drv, err := docker.New(docker.Options{Logger: logger})
		if err != nil {
			t.Fatalf("docker driver: %v", err)
		}
		h.drv, h.socket, h.prefix = drv, drv.Client().Socket(), docker.APIPrefix
	default:
		t.Fatalf("KUBE_COMPOSE_RUNTIME=%s: want podman or docker", rt)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	caps, err := h.drv.DetectCapabilities(ctx)
	if err != nil {
		t.Fatalf("%s is not reachable: %v", rt, err)
	}
	if rt == "podman" && !caps.Rootless {
		t.Fatalf("the Podman E2E suite must run against rootless Podman (got rootful %s)", caps.Version)
	}
	t.Logf("%s %s rootless=%v cgroupv2=%v netavarkRoutes=%v selinux=%v socket=%s",
		rt, caps.Version, caps.Rootless, caps.CgroupV2, caps.SupportsNetavarkRoutes, caps.SELinuxEnforcing, h.socket)
	// t.TempDir lives under $TMPDIR, which Podman Machine and Docker
	// Desktop share with their VM on macOS, so materialized volumes can
	// be bind-mounted.
	h.dataDir = t.TempDir()
	return h
}

func (h *harness) env() []string {
	env := append(os.Environ(), "XDG_DATA_HOME="+h.dataDir, "KUBE_COMPOSE_RUNTIME="+h.runtime)
	if h.runtime == "docker" {
		return append(env, "DOCKER_HOST=unix://"+h.socket)
	}
	return append(env, "CONTAINER_HOST=unix://"+h.socket)
}

func (h *harness) run(args ...string) (string, error) {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, h.bin, args...) //nolint:gosec // the binary under test
	cmd.Env = h.env()
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	start := time.Now()
	err := cmd.Run()
	h.t.Logf("$ kube-compose %s (%s)\n%s", strings.Join(args, " "), time.Since(start).Round(time.Millisecond), out.String())
	return out.String(), err
}

func (h *harness) mustRun(args ...string) string {
	h.t.Helper()
	out, err := h.run(args...)
	if err != nil {
		h.t.Fatalf("kube-compose %s: %v", strings.Join(args, " "), err)
	}
	return out
}

func chart(name string) string { return filepath.Join("..", "charts", name) }

func releaseName(prefix string) string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return "e2e-" + prefix + "-" + hex.EncodeToString(b)
}

// secretArgs: macOS has no tmpfs, so Secrets need explicit opt-in there.
func secretArgs() []string {
	if goruntime.GOOS == "darwin" {
		return []string{"--allow-disk-secrets"}
	}
	return nil
}

// up deploys a fixture and registers cleanup that also asserts nothing
// owned by the release is left behind.
func (h *harness) up(fixture, release string, extra ...string) {
	h.t.Helper()
	h.t.Cleanup(func() { h.down(release) })
	args := append([]string{"upgrade", "--install", release, chart(fixture), "--timeout", "3m"}, extra...)
	h.mustRun(args...)
	h.assertOwnership(release)
}

func (h *harness) down(release string) {
	h.t.Helper()
	if _, err := h.run("uninstall", release, "--volumes", "--grace", "2", "--ignore-not-found"); err != nil {
		h.t.Errorf("uninstall %s: %v", release, err)
	}
	ctx := context.Background()
	if pods, err := h.drv.ListPods(ctx, release); err != nil || len(pods) > 0 {
		h.t.Errorf("after down: %d pods left (err %v)", len(pods), err)
	}
	if vols, err := h.drv.ListVolumes(ctx, release); err != nil || len(vols) > 0 {
		h.t.Errorf("after down: volumes left %v (err %v)", vols, err)
	}
	if nets, err := h.drv.ListNetworks(ctx, release); err != nil || len(nets) > 0 {
		h.t.Errorf("after down: networks left %v (err %v)", nets, err)
	}
}

// assertOwnership checks every pod, container, network and volume of the
// release carries all five ownership labels.
func (h *harness) assertOwnership(release string) {
	h.t.Helper()
	ctx := context.Background()
	check := func(what string, labels map[string]string) {
		if err := runtime.ValidateLabels(labels); err != nil || labels[runtime.LabelRelease] != release {
			h.t.Errorf("%s: ownership labels: %v (labels %v)", what, err, labels)
		}
	}
	pods, err := h.drv.ListPods(ctx, release)
	if err != nil {
		h.t.Fatal(err)
	}
	if len(pods) == 0 {
		h.t.Fatalf("release %s has no pods", release)
	}
	for _, p := range pods {
		check("pod "+p.Name, p.Labels)
	}
	// Every container of the release's pods: Podman lists the pod; in
	// Docker a pod is its pause container plus the containers sharing its
	// network namespace.
	var list []struct {
		ID         string            `json:"Id"`
		Names      []string          `json:"Names"`
		Labels     map[string]string `json:"Labels"`
		Pod        string            `json:"Pod"`
		HostConfig struct {
			NetworkMode string `json:"NetworkMode"`
		} `json:"HostConfig"`
	}
	h.api(http.MethodGet, "/containers/json?all=true", nil, &list)
	podIDs := map[string]bool{}
	for _, p := range pods {
		podIDs[p.ID] = true
	}
	n := 0
	for _, c := range list {
		inPod := podIDs[c.Pod]
		if h.runtime == "docker" {
			inPod = podIDs[c.ID] || podIDs[strings.TrimPrefix(c.HostConfig.NetworkMode, "container:")]
		}
		if inPod {
			check("container "+strings.Join(c.Names, ","), c.Labels)
			n++
		}
	}
	if n == 0 {
		h.t.Errorf("no labeled containers found for release %s", release)
	}
	nets, err := h.drv.ListNetworks(ctx, release)
	if err != nil || len(nets) != 1 {
		h.t.Fatalf("want exactly 1 network for %s, got %v (%v)", release, nets, err)
	}
	check("network "+nets[0].Name, nets[0].Labels)
	vols, err := h.drv.ListVolumes(ctx, release)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, v := range vols {
		l, err := h.drv.VolumeLabels(ctx, v)
		if err != nil {
			h.t.Fatal(err)
		}
		check("volume "+v, l)
	}
}

// api performs a raw engine API request (for assertions and fixtures
// only) and returns the HTTP status.
func (h *harness) api(method, path string, body, out any) int {
	h.t.Helper()
	c := http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", h.socket)
	}}}
	var rd io.Reader = http.NoBody
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, "http://d"+h.prefix+path, rd)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			h.t.Fatal(err)
		}
	}
	return resp.StatusCode
}

// pods returns the release's workload Pods keyed by Kubernetes Pod name.
func (h *harness) pods(release string) map[string]runtime.PodStatus {
	h.t.Helper()
	list, err := h.drv.ListPods(context.Background(), release)
	if err != nil {
		h.t.Fatal(err)
	}
	out := map[string]runtime.PodStatus{}
	for _, p := range list {
		if p.Labels[runtime.LabelRole] == "workload" {
			out[p.Labels[runtime.LabelPod]] = p
		}
	}
	return out
}

func (h *harness) podsOf(release, prefix string) []runtime.PodStatus {
	var out []runtime.PodStatus
	for name, p := range h.pods(release) {
		if strings.HasPrefix(name, prefix) {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Labels[runtime.LabelPod] < out[j].Labels[runtime.LabelPod] })
	return out
}

// exec runs a shell command in a container and returns stdout.
func (h *harness) exec(podID, container, script string) (string, error) {
	var out, errb bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	code, err := h.drv.Exec(ctx, podID, container, []string{"sh", "-c", script}, runtime.ExecOpts{Stdout: &out, Stderr: &errb})
	if err != nil {
		return "", err
	}
	if code != 0 {
		return out.String(), fmt.Errorf("exit %d: %s", code, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

func (h *harness) mustExec(podID, container, script string) string {
	h.t.Helper()
	out, err := h.exec(podID, container, script)
	if err != nil {
		h.t.Fatalf("exec %q in %s: %v", script, container, err)
	}
	return out
}

// eventually retries fn until it returns nil or the timeout expires.
func (h *harness) eventually(timeout time.Duration, what string, fn func() error) {
	h.t.Helper()
	deadline := time.Now().Add(timeout)
	var err error
	for {
		if err = fn(); err == nil {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out after %s waiting for %s: %v", timeout, what, err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func (h *harness) logs(podID, container string) string {
	var b bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.drv.StreamLogs(ctx, podID, container, runtime.LogOpts{Tail: -1}, &b); err != nil {
		h.t.Fatal(err)
	}
	return b.String()
}

func container(p runtime.PodStatus, name string) runtime.ContainerStatus {
	for _, c := range p.Containers {
		if c.Name == name {
			return c
		}
	}
	return runtime.ContainerStatus{}
}

// ---- tests ----

// TestMinimalWeb: 2 replicas behind a ClusterIP Service, ConfigMap and
// Secret volumes, Secret env, and cross-pod Service DNS + VIP load
// balancing through kc-ctrl.
func TestMinimalWeb(t *testing.T) {
	h := newHarness(t)
	rel := releaseName("web")
	h.up("minimal-web", rel, secretArgs()...)
	webs := h.podsOf(rel, "web-")
	if len(webs) != 2 {
		t.Fatalf("want 2 web pods, got %d", len(webs))
	}
	a := webs[0]
	for _, name := range []string{"web.default.svc.cluster.local", "web.default", "web"} {
		h.eventually(30*time.Second, "GET http://"+name, func() error {
			out, err := h.exec(a.ID, "web", "wget -q -T 3 -O- http://"+name)
			if err != nil {
				return err
			}
			if strings.TrimSpace(out) != "hello from minimal-web" {
				return fmt.Errorf("unexpected body %q", out)
			}
			return nil
		})
	}
	// Each request opens a new connection; kc-ctrl balances per
	// connection, so both replicas must serve some of them. busybox
	// `httpd -v` logs one "response:200" line per request, and the
	// fixture has no probes, so every logged request is Service traffic.
	for i := 0; i < 12; i++ {
		h.mustExec(a.ID, "web", "wget -q -T 3 -O /dev/null http://web.default.svc.cluster.local/healthz")
	}
	for _, p := range webs {
		if n := strings.Count(h.logs(p.ID, "web"), "response:200"); n == 0 {
			t.Errorf("pod %s served no Service traffic (want both replicas behind the VIP)", p.Labels[runtime.LabelPod])
		}
	}
	if got := strings.TrimSpace(h.mustExec(a.ID, "web", "cat /etc/credentials/API_TOKEN")); got != "s3cr3t-token" {
		t.Errorf("secret volume: got %q", got)
	}
	if got := strings.TrimSpace(h.mustExec(a.ID, "web", "echo $API_TOKEN")); got != "s3cr3t-token" {
		t.Errorf("secret env: got %q", got)
	}
	if got := strings.TrimSpace(h.mustExec(a.ID, "web", "stat -L -c %a /etc/credentials/API_TOKEN")); got != "400" {
		t.Errorf("secret file mode: got %s, want 400", got)
	}
	// Liveness-free fixture; the resource limits must reach the cgroup.
	if out, err := h.exec(a.ID, "web", "cat /sys/fs/cgroup/memory.max"); err == nil && strings.TrimSpace(out) != "33554432" {
		t.Errorf("memory limit: got %q, want 33554432", strings.TrimSpace(out))
	}
}

// TestInitAndSidecar: initContainers run sequentially to exit 0 before the
// main containers, which share localhost and the emptyDir.
func TestInitAndSidecar(t *testing.T) {
	h := newHarness(t)
	rel := releaseName("init")
	h.up("init-and-sidecar", rel)
	apps := h.podsOf(rel, "app-")
	if len(apps) != 1 {
		t.Fatalf("want 1 app pod, got %d", len(apps))
	}
	p := apps[0]
	i1, i2, srv := container(p, "init-1"), container(p, "init-2"), container(p, "server")
	for _, c := range []runtime.ContainerStatus{i1, i2} {
		if !c.Init || c.State != "exited" || c.ExitCode != 0 {
			t.Fatalf("initContainer %s: init=%v state=%s exit=%d", c.Name, c.Init, c.State, c.ExitCode)
		}
	}
	if i2.StartedAt.Before(i1.FinishedAt) {
		t.Errorf("init-2 started (%s) before init-1 finished (%s)", i2.StartedAt, i1.FinishedAt)
	}
	if srv.StartedAt.Before(i2.FinishedAt) {
		t.Errorf("server started (%s) before init-2 finished (%s)", srv.StartedAt, i2.FinishedAt)
	}
	if got := h.mustExec(p.ID, "server", "cat /work/order"); got != "init-1\ninit-2\n" {
		t.Errorf("order file: %q", got)
	}
	// The sidecar fetches http://localhost:8080/order from the server.
	h.eventually(30*time.Second, "sidecar to reach the server over localhost", func() error {
		st, err := h.exec(p.ID, "sidecar", "cat /work/sidecar-status /work/sidecar-fetched")
		if err != nil {
			return err
		}
		if st != "ok\ninit-1\ninit-2\n" {
			return fmt.Errorf("sidecar files: %q", st)
		}
		return nil
	})
	// localhost really is shared: the sidecar has no server of its own.
	if out := h.mustExec(p.ID, "sidecar", "wget -q -O- http://127.0.0.1:8080/order"); out != "init-1\ninit-2\n" {
		t.Errorf("localhost from sidecar: %q", out)
	}
	// Service DNS from inside the Pod.
	h.eventually(30*time.Second, "Service DNS", func() error {
		out, err := h.exec(p.ID, "sidecar", "wget -q -T 3 -O- http://app.default.svc.cluster.local/order")
		if err == nil && out != "init-1\ninit-2\n" {
			err = fmt.Errorf("body %q", out)
		}
		return err
	})
}

// TestStatefulHeadless: ordinal start order, stable per-ordinal volumes
// across down/up, and headless DNS returning ready Pod IPs.
func TestStatefulHeadless(t *testing.T) {
	h := newHarness(t)
	rel := releaseName("sts")
	h.up("stateful-headless", rel)
	pods := h.pods(rel)
	db0, db1 := pods["db-0"], pods["db-1"]
	if db0.ID == "" || db1.ID == "" {
		t.Fatalf("want pods db-0 and db-1, got %v", keysOf(pods))
	}
	if s0, s1 := container(db0, "db").StartedAt, container(db1, "db").StartedAt; !s1.After(s0) {
		t.Errorf("db-1 started at %s, not after db-0 at %s", s1, s0)
	}
	for name, p := range map[string]runtime.PodStatus{"db-0": db0, "db-1": db1} {
		if got := strings.TrimSpace(h.mustExec(p.ID, "db", "cat /data/owner")); got != name {
			t.Errorf("%s volume owner: %q", name, got)
		}
		if got := strings.TrimSpace(h.mustExec(p.ID, "db", "hostname")); got != name {
			t.Errorf("%s hostname: %q", name, got)
		}
	}
	vols, err := h.drv.ListVolumes(context.Background(), rel)
	if err != nil {
		t.Fatal(err)
	}
	wantVols := []string{reconcile.RuntimeName(rel, "default", "data-db-0"), reconcile.RuntimeName(rel, "default", "data-db-1")}
	if strings.Join(vols, ",") != strings.Join(wantVols, ",") {
		t.Errorf("volumes: got %v, want %v", vols, wantVols)
	}

	// Headless Service: one A record per ready Pod; per-Pod hostnames.
	want := []string{db0.IP, db1.IP}
	sort.Strings(want)
	h.eventually(30*time.Second, "headless DNS", func() error {
		out, err := h.exec(db0.ID, "db", "nslookup db.default.svc.cluster.local")
		if err != nil {
			return err
		}
		got := addresses(out)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			return fmt.Errorf("A records %v, want %v", got, want)
		}
		return nil
	})
	h.eventually(30*time.Second, "cross-pod GET http://db-1.db:8080", func() error {
		out, err := h.exec(db0.ID, "db", "wget -q -T 3 -O- http://db-1.db:8080/owner")
		if err == nil && strings.TrimSpace(out) != "db-1" {
			err = fmt.Errorf("body %q", out)
		}
		return err
	})

	// uninstall keeps PVC volumes; install re-attaches each ordinal to its own.
	h.mustRun("uninstall", rel, "--grace", "2")
	h.mustRun("install", rel, chart("stateful-headless"), "--timeout", "3m")
	pods = h.pods(rel)
	for _, name := range []string{"db-0", "db-1"} {
		p := pods[name]
		if p.ID == "" {
			t.Fatalf("after re-up: pod %s missing", name)
		}
		h.eventually(20*time.Second, name+" boot", func() error {
			out, err := h.exec(p.ID, "db", "cat /data/owner /data/last-boot")
			if err == nil && out != name+"\n"+name+"\n" {
				err = fmt.Errorf("owner/last-boot %q", out)
			}
			return err
		})
	}
}

// TestSecondaryIPMode exercises the fallback used when Netavark cannot
// inject the Service CIDR route: VIPs are secondary IPs on kc-ctrl.
func TestSecondaryIPMode(t *testing.T) {
	h := newHarness(t)
	rel := releaseName("sec")
	h.up("minimal-web", rel, append([]string{"--vip-mode", "secondary"}, secretArgs()...)...)
	webs := h.podsOf(rel, "web-")
	if len(webs) != 2 {
		t.Fatalf("want 2 web pods, got %d", len(webs))
	}
	h.eventually(30*time.Second, "GET via secondary VIP", func() error {
		out, err := h.exec(webs[1].ID, "web", "nslookup web.default.svc.cluster.local && wget -q -T 3 -O- http://web")
		if err != nil {
			return err
		}
		if !strings.Contains(out, "hello from minimal-web") {
			return fmt.Errorf("output %q", out)
		}
		nets, _ := h.drv.ListNetworks(context.Background(), rel)
		if len(nets) == 1 {
			// The VIP must come from the upper /25 of the project subnet.
			prefix := strings.TrimSuffix(nets[0].Subnet, ".0/24") + "."
			for _, a := range addresses(out) {
				if !strings.HasPrefix(a, prefix) {
					return fmt.Errorf("VIP %s is not in project subnet %s", a, nets[0].Subnet)
				}
			}
		}
		return nil
	})
}

// TestRefusesUnownedNetwork: an existing network without ownership labels
// is never modified or deleted.
func TestRefusesUnownedNetwork(t *testing.T) {
	h := newHarness(t)
	rel := releaseName("own")
	name := reconcile.NetworkName(rel)
	if code := h.api(http.MethodPost, "/networks/create", map[string]any{"name": name, "driver": "bridge"}, nil); code >= 300 {
		t.Fatalf("create foreign network: HTTP %d", code)
	}
	t.Cleanup(func() { h.api(http.MethodDelete, "/networks/"+name, nil, nil) })
	out, err := h.run("install", rel, chart("init-and-sidecar"))
	if err == nil || !strings.Contains(out, "not owned") {
		t.Fatalf("install over a foreign network: err=%v output:\n%s", err, out)
	}
	if _, err := h.run("uninstall", rel); err == nil {
		t.Fatal("uninstall must refuse to delete a foreign network")
	}
	if _, _, err := h.drv.InspectNetwork(context.Background(), name); errors.Is(err, runtime.ErrNotFound) {
		t.Fatal("foreign network was deleted")
	}
	if pods, _ := h.drv.ListPods(context.Background(), rel); len(pods) != 0 {
		t.Fatalf("pods were created on a foreign network: %d", len(pods))
	}
}

func keysOf[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// addresses extracts answer addresses from busybox nslookup output.
func addresses(out string) []string {
	var got []string
	answers := false
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Name:") {
			answers = true
			continue
		}
		if answers && strings.HasPrefix(line, "Address:") {
			a := strings.TrimSpace(strings.TrimPrefix(line, "Address:"))
			if ip := net.ParseIP(a); ip != nil {
				got = append(got, a)
			}
		}
	}
	sort.Strings(got)
	return got
}
