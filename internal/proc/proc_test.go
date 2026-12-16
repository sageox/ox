package proc

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestFindAgentAncestorPID_ReturnsLiveProcess(t *testing.T) {
	pid := FindAgentAncestorPID()
	if pid <= 0 {
		t.Fatalf("FindAgentAncestorPID returned non-positive PID: %d", pid)
	}
	if !IsAlive(pid) {
		t.Errorf("FindAgentAncestorPID returned dead PID %d", pid)
	}
}

func TestFindAgentAncestorPID_NotSelf(t *testing.T) {
	self := os.Getpid()
	pid := FindAgentAncestorPID()
	if pid == self {
		t.Errorf("FindAgentAncestorPID returned current process PID %d", pid)
	}
}

func TestParentPID_Self(t *testing.T) {
	pid := os.Getpid()
	ppid, err := parentPID(pid)
	if err != nil {
		t.Fatalf("parentPID(%d): %v", pid, err)
	}
	if ppid != os.Getppid() {
		t.Errorf("parentPID(%d) = %d, want %d (os.Getppid)", pid, ppid, os.Getppid())
	}
}

func TestProcessName_Self(t *testing.T) {
	pid := os.Getpid()
	name := processName(pid)
	if name == "" {
		t.Errorf("processName(%d) returned empty string", pid)
	}
}

func TestMatchesAgent(t *testing.T) {
	known := []string{"claude", "cursor", "windsurf", "aider"}
	cases := []struct {
		name string
		hint string
		want bool
	}{
		{"claude", "claude", true},
		{"cursor", "", true},
		{"windsurf", "", true},
		{"aider", "aider", true},
		{"bash", "", false},
		{"sh", "", false},
		{"ox", "", false},
		{"", "", false},
		// hint match without being in known list
		{"myagent", "myagent", true},
		// Antigravity executable aliases (agy CLI with AGENT_ENV=antigravity and vice versa)
		{"agy", "antigravity", true},
		{"antigravity", "agy", true},
		{"antigravity-cli", "antigravity", true},
	}
	for _, tc := range cases {
		got := matchAgent(tc.name, tc.hint, known) != ""
		if got != tc.want {
			t.Errorf("matchAgent(%q, %q, ...) matched = %v, want %v", tc.name, tc.hint, got, tc.want)
		}
	}

	// knownAgentBinaries must include Antigravity binary names even without a hint.
	knownWithAliases := knownAgentBinaries()
	for _, name := range []string{"agy", "antigravity"} {
		if matchAgent(name, "", knownWithAliases) == "" {
			t.Errorf("knownAgentBinaries() should match %q", name)
		}
	}

	// Unresolved AGENT_ENV values (e.g. a transient shell name like "sh") must
	// leave the hint empty so ancestor walking skips shells and reaches the real agent.
	if got := agentEnvHint("sh"); got != "" {
		t.Errorf("agentEnvHint(%q) = %q, want empty", "sh", got)
	}
	if matchAgent("sh", agentEnvHint("sh"), knownWithAliases) != "" {
		t.Errorf("unresolved AGENT_ENV=sh must not match transient shell process")
	}
	if matchAgent("claude", agentEnvHint("sh"), knownWithAliases) != "claude" {
		t.Errorf("known agent higher in ancestor chain must still match when AGENT_ENV is unresolved")
	}
	if got := agentEnvHint("antigravity"); got != "antigravity" {
		t.Errorf("agentEnvHint(%q) = %q, want antigravity", "antigravity", got)
	}
	if got := agentEnvHint("agy"); got != "agy" {
		t.Errorf("agentEnvHint(%q) = %q, want agy", "agy", got)
	}
}

// IsAlive must distinguish live from dead. On Windows isAliveProc returned
// `proc != nil`, and os.FindProcess never fails there, so IsAlive was always
// true — a caller using it to decide whether to restart something would trust a
// dead record forever. These assertions hold on every platform.
func TestIsAlive(t *testing.T) {
	if !IsAlive(os.Getpid()) {
		t.Error("the running test process should report as alive")
	}
	for _, pid := range []int{0, -1} {
		if IsAlive(pid) {
			t.Errorf("IsAlive(%d) should be false", pid)
		}
	}

	// A reaped child: the PID is valid but names nothing running.
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatalf("spawn no-op helper: %v", err)
	}
	if IsAlive(cmd.Process.Pid) {
		t.Errorf("reaped pid %d should report as dead", cmd.Process.Pid)
	}
}

// Failure prevented: a recording left by a machine that went away names a PID
// that a process on the next machine reuses, and liveness checks take that
// process for the recording's AI coworker for as long as it runs.
func TestIsReused(t *testing.T) {
	self := os.Getpid()
	start, ok := StartTime(self)
	if !ok {
		t.Skip("this platform cannot report a process start time")
	}
	if again, _ := StartTime(self); again != start {
		t.Fatalf("a running process's start time changed: %d then %d", start, again)
	}
	if IsReused(self, start) {
		t.Error("the process that recorded its start time is not a reuse of its PID")
	}
	if !IsReused(self, start-1) {
		t.Error("a process with another start time under the same PID is a reuse")
	}
	if IsReused(self, 0) {
		t.Error("with no start time recorded, PID liveness alone decides")
	}
	if _, ok := StartTime(0); ok {
		t.Error("PID 0 names no process")
	}

	child := exec.Command(os.Args[0], "-test.run=^$")
	if err := child.Start(); err != nil {
		t.Fatalf("spawn helper: %v", err)
	}
	childStart, ok := StartTime(child.Process.Pid)
	if err := child.Wait(); err != nil {
		t.Fatalf("helper: %v", err)
	}
	if !ok || childStart == start {
		t.Errorf("a later process must report a different start time: ok=%v child=%d self=%d", ok, childStart, start)
	}
	if _, ok := StartTime(child.Process.Pid); ok {
		t.Error("a reaped process has no start time")
	}
	if IsReused(child.Process.Pid, childStart) {
		t.Error("an unknown start time leaves the answer to PID liveness")
	}
}

func TestTerminateRejectsInvalidPID(t *testing.T) {
	for _, pid := range []int{0, -1} {
		if err := Terminate(pid); err == nil {
			t.Errorf("Terminate(%d) should error rather than signal something arbitrary", pid)
		}
	}
}

func TestTerminateStopsAProcess(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^$", "-test.timeout=60s")
	if err := cmd.Start(); err != nil {
		t.Fatalf("spawn helper: %v", err)
	}
	exited := make(chan struct{})
	go func() {
		_, _ = cmd.Process.Wait()
		close(exited)
	}()
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	if err := Terminate(cmd.Process.Pid); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Error("expected the process to exit after Terminate")
	}
}
