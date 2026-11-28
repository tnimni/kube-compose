package reconcile

import (
	"context"
	"errors"
	"testing"

	"github.com/kube-compose/kube-compose/internal/state"
)

// TestUninstallHistory: uninstall deletes the release history unless it
// is kept, and reports a release that does not exist.
func TestUninstallHistory(t *testing.T) {
	f := newFakeRuntime(t)
	d, store := newTestDeployer(t, f)
	ctx := context.Background()
	if err := d.Down(ctx, "ghost", DownOptions{}); !errors.Is(err, ErrReleaseNotFound) {
		t.Fatalf("uninstall of a missing release: %v", err)
	}
	install := func() {
		t.Helper()
		if _, err := d.Up(ctx, input(t, chartDir("init-and-sidecar"), "u", false)); err != nil {
			t.Fatal(err)
		}
	}
	install()
	if err := d.Down(ctx, "u", DownOptions{KeepHistory: true}); err != nil {
		t.Fatal(err)
	}
	if s := statuses(t, store, "u"); len(s) != 1 || s[0] != string(state.StatusUninstalled) {
		t.Fatalf("kept history %v", s)
	}
	if err := d.Down(ctx, "u", DownOptions{KeepHistory: true}); err == nil {
		t.Error("uninstalling twice with --keep-history must fail")
	}
	// Without --keep-history the record goes too.
	if err := d.Down(ctx, "u", DownOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.History("u"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("history after uninstall: %v", err)
	}
	install()
	if err := d.Down(ctx, "u", DownOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.History("u"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("history after uninstall: %v", err)
	}
	if err := d.Down(ctx, "u", DownOptions{}); !errors.Is(err, ErrReleaseNotFound) {
		t.Fatalf("second uninstall: %v", err)
	}
}
