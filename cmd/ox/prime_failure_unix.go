//go:build !windows

package main

import (
	"os"
	"os/exec"
	"syscall"
)

func inheritPrimePipe(cmd *exec.Cmd, w *os.File) bool {
	cmd.ExtraFiles = []*os.File{w}
	cmd.Env = replaceEnvVar(cmd.Env, primeFailureFD, "3")
	return true
}

func openPrimePipe(fd uintptr) *os.File {
	var st syscall.Stat_t
	if fd != 3 || syscall.Fstat(3, &st) != nil || st.Mode&syscall.S_IFMT != syscall.S_IFIFO {
		return nil
	}
	syscall.CloseOnExec(3)
	return os.NewFile(fd, "prime-failure")
}
