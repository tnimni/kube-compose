// Package version holds build metadata injected via -ldflags.
package version

// Values are overridden at link time by the Makefile.
var (
	Version = "dev"
	Commit  = "unknown"
	// CtrlImage is the published kc-ctrl image that releases run unless
	// --ctrl-image or KUBE_COMPOSE_CTRL_IMAGE names another one. Its tag
	// is CTRL_VERSION in the Makefile.
	CtrlImage = "docker.io/tnimni/kc-ctrl:0.0.1-beta"
)

// String returns a human-readable version string.
func String() string {
	return Version + " (" + Commit + ")"
}
