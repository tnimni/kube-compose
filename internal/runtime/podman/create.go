package podman

import (
	"context"
	"net/http"
	"os"
	"strings"
	"time"
)

// defaultBindWait bounds how long a container create waits for a bind
// source the engine cannot see yet.
const defaultBindWait = 45 * time.Second

// createContainer creates a container, waiting out stale bind sources.
//
// Podman Machine shares host directories with its VM through a file
// system that caches lookups, so for a few seconds after a directory is
// removed and created again (uninstall, then install) the VM still
// reports it missing. The create is retried only while the engine says a
// bind source is missing although it exists on this host.
func (d *Driver) createContainer(ctx context.Context, req *containerCreateRequest, out any) error {
	deadline := time.Now().Add(d.bindWait)
	delay := 250 * time.Millisecond
	warned := false
	for {
		err := d.c.do(ctx, http.MethodPost, "/containers/create", nil, req, out)
		if err == nil || !time.Now().Before(deadline) {
			return err
		}
		src := staleBindSource(err, req.Mounts)
		if src == "" {
			return err
		}
		if !warned {
			d.logger.Warn("Podman cannot see a mounted path yet; retrying", "path", src, "timeout", d.bindWait)
			warned = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay = min(2*delay, 4*time.Second)
	}
}

// staleBindSource returns the bind source that err reports as missing
// but that exists on this host, or "".
func staleBindSource(err error, mounts []ociMount) string {
	for _, m := range mounts {
		if m.Type != "bind" || !strings.Contains(err.Error(), "statfs "+m.Source+": no such file or directory") {
			continue
		}
		if _, statErr := os.Stat(m.Source); statErr == nil {
			return m.Source
		}
	}
	return ""
}
