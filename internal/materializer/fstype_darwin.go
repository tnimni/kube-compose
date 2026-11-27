//go:build darwin

package materializer

import "golang.org/x/sys/unix"

// fsType returns the filesystem type of path and whether it is RAM-backed.
// macOS has no tmpfs; only an explicit "tmpfs" mount qualifies.
func fsType(path string) (string, bool, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return "", false, err
	}
	name := unix.ByteSliceToString(st.Fstypename[:])
	return name, name == "tmpfs", nil
}
