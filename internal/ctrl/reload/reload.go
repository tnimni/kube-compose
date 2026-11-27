// Package reload watches kc-ctrl's config file and applies new generations.
//
// kube-compose writes ctrl-config.json to a temp file and os.Renames it into
// place inside a directory bind-mounted read-only into kc-ctrl. The Watcher
// watches the parent directory with fsnotify (a renamed file replaces the
// inode, so watching the file itself would lose track of it) and also polls
// on an interval, because inotify events do not always cross VM file
// sharing (e.g. Podman Machine on macOS). Content is digested, so duplicate
// events and polls are no-ops. Invalid or stale configs are rejected and
// the previous generation keeps serving.
package reload

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

// ApplyFunc applies a validated config. A non-nil error is recorded as a
// partial-apply warning; the generation still counts as applied.
type ApplyFunc func(*ctrlv1.Config) error

// Options configure a Watcher.
type Options struct {
	// Path is the config file; "" means ctrlv1.ConfigPath.
	Path string
	// PollInterval is the fallback polling period; 0 means 2s.
	PollInterval time.Duration
	// Debounce coalesces bursts of events; 0 means 50ms.
	Debounce time.Duration
	// Apply receives each new config. It is never called concurrently.
	Apply ApplyFunc
	// Logger receives operational messages; nil discards.
	Logger *slog.Logger
}

// Status describes the last reload.
type Status struct {
	Loaded       bool      `json:"loaded"`
	Generation   int64     `json:"generation"`
	Digest       string    `json:"digest,omitempty"`
	LastReload   time.Time `json:"lastReload,omitzero"`
	LastError    string    `json:"lastError,omitempty"`
	ApplyWarning string    `json:"applyWarning,omitempty"`
	Reloads      int64     `json:"reloads"`
}

// Watcher applies config changes.
type Watcher struct {
	opts Options

	mu         sync.Mutex
	st         Status
	lastDigest [sha256.Size]byte
	lastErrSum [sha256.Size]byte
}

// New returns a Watcher.
func New(opts Options) *Watcher {
	if opts.Path == "" {
		opts.Path = ctrlv1.ConfigPath
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 2 * time.Second
	}
	if opts.Debounce <= 0 {
		opts.Debounce = 50 * time.Millisecond
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	return &Watcher{opts: opts}
}

// Status returns the current reload status.
func (w *Watcher) Status() Status {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.st
}

// Run loads the config once and then applies changes until ctx is done.
func (w *Watcher) Run(ctx context.Context) error {
	dir, name := filepath.Split(w.opts.Path)
	if dir == "" {
		dir = "."
	}
	fw, err := fsnotify.NewWatcher()
	var events <-chan fsnotify.Event
	var errs <-chan error
	if err == nil {
		defer fw.Close()
		if err = fw.Add(dir); err == nil {
			events, errs = fw.Events, fw.Errors
		}
	}
	if err != nil {
		w.opts.Logger.Warn("fsnotify unavailable; relying on polling", "dir", dir, "err", err)
	}

	w.Reload()
	poll := time.NewTicker(w.opts.PollInterval)
	defer poll.Stop()
	var debounce *time.Timer
	var fire <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			base := filepath.Base(ev.Name)
			if base != name && base != "..data" {
				continue
			}
			if debounce == nil {
				debounce = time.NewTimer(w.opts.Debounce)
			} else {
				debounce.Reset(w.opts.Debounce)
			}
			fire = debounce.C
		case err, ok := <-errs:
			if !ok {
				errs = nil
				continue
			}
			w.opts.Logger.Warn("fsnotify error", "err", err)
		case <-fire:
			fire = nil
			w.Reload()
		case <-poll.C:
			w.Reload()
		}
	}
}

// Reload reads the file and applies it if its content changed. It returns
// true when a new config was applied.
func (w *Watcher) Reload() bool {
	data, err := os.ReadFile(w.opts.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return false // not written yet; keep serving the current config
	}
	sum := sha256.Sum256(data)
	w.mu.Lock()
	defer w.mu.Unlock()
	if err == nil && sum == w.lastDigest && w.st.Loaded {
		return false
	}
	if err == nil && sum == w.lastErrSum {
		return false // same invalid content as last time; already reported
	}
	var cfg *ctrlv1.Config
	if err == nil {
		cfg, err = Parse(data)
	}
	if err == nil && w.st.Loaded && cfg.Generation < w.st.Generation {
		err = fmt.Errorf("stale config generation %d < active %d", cfg.Generation, w.st.Generation)
	}
	if err != nil {
		w.lastErrSum = sum
		w.st.LastError = err.Error()
		w.opts.Logger.Error("config rejected; keeping previous generation", "path", w.opts.Path, "err", err,
			"activeGeneration", w.st.Generation)
		return false
	}
	var warn error
	if w.opts.Apply != nil {
		warn = w.opts.Apply(cfg)
	}
	w.lastDigest, w.lastErrSum = sum, [sha256.Size]byte{}
	w.st = Status{
		Loaded:     true,
		Generation: cfg.Generation,
		Digest:     hex.EncodeToString(sum[:8]),
		LastReload: time.Now(),
		Reloads:    w.st.Reloads + 1,
	}
	if warn != nil {
		w.st.ApplyWarning = warn.Error()
		w.opts.Logger.Warn("config applied with warnings", "generation", cfg.Generation, "warn", warn)
	} else {
		w.opts.Logger.Info("config applied", "generation", cfg.Generation, "release", cfg.Release)
	}
	return true
}

// Parse decodes and validates a config document.
func Parse(data []byte) (*ctrlv1.Config, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	var cfg ctrlv1.Config
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if dec.More() {
		return nil, errors.New("parse config: trailing data after JSON document")
	}
	if err := Validate(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}
