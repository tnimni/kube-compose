package quadlet

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/kube-compose/kube-compose/internal/k8s"
	"github.com/kube-compose/kube-compose/internal/materializer"
	"github.com/kube-compose/kube-compose/internal/reconcile"
	"github.com/kube-compose/kube-compose/internal/runtime"
	"github.com/kube-compose/kube-compose/internal/runtime/podman"
	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

// LabelTarget marks runtime resources created from Quadlet units.
const LabelTarget = "io.kube-compose.target"

// TargetSystemd is the LabelTarget value of Quadlet-managed resources.
const TargetSystemd = "systemd"

// DefaultPodmanPath is the podman binary the generated units call.
const DefaultPodmanPath = "/usr/bin/podman"

// startTimeout bounds image pulls and initContainers in a unit start.
const startTimeout = "900"

// Config is the deploy-time configuration of a compiled release. It is
// stored with the revision so `kube-compose systemd-prepare` can
// rebuild the exact same host files at boot.
type Config struct {
	// Subnet is the project /24 and VIPMode "route" or "secondary".
	Subnet      string `json:"subnet"`
	VIPMode     string `json:"vipMode"`
	ServiceCIDR string `json:"serviceCIDR"`
	CtrlImage   string `json:"ctrlImage"`
	// CtrlConfigDir holds ctrl-config.json (mounted read-only into kc-ctrl).
	CtrlConfigDir string `json:"ctrlConfigDir"`
	// ConfigRoot and SecretRoot are the materializer roots. SecretRoot
	// must be on tmpfs unless AllowDiskSecrets.
	ConfigRoot       string `json:"configRoot"`
	SecretRoot       string `json:"secretRoot"`
	AllowDiskSecrets bool   `json:"allowDiskSecrets,omitempty"`
	// PodmanPath is the podman binary used by initContainer commands.
	PodmanPath string `json:"podmanPath,omitempty"`
	// PrepareCommand re-materializes Secret files at boot (a reboot
	// empties tmpfs). It runs before the project network is created and
	// only when the release has Secret volumes or Secret-derived env.
	PrepareCommand []string `json:"prepareCommand,omitempty"`
	SELinux        bool     `json:"selinux,omitempty"`
	// Rootless selects user units (WantedBy=default.target) over system
	// units (WantedBy=multi-user.target).
	Rootless         bool  `json:"rootless,omitempty"`
	IngressHTTPPort  int32 `json:"ingressHTTPPort,omitempty"`
	IngressHTTPSPort int32 `json:"ingressHTTPSPort,omitempty"`
	// UnitDir is where the units were written (informational).
	UnitDir string `json:"unitDir,omitempty"`
}

// Input is a decoded release to compile.
type Input struct {
	Release *k8s.Release
	// VIPs maps "namespace/name" to Service ClusterIPs.
	VIPs   map[string]netip.Addr
	Config Config
	// Warn receives non-fatal translation warnings.
	Warn func(msg string, args ...any)
}

// Pod is one compiled Pod instance.
type Pod struct {
	// Unit is the .pod file name and Service its systemd service.
	Unit     string
	Service  string
	Instance *reconcile.PodInstance
	IP       netip.Addr
}

// EnvFile is a Secret-derived environment file (podman --env-file).
type EnvFile struct {
	Path string
	Data []byte
}

// Result is a compiled release.
type Result struct {
	Units  []Unit
	Layout *reconcile.Layout
	// CtrlConfig is kc-ctrl's static configuration; the caller sets
	// Generation before writing it.
	CtrlConfig *ctrlv1.Config
	// CtrlService is kc-ctrl's container service.
	CtrlService string
	Pods        []Pod
	EnvFiles    []EnvFile
	// Skipped lists release objects that have no unit (hooks, Jobs).
	Skipped []string
	// NeedsPrepare reports whether Secret files must be rebuilt at boot.
	NeedsPrepare bool
	// PodOf maps each .container file to its .pod file.
	PodOf map[string]string
}

// Services returns every .pod service, kc-ctrl first.
func (r *Result) Services() []string {
	out := []string{}
	for _, u := range r.Units {
		if strings.HasSuffix(u.Name, ".pod") {
			out = append(out, ServiceName(u.Name))
		}
	}
	CtrlFirst(out)
	return out
}

// CtrlFirst orders .pod service names with kc-ctrl's first.
func CtrlFirst(services []string) {
	sort.SliceStable(services, func(i, j int) bool {
		return isCtrlService(services[i]) && !isCtrlService(services[j])
	})
}

func isCtrlService(s string) bool {
	return strings.HasSuffix(s, "-"+reconcile.CtrlPodName+"-pod.service")
}

// ChangedPods returns the .pod services that must restart for updated
// unit files to take effect.
func (r *Result) ChangedPods(updated []string) map[string]bool {
	out := map[string]bool{}
	for _, n := range updated {
		switch filepath.Ext(n) {
		case ".pod":
			out[ServiceName(n)] = true
		case ".container":
			if pod, ok := r.PodOf[n]; ok {
				out[ServiceName(pod)] = true
			}
		}
	}
	return out
}

// ServiceName maps a Quadlet file name to its generated systemd service.
func ServiceName(file string) string {
	ext := filepath.Ext(file)
	base := strings.TrimSuffix(file, ext)
	switch ext {
	case ".container":
		return base + ".service"
	default:
		return base + "-" + ext[1:] + ".service"
	}
}

type compiler struct {
	in      *Input
	cfg     Config
	rel     *k8s.Release
	layout  *reconcile.Layout
	env     *reconcile.Env
	mat     *materializer.Materializer
	res     *Result
	names   map[string]string // unit base -> object key
	volumes map[string]string // runtime volume name -> .volume file
	volUnit map[string]*unitFile
}

// Compile turns a release into Quadlet units, kc-ctrl's static
// configuration and the list of host files to materialize.
func Compile(in *Input) (*Result, error) {
	if in.Release == nil {
		return nil, errors.New("quadlet: release is required")
	}
	cfg := in.Config
	if cfg.PodmanPath == "" {
		cfg.PodmanPath = DefaultPodmanPath
	}
	if cfg.CtrlImage == "" || cfg.CtrlConfigDir == "" || cfg.ConfigRoot == "" || cfg.SecretRoot == "" {
		return nil, errors.New("quadlet: CtrlImage, CtrlConfigDir, ConfigRoot and SecretRoot are required")
	}
	for _, p := range []string{cfg.CtrlConfigDir, cfg.ConfigRoot, cfg.SecretRoot, cfg.PodmanPath} {
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("quadlet: path %q must be absolute", p)
		}
	}
	subnet, err := netip.ParsePrefix(cfg.Subnet)
	if err != nil {
		return nil, fmt.Errorf("quadlet: subnet: %w", err)
	}
	svcCIDR := reconcile.DefaultServiceCIDR
	if cfg.ServiceCIDR != "" {
		if svcCIDR, err = netip.ParsePrefix(cfg.ServiceCIDR); err != nil {
			return nil, fmt.Errorf("quadlet: service CIDR: %w", err)
		}
	}
	rel := in.Release
	layout, err := reconcile.NewLayout(reconcile.NetworkName(rel.Name), subnet, reconcile.VIPMode(cfg.VIPMode), svcCIDR)
	if err != nil {
		return nil, err
	}
	mat, err := materializer.New(materializer.Options{
		ConfigRoot: cfg.ConfigRoot, SecretRoot: cfg.SecretRoot, AllowDiskSecrets: cfg.AllowDiskSecrets,
	})
	if err != nil {
		return nil, err
	}
	c := &compiler{
		in: in, cfg: cfg, rel: rel, layout: layout, mat: mat,
		res:   &Result{Layout: layout, PodOf: map[string]string{}},
		names: map[string]string{}, volumes: map[string]string{}, volUnit: map[string]*unitFile{},
	}
	c.env = &reconcile.Env{
		Release: rel.Name, Namespace: rel.Namespace, Network: layout.Network, CtrlIP: layout.CtrlIP.String(),
		SELinux: cfg.SELinux, Rootless: cfg.Rootless, Materializer: mat, Warn: in.Warn,
	}
	return c.compile()
}

func (c *compiler) compile() (*Result, error) {
	rel := c.rel
	for _, h := range rel.Hooks {
		c.res.Skipped = append(c.res.Skipped, h.Key()+" (Helm hook: not run by --target systemd)")
	}
	var pods []*Pod
	for _, o := range rel.Objects {
		switch {
		case reconcile.IsPodWorkload(o):
			ps, err := c.instances(o)
			if err != nil {
				return nil, err
			}
			pods = append(pods, ps...)
		case o.Kind() == "Job" || o.Kind() == "CronJob":
			c.res.Skipped = append(c.res.Skipped, o.Key()+" (no unit is generated for "+o.Kind()+"s)")
		}
	}
	if err := c.allocateIPs(pods); err != nil {
		return nil, err
	}
	running := make([]reconcile.RunningPod, 0, len(pods))
	for _, p := range pods {
		running = append(running, reconcile.RunningPod{Instance: p.Instance, ID: p.Instance.Spec.Name, IP: p.IP.String()})
		c.res.Pods = append(c.res.Pods, *p)
	}
	c.res.CtrlConfig = reconcile.BuildCtrlConfig(&reconcile.CtrlInput{
		Release: rel, VIPs: c.in.VIPs, Pods: running, AdminAddr: reconcile.CtrlAdminAddr, Warn: c.in.Warn,
	})

	units := []Unit{c.networkUnit()}
	ctrl, err := c.ctrlUnits()
	if err != nil {
		return nil, err
	}
	units = append(units, ctrl...)
	// StatefulSet Pods start after the previous ordinal's containers.
	prev := map[string][]string{}
	for _, p := range pods {
		us, services, err := c.workloadUnits(p, prev[p.Instance.Workload.Key()])
		if err != nil {
			return nil, err
		}
		if p.Instance.Ordinal >= 0 {
			prev[p.Instance.Workload.Key()] = services
		}
		units = append(units, us...)
	}
	for name, u := range c.volUnit {
		units = append(units, Unit{Name: name, Data: u.bytes()})
	}
	if c.res.NeedsPrepare && len(c.cfg.PrepareCommand) > 0 {
		// Re-render the network unit now that Secret use is known.
		units[0] = c.networkUnit()
	}
	sort.Slice(units, func(i, j int) bool { return units[i].Name < units[j].Name })
	c.res.Units = units
	return c.res, nil
}

// unitBase is "<release>[-<namespace>]-<name>-<ordinal>".
func (c *compiler) unitBase(o *k8s.Object, i int) (string, error) {
	base := c.rel.Name
	if o.Namespace != c.rel.Namespace {
		base += "-" + o.Namespace
	}
	base += "-" + o.Name + "-" + strconv.Itoa(i)
	if prev, ok := c.names[base]; ok && prev != o.Key() {
		return "", fmt.Errorf("quadlet: %s and %s both map to unit %s; rename one of them", prev, o.Key(), base)
	}
	c.names[base] = o.Key()
	return base, nil
}

// instances translates the Pods of a workload with stable, ordinal
// names ("web-0", "web-1"): systemd units are addressed by name, so the
// name must not change with the spec hash.
func (c *compiler) instances(o *k8s.Object) ([]*Pod, error) {
	hash, err := reconcile.PodSpecHash(c.rel, o, nil)
	if err != nil {
		return nil, err
	}
	n := reconcile.Replicas(o)
	switch o.Kind() {
	case "Pod", "DaemonSet":
		n = 1
	}
	var out []*Pod
	for i := 0; i < n; i++ {
		podName := o.Name + "-" + strconv.Itoa(i)
		ord := -1
		if _, ok := o.Obj.(*appsv1.StatefulSet); ok {
			ord = i
		}
		if o.Kind() == "Pod" {
			podName = o.Name
		}
		inst, err := reconcile.TranslatePod(c.env, c.rel, o, podName, ord, hash)
		if err != nil {
			return nil, err
		}
		inst.Spec.Labels = runtime.MergeLabels(inst.Spec.Labels, map[string]string{LabelTarget: TargetSystemd})
		base, err := c.unitBase(o, i)
		if err != nil {
			return nil, err
		}
		out = append(out, &Pod{Unit: base + ".pod", Service: base + "-pod.service", Instance: inst})
	}
	return out, nil
}

// allocateIPs gives every Pod a static address in the lease range, so
// kc-ctrl's configuration can list endpoints before anything runs. The
// preferred address is derived from the unit name, so adding or
// removing a workload rarely moves others.
func (c *compiler) allocateIPs(pods []*Pod) error {
	start := c.layout.LeaseStart.As4()
	end := c.layout.LeaseEnd.As4()
	size := uint32(end[3]) - uint32(start[3]) + 1
	if len(pods) > int(size) {
		return fmt.Errorf("quadlet: %d Pods do not fit the %d addresses of %s", len(pods), size, c.layout.Subnet)
	}
	order := make([]*Pod, len(pods))
	copy(order, pods)
	sort.Slice(order, func(i, j int) bool { return order[i].Unit < order[j].Unit })
	used := map[uint32]bool{}
	for _, p := range order {
		sum := sha256.Sum256([]byte(c.rel.Name + "/" + p.Unit))
		off := binary.BigEndian.Uint32(sum[:4]) % size
		for used[off] {
			off = (off + 1) % size
		}
		used[off] = true
		b := start
		b[3] += byte(off) //nolint:gosec // off < size <= 125
		p.IP = netip.AddrFrom4(b)
		p.Instance.Spec.StaticIP = p.IP.String()
	}
	return nil
}

func (c *compiler) wantedBy() string {
	if c.cfg.Rootless {
		return "default.target"
	}
	return "multi-user.target"
}

func (c *compiler) networkUnit() Unit {
	l, rel := c.layout, c.rel
	labels := runtime.OwnerLabels(rel.Name, rel.Namespace, "network/"+l.Network, k8s.ShortHash(hashJSON(l)))
	labels[LabelTarget] = TargetSystemd
	spec := l.NetworkSpec(labels)
	u := newUnit(rel.Name)
	u.section("Unit").add("Description", "kube-compose "+rel.Name+": project network "+spec.Name)
	n := u.section("Network")
	n.add("NetworkName", spec.Name)
	n.add("Driver", "bridge")
	n.add("Subnet", spec.Subnet)
	n.add("Gateway", spec.Gateway)
	n.add("IPRange", spec.IPRange)
	// kc-ctrl answers DNS; Netavark's aardvark-dns must not.
	n.add("DisableDNS", "true")
	n.labels(spec.Labels)
	for _, r := range spec.Routes {
		n.add("PodmanArgs", "--route="+r.Destination+","+r.Gateway)
	}
	if c.res.NeedsPrepare && len(c.cfg.PrepareCommand) > 0 {
		u.section("Service").add("ExecStartPre", commandLine(c.cfg.PrepareCommand))
	}
	return Unit{Name: rel.Name + ".network", Data: u.bytes()}
}

func (c *compiler) ctrlUnits() ([]Unit, error) {
	rel := c.rel
	spec := reconcile.CtrlPodSpec(reconcile.CtrlPodInput{
		Release: rel.Name, Namespace: rel.Namespace, Layout: c.layout, Image: c.cfg.CtrlImage,
		ConfigDir: c.cfg.CtrlConfigDir, Ingress: [2]int32{c.cfg.IngressHTTPPort, c.cfg.IngressHTTPSPort},
		SELinux: c.cfg.SELinux, ExtraLabels: map[string]string{LabelTarget: TargetSystemd},
	})
	base := rel.Name + "-" + reconcile.CtrlPodName
	c.res.CtrlService = base + ".service"
	p := &podUnit{
		base: base, spec: spec, desc: "kube-compose " + rel.Name + ": kc-ctrl (Service DNS, Service IPs, Ingress, probes)",
		containerFile: func(string) string { return base + ".container" },
		grace:         5,
	}
	us, _, err := c.podUnits(p)
	return us, err
}

func (c *compiler) workloadUnits(p *Pod, after []string) ([]Unit, []string, error) {
	inst := p.Instance
	base := strings.TrimSuffix(p.Unit, ".pod")
	pu := &podUnit{
		base: base, spec: inst.Spec, inst: inst,
		desc: fmt.Sprintf("kube-compose %s: Pod %s/%s (%s)", c.rel.Name, inst.Workload.Namespace, inst.PodName,
			reconcile.WorkloadRef(inst.Workload)),
		containerFile: func(name string) string { return base + "-" + name + ".container" },
		after:         append([]string{c.res.CtrlService}, after...),
		wants:         []string{c.res.CtrlService},
		grace:         30,
	}
	if g := inst.Template.Spec.TerminationGracePeriodSeconds; g != nil {
		pu.grace = *g
	}
	for _, v := range inst.Volumes {
		c.volumes[v.Name] = c.volumeUnit(v)
	}
	for _, m := range inst.Materialized {
		if materializer.IsSecretVolume(m.Volume) {
			c.res.NeedsPrepare = true
		}
	}
	return c.podUnits(pu)
}

func (c *compiler) volumeUnit(v runtime.VolumeSpec) string {
	base := strings.ReplaceAll(v.Name, "_", "-")
	if ns := v.Labels[runtime.LabelNamespace]; ns == c.rel.Namespace {
		// "<release>_<ns>_<claim>" -> "<release>-<claim>"
		base = strings.Replace(base, c.rel.Name+"-"+ns+"-", c.rel.Name+"-", 1)
	}
	file := base + ".volume"
	u := newUnit(c.rel.Name)
	u.section("Unit").add("Description", "kube-compose "+c.rel.Name+": volume "+v.Name)
	s := u.section("Volume")
	s.add("VolumeName", v.Name)
	if v.Medium == "Memory" {
		s.add("Type", "tmpfs")
		s.add("Device", "tmpfs")
		if v.SizeBytes > 0 {
			s.add("Options", "size="+strconv.FormatInt(v.SizeBytes, 10))
		}
	}
	s.labels(runtime.MergeLabels(v.Labels, map[string]string{LabelTarget: TargetSystemd}))
	c.volUnit[file] = u
	return file
}

type podUnit struct {
	base          string
	spec          runtime.PodSpec
	inst          *reconcile.PodInstance // nil for kc-ctrl
	desc          string
	containerFile func(container string) string
	after, wants  []string
	grace         int64
}

// podUnits renders a .pod plus one .container per main container.
// initContainers run in order as ExecStartPost commands of the .pod
// service: after `podman pod start` (so the Pod's namespaces exist) and
// before any container service, which Quadlet orders After= the Pod.
// A failing initContainer fails the Pod service, and systemd retries
// it (Restart=on-failure), as the kubelet retries initContainers.
func (c *compiler) podUnits(p *podUnit) ([]Unit, []string, error) {
	spec := p.spec
	if err := runtime.ValidateLabels(spec.Labels); err != nil {
		return nil, nil, fmt.Errorf("pod %s: %w", spec.Name, err)
	}
	pu := newUnit(c.rel.Name)
	unit := pu.section("Unit")
	unit.add("Description", p.desc)
	for _, w := range p.wants {
		unit.add("Wants", w)
	}
	for _, a := range p.after {
		unit.add("After", a)
	}
	pod := pu.section("Pod")
	pod.add("PodName", spec.Name)
	pod.add("Network", c.rel.Name+".network")
	pod.add("IP", spec.StaticIP)
	pod.add("HostName", spec.Hostname)
	for _, d := range spec.DNSServers {
		pod.add("DNS", d)
	}
	for _, d := range spec.DNSSearch {
		pod.add("DNSSearch", d)
	}
	if len(spec.DNSServers) > 0 {
		pod.add("DNSOption", "ndots:5")
	}
	for _, pm := range spec.Ports {
		pub := fmt.Sprintf("%d:%d/%s", pm.HostPort, pm.ContainerPort, strings.ToLower(pm.Protocol))
		if pm.HostIP != "" {
			pub = pm.HostIP + ":" + pub
		}
		pod.add("PublishPort", pub)
	}
	if spec.UserNS != "" {
		pod.add("UserNS", spec.UserNS)
	}
	// systemd owns the Pod's lifecycle. The default "stop" policy would
	// stop the Pod as soon as its first initContainer (then its only
	// container) exits.
	pod.add("ExitPolicy", "continue")
	pod.labels(spec.Labels)
	for _, k := range sortedKeys(spec.Sysctls) {
		// Pod-level sysctls apply to the shared network namespace.
		pod.add("PodmanArgs", quoteWord("--sysctl="+k+"="+spec.Sysctls[k]))
	}
	svc := pu.section("Service")
	initVolumes := map[string]bool{}
	for i := range spec.InitContainers {
		ic := &spec.InitContainers[i]
		argv, err := c.initCommand(&spec, ic, i, p)
		if err != nil {
			return nil, nil, err
		}
		for _, m := range ic.Mounts {
			if m.Type == runtime.MountVolume {
				initVolumes[m.Source] = true
			}
		}
		svc.add("ExecStartPost", commandLine(argv))
	}
	for _, v := range sortedKeys(initVolumes) {
		if f, ok := c.volumes[v]; ok {
			unit.add("Requires", ServiceName(f))
			unit.add("After", ServiceName(f))
		}
	}
	svc.add("TimeoutStartSec", startTimeout)
	svc.add("RestartSec", "5")
	pu.section("Install").add("WantedBy", c.wantedBy())

	units := []Unit{{Name: p.base + ".pod", Data: pu.bytes()}}
	var services []string
	for i := range spec.Containers {
		cs := &spec.Containers[i]
		file := p.containerFile(cs.Name)
		u, err := c.containerUnit(&spec, cs, p)
		if err != nil {
			return nil, nil, err
		}
		units = append(units, Unit{Name: file, Data: u.bytes()})
		services = append(services, ServiceName(file))
		c.res.PodOf[file] = p.base + ".pod"
	}
	return units, services, nil
}

func (c *compiler) containerUnit(pod *runtime.PodSpec, cs *runtime.ContainerSpec, p *podUnit) (*unitFile, error) {
	u := newUnit(c.rel.Name)
	unit := u.section("Unit")
	unit.add("Description", p.desc+" container "+cs.Name)
	for _, a := range p.after {
		unit.add("After", a)
	}
	ct := u.section("Container")
	ct.add("ContainerName", podman.ContainerName(pod.Name, cs.Name))
	ct.add("Pod", p.base+".pod")
	ct.add("Image", QualifyImage(cs.Image))
	ct.add("Pull", pullPolicy(cs.PullPolicy))
	entry, cmd := splitCommand(cs)
	ct.add("Entrypoint", escapeSpecifiers(entry))
	if len(cmd) > 0 {
		ct.add("Exec", commandLine(cmd))
	}
	ct.add("WorkingDir", cs.WorkingDir)
	plain, secret, err := c.splitEnv(p, cs)
	if err != nil {
		return nil, err
	}
	for _, k := range sortedKeys(plain) {
		ct.add("Environment", quoteWord(k+"="+plain[k]))
	}
	if secret != "" {
		ct.add("EnvironmentFile", secret)
	}
	for _, m := range cs.Mounts {
		switch m.Type {
		case runtime.MountVolume:
			src := m.Source
			if f, ok := c.volumes[m.Source]; ok {
				src = f
			}
			if m.SubPath != "" {
				opt := fmt.Sprintf("type=volume,source=%s,destination=%s,subpath=%s", src, m.Destination, m.SubPath)
				if m.ReadOnly {
					opt += ",ro=true"
				}
				ct.add("Mount", escapeSpecifiers(opt))
				continue
			}
			ct.add("Volume", escapeSpecifiers(src+":"+m.Destination+mountOpts(m)))
		case runtime.MountTmpfs:
			ct.add("Tmpfs", escapeSpecifiers(m.Destination+":rw,nosuid,nodev"))
		default:
			src := m.Source
			if m.SubPath != "" {
				src = filepath.Join(src, m.SubPath)
			}
			ct.add("Volume", escapeSpecifiers(src+":"+m.Destination+mountOpts(m)))
		}
	}
	sec := cs.Security
	ct.add("User", sec.User)
	if sec.ReadOnlyRootFilesystem {
		ct.add("ReadOnly", "true")
	}
	if len(sec.CapDrop) > 0 {
		ct.add("DropCapability", strings.Join(sec.CapDrop, " "))
	}
	if len(sec.CapAdd) > 0 {
		ct.add("AddCapability", strings.Join(sec.CapAdd, " "))
	}
	if sec.NoNewPrivileges {
		ct.add("NoNewPrivileges", "true")
	}
	ct.add("SeccompProfile", escapeSpecifiers(sec.SeccompProfile))
	if sec.Privileged {
		ct.add("PodmanArgs", "--privileged")
	}
	if r := cs.Resources; r.MemoryLimit > 0 {
		ct.add("Memory", strconv.FormatInt(r.MemoryLimit, 10))
	}
	if r := cs.Resources; r.CPUQuota > 0 {
		period := r.CPUPeriod
		if period == 0 {
			period = 100000
		}
		ct.add("PodmanArgs", fmt.Sprintf("--cpu-quota=%d --cpu-period=%d", r.CPUQuota, period))
	}
	if hc := cs.HealthCheck; hc != nil && len(hc.Test) > 0 {
		cmd, err := healthCmd(hc.Test)
		if err != nil {
			return nil, fmt.Errorf("pod %s container %s: %w", pod.Name, cs.Name, err)
		}
		ct.add("HealthCmd", escapeSpecifiers(cmd))
		ct.add("HealthInterval", duration(hc.Interval))
		ct.add("HealthTimeout", duration(hc.Timeout))
		ct.add("HealthStartPeriod", duration(hc.StartPeriod))
		if hc.Retries > 0 {
			ct.add("HealthRetries", strconv.Itoa(hc.Retries))
		}
		ct.add("HealthOnFailure", hc.OnFailure)
	}
	ct.add("StopTimeout", strconv.FormatInt(p.grace, 10))
	ct.labels(runtime.MergeLabels(pod.Labels, cs.Labels, map[string]string{runtime.LabelContainer: cs.Name}))
	svc := u.section("Service")
	svc.add("Restart", restartPolicy(pod.RestartPolicy))
	svc.add("TimeoutStartSec", startTimeout)
	// Leave room for terminationGracePeriodSeconds before systemd's own
	// stop timeout kills the unit.
	svc.add("TimeoutStopSec", strconv.FormatInt(p.grace+30, 10))
	return u, nil
}

// initCommand is the `podman run` of initContainer i inside the Pod.
func (c *compiler) initCommand(pod *runtime.PodSpec, ic *runtime.ContainerSpec, i int, p *podUnit) ([]string, error) {
	labels := runtime.MergeLabels(pod.Labels, ic.Labels, map[string]string{
		runtime.LabelContainer: ic.Name, runtime.LabelInit: strconv.Itoa(i),
	})
	argv := []string{c.cfg.PodmanPath, "run", "--rm", "--replace",
		"--name", podman.ContainerName(pod.Name, ic.Name), "--pod", pod.Name, "--pull", pullPolicy(ic.PullPolicy)}
	for _, k := range sortedKeys(labels) {
		argv = append(argv, "--label", k+"="+labels[k])
	}
	plain, secret, err := c.splitEnv(p, ic)
	if err != nil {
		return nil, err
	}
	for _, k := range sortedKeys(plain) {
		argv = append(argv, "--env", k+"="+plain[k])
	}
	if secret != "" {
		argv = append(argv, "--env-file", secret)
	}
	if ic.WorkingDir != "" {
		argv = append(argv, "--workdir", ic.WorkingDir)
	}
	for _, m := range ic.Mounts {
		switch m.Type {
		case runtime.MountVolume:
			if m.SubPath != "" {
				opt := fmt.Sprintf("type=volume,source=%s,destination=%s,subpath=%s", m.Source, m.Destination, m.SubPath)
				if m.ReadOnly {
					opt += ",ro=true"
				}
				argv = append(argv, "--mount", opt)
				continue
			}
			argv = append(argv, "--volume", m.Source+":"+m.Destination+mountOpts(m))
		case runtime.MountTmpfs:
			argv = append(argv, "--tmpfs", m.Destination+":rw,nosuid,nodev")
		default:
			src := m.Source
			if m.SubPath != "" {
				src = filepath.Join(src, m.SubPath)
			}
			argv = append(argv, "--volume", src+":"+m.Destination+mountOpts(m))
		}
	}
	sec := ic.Security
	if sec.User != "" {
		argv = append(argv, "--user", sec.User)
	}
	if sec.ReadOnlyRootFilesystem {
		argv = append(argv, "--read-only")
	}
	for _, cp := range sec.CapDrop {
		argv = append(argv, "--cap-drop", cp)
	}
	for _, cp := range sec.CapAdd {
		argv = append(argv, "--cap-add", cp)
	}
	if sec.NoNewPrivileges {
		argv = append(argv, "--security-opt", "no-new-privileges")
	}
	if sec.SeccompProfile != "" {
		argv = append(argv, "--security-opt", "seccomp="+sec.SeccompProfile)
	}
	if sec.Privileged {
		argv = append(argv, "--privileged")
	}
	if r := ic.Resources; r.MemoryLimit > 0 {
		argv = append(argv, "--memory", strconv.FormatInt(r.MemoryLimit, 10))
	}
	if r := ic.Resources; r.CPUQuota > 0 {
		period := r.CPUPeriod
		if period == 0 {
			period = 100000
		}
		argv = append(argv, "--cpu-quota", strconv.FormatInt(r.CPUQuota, 10), "--cpu-period", strconv.FormatUint(period, 10))
	}
	entry, cmd := splitCommand(ic)
	if entry != "" {
		argv = append(argv, "--entrypoint", entry)
	}
	argv = append(argv, QualifyImage(ic.Image))
	return append(argv, cmd...), nil
}

// splitEnv separates Secret-derived variables (written to a tmpfs env
// file) from plain ones (written into the unit).
func (c *compiler) splitEnv(p *podUnit, cs *runtime.ContainerSpec) (map[string]string, string, error) {
	if p.inst == nil || len(cs.Env) == 0 {
		return cs.Env, "", nil
	}
	keys := secretEnvKeys(c.rel, p.inst.Workload, p.inst.Template, cs.Name)
	if len(keys) == 0 {
		return cs.Env, "", nil
	}
	plain := map[string]string{}
	secret := map[string]string{}
	for k, v := range cs.Env {
		if keys[k] {
			secret[k] = v
		} else {
			plain[k] = v
		}
	}
	if len(secret) == 0 {
		return cs.Env, "", nil
	}
	var b strings.Builder
	for _, k := range sortedKeys(secret) {
		if strings.ContainsAny(secret[k], "\n\r") {
			return nil, "", fmt.Errorf("pod %s container %s: Secret-derived env %s contains a newline, which env files cannot carry",
				p.spec.Name, cs.Name, k)
		}
		b.WriteString(k + "=" + secret[k] + "\n")
	}
	ref := materializer.VolumeRef{Release: c.rel.Name, Namespace: p.inst.Workload.Namespace, Pod: p.inst.PodName, Volume: "env"}
	dir, err := c.mat.Dir(ref, true)
	if err != nil {
		return nil, "", err
	}
	path := filepath.Join(filepath.Dir(dir), "..env", cs.Name+".env")
	c.res.NeedsPrepare = true
	found := false
	for _, f := range c.res.EnvFiles {
		if f.Path == path {
			found = true
		}
	}
	if !found {
		c.res.EnvFiles = append(c.res.EnvFiles, EnvFile{Path: path, Data: []byte(b.String())})
	}
	return plain, path, nil
}

// secretEnvKeys returns the env names of a container that carry Secret
// data: envFrom secretRef keys, secretKeyRef values and $(VAR)
// expansions of either.
func secretEnvKeys(rel *k8s.Release, o *k8s.Object, tpl *corev1.PodTemplateSpec, container string) map[string]bool {
	var kc *corev1.Container
	for _, list := range [][]corev1.Container{tpl.Spec.InitContainers, tpl.Spec.Containers} {
		for i := range list {
			if list[i].Name == container {
				kc = &list[i]
			}
		}
	}
	out := map[string]bool{}
	if kc == nil {
		return out
	}
	for _, ef := range kc.EnvFrom {
		if ef.SecretRef == nil {
			continue
		}
		if obj := rel.Lookup("Secret", o.Namespace, ef.SecretRef.Name); obj != nil {
			if s, ok := obj.Obj.(*corev1.Secret); ok {
				for k := range materializer.SecretData(s) {
					out[ef.Prefix+k] = true
				}
			}
		}
	}
	for _, e := range kc.Env {
		switch {
		case e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil:
			out[e.Name] = true
		case e.ValueFrom == nil:
			delete(out, e.Name) // an explicit value overrides envFrom
			for k := range out {
				if strings.Contains(e.Value, "$("+k+")") {
					out[e.Name] = true
				}
			}
		}
	}
	return out
}

// splitCommand maps Kubernetes command/args onto podman's entrypoint
// and command: command[0] replaces the image ENTRYPOINT (dropping its
// CMD) and the remaining command words plus args form the command.
func splitCommand(cs *runtime.ContainerSpec) (string, []string) {
	if len(cs.Command) == 0 {
		return "", cs.Args
	}
	rest := append(append([]string{}, cs.Command[1:]...), cs.Args...)
	return cs.Command[0], rest
}

func healthCmd(test []string) (string, error) {
	switch test[0] {
	case "CMD-SHELL":
		if len(test) != 2 {
			return "", fmt.Errorf("CMD-SHELL healthcheck needs exactly one command string")
		}
		return test[1], nil
	case "CMD":
		if len(test) < 2 {
			return "", fmt.Errorf("CMD healthcheck needs a command")
		}
		b, err := json.Marshal(test)
		return string(b), err
	}
	return "", fmt.Errorf("unsupported healthcheck test %q", test[0])
}

func mountOpts(m runtime.Mount) string {
	opts := []string{}
	if m.ReadOnly {
		opts = append(opts, "ro")
	}
	if m.SELinuxLabel == "z" || m.SELinuxLabel == "Z" {
		opts = append(opts, m.SELinuxLabel)
	}
	if len(opts) == 0 {
		return ""
	}
	return ":" + strings.Join(opts, ",")
}

func pullPolicy(p string) string {
	switch p {
	case "Always":
		return "always"
	case "Never":
		return "never"
	}
	return "missing"
}

func restartPolicy(p string) string {
	switch p {
	case "OnFailure":
		return "on-failure"
	case "Never":
		return "no"
	}
	return "always"
}

// duration renders a systemd/podman duration ("10s", "1m30s").
func duration(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	return d.String()
}

// QualifyImage expands a short image reference the way Kubernetes does
// ("busybox" -> "docker.io/library/busybox"), so Quadlet never relies on
// short-name resolution.
func QualifyImage(ref string) string {
	first, rest, ok := strings.Cut(ref, "/")
	if !ok {
		return "docker.io/library/" + ref
	}
	if strings.ContainsAny(first, ".:") || first == "localhost" {
		return ref
	}
	return "docker.io/" + first + "/" + rest
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func hashJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		b = []byte(fmt.Sprintf("%#v", v))
	}
	sum := sha256.Sum256(b)
	return fmt.Sprintf("%x", sum[:])
}
