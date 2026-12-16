package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The idle continuation binds its start to the transcript the hook names only
// when that is the file the ended recording read. One file reached through a
// symlink is still that file. Failure prevented: a coworker whose ~/.claude is
// a symlink gets a continuation that repeats the turns the finalized recording
// already holds, because the byte boundary was dropped over path spelling.
func TestSameTranscript_OneFileSpelledTwoWays(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks needs extra privileges on Windows")
	}
	real := t.TempDir()
	transcript := filepath.Join(real, "conversation.jsonl")
	require.NoError(t, os.WriteFile(transcript, []byte("{}\n"), 0o644))
	link := filepath.Join(t.TempDir(), "projects")
	require.NoError(t, os.Symlink(real, link))
	other := filepath.Join(real, "other.jsonl")
	require.NoError(t, os.WriteFile(other, []byte("{}\n"), 0o644))

	assert.True(t, sameTranscript(transcript, transcript))
	assert.True(t, sameTranscript(filepath.Join(link, "conversation.jsonl"), transcript))
	assert.False(t, sameTranscript(transcript, other))
	assert.False(t, sameTranscript("", ""))
	assert.False(t, sameTranscript(transcript, ""))
	assert.False(t, sameTranscript(filepath.Join(real, "missing.jsonl"), transcript))
}
