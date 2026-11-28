package docker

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
	"github.com/kube-compose/kube-compose/internal/runtime/engineapi"
)

// Driver implements runtime.Driver on Docker.
type Driver struct {
	c          *Client
	logger     *slog.Logger
	pauseImage string

	mu   sync.Mutex
	info *HostInfo
}

var _ runtime.Driver = (*Driver)(nil)

// Options configure a Driver.
type Options struct {
	// Socket is the Engine API socket; empty uses DiscoverSocket.
	Socket string
	// PauseImage is the Pod infra image; empty uses DefaultPauseImage.
	PauseImage string
	Logger     *slog.Logger
}

// New returns a Docker driver.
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
	if opts.PauseImage == "" {
		opts.PauseImage = DefaultPauseImage
	}
	return &Driver{c: NewClient(sock), logger: opts.Logger, pauseImage: opts.PauseImage}, nil
}

// Name returns "docker".
func (d *Driver) Name() string { return "docker" }

// Client exposes the underlying API client.
func (d *Driver) Client() *Client { return d.c }

// Ping checks that the API socket answers.
func (d *Driver) Ping(ctx context.Context) error {
	return d.c.Do(ctx, http.MethodGet, "/_ping", nil, nil, nil)
}

func releaseFilter(release string, extra ...string) url.Values {
	f := []string{runtime.LabelManaged + "=true"}
	if release != "" {
		f = append(f, runtime.LabelRelease+"="+release)
	}
	return engineapi.LabelFilters(append(f, extra...)...)
}

// ---- Networks ----

// EnsureNetwork creates the bridge network if absent. An existing network
// must carry ownership labels; it is returned unchanged. Docker networks
// cannot carry static routes, so a spec with Routes is rejected (use the
// secondary-IP Service mode).
func (d *Driver) EnsureNetwork(ctx context.Context, spec runtime.NetworkSpec) (runtime.NetworkInfo, error) {
	if err := runtime.ValidateLabels(spec.Labels); err != nil {
		return runtime.NetworkInfo{}, fmt.Errorf("network %s: %w", spec.Name, err)
	}
	cur, err := d.inspectNetwork(ctx, spec.Name)
	switch {
	case err == nil:
		if !runtime.Owned(cur.Labels, "") {
			return runtime.NetworkInfo{}, fmt.Errorf("network %s: %w", spec.Name, runtime.ErrNotOwned)
		}
		return networkInfo(cur), nil
	case !errors.Is(err, runtime.ErrNotFound):
		return runtime.NetworkInfo{}, err
	}
	if len(spec.Routes) > 0 {
		return runtime.NetworkInfo{}, fmt.Errorf("network %s: docker networks do not support static routes", spec.Name)
	}
	req := networkCreateRequest{Name: spec.Name, Driver: "bridge", Internal: spec.Internal, Labels: spec.Labels,
		IPAM: ipam{Driver: "default"}}
	if spec.Subnet != "" {
		cfg := ipamConfig{Subnet: spec.Subnet, Gateway: spec.Gateway}
		if spec.IPRange != "" {
			if cfg.IPRange, err = leaseCIDR(spec.IPRange); err != nil {
				return runtime.NetworkInfo{}, fmt.Errorf("network %s: %w", spec.Name, err)
			}
		}
		req.IPAM.Config = []ipamConfig{cfg}
	}
	var created idResponse
	if err := d.c.Do(ctx, http.MethodPost, "/networks/create", nil, req, &created); err != nil {
		return runtime.NetworkInfo{}, err
	}
	n, err := d.inspectNetwork(ctx, created.ID)
	if err != nil {
		return runtime.NetworkInfo{}, err
	}
	return networkInfo(n), nil
}

func (d *Driver) inspectNetwork(ctx context.Context, name string) (*network, error) {
	var n network
	if err := d.c.Do(ctx, http.MethodGet, "/networks/"+url.PathEscape(name), nil, nil, &n); err != nil {
		return nil, err
	}
	// Docker resolves ID prefixes too; only an exact name or ID counts.
	if n.Name != name && n.ID != name {
		return nil, fmt.Errorf("network %s: %w", name, runtime.ErrNotFound)
	}
	return &n, nil
}

func networkInfo(n *network) runtime.NetworkInfo {
	info := runtime.NetworkInfo{ID: n.ID, Name: n.Name, Labels: n.Labels}
	if len(n.IPAM.Config) > 0 {
		info.Subnet, info.Gateway = n.IPAM.Config[0].Subnet, n.IPAM.Config[0].Gateway
	}
	return info
}

// InspectNetwork returns a network's info. Docker networks have no
// static routes.
func (d *Driver) InspectNetwork(ctx context.Context, name string) (runtime.NetworkInfo, []runtime.Route, error) {
	n, err := d.inspectNetwork(ctx, name)
	if err != nil {
		return runtime.NetworkInfo{}, nil, err
	}
	return networkInfo(n), nil, nil
}

// ListNetworks returns the owned networks of release ("" for all).
func (d *Driver) ListNetworks(ctx context.Context, release string) ([]runtime.NetworkInfo, error) {
	var nets []network
	if err := d.c.Do(ctx, http.MethodGet, "/networks", releaseFilter(release), nil, &nets); err != nil {
		return nil, err
	}
	var out []runtime.NetworkInfo
	for i := range nets {
		if runtime.Owned(nets[i].Labels, release) {
			out = append(out, networkInfo(&nets[i]))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// RemoveNetwork deletes an owned network. A missing network is not an error.
func (d *Driver) RemoveNetwork(ctx context.Context, name string) error {
	cur, err := d.inspectNetwork(ctx, name)
	if errors.Is(err, runtime.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	if !runtime.Owned(cur.Labels, "") {
		return fmt.Errorf("network %s: %w", name, runtime.ErrNotOwned)
	}
	err = d.c.Do(ctx, http.MethodDelete, "/networks/"+url.PathEscape(cur.ID), nil, nil, nil)
	if errors.Is(err, runtime.ErrNotFound) {
		return nil
	}
	return err
}

// UsedSubnets returns the subnets of every network on the host, owned or
// not, so new project networks avoid collisions.
func (d *Driver) UsedSubnets(ctx context.Context) ([]netip.Prefix, error) {
	var nets []network
	if err := d.c.Do(ctx, http.MethodGet, "/networks", nil, nil, &nets); err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, n := range nets {
		for _, c := range n.IPAM.Config {
			if p, err := netip.ParsePrefix(c.Subnet); err == nil {
				out = append(out, p)
			}
		}
	}
	return out, nil
}

// ---- Volumes ----

// EnsureVolume creates a labeled named volume if absent.
func (d *Driver) EnsureVolume(ctx context.Context, spec runtime.VolumeSpec) error {
	if err := runtime.ValidateLabels(spec.Labels); err != nil {
		return fmt.Errorf("volume %s: %w", spec.Name, err)
	}
	labels, err := d.VolumeLabels(ctx, spec.Name)
	switch {
	case err == nil:
		if !runtime.Owned(labels, "") {
			return fmt.Errorf("volume %s: %w", spec.Name, runtime.ErrNotOwned)
		}
		return nil
	case !errors.Is(err, runtime.ErrNotFound):
		return err
	}
	req := volumeCreateRequest{Name: spec.Name, Driver: "local", Labels: spec.Labels}
	if strings.EqualFold(spec.Medium, "Memory") {
		req.DriverOpts = map[string]string{"type": "tmpfs", "device": "tmpfs"}
		if spec.SizeBytes > 0 {
			req.DriverOpts["o"] = "size=" + strconv.FormatInt(spec.SizeBytes, 10)
		}
	}
	return d.c.Do(ctx, http.MethodPost, "/volumes/create", nil, req, nil)
}

// ListVolumes returns the names of owned volumes of release ("" for all).
func (d *Driver) ListVolumes(ctx context.Context, release string) ([]string, error) {
	var vl volumeList
	if err := d.c.Do(ctx, http.MethodGet, "/volumes", releaseFilter(release), nil, &vl); err != nil {
		return nil, err
	}
	var out []string
	for _, v := range vl.Volumes {
		if runtime.Owned(v.Labels, release) {
			out = append(out, v.Name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// VolumeLabels returns the labels of a volume.
func (d *Driver) VolumeLabels(ctx context.Context, name string) (map[string]string, error) {
	var v volume
	if err := d.c.Do(ctx, http.MethodGet, "/volumes/"+url.PathEscape(name), nil, nil, &v); err != nil {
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
	err = d.c.Do(ctx, http.MethodDelete, "/volumes/"+url.PathEscape(name), nil, nil, nil)
	if errors.Is(err, runtime.ErrNotFound) {
		return nil
	}
	return err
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

// ---- Images ----

// EnsureImage pulls ref according to policy ("Always", "IfNotPresent",
// "Never"; empty means IfNotPresent).
func (d *Driver) EnsureImage(ctx context.Context, ref, policy string) error {
	present, err := d.ImagePresent(ctx, ref)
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
	resp, err := d.c.OpenStream(ctx, http.MethodPost, "/images/create", url.Values{"fromImage": {ref}}, nil)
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

// ---- Containers ----

func (d *Driver) createContainer(ctx context.Context, req *containerCreateRequest) (string, error) {
	var created idResponse
	if err := d.c.Do(ctx, http.MethodPost, "/containers/create", url.Values{"name": {req.name}}, req, &created); err != nil {
		return "", err
	}
	for _, w := range created.Warnings {
		d.logger.Warn("docker", "container", req.name, "warning", w)
	}
	return created.ID, nil
}

func (d *Driver) inspectContainer(ctx context.Context, id string) (*containerInspect, error) {
	var ci containerInspect
	if err := d.c.Do(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil, nil, &ci); err != nil {
		return nil, err
	}
	ci.Name = strings.TrimPrefix(ci.Name, "/")
	return &ci, nil
}

func (d *Driver) startContainer(ctx context.Context, id string) error {
	return d.c.Do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/start", nil, nil, nil)
}

func (d *Driver) stopContainer(ctx context.Context, id string, grace int) error {
	err := d.c.Do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/stop", url.Values{"t": {strconv.Itoa(grace)}}, nil, nil)
	if errors.Is(err, runtime.ErrNotFound) {
		return nil
	}
	return err
}

// removeContainer force-removes a container and its anonymous volumes
// (image VOLUMEs), which Docker creates without ownership labels.
func (d *Driver) removeContainer(ctx context.Context, id string) error {
	err := d.c.Do(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id), url.Values{"force": {"true"}, "v": {"true"}}, nil, nil)
	if errors.Is(err, runtime.ErrNotFound) {
		return nil
	}
	return err
}

// ---- Pods ----

// pod is a pause container and its members.
type pod struct {
	pause *containerInspect
	inits []*containerInspect // by init index
	mains []*containerInspect // by name
}

func (p *pod) name() string { return p.pause.Name }

// inspectOwnedPod resolves a Pod by pause container ID or name and
// verifies it is an owned pause container.
func (d *Driver) inspectOwnedPod(ctx context.Context, podID string) (*containerInspect, error) {
	ci, err := d.inspectContainer(ctx, podID)
	if err != nil {
		return nil, err
	}
	if !runtime.Owned(ci.Config.Labels, "") {
		return nil, fmt.Errorf("pod %s: %w", podID, runtime.ErrNotOwned)
	}
	if ci.Config.Labels[LabelInfra] != "true" {
		return nil, fmt.Errorf("pod %s: container %s is not a pod infra container: %w", podID, ci.Name, runtime.ErrNotFound)
	}
	return ci, nil
}

// members returns a Pod's init containers sorted by index and main
// containers sorted by name.
func (d *Driver) members(ctx context.Context, pause *containerInspect) (*pod, error) {
	var list []containerListEntry
	q := engineapi.LabelFilters(LabelPodID + "=" + pause.ID)
	q.Set("all", "true")
	if err := d.c.Do(ctx, http.MethodGet, "/containers/json", q, nil, &list); err != nil {
		return nil, err
	}
	p := &pod{pause: pause}
	for _, e := range list {
		if e.ID == pause.ID || !runtime.Owned(e.Labels, "") {
			continue
		}
		ci, err := d.inspectContainer(ctx, e.ID)
		if errors.Is(err, runtime.ErrNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		if _, ok := ci.Config.Labels[runtime.LabelInit]; ok {
			p.inits = append(p.inits, ci)
		} else {
			p.mains = append(p.mains, ci)
		}
	}
	sort.Slice(p.inits, func(i, j int) bool { return initIndex(p.inits[i]) < initIndex(p.inits[j]) })
	sort.Slice(p.mains, func(i, j int) bool { return p.mains[i].Name < p.mains[j].Name })
	return p, nil
}

func initIndex(c *containerInspect) int {
	n, _ := strconv.Atoi(c.Config.Labels[runtime.LabelInit])
	return n
}

func (d *Driver) ownedPod(ctx context.Context, podID string) (*pod, error) {
	pause, err := d.inspectOwnedPod(ctx, podID)
	if err != nil {
		return nil, err
	}
	return d.members(ctx, pause)
}

// memberOpts reflects missing cgroup controllers.
func (d *Driver) memberOpts() memberOptions {
	h := d.cachedInfo()
	return memberOptions{noCPU: h != nil && !h.CPUQuota, noMemory: h != nil && !h.MemoryLimit}
}

// CreatePod creates the pause container, then the initContainers and
// main containers joined to it, all in the created state. Images are
// pulled first. Named volumes referenced by mounts must already exist
// (EnsureVolume), so Docker never creates unlabeled volumes implicitly.
func (d *Driver) CreatePod(ctx context.Context, spec runtime.PodSpec) (runtime.PodStatus, error) {
	if err := runtime.ValidateLabels(spec.Labels); err != nil {
		return runtime.PodStatus{}, fmt.Errorf("pod %s: %w", spec.Name, err)
	}
	if spec.Name == "" {
		return runtime.PodStatus{}, errors.New("pod name is required")
	}
	if spec.UserNS != "" {
		d.logger.Warn("docker has no per-container user namespace mode; userns ignored", "pod", spec.Name, "userns", spec.UserNS)
	}
	mo := d.memberOpts()
	if err := d.EnsureImage(ctx, d.pauseImage, "IfNotPresent"); err != nil {
		return runtime.PodStatus{}, err
	}
	pulled := map[string]bool{}
	for _, c := range append(append([]runtime.ContainerSpec{}, spec.InitContainers...), spec.Containers...) {
		if err := d.checkVolumes(ctx, c.Mounts); err != nil {
			return runtime.PodStatus{}, fmt.Errorf("pod %s container %s: %w", spec.Name, c.Name, err)
		}
		if (c.Resources.CPUQuota > 0 && mo.noCPU) || (c.Resources.MemoryLimit > 0 && mo.noMemory) {
			d.logger.Warn("cgroup controller unavailable to docker; resource limit dropped", "pod", spec.Name, "container", c.Name)
		}
		if pulled[c.Image] {
			continue
		}
		if err := d.EnsureImage(ctx, c.Image, c.PullPolicy); err != nil {
			return runtime.PodStatus{}, err
		}
		pulled[c.Image] = true
	}

	pauseID, err := d.createContainer(ctx, pauseRequest(&spec, d.pauseImage))
	if err != nil {
		return runtime.PodStatus{}, err
	}
	cleanup := func(err error) (runtime.PodStatus, error) {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = d.removePod(rctx, pauseID)
		return runtime.PodStatus{}, err
	}
	for i := range spec.InitContainers {
		c := &spec.InitContainers[i]
		req, err := memberRequest(spec.Name, spec.Labels, pauseID, c, "Never", mo)
		if err != nil {
			return cleanup(err)
		}
		req.Labels[runtime.LabelInit] = strconv.Itoa(i)
		if _, err := d.createContainer(ctx, req); err != nil {
			return cleanup(fmt.Errorf("create init container %s: %w", c.Name, err))
		}
	}
	for i := range spec.Containers {
		c := &spec.Containers[i]
		req, err := memberRequest(spec.Name, spec.Labels, pauseID, c, spec.RestartPolicy, mo)
		if err != nil {
			return cleanup(err)
		}
		if _, err := d.createContainer(ctx, req); err != nil {
			return cleanup(fmt.Errorf("create container %s: %w", c.Name, err))
		}
	}
	return d.podStatus(ctx, pauseID)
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

// StartPod starts the pause container, runs every initContainer to
// completion in order (each must exit 0), then starts the main
// containers. If main containers are already running, initContainers are
// not re-run.
func (d *Driver) StartPod(ctx context.Context, podID string) error {
	p, err := d.ownedPod(ctx, podID)
	if err != nil {
		return err
	}
	running := false
	for _, m := range p.mains {
		running = running || m.State.Running
	}
	if err := d.startContainer(ctx, p.pause.ID); err != nil {
		return fmt.Errorf("pod %s: start infra: %w", p.name(), err)
	}
	if !running {
		for _, ic := range p.inits {
			code, err := d.runToCompletion(ctx, ic.ID)
			name := ic.Config.Labels[runtime.LabelContainer]
			if err != nil {
				return fmt.Errorf("pod %s: initContainer %s: %w", p.name(), name, err)
			}
			if code != 0 {
				return &InitError{Pod: p.name(), Container: name, ExitCode: code, Logs: d.tailLogs(ctx, ic.ID, 20)}
			}
		}
	}
	for _, m := range p.mains {
		if m.State.Running {
			continue
		}
		if err := d.startContainer(ctx, m.ID); err != nil {
			return fmt.Errorf("pod %s: start %s: %w", p.name(), m.Config.Labels[runtime.LabelContainer], err)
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
		_ = d.stopContainer(sctx, id, 5)
		return -1, ctx.Err()
	}
	return code, err
}

func (d *Driver) wait(ctx context.Context, id string) (int, error) {
	resp, err := d.c.OpenStream(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/wait",
		url.Values{"condition": {"not-running"}}, nil)
	if err != nil {
		return -1, err
	}
	defer resp.Body.Close()
	var w waitResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&w); err != nil {
		return -1, fmt.Errorf("wait %s: %w", id, err)
	}
	if w.Error != nil && w.Error.Message != "" {
		return -1, fmt.Errorf("wait %s: %s", id, w.Error.Message)
	}
	return w.StatusCode, nil
}

func (d *Driver) tailLogs(ctx context.Context, id string, n int) string {
	var b strings.Builder
	lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	_ = d.containerLogs(lctx, id, runtime.LogOpts{Tail: n}, &b)
	return strings.TrimRight(b.String(), "\n")
}

// StopPod stops every member of an owned pod in parallel (SIGTERM, then
// SIGKILL after graceSeconds), then its pause container.
func (d *Driver) StopPod(ctx context.Context, podID string, graceSeconds int) error {
	p, err := d.ownedPod(ctx, podID)
	if err != nil {
		return err
	}
	if graceSeconds < 0 {
		graceSeconds = 0
	}
	members := append(append([]*containerInspect{}, p.mains...), p.inits...)
	errs := make([]error, len(members))
	var wg sync.WaitGroup
	for i, m := range members {
		if !m.State.Running && m.State.Status != "restarting" {
			continue
		}
		wg.Go(func() { errs[i] = d.stopContainer(ctx, m.ID, graceSeconds) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	return d.stopContainer(ctx, p.pause.ID, min(graceSeconds, 5))
}

// RemovePod removes an owned pod: its members, then the pause
// container. A missing pod is not an error.
func (d *Driver) RemovePod(ctx context.Context, podID string, force bool) error {
	_, err := d.inspectOwnedPod(ctx, podID)
	if errors.Is(err, runtime.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	if !force {
		p, err := d.ownedPod(ctx, podID)
		if err != nil {
			return err
		}
		for _, c := range append([]*containerInspect{p.pause}, p.mains...) {
			if c.State.Running {
				return fmt.Errorf("pod %s is running; stop it first or remove it with force", p.name())
			}
		}
	}
	return d.removePod(ctx, podID)
}

func (d *Driver) removePod(ctx context.Context, podID string) error {
	pause, err := d.inspectContainer(ctx, podID)
	if errors.Is(err, runtime.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	p, err := d.members(ctx, pause)
	if err != nil {
		return err
	}
	for _, c := range append(append([]*containerInspect{}, p.mains...), p.inits...) {
		if err := d.removeContainer(ctx, c.ID); err != nil {
			return err
		}
	}
	return d.removeContainer(ctx, pause.ID)
}

// ListPods returns the owned pods of release ("" for every release),
// sorted by name.
func (d *Driver) ListPods(ctx context.Context, release string) ([]runtime.PodStatus, error) {
	var list []containerListEntry
	q := releaseFilter(release, LabelInfra+"=true")
	q.Set("all", "true")
	if err := d.c.Do(ctx, http.MethodGet, "/containers/json", q, nil, &list); err != nil {
		return nil, err
	}
	var out []runtime.PodStatus
	for _, e := range list {
		if !runtime.Owned(e.Labels, release) || e.Labels[LabelInfra] != "true" {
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

// InspectPod returns the status of one owned pod (by ID or name).
func (d *Driver) InspectPod(ctx context.Context, podID string) (runtime.PodStatus, error) {
	if _, err := d.inspectOwnedPod(ctx, podID); err != nil {
		return runtime.PodStatus{}, err
	}
	return d.podStatus(ctx, podID)
}

func (d *Driver) podStatus(ctx context.Context, podID string) (runtime.PodStatus, error) {
	pause, err := d.inspectContainer(ctx, podID)
	if err != nil {
		return runtime.PodStatus{}, err
	}
	labels := runtime.MergeLabels(pause.Config.Labels)
	delete(labels, LabelInfra)
	st := runtime.PodStatus{ID: pause.ID, Name: pause.Name, Labels: labels, CreatedAt: pause.Created}
	names := make([]string, 0, len(pause.NetworkSettings.Networks))
	for n := range pause.NetworkSettings.Networks {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if ip := pause.NetworkSettings.Networks[n].IPAddress; ip != "" {
			st.IP = ip
			break
		}
	}
	p, err := d.members(ctx, pause)
	if err != nil {
		return st, err
	}
	for _, c := range append(append([]*containerInspect{}, p.inits...), p.mains...) {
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
		if c.State.Health != nil && c.State.Health.Status != "none" {
			cs.Health = c.State.Health.Status
		}
		st.Containers = append(st.Containers, cs)
	}
	st.State = podState(pause.State, st.Containers)
	return st, nil
}

// podState derives a Podman-style Pod state from the pause container and
// its members: Created, Running, Degraded (some main container is not
// running, or an initContainer failed) or Exited. Completed
// initContainers do not degrade a running Pod.
func podState(pause containerState, cs []runtime.ContainerStatus) string {
	switch {
	case pause.Status == "created":
		return "Created"
	case !pause.Running:
		return "Exited"
	}
	for _, c := range cs {
		switch {
		case c.Init && c.State == "exited" && c.ExitCode == 0:
		case c.Init && c.State == "created":
		case !c.Init && c.State == "running":
		default:
			return "Degraded"
		}
	}
	return "Running"
}

// ---- One-shot containers ----

// RunOneShot creates a container in an owned pod, runs it to completion
// and removes it, returning its exit code. The container inherits the
// pod's ownership labels. On failure the last log lines are logged.
func (d *Driver) RunOneShot(ctx context.Context, podID string, spec runtime.ContainerSpec) (int, error) {
	pause, err := d.inspectOwnedPod(ctx, podID)
	if err != nil {
		return -1, err
	}
	if err := d.EnsureImage(ctx, spec.Image, spec.PullPolicy); err != nil {
		return -1, err
	}
	if err := d.checkVolumes(ctx, spec.Mounts); err != nil {
		return -1, err
	}
	req, err := memberRequest(pause.Name, pause.Config.Labels, pause.ID, &spec, "Never", d.memberOpts())
	if err != nil {
		return -1, err
	}
	// Replace a leftover container from an interrupted run.
	if ci, err := d.inspectContainer(ctx, req.name); err == nil {
		if !runtime.Owned(ci.Config.Labels, "") {
			return -1, fmt.Errorf("container %s: %w", req.name, runtime.ErrNotOwned)
		}
		if err := d.removeContainer(ctx, ci.ID); err != nil {
			return -1, err
		}
	}
	id, err := d.createContainer(ctx, req)
	if err != nil {
		return -1, err
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = d.removeContainer(rctx, id)
	}()
	code, err := d.runToCompletion(ctx, id)
	if err == nil && code != 0 {
		d.logger.Warn("one-shot container failed", "pod", pause.Name, "container", spec.Name, "exitCode", code,
			"logs", d.tailLogs(ctx, id, 20))
	}
	return code, err
}

// ---- Logs & exec ----

// findContainer resolves a Kubernetes container name inside an owned pod.
// An empty name selects the first main container.
func (d *Driver) findContainer(ctx context.Context, podID, name string) (*containerInspect, error) {
	p, err := d.ownedPod(ctx, podID)
	if err != nil {
		return nil, err
	}
	if name == "" {
		if len(p.mains) == 0 {
			return nil, fmt.Errorf("pod %s has no containers", p.name())
		}
		return p.mains[0], nil
	}
	for _, c := range append(append([]*containerInspect{}, p.mains...), p.inits...) {
		if c.Config.Labels[runtime.LabelContainer] == name {
			return c, nil
		}
	}
	return nil, fmt.Errorf("pod %s has no container %q: %w", p.name(), name, runtime.ErrNotFound)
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
	resp, err := d.c.OpenStream(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/logs", q, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	err = engineapi.Demux(resp.Body, out, out)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// Exec runs cmd in a running container and returns its exit code.
// Docker removes finished exec sessions itself.
func (d *Driver) Exec(ctx context.Context, podID, container string, cmd []string, opts runtime.ExecOpts) (int, error) {
	c, err := d.findContainer(ctx, podID, container)
	if err != nil {
		return -1, err
	}
	return d.c.Exec(ctx, c.ID, cmd, opts, engineapi.ExecOptions{})
}

// ImagePresent reports whether ref is in the local image store.
func (d *Driver) ImagePresent(ctx context.Context, ref string) (bool, error) {
	return d.c.Exists(ctx, "/images/"+ref+"/json")
}
