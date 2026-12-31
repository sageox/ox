package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/paths"
	"github.com/sageox/ox/internal/session"
	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/session/nativeimport"
)

// importQuietPeriod is how long a native file must go untouched before it is
// imported: a session written to in the last half hour may still be running.
const importQuietPeriod = 30 * time.Minute

// lateRecordingStart: ox starts recording within seconds of a session's start,
// so a recording that first saw a native session later than this began on a
// resume or a manual start, and holds only what followed.
const lateRecordingStart = 10 * time.Minute

// importStaleTurn is how long a Codex turn may stay open with no write before
// it counts as interrupted: a Codex killed mid-turn never records the turn's
// end, and its session must not stay "in progress" forever.
const importStaleTurn = 12 * time.Hour

// nativeKey identifies a native session independent of any Ledger name.
type nativeKey struct {
	agent string // canonical adapter name: claude-code or codex
	id    string
}

func keyFor(agent nativeimport.Agent, nativeID string) nativeKey {
	return nativeKey{agent: canonicalImportAgent(string(agent)), id: nativeID}
}

// canonicalImportAgent folds the agent spellings recordings have used
// ("claude", "claude-code", "Claude Code") to one form.
func canonicalImportAgent(agent string) string { return adapters.CanonicalAdapterName(agent) }

// adapterNameFor is the adapter an imported session is read and recorded with.
func adapterNameFor(agent nativeimport.Agent) string { return canonicalImportAgent(string(agent)) }

type liveRecording struct {
	name  string
	start time.Time
}

// importIndex is what the Ledger and this machine already hold. It answers
// "is this native session already in the Ledger, or covered by an ox
// recording?" without reading any transcript.
type importIndex struct {
	protected   map[string]string          // native IDs with pauses, holds or recovery pending, even if mislabeled
	workspaces  map[string][]string        // native ID -> exact roots recorded on this machine
	names       map[string]bool            // sessions/<name> directories in HEAD
	imported    map[nativeKey]string       // native session -> its import's name
	importedTo  map[nativeKey]time.Time    // native session -> last activity the import holds
	recorded    map[nativeKey]string       // native session -> the ox recording that covers it
	recordedAt  map[nativeKey]time.Time    // native session -> when a recording first saw it
	sessionIDs  map[string]string          // ses_ ID, stored or derived -> name
	byAgentID   map[string][]liveRecording // ox agent instance -> recordings named for it
	active      map[nativeKey]string       // native session -> a recording still in progress
	activeFiles map[string]string          // native file -> a recording still in progress
	aborted     *abortedSessions           // recordings the coworker aborted, and their native sessions
}

func newImportIndex() *importIndex {
	return &importIndex{
		protected:   map[string]string{},
		workspaces:  map[string][]string{},
		names:       map[string]bool{},
		imported:    map[nativeKey]string{},
		importedTo:  map[nativeKey]time.Time{},
		recorded:    map[nativeKey]string{},
		recordedAt:  map[nativeKey]time.Time{},
		sessionIDs:  map[string]string{},
		byAgentID:   map[string][]liveRecording{},
		active:      map[nativeKey]string{},
		activeFiles: map[string]string{},
		aborted:     &abortedSessions{},
	}
}

// buildImportIndex reads the Ledger's HEAD tree and metas through git objects,
// never the worktree, so a sparse or dehydrated checkout reads the same, then
// adds this machine's recordings and captures not yet uploaded.
func buildImportIndex(ctx context.Context, projectRoot, ledgerPath, repoID string) (*importIndex, error) {
	return buildImportIndexSince(ctx, projectRoot, ledgerPath, repoID, "")
}

// buildImportIndexSince leaves out Ledger sessions and captures named before
// since, a date such as 2026-12-01; names begin with the date they were made.
func buildImportIndexSince(ctx context.Context, projectRoot, ledgerPath, repoID, since string) (*importIndex, error) {
	idx := newImportIndex()
	names, err := ledgerSessionNames(ctx, ledgerPath)
	if err != nil {
		return nil, err
	}
	names = slices.DeleteFunc(names, func(name string) bool { return name < since })
	for _, name := range names {
		idx.names[name] = true
	}
	metas, err := readLedgerMetas(ctx, ledgerPath, names)
	if err != nil {
		return nil, err
	}
	unreadable := 0
	for _, name := range names {
		meta, ok := metas[name]
		if !ok {
			continue
		}
		if meta == nil {
			unreadable++
			continue
		}
		idx.addMeta(name, meta, repoID)
	}
	if unreadable > 0 {
		// Their sessions cannot be recognized; ox doctor repairs such metas.
		slog.Warn("session import: unreadable Ledger metas", "count", unreadable)
	}
	idx.addLocalCaptures(ctx, projectRoot, ledgerPath, repoID, since)
	return idx, nil
}

func (idx *importIndex) addMeta(name string, meta *lfs.SessionMeta, repoID string) {
	if meta.RepoID == "" {
		meta.RepoID = repoID
	}
	idx.sessionIDs[meta.EffectiveSessionID()] = name
	agent := canonicalImportAgent(meta.AgentType)
	for _, ns := range meta.NativeSessions {
		if ns.ID == "" {
			continue
		}
		key := nativeKey{agent: agent, id: ns.ID}
		// A draft is a live recording's placeholder (ADR-029): the native
		// sessions it names are covered by that recording, never an import.
		if ns.Source == nativeimport.NativeSourceImport && !meta.IsDraft() {
			idx.imported[key] = name
			idx.importedTo[key] = ns.LastSeen
		} else {
			idx.addRecorded(key, name, ns.FirstSeen)
		}
	}
	idx.addAgentName(name, meta.AgentID, meta.CreatedAt)
}

// addAgentName indexes a live recording by its ox agent instance, the last
// segment of every live name, for markers that carry no link. start is the
// recording's own start time; the name's timestamp is only a fallback, since
// ox named recordings in local time before 2026-03-31.
func (idx *importIndex) addAgentName(name, agentID string, start time.Time) {
	if agentID == "" {
		if i := strings.LastIndex(name, "-"); i >= 0 {
			agentID = name[i+1:]
		}
	}
	if !strings.HasPrefix(agentID, "Ox") || len(agentID) != 6 || len(name) < 16 {
		return
	}
	if start.IsZero() {
		parsed, err := time.Parse("2006-01-02T15-04", name[:16])
		if err != nil {
			return
		}
		start = parsed
	}
	idx.byAgentID[agentID] = append(idx.byAgentID[agentID], liveRecording{name: name, start: start.UTC()})
}

// addRecorded notes a recording that covers a native session, keeping the
// earliest time any recording first saw it.
func (idx *importIndex) addRecorded(key nativeKey, name string, firstSeen time.Time) {
	idx.recorded[key] = name
	if firstSeen.IsZero() {
		return
	}
	if at, ok := idx.recordedAt[key]; !ok || firstSeen.Before(at) {
		idx.recordedAt[key] = firstSeen
	}
}

// continuedSinceImport reports a native session that kept going after it was
// imported: the Ledger holds only the part before the import.
func (idx *importIndex) continuedSinceImport(s nativeimport.Session) bool {
	held, ok := idx.importedTo[keyFor(s.Agent, s.NativeID)]
	return ok && !held.IsZero() && s.LastActivity.After(held.Add(time.Minute))
}

// coverageNote says what the Ledger lacks of a session it already holds in
// part. Such a session is never uploaded again; the note keeps the preview
// honest about the missing part.
func (idx *importIndex) coverageNote(s nativeimport.Session, state importState) string {
	key := keyFor(s.Agent, s.NativeID)
	switch state {
	case stateAlreadyImported:
		if !idx.continuedSinceImport(s) {
			return ""
		}
		// A recording naming the session shows when ox saw it again, not
		// that it holds everything since the import: the session may have
		// continued unrecorded first.
		if rec := idx.recorded[key]; rec != "" {
			if at, ok := idx.recordedAt[key]; ok {
				return "continued after it was imported; ox recorded it from " + at.Local().Format("2006-01-02 15:04 MST") + " as " + rec
			}
			return "continued after it was imported; ox also recorded it as " + rec
		}
		return "continued after it was imported; the later part is not in the Ledger"
	case stateRecordedLive:
		if at, ok := idx.recordedAt[key]; ok && at.After(s.StartedAt.Add(lateRecordingStart)) {
			return "ox recorded it only from " + at.Local().Format("2006-01-02 15:04 MST") +
				"; the part before that is not in the Ledger"
		}
	}
	return ""
}

// addLocalCaptures covers recordings this machine has not uploaded yet: active
// recordings (in progress) and captures still waiting in the session caches.
func (idx *importIndex) addLocalCaptures(ctx context.Context, projectRoot, ledgerPath, repoID, since string) {
	ledgerSessions := filepath.Join(ledgerPath, ".sageox", "cache", "sessions")
	markers, err := session.LoadRecordingMarkers(projectRoot)
	if err != nil {
		// An unreadable local registry must not lose existing coverage checks.
		states, _ := session.LoadAllRecordingStates(projectRoot)
		for _, st := range states {
			markers = append(markers, session.RecordingMarker{State: st})
		}
	}
	ghosts := map[string]bool{}
	cacheTrusted := sync.OnceValue(func() bool {
		tracked, err := gitutil.PathTracked(ctx, ledgerPath, ":(icase).sageox/cache/sessions")
		return err == nil && !tracked
	})
	for _, marker := range markers {
		st := marker.State
		name := filepath.Base(st.SessionPath)
		agent := canonicalImportAgent(st.AdapterName)
		seen := []lfs.NativeSession{{ID: st.AgentSessionID, FirstSeen: st.StartedAt}}
		seen = append(seen, st.NativeSessions...)
		// The Ledger and legacy sessions/ can contain markers planted by
		// another writer. Require the local start registry and the actual
		// untracked cache directory, never a marker's claimed path alone.
		if marker.Started && !st.SourceRejected && filepath.Dir(marker.Dir) == ledgerSessions &&
			cacheTrusted() && paths.CheckNoSymlinksBelow(ledgerPath, marker.Dir) == nil {
			// Import reads native turns without the recording's pause mask.
			// A held recording or a pending final drain also owns its turns,
			// even if a leaked CLAUDECODE mislabeled the native adapter.
			protected := st.IsSuspended() || st.PauseCount != 0 || st.InheritedPause ||
				len(session.BuildSegmentRanges(st.Lifecycle)) != 0 || st.FinalDrainPending ||
				st.CursorFinalDrainPending || st.RecordedManualPublishing() || session.IsHeld(marker.Dir)
			for _, ns := range seen {
				if ns.ID == "" {
					continue
				}
				if protected {
					idx.protected[ns.ID] = name
				}
				if st.WorkspacePath != "" {
					idx.workspaces[ns.ID] = append(idx.workspaces[ns.ID], st.WorkspacePath)
				}
			}
			if !protected && emptyImportRecording(marker) {
				ghosts[marker.Dir] = true
				continue
			}
		}
		for _, ns := range seen {
			if ns.ID == "" {
				continue
			}
			key := nativeKey{agent: agent, id: ns.ID}
			if st.StoppedAt == nil {
				idx.active[key] = name
			} else {
				idx.addRecorded(key, name, ns.FirstSeen)
			}
		}
		if st.SessionFile != "" && st.StoppedAt == nil {
			idx.activeFiles[filepath.Clean(st.SessionFile)] = name
		}
		if st.SessionID != "" {
			idx.sessionIDs[st.SessionID] = name
		}
		idx.addAgentName(name, st.AgentID, st.StartedAt)
	}
	dirs := []string{ledgerSessions}
	if repoID != "" {
		dirs = append(dirs, filepath.Join(paths.SessionCacheDir(repoID), "sessions"))
		for _, d := range paths.AlternateSessionCacheDirs(repoID) {
			dirs = append(dirs, filepath.Join(d, "sessions"))
		}
	}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			folder := filepath.Join(dir, e.Name())
			if e.IsDir() && !ghosts[folder] && e.Name() >= since {
				idx.addCapture(e.Name(), filepath.Join(folder, "raw.jsonl"))
			}
		}
	}
}

// An empty, abandoned recording proves location but covers no conversation.
// Its raw header may already name the native session even without a turn.
func emptyImportRecording(marker session.RecordingMarker) bool {
	st := marker.State
	if st.EntryCount != 0 {
		return false
	}
	if st.StoppedAt == nil {
		last := st.StartedAt
		if st.LastHookAt != nil && st.LastHookAt.After(last) {
			last = *st.LastHookAt
		}
		if st.IsAgentAlive() || time.Since(last) < session.GhostGracePeriod {
			return false
		}
	}
	kind := session.ClassifyRawFile(filepath.Join(marker.Dir, "raw.jsonl"))
	return kind == session.RawMissing || kind == session.RawHeaderOnly
}

// addCapture reads a pending capture's header and footers, the crash-safe
// carriers of its ses_ ID and native sessions, without reading its entries.
func (idx *importIndex) addCapture(name, rawPath string) {
	capture, ok := readCaptureIdentity(rawPath)
	if !ok {
		return
	}
	if capture.sessionID != "" {
		idx.sessionIDs[capture.sessionID] = name
	}
	idx.addAgentName(name, "", capture.started)
	for _, ns := range capture.natives {
		if ns.ID != "" {
			idx.addRecorded(nativeKey{agent: capture.agent, id: ns.ID}, name, ns.FirstSeen)
		}
	}
}

// captureIdentity is what a capture's header and footers say about it.
type captureIdentity struct {
	agent     string // canonical; empty when the header names none
	sessionID string
	started   time.Time
	natives   []lfs.NativeSession
}

// readCaptureIdentity reads a local capture's header and footers. It reports
// false for a pointer or an unreadable file; a header that does not parse
// yields an empty identity.
func readCaptureIdentity(rawPath string) (captureIdentity, bool) {
	var capture captureIdentity
	if lfs.IsPointerFile(rawPath) {
		return capture, false
	}
	first, footers, err := headerAndFooters(rawPath)
	if err != nil {
		return capture, false
	}
	var header struct {
		Metadata *session.StoreMeta `json:"metadata"`
	}
	if json.Unmarshal(first, &header) == nil && header.Metadata != nil {
		capture.agent = canonicalImportAgent(header.Metadata.AgentType)
		capture.started = header.Metadata.CreatedAt
		capture.sessionID = header.Metadata.SessionID
		capture.natives = append(capture.natives, header.Metadata.NativeSessions...)
	}
	// Footers carry native sessions recorded after the header was written.
	// They merge field by field, so one without native_sessions hides none;
	// they name no agent, so the header's applies.
	for _, line := range footers {
		var footer struct {
			NativeSessions []lfs.NativeSession `json:"native_sessions"`
		}
		if json.Unmarshal(line, &footer) == nil {
			capture.natives = append(capture.natives, footer.NativeSessions...)
		}
	}
	return capture, true
}

// headerAndFooters returns a capture's first line and the footer records that
// end it, reading only the head and the tail.
func headerAndFooters(path string) ([]byte, [][]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("not a regular file")
	}
	first, err := bufio.NewReaderSize(io.LimitReader(f, 4<<20), 64*1024).ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, nil, err
	}
	const tailSize = 256 * 1024
	offset := max(info.Size()-tailSize, 0)
	tail := make([]byte, info.Size()-offset)
	if _, err := f.ReadAt(tail, offset); err != nil && !errors.Is(err, io.EOF) {
		return nil, nil, err
	}
	lines := bytes.Split(bytes.TrimRight(tail, "\n"), []byte("\n"))
	var footers [][]byte
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		var record struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(line, &record) != nil || record.Type != "footer" {
			break
		}
		footers = append(footers, line)
	}
	return bytes.TrimSpace(first), footers, nil
}

// ledgerSessionNames lists the session directories in the Ledger's HEAD.
func ledgerSessionNames(ctx context.Context, ledgerPath string) ([]string, error) {
	if !ledgerHasHead(ctx, ledgerPath) {
		return nil, nil
	}
	out, err := exec.CommandContext(ctx, "git", "-C", ledgerPath, "ls-tree", "-z", "-d", "--name-only", "HEAD", "sessions/").Output()
	if err != nil {
		return nil, fmt.Errorf("list Ledger sessions: %w", err)
	}
	var names []string
	for _, p := range strings.Split(string(out), "\x00") {
		if name := strings.TrimPrefix(p, "sessions/"); name != "" && name != p {
			names = append(names, name)
		}
	}
	return names, nil
}

func ledgerHasHead(ctx context.Context, ledgerPath string) bool {
	// git reads -C "" as the current directory, which is not the Ledger.
	if ledgerPath == "" {
		return false
	}
	return exec.CommandContext(ctx, "git", "-C", ledgerPath, "rev-parse", "--verify", "--quiet", "HEAD").Run() == nil
}

// readLedgerMetas reads HEAD:sessions/<name>/meta.json for every name in one
// git cat-file process. A missing meta is absent from the result; an
// unreadable one maps to nil.
func readLedgerMetas(ctx context.Context, ledgerPath string, names []string) (map[string]*lfs.SessionMeta, error) {
	out := map[string]*lfs.SessionMeta{}
	if len(names) == 0 {
		return out, nil
	}
	objects := make([]string, len(names))
	for i, name := range names {
		objects[i] = "HEAD:sessions/" + name + "/meta.json"
	}
	metas, err := catFileMetas(ctx, ledgerPath, objects)
	if err != nil {
		return nil, err
	}
	for i, name := range names {
		if meta, found := metas[i]; found {
			out[name] = meta
		}
	}
	return out, nil
}

// errLedgerHistoryFetch reports that git could not fetch a Ledger object from
// its remote (for example a blobless clone whose promisor remote is unreachable
// or rejected credentials).
var errLedgerHistoryFetch = errors.New("could not fetch Ledger history")

// catFileMetas reads each meta.json object in one git cat-file process. A
// missing object is absent from the result; an unreadable one maps to nil.
func catFileMetas(ctx context.Context, ledgerPath string, objects []string) (map[int]*lfs.SessionMeta, error) {
	out := map[int]*lfs.SessionMeta{}
	var input bytes.Buffer
	for _, object := range objects {
		fmt.Fprintln(&input, object)
	}
	args := append([]string{"-C", ledgerPath}, gitutil.GitHTTPTimeoutFlags()...)
	args = append(args, "cat-file", "--batch")
	cmd := gitutil.NewNetworkCmd(ctx, args...)
	cmd.Stdin = &input
	stdout, err := cmd.Output()
	if err != nil {
		return nil, classifyCatFileError(err)
	}
	rd := bufio.NewReader(bytes.NewReader(stdout))
	for i := range objects {
		header, err := rd.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("read Ledger metas: %w", err)
		}
		// A missing object echoes the requested name, which may hold spaces;
		// a found one ends with its numeric size, never "missing".
		if strings.HasSuffix(strings.TrimRight(header, "\n"), " missing") {
			continue
		}
		fields := strings.Fields(header)
		if len(fields) != 3 {
			return nil, fmt.Errorf("read Ledger metas: unexpected %q", strings.TrimSpace(header))
		}
		var size int
		if _, err := fmt.Sscan(fields[2], &size); err != nil {
			return nil, fmt.Errorf("read Ledger metas: %w", err)
		}
		blob := make([]byte, size+1) // content plus the trailing newline
		if _, err := io.ReadFull(rd, blob); err != nil {
			return nil, fmt.Errorf("read Ledger metas: %w", err)
		}
		var meta lfs.SessionMeta
		if json.Unmarshal(blob[:size], &meta) != nil {
			out[i] = nil
			continue
		}
		out[i] = &meta
	}
	return out, nil
}

// classifyCatFileError distinguishes a failed promisor fetch on a partial
// clone from a damaged local Ledger so import can point the coworker at their
// connection and sign-in instead of ox doctor.
func classifyCatFileError(err error) error {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		stderr := gitutil.SanitizeOutput(strings.TrimSpace(string(exitErr.Stderr)))
		if isPromisorFetchError(stderr) {
			return fmt.Errorf("%w: %s", errLedgerHistoryFetch, stderr)
		}
		if stderr != "" {
			return fmt.Errorf("read Ledger metas: %s: %w", stderr, err)
		}
	}
	return fmt.Errorf("read Ledger metas: %w", err)
}

func isPromisorFetchError(stderr string) bool {
	lower := strings.ToLower(stderr)
	for _, marker := range []string{
		"promisor remote",
		"could not read from remote repository",
		"unable to access",
		"authentication failed",
		"terminal prompts disabled",
		"remote did not send all necessary objects",
		"the remote end hung up unexpectedly",
		"could not read username",
		"could not read password",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// ledgerDiscards reads the recordings an older ox aborted from the Ledger's
// history: abort removes a published draft placeholder with a
// "session-draft: discard <name>" commit, and the placeholder's meta.json in
// the commit's parent names the recording's ses_ ID. An ox that kept no
// abort record still left that commit, so the import can honor the abort.
// A meta that history no longer holds, as in a shallow clone, is skipped.
func ledgerDiscards(ctx context.Context, ledgerPath string) (*abortedSessions, error) {
	out := newAbortedSessions()
	if ledgerPath == "" || !ledgerHasHead(ctx, ledgerPath) {
		return out, nil
	}
	const prefix = "session-draft: discard "
	log, err := gitutil.RunGit(ctx, ledgerPath, "log", "--format=%H %cI %s", "--fixed-strings", "--grep="+prefix)
	if err != nil {
		return nil, fmt.Errorf("read Ledger history: %w", err)
	}
	type discard struct {
		name string
		at   time.Time
	}
	var discards []discard
	var objects []string
	for _, line := range strings.Split(log, "\n") {
		fields := strings.SplitN(strings.TrimSpace(line), " ", 3)
		if len(fields) != 3 || !strings.HasPrefix(fields[2], prefix) {
			continue
		}
		name := strings.TrimPrefix(fields[2], prefix)
		at, err := time.Parse(time.RFC3339, fields[1])
		if err != nil || session.ValidateDraftSessionName(name) != nil {
			continue
		}
		discards = append(discards, discard{name: name, at: at.UTC()})
		objects = append(objects, fields[0]+"^:sessions/"+name+"/meta.json")
	}
	if len(objects) == 0 {
		return out, nil
	}
	metas, err := catFileMetas(ctx, ledgerPath, objects)
	if err != nil {
		return nil, err
	}
	for i, d := range discards {
		meta := metas[i]
		if meta == nil {
			continue
		}
		entry := abortedSession{Recording: d.name, AbortedAt: d.at}
		if _, ok := out.Names[d.name]; !ok {
			out.Names[d.name] = entry
		}
		if id := meta.EffectiveSessionID(); id != "" {
			if _, ok := out.Recordings[id]; !ok {
				out.Recordings[id] = entry
			}
		}
		for _, n := range nativeSessionsOfMeta(meta) {
			if _, ok := out.Sessions[n.id]; !ok {
				native := entry
				native.Agent = n.agent
				out.Sessions[n.id] = native
			}
		}
	}
	return out, nil
}

// importState is a candidate's classification, in the order the checks run.
type importState string

const (
	stateReady           importState = "ready"
	stateIneligible      importState = "ineligible"
	stateInProgress      importState = "in_progress"
	stateAlreadyImported importState = "already_imported"
	stateRecordedLive    importState = "recorded_live"
	stateNeedsSummarizer importState = "needs_summarizer"
	stateNotShared       importState = "not_shared"
	stateAborted         importState = "aborted"
)

// classify applies checks 4 to 6 to an in-scope session with a conversation.
// It returns the state and, for recorded_live and already_imported, the Ledger
// session that covers it; for in_progress and aborted, the reason.
func (idx *importIndex) classify(s nativeimport.Session, now time.Time) (importState, string) {
	key := keyFor(s.Agent, s.NativeID)
	switch {
	case s.InFlight && now.Sub(s.ModTime) < importStaleTurn:
		if s.Agent == nativeimport.AgentAntigravity {
			return stateInProgress, "an Antigravity turn is still in flight"
		}
		return stateInProgress, "a Codex turn is still in flight"
	case now.Sub(s.ModTime) < importQuietPeriod:
		return stateInProgress, "changed in the last 30 minutes"
	case idx.active[key] != "":
		return stateInProgress, "ox is recording it: " + idx.active[key]
	case idx.activeFiles[filepath.Clean(s.Path)] != "":
		return stateInProgress, "ox is recording it: " + idx.activeFiles[filepath.Clean(s.Path)]
	}
	name := nativeimport.Name(s.Agent, s.NativeID, s.StartedAt)
	if idx.names[name] {
		return stateAlreadyImported, name
	}
	if existing := idx.imported[key]; existing != "" {
		return stateAlreadyImported, existing
	}
	if existing := idx.recorded[key]; existing != "" {
		return stateRecordedLive, existing
	}
	if existing := idx.protected[s.NativeID]; existing != "" {
		return stateRecordedLive, existing
	}
	if existing := idx.markerMatch(s); existing != "" {
		return stateRecordedLive, existing
	}
	if a, ok := idx.abortedMatch(s); ok {
		if a.Deleted {
			return stateAborted, "you deleted its recording on " + a.AbortedAt.Local().Format("2006-01-02")
		}
		if a.Removed {
			return stateAborted, "you removed it from the Ledger on " + a.AbortedAt.Local().Format("2006-01-02")
		}
		return stateAborted, "you aborted its recording on " + a.AbortedAt.Local().Format("2006-01-02")
	}
	return stateReady, ""
}

// abortedMatch recognizes a session the coworker discarded by aborting a
// recording of it: by its native ID, by the aborted recording's link in its
// transcript (its ses_ link, or the name link an older ox wrote, as
// markerMatch reads them), or by ox's own abort result for one of its
// recordings, which an ox that kept no record still wrote into the
// transcript. It runs after the checks that say what the Ledger already
// holds, and matches the native ID alone, so an agent spelled differently by
// another recording can never reopen a discarded session. Of several matches the
// strongest answers, so a later delete never weakens an abort.
func (idx *importIndex) abortedMatch(s nativeimport.Session) (abortedSession, bool) {
	var match abortedSession
	found := false
	take := func(a abortedSession, ok bool) {
		if ok && (!found || a.supersedes(match)) {
			match, found = a, true
		}
	}
	a, ok := idx.aborted.Sessions[s.NativeID]
	take(a, ok)
	for _, m := range s.Markers {
		if id := m.SessionID(); id != "" {
			a, ok = idx.aborted.Recordings[id]
			take(a, ok)
		}
		if name := m.SessionName(); name != "" {
			a, ok = idx.aborted.Names[name]
			take(a, ok)
		}
	}
	if own, ok := s.AbortedRecording(); ok {
		take(abortedSession{Recording: own.SessionName, AbortedAt: own.At}, true)
	}
	return match, found
}

// markerMatch recognizes a recording made by an ox that did not store native
// IDs, through the marker ox wrote into the transcript: its ses_ link, its
// name link, or its agent instance with a recording that starts inside the
// session.
func (idx *importIndex) markerMatch(s nativeimport.Session) string {
	for _, m := range s.Markers {
		if id := m.SessionID(); id != "" && idx.sessionIDs[id] != "" {
			return idx.sessionIDs[id]
		}
		if name := m.SessionName(); name != "" && idx.names[name] {
			return name
		}
	}
	for _, m := range s.Markers {
		for _, rec := range idx.byAgentID[m.AgentID] {
			if !rec.start.Before(s.StartedAt.Add(-time.Minute)) && !rec.start.After(s.LastActivity) {
				return rec.name
			}
		}
	}
	return ""
}

// importVerdicts remembers, on this machine only, the sessions the summarizer
// judged not worth sharing or local-only, so a rerun neither summarizes them
// again nor lists them as ready. A session that changed since is judged again.
type importVerdicts struct {
	mu       sync.Mutex
	path     string
	Sessions map[string]importVerdict `json:"sessions"`
}

type importVerdict struct {
	Size    int64     `json:"size"` // the native file's size when judged
	Verdict string    `json:"verdict"`
	Reason  string    `json:"reason,omitempty"`
	At      time.Time `json:"at"`
}

// loadImportVerdicts reads the verdicts kept in the Ledger's gitignored cache.
// A missing or unreadable file reads as empty, which costs one more summary.
func loadImportVerdicts(ledgerPath string) *importVerdicts {
	v := &importVerdicts{path: filepath.Join(ledgerPath, ".sageox", "cache", "session-import", "verdicts.json")}
	if data, err := os.ReadFile(v.path); err == nil {
		_ = json.Unmarshal(data, v)
	}
	if v.Sessions == nil {
		v.Sessions = map[string]importVerdict{}
	}
	return v
}

func verdictKey(s nativeimport.Session) string {
	key := keyFor(s.Agent, s.NativeID)
	return key.agent + "/" + key.id
}

// lookup reads a verdict under the shared worker lock and rejects stale native files.
func (v *importVerdicts) lookup(s nativeimport.Session) (importVerdict, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	got, ok := v.Sessions[verdictKey(s)]
	return got, ok && got.Size == s.Size
}

// record serializes the in-memory update and atomic cache write so concurrent
// preparation cannot overwrite another session's verdict.
func (v *importVerdicts) record(s nativeimport.Session, verdict importVerdict) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.Sessions[verdictKey(s)] = verdict
	if err := os.MkdirAll(filepath.Dir(v.path), 0o700); err != nil {
		return err
	}
	return fileutil.AtomicWriteJSON(v.path, v, 0o600)
}
