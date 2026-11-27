package helm

import (
	"fmt"
	"strconv"
	"strings"

	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"sigs.k8s.io/yaml"
)

type hookHead struct {
	Metadata struct {
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
}

func hookAnnotations(manifest string) map[string]string {
	var h hookHead
	if err := yaml.Unmarshal([]byte(manifest), &h); err != nil {
		return nil
	}
	return h.Metadata.Annotations
}

var knownDeletePolicies = map[string]bool{
	DeleteBeforeHookCreation: true,
	DeleteHookSucceeded:      true,
	DeleteHookFailed:         true,
}

// convertHook copies a Helm hook and strictly re-validates its weight and
// delete-policy annotations, which Helm's sorter silently coerces (an
// invalid weight becomes 0). Like Helm, a hook without a delete policy
// defaults to before-hook-creation.
func convertHook(h *releasev1.Hook) (Hook, error) {
	out := Hook{
		Name:     h.Name,
		Kind:     h.Kind,
		Path:     h.Path,
		Manifest: h.Manifest,
		Weight:   h.Weight,
	}
	for _, e := range h.Events {
		out.Events = append(out.Events, string(e))
	}
	ann := hookAnnotations(h.Manifest)
	if raw, ok := ann[releasev1.HookWeightAnnotation]; ok {
		w, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			return Hook{}, fmt.Errorf("hook %s/%s (%s): invalid %s %q: must be an integer",
				h.Kind, h.Name, h.Path, releasev1.HookWeightAnnotation, raw)
		}
		out.Weight = w
	}
	for _, p := range h.DeletePolicies {
		s := string(p)
		if s == "" {
			continue
		}
		if !knownDeletePolicies[s] {
			return Hook{}, fmt.Errorf("hook %s/%s (%s): unknown %s %q",
				h.Kind, h.Name, h.Path, releasev1.HookDeleteAnnotation, s)
		}
		out.DeletePolicies = append(out.DeletePolicies, s)
	}
	if len(out.DeletePolicies) == 0 {
		out.DeletePolicies = []string{DeleteBeforeHookCreation}
	}
	return out, nil
}
