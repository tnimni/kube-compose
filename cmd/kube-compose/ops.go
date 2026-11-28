package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/kube-compose/kube-compose/internal/ctrl/status"
	"github.com/kube-compose/kube-compose/internal/k8s"
	"github.com/kube-compose/kube-compose/internal/reconcile"
	"github.com/kube-compose/kube-compose/internal/runtime"
	"github.com/kube-compose/kube-compose/internal/state"
)

// exitError carries a command's exit code (exec) to main.
type exitError struct{ code int }

func (e *exitError) Error() string { return fmt.Sprintf("command exited with code %d", e.code) }

func checkOutput(o string) error {
	switch o {
	case "", "table", "json":
		return nil
	}
	return fmt.Errorf("--output %q: want table or json", o)
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// ---- diff ----

func newDiffCmd() *cobra.Command {
	var (
		cf        chartFlags
		rf        runtimeFlags
		df        deployFlags
		output    string
		unchanged bool
	)
	cmd := &cobra.Command{
		Use:   "diff <chart>",
		Short: "Preview the runtime changes `up` would make",
		Long: `Render a chart and compare it with the release's running, labeled Pods.
Each Pod is reported as Create (+), Update (~, old Pod replaced by a new
one through a rolling update), Delete (-) or Unchanged (=); hooks and Jobs
that would run are listed with >. Nothing is changed.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkOutput(output); err != nil {
				return err
			}
			p, err := prepare(cmd.Context(), cmd.ErrOrStderr(), args[0], &cf, df.strict)
			if err != nil {
				return err
			}
			dep, err := newDeployer(&rf, &df, io.Discard)
			if err != nil {
				return err
			}
			res, err := dep.Diff(cmd.Context(), &reconcile.Input{Rendered: p.l.rendered, Release: p.l.release, Plan: p.plan, Upgrade: p.upgrade})
			if err != nil {
				return err
			}
			if output == "json" {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			return res.Write(cmd.OutOrStdout(), unchanged)
		},
	}
	cf.register(cmd.Flags())
	rf.register(cmd.Flags())
	df.register(cmd.Flags())
	cmd.Flags().StringVarP(&output, "output", "o", "table", "output format: table or json")
	cmd.Flags().BoolVar(&unchanged, "show-unchanged", false, "also list unchanged Pods")
	return cmd
}

// ---- inspect ----

func newInspectCmd() *cobra.Command {
	var (
		cf      chartFlags
		ignored bool
		strict  bool
		output  string
	)
	cmd := &cobra.Command{
		Use:   "inspect <chart>",
		Short: "Show how kube-compose will treat each resource of a chart",
		Long: `Render a chart and print its apply plan and compatibility diagnostics.
With --ignored only the resources and fields kube-compose does not apply
(HPA, PDB, RBAC, PriorityClass, affinity, ...) are listed. --strict exits
1 when there are any.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkOutput(output); err != nil {
				return err
			}
			l, err := cf.load(cmd.Context(), args[0], cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			plan, err := k8s.BuildPlan(l.release, k8s.PlanOptions{Upgrade: cf.upgrade})
			if err != nil {
				return err
			}
			report := k8s.Lint(l.release, plan)
			out := cmd.OutOrStdout()
			if ignored {
				diags := report.Ignored()
				if output == "json" {
					if diags == nil {
						diags = []k8s.Diagnostic{}
					}
					if err := writeJSON(out, diags); err != nil {
						return err
					}
				} else {
					tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
					fmt.Fprintln(tw, "OBJECT\tSTATUS\tREASON")
					for _, d := range diags {
						fmt.Fprintf(tw, "%s\t%s\t%s\n", d.Object, d.Status, d.Message)
					}
					if err := tw.Flush(); err != nil {
						return err
					}
					fmt.Fprintf(out, "%d ignored item(s)\n", len(diags))
				}
				return report.Err(strict)
			}
			if output == "json" {
				if err := writeJSON(out, map[string]any{"plan": plan.IDs(), "diagnostics": report.Diagnostics}); err != nil {
					return err
				}
				return report.Err(strict)
			}
			if err := writePlan(out, plan); err != nil {
				return err
			}
			if err := report.Write(out, true); err != nil {
				return err
			}
			fmt.Fprintf(out, "%d supported, %d degraded, %d unsupported\n",
				report.Count(k8s.Supported), report.Count(k8s.Degraded), report.Count(k8s.Unsupported))
			return report.Err(strict)
		},
	}
	cf.register(cmd.Flags())
	cmd.Flags().BoolVar(&ignored, "ignored", false, "list only resources and fields that are ignored (no-ops)")
	cmd.Flags().BoolVar(&strict, "strict", false, "exit 1 if anything is unsupported")
	cmd.Flags().StringVarP(&output, "output", "o", "table", "output format: table or json")
	return cmd
}

// ---- history & rollback ----

func newHistoryCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "history <release>",
		Short: "List the revisions of a release",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkOutput(output); err != nil {
				return err
			}
			store, err := openStore()
			if err != nil {
				return err
			}
			hist, err := store.History(args[0])
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if output == "json" {
				type row struct {
					Revision    int                  `json:"revision"`
					Updated     time.Time            `json:"updated"`
					Status      state.RevisionStatus `json:"status"`
					Chart       string               `json:"chart"`
					AppVersion  string               `json:"appVersion,omitempty"`
					Description string               `json:"description,omitempty"`
					SpecHashes  map[string]string    `json:"specHashes,omitempty"`
				}
				rows := make([]row, 0, len(hist))
				for _, h := range hist {
					rows = append(rows, row{h.Number, h.UpdatedAt, h.Status, chartRef(h), h.AppVersion, h.Description, h.SpecHashes})
				}
				return writeJSON(out, rows)
			}
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "REVISION\tUPDATED\tSTATUS\tCHART\tAPP VERSION\tDESCRIPTION")
			for _, h := range hist {
				fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\n", h.Number, h.UpdatedAt.Local().Format(time.DateTime),
					h.Status, chartRef(h), h.AppVersion, oneLine(h.Description))
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "table", "output format: table or json")
	return cmd
}

func chartRef(h state.Revision) string {
	if h.ChartVersion == "" {
		return h.Chart
	}
	return h.Chart + "-" + h.ChartVersion
}

func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > 120 {
		s = s[:117] + "..."
	}
	return s
}

func newRollbackCmd() *cobra.Command {
	var (
		rf runtimeFlags
		df deployFlags
	)
	cmd := &cobra.Command{
		Use:   "rollback <release> [revision]",
		Short: "Roll a release back to an earlier revision",
		Long: `Re-apply an earlier revision (default: the one before the deployed
revision) as a new revision, using the same zero-downtime rollout as up.
pre-/post-rollback hooks run in weight order. Ingress host ports of the
running kc-ctrl are kept unless overridden.`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			to := 0
			if len(args) == 2 {
				n, err := strconv.Atoi(args[1])
				if err != nil || n < 1 {
					return fmt.Errorf("revision %q: want a positive integer", args[1])
				}
				to = n
			}
			dep, err := newDeployer(&rf, &df, cmd.OutOrStdout())
			if err != nil {
				return err
			}
			res, err := dep.Rollback(cmd.Context(), args[0], to)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "release %s rolled back: revision %d deployed (%d pods)\n", args[0], res.Revision, len(res.Pods))
			return nil
		},
	}
	rf.register(cmd.Flags())
	df.registerIngress(cmd.Flags())
	return cmd
}

// ---- ps ----

type psRow struct {
	Release   string `json:"release"`
	Namespace string `json:"namespace"`
	Pod       string `json:"pod"`
	Workload  string `json:"workload"`
	Role      string `json:"role"`
	Status    string `json:"status"`
	Ready     string `json:"ready"`
	IP        string `json:"ip,omitempty"`
	SpecHash  string `json:"specHash"`
	Age       string `json:"age"`
}

func newPsCmd() *cobra.Command {
	var (
		rf     runtimeFlags
		output string
	)
	cmd := &cobra.Command{
		Use:   "ps [release]",
		Short: "List the Pods of one or every release",
		Long: `List kube-compose Pods with their state and readiness. READY comes from
kc-ctrl's startup and readiness probes ("-" when a Pod has none).`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkOutput(output); err != nil {
				return err
			}
			release := ""
			if len(args) == 1 {
				release = args[0]
			}
			drv, err := rf.openDriver()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			pods, err := drv.ListPods(ctx, release)
			if err != nil {
				return err
			}
			rows := psRows(ctx, drv, pods)
			out := cmd.OutOrStdout()
			if output == "json" {
				return writeJSON(out, rows)
			}
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "RELEASE\tNAMESPACE\tPOD\tWORKLOAD\tROLE\tSTATUS\tREADY\tIP\tSPEC-HASH\tAGE")
			for _, r := range rows {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					r.Release, r.Namespace, r.Pod, r.Workload, r.Role, r.Status, r.Ready, r.IP, r.SpecHash, r.Age)
			}
			return tw.Flush()
		},
	}
	rf.register(cmd.Flags())
	cmd.Flags().StringVarP(&output, "output", "o", "table", "output format: table or json")
	return cmd
}

func psRows(ctx context.Context, drv runtime.Driver, pods []runtime.PodStatus) []psRow {
	// kc-ctrl readiness per release.
	reports := map[string]*status.Report{}
	for _, p := range pods {
		if p.Labels[runtime.LabelRole] == "ctrl" && strings.EqualFold(p.State, "running") {
			sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			if r, err := reconcile.CtrlStatus(sctx, drv, p.ID); err == nil {
				reports[p.Labels[runtime.LabelRelease]] = r
			}
			cancel()
		}
	}
	rows := make([]psRow, 0, len(pods))
	for _, p := range pods {
		r := psRow{
			Release: p.Labels[runtime.LabelRelease], Namespace: p.Labels[runtime.LabelNamespace], Pod: podName(p),
			Workload: p.Labels[runtime.LabelWorkload], Role: p.Labels[runtime.LabelRole], Status: p.State, Ready: "-",
			IP: p.IP, SpecHash: p.Labels[runtime.LabelSpecHash], Age: age(p.CreatedAt),
		}
		if !strings.EqualFold(p.State, "running") {
			r.IP = ""
		}
		switch {
		case r.Role == "ctrl":
			for _, c := range p.Containers {
				if c.Name == reconcile.CtrlPodName && c.Health != "" {
					r.Ready = c.Health
				}
			}
		case reports[r.Release] != nil:
			for _, sp := range reports[r.Release].Pods {
				if sp.PodID == p.ID {
					r.Ready = strconv.FormatBool(sp.Ready)
				}
			}
		}
		rows = append(rows, r)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Release != rows[j].Release {
			return rows[i].Release < rows[j].Release
		}
		return rows[i].Pod < rows[j].Pod
	})
	return rows
}

func podName(p runtime.PodStatus) string {
	if n := p.Labels[runtime.LabelPod]; n != "" {
		return n
	}
	return p.Name
}

func age(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// ---- target resolution (logs, exec) ----

var kindAliases = map[string]string{
	"deploy": "deployment", "deployment": "deployment", "deployments": "deployment",
	"sts": "statefulset", "statefulset": "statefulset", "statefulsets": "statefulset",
	"ds": "daemonset", "daemonset": "daemonset", "daemonsets": "daemonset",
	"rs": "replicaset", "replicaset": "replicaset", "replicasets": "replicaset",
	"job": "job", "jobs": "job",
	"po": "pod", "pod": "pod", "pods": "pod",
}

// resolveTarget finds the Pods of "<kind>/<name>" (deployment/api,
// sts/db, job/x, pod/web-...) or of a bare Pod name, across releases
// unless release is set.
func resolveTarget(ctx context.Context, drv runtime.Driver, release, target string) ([]runtime.PodStatus, error) {
	pods, err := drv.ListPods(ctx, release)
	if err != nil {
		return nil, err
	}
	kind, name, hasKind := strings.Cut(target, "/")
	if !hasKind {
		kind, name = "pod", target
	}
	k, ok := kindAliases[strings.ToLower(kind)]
	if !ok {
		return nil, fmt.Errorf("unknown kind %q in %q (want deployment, statefulset, daemonset, replicaset, job or pod)", kind, target)
	}
	var out []runtime.PodStatus
	for _, p := range pods {
		if k == "pod" {
			if p.Labels[runtime.LabelPod] == name {
				out = append(out, p)
			}
			continue
		}
		if p.Labels[runtime.LabelWorkload] == k+"/"+name {
			out = append(out, p)
		}
	}
	if len(out) == 0 && !hasKind {
		// A bare name may also be a workload name.
		for _, p := range pods {
			if _, n, _ := strings.Cut(p.Labels[runtime.LabelWorkload], "/"); n == name && p.Labels[runtime.LabelRole] != "ctrl" {
				out = append(out, p)
			}
		}
	}
	if len(out) == 0 {
		where := "any release"
		if release != "" {
			where = "release " + release
		}
		return nil, fmt.Errorf("no pods found for %q in %s", target, where)
	}
	rels := map[string]bool{}
	for _, p := range out {
		rels[p.Labels[runtime.LabelRelease]] = true
	}
	if len(rels) > 1 {
		names := make([]string, 0, len(rels))
		for r := range rels {
			names = append(names, r)
		}
		sort.Strings(names)
		return nil, fmt.Errorf("%q matches pods in several releases (%s); pass --release", target, strings.Join(names, ", "))
	}
	sort.Slice(out, func(i, j int) bool { return podName(out[i]) < podName(out[j]) })
	return out, nil
}

// prefixWriter prefixes each complete line written to it.
type prefixWriter struct {
	mu     *sync.Mutex
	out    io.Writer
	prefix string
	buf    bytes.Buffer
}

func (w *prefixWriter) Write(p []byte) (int, error) {
	w.buf.Write(p)
	// An incomplete last line stays buffered for the next write.
	for i := bytes.IndexByte(w.buf.Bytes(), '\n'); i >= 0; i = bytes.IndexByte(w.buf.Bytes(), '\n') {
		line := w.buf.Next(i + 1)
		w.mu.Lock()
		_, err := fmt.Fprintf(w.out, "%s%s", w.prefix, line)
		w.mu.Unlock()
		if err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (w *prefixWriter) Flush() {
	if w.buf.Len() > 0 {
		w.mu.Lock()
		fmt.Fprintf(w.out, "%s%s\n", w.prefix, w.buf.String())
		w.mu.Unlock()
		w.buf.Reset()
	}
}

// ---- logs ----

func newLogsCmd() *cobra.Command {
	var (
		rf         runtimeFlags
		release    string
		container  string
		follow     bool
		tail       int
		timestamps bool
		prefix     bool
	)
	cmd := &cobra.Command{
		Use:   "logs <kind/name | pod>",
		Short: "Print the logs of a workload's or Pod's containers",
		Long: `Print container logs. The target is a workload (deployment/api,
statefulset/db, job/migrate) or a Pod name (web-7c9f...-x2b4q, kc-ctrl).
Lines are prefixed with [pod/container] when several Pods match.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			drv, err := rf.openDriver()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			pods, err := resolveTarget(ctx, drv, release, args[0])
			if err != nil {
				return err
			}
			opts := runtime.LogOpts{Follow: follow, Tail: tail, Timestamps: timestamps}
			out := cmd.OutOrStdout()
			var mu sync.Mutex
			multi := prefix || len(pods) > 1
			errs := make([]error, len(pods))
			var wg sync.WaitGroup
			for i, p := range pods {
				stream := func() {
					var w io.Writer
					var pw *prefixWriter
					if multi {
						c := container
						if c == "" {
							c = defaultContainer(p)
						}
						pw = &prefixWriter{mu: &mu, out: out, prefix: "[" + podName(p) + "/" + c + "] "}
						w = pw
					} else {
						w = &lockedWriter{mu: &mu, w: out}
					}
					errs[i] = drv.StreamLogs(ctx, p.ID, container, opts, w)
					if pw != nil {
						pw.Flush()
					}
				}
				if follow {
					wg.Go(stream)
				} else {
					stream()
				}
			}
			wg.Wait()
			if follow && ctx.Err() != nil {
				return nil //nolint:nilerr // interrupted while following: a normal exit

			}
			return errors.Join(errs...)
		},
	}
	rf.register(cmd.Flags())
	cmd.Flags().StringVar(&release, "release", "", "only look in this release")
	cmd.Flags().StringVarP(&container, "container", "c", "", "container name (default: the Pod's first container)")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "stream new log lines")
	cmd.Flags().IntVar(&tail, "tail", -1, "lines from the end of each log to show (-1 = all)")
	cmd.Flags().BoolVar(&timestamps, "timestamps", false, "include timestamps")
	cmd.Flags().BoolVar(&prefix, "prefix", false, "prefix lines with [pod/container] even for a single Pod")
	return cmd
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func defaultContainer(p runtime.PodStatus) string {
	for _, c := range p.Containers {
		if !c.Init {
			return c.Name
		}
	}
	return "?"
}

// ---- exec ----

func newExecCmd() *cobra.Command {
	var (
		rf        runtimeFlags
		release   string
		container string
		stdin     bool
		tty       bool
	)
	cmd := &cobra.Command{
		Use:   "exec <kind/name | pod> [-c container] -- <command> [args...]",
		Short: "Run a command in a running container",
		Long: `Run a command in a container of a running Pod. For a workload the
first running Pod is used. The command's exit code becomes kube-compose's.`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if dash := cmd.ArgsLenAtDash(); dash >= 0 && dash != 1 {
				return errors.New("usage: kube-compose exec <target> [flags] -- <command> [args...]")
			}
			drv, err := rf.openDriver()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			pods, err := resolveTarget(ctx, drv, release, args[0])
			if err != nil {
				return err
			}
			var pod *runtime.PodStatus
			for i := range pods {
				if strings.EqualFold(pods[i].State, "running") {
					pod = &pods[i]
					break
				}
			}
			if pod == nil {
				return fmt.Errorf("no running pod for %q", args[0])
			}
			opts := runtime.ExecOpts{Stdout: cmd.OutOrStdout(), Stderr: cmd.ErrOrStderr(), TTY: tty}
			if stdin {
				opts.Stdin = cmd.InOrStdin()
			}
			if tty {
				if f, ok := cmd.InOrStdin().(*os.File); ok && term.IsTerminal(int(f.Fd())) { //nolint:gosec // fd fits in int
					old, err := term.MakeRaw(int(f.Fd())) //nolint:gosec // fd fits in int
					if err == nil {
						defer func() { _ = term.Restore(int(f.Fd()), old) }() //nolint:gosec // fd fits in int
					}
				}
			}
			code, err := drv.Exec(ctx, pod.ID, container, args[1:], opts)
			if err != nil {
				return err
			}
			if code != 0 {
				return &exitError{code: code}
			}
			return nil
		},
	}
	rf.register(cmd.Flags())
	cmd.Flags().StringVar(&release, "release", "", "only look in this release")
	cmd.Flags().StringVarP(&container, "container", "c", "", "container name (default: the Pod's first container)")
	cmd.Flags().BoolVarP(&stdin, "stdin", "i", false, "pass stdin to the command")
	cmd.Flags().BoolVarP(&tty, "tty", "t", false, "allocate a TTY")
	return cmd
}
