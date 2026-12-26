package session

import (
	"fmt"
	"log/slog"

	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/session/claudesource"
)

// otherProjectFence is the records of a Claude or Amp transcript that stood inside
// another project (claudesource.OtherProjectRecords). Capture passes over every
// entry written in one: a session that began in the repo stays one session
// wherever it cds, but another repository's or Ox project's work never reaches
// this repo's team-visible Ledger. The zero fence passes everything.
type otherProjectFence struct {
	records map[int64]bool
}

// otherProjectRecords reads a transcript's other-project records. It is a
// variable only so a test can replace the transcript during the read, which
// the check after it (TranscriptCheck.stillRead) must catch.
var otherProjectRecords = claudesource.OtherProjectRecords

// readOtherProjectFence reads the fence for the records entries were read from,
// in state's transcript, judged as the recording is: a person's release
// (ReleasedByCoworker) counts a clone nested in the repo that is no Ox project
// as the repo's own. Every capture path writes through the raw
// writer, which asks it per batch (appendRecordingBatch) and per replay
// (DecideEntriesFor), so no path can write such a turn by not asking.
//
// The repo is the recording's WorkspacePath, else projectRoot, the one the
// writer was opened for. With neither, or for entries the adapter did not
// place (the Claude and Amp adapters place every entry they read), there is nothing to
// fence by, and the entries pass: every capture path still refuses a session
// that began outside the repo (claudesource.Validate).
func readOtherProjectFence(state *RecordingState, projectRoot string, entries []SessionEntry) (otherProjectFence, error) {
	if state == nil || state.SessionFile == "" {
		return otherProjectFence{}, nil
	}
	recordsOf := otherProjectRecords
	switch adapters.CanonicalAdapterName(state.AdapterName) {
	case "claude-code":
	case "amp":
		// one sidecar holds the thread wherever it is continued
		recordsOf = claudesource.OtherProjectLines
	default:
		return otherProjectFence{}, nil
	}
	repoRoot := state.WorkspacePath
	if repoRoot == "" {
		repoRoot = projectRoot
	}
	if repoRoot == "" {
		return otherProjectFence{}, nil
	}
	from, to := int64(-1), int64(-1)
	for _, e := range entries {
		start, placed := e.sourceStart()
		if !placed {
			continue
		}
		if e.CaptureFrom != nil && *e.CaptureFrom >= 0 && *e.CaptureFrom < start {
			start = *e.CaptureFrom
		}
		if from < 0 || start < from {
			from = start
		}
		if e.SourceEnd > to {
			to = e.SourceEnd
		}
	}
	if from < 0 {
		return otherProjectFence{}, nil
	}
	records, err := recordsOf(state.SessionFile, repoRoot, from, to, state.ReleasedByCoworker)
	if err != nil {
		return otherProjectFence{}, fmt.Errorf("check the transcript for another project's turns: %w", err)
	}
	return otherProjectFence{records: records}, nil
}

// place is p, unless e was written in one of the fence's records: then it is
// OffTheRecord, passed over like a paused turn. A title too: one revised while
// the session stood in another project names that project's work, so it is
// seen, never written. A turn with no position, read beside such records, may
// be one of them: Unplaceable, so its loss is declared with a gap line.
func (f otherProjectFence) place(e SessionEntry, p Placement) Placement {
	if p != Recorded || len(f.records) == 0 {
		return p
	}
	if e.CaptureFrom != nil {
		// A completed snapshot may include work from a project visited earlier
		// in the turn. Its final cwd cannot authorize that whole interval.
		for at := range f.records {
			if at >= *e.CaptureFrom && at < e.SourceEnd {
				return OffTheRecord
			}
		}
	}
	start, placed := e.sourceStart()
	switch {
	case placed && f.records[start]:
		return OffTheRecord
	case !placed && e.Type != SessionEntryTypeTitle:
		return Unplaceable
	}
	return p
}

// logSkipped says how much of a read the fence kept out, so a session that
// cd'd into another project never reads as merely short.
func (f otherProjectFence) logSkipped(state *RecordingState, entries []SessionEntry) {
	if len(f.records) == 0 {
		return
	}
	skipped := 0
	for _, e := range entries {
		if f.place(e, Recorded) != Recorded {
			skipped++
		}
	}
	slog.Info("session_source_other_project_skipped", "session_id", state.SessionID, "agent_id", state.AgentID,
		"records_skipped", len(f.records), "entries_skipped", skipped, "entries_read", len(entries))
}
