package session

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session/adapters"
	"github.com/stretchr/testify/require"
)

// Failure prevented: after a watcher restart, unread pre-pause output is
// appended inside the pause's sequence mask and disappears at publication.
func TestAmpPausedCatchupKeepsPublicTailForResumeOrStop(t *testing.T) {
	for _, terminal := range []LifecycleAction{LifecycleActionResume, LifecycleActionStop} {
		t.Run(string(terminal), func(t *testing.T) {
			at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
			state := RecordingState{AdapterName: "amp", CommandRedactionVersion: 1,
				StartOffsetKnown: true, SourceOffset: 100, SuspendedAt: &at,
				Lifecycle: []LifecycleEvent{{Action: LifecycleActionPause, At: at, Offset: 200}}}
			raw, statePath := writeAppendFixture(t, state)
			from := int64(100)
			entries := func() []Entry {
				return []Entry{
					{Type: EntryTypeTool, CallID: "call_before", ToolOutput: "public tool result", SourceStart: 110, SourceEnd: 140},
					{Type: EntryTypeAssistant, Content: "public completed response", SourceStart: 140, SourceEnd: 190, CaptureFrom: &from},
					{Type: EntryTypeUser, Content: "private paused prompt", SourceStart: 210, SourceEnd: 240},
					{Type: EntryTypeAssistant, Content: "private paused response", SourceStart: 240, SourceEnd: 280},
				}
			}
			w, err := NewRawWriter(raw, "")
			require.NoError(t, err)
			batch, err := w.AppendRecordingBatch(statePath, entries(), 280, TranscriptCheck{})
			require.ErrorIs(t, err, ErrCaptureDeferred)
			require.Empty(t, batch.Bytes, "nothing is handed to live while paused")
			require.NoError(t, w.Close())
			require.Equal(t, int64(100), loadFixtureState(t, statePath).SourceOffset)
			cached, err := os.ReadFile(raw)
			require.NoError(t, err)
			require.Empty(t, cached, "no unread public entries enter the paused mask")

			require.NoError(t, MutateRecordingStateFile(statePath, func(s *RecordingState) error {
				s.SuspendedAt = nil
				s.Lifecycle = append(s.Lifecycle, LifecycleEvent{Action: terminal, At: at.Add(time.Minute), Seq: s.EntryCount, Offset: 300})
				if terminal == LifecycleActionStop {
					stop := at.Add(time.Minute)
					s.StoppedAt, s.FinalDrainPending = &stop, true
					s.StopMark = &LifecycleEvent{Offset: 300}
				}
				return nil
			}))
			// A new writer models the daemon restarting again before catch-up.
			w, err = NewRawWriter(raw, "")
			require.NoError(t, err)
			batch, err = w.AppendRecordingBatch(statePath, entries(), 300, TranscriptCheck{})
			require.NoError(t, err)
			require.NoError(t, w.Close())
			decoder := json.NewDecoder(bytes.NewReader(batch.Bytes))
			decoder.DisallowUnknownFields()
			var written []SessionEntry
			for {
				var row SessionEntry
				if err := decoder.Decode(&row); err == io.EOF {
					break
				} else {
					require.NoError(t, err)
				}
				written = append(written, row)
			}
			after := loadFixtureState(t, statePath)
			published := ApplySegmentMask(written, after.Lifecycle)
			require.Len(t, published, 2)
			require.Equal(t, EntryTypeTool, published[0].Type)
			require.Equal(t, "call_before", published[0].CallID)
			require.Equal(t, "public tool result", published[0].ToolOutput)
			require.Equal(t, EntryTypeAssistant, published[1].Type)
			require.Equal(t, "public completed response", published[1].Content)
			require.False(t, batch.Suspended)
			require.Equal(t, int64(300), after.SourceOffset)
		})
	}
}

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

// Amp writes its opening prompt and prime input before the inherited pause is
// timestamped. A late watcher must not mistake them for an unpaused tail.
func TestAmpInheritedPauseResumeExcludesPrePrimeEntries(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	raw, statePath := writeAppendFixture(t, RecordingState{
		AdapterName: "amp", CommandRedactionVersion: 1, InheritedPause: true,
		StartedAt: at, StartOffsetKnown: true, StartOffset: 100, SourceOffset: 100,
		Lifecycle: []LifecycleEvent{
			{Action: LifecycleActionPause, At: at, Reason: "inherited"},
			{Action: LifecycleActionResume, At: at.Add(time.Minute), Offset: 300},
		},
	})
	from := int64(300)
	batch := writeTitleBatch(t, raw, statePath, "", 500,
		Entry{Type: EntryTypeUser, Content: "private opening prompt", Timestamp: at.Add(-time.Second), SourceStart: 100, SourceEnd: 150},
		Entry{Type: EntryTypeTool, CallID: "prime", ToolName: "shell_command", ToolInput: `{"command":"ox agent prime"}`, Timestamp: at.Add(-time.Millisecond), SourceStart: 150, SourceEnd: 200},
		Entry{Type: EntryTypeTool, CallID: "private", ToolOutput: "private result", Timestamp: at.Add(time.Second), SourceStart: 200, SourceEnd: 300},
		// The resume position overrides even a clock earlier than prime.
		Entry{Type: EntryTypeTool, CallID: "public", ToolOutput: "resumed result", Timestamp: at.Add(-time.Second), SourceStart: 300, SourceEnd: 400},
		Entry{Type: EntryTypeAssistant, Content: "resumed reply", Timestamp: at.Add(time.Minute), SourceStart: 400, SourceEnd: 500, CaptureFrom: &from},
	)
	decoder := json.NewDecoder(bytes.NewReader(batch.Bytes))
	decoder.DisallowUnknownFields()
	var written []SessionEntry
	for {
		var row SessionEntry
		if err := decoder.Decode(&row); err == io.EOF {
			break
		} else {
			require.NoError(t, err)
		}
		if row.Type != EntryTypeGap {
			written = append(written, row)
		}
	}
	require.Len(t, written, 2)
	require.Equal(t, EntryTypeTool, written[0].Type)
	require.Equal(t, "public", written[0].CallID)
	require.Equal(t, "resumed result", written[0].ToolOutput)
	require.Empty(t, written[0].ToolInput)
	require.Equal(t, EntryTypeAssistant, written[1].Type)
	require.Equal(t, "resumed reply", written[1].Content)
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
