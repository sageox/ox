package claudesource

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// Claude Code appends a conversation resumed in another folder to the
// transcript it began in, every record stamped with the folder it ran in: the
// turns before the recording began stood elsewhere. ValidateStartedAt judges
// only the records stamped after the recording began, and still refuses a
// recording whose turns stood outside the repo before any stood in it.
//
// Failure prevented: a conversation begun outside a repo and resumed inside a
// SageOx repo was refused whole as "cwd outside repo", so nothing it did in
// the repo reached the Ledger.
func TestValidateStartedAtJudgesOnlyWhatTheRecordingCanCapture(t *testing.T) {
	resolved := func(t *testing.T) string {
		t.Helper()
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return dir
	}
	repo, folder, otherRepo := resolved(t), resolved(t), resolved(t)
	if out, err := exec.Command("git", "init", "-q", otherRepo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	const id = "5e1f2a3b-4c5d-4e6f-8a9b-0c1d2e3f4a5b"
	started := time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC)
	before, after := started.Add(-time.Minute), started.Add(time.Second)
	turn := func(cwd string, at time.Time) string {
		return fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q,\"timestamp\":%q}\n", id, cwd, at.Format(time.RFC3339Nano))
	}
	untimed := fmt.Sprintf("{\"type\":\"ai-title\",\"aiTitle\":\"Pick a repo\",\"sessionId\":%q}\n", id)
	earlier := turn(folder, before) + untimed + turn(folder, before.Add(time.Second))
	resumed := turn(repo, after) + turn(repo, after.Add(time.Second))

	for _, tc := range []struct {
		name      string
		body      string
		startedAt time.Time
		start     int   // where the recording begins
		want      error // nil: accepted; errAny: refused, neither untrusted nor uncheckable
	}{
		{name: "resumed here from a folder that is no repository", body: earlier + resumed, startedAt: started, start: len(earlier)},
		{name: "resumed here from another repository", body: turn(otherRepo, before) + resumed, startedAt: started, start: len(turn(otherRepo, before))},
		{name: "nothing written since the recording began", body: earlier, startedAt: started, start: len(earlier)},
		{name: "the recording began before those turns", body: earlier + resumed, startedAt: before.Add(-time.Hour), want: ErrUntrustedSource},
		{name: "no start time judges the whole transcript", body: earlier + resumed, want: ErrUntrustedSource},
		// once the session stood in the repo, a later cd elsewhere is its own turn
		{name: "a turn in a folder that is no repository, after one in the repo", body: earlier + turn(repo, after) + turn(folder, after.Add(time.Second)),
			startedAt: started, start: len(earlier)},
		{name: "a turn since the start in another repository", body: earlier + turn(otherRepo, after), startedAt: started, start: len(earlier), want: ErrUntrustedSource},
		// a record written after the start is judged, whatever time it carries
		{name: "a record written since the start, stamped before it", body: earlier + fmt.Sprintf("{\"type\":\"system\",\"sessionId\":%q,\"timestamp\":%q}\n", id, after.Format(time.RFC3339Nano)) + turn(folder, before),
			startedAt: started, start: len(earlier), want: ErrUntrustedSource},
		// untimed bookkeeping before the first stamped record predates nothing
		{name: "a transcript begun at the top keeps the whole-file check", body: untimed + fmt.Sprintf("{\"type\":\"system\",\"timestamp\":%q}\n", after.Format(time.RFC3339Nano)),
			startedAt: started, want: errAny},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), id+".jsonl")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			start, err := RecordingStart(path, tc.startedAt)
			if err != nil || start != int64(tc.start) {
				t.Fatalf("RecordingStart = %d, %v; want %d", start, err, tc.start)
			}
			err = ValidateStartedAt(path, repo, id, tc.startedAt)
			switch tc.want {
			case nil:
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
			case errAny:
				if err == nil || errors.Is(err, ErrUntrustedSource) || errors.Is(err, ErrUncheckable) {
					t.Fatalf("want a plain refusal, got %v", err)
				}
			default:
				if !errors.Is(err, tc.want) {
					t.Fatalf("want %v, got %v", tc.want, err)
				}
			}
		})
	}
}

// A record still being written is not complete: the start is never placed
// past it, so its bytes are judged once they land. A transcript that cannot
// be read says so, as Validate does, rather than place a start.
func TestRecordingStartStopsAtWhatItCannotRead(t *testing.T) {
	started := time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC)
	complete := fmt.Sprintf("{\"type\":\"user\",\"timestamp\":%q}\n", started.Add(-time.Minute).Format(time.RFC3339Nano))
	partial := filepath.Join(t.TempDir(), "partial.jsonl")
	if err := os.WriteFile(partial, []byte(complete+`{"type":"user","timestamp":"`), 0o600); err != nil {
		t.Fatal(err)
	}
	if start, err := RecordingStart(partial, started); err != nil || start != int64(len(complete)) {
		t.Fatalf("RecordingStart with a record still being written = %d, %v; want %d", start, err, len(complete))
	}

	gone := filepath.Join(t.TempDir(), "gone.jsonl")
	if err := ValidateStartedAt(gone, t.TempDir(), "", started); !errors.Is(err, ErrSourceGone) {
		t.Fatalf("a missing transcript: want ErrSourceGone, got %v", err)
	}
	// a directory where the transcript should be: opened, but never read
	if _, err := RecordingStart(t.TempDir(), started); err == nil {
		t.Fatal("a transcript that cannot be read placed a start")
	}
	if err := ValidateStartedAt(t.TempDir(), t.TempDir(), "", started); err == nil || errors.Is(err, ErrSourceGone) {
		t.Fatalf("a transcript that cannot be read: want an error other than gone, got %v", err)
	}
}
