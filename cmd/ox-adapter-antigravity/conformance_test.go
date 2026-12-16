package main

import (
	"os"
	"strings"
	"testing"

	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/sageox/ox/pkg/adaptertest"
)

const fixtureTranscript = "testdata/transcript.jsonl"

func TestConformance_RealTranscript(t *testing.T) {
	adaptertest.Run(t, adaptertest.Suite{
		Adapter:    "antigravity",
		Provenance: "captured from Antigravity CLI 1.5.22 (Conductor ACP, gemini-4-neon-xhigh), ~/.gemini/antigravity-cli/brain, 2026-12-08, paths and text anonymized",

		ReadAll: func() ([]adapterprotocol.RawEntry, error) {
			entries, _, err := readAntigravityFile(fixtureTranscript)
			return entries, err
		},

		ReadFrom: func(offset int64) ([]adapterprotocol.RawEntry, int64, error) {
			return readAntigravityFromOffset(fixtureTranscript, offset)
		},

		EndOffset: func() (int64, error) {
			info, err := os.Stat(fixtureTranscript)
			if err != nil {
				return 0, err
			}
			return info.Size(), nil
		},

		ResumePoints: func() ([]int64, error) {
			return []int64{
				lineOffset(t, fixtureTranscript, 1), // skips first user prompt
				lineOffset(t, fixtureTranscript, 2), // lands mid-batch between PLANNER_RESPONSE and its GENERIC results
				lineOffset(t, fixtureTranscript, 3), // lands mid-batch between GENERIC #1 and GENERIC #2
				lineOffset(t, fixtureTranscript, 6), // lands right before second user turn
			}, nil
		},

		Want: adaptertest.Want{
			MinEntries:     8,
			UserTurns:      2,
			AssistantTurns: 2,
			ToolCalls:      2,
			ToolResults:    2,
			PairedResults:  2,
			ErroredResults: 1,
		},
	})
}

func lineOffset(t *testing.T, path string, n int) int64 {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	lines := strings.SplitAfter(string(data), "\n")
	var offset int64
	for i := 0; i < n && i < len(lines); i++ {
		offset += int64(len(lines[i]))
	}
	return offset
}
