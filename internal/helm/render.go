package helm

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strings"

	"helm.sh/helm/v4/pkg/chart/common"
	"helm.sh/helm/v4/pkg/chart/common/util"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	chartutil "helm.sh/helm/v4/pkg/chart/v2/util"
	"helm.sh/helm/v4/pkg/cli/values"
	"helm.sh/helm/v4/pkg/engine"
	"helm.sh/helm/v4/pkg/getter"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	releaseutil "helm.sh/helm/v4/pkg/release/v1/util"
)

// DefaultNamespace is used when no namespace is given.
const DefaultNamespace = "default"

// ValueOptions mirrors Helm's -f/--set family of flags.
type ValueOptions struct {
	ValueFiles    []string // -f/--values, merged in order
	Values        []string // --set
	StringValues  []string // --set-string
	FileValues    []string // --set-file
	JSONValues    []string // --set-json
	LiteralValues []string // --set-literal
	// NoLocalValues disables auto-merging values.local.yaml.
	NoLocalValues bool
}

// ValueStrategy selects how an upgrade combines new values with those of
// the previous revision.
type ValueStrategy int

// Value strategies, as Helm's upgrade flags.
const (
	// ReuseIfNoneGiven reuses the previous values when no -f or --set
	// flag is given, and otherwise replaces them (Helm's default).
	ReuseIfNoneGiven ValueStrategy = iota
	// ResetValues ignores the previous values (--reset-values).
	ResetValues
	// ReuseValues merges new values over the previous ones and keeps the
	// previous chart defaults (--reuse-values).
	ReuseValues
	// ResetThenReuseValues takes the new chart defaults, then merges the
	// previous and new values (--reset-then-reuse-values).
	ResetThenReuseValues
)

// PreviousValues are the values of the revision being upgraded.
type PreviousValues struct {
	// Explicit are the values given with -f and --set flags.
	Explicit map[string]any
	// Computed are all values, coalesced with that chart's defaults.
	Computed map[string]any
}

// RenderOptions configures a render.
type RenderOptions struct {
	// Previous holds the values of the upgraded revision, if any.
	Previous    *PreviousValues
	Strategy    ValueStrategy
	ReleaseName string
	Namespace   string
	Revision    int
	IsUpgrade   bool
	Values      ValueOptions
	// SkipSchemaValidation skips values.schema.json validation.
	SkipSchemaValidation bool
}

// Manifest is one rendered, non-hook Kubernetes document.
type Manifest struct {
	// Path is the chart-relative template path, e.g. "web/templates/svc.yaml".
	Path    string
	Content string
}

// Hook is a rendered Helm hook resource with its parsed annotations.
type Hook struct {
	Name           string
	Kind           string
	Path           string
	Manifest       string
	Events         []string // e.g. "pre-install", in declaration order
	Weight         int
	DeletePolicies []string // e.g. "before-hook-creation"
}

// HasEvent reports whether h fires on event.
func (h Hook) HasEvent(event string) bool {
	for _, e := range h.Events {
		if e == event {
			return true
		}
	}
	return false
}

// HasDeletePolicy reports whether h carries the delete policy p.
func (h Hook) HasDeletePolicy(p string) bool {
	for _, d := range h.DeletePolicies {
		if d == p {
			return true
		}
	}
	return false
}

// Hook events and delete policies supported by kube-compose.
const (
	HookPreInstall   = string(releasev1.HookPreInstall)
	HookPostInstall  = string(releasev1.HookPostInstall)
	HookPreUpgrade   = string(releasev1.HookPreUpgrade)
	HookPostUpgrade  = string(releasev1.HookPostUpgrade)
	HookPreDelete    = string(releasev1.HookPreDelete)
	HookPostDelete   = string(releasev1.HookPostDelete)
	HookPreRollback  = string(releasev1.HookPreRollback)
	HookPostRollback = string(releasev1.HookPostRollback)
	HookTest         = string(releasev1.HookTest)

	DeleteBeforeHookCreation = string(releasev1.HookBeforeHookCreation)
	DeleteHookSucceeded      = string(releasev1.HookSucceeded)
	DeleteHookFailed         = string(releasev1.HookFailed)
)

// Rendered is the output of rendering a chart for a release.
type Rendered struct {
	Chart       *chartv2.Chart
	ReleaseName string
	Namespace   string
	// Values are the user-supplied values after merging (not coalesced
	// with chart defaults).
	Values map[string]any
	// ExplicitValues are the part of Values that came from -f and --set
	// flags, including reused ones.
	ExplicitValues map[string]any
	// ComputedValues are Values coalesced with the chart defaults.
	ComputedValues map[string]any
	// ValueFiles lists the values files that were merged, in order,
	// including an auto-detected values.local.yaml.
	ValueFiles []string
	// Manifests are the non-hook documents in Helm install order.
	Manifests []Manifest
	// Hooks are all hook documents, sorted by weight then name.
	Hooks []Hook
	Notes string
	// Templates maps chart-relative template paths (including
	// subcharts and partials) to their raw, unrendered source.
	Templates map[string]string
}

// HooksFor returns hooks firing on event, in execution order (ascending
// weight, then name, matching Helm).
func (r *Rendered) HooksFor(event string) []Hook {
	var out []Hook
	for _, h := range r.Hooks {
		if h.HasEvent(event) {
			out = append(out, h)
		}
	}
	SortHooks(out)
	return out
}

// SortHooks orders hooks by ascending weight, then by name, then by kind,
// which is Helm's execution order.
func SortHooks(hooks []Hook) {
	sort.SliceStable(hooks, func(i, j int) bool {
		a, b := hooks[i], hooks[j]
		if a.Weight != b.Weight {
			return a.Weight < b.Weight
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Kind < b.Kind
	})
}

// MergeValues merges values for src following Helm precedence: chart
// defaults < values.local.yaml < -f files (in order) < --set flags.
// It returns the merged values and the values files used.
func MergeValues(src Source, opts ValueOptions) (map[string]any, []string, error) {
	files := make([]string, 0, len(opts.ValueFiles)+1)
	if !opts.NoLocalValues {
		if lv := LocalValuesFile(src); lv != "" {
			files = append(files, lv)
		}
	}
	files = append(files, opts.ValueFiles...)
	vo := values.Options{
		ValueFiles:    files,
		Values:        opts.Values,
		StringValues:  opts.StringValues,
		FileValues:    opts.FileValues,
		JSONValues:    opts.JSONValues,
		LiteralValues: opts.LiteralValues,
	}
	// No getter providers: values files are local paths (or "-" for stdin).
	vals, err := vo.MergeValues(getter.Providers{})
	if err != nil {
		return nil, nil, err
	}
	return vals, files, nil
}

// Render renders ch for a release with the given user values. lookup
// returns empty maps because no cluster is contacted.
func Render(ctx context.Context, ch *chartv2.Chart, src Source, opts RenderOptions) (*Rendered, error) {
	if opts.ReleaseName == "" {
		opts.ReleaseName = ch.Name()
	}
	if opts.Namespace == "" {
		opts.Namespace = DefaultNamespace
	}
	if opts.Revision == 0 {
		opts.Revision = 1
	}
	if err := chartutil.ValidateReleaseName(opts.ReleaseName); err != nil {
		return nil, fmt.Errorf("release name %q: %w", opts.ReleaseName, err)
	}
	if err := ch.Validate(); err != nil {
		return nil, fmt.Errorf("chart %s: %w", ch.Name(), err)
	}
	if ch.Metadata.Type != "" && ch.Metadata.Type != "application" {
		return nil, fmt.Errorf("chart %s has type %q and is not installable", ch.Name(), ch.Metadata.Type)
	}

	userVals, explicit, files, err := resolveValues(src, opts)
	if err != nil {
		return nil, fmt.Errorf("merge values: %w", err)
	}
	if opts.Strategy == ReuseValues && opts.Previous != nil && opts.Previous.Computed != nil {
		ch.Values = opts.Previous.Computed
	}
	if err := chartutil.ProcessDependencies(ch, userVals); err != nil {
		return nil, fmt.Errorf("process dependencies: %w", err)
	}
	relOpts := common.ReleaseOptions{
		Name:      opts.ReleaseName,
		Namespace: opts.Namespace,
		Revision:  opts.Revision,
		IsInstall: !opts.IsUpgrade,
		IsUpgrade: opts.IsUpgrade,
	}
	renderVals, err := util.ToRenderValuesWithSchemaValidation(ch, userVals, relOpts, common.DefaultCapabilities, opts.SkipSchemaValidation)
	if err != nil {
		return nil, fmt.Errorf("compose values: %w", err)
	}

	computed, err := util.CoalesceValues(ch, userVals)
	if err != nil {
		return nil, fmt.Errorf("compose values: %w", err)
	}

	var eng engine.Engine // no client provider: offline, lookup returns {}
	out, err := eng.RenderWithContext(ctx, ch, renderVals)
	if err != nil {
		return nil, fmt.Errorf("render: %w", err)
	}

	notes := extractNotes(out, ch.Name())
	hs, ms, err := releaseutil.SortManifests(out, nil, releaseutil.InstallOrder)
	if err != nil {
		return nil, fmt.Errorf("parse rendered manifests: %w", err)
	}

	r := &Rendered{
		Chart:          ch,
		ReleaseName:    opts.ReleaseName,
		Namespace:      opts.Namespace,
		Values:         userVals,
		ExplicitValues: explicit,
		ComputedValues: computed,
		ValueFiles:     files,
		Notes:          notes,
		Templates:      collectTemplates(ch, ""),
	}
	for _, m := range ms {
		r.Manifests = append(r.Manifests, Manifest{Path: m.Name, Content: m.Content})
	}
	for _, h := range hs {
		hook, err := convertHook(h)
		if err != nil {
			return nil, err
		}
		r.Hooks = append(r.Hooks, hook)
	}
	SortHooks(r.Hooks)
	return r, nil
}

const notesSuffix = "NOTES.txt"

func extractNotes(files map[string]string, chartName string) string {
	var notes string
	for k, v := range files {
		if strings.HasSuffix(k, notesSuffix) {
			if k == path.Join(chartName, "templates", notesSuffix) {
				notes = v
			}
			delete(files, k)
		}
	}
	return notes
}

func collectTemplates(ch *chartv2.Chart, prefix string) map[string]string {
	out := map[string]string{}
	base := path.Join(prefix, ch.Name())
	for _, t := range ch.Templates {
		out[path.Join(base, t.Name)] = string(t.Data)
	}
	for _, dep := range ch.Dependencies() {
		for k, v := range collectTemplates(dep, path.Join(base, "charts")) {
			out[k] = v
		}
	}
	return out
}
