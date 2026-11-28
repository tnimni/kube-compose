// Package docker implements the runtime Driver on the Docker Engine API
// over a Unix socket, using only net/http (no Docker SDK, no cgo).
//
// Docker has no Pods, so a Pod is emulated as a group of containers: a
// minimal pause container (registry.k8s.io/pause) owns the network, IPC
// and UTS namespaces, the Pod's hostname, DNS settings, published ports
// and sysctls, and every init, app and sidecar container joins it with
// NetworkMode and IpcMode "container:<pause ID>". The pause container's
// ID is the Pod ID.
package docker

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/kube-compose/kube-compose/internal/runtime/engineapi"
)

// APIVersion is the Docker Engine API version every request targets.
// 1.45 (Docker 26) added volume subpath mounts.
const APIVersion = "1.45"

// APIPrefix is the request path prefix for APIVersion.
const APIPrefix = "/v" + APIVersion

// SocketCandidates returns the sockets probed by DiscoverSocket, in order:
// $DOCKER_HOST (unix:// only), the Docker Desktop socket
// (~/.docker/run/docker.sock), the rootless sockets
// ($XDG_RUNTIME_DIR/docker.sock, /run/user/$UID/docker.sock) and
// /var/run/docker.sock.
func SocketCandidates() []string {
	home, _ := os.UserHomeDir()
	return socketCandidates(os.Getenv, os.Geteuid(), home)
}

func socketCandidates(getenv func(string) string, euid int, home string) []string {
	var out []string
	if h := getenv("DOCKER_HOST"); h != "" {
		if p, ok := strings.CutPrefix(h, "unix://"); ok {
			out = append(out, p)
		}
	}
	if home != "" {
		out = append(out, filepath.Join(home, ".docker", "run", "docker.sock"))
	}
	if x := getenv("XDG_RUNTIME_DIR"); x != "" {
		out = append(out, filepath.Join(x, "docker.sock"))
	}
	if euid > 0 {
		out = append(out, filepath.Join("/run/user", strconv.Itoa(euid), "docker.sock"))
	}
	return append(out, "/var/run/docker.sock")
}

// DiscoverSocket returns the first candidate socket that exists. When
// $DOCKER_HOST is set to a non-unix URL an error is returned.
func DiscoverSocket() (string, error) {
	if h := os.Getenv("DOCKER_HOST"); h != "" && !strings.HasPrefix(h, "unix://") {
		return "", fmt.Errorf("DOCKER_HOST=%q: only unix:// sockets are supported", h)
	}
	cands := SocketCandidates()
	for _, c := range cands {
		if fi, err := os.Stat(c); err == nil && fi.Mode()&os.ModeSocket != 0 {
			return c, nil
		}
	}
	return "", fmt.Errorf("no Docker API socket found (tried %s); start Docker (or Docker Desktop), "+
		"or set DOCKER_HOST=unix:///path/to/docker.sock", strings.Join(cands, ", "))
}

// Client is a minimal Docker Engine API client.
type Client struct {
	*engineapi.Client
}

// NewClient returns a client for the Unix socket at path.
func NewClient(path string) *Client {
	return &Client{Client: engineapi.New("docker", path, APIPrefix)}
}

// APIError is a non-2xx Docker response.
type APIError = engineapi.APIError

// versionAtLeast compares dotted API versions such as "1.45" and "1.52".
func versionAtLeast(have, want string) bool {
	hp, wp := strings.Split(have, "."), strings.Split(want, ".")
	for i := 0; i < len(wp); i++ {
		var h, w int
		if i < len(hp) {
			h, _ = strconv.Atoi(hp[i])
		}
		w, _ = strconv.Atoi(wp[i])
		if h != w {
			return h > w
		}
	}
	return true
}
