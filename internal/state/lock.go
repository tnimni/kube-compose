package state

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
)

// DefaultLockTTL is the lease duration of a release lock. Held locks are
// refreshed in the background every TTL/3, so a crashed holder's lock
// expires within one TTL even when its PID is reused.
const DefaultLockTTL = 30 * time.Second

// ErrLocked is returned when a release lock is held by someone else.
var ErrLocked = errors.New("release is locked")

// LockInfo describes the holder of a release lock.
type LockInfo struct {
	Release    string    `json:"release"`
	Token      string    `json:"token"`
	Owner      string    `json:"owner"` // free-form, e.g. "up"
	PID        int       `json:"pid"`
	Hostname   string    `json:"hostname"`
	AcquiredAt time.Time `json:"acquiredAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

// LockedError reports the current holder of a contended lock.
type LockedError struct{ Holder LockInfo }

func (e *LockedError) Error() string {
	return fmt.Sprintf("release %q is locked by %q (pid %d on %s since %s); retry when it finishes",
		e.Holder.Release, e.Holder.Owner, e.Holder.PID, e.Holder.Hostname, e.Holder.AcquiredAt.Format(time.RFC3339))
}

// Unwrap lets errors.Is(err, ErrLocked) match.
func (e *LockedError) Unwrap() error { return ErrLocked }

// LockOptions configure Lock and TryLock.
type LockOptions struct {
	// Owner describes the holder (e.g. the CLI command).
	Owner string
	// TTL is the lease duration; default DefaultLockTTL.
	TTL time.Duration
	// RetryInterval is the polling interval of Lock; default 250ms.
	RetryInterval time.Duration
	// NoRefresh disables the background lease refresh (tests).
	NoRefresh bool
}

// Lock is a held per-release advisory lock.
type Lock struct {
	store *Store
	info  LockInfo
	ttl   time.Duration

	stop     chan struct{}
	done     chan struct{}
	once     sync.Once
	mu       sync.Mutex
	lost     error
	released bool
}

// Info returns the lock record as acquired.
func (l *Lock) Info() LockInfo { return l.info }

// Lost returns a non-nil error if the lease could not be refreshed and
// may have been taken over.
func (l *Lock) Lost() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lost
}

var hostname = func() string {
	h, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	return h
}()

// stale reports whether the recorded holder can be taken over: its lease
// expired, or it is a dead process on this host.
func stale(info LockInfo, now time.Time) bool {
	if !now.Before(info.ExpiresAt) {
		return true
	}
	return info.Hostname == hostname && !processAlive(info.PID)
}

// TryLock acquires the release lock or fails immediately with a
// *LockedError.
func (s *Store) TryLock(release string, opts LockOptions) (*Lock, error) {
	if err := validateName(release); err != nil {
		return nil, err
	}
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = DefaultLockTTL
	}
	var tok [16]byte
	if _, err := rand.Read(tok[:]); err != nil {
		return nil, err
	}
	now := s.now().UTC()
	info := LockInfo{
		Release: release, Token: hex.EncodeToString(tok[:]), Owner: opts.Owner,
		PID: os.Getpid(), Hostname: hostname, AcquiredAt: now, ExpiresAt: now.Add(ttl),
	}
	err := s.update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketLocks)
		if v := b.Get([]byte(release)); v != nil {
			var cur LockInfo
			if err := json.Unmarshal(v, &cur); err != nil {
				return fmt.Errorf("corrupt lock record for %q: %w", release, err)
			}
			if !stale(cur, now) {
				return &LockedError{Holder: cur}
			}
		}
		data, err := json.Marshal(info)
		if err != nil {
			return err
		}
		return b.Put([]byte(release), data)
	})
	if err != nil {
		return nil, err
	}
	l := &Lock{store: s, info: info, ttl: ttl, stop: make(chan struct{}), done: make(chan struct{})}
	if opts.NoRefresh {
		close(l.done)
	} else {
		go l.refreshLoop()
	}
	return l, nil
}

// Lock acquires the release lock, waiting until it is free or ctx ends.
// On ctx expiry the last *LockedError is returned wrapped with ctx.Err().
func (s *Store) Lock(ctx context.Context, release string, opts LockOptions) (*Lock, error) {
	interval := opts.RetryInterval
	if interval <= 0 {
		interval = 250 * time.Millisecond
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		l, err := s.TryLock(release, opts)
		if err == nil || !errors.Is(err, ErrLocked) {
			return l, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: %w", ctx.Err(), err)
		case <-t.C:
		}
	}
}

// CurrentLock returns the lock record of release, if any (it may be stale).
func (s *Store) CurrentLock(release string) (LockInfo, bool, error) {
	var info LockInfo
	var ok bool
	err := s.view(func(tx *bolt.Tx) error {
		v := tx.Bucket(bucketLocks).Get([]byte(release))
		if v == nil {
			return nil
		}
		ok = true
		return json.Unmarshal(v, &info)
	})
	return info, ok, err
}

func (l *Lock) refreshLoop() {
	defer close(l.done)
	t := time.NewTicker(l.ttl / 3)
	defer t.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-t.C:
			if err := l.Refresh(); err != nil {
				l.mu.Lock()
				l.lost = err
				l.mu.Unlock()
				if errors.Is(err, ErrLocked) {
					return
				}
			}
		}
	}
}

// Refresh extends the lease by its TTL. It fails with ErrLocked when the
// lock was taken over by another holder.
func (l *Lock) Refresh() error {
	l.mu.Lock()
	released := l.released
	l.mu.Unlock()
	if released {
		return errors.New("lock already released")
	}
	return l.store.update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketLocks)
		cur, err := l.current(b)
		if err != nil {
			return err
		}
		cur.ExpiresAt = l.store.now().UTC().Add(l.ttl)
		data, err := json.Marshal(cur)
		if err != nil {
			return err
		}
		return b.Put([]byte(l.info.Release), data)
	})
}

func (l *Lock) current(b *bolt.Bucket) (LockInfo, error) {
	var cur LockInfo
	v := b.Get([]byte(l.info.Release))
	if v == nil {
		return cur, fmt.Errorf("lock on %q vanished: %w", l.info.Release, ErrLocked)
	}
	if err := json.Unmarshal(v, &cur); err != nil {
		return cur, err
	}
	if cur.Token != l.info.Token {
		return cur, &LockedError{Holder: cur}
	}
	return cur, nil
}

// Unlock releases the lock. It is idempotent; it never removes a lock
// record that now belongs to another holder.
func (l *Lock) Unlock() error {
	var err error
	l.once.Do(func() {
		close(l.stop)
		<-l.done
		l.mu.Lock()
		l.released = true
		l.mu.Unlock()
		err = l.store.update(func(tx *bolt.Tx) error {
			b := tx.Bucket(bucketLocks)
			if _, cerr := l.current(b); cerr != nil {
				if errors.Is(cerr, ErrLocked) {
					return nil
				}
				return cerr
			}
			return b.Delete([]byte(l.info.Release))
		})
	})
	return err
}
