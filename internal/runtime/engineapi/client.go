// Package engineapi is the HTTP-over-Unix-socket plumbing shared by the
// Podman (libpod) and Docker Engine API drivers: JSON requests, long-lived
// streams, multiplexed log/exec streams and hijacked exec sessions. It
// uses only net/http (no engine SDKs, no cgo).
package engineapi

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
	"strings"
	"time"

	"github.com/kube-compose/kube-compose/internal/runtime"
)

// Client is a minimal JSON client for an engine API on a Unix socket.
type Client struct {
	engine string // "podman" | "docker", used in errors
	socket string
	prefix string // e.g. "/v5.0.0/libpod" or "/v1.45"
	http   *http.Client
	// stream is used for long-lived requests (wait, logs, exec, pull).
	stream *http.Client
}

// New returns a client for the Unix socket at path. Every request path
// is prefixed with prefix.
func New(engine, path, prefix string) *Client {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	}
	tr := &http.Transport{DialContext: dial, MaxIdleConns: 8, IdleConnTimeout: 30 * time.Second}
	str := &http.Transport{DialContext: dial, DisableKeepAlives: true}
	return &Client{
		engine: engine,
		socket: path,
		prefix: prefix,
		http:   &http.Client{Transport: tr, Timeout: 5 * time.Minute},
		stream: &http.Client{Transport: str},
	}
}

// Socket returns the socket path.
func (c *Client) Socket() string { return c.socket }

// Prefix returns the API path prefix.
func (c *Client) Prefix() string { return c.prefix }

// APIError is a non-2xx engine response.
type APIError struct {
	Engine       string
	Method, Path string
	Status       int
	Message      string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s %s %s: %d %s", e.Engine, e.Method, e.Path, e.Status, e.Message)
}

// Is maps 404 to runtime.ErrNotFound.
func (e *APIError) Is(target error) bool {
	return target == runtime.ErrNotFound && e.Status == http.StatusNotFound
}

// IsStatus reports whether err is an APIError with the given status.
func IsStatus(err error, code int) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == code
}

// NewRequest builds a request for path (below the prefix) with an
// optional JSON body.
func (c *Client) NewRequest(ctx context.Context, method, path string, q url.Values, body any) (*http.Request, error) {
	u := "http://d" + c.prefix + path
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

// CheckResponse converts a non-2xx (and non-304) response to an APIError.
func (c *Client) CheckResponse(req *http.Request, resp *http.Response) error {
	if resp.StatusCode < 300 || resp.StatusCode == http.StatusNotModified {
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var m struct {
		Message string `json:"message"`
	}
	msg := strings.TrimSpace(string(b))
	if json.Unmarshal(b, &m) == nil && m.Message != "" {
		msg = m.Message
	}
	return &APIError{Engine: c.engine, Method: req.Method, Path: req.URL.Path, Status: resp.StatusCode, Message: msg}
}

// Do performs a request and decodes a JSON response into out (if non-nil).
func (c *Client) Do(ctx context.Context, method, path string, q url.Values, body, out any) error {
	req, err := c.NewRequest(ctx, method, path, q, body)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s %s: %w", c.engine, method, path, err)
	}
	defer resp.Body.Close()
	if err := c.CheckResponse(req, resp); err != nil {
		return err
	}
	if out == nil || resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("%s %s %s: decode response: %w", c.engine, method, path, err)
	}
	return nil
}

// OpenStream performs a request on the non-pooled client and returns the
// open response; the caller closes the body.
func (c *Client) OpenStream(ctx context.Context, method, path string, q url.Values, body any) (*http.Response, error) {
	req, err := c.NewRequest(ctx, method, path, q, body)
	if err != nil {
		return nil, err
	}
	resp, err := c.stream.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s %s: %w", c.engine, method, path, err)
	}
	if err := c.CheckResponse(req, resp); err != nil {
		return nil, errors.Join(err, resp.Body.Close())
	}
	return resp, nil
}

// Exists performs a GET and reports 2xx as true and 404 as false.
func (c *Client) Exists(ctx context.Context, path string) (bool, error) {
	err := c.Do(ctx, http.MethodGet, path, nil, nil, nil)
	switch {
	case err == nil:
		return true, nil
	case IsStatus(err, http.StatusNotFound):
		return false, nil
	default:
		return false, err
	}
}

// LabelFilters encodes list filters for label key=value pairs (the same
// format in libpod and the Docker Engine API).
func LabelFilters(labels ...string) url.Values {
	b, _ := json.Marshal(map[string][]string{"label": labels})
	return url.Values{"filters": {string(b)}}
}
