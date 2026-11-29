package podman

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kube-compose/kube-compose/internal/runtime"
)

// Driver implements runtime.Driver on Podman.
type Driver struct {
	c      *Client
	logger *slog.Logger
	// bindWait is how long creates wait for a stale bind source.
	bindWait time.Duration

	mu   sync.Mutex
	info *HostInfo
}

var _ runtime.Driver = (*Driver)(nil)

// Options configure a Driver.
type Options struct {
	// Socket is the libpod API socket; empty uses DiscoverSocket.
	Socket string
	Logger *slog.Logger
}

// New returns a Podman driver.
func New(opts Options) (*Driver, error) {
	sock := opts.Socket
	if sock == "" {
		s, err := DiscoverSocket()
		if err != nil {
			return nil, err
		}
		sock = s
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Driver{c: NewClient(sock), logger: opts.Logger, bindWait: defaultBindWait}, nil
}

// Name returns "podman".
func (d *Driver) Name() string { return "podman" }

// Client exposes the underlying API client.
func (d *Driver) Client() *Client { return d.c }

// Ping checks that the API socket answers.
func (d *Driver) Ping(ctx context.Context) error {
	return d.c.do(ctx, http.MethodGet, "/_ping", nil, nil, nil)
}

// ---- Networks ----

// EnsureNetwork creates the bridge network if absent. An existing network
// must carry ownership labels; it is returned unchanged.
func (d *Driver) EnsureNetwork(ctx context.Context, spec runtime.NetworkSpec) (runtime.NetworkInfo, error) {
	if err := runtime.ValidateLabels(spec.Labels); err != nil {
		return runtime.NetworkInfo{}, fmt.Errorf("network %s: %w", spec.Name, err)
	}
	var cur network
	err := d.c.do(ctx, http.MethodGet, "/networks/"+url.PathEscape(spec.Name)+"/json", nil, nil, &cur)
	switch {
	case err == nil:
		if !runtime.Owned(cur.Labels, "") {
			return runtime.NetworkInfo{}, fmt.Errorf("network %s: %w", spec.Name, runtime.ErrNotOwned)
		}
		return networkInfo(&cur), nil
	case !errors.Is(err, runtime.ErrNotFound):
		return runtime.NetworkInfo{}, err
	}
	req := network{Name: spec.Name, Driver: "bridge", Internal: spec.Internal, DNSEnabled: false, Labels: spec.Labels}
	if spec.Subnet != "" {
		sn := subnet{Subnet: spec.Subnet, Gateway: spec.Gateway}
		if spec.IPRange != "" {
			start, end, ok := strings.Cut(spec.IPRange, "-")
			if !ok {
				return runtime.NetworkInfo{}, fmt.Errorf("network %s: IPRange %q must be start-end", spec.Name, spec.IPRange)
			}
			sn.LeaseRange = &leaseRange{StartIP: start, EndIP: end}
		}
		req.Subnets = []subnet{sn}
	}
	for _, r := range spec.Routes {
		req.Routes = append(req.Routes, route(r))
	}
	var created network
	if err := d.c.do(ctx, http.MethodPost, "/networks/create", nil, req, &created); err != nil {
		return runtime.NetworkInfo{}, err
	}
	return networkInfo(&created), nil
}

func networkInfo(n *network) runtime.NetworkInfo {
	info := runtime.NetworkInfo{ID: n.ID, Name: n.Name, Labels: n.Labels}
	if len(n.Subnets) > 0 {
		info.Subnet, info.Gateway = n.Subnets[0].Subnet, n.Subnets[0].Gateway
	}
	return info
}

// InspectNetwork returns a network's routes along with its info.
func (d *Driver) InspectNetwork(ctx context.Context, name string) (runtime.NetworkInfo, []runtime.Route, error) {
	var n network
	if err := d.c.do(ctx, http.MethodGet, "/networks/"+url.PathEscape(name)+"/json", nil, nil, &n); err != nil {
		return runtime.NetworkInfo{}, nil, err
	}
	routes := make([]runtime.Route, 0, len(n.Routes))
	for _, r := range n.Routes {
		routes = append(routes, runtime.Route(r))
	}
	return networkInfo(&n), routes, nil
}

// ListNetworks returns the owned networks of release ("" for all).
func (d *Driver) ListNetworks(ctx context.Context, release string) ([]runtime.NetworkInfo, error) {
	var nets []network
	if err := d.c.do(ctx, http.MethodGet, "/networks/json", releaseFilter(release), nil, &nets); err != nil {
		return nil, err
	}
	var out []runtime.NetworkInfo
	for i := range nets {
		if runtime.Owned(nets[i].Labels, release) {
			out = append(out, networkInfo(&nets[i]))
		}
	}
	return out, nil
}

// RemoveNetwork deletes an owned network. A missing network is not an error.
func (d *Driver) RemoveNetwork(ctx context.Context, name string) error {
	var cur network
	err := d.c.do(ctx, http.MethodGet, "/networks/"+url.PathEscape(name)+"/json", nil, nil, &cur)
	if errors.Is(err, runtime.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	if !runtime.Owned(cur.Labels, "") {
		return fmt.Errorf("network %s: %w", name, runtime.ErrNotOwned)
	}
	err = d.c.do(ctx, http.MethodDelete, "/networks/"+url.PathEscape(name), nil, nil, nil)
	if errors.Is(err, runtime.ErrNotFound) {
		return nil
	}
	return err
}

// ---- Volumes ----

// EnsureVolume creates a labeled named volume if absent.
func (d *Driver) EnsureVolume(ctx context.Context, spec runtime.VolumeSpec) error {
	if err := runtime.ValidateLabels(spec.Labels); err != nil {
		return fmt.Errorf("volume %s: %w", spec.Name, err)
	}
	var cur volumeInspect
	err := d.c.do(ctx, http.MethodGet, "/volumes/"+url.PathEscape(spec.Name)+"/json", nil, nil, &cur)
	switch {
	case err == nil:
		if !runtime.Owned(cur.Labels, "") {
			return fmt.Errorf("volume %s: %w", spec.Name, runtime.ErrNotOwned)
		}
		return nil
	case !errors.Is(err, runtime.ErrNotFound):
		return err
	}
	req := volumeCreateRequest{Name: spec.Name, Labels: spec.Labels}
	if strings.EqualFold(spec.Medium, "Memory") {
		req.Options = map[string]string{"type": "tmpfs", "device": "tmpfs"}
		if spec.SizeBytes > 0 {
			req.Options["o"] = "size=" + strconv.FormatInt(spec.SizeBytes, 10)
		}
	}
	return d.c.do(ctx, http.MethodPost, "/volumes/create", nil, req, nil)
}

// ListVolumes returns the names of owned volumes of release ("" for all).
func (d *Driver) ListVolumes(ctx context.Context, release string) ([]string, error) {
	var vols []volumeInspect
	if err := d.c.do(ctx, http.MethodGet, "/volumes/json", releaseFilter(release), nil, &vols); err != nil {
		return nil, err
	}
	var out []string
	for _, v := range vols {
		if runtime.Owned(v.Labels, release) {
			out = append(out, v.Name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// VolumeLabels returns the labels of a volume.
func (d *Driver) VolumeLabels(ctx context.Context, name string) (map[string]string, error) {
	var v volumeInspect
	if err := d.c.do(ctx, http.MethodGet, "/volumes/"+url.PathEscape(name)+"/json", nil, nil, &v); err != nil {
		return nil, err
	}
	return v.Labels, nil
}

// RemoveVolume deletes an owned volume. A missing volume is not an error.
func (d *Driver) RemoveVolume(ctx context.Context, name string) error {
	labels, err := d.VolumeLabels(ctx, name)
	if errors.Is(err, runtime.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	if !runtime.Owned(labels, "") {
		return fmt.Errorf("volume %s: %w", name, runtime.ErrNotOwned)
	}
	err = d.c.do(ctx, http.MethodDelete, "/volumes/"+url.PathEscape(name), nil, nil, nil)
	if errors.Is(err, runtime.ErrNotFound) {
		return nil
	}
	return err
}

func releaseFilter(release string) url.Values {
	f := []string{runtime.LabelManaged + "=true"}
	if release != "" {
		f = append(f, runtime.LabelRelease+"="+release)
	}
	return labelFilters(f...)
}

// ---- Images ----

// EnsureImage pulls ref according to policy ("Always", "IfNotPresent",
// "Never"; empty means IfNotPresent).
func (d *Driver) EnsureImage(ctx context.Context, ref, policy string) error {
	present, err := d.c.exists(ctx, "/images/"+url.PathEscape(ref)+"/exists")
	if err != nil {
		return err
	}
	switch policy {
	case "Never":
		if !present {
			return fmt.Errorf("image %s is not present and imagePullPolicy is Never", ref)
		}
		return nil
	case "Always":
	default:
		if present {
			return nil
		}
	}
	if strings.HasPrefix(ref, "localhost/") {
		if present {
			return nil
		}
		return fmt.Errorf("image %s is not present locally", ref)
	}
	d.logger.Info("pulling image", "image", ref)
	resp, err := d.c.openStream(ctx, http.MethodPost, "/images/pull", url.Values{"reference": {ref}, "quiet": {"true"}}, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(resp.Body)
	for {
		var m struct {
			Error string `json:"error"`
		}
		if err := dec.Decode(&m); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("pull %s: %w", ref, err)
		}
		if m.Error != "" {
			return fmt.Errorf("pull %s: %s", ref, m.Error)
		}
	}
}

// ---- Pods ----

// CreatePod creates a Pod with its infra container, initContainers and
// main containers, all in the created state. Images are pulled first.
// Named volumes referenced by mounts must already exist (EnsureVolume),
// so the runtime never creates unlabeled volumes implicitly.
func (d *Driver) CreatePod(ctx context.Context, spec runtime.PodSpec) (runtime.PodStatus, error) {
	if err := runtime.ValidateLabels(spec.Labels); err != nil {
		return runtime.PodStatus{}, fmt.Errorf("pod %s: %w", spec.Name, err)
	}
	if spec.Name == "" {
		return runtime.PodStatus{}, errors.New("pod name is required")
	}
	pulled := map[string]bool{}
	caps := d.cachedInfo()
	for _, c := range append(append([]runtime.ContainerSpec{}, spec.InitContainers...), spec.Containers...) {
		if err := d.checkVolumes(ctx, c.Mounts); err != nil {
			return runtime.PodStatus{}, fmt.Errorf("pod %s container %s: %w", spec.Name, c.Name, err)
		}
		if (c.Resources.CPUQuota > 0 && !caps.HasController("cpu")) || (c.Resources.MemoryLimit > 0 && !caps.HasController("memory")) {
			d.logger.Warn("cgroup controller not delegated to this user; resource limit dropped",
				"pod", spec.Name, "container", c.Name, "controllers", caps.CgroupControllers)
		}
		if pulled[c.Image] {
			continue
		}
		if err := d.EnsureImage(ctx, c.Image, c.PullPolicy); err != nil {
			return runtime.PodStatus{}, err
		}
		pulled[c.Image] = true
	}

	var created idResponse
	if err := d.c.do(ctx, http.MethodPost, "/pods/create", nil, podRequest(&spec), &created); err != nil {
		return runtime.PodStatus{}, err
	}
	cleanup := func(err error) (runtime.PodStatus, error) {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = d.c.do(rctx, http.MethodDelete, "/pods/"+created.ID, url.Values{"force": {"true"}}, nil, nil)
		return runtime.PodStatus{}, err
	}
	for i := range spec.InitContainers {
		c := &spec.InitContainers[i]
		req := containerRequest(&spec, c, created.ID, caps)
		req.Labels[runtime.LabelInit] = strconv.Itoa(i)
		req.RestartPolicy = "no"
		if err := d.createContainer(ctx, req, nil); err != nil {
			return cleanup(fmt.Errorf("create init container %s: %w", c.Name, err))
		}
	}
	for i := range spec.Containers {
		c := &spec.Containers[i]
		if err := d.createContainer(ctx, containerRequest(&spec, c, created.ID, caps), nil); err != nil {
			return cleanup(fmt.Errorf("create container %s: %w", c.Name, err))
		}
	}
	return d.podStatus(ctx, created.ID)
}

func (d *Driver) checkVolumes(ctx context.Context, mounts []runtime.Mount) error {
	for _, m := range mounts {
		if m.Type != runtime.MountVolume {
			continue
		}
		labels, err := d.VolumeLabels(ctx, m.Source)
		if errors.Is(err, runtime.ErrNotFound) {
			return fmt.Errorf("volume %s does not exist (call EnsureVolume first)", m.Source)
		} else if err != nil {
			return err
		}
		if !runtime.Owned(labels, "") {
			return fmt.Errorf("volume %s: %w", m.Source, runtime.ErrNotOwned)
		}
	}
	return nil
}

// inspectOwnedPod inspects a pod and verifies ownership labels.
func (d *Driver) inspectOwnedPod(ctx context.Context, podID string) (*podInspect, error) {
	var p podInspect
	if err := d.c.do(ctx, http.MethodGet, "/pods/"+url.PathEscape(podID)+"/json", nil, nil, &p); err != nil {
		return nil, err
	}
	if !runtime.Owned(p.Labels, "") {
		return nil, fmt.Errorf("pod %s: %w", podID, runtime.ErrNotOwned)
	}
	return &p, nil
}

// podContainers returns the non-infra containers of a pod: init
// containers sorted by index, then main containers sorted by name.
func (d *Driver) podContainers(ctx context.Context, p *podInspect) (inits, mains []*containerInspect, err error) {
	for _, pc := range p.Containers {
		if pc.ID == p.InfraContainerID {
			continue
		}
		ci, err := d.inspectContainer(ctx, pc.ID)
		if err != nil {
			if errors.Is(err, runtime.ErrNotFound) {
				continue
			}
			return nil, nil, err
		}
		if _, ok := ci.Config.Labels[runtime.LabelInit]; ok {
			inits = append(inits, ci)
		} else {
			mains = append(mains, ci)
		}
	}
	sort.Slice(inits, func(i, j int) bool { return initIndex(inits[i]) < initIndex(inits[j]) })
	sort.Slice(mains, func(i, j int) bool { return mains[i].Name < mains[j].Name })
	return inits, mains, nil
}

func initIndex(c *containerInspect) int {
	n, _ := strconv.Atoi(c.Config.Labels[runtime.LabelInit])
	return n
}

func (d *Driver) inspectContainer(ctx context.Context, id string) (*containerInspect, error) {
	var ci containerInspect
	if err := d.c.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil, nil, &ci); err != nil {
		return nil, err
	}
	return &ci, nil
}

func (d *Driver) startContainer(ctx context.Context, id string) error {
	return d.c.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/start", nil, nil, nil)
}

// InitError reports a failed initContainer.
type InitError struct {
	Pod, Container string
	ExitCode       int
	Logs           string
}

func (e *InitError) Error() string {
	msg := fmt.Sprintf("pod %s: initContainer %s exited with code %d", e.Pod, e.Container, e.ExitCode)
	if e.Logs != "" {
		msg += ":\n" + e.Logs
	}
	return msg
}

// StartPod starts the infra container, runs every initContainer to
// completion in order (each must exit 0), then starts the main
// containers. If main containers are already running, initContainers are
// not re-run.
func (d *Driver) StartPod(ctx context.Context, podID string) error {
	p, err := d.inspectOwnedPod(ctx, podID)
	if err != nil {
		return err
	}
	inits, mains, err := d.podContainers(ctx, p)
	if err != nil {
		return err
	}
	running := false
	for _, m := range mains {
		running = running || m.State.Running
	}
	if p.InfraContainerID != "" {
		if err := d.startContainer(ctx, p.InfraContainerID); err != nil {
			return fmt.Errorf("pod %s: start infra: %w", p.Name, err)
		}
	}
	if !running {
		for _, ic := range inits {
			code, err := d.runToCompletion(ctx, ic.ID)
			if err != nil {
				return fmt.Errorf("pod %s: initContainer %s: %w", p.Name, ic.Config.Labels[runtime.LabelContainer], err)
			}
			if code != 0 {
				return &InitError{Pod: p.Name, Container: ic.Config.Labels[runtime.LabelContainer], ExitCode: code,
					Logs: d.tailLogs(ctx, ic.ID, 20)}
			}
		}
	}
	for _, m := range mains {
		if m.State.Running {
			continue
		}
		if err := d.startContainer(ctx, m.ID); err != nil {
			return fmt.Errorf("pod %s: start %s: %w", p.Name, m.Config.Labels[runtime.LabelContainer], err)
		}
	}
	return nil
}

// runToCompletion starts a container and waits for it to exit. If ctx is
// cancelled the container is stopped.
func (d *Driver) runToCompletion(ctx context.Context, id string) (int, error) {
	if err := d.startContainer(ctx, id); err != nil {
		return -1, err
	}
	code, err := d.wait(ctx, id)
	if err != nil && ctx.Err() != nil {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = d.c.do(sctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/stop", url.Values{"t": {"5"}}, nil, nil)
		return -1, ctx.Err()
	}
	return code, err
}

func (d *Driver) wait(ctx context.Context, id string) (int, error) {
	resp, err := d.c.openStream(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/wait",
		url.Values{"condition": {"exited", "stopped"}}, nil)
	if err != nil {
		return -1, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if err != nil {
		return -1, err
	}
	// The wait result can race the exit code being recorded; inspect is
	// authoritative.
	ci, err := d.inspectContainer(ctx, id)
	if err != nil {
		n, perr := strconv.Atoi(strings.TrimSpace(string(b)))
		if perr != nil {
			return -1, err
		}
		return n, nil
	}
	return ci.State.ExitCode, nil
}

func (d *Driver) tailLogs(ctx context.Context, id string, n int) string {
	var b strings.Builder
	lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	_ = d.containerLogs(lctx, id, runtime.LogOpts{Tail: n}, &b)
	return strings.TrimRight(b.String(), "\n")
}

// StopPod stops every container of an owned pod.
func (d *Driver) StopPod(ctx context.Context, podID string, graceSeconds int) error {
	p, err := d.inspectOwnedPod(ctx, podID)
	if err != nil {
		return err
	}
	if graceSeconds < 0 {
		graceSeconds = 0
	}
	q := url.Values{"t": {strconv.Itoa(graceSeconds)}}
	if err := d.c.do(ctx, http.MethodPost, "/pods/"+url.PathEscape(podID)+"/stop", q, nil, nil); err != nil {
		return err
	}
	if p.InfraContainerID == "" {
		return nil
	}
	// Podman leaves the infra container running when every other
	// container has already exited, as in a finished Job's pod.
	err = d.c.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(p.InfraContainerID)+"/stop", q, nil, nil)
	if errors.Is(err, runtime.ErrNotFound) {
		return nil
	}
	return err
}

// RemovePod removes an owned pod and its containers. A missing pod is not
// an error.
func (d *Driver) RemovePod(ctx context.Context, podID string, force bool) error {
	_, err := d.inspectOwnedPod(ctx, podID)
	if errors.Is(err, runtime.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	err = d.c.do(ctx, http.MethodDelete, "/pods/"+url.PathEscape(podID), url.Values{"force": {strconv.FormatBool(force)}}, nil, nil)
	if errors.Is(err, runtime.ErrNotFound) {
		return nil
	}
	return err
}

// ListPods returns the owned pods of release ("" for every release),
// sorted by name.
func (d *Driver) ListPods(ctx context.Context, release string) ([]runtime.PodStatus, error) {
	var list []podListEntry
	if err := d.c.do(ctx, http.MethodGet, "/pods/json", releaseFilter(release), nil, &list); err != nil {
		return nil, err
	}
	var out []runtime.PodStatus
	for _, e := range list {
		if !runtime.Owned(e.Labels, release) {
			continue
		}
		st, err := d.podStatus(ctx, e.ID)
		if errors.Is(err, runtime.ErrNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// InspectPod returns the status of one owned pod.
func (d *Driver) InspectPod(ctx context.Context, podID string) (runtime.PodStatus, error) {
	if _, err := d.inspectOwnedPod(ctx, podID); err != nil {
		return runtime.PodStatus{}, err
	}
	return d.podStatus(ctx, podID)
}

func (d *Driver) podStatus(ctx context.Context, podID string) (runtime.PodStatus, error) {
	var p podInspect
	if err := d.c.do(ctx, http.MethodGet, "/pods/"+url.PathEscape(podID)+"/json", nil, nil, &p); err != nil {
		return runtime.PodStatus{}, err
	}
	st := runtime.PodStatus{ID: p.ID, Name: p.Name, State: p.State, Labels: p.Labels, CreatedAt: p.Created}
	if p.InfraContainerID != "" {
		infra, err := d.inspectContainer(ctx, p.InfraContainerID)
		if err != nil && !errors.Is(err, runtime.ErrNotFound) {
			return st, err
		}
		if infra != nil {
			names := make([]string, 0, len(infra.NetworkSettings.Networks))
			for n := range infra.NetworkSettings.Networks {
				names = append(names, n)
			}
			sort.Strings(names)
			for _, n := range names {
				if ip := infra.NetworkSettings.Networks[n].IPAddress; ip != "" {
					st.IP = ip
					break
				}
			}
		}
	}
	inits, mains, err := d.podContainers(ctx, &p)
	if err != nil {
		return st, err
	}
	for _, c := range append(inits, mains...) {
		cs := runtime.ContainerStatus{
			ID: c.ID, Name: c.Config.Labels[runtime.LabelContainer], State: c.State.Status, ExitCode: c.State.ExitCode,
			StartedAt: c.State.StartedAt, FinishedAt: c.State.FinishedAt,
		}
		if cs.Name == "" {
			cs.Name = c.Name
		}
		if _, ok := c.Config.Labels[runtime.LabelInit]; ok {
			cs.Init = true
		}
		if c.State.Health != nil {
			cs.Health = c.State.Health.Status
		}
		st.Containers = append(st.Containers, cs)
	}
	st.State = normalizePodState(st.State, st.Containers)
	return st, nil
}

// normalizePodState maps Podman's "Degraded" (some containers not
// running) to "Running" when only completed initContainers are stopped:
// that is a healthy running Pod in Kubernetes terms.
func normalizePodState(state string, cs []runtime.ContainerStatus) string {
	if !strings.EqualFold(state, "degraded") {
		return state
	}
	mains := 0
	for _, c := range cs {
		switch {
		case c.Init && c.State == "exited" && c.ExitCode == 0:
		case !c.Init && c.State == "running":
			mains++
		default:
			return state
		}
	}
	if mains == 0 {
		return state
	}
	return "Running"
}

// ---- One-shot containers ----

// RunOneShot creates a container in an owned pod and runs it to
// completion, returning its exit code. The exited container stays in the
// pod, so its logs remain readable until the pod is removed or the
// container runs again. It inherits the pod's ownership labels. On
// failure the last log lines are logged.
func (d *Driver) RunOneShot(ctx context.Context, podID string, spec runtime.ContainerSpec) (int, error) {
	p, err := d.inspectOwnedPod(ctx, podID)
	if err != nil {
		return -1, err
	}
	if err := d.EnsureImage(ctx, spec.Image, spec.PullPolicy); err != nil {
		return -1, err
	}
	if err := d.checkVolumes(ctx, spec.Mounts); err != nil {
		return -1, err
	}
	pod := runtime.PodSpec{Name: p.Name, Labels: p.Labels}
	req := containerRequest(&pod, &spec, p.ID, d.cachedInfo())
	req.RestartPolicy = "no"
	// Replace a leftover container from an interrupted run.
	if ci, err := d.inspectContainer(ctx, req.Name); err == nil {
		if !runtime.Owned(ci.Config.Labels, "") {
			return -1, fmt.Errorf("container %s: %w", req.Name, runtime.ErrNotOwned)
		}
		if err := d.removeContainer(ctx, ci.ID); err != nil {
			return -1, err
		}
	}
	var created idResponse
	if err := d.createContainer(ctx, req, &created); err != nil {
		return -1, err
	}
	code, err := d.runToCompletion(ctx, created.ID)
	if err == nil && code != 0 {
		d.logger.Warn("one-shot container failed", "pod", p.Name, "container", spec.Name, "exitCode", code,
			"logs", d.tailLogs(ctx, created.ID, 20))
	}
	return code, err
}

func (d *Driver) removeContainer(ctx context.Context, id string) error {
	err := d.c.do(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id), url.Values{"force": {"true"}}, nil, nil)
	if errors.Is(err, runtime.ErrNotFound) {
		return nil
	}
	return err
}

// ---- Logs & exec ----

// findContainer resolves a Kubernetes container name inside an owned pod.
// An empty name selects the only (or first) main container.
func (d *Driver) findContainer(ctx context.Context, podID, name string) (*containerInspect, error) {
	p, err := d.inspectOwnedPod(ctx, podID)
	if err != nil {
		return nil, err
	}
	inits, mains, err := d.podContainers(ctx, p)
	if err != nil {
		return nil, err
	}
	if name == "" {
		if len(mains) == 0 {
			return nil, fmt.Errorf("pod %s has no containers", p.Name)
		}
		return mains[0], nil
	}
	for _, c := range append(mains, inits...) {
		if c.Config.Labels[runtime.LabelContainer] == name {
			return c, nil
		}
	}
	return nil, fmt.Errorf("pod %s has no container %q: %w", p.Name, name, runtime.ErrNotFound)
}

// StreamLogs copies a container's stdout and stderr to out.
func (d *Driver) StreamLogs(ctx context.Context, podID, container string, opts runtime.LogOpts, out io.Writer) error {
	c, err := d.findContainer(ctx, podID, container)
	if err != nil {
		return err
	}
	return d.containerLogs(ctx, c.ID, opts, out)
}

func (d *Driver) containerLogs(ctx context.Context, id string, opts runtime.LogOpts, out io.Writer) error {
	q := url.Values{"stdout": {"true"}, "stderr": {"true"}}
	if opts.Follow {
		q.Set("follow", "true")
	}
	if opts.Timestamps {
		q.Set("timestamps", "true")
	}
	if !opts.Since.IsZero() {
		q.Set("since", strconv.FormatInt(opts.Since.Unix(), 10))
	}
	if opts.Tail >= 0 && (opts.Tail > 0 || opts.Follow || !opts.Since.IsZero()) {
		q.Set("tail", strconv.Itoa(opts.Tail))
	}
	resp, err := d.c.openStream(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/logs", q, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	err = demux(resp.Body, out, out)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// Exec runs cmd in a running container and returns its exit code.
func (d *Driver) Exec(ctx context.Context, podID, container string, cmd []string, opts runtime.ExecOpts) (int, error) {
	c, err := d.findContainer(ctx, podID, container)
	if err != nil {
		return -1, err
	}
	return d.c.exec(ctx, c.ID, cmd, opts)
}

// ---- Capabilities ----

// HostInfo is the subset of `podman info` the driver uses.
type HostInfo struct {
	Version           string
	Rootless          bool
	CgroupV2          bool
	CgroupControllers []string
	NetworkBackend    string
	NetavarkVersion   string
	Pasta             string
	SELinuxEnabled    bool
	OS                string
}

// HasController reports whether a cgroup controller is available.
func (h *HostInfo) HasController(name string) bool {
	if h == nil || h.CgroupControllers == nil {
		return true
	}
	for _, c := range h.CgroupControllers {
		if c == name {
			return true
		}
	}
	return false
}

// Info queries and caches host information.
func (d *Driver) Info(ctx context.Context) (*HostInfo, error) {
	var r infoResponse
	if err := d.c.do(ctx, http.MethodGet, "/info", nil, nil, &r); err != nil {
		return nil, err
	}
	h := &HostInfo{
		Version:           r.Version.Version,
		Rootless:          r.Host.Security.Rootless,
		CgroupV2:          r.Host.CgroupsVersion == "v2",
		CgroupControllers: r.Host.CgroupControllers,
		NetworkBackend:    r.Host.NetworkBackend,
		NetavarkVersion:   strings.TrimSpace(strings.TrimPrefix(r.Host.NetworkInfo.Version, "netavark")),
		Pasta:             r.Host.Pasta.Executable,
		SELinuxEnabled:    r.Host.Security.SELinuxEnabled,
		OS:                r.Host.OS,
	}
	d.mu.Lock()
	d.info = h
	d.mu.Unlock()
	return h, nil
}

func (d *Driver) cachedInfo() *HostInfo {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.info
}

// UsedSubnets returns the subnets of every network on the host, owned or
// not, so new project networks avoid collisions.
func (d *Driver) UsedSubnets(ctx context.Context) ([]netip.Prefix, error) {
	var nets []network
	if err := d.c.do(ctx, http.MethodGet, "/networks/json", nil, nil, &nets); err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, n := range nets {
		for _, s := range n.Subnets {
			if p, err := netip.ParsePrefix(s.Subnet); err == nil {
				out = append(out, p)
			}
		}
	}
	return out, nil
}

// ImagePresent reports whether ref is in the local image store.
func (d *Driver) ImagePresent(ctx context.Context, ref string) (bool, error) {
	return d.c.exists(ctx, "/images/"+url.PathEscape(ref)+"/exists")
}
