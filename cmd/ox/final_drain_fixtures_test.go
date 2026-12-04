package main

import (
	"bytes"
	"os"
	"testing"

	"github.com/sageox/ox/internal/session/adapters"
	"github.com/stretchr/testify/require"
)

// Final-drain fixtures shared by tests in every test tier (no build
// constraint): the short tier builds the SessionEnd drain tests too.

// finalDrainAdapter is an incremental reader whose final drain returns fixed
// entries, as an agent's would after the last hook.
type finalDrainAdapter struct {
	testClaudeCodeAdapter
	entries []adapters.RawEntry
	offset  int64
	during  func() // runs while the drain reads, as the agent writing on
}

func (a *finalDrainAdapter) Name() string { return "generic" }

func (a *finalDrainAdapter) ReadFromOffset(string, int64) ([]adapters.RawEntry, int64, error) {
	if a.during != nil {
		a.during()
	}
	return a.entries, a.offset, nil
}

// rewriteDuring rewrites transcript in place on each of the drain's first n
// reads, with other content each time, and counts every read.
func rewriteDuring(t *testing.T, transcript string, n int, reads *int) func() {
	return func() {
		*reads++
		if *reads <= n {
			require.NoError(t, os.WriteFile(transcript, append(bytes.Repeat([]byte{byte('m' + *reads)}, 10+*reads), bytes.Repeat([]byte("a"), 400)...), 0o600))
		}
	}
}
