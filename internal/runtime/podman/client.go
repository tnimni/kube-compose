// Package podman implements the runtime Driver on Podman's libpod REST API
// over a Unix socket, using only net/http (no podman bindings, no cgo).
package podman

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/kube-compose/kube-compose/internal/runtime/engineapi"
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
	*engineapi.Client
}

// NewClient returns a client for the Unix socket at path.
func NewClient(path string) *Client {
	return &Client{Client: engineapi.New("podman", path, APIPrefix)}
}

// APIError is a non-2xx libpod response.
type APIError = engineapi.APIError

func (c *Client) do(ctx context.Context, method, path string, q url.Values, body, out any) error {
	return c.Do(ctx, method, path, q, body, out)
}

func (c *Client) openStream(ctx context.Context, method, path string, q url.Values, body any) (*http.Response, error) {
	return c.OpenStream(ctx, method, path, q, body)
}

func (c *Client) exists(ctx context.Context, path string) (bool, error) { return c.Exists(ctx, path) }

// labelFilters encodes libpod list filters for label key=value pairs.
func labelFilters(labels ...string) url.Values { return engineapi.LabelFilters(labels...) }
