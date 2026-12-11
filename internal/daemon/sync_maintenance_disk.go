//go:build darwin || linux

package daemon

import "golang.org/x/sys/unix"

func repackFreeBytes(path string) uint64 {
	var fs unix.Statfs_t
	if err := unix.Statfs(path, &fs); err != nil {
		return 0
	}
	return fs.Bavail * uint64(fs.Bsize)
}
