//go:build !windows

package sharedtmp

import (
	"os"
	"syscall"
)

func ownedOnlyByMe(info os.FileInfo) bool { return ownedOnlyBy(info, os.Getuid()) }

func ownedOnlyBy(info os.FileInfo, uid int) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == uid && info.Mode().Perm()&0o077 == 0
}
