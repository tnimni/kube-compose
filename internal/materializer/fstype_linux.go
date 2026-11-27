//go:build linux

package materializer

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// fsType returns the filesystem type of path and whether it is RAM-backed
// (tmpfs or ramfs).
func fsType(path string) (string, bool, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return "", false, err
	}
	switch int64(st.Type) { //nolint:unconvert // Type width differs by architecture
	case unix.TMPFS_MAGIC:
		return "tmpfs", true, nil
	case unix.RAMFS_MAGIC:
		return "ramfs", true, nil
	}
	return fmt.Sprintf("fs-magic-0x%x", int64(st.Type)), false, nil //nolint:unconvert // Type width differs by architecture
}
