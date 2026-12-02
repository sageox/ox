//go:build darwin || linux || freebsd

package daemon

import "syscall"

// diskFreeBytes returns how many bytes an unprivileged process can still write
// to the filesystem holding path.
func diskFreeBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	// the field types differ by platform (Bavail is signed on FreeBSD)
	return uint64(st.Bavail) * uint64(st.Bsize), nil //nolint:gosec,unconvert // G115: neither value is negative
}
