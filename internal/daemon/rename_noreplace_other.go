//go:build !darwin && !linux

package daemon

import "errors"

// renameNoReplace has no exclusive rename to call here, so moveNoReplace
// falls back to a hard link.
func renameNoReplace(string, string) error {
	return errors.ErrUnsupported
}
