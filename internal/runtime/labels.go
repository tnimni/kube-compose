package runtime

import (
	"errors"
	"fmt"
	"sort"
)

// Additional labels kube-compose sets on runtime resources. They are
// informational; ownership is decided by the required labels only.
const (
	// LabelPod is the Kubernetes Pod name (e.g. "db-0").
	LabelPod = "io.kube-compose.pod"
	// LabelContainer is the Kubernetes container name.
	LabelContainer = "io.kube-compose.container"
	// LabelInit is the zero-based initContainer index.
	LabelInit = "io.kube-compose.init"
	// LabelRole distinguishes kc-ctrl ("ctrl"), workload ("workload")
	// and Job ("job") Pods.
	LabelRole = "io.kube-compose.role"
	// LabelOrdinal is the StatefulSet ordinal.
	LabelOrdinal = "io.kube-compose.ordinal"
)

// ErrNotFound is returned when a runtime resource does not exist.
var ErrNotFound = errors.New("runtime resource not found")

// ErrNotOwned is returned when an operation targets a runtime resource
// that lacks kube-compose ownership labels.
var ErrNotOwned = errors.New("runtime resource is not owned by kube-compose")

// RequiredLabels are the ownership labels every created resource carries.
var RequiredLabels = []string{LabelManaged, LabelRelease, LabelNamespace, LabelWorkload, LabelSpecHash}

// OwnerLabels returns the five ownership labels.
func OwnerLabels(release, namespace, workload, specHash string) map[string]string {
	return map[string]string{
		LabelManaged:   "true",
		LabelRelease:   release,
		LabelNamespace: namespace,
		LabelWorkload:  workload,
		LabelSpecHash:  specHash,
	}
}

// ValidateLabels reports missing or empty ownership labels. Drivers call
// it before creating any resource.
func ValidateLabels(labels map[string]string) error {
	var missing []string
	for _, k := range RequiredLabels {
		if labels[k] == "" {
			missing = append(missing, k)
		}
	}
	if labels[LabelManaged] != "" && labels[LabelManaged] != "true" {
		missing = append(missing, LabelManaged+"=true")
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("missing ownership labels %v", missing)
	}
	return nil
}

// Owned reports whether labels carry every ownership label. When
// release is non-empty it must also match.
func Owned(labels map[string]string, release string) bool {
	if ValidateLabels(labels) != nil {
		return false
	}
	return release == "" || labels[LabelRelease] == release
}

// MergeLabels returns a new map with every map's entries, later maps
// taking precedence.
func MergeLabels(maps ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range maps {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}
