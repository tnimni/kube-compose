// Command kube-compose is a docker compose replacement driven by Helm charts.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/kube-compose/kube-compose/internal/version"
)

func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "kube-compose",
		Short: "Run Helm charts locally as Podman Pods or Docker container groups",
		Long: `kube-compose is a single-binary docker compose replacement whose only input
is Helm charts. Workloads run as native Podman Pods (or Docker pause-linked
container groups) alongside an unprivileged kc-ctrl management pod that
provides Service DNS, proxying, Ingress, probes and CronJobs.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       version.String(),
	}
	root.AddCommand(newVersionCmd(), newTemplateCmd(), newLintCmd(), newInspectCmd(), newUpCmd(), newDiffCmd(),
		newDownCmd(), newPsCmd(), newLogsCmd(), newExecCmd(), newHistoryCmd(), newRollbackCmd(),
		newDeployCmd(), newSystemdPrepareCmd())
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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := newRootCmd().ExecuteContext(ctx)
	stop()
	var ee *exitError
	if errors.As(err, &ee) {
		os.Exit(ee.code)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}
