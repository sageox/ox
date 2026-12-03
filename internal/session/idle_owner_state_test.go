package session

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/config"
	"github.com/stretchr/testify/assert"
)

func TestOwnerIdleFinalizes(t *testing.T) {
	t.Setenv(config.EnvSessionRecording, config.SessionRecordingAuto)
	assert.False(t, OwnerIdleFinalizes(""), "no project, nothing to continue it")
	assert.True(t, OwnerIdleFinalizes(t.TempDir()))
}

func TestRecordingState_IdleFor(t *testing.T) {
	hookAt := time.Now().Add(-2 * time.Hour)
	hooked := RecordingState{StartedAt: time.Now().Add(-5 * time.Hour), LastHookAt: &hookAt}
	assert.InDelta(t, (2 * time.Hour).Seconds(), hooked.IdleFor().Seconds(), 60, "since the last hook")
	unhooked := RecordingState{StartedAt: time.Now().Add(-3 * time.Hour)}
	assert.InDelta(t, (3 * time.Hour).Seconds(), unhooked.IdleFor().Seconds(), 60, "since it started, when no hook fired")
}

// A recording with no start boundary in a Claude transcript has no title to
// seed; SeedTitle leaves it alone.
func TestSeedTitle_NoBoundaryNoSeed(t *testing.T) {
	s := RecordingState{AdapterName: "codex", SessionFile: filepath.Join(t.TempDir(), "t.jsonl"), StartOffset: 10}
	SeedTitle(t.TempDir(), &s)
	assert.Empty(t, s.LastTitleSHA256)
	assert.Empty(t, s.StartTitleSHA256)
}

// A project with no repo ID has no session cache: the marker cannot be
// written, and saying so keeps the idle recording for a retry.
func TestMarkIdleEnded_NoRepoIDIsAnError(t *testing.T) {
	assert.Error(t, MarkIdleEnded(t.TempDir(), "OxNoRepo1", IdleEnd{SessionID: "ses_idle"}))
	ClearIdleEnded(t.TempDir(), "../escape") // a name that is not plain clears nothing
}
