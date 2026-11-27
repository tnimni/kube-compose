package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRootHelp(t *testing.T) {
	var out bytes.Buffer
	cmd := newRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("--help: %v", err)
	}
	if !strings.Contains(out.String(), "Helm charts") {
		t.Fatalf("unexpected help output:\n%s", out.String())
	}
}

func TestVersion(t *testing.T) {
	var out bytes.Buffer
	cmd := newRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"version"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("version: %v", err)
	}
	if !strings.HasPrefix(out.String(), "kube-compose ") {
		t.Fatalf("unexpected version output %q", out.String())
	}
}

func run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd := newRootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestTemplateCommand(t *testing.T) {
	out, err := run(t, "template", "../../test/charts/ingress-probes", "--release", "demo")
	if err != nil {
		t.Fatalf("template: %v\n%s", err, out)
	}
	for _, want := range []string{"# Source: ingress-probes/templates/deployment.yaml", "app.kubernetes.io/instance: demo", "name: api-migrate"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q", want)
		}
	}
	out, err = run(t, "template", "../../test/charts/ingress-probes", "--no-hooks")
	if err != nil || strings.Contains(out, "api-migrate") {
		t.Errorf("--no-hooks: err=%v hooks present=%v", err, strings.Contains(out, "api-migrate"))
	}
	out, err = run(t, "template", "--plan", "../../test/charts/ingress-probes")
	if err != nil {
		t.Fatal(err)
	}
	migrate := strings.Index(out, "pre-install:Job/default/api-migrate")
	seed := strings.Index(out, "pre-install:Job/default/api-seed")
	deploy := strings.Index(out, "Deployment/default/api")
	if migrate < 0 || seed < migrate || deploy < seed {
		t.Errorf("plan order wrong:\n%s", out)
	}
}

func TestLintCommand(t *testing.T) {
	out, err := run(t, "lint", "../../test/charts/minimal-web", "--strict")
	if err != nil || !strings.Contains(out, "4 supported, 0 degraded, 0 unsupported") {
		t.Fatalf("lint minimal-web: err=%v\n%s", err, out)
	}
	out, err = run(t, "lint", "../../test/charts/ingress-probes", "--set", "autoscaling.enabled=true")
	if err != nil || !strings.Contains(out, "HorizontalPodAutoscaler/default/api") {
		t.Fatalf("non-strict lint must pass: err=%v\n%s", err, out)
	}
	if _, err := run(t, "lint", "../../test/charts/ingress-probes", "--set", "autoscaling.enabled=true", "--strict"); err == nil {
		t.Fatal("--strict must fail on unsupported HPA")
	}
	out, err = run(t, "lint", "../../internal/k8s/testdata/lookup")
	if err != nil || !strings.Contains(out, "WARN") || !strings.Contains(out, "lookup") {
		t.Fatalf("lookup lint: err=%v\n%s", err, out)
	}
}
