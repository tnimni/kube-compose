package main

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	"sigs.k8s.io/yaml"

	"github.com/kube-compose/kube-compose/internal/helm"
	"github.com/kube-compose/kube-compose/internal/state"
)

// ---- get ----

func newGetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "get",
		Short: "Print what a release was deployed with",
		Long:  `Print the values, manifests, hooks or notes recorded for a release revision.`,
	}
	var (
		revision int
		all      bool
		output   string
	)
	sub := func(use, short string, write func(io.Writer, state.Revision) error) *cobra.Command {
		c := &cobra.Command{
			Use:   use + " RELEASE",
			Short: short,
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				store, err := openStore()
				if err != nil {
					return err
				}
				var rev state.Revision
				if revision > 0 {
					rev, err = store.GetRevision(args[0], revision)
				} else {
					rev, err = store.LatestRevision(args[0])
				}
				if err != nil {
					return err
				}
				return write(cmd.OutOrStdout(), rev)
			},
		}
		c.Flags().IntVar(&revision, "revision", 0, "revision to read (default: the latest)")
		return c
	}
	values := func(w io.Writer, rev state.Revision) error {
		raw, head := rev.Values, "USER-SUPPLIED VALUES:"
		if all {
			raw, head = rev.ComputedValues, "COMPUTED VALUES:"
		}
		v, err := decodeValues(raw)
		if err != nil {
			return err
		}
		switch output {
		case "json":
			return writeJSON(w, v)
		case "yaml":
		case "table":
			fmt.Fprintln(w, head)
		default:
			return fmt.Errorf("--output %q: want table, yaml or json", output)
		}
		b, err := yaml.Marshal(v)
		if err != nil {
			return err
		}
		_, err = w.Write(b)
		return err
	}
	text := func(s func(state.Revision) string) func(io.Writer, state.Revision) error {
		return func(w io.Writer, rev state.Revision) error {
			_, err := io.WriteString(w, s(rev))
			return err
		}
	}
	valuesCmd := sub("values", "Print the user-supplied values", values)
	valuesCmd.Flags().BoolVarP(&all, "all", "a", false, "print all computed values, including chart defaults")
	valuesCmd.Flags().StringVarP(&output, "output", "o", "table", "output format: table, yaml or json")
	cmd.AddCommand(valuesCmd,
		sub("manifest", "Print the rendered manifests", text(func(r state.Revision) string { return r.Manifest })),
		sub("hooks", "Print the rendered hooks", text(func(r state.Revision) string { return r.Hooks })),
		sub("notes", "Print the chart's notes", text(func(r state.Revision) string { return r.Notes })),
		sub("all", "Print everything recorded for a revision", func(w io.Writer, rev state.Revision) error {
			writeSummary(w, rev)
			output = "table"
			if err := values(w, rev); err != nil {
				return err
			}
			_, err := fmt.Fprintf(w, "HOOKS:\n%sMANIFEST:\n%sNOTES:\n%s", rev.Hooks, rev.Manifest, rev.Notes)
			return err
		}),
	)
	return cmd
}

// ---- show ----

func newShowCmd() *cobra.Command {
	var opts helm.LoadOptions
	cmd := &cobra.Command{
		Use:     "show",
		Aliases: []string{"inspect"},
		Short:   "Print information about a chart",
	}
	sub := func(use, short string, parts ...func(io.Writer, *chartv2.Chart) error) *cobra.Command {
		c := &cobra.Command{
			Use:   use + " CHART",
			Short: short,
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				o := opts
				o.Out = cmd.ErrOrStderr()
				ch, _, err := helm.LoadChart(args[0], o)
				if err != nil {
					return err
				}
				for i, part := range parts {
					if i > 0 {
						fmt.Fprintln(cmd.OutOrStdout(), "---")
					}
					if err := part(cmd.OutOrStdout(), ch); err != nil {
						return err
					}
				}
				return nil
			},
		}
		c.Flags().StringVar(&opts.Version, "version", "", "chart version for oci:// references without a tag")
		c.Flags().BoolVar(&opts.PlainHTTP, "plain-http", false, "use plain HTTP for oci:// registries")
		return c
	}
	cmd.AddCommand(
		sub("chart", "Print the chart's Chart.yaml", showChart),
		sub("values", "Print the chart's values.yaml", showValues),
		sub("readme", "Print the chart's README", showReadme),
		sub("all", "Print all of the above", showChart, showValues, showReadme),
	)
	return cmd
}

func showChart(w io.Writer, ch *chartv2.Chart) error {
	b, err := yaml.Marshal(ch.Metadata)
	if err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

func showValues(w io.Writer, ch *chartv2.Chart) error {
	for _, f := range ch.Raw {
		if f.Name == "values.yaml" {
			_, err := w.Write(f.Data)
			return err
		}
	}
	return errors.New("chart has no values.yaml")
}

// showReadme prints nothing for a chart without a README, as Helm does.
func showReadme(w io.Writer, ch *chartv2.Chart) error {
	for _, f := range ch.Files {
		switch strings.ToLower(f.Name) {
		case "readme.md", "readme.txt", "readme":
			_, err := w.Write(f.Data)
			return err
		}
	}
	return nil
}
