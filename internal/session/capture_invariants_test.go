package session

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/stretchr/testify/require"
)

// Customer promise: once a Claude Code conversation has stood in this repo,
// every turn it takes is recorded exactly once, wherever it moves (a
// subfolder, a worktree of this repo, /tmp, a folder that is later deleted),
// except the turns it takes inside ANOTHER project (another git checkout or
// another Ox project), which never reach this repo's Ledger. Capture never
// stops without saying so: a recording that is held back says so at warning
// level, with how much it did not capture.
//
// Failure prevented (ox 0.30, seen 2026-12-20): the first turn whose cwd left
// the repo held the whole recording back. Every later hook skipped it, nothing
// warned, and on one machine 50 conversations were recorded as a few dozen
// entries each. Nine tests asserted the hold-back as correct, and none checked
// that every turn read was either written or accounted for.
//
// These tests check the promise as invariants over random sequences of what a
// session does (cd, partial writes, compaction, twin hooks, the daemon's
// catch-up, a transcript replaced under the reader) against a reference model
// a few lines long. Everything is real except Claude Code: a git repository
// with nested clones and worktrees, the transcript file, the claude-code
// adapter binary, and CaptureHookEntries, the capture transaction every hook
// and the daemon run.

// invNativeID is the synthetic Claude session ID every transcript is named for.
const invNativeID = "6f0c2b8e-1d4a-4e57-9a3c-2b7d5e8f1a90"

// invClass is what ownership a cwd has, as the promise states it.
type invClass int

const (
	invOwned        invClass = iota // the repo: its root, a subfolder, a worktree of it, a link into it
	invPlain                        // no project at all: /tmp, a folder above the repo, a link out of it
	invOtherProject                 // another git checkout or Ox project, nested in the repo or not
)

func (c invClass) String() string {
	return [...]string{"owned", "plain", "other-project"}[c]
}

type invPlace struct {
	name      string
	dir       string // as Claude records it: may run through a symlink
	class     invClass
	deletable bool
}

// invRecord is one complete line of the transcript.
type invRecord struct {
	start, end  int64
	inRecording bool // at or after the recording's start: this recording's to capture
	class       invClass
	place       string
	token       string // the turn's text; "" for a record that carries no turn
}

// invWorld is one recording, its transcript and the reference model of both.
type invWorld struct {
	t           *testing.T
	ctx         context.Context
	projectRoot string
	repo        string // projectRoot with symlinks resolved, as Claude records it
	home        string
	transcript  string
	places      []invPlace
	agentID     string
	sessionPath string
	sessionID   string
	startedAt   time.Time
	logs        *invLogSink
	tag         string // makes every turn's text unique to this run

	file        []byte // what has been written to the transcript, partial tail included
	pending     []byte // the rest of a record written in two parts
	records     []invRecord
	gone        map[string]bool
	turns       int
	rewritten   bool     // the transcript was replaced under the reader
	trace       []string // the ops run so far, for a failure report
	carried     []string // turns captured from a transcript since truncated
	staleCursor bool     // the transcript was truncated and no capture has read it since
	stoodBefore bool     // this recording stood in the repo in a transcript since truncated
	cov         *invCoverage
	mode        startMode
}

// invLogSink keeps every slog record the capture writes, as JSON lines.
type invLogSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *invLogSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *invLogSink) mark() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Len()
}

// invLogRecord is a log line decoded into the fields the promises name.
type invLogRecord struct {
	Level   string `json:"level"`
	Msg     string `json:"msg"`
	Session string `json:"session_id"`
	fields  map[string]any
}

func (r invLogRecord) number(key string) (float64, bool) {
	v, ok := r.fields[key].(float64)
	return v, ok
}

func (s *invLogSink) since(t *testing.T, mark int) []invLogRecord {
	t.Helper()
	s.mu.Lock()
	data := append([]byte(nil), s.buf.Bytes()[mark:]...)
	s.mu.Unlock()
	var out []invLogRecord
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var rec invLogRecord
		require.NoError(t, json.Unmarshal(line, &rec), "every log line is one JSON record: %.200s", line)
		require.NoError(t, json.Unmarshal(line, &rec.fields))
		out = append(out, rec)
	}
	return out
}

// captureLogsAsJSON routes slog's default logger to a sink for the rest of the
// test. The capture logs through the default logger, as every caller runs it.
func captureLogsAsJSON(t *testing.T) *invLogSink {
	t.Helper()
	sink := &invLogSink{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(sink, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return sink
}

var (
	invAdapterOnce sync.Once
	invAdapterDir  string
	invAdapterErr  error
)

// buildRealClaudeAdapter builds the claude-code adapter binary once per test
// process and registers it, so every read goes through the adapter Claude
// Code recordings use in production. TestMain has moved HOME into a sandbox
// by now; the build runs with the developer's real home so it hits the Go
// build cache instead of compiling the module from scratch.
func buildRealClaudeAdapter(t *testing.T) {
	t.Helper()
	invAdapterOnce.Do(func() {
		dir, err := os.MkdirTemp("", "ox-capture-invariants-adapter-")
		if err != nil {
			invAdapterErr = err
			return
		}
		cmd := exec.Command("go", "build", "-o", filepath.Join(dir, "ox-adapter-claude-code"), "./cmd/ox-adapter-claude-code")
		cmd.Dir = filepath.Join("..", "..")
		inherited := os.Environ() // safe: go build only, never runs ox
		env := make([]string, 0, len(inherited)+1)
		for _, kv := range inherited {
			if !strings.HasPrefix(kv, "HOME=") && !strings.HasPrefix(kv, "XDG_CACHE_HOME=") {
				env = append(env, kv)
			}
		}
		if u, err := user.Current(); err == nil && u.HomeDir != "" {
			env = append(env, "HOME="+u.HomeDir)
		}
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			invAdapterErr = fmt.Errorf("build ox-adapter-claude-code: %w: %s", err, out)
			return
		}
		invAdapterDir = dir
	})
	require.NoError(t, invAdapterErr)
	t.Setenv("OX_ADAPTER_PATH", invAdapterDir)
	original, _ := adapters.GetAdapter("claude-code")
	adapters.Unregister("claude-code")
	require.NoError(t, adapters.RegisterExternalAdapters())
	t.Cleanup(func() {
		adapters.Unregister("claude-code")
		if original != nil {
			adapters.Register(original)
		}
	})
	adapter, err := adapters.GetAdapter("claude-code")
	require.NoError(t, err)
	require.IsType(t, &adapters.ExternalAdapter{}, adapter, "the real adapter binary must serve Claude reads")
}

func invGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.email=person@test.sageox.ai", "-c", "user.name=Person A", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
}

func invMkdir(t *testing.T, dir string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	return dir
}

// startMode is how a recording learns its transcript and where it began.
type startMode int

const (
	startNamed      startMode = iota // named with a start boundary, as `ox agent session start` measures one
	startDiscovered                  // found by the first hook's lookup, its start derived from StartedAt
)

// prefixKind is what the transcript holds from before the recording began.
type prefixKind int

const (
	prefixNone      prefixKind = iota // a new conversation: the transcript is empty
	prefixInRepo                      // an earlier recording's turns, in the repo (resumed or re-primed here)
	prefixElsewhere                   // turns from a folder outside the repo (resumed here from there)
)

// newInvWorld lays out a git repository and every kind of place a session can
// stand in, and starts a hook-mode Claude Code recording on a transcript in
// Claude's own project folder.
func newInvWorld(t *testing.T, tag string, mode startMode, prefix prefixKind, logs *invLogSink) *invWorld {
	t.Helper()
	var projectRoot string
	if logs == nil {
		buildRealClaudeAdapter(t)
		logs = captureLogsAsJSON(t)
		projectRoot, _ = createTestSessionProject(t)
	} else {
		projectRoot = t.TempDir()
		sageoxDir := filepath.Join(projectRoot, ".sageox")
		require.NoError(t, os.MkdirAll(sageoxDir, 0755))
		configContent := `{"config_version":"2","repo_id":"inv-repo-` + tag + `"}`
		require.NoError(t, os.WriteFile(filepath.Join(sageoxDir, "config.json"), []byte(configContent), 0644))
	}
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	repo, err := filepath.EvalSymlinks(projectRoot)
	require.NoError(t, err)
	invGit(t, repo, "init", "-q")
	invGit(t, repo, "commit", "-q", "--allow-empty", "-m", "init")
	outer, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	// another clone dropped inside the workspace, the case that broke in the
	// field (.context/tmp/<clone>)
	otherClone := invMkdir(t, filepath.Join(repo, ".context", "tmp", "other-clone"))
	invGit(t, otherClone, "init", "-q")
	// a linked worktree of another repository, nested in the workspace
	otherWorktree := invMkdir(t, filepath.Join(repo, ".context", "tmp", "other-worktree"))
	require.NoError(t, os.WriteFile(filepath.Join(otherWorktree, ".git"), []byte("gitdir: "+filepath.Join(outer, "other", ".git", "worktrees", "wt")+"\n"), 0o600))
	// an Ox project nested in the repo, with no git of its own
	otherOx := invMkdir(t, filepath.Join(repo, "tools", "ox-project"))
	require.NoError(t, os.MkdirAll(filepath.Join(otherOx, ".sageox"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(otherOx, ".sageox", "config.json"), []byte(`{"config_version":"2","repo_id":"repo_other_project"}`), 0o600))
	// a checkout beside the repo
	otherOutside := invMkdir(t, filepath.Join(outer, "other-checkout"))
	invGit(t, otherOutside, "init", "-q")
	// a worktree of THIS repo, where Claude Code desktop runs sessions
	ownWorktree := filepath.Join(repo, ".claude", "worktrees", "wt")
	invGit(t, repo, "worktree", "add", "-q", "--detach", ownWorktree)

	elsewhere := invMkdir(t, filepath.Join(outer, "elsewhere"))
	linkIn := filepath.Join(outer, "link-into-repo")
	require.NoError(t, os.Symlink(invMkdir(t, filepath.Join(repo, "src")), linkIn))
	linkOut := filepath.Join(repo, "link-out")
	require.NoError(t, os.Symlink(elsewhere, linkOut))
	linkOther := filepath.Join(repo, "link-other")
	require.NoError(t, os.Symlink(otherClone, linkOther))

	places := []invPlace{
		{name: "repo", dir: repo, class: invOwned},
		{name: "subdir", dir: invMkdir(t, filepath.Join(repo, "src", "pkg")), class: invOwned},
		{name: "unicode-subdir", dir: invMkdir(t, filepath.Join(repo, "docs", "ünïcødé-文档")), class: invOwned},
		{name: "own-worktree", dir: ownWorktree, class: invOwned},
		{name: "link-into-repo", dir: linkIn, class: invOwned},
		{name: "build-scratch", dir: invMkdir(t, filepath.Join(repo, "build", "scratch")), class: invOwned, deletable: true},
		{name: "elsewhere", dir: elsewhere, class: invPlain},
		{name: "unicode-elsewhere", dir: invMkdir(t, filepath.Join(outer, "外部-ü")), class: invPlain},
		{name: "parent", dir: outer, class: invPlain},
		{name: "link-out", dir: linkOut, class: invPlain},
		{name: "tmp-scratch", dir: invMkdir(t, filepath.Join(outer, "tmp-scratch")), class: invPlain, deletable: true},
		{name: "other-clone", dir: otherClone, class: invOtherProject},
		{name: "other-clone-subdir", dir: invMkdir(t, filepath.Join(otherClone, "pkg")), class: invOtherProject},
		{name: "other-worktree", dir: otherWorktree, class: invOtherProject},
		{name: "other-ox-project", dir: otherOx, class: invOtherProject},
		{name: "other-checkout", dir: otherOutside, class: invOtherProject},
		{name: "link-to-other-clone", dir: linkOther, class: invOtherProject},
	}

	bucket := filepath.Join(home, ".claude", "projects", strings.NewReplacer(string(os.PathSeparator), "-", "_", "-", ".", "-").Replace(repo))
	require.NoError(t, os.MkdirAll(bucket, 0o700))
	w := &invWorld{
		t: t, ctx: t.Context(), projectRoot: projectRoot, repo: repo, home: home,
		transcript: filepath.Join(bucket, invNativeID+".jsonl"), places: places,
		agentID: "OxCapInv", logs: logs, tag: tag, gone: map[string]bool{}, mode: mode,
	}

	// what the conversation held before this recording began
	before := time.Now().UTC().Add(-time.Hour)
	switch prefix {
	case prefixInRepo:
		w.appendRecord(w.turnLine("user", repo, before, "PRIOR-IN-REPO-1"), false, invOwned, "repo", "")
		w.appendRecord(w.turnLine("assistant", repo, before.Add(time.Second), "PRIOR-IN-REPO-2"), false, invOwned, "repo", "")
	case prefixElsewhere:
		w.appendRecord(w.turnLine("user", elsewhere, before, "PRIOR-ELSEWHERE-1"), false, invPlain, "elsewhere", "")
		w.appendRecord(w.turnLine("assistant", elsewhere, before.Add(time.Second), "PRIOR-ELSEWHERE-2"), false, invPlain, "elsewhere", "")
	}
	w.flush()

	opts := StartRecordingOptions{AgentID: w.agentID, AdapterName: "claude-code", AgentSessionID: invNativeID,
		Username: "person-a", WatchMode: "hook", WorkspacePath: projectRoot}
	if mode == startNamed {
		opts.SessionFile, opts.StartOffset, opts.StartOffsetKnown = w.transcript, int64(len(w.file)), true
	}
	state, err := StartRecording(projectRoot, opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ClearRecordingStateForAgent(projectRoot, w.agentID) })
	require.NoError(t, os.WriteFile(filepath.Join(state.SessionPath, "raw.jsonl"), []byte(`{"type":"header","metadata":{"agent_id":"`+w.agentID+`"}}`+"\n"), 0o600))
	w.sessionPath, w.sessionID, w.startedAt = state.SessionPath, state.SessionID, state.StartedAt
	return w
}

func (w *invWorld) place(name string) invPlace {
	for _, p := range w.places {
		if p.name == name {
			return p
		}
	}
	w.t.Fatalf("no place %q", name)
	return invPlace{}
}

// turnLine is one native record as Claude Code writes it.
func (w *invWorld) turnLine(role, cwd string, at time.Time, text string) []byte {
	var content any = text
	if role == "assistant" {
		content = []map[string]any{{"type": "text", "text": text}}
	}
	return w.line(map[string]any{"type": role, "sessionId": invNativeID, "cwd": cwd, "timestamp": at.Format(time.RFC3339Nano),
		"message": map[string]any{"role": role, "content": content}})
}

func (w *invWorld) line(record map[string]any) []byte {
	data, err := json.Marshal(record)
	require.NoError(w.t, err)
	return append(data, '\n')
}

// appendRecord adds a complete record to the model and the bytes to write.
func (w *invWorld) appendRecord(line []byte, inRecording bool, class invClass, place, token string) {
	start := int64(len(w.file))
	w.file = append(w.file, line...)
	w.records = append(w.records, invRecord{start: start, end: int64(len(w.file)), inRecording: inRecording, class: class, place: place, token: token})
	if w.cov != nil && inRecording && token != "" {
		w.cov.mu.Lock()
		w.cov.classes[class]++
		w.cov.mu.Unlock()
	}
}

// flush writes to the transcript what the model holds and the file lacks.
func (w *invWorld) flush() {
	w.t.Helper()
	info, err := os.Stat(w.transcript)
	size := int64(0)
	if err == nil {
		size = info.Size()
	}
	f, err := os.OpenFile(w.transcript, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(w.t, err)
	_, err = f.Write(w.file[size:])
	require.NoError(w.t, err)
	require.NoError(w.t, f.Close())
}

// completeWrite finishes a record written in two parts. Claude writes one
// record at a time, so it always comes before the next write.
func (w *invWorld) completeWrite() {
	if w.pending == nil {
		return
	}
	w.file = append(w.file, w.pending...)
	w.pending = nil
	w.flush()
}

func (w *invWorld) nextAt() time.Time {
	w.turns++
	return w.startedAt.Add(time.Duration(w.turns) * time.Second)
}

func (w *invWorld) nextToken() string {
	return fmt.Sprintf("INV-TURN-%04d-%s", w.turns, w.tag)
}

// turn has the session take one turn standing in place.
func (w *invWorld) turn(place string) {
	w.completeWrite()
	p := w.place(place)
	at := w.nextAt()
	role := [...]string{"user", "assistant"}[w.turns%2]
	token := w.nextToken()
	w.appendRecord(w.turnLine(role, p.dir, at, token), true, p.class, place, token)
	w.flush()
}

// turnInTwoWrites writes a turn of which only the first part has landed: a
// reader at this moment sees a partial trailing line.
func (w *invWorld) turnInTwoWrites(place string) {
	w.completeWrite()
	p := w.place(place)
	at := w.nextAt()
	token := w.nextToken()
	line := w.turnLine("user", p.dir, at, token)
	cut := len(line) / 2
	w.appendRecord(line, true, p.class, place, token)
	w.file = w.file[:len(w.file)-(len(line)-cut)]
	w.pending = append([]byte(nil), line[cut:]...)
	w.flush()
}

// screenshotTurn is a prompt with a pasted screenshot: one record over 1 MiB.
func (w *invWorld) screenshotTurn(place string) {
	w.completeWrite()
	p := w.place(place)
	at := w.nextAt()
	token := w.nextToken()
	image := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x89, 'P', 'N', 'G', 0, 1, 2, 3}, 150_000))
	line := w.line(map[string]any{"type": "user", "sessionId": invNativeID, "cwd": p.dir, "timestamp": at.Format(time.RFC3339Nano),
		"message": map[string]any{"role": "user", "content": []map[string]any{
			{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": image}},
			{"type": "text", "text": token},
		}}})
	require.Greater(w.t, len(line), 1<<20, "the record must be over 1 MiB")
	w.appendRecord(line, true, p.class, place, token)
	w.flush()
}

// compact writes what Claude writes when it compacts the conversation: a
// boundary and a summary, stamped with where the session stands.
func (w *invWorld) compact(place string) {
	w.completeWrite()
	p := w.place(place)
	at := w.nextAt()
	w.appendRecord(w.line(map[string]any{"type": "system", "subtype": "compact_boundary", "sessionId": invNativeID, "cwd": p.dir,
		"timestamp": at.Format(time.RFC3339Nano)}), true, p.class, place, "")
	at = w.nextAt()
	w.appendRecord(w.line(map[string]any{"type": "user", "isCompactSummary": true, "sessionId": invNativeID, "cwd": p.dir,
		"timestamp": at.Format(time.RFC3339Nano), "message": map[string]any{"role": "user",
			"content": "This session is being continued from a previous conversation that ran out of context."}}), true, p.class, place, "")
	w.flush()
}

// rotate replaces the transcript with a copy of itself, as an editor or a
// sync tool does: same bytes, new file.
func (w *invWorld) rotate() {
	tmp := w.transcript + ".rotate"
	require.NoError(w.t, os.WriteFile(tmp, w.file, 0o600))
	require.NoError(w.t, os.Rename(tmp, w.transcript))
	w.rewritten = true
}

// truncate empties the transcript in place and has Claude go on writing to
// it, as a log rotation that reuses the file does. What was captured from it
// stays captured; the model carries those turns forward.
func (w *invWorld) truncate() {
	w.t.Helper()
	w.completeWrite()
	state, err := ReadRecordingStateFile(w.sessionPath)
	require.NoError(w.t, err)
	w.carried = w.expectedTokens(state.SourceOffset)
	for _, r := range w.records {
		if r.inRecording && r.end <= state.SourceOffset && r.class == invOwned && w.holdIndex() < 0 {
			w.stoodBefore = true
		}
	}
	require.NoError(w.t, os.Truncate(w.transcript, 0))
	w.file, w.records, w.rewritten, w.staleCursor = nil, nil, true, true
}

func (w *invWorld) rawPath() string { return filepath.Join(w.sessionPath, "raw.jsonl") }

// hookCapture runs the capture a PostToolUse hook runs, under the raw.jsonl
// lock it takes (handleAfterTool).
func (w *invWorld) hookCapture() (HookCapture, error) {
	w.staleCursor = false
	return w.runHook()
}

// runHook is hookCapture without touching the model, so twin hooks can run it
// at once.
func (w *invWorld) runHook() (HookCapture, error) {
	var capture HookCapture
	err := fileutil.WithFileLock(w.ctx, w.rawPath(), func() error {
		var err error
		capture, err = CaptureHookEntries(w.ctx, w.projectRoot, w.agentID, w.sessionPath, w.sessionID, HookCaptureOptions{
			Transcript: &HookTranscript{Path: w.transcript, SessionID: invNativeID},
		})
		return err
	})
	return capture, err
}

// daemonCapture runs the capture the daemon's catch-up runs for a transcript
// it saw settle at size (hook_catchup.go). A daemon that restarted has no
// memory of earlier passes, which is every call here.
func (w *invWorld) daemonCapture(size int64) (HookCapture, bool, error) {
	state, err := ReadRecordingStateFile(w.sessionPath)
	require.NoError(w.t, err)
	if state.SessionFile == "" || state.SourceRejected {
		return HookCapture{}, false, nil // not a catch-up candidate (hookCatchUpCandidate)
	}
	source, err := adapters.SafeSessionFilePath(state.AdapterName, state.SessionFile, w.home)
	require.NoError(w.t, err)
	w.staleCursor = false
	var capture HookCapture
	acquired, err := fileutil.TryWithFileLock(w.rawPath(), func() error {
		var err error
		capture, err = CaptureHookEntries(w.ctx, w.projectRoot, w.agentID, w.sessionPath, w.sessionID, HookCaptureOptions{
			SourceHome: w.home,
			Settled:    SettledSource{Path: source, Size: size},
		})
		return err
	})
	return capture, acquired, err
}

func (w *invWorld) size() int64 { return int64(len(w.file)) }

// --- the reference model -----------------------------------------------------

// holdIndex is the record that legitimately holds the recording back: the
// first of this recording's records whose cwd is not the repo's, when none of
// its records stood in the repo before it. Turns of an earlier recording never
// vouch for this one. -1 when the recording is never held back.
func (w *invWorld) holdIndex() int {
	if w.stoodBefore {
		return -1
	}
	for i, r := range w.records {
		if !r.inRecording {
			continue
		}
		if r.class == invOwned {
			return -1
		}
		return i
	}
	return -1
}

// expectedTokens is what raw.jsonl must hold once the cursor stands at
// cursor: every turn of this recording read so far, in order, once, except
// turns in another project. Nothing at all for a recording held back.
func (w *invWorld) expectedTokens(cursor int64) []string {
	if w.holdIndex() >= 0 {
		return nil
	}
	out := slices.Clone(w.carried)
	for _, r := range w.records {
		if r.inRecording && r.end <= cursor && r.token != "" && r.class != invOtherProject {
			out = append(out, r.token)
		}
	}
	return out
}

// expectedSkips is how many records read so far capture must leave out as
// another project's, and say so.
func (w *invWorld) expectedSkips(cursor int64) int {
	if w.holdIndex() >= 0 {
		return 0
	}
	n := 0
	for _, r := range w.records {
		if r.inRecording && r.end <= cursor && r.class == invOtherProject {
			n++
		}
	}
	return n
}

// otherProjectTokens are the turns that must never reach raw.jsonl.
func (w *invWorld) otherProjectTokens() []string {
	var out []string
	for _, r := range w.records {
		if r.token != "" && r.class == invOtherProject {
			out = append(out, r.token)
		}
	}
	return out
}

// --- checks ------------------------------------------------------------------

// invRawLine is one raw.jsonl line, decoded into the fields the checks read.
type invRawLine struct {
	Type    string `json:"type"`
	Content string `json:"content"`
}

// capturedTokens returns every turn of ours raw.jsonl holds, in order, with
// duplicates kept.
func capturedTokens(t *testing.T, rawPath string) []string {
	t.Helper()
	f, err := os.Open(rawPath)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	reader := bufio.NewReaderSize(f, 1<<20)
	var out []string
	for {
		line, err := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var entry invRawLine
			require.NoError(t, json.Unmarshal(line, &entry), "raw.jsonl line is JSON: %.200s", line)
			if (entry.Type == "user" || entry.Type == "assistant") && strings.HasPrefix(entry.Content, "INV-TURN-") {
				out = append(out, entry.Content)
			}
		}
		if err != nil {
			break
		}
	}
	return out
}

type invSnapshot struct {
	offset  int64
	raw     []byte
	held    bool
	logMark int
}

func (w *invWorld) snapshot() invSnapshot {
	state, err := ReadRecordingStateFile(w.sessionPath)
	require.NoError(w.t, err)
	raw, err := os.ReadFile(w.rawPath())
	require.NoError(w.t, err)
	return invSnapshot{offset: state.SourceOffset, raw: raw, held: state.SourceRejected, logMark: w.logs.mark()}
}

func (w *invWorld) fail(format string, args ...any) {
	w.t.Helper()
	var logs []string
	for _, rec := range w.logs.since(w.t, 0) {
		logs = append(logs, fmt.Sprintf("%s %s %v%v", rec.Level, rec.Msg, rec.fields["error"], rec.fields["err"]))
	}
	if len(logs) > 12 {
		logs = logs[len(logs)-12:]
	}
	w.t.Fatalf("%s\nops so far:\n  %s\nlast logs:\n  %s", fmt.Sprintf(format, args...), strings.Join(w.trace, "\n  "), strings.Join(logs, "\n  "))
}

// check asserts every invariant after one op, so a failure names the op that
// broke it rather than the end of the run.
func (w *invWorld) check(before invSnapshot) {
	w.t.Helper()
	state, err := ReadRecordingStateFile(w.sessionPath)
	require.NoError(w.t, err)
	logs := w.logs.since(w.t, before.logMark)
	got := capturedTokens(w.t, w.rawPath())

	// boundary: another project's turns never reach raw.jsonl
	for _, token := range w.otherProjectTokens() {
		if slices.Contains(got, token) {
			w.fail("boundary: a turn taken in another project reached raw.jsonl: %s", token)
		}
	}

	if state.SourceRejected {
		if !before.held && w.cov != nil {
			w.cov.mu.Lock()
			w.cov.held++
			w.cov.mu.Unlock()
		}
		if w.holdIndex() < 0 {
			w.fail("conservation: the recording was held back, but every turn of it began in the repo (reason %q)", state.SourceRejectedReason)
		}
		if !before.held {
			// never a silent stop: the hold says so at warning level, with counts
			warned := false
			for _, rec := range logs {
				if rec.Msg == "session_source_not_captured" && rec.Level == "WARN" && rec.Session == w.sessionID {
					if _, ok := rec.number("entries_not_captured"); ok {
						warned = true
					}
				}
			}
			if !warned { // logged by the op that held it, not some earlier one
				w.fail("silent stop: the recording was held back with no WARN session_source_not_captured carrying entries_not_captured")
			}
		} else {
			now, err := os.ReadFile(w.rawPath())
			require.NoError(w.t, err)
			if !bytes.Equal(now, before.raw) {
				w.fail("a held-back recording's raw.jsonl changed")
			}
		}
		if len(got) != 0 {
			w.fail("a held-back recording published turns: %v", got)
		}
		return
	}

	if w.staleCursor {
		return // the cursor still names the truncated file: nothing has read the new one
	}
	// cursors: monotonic, inside the file, on a record boundary, never inside
	// a record still being written
	cursor := state.SourceOffset
	if !w.rewritten && cursor < before.offset {
		w.fail("cursor moved back from %d to %d", before.offset, cursor)
	}
	if cursor > w.size() {
		w.fail("cursor %d is past the end of the complete transcript (%d bytes)", cursor, w.size())
	}
	if cursor > 0 && w.file[cursor-1] != '\n' {
		w.fail("cursor %d is not on a record boundary", cursor)
	}

	// conservation: every turn read is in raw.jsonl exactly once, in order
	want := w.expectedTokens(cursor)
	if !slices.Equal(got, want) {
		w.fail("conservation at cursor %d:\n  raw.jsonl holds %v\n  want          %v", cursor, got, want)
	}
}

// warnedNotCaptured reports whether this recording logged, at warning level,
// that it did not capture what it read, and how much.
func (w *invWorld) warnedNotCaptured() bool {
	for _, rec := range w.logs.since(w.t, 0) {
		if rec.Msg == "session_source_not_captured" && rec.Level == "WARN" && rec.Session == w.sessionID {
			if _, ok := rec.number("entries_not_captured"); ok {
				return true
			}
		}
	}
	return false
}

// skipsLogged sums records_skipped over every session_source_other_project_skipped
// line for this recording.
func (w *invWorld) skipsLogged() int {
	total := 0
	for _, rec := range w.logs.since(w.t, 0) {
		if rec.Msg == "session_source_other_project_skipped" && rec.Session == w.sessionID {
			n, ok := rec.number("records_skipped")
			if !ok {
				w.fail("session_source_other_project_skipped without a numeric records_skipped: %v", rec.fields)
			}
			total += int(n)
		}
	}
	return total
}

// drain finishes what Claude was writing and runs hooks until the transcript
// is read to its end, then checks the end state: everything read, every turn
// of the recording written once, every turn in another project counted.
func (w *invWorld) drain() {
	w.t.Helper()
	w.completeWrite()
	for range 6 {
		before := w.snapshot()
		if before.held || before.offset == w.size() {
			break
		}
		w.trace = append(w.trace, "drain: hook")
		capture, err := w.hookCapture()
		if err != nil {
			w.fail("drain hook: %v", err)
		}
		w.trace[len(w.trace)-1] += " -> " + capture.Status
		w.check(before)
	}
	state, err := ReadRecordingStateFile(w.sessionPath)
	require.NoError(w.t, err)
	if state.SourceRejected {
		return
	}
	if w.holdIndex() >= 0 && !w.warnedNotCaptured() {
		// a recording that began outside the repo is not captured, by design,
		// but it must say so, at warning level, with how much it did not capture
		w.fail("silent stop: the recording began outside the repo (%s) and captured nothing, with no WARN session_source_not_captured carrying entries_not_captured",
			w.records[w.holdIndex()].place)
	}
	if state.SourceOffset != w.size() {
		w.fail("capture stopped at byte %d of %d with no hold-back: the rest was never read", state.SourceOffset, w.size())
	}
	if w.holdIndex() >= 0 {
		w.fail("the recording began outside the repo, yet it was captured to the end instead of held back")
	}
	logged, want := w.skipsLogged(), w.expectedSkips(w.size())
	if w.rewritten && logged < want || !w.rewritten && logged != want {
		w.fail("accounting: %d turns in another project were left out, %d were logged as skipped", want, logged)
	}
}

// deleteDir deletes a place's folder. A folder outside the repo takes its
// project markers with it, so capture can no longer tell a plain folder from
// a checkout and passes over its turns as another project's (inOtherProject
// fails closed): those no capture has read yet count as such from now on.
// One inside the repo is still the repo's.
func (w *invWorld) deleteDir(name string) {
	w.t.Helper()
	require.NoError(w.t, os.RemoveAll(w.place(name).dir))
	w.gone[name] = true
	if w.place(name).class != invPlain {
		return
	}
	state, err := ReadRecordingStateFile(w.sessionPath)
	require.NoError(w.t, err)
	read := state.SourceOffset
	if w.staleCursor {
		read = 0 // the cursor names the truncated file: nothing of this one was read
	}
	for i := range w.records {
		if r := &w.records[i]; r.place == name && r.end > read {
			r.class = invOtherProject
		}
	}
}

// --- the random sequence -----------------------------------------------------

type invOp int

const (
	opTurn invOp = iota
	opTurnInTwoWrites
	opScreenshotTurn
	opCompact
	opHook
	opTwinHooks
	opDaemon
	opDaemonStaleStat
	opRotate
	opDeleteDir
)

var invOpWeights = []struct {
	op     invOp
	weight int
}{
	{opTurn, 32}, {opHook, 20}, {opTwinHooks, 6}, {opDaemon, 8}, {opDaemonStaleStat, 4},
	{opTurnInTwoWrites, 6}, {opCompact, 3}, {opRotate, 3}, {opDeleteDir, 3}, {opScreenshotTurn, 1},
}

func pickOp(r *rand.Rand) invOp {
	total := 0
	for _, w := range invOpWeights {
		total += w.weight
	}
	n := r.IntN(total)
	for _, w := range invOpWeights {
		if n < w.weight {
			return w.op
		}
		n -= w.weight
	}
	return opTurn
}

// pickPlace picks where the session stands for its next turn. A recording's
// first turn is in the repo four times in five, so most runs exercise the
// long capture rather than the hold-back.
func (w *invWorld) pickPlace(r *rand.Rand) string {
	first := true
	for _, rec := range w.records {
		if rec.inRecording {
			first = false
			break
		}
	}
	var choices []invPlace
	for _, p := range w.places {
		if !w.gone[p.name] && (!first || r.IntN(5) == 0 || p.class == invOwned) {
			choices = append(choices, p)
		}
	}
	return choices[r.IntN(len(choices))].name
}

// lastPlace is where the session stood for its latest record of this
// recording; the repo when it has none.
func (w *invWorld) lastPlace() string {
	for i := len(w.records) - 1; i >= 0; i-- {
		if w.records[i].inRecording && !w.gone[w.records[i].place] {
			return w.records[i].place
		}
	}
	return "repo"
}

// invCoverage counts which ops the fixed seeds ran and which statuses the
// capture ended with, so a change to the generator that stops exercising a
// path fails instead of passing vacuously.
type invCoverage struct {
	mu       sync.Mutex
	ops      map[invOp]int
	statuses map[string]int
	classes  map[invClass]int
	held     int
}

func newInvCoverage() *invCoverage {
	return &invCoverage{ops: map[invOp]int{}, statuses: map[string]int{}, classes: map[invClass]int{}}
}

func (c *invCoverage) count(op invOp, status string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ops[op]++
	if status != "" {
		c.statuses[status]++
	}
}

// require fails when the fixed seeds left a path unexercised.
func (c *invCoverage) require(t *testing.T) {
	t.Helper()
	for _, w := range invOpWeights {
		require.Positive(t, c.ops[w.op], "no fixed seed ran op %d; the generator no longer reaches it", w.op)
	}
	for _, status := range []string{HookStatusOK, "no-new-entries", HookStatusUnsettled} {
		require.Positive(t, c.statuses[status], "no fixed seed ended a capture with %q", status)
	}
	for _, class := range []invClass{invOwned, invPlain, invOtherProject} {
		require.Positive(t, c.classes[class], "no fixed seed took a turn in a %v folder", class)
	}
	require.Positive(t, c.held, "no fixed seed held a recording back")
}

// step runs one op and checks every invariant after it.
func (w *invWorld) step(r *rand.Rand, op invOp, screenshotLeft *bool) {
	w.t.Helper()
	before := w.snapshot()
	note := func(format string, args ...any) { w.trace = append(w.trace, fmt.Sprintf(format, args...)) }
	status, traced := "", len(w.trace)
	defer func() {
		if w.cov != nil && len(w.trace) > traced { // an op that found nothing to do noted nothing
			w.cov.count(op, status)
		}
	}()
	switch op {
	case opTurn:
		place := w.pickPlace(r)
		note("turn in %s", place)
		w.turn(place)
	case opTurnInTwoWrites:
		place := w.pickPlace(r)
		note("turn in %s, first half written", place)
		w.turnInTwoWrites(place)
	case opScreenshotTurn:
		if !*screenshotLeft {
			return
		}
		*screenshotLeft = false
		place := w.pickPlace(r)
		note("turn with a 1.2 MB screenshot in %s", place)
		w.screenshotTurn(place)
	case opCompact:
		place := w.lastPlace()
		if w.place(place).class == invOtherProject {
			return // its records carry no turn, so a skip count could not name them
		}
		note("compaction in %s", place)
		w.compact(place)
	case opHook:
		note("hook")
		capture, err := w.hookCapture()
		if err != nil {
			w.fail("hook: %v", err)
		}
		status = capture.Status
		w.trace[len(w.trace)-1] += " -> " + capture.Status
	case opTwinHooks:
		note("twin hooks at once (user- and project-level entries)")
		var wg sync.WaitGroup
		errs := make([]error, 2)
		w.staleCursor = false
		for i := range 2 {
			wg.Go(func() { _, errs[i] = w.runHook() })
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				w.fail("twin hook: %v", err)
			}
		}
	case opDaemon:
		note("daemon catch-up (a freshly restarted daemon)")
		capture, _, err := w.daemonCapture(int64(len(w.file)))
		if err != nil {
			w.fail("daemon catch-up: %v", err)
		}
		status = capture.Status
		w.trace[len(w.trace)-1] += " -> " + capture.Status
	case opDaemonStaleStat:
		size := int64(len(w.file))
		place := w.pickPlace(r)
		note("daemon stats the transcript, then a turn lands in %s before its read", place)
		w.turn(place)
		capture, _, err := w.daemonCapture(size)
		if err != nil {
			w.fail("daemon catch-up: %v", err)
		}
		status = capture.Status
		w.trace[len(w.trace)-1] += " -> " + capture.Status
		if capture.ToOffset > size {
			w.fail("the daemon committed bytes past the size it saw settle: %d > %d", capture.ToOffset, size)
		}
	case opRotate:
		note("transcript replaced by a copy of itself")
		w.rotate()
	case opDeleteDir:
		var used []string
		for _, rec := range w.records {
			if p := w.place(rec.place); rec.inRecording && p.deletable && !w.gone[p.name] && !slices.Contains(used, p.name) {
				used = append(used, p.name)
			}
		}
		if len(used) == 0 {
			return
		}
		name := used[r.IntN(len(used))]
		note("folder %s deleted after the session stood there", name)
		w.deleteDir(name)
	}
	w.check(before)
}

// invSeeds are the sequences every run replays, plus two new ones a run
// prints when it fails. OX_CAPTURE_SEED=<n> replays one.
func invSeeds(t *testing.T) []uint64 {
	if s := os.Getenv("OX_CAPTURE_SEED"); s != "" {
		seed, err := strconv.ParseUint(s, 10, 64)
		require.NoError(t, err)
		return []uint64{seed}
	}
	seeds := []uint64{1, 2, 3, 5, 8, 13, 21, 34, 55, 89, 144, 233}
	if testing.Short() {
		return seeds[:3]
	}
	return append(seeds, uint64(time.Now().UnixNano()), rand.Uint64())
}

// TestCaptureConservesEveryTurnOverRandomSessions is the model-based test:
// random sessions, each op checked against the reference model.
//
//   - Conservation: raw.jsonl holds every turn of the recording read so far,
//     in order, exactly once; another project's turns are left out and each is
//     counted in session_source_other_project_skipped. Nothing is dropped.
//   - Boundary: a turn whose cwd is in another git checkout or Ox project,
//     nested in the repo or reached through a symlink, never reaches raw.jsonl.
//   - Never a silent stop: a recording held back logs WARN
//     session_source_not_captured with entries_not_captured, and only when
//     the recording began outside the repo (an earlier recording's turns in
//     the repo do not vouch for it).
//   - Cursors: never back, never past a complete record, never mid-record,
//     across twin hooks, a restarted daemon's catch-up, a daemon whose stat
//     went stale, a partial trailing record, and a transcript replaced under
//     the reader.
func TestCaptureConservesEveryTurnOverRandomSessions(t *testing.T) {
	if testing.Short() {
		t.Log("short: 3 seeds")
	}
	buildRealClaudeAdapter(t)
	sharedHome := t.TempDir()
	t.Setenv("OX_XDG_ENABLE", "1")
	t.Setenv("HOME", sharedHome)
	t.Setenv("XDG_CACHE_HOME", sharedHome)
	logs := captureLogsAsJSON(t)
	cov := newInvCoverage()
	seeds := invSeeds(t)
	t.Run("seeds", func(t *testing.T) {
		for _, seed := range seeds {
			t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
				t.Parallel()
				r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
				mode := startMode(r.IntN(2))
				prefix := prefixKind(r.IntN(3))
				w := newInvWorld(t, strconv.FormatUint(seed, 16), mode, prefix, logs)
				if seed < 1000 { // only the fixed seeds count, so coverage cannot depend on luck
					w.cov = cov
				}
				w.trace = append(w.trace, fmt.Sprintf("seed=%d (replay: OX_CAPTURE_SEED=%d) start=%v prefix=%v", seed, seed, mode, prefix))
				screenshotLeft := true
				for range 36 {
					w.step(r, pickOp(r), &screenshotLeft)
				}
				w.drain()
			})
		}
	})
	if len(seeds) > 3 && !t.Failed() {
		cov.require(t)
	}
}

func (m startMode) String() string  { return [...]string{"named", "discovered"}[m] }
func (p prefixKind) String() string { return [...]string{"none", "in-repo", "elsewhere"}[p] }

// --- scripted edge cases -------------------------------------------------------

// act runs one scripted op and checks every invariant after it.
func (w *invWorld) act(note string, fn func()) {
	w.t.Helper()
	before := w.snapshot()
	w.trace = append(w.trace, note)
	fn()
	w.check(before)
}

func (w *invWorld) hookAct() {
	w.t.Helper()
	w.act("hook", func() {
		capture, err := w.hookCapture()
		if err != nil {
			w.fail("hook: %v", err)
		}
		w.trace[len(w.trace)-1] += " -> " + capture.Status
	})
}

func (w *invWorld) turnAct(place string) {
	w.t.Helper()
	w.act("turn in "+place, func() { w.turn(place) })
}

// TestCaptureEdgeInputs drives each input that has broken capture, or could,
// through the same model and checks as the random sessions, one at a time so
// a failure names the input.
func TestCaptureEdgeInputs(t *testing.T) {
	tests := []struct {
		name   string
		mode   startMode
		prefix prefixKind
		script func(w *invWorld)
	}{
		{"an empty transcript, then a first turn", startNamed, prefixNone, func(w *invWorld) {
			w.hookAct()
			w.act("daemon catch-up", func() { _, _, _ = w.daemonCapture(w.size()) })
			w.turnAct("repo")
			w.hookAct()
		}},
		{"an empty transcript found by the hook's lookup", startDiscovered, prefixNone, func(w *invWorld) {
			w.hookAct()
			w.turnAct("repo")
			w.hookAct()
		}},
		{"a record over 1 MiB (a pasted screenshot)", startNamed, prefixNone, func(w *invWorld) {
			w.turnAct("repo")
			w.act("turn with a screenshot", func() { w.screenshotTurn("subdir") })
			w.turnAct("elsewhere")
			w.hookAct()
		}},
		{"a partial trailing record is left for the next read", startNamed, prefixNone, func(w *invWorld) {
			w.turnAct("repo")
			w.act("turn, first half written", func() { w.turnInTwoWrites("subdir") })
			w.hookAct()
			w.act("daemon catch-up", func() { _, _, _ = w.daemonCapture(w.size()) })
			w.act("second half written", w.completeWrite)
			w.hookAct()
		}},
		{"a cwd that is a symlink into the repo", startNamed, prefixNone, func(w *invWorld) {
			w.turnAct("link-into-repo")
			w.turnAct("elsewhere")
			w.hookAct()
		}},
		{"a cwd that is a symlink out of the repo", startNamed, prefixNone, func(w *invWorld) {
			w.turnAct("repo")
			w.turnAct("link-out")
			w.hookAct()
		}},
		{"a cwd that is a symlink into another clone", startNamed, prefixNone, func(w *invWorld) {
			w.turnAct("repo")
			w.turnAct("link-to-other-clone")
			w.turnAct("repo")
			w.hookAct()
		}},
		{"cwds deleted after the turn, before it is read", startNamed, prefixNone, func(w *invWorld) {
			w.turnAct("repo")
			w.turnAct("tmp-scratch")
			w.turnAct("build-scratch")
			w.act("both folders deleted", func() {
				w.deleteDir("tmp-scratch")
				w.deleteDir("build-scratch")
			})
			w.hookAct()
			w.turnAct("repo")
			w.hookAct()
		}},
		{"a nested worktree of this repo is the repo", startNamed, prefixNone, func(w *invWorld) {
			w.turnAct("own-worktree")
			w.turnAct("elsewhere")
			w.turnAct("own-worktree")
			w.hookAct()
		}},
		{"a clone under .context/tmp, and back (the field case)", startDiscovered, prefixNone, func(w *invWorld) {
			w.turnAct("repo")
			w.hookAct()
			w.turnAct("other-clone")
			w.turnAct("other-clone-subdir")
			w.hookAct()
			w.turnAct("repo")
			w.hookAct()
			w.turnAct("elsewhere")
			w.turnAct("other-worktree")
			w.turnAct("other-ox-project")
			w.turnAct("other-checkout")
			w.turnAct("subdir")
			w.hookAct()
		}},
		{"a transcript truncated under the reader, then written again", startNamed, prefixNone, func(w *invWorld) {
			w.turnAct("repo")
			w.turnAct("elsewhere")
			w.hookAct()
			// not checked on its own: the cursor names the old file until a capture reads the new one
			w.trace = append(w.trace, "transcript truncated to nothing")
			w.truncate()
			w.hookAct()
			w.turnAct("repo")
			w.turnAct("subdir")
			w.hookAct()
		}},
		{"a transcript truncated while the session stands outside the repo", startNamed, prefixNone, func(w *invWorld) {
			// the proof that the recording stood in the repo was in the old
			// file's bytes; the recording keeps it, so the outside turn is its own
			w.turnAct("repo")
			w.hookAct()
			w.trace = append(w.trace, "transcript truncated to nothing")
			w.truncate()
			w.turnAct("elsewhere")
			w.turnAct("repo")
			w.hookAct()
		}},
		{"unicode paths", startNamed, prefixNone, func(w *invWorld) {
			w.turnAct("unicode-subdir")
			w.turnAct("unicode-elsewhere")
			w.hookAct()
		}},
		{"a recording whose first turn is in another project is held back", startNamed, prefixNone, func(w *invWorld) {
			w.turnAct("other-clone")
			w.turnAct("repo")
			w.hookAct()
			w.turnAct("repo")
			w.hookAct()
		}},
		{"an earlier recording's turns in the repo do not vouch for this one", startNamed, prefixInRepo, func(w *invWorld) {
			w.turnAct("elsewhere")
			w.turnAct("repo")
			w.hookAct()
		}},
		{"turns resumed from elsewhere are not this recording's", startNamed, prefixElsewhere, func(w *invWorld) {
			w.turnAct("repo")
			w.turnAct("elsewhere")
			w.hookAct()
		}},
	}
	buildRealClaudeAdapter(t)
	sharedHome := t.TempDir()
	t.Setenv("OX_XDG_ENABLE", "1")
	t.Setenv("HOME", sharedHome)
	t.Setenv("XDG_CACHE_HOME", sharedHome)
	logs := captureLogsAsJSON(t)
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			w := newInvWorld(t, fmt.Sprintf("edge%d", i), tt.mode, tt.prefix, logs)
			w.trace = append(w.trace, fmt.Sprintf("start=%v prefix=%v", tt.mode, tt.prefix))
			tt.script(w)
			w.drain()
		})
	}
}
