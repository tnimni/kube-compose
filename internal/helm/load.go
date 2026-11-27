// Package helm loads Helm charts (directories, .tgz archives and oci://
// references) with the embedded Helm v4 SDK, merges values and renders
// templates into manifests and hooks. It never shells out to `helm`.
package helm

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Masterminds/semver/v3"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/registry"
)

// Source describes where a chart was loaded from.
type Source struct {
	// Ref is the reference as given by the user.
	Ref string
	// Dir is the chart directory for directory charts, otherwise empty.
	Dir string
	// Kind is "dir", "archive" or "oci".
	Kind string
}

// LoadOptions configures chart loading.
type LoadOptions struct {
	// Version selects the chart version for oci:// references without a tag.
	Version string
	// PlainHTTP talks to OCI registries over plain HTTP.
	PlainHTTP bool
	// RegistryConfig is the registry credentials file (Docker config format).
	RegistryConfig string
	// Out receives registry progress output; defaults to io.Discard.
	Out io.Writer
}

// LoadChart loads a chart from a local directory, a .tgz archive or an
// oci:// reference.
func LoadChart(ref string, opts LoadOptions) (*chartv2.Chart, Source, error) {
	if registry.IsOCI(ref) {
		ch, err := loadOCI(ref, opts)
		return ch, Source{Ref: ref, Kind: "oci"}, err
	}
	fi, err := os.Stat(ref)
	if err != nil {
		return nil, Source{}, fmt.Errorf("chart %q: %w", ref, err)
	}
	if fi.IsDir() {
		ch, err := loader.LoadDir(ref)
		if err != nil {
			return nil, Source{}, fmt.Errorf("load chart directory %q: %w", ref, err)
		}
		return ch, Source{Ref: ref, Dir: ref, Kind: "dir"}, nil
	}
	ch, err := loader.LoadFile(ref)
	if err != nil {
		return nil, Source{}, fmt.Errorf("load chart archive %q: %w", ref, err)
	}
	return ch, Source{Ref: ref, Kind: "archive"}, nil
}

func loadOCI(ref string, opts LoadOptions) (*chartv2.Chart, error) {
	out := opts.Out
	if out == nil {
		out = io.Discard
	}
	clientOpts := []registry.ClientOption{registry.ClientOptWriter(out)}
	if opts.PlainHTTP {
		clientOpts = append(clientOpts, registry.ClientOptPlainHTTP())
	}
	if opts.RegistryConfig != "" {
		clientOpts = append(clientOpts, registry.ClientOptCredentialsFile(opts.RegistryConfig))
	}
	client, err := registry.NewClient(clientOpts...)
	if err != nil {
		return nil, fmt.Errorf("create registry client: %w", err)
	}
	target, err := resolveOCIRef(client, ref, opts.Version)
	if err != nil {
		return nil, err
	}
	res, err := client.Pull(target)
	if err != nil {
		return nil, fmt.Errorf("pull %s: %w", ref, err)
	}
	if res.Chart == nil || len(res.Chart.Data) == 0 {
		return nil, fmt.Errorf("pull %s: no chart layer", ref)
	}
	ch, err := loader.LoadArchive(bytes.NewReader(res.Chart.Data))
	if err != nil {
		return nil, fmt.Errorf("load chart %s: %w", ref, err)
	}
	return ch, nil
}

// resolveOCIRef strips the oci:// scheme and pins a tag: the explicit
// version, the tag already in the reference, or the highest semver tag.
func resolveOCIRef(client *registry.Client, ref, version string) (string, error) {
	bare := strings.TrimPrefix(ref, registry.OCIScheme+"://")
	if strings.Contains(bare, "@") || hasTag(bare) {
		if version != "" {
			return "", fmt.Errorf("oci reference %q already pins a version; drop --version", ref)
		}
		return bare, nil
	}
	if version != "" {
		return bare + ":" + version, nil
	}
	tags, err := client.Tags(bare)
	if err != nil {
		return "", fmt.Errorf("list tags for %s: %w", ref, err)
	}
	var best *semver.Version
	var bestTag string
	for _, t := range tags {
		v, err := semver.NewVersion(t)
		if err != nil || v.Prerelease() != "" {
			continue
		}
		if best == nil || v.GreaterThan(best) {
			best, bestTag = v, t
		}
	}
	if best == nil {
		return "", errors.New("no stable semver tags found for " + ref)
	}
	return bare + ":" + bestTag, nil
}

func hasTag(bare string) bool {
	last := bare[strings.LastIndex(bare, "/")+1:]
	return strings.Contains(last, ":")
}

// LocalValuesFile returns the auto-detected values.local.yaml for a source,
// or "" if none exists. Only directory charts are searched; for archives
// and OCI charts the file next to the archive is not considered part of
// the chart.
func LocalValuesFile(src Source) string {
	if src.Dir == "" {
		return ""
	}
	p := filepath.Join(src.Dir, LocalValuesName)
	if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
		return p
	}
	return ""
}

// LocalValuesName is the auto-merged per-developer values file.
const LocalValuesName = "values.local.yaml"
