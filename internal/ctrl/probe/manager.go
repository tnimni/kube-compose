// Package probe evaluates Kubernetes startup and readiness probes for
// kc-ctrl. A startup probe gates the readiness probe; a Pod is ready only
// when every probed container of it is ready. Pods without probe targets
// are ready by default, as in Kubernetes. Liveness is delegated to the
// container runtime and never evaluated here.
package probe

import (
	"context"
	"log/slog"
	"reflect"
	"sort"
	"sync"
	"time"

	"github.com/kube-compose/kube-compose/internal/ctrl/backend"
	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

// Kubernetes probe defaults.
const (
	defaultPeriod           = 10
	defaultTimeout          = 1
	defaultSuccessThreshold = 1
	defaultFailureThreshold = 3
)

// Options configure a Manager.
type Options struct {
	// Dial dials probe targets; nil uses backend.DefaultDial.
	Dial backend.DialFunc
	// Unit is the duration of one "second" in probe specs. It is
	// time.Second in production; tests may shrink it.
	Unit time.Duration
	// Logger receives readiness transitions; nil discards.
	Logger *slog.Logger
	// OnChange is called (without locks held) after any Pod readiness change.
	OnChange func()
}

// TargetStatus is the observable state of one probed container.
type TargetStatus struct {
	PodID         string    `json:"podID"`
	PodIP         string    `json:"podIP"`
	ContainerName string    `json:"containerName"`
	Started       bool      `json:"started"`
	Ready         bool      `json:"ready"`
	StartupFailed bool      `json:"startupFailed,omitempty"`
	LastError     string    `json:"lastError,omitempty"`
	LastProbe     time.Time `json:"lastProbe,omitzero"`
	LastChange    time.Time `json:"lastTransition,omitzero"`
}

type workerKey struct {
	podID     string
	container string
}

// Manager runs one probe worker per (Pod, container) target.
type Manager struct {
	opts    Options
	checker *Checker

	mu      sync.Mutex
	workers map[workerKey]*worker
	closed  bool

	stateMu  sync.RWMutex
	state    map[workerKey]*TargetStatus
	podReady map[string]bool // only Pods with at least one target
}

// NewManager returns an idle Manager. Call Apply to start probing and Close
// to stop.
func NewManager(opts Options) *Manager {
	if opts.Unit <= 0 {
		opts.Unit = time.Second
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	return &Manager{
		opts:     opts,
		checker:  &Checker{Dial: opts.Dial},
		workers:  map[workerKey]*worker{},
		state:    map[workerKey]*TargetStatus{},
		podReady: map[string]bool{},
	}
}

// Ready reports whether podID may receive traffic. Pods unknown to the
// Manager (no probe targets) are ready.
func (m *Manager) Ready(podID string) bool {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	r, ok := m.podReady[podID]
	return !ok || r
}

// Snapshot returns the status of every target, sorted by Pod then container.
func (m *Manager) Snapshot() []TargetStatus {
	m.stateMu.RLock()
	out := make([]TargetStatus, 0, len(m.state))
	for _, s := range m.state {
		out = append(out, *s)
	}
	m.stateMu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].PodID != out[j].PodID {
			return out[i].PodID < out[j].PodID
		}
		return out[i].ContainerName < out[j].ContainerName
	})
	return out
}

// Apply reconciles workers with targets. Targets whose spec is unchanged
// keep their worker and state. A target whose spec changed but whose Pod
// IP did not keeps its readiness while the new worker takes over, so a
// probe tweak never drops traffic.
func (m *Manager) Apply(targets []ctrlv1.ProbeTarget) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	want := make(map[workerKey]ctrlv1.ProbeTarget, len(targets))
	for _, t := range targets {
		want[workerKey{t.PodID, t.ContainerName}] = t
	}
	var stopped []*worker
	for k, w := range m.workers {
		t, ok := want[k]
		if ok && reflect.DeepEqual(w.target, t) {
			delete(want, k)
			continue
		}
		stopped = append(stopped, w)
		delete(m.workers, k)
		if !ok {
			m.stateMu.Lock()
			delete(m.state, k)
			m.stateMu.Unlock()
		}
	}
	keys := make([]workerKey, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return keys[i].podID+"/"+keys[i].container < keys[j].podID+"/"+keys[j].container
	})
	for _, k := range keys {
		t := want[k]
		m.stateMu.Lock()
		prev, had := m.state[k]
		st := &TargetStatus{PodID: t.PodID, PodIP: t.PodIP, ContainerName: t.ContainerName}
		if had && prev.PodIP == t.PodIP {
			st.Started, st.Ready, st.LastChange = prev.Started, prev.Ready, prev.LastChange
		}
		m.state[k] = st
		m.stateMu.Unlock()
		w := newWorker(m, k, t, st.Started, st.Ready)
		m.workers[k] = w
		go w.run()
	}
	m.mu.Unlock()
	for _, w := range stopped {
		w.stop()
	}
	m.recompute()
}

// Close stops all workers and waits for them to exit.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	ws := make([]*worker, 0, len(m.workers))
	for _, w := range m.workers {
		ws = append(ws, w)
	}
	m.workers = map[workerKey]*worker{}
	m.mu.Unlock()
	for _, w := range ws {
		w.stop()
	}
}

// update records a probe outcome for k if w is still the current worker.
func (m *Manager) update(w *worker, fn func(*TargetStatus)) {
	m.mu.Lock()
	current := m.workers[w.key] == w
	m.mu.Unlock()
	if !current {
		return
	}
	m.stateMu.Lock()
	st, ok := m.state[w.key]
	if ok {
		fn(st)
	}
	m.stateMu.Unlock()
	if ok {
		m.recompute()
	}
}

// recompute derives per-Pod readiness from target states.
func (m *Manager) recompute() {
	m.stateMu.Lock()
	next := make(map[string]bool, len(m.podReady))
	for _, st := range m.state {
		r, seen := next[st.PodID]
		next[st.PodID] = (r || !seen) && st.Ready && st.Started
	}
	changed := len(next) != len(m.podReady)
	for id, r := range next {
		if old, ok := m.podReady[id]; !ok || old != r {
			changed = true
			m.opts.Logger.Info("pod readiness changed", "podID", id, "ready", r)
		}
	}
	m.podReady = next
	m.stateMu.Unlock()
	if changed && m.opts.OnChange != nil {
		m.opts.OnChange()
	}
}

type worker struct {
	m      *Manager
	key    workerKey
	target ctrlv1.ProbeTarget

	started bool
	ready   bool

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

func newWorker(m *Manager, k workerKey, t ctrlv1.ProbeTarget, started, ready bool) *worker {
	ctx, cancel := context.WithCancel(context.Background())
	return &worker{m: m, key: k, target: t, started: started, ready: ready, ctx: ctx, cancel: cancel, done: make(chan struct{})}
}

func (w *worker) stop() {
	w.cancel()
	<-w.done
}

func (w *worker) sleep(d time.Duration) bool {
	if d <= 0 {
		return w.ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-w.ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (w *worker) seconds(v, def int32) time.Duration {
	if v <= 0 {
		v = def
	}
	return time.Duration(v) * w.m.opts.Unit
}

func (w *worker) run() {
	defer close(w.done)
	begin := time.Now()
	t := w.target
	if t.Startup == nil {
		w.started = true
		w.m.update(w, func(s *TargetStatus) { s.Started = true })
	}
	if !w.started {
		if !w.sleep(w.seconds(t.Startup.InitialDelaySeconds, 0)) {
			return
		}
		if !w.loop(t.Startup, true) {
			return
		}
	}
	if t.Readiness == nil {
		if !w.ready {
			w.ready = true
			w.m.update(w, func(s *TargetStatus) { s.Ready, s.LastChange = true, time.Now() })
		}
		<-w.ctx.Done()
		return
	}
	if !w.ready {
		delay := w.seconds(t.Readiness.InitialDelaySeconds, 0) - time.Since(begin)
		if !w.sleep(delay) {
			return
		}
	}
	w.loop(t.Readiness, false)
}

// loop probes spec every period. For a startup probe it returns true once
// the container has started; for readiness it runs until stopped. It
// returns false when the worker is stopped.
func (w *worker) loop(spec *ctrlv1.ProbeSpec, startup bool) bool {
	period := w.seconds(spec.PeriodSeconds, defaultPeriod)
	timeout := w.seconds(spec.TimeoutSeconds, defaultTimeout)
	succThresh := spec.SuccessThreshold
	if succThresh <= 0 || startup {
		succThresh = defaultSuccessThreshold // must be 1 for startup probes
	}
	failThresh := spec.FailureThreshold
	if failThresh <= 0 {
		failThresh = defaultFailureThreshold
	}
	var successes, failures int32
	for {
		ctx, cancel := context.WithTimeout(w.ctx, timeout)
		err := w.m.checker.Check(ctx, w.target.PodIP, spec)
		cancel()
		if w.ctx.Err() != nil {
			return false
		}
		now := time.Now()
		if err == nil {
			successes, failures = successes+1, 0
		} else {
			successes, failures = 0, failures+1
		}
		switch {
		case startup && successes >= succThresh:
			w.started = true
			w.m.update(w, func(s *TargetStatus) {
				s.Started, s.StartupFailed, s.LastError, s.LastProbe = true, false, "", now
			})
			return true
		case startup:
			failed := failures >= failThresh
			w.m.update(w, func(s *TargetStatus) {
				s.LastError, s.LastProbe = errString(err), now
				if failed {
					s.StartupFailed = true
				}
			})
		default:
			flip := (!w.ready && successes >= succThresh) || (w.ready && failures >= failThresh)
			if flip {
				w.ready = !w.ready
			}
			ready := w.ready
			w.m.update(w, func(s *TargetStatus) {
				s.LastError, s.LastProbe = errString(err), now
				if flip {
					s.Ready, s.LastChange = ready, now
				}
			})
		}
		if !w.sleep(period - time.Since(now)) {
			return false
		}
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
