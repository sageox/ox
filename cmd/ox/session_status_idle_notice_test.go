package main

import (
	"os"
	"testing"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/assert"
)

// A recording in manual mode is never idle-finalized, so status promises no save.
func TestIdleNoticeFor_ManualModePromisesNoSave(t *testing.T) {
	t.Setenv(config.EnvSessionRecording, config.SessionRecordingManual)
	hourAgo := time.Now().Add(-3 * time.Hour)
	s := session.RecordingState{WorkspacePath: "/repo", AdapterName: "claude-code", ParentPID: os.Getpid(), StartedAt: hourAgo, LastHookAt: &hourAgo}
	assert.Empty(t, idleNoticeFor(&s))
}

// sageox/ox#2115: a Claude desktop app session stays open and idle with no
// SessionEnd, so status must say why it is not on the Ledger yet and when it
// will be. Failure prevented: status showed "Recording in progress" for a day
// and more, with nothing to tell it from a session still being worked in.
func TestIdleNoticeFor(t *testing.T) {
	ago := func(d time.Duration) *time.Time { at := time.Now().Add(-d); return &at }
	stopped := time.Now()
	live := os.Getpid()
	tests := []struct {
		name    string
		state   session.RecordingState
		wantHas []string
	}{
		{"claude idle three hours", session.RecordingState{WorkspacePath: "/repo", AdapterName: "claude-code", ParentPID: live, StartedAt: time.Now().Add(-5 * time.Hour), LastHookAt: ago(3 * time.Hour)},
			[]string{"idle 3 hours", "saved in 21 hours", "next prompt continues it"}},
		{"claude idle fifteen minutes short of the threshold", session.RecordingState{WorkspacePath: "/repo", AdapterName: "claude-code", ParentPID: live, StartedAt: time.Now().Add(-30 * time.Hour), LastHookAt: ago(23*time.Hour + 45*time.Minute)},
			[]string{"saved in 15 minutes"}},
		{"claude idle past the threshold", session.RecordingState{WorkspacePath: "/repo", AdapterName: "claude-code", ParentPID: live, StartedAt: time.Now().Add(-30 * time.Hour), LastHookAt: ago(25 * time.Hour)},
			[]string{"idle 25 hours", "next pass"}},
		{"claude with no hook since it started", session.RecordingState{WorkspacePath: "/repo", AdapterName: "claude-code", ParentPID: live, StartedAt: time.Now().Add(-2 * time.Hour)},
			[]string{"idle 2 hours"}},
		{"claude active", session.RecordingState{WorkspacePath: "/repo", AdapterName: "claude-code", ParentPID: live, StartedAt: time.Now().Add(-5 * time.Hour), LastHookAt: ago(time.Minute)}, nil},
		{"claude owner exited", session.RecordingState{WorkspacePath: "/repo", AdapterName: "claude-code", ParentPID: 999999999, StartedAt: time.Now().Add(-5 * time.Hour), LastHookAt: ago(3 * time.Hour)}, nil},
		{"claude stopped", session.RecordingState{WorkspacePath: "/repo", AdapterName: "claude-code", ParentPID: live, StartedAt: time.Now().Add(-5 * time.Hour), LastHookAt: ago(3 * time.Hour), StoppedAt: &stopped}, nil},
		{"another adapter", session.RecordingState{WorkspacePath: "/repo", AdapterName: "codex", ParentPID: live, StartedAt: time.Now().Add(-5 * time.Hour), LastHookAt: ago(3 * time.Hour)}, nil},
	}
	t.Setenv(config.EnvSessionRecording, config.SessionRecordingAuto)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := idleNoticeFor(&tt.state)
			if tt.wantHas == nil {
				assert.Empty(t, got)
				return
			}
			for _, want := range tt.wantHas {
				assert.Contains(t, got, want)
			}
		})
	}
}
