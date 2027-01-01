package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/session/antigravitypaths"
	"github.com/sageox/ox/pkg/adapterprotocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCleanAntigravityUserContent(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "conductor envelope stripped",
			in:   "<USER_REQUEST>\n<system_instruction>\nConductor boilerplate\n</system_instruction>\n<system_instruction>\nArtifacts boilerplate\n</system_instruction>\n\nbuild it - support it\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nnow\n</ADDITIONAL_METADATA>",
			want: "build it - support it",
		},
		{
			name: "plain CLI prompt unchanged",
			in:   "Fix the failing test",
			want: "Fix the failing test",
		},
		{
			name: "literal tag mentioned mid-prompt preserved",
			in:   "Why does <USER_REQUEST>foo</USER_REQUEST> appear in the logs?",
			want: "Why does <USER_REQUEST>foo</USER_REQUEST> appear in the logs?",
		},
		{
			name: "quoted closing tag inside wrapped request preserved",
			in:   "<USER_REQUEST>\n<system_instruction>\nConductor\n</system_instruction>\n\nExplain `</USER_REQUEST>` and fix the failing test\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nnow\n</ADDITIONAL_METADATA>",
			want: "Explain `</USER_REQUEST>` and fix the failing test",
		},
		{
			name: "empty",
			in:   "   \n\t ",
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, cleanAntigravityUserContent(tt.in))
		})
	}
}

func TestMarshalToolArgs_DecodesJSONStrings(t *testing.T) {
	raw := map[string]any{
		"CommandLine":       `"ox agent prime"`,
		"WaitMsBeforeAsync": "5000",
		"Plain":             "not-json-string",
	}
	out := marshalToolArgs(raw)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &decoded))
	assert.Equal(t, "ox agent prime", decoded["CommandLine"])
	assert.Equal(t, float64(5000), decoded["WaitMsBeforeAsync"])
	assert.Equal(t, "not-json-string", decoded["Plain"])
}

func TestReadAntigravityFile_BothContentAndTools(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")
	lines := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T10:00:00Z","content":"hello"}` + "\n" +
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T10:00:01Z","model":"gemini-4-neon-xhigh","thinking":"hidden","content":"Running a tool now.","tool_calls":[{"name":"exit_plan_mode","args":{"summary":"\"done\""}}]}` + "\n" +
		`{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-08T10:00:02Z","content":"ok"}` + "\n" +
		`{"step_index":3,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","created_at":"2026-12-08T10:00:03Z","error":"API timeout"}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(lines), 0o600))

	entries, meta, err := readAntigravityFile(path)
	require.NoError(t, err)
	require.Equal(t, "gemini-4-neon-xhigh", meta.Model)

	require.Len(t, entries, 5)
	assert.Equal(t, "user", entries[0].Role)
	assert.Equal(t, "hello", entries[0].Content)

	assert.Equal(t, "assistant", entries[1].Role)
	assert.Equal(t, "Running a tool now.", entries[1].Content)
	assert.NotContains(t, entries[1].Content, "hidden")

	assert.Equal(t, "tool", entries[2].Role)
	assert.Equal(t, "exit_plan_mode", entries[2].ToolName)
	assert.Equal(t, "step-1-tool-0", entries[2].CallID)

	assert.Equal(t, "tool", entries[3].Role)
	assert.Equal(t, "exit_plan_mode", entries[3].ToolName)
	assert.Equal(t, "step-1-tool-0", entries[3].CallID)
	assert.Equal(t, "ok", entries[3].ToolOutput)
	assert.False(t, entries[3].IsError)

	assert.Equal(t, "system", entries[4].Role)
	assert.Equal(t, "API timeout", entries[4].Content)
}

func TestFindAntigravitySession_StrictWorkspaceOwnership(t *testing.T) {
	appDir := t.TempDir()
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", appDir)

	repoA := t.TempDir()
	repoB := t.TempDir()

	convA := "11111111-1111-4111-8111-111111111111"
	convB := "22222222-2222-4222-8222-222222222222"
	convSub := "33333333-3333-4333-8333-333333333333"

	writeTestTranscript(t, appDir, convA, `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T10:00:00Z","content":"repo A"}`+"\n")
	writeTestTranscript(t, appDir, convB, `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T10:05:00Z","content":"repo B"}`+"\n")
	writeTestTranscript(t, appDir, convSub, `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T10:06:00Z","content":"subagent"}`+"\n")

	seedSummaryDB(t, appDir, []summarySeed{
		{id: convA, workspaces: []string{"file://" + repoA}, modified: "2026-12-08 10:00:00+00:00"},
		{id: convB, workspaces: []string{"file://" + repoB}, modified: "2026-12-08 10:05:00+00:00"},
		{id: convSub, workspaces: []string{"file://" + repoA}, parentID: convA, depth: 1, modified: "2026-12-08 10:06:00+00:00"},
	})

	// Scan for repoA must return convA, ignoring newer convB (wrong repo) and convSub (subagent).
	got, err := findAntigravitySession(repoA, "", "", "")
	require.NoError(t, err)
	wantA, _ := antigravitypaths.TranscriptPath(appDir, convA)
	assert.Equal(t, wantA, got)

	// Explicit session ID lookup for convA in repoA succeeds.
	got, err = findAntigravitySession(repoA, "", "", convA)
	require.NoError(t, err)
	assert.Equal(t, wantA, got)

	// Explicit session ID lookup for convB against repoA MUST fail closed (VERIA-83).
	_, err = findAntigravitySession(repoA, "", "", convB)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "outside")

	// Explicit session ID with NO summary DB row yet must defer (errNoTranscript), never trust unverified ownership.
	convMissing := "55555555-5555-4555-8555-555555555555"
	writeTestTranscript(t, appDir, convMissing, `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T10:07:00Z","content":"pending"}`+"\n")
	_, err = findAntigravitySession(repoA, "", "", convMissing)
	assert.ErrorIs(t, err, errNoTranscript)

	// Live capture with an agentID that does not appear in any candidate must
	// defer (errNoTranscript) instead of attaching an unrelated sibling session.
	_, err = findAntigravitySession(repoA, "OxUNKN", "", "")
	assert.ErrorIs(t, err, errNoTranscript)

	// Future --since filters out older sessions.
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	_, err = findAntigravitySession(repoA, "", future, "")
	assert.ErrorIs(t, err, errNoTranscript)
}

func TestFindAntigravitySession_LargeRecordAndReadErrors(t *testing.T) {
	appDir := t.TempDir()
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", appDir)
	repoA := t.TempDir()

	// Oversized (>10 MiB) record before the agentID marker must not halt
	// discovery or metadata extraction.
	convHuge := "66666666-6666-4666-8666-666666666666"
	hugeContent := `{"step_index":0,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-08T10:00:00Z","content":"` + strings.Repeat("x", maxPrefixLineBytes+2048) + `"}` + "\n" +
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T10:00:01Z","model":"gemini-4-neon-xhigh","content":"Agent OxAfterHuge ready"}` + "\n"
	writeTestTranscript(t, appDir, convHuge, hugeContent)
	seedSummaryDB(t, appDir, []summarySeed{
		{id: convHuge, workspaces: []string{repoA}, modified: "2026-12-08 10:00:01+00:00"},
	})

	wantHuge, err := antigravitypaths.TranscriptPath(appDir, convHuge)
	require.NoError(t, err)

	got, err := findAntigravitySession(repoA, "OxAfterHuge", "", "")
	require.NoError(t, err)
	assert.Equal(t, wantHuge, got)

	// A marker copied inside an oversized (>10 MiB) tool dump must NOT match
	// session identity or hijack discovery away from the real owning session.
	// Explicitly set mtimes so convSpoof is strictly newer and inspected first.
	convSpoof := "88888888-8888-4888-8888-888888888888"
	spoofContent := `{"step_index":0,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-08T10:05:00Z","content":"` + strings.Repeat("x", maxPrefixLineBytes+2048) + `OxAfterHuge"}` + "\n"
	spoofPath := writeTestTranscript(t, appDir, convSpoof, spoofContent)
	now := time.Now()
	require.NoError(t, os.Chtimes(wantHuge, now.Add(-2*time.Minute), now.Add(-2*time.Minute)))
	require.NoError(t, os.Chtimes(spoofPath, now, now))
	seedSummaryDB(t, appDir, []summarySeed{
		{id: convSpoof, workspaces: []string{repoA}, modified: "2026-12-08 10:05:00+00:00"},
	})
	got, err = findAntigravitySession(repoA, "OxAfterHuge", "", "")
	require.NoError(t, err)
	assert.Equal(t, wantHuge, got, "marker inside oversized tool output must not hijack discovery")

	meta, err := extractAntigravityMetadata(wantHuge)
	require.NoError(t, err)
	assert.Equal(t, "gemini-4-neon-xhigh", meta.Model)

	// Needle spanning a 64 KiB chunk boundary must still match.
	boundaryFile := filepath.Join(t.TempDir(), "boundary.jsonl")
	needle := "OxBoundary1234"
	require.NoError(t, os.WriteFile(boundaryFile, []byte(strings.Repeat("a", 64*1024-4)+needle+"tail"), 0o600))
	matched, err := fileContains(boundaryFile, needle)
	require.NoError(t, err)
	assert.True(t, matched)

	t.Run("unreadable candidate propagates read error", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("chmod 000 does not deny read on Windows")
		}
		if os.Geteuid() == 0 {
			t.Skip("root bypasses chmod 000")
		}
		errAppDir := t.TempDir()
		t.Setenv("ANTIGRAVITY_APP_DATA_DIR", errAppDir)
		convUnreadable := "77777777-7777-4777-8777-777777777777"
		writeTestTranscript(t, errAppDir, convUnreadable, `{"step_index":0,"type":"USER_INPUT","content":"OxUnreadable"}`+"\n")
		unreadablePath, pathErr := antigravitypaths.TranscriptPath(errAppDir, convUnreadable)
		require.NoError(t, pathErr)
		require.NoError(t, os.Chmod(unreadablePath, 0o000))
		t.Cleanup(func() { _ = os.Chmod(unreadablePath, 0o600) })
		seedSummaryDB(t, errAppDir, []summarySeed{
			{id: convUnreadable, workspaces: []string{repoA}, modified: "2026-12-08 10:00:02+00:00"},
		})

		_, err = findAntigravitySession(repoA, "OxUnreadable", "", "")
		require.Error(t, err)
		assert.False(t, errors.Is(err, errNoTranscript), "read errors must propagate rather than masquerading as errNoTranscript")
	})
}

func TestHandleImportAndCapturePrior(t *testing.T) {
	appDir := t.TempDir()
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", appDir)
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
	repo := t.TempDir()
	convID := "44444444-4444-4444-8444-444444444444"

	fixtureBytes, err := os.ReadFile(fixtureTranscript)
	require.NoError(t, err)
	writeTestTranscript(t, appDir, convID, string(fixtureBytes))
	seedSummaryDB(t, appDir, []summarySeed{
		{id: convID, workspaces: []string{"file://" + repo}, modified: "2026-12-08 16:16:00+00:00"},
	})

	imp, err := handleImportSession(adapterprotocol.ImportSessionParams{
		SessionID: convID,
		RepoRoot:  repo,
	})
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(imp.Entries), 8)
	assert.Equal(t, "gemini-4-neon-xhigh", imp.Metadata.Model)

	// capture-prior MUST require an explicit or env conversation ID (never guess by recency).
	_, err = handleCapturePrior(adapterprotocol.CapturePriorParams{RepoRoot: repo})
	require.Error(t, err)

	capRes, err := handleCapturePrior(adapterprotocol.CapturePriorParams{
		RepoRoot:  repo,
		SessionID: convID,
	})
	require.NoError(t, err)
	assert.Equal(t, adapterName, capRes.AgentType)
	assert.Equal(t, convID, capRes.SessionID)
	assert.GreaterOrEqual(t, len(capRes.Entries), 8)

	// Whitespace-padded ANTIGRAVITY_CONVERSATION_ID env fallback must be
	// trimmed before UUID validation and lookup.
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "  "+convID+"\n")
	envCapRes, err := handleCapturePrior(adapterprotocol.CapturePriorParams{RepoRoot: repo})
	require.NoError(t, err)
	assert.Equal(t, convID, envCapRes.SessionID)
	assert.GreaterOrEqual(t, len(envCapRes.Entries), 8)
}

func TestReadAntigravityFile_ThinkingOnlyIsValidEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	line := `{"step_index":0,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T10:00:00Z","model":"gemini-4-neon-xhigh","thinking":"internal reasoning only"}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(line), 0o600))

	entries, meta, err := readAntigravityFile(path)
	require.NoError(t, err)
	assert.Empty(t, entries)
	assert.Equal(t, "gemini-4-neon-xhigh", meta.Model)
}

func TestReadAntigravityPage_BoundsAndByteOffsets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	l1 := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T10:00:00Z","content":"` + strings.Repeat("a", 200) + `"}` + "\n"
	l2 := `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T10:00:01Z","content":"` + strings.Repeat("b", 200) + `"}` + "\n"
	l3 := `{"step_index":2,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T10:00:02Z","content":"` + strings.Repeat("c", 200) + `"}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(l1+l2+l3), 0o600))

	// Limit large enough for 1 record + framing, forcing multi-page drain.
	var all []adapterprotocol.RawEntry
	var offset int64
	pages := 0
	for offset < int64(len(l1+l2+l3)) {
		entries, next, err := readAntigravityPage(path, offset, 450)
		require.NoError(t, err)
		require.Greater(t, next, offset)
		all = append(all, entries...)
		offset = next
		pages++
	}
	assert.GreaterOrEqual(t, pages, 2)
	require.Len(t, all, 3)
	require.NotNil(t, all[0].Start)
	assert.Equal(t, int64(0), *all[0].Start)
	assert.Equal(t, int64(len(l1)), all[0].End)
	require.NotNil(t, all[1].Start)
	assert.Equal(t, int64(len(l1)), *all[1].Start)
	assert.Equal(t, int64(len(l1)+len(l2)), all[1].End)
	require.NotNil(t, all[2].Start)
	assert.Equal(t, int64(len(l1)+len(l2)), *all[2].Start)
	assert.Equal(t, int64(len(l1)+len(l2)+len(l3)), all[2].End)
}

func TestSeedPendingToolsBeforeOffset_SurvivesOversizedRecord(t *testing.T) {
	t.Parallel()
	opaqueResult := `{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-08T10:00:02Z","content":"opaque-secret-value"}` + "\n"
	benignResult := `{"step_index":4,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-08T10:00:04Z","content":"package ok"}` + "\n"
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	planner := `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T10:00:01Z","tool_calls":[{"name":"run_command","args":{"CommandLine":"\"cat huge\""}},{"name":"read_file","args":{"Path":"\"a.go\""}}]}` + "\n"
	// >10 MiB GENERIC result for tool 0.
	hugeGeneric := `{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-08T10:00:02Z","content":"` + strings.Repeat("x", maxPrefixLineBytes+2048) + `"}` + "\n"
	secondGeneric := `{"step_index":3,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-08T10:00:03Z","content":"package main"}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(planner+hugeGeneric+secondGeneric), 0o600))

	t.Run("resume after an oversized tool result", func(t *testing.T) {
		t.Parallel()
		resumeOffset := int64(len(planner) + len(hugeGeneric))
		entries, _, err := readAntigravityFromOffset(path, resumeOffset)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		assert.Equal(t, "step-1-tool-1", entries[0].CallID)
		assert.Equal(t, "read_file", entries[0].ToolName)
		assert.Equal(t, "package main", entries[0].ToolOutput)

		// Forward full read past the same >10 MiB GENERIC record must also keep
		// step 3 paired to step-1-tool-1 (not shifted onto step-1-tool-0).
		fullEntries, _, err := readAntigravityFile(path)
		require.NoError(t, err)
		require.Len(t, fullEntries, 3)
		assert.Equal(t, "step-1-tool-1", fullEntries[2].CallID)
		assert.Equal(t, "read_file", fullEntries[2].ToolName)
		assert.Equal(t, "package main", fullEntries[2].ToolOutput)

		// Incremental read starting right at the oversized GENERIC record must also
		// skip it and still pair step 3 with step-1-tool-1.
		incEntries, _, err := readAntigravityFromOffset(path, int64(len(planner)))
		require.NoError(t, err)
		require.Len(t, incEntries, 1)
		assert.Equal(t, "step-1-tool-1", incEntries[0].CallID)
		assert.Equal(t, "read_file", incEntries[0].ToolName)
	})
	t.Run("system message between", func(t *testing.T) {
		t.Parallel()
		// An intervening SYSTEM_MESSAGE between an oversized GENERIC and the next
		// GENERIC must not clear the pending resync flag.
		sysMsg := `{"step_index":3,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-08T10:00:02Z","content":"checkpoint"}` + "\n"
		thirdGeneric := `{"step_index":4,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-08T10:00:03Z","content":"package main"}` + "\n"
		pathWithIntervening := filepath.Join(t.TempDir(), "transcript_intervening.jsonl")
		require.NoError(t, os.WriteFile(pathWithIntervening, []byte(planner+hugeGeneric+sysMsg+thirdGeneric), 0o600))
		interveningEntries, _, err := readAntigravityFile(pathWithIntervening)
		require.NoError(t, err)
		require.Len(t, interveningEntries, 4)
		assert.Equal(t, "step-1-tool-1", interveningEntries[3].CallID)
		assert.Equal(t, "read_file", interveningEntries[3].ToolName)
	})
	t.Run("type in the middle of the record", func(t *testing.T) {
		t.Parallel()
		// Oversized SYSTEM_MESSAGE whose "type" field sits in the middle of an
		// >10 MiB record (far from both start and end) must still be recognized as
		// non-tool and preserve pending tool calls.
		half := strings.Repeat("y", maxPrefixLineBytes/2+2048)
		hugeSysMiddle := `{"pad1":"` + half + `","type" : "SYSTEM_MESSAGE","pad2":"` + half + `"}` + "\n"
		pathSysMiddle := filepath.Join(t.TempDir(), "transcript_sys_middle.jsonl")
		require.NoError(t, os.WriteFile(pathSysMiddle, []byte(planner+hugeSysMiddle+secondGeneric), 0o600))
		sysMiddleEntries, _, err := readAntigravityFile(pathSysMiddle)
		require.NoError(t, err)
		require.Len(t, sysMiddleEntries, 3)
		assert.Equal(t, "step-1-tool-0", sysMiddleEntries[2].CallID)
		assert.Equal(t, "run_command", sysMiddleEntries[2].ToolName)
	})
	t.Run("unrecognized oversized record", func(t *testing.T) {
		t.Parallel()
		// Oversized record with an unfamiliar/unrecognized type must suppress
		// unverified tool output fail-closed until the next verified
		// PLANNER_RESPONSE while preserving readable turns on both sides.
		userBefore := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T10:00:00Z","content":"before oversized"}` + "\n"
		hugeUnknown := `{"blob":"` + strings.Repeat("z", maxPrefixLineBytes+2048) + `"}` + "\n"
		opaqueAfterUnknown := `{"step_index":3,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-08T10:00:02Z","content":"secret-after-unknown"}` + "\n"
		replyAfter := `{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T10:00:03Z","content":"after oversized"}` + "\n"
		pathUnknown := filepath.Join(t.TempDir(), "transcript_unknown_oversized.jsonl")
		require.NoError(t, os.WriteFile(pathUnknown, []byte(userBefore+planner+hugeUnknown+opaqueAfterUnknown+replyAfter), 0o600))
		unkEntries, _, err := readAntigravityPage(pathUnknown, 0, defaultReadPageLimit)
		require.NoError(t, err)
		require.Len(t, unkEntries, 5) // userBefore + 2 tool_uses + redacted GENERIC + replyAfter
		assert.Equal(t, "before oversized", unkEntries[0].Content)
		assert.Equal(t, unverifiedToolOutputRedaction, unkEntries[3].ToolOutput)
		assert.NotContains(t, unkEntries[3].ToolOutput, "secret-after-unknown")
		assert.Equal(t, "after oversized", unkEntries[4].Content)
	})
	t.Run("oversized planner", func(t *testing.T) {
		t.Parallel()
		// Oversized PLANNER_RESPONSE skipped by TailJSONL must suppress subsequent
		// GENERIC output fail-closed until the next normal PLANNER_RESPONSE arrives.
		hugePlanner := `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T10:00:01Z","content":"` + strings.Repeat("p", maxPrefixLineBytes+2048) + `"}` + "\n"
		normalPlanner := `{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T10:00:03Z","tool_calls":[{"name":"read_file","args":{"Path":"\"ok.go\""}}]}` + "\n"
		pathHugePlanner := filepath.Join(t.TempDir(), "transcript_huge_planner.jsonl")
		require.NoError(t, os.WriteFile(pathHugePlanner, []byte(hugePlanner+opaqueResult+normalPlanner+benignResult), 0o600))
		hpEntries, _, err := readAntigravityFile(pathHugePlanner)
		require.NoError(t, err)
		require.Len(t, hpEntries, 3)
		assert.Equal(t, unverifiedToolOutputRedaction, hpEntries[0].ToolOutput)
		assert.NotContains(t, hpEntries[0].ToolOutput, "opaque-secret-value")
		assert.Equal(t, "package ok", hpEntries[2].ToolOutput, "benign output must resume after next normal planner")
	})
	t.Run("exact limit", func(t *testing.T) {
		t.Parallel()
		// Exact 10 MiB boundary parity (including terminating newline):
		// bodyLen == maxPrefixLineBytes-1 (+'\n' == maxPrefixLineBytes) is accepted
		// by BOTH forward and backward readers; bodyLen == maxPrefixLineBytes
		// (+'\n' == maxPrefixLineBytes+1) is rejected as oversized by BOTH.
		makePlannerOfBodyLen := func(bodyLen int) string {
			prefix := `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T10:00:01Z","tool_calls":[{"name":"read_file","args":{"Path":"\"b.go\""}}],"content":"`
			suffix := `"}`
			padLen := bodyLen - len(prefix) - len(suffix)
			require.Greater(t, padLen, 0)
			return prefix + strings.Repeat("m", padLen) + suffix + "\n"
		}
		acceptedPlanner := makePlannerOfBodyLen(maxPrefixLineBytes - 1)
		pathAccepted := filepath.Join(t.TempDir(), "transcript_exact_accepted.jsonl")
		require.NoError(t, os.WriteFile(pathAccepted, []byte(acceptedPlanner+benignResult), 0o600))
		pendingAcc, unverifiedAcc, err := seedPendingToolsBeforeOffset(pathAccepted, int64(len(acceptedPlanner)))
		require.NoError(t, err)
		assert.False(t, unverifiedAcc)
		require.Len(t, pendingAcc, 1)
		assert.Equal(t, "step-1-tool-0", pendingAcc[0].callID)
		accEntries, _, err := readAntigravityFile(pathAccepted)
		require.NoError(t, err)
		require.Len(t, accEntries, 3) // assistant + tool_use + tool_result

		rejectedPlanner := makePlannerOfBodyLen(maxPrefixLineBytes)
		pathRejected := filepath.Join(t.TempDir(), "transcript_exact_rejected.jsonl")
		require.NoError(t, os.WriteFile(pathRejected, []byte(rejectedPlanner+opaqueResult), 0o600))
		pendingRej, unverifiedRej, err := seedPendingToolsBeforeOffset(pathRejected, int64(len(rejectedPlanner)))
		require.NoError(t, err)
		assert.True(t, unverifiedRej, "planner with bodyLen == maxPrefixLineBytes (+newline > 10 MiB) must be treated as oversized by backward scan too")
		assert.Empty(t, pendingRej)
		rejEntries, _, err := readAntigravityFile(pathRejected)
		require.NoError(t, err)
		require.Len(t, rejEntries, 1)
		assert.Equal(t, unverifiedToolOutputRedaction, rejEntries[0].ToolOutput)
	})
	t.Run("nested type is not the record type", func(t *testing.T) {
		t.Parallel()
		// Nested "type":"SYSTEM_MESSAGE" inside an oversized PLANNER_RESPONSE must
		// NOT spoof top-level type; the oversized planner must still suppress the
		// following GENERIC output fail-closed.
		nestedSpoofPlanner := `{"step_index":1,"nested":{"type":"SYSTEM_MESSAGE"},"pad":"` + strings.Repeat("n", maxPrefixLineBytes+2048) + `","type":"PLANNER_RESPONSE"}` + "\n"
		pathNestedSpoof := filepath.Join(t.TempDir(), "transcript_nested_spoof.jsonl")
		require.NoError(t, os.WriteFile(pathNestedSpoof, []byte(planner+nestedSpoofPlanner+opaqueResult), 0o600))
		spoofEntries, _, err := readAntigravityFile(pathNestedSpoof)
		require.NoError(t, err)
		require.Len(t, spoofEntries, 3) // 2 tool_uses from earlier planner + suppressed GENERIC
		assert.Equal(t, unverifiedToolOutputRedaction, spoofEntries[2].ToolOutput)
	})
	t.Run("malformed tool result", func(t *testing.T) {
		t.Parallel()
		// A malformed GENERIC record (numeric content) is rejected by the forward
		// parser and must also NOT consume a pending tool call on backward seed.
		badGeneric := `{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-08T10:00:02Z","content":12345}` + "\n"
		validGeneric := `{"step_index":3,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-08T10:00:03Z","content":"ok"}` + "\n"
		pathBadGen := filepath.Join(t.TempDir(), "transcript_bad_generic.jsonl")
		require.NoError(t, os.WriteFile(pathBadGen, []byte(planner+badGeneric+validGeneric), 0o600))
		fullBadEntries, _, err := readAntigravityFile(pathBadGen)
		require.NoError(t, err)
		require.Len(t, fullBadEntries, 3)
		resumedBadEntries, _, err := readAntigravityFromOffset(pathBadGen, int64(len(planner)+len(badGeneric)))
		require.NoError(t, err)
		require.Len(t, resumedBadEntries, 1)
		assert.Equal(t, fullBadEntries[2].CallID, resumedBadEntries[0].CallID, "forward and backward passes must ignore malformed GENERIC consistently")
	})
}

func TestReadAntigravityPage_ReportsUnrecognizedFormat(t *testing.T) {
	t.Parallel()
	t.Run("unfamiliar record", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "unknown.jsonl")
		require.NoError(t, os.WriteFile(path, []byte(`{"step_index":0,"type":"FUTURE_UNKNOWN_EVENT","content":"hello"}`+"\n"), 0o600))
		_, _, err := readAntigravityPage(path, 0, defaultReadPageLimit)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "parser may not match")
	})
	t.Run("oversized unfamiliar record", func(t *testing.T) {
		t.Parallel()
		// Oversized-only page of unfamiliar record types must also return a format
		// error rather than empty success.
		hugeUnfamiliarPath := filepath.Join(t.TempDir(), "huge_unknown.jsonl")
		require.NoError(t, os.WriteFile(hugeUnfamiliarPath, []byte(`{"step_index":0,"type":"FUTURE_UNKNOWN_EVENT","content":"`+strings.Repeat("q", maxPrefixLineBytes+2048)+`"}`+"\n"), 0o600))
		_, _, err := readAntigravityPage(hugeUnfamiliarPath, 0, defaultReadPageLimit)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "parser may not match")
	})
	t.Run("oversized recognized record", func(t *testing.T) {
		t.Parallel()
		// Oversized-only page of a recognized Antigravity record type remains valid empty.
		hugeRecognizedPath := filepath.Join(t.TempDir(), "huge_generic.jsonl")
		require.NoError(t, os.WriteFile(hugeRecognizedPath, []byte(`{"step_index":0,"type":"GENERIC","content":"`+strings.Repeat("q", maxPrefixLineBytes+2048)+`"}`+"\n"), 0o600))
		recEntries, recOffset, err := readAntigravityPage(hugeRecognizedPath, 0, defaultReadPageLimit)
		require.NoError(t, err)
		assert.Empty(t, recEntries)
		assert.Greater(t, recOffset, int64(0))
	})
	t.Run("escaped type key", func(t *testing.T) {
		t.Parallel()
		// Unicode-escaped top-level key ("t\u0079pe") on an oversized recognized
		// record must decode identically to literal "type".
		hugeEscapedPath := filepath.Join(t.TempDir(), "huge_escaped.jsonl")
		require.NoError(t, os.WriteFile(hugeEscapedPath, []byte(`{"step_index":0,"t\u0079pe":"SYSTEM_MESSAGE","content":"`+strings.Repeat("q", maxPrefixLineBytes+2048)+`"}`+"\n"), 0o600))
		escEntries, escOffset, err := readAntigravityPage(hugeEscapedPath, 0, defaultReadPageLimit)
		require.NoError(t, err)
		assert.Empty(t, escEntries)
		assert.Greater(t, escOffset, int64(0))
	})
	t.Run("truncated oversized record", func(t *testing.T) {
		t.Parallel()
		// Truncated/malformed oversized record missing its closing brace must NOT
		// be treated as recognized even if "type" appeared early.
		hugeTruncatedPath := filepath.Join(t.TempDir(), "huge_truncated.jsonl")
		require.NoError(t, os.WriteFile(hugeTruncatedPath, []byte(`{"step_index":0,"type":"GENERIC","content":"`+strings.Repeat("q", maxPrefixLineBytes+2048)+`"`+"\n"), 0o600))
		_, _, err := readAntigravityPage(hugeTruncatedPath, 0, defaultReadPageLimit)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "parser may not match")
	})
	t.Run("duplicate type keys", func(t *testing.T) {
		t.Parallel()
		// Duplicate top-level "type" keys on an oversized record must be treated as
		// ambiguous/unrecognized.
		hugeDupPath := filepath.Join(t.TempDir(), "huge_dup.jsonl")
		require.NoError(t, os.WriteFile(hugeDupPath, []byte(`{"type":"SYSTEM_MESSAGE","content":"`+strings.Repeat("q", maxPrefixLineBytes+2048)+`","type":"PLANNER_RESPONSE"}`+"\n"), 0o600))
		_, _, err := readAntigravityPage(hugeDupPath, 0, defaultReadPageLimit)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "parser may not match")
	})
	t.Run("thinking only", func(t *testing.T) {
		t.Parallel()
		// Recognized thinking-only PLANNER_RESPONSE remains valid empty on paged reads too.
		thinkPath := filepath.Join(t.TempDir(), "thinking.jsonl")
		require.NoError(t, os.WriteFile(thinkPath, []byte(`{"step_index":0,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T10:00:00Z","thinking":"internal"}`+"\n"), 0o600))
		entries, newOffset, err := readAntigravityPage(thinkPath, 0, defaultReadPageLimit)
		require.NoError(t, err)
		assert.Empty(t, entries)
		assert.Greater(t, newOffset, int64(0))
	})
}

func TestAntigravityRunCommand_WholeOutputRedactedByRawWriter(t *testing.T) {
	dir := t.TempDir()
	transcript := filepath.Join(dir, "transcript.jsonl")
	lines := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T10:00:00Z","content":"fetch db password"}` + "\n" +
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T10:00:01Z","tool_calls":[{"name":"run_command","args":{"CommandLine":"\"op item get prod-db --fields password\""}}]}` + "\n" +
		`{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-08T10:00:02Z","content":"super-opaque-unprefixed-password-value"}` + "\n"
	require.NoError(t, os.WriteFile(transcript, []byte(lines), 0o600))

	protoEntries, _, err := readAntigravityFile(transcript)
	require.NoError(t, err)

	rawEntries := make([]adapters.RawEntry, len(protoEntries))
	for i, e := range protoEntries {
		rawEntries[i] = adapters.RawEntry{
			Timestamp:  parseAgyTime(e.Timestamp),
			Role:       e.Role,
			Content:    e.Content,
			ToolName:   e.ToolName,
			ToolInput:  e.ToolInput,
			ToolOutput: e.ToolOutput,
			CallID:     e.CallID,
			IsError:    e.IsError,
		}
	}
	converted := session.ConvertRawEntries(rawEntries)

	rawOut := filepath.Join(dir, "raw.jsonl")
	rw, err := session.NewRawSnapshotWriter(rawOut, "")
	require.NoError(t, err)
	for i := range converted {
		require.NoError(t, rw.WriteEntry(&converted[i]))
	}
	require.NoError(t, rw.CloseAndSync())

	data, err := os.ReadFile(rawOut)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "super-opaque-unprefixed-password-value")
	assert.Contains(t, string(data), "[REDACTED:credential-output:op-item-get]")

	// Across a recording boundary: when recording starts AFTER the op item get
	// PLANNER_RESPONSE and only reads the GENERIC result via readAntigravityFromOffset,
	// the opaque credential output MUST still be redacted using the seeded call
	// classification without copying the pre-recording command into the transcript.
	step0 := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T10:00:00Z","content":"fetch db password"}` + "\n"
	step1 := `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T10:00:01Z","tool_calls":[{"name":"run_command","args":{"CommandLine":"\"op item get prod-db --fields password\""}}]}` + "\n"
	boundaryOffset := int64(len(step0) + len(step1))
	incEntries, _, err := readAntigravityFromOffset(transcript, boundaryOffset)
	require.NoError(t, err)
	require.Len(t, incEntries, 1)
	assert.Equal(t, "step-1-tool-0", incEntries[0].CallID)
	assert.Equal(t, "[REDACTED:credential-output:op-item-get]", incEntries[0].ToolOutput)
	assert.Empty(t, incEntries[0].ToolInput, "pre-recording command must not be copied into the recorded transcript")
}

type summarySeed struct {
	id         string
	workspaces []string
	parentID   string
	depth      int
	modified   string
}

func writeTestTranscript(t *testing.T, appDir, convID, content string) string {
	t.Helper()
	p, err := antigravitypaths.TranscriptPath(appDir, convID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	return p
}

func seedSummaryDB(t *testing.T, appDir string, rows []summarySeed) {
	t.Helper()
	db, err := sql.Open("sqlite", antigravitypaths.SummaryDBPath(appDir))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS conversation_summaries (
			conversation_id text PRIMARY KEY,
			title text NOT NULL DEFAULT "",
			workspace_uris text NOT NULL,
			status text NOT NULL DEFAULT "CASCADE_RUN_STATUS_IDLE",
			parent_conversation_id text NOT NULL DEFAULT "",
			nesting_depth integer NOT NULL DEFAULT 0,
			last_modified_time datetime NOT NULL
		)
	`)
	require.NoError(t, err)

	for _, r := range rows {
		wsJSON, err := json.Marshal(r.workspaces)
		require.NoError(t, err)
		_, err = db.Exec(`
			INSERT INTO conversation_summaries
			(conversation_id, workspace_uris, parent_conversation_id, nesting_depth, last_modified_time)
			VALUES (?, ?, ?, ?, ?)
		`, r.id, string(wsJSON), r.parentID, r.depth, r.modified)
		require.NoError(t, err)
	}
}

// Failure prevented: a quote or backslash next to a read-buffer boundary ends a
// long string early or late, and the record's real type is missed or spoofed.
func TestScanTopLevelRecordType_LongStringsAcrossBufferBoundaries(t *testing.T) {
	t.Parallel()
	const buffer = 64 * 1024
	const start = `{"content":"`
	for name, tail := range map[string]string{
		"plain":             `z`,
		"escaped quote":     `\",\"type\":\"GENERIC`,
		"escaped backslash": `z\\`,
		"both":              `\\\"`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "record.json")
			for pad := buffer - len(start) - len(tail) - 2; pad <= buffer-len(start)+2; pad++ {
				record := start + strings.Repeat("x", pad) + tail + `","type":"SYSTEM_MESSAGE"}`
				require.True(t, json.Valid([]byte(record)))
				require.NoError(t, os.WriteFile(path, []byte(record), 0o600))
				f, err := os.Open(path)
				require.NoError(t, err)
				got := scanTopLevelRecordType(f, 0, int64(len(record)))
				require.NoError(t, f.Close())
				require.Equal(t, "SYSTEM_MESSAGE", got, "pad %d", pad)
			}
		})
	}
}
