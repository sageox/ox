package session

import (
	"bytes"
	"encoding/json"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session/adapters"
	"github.com/stretchr/testify/require"
)

// Deferred snapshots arrive after their tools ran. Their append position must
// not authorize content created before recording or during a completed pause.
func TestDeferredCaptureRequiresAnUninterruptedRecordingWindow(t *testing.T) {
	for _, tc := range []struct {
		name  string
		from  int64
		state RecordingState
		want  Placement
	}{
		{"zero origin is known", 0, RecordingState{}, Recorded},
		{"at recording start", 100, RecordingState{StartOffset: 100}, Recorded},
		{"before recording start", 99, RecordingState{StartOffset: 100}, OffTheRecord},
		{"after last resume", 600, RecordingState{Lifecycle: twoPauses(0)}, Recorded},
		{"crosses a closed pause", 199, RecordingState{Lifecycle: twoPauses(0)}, Unplaceable},
		{"starts inside a pause", 550, RecordingState{Lifecycle: twoPauses(0)}, Unplaceable},
		{"unknown origin", -1, RecordingState{}, Unplaceable},
		{"origin after append", 651, RecordingState{}, Unplaceable},
		{"pause positions belong to replaced source", 600, RecordingState{TranscriptEpoch: 1, Lifecycle: twoPauses(0)}, Unplaceable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.state.StartOffsetKnown = true
			start := int64(650)
			entries := ConvertRawEntries([]adapters.RawEntry{{
				Role: "tool", ToolOutput: "deferred output", Start: &start, End: 700, CaptureFrom: &tc.from,
				Timestamp: time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC),
			}})
			require.Len(t, entries, 1)
			require.Equal(t, tc.want, Place(&tc.state, entries[0]))
		})
	}
	from := int64(100)
	before := SessionEntry{SourceStart: 180, SourceEnd: 200, CaptureFrom: &from}
	require.Equal(t, Unplaceable, Place(&RecordingState{}, before), "unknown recording origin cannot authorize deferred history")
	require.Equal(t, Recorded, Place(&RecordingState{StartOffsetKnown: true, Lifecycle: twoPauses(0)}, before), "window ends exactly at pause")
	stop := time.Now()
	state := &RecordingState{StartOffsetKnown: true, StoppedAt: &stop, FinalDrainPending: true, StopMark: &LifecycleEvent{Offset: 200}}
	require.Equal(t, Recorded, Place(state, before), "window ends exactly at stop")
	before.SourceEnd = 201
	require.Equal(t, UnplaceableAfterStop, Place(state, before), "snapshot straddles stop")
}

// An inherited pause has no source position, but a trusted resume still proves
// that a later turn's entire deferred window was recorded with consent.
func TestDeferredCaptureAfterInheritedPause(t *testing.T) {
	for _, tc := range []struct {
		name   string
		from   int64
		resume *LifecycleEvent
		want   Placement
	}{
		{"before resume", 299, &LifecycleEvent{Offset: 300}, Unplaceable},
		{"at resume", 300, &LifecycleEvent{Offset: 300}, Recorded},
		{"after resume", 301, &LifecycleEvent{Offset: 300}, Recorded},
		{"open pause", 301, nil, Unplaceable},
		{"unknown resume", 301, &LifecycleEvent{}, Unplaceable},
		{"old transcript", 301, &LifecycleEvent{Offset: 300, Epoch: 1}, Unplaceable},
		{"rewritten resume", 301, &LifecycleEvent{Offset: 300, Fingerprint: &TranscriptFingerprint{}}, Unplaceable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := RecordingState{StartOffsetKnown: true, Lifecycle: []LifecycleEvent{{Action: LifecycleActionPause}}}
			if tc.resume != nil {
				tc.resume.Action = LifecycleActionResume
				state.Lifecycle = append(state.Lifecycle, *tc.resume)
			}
			require.Equal(t, tc.want, Place(&state, SessionEntry{
				Type: EntryTypeTool, SourceStart: 350, SourceEnd: 400, CaptureFrom: &tc.from,
			}))
		})
	}
}

func TestDeferredCaptureWritesGapsInsteadOfPotentiallyPausedContent(t *testing.T) {
	raw, statePath := writeAppendFixture(t, RecordingState{
		CommandRedactionVersion: 1, StartOffset: 100, StartOffsetKnown: true, SourceOffset: 600, Lifecycle: twoPauses(0),
	})
	from := int64(150)
	batch := writeTitleBatch(t, raw, statePath, "", 800,
		Entry{Type: EntryTypeTool, ToolOutput: "must be withheld", SourceStart: 650, SourceEnd: 700, CaptureFrom: &from},
		Entry{Type: EntryTypeAssistant, Content: "new visible work", SourceStart: 700, SourceEnd: 800})
	decoder := json.NewDecoder(bytes.NewReader(batch.Bytes))
	decoder.DisallowUnknownFields()
	var written []SessionEntry
	for {
		var row SessionEntry
		err := decoder.Decode(&row)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		written = append(written, row)
	}
	require.Len(t, written, 2)
	require.Equal(t, EntryTypeGap, written[0].Type)
	require.Empty(t, written[0].ToolOutput)
	require.Equal(t, EntryTypeAssistant, written[1].Type)
	require.Equal(t, "new visible work", written[1].Content)
}

// A late snapshot in the original repo must not carry work performed during a
// detour into another project, even when only the late row is in this batch.
func TestDeferredCaptureCannotCrossAnotherProject(t *testing.T) {
	root := t.TempDir()
	repo, other := filepath.Join(root, "repo"), filepath.Join(root, "other")
	writeOxConfig(t, repo)
	writeOxConfig(t, other)
	source := filepath.Join(root, "amp.jsonl")
	positions := projectTranscript(t, source, []string{repo, other, repo, repo})
	from := positions[0].SourceStart
	state := RecordingState{CommandRedactionVersion: 1, AdapterName: "amp", SessionFile: source, WorkspacePath: repo,
		StartOffsetKnown: true, SourceOffset: positions[2].SourceStart}
	raw, statePath := writeAppendFixture(t, state)
	batch := writeTitleBatch(t, raw, statePath, "", positions[3].SourceEnd,
		Entry{Type: EntryTypeTool, ToolOutput: "other project content", SourceStart: positions[2].SourceStart, SourceEnd: positions[2].SourceEnd, CaptureFrom: &from},
		Entry{Type: EntryTypeAssistant, Content: "back in repo", SourceStart: positions[3].SourceStart, SourceEnd: positions[3].SourceEnd})
	decoder := json.NewDecoder(bytes.NewReader(batch.Bytes))
	decoder.DisallowUnknownFields()
	var written SessionEntry
	require.NoError(t, decoder.Decode(&written))
	require.Equal(t, EntryTypeAssistant, written.Type)
	require.Equal(t, "back in repo", written.Content)
	require.Empty(t, written.ToolOutput)
	require.ErrorIs(t, decoder.Decode(&written), io.EOF)
}
