//go:build !darwin

package materializer

import "errors"

// platformSwapLayout is false: Linux uses the Kubelet layout, where
// ..data is a symlink atomically replaced with rename(2).
const platformSwapLayout = false

func exchange(string, string) error {
	return errors.New("atomic directory exchange is not supported on this platform")
}
