//go:build !linux && !darwin

package materializer

// fsType cannot determine the filesystem type on this platform, so it
// never reports RAM-backed storage (fail closed).
func fsType(string) (string, bool, error) { return "unknown", false, nil }
