// Package podman implements the runtime Driver on Podman's libpod REST API
// over a Unix socket, using only net/http (no podman bindings, no cgo).
package podman

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kube-compose/kube-compose/internal/runtime"
)

// APIPrefix is the libpod API version every request targets.
const APIPrefix = "/v5.0.0/libpod"

// SocketCandidates returns the sockets probed by DiscoverSocket, in order:
// $CONTAINER_HOST (unix:// only), $XDG_RUNTIME_DIR/podman/podman.sock,
// /run/user/$UID/podman/podman.sock and /run/podman/podman.sock. On macOS
// the API sockets forwarded by Podman Machine are appended.
func SocketCandidates() []string {
	return socketCandidates(os.Getenv, os.Geteuid(), machineSockets)
}

func socketCandidates(getenv func(string) string, euid int, machine func() []string) []string {
	var out []string
	if h := getenv("CONTAINER_HOST"); h != "" {
		if p, ok := strings.CutPrefix(h, "unix://"); ok {
			out = append(out, p)
		}
	}
	if x := getenv("XDG_RUNTIME_DIR"); x != "" {
		out = append(out, filepath.Join(x, "podman", "podman.sock"))
	}
	if euid > 0 {
		out = append(out, filepath.Join("/run/user", strconv.Itoa(euid), "podman", "podman.sock"))
	}
	out = append(out, "/run/podman/podman.sock")
	if machine != nil {
		out = append(out, machine()...)
	}
	return out
}

// machineSockets lists Podman Machine API sockets on macOS.
func machineSockets() []string {
	var out []string
	if tmp := os.TempDir(); tmp != "" {
		m, _ := filepath.Glob(filepath.Join(tmp, "podman", "*-api.sock"))
		out = append(out, m...)
	}
	if h, err := os.UserHomeDir(); err == nil {
		m, _ := filepath.Glob(filepath.Join(h, ".local", "share", "containers", "podman", "machine", "*", "podman.sock"))
		out = append(out, m...)
	}
	return out
}

// DiscoverSocket returns the first candidate socket that exists. When
// $CONTAINER_HOST is set to a non-unix URL an error is returned.
func DiscoverSocket() (string, error) {
	if h := os.Getenv("CONTAINER_HOST"); h != "" && !strings.HasPrefix(h, "unix://") {
		return "", fmt.Errorf("CONTAINER_HOST=%q: only unix:// sockets are supported", h)
	}
	cands := SocketCandidates()
	for _, c := range cands {
		if fi, err := os.Stat(c); err == nil && fi.Mode()&os.ModeSocket != 0 {
			return c, nil
		}
	}
	return "", fmt.Errorf("no Podman API socket found (tried %s); start it with `systemctl --user start podman.socket` "+
		"or `podman machine start`, or set CONTAINER_HOST=unix:///path/to/podman.sock", strings.Join(cands, ", "))
}

// Client is a minimal libpod REST client.
type Client struct {
	socket string
	http   *http.Client
	// stream is used for long-lived requests (wait, logs, exec, pull).
	stream *http.Client
}

// NewClient returns a client for the Unix socket at path.
func NewClient(path string) *Client {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	}
	tr := &http.Transport{DialContext: dial, MaxIdleConns: 8, IdleConnTimeout: 30 * time.Second}
	str := &http.Transport{DialContext: dial, DisableKeepAlives: true}
	return &Client{
		socket: path,
		http:   &http.Client{Transport: tr, Timeout: 5 * time.Minute},
		stream: &http.Client{Transport: str},
	}
}

// Socket returns the socket path.
func (c *Client) Socket() string { return c.socket }

// APIError is a non-2xx libpod response.
type APIError struct {
	Method, Path string
	Status       int
	Message      string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("podman %s %s: %d %s", e.Method, e.Path, e.Status, e.Message)
}

// Is maps 404 to runtime.ErrNotFound.
func (e *APIError) Is(target error) bool {
	return target == runtime.ErrNotFound && e.Status == http.StatusNotFound
}

func isStatus(err error, code int) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == code
}

func (c *Client) newRequest(ctx context.Context, method, path string, q url.Values, body any) (*http.Request, error) {
	u := "http://d" + APIPrefix + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var rd io.Reader = http.NoBody
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

func checkResponse(req *http.Request, resp *http.Response) error {
	if resp.StatusCode < 300 || resp.StatusCode == http.StatusNotModified {
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var m struct {
		Message string `json:"message"`
		Cause   string `json:"cause"`
	}
	msg := strings.TrimSpace(string(b))
	if json.Unmarshal(b, &m) == nil && m.Message != "" {
		msg = m.Message
	}
	return &APIError{Method: req.Method, Path: req.URL.Path, Status: resp.StatusCode, Message: msg}
}

// do performs a request and decodes a JSON response into out (if non-nil).
func (c *Client) do(ctx context.Context, method, path string, q url.Values, body, out any) error {
	req, err := c.newRequest(ctx, method, path, q, body)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("podman %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if err := checkResponse(req, resp); err != nil {
		return err
	}
	if out == nil || resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("podman %s %s: decode response: %w", method, path, err)
	}
	return nil
}

// openStream performs a request on the non-pooled client and returns the
// open response; the caller closes the body.
func (c *Client) openStream(ctx context.Context, method, path string, q url.Values, body any) (*http.Response, error) {
	req, err := c.newRequest(ctx, method, path, q, body)
	if err != nil {
		return nil, err
	}
	resp, err := c.stream.Do(req)
	if err != nil {
		return nil, fmt.Errorf("podman %s %s: %w", method, path, err)
	}
	if err := checkResponse(req, resp); err != nil {
		return nil, errors.Join(err, resp.Body.Close())
	}
	return resp, nil
}

// exists calls a libpod .../exists endpoint.
func (c *Client) exists(ctx context.Context, path string) (bool, error) {
	err := c.do(ctx, http.MethodGet, path, nil, nil, nil)
	switch {
	case err == nil:
		return true, nil
	case isStatus(err, http.StatusNotFound):
		return false, nil
	default:
		return false, err
	}
}

// labelFilters encodes libpod list filters for label key=value pairs.
func labelFilters(labels ...string) url.Values {
	b, _ := json.Marshal(map[string][]string{"label": labels})
	return url.Values{"filters": {string(b)}}
}
