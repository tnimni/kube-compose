// Package state persists kube-compose release state in a BoltDB file:
// revision history, per-release advisory locks and deterministic Service
// virtual IP allocations.
//
// The database file is opened for the duration of a single transaction
// only. bbolt holds an exclusive flock while a file is open, so keeping it
// open for a long-running `upgrade` would block every other command (`list`,
// `history`, ...). Long-lived mutual exclusion between commands is
// provided by the release lock records instead (see Store.Lock).
package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
	berrors "go.etcd.io/bbolt/errors"
)

// DBFileName is the state database file name.
const DBFileName = "state.db"

// Bucket layout:
//
//	releases/<release>/revisions/<%010d> -> Revision JSON
//	releases/<release>/vips/cidr          -> allocation CIDR
//	releases/<release>/vips/svc/<ns/name> -> IP string
//	locks/<release>                -> LockInfo JSON
var (
	bucketReleases  = []byte("releases")
	bucketLocks     = []byte("locks")
	bucketRevisions = []byte("revisions")
	bucketVIPs      = []byte("vips")
	keySchema       = []byte("schema")
	bucketSystem    = []byte("system")
)

const schemaVersion = "1"

// ErrNotFound is returned when a release or revision does not exist.
var ErrNotFound = errors.New("not found")

// DefaultPath returns the state database location:
// /var/lib/kube-compose/state.db when running as root, otherwise
// $XDG_DATA_HOME/kube-compose/state.db (default ~/.local/share).
func DefaultPath() (string, error) {
	return defaultPath(os.Geteuid(), os.Getenv, os.UserHomeDir)
}

func defaultPath(euid int, getenv func(string) string, home func() (string, error)) (string, error) {
	if euid == 0 {
		return filepath.Join("/var/lib/kube-compose", DBFileName), nil
	}
	if x := getenv("XDG_DATA_HOME"); x != "" && filepath.IsAbs(x) {
		return filepath.Join(x, "kube-compose", DBFileName), nil
	}
	h, err := home()
	if err != nil {
		return "", fmt.Errorf("resolve state directory: %w", err)
	}
	return filepath.Join(h, ".local", "share", "kube-compose", DBFileName), nil
}

// Options configure a Store.
type Options struct {
	// OpenTimeout bounds how long a transaction waits for another process
	// holding the database file lock. Default 10s.
	OpenTimeout time.Duration
	// Now overrides the clock (tests).
	Now func() time.Time
}

// Store is a handle on a state database file. It is safe for concurrent
// use by multiple goroutines and processes.
type Store struct {
	path    string
	timeout time.Duration
	now     func() time.Time
	mu      *sync.Mutex
}

// pathLocks serializes in-process access per database path. flock(2)
// conflicts between file descriptors of the same process, so without this
// two goroutines would wait on each other's file lock until timeout.
var (
	pathLocksMu sync.Mutex
	pathLocks   = map[string]*sync.Mutex{}
)

func pathLock(p string) *sync.Mutex {
	pathLocksMu.Lock()
	defer pathLocksMu.Unlock()
	m, ok := pathLocks[p]
	if !ok {
		m = &sync.Mutex{}
		pathLocks[p] = m
	}
	return m
}

// Open prepares the state database at path, creating it (and its parent
// directory with mode 0700) when absent.
func Open(path string, opts Options) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return nil, fmt.Errorf("create state directory: %w", err)
	}
	s := &Store{path: abs, timeout: opts.OpenTimeout, now: opts.Now, mu: pathLock(abs)}
	if s.timeout <= 0 {
		s.timeout = 10 * time.Second
	}
	if s.now == nil {
		s.now = time.Now
	}
	err = s.update(func(tx *bolt.Tx) error {
		sys, err := tx.CreateBucketIfNotExists(bucketSystem)
		if err != nil {
			return err
		}
		if v := sys.Get(keySchema); v != nil && string(v) != schemaVersion {
			return fmt.Errorf("state database %s has schema %q, want %q", abs, v, schemaVersion)
		}
		if err := sys.Put(keySchema, []byte(schemaVersion)); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(bucketReleases); err != nil {
			return err
		}
		_, err = tx.CreateBucketIfNotExists(bucketLocks)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Path returns the database file path.
func (s *Store) Path() string { return s.path }

func (s *Store) withDB(readOnly bool, fn func(*bolt.DB) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Read-only opens take a shared flock, so concurrent readers in other
	// processes do not block each other.
	db, err := bolt.Open(s.path, 0o600, &bolt.Options{Timeout: s.timeout, ReadOnly: readOnly})
	if err != nil {
		if errors.Is(err, berrors.ErrTimeout) {
			return fmt.Errorf("state database %s is busy (held by another kube-compose process): %w", s.path, err)
		}
		return fmt.Errorf("open state database %s: %w", s.path, err)
	}
	ferr := fn(db)
	cerr := db.Close()
	if ferr != nil {
		return ferr
	}
	return cerr
}

func (s *Store) update(fn func(*bolt.Tx) error) error {
	return s.withDB(false, func(db *bolt.DB) error { return db.Update(fn) })
}

func (s *Store) view(fn func(*bolt.Tx) error) error {
	return s.withDB(true, func(db *bolt.DB) error { return db.View(fn) })
}

// releaseBucket returns the bucket of release, or nil.
func releaseBucket(tx *bolt.Tx, release string) *bolt.Bucket {
	return tx.Bucket(bucketReleases).Bucket([]byte(release))
}

func ensureReleaseBucket(tx *bolt.Tx, release string) (*bolt.Bucket, error) {
	if err := validateName(release); err != nil {
		return nil, err
	}
	return tx.Bucket(bucketReleases).CreateBucketIfNotExists([]byte(release))
}

func validateName(release string) error {
	if release == "" {
		return errors.New("release name must not be empty")
	}
	if len(release) > 253 {
		return fmt.Errorf("release name %q is too long", release)
	}
	return nil
}

// ListReleases returns the names of all releases with state, sorted.
func (s *Store) ListReleases() ([]string, error) {
	var out []string
	err := s.view(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketReleases).ForEachBucket(func(k []byte) error {
			out = append(out, string(k))
			return nil
		})
	})
	return out, err
}

// DeleteRelease removes all revisions and VIP allocations of release.
// The release lock, if any, is left to its holder.
func (s *Store) DeleteRelease(release string) error {
	return s.update(func(tx *bolt.Tx) error {
		err := tx.Bucket(bucketReleases).DeleteBucket([]byte(release))
		if errors.Is(err, berrors.ErrBucketNotFound) {
			return nil
		}
		return err
	})
}
