package engineapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"time"

	"github.com/kube-compose/kube-compose/internal/runtime"
)

// Demux splits a Docker/libpod multiplexed stream (8-byte frame headers:
// stream id, 3 zero bytes, big-endian uint32 length) into stdout and
// stderr. A stream that does not start with a valid header is copied to
// stdout raw (TTY mode).
func Demux(r io.Reader, stdout, stderr io.Writer) error {
	br := bufio.NewReaderSize(r, 32<<10)
	hdr, err := br.Peek(8)
	if errors.Is(err, io.EOF) || (err != nil && len(hdr) == 0) {
		_, cerr := io.Copy(stdout, br)
		return cerr
	}
	if len(hdr) < 8 || hdr[0] > 2 || hdr[1] != 0 || hdr[2] != 0 || hdr[3] != 0 {
		_, cerr := io.Copy(stdout, br)
		return cerr
	}
	var h [8]byte
	for {
		if _, err := io.ReadFull(br, h[:]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil
			}
			return err
		}
		n := int64(binary.BigEndian.Uint32(h[4:]))
		w := stdout
		if h[0] == 2 {
			w = stderr
		}
		if w == nil {
			w = io.Discard
		}
		if _, err := io.CopyN(w, br, n); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// ExecCreateRequest is the exec create body (identical in libpod and the
// Docker Engine API).
type ExecCreateRequest struct {
	AttachStdin  bool     `json:"AttachStdin"`
	AttachStdout bool     `json:"AttachStdout"`
	AttachStderr bool     `json:"AttachStderr"`
	Tty          bool     `json:"Tty"`
	Cmd          []string `json:"Cmd"`
	Env          []string `json:"Env,omitempty"`
	User         string   `json:"User,omitempty"`
	WorkingDir   string   `json:"WorkingDir,omitempty"`
}

type idResponse struct {
	ID string `json:"Id"`
}

type execInspect struct {
	Running  bool `json:"Running"`
	ExitCode int  `json:"ExitCode"`
}

// ExecOptions tune Exec for an engine.
type ExecOptions struct {
	// AfterExec runs once the session is finished (or abandoned), with
	// running reporting whether it was still running. Podman uses it to
	// remove the session.
	AfterExec func(ctx context.Context, execID string, running bool)
}

// Exec runs cmd in container id over a hijacked connection and returns
// its exit code.
func (c *Client) Exec(ctx context.Context, id string, cmd []string, opts runtime.ExecOpts, eo ExecOptions) (int, error) {
	req := ExecCreateRequest{
		AttachStdin: opts.Stdin != nil, AttachStdout: true, AttachStderr: true, Tty: opts.TTY,
		Cmd: cmd, User: opts.User, WorkingDir: opts.WorkDir,
	}
	keys := make([]string, 0, len(opts.Env))
	for k := range opts.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		req.Env = append(req.Env, k+"="+opts.Env[k])
	}
	var created idResponse
	if err := c.Do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/exec", nil, req, &created); err != nil {
		return -1, err
	}
	running := true
	if eo.AfterExec != nil {
		defer func() { eo.AfterExec(ctx, created.ID, running) }()
	}
	if err := c.ExecStart(ctx, created.ID, opts); err != nil {
		return -1, err
	}
	// The exit code is recorded shortly after the stream closes.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var ei execInspect
		if err := c.Do(ctx, http.MethodGet, "/exec/"+url.PathEscape(created.ID)+"/json", nil, nil, &ei); err != nil {
			return -1, err
		}
		if !ei.Running || time.Now().After(deadline) {
			running = ei.Running
			return ei.ExitCode, nil
		}
		select {
		case <-ctx.Done():
			return -1, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// ExecStart starts an exec session on a dedicated connection that is
// hijacked after the response header, so stdin can be half-closed.
func (c *Client) ExecStart(ctx context.Context, execID string, opts runtime.ExecOpts) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	body, _ := json.Marshal(map[string]any{"Detach": false, "Tty": opts.TTY})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://d"+c.prefix+"/exec/"+url.PathEscape(execID)+"/start", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tcp")
	if err := req.Write(conn); err != nil {
		return err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return fmt.Errorf("exec start: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols && resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return c.CheckResponse(req, resp)
	}

	if opts.Stdin != nil {
		go func() {
			_, _ = io.Copy(conn, opts.Stdin)
			if cw, ok := conn.(interface{ CloseWrite() error }); ok {
				_ = cw.CloseWrite()
			}
		}()
	}
	stdout, stderr := opts.Stdout, opts.Stderr
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	var src io.Reader = br
	if resp.StatusCode == http.StatusOK {
		src = resp.Body
	}
	if opts.TTY {
		_, err = io.Copy(stdout, src)
	} else {
		err = Demux(src, stdout, stderr)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil && !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
}
