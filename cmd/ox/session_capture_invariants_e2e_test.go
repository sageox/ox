package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sageox/agentx"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Customer promise, end to end: a Claude Code session that began in this repo
// is published to its Ledger with every turn it took, exactly once, however
// it moved: into a clone dropped under .context/tmp, out to /tmp, into a
// worktree of this repo, into another Ox project, through a compaction. The
// turns it took inside another project are never published anywhere, and
// capture never stops without saying so.
//
// Failure prevented (ox 0.30, seen 2026-12-20): the first turn in a clone
// under .context/tmp held the whole recording back; every later hook skipped
// it with no warning, and the session was published as its first few turns.
//
// Everything is real except Claude Code itself, as in
// session_resume_compact_e2e_test.go: the claude-code adapter binary, the
// PostToolUse hook, the compaction re-prime, stop, and the push of the Ledger
// to a bare remote.

// capInvNativeID is the synthetic Claude session these tests record.
const capInvNativeID = "9a8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d"

// capInvLogSink keeps every slog record as a JSON line.
type capInvLogSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *capInvLogSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

// capInvLog is one log line, decoded.
type capInvLog struct {
	Level   string `json:"level"`
	Msg     string `json:"msg"`
	Session string `json:"session_id"`
	Records *int   `json:"records_skipped"`
	Missed  *int   `json:"entries_not_captured"`
}

func (s *capInvLogSink) records(t *testing.T) []capInvLog {
	t.Helper()
	s.mu.Lock()
	data := append([]byte(nil), s.buf.Bytes()...)
	s.mu.Unlock()
	var out []capInvLog
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var rec capInvLog
		require.NoError(t, json.Unmarshal(line, &rec), "every log line is one JSON record: %.200s", line)
		out = append(out, rec)
	}
	return out
}

func captureSlogJSON(t *testing.T) *capInvLogSink {
	t.Helper()
	sink := &capInvLogSink{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(sink, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return sink
}

// capInvSession is one Claude conversation recorded through the real hooks.
type capInvSession struct {
	r          *claudeRecordingFixture
	agentID    string
	transcript string
	at         time.Time
	turns      int
	cwd        string   // where the session stands now: where Claude Code runs its hooks
	idleHooks  int      // hooks that resolved to no project of this repo, so captured nothing
	want       []string // turns that must be published, in order
	never      []string // turns taken in another project
}

func newCapInvSession(r *claudeRecordingFixture, agentID string) *capInvSession {
	transcript := filepath.Join(r.bucket, capInvNativeID+".jsonl")
	require.NoError(r.t, os.WriteFile(transcript, nil, 0o600))
	return &capInvSession{r: r, agentID: agentID, transcript: transcript, at: time.Now().UTC().Add(time.Second)}
}

// turn appends one turn taken in cwd. published says whether the Ledger must
// carry it.
func (s *capInvSession) turn(cwd string, published bool) {
	s.r.t.Helper()
	s.turns++
	s.at = s.at.Add(time.Second)
	text := fmt.Sprintf("E2E-TURN-%02d", s.turns)
	role := [...]string{"assistant", "user"}[s.turns%2]
	s.r.appendTo(s.transcript, s.r.turnIn(cwd, capInvNativeID, role, text, s.at))
	s.cwd = cwd
	if published {
		s.want = append(s.want, text)
	} else {
		s.never = append(s.never, text)
	}
}

// compact writes what Claude Code writes when it compacts in cwd.
func (s *capInvSession) compact(cwd string) {
	s.r.t.Helper()
	s.at = s.at.Add(time.Second)
	s.r.appendTo(s.transcript,
		s.r.recordIn(cwd, capInvNativeID, map[string]any{"type": "system", "subtype": "compact_boundary", "timestamp": s.at.Format(time.RFC3339Nano)}),
		s.r.recordIn(cwd, capInvNativeID, map[string]any{"type": "user", "isCompactSummary": true, "timestamp": s.at.Add(time.Millisecond).Format(time.RFC3339Nano),
			"message": map[string]any{"role": "user", "content": "This session is being continued from a previous conversation that ran out of context."}}))
	s.at = s.at.Add(time.Second)
	s.cwd = cwd
}

// hooks runs n PostToolUse hooks at once, as Claude Code does when ox's
// hooks are wired at both the user and the project level. Claude Code runs
// them where the session stands, and they resolve their project there as
// runAgentHook does: in a plain folder or another Ox project they capture
// nothing for this repo, and the turns taken there wait for the next hook
// that runs in it, which reads on from the cursor.
func (s *capInvSession) hooks(n int) {
	s.r.t.Helper()
	root := s.r.repo
	if s.cwd != "" {
		// only the resolution runs there: the steps around it (a re-prime, a
		// stop) run where the fixture put the process, in the repo
		back, err := os.Getwd()
		require.NoError(s.r.t, err)
		s.r.t.Chdir(s.cwd)
		root, err = findProjectRoot()
		require.NoError(s.r.t, err)
		s.r.t.Chdir(back)
	}
	if !config.IsInitialized(root) || root != s.r.repo {
		s.idleHooks += n
		return
	}
	stdin, err := json.Marshal(map[string]string{"session_id": capInvNativeID, "transcript_path": s.transcript, "hook_event_name": "PostToolUse"})
	require.NoError(s.r.t, err)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			errs[i] = handleAfterTool(&HookContext{Phase: phaseAfterTool, AgentType: "claude-code", ProjectRoot: root,
				Marker: &SessionMarker{AgentID: s.agentID}, Input: &agentx.HookInput{SessionID: capInvNativeID, RawBytes: stdin}})
		})
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(s.r.t, err)
	}
}

// capInvRawTurn is the part of a raw.jsonl line the checks read.
type capInvRawTurn struct {
	Type    string `json:"type"`
	Content string `json:"content"`
}

// publishedTurns returns every E2E turn in a raw.jsonl body, in order, with
// duplicates kept.
func publishedTurns(t *testing.T, raw []byte) []string {
	t.Helper()
	var out []string
	reader := bufio.NewReaderSize(bytes.NewReader(raw), 1<<20)
	for {
		line, err := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var entry capInvRawTurn
			require.NoError(t, json.Unmarshal(line, &entry), "raw.jsonl line is JSON: %.200s", line)
			if (entry.Type == "user" || entry.Type == "assistant") && strings.HasPrefix(entry.Content, "E2E-TURN-") {
				out = append(out, entry.Content)
			}
		}
		if err != nil {
			return out
		}
	}
}

// requireNeverStored fails if any of the turns appears in any byte the
// Ledger or the recording keeps: the working tree, its git and LFS objects,
// the bare remote's objects, and the recording's own folder. This is a leak
// detector over every artifact, not a payload assertion, so it scans bytes:
// a turn must not survive in any encoding or file it could be copied into.
func requireNeverStored(t *testing.T, turns []string, dirs ...string) {
	t.Helper()
	scan := func(where string, data []byte) {
		for _, turn := range turns {
			require.False(t, bytes.Contains(data, []byte(turn)), "a turn taken in another project was stored in %s: %s", where, turn)
		}
	}
	for _, dir := range dirs {
		// WalkDir does not follow a root that is a symlink (the fixture's
		// Ledger is one): it would visit the link alone and scan nothing
		root, err := filepath.EvalSymlinks(dir)
		require.NoError(t, err)
		scanned := 0
		require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !d.Type().IsRegular() {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			scanned++
			scan(path, data)
			return nil
		}))
		require.Positive(t, scanned, "the leak scan of %s read no file, so it proves nothing", dir)
	}
}

// requireNeverInGitObjects scans every object of a repository, packed or loose.
func requireNeverInGitObjects(t *testing.T, repo string, turns []string) {
	t.Helper()
	cmd := exec.Command("git", "-C", repo, "cat-file", "--batch-all-objects", "--batch")
	out, err := cmd.Output()
	require.NoError(t, err)
	for _, turn := range turns {
		require.False(t, bytes.Contains(out, []byte(turn)), "a turn taken in another project reached git objects in %s: %s", repo, turn)
	}
}

// publishedRaw returns the raw.jsonl the Ledger's pointer names: the bytes of
// the finalized transcript whose hash the pointer carries.
func publishedRaw(t *testing.T, ledger, name, rawPath string) []byte {
	t.Helper()
	pointer, err := os.ReadFile(filepath.Join(ledger, "sessions", name, "raw.jsonl"))
	require.NoError(t, err)
	oid, _, err := lfs.ParsePointer(string(pointer))
	require.NoError(t, err, "the Ledger carries raw.jsonl as a pointer")
	raw, err := os.ReadFile(rawPath)
	require.NoError(t, err, "the finalized raw.jsonl stop reported")
	sum := sha256.Sum256(raw)
	require.Equal(t, strings.TrimPrefix(oid, "sha256:"), hex.EncodeToString(sum[:]), "the finalized raw.jsonl is the one the Ledger points at")
	return raw
}

func TestClaudeSessionCapture_E2E_EveryTurnPublishedOnceAndNoOtherProjectTurnAnywhere(t *testing.T) {
	r := newClaudeRecordingFixture(t)
	logs := captureSlogJSON(t)
	runGit(t, r.repo, "-c", "user.email=person@test.sageox.ai", "-c", "user.name=Person A", "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", "init")

	// the places a real session went: a clone dropped under .context/tmp (the
	// field case), /tmp, a worktree of this repo, another Ox project
	otherClone := filepath.Join(r.repo, ".context", "tmp", "other-clone")
	require.NoError(t, os.MkdirAll(otherClone, 0o755))
	runGit(t, otherClone, "init", "-q")
	elsewhere := r.folderOutside(false)
	otherOx := r.folderOutside(true)
	ownWorktree := filepath.Join(r.repo, ".claude", "worktrees", "wt")
	runGit(t, r.repo, "worktree", "add", "-q", "--detach", ownWorktree)
	subdir := filepath.Join(r.repo, "src", "pkg")
	require.NoError(t, os.MkdirAll(subdir, 0o755))

	agentID := r.prime(capInvNativeID)
	s := newCapInvSession(r, agentID)
	s.turn(r.repo, true)
	s.turn(r.repo, true)
	s.hooks(1)
	s.turn(otherClone, false)
	s.turn(filepath.Join(otherClone), false)
	s.hooks(2)
	s.turn(r.repo, true) // back in the repo: capture resumes
	s.turn(elsewhere, true)
	s.hooks(1)
	s.turn(ownWorktree, true)
	s.turn(otherOx, false)
	s.hooks(2)
	// the hooks fired in /tmp and in the other Ox project resolved no project
	// of this repo: the four turns since the last capture wait for the next
	require.Equal(t, 3, s.idleHooks, "hooks fired outside the repo capture nothing")

	// /compact: SessionStart fires again and re-primes; the recording goes on
	recording := r.recording(agentID)
	require.NotNil(t, recording)
	status := startSessionRecording(r.projectRoot, agentID, "claude", inheritedParent{}, "", capInvNativeID)
	require.NotNil(t, status)
	require.True(t, status.Recording)
	assert.False(t, status.AutoStarted, "a compaction attaches to the recording, it does not start another")
	s.compact(r.repo)
	s.turn(subdir, true)
	s.hooks(1)
	s.turn(r.repo, true)
	s.hooks(2)

	current := r.recording(agentID)
	require.NotNil(t, current, "the recording still records: nothing held it back")
	assert.Equal(t, recording.SessionID, current.SessionID, "one recording, through the compaction")
	held, err := session.LoadQuarantinedRecordingsForAgent(r.projectRoot, agentID)
	require.NoError(t, err)
	require.Empty(t, held, "no turn of a session that began in the repo holds it back")
	raw, err := os.ReadFile(filepath.Join(current.SessionPath, "raw.jsonl"))
	require.NoError(t, err)
	require.Equal(t, s.want, publishedTurns(t, raw), "every turn read is captured once, in order, except another project's")

	skipped := 0
	for _, rec := range logs.records(t) {
		if rec.Session != current.SessionID {
			continue
		}
		if rec.Msg == "session_source_other_project_skipped" {
			require.NotNil(t, rec.Records, "the skip says how many records it left out")
			skipped += *rec.Records
		}
		assert.False(t, rec.Msg == "session_source_not_captured" && rec.Level == "WARN", "capture never held this session back")
	}
	assert.Equal(t, len(s.never), skipped, "every turn left out is accounted for in session_source_other_project_skipped")

	name := session.GetSessionName(current.SessionPath)
	stop := r.stop(agentID)
	require.True(t, stop.Success, "%+v", stop)
	assert.Empty(t, stop.UploadWarning)
	assert.Nil(t, r.recording(agentID), "stop must not leave the recording live")
	published := publishedRaw(t, r.ledgerPath, name, stop.RawPath)
	assert.Equal(t, s.want, publishedTurns(t, published), "the Ledger carries every turn once, in order, and none from another project")

	requireNeverStored(t, s.never, r.ledgerPath, current.SessionPath)
	requireNeverInGitObjects(t, r.barePath, s.never)
	requireNeverInGitObjects(t, r.ledgerPath, s.never)
}

// Two SessionStart hooks of one conversation (user-level and project-level
// entries) fire at once, and so does every PostToolUse after them. Exactly one
// recording starts, it captures every turn once, and stop publishes one
// session: no empty twin for a later continued_from to point at. Passes with
// #2384, which made starts take one lock per agent.
func TestClaudeSessionCapture_E2E_TwinSessionStartHooksMakeOneRecording(t *testing.T) {
	r := newClaudeRecordingFixture(t)
	const agentID = "OxTwinStart"

	gate := make(chan struct{})
	statuses := make([]*sessionStatus, 2)
	var wg sync.WaitGroup
	for i := range statuses {
		wg.Go(func() {
			<-gate
			statuses[i] = startSessionRecording(r.projectRoot, agentID, "claude", inheritedParent{}, "", capInvNativeID)
		})
	}
	close(gate)
	wg.Wait()
	started := 0
	for _, st := range statuses {
		require.NotNil(t, st)
		require.True(t, st.Recording, "both hooks see the conversation recording")
		if st.AutoStarted {
			started++
		}
	}
	require.Equal(t, 1, started, "exactly one of the twin hooks starts the recording")
	all, err := session.LoadAllRecordingStates(r.projectRoot)
	require.NoError(t, err)
	require.Len(t, all, 1, "one recording for one conversation")

	s := newCapInvSession(r, agentID)
	for range 3 {
		s.turn(r.repo, true)
		s.turn(r.repo, true)
		s.hooks(2)
	}
	current := r.recording(agentID)
	require.NotNil(t, current)
	name := session.GetSessionName(current.SessionPath)
	stop := r.stop(agentID)
	require.True(t, stop.Success, "%+v", stop)
	assert.Equal(t, s.want, publishedTurns(t, publishedRaw(t, r.ledgerPath, name, stop.RawPath)), "every turn once, in order")

	sessions, err := os.ReadDir(filepath.Join(r.ledgerPath, "sessions"))
	require.NoError(t, err)
	var names []string
	for _, e := range sessions {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	assert.Equal(t, []string{name}, names, "the Ledger holds one session, not a twin")
}
