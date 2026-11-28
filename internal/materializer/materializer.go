package materializer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
)

// ErrSecretsOnDisk is returned when the Secret root is not RAM-backed
// and AllowDiskSecrets is not set.
var ErrSecretsOnDisk = errors.New("secret volumes would be written to persistent disk")

// DefaultSecretRoot returns the tmpfs directory for Secret volumes:
// /run/kube-compose when root, otherwise $XDG_RUNTIME_DIR/kube-compose
// (falling back to /run/user/$UID/kube-compose).
func DefaultSecretRoot() string {
	return defaultSecretRoot(os.Geteuid(), os.Getenv)
}

func defaultSecretRoot(euid int, getenv func(string) string) string {
	if euid == 0 {
		return "/run/kube-compose"
	}
	if x := getenv("XDG_RUNTIME_DIR"); x != "" && filepath.IsAbs(x) {
		return filepath.Join(x, "kube-compose")
	}
	return filepath.Join("/run/user", strconv.Itoa(euid), "kube-compose")
}

// DefaultConfigRoot returns the directory for ConfigMap volumes:
// /var/lib/kube-compose/volumes when root, otherwise
// $XDG_DATA_HOME/kube-compose/volumes (default ~/.local/share).
func DefaultConfigRoot() (string, error) {
	return defaultConfigRoot(os.Geteuid(), os.Getenv, os.UserHomeDir)
}

func defaultConfigRoot(euid int, getenv func(string) string, home func() (string, error)) (string, error) {
	if euid == 0 {
		return "/var/lib/kube-compose/volumes", nil
	}
	if x := getenv("XDG_DATA_HOME"); x != "" && filepath.IsAbs(x) {
		return filepath.Join(x, "kube-compose", "volumes"), nil
	}
	h, err := home()
	if err != nil {
		return "", err
	}
	return filepath.Join(h, ".local", "share", "kube-compose", "volumes"), nil
}

// Options configure a Materializer.
type Options struct {
	// ConfigRoot holds ConfigMap volumes; default DefaultConfigRoot().
	ConfigRoot string
	// SecretRoot holds Secret volumes; default DefaultSecretRoot(). It
	// must be on tmpfs unless AllowDiskSecrets is set.
	SecretRoot string
	// AllowDiskSecrets permits Secret volumes on non-RAM filesystems
	// (--allow-disk-secrets).
	AllowDiskSecrets bool
	// FSType overrides filesystem detection (tests). It returns the type
	// name and whether the filesystem is RAM-backed.
	FSType func(path string) (string, bool, error)
}

// Materializer writes pod ConfigMap and Secret volumes to the host.
type Materializer struct {
	opts Options

	mu      sync.Mutex
	writers map[string]*AtomicWriter
}

// New returns a Materializer, applying default roots.
func New(opts Options) (*Materializer, error) {
	if opts.ConfigRoot == "" {
		r, err := DefaultConfigRoot()
		if err != nil {
			return nil, err
		}
		opts.ConfigRoot = r
	}
	if opts.SecretRoot == "" {
		opts.SecretRoot = DefaultSecretRoot()
	}
	if opts.FSType == nil {
		opts.FSType = fsType
	}
	for _, r := range []*string{&opts.ConfigRoot, &opts.SecretRoot} {
		abs, err := filepath.Abs(*r)
		if err != nil {
			return nil, err
		}
		*r = abs
	}
	return &Materializer{opts: opts, writers: map[string]*AtomicWriter{}}, nil
}

// VolumeRef identifies one volume of one pod instance.
type VolumeRef struct {
	Release   string
	Namespace string
	// Pod is the pod instance name, e.g. "web-0" or "web".
	Pod    string
	Volume string
}

func (r VolumeRef) segments() ([]string, error) {
	segs := []string{r.Release, r.Namespace, r.Pod, r.Volume}
	for i, s := range segs {
		if s == "" || s == "." || s == ".." || strings.ContainsAny(s, `/\`) || strings.HasPrefix(s, "..") {
			return nil, fmt.Errorf("invalid volume reference component %d %q", i, s)
		}
	}
	return segs, nil
}

// Dir returns the host directory of volume ref.
func (m *Materializer) Dir(ref VolumeRef, secret bool) (string, error) {
	segs, err := ref.segments()
	if err != nil {
		return "", err
	}
	root := m.opts.ConfigRoot
	if secret {
		root = m.opts.SecretRoot
	}
	return filepath.Join(append([]string{root}, segs...)...), nil
}

// CheckSecretRoot creates the Secret root (0700) and verifies it is
// RAM-backed, failing closed unless AllowDiskSecrets is set.
func (m *Materializer) CheckSecretRoot() error {
	return m.checkSecretDir(m.opts.SecretRoot)
}

func (m *Materializer) checkSecretDir(dir string) error {
	if err := os.MkdirAll(dir, SecretDirMode); err != nil {
		return fmt.Errorf("create secret directory %s: %w (Secret volumes need a tmpfs such as /run/user/$UID; "+
			"pass --allow-disk-secrets to use persistent storage instead)", dir, err)
	}
	if err := os.Chmod(dir, SecretDirMode); err != nil {
		return err
	}
	name, ram, err := m.opts.FSType(dir)
	if err != nil {
		return fmt.Errorf("detect filesystem of %s: %w", dir, err)
	}
	if !ram && !m.opts.AllowDiskSecrets {
		return fmt.Errorf("%w: %s is on %q, not tmpfs; mount a tmpfs there or pass --allow-disk-secrets", ErrSecretsOnDisk, dir, name)
	}
	return nil
}

// Materialize writes vol for ref and returns its host directory, ready
// to bind-mount read-only. Secret volumes (including projections that
// contain a Secret) go under the tmpfs Secret root with 0700 directories
// and owner-only files.
func (m *Materializer) Materialize(ref VolumeRef, vol *corev1.Volume, r Resolver) (string, error) {
	if !IsMaterialized(vol) {
		return "", fmt.Errorf("volume %s is not a ConfigMap, Secret or projected volume", vol.Name)
	}
	payload, err := BuildPayload(vol, r)
	if err != nil {
		return "", err
	}
	secret := IsSecretVolume(vol)
	dir, err := m.Dir(ref, secret)
	if err != nil {
		return "", err
	}
	mode := ConfigDirMode
	if secret {
		// Verify the filesystem that will actually hold the files, before
		// any secret byte is written.
		parent := filepath.Dir(dir)
		if err := os.MkdirAll(parent, SecretDirMode); err != nil {
			return "", err
		}
		if err := m.checkSecretDir(parent); err != nil {
			return "", err
		}
		mode = SecretDirMode
	} else if err := os.MkdirAll(filepath.Dir(dir), ConfigDirMode); err != nil {
		return "", err
	}
	if _, err := m.writer(dir, mode).Write(payload); err != nil {
		return "", fmt.Errorf("materialize %s: %w", vol.Name, err)
	}
	return dir, nil
}

func (m *Materializer) writer(dir string, mode os.FileMode) *AtomicWriter {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, ok := m.writers[dir]
	if !ok {
		w = NewAtomicWriter(dir, mode)
		m.writers[dir] = w
	}
	return w
}

// RemovePod deletes all materialized volumes of one pod instance.
func (m *Materializer) RemovePod(release, namespace, pod string) error {
	return m.remove(VolumeRef{Release: release, Namespace: namespace, Pod: pod, Volume: "x"}, 3)
}

// RemoveRelease deletes all materialized volumes of release.
func (m *Materializer) RemoveRelease(release string) error {
	return m.remove(VolumeRef{Release: release, Namespace: "x", Pod: "x", Volume: "x"}, 1)
}

func (m *Materializer) remove(ref VolumeRef, depth int) error {
	segs, err := ref.segments()
	if err != nil {
		return err
	}
	prefix := filepath.Join(segs[:depth]...)
	m.mu.Lock()
	for dir := range m.writers {
		for _, root := range []string{m.opts.ConfigRoot, m.opts.SecretRoot} {
			if strings.HasPrefix(dir, filepath.Join(root, prefix)+string(filepath.Separator)) {
				delete(m.writers, dir)
			}
		}
	}
	m.mu.Unlock()
	for _, root := range []string{m.opts.ConfigRoot, m.opts.SecretRoot} {
		if err := os.RemoveAll(filepath.Join(root, prefix)); err != nil {
			return err
		}
	}
	return nil
}

// FSType returns the filesystem type of path and whether it is RAM-backed
// (tmpfs or ramfs), as the Secret root check sees it.
func FSType(path string) (name string, ram bool, err error) { return fsType(path) }
