//go:build !linux

package netsetup

import "errors"

// Apply is only supported on Linux.
func Apply(Plan) error { return errors.New("kc-ctrl network setup requires Linux") }
