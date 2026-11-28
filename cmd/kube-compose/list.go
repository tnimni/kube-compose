package main

import (
	"errors"
	"fmt"
	"sort"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/kube-compose/kube-compose/internal/state"
)

// ---- list ----

type listRow struct {
	Name       string               `json:"name"`
	Namespace  string               `json:"namespace"`
	Revision   int                  `json:"revision"`
	Updated    time.Time            `json:"updated"`
	Status     state.RevisionStatus `json:"status"`
	Chart      string               `json:"chart"`
	AppVersion string               `json:"app_version"`
}

// listReleases returns the latest revision of every release, filtered by
// namespace ("" = any) and, unless all, without uninstalled releases.
func listReleases(store *state.Store, namespace string, all bool) ([]listRow, error) {
	names, err := store.ListReleases()
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	rows := []listRow{}
	for _, n := range names {
		rev, err := store.LatestRevision(n)
		if errors.Is(err, state.ErrNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		if (!all && rev.Status == state.StatusUninstalled) || (namespace != "" && rev.Namespace != namespace) {
			continue
		}
		rows = append(rows, listRow{n, rev.Namespace, rev.Number, rev.UpdatedAt, rev.Status, chartRef(rev), rev.AppVersion})
	}
	return rows, nil
}

func newListCmd() *cobra.Command {
	var (
		namespace          string
		all, allNamespaces bool
		short              bool
		output             string
	)
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List releases",
		Long: `List releases of every namespace (or of --namespace) with their latest
revision. Releases uninstalled with --keep-history appear with --all.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := checkOutput(output); err != nil {
				return err
			}
			store, err := openStore()
			if err != nil {
				return err
			}
			if allNamespaces {
				namespace = ""
			}
			rows, err := listReleases(store, namespace, all)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			switch {
			case short:
				for _, r := range rows {
					fmt.Fprintln(out, r.Name)
				}
				return nil
			case output == "json":
				return writeJSON(out, rows)
			}
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "NAME\tNAMESPACE\tREVISION\tUPDATED\tSTATUS\tCHART\tAPP VERSION")
			for _, r := range rows {
				fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\t%s\t%s\n", r.Name, r.Namespace, r.Revision,
					r.Updated.Local().Format(time.DateTime), r.Status, r.Chart, r.AppVersion)
			}
			return tw.Flush()
		},
	}
	fs := cmd.Flags()
	fs.StringVarP(&namespace, "namespace", "n", "", "only releases of this namespace")
	fs.BoolVarP(&allNamespaces, "all-namespaces", "A", false, "list releases of every namespace (the default)")
	fs.BoolVarP(&all, "all", "a", false, "include uninstalled releases")
	fs.BoolVarP(&short, "short", "q", false, "print only release names")
	fs.StringVarP(&output, "output", "o", "table", "output format: table or json")
	return cmd
}

// ---- status ----

func newStatusCmd() *cobra.Command {
	var (
		rf     runtimeFlags
		output string
	)
	cmd := &cobra.Command{
		Use:   "status RELEASE",
		Short: "Show a release and its Pods",
		Long: `Show the latest revision of a release and its Pods with their state and
readiness. READY comes from kc-ctrl's startup and readiness probes ("-" when
a Pod has none). The release's own runtime is queried unless --runtime is
given.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkOutput(output); err != nil {
				return err
			}
			rec, err := lookupRelease(args[0])
			if err != nil {
				return err
			}
			if rec.latest == nil {
				return fmt.Errorf("release %q: %w", rec.name, state.ErrNotFound)
			}
			rev := *rec.latest
			if rev.Runtime != "" && !cmd.Flags().Changed("runtime") {
				rf.runtime = rev.Runtime
			}
			var rows []psRow
			drv, err := rf.openDriver()
			if err == nil {
				ctx := cmd.Context()
				pods, lerr := drv.ListPods(ctx, rec.name)
				if err = lerr; err == nil {
					rows = psRows(ctx, drv, pods)
				}
			}
			out := cmd.OutOrStdout()
			if output == "json" {
				if err != nil {
					return err
				}
				return writeJSON(out, map[string]any{
					"name": rec.name, "namespace": rev.Namespace, "status": rev.Status, "revision": rev.Number,
					"updated": rev.UpdatedAt, "description": rev.Description, "chart": chartRef(rev), "pods": rows,
				})
			}
			writeSummary(out, rev)
			if err != nil {
				return fmt.Errorf("list Pods: %w", err)
			}
			fmt.Fprintln(out, "PODS:")
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "POD\tWORKLOAD\tROLE\tSTATUS\tREADY\tIP\tSPEC-HASH\tAGE")
			for _, r := range rows {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					r.Pod, r.Workload, r.Role, r.Status, r.Ready, r.IP, r.SpecHash, r.Age)
			}
			return tw.Flush()
		},
	}
	rf.register(cmd.Flags())
	cmd.Flags().StringVarP(&output, "output", "o", "table", "output format: table or json")
	return cmd
}
