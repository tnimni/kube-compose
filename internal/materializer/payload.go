package materializer

import (
	"fmt"
	"os"
	"sort"

	corev1 "k8s.io/api/core/v1"
)

// Default file modes, matching the Kubernetes API defaults for
// ConfigMaps and the kube-compose hardening policy for Secrets.
const (
	DefaultConfigMapMode os.FileMode = 0o644
	DefaultSecretMode    os.FileMode = 0o600
	ConfigDirMode        os.FileMode = 0o755
	SecretDirMode        os.FileMode = 0o700
)

// secretFileMode caps a requested Secret file mode at 0600 (owner-only,
// never executable) while keeping it owner-readable.
func secretFileMode(m os.FileMode) os.FileMode {
	m &= 0o600
	return m | 0o400
}

func modeOr(m *int32, def os.FileMode) os.FileMode {
	if m == nil {
		return def
	}
	return os.FileMode(*m) & os.ModePerm //nolint:gosec // value is masked to permission bits
}

func isOptional(b *bool) bool { return b != nil && *b }

// project builds a payload from data honoring items, mirroring the
// Kubelet: without items every key becomes a file; with items only the
// listed keys are projected, and a missing key is an error unless the
// source is optional.
func project(source string, data map[string][]byte, items []corev1.KeyToPath, defMode os.FileMode, optional bool, out Payload, secret bool) error {
	add := func(p string, b []byte, mode os.FileMode) error {
		if err := ValidatePath(p); err != nil {
			return fmt.Errorf("%s: %w", source, err)
		}
		if _, dup := out[p]; dup {
			return fmt.Errorf("%s: duplicate path %q", source, p)
		}
		if secret {
			mode = secretFileMode(mode)
		}
		out[p] = File{Data: b, Mode: mode}
		return nil
	}
	if len(items) == 0 {
		keys := make([]string, 0, len(data))
		for k := range data {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if err := add(k, data[k], defMode); err != nil {
				return err
			}
		}
		return nil
	}
	for _, it := range items {
		b, ok := data[it.Key]
		if !ok {
			if optional {
				continue
			}
			return fmt.Errorf("%s: key %q not found", source, it.Key)
		}
		if err := add(it.Path, b, modeOr(it.Mode, defMode)); err != nil {
			return err
		}
	}
	return nil
}

func configMapData(cm *corev1.ConfigMap) map[string][]byte {
	out := make(map[string][]byte, len(cm.Data)+len(cm.BinaryData))
	for k, v := range cm.Data {
		out[k] = []byte(v)
	}
	for k, v := range cm.BinaryData {
		out[k] = v
	}
	return out
}

// SecretData returns a Secret's effective data: stringData merged over
// data, as the API server stores it.
func SecretData(s *corev1.Secret) map[string][]byte {
	out := make(map[string][]byte, len(s.Data)+len(s.StringData))
	for k, v := range s.Data {
		out[k] = v
	}
	for k, v := range s.StringData {
		out[k] = []byte(v)
	}
	return out
}

// Resolver looks up ConfigMaps and Secrets by name in the pod namespace;
// it returns nil when the object does not exist.
type Resolver interface {
	ConfigMap(name string) *corev1.ConfigMap
	Secret(name string) *corev1.Secret
}

// IsSecretVolume reports whether vol carries Secret data and therefore
// must be materialized on tmpfs.
func IsSecretVolume(vol *corev1.Volume) bool {
	if vol.Secret != nil {
		return true
	}
	if vol.Projected != nil {
		for _, s := range vol.Projected.Sources {
			if s.Secret != nil {
				return true
			}
		}
	}
	return false
}

// IsMaterialized reports whether vol is a ConfigMap, Secret or projected
// volume handled by this package.
func IsMaterialized(vol *corev1.Volume) bool {
	return vol.ConfigMap != nil || vol.Secret != nil || vol.Projected != nil
}

// BuildPayload projects the contents of a ConfigMap, Secret or projected
// volume.
func BuildPayload(vol *corev1.Volume, r Resolver) (Payload, error) {
	out := Payload{}
	src := "volume " + vol.Name
	switch {
	case vol.ConfigMap != nil:
		v := vol.ConfigMap
		return out, projectConfigMap(src, v.Name, v.Items, modeOr(v.DefaultMode, DefaultConfigMapMode), isOptional(v.Optional), r, out)
	case vol.Secret != nil:
		v := vol.Secret
		return out, projectSecret(src, v.SecretName, v.Items, modeOr(v.DefaultMode, DefaultSecretMode), isOptional(v.Optional), r, out)
	case vol.Projected != nil:
		def := modeOr(vol.Projected.DefaultMode, DefaultConfigMapMode)
		secret := IsSecretVolume(vol)
		if secret {
			def = modeOr(vol.Projected.DefaultMode, DefaultSecretMode)
		}
		for i, s := range vol.Projected.Sources {
			ssrc := fmt.Sprintf("%s source %d", src, i)
			var err error
			switch {
			case s.ConfigMap != nil:
				// In a mixed projection every file is secret-protected.
				err = projectConfigMapAs(ssrc, s.ConfigMap.Name, s.ConfigMap.Items, def, isOptional(s.ConfigMap.Optional), r, out, secret)
			case s.Secret != nil:
				err = projectSecret(ssrc, s.Secret.Name, s.Secret.Items, def, isOptional(s.Secret.Optional), r, out)
			default:
				err = fmt.Errorf("%s: only configMap and secret projections are supported", ssrc)
			}
			if err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("%s is not a ConfigMap, Secret or projected volume", src)
}

func projectConfigMap(src, name string, items []corev1.KeyToPath, def os.FileMode, optional bool, r Resolver, out Payload) error {
	return projectConfigMapAs(src, name, items, def, optional, r, out, false)
}

func projectConfigMapAs(src, name string, items []corev1.KeyToPath, def os.FileMode, optional bool, r Resolver, out Payload, secret bool) error {
	cm := r.ConfigMap(name)
	if cm == nil {
		if optional {
			return nil
		}
		return fmt.Errorf("%s: ConfigMap %q not found", src, name)
	}
	return project(src+" ConfigMap "+name, configMapData(cm), items, def, optional, out, secret)
}

func projectSecret(src, name string, items []corev1.KeyToPath, def os.FileMode, optional bool, r Resolver, out Payload) error {
	s := r.Secret(name)
	if s == nil {
		if optional {
			return nil
		}
		return fmt.Errorf("%s: Secret %q not found", src, name)
	}
	return project(src+" Secret "+name, SecretData(s), items, def, optional, out, true)
}
