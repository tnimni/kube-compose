package podman

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kube-compose/kube-compose/internal/runtime"
)

// fakePodman is an in-memory libpod API subset served on a Unix socket.
type fakePodman struct {
	t    *testing.T
	mu   sync.Mutex
	log  []string // "METHOD path" in order
	nets map[string]*network
	vols map[string]*volumeInspect
	pods map[string]*podInspect
	ctrs map[string]*fakeCtr
	// exitCodes maps container name -> exit code when started.
	exitCodes map[string]int
	created   []containerCreateRequest
	podReqs   []podCreateRequest
	seq       int
	// staleBinds is how many container creates fail because the engine
	// cannot see a bind source.
	staleBinds int
}

type fakeCtr struct {
	req     containerCreateRequest
	id      string
	state   string
	exit    int
	started time.Time
}

func newFake(t *testing.T) (*fakePodman, *Driver) {
	t.Helper()
	dir, err := os.MkdirTemp("", "kcp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s.sock")
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakePodman{t: t, nets: map[string]*network{}, vols: map[string]*volumeInspect{}, pods: map[string]*podInspect{},
		ctrs: map[string]*fakeCtr{}, exitCodes: map[string]int{}}
	srv := &http.Server{Handler: http.HandlerFunc(f.serve), ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	d, err := New(Options{Socket: sock, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	return f, d
}

func owned() map[string]string {
	return runtime.OwnerLabels("r", "default", "deployment/web", "0123456789abcdef")
}

func (f *fakePodman) id() string {
	f.seq++
	return "000" + strconv.Itoa(f.seq)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func notFound(w http.ResponseWriter) {
	writeJSON(w, 404, map[string]any{"message": "no such object", "response": 404})
}

func (f *fakePodman) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := strings.TrimPrefix(r.URL.Path, APIPrefix)
	f.log = append(f.log, r.Method+" "+p)
	parts := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case p == "/info":
		writeJSON(w, 200, map[string]any{
			"host": map[string]any{"cgroupVersion": "v2", "cgroupControllers": []string{"memory", "pids"},
				"networkBackend": "netavark", "networkBackendInfo": map[string]any{"version": "netavark 1.12.2"},
				"pasta":    map[string]any{"executable": "/usr/bin/pasta"},
				"security": map[string]any{"rootless": true, "selinuxEnabled": true}},
			"version": map[string]any{"Version": "5.4.0"},
		})
	case parts[0] == "networks" && p == "/networks/create":
		var n network
		_ = json.NewDecoder(r.Body).Decode(&n)
		n.ID = f.id()
		f.nets[n.Name] = &n
		writeJSON(w, 200, n)
	case parts[0] == "networks" && len(parts) == 3 && parts[2] == "json":
		if n, ok := f.nets[parts[1]]; ok {
			writeJSON(w, 200, n)
		} else {
			notFound(w)
		}
	case parts[0] == "networks" && len(parts) == 2 && r.Method == http.MethodDelete:
		delete(f.nets, parts[1])
		writeJSON(w, 200, []any{})
	case p == "/volumes/create":
		var v volumeCreateRequest
		_ = json.NewDecoder(r.Body).Decode(&v)
		f.vols[v.Name] = &volumeInspect{Name: v.Name, Labels: v.Labels}
		writeJSON(w, 201, v)
	case parts[0] == "volumes" && len(parts) == 3 && parts[2] == "json":
		if v, ok := f.vols[parts[1]]; ok {
			writeJSON(w, 200, v)
		} else {
			notFound(w)
		}
	case parts[0] == "volumes" && len(parts) == 2 && r.Method == http.MethodDelete:
		delete(f.vols, parts[1])
		w.WriteHeader(204)
	case parts[0] == "images" && len(parts) == 3 && parts[2] == "exists":
		w.WriteHeader(204)
	case p == "/pods/create":
		var req podCreateRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.podReqs = append(f.podReqs, req)
		id := "pod" + f.id()
		infra := &fakeCtr{id: id + "-infra", state: "created"}
		f.ctrs[infra.id] = infra
		f.pods[id] = &podInspect{ID: id, Name: req.Name, Labels: req.Labels, State: "Created", InfraContainerID: infra.id}
		f.pods[id].Containers = append(f.pods[id].Containers, struct {
			ID    string `json:"Id"`
			Name  string `json:"Name"`
			State string `json:"State"`
		}{ID: infra.id, Name: "infra"})
		writeJSON(w, 201, idResponse{ID: id})
	case parts[0] == "pods" && len(parts) == 3 && parts[2] == "json":
		pod := f.findPod(parts[1])
		if pod == nil {
			notFound(w)
			return
		}
		writeJSON(w, 200, pod)
	case parts[0] == "pods" && len(parts) == 2 && r.Method == http.MethodDelete:
		pod := f.findPod(parts[1])
		if pod == nil {
			notFound(w)
			return
		}
		delete(f.pods, pod.ID)
		writeJSON(w, 200, map[string]any{})
	case parts[0] == "pods" && len(parts) == 3 && parts[2] == "stop":
		pod := f.findPod(parts[1])
		if pod == nil {
			notFound(w)
			return
		}
		// Like Podman: with no other container running, it answers 304
		// and leaves the infra container as it is.
		stopped := false
		for _, pc := range pod.Containers {
			if c := f.ctrs[pc.ID]; c != nil && pc.ID != pod.InfraContainerID && c.state == "running" {
				c.state, stopped = "exited", true
			}
		}
		if !stopped {
			w.WriteHeader(304)
			return
		}
		f.ctrs[pod.InfraContainerID].state = "exited"
		writeJSON(w, 200, map[string]any{})
	case p == "/containers/create":
		var req containerCreateRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if f.staleBinds > 0 && len(req.Mounts) > 0 {
			f.staleBinds--
			writeJSON(w, 500, map[string]any{"message": "statfs " + req.Mounts[0].Source + ": no such file or directory"})
			return
		}
		f.created = append(f.created, req)
		c := &fakeCtr{req: req, id: "c" + f.id(), state: "created"}
		f.ctrs[c.id] = c
		if pod := f.findPod(req.Pod); pod != nil {
			pod.Containers = append(pod.Containers, struct {
				ID    string `json:"Id"`
				Name  string `json:"Name"`
				State string `json:"State"`
			}{ID: c.id, Name: req.Name})
		}
		writeJSON(w, 201, idResponse{ID: c.id})
	case parts[0] == "containers" && len(parts) == 3:
		c := f.findCtr(parts[1])
		if c == nil {
			notFound(w)
			return
		}
		switch parts[2] {
		case "json":
			ci := containerInspect{ID: c.id, Name: c.req.Name}
			ci.State.Status, ci.State.ExitCode, ci.State.StartedAt = c.state, c.exit, c.started
			ci.State.Running = c.state == "running"
			ci.Config.Labels = c.req.Labels
			if strings.HasSuffix(c.id, "-infra") {
				ci.NetworkSettings.Networks = map[string]struct {
					IPAddress string `json:"IPAddress"`
				}{"kc-r": {IPAddress: "10.90.1.3"}}
			}
			writeJSON(w, 200, ci)
		case "start":
			c.started = time.Now()
			if code, ok := f.exitCodes[c.req.Name]; ok {
				c.state, c.exit = "exited", code
			} else {
				c.state = "running"
			}
			w.WriteHeader(204)
		case "stop":
			c.state = "exited"
			w.WriteHeader(204)
		case "wait":
			writeJSON(w, 200, c.exit)
		case "logs":
			hdr := make([]byte, 8)
			hdr[0] = 2
			msg := []byte("boom\n")
			binary.BigEndian.PutUint32(hdr[4:], uint32(len(msg))) //nolint:gosec // tiny test payload
			_, _ = w.Write(append(hdr, msg...))
		default:
			notFound(w)
		}
	case parts[0] == "containers" && len(parts) == 2 && r.Method == http.MethodDelete:
		delete(f.ctrs, parts[1])
		writeJSON(w, 200, []any{})
	default:
		notFound(w)
	}
}

func (f *fakePodman) findPod(ref string) *podInspect {
	for _, p := range f.pods {
		if p.ID == ref || p.Name == ref {
			return p
		}
	}
	return nil
}

func (f *fakePodman) findCtr(ref string) *fakeCtr {
	for _, c := range f.ctrs {
		if c.id == ref || c.req.Name == ref {
			return c
		}
	}
	return nil
}

func (f *fakePodman) calls(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, l := range f.log {
		if strings.HasPrefix(l, prefix) {
			out = append(out, l)
		}
	}
	return out
}

func TestSocketCandidates(t *testing.T) {
	env := map[string]string{"CONTAINER_HOST": "unix:///custom.sock", "XDG_RUNTIME_DIR": "/run/user/1000"}
	got := socketCandidates(func(k string) string { return env[k] }, 1000, func() []string { return []string{"/m.sock"} })
	want := []string{"/custom.sock", "/run/user/1000/podman/podman.sock", "/run/user/1000/podman/podman.sock",
		"/run/podman/podman.sock", "/m.sock"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v\nwant %v", got, want)
	}
	got = socketCandidates(func(string) string { return "" }, 0, nil)
	if !reflect.DeepEqual(got, []string{"/run/podman/podman.sock"}) {
		t.Errorf("root: %v", got)
	}
}

func TestDetectCapabilities(t *testing.T) {
	_, d := newFake(t)
	caps, err := d.DetectCapabilities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if caps.RuntimeName != "podman" || caps.Version != "5.4.0" || !caps.Rootless || !caps.CgroupV2 || !caps.SupportsNetavarkRoutes {
		t.Errorf("caps %+v", caps)
	}
}

func TestSupportsRoutes(t *testing.T) {
	for _, tc := range []struct {
		h    HostInfo
		want bool
	}{
		{HostInfo{NetworkBackend: "netavark", NetavarkVersion: "1.9.0"}, true},
		{HostInfo{NetworkBackend: "netavark", NetavarkVersion: "1.8.9"}, false},
		{HostInfo{NetworkBackend: "netavark", NetavarkVersion: "2.1.0"}, true},
		{HostInfo{NetworkBackend: "netavark", Version: "5.0.0"}, true},
		{HostInfo{NetworkBackend: "netavark", Version: "4.9.4"}, false},
		{HostInfo{NetworkBackend: "cni", NetavarkVersion: "1.12.0"}, false},
	} {
		if got := SupportsRoutes(&tc.h); got != tc.want {
			t.Errorf("%+v: got %v", tc.h, got)
		}
	}
	if v, ok := parseVersion("netavark 1.10.3-dev"); !ok || v != [3]int{1, 10, 3} {
		t.Errorf("parseVersion: %v %v", v, ok)
	}
}

func TestEnsureNetwork(t *testing.T) {
	f, d := newFake(t)
	ctx := context.Background()
	spec := runtime.NetworkSpec{Name: "kc-r", Subnet: "10.90.1.0/24", Gateway: "10.90.1.1", IPRange: "10.90.1.3-10.90.1.127",
		Routes: []runtime.Route{{Destination: "10.96.0.0/16", Gateway: "10.90.1.2"}}, Labels: owned()}
	info, err := d.EnsureNetwork(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	n := f.nets["kc-r"]
	if info.Subnet != "10.90.1.0/24" || n.DNSEnabled || n.Driver != "bridge" ||
		n.Subnets[0].LeaseRange == nil || n.Subnets[0].LeaseRange.StartIP != "10.90.1.3" ||
		len(n.Routes) != 1 || n.Routes[0].Gateway != "10.90.1.2" {
		t.Errorf("network %+v", n)
	}
	// Idempotent.
	if _, err := d.EnsureNetwork(ctx, spec); err != nil || len(f.calls("POST /networks/create")) != 1 {
		t.Errorf("second ensure: %v, creates %v", err, f.calls("POST /networks/create"))
	}
	// Missing labels are refused before any API call.
	if _, err := d.EnsureNetwork(ctx, runtime.NetworkSpec{Name: "x"}); err == nil || !strings.Contains(err.Error(), "ownership labels") {
		t.Errorf("unlabeled create: %v", err)
	}
	// Foreign networks are never adopted or deleted.
	f.nets["foreign"] = &network{Name: "foreign"}
	if _, err := d.EnsureNetwork(ctx, runtime.NetworkSpec{Name: "foreign", Labels: owned()}); !errors.Is(err, runtime.ErrNotOwned) {
		t.Errorf("adopt foreign: %v", err)
	}
	if err := d.RemoveNetwork(ctx, "foreign"); !errors.Is(err, runtime.ErrNotOwned) {
		t.Errorf("remove foreign: %v", err)
	}
	if _, ok := f.nets["foreign"]; !ok {
		t.Error("foreign network deleted")
	}
	if err := d.RemoveNetwork(ctx, "kc-r"); err != nil || f.nets["kc-r"] != nil {
		t.Errorf("remove owned: %v", err)
	}
	if err := d.RemoveNetwork(ctx, "missing"); err != nil {
		t.Errorf("remove missing: %v", err)
	}
}

func TestVolumes(t *testing.T) {
	f, d := newFake(t)
	ctx := context.Background()
	if err := d.EnsureVolume(ctx, runtime.VolumeSpec{Name: "v", Labels: owned(), Medium: "Memory", SizeBytes: 1024}); err != nil {
		t.Fatal(err)
	}
	if err := d.EnsureVolume(ctx, runtime.VolumeSpec{Name: "nolabels"}); err == nil {
		t.Error("unlabeled volume created")
	}
	f.vols["foreign"] = &volumeInspect{Name: "foreign", Labels: map[string]string{"io.kube-compose.managed": "true"}}
	if err := d.RemoveVolume(ctx, "foreign"); !errors.Is(err, runtime.ErrNotOwned) {
		t.Errorf("remove partially labeled volume: %v", err)
	}
	if err := d.EnsureVolume(ctx, runtime.VolumeSpec{Name: "foreign", Labels: owned()}); !errors.Is(err, runtime.ErrNotOwned) {
		t.Errorf("adopt foreign volume: %v", err)
	}
	if err := d.RemoveVolume(ctx, "v"); err != nil || f.vols["v"] != nil {
		t.Errorf("remove owned: %v", err)
	}
}

func podSpec() runtime.PodSpec {
	return runtime.PodSpec{
		Name: "r_default_web-0", Hostname: "web-0", Network: "kc-r", StaticIP: "10.90.1.2",
		DNSServers: []string{"10.90.1.2"}, DNSSearch: []string{"default.svc.cluster.local"},
		Sysctls: map[string]string{"net.ipv4.ip_unprivileged_port_start": "0"}, UserNS: "keep-id",
		RestartPolicy: "Always", Labels: owned(),
		InitContainers: []runtime.ContainerSpec{{Name: "init-1", Image: "busybox"}, {Name: "init-2", Image: "busybox"}},
		Containers: []runtime.ContainerSpec{{
			Name: "app", Image: "busybox", Command: []string{"httpd"}, Args: []string{"-f"},
			Mounts: []runtime.Mount{
				{Type: runtime.MountBind, Source: "/host/cfg", Destination: "/cfg", ReadOnly: true, SELinuxLabel: "Z"},
				{Type: runtime.MountVolume, Source: "data", Destination: "/data", SubPath: "sub"},
			},
			HealthCheck: &runtime.HealthCheck{Test: []string{"CMD", "true"}, Interval: time.Second, Retries: 2, OnFailure: "restart"},
			Resources:   runtime.Resources{CPUQuota: 50000, CPUPeriod: 100000, MemoryLimit: 1 << 20},
			Security:    runtime.SecurityContext{User: "1000:1000", ReadOnlyRootFilesystem: true, CapDrop: []string{"ALL"}},
		}},
	}
}

func TestCreatePod(t *testing.T) {
	f, d := newFake(t)
	ctx := context.Background()
	if _, err := d.CreatePod(ctx, podSpec()); err == nil || !strings.Contains(err.Error(), "EnsureVolume") {
		t.Fatalf("missing volume must fail before creating anything: %v", err)
	}
	if len(f.podReqs) != 0 {
		t.Fatal("pod created despite missing volume")
	}
	f.vols["data"] = &volumeInspect{Name: "data", Labels: owned()}
	if _, err := d.DetectCapabilities(ctx); err != nil {
		t.Fatal(err)
	}
	st, err := d.CreatePod(ctx, podSpec())
	if err != nil {
		t.Fatal(err)
	}
	if st.IP != "10.90.1.3" || len(st.Containers) != 3 {
		t.Errorf("status %+v", st)
	}
	pr := f.podReqs[0]
	if pr.NetNS.NSMode != "bridge" || pr.Networks["kc-r"].StaticIPs[0] != "10.90.1.2" || pr.Hostname != "web-0" ||
		pr.DNSServer[0] != "10.90.1.2" || pr.DNSOption[0] != "ndots:5" || pr.Sysctl["net.ipv4.ip_unprivileged_port_start"] != "0" ||
		pr.Userns.NSMode != "keep-id" {
		t.Errorf("pod request %+v", pr)
	}
	if len(f.created) != 3 {
		t.Fatalf("containers %d", len(f.created))
	}
	i1, i2, app := f.created[0], f.created[1], f.created[2]
	if i1.Labels[runtime.LabelInit] != "0" || i2.Labels[runtime.LabelInit] != "1" || i1.RestartPolicy != "no" {
		t.Errorf("init labels %v %v", i1.Labels, i2.Labels)
	}
	if app.Name != "r_default_web-0_app" || app.RestartPolicy != "always" || app.Labels[runtime.LabelContainer] != "app" ||
		runtime.ValidateLabels(app.Labels) != nil {
		t.Errorf("app identity %+v", app)
	}
	if !reflect.DeepEqual(app.Entrypoint, []string{"httpd"}) || !reflect.DeepEqual(app.Command, []string{"-f"}) {
		t.Errorf("entrypoint %v command %v", app.Entrypoint, app.Command)
	}
	if len(app.Mounts) != 1 || !reflect.DeepEqual(app.Mounts[0].Options, []string{"rbind", "ro", "Z"}) ||
		len(app.Volumes) != 1 || app.Volumes[0].SubPath != "sub" {
		t.Errorf("mounts %+v volumes %+v", app.Mounts, app.Volumes)
	}
	if app.HealthOnFailure != healthActionRestart || app.HealthConfig.Retries != 2 {
		t.Errorf("health %+v %d", app.HealthConfig, app.HealthOnFailure)
	}
	// The fake host delegates memory but not cpu: only memory is limited.
	if app.ResourceLimits == nil || app.ResourceLimits.CPU != nil || app.ResourceLimits.Memory.Limit != 1<<20 {
		t.Errorf("limits %+v", app.ResourceLimits)
	}
	if app.User != "1000:1000" || !app.ReadOnly || app.CapDrop[0] != "ALL" {
		t.Errorf("security %+v", app)
	}
	if _, err := d.CreatePod(ctx, runtime.PodSpec{Name: "x"}); err == nil {
		t.Error("unlabeled pod created")
	}
}

func TestStartPodRunsInitContainersInOrder(t *testing.T) {
	f, d := newFake(t)
	ctx := context.Background()
	f.vols["data"] = &volumeInspect{Name: "data", Labels: owned()}
	f.exitCodes["r_default_web-0_init-1"] = 0
	f.exitCodes["r_default_web-0_init-2"] = 0
	st, err := d.CreatePod(ctx, podSpec())
	if err != nil {
		t.Fatal(err)
	}
	if err := d.StartPod(ctx, st.ID); err != nil {
		t.Fatal(err)
	}
	var starts []string
	for _, c := range f.calls("POST /containers/") {
		if strings.HasSuffix(c, "/start") {
			starts = append(starts, c)
		}
	}
	want := []string{
		"POST /containers/" + st.ID + "-infra/start",
		"POST /containers/" + f.findCtr("r_default_web-0_init-1").id + "/start",
		"POST /containers/" + f.findCtr("r_default_web-0_init-2").id + "/start",
		"POST /containers/" + f.findCtr("r_default_web-0_app").id + "/start",
	}
	if !reflect.DeepEqual(starts, want) {
		t.Errorf("start order\n got %v\nwant %v", starts, want)
	}
}

func TestStartPodStopsOnInitFailure(t *testing.T) {
	f, d := newFake(t)
	ctx := context.Background()
	f.vols["data"] = &volumeInspect{Name: "data", Labels: owned()}
	f.exitCodes["r_default_web-0_init-1"] = 3
	st, err := d.CreatePod(ctx, podSpec())
	if err != nil {
		t.Fatal(err)
	}
	err = d.StartPod(ctx, st.ID)
	var ie *InitError
	if !errors.As(err, &ie) || ie.Container != "init-1" || ie.ExitCode != 3 || ie.Logs != "boom" {
		t.Fatalf("want InitError for init-1, got %v", err)
	}
	if c := f.findCtr("r_default_web-0_init-2"); c.state != "created" {
		t.Error("init-2 ran after init-1 failed")
	}
	if c := f.findCtr("r_default_web-0_app"); c.state != "created" {
		t.Error("main container started after init failure")
	}
}

func TestRemovePodRequiresOwnership(t *testing.T) {
	f, d := newFake(t)
	f.pods["p1"] = &podInspect{ID: "p1", Name: "foreign", Labels: map[string]string{"app": "x"}}
	if err := d.RemovePod(context.Background(), "p1", true); !errors.Is(err, runtime.ErrNotOwned) {
		t.Errorf("remove foreign pod: %v", err)
	}
	if err := d.StopPod(context.Background(), "p1", 1); !errors.Is(err, runtime.ErrNotOwned) {
		t.Errorf("stop foreign pod: %v", err)
	}
	if f.pods["p1"] == nil {
		t.Error("foreign pod removed")
	}
	if err := d.RemovePod(context.Background(), "missing", true); err != nil {
		t.Errorf("remove missing pod: %v", err)
	}
}

func TestRunOneShot(t *testing.T) {
	f, d := newFake(t)
	ctx := context.Background()
	f.pods["p1"] = &podInspect{ID: "p1", Name: "r_default_job", Labels: owned()}
	f.exitCodes["r_default_job_migrate"] = 4
	code, err := d.RunOneShot(ctx, "p1", runtime.ContainerSpec{Name: "migrate", Image: "busybox"})
	if err != nil || code != 4 {
		t.Fatalf("code %d err %v", code, err)
	}
	if got := f.created[0]; got.RestartPolicy != "no" || runtime.ValidateLabels(got.Labels) != nil || got.Pod != "p1" {
		t.Errorf("one-shot request %+v", got)
	}
}

// A finished one-shot container stays in its Pod so `logs job/<name>`
// works, and a later run replaces it.
func TestRunOneShotKeepsLogs(t *testing.T) {
	f, d := newFake(t)
	ctx := context.Background()
	st, err := d.CreatePod(ctx, runtime.PodSpec{Name: "r_default_job", Labels: owned()})
	if err != nil {
		t.Fatal(err)
	}
	f.exitCodes["r_default_job_migrate"] = 0
	for range 2 {
		if code, err := d.RunOneShot(ctx, st.ID, runtime.ContainerSpec{Name: "migrate", Image: "busybox"}); err != nil || code != 0 {
			t.Fatalf("code %d err %v", code, err)
		}
	}
	var out strings.Builder
	if err := d.StreamLogs(ctx, st.ID, "", runtime.LogOpts{Tail: -1}, &out); err != nil || out.String() != "boom\n" {
		t.Fatalf("logs of a finished one-shot container = %q, %v", out.String(), err)
	}
	if n := len(f.calls("DELETE /containers/")); n != 1 {
		t.Errorf("want only the first run's container replaced, got %d removals", n)
	}
	// Stopping the finished pod stops its infra container too.
	infra := f.ctrs[f.findPod(st.ID).InfraContainerID]
	infra.state = "running"
	if err := d.StopPod(ctx, st.ID, 0); err != nil || infra.state != "exited" {
		t.Errorf("infra container after StopPod: %q, %v", infra.state, err)
	}
}

// Podman Machine may report a recreated bind source as missing for a few
// seconds. The create is retried while the source exists on this host.
func TestCreateRetriesStaleBindSource(t *testing.T) {
	src := t.TempDir()
	missing := filepath.Join(src, "missing")
	spec := func(source string) runtime.PodSpec {
		return runtime.PodSpec{Name: "r_default_web-0", Labels: owned(), Containers: []runtime.ContainerSpec{{
			Name: "web", Image: "busybox",
			Mounts: []runtime.Mount{{Type: runtime.MountBind, Source: source, Destination: "/etc/web"}},
		}}}
	}
	for _, tc := range []struct {
		name         string
		source       string
		stale        int
		wait         time.Duration
		wantErr      bool
		wantAttempts int
	}{
		{name: "visible after two attempts", source: src, stale: 2, wait: time.Minute, wantAttempts: 3},
		{name: "missing on this host", source: missing, stale: 100, wait: time.Minute, wantErr: true, wantAttempts: 1},
		{name: "never visible", source: src, stale: 100, wait: 0, wantErr: true, wantAttempts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, d := newFake(t)
			d.bindWait = tc.wait
			f.staleBinds = tc.stale
			_, err := d.CreatePod(context.Background(), spec(tc.source))
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error %v", err, tc.wantErr)
			}
			if n := len(f.calls("POST /containers/create")); n != tc.wantAttempts {
				t.Errorf("%d create attempts, want %d", n, tc.wantAttempts)
			}
		})
	}
}

func TestDemux(t *testing.T) {
	frame := func(stream byte, s string) []byte {
		h := make([]byte, 8)
		h[0] = stream
		binary.BigEndian.PutUint32(h[4:], uint32(len(s))) //nolint:gosec // tiny test payload
		return append(h, s...)
	}
	var in bytes.Buffer
	in.Write(frame(1, "out1 "))
	in.Write(frame(2, "err1"))
	in.Write(frame(1, "out2"))
	var o, e bytes.Buffer
	if err := demux(&in, &o, &e); err != nil {
		t.Fatal(err)
	}
	if o.String() != "out1 out2" || e.String() != "err1" {
		t.Errorf("stdout %q stderr %q", o.String(), e.String())
	}
	// Raw (TTY) streams pass through.
	o.Reset()
	if err := demux(strings.NewReader("plain text"), &o, &e); err != nil || o.String() != "plain text" {
		t.Errorf("raw: %q %v", o.String(), err)
	}
	o.Reset()
	if err := demux(strings.NewReader(""), &o, &e); err != nil || o.Len() != 0 {
		t.Errorf("empty: %v", err)
	}
}

func TestNormalizePodState(t *testing.T) {
	initOK := runtime.ContainerStatus{Init: true, State: "exited", ExitCode: 0}
	initBad := runtime.ContainerStatus{Init: true, State: "exited", ExitCode: 1}
	run := runtime.ContainerStatus{State: "running"}
	exited := runtime.ContainerStatus{State: "exited"}
	for _, tc := range []struct {
		state string
		cs    []runtime.ContainerStatus
		want  string
	}{
		{"Degraded", []runtime.ContainerStatus{initOK, run, run}, "Running"},
		{"Degraded", []runtime.ContainerStatus{initOK, run, exited}, "Degraded"},
		{"Degraded", []runtime.ContainerStatus{initBad, run}, "Degraded"},
		{"Degraded", []runtime.ContainerStatus{initOK}, "Degraded"},
		{"Exited", []runtime.ContainerStatus{initOK, exited}, "Exited"},
		{"Running", []runtime.ContainerStatus{run}, "Running"},
	} {
		if got := normalizePodState(tc.state, tc.cs); got != tc.want {
			t.Errorf("normalizePodState(%s, %+v) = %s, want %s", tc.state, tc.cs, got, tc.want)
		}
	}
}
