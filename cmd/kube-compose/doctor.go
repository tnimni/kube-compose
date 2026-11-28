package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/kube-compose/kube-compose/internal/materializer"
	"github.com/kube-compose/kube-compose/internal/reconcile"
	"github.com/kube-compose/kube-compose/internal/runtime"
	"github.com/kube-compose/kube-compose/internal/runtime/docker"
	"github.com/kube-compose/kube-compose/internal/runtime/podman"
)

// Doctor check results.
const (
	checkOK   = "ok"
	checkInfo = "info"
	checkWarn = "warn"
	checkFail = "fail"
)

type doctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
	Hint   string `json:"hint,omitempty"`
}

// doctorEnv is what the checks inspect; tests replace the host parts.
type doctorEnv struct {
	runtime    string
	socket     string
	ctrlImage  string
	secretRoot string
	dataDir    string
	goos       string
	open       func(name, socket string) (reconcile.Runtime, error)
	fsType     func(string) (string, bool, error)
}

// imagePresenter is implemented by both drivers.
type imagePresenter interface {
	ImagePresent(ctx context.Context, ref string) (bool, error)
}

func newDoctorCmd() *cobra.Command {
	var (
		rf     runtimeFlags
		output string
	)
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check host prerequisites for the selected container runtime",
		Long: `Check that this host can run releases: the runtime API socket and version,
rootless mode, pasta (rootless Podman), cgroup v2 and delegated controllers,
the Service IP mode, the unprivileged port start (Ingress on ports 80/443),
SELinux, tmpfs for Secret volumes and the kc-ctrl image.

Warnings name the exact fix. The exit code is 1 when a check fails.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := checkOutput(output); err != nil {
				return err
			}
			data, err := dataDir()
			if err != nil {
				return err
			}
			env := doctorEnv{
				runtime: rf.runtime, socket: rf.socket, ctrlImage: rf.ctrlImage, secretRoot: rf.secretRoot(data),
				dataDir: data, goos: goruntime.GOOS, open: openRuntime, fsType: materializer.FSType,
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
			defer cancel()
			checks := runDoctor(ctx, env)
			out := cmd.OutOrStdout()
			if output == "json" {
				if err := writeJSON(out, checks); err != nil {
					return err
				}
			} else if err := printDoctor(out, checks); err != nil {
				return err
			}
			for _, c := range checks {
				if c.Status == checkFail {
					return &exitError{code: 1}
				}
			}
			return nil
		},
	}
	rf.register(cmd.Flags())
	cmd.Flags().StringVarP(&output, "output", "o", "table", "output format: table or json")
	return cmd
}

func printDoctor(w io.Writer, checks []doctorCheck) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "STATUS\tCHECK\tDETAIL")
	for _, c := range checks {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", strings.ToUpper(c.Status), c.Name, c.Detail)
		if c.Hint != "" {
			fmt.Fprintf(tw, "\t\t  hint: %s\n", c.Hint)
		}
	}
	return tw.Flush()
}

// runDoctor runs every check. A failure to reach the runtime skips the
// checks that need it.
func runDoctor(ctx context.Context, env doctorEnv) []doctorCheck {
	var out []doctorCheck
	add := func(c doctorCheck) { out = append(out, c) }

	drv, err := env.open(env.runtime, env.socket)
	if err != nil {
		add(doctorCheck{Name: "runtime socket", Status: checkFail, Detail: err.Error(), Hint: socketHint(env.runtime, env.goos)})
		return append(out, hostChecks(env)...)
	}
	sock := socketOf(drv)
	caps, err := drv.DetectCapabilities(ctx)
	if err != nil {
		add(doctorCheck{Name: "runtime API", Status: checkFail, Detail: fmt.Sprintf("%s: %v", sock, err), Hint: socketHint(env.runtime, env.goos)})
		return append(out, hostChecks(env)...)
	}
	mode := "rootful"
	if caps.Rootless {
		mode = "rootless"
	}
	add(doctorCheck{Name: "runtime API", Status: checkOK, Detail: fmt.Sprintf("%s %s (%s) via %s", caps.RuntimeName, caps.Version, mode, sock)})

	if caps.CgroupV2 {
		add(doctorCheck{Name: "cgroup v2", Status: checkOK, Detail: "unified hierarchy"})
	} else {
		add(doctorCheck{Name: "cgroup v2", Status: checkWarn, Detail: "cgroup v1: CPU and memory limits may be ignored",
			Hint: "boot with systemd.unified_cgroup_hierarchy=1"})
	}
	out = append(out, runtimeChecks(ctx, drv, caps)...)

	if caps.SupportsNetavarkRoutes {
		add(doctorCheck{Name: "Service IPs", Status: checkOK, Detail: "route mode: Netavark routes the Service CIDR to kc-ctrl"})
	} else {
		add(doctorCheck{Name: "Service IPs", Status: checkOK,
			Detail: "secondary-IP mode: Service IPs are secondary addresses on kc-ctrl in the project subnet"})
	}

	switch p := caps.UnprivilegedPortStart; {
	case p < 0:
		add(doctorCheck{Name: "unprivileged ports", Status: checkInfo,
			Detail: "unknown: the engine runs in a VM; host ports are published by the VM's port forwarder"})
	case caps.Rootless && p > 80:
		add(doctorCheck{Name: "unprivileged ports", Status: checkWarn,
			Detail: fmt.Sprintf("net.ipv4.ip_unprivileged_port_start=%d: rootless %s cannot publish Ingress on 80/443", p, caps.RuntimeName),
			Hint:   "sudo sysctl -w net.ipv4.ip_unprivileged_port_start=80 (persist in /etc/sysctl.d/), or use --ingress-http-port 8080 --ingress-https-port 8443"})
	default:
		add(doctorCheck{Name: "unprivileged ports", Status: checkOK, Detail: fmt.Sprintf("net.ipv4.ip_unprivileged_port_start=%d", p)})
	}

	if caps.SELinuxEnforcing {
		add(doctorCheck{Name: "SELinux", Status: checkInfo, Detail: "enforcing: ConfigMap, Secret and --dev-mount paths are relabeled with :z/:Z"})
	} else {
		add(doctorCheck{Name: "SELinux", Status: checkOK, Detail: "not enforcing"})
	}

	if ip, ok := drv.(imagePresenter); ok && env.ctrlImage != "" {
		present, err := ip.ImagePresent(ctx, env.ctrlImage)
		switch {
		case err != nil:
			add(doctorCheck{Name: "kc-ctrl image", Status: checkWarn, Detail: fmt.Sprintf("%s: %v", env.ctrlImage, err)})
		case present:
			add(doctorCheck{Name: "kc-ctrl image", Status: checkOK, Detail: env.ctrlImage})
		case strings.HasPrefix(env.ctrlImage, "localhost/"):
			add(doctorCheck{Name: "kc-ctrl image", Status: checkFail, Detail: env.ctrlImage + " is not in the " + caps.RuntimeName + " image store",
				Hint: "make build-ctrl-image CONTAINER_ENGINE=" + caps.RuntimeName + ", or pass --ctrl-image <registry image>"})
		default:
			add(doctorCheck{Name: "kc-ctrl image", Status: checkInfo, Detail: env.ctrlImage + " is pulled on the first install"})
		}
	}
	return append(out, hostChecks(env)...)
}

// runtimeChecks are the driver-specific checks.
func runtimeChecks(ctx context.Context, drv reconcile.Runtime, caps runtime.Capabilities) []doctorCheck {
	var out []doctorCheck
	switch d := drv.(type) {
	case *podman.Driver:
		h, err := d.Info(ctx)
		if err != nil {
			return nil
		}
		if caps.Rootless {
			if h.Pasta != "" {
				out = append(out, doctorCheck{Name: "pasta", Status: checkOK, Detail: h.Pasta})
			} else {
				out = append(out, doctorCheck{Name: "pasta", Status: checkWarn, Detail: "not found: rootless networking needs pasta on Podman 5+",
					Hint: "install the passt package"})
			}
		}
		var missing []string
		for _, c := range []string{"cpu", "memory"} {
			if !h.HasController(c) {
				missing = append(missing, c)
			}
		}
		if len(missing) > 0 {
			out = append(out, doctorCheck{Name: "cgroup controllers", Status: checkWarn,
				Detail: "not delegated: " + strings.Join(missing, ", ") + " (those resource limits are dropped)",
				Hint:   "add Delegate=cpu cpuset io memory pids to /etc/systemd/system/user@.service.d/delegate.conf and log in again"})
		} else {
			out = append(out, doctorCheck{Name: "cgroup controllers", Status: checkOK, Detail: "cpu and memory available"})
		}
	case *docker.Driver:
		h, err := d.Info(ctx)
		if err != nil {
			return nil
		}
		if !h.MemoryLimit || !h.CPUQuota {
			out = append(out, doctorCheck{Name: "cgroup controllers", Status: checkWarn,
				Detail: "docker reports no memory or CPU quota support (those resource limits are dropped)"})
		} else {
			out = append(out, doctorCheck{Name: "cgroup controllers", Status: checkOK, Detail: "cpu and memory available"})
		}
		if h.Desktop {
			out = append(out, doctorCheck{Name: "file sharing", Status: checkInfo,
				Detail: "Docker Desktop: the data directory must be shared with the VM (default: /Users, /tmp, /private, /var/folders)"})
		}
	}
	return out
}

// hostChecks inspect the local machine.
func hostChecks(env doctorEnv) []doctorCheck {
	var out []doctorCheck
	dir := existingAncestor(env.secretRoot)
	name, ram, err := env.fsType(dir)
	switch {
	case err != nil:
		out = append(out, doctorCheck{Name: "Secret tmpfs", Status: checkWarn, Detail: fmt.Sprintf("%s: %v", env.secretRoot, err)})
	case ram:
		out = append(out, doctorCheck{Name: "Secret tmpfs", Status: checkOK, Detail: fmt.Sprintf("%s is on %s", env.secretRoot, name)})
	default:
		hint := "mount a tmpfs there or point --secret-dir at one (e.g. $XDG_RUNTIME_DIR); --allow-disk-secrets accepts disk storage"
		if env.goos == "darwin" {
			hint = "macOS has no tmpfs: charts with Secret volumes need --allow-disk-secrets"
		}
		out = append(out, doctorCheck{Name: "Secret tmpfs", Status: checkWarn,
			Detail: fmt.Sprintf("%s is on %q, not tmpfs: Secret volumes fail closed", env.secretRoot, name), Hint: hint})
	}
	out = append(out, doctorCheck{Name: "data directory", Status: checkInfo, Detail: env.dataDir})
	return out
}

// existingAncestor returns p or its closest existing parent, so the
// check never creates directories.
func existingAncestor(p string) string {
	for {
		if _, err := os.Stat(p); err == nil || !errors.Is(err, os.ErrNotExist) {
			return p
		}
		parent := filepath.Dir(p)
		if parent == p {
			return p
		}
		p = parent
	}
}

func socketOf(drv reconcile.Runtime) string {
	switch d := drv.(type) {
	case *podman.Driver:
		return d.Client().Socket()
	case *docker.Driver:
		return d.Client().Socket()
	}
	return "?"
}

func socketHint(rt, goos string) string {
	switch {
	case rt == "docker" && goos == "darwin":
		return "start Docker Desktop, or set DOCKER_HOST=unix:///path/to/docker.sock"
	case rt == "docker":
		return "systemctl start docker (rootless: systemctl --user start docker), or set DOCKER_HOST=unix:///path/to/docker.sock"
	case goos == "darwin":
		return "podman machine start, or set CONTAINER_HOST=unix:///path/to/podman.sock"
	}
	return "systemctl --user start podman.socket, or set CONTAINER_HOST=unix:///path/to/podman.sock"
}
