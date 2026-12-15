package main

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

func inheritPrimePipe(cmd *exec.Cmd, w *os.File) bool {
	h := syscall.Handle(w.Fd())
	if syscall.SetHandleInformation(h, syscall.HANDLE_FLAG_INHERIT, syscall.HANDLE_FLAG_INHERIT) != nil {
		return false
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{AdditionalInheritedHandles: []syscall.Handle{h}}
	cmd.Env = replaceEnvVar(cmd.Env, primeFailureFD, strconv.FormatUint(uint64(h), 10))
	return true
}

func openPrimePipe(fd uintptr) *os.File {
	if typ, err := syscall.GetFileType(syscall.Handle(fd)); err != nil || typ != syscall.FILE_TYPE_PIPE {
		return nil
	}
	syscall.CloseOnExec(syscall.Handle(fd))
	return os.NewFile(fd, "prime-failure")
}
