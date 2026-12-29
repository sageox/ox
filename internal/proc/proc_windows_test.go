//go:build windows

package proc

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

// Failure prevented: background daemon commands on Windows either stay attached
// to the caller's console (dying on terminal close) or use DETACHED_PROCESS
// (causing bare child console processes like git to flash conhost.exe windows).
func TestDetach_Windows(t *testing.T) {
	t.Parallel()

	const wantDetachFlags = uint32(windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW)

	tests := []struct {
		name              string
		initialAttr       *syscall.SysProcAttr
		calls             int
		wantFlags         uint32
		wantNoInheritHndl bool
	}{
		{
			name:        "allocates SysProcAttr when nil",
			initialAttr: nil,
			calls:       1,
			wantFlags:   wantDetachFlags,
		},
		{
			name: "preserves existing CreationFlags and SysProcAttr fields",
			initialAttr: &syscall.SysProcAttr{
				CreationFlags:    windows.BELOW_NORMAL_PRIORITY_CLASS,
				NoInheritHandles: true,
			},
			calls:             1,
			wantFlags:         windows.BELOW_NORMAL_PRIORITY_CLASS | wantDetachFlags,
			wantNoInheritHndl: true,
		},
		{
			name:        "idempotent on repeated calls",
			initialAttr: &syscall.SysProcAttr{},
			calls:       2,
			wantFlags:   wantDetachFlags,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cmd := exec.Command(os.Args[0], "-test.run=^$")
			cmd.SysProcAttr = tc.initialAttr

			for range tc.calls {
				Detach(cmd)
			}

			if cmd.SysProcAttr == nil {
				t.Fatal("expected SysProcAttr to be non-nil")
			}
			if cmd.SysProcAttr.CreationFlags != tc.wantFlags {
				t.Errorf("CreationFlags = 0x%x, want 0x%x", cmd.SysProcAttr.CreationFlags, tc.wantFlags)
			}
			if cmd.SysProcAttr.CreationFlags&windows.DETACHED_PROCESS != 0 {
				t.Errorf("CreationFlags = 0x%x must not set DETACHED_PROCESS (0x%x)", cmd.SysProcAttr.CreationFlags, windows.DETACHED_PROCESS)
			}
			if cmd.SysProcAttr.NoInheritHandles != tc.wantNoInheritHndl {
				t.Errorf("NoInheritHandles = %v, want %v", cmd.SysProcAttr.NoInheritHandles, tc.wantNoInheritHndl)
			}
		})
	}
}

// Failure prevented: parentPID returns a stub 0/nil or matches Windows System
// Idle Process (PID 0), breaking ancestor agent PID discovery on Windows.
func TestParentPID_Windows(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		pid      int
		wantPPID int
		wantErr  bool
	}{
		{
			name:     "current process matches os.Getppid",
			pid:      os.Getpid(),
			wantPPID: os.Getppid(),
		},
		{
			name:    "zero PID returns error",
			pid:     0,
			wantErr: true,
		},
		{
			name:    "negative PID returns error",
			pid:     -1,
			wantErr: true,
		},
		{
			name:    "nonexistent PID returns error",
			pid:     99999999,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ppid, err := parentPID(tc.pid)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parentPID(%d) succeeded with %d, want error", tc.pid, ppid)
				}
				if ppid != 0 {
					t.Errorf("parentPID(%d) returned ppid=%d on error, want 0", tc.pid, ppid)
				}
				return
			}
			if err != nil {
				t.Fatalf("parentPID(%d) unexpected error: %v", tc.pid, err)
			}
			if ppid != tc.wantPPID {
				t.Errorf("parentPID(%d) = %d, want %d", tc.pid, ppid, tc.wantPPID)
			}
		})
	}
}

// Failure prevented: processName returns empty string for live processes or
// matches System Idle Process on PID 0, breaking ancestor matching on Windows.
func TestProcessName_Windows(t *testing.T) {
	t.Parallel()

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	wantSelfName := filepath.Base(exe)

	tests := []struct {
		name     string
		pid      int
		wantName string
	}{
		{
			name:     "current process returns executable basename",
			pid:      os.Getpid(),
			wantName: wantSelfName,
		},
		{
			name:     "zero PID returns empty string",
			pid:      0,
			wantName: "",
		},
		{
			name:     "negative PID returns empty string",
			pid:      -1,
			wantName: "",
		},
		{
			name:     "nonexistent PID returns empty string",
			pid:      99999999,
			wantName: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := processName(tc.pid)
			if !strings.EqualFold(got, tc.wantName) {
				t.Errorf("processName(%d) = %q, want %q", tc.pid, got, tc.wantName)
			}
		})
	}
}

// Failure prevented: isAliveProc misclassifies nil, exited child processes, or
// invalid PIDs as alive because os.FindProcess never fails on Windows.
func TestIsAliveProc_Windows(t *testing.T) {
	t.Parallel()

	reaped := exec.Command(os.Args[0], "-test.run=^$")
	if err := reaped.Run(); err != nil {
		t.Fatalf("spawn no-op child: %v", err)
	}

	selfProc, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatalf("os.FindProcess(self): %v", err)
	}

	tests := []struct {
		name string
		proc *os.Process
		want bool
	}{
		{
			name: "nil process returns false",
			proc: nil,
			want: false,
		},
		{
			name: "current process returns true",
			proc: selfProc,
			want: true,
		},
		{
			name: "exited child process returns false",
			proc: reaped.Process,
			want: false,
		},
		{
			name: "nonexistent PID returns false",
			proc: &os.Process{Pid: 99999999},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := isAliveProc(tc.proc); got != tc.want {
				t.Errorf("isAliveProc(%v) = %v, want %v", tc.proc, got, tc.want)
			}
		})
	}
}
