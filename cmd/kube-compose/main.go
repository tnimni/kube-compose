// Command kube-compose runs Helm charts on one machine with Helm-style commands.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/kube-compose/kube-compose/internal/version"
)

func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "kube-compose",
		Short: "Run Helm charts locally as Podman Pods or Docker container groups",
		Long: `kube-compose runs Helm charts on one machine, with Helm's commands and no
cluster. Workloads run as native Podman Pods (or Docker pause-linked
container groups) alongside an unprivileged kc-ctrl management pod that
provides Service DNS, proxying, Ingress and probes.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       version.String(),
	}
	root.AddCommand(
		// As in Helm.
		newInstallCmd(), newUpgradeCmd(), newUninstallCmd(), newRollbackCmd(), newListCmd(), newStatusCmd(),
		newHistoryCmd(), newGetCmd(), newShowCmd(), newTemplateCmd(), newLintCmd(), newVersionCmd(),
		// As in the helm-diff plugin and kubectl.
		newDiffCmd(), newLogsCmd(), newExecCmd(),
		// kube-compose only.
		newDeployCmd(), newSystemdPrepareCmd(), newDoctorCmd())
	return root
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the kube-compose version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), "kube-compose", version.String())
			return err
		},
	}
}

func main() {
	ctx, sig := notifyContext(context.Background(), os.Stderr)
	err := newRootCmd().ExecuteContext(ctx)
	var ee *exitError
	if errors.As(err, &ee) {
		os.Exit(ee.code)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		if s := sig(); s != nil {
			os.Exit(signalExitCode(s))
		}
		os.Exit(1)
	}
}

// notifyContext returns a context cancelled by the first SIGINT or
// SIGTERM, so a running `upgrade` stops at its next step, cleans up (removing
// surge Pods, or rolling back with --atomic) and releases the release
// lock. A second signal exits at once. sig returns the first signal
// received, if any.
func notifyContext(parent context.Context, errOut io.Writer) (ctx context.Context, sig func() os.Signal) {
	ctx, cancel := context.WithCancel(parent)
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	var mu sync.Mutex
	var first os.Signal
	go func() {
		s := <-ch
		mu.Lock()
		first = s
		mu.Unlock()
		fmt.Fprintf(errOut, "\n%s received: stopping and cleaning up (send it again to exit immediately)\n", s)
		cancel()
		s = <-ch
		fmt.Fprintf(errOut, "%s received again: exiting now; run the command again to reconcile the release\n", s)
		os.Exit(signalExitCode(s))
	}()
	return ctx, func() os.Signal {
		mu.Lock()
		defer mu.Unlock()
		return first
	}
}

// signalExitCode is the shell convention 128+signal number.
func signalExitCode(s os.Signal) int {
	if n, ok := s.(syscall.Signal); ok {
		return 128 + int(n)
	}
	return 130
}
