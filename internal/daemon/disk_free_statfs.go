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
	// Bavail is signed on FreeBSD, and negative once the reserved blocks are
	// in use; read as unsigned, a full disk would look nearly empty
	avail := int64(st.Bavail) //nolint:gosec,unconvert // G115: no filesystem has 2^63 free blocks
	if avail <= 0 {
		return 0, nil
	}
	return uint64(avail) * uint64(st.Bsize), nil //nolint:gosec,unconvert // G115: neither value is negative
}
