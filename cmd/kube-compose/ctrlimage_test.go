package main

import (
	"os"
	"regexp"
	"testing"
)

// TestDefaultCtrlImage: the image built into the binary is the one the
// Makefile publishes, and the flag and environment variable replace it.
func TestDefaultCtrlImage(t *testing.T) {
	mk, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	value := func(name string) string {
		m := regexp.MustCompile(`(?m)^` + name + `\s*\?=\s*(\S+)$`).FindSubmatch(mk)
		if m == nil {
			t.Fatalf("Makefile does not set %s", name)
		}
		return string(m[1])
	}
	if want := value("CTRL_REPOSITORY") + ":" + value("CTRL_VERSION"); defaultCtrlImage() != want {
		t.Errorf("default kc-ctrl image %q, Makefile publishes %q", defaultCtrlImage(), want)
	}

	flag := func() string { return newInstallCmd().Flags().Lookup("ctrl-image").DefValue }
	t.Setenv("KUBE_COMPOSE_CTRL_IMAGE", "")
	if got := flag(); got != defaultCtrlImage() {
		t.Errorf("--ctrl-image default %q", got)
	}
	t.Setenv("KUBE_COMPOSE_CTRL_IMAGE", "localhost/kc-ctrl:dev")
	if got := flag(); got != "localhost/kc-ctrl:dev" {
		t.Errorf("--ctrl-image with the environment variable %q", got)
	}
	cmd := newInstallCmd()
	if err := cmd.Flags().Parse([]string{"--ctrl-image", "localhost/other:1"}); err != nil {
		t.Fatal(err)
	}
	if got := cmd.Flags().Lookup("ctrl-image").Value.String(); got != "localhost/other:1" {
		t.Errorf("--ctrl-image %q", got)
	}
}
