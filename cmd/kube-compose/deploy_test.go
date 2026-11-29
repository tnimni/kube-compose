package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kube-compose/kube-compose/internal/reconcile"
	"github.com/kube-compose/kube-compose/internal/state"
	ctrlv1 "github.com/kube-compose/kube-compose/pkg/ctrlconfig/v1"
)

// TestDeploySystemdLifecycle drives `deploy --target systemd` without
// systemd: install, upgrade (a removed replica), the runtime-API guard,
// the boot-time systemd-prepare, and uninstall.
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
		"--vip-mode", "secondary", "--ctrl-image", "localhost/kube-compose/kc-ctrl:test"}

	out, err := run(t, append([]string{"deploy", "shop", chart}, common...)...)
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

	out, err = run(t, append([]string{"deploy", "shop", chart, "--set", "replicas=1"}, common...)...)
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

	out, err = run(t, "uninstall", "shop", "--keep-history")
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
	if _, err := run(t, "deploy", "x", "chart", "--target", "kubernetes"); err == nil || !strings.Contains(err.Error(), "only \"systemd\"") {
		t.Fatalf("want a target error, got %v", err)
	}
}

// An upgrade that removes Pods stops them and clears the failed state
// systemd would otherwise keep for units whose files are gone.
func TestDeployForgetsRemovedUnits(t *testing.T) {
	root := t.TempDir()
	t.Setenv(dataDirEnv, filepath.Join(root, "data", "kube-compose"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(root, "run"))
	t.Setenv("CONTAINER_HOST", "unix://"+filepath.Join(root, "missing.sock"))
	calls := filepath.Join(root, "systemctl.log")
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	// Records every call in place of systemctl.
	script := "#!/bin/sh\necho \"$*\" >>'" + calls + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(script), 0o700); err != nil { //nolint:gosec // test script
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	chart := filepath.Join("..", "..", "test", "charts", "minimal-web")
	args := []string{"deploy", "shop", chart, "--target", "systemd", "--output-dir", filepath.Join(root, "units"),
		"--secret-dir", filepath.Join(root, "secrets"), "--allow-disk-secrets", "--vip-mode", "secondary",
		"--ctrl-image", "localhost/kube-compose/kc-ctrl:test", "--daemon-reload"}
	if out, err := run(t, args...); err != nil {
		t.Fatalf("deploy: %v\n%s", err, out)
	}
	if err := os.Remove(calls); err != nil {
		t.Fatal(err)
	}
	if out, err := run(t, append(args, "--set", "replicas=1")...); err != nil {
		t.Fatalf("upgrade: %v\n%s", err, out)
	}
	b, err := os.ReadFile(calls) //nolint:gosec // test path
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSpace(string(b)), "\n")
	for i, c := range got {
		got[i] = strings.TrimPrefix(c, "--user ")
	}
	reload := slices.Index(got, "daemon-reload")
	if reload < 0 {
		t.Fatalf("no daemon-reload: %q", got)
	}
	for _, unit := range []string{"shop-web-1-pod.service", "shop-web-1-web.service"} {
		if i := slices.Index(got, "stop "+unit); i < 0 || i > reload {
			t.Errorf("%s not stopped before daemon-reload: %q", unit, got)
		}
		if i := slices.Index(got, "reset-failed "+unit); i < reload {
			t.Errorf("%s not reset after daemon-reload: %q", unit, got)
		}
	}
	for _, c := range got {
		if strings.Contains(c, "web-0") {
			t.Errorf("a kept unit was touched: %q", c)
		}
	}
}
