package daemon

import "golang.org/x/sys/unix"

// renameNoReplace renames src to dst and fails with EEXIST if dst exists.
func renameNoReplace(src, dst string) error {
	return unix.RenamexNp(src, dst, unix.RENAME_EXCL)
}
