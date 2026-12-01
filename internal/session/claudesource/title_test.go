package claudesource

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func titleRecord(title string) string {
	return `{"type":"ai-title","aiTitle":"` + title + `","sessionId":"s1"}` + "\n"
}

const turnRecord = `{"type":"user","timestamp":"2026-11-30T20:41:07Z","message":{"role":"user","content":"hi"}}` + "\n"

// imageRecord is a record far longer than any title record, as a pasted
// screenshot is.
func imageRecord(size int) string {
	return `{"type":"user","message":{"content":[{"type":"image","source":{"data":"` + strings.Repeat("A", size) + `"}}]}}` + "\n"
}

func TestLastTitleFindsTheNewestTitleBeforeTheBoundary(t *testing.T) {
	t.Parallel()
	// padding puts a title record across a scan-step boundary
	padding := strings.Repeat(turnRecord, (titleScanChunk/len(turnRecord))+3)
	tests := []struct {
		name   string
		before string // the transcript up to the boundary
		after  string // written after the boundary: never read
		want   string
	}{
		{name: "the newest of several", before: titleRecord("First") + turnRecord + titleRecord("Second") + turnRecord, want: "Second"},
		{name: "a repeat counts once", before: titleRecord("Same") + turnRecord + titleRecord("Same"), want: "Same"},
		{name: "the first record", before: titleRecord("Only"), want: "Only"},
		{name: "trimmed, never collapsed", before: titleRecord(`  Fix   login\nredirect `), want: "Fix   login\nredirect"},
		{name: "a blank title leaves the one before", before: titleRecord("Kept") + titleRecord("   "), want: "Kept"},
		{name: "an overlong title leaves the one before", before: titleRecord("Kept") + titleRecord(strings.Repeat("x", 9<<10)), want: "Kept"},
		{name: "across a scan step", before: turnRecord + titleRecord("Early") + padding, want: "Early"},
		{name: "past an image record", before: titleRecord("Before image") + imageRecord(3*titleScanChunk) + turnRecord, want: "Before image"},
		{name: "a title after the boundary is not read", before: titleRecord("Before"), after: titleRecord("After"), want: "Before"},
		{name: "no title", before: turnRecord + turnRecord, want: ""},
		{name: "nothing before the boundary", before: "", after: titleRecord("After"), want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			require.NoError(t, os.WriteFile(path, []byte(tt.before+tt.after), 0o600))
			got, err := LastTitle(path, int64(len(tt.before)))
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

// A boundary inside a record still being written does not count that record:
// it ends after the boundary.
func TestLastTitleIgnoresARecordCutByTheBoundary(t *testing.T) {
	t.Parallel()
	content := titleRecord("Complete") + titleRecord("Still being written")
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	got, err := LastTitle(path, int64(len(content)-1))
	require.NoError(t, err)
	require.Equal(t, "Complete", got)
}
