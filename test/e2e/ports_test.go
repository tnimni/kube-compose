//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kube-compose/kube-compose/internal/reconcile"
)

// TestServicePortsDoNotCollide: Services on the ports kc-ctrl listens on
// itself get their own listeners and reach their own Pods. On Docker,
// kc-ctrl also forwards external names to Docker's resolver.
func TestServicePortsDoNotCollide(t *testing.T) {
	h := newHarness(t)
	rel := releaseName("ports")
	args := func(port string) []string {
		return append([]string{"--wait", "--set", "service.port=" + port}, secretArgs()...)
	}
	for i, port := range []string{"8080", "8443", "19090", "53"} {
		if i == 0 {
			h.up("minimal-web", rel, args(port)...)
		} else {
			h.mustRun(append([]string{"upgrade", rel, chart("minimal-web"), "--timeout", "3m"}, args(port)...)...)
		}
		web := h.podsOf(rel, "web-")[0]
		h.eventually(30*time.Second, "GET http://web:"+port, func() error {
			out, err := h.exec(web.ID, "web", "wget -q -T 3 -O- http://web:"+port)
			if err != nil {
				return err
			}
			if strings.TrimSpace(out) != "hello from minimal-web" {
				return fmt.Errorf("unexpected body %q", out)
			}
			return nil
		})
	}
	if h.runtime != "docker" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := reconcile.CtrlStatus(ctx, h.drv, h.ctrlPod(rel).ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(st.DNS.Upstreams, "127.0.0.11:53") {
		t.Errorf("kc-ctrl upstreams %v lack Docker's resolver", st.DNS.Upstreams)
	}
}
