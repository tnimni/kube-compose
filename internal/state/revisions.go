package state

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"time"

	bolt "go.etcd.io/bbolt"
)

// RevisionStatus is the lifecycle state of a release revision.
type RevisionStatus string

// Revision statuses, mirroring Helm's release statuses.
const (
	StatusPendingInstall  RevisionStatus = "pending-install"
	StatusPendingUpgrade  RevisionStatus = "pending-upgrade"
	StatusPendingRollback RevisionStatus = "pending-rollback"
	StatusDeployed        RevisionStatus = "deployed"
	StatusSuperseded      RevisionStatus = "superseded"
	StatusFailed          RevisionStatus = "failed"
	StatusUninstalled     RevisionStatus = "uninstalled"
)

// TargetSystemd marks revisions deployed as Podman Quadlet units.
const TargetSystemd = "systemd"

// Revision is one recorded deployment of a release.
type Revision struct {
	Release   string `json:"release"`
	Namespace string `json:"namespace"`
	// Number is assigned by CreateRevision, starting at 1.
	Number       int            `json:"number"`
	Status       RevisionStatus `json:"status"`
	Chart        string         `json:"chart"`
	ChartVersion string         `json:"chartVersion"`
	AppVersion   string         `json:"appVersion,omitempty"`
	Description  string         `json:"description,omitempty"`
	// Values are the merged user-supplied values, as JSON.
	Values json.RawMessage `json:"values,omitempty"`
	// ExplicitValues are the values given with -f and --set flags (not
	// values.local.yaml); an upgrade without new values reuses them.
	ExplicitValues json.RawMessage `json:"explicitValues,omitempty"`
	// ComputedValues are Values coalesced with the chart defaults, as
	// shown by `get values --all` and reused by --reuse-values.
	ComputedValues json.RawMessage `json:"computedValues,omitempty"`
	// Notes is the rendered NOTES.txt.
	Notes string `json:"notes,omitempty"`
	// Manifest is the rendered non-hook manifest stream.
	Manifest string `json:"manifest"`
	// Hooks is the rendered hook manifest stream.
	Hooks string `json:"hooks,omitempty"`
	// SpecHashes maps workload keys ("Kind/namespace/name") to spec hashes.
	SpecHashes map[string]string `json:"specHashes,omitempty"`
	// CtrlConfig is the kc-ctrl config JSON applied for this revision.
	CtrlConfig json.RawMessage `json:"ctrlConfig,omitempty"`
	// Rendered is the structured rendered release (manifests and hooks
	// with their metadata) that rollback decodes again. Its encoding is
	// owned by the reconciler.
	Rendered json.RawMessage `json:"rendered,omitempty"`
	// Target is where the revision was deployed: "" (the runtime API,
	// `install` and `upgrade`) or TargetSystemd (`deploy --target systemd`).
	Target string `json:"target,omitempty"`
	// Runtime is the container runtime that ran an `install` revision
	// ("podman" or "docker"; empty in revisions recorded before Docker
	// support, which were all Podman).
	Runtime string `json:"runtime,omitempty"`
	// TargetConfig holds target-specific settings (e.g. the Quadlet
	// compiler configuration), owned by that target.
	TargetConfig json.RawMessage `json:"targetConfig,omitempty"`
	CreatedAt    time.Time       `json:"createdAt"`
	UpdatedAt    time.Time       `json:"updatedAt"`
}

func revKey(n int) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(n)) //nolint:gosec // n is a positive revision number
	return b[:]
}

// CreateRevision appends rev to the release history and returns it with
// its assigned Number and timestamps. rev.Release must be set.
func (s *Store) CreateRevision(rev Revision) (Revision, error) {
	err := s.update(func(tx *bolt.Tx) error {
		rb, err := ensureReleaseBucket(tx, rev.Release)
		if err != nil {
			return err
		}
		revs, err := rb.CreateBucketIfNotExists(bucketRevisions)
		if err != nil {
			return err
		}
		last := 0
		if k, _ := revs.Cursor().Last(); k != nil {
			last = int(binary.BigEndian.Uint64(k)) //nolint:gosec // keys are written by revKey
		}
		rev.Number = last + 1
		now := s.now().UTC()
		rev.CreatedAt, rev.UpdatedAt = now, now
		return putRevision(revs, &rev)
	})
	return rev, err
}

func putRevision(b *bolt.Bucket, rev *Revision) error {
	data, err := json.Marshal(rev)
	if err != nil {
		return err
	}
	return b.Put(revKey(rev.Number), data)
}

// GetRevision returns revision n of release.
func (s *Store) GetRevision(release string, n int) (Revision, error) {
	var rev Revision
	err := s.view(func(tx *bolt.Tx) error {
		revs := revisionsBucket(tx, release)
		if revs == nil {
			return fmt.Errorf("release %q: %w", release, ErrNotFound)
		}
		v := revs.Get(revKey(n))
		if v == nil {
			return fmt.Errorf("release %q revision %d: %w", release, n, ErrNotFound)
		}
		return json.Unmarshal(v, &rev)
	})
	return rev, err
}

func revisionsBucket(tx *bolt.Tx, release string) *bolt.Bucket {
	rb := releaseBucket(tx, release)
	if rb == nil {
		return nil
	}
	return rb.Bucket(bucketRevisions)
}

// History returns all revisions of release in ascending order.
func (s *Store) History(release string) ([]Revision, error) {
	var out []Revision
	err := s.view(func(tx *bolt.Tx) error {
		revs := revisionsBucket(tx, release)
		if revs == nil {
			return fmt.Errorf("release %q: %w", release, ErrNotFound)
		}
		return revs.ForEach(func(_, v []byte) error {
			var r Revision
			if err := json.Unmarshal(v, &r); err != nil {
				return err
			}
			out = append(out, r)
			return nil
		})
	})
	return out, err
}

// LatestRevision returns the highest-numbered revision of release.
func (s *Store) LatestRevision(release string) (Revision, error) {
	var rev Revision
	err := s.view(func(tx *bolt.Tx) error {
		revs := revisionsBucket(tx, release)
		if revs == nil {
			return fmt.Errorf("release %q: %w", release, ErrNotFound)
		}
		_, v := revs.Cursor().Last()
		if v == nil {
			return fmt.Errorf("release %q has no revisions: %w", release, ErrNotFound)
		}
		return json.Unmarshal(v, &rev)
	})
	return rev, err
}

// DeployedRevision returns the newest revision with StatusDeployed.
func (s *Store) DeployedRevision(release string) (Revision, error) {
	var rev Revision
	err := s.view(func(tx *bolt.Tx) error {
		revs := revisionsBucket(tx, release)
		if revs == nil {
			return fmt.Errorf("release %q: %w", release, ErrNotFound)
		}
		c := revs.Cursor()
		for k, v := c.Last(); k != nil; k, v = c.Prev() {
			var r Revision
			if err := json.Unmarshal(v, &r); err != nil {
				return err
			}
			if r.Status == StatusDeployed {
				rev = r
				return nil
			}
		}
		return fmt.Errorf("release %q has no deployed revision: %w", release, ErrNotFound)
	})
	return rev, err
}

// SetStatus updates the status of revision n. Marking a revision
// deployed supersedes every other deployed revision of the release;
// those keep the time they were deployed, as in Helm.
func (s *Store) SetStatus(release string, n int, status RevisionStatus, description string) error {
	return s.update(func(tx *bolt.Tx) error {
		revs := revisionsBucket(tx, release)
		if revs == nil {
			return fmt.Errorf("release %q: %w", release, ErrNotFound)
		}
		v := revs.Get(revKey(n))
		if v == nil {
			return fmt.Errorf("release %q revision %d: %w", release, n, ErrNotFound)
		}
		var rev Revision
		if err := json.Unmarshal(v, &rev); err != nil {
			return err
		}
		now := s.now().UTC()
		if status == StatusDeployed {
			var others []Revision
			err := revs.ForEach(func(_, ov []byte) error {
				var o Revision
				if err := json.Unmarshal(ov, &o); err != nil {
					return err
				}
				if o.Number != n && o.Status == StatusDeployed {
					others = append(others, o)
				}
				return nil
			})
			if err != nil {
				return err
			}
			for i := range others {
				others[i].Status = StatusSuperseded
				if err := putRevision(revs, &others[i]); err != nil {
					return err
				}
			}
		}
		rev.Status = status
		if description != "" {
			rev.Description = description
		}
		rev.UpdatedAt = now
		return putRevision(revs, &rev)
	})
}

// UpdateRevision applies fn to revision n of release and stores the
// result. fn must not change Release or Number.
func (s *Store) UpdateRevision(release string, n int, fn func(*Revision)) error {
	return s.update(func(tx *bolt.Tx) error {
		revs := revisionsBucket(tx, release)
		if revs == nil {
			return fmt.Errorf("release %q: %w", release, ErrNotFound)
		}
		v := revs.Get(revKey(n))
		if v == nil {
			return fmt.Errorf("release %q revision %d: %w", release, n, ErrNotFound)
		}
		var rev Revision
		if err := json.Unmarshal(v, &rev); err != nil {
			return err
		}
		fn(&rev)
		rev.Release, rev.Number = release, n
		rev.UpdatedAt = s.now().UTC()
		return putRevision(revs, &rev)
	})
}

// Releases returns the names of every release with recorded state.
func (s *Store) Releases() ([]string, error) {
	var out []string
	err := s.view(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketReleases)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			if v == nil {
				out = append(out, string(k))
			}
			return nil
		})
	})
	return out, err
}
