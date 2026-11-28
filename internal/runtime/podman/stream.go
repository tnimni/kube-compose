package podman

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/kube-compose/kube-compose/internal/runtime"
	"github.com/kube-compose/kube-compose/internal/runtime/engineapi"
)

// demux splits a multiplexed log or exec stream into stdout and stderr.
func demux(r io.Reader, stdout, stderr io.Writer) error { return engineapi.Demux(r, stdout, stderr) }

// exec runs cmd in container id and removes the finished session.
func (c *Client) exec(ctx context.Context, id string, cmd []string, opts runtime.ExecOpts) (int, error) {
	return c.Exec(ctx, id, cmd, opts, engineapi.ExecOptions{AfterExec: c.execRemove})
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
