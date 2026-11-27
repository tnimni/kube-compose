package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/kube-compose/kube-compose/internal/helm"
	"github.com/kube-compose/kube-compose/internal/k8s"
)

// chartFlags are shared by every command that renders a chart.
type chartFlags struct {
	release   string
	namespace string
	version   string
	plainHTTP bool
	upgrade   bool
	values    helm.ValueOptions
}

func (f *chartFlags) register(fs *pflag.FlagSet) {
	fs.StringVar(&f.release, "release", "", "release name (default: chart name)")
	fs.StringVarP(&f.namespace, "namespace", "n", helm.DefaultNamespace, "namespace for namespaced resources")
	fs.StringVar(&f.version, "version", "", "chart version for oci:// references without a tag")
	fs.BoolVar(&f.plainHTTP, "plain-http", false, "use plain HTTP for oci:// registries")
	fs.BoolVar(&f.upgrade, "upgrade", false, "render as an upgrade (.Release.IsUpgrade, pre/post-upgrade hooks)")
	fs.StringArrayVarP(&f.values.ValueFiles, "values", "f", nil, "values YAML file (repeatable, merged in order)")
	fs.StringArrayVar(&f.values.Values, "set", nil, "set values on the command line (key1=val1,key2=val2)")
	fs.StringArrayVar(&f.values.StringValues, "set-string", nil, "set STRING values on the command line")
	fs.StringArrayVar(&f.values.FileValues, "set-file", nil, "set values from files (key=path)")
	fs.StringArrayVar(&f.values.JSONValues, "set-json", nil, "set JSON values on the command line (key=json)")
	fs.StringArrayVar(&f.values.LiteralValues, "set-literal", nil, "set a literal STRING value on the command line")
	fs.BoolVar(&f.values.NoLocalValues, "no-local-values", false, "do not auto-merge "+helm.LocalValuesName+" from the chart directory")
}

// loaded is a rendered and decoded chart.
type loaded struct {
	rendered *helm.Rendered
	release  *k8s.Release
}

func (f *chartFlags) load(ctx context.Context, ref string, progress io.Writer) (*loaded, error) {
	ch, src, err := helm.LoadChart(ref, helm.LoadOptions{Version: f.version, PlainHTTP: f.plainHTTP, Out: progress})
	if err != nil {
		return nil, err
	}
	r, err := helm.Render(ctx, ch, src, helm.RenderOptions{
		ReleaseName: f.release,
		Namespace:   f.namespace,
		IsUpgrade:   f.upgrade,
		Values:      f.values,
	})
	if err != nil {
		return nil, err
	}
	for _, vf := range r.ValueFiles {
		slog.Debug("merged values file", "path", vf)
	}
	rel, err := k8s.DecodeRendered(r)
	if err != nil {
		return nil, err
	}
	return &loaded{rendered: r, release: rel}, nil
}

func newTemplateCmd() *cobra.Command {
	var (
		f        chartFlags
		showPlan bool
		noHooks  bool
	)
	cmd := &cobra.Command{
		Use:   "template <chart>",
		Short: "Render a chart locally and print the manifests",
		Long: `Render a chart (directory, .tgz or oci:// reference) with the embedded Helm
SDK and print the resulting manifests. values.local.yaml in the chart
directory is merged automatically unless --no-local-values is given.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			l, err := f.load(cmd.Context(), args[0], cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if showPlan {
				plan, err := k8s.BuildPlan(l.release, k8s.PlanOptions{Upgrade: f.upgrade})
				if err != nil {
					return err
				}
				return writePlan(out, plan)
			}
			return writeManifests(out, l.rendered, !noHooks)
		},
	}
	f.register(cmd.Flags())
	cmd.Flags().BoolVar(&showPlan, "plan", false, "print the dependency-ordered apply plan instead of manifests")
	cmd.Flags().BoolVar(&noHooks, "no-hooks", false, "omit hook manifests")
	return cmd
}

func writeManifests(w io.Writer, r *helm.Rendered, hooks bool) error {
	var b strings.Builder
	for _, m := range r.Manifests {
		fmt.Fprintf(&b, "---\n# Source: %s\n%s\n", m.Path, strings.TrimSpace(m.Content))
	}
	if hooks {
		for _, h := range r.Hooks {
			fmt.Fprintf(&b, "---\n# Source: %s\n%s\n", h.Path, strings.TrimSpace(h.Manifest))
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func writePlan(w io.Writer, p *k8s.Plan) error {
	var b strings.Builder
	for i, layer := range p.Layers {
		fmt.Fprintf(&b, "layer %d:\n", i+1)
		for _, n := range layer {
			fmt.Fprintf(&b, "  [%s] %s\n", n.Stage, n.ID)
		}
	}
	for _, o := range p.Ignored {
		fmt.Fprintf(&b, "ignored: %s\n", o.Key())
	}
	for _, m := range p.Missing {
		fmt.Fprintf(&b, "missing: %s\n", m)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func newLintCmd() *cobra.Command {
	var (
		f       chartFlags
		strict  bool
		verbose bool
	)
	cmd := &cobra.Command{
		Use:   "lint <chart>",
		Short: "Check a chart for kube-compose compatibility",
		Long: `Render a chart and report each resource as Supported, Degraded or
Unsupported. Unsupported resources (HPA, PDB, RBAC, PriorityClass, affinity,
...) are ignored at runtime; --strict makes them an error (exit code 1).
Use of Helm's lookup function is reported as a WARN because rendering is
offline.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			l, err := f.load(cmd.Context(), args[0], cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			plan, err := k8s.BuildPlan(l.release, k8s.PlanOptions{Upgrade: f.upgrade})
			if err != nil {
				return err
			}
			report := k8s.Lint(l.release, plan)
			out := cmd.OutOrStdout()
			if err := report.Write(out, verbose); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(out, "%d supported, %d degraded, %d unsupported\n",
				report.Count(k8s.Supported), report.Count(k8s.Degraded), report.Count(k8s.Unsupported)); err != nil {
				return err
			}
			return report.Err(strict)
		},
	}
	f.register(cmd.Flags())
	cmd.Flags().BoolVar(&strict, "strict", false, "fail (exit 1) if any resource or field is unsupported")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "also print INFO diagnostics for supported resources")
	return cmd
}
