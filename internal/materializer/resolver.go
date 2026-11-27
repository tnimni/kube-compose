package materializer

import (
	corev1 "k8s.io/api/core/v1"

	"github.com/kube-compose/kube-compose/internal/k8s"
)

// ReleaseResolver resolves ConfigMaps and Secrets from a decoded release
// within one namespace.
type ReleaseResolver struct {
	Release   *k8s.Release
	Namespace string
}

// ConfigMap implements Resolver.
func (r ReleaseResolver) ConfigMap(name string) *corev1.ConfigMap {
	if o := r.Release.Lookup("ConfigMap", r.Namespace, name); o != nil {
		if cm, ok := o.Obj.(*corev1.ConfigMap); ok {
			return cm
		}
	}
	return nil
}

// Secret implements Resolver.
func (r ReleaseResolver) Secret(name string) *corev1.Secret {
	if o := r.Release.Lookup("Secret", r.Namespace, name); o != nil {
		if s, ok := o.Obj.(*corev1.Secret); ok {
			return s
		}
	}
	return nil
}
