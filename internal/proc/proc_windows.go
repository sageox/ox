//go:build windows

package proc

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Detach gives a background command its own process group and a windowless
// console so it survives parent terminal closure and child console processes
// (such as git) inherit the hidden console without flashing conhost.exe windows.
// Do not combine CREATE_NO_WINDOW with DETACHED_PROCESS: Win32 ignores
// CREATE_NO_WINDOW when both are set.
func Detach(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW
}

// stillActive is the exit code GetExitCodeProcess reports for a process that has
// not exited (STILL_ACTIVE in the Win32 headers, 259). x/sys/windows exposes the
// same value as STATUS_PENDING but not under the STILL_ACTIVE name, so spell it
// out rather than borrowing a constant that means something else.
const stillActive = 259

// findProcessEntry takes a process snapshot and returns the ProcessEntry32 for the given PID.
func findProcessEntry(pid int) (windows.ProcessEntry32, error) {
	if pid <= 0 {
		return windows.ProcessEntry32{}, fmt.Errorf("invalid pid %d", pid)
	}
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return windows.ProcessEntry32{}, fmt.Errorf("create process snapshot: %w", err)
	}
	defer windows.CloseHandle(snap)

	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := windows.Process32First(snap, &entry); err != nil {
		return windows.ProcessEntry32{}, fmt.Errorf("process32first: %w", err)
	}
	targetPID := uint32(pid)
	for {
		if entry.ProcessID == targetPID {
			return entry, nil
		}
		if err := windows.Process32Next(snap, &entry); err != nil {
			break
		}
	}
	return windows.ProcessEntry32{}, fmt.Errorf("process %d not found", pid)
}

// parentPID returns the parent PID of the given PID using Win32 process snapshots.
func parentPID(pid int) (int, error) {
	entry, err := findProcessEntry(pid)
	if err != nil {
		return 0, err
	}
	return int(entry.ParentProcessID), nil
}

// processName returns the executable filename for the given PID using Win32 process snapshots.
func processName(pid int) string {
	entry, err := findProcessEntry(pid)
	if err != nil {
		return ""
	}
	return windows.UTF16ToString(entry.ExeFile[:])
}

// isAliveProc reports whether a process is still running.
//
// This used to return `proc != nil`, which is ALWAYS true: os.FindProcess never
// fails on Windows, so IsAlive reported every PID — including long-dead ones —
// as alive. Callers that use liveness to decide whether to restart something
// (carts' dolt server) would therefore trust a dead record forever.
//
// Signal(0) is not an option either: Go's Windows os.Process.Signal supports only
// os.Kill and returns syscall.EWINDOWS for anything else. Open the process and
// ask for its exit code instead.
func isAliveProc(proc *os.Process) bool {
	if proc == nil {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(proc.Pid))
	if err != nil {
		// Most often ERROR_INVALID_PARAMETER: the PID names nothing. A permission
		// failure also lands here; reporting "not alive" is the safe answer, since
		// a process we cannot query is one we cannot manage either.
		return false
	}
	defer windows.CloseHandle(h)

	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == stillActive
}

// terminateProc kills the process. os.Interrupt is not deliverable on Windows —
// os.Process.Signal returns syscall.EWINDOWS for it — so attempting a graceful
// signal here would fail while reporting nothing useful to the caller.
func terminateProc(proc *os.Process) error {
	return proc.Kill()
}
