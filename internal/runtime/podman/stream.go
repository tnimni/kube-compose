package podman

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

// demux splits a Docker/libpod multiplexed stream (8-byte frame headers:
// stream id, 3 zero bytes, big-endian uint32 length) into stdout and
// stderr. A stream that does not start with a valid header is copied to
// stdout raw (TTY mode).
func demux(r io.Reader, stdout, stderr io.Writer) error {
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

// exec runs cmd in container id over a hijacked connection.
func (c *Client) exec(ctx context.Context, id string, cmd []string, opts runtime.ExecOpts) (int, error) {
	req := execCreateRequest{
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
	if err := c.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/exec", nil, req, &created); err != nil {
		return -1, err
	}
	running := true
	defer func() { c.execRemove(ctx, created.ID, running) }()
	if err := c.execStart(ctx, created.ID, opts); err != nil {
		return -1, err
	}
	// The exit code is recorded shortly after the stream closes.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var ei execInspect
		if err := c.do(ctx, http.MethodGet, "/exec/"+url.PathEscape(created.ID)+"/json", nil, nil, &ei); err != nil {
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

// execRemove deletes a finished exec session. Podman otherwise keeps
// API-created sessions for exit_command_delay (5 minutes), and each one
// holds memory in the service: polling kc-ctrl /status through exec
// during a long rollout wait got the rootless service OOM-killed. It is
// best effort: errors (e.g. an engine without the endpoint) are ignored.
func (c *Client) execRemove(ctx context.Context, execID string, force bool) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	_ = c.do(rctx, http.MethodPost, "/exec/"+url.PathEscape(execID)+"/remove", nil, map[string]bool{"Force": force}, nil)
}

// execStart starts an exec session on a dedicated connection that is
// hijacked after the response header, so stdin can be half-closed.
func (c *Client) execStart(ctx context.Context, execID string, opts runtime.ExecOpts) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	body, _ := json.Marshal(map[string]any{"Detach": false, "Tty": opts.TTY})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://d"+APIPrefix+"/exec/"+url.PathEscape(execID)+"/start", bytes.NewReader(body))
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
		return checkResponse(req, resp)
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
		err = demux(src, stdout, stderr)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil && !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
}
