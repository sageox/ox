package main

import (
	"os"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/assert"
)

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
		{"claude idle three hours", session.RecordingState{AdapterName: "claude-code", ParentPID: live, StartedAt: time.Now().Add(-5 * time.Hour), LastHookAt: ago(3 * time.Hour)},
			[]string{"idle 3 hours", "saved in 21 hours", "next prompt continues it"}},
		{"claude idle past the threshold", session.RecordingState{AdapterName: "claude-code", ParentPID: live, StartedAt: time.Now().Add(-30 * time.Hour), LastHookAt: ago(25 * time.Hour)},
			[]string{"idle 25 hours", "next pass"}},
		{"claude with no hook since it started", session.RecordingState{AdapterName: "claude-code", ParentPID: live, StartedAt: time.Now().Add(-2 * time.Hour)},
			[]string{"idle 2 hours"}},
		{"claude active", session.RecordingState{AdapterName: "claude-code", ParentPID: live, StartedAt: time.Now().Add(-5 * time.Hour), LastHookAt: ago(time.Minute)}, nil},
		{"claude owner exited", session.RecordingState{AdapterName: "claude-code", ParentPID: 999999999, StartedAt: time.Now().Add(-5 * time.Hour), LastHookAt: ago(3 * time.Hour)}, nil},
		{"claude stopped", session.RecordingState{AdapterName: "claude-code", ParentPID: live, StartedAt: time.Now().Add(-5 * time.Hour), LastHookAt: ago(3 * time.Hour), StoppedAt: &stopped}, nil},
		{"another adapter", session.RecordingState{AdapterName: "codex", ParentPID: live, StartedAt: time.Now().Add(-5 * time.Hour), LastHookAt: ago(3 * time.Hour)}, nil},
	}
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
