// Package reconcile turns a decoded Helm release into runtime Pods,
// volumes and kc-ctrl configuration, and applies them through a
// runtime.Driver.
package reconcile

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/kube-compose/kube-compose/internal/k8s"
	"github.com/kube-compose/kube-compose/internal/materializer"
	"github.com/kube-compose/kube-compose/internal/runtime"
)

// ClusterDomain is the DNS suffix for Services.
const ClusterDomain = "cluster.local"

// DevMount is a --dev-mount <workload>/<container>=<host>:<dest> bind.
type DevMount struct {
	Workload  string
	Container string
	HostPath  string
	Dest      string
}

func (m DevMount) String() string {
	return m.Workload + "/" + m.Container + "=" + m.HostPath + ":" + m.Dest
}

// ParseDevMount parses "<workload>/<container>=<host>:<dest>". The host
// path is made absolute. <workload> may be "name" or "kind/name".
func ParseDevMount(s string) (DevMount, error) {
	target, bind, ok := strings.Cut(s, "=")
	if !ok {
		return DevMount{}, fmt.Errorf("--dev-mount %q: want <workload>/<container>=<host>:<dest>", s)
	}
	i := strings.LastIndex(target, "/")
	if i <= 0 || i == len(target)-1 {
		return DevMount{}, fmt.Errorf("--dev-mount %q: want <workload>/<container> before '='", s)
	}
	host, dest, ok := strings.Cut(bind, ":")
	if !ok || host == "" || !strings.HasPrefix(dest, "/") {
		return DevMount{}, fmt.Errorf("--dev-mount %q: want <host>:<absolute dest> after '='", s)
	}
	abs, err := filepath.Abs(host)
	if err != nil {
		return DevMount{}, err
	}
	return DevMount{Workload: target[:i], Container: target[i+1:], HostPath: abs, Dest: dest}, nil
}

func (m DevMount) matches(w *k8s.Object, container string) bool {
	if m.Container != container {
		return false
	}
	return m.Workload == w.Name || strings.EqualFold(m.Workload, WorkloadRef(w))
}

// Env is the deploy-time environment shared by every Pod of a release.
type Env struct {
	Release   string
	Namespace string
	Network   string
	// CtrlIP is kc-ctrl's bridge IP, the Pods' DNS server.
	CtrlIP string
	// SELinux enables :z/:Z relabeling of bind mounts.
	SELinux bool
	// Rootless enables keep-id user namespaces for --dev-mount Pods.
	Rootless     bool
	DevMounts    []DevMount
	Materializer *materializer.Materializer
	// Warn receives non-fatal translation warnings.
	Warn func(msg string, args ...any)
}

func (e *Env) warn(msg string, args ...any) {
	if e.Warn != nil {
		e.Warn(msg, args...)
	}
}

// WorkloadRef returns "<kind>/<name>" in lowercase kind, e.g. "deployment/web".
func WorkloadRef(o *k8s.Object) string { return strings.ToLower(o.Kind()) + "/" + o.Name }

// RuntimeName is the runtime-unique name of a release object, e.g. a Pod
// "<release>_<namespace>_<name>". Underscores never occur in Kubernetes
// names, so the mapping is unambiguous.
func RuntimeName(release, namespace, name string) string {
	return release + "_" + namespace + "_" + name
}

// NetworkName is the project bridge network of a release.
func NetworkName(release string) string { return "kc-" + release }

// PodInstance is one Pod of a workload translated to the runtime model.
type PodInstance struct {
	Workload *k8s.Object
	// PodName is the Kubernetes Pod name (also its hostname).
	PodName string
	// Ordinal is the StatefulSet ordinal, or -1.
	Ordinal  int
	SpecHash string
	Template *corev1.PodTemplateSpec
	Spec     runtime.PodSpec
	// Volumes must exist (EnsureVolume) before CreatePod.
	Volumes []runtime.VolumeSpec
	// Materialized lists ConfigMap/Secret volumes to write before
	// CreatePod.
	Materialized []MaterializedVolume
}

// MaterializedVolume is a ConfigMap, Secret or projected volume written
// to the host and bind-mounted into the Pod.
type MaterializedVolume struct {
	Ref    materializer.VolumeRef
	Volume *corev1.Volume
}

// Replicas returns the desired Pod count of a workload.
func Replicas(o *k8s.Object) int {
	var r *int32
	switch v := o.Obj.(type) {
	case *appsv1.Deployment:
		r = v.Spec.Replicas
	case *appsv1.StatefulSet:
		r = v.Spec.Replicas
	case *appsv1.ReplicaSet:
		r = v.Spec.Replicas
	}
	if r == nil {
		return 1
	}
	return int(*r)
}

// IsPodWorkload reports whether o runs long-lived Pods.
func IsPodWorkload(o *k8s.Object) bool {
	switch o.Kind() {
	case "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Pod":
		return o.Typed()
	}
	return false
}

// PodNames returns the Pod names of a workload for its spec hash:
// "<name>-<ordinal>" for StatefulSets, "<name>" for bare Pods and
// "<name>-<hash10>-<suffix5>" (Deployment/ReplicaSet) or
// "<name>-<suffix5>" (DaemonSet) otherwise.
func PodNames(o *k8s.Object, specHash string) []string {
	n := Replicas(o)
	switch o.Kind() {
	case "Pod":
		return []string{o.Name}
	case "StatefulSet":
		out := make([]string, n)
		for i := range out {
			out[i] = o.Name + "-" + strconv.Itoa(i)
		}
		return out
	case "DaemonSet":
		return []string{o.Name + "-" + suffix(specHash, 0)}
	}
	out := make([]string, n)
	for i := range out {
		out[i] = o.Name + "-" + specHash[:10] + "-" + suffix(specHash, i)
	}
	return out
}

// suffix derives a stable 5-character Kubernetes-style name suffix.
func suffix(specHash string, i int) string {
	const alphabet = "bcdfghjklmnpqrstvwxz2456789"
	sum := sha256.Sum256([]byte(specHash + "/" + strconv.Itoa(i)))
	b := make([]byte, 5)
	for j := range b {
		b[j] = alphabet[int(sum[j])%len(alphabet)]
	}
	return string(b)
}

// PodSpecHash returns the 16-character spec hash label of a workload,
// folding in any --dev-mount that applies to it.
func PodSpecHash(rel *k8s.Release, o *k8s.Object, devMounts []DevMount) (string, error) {
	full, err := k8s.SpecHash(rel, o)
	if err != nil {
		return "", err
	}
	tpl := k8s.PodTemplate(o)
	var extra []string
	for _, c := range tpl.Spec.Containers {
		for _, m := range devMounts {
			if m.matches(o, c.Name) {
				extra = append(extra, m.String())
			}
		}
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		sum := sha256.Sum256([]byte(full + "\n" + strings.Join(extra, "\n")))
		full = hex.EncodeToString(sum[:])
	}
	return k8s.ShortHash(full), nil
}

// TranslatePod builds the runtime Pod for one instance of workload o.
// ordinal is the StatefulSet ordinal (or -1). It does not touch the host;
// MaterializedVolume entries describe the files to write.
func TranslatePod(env *Env, rel *k8s.Release, o *k8s.Object, podName string, ordinal int, specHash string) (*PodInstance, error) {
	tpl := k8s.PodTemplate(o)
	if tpl == nil {
		return nil, fmt.Errorf("%s has no pod template", o.Key())
	}
	ps := &tpl.Spec
	labels := runtime.MergeLabels(
		runtime.OwnerLabels(env.Release, o.Namespace, WorkloadRef(o), specHash),
		map[string]string{runtime.LabelPod: podName, runtime.LabelRole: "workload"},
	)
	if ordinal >= 0 {
		labels[runtime.LabelOrdinal] = strconv.Itoa(ordinal)
	}
	inst := &PodInstance{Workload: o, PodName: podName, Ordinal: ordinal, SpecHash: specHash, Template: tpl}
	runtimeName := RuntimeName(env.Release, o.Namespace, podName)

	hostname := podName
	if ps.Hostname != "" {
		hostname = ps.Hostname
	}
	spec := runtime.PodSpec{
		Name:          runtimeName,
		Hostname:      hostname,
		Network:       env.Network,
		RestartPolicy: string(ps.RestartPolicy),
		Labels:        labels,
	}
	if spec.RestartPolicy == "" {
		spec.RestartPolicy = "Always"
	}
	if ps.HostNetwork {
		env.warn("hostNetwork is not supported; the Pod joins the project network", "workload", o.Key())
	}
	switch ps.DNSPolicy {
	case corev1.DNSDefault, corev1.DNSNone:
	default:
		if env.CtrlIP != "" {
			spec.DNSServers = []string{env.CtrlIP}
			spec.DNSSearch = []string{
				o.Namespace + ".svc." + ClusterDomain, "svc." + ClusterDomain, ClusterDomain,
			}
		}
	}
	if dc := ps.DNSConfig; dc != nil {
		spec.DNSServers = append(spec.DNSServers, dc.Nameservers...)
		spec.DNSSearch = append(spec.DNSSearch, dc.Searches...)
	}

	// Volumes.
	mountSrc := map[string]runtime.Mount{}
	for i := range ps.Volumes {
		v := &ps.Volumes[i]
		m, vol, mat, err := translateVolume(env, rel, o, podName, runtimeName, specHash, v)
		if err != nil {
			return nil, err
		}
		if m == nil {
			continue
		}
		mountSrc[v.Name] = *m
		if vol != nil {
			inst.Volumes = append(inst.Volumes, *vol)
		}
		if mat != nil {
			inst.Materialized = append(inst.Materialized, *mat)
		}
	}
	if sts, ok := o.Obj.(*appsv1.StatefulSet); ok {
		for i := range sts.Spec.VolumeClaimTemplates {
			ct := &sts.Spec.VolumeClaimTemplates[i]
			if _, dup := mountSrc[ct.Name]; dup {
				continue
			}
			claim := ct.Name + "-" + podName
			name := RuntimeName(env.Release, o.Namespace, claim)
			hash := k8s.ShortHash(hashJSON(ct.Spec))
			inst.Volumes = append(inst.Volumes, runtime.VolumeSpec{
				Name: name,
				Labels: runtime.MergeLabels(
					runtime.OwnerLabels(env.Release, o.Namespace, "persistentvolumeclaim/"+claim, hash),
					map[string]string{runtime.LabelRole: "pvc", runtime.LabelPod: podName},
				),
			})
			mountSrc[ct.Name] = runtime.Mount{Type: runtime.MountVolume, Source: name}
		}
	}

	devUsed := false
	for i := range ps.InitContainers {
		c, err := translateContainer(env, rel, o, podName, ps, &ps.InitContainers[i], mountSrc, true)
		if err != nil {
			return nil, err
		}
		spec.InitContainers = append(spec.InitContainers, *c)
	}
	for i := range ps.Containers {
		kc := &ps.Containers[i]
		c, err := translateContainer(env, rel, o, podName, ps, kc, mountSrc, false)
		if err != nil {
			return nil, err
		}
		for _, dm := range env.DevMounts {
			if !dm.matches(o, kc.Name) {
				continue
			}
			devUsed = true
			c.Mounts = replaceMount(c.Mounts, runtime.Mount{
				Type: runtime.MountBind, Source: dm.HostPath, Destination: dm.Dest, SELinuxLabel: selinux(env, "z"),
			})
		}
		for _, p := range kc.Ports {
			if p.HostPort > 0 {
				spec.Ports = append(spec.Ports, runtime.PortMapping{
					HostIP: p.HostIP, HostPort: p.HostPort, ContainerPort: p.ContainerPort, Protocol: protocol(p.Protocol),
				})
			}
		}
		spec.Containers = append(spec.Containers, *c)
	}
	if devUsed && env.Rootless {
		// Host files keep their owner inside the container.
		spec.UserNS = "keep-id"
	}
	inst.Spec = spec
	return inst, nil
}

func replaceMount(ms []runtime.Mount, m runtime.Mount) []runtime.Mount {
	out := ms[:0]
	for _, x := range ms {
		if x.Destination != m.Destination {
			out = append(out, x)
		}
	}
	return append(out, m)
}

func selinux(env *Env, label string) string {
	if env.SELinux {
		return label
	}
	return ""
}

func protocol(p corev1.Protocol) string {
	if p == "" {
		return "TCP"
	}
	return string(p)
}

// translateVolume maps one Pod volume to a mount source, plus a named
// volume to ensure or a ConfigMap/Secret payload to materialize.
func translateVolume(env *Env, rel *k8s.Release, o *k8s.Object, podName, runtimeName, specHash string,
	v *corev1.Volume) (*runtime.Mount, *runtime.VolumeSpec, *MaterializedVolume, error) {
	switch {
	case materializer.IsMaterialized(v):
		ref := materializer.VolumeRef{Release: env.Release, Namespace: o.Namespace, Pod: podName, Volume: v.Name}
		secret := materializer.IsSecretVolume(v)
		dir, err := env.Materializer.Dir(ref, secret)
		if err != nil {
			return nil, nil, nil, err
		}
		return &runtime.Mount{Type: runtime.MountBind, Source: dir, ReadOnly: true, SELinuxLabel: selinux(env, "Z")},
			nil, &MaterializedVolume{Ref: ref, Volume: v}, nil
	case v.EmptyDir != nil:
		name := runtimeName + "_" + v.Name
		vs := &runtime.VolumeSpec{
			Name: name,
			Labels: runtime.MergeLabels(
				runtime.OwnerLabels(env.Release, o.Namespace, WorkloadRef(o), specHash),
				map[string]string{runtime.LabelRole: "emptydir", runtime.LabelPod: podName},
			),
		}
		if v.EmptyDir.Medium == corev1.StorageMediumMemory {
			vs.Medium = "Memory"
			if v.EmptyDir.SizeLimit != nil {
				vs.SizeBytes = v.EmptyDir.SizeLimit.Value()
			}
		}
		return &runtime.Mount{Type: runtime.MountVolume, Source: name}, vs, nil, nil
	case v.PersistentVolumeClaim != nil:
		claim := v.PersistentVolumeClaim.ClaimName
		name := RuntimeName(env.Release, o.Namespace, claim)
		hash := k8s.ShortHash(hashJSON(claim))
		if pvc := rel.Lookup("PersistentVolumeClaim", o.Namespace, claim); pvc != nil {
			if p, ok := pvc.Obj.(*corev1.PersistentVolumeClaim); ok {
				hash = k8s.ShortHash(hashJSON(p.Spec))
			}
		}
		vs := &runtime.VolumeSpec{
			Name: name,
			Labels: runtime.MergeLabels(
				runtime.OwnerLabels(env.Release, o.Namespace, "persistentvolumeclaim/"+claim, hash),
				map[string]string{runtime.LabelRole: "pvc"},
			),
		}
		return &runtime.Mount{Type: runtime.MountVolume, Source: name, ReadOnly: v.PersistentVolumeClaim.ReadOnly}, vs, nil, nil
	case v.HostPath != nil:
		return &runtime.Mount{Type: runtime.MountBind, Source: v.HostPath.Path}, nil, nil, nil
	}
	env.warn("unsupported volume type; volume is not mounted", "workload", o.Key(), "volume", v.Name)
	return nil, nil, nil, nil
}

func hashJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		b = []byte(fmt.Sprintf("%#v", v))
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func translateContainer(env *Env, rel *k8s.Release, o *k8s.Object, podName string, ps *corev1.PodSpec, kc *corev1.Container,
	mounts map[string]runtime.Mount, isInit bool) (*runtime.ContainerSpec, error) {
	envVars, err := containerEnv(env, rel, o, podName, kc)
	if err != nil {
		return nil, err
	}
	c := &runtime.ContainerSpec{
		Name:       kc.Name,
		Image:      kc.Image,
		Command:    expandAll(kc.Command, envVars),
		Args:       expandAll(kc.Args, envVars),
		Env:        envVars,
		WorkingDir: kc.WorkingDir,
		PullPolicy: string(kc.ImagePullPolicy),
	}
	if c.PullPolicy == "" {
		c.PullPolicy = "IfNotPresent"
		if strings.HasSuffix(kc.Image, ":latest") || !strings.Contains(lastSegment(kc.Image), ":") {
			c.PullPolicy = "Always"
		}
	}
	for _, vm := range kc.VolumeMounts {
		src, ok := mounts[vm.Name]
		if !ok {
			env.warn("volumeMount references an unknown or unsupported volume", "workload", o.Key(),
				"container", kc.Name, "volume", vm.Name)
			continue
		}
		m := src
		m.Destination = vm.MountPath
		m.SubPath = vm.SubPath
		m.ReadOnly = src.ReadOnly || vm.ReadOnly
		c.Mounts = append(c.Mounts, m)
	}
	c.Security = securityContext(ps.SecurityContext, kc.SecurityContext)
	c.Resources = resources(kc.Resources)
	if !isInit && kc.LivenessProbe != nil {
		hc, err := livenessHealthCheck(kc, kc.LivenessProbe)
		if err != nil {
			env.warn("livenessProbe not mapped to a runtime healthcheck", "workload", o.Key(), "container", kc.Name, "reason", err.Error())
		} else {
			c.HealthCheck = hc
		}
	}
	return c, nil
}

func lastSegment(image string) string {
	if i := strings.LastIndex(image, "/"); i >= 0 {
		return image[i+1:]
	}
	return image
}

// containerEnv resolves env and envFrom, expanding $(VAR) references.
func containerEnv(env *Env, rel *k8s.Release, o *k8s.Object, podName string, kc *corev1.Container) (map[string]string, error) {
	out := map[string]string{}
	for _, ef := range kc.EnvFrom {
		switch {
		case ef.ConfigMapRef != nil:
			obj := rel.Lookup("ConfigMap", o.Namespace, ef.ConfigMapRef.Name)
			if obj == nil {
				if optionalRef(ef.ConfigMapRef.Optional) {
					continue
				}
				return nil, fmt.Errorf("%s container %s: envFrom ConfigMap %q not found", o.Key(), kc.Name, ef.ConfigMapRef.Name)
			}
			cm, _ := obj.Obj.(*corev1.ConfigMap)
			if cm != nil {
				for k, v := range cm.Data {
					out[ef.Prefix+k] = v
				}
			}
		case ef.SecretRef != nil:
			obj := rel.Lookup("Secret", o.Namespace, ef.SecretRef.Name)
			if obj == nil {
				if optionalRef(ef.SecretRef.Optional) {
					continue
				}
				return nil, fmt.Errorf("%s container %s: envFrom Secret %q not found", o.Key(), kc.Name, ef.SecretRef.Name)
			}
			if s, _ := obj.Obj.(*corev1.Secret); s != nil {
				for k, v := range materializer.SecretData(s) {
					out[ef.Prefix+k] = string(v)
				}
			}
		}
	}
	for _, e := range kc.Env {
		if e.ValueFrom == nil {
			out[e.Name] = expand(e.Value, out)
			continue
		}
		v, ok, err := envValueFrom(env, rel, o, podName, kc, e.ValueFrom)
		if err != nil {
			return nil, err
		}
		if ok {
			out[e.Name] = v
		}
	}
	return out, nil
}

func optionalRef(b *bool) bool { return b != nil && *b }

func envValueFrom(env *Env, rel *k8s.Release, o *k8s.Object, podName string, kc *corev1.Container, vf *corev1.EnvVarSource) (string, bool, error) {
	switch {
	case vf.ConfigMapKeyRef != nil:
		r := vf.ConfigMapKeyRef
		if obj := rel.Lookup("ConfigMap", o.Namespace, r.Name); obj != nil {
			if cm, _ := obj.Obj.(*corev1.ConfigMap); cm != nil {
				if v, ok := cm.Data[r.Key]; ok {
					return v, true, nil
				}
			}
		}
		if optionalRef(r.Optional) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("%s container %s: ConfigMap key %s/%s not found", o.Key(), kc.Name, r.Name, r.Key)
	case vf.SecretKeyRef != nil:
		r := vf.SecretKeyRef
		if obj := rel.Lookup("Secret", o.Namespace, r.Name); obj != nil {
			if s, _ := obj.Obj.(*corev1.Secret); s != nil {
				if v, ok := materializer.SecretData(s)[r.Key]; ok {
					return string(v), true, nil
				}
			}
		}
		if optionalRef(r.Optional) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("%s container %s: Secret key %s/%s not found", o.Key(), kc.Name, r.Name, r.Key)
	case vf.FieldRef != nil:
		tpl := k8s.PodTemplate(o)
		switch p := vf.FieldRef.FieldPath; {
		case p == "metadata.name":
			return podName, true, nil
		case p == "metadata.namespace":
			return o.Namespace, true, nil
		case p == "spec.nodeName":
			return "localhost", true, nil
		case p == "spec.serviceAccountName":
			return tpl.Spec.ServiceAccountName, true, nil
		case strings.HasPrefix(p, "metadata.labels['") && strings.HasSuffix(p, "']"):
			return tpl.Labels[p[len("metadata.labels['"):len(p)-2]], true, nil
		case strings.HasPrefix(p, "metadata.annotations['") && strings.HasSuffix(p, "']"):
			return tpl.Annotations[p[len("metadata.annotations['"):len(p)-2]], true, nil
		default:
			env.warn("env fieldRef is not supported; variable left unset", "workload", o.Key(), "container", kc.Name, "fieldPath", p)
			return "", false, nil
		}
	case vf.ResourceFieldRef != nil:
		env.warn("env resourceFieldRef is not supported; variable left unset", "workload", o.Key(), "container", kc.Name)
	}
	return "", false, nil
}

// expand implements Kubernetes $(VAR) expansion: defined variables are
// substituted, $$ escapes, and unknown references are left verbatim.
func expand(s string, vars map[string]string) string {
	if !strings.Contains(s, "$") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '$' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		switch s[i+1] {
		case '$':
			b.WriteByte('$')
			i++
		case '(':
			end := strings.IndexByte(s[i+2:], ')')
			if end < 0 {
				b.WriteString(s[i:])
				return b.String()
			}
			name := s[i+2 : i+2+end]
			if v, ok := vars[name]; ok {
				b.WriteString(v)
			} else {
				b.WriteString(s[i : i+3+end])
			}
			i += 2 + end
		default:
			b.WriteByte('$')
		}
	}
	return b.String()
}

func expandAll(in []string, vars map[string]string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = expand(s, vars)
	}
	return out
}

func securityContext(pod *corev1.PodSecurityContext, c *corev1.SecurityContext) runtime.SecurityContext {
	var uid, gid *int64
	var seccomp *corev1.SeccompProfile
	if pod != nil {
		uid, gid, seccomp = pod.RunAsUser, pod.RunAsGroup, pod.SeccompProfile
	}
	var out runtime.SecurityContext
	if c != nil {
		if c.RunAsUser != nil {
			uid = c.RunAsUser
		}
		if c.RunAsGroup != nil {
			gid = c.RunAsGroup
		}
		if c.SeccompProfile != nil {
			seccomp = c.SeccompProfile
		}
		if c.ReadOnlyRootFilesystem != nil {
			out.ReadOnlyRootFilesystem = *c.ReadOnlyRootFilesystem
		}
		if c.Privileged != nil {
			out.Privileged = *c.Privileged
		}
		if c.AllowPrivilegeEscalation != nil && !*c.AllowPrivilegeEscalation {
			out.NoNewPrivileges = true
		}
		if c.Capabilities != nil {
			for _, cp := range c.Capabilities.Add {
				out.CapAdd = append(out.CapAdd, capName(cp))
			}
			for _, cp := range c.Capabilities.Drop {
				out.CapDrop = append(out.CapDrop, capName(cp))
			}
		}
	}
	switch {
	case uid != nil && gid != nil:
		out.User = strconv.FormatInt(*uid, 10) + ":" + strconv.FormatInt(*gid, 10)
	case uid != nil:
		out.User = strconv.FormatInt(*uid, 10)
	case gid != nil:
		out.User = "0:" + strconv.FormatInt(*gid, 10)
	}
	if seccomp != nil {
		switch seccomp.Type {
		case corev1.SeccompProfileTypeUnconfined:
			out.SeccompProfile = "unconfined"
		case corev1.SeccompProfileTypeLocalhost:
			if seccomp.LocalhostProfile != nil {
				out.SeccompProfile = *seccomp.LocalhostProfile
			}
		}
	}
	return out
}

func capName(c corev1.Capability) string {
	s := strings.ToUpper(string(c))
	if s == "ALL" || strings.HasPrefix(s, "CAP_") {
		return s
	}
	return "CAP_" + s
}

func resources(r corev1.ResourceRequirements) runtime.Resources {
	var out runtime.Resources
	if q, ok := r.Limits[corev1.ResourceCPU]; ok && !q.IsZero() {
		out.CPUPeriod = 100000
		out.CPUQuota = q.MilliValue() * 100
		if out.CPUQuota < 1000 {
			out.CPUQuota = 1000
		}
	}
	if q, ok := r.Limits[corev1.ResourceMemory]; ok && !q.IsZero() {
		out.MemoryLimit = q.Value()
	}
	return out
}

// containerPort resolves a probe or Service port (number or name).
func containerPort(c *corev1.Container, p intstr.IntOrString) (int32, error) {
	if p.Type == intstr.Int {
		return p.IntVal, nil
	}
	for _, cp := range c.Ports {
		if cp.Name == p.StrVal {
			return cp.ContainerPort, nil
		}
	}
	if n, err := strconv.Atoi(p.StrVal); err == nil {
		return int32(n), nil //nolint:gosec // port numbers fit in int32
	}
	return 0, fmt.Errorf("container %s has no port named %q", c.Name, p.StrVal)
}

func seconds(n int32, def int32) time.Duration {
	if n <= 0 {
		n = def
	}
	return time.Duration(n) * time.Second
}

// livenessHealthCheck maps a livenessProbe to a native runtime
// healthcheck that restarts the container on failure. httpGet and
// tcpSocket checks run inside the container with wget/curl/nc.
func livenessHealthCheck(c *corev1.Container, p *corev1.Probe) (*runtime.HealthCheck, error) {
	hc := &runtime.HealthCheck{
		Interval:    seconds(p.PeriodSeconds, 10),
		Timeout:     seconds(p.TimeoutSeconds, 1),
		StartPeriod: time.Duration(p.InitialDelaySeconds) * time.Second,
		Retries:     int(p.FailureThreshold),
		OnFailure:   "restart",
	}
	if hc.Retries <= 0 {
		hc.Retries = 3
	}
	if sp := c.StartupProbe; sp != nil {
		// Liveness starts only after the startup budget, as in Kubernetes.
		budget := time.Duration(sp.InitialDelaySeconds)*time.Second +
			seconds(sp.PeriodSeconds, 10)*time.Duration(max(sp.FailureThreshold, 3))
		hc.StartPeriod = max(hc.StartPeriod, budget)
	}
	t := strconv.Itoa(int(hc.Timeout / time.Second))
	switch {
	case p.Exec != nil:
		if len(p.Exec.Command) == 0 {
			return nil, fmt.Errorf("empty exec command")
		}
		hc.Test = append([]string{"CMD"}, p.Exec.Command...)
	case p.HTTPGet != nil:
		port, err := containerPort(c, p.HTTPGet.Port)
		if err != nil {
			return nil, err
		}
		host := p.HTTPGet.Host
		if host == "" {
			host = "127.0.0.1"
		}
		scheme := "http"
		if p.HTTPGet.Scheme == corev1.URISchemeHTTPS {
			scheme = "https"
		}
		path := p.HTTPGet.Path
		if path == "" {
			path = "/"
		}
		u := shellQuote(fmt.Sprintf("%s://%s:%d%s", scheme, host, port, path))
		hc.Test = []string{"CMD-SHELL", fmt.Sprintf(
			"wget -q -T %s -O /dev/null --no-check-certificate %s 2>/dev/null || wget -q -T %s -O /dev/null %s || curl -fsSk -m %s -o /dev/null %s",
			t, u, t, u, t, u)}
	case p.TCPSocket != nil:
		port, err := containerPort(c, p.TCPSocket.Port)
		if err != nil {
			return nil, err
		}
		host := p.TCPSocket.Host
		if host == "" {
			host = "127.0.0.1"
		}
		hc.Test = []string{"CMD-SHELL", fmt.Sprintf("nc -z -w %s %s %d", t, host, port)}
	default:
		return nil, fmt.Errorf("only exec, httpGet and tcpSocket liveness probes map to runtime healthchecks")
	}
	return hc, nil
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
