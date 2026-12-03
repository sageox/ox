package daemon

import "syscall"

// diskFreeBytes returns how many bytes an unprivileged process can still write
// to the filesystem holding path.
func diskFreeBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	// Linux counts blocks in fragment-size units, which can be smaller than
	// Bsize, the preferred I/O size
	unit := uint64(st.Frsize) //nolint:gosec,unconvert // G115: a block size is not negative; its type differs by architecture
	if unit == 0 {
		unit = uint64(st.Bsize) //nolint:gosec,unconvert // G115: as above
	}
	return st.Bavail * unit, nil
}
