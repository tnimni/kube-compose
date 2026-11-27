package k8s

import (
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/labels"
)

// Ref is a reference from one object to another by kind and name within
// the referencing object's namespace.
type Ref struct {
	Kind     string
	Name     string
	Optional bool
	// Via describes where the reference appears, e.g. "volume content".
	Via string
}

// PodTemplate returns the pod template of a workload object, or nil.
func PodTemplate(o *Object) *corev1.PodTemplateSpec {
	switch v := o.Obj.(type) {
	case *appsv1.Deployment:
		return &v.Spec.Template
	case *appsv1.StatefulSet:
		return &v.Spec.Template
	case *appsv1.DaemonSet:
		return &v.Spec.Template
	case *appsv1.ReplicaSet:
		return &v.Spec.Template
	case *batchv1.Job:
		return &v.Spec.Template
	case *batchv1.CronJob:
		return &v.Spec.JobTemplate.Spec.Template
	case *corev1.Pod:
		return &corev1.PodTemplateSpec{ObjectMeta: v.ObjectMeta, Spec: v.Spec}
	}
	return nil
}

// References returns the objects o refers to: ConfigMaps, Secrets and
// PVCs for pod workloads, and backend Services for Ingresses.
func References(o *Object) []Ref {
	if tpl := PodTemplate(o); tpl != nil {
		return podSpecRefs(&tpl.Spec)
	}
	if ing, ok := o.Obj.(*networkingv1.Ingress); ok {
		return ingressRefs(ing)
	}
	return nil
}

func optional(b *bool) bool { return b != nil && *b }

func podSpecRefs(spec *corev1.PodSpec) []Ref {
	var refs []Ref
	for _, v := range spec.Volumes {
		via := "volume " + v.Name
		switch {
		case v.ConfigMap != nil:
			refs = append(refs, Ref{Kind: "ConfigMap", Name: v.ConfigMap.Name, Optional: optional(v.ConfigMap.Optional), Via: via})
		case v.Secret != nil:
			refs = append(refs, Ref{Kind: "Secret", Name: v.Secret.SecretName, Optional: optional(v.Secret.Optional), Via: via})
		case v.PersistentVolumeClaim != nil:
			refs = append(refs, Ref{Kind: "PersistentVolumeClaim", Name: v.PersistentVolumeClaim.ClaimName, Via: via})
		case v.Projected != nil:
			for _, s := range v.Projected.Sources {
				if s.ConfigMap != nil {
					refs = append(refs, Ref{Kind: "ConfigMap", Name: s.ConfigMap.Name, Optional: optional(s.ConfigMap.Optional), Via: via})
				}
				if s.Secret != nil {
					refs = append(refs, Ref{Kind: "Secret", Name: s.Secret.Name, Optional: optional(s.Secret.Optional), Via: via})
				}
			}
		}
	}
	for _, ps := range spec.ImagePullSecrets {
		refs = append(refs, Ref{Kind: "Secret", Name: ps.Name, Optional: true, Via: "imagePullSecrets"})
	}
	all := make([]corev1.Container, 0, len(spec.InitContainers)+len(spec.Containers))
	all = append(all, spec.InitContainers...)
	all = append(all, spec.Containers...)
	for _, c := range all {
		for _, ef := range c.EnvFrom {
			via := "container " + c.Name + " envFrom"
			if ef.ConfigMapRef != nil {
				refs = append(refs, Ref{Kind: "ConfigMap", Name: ef.ConfigMapRef.Name, Optional: optional(ef.ConfigMapRef.Optional), Via: via})
			}
			if ef.SecretRef != nil {
				refs = append(refs, Ref{Kind: "Secret", Name: ef.SecretRef.Name, Optional: optional(ef.SecretRef.Optional), Via: via})
			}
		}
		for _, e := range c.Env {
			if e.ValueFrom == nil {
				continue
			}
			via := "container " + c.Name + " env " + e.Name
			if r := e.ValueFrom.ConfigMapKeyRef; r != nil {
				refs = append(refs, Ref{Kind: "ConfigMap", Name: r.Name, Optional: optional(r.Optional), Via: via})
			}
			if r := e.ValueFrom.SecretKeyRef; r != nil {
				refs = append(refs, Ref{Kind: "Secret", Name: r.Name, Optional: optional(r.Optional), Via: via})
			}
		}
	}
	return refs
}

func ingressRefs(ing *networkingv1.Ingress) []Ref {
	var refs []Ref
	addBackend := func(b *networkingv1.IngressBackend, via string) {
		if b != nil && b.Service != nil {
			refs = append(refs, Ref{Kind: "Service", Name: b.Service.Name, Via: via})
		}
	}
	addBackend(ing.Spec.DefaultBackend, "defaultBackend")
	for _, r := range ing.Spec.Rules {
		if r.HTTP == nil {
			continue
		}
		for _, p := range r.HTTP.Paths {
			addBackend(&p.Backend, "rule "+r.Host+p.Path)
		}
	}
	for _, t := range ing.Spec.TLS {
		if t.SecretName != "" {
			// kube-compose can self-sign or use ACME when the Secret is absent.
			refs = append(refs, Ref{Kind: "Secret", Name: t.SecretName, Optional: true, Via: "tls"})
		}
	}
	return refs
}

// SelectsWorkload reports whether Service svc selects the pods of
// workload w (same namespace, non-empty selector matching template labels).
func SelectsWorkload(svc *corev1.Service, svcNamespace string, w *Object) bool {
	if len(svc.Spec.Selector) == 0 || svcNamespace != w.Namespace {
		return false
	}
	tpl := PodTemplate(w)
	if tpl == nil {
		return false
	}
	return labels.SelectorFromSet(svc.Spec.Selector).Matches(labels.Set(tpl.Labels))
}
