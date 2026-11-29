package docker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kube-compose/kube-compose/internal/runtime"
)

// fakeDocker is an in-memory Docker Engine API subset on a Unix socket.
type fakeDocker struct {
	mu         sync.Mutex
	log        []string
	apiVersion string
	nets       map[string]*network
	vols       map[string]*volume
	ctrs       map[string]*fakeCtr // by ID
	images     map[string]bool
	exitCodes  map[string]int // container name -> exit code on start
	seq        int
	clock      time.Time
}

type fakeCtr struct {
	req   containerCreateRequest
	ci    containerInspect
	order int
}

func newFake(t *testing.T) (*fakeDocker, *Driver) {
	t.Helper()
	dir, err := os.MkdirTemp("", "kcd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeDocker{apiVersion: "1.52", nets: map[string]*network{}, vols: map[string]*volume{}, ctrs: map[string]*fakeCtr{},
		images: map[string]bool{DefaultPauseImage: true, "busybox:1": true}, exitCodes: map[string]int{},
		clock: time.Unix(1_700_000_000, 0)}
	srv := &http.Server{Handler: http.HandlerFunc(f.serve), ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	d, err := New(Options{Socket: sock, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	return f, d
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func notFound(w http.ResponseWriter) {
	writeJSON(w, 404, map[string]string{"message": "No such object"})
}

func (f *fakeDocker) tick() time.Time {
	f.clock = f.clock.Add(time.Second)
	return f.clock
}

func (f *fakeDocker) find(ref string) *fakeCtr {
	if c, ok := f.ctrs[ref]; ok {
		return c
	}
	for _, c := range f.ctrs {
		if c.ci.Name == "/"+ref {
			return c
		}
	}
	return nil
}

func matchLabels(labels map[string]string, filters string) bool {
	if filters == "" {
		return true
	}
	var m map[string][]string
	_ = json.Unmarshal([]byte(filters), &m)
	for _, kv := range m["label"] {
		k, v, _ := strings.Cut(kv, "=")
		if labels[k] != v {
			return false
		}
	}
	return true
}

func (f *fakeDocker) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/version" {
		writeJSON(w, 200, versionResponse{Version: "29.0.0", APIVersion: f.apiVersion, MinAPIVersion: "1.44"})
		return
	}
	p := strings.TrimPrefix(r.URL.Path, APIPrefix)
	f.log = append(f.log, r.Method+" "+p)
	parts := strings.Split(strings.Trim(p, "/"), "/")
	q := r.URL.Query()
	switch {
	case p == "/info":
		writeJSON(w, 200, infoResponse{ServerVersion: "29.0.0", CgroupVersion: "2", OperatingSystem: "Ubuntu",
			SecurityOptions: []string{"name=seccomp,profile=builtin", "name=rootless"}, MemoryLimit: true, CPUCfsQuota: true})
	case p == "/networks/create":
		var req networkCreateRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.seq++
		n := &network{Name: req.Name, ID: "net" + strconv.Itoa(f.seq), Driver: req.Driver, IPAM: req.IPAM, Labels: req.Labels}
		f.nets[n.Name] = n
		writeJSON(w, 201, idResponse{ID: n.ID})
	case p == "/networks":
		var out []network
		for _, n := range f.nets {
			if matchLabels(n.Labels, q.Get("filters")) {
				out = append(out, *n)
			}
		}
		writeJSON(w, 200, out)
	case parts[0] == "networks" && len(parts) == 2:
		var n *network
		for _, x := range f.nets {
			if x.Name == parts[1] || x.ID == parts[1] {
				n = x
			}
		}
		switch {
		case n == nil:
			notFound(w)
		case r.Method == http.MethodDelete:
			delete(f.nets, n.Name)
			w.WriteHeader(204)
		default:
			writeJSON(w, 200, n)
		}
	case p == "/volumes/create":
		var req volumeCreateRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.vols[req.Name] = &volume{Name: req.Name, Driver: req.Driver, Labels: req.Labels}
		writeJSON(w, 201, f.vols[req.Name])
	case p == "/volumes":
		var out volumeList
		for _, v := range f.vols {
			if matchLabels(v.Labels, q.Get("filters")) {
				out.Volumes = append(out.Volumes, *v)
			}
		}
		writeJSON(w, 200, out)
	case parts[0] == "volumes" && len(parts) == 2:
		v, ok := f.vols[parts[1]]
		switch {
		case !ok:
			notFound(w)
		case r.Method == http.MethodDelete:
			delete(f.vols, parts[1])
			w.WriteHeader(204)
		default:
			writeJSON(w, 200, v)
		}
	case parts[0] == "images" && parts[len(parts)-1] == "json":
		if f.images[strings.TrimSuffix(strings.TrimPrefix(p, "/images/"), "/json")] {
			writeJSON(w, 200, map[string]string{"Id": "sha256:x"})
		} else {
			notFound(w)
		}
	case p == "/images/create":
		f.images[q.Get("fromImage")] = true
		writeJSON(w, 200, map[string]string{"status": "done"})
	case p == "/containers/create":
		var req containerCreateRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		name := q.Get("name")
		if f.find(name) != nil {
			writeJSON(w, 409, map[string]string{"message": "Conflict"})
			return
		}
		f.seq++
		id := strings.Repeat("0", 60) + strconv.Itoa(1000+f.seq)
		c := &fakeCtr{req: req}
		c.ci.ID, c.ci.Name, c.ci.Created = id, "/"+name, f.tick()
		c.ci.State.Status = "created"
		c.ci.Config.Labels, c.ci.Config.Image = req.Labels, req.Image
		c.ci.HostConfig.NetworkMode = req.HostConfig.NetworkMode
		f.ctrs[id] = c
		writeJSON(w, 201, idResponse{ID: id})
	case p == "/containers/json":
		var out []containerListEntry
		for _, c := range f.ctrs {
			if matchLabels(c.ci.Config.Labels, q.Get("filters")) {
				e := containerListEntry{ID: c.ci.ID, Names: []string{c.ci.Name}, Labels: c.ci.Config.Labels, State: c.ci.State.Status}
				e.HostConfig.NetworkMode = c.ci.HostConfig.NetworkMode
				out = append(out, e)
			}
		}
		writeJSON(w, 200, out)
	case parts[0] == "containers" && len(parts) >= 2:
		c := f.find(parts[1])
		if c == nil {
			notFound(w)
			return
		}
		action := ""
		if len(parts) == 3 {
			action = parts[2]
		}
		switch {
		case action == "json":
			writeJSON(w, 200, c.ci)
		case action == "start":
			if c.ci.State.Running {
				w.WriteHeader(304)
				return
			}
			f.seq++
			c.order = f.seq
			c.ci.State.StartedAt = f.tick()
			if code, ok := f.exitCodes[strings.TrimPrefix(c.ci.Name, "/")]; ok {
				c.ci.State.Status, c.ci.State.ExitCode, c.ci.State.FinishedAt = "exited", code, f.tick()
			} else {
				c.ci.State.Status, c.ci.State.Running = "running", true
				if c.req.Labels[LabelInfra] == "true" && c.req.NetworkingConfig != nil {
					for n, ep := range c.req.NetworkingConfig.EndpointsConfig {
						ip := "10.90.0.70"
						if ep.IPAMConfig != nil {
							ip = ep.IPAMConfig.IPv4Address
						}
						c.ci.NetworkSettings.Networks = map[string]struct {
							IPAddress string `json:"IPAddress"`
						}{n: {IPAddress: ip}}
					}
				}
			}
			w.WriteHeader(204)
		case action == "stop":
			if !c.ci.State.Running {
				w.WriteHeader(304)
				return
			}
			c.ci.State.Status, c.ci.State.Running, c.ci.State.ExitCode, c.ci.State.FinishedAt = "exited", false, 143, f.tick()
			w.WriteHeader(204)
		case action == "wait":
			writeJSON(w, 200, waitResponse{StatusCode: c.ci.State.ExitCode})
		case action == "logs":
			w.WriteHeader(200)
		case action == "" && r.Method == http.MethodDelete:
			delete(f.ctrs, c.ci.ID)
			w.WriteHeader(204)
		default:
			http.Error(w, "unexpected", 500)
		}
	default:
		http.Error(w, "unexpected "+r.Method+" "+p, 500)
	}
}

func owned() map[string]string {
	return runtime.OwnerLabels("r", "default", "deployment/web", "0123456789abcdef")
}

func podSpec() runtime.PodSpec {
	return runtime.PodSpec{
		Name: "r_default_web-0", Hostname: "web-0", Network: "kc-r", StaticIP: "10.90.0.2",
		DNSServers: []string{"10.90.0.2"}, DNSSearch: []string{"default.svc.cluster.local"},
		Ports:   []runtime.PortMapping{{HostPort: 18080, ContainerPort: 8080, Protocol: "TCP"}},
		Sysctls: map[string]string{"net.ipv4.ip_unprivileged_port_start": "0"},
		Labels:  runtime.MergeLabels(owned(), map[string]string{runtime.LabelPod: "web-0"}),
		InitContainers: []runtime.ContainerSpec{
			{Name: "init-1", Image: "busybox:1"}, {Name: "init-2", Image: "busybox:1"},
		},
		Containers: []runtime.ContainerSpec{{
			Name: "web", Image: "busybox:1", Command: []string{"httpd"}, Args: []string{"-f"},
			Env: map[string]string{"B": "2", "A": "1"},
			Mounts: []runtime.Mount{{Type: runtime.MountVolume, Source: "r_default_data", Destination: "/data", SubPath: "sub"},
				{Type: runtime.MountBind, Source: "/host/cfg", Destination: "/cfg", ReadOnly: true, SELinuxLabel: "Z"}},
			Resources: runtime.Resources{CPUQuota: 20000, CPUPeriod: 100000, MemoryLimit: 32 << 20},
			Security:  runtime.SecurityContext{User: "65534:65534", CapDrop: []string{"ALL"}, NoNewPrivileges: true, ReadOnlyRootFilesystem: true},
			HealthCheck: &runtime.HealthCheck{Test: []string{"CMD-SHELL", "true"}, Interval: 5 * time.Second, Timeout: 2 * time.Second,
				Retries: 3, OnFailure: "restart"},
		}},
	}
}

func TestSocketCandidates(t *testing.T) {
	env := map[string]string{"DOCKER_HOST": "unix:///custom.sock", "XDG_RUNTIME_DIR": "/run/user/1000"}
	got := socketCandidates(func(k string) string { return env[k] }, 1000, "/home/u")
	want := []string{"/custom.sock", "/home/u/.docker/run/docker.sock", "/run/user/1000/docker.sock",
		"/run/user/1000/docker.sock", "/var/run/docker.sock"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestLeaseCIDR(t *testing.T) {
	for in, want := range map[string]string{
		"10.90.1.3-10.90.1.127": "10.90.1.64/26",
		"10.0.0.0-10.0.0.255":   "10.0.0.0/24",
		"10.0.0.5-10.0.0.5":     "10.0.0.5/32",
		"10.0.0.1-10.0.0.6":     "10.0.0.2/31",
	} {
		got, err := leaseCIDR(in)
		if err != nil || got != want {
			t.Errorf("leaseCIDR(%s) = %s, %v; want %s", in, got, err, want)
		}
	}
	for _, bad := range []string{"10.0.0.1", "10.0.0.9-10.0.0.1", "x-y"} {
		if _, err := leaseCIDR(bad); err == nil {
			t.Errorf("leaseCIDR(%s): want error", bad)
		}
	}
}

func TestVersionAtLeast(t *testing.T) {
	for _, c := range []struct {
		have, want string
		ok         bool
	}{{"1.52", "1.45", true}, {"1.45", "1.45", true}, {"1.44", "1.45", false}, {"2.0", "1.45", true}, {"1.9", "1.45", false}} {
		if got := versionAtLeast(c.have, c.want); got != c.ok {
			t.Errorf("versionAtLeast(%s, %s) = %v", c.have, c.want, got)
		}
	}
}

func TestDetectCapabilities(t *testing.T) {
	f, d := newFake(t)
	caps, err := d.DetectCapabilities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if caps.RuntimeName != "docker" || !caps.Rootless || !caps.CgroupV2 || caps.SupportsNetavarkRoutes {
		t.Fatalf("caps %+v", caps)
	}
	f.mu.Lock()
	f.apiVersion = "1.43"
	f.mu.Unlock()
	if _, err := d.DetectCapabilities(context.Background()); err == nil || !strings.Contains(err.Error(), "Docker 26") {
		t.Fatalf("old engine: err %v", err)
	}
}

func TestEnsureNetwork(t *testing.T) {
	f, d := newFake(t)
	ctx := context.Background()
	spec := runtime.NetworkSpec{Name: "kc-r", Subnet: "10.90.1.0/24", Gateway: "10.90.1.1", IPRange: "10.90.1.3-10.90.1.127", Labels: owned()}
	info, err := d.EnsureNetwork(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if info.Subnet != "10.90.1.0/24" || f.nets["kc-r"].IPAM.Config[0].IPRange != "10.90.1.64/26" {
		t.Fatalf("info %+v ipam %+v", info, f.nets["kc-r"].IPAM)
	}
	if _, err := d.EnsureNetwork(ctx, spec); err != nil {
		t.Fatalf("idempotent: %v", err)
	}
	spec.Name, spec.Routes = "kc-route", []runtime.Route{{Destination: "10.96.0.0/16", Gateway: "10.90.1.2"}}
	if _, err := d.EnsureNetwork(ctx, spec); err == nil {
		t.Fatal("routes must be rejected")
	}
	f.nets["foreign"] = &network{Name: "foreign", ID: "f1"}
	if err := d.RemoveNetwork(ctx, "foreign"); !errors.Is(err, runtime.ErrNotOwned) {
		t.Fatalf("remove foreign: %v", err)
	}
	if _, err := d.EnsureNetwork(ctx, runtime.NetworkSpec{Name: "foreign", Labels: owned()}); !errors.Is(err, runtime.ErrNotOwned) {
		t.Fatalf("adopt foreign: %v", err)
	}
	if err := d.RemoveNetwork(ctx, "kc-r"); err != nil || f.nets["kc-r"] != nil {
		t.Fatalf("remove: %v", err)
	}
}

func TestVolumes(t *testing.T) {
	f, d := newFake(t)
	ctx := context.Background()
	if err := d.EnsureVolume(ctx, runtime.VolumeSpec{Name: "v"}); err == nil {
		t.Fatal("unlabeled volume must be rejected")
	}
	if err := d.EnsureVolume(ctx, runtime.VolumeSpec{Name: "m", Labels: owned(), Medium: "Memory", SizeBytes: 1024}); err != nil {
		t.Fatal(err)
	}
	vols, _ := d.ListVolumes(ctx, "r")
	if strings.Join(vols, ",") != "m" {
		t.Fatalf("volumes %v", vols)
	}
	f.vols["foreign"] = &volume{Name: "foreign"}
	if err := d.RemoveVolume(ctx, "foreign"); !errors.Is(err, runtime.ErrNotOwned) {
		t.Fatalf("remove foreign: %v", err)
	}
}

func TestCreatePod(t *testing.T) {
	f, d := newFake(t)
	ctx := context.Background()
	spec := podSpec()
	if _, err := d.CreatePod(ctx, spec); err == nil || !strings.Contains(err.Error(), "EnsureVolume") {
		t.Fatalf("missing volume: %v", err)
	}
	if err := d.EnsureVolume(ctx, runtime.VolumeSpec{Name: "r_default_data", Labels: owned()}); err != nil {
		t.Fatal(err)
	}
	st, err := d.CreatePod(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	pause := f.ctrs[st.ID]
	if pause == nil || pause.ci.Name != "/r_default_web-0" || pause.req.Image != DefaultPauseImage {
		t.Fatalf("pause %+v", pause)
	}
	ph := pause.req.HostConfig
	if pause.req.Hostname != "web-0" || ph.IpcMode != "shareable" || ph.NetworkMode != "kc-r" ||
		pause.req.NetworkingConfig.EndpointsConfig["kc-r"].IPAMConfig.IPv4Address != "10.90.0.2" ||
		strings.Join(ph.DNS, ",") != "10.90.0.2" || strings.Join(ph.DNSOptions, ",") != "ndots:5" ||
		ph.PortBindings["8080/tcp"][0].HostPort != "18080" || ph.Sysctls["net.ipv4.ip_unprivileged_port_start"] != "0" {
		t.Fatalf("pause request %+v", pause.req)
	}
	if err := runtime.ValidateLabels(pause.req.Labels); err != nil || pause.req.Labels[LabelInfra] != "true" {
		t.Fatalf("pause labels %v: %v", pause.req.Labels, err)
	}
	if len(st.Containers) != 3 || st.Labels[LabelInfra] != "" || st.State != "Created" {
		t.Fatalf("status %+v", st)
	}
	web := f.find("r_default_web-0_web")
	if web == nil {
		t.Fatal("no web container")
	}
	wh := web.req.HostConfig
	if wh.NetworkMode != "container:"+st.ID || wh.IpcMode != "container:"+st.ID || web.req.Hostname != "" || len(wh.DNS) > 0 {
		t.Fatalf("member must join the pause namespaces only: %+v", web.req)
	}
	if strings.Join(web.req.Entrypoint, " ") != "httpd" || strings.Join(web.req.Cmd, " ") != "-f" ||
		strings.Join(web.req.Env, ",") != "A=1,B=2" || web.req.User != "65534:65534" || !wh.ReadonlyRootfs {
		t.Fatalf("member config %+v", web.req)
	}
	if wh.Mounts[0].VolumeOptions == nil || wh.Mounts[0].VolumeOptions.Subpath != "sub" || wh.Binds[0] != "/host/cfg:/cfg:ro,Z" {
		t.Fatalf("mounts %+v binds %v", wh.Mounts, wh.Binds)
	}
	if wh.Memory != 32<<20 || wh.CPUQuota != 20000 || wh.RestartPolicy.Name != "unless-stopped" ||
		strings.Join(wh.SecurityOpt, ",") != "no-new-privileges:true" {
		t.Fatalf("host config %+v", wh)
	}
	if wh.Init == nil || !*wh.Init || web.req.Healthcheck.Retries != 1 || web.req.Healthcheck.Test[0] != "CMD-SHELL" {
		t.Fatalf("liveness: init %v health %+v", wh.Init, web.req.Healthcheck)
	}
	if web.req.Labels[LabelPodID] != st.ID || web.req.Labels[runtime.LabelContainer] != "web" || web.req.Labels[LabelInfra] != "" {
		t.Fatalf("member labels %v", web.req.Labels)
	}
	i2 := f.find("r_default_web-0_init-2")
	if i2.req.Labels[runtime.LabelInit] != "1" || i2.req.HostConfig.RestartPolicy.Name != "no" {
		t.Fatalf("init-2 %+v", i2.req)
	}
}

func createdPod(t *testing.T, d *Driver) runtime.PodStatus {
	t.Helper()
	if err := d.EnsureVolume(context.Background(), runtime.VolumeSpec{Name: "r_default_data", Labels: owned()}); err != nil {
		t.Fatal(err)
	}
	st, err := d.CreatePod(context.Background(), podSpec())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestStartPodRunsInitContainersInOrder(t *testing.T) {
	f, d := newFake(t)
	f.exitCodes["r_default_web-0_init-1"] = 0
	f.exitCodes["r_default_web-0_init-2"] = 0
	st := createdPod(t, d)
	if err := d.StartPod(context.Background(), st.ID); err != nil {
		t.Fatal(err)
	}
	p, i1, i2, web := f.ctrs[st.ID], f.find("r_default_web-0_init-1"), f.find("r_default_web-0_init-2"), f.find("r_default_web-0_web")
	if p.order >= i1.order || i1.order >= i2.order || i2.order >= web.order {
		t.Fatalf("start order pause=%d init-1=%d init-2=%d web=%d", p.order, i1.order, i2.order, web.order)
	}
	got, err := d.InspectPod(context.Background(), "r_default_web-0")
	if err != nil || got.State != "Running" || got.IP != "10.90.0.2" {
		t.Fatalf("inspect by name: %+v %v", got, err)
	}
	// A second start does not re-run initContainers.
	before := i1.order
	if err := d.StartPod(context.Background(), st.ID); err != nil || i1.order != before {
		t.Fatalf("restart re-ran init: %v", err)
	}
	if err := d.StopPod(context.Background(), st.ID, 1); err != nil {
		t.Fatal(err)
	}
	if got, _ := d.InspectPod(context.Background(), st.ID); got.State != "Exited" {
		t.Fatalf("after stop: %s", got.State)
	}
}

func TestStartPodStopsOnInitFailure(t *testing.T) {
	f, d := newFake(t)
	f.exitCodes["r_default_web-0_init-1"] = 3
	st := createdPod(t, d)
	err := d.StartPod(context.Background(), st.ID)
	var ie *InitError
	if !errors.As(err, &ie) || ie.Container != "init-1" || ie.ExitCode != 3 {
		t.Fatalf("err %v", err)
	}
	if f.find("r_default_web-0_init-2").order != 0 || f.find("r_default_web-0_web").order != 0 {
		t.Fatal("containers after a failed initContainer must not start")
	}
}

func TestPodOwnership(t *testing.T) {
	f, d := newFake(t)
	f.ctrs["x"] = &fakeCtr{ci: containerInspect{ID: "x", Name: "/x"}}
	ctx := context.Background()
	for name, err := range map[string]error{
		"start":  d.StartPod(ctx, "x"),
		"stop":   d.StopPod(ctx, "x", 0),
		"remove": d.RemovePod(ctx, "x", true),
	} {
		if !errors.Is(err, runtime.ErrNotOwned) {
			t.Errorf("%s unowned: %v", name, err)
		}
	}
	if _, err := d.CreatePod(ctx, runtime.PodSpec{Name: "p"}); err == nil {
		t.Error("create without labels must fail")
	}
	// An owned app container is not a Pod.
	f.ctrs["y"] = &fakeCtr{ci: containerInspect{ID: "y", Name: "/y"}}
	f.ctrs["y"].ci.Config.Labels = owned()
	if _, err := d.InspectPod(ctx, "y"); !errors.Is(err, runtime.ErrNotFound) {
		t.Errorf("non-infra container as pod: %v", err)
	}
}

func TestRemovePodAndList(t *testing.T) {
	f, d := newFake(t)
	st := createdPod(t, d)
	pods, err := d.ListPods(context.Background(), "r")
	if err != nil || len(pods) != 1 || pods[0].ID != st.ID {
		t.Fatalf("list %+v %v", pods, err)
	}
	if pods, _ := d.ListPods(context.Background(), "other"); len(pods) != 0 {
		t.Fatalf("other release: %+v", pods)
	}
	if err := d.RemovePod(context.Background(), st.ID, true); err != nil {
		t.Fatal(err)
	}
	if len(f.ctrs) != 0 {
		t.Fatalf("left %d containers", len(f.ctrs))
	}
	if err := d.RemovePod(context.Background(), st.ID, true); err != nil {
		t.Fatalf("missing pod: %v", err)
	}
	var removes int
	for _, l := range f.log {
		if strings.HasPrefix(l, "DELETE /containers/") {
			removes++
		}
	}
	if removes != 4 {
		t.Fatalf("want 4 container removals, log %v", f.log)
	}
}

func TestRunOneShot(t *testing.T) {
	f, d := newFake(t)
	spec := podSpec()
	spec.InitContainers, spec.Containers = nil, nil
	st, err := d.CreatePod(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	f.exitCodes["r_default_web-0_job"] = 7
	code, err := d.RunOneShot(context.Background(), st.ID, runtime.ContainerSpec{Name: "job", Image: "busybox:2"})
	if err != nil || code != 7 {
		t.Fatalf("code %d err %v", code, err)
	}
	if f.find("r_default_web-0_job") == nil || !f.images["busybox:2"] {
		t.Fatal("one-shot container must stay for its logs, and its image be pulled")
	}
	if code, err := d.RunOneShot(context.Background(), st.ID, runtime.ContainerSpec{Name: "job", Image: "busybox:2"}); err != nil || code != 7 {
		t.Fatalf("second run: code %d err %v", code, err)
	}
	if err := d.RemovePod(context.Background(), st.ID, true); err != nil || f.find("r_default_web-0_job") != nil {
		t.Fatalf("removing the pod must remove its one-shot containers: %v", err)
	}
}

func TestPodState(t *testing.T) {
	run := containerState{Status: "running", Running: true}
	for _, c := range []struct {
		pause containerState
		cs    []runtime.ContainerStatus
		want  string
	}{
		{containerState{Status: "created"}, nil, "Created"},
		{containerState{Status: "exited"}, nil, "Exited"},
		{run, nil, "Running"},
		{run, []runtime.ContainerStatus{{Init: true, State: "exited"}, {State: "running"}}, "Running"},
		{run, []runtime.ContainerStatus{{Init: true, State: "exited", ExitCode: 1}, {State: "created"}}, "Degraded"},
		{run, []runtime.ContainerStatus{{State: "running"}, {State: "exited"}}, "Degraded"},
	} {
		if got := podState(c.pause, c.cs); got != c.want {
			t.Errorf("podState(%+v) = %s, want %s", c, got, c.want)
		}
	}
}

func TestSeccompOpt(t *testing.T) {
	if o, _ := seccompOpt("unconfined", nil); o != "seccomp=unconfined" {
		t.Fatal(o)
	}
	o, err := seccompOpt("/p.json", func(string) ([]byte, error) { return []byte(`{"defaultAction":"SCMP_ACT_ALLOW"}`), nil })
	if err != nil || o != `seccomp={"defaultAction":"SCMP_ACT_ALLOW"}` {
		t.Fatalf("%s %v", o, err)
	}
	if _, err := seccompOpt("/missing", func(string) ([]byte, error) { return nil, os.ErrNotExist }); err == nil {
		t.Fatal("missing profile must fail")
	}
}

func TestHealthcheckMapping(t *testing.T) {
	plain := &runtime.HealthCheck{Test: []string{"CMD", "true"}, Interval: time.Second, Retries: 2}
	if h, init := healthcheck(plain); init || h.Retries != 2 || h.Test[1] != "true" {
		t.Fatalf("no OnFailure: %+v init=%v", h, init)
	}
	ctrl := &runtime.HealthCheck{Test: []string{"CMD", "/kc-ctrl", "-healthcheck", "-admin-addr", ":19090"}, Interval: 10 * time.Second,
		Timeout: 3 * time.Second, StartPeriod: 5 * time.Second, Retries: 3, OnFailure: "restart"}
	h, init := healthcheck(ctrl)
	want := "CMD /kc-ctrl -healthcheck -admin-addr :19090 -liveness-retries 3 -liveness-interval 10s -liveness-timeout 3s -liveness-start-period 5s"
	if !init || strings.Join(h.Test, " ") != want || h.Retries != 1 || h.Timeout < 39*time.Second {
		t.Fatalf("kc-ctrl: %+v", h)
	}
}

// runScript runs a liveness script with `kill -TERM 1` replaced by a
// marker, so the test never signals a real PID 1.
func runScript(t *testing.T, script string) (string, int) {
	t.Helper()
	if !strings.Contains(script, "kill -TERM 1") {
		t.Fatal("script has no kill")
	}
	script = strings.ReplaceAll(script, "kill -TERM 1", "echo KILLED")
	cmd := exec.CommandContext(context.Background(), "/bin/sh", "-c", script) //nolint:gosec // test script
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return string(out), ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), 0
}

func TestLivenessScript(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Fatal("sh is required")
	}
	dir := t.TempDir()
	count := filepath.Join(dir, "n")
	// Fails twice, then succeeds: within 3 retries, no restart.
	flaky := "n=$(cat " + count + " 2>/dev/null || echo 0); n=$((n+1)); echo $n > " + count + "; [ $n -ge 3 ]"
	out, code := runScript(t, livenessScript([]string{"CMD-SHELL", flaky}, 3, time.Millisecond, time.Second, 0))
	if code != 0 || strings.Contains(out, "KILLED") {
		t.Fatalf("flaky probe: code %d out %q", code, out)
	}
	// Always failing exec-form probe past the start period: restart.
	out, code = runScript(t, livenessScript([]string{"CMD", "false"}, 2, time.Millisecond, time.Second, 0))
	if code != 1 || !strings.Contains(out, "KILLED") || !strings.Contains(out, "failed 2 times") {
		t.Fatalf("failing probe: code %d out %q", code, out)
	}
	// Quoting survives arguments with spaces and quotes.
	out, code = runScript(t, livenessScript([]string{"CMD", "sh", "-c", "[ \"$0\" = \"a b'c\" ]", "a b'c"}, 1, time.Millisecond, time.Second, 0))
	if code != 0 {
		t.Fatalf("quoted args: code %d out %q", code, out)
	}
}
