// Package k8s decodes rendered manifests into typed k8s.io/api objects,
// lints them for kube-compose compatibility and plans their apply order.
package k8s

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"

	"github.com/kube-compose/kube-compose/internal/helm"
)

var (
	scheme = runtime.NewScheme()
	// strictDecoder rejects unknown and duplicate fields but still returns
	// the decoded object alongside a strict decoding error.
	strictDecoder runtime.Decoder
)

func init() {
	for _, add := range []func(*runtime.Scheme) error{
		corev1.AddToScheme,
		appsv1.AddToScheme,
		batchv1.AddToScheme,
		networkingv1.AddToScheme,
		autoscalingv1.AddToScheme,
		autoscalingv2.AddToScheme,
		policyv1.AddToScheme,
		rbacv1.AddToScheme,
		schedulingv1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			panic(err)
		}
	}
	strictDecoder = serializer.NewCodecFactory(scheme, serializer.EnableStrict).UniversalDeserializer()
}

// Object is one decoded Kubernetes manifest.
type Object struct {
	// Path is the chart-relative template that produced the object.
	Path string
	GVK  schema.GroupVersionKind
	// Name and Namespace come from metadata; Namespace is defaulted to
	// the release namespace for namespaced kinds.
	Name      string
	Namespace string
	// Obj is a typed k8s.io/api object, or *unstructured.Unstructured for
	// kinds not registered in the scheme (CRDs, unknown versions).
	Obj runtime.Object
	// Hook is set for Helm hook resources.
	Hook *helm.Hook
	// StrictErr records unknown or duplicate fields found while decoding.
	StrictErr error
}

// Typed reports whether the object decoded into a k8s.io/api type.
func (o *Object) Typed() bool {
	_, u := o.Obj.(*unstructured.Unstructured)
	return !u
}

// Kind returns the object's kind.
func (o *Object) Kind() string { return o.GVK.Kind }

// Key uniquely identifies an object as "Kind/namespace/name" (or
// "Kind/name" for cluster-scoped kinds).
func (o *Object) Key() string {
	if o.Namespace == "" {
		return o.GVK.Kind + "/" + o.Name
	}
	return o.GVK.Kind + "/" + o.Namespace + "/" + o.Name
}

var clusterScoped = map[string]bool{
	"Namespace":                true,
	"ClusterRole":              true,
	"ClusterRoleBinding":       true,
	"PriorityClass":            true,
	"PersistentVolume":         true,
	"StorageClass":             true,
	"CustomResourceDefinition": true,
	"IngressClass":             true,
	"Node":                     true,
}

// Release is a decoded, rendered Helm release.
type Release struct {
	Name      string
	Namespace string
	// Objects are non-hook resources in render (Helm install) order.
	Objects []*Object
	// Hooks are hook resources sorted by weight, then name.
	Hooks []*Object
	// Templates maps template paths to raw template source.
	Templates map[string]string
}

// All returns objects followed by hooks.
func (r *Release) All() []*Object {
	out := make([]*Object, 0, len(r.Objects)+len(r.Hooks))
	out = append(out, r.Objects...)
	return append(out, r.Hooks...)
}

// DecodeRendered decodes every manifest and hook of a rendered release.
func DecodeRendered(r *helm.Rendered) (*Release, error) {
	rel := &Release{Name: r.ReleaseName, Namespace: r.Namespace, Templates: r.Templates}
	seen := map[string]string{}
	add := func(o *Object) error {
		if prev, ok := seen[o.Key()]; ok {
			return fmt.Errorf("duplicate object %s in %s (first defined in %s)", o.Key(), o.Path, prev)
		}
		seen[o.Key()] = o.Path
		return nil
	}
	for _, m := range r.Manifests {
		objs, err := Decode(m.Path, []byte(m.Content), r.Namespace)
		if err != nil {
			return nil, err
		}
		for _, o := range objs {
			if err := add(o); err != nil {
				return nil, err
			}
			rel.Objects = append(rel.Objects, o)
		}
	}
	for i := range r.Hooks {
		h := r.Hooks[i]
		objs, err := Decode(h.Path, []byte(h.Manifest), r.Namespace)
		if err != nil {
			return nil, err
		}
		if len(objs) != 1 {
			return nil, fmt.Errorf("hook %s/%s in %s: expected exactly one document, got %d", h.Kind, h.Name, h.Path, len(objs))
		}
		objs[0].Hook = &h
		// Hooks are recreated per event, so they share no identity with
		// regular objects, but two hooks with the same identity collide.
		if err := add(objs[0]); err != nil {
			return nil, err
		}
		rel.Hooks = append(rel.Hooks, objs[0])
	}
	return rel, nil
}

// SplitDocuments splits a multi-document YAML stream, dropping documents
// that are empty or contain only comments.
func SplitDocuments(data []byte) ([][]byte, error) {
	rd := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	var docs [][]byte
	for {
		doc, err := rd.Read()
		if errors.Is(err, io.EOF) {
			return docs, nil
		}
		if err != nil {
			return nil, err
		}
		if isEmptyDoc(doc) {
			continue
		}
		docs = append(docs, doc)
	}
}

func isEmptyDoc(doc []byte) bool {
	for _, line := range strings.Split(string(doc), "\n") {
		t := strings.TrimSpace(line)
		if t == "" || t == "---" || strings.HasPrefix(t, "#") {
			continue
		}
		return false
	}
	return true
}

// Decode splits and decodes a (possibly multi-document) manifest. path
// labels errors; defaultNamespace is applied to namespaced objects that
// do not set metadata.namespace. A v1 List is flattened into its items.
func Decode(path string, data []byte, defaultNamespace string) ([]*Object, error) {
	docs, err := SplitDocuments(data)
	if err != nil {
		return nil, fmt.Errorf("%s: split YAML: %w", path, err)
	}
	var out []*Object
	for i, doc := range docs {
		objs, err := decodeDoc(path, doc, defaultNamespace)
		if err != nil {
			return nil, fmt.Errorf("%s (document %d): %w", path, i+1, err)
		}
		out = append(out, objs...)
	}
	return out, nil
}

func decodeDoc(path string, doc []byte, defaultNamespace string) ([]*Object, error) {
	js, err := yaml.YAMLToJSON(doc)
	if err != nil {
		return nil, fmt.Errorf("invalid YAML: %w", err)
	}
	obj, gvk, err := strictDecoder.Decode(js, nil, nil)
	var strictErr error
	switch {
	case err == nil:
	case runtime.IsStrictDecodingError(err) && obj != nil:
		strictErr = err
	case runtime.IsNotRegisteredError(err):
		u := &unstructured.Unstructured{}
		if uerr := u.UnmarshalJSON(js); uerr != nil {
			return nil, fmt.Errorf("decode: %w", uerr)
		}
		obj = u
		g := u.GroupVersionKind()
		gvk = &g
	default:
		return nil, fmt.Errorf("decode: %w", err)
	}

	if list, ok := obj.(*corev1.List); ok {
		var out []*Object
		for i, item := range list.Items {
			objs, err := decodeDoc(path, item.Raw, defaultNamespace)
			if err != nil {
				return nil, fmt.Errorf("list item %d: %w", i, err)
			}
			out = append(out, objs...)
		}
		return out, nil
	}

	acc, ok := obj.(interface {
		GetName() string
		GetNamespace() string
		SetNamespace(string)
	})
	if !ok {
		return nil, fmt.Errorf("%s has no object metadata", gvk.Kind)
	}
	if acc.GetName() == "" {
		return nil, fmt.Errorf("%s has no metadata.name", gvk.Kind)
	}
	o := &Object{Path: path, GVK: *gvk, Name: acc.GetName(), Obj: obj, StrictErr: strictErr}
	if clusterScoped[gvk.Kind] {
		acc.SetNamespace("")
	} else {
		if acc.GetNamespace() == "" {
			acc.SetNamespace(defaultNamespace)
		}
		o.Namespace = acc.GetNamespace()
	}
	return []*Object{o}, nil
}
