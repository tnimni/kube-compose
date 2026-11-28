package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kube-compose/kube-compose/internal/reconcile"
	"github.com/kube-compose/kube-compose/internal/state"
	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

// TestDeploySystemdLifecycle drives `deploy --target systemd` without
// systemd: install, upgrade (a removed replica), the runtime-API guard,
// the boot-time systemd-prepare, and --uninstall.
func TestDeploySystemdLifecycle(t *testing.T) {
	root := t.TempDir()
	t.Setenv(dataDirEnv, filepath.Join(root, "data", "kube-compose"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(root, "run"))
	// No reachable Podman API: host detection falls back to /proc.
	t.Setenv("CONTAINER_HOST", "unix://"+filepath.Join(root, "missing.sock"))
	units := filepath.Join(root, "units")
	secrets := filepath.Join(root, "secrets")
	chart := filepath.Join("..", "..", "test", "charts", "minimal-web")
	common := []string{"--target", "systemd", "--output-dir", units, "--secret-dir", secrets, "--allow-disk-secrets",
		"--release", "shop", "--vip-mode", "secondary", "--ctrl-image", "localhost/kube-compose/kc-ctrl:test"}

	out, err := run(t, append([]string{"deploy", chart}, common...)...)
	if err != nil {
		t.Fatalf("deploy: %v\n%s", err, out)
	}
	for _, f := range []string{"shop.network", "shop-kc-ctrl.pod", "shop-kc-ctrl.container", "shop-web-0.pod",
		"shop-web-0-web.container", "shop-web-1.pod", "shop-web-1-web.container"} {
		if _, err := os.Stat(filepath.Join(units, f)); err != nil {
			t.Errorf("unit %s not written: %v", f, err)
		}
	}
	if !strings.Contains(out, "next: systemctl ") || !strings.Contains(out, "daemon-reload") {
		t.Errorf("deploy output lacks next steps:\n%s", out)
	}
	data := filepath.Join(root, "data", "kube-compose")
	cfgPath := filepath.Join(data, "systemd", "shop", "ctrl", ctrlv1.ConfigFileName)
	if gen, err := reconcile.ReadGeneration(cfgPath); err != nil || gen != 1 {
		t.Fatalf("ctrl-config generation = %d, %v; want 1", gen, err)
	}
	token := filepath.Join(secrets, "shop", "default", "web-0", "credentials", "API_TOKEN")
	if b, err := os.ReadFile(token); err != nil || string(b) != "s3cr3t-token" { //nolint:gosec // test path
		t.Fatalf("Secret volume not materialized: %q, %v", b, err)
	}

	out, err = run(t, append([]string{"deploy", chart, "--set", "replicas=1"}, common...)...)
	if err != nil {
		t.Fatalf("upgrade: %v\n%s", err, out)
	}
	if !strings.Contains(out, "removed shop-web-1.pod") || !strings.Contains(out, "removed shop-web-1-web.container") {
		t.Errorf("upgrade did not remove the dropped replica:\n%s", out)
	}
	if gen, _ := reconcile.ReadGeneration(cfgPath); gen != 2 {
		t.Errorf("ctrl-config generation = %d after upgrade, want 2", gen)
	}
	var cfg ctrlv1.Config
	b, _ := os.ReadFile(cfgPath) //nolint:gosec // test path
	if err := json.Unmarshal(b, &cfg); err != nil || len(cfg.Services) != 1 || len(cfg.Services[0].Endpoints) != 1 {
		t.Errorf("ctrl-config after upgrade: %+v (%v)", cfg.Services, err)
	}

	store, err := state.Open(filepath.Join(data, "state.db"), state.Options{})
	if err != nil {
		t.Fatal(err)
	}
	rev, err := store.DeployedRevision("shop")
	if err != nil || rev.Target != state.TargetSystemd || rev.Number != 2 {
		t.Fatalf("deployed revision = %+v, %v", rev, err)
	}
	if err := reconcile.CheckRuntimeTarget(store, "shop"); !errors.Is(err, reconcile.ErrSystemdRelease) {
		t.Errorf("runtime-API commands must refuse a systemd release, got %v", err)
	}

	// A reboot empties tmpfs; the .network unit's systemd-prepare
	// rebuilds the Secret files from the state database.
	if err := os.RemoveAll(secrets); err != nil {
		t.Fatal(err)
	}
	if out, err := run(t, "systemd-prepare", "shop", "--state", filepath.Join(data, "state.db")); err != nil {
		t.Fatalf("systemd-prepare: %v\n%s", err, out)
	}
	if b, err := os.ReadFile(token); err != nil || string(b) != "s3cr3t-token" { //nolint:gosec // test path
		t.Fatalf("systemd-prepare did not restore the Secret: %q, %v", b, err)
	}
	network, err := os.ReadFile(filepath.Join(units, "shop.network")) //nolint:gosec // test path
	if err != nil || !strings.Contains(string(network), "systemd-prepare shop --state ") {
		t.Errorf("network unit does not run systemd-prepare:\n%s", network)
	}

	out, err = run(t, "deploy", "shop", "--target", "systemd", "--uninstall", "--output-dir", units)
	if err != nil {
		t.Fatalf("uninstall: %v\n%s", err, out)
	}
	left, _ := os.ReadDir(units)
	if len(left) != 0 {
		t.Errorf("uninstall left %d files in the unit directory", len(left))
	}
	if _, err := os.Stat(filepath.Join(secrets, "shop")); !os.IsNotExist(err) {
		t.Errorf("uninstall left Secret files: %v", err)
	}
	if latest, err := store.LatestRevision("shop"); err != nil || latest.Status != state.StatusUninstalled {
		t.Errorf("latest revision = %+v, %v; want uninstalled", latest, err)
	}
}

func TestDeployRequiresSystemdTarget(t *testing.T) {
	if _, err := run(t, "deploy", "x", "--target", "kubernetes"); err == nil || !strings.Contains(err.Error(), "only \"systemd\"") {
		t.Fatalf("want a target error, got %v", err)
	}
}
