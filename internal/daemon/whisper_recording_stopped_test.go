package daemon

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/session"
	whisperstore "github.com/sageox/ox/internal/whisper/store"
)

// stoppedFixture is an agent that was told "Recording to …", whose recording
// then ended while it kept working. setup runs between the stop and the
// agent's next hook, to plant whatever marker the case needs.
func stoppedFixture(t *testing.T, agentID string, setup func(projectRoot string)) (*RecordingReminderSource, *whisperstore.Store, *HeartbeatHandler) {
	t.Helper()
	projectRoot, sessionsBase := initRecordingReminderProject(t)
	store := openTestWhisperStore(t)
	hb := NewHeartbeatHandler(slog.Default())
	src := NewRecordingReminderSource(store, hb, time.Hour, projectRoot)

	writeTestRecordingState(t, projectRoot, sessionsBase, agentID, 4, time.Now().Add(-time.Minute))
	sendHeartbeat(t, hb, HeartbeatPayload{AgentID: agentID, AgentType: "codex", Timestamp: time.Now()})
	reminder := src.Produce(context.Background())
	require.Len(t, reminder, 1)
	require.Equal(t, "recording-status", reminder[0].Topic)
	require.NoError(t, store.Add(reminder...))

	// the recording ends, not by this agent's hand
	require.NoError(t, session.ClearRecordingStateForAgent(projectRoot, agentID))
	if setup != nil {
		setup(projectRoot)
	}
	// the agent keeps working: its next hook lands after the reminder
	sendHeartbeat(t, hb, HeartbeatPayload{AgentID: agentID, AgentType: "codex", Timestamp: time.Now().Add(time.Second)})
	return src, store, hb
}

func stoppedNotices(entries []whisperstore.WhisperEntry) []whisperstore.WhisperEntry {
	var out []whisperstore.WhisperEntry
	for _, e := range entries {
		if e.Topic == recordingStoppedTopic {
			out = append(out, e)
		}
	}
	return out
}

// Failure prevented: a recording ended and the periodic reminder simply
// stopped arriving; an absence is invisible, so the coworker worked on for
// nine hours unrecorded (sageox/ox#1066). It must hear once that recording
// stopped and how to resume, and only once.
func TestRecordingReminderSource_TellsAnActiveAgentOnceThatRecordingStopped(t *testing.T) {
	const agentID = "OxStop1"
	src, store, _ := stoppedFixture(t, agentID, nil)

	notices := stoppedNotices(src.Produce(context.Background()))
	require.Len(t, notices, 1, "the agent must hear that recording stopped")
	got := notices[0]
	assert.Equal(t, agentID, got.AgentID, "routed to this agent only")
	assert.Equal(t, whisperstore.SourceRecordingReminder, got.Source, "the store routes by agent only for this source")
	assert.Contains(t, got.Content, "not being recorded")
	assert.Contains(t, got.Content, "ox agent "+agentID+" session start")

	require.NoError(t, store.Add(notices...))
	assert.Empty(t, stoppedNotices(src.Produce(context.Background())), "one notice per stop, not one per tick")
}

// Failure prevented: the notice nagging agents that already know, or that
// are about to be recorded again without doing anything.
func TestRecordingReminderSource_StaysQuietWhenTheStopNeedsNoAction(t *testing.T) {
	cases := []struct {
		name  string
		setup func(projectRoot string)
	}{
		{"the coworker stopped it", func(root string) {
			require.NoError(t, session.MarkExplicitStop(root, "OxStopQ"))
		}},
		{"the next prompt continues an idle-ended recording", func(root string) {
			require.NoError(t, session.MarkIdleEnded(root, "OxStopQ", session.IdleEnd{SessionID: "ses_ended"}))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src, _, _ := stoppedFixture(t, "OxStopQ", tc.setup)
			assert.Empty(t, stoppedNotices(src.Produce(context.Background())))
		})
	}
}

// Failure prevented: telling an agent that never heard it was recording, or
// one that went quiet before the stop, that "recording has stopped".
func TestRecordingReminderSource_NoStopNoticeWithoutAnEarlierReminderOrLaterActivity(t *testing.T) {
	t.Run("never reminded", func(t *testing.T) {
		projectRoot, _ := initRecordingReminderProject(t)
		store := openTestWhisperStore(t)
		hb := NewHeartbeatHandler(slog.Default())
		sendHeartbeat(t, hb, HeartbeatPayload{AgentID: "OxNever", AgentType: "codex", Timestamp: time.Now()})
		src := NewRecordingReminderSource(store, hb, time.Hour, projectRoot)
		assert.Empty(t, src.Produce(context.Background()))
	})
	t.Run("no activity after the reminder", func(t *testing.T) {
		projectRoot, sessionsBase := initRecordingReminderProject(t)
		store := openTestWhisperStore(t)
		hb := NewHeartbeatHandler(slog.Default())
		src := NewRecordingReminderSource(store, hb, time.Hour, projectRoot)
		writeTestRecordingState(t, projectRoot, sessionsBase, "OxQuiet", 4, time.Now().Add(-time.Minute))
		sendHeartbeat(t, hb, HeartbeatPayload{AgentID: "OxQuiet", AgentType: "codex", Timestamp: time.Now().Add(-time.Minute)})
		reminder := src.Produce(context.Background())
		require.Len(t, reminder, 1)
		require.NoError(t, store.Add(reminder...))
		require.NoError(t, session.ClearRecordingStateForAgent(projectRoot, "OxQuiet"))
		assert.Empty(t, stoppedNotices(src.Produce(context.Background())))
	})
}
