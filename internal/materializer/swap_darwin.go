//go:build darwin

package materializer

import "golang.org/x/sys/unix"

// APFS fails path resolution with EINVAL when a symlink is renamed over
// while a reader is traversing it, so the Kubelet symlink swap is not
// safe for concurrent readers on macOS. There ..data is a real directory
// exchanged atomically with renamex_np(RENAME_SWAP) instead; readers
// still see either the complete old or the complete new payload.
const platformSwapLayout = true

func exchange(a, b string) error { return unix.RenamexNp(a, b, unix.RENAME_SWAP) }
