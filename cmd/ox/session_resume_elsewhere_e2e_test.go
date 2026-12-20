package main

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/agentx"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/daemon/agentwork"
	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Customer promise: a Claude Code conversation begun in another folder and
// resumed inside this repo is recorded from where its recording began, and
// reaches this repo's Ledger. What the conversation did before that, in the
// other folder, never does; a turn it takes outside the repo after the
// recording began still keeps the transcript out.
//
// An AI coworker's conversation can be handed into a repo this way (a turn in
// a folder above its repos, then `claude -p --resume <id>` in the repo), and a
// person does the same by resuming a conversation in a repo. Claude Code
// (2.1.327, 2.1.336) appends the resumed turns to the transcript in the first
// folder's project bucket, each record stamped with the folder it ran in, and
// every hook after SessionStart names that transcript.
//
// Everything below is real except Claude Code itself, as in
// session_resume_compact_e2e_test.go.

const resumedHereID = "5e1f2a3b-4c5d-4e6f-8a9b-0c1d2e3f4a5b"

// conversationBegunElsewhere writes the transcript of a conversation begun in
// a folder outside the project, its first turn stamped at: the folder is no
// repository, or another SageOx repository. It returns the transcript, which
// sits in that folder's project bucket.
func (r *claudeRecordingFixture) conversationBegunElsewhere(inSageoxRepo bool, at time.Time) string {
	t := r.t
	t.Helper()
	folder := r.folderOutside(inSageoxRepo)
	bucket := claudeBucket(t, folder)
	require.NoError(t, os.MkdirAll(bucket, 0o700))
	transcript := filepath.Join(bucket, resumedHereID+".jsonl")
	require.NoError(t, os.WriteFile(transcript, nil, 0o600))
	r.appendTo(transcript,
		r.turnIn(folder, resumedHereID, "user", "EARLIER-PROMPT: which repo holds the retry code?", at),
		r.turnIn(folder, resumedHereID, "assistant", "EARLIER-REPLY: this one; handing over", at.Add(time.Second)))
	return transcript
}

// folderOutside is a folder outside the project, spelled as Claude records a
// cwd: one that is no repository, or another initialized SageOx repository.
func (r *claudeRecordingFixture) folderOutside(sageoxRepo bool) string {
	t := r.t
	t.Helper()
	folder, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	if sageoxRepo {
		runGit(t, folder, "init", "-q")
		require.NoError(t, os.MkdirAll(filepath.Join(folder, ".sageox"), 0o755))
		require.NoError(t, config.SaveProjectConfig(folder, &config.ProjectConfig{RepoID: "repo_resumed_elsewhere"}))
	}
	return folder
}

// afterToolNaming runs a PostToolUse hook whose stdin names transcript, as
// Claude Code's does.
func (r *claudeRecordingFixture) afterToolNaming(agentID, transcript string) {
	r.t.Helper()
	stdin, err := json.Marshal(map[string]string{"session_id": resumedHereID, "transcript_path": transcript, "hook_event_name": "PostToolUse"})
	require.NoError(r.t, err)
	require.NoError(r.t, handleAfterTool(&HookContext{Phase: phaseAfterTool, AgentType: "claude-code", ProjectRoot: r.projectRoot,
		Marker: &SessionMarker{AgentID: agentID}, Input: &agentx.HookInput{SessionID: resumedHereID, RawBytes: stdin}}))
}

// boundTranscript is the transcript a hook bound to the recording in
// sessionPath, the only one the daemon's catch-up reads; "" when none.
func (r *claudeRecordingFixture) boundTranscript(sessionPath string) string {
	r.t.Helper()
	markers, err := session.LoadRecordingMarkers(r.projectRoot)
	require.NoError(r.t, err)
	for _, mk := range markers {
		if mk.State != nil && mk.State.SessionPath == sessionPath {
			return mk.Source
		}
	}
	return ""
}

func (r *claudeRecordingFixture) resumedTurns(at time.Time) []string {
	return []string{
		r.turn(resumedHereID, "user", "RESUMED-PROMPT: add a retry budget here", at),
		r.turn(resumedHereID, "assistant", "RESUMED-REPLY: budget added", at.Add(time.Second)),
	}
}

// Failure prevented (ox 0.28.0, seen 2026-12-04): the turns from before
// the recording began stood outside the repo, so every hook refused the whole
// transcript as "cwd outside repo"; nothing was captured, and the daemon's
// lookup for the owed tail failed on every pass.
func TestClaudeConversationResumedHereFromAnotherFolder_IsRecordedFromWhereItsRecordingBegan(t *testing.T) {
	for name, inSageoxRepo := range map[string]bool{"from a folder that is no repository": false, "from another SageOx repository": true} {
		t.Run(name, func(t *testing.T) {
			r := newClaudeRecordingFixture(t)
			transcript := r.conversationBegunElsewhere(inSageoxRepo, time.Now().UTC().Add(-time.Minute))
			agentID := r.prime(resumedHereID)
			r.appendTo(transcript, r.resumedTurns(time.Now().UTC().Add(time.Second))...)
			r.afterToolNaming(agentID, transcript)

			r.requireCaptured(agentID, []string{"RESUMED-PROMPT", "RESUMED-REPLY"}, []string{"EARLIER-PROMPT", "EARLIER-REPLY"})
			bound, err := filepath.EvalSymlinks(transcript)
			require.NoError(t, err)
			assert.Equal(t, bound, r.boundTranscript(r.recording(agentID).SessionPath), "the hook bound the transcript for the daemon's catch-up")
			r.stopAndRequirePublished(agentID, 2)
		})
	}
}

// Only what came before the recording is set aside. Failure prevented: a
// transcript whose first turn since the recording began stood outside the
// repo, or whose recording began before the other folder's turns, captured
// into this repo's recording, or bound for the daemon's catch-up to read.
func TestClaudeConversationResumedHereFromAnotherFolder_StillRefusesTurnsOutsideTheRepo(t *testing.T) {
	for _, tc := range []struct {
		name  string
		begin func(r *claudeRecordingFixture) (agentID, transcript string)
	}{
		{"the recording began before the other folder's turns", func(r *claudeRecordingFixture) (string, string) {
			agentID := r.prime(resumedHereID)
			transcript := r.conversationBegunElsewhere(false, time.Now().UTC().Add(time.Second))
			r.appendTo(transcript, r.resumedTurns(time.Now().UTC().Add(3*time.Second))...)
			return agentID, transcript
		}},
		{"the first turn since the recording began stood in another SageOx repository", func(r *claudeRecordingFixture) (string, string) {
			transcript := r.conversationBegunElsewhere(false, time.Now().UTC().Add(-time.Minute))
			agentID := r.prime(resumedHereID)
			at := time.Now().UTC().Add(time.Second)
			r.appendTo(transcript, append([]string{
				r.turnIn(r.folderOutside(true), resumedHereID, "user", "STRAYED-PROMPT: fix it over there too", at)},
				r.resumedTurns(at.Add(2*time.Second))...)...)
			return agentID, transcript
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newClaudeRecordingFixture(t)
			agentID, transcript := tc.begin(r)
			sessionPath := r.recording(agentID).SessionPath
			r.afterToolNaming(agentID, transcript)

			// by its folder: a recording held back for review leaves the agent's slot
			state, err := session.ReadRecordingStateFile(sessionPath)
			require.NoError(t, err)
			require.NotNil(t, state)
			assert.True(t, state.LastHookStatus == session.HookStatusDiscoveryFailed || state.SourceRejected,
				"the transcript is refused or the recording held back: status %q", state.LastHookStatus)
			assert.Empty(t, r.boundTranscript(sessionPath), "nor bound for the daemon's catch-up")
			raw, err := os.ReadFile(filepath.Join(sessionPath, "raw.jsonl"))
			if !os.IsNotExist(err) {
				require.NoError(t, err)
			}
			for _, text := range []string{"EARLIER-PROMPT", "RESUMED-PROMPT", "STRAYED-PROMPT"} {
				assert.NotContains(t, string(raw), text, "nothing from the transcript is captured")
			}
		})
	}
}

// Once the resumed session has stood in the repo, a later cd never holds it
// back. A turn in a folder of no project is the session's own and is
// published; a turn in another SageOx repository is that repository's work and
// is passed over, by the hook and by stop's replay alike, and capture resumes
// when the session comes back. Failure prevented (ox 0.30.3, seen 2026-12-20):
// one cd out of the repo held the whole recording back, and nothing after it
// reached the Ledger; and, the other way, another SageOx repository's turns
// reaching this repo's team Ledger (sageox/ox#1065).
func TestClaudeConversationResumedHereFromAnotherFolder_KeepsCapturingAfterACdOutOfTheRepo(t *testing.T) {
	r := newClaudeRecordingFixture(t)
	transcript := r.conversationBegunElsewhere(false, time.Now().UTC().Add(-time.Minute))
	agentID := r.prime(resumedHereID)
	at := time.Now().UTC().Add(time.Second)
	r.appendTo(transcript, append(r.resumedTurns(at),
		r.turnIn(r.folderOutside(false), resumedHereID, "user", "SCRATCH-PROMPT: try it in a scratch folder", at.Add(2*time.Second)),
		r.turnIn(r.folderOutside(true), resumedHereID, "user", "OTHER-REPO-PROMPT: fix it over there too", at.Add(3*time.Second)),
		r.turn(resumedHereID, "user", "BACK-PROMPT: back in the repo", at.Add(4*time.Second)))...)
	r.afterToolNaming(agentID, transcript)

	r.requireCaptured(agentID, []string{"RESUMED-PROMPT", "RESUMED-REPLY", "SCRATCH-PROMPT", "BACK-PROMPT"},
		[]string{"EARLIER-PROMPT", "EARLIER-REPLY", "OTHER-REPO-PROMPT"})
	// four entries published: stop's replay from the start passed over the
	// other repository's turn too
	r.stopAndRequirePublished(agentID, 4)
}

// A recording ox 0.28.0 left owing its tail with no transcript found: every
// hook refused the transcript, and SessionEnd stopped the recording with the
// tail still owed. Once ox judges the transcript from where the recording
// began, the daemon's lookup finds it and recovers only the turns since then,
// after any history an AI coworker reconstructed into the recording with
// capture-prior. Failure prevented (seen 2026-12-04): "recovery: owed tail
// transcript lookup; keeping the marker ... outcome=lookup_failed" on every
// pass, for good; and, with reconstructed history, a recovery that refused a
// cursor no read had ever moved.
func TestClaudeConversationResumedHereFromAnotherFolder_RecoveryFindsTheTranscriptNoHookFound(t *testing.T) {
	for name, withHistory := range map[string]bool{"nothing captured": false, "history reconstructed with capture-prior": true} {
		t.Run(name, func(t *testing.T) {
			r := newClaudeRecordingFixture(t)
			transcript := r.conversationBegunElsewhere(false, time.Now().UTC().Add(-time.Minute))
			agentID := r.prime(resumedHereID)
			r.appendTo(transcript, r.resumedTurns(time.Now().UTC().Add(time.Second))...)
			state := r.recording(agentID)
			require.NotNil(t, state)
			require.Empty(t, state.SessionFile, "precondition: no hook found the transcript")
			rawPath := filepath.Join(state.SessionPath, "raw.jsonl")
			want := []string{"RESUMED-PROMPT", "RESUMED-REPLY"}
			if withHistory {
				r.capturePrior(agentID)
				want = append(want, "CAPTURED-PROMPT", "CAPTURED-REPLY")
			} else {
				require.NoError(t, os.WriteFile(rawPath, []byte(`{"_meta":{"agent_id":"`+agentID+`","agent_type":"claude-code"}}`+"\n"), 0o600))
			}
			stoppedAt := time.Now().UTC().Add(3 * time.Second)
			require.NoError(t, session.UpdateRecordingStateForAgent(r.projectRoot, agentID, func(s *session.RecordingState) {
				s.StoppedAt, s.FinalDrainPending = &stoppedAt, true
				s.WatchMode = "hook"   // the repo installs ox's Claude Code hooks; this fixture's project has none
				s.ParentPID = 99999999 // its Claude Code process is gone
			}))

			agentwork.NewSessionFinalizeHandlerForTest(slog.Default()).DetectOrphanedForAgent(r.ledgerPath, agentID, 0)

			left, err := session.ReadRecordingStateFile(state.SessionPath)
			require.NoError(t, err)
			require.Nil(t, left, "recovery drained the owed tail and released the recording")
			raw, err := os.ReadFile(rawPath)
			require.NoError(t, err)
			for _, text := range want {
				assert.Contains(t, string(raw), text, "the recording keeps what it captured and the turns since it began")
			}
			for _, text := range []string{"EARLIER-PROMPT", "EARLIER-REPLY"} {
				assert.NotContains(t, string(raw), text, "the other folder's turns are not recovered")
			}
		})
	}
}

// A stop that is the first to find the transcript, as when no hook read it
// before `ox agent <id> session stop`, starts the recording where it began and
// keeps that start before its drain commits a cursor. It publishes the turns
// since then after any reconstructed history, and not the title the
// conversation already had, which Claude Code keeps rewriting unchanged.
// Failure prevented: a stop that held the start in memory only, publishing the
// other folder's title and, if it failed after its drain, leaving a recording
// that recovery judged from the top and held back.
func TestClaudeConversationResumedHereFromAnotherFolder_StopPublishesItWhenNoHookReadIt(t *testing.T) {
	r := newClaudeRecordingFixture(t)
	transcript := r.conversationBegunElsewhere(false, time.Now().UTC().Add(-time.Minute))
	title := `{"type":"ai-title","aiTitle":"EARLIER-TITLE: pick the repo","sessionId":"` + resumedHereID + `"}`
	r.appendTo(transcript, title)
	agentID := r.prime(resumedHereID)
	r.capturePrior(agentID)
	r.appendTo(transcript, append(r.resumedTurns(time.Now().UTC().Add(time.Second)), title)...)
	sessionPath := r.recording(agentID).SessionPath

	r.stopAndRequirePublished(agentID, 4)
	raw, err := os.ReadFile(filepath.Join(sessionPath, "raw.jsonl"))
	require.NoError(t, err)
	for _, text := range []string{"CAPTURED-PROMPT", "RESUMED-PROMPT", "RESUMED-REPLY"} {
		assert.Contains(t, string(raw), text)
	}
	for _, text := range []string{"EARLIER-PROMPT", "EARLIER-TITLE"} {
		assert.NotContains(t, string(raw), text, "nothing the conversation did or was titled before the recording")
	}
}
