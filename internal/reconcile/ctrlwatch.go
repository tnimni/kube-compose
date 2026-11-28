package reconcile

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/kube-compose/kube-compose/internal/ctrl/status"
	"github.com/kube-compose/kube-compose/internal/runtime"
)

// ctrlWatch streams kc-ctrl's /status over a single exec session
// (`kc-ctrl -status -watch`). Waiting for a rollout used to run one exec
// per poll, and Podman keeps a conmon process alive for each exec for
// exit_command_delay (5 minutes): at 4 polls/s that exhausted the memory
// of a rootless Podman Machine. The stream is restarted when it ends
// (kc-ctrl restart, -watch-for expiry); callers fall back to a one-shot
// exec when it has gone silent, e.g. with an older kc-ctrl image.
type ctrlWatch struct {
	rt       runtime.Driver
	podID    string
	interval time.Duration
	log      *slog.Logger
	started  time.Time

	cancel context.CancelFunc
	done   chan struct{}

	mu      sync.Mutex
	stdin   *io.PipeWriter
	last    *status.Report
	at      time.Time
	updated chan struct{} // closed and replaced on every report or stream end
	// streaming is true while an exec session runs; ended counts the
	// sessions that finished.
	streaming bool
	ended     int
	stopped   bool
}

// ctrlWatchFor bounds one stream session inside kc-ctrl, so a vanished
// client cannot leave it running.
const ctrlWatchFor = 5 * time.Minute

func startCtrlWatch(ctx context.Context, rt runtime.Driver, podID string, interval time.Duration, log *slog.Logger) *ctrlWatch {
	ctx, cancel := context.WithCancel(ctx)
	w := &ctrlWatch{
		rt: rt, podID: podID, interval: interval, log: log, started: time.Now(),
		cancel: cancel, done: make(chan struct{}), updated: make(chan struct{}),
	}
	go w.run(ctx)
	return w
}

func (w *ctrlWatch) run(ctx context.Context) {
	defer close(w.done)
	cmd := []string{
		"/kc-ctrl", "-status", "-watch", w.interval.String(), "-watch-for", ctrlWatchFor.String(),
		"-admin-addr", CtrlAdminAddr,
	}
	for ctx.Err() == nil {
		pr, pw := io.Pipe()
		w.mu.Lock()
		if w.stopped {
			w.mu.Unlock()
			return
		}
		w.stdin, w.streaming = pw, true
		w.mu.Unlock()
		var errb bytes.Buffer
		start := time.Now()
		code, err := w.rt.Exec(ctx, w.podID, CtrlPodName, cmd, runtime.ExecOpts{
			Stdin: pr, Stdout: &lineWriter{fn: w.deliver}, Stderr: &limitedBuffer{buf: &errb, max: 4096},
		})
		_ = pw.Close()
		w.mu.Lock()
		w.streaming = false
		w.ended++
		w.notifyLocked()
		stopped := w.stopped
		w.mu.Unlock()
		if stopped || ctx.Err() != nil {
			return
		}
		w.log.Debug("kc-ctrl status stream ended", "exit", code, "err", err, "stderr", strings.TrimSpace(errb.String()))
		// A stream that fails at once (kc-ctrl restarting, an image
		// without -watch) is retried slowly; one-shot polls cover it.
		backoff := 100 * time.Millisecond
		if time.Since(start) < 2*time.Second {
			backoff = 2 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
	}
}

func (w *ctrlWatch) deliver(line []byte) {
	var r status.Report
	if err := json.Unmarshal(line, &r); err != nil {
		return
	}
	w.mu.Lock()
	w.last, w.at = &r, time.Now()
	w.notifyLocked()
	w.mu.Unlock()
}

func (w *ctrlWatch) notifyLocked() {
	close(w.updated)
	w.updated = make(chan struct{})
}

// fresh is how old the latest streamed report may be before callers
// fall back to a one-shot exec.
func (w *ctrlWatch) fresh() time.Duration { return 2*time.Second + 2*w.interval }

// latest returns the newest report if it is fresh. Right after the
// stream started it waits (up to the freshness window) for the first
// one, unless the stream has already ended.
func (w *ctrlWatch) latest(ctx context.Context) (*status.Report, bool) {
	for {
		w.mu.Lock()
		r, at, ch, down := w.last, w.at, w.updated, !w.streaming && w.ended > 0
		w.mu.Unlock()
		if r != nil && time.Since(at) <= w.fresh() {
			return r, true
		}
		wait := w.fresh() - time.Since(w.started)
		if r != nil || wait <= 0 || down {
			return nil, false
		}
		select {
		case <-ctx.Done():
			return nil, false
		case <-ch:
		case <-time.After(wait):
			return nil, false
		}
	}
}

// stop ends the stream: stdin EOF lets kc-ctrl exit cleanly, and the exec
// is cancelled if it does not.
func (w *ctrlWatch) stop() {
	w.mu.Lock()
	w.stopped = true
	if w.stdin != nil {
		_ = w.stdin.Close()
	}
	w.mu.Unlock()
	select {
	case <-w.done:
	case <-time.After(2 * time.Second):
	}
	w.cancel()
	<-w.done
}

// lineWriter calls fn for every complete line written to it.
type lineWriter struct {
	buf bytes.Buffer
	fn  func([]byte)
}

func (l *lineWriter) Write(p []byte) (int, error) {
	l.buf.Write(p)
	for {
		i := bytes.IndexByte(l.buf.Bytes(), '\n')
		if i < 0 {
			break
		}
		line := l.buf.Next(i + 1)
		l.fn(bytes.TrimSpace(line))
	}
	if l.buf.Len() > 16<<20 {
		l.buf.Reset() // a runaway line; drop it
	}
	return len(p), nil
}

// limitedBuffer keeps the first max bytes written to it.
type limitedBuffer struct {
	buf *bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.max - l.buf.Len(); room > 0 {
		l.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}
