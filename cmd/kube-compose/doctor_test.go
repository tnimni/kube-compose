package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kube-compose/kube-compose/internal/reconcile"
)

func TestDoctorUnreachableRuntime(t *testing.T) {
	env := doctorEnv{ //nolint:gosec // test fixture, no credentials
		runtime: "docker", goos: "linux", secretRoot: "/run/user/1000/kube-compose", dataDir: "/data",
		open:   func(string, string) (reconcile.Runtime, error) { return nil, errors.New("no Docker API socket found") },
		fsType: func(string) (string, bool, error) { return "tmpfs", true, nil },
	}
	checks := runDoctor(context.Background(), env)
	byName := map[string]doctorCheck{}
	for _, c := range checks {
		byName[c.Name] = c
	}
	if c := byName["runtime socket"]; c.Status != checkFail || !strings.Contains(c.Hint, "systemctl start docker") {
		t.Fatalf("socket check %+v", c)
	}
	if c := byName["Secret tmpfs"]; c.Status != checkOK {
		t.Fatalf("tmpfs check %+v", c)
	}
	var b bytes.Buffer
	if err := printDoctor(&b, checks); err != nil || !strings.Contains(b.String(), "FAIL") || !strings.Contains(b.String(), "hint:") {
		t.Fatalf("table:\n%s (%v)", b.String(), err)
	}
}

func TestDoctorSecretOnDisk(t *testing.T) {
	env := doctorEnv{secretRoot: t.TempDir() + "/missing/dir", goos: "darwin",
		fsType: func(string) (string, bool, error) { return "apfs", false, nil }}
	checks := hostChecks(env)
	if checks[0].Status != checkWarn || !strings.Contains(checks[0].Hint, "--allow-disk-secrets") {
		t.Fatalf("%+v", checks[0])
	}
}

func TestExistingAncestor(t *testing.T) {
	d := t.TempDir()
	if got := existingAncestor(d + "/a/b/c"); got != d {
		t.Fatalf("got %s want %s", got, d)
	}
}
