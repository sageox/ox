//go:build !windows

package sharedtmp

import (
	"os"
	"syscall"
)

func ownedOnlyByMe(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Getuid() && info.Mode().Perm()&0o077 == 0
}
