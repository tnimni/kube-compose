package helm

import "slices"

// given reports whether any -f or --set flag was passed.
func (o ValueOptions) given() bool {
	return len(o.ValueFiles)+len(o.Values)+len(o.StringValues)+len(o.FileValues)+
		len(o.JSONValues)+len(o.LiteralValues) > 0
}

// resolveValues returns the user values to render with, the explicit part
// of them to record for later upgrades, and the values files merged.
//
// values.local.yaml belongs to the chart as checked out, so it is read on
// every render and never counts as a new value: reused values win over it,
// as -f and --set do.
func resolveValues(src Source, opts RenderOptions) (vals, explicit map[string]any, files []string, err error) {
	flags := opts.Values
	local := ""
	if !flags.NoLocalValues {
		local = LocalValuesFile(src)
	}
	prev := opts.Previous
	reuse := prev != nil && len(prev.Explicit) > 0
	switch opts.Strategy {
	case ResetValues:
		reuse = false
	case ReuseIfNoneGiven:
		reuse = reuse && !flags.given()
	case ReuseValues, ResetThenReuseValues:
	}

	only := flags
	only.NoLocalValues = true
	if explicit, _, err = MergeValues(src, only); err != nil {
		return nil, nil, nil, err
	}
	// "-f -" reads stdin, which cannot be read twice.
	if !reuse && local != "" && !slices.Contains(flags.ValueFiles, "-") {
		vals, files, err = MergeValues(src, flags)
		return vals, explicit, files, err
	}
	if reuse {
		explicit = mergeMaps(prev.Explicit, explicit)
	}
	vals = explicit
	if local != "" {
		localVals, _, err := MergeValues(src, ValueOptions{})
		if err != nil {
			return nil, nil, nil, err
		}
		vals = mergeMaps(localVals, explicit)
		files = append(files, local)
	}
	return vals, explicit, append(files, flags.ValueFiles...), nil
}

// mergeMaps returns base overlaid with over: maps merge recursively and
// every other value, including nil, is replaced.
func mergeMaps(base, over map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(over))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range over {
		if om, ok := v.(map[string]any); ok {
			if bm, ok := out[k].(map[string]any); ok {
				out[k] = mergeMaps(bm, om)
				continue
			}
		}
		out[k] = v
	}
	return out
}
