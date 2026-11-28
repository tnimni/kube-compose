package k8s

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"

	"github.com/kube-compose/kube-compose/internal/helm"
)

// Status is the kube-compose support tier of an object or field.
type Status string

// Support tiers.
const (
	Supported   Status = "Supported"
	Degraded    Status = "Degraded"
	Unsupported Status = "Unsupported"
)

// Severity is how loudly a diagnostic is reported.
type Severity string

// Severities.
const (
	SeverityInfo  Severity = "INFO"
	SeverityWarn  Severity = "WARN"
	SeverityError Severity = "ERROR"
)

// Diagnostic is one linter finding.
type Diagnostic struct {
	Status   Status
	Severity Severity
	// Object is the Object.Key() concerned, or "" for template findings.
	Object string
	// Path is the template path (with :line:col when known).
	Path    string
	Message string
}

func (d Diagnostic) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%-5s [%s]", d.Severity, d.Status)
	if d.Object != "" {
		b.WriteString(" " + d.Object)
	}
	if d.Path != "" {
		b.WriteString(" (" + d.Path + ")")
	}
	if d.Message != "" {
		b.WriteString(": " + d.Message)
	}
	return b.String()
}

// Report is the result of Lint.
type Report struct {
	Diagnostics []Diagnostic
}

// Count returns the number of diagnostics with status s.
func (r *Report) Count(s Status) int {
	n := 0
	for _, d := range r.Diagnostics {
		if d.Status == s {
			n++
		}
	}
	return n
}

// Ignored returns diagnostics for objects and fields that kube-compose
// does not apply (Unsupported), for `lint --ignored`.
func (r *Report) Ignored() []Diagnostic {
	var out []Diagnostic
	for _, d := range r.Diagnostics {
		if d.Status == Unsupported {
			out = append(out, d)
		}
	}
	return out
}

// ErrStrict is returned by Report.Err when --strict rejects a chart.
var ErrStrict = errors.New("chart uses resources or fields unsupported by kube-compose")

// Err returns an error if the report contains ERROR diagnostics or, when
// strict, any Unsupported diagnostic.
func (r *Report) Err(strict bool) error {
	var errs, unsupported int
	for _, d := range r.Diagnostics {
		if d.Severity == SeverityError {
			errs++
		}
		if d.Status == Unsupported {
			unsupported++
		}
	}
	switch {
	case errs > 0:
		return fmt.Errorf("lint found %d error(s)", errs)
	case strict && unsupported > 0:
		return fmt.Errorf("%w: %d unsupported item(s) (--strict)", ErrStrict, unsupported)
	}
	return nil
}

// Write prints the non-INFO diagnostics (all when verbose) one per line.
func (r *Report) Write(w io.Writer, verbose bool) error {
	for _, d := range r.Diagnostics {
		if !verbose && d.Severity == SeverityInfo {
			continue
		}
		if _, err := fmt.Fprintln(w, d.String()); err != nil {
			return err
		}
	}
	return nil
}

// unsupportedKinds are accepted in charts but never applied.
var unsupportedKinds = map[string]string{
	"HorizontalPodAutoscaler": "autoscaling is not available; replicas stay as declared",
	"PodDisruptionBudget":     "no voluntary evictions happen outside Kubernetes",
	"Role":                    "RBAC is not enforced (no API server)",
	"ClusterRole":             "RBAC is not enforced (no API server)",
	"RoleBinding":             "RBAC is not enforced (no API server)",
	"ClusterRoleBinding":      "RBAC is not enforced (no API server)",
	"PriorityClass":           "scheduling priority does not apply on a single node",
	"NetworkPolicy":           "network policies are not enforced",
	"ResourceQuota":           "quotas are not enforced",
	"LimitRange":              "limit ranges are not enforced",
	"CronJob":                 "CronJobs are not scheduled",
}

// Lint checks rel for kube-compose compatibility. Every object gets one
// kind-level diagnostic plus field-level findings; template sources are
// scanned for Helm's `lookup`. Missing references from plan (if non-nil)
// are reported as errors.
func Lint(rel *Release, plan *Plan) *Report {
	r := &Report{}
	for _, o := range rel.All() {
		r.Diagnostics = append(r.Diagnostics, lintObject(o)...)
	}
	r.Diagnostics = append(r.Diagnostics, DetectLookup(rel.Templates)...)
	if plan != nil {
		for _, m := range plan.Missing {
			r.Diagnostics = append(r.Diagnostics, Diagnostic{
				Status: Supported, Severity: SeverityError, Object: m.From.Key(), Path: m.From.Path,
				Message: fmt.Sprintf("references missing %s %q (%s)", m.Ref.Kind, m.Ref.Name, m.Ref.Via),
			})
		}
	}
	return r
}

func lintObject(o *Object) []Diagnostic {
	diag := func(st Status, sev Severity, msg string) Diagnostic {
		return Diagnostic{Status: st, Severity: sev, Object: o.Key(), Path: o.Path, Message: msg}
	}
	var out []Diagnostic
	kind := o.Kind()

	switch {
	case !o.Typed():
		out = append(out, diag(Unsupported, SeverityWarn,
			fmt.Sprintf("%s is not a supported Kubernetes type; ignored", o.GVK.String())))
		return out
	case unsupportedKinds[kind] != "":
		out = append(out, diag(Unsupported, SeverityWarn, "ignored: "+unsupportedKinds[kind]))
		return out
	case kind == "ServiceAccount":
		out = append(out, diag(Degraded, SeverityInfo, "created for reference only; no API token is mounted"))
	case kind == "ReplicaSet":
		out = append(out, diag(Degraded, SeverityWarn, "bare ReplicaSet is run like a Deployment without rollout history"))
	default:
		if _, ok := kindStage[kind]; ok {
			out = append(out, diag(Supported, SeverityInfo, ""))
		} else {
			out = append(out, diag(Unsupported, SeverityWarn, kind+" is not supported by kube-compose; ignored"))
			return out
		}
	}

	if o.StrictErr != nil {
		out = append(out, diag(Degraded, SeverityWarn, "unknown or duplicate fields ignored: "+o.StrictErr.Error()))
	}
	if o.Hook != nil {
		out = append(out, lintHook(o, diag)...)
	}
	if svc, ok := o.Obj.(*corev1.Service); ok {
		switch svc.Spec.Type {
		case corev1.ServiceTypeNodePort, corev1.ServiceTypeLoadBalancer:
			out = append(out, diag(Unsupported, SeverityWarn, fmt.Sprintf(
				"type %s: node ports are not published on the host; the Service works inside the release", svc.Spec.Type)))
		case corev1.ServiceTypeExternalName:
			out = append(out, diag(Unsupported, SeverityWarn, "type ExternalName is not resolved"))
		}
	}
	if ing, ok := o.Obj.(*networkingv1.Ingress); ok {
		for _, t := range ing.Spec.TLS {
			if t.SecretName != "" {
				out = append(out, diag(Degraded, SeverityWarn,
					"tls.secretName is ignored: HTTPS serves a self-signed certificate"))
				break
			}
		}
	}
	if ss, ok := o.Obj.(*appsv1.StatefulSet); ok && ss.Spec.PodManagementPolicy == appsv1.ParallelPodManagement {
		out = append(out, diag(Degraded, SeverityInfo, "podManagementPolicy Parallel still starts pods in ordinal order"))
	}
	if tpl := PodTemplate(o); tpl != nil {
		out = append(out, lintPodSpec(&tpl.Spec, diag)...)
	}
	return out
}

func lintHook(o *Object, diag func(Status, Severity, string) Diagnostic) []Diagnostic {
	var out []Diagnostic
	for _, ev := range o.Hook.Events {
		switch ev {
		case helm.HookPreInstall, helm.HookPostInstall, helm.HookPreUpgrade, helm.HookPostUpgrade,
			helm.HookPreRollback, helm.HookPostRollback:
		default:
			out = append(out, diag(Degraded, SeverityWarn, fmt.Sprintf("hook event %q is not executed by kube-compose", ev)))
		}
	}
	return out
}

func lintPodSpec(spec *corev1.PodSpec, diag func(Status, Severity, string) Diagnostic) []Diagnostic {
	var out []Diagnostic
	ignored := func(field string) {
		out = append(out, diag(Unsupported, SeverityWarn, "spec.template.spec."+field+" ignored: single-node runtime has no scheduler"))
	}
	if spec.Affinity != nil {
		ignored("affinity")
	}
	if len(spec.NodeSelector) > 0 {
		ignored("nodeSelector")
	}
	if len(spec.Tolerations) > 0 {
		ignored("tolerations")
	}
	if len(spec.TopologySpreadConstraints) > 0 {
		ignored("topologySpreadConstraints")
	}
	if spec.PriorityClassName != "" {
		ignored("priorityClassName")
	}
	if spec.NodeName != "" {
		ignored("nodeName")
	}
	if spec.HostNetwork {
		out = append(out, diag(Degraded, SeverityWarn, "hostNetwork is not supported; the pod uses the project network"))
	}
	for _, v := range spec.Volumes {
		switch {
		case v.EmptyDir != nil, v.ConfigMap != nil, v.Secret != nil, v.PersistentVolumeClaim != nil, v.Projected != nil:
		case v.HostPath != nil:
			out = append(out, diag(Degraded, SeverityWarn, fmt.Sprintf("volume %q: hostPath is bind-mounted from the local host", v.Name)))
		default:
			out = append(out, diag(Unsupported, SeverityWarn, fmt.Sprintf("volume %q: volume type is not supported; ignored", v.Name)))
		}
		if v.Projected != nil {
			for _, s := range v.Projected.Sources {
				if s.ServiceAccountToken != nil || s.DownwardAPI != nil || s.ClusterTrustBundle != nil {
					out = append(out, diag(Unsupported, SeverityWarn, fmt.Sprintf("volume %q: only configMap and secret projections are supported", v.Name)))
					break
				}
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Message < out[j].Message })
	return out
}
