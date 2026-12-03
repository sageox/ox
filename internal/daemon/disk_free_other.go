//go:build !darwin && !linux && !freebsd

package daemon

import "errors"

// diskFreeBytes cannot measure free space here, so GC reclones skip their
// free-space checks and run as they did before those checks existed.
func diskFreeBytes(string) (uint64, error) {
	return 0, errors.ErrUnsupported
}
