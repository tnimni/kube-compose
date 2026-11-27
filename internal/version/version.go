// Package version holds build metadata injected via -ldflags.
package version

// Values are overridden at link time by the Makefile.
var (
	Version = "dev"
	Commit  = "unknown"
)

// String returns a human-readable version string.
func String() string {
	return Version + " (" + Commit + ")"
}
