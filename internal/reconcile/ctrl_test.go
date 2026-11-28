package reconcile

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

// TestCtrlListensOnItsOwnAddress: no wildcard listener may take a port on
// the Service IPs.
func TestCtrlListensOnItsOwnAddress(t *testing.T) {
	l, err := NewLayout("kc-x", netip.MustParsePrefix("10.90.1.0/24"), VIPModeRoute, netip.MustParsePrefix("10.96.0.0/16"))
	if err != nil {
		t.Fatal(err)
	}
	spec := CtrlPodSpec(CtrlPodInput{Release: "x", Namespace: "default", Layout: l, Image: "kc-ctrl:test", ConfigDir: "/c"})
	want := []string{
		"-admin-addr", "127.0.0.1:19090", "-dns-addr", "10.90.1.2:53",
		"-http-addr", "10.90.1.2:8080", "-https-addr", "10.90.1.2:8443",
	}
	if got := spec.Containers[0].Args; !slices.Equal(got, want) {
		t.Errorf("kc-ctrl args %q, want %q", got, want)
	}
	if test := spec.Containers[0].HealthCheck.Test; !slices.Contains(test, "127.0.0.1:19090") {
		t.Errorf("healthcheck %q does not probe the admin listener", test)
	}
}

// TestWaitFailsOnCtrlWarning: --wait must not report success when kc-ctrl
// could not open a listener.
func TestWaitFailsOnCtrlWarning(t *testing.T) {
	f := newFakeRuntime(t)
	f.applyWarning = "listen tcp 10.96.0.5:80: bind: address already in use"
	d, _ := newTestDeployer(t, f)
	if _, err := d.Up(context.Background(), input(t, chartDir("init-and-sidecar"), "quiet", false)); err != nil {
		t.Fatalf("without --wait: %v", err)
	}
	in := input(t, chartDir("init-and-sidecar"), "loud", false)
	in.Wait = true
	if _, err := d.Up(context.Background(), in); err == nil || !strings.Contains(err.Error(), "address already in use") {
		t.Fatalf("with --wait: %v", err)
	}
}
