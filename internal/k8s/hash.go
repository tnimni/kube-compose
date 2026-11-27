package k8s

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sort"

	corev1 "k8s.io/api/core/v1"
)

// SpecHashLen is the number of hex characters used for the
// io.kube-compose.spec-hash label.
const SpecHashLen = 16

// hashDomain versions the canonical encoding; bump it when the input
// format changes so every workload rolls exactly once.
const hashDomain = "kube-compose/spec-hash/v1"

// ShortHash truncates a hex SHA-256 to SpecHashLen characters.
func ShortHash(full string) string {
	if len(full) <= SpecHashLen {
		return full
	}
	return full[:SpecHashLen]
}

// DataHash returns the hex SHA-256 of a ConfigMap's or Secret's payload.
// Secret stringData is merged over data exactly as the API server would,
// so equivalent manifests hash identically; the Secret type is included.
// Only the hash leaves this function, never the data.
func DataHash(o *Object) (string, error) {
	h := sha256.New()
	switch v := o.Obj.(type) {
	case *corev1.ConfigMap:
		writeField(h, "kind", "ConfigMap")
		writeMap(h, "data", stringMap(v.Data))
		writeMap(h, "binaryData", v.BinaryData)
	case *corev1.Secret:
		data := make(map[string][]byte, len(v.Data)+len(v.StringData))
		for k, b := range v.Data {
			data[k] = b
		}
		for k, s := range v.StringData {
			data[k] = []byte(s)
		}
		writeField(h, "kind", "Secret")
		writeField(h, "type", string(secretType(v)))
		writeMap(h, "data", data)
	default:
		return "", fmt.Errorf("%s: DataHash supports ConfigMap and Secret only", o.Key())
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func secretType(s *corev1.Secret) corev1.SecretType {
	if s.Type == "" {
		return corev1.SecretTypeOpaque
	}
	return s.Type
}

func stringMap(m map[string]string) map[string][]byte {
	out := make(map[string][]byte, len(m))
	for k, v := range m {
		out[k] = []byte(v)
	}
	return out
}

// writeField writes a length-prefixed name/value pair so that no two
// distinct inputs share an encoding.
func writeField(w io.Writer, name, value string) {
	_, _ = fmt.Fprintf(w, "%d:%s%d:%s", len(name), name, len(value), value)
}

func writeMap(w io.Writer, name string, m map[string][]byte) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	writeField(w, name, fmt.Sprint(len(keys)))
	for _, k := range keys {
		writeField(w, k, string(m[k]))
	}
}

// SpecHash returns the canonical hex SHA-256 of workload o's Pod template
// together with the data hashes of every ConfigMap and Secret it
// references, so a config or secret change yields a new hash and
// triggers a rollout. Objects are looked up in rel. A missing required
// reference is an error; a missing optional one hashes as absent.
func SpecHash(rel *Release, o *Object) (string, error) {
	tpl := PodTemplate(o)
	if tpl == nil {
		return "", fmt.Errorf("%s has no pod template", o.Key())
	}
	return HashPodTemplate(tpl, o.Namespace, func(kind, namespace, name string) *Object {
		return rel.Lookup(kind, namespace, name)
	})
}

// LookupFunc resolves an object by kind, namespace and name, or nil.
type LookupFunc func(kind, namespace, name string) *Object

// HashPodTemplate hashes tpl (in namespace) plus the data hashes of its
// referenced ConfigMaps and Secrets resolved through lookup.
func HashPodTemplate(tpl *corev1.PodTemplateSpec, namespace string, lookup LookupFunc) (string, error) {
	// encoding/json emits struct fields in declaration order and map keys
	// sorted, which makes it canonical for typed k8s.io/api objects.
	spec, err := json.Marshal(tpl)
	if err != nil {
		return "", fmt.Errorf("encode pod template: %w", err)
	}
	type dep struct {
		key, hash string
	}
	deps := map[string]dep{}
	optional := map[string]bool{}
	for _, r := range podSpecRefs(&tpl.Spec) {
		if r.Kind != "ConfigMap" && r.Kind != "Secret" {
			continue
		}
		key := r.Kind + "/" + namespace + "/" + r.Name
		// A name referenced both optionally and required is required.
		if prev, seen := optional[key]; seen {
			optional[key] = prev && r.Optional
		} else {
			optional[key] = r.Optional
		}
		deps[key] = dep{key: key}
		if obj := lookup(r.Kind, namespace, r.Name); obj != nil {
			h, err := DataHash(obj)
			if err != nil {
				return "", err
			}
			deps[key] = dep{key: key, hash: h}
		}
	}
	keys := make([]string, 0, len(deps))
	for k, d := range deps {
		if d.hash == "" && !optional[k] {
			return "", fmt.Errorf("pod template references missing %s", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	h := sha256.New()
	writeField(h, "domain", hashDomain)
	writeField(h, "template", string(spec))
	writeField(h, "refs", fmt.Sprint(len(keys)))
	for _, k := range keys {
		v := deps[k].hash
		if v == "" {
			v = "absent"
		}
		writeField(h, k, v)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// SpecHashes computes SpecHash for every workload (objects with a Pod
// template, including hook Jobs) in rel, keyed by Object.Key().
func SpecHashes(rel *Release) (map[string]string, error) {
	out := map[string]string{}
	for _, o := range rel.All() {
		if PodTemplate(o) == nil {
			continue
		}
		h, err := SpecHash(rel, o)
		if err != nil {
			return nil, err
		}
		out[o.Key()] = h
	}
	return out, nil
}

// Lookup returns the object of the given kind, namespace and name, or
// nil. Regular objects take precedence over hook objects of the same name.
func (r *Release) Lookup(kind, namespace, name string) *Object {
	for _, list := range [][]*Object{r.Objects, r.Hooks} {
		for _, o := range list {
			if o.Kind() == kind && o.Namespace == namespace && o.Name == name {
				return o
			}
		}
	}
	return nil
}
