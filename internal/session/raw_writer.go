package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sageox/ox/internal/fileutil"
	"github.com/sageox/ox/pkg/adapterprotocol"
)

// RawWriter is the SINGLE supported way to write entries to a session's
// raw.jsonl file inside ox.
//
// Every byte passes command-output suppression, the complete mandatory Gitleaks
// catalog and contextual secret detection, plus additive project rules. Capture
// and publication use the same guard; no raw io.Writer escape hatch is exposed.
//
// Per ox-h20u: this type IS the chokepoint. Every raw.jsonl writer in
// the ox codebase must go through it. AST ownership and raw-path sink checks
// (Makefile target check-raw-writer-chokepoint) detect common bypasses; immutable
// publication guards independently enforce the final boundary.
//
// Adapters (ox-adapter-*) emit RawEntry JSON on stdout; the daemon and
// CLI read that stream and feed entries into a RawWriter. Adapters
// use the guarded writer APIs. This is an application invariant, not an OS
// sandbox: immutable Git and upload guards independently reject unsafe bytes.
type RawWriter struct {
	file        *os.File
	encoder     *json.Encoder
	cmdRedactor *CommandRedactor
	redactor    *Redactor
	closed      bool

	// batching is set while a capture batch is open (openBatch); batch then
	// holds every byte the encoder has written to the file since.
	batching bool
	batch    []byte

	// lines is how many lines the writer has written (encode); every count
	// over raw.jsonl is taken from it, never from the entries handed in.
	lines int

	// For entries decided outside a capture batch (WriteEntry, SkipEntry,
	// SessionWriter.WriteTitle): the digest of the last title seen, and the
	// recording whose span places them (DecideEntriesFor); nil places none.
	lastTitle string
	recording *RecordingState
	// fence is the records of the replayed read that stood inside another
	// project (DecideEntriesFor): passed over like a pause.
	fence otherProjectFence
	// projectRoot is the repo the writer records for, when its caller said:
	// the fence's repo for a recording that does not name its own.
	projectRoot string
	// placeErr is why the recording cannot be placed against (a transcript
	// DecideEntriesFor could not read): every entry decided after it fails.
	placeErr error
	// stoodInRepo, set by MarkStoodInRepo, is committed to the recording with
	// the next batch's cursor (RecordingState.StoodInRepo).
	stoodInRepo bool
	// reconcileAfter, set by ReconcileCompactedTail, is the newest captured
	// turn's own time: a transcript read whole after it was compacted below
	// the capture cursor holds nothing new up to it.
	reconcileAfter *time.Time
	// reconcileTies counts, by content digest, the captured turns at
	// reconcileAfter's own time that no turn of this read has matched yet
	// (reconcile_ties.go).
	reconcileTies map[string][]time.Time
	// reconcileCalls is what the captured recording knows of tool calls
	// (SeedReconcileSuppression).
	reconcileCalls reconcileCallState
	// reconcileClaims are the exact replays PrepareReconcile matched, and
	// reconcileContext the call decisions of the whole read
	// (SetReconcileContext).
	reconcileClaims  map[string]int
	reconcileContext map[string]string
}

// ReconcileCompactedTail has the writer take a transcript read whole because
// it was compacted or rewritten below the capture cursor, so the cursor names
// no place in it. Read from that cursor, a reader starts over and replays
// every captured turn as if it were new. Instead, a turn whose own time is
// after capturedThrough (the newest captured turn's) is new and is placed as
// any other (pause and stop rules); one at or before it was captured already,
// or predates the recording, and is passed over; one with no time of its own
// leaves a gap (unplaceable_after_compaction). Titles are decided as always.
func (w *RawWriter) ReconcileCompactedTail(capturedThrough time.Time) {
	w.reconcileAfter, w.reconcileTies, w.reconcileCalls, w.reconcileClaims = &capturedThrough, nil, reconcileCallState{}, nil
}

// MarkStoodInRepo has the next batch commit, with its cursor, that the
// recording stood in the repo: its caller's ownership check of the read
// showed it (claudesource.Report.StoodInRepo). Committed with the cursor, it
// covers exactly the turns the recording has read.
func (w *RawWriter) MarkStoodInRepo() {
	w.stoodInRepo = true
}

// EndReconcile returns a writer that reconciled one read (a watcher's
// persistent one) to taking the next as it comes.
func (w *RawWriter) EndReconcile() {
	w.reconcileAfter, w.reconcileTies, w.reconcileCalls, w.reconcileClaims, w.reconcileContext = nil, nil, reconcileCallState{}, nil, nil
}

// NewestCapturedTime is the newest own time of any turn raw.jsonl at rawPath
// holds, zero when it holds none: what a compacted transcript is reconciled
// against (ReconcileCompactedTail). A line it cannot parse is an error, never
// skipped: a time missed there would let a captured turn be taken as new.
func NewestCapturedTime(rawPath string) (time.Time, error) {
	f, err := os.Open(rawPath)
	if err != nil {
		return time.Time{}, fmt.Errorf("open captured session: %w", err)
	}
	defer f.Close()
	var newest time.Time
	dec := json.NewDecoder(f)
	for {
		var line struct {
			Type string    `json:"type"`
			TS   time.Time `json:"ts"`
		}
		if err := dec.Decode(&line); errors.Is(err, io.EOF) {
			return newest, nil
		} else if err != nil {
			return time.Time{}, fmt.Errorf("read captured session: %w", err)
		}
		if line.Type != "header" && line.Type != "footer" && line.TS.After(newest) {
			newest = line.TS
		}
	}
}

// reconcile is where a turn of a compacted transcript falls
// (ReconcileCompactedTail), and false to place it as any other.
func (w *RawWriter) reconcile(e SessionEntry) (Placement, bool) {
	switch {
	case w.reconcileAfter == nil || e.Type == SessionEntryTypeTitle:
		return Recorded, false
	case e.Timestamp.IsZero():
		return UnplaceableAfterCompaction, true
	case w.claimed(e):
		return OffTheRecord, true // an exact replay of a captured turn
	case tiesWith(e.Timestamp, *w.reconcileAfter):
		if w.reconcileTie(e) {
			return OffTheRecord, true // captured already
		}
		return Recorded, false // a turn at the same time that was not captured
	case !e.Timestamp.After(*w.reconcileAfter):
		return OffTheRecord, true
	}
	return Recorded, false
}

// AppendedBatch is exactly what one committed capture batch added to
// raw.jsonl: the bytes the writer put in the file (already redacted), kept as
// they were written. Nothing re-reads raw.jsonl to produce it, so a batch whose
// cursor has moved can never fail to be handed on.
type AppendedBatch struct {
	Bytes []byte
	// Suspended reports whether the recording was paused when the batch was
	// committed. It is read under the same state lock as the append, so a
	// pause/resume cannot slip between the two.
	Suspended bool
	// SessionID is the recording whose cursor the commit moved, read under the
	// same lock. Marker writers do not take the raw lock, so a path that reads
	// the marker again after the commit can find another recording there; only
	// this one's stream may take the batch (C4).
	SessionID string
	// Entries is how many lines the batch wrote, the amount it added to the
	// recording's EntryCount. It can be fewer than the entries given: a
	// repeated, paused or omitted title writes none. Anyone keeping their own
	// count must add this, not their entry count.
	Entries int
}

// rawFileSink is the encoder's destination for a file-backed RawWriter. While
// a batch is open it keeps a copy of exactly what reached the file, so the
// batch returns its committed bytes instead of reading raw.jsonl back: a read
// that could fail after the cursor already moved past them.
type rawFileSink struct{ w *RawWriter }

func (s rawFileSink) Write(p []byte) (int, error) {
	n, err := s.w.file.Write(p)
	if s.w.batching {
		s.w.batch = append(s.w.batch, p[:n]...)
	}
	return n, err
}

// openBatch starts keeping what the writer appends. The caller holds the
// append lock, so nothing else lands in raw.jsonl until closeBatch.
func (w *RawWriter) openBatch() { w.batch, w.batching = nil, true }

// closeBatch stops keeping appended bytes and returns those since openBatch.
func (w *RawWriter) closeBatch() []byte {
	batch := w.batch
	w.batch, w.batching = nil, false
	return batch
}

// NewRawWriter opens path for appending and returns a writer whose
// every Write call is gated by the redaction stack. The file is opened
// O_APPEND so multiple writers (e.g. catch-up + live tail in the same
// session_watcher run) don't trample each other.
//
// projectRoot enables project-local custom redaction rules
// (.sageox/REDACT.md). Pass "" if no project context is available
// (e.g. daemon writing to a ledger session whose project isn't known
// at write time); built-in patterns still apply.
func NewRawWriter(path, projectRoot string) (*RawWriter, error) {
	return newRawFileWriter(path, projectRoot, os.O_WRONLY|os.O_CREATE|os.O_APPEND)
}

// NewRawWriterTruncate is the same as NewRawWriter but truncates the
// destination first. Used by rewrite paths (session redact, regenerate)
// that produce a fresh raw.jsonl rather than appending. The redaction
// stack is identical — every byte still passes through.
func NewRawWriterTruncate(path, projectRoot string) (*RawWriter, error) {
	return newRawFileWriter(path, projectRoot, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
}

func newRawWriterFromFile(f *os.File, projectRoot string) *RawWriter {
	var redactor *Redactor
	if projectRoot != "" {
		r, _ := NewRedactorWithCustomRules(projectRoot)
		redactor = r
	} else {
		redactor = NewRedactor()
	}

	return &RawWriter{
		file:        f,
		encoder:     json.NewEncoder(f),
		cmdRedactor: NewCommandRedactor(),
		redactor:    redactor,
		projectRoot: projectRoot,
	}
}

// WriteEntry redacts and writes one entry through command-output suppression
// and the complete mandatory Redactor, including additive project rules.
//
// Mutation contract: WriteEntry MUTATES the entry in place so the
// caller's slice sees the redacted state. This is intentional — if the
// caller pushes the same entry through multiple consumers (display,
// upload, summarize), they all see the redacted form. To keep an
// un-redacted copy, copy before WriteEntry.
func (w *RawWriter) WriteEntry(entry *SessionEntry) error {
	return w.withAppendLock(func() error { return w.writeEntry(entry) })
}

func (w *RawWriter) writeEntry(entry *SessionEntry) error {
	if w == nil {
		return fmt.Errorf("raw writer: nil")
	}
	if w.closed {
		return fmt.Errorf("raw writer: already closed")
	}
	if entry == nil {
		return fmt.Errorf("raw writer: nil entry")
	}
	if entry.Type != SessionEntryTypeTitle {
		p, err := w.replayPlace(*entry)
		if err != nil {
			return err
		}
		if p != Recorded {
			return w.passOver(*entry, p) // a replay writes nothing the recording never captured
		}
	}
	if entry.Type == SessionEntryTypeTitle {
		_, err := w.decideTitle(entry, false)
		return err
	}

	encoded, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("raw writer: invalid entry")
	}
	decoder := json.NewDecoder(strings.NewReader(string(encoded)))
	decoder.UseNumber()
	var data map[string]any
	if decoder.Decode(&data) != nil {
		return fmt.Errorf("raw writer: invalid entry")
	}
	if err := w.writeRaw(data); err != nil {
		return err
	}
	// Preserve the mutation contract: downstream summaries and displays see the
	// same safe values that reached disk, including non-content string fields.
	redacted, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("raw writer: invalid redacted entry")
	}
	return json.Unmarshal(redacted, entry)

}

// encode writes one line. Every line goes through it, so Lines counts them.
func (w *RawWriter) encode(v any) error {
	if err := w.encoder.Encode(v); err != nil {
		return err
	}
	w.lines++
	return nil
}

// Lines is how many lines the writer has written. A caller that persists or
// compares a count of what it wrote takes it from here: a title can be decided
// into no line at all.
func (w *RawWriter) Lines() int { return w.lines }

// DecideEntriesFor makes the writer decide the entries it is handed outside a
// capture batch (WriteEntry, SkipEntry, SessionWriter.WriteTitle) as state's
// recording would, for a writer that rebuilds or recovers it from the agent's
// transcript: an entry written outside what the recording captured
// (OutsideRecording: before its start, or while paused) writes no line; a
// title there still counts as seen. seen is the digest of the title in
// effect where the replay begins: StartTitleSeed for a replay from the start
// boundary (LastTitleSHA256 has moved on with every change since), and
// LastTitleSHA256 for one that continues after the capture checkpoint. read
// is what the replay is about to hand in, in one read of the transcript: its
// titles are bounded by the turns around them (BoundTitleTimes); before is
// what CheckTranscript found just before that read.
//
// A transcript it cannot read to check its recorded positions against, or
// that changed around the read (TranscriptCheck), is an error, here and from
// every entry decided after it: the replay places nothing rather than place
// by time what a position kept out.
func (w *RawWriter) DecideEntriesFor(state *RecordingState, seen string, read []SessionEntry, before TranscriptCheck) error {
	if state == nil {
		return nil
	}
	scope := markableCopy(state)
	if err := checkTranscriptMarks(&scope, before); err != nil {
		w.placeErr = err
		return err
	}
	BoundTitleTimes(read)
	fence, err := readOtherProjectFence(&scope, w.projectRoot, read)
	if err == nil {
		// as in a capture batch: the fence read by path must have read the
		// transcript the entries came from
		err = before.stillRead(&scope)
	}
	if err != nil {
		w.placeErr = err
		return err
	}
	fence.logSkipped(&scope, read)
	w.lastTitle, w.recording, w.fence = seen, &scope, fence
	return nil
}

// replayPlace is Place against the recording DecideEntriesFor set, or the
// error that keeps it from placing anything.
func (w *RawWriter) replayPlace(e SessionEntry) (Placement, error) {
	if w.placeErr != nil {
		return Recorded, w.placeErr
	}
	p, reconciled := w.reconcile(e)
	if !reconciled {
		p = Place(w.recording, e)
	}
	return w.fence.place(e, p), nil
}

// WriteReplayedRaw writes data, the line of a turn read in a replay
// DecideEntriesFor decided, as WriteRaw does, unless the turn was taken inside
// another project: that one is passed over as live capture passes it (read,
// never written), so a stop that rebuilds a recording from its transcript
// cannot write what capture kept out. It reports whether it wrote the line.
func (w *RawWriter) WriteReplayedRaw(entry SessionEntry, data map[string]any) (bool, error) {
	wrote := false
	err := w.withAppendLock(func() error {
		if w.placeErr != nil {
			return w.placeErr
		}
		if p := w.fence.place(entry, Recorded); p != Recorded {
			return w.passOver(entry, p)
		}
		wrote = true
		return w.writeRaw(data)
	})
	return wrote, err
}

// SkipEntry passes over an entry its recording does not capture (masked by a
// pause): nothing is written, but it counts as read. A title is seen, so its
// unchanged repeat is not published either, and a credential command still
// marks its call, so the result read later is suppressed whole.
func (w *RawWriter) SkipEntry(entry *SessionEntry) error {
	return w.withAppendLock(func() error {
		if entry.Type == SessionEntryTypeTitle {
			_, err := w.decideTitle(entry, true)
			return err
		}
		return w.skipEntry(*entry)
	})
}

// SkipRaw is SkipEntry for a line already in raw.jsonl: a captured credential
// command still marks its call for a result read after it.
func (w *RawWriter) SkipRaw(data map[string]any) error {
	return w.withAppendLock(func() error {
		w.redactRawCommands(data, "")
		return w.pendingCommandsFit()
	})
}

// unplaceableReason marks the gap a turn becomes when nothing places it
// against a pause that may have covered it (Unplaceable).
const unplaceableReason = "unplaceable_during_pause"

// unplaceableAfterStopReason marks the gap a turn becomes when nothing shows it
// was written before the stop whose tail is being drained
// (UnplaceableAfterStop).
const unplaceableAfterStopReason = "unplaceable_after_stop"

// unplaceableAfterCompactionReason marks the gap an untimed turn becomes when
// a compacted transcript is reconciled against the captured recording
// (UnplaceableAfterCompaction).
const unplaceableAfterCompactionReason = "unplaceable_after_compaction"

// passOver is what capture does with an entry Place keeps out: it is read
// (skipEntry) but not written, and one that could not be placed leaves a gap
// line in its place, so the loss is declared, never silent.
func (w *RawWriter) passOver(entry SessionEntry, p Placement) error {
	if err := w.skipEntry(entry); err != nil {
		return err
	}
	reason := unplaceableReason
	switch p {
	case Unplaceable:
	case UnplaceableAfterStop:
		reason = unplaceableAfterStopReason
	case UnplaceableAfterCompaction:
		reason = unplaceableAfterCompactionReason
	default:
		return nil
	}
	// constants only: nothing of the entry reaches the line
	return w.encode(map[string]any{"type": string(SessionEntryTypeGap), "reason": reason})
}

// skipEntry keeps what an entry that is not written would have taught the
// writer: a credential command's call, which suppresses its result whole
// whenever that is read, and the bound on calls still waiting for one.
func (w *RawWriter) skipEntry(entry SessionEntry) error {
	w.cmdRedactor.RedactEntry(&entry) // a copy: only the bookkeeping stays
	return w.pendingCommandsFit()
}

func (w *RawWriter) pendingCommandsFit() error {
	if w.cmdRedactor.overflow {
		return fmt.Errorf("too many unmatched credential-output calls")
	}
	return nil
}

// decideTitle decides a title entry handed in outside a capture batch, and
// keeps the mutation contract: entry is left holding the title as written, or
// "" when it was not.
func (w *RawWriter) decideTitle(entry *SessionEntry, paused bool) (bool, error) {
	data := TitleLine(*entry)
	wrote, err := w.decideTitleLine(data, *entry, paused)
	entry.Content = ""
	if wrote {
		entry.Content, _ = data["title"].(string)
	}
	return wrote, err
}

// decideTitleLine decides the title line data of entry against the writer's
// own last seen title and recording span.
func (w *RawWriter) decideTitleLine(data map[string]any, entry SessionEntry, paused bool) (bool, error) {
	p, err := w.replayPlace(entry)
	if err != nil {
		return false, err
	}
	return w.putTitle(data, titleDecision{seen: &w.lastTitle, hidden: paused || p != Recorded})
}

// decideTitleLineLocked is decideTitleLine under the append lock.
func (w *RawWriter) decideTitleLineLocked(data map[string]any, entry SessionEntry) (bool, error) {
	var wrote bool
	err := w.withAppendLock(func() error {
		var err error
		wrote, err = w.decideTitleLine(data, entry, false)
		return err
	})
	return wrote, err
}

// titleDecision is how a write path hands a title line to putTitle.
type titleDecision struct {
	// seen is the digest of the last title seen; every title decided updates
	// it. nil marks a title line already in raw.jsonl being rewritten.
	seen *string
	// hidden marks a title written outside what the recording may publish
	// (while paused, before its start or its last resume): seen, never written.
	hidden bool
}

// titleWithheldReason marks the gap a rewritten title line becomes when the
// current policy can no longer guard it.
const titleWithheldReason = "title_withheld"

// putTitle is the one place a title line is decided and written, so every
// count over raw.jsonl comes from what it reports: whether it wrote a line.
//
// A new title (seen set) is written only when it can be guarded
// (guardTitleLine), is not hidden, and differs, as written, from the last
// title seen; a hidden one still counts as seen, an omitted one does not.
//
// A title line already in raw.jsonl being rewritten (seen nil: the pause mask,
// recovery, an import) is not decided again: it is written one for one, so the
// counts and lifecycle positions over the file stay what they were. Copying it
// as it was would skip the current policy, which every rewrite must apply; a
// line that policy can no longer guard becomes a declared gap in its place.
func (w *RawWriter) putTitle(data map[string]any, d titleDecision) (bool, error) {
	ok, err := w.guardTitleLine(data)
	if err != nil {
		return false, err
	}
	if d.seen == nil {
		if !ok {
			// constants only: no rule may turn the gap into another line
			gap := map[string]any{"type": string(SessionEntryTypeGap), "reason": titleWithheldReason}
			return true, w.encode(gap)
		}
		return true, w.encode(data)
	}
	if !ok {
		return false, nil
	}
	title, _ := data["title"].(string)
	digest := titleDigest(title)
	if d.hidden {
		*d.seen = digest
		return false, nil
	}
	if digest == *d.seen {
		return false, nil
	}
	if err := w.encode(data); err != nil {
		return false, err
	}
	*d.seen = digest
	return true, nil
}

// titleGuardPasses bounds guardTitleLine. A title settles in one or two
// passes: the second catches what cleaning formed, such as a literal rule's
// words that had extra spaces between them in the raw title.
const titleGuardPasses = 4

// guardTitleLine makes data, a title line, safe to write, and reports false
// when its title cannot be written: blank, or not settled.
//
// The title is guarded as text on its own, never as a map value: redaction of
// a map rewrites matching keys too, so a rule matching "title" would take the
// title with it. The rest of the line passes the ordinary guard once (command
// policy consumes the call it pairs a result with, so a second pass would find
// nested output unpaired and leave it unmasked); its type and source, which
// say what the line is, are restored after it.
//
// Every rule sees the whole raw title before anything shortens it: collapsing
// whitespace first hides text from a literal rule, and clipping first can cut
// a credential to a prefix no detector matches. Then it is collapsed and
// clipped (adapterprotocol.CleanTitle) and redacted again, until neither
// changes it, since a clip can expose a match and a collapse can form one. The
// title written is clean and at most MaxTitleRunes; one that does not settle is
// not written, since no stand-in would be sure to meet the limit either.
func (w *RawWriter) guardTitleLine(data map[string]any) (bool, error) {
	raw, canonical := data["title"].(string)
	if !canonical {
		// a line ox never wrote (an imported dialect, a hand edit) carries no
		// title text: the ordinary guard, rather than failing a rewrite of it
		return true, w.redactRaw(data)
	}
	if strings.TrimSpace(raw) == "" {
		return false, nil
	}
	source, _ := data["source"].(string)
	delete(data, "title")
	if err := w.redactRaw(data); err != nil {
		return false, err
	}
	data["type"] = string(SessionEntryTypeTitle)
	if source == TitleSourceAgent {
		data["source"] = TitleSourceAgent
	}
	title := w.redactTitleText(raw)
	for range titleGuardPasses {
		clean := adapterprotocol.CleanTitle(title)
		if clean == "" {
			break
		}
		if redacted := w.redactTitleText(clean); redacted != clean {
			title = redacted
			continue
		}
		data["title"] = clean
		return true, nil
	}
	slog.Warn("session_title_omitted", "reason", "redaction_did_not_settle", "passes", titleGuardPasses)
	return false, nil
}

// redactTitleText runs every rule (built-in catalog, project rules, the
// mandatory catalog) over a title as text.
func (w *RawWriter) redactTitleText(title string) string {
	redacted, _ := w.redactor.RedactString(title)
	return redacted
}

// guardedTitleDigest is the RecordingState.LastTitleSHA256 of title as this
// project's writer would write it, so a title already in effect when a
// recording begins counts as seen. "" when the title would not be written.
func guardedTitleDigest(projectRoot, title string) (string, error) {
	w, err := NewRawStreamWriter(io.Discard, projectRoot)
	if err != nil {
		return "", err
	}
	line := TitleLine(SessionEntry{Type: SessionEntryTypeTitle, Content: title})
	ok, err := w.guardTitleLine(line)
	if err != nil || !ok {
		return "", err
	}
	written, _ := line["title"].(string)
	return titleDigest(written), nil
}

// titleDigest identifies a title for RecordingState.LastTitleSHA256. A digest,
// not the title, so the state file never holds session text.
func titleDigest(title string) string {
	sum := sha256.Sum256([]byte(title))
	return hex.EncodeToString(sum[:])
}

// WriteEntries writes a slice. Returns on the first error; partial
// writes are flushed to disk via the encoder's buffer. Caller is
// responsible for reconciling partial output (typically: re-read the
// file and resume from the last entry).
func (w *RawWriter) WriteEntries(entries []SessionEntry) error {
	for i := range entries {
		if err := w.WriteEntry(&entries[i]); err != nil {
			return err
		}
	}
	return nil
}

// WriteValue writes a typed JSON object through the same mandatory guard.
// It accepts objects only so JSONL metadata and turn framing cannot change.
func (w *RawWriter) WriteValue(value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("raw writer: invalid JSON object")
	}
	decoder := json.NewDecoder(strings.NewReader(string(encoded)))
	decoder.UseNumber()
	var data map[string]any
	if err := decoder.Decode(&data); err != nil || data == nil {
		return fmt.Errorf("raw writer: invalid JSON object")
	}
	return w.WriteRaw(data)
}

// WriteRaw writes a map[string]any entry (used by the planning-history
// importer, which doesn't have a SessionEntry struct because it works
// with the wire-format JSON). Command context and mandatory detection apply
// to normalized nested values exactly as they do for typed entries.
func (w *RawWriter) WriteRaw(data map[string]any) error {
	return w.withAppendLock(func() error { return w.writeRaw(data) })
}

func (w *RawWriter) writeRaw(data map[string]any) error {
	if t, _ := data["type"].(string); t == string(SessionEntryTypeTitle) {
		// a title line handed in whole is one already in raw.jsonl being
		// rewritten (a new title goes through WriteEntry or WriteTitle): kept
		// one for one, under the current policy
		_, err := w.putTitle(data, titleDecision{})
		return err
	}
	if err := w.redactRaw(data); err != nil {
		return err
	}
	return w.encode(data)
}

// redactRaw replaces data's contents with their guarded form: normalized
// through JSON, command output suppressed, every secret redacted. It writes
// nothing; writeRaw encodes the result.
func (w *RawWriter) redactRaw(data map[string]any) error {
	if w == nil {
		return fmt.Errorf("raw writer: nil")
	}
	if w.closed {
		return fmt.Errorf("raw writer: already closed")
	}
	if data == nil {
		return fmt.Errorf("raw writer: nil data")
	}
	// Normalize typed nested maps, slices and structs through JSON before walking;
	// type switches over map[string]any alone silently miss typed values.
	encoded, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("raw writer: invalid JSON entry")
	}
	decoder := json.NewDecoder(strings.NewReader(string(encoded)))
	decoder.UseNumber()
	var normalized map[string]any
	if err := decoder.Decode(&normalized); err != nil {
		return fmt.Errorf("raw writer: invalid JSON entry")
	}
	// Wrapped Store entries and imported history retain their native framing.
	// Walk their objects too so wrapping a turn cannot bypass command policy.
	w.redactRawCommands(normalized, "")
	if err := w.pendingCommandsFit(); err != nil {
		return err
	}

	w.redactor.RedactMap(normalized)
	for key := range data {
		delete(data, key)
	}
	for key, value := range normalized {
		data[key] = value
	}
	return nil
}

func commandField(value any) string {
	if value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return text
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(encoded)
}
func (w *RawWriter) redactRawCommands(value any, inheritedType SessionEntryType) {
	switch data := value.(type) {
	case map[string]any:
		entryType := SessionEntryType(commandField(data["type"]))
		if entryType == "" {
			entryType = inheritedType
		}
		entry := SessionEntry{Type: entryType, ToolInput: commandField(data["tool_input"]), ToolOutput: commandField(data["tool_output"]), Content: commandField(data["content"]), CallID: commandField(data["call_id"])}
		if w.cmdRedactor.RedactEntry(&entry) {
			if _, ok := data["tool_output"]; ok {
				data["tool_output"] = entry.ToolOutput
			}
			if _, ok := data["content"]; ok {
				data["content"] = entry.Content
			}
		}
		for _, child := range data {
			w.redactRawCommands(child, entryType)
		}
	case []any:
		for _, child := range data {
			w.redactRawCommands(child, inheritedType)
		}
	}
}

// Sync flushes the writer's underlying file. The json.Encoder's own
// buffer was already drained by Encode (it writes per Encode call).
func (w *RawWriter) Sync() error {
	if w == nil || w.closed || w.file == nil {
		return nil
	}
	return w.file.Sync()
}

// Close flushes and closes the underlying file. Idempotent.
func (w *RawWriter) Close() error {
	if w == nil || w.closed || w.file == nil {
		return nil
	}
	w.closed = true
	return w.file.Close()
}

// CloseAndSync is a convenience for callers that want fsync + close in
// one shot at the end of a write session.
func (w *RawWriter) CloseAndSync() error {
	if w == nil || w.closed || w.file == nil {
		return nil
	}
	if err := w.file.Sync(); err != nil {
		_ = w.file.Close()
		w.closed = true
		return err
	}
	w.closed = true
	return w.file.Close()
}

// NewRawStreamWriter applies exactly the raw-file redaction stack to a stream.
// Import previews use io.Discard so inspecting history never creates artifacts.
// Policy errors are fatal for new imports; silently ignoring a malformed rule
// would publish content the repository owner intended to exclude.
func NewRawStreamWriter(dst io.Writer, projectRoot string) (*RawWriter, error) {
	redactor, problems := NewRedactorWithCustomRules(projectRoot)
	if len(problems) != 0 {
		return nil, fmt.Errorf("invalid redaction policy (%d errors)", len(problems))
	}
	w := newRawWriterFromFile(nil, "")
	w.encoder = json.NewEncoder(dst)
	w.redactor = redactor
	return w, nil
}

// NewRawSnapshotWriter validates repository policy before truncating any output.
// Import application must use the same strict policy as its read-only preview.
func NewRawSnapshotWriter(path, projectRoot string) (*RawWriter, error) {
	return NewRawWriterTruncate(path, projectRoot)
}
func newRawFileWriter(path, projectRoot string, flags int) (*RawWriter, error) {
	w, err := NewRawStreamWriter(io.Discard, projectRoot)
	if err != nil {
		return nil, err
	}
	// Validate policy before creating or truncating any persistent content.
	f, err := os.OpenFile(path, flags, 0600)
	if err != nil {
		return nil, err
	}
	w.file = f
	w.encoder = json.NewEncoder(rawFileSink{w})
	w.projectRoot = projectRoot
	return w, nil
}

// rawAppendJournalSuffix names the batch journal kept beside raw.jsonl while a
// capture batch is in flight. It is machine-local recovery state, never
// session content, so it must not travel with the session into the Ledger.
const rawAppendJournalSuffix = ".append.json"

// IsRawAppendJournal reports whether a file name is a capture batch journal.
func IsRawAppendJournal(name string) bool {
	return strings.HasSuffix(name, rawAppendJournalSuffix)
}

// staleRawInfix marks a raw.jsonl copy set aside because meta.json no longer
// names its bytes, usually because a redaction replaced them.
const staleRawInfix = ".stale-"

// StaleRawName is the name a raw.jsonl with the given OID is set aside under.
func StaleRawName(rawName, oid string) string {
	return rawName + staleRawInfix + oid[:12]
}

// IsStaleRaw reports whether a file name is a set-aside raw.jsonl. It can hold
// what a redaction removed, so it never travels into the Ledger.
func IsStaleRaw(name string) bool {
	return strings.HasPrefix(name, rawFilename+staleRawInfix)
}

type rawAppendCheckpoint struct {
	RawSize   int64  `json:"raw_size"`
	FinalSize *int64 `json:"final_size,omitempty"`
	OldOffset int64  `json:"old_offset"`
	NewOffset int64  `json:"new_offset"`
	// OldEpoch and NewEpoch are the transcript epochs the cursor moves
	// between (RecordingState.TranscriptEpoch). A batch that rebases the cursor
	// onto a transcript read whole moves the epoch and may leave the offset
	// lower than it was, or equal: only (epoch, offset) together say whether the
	// marker committed it. A journal without them (an older ox) is a forward
	// move in one epoch.
	OldEpoch *int `json:"old_epoch,omitempty"`
	NewEpoch *int `json:"new_epoch,omitempty"`
}

// BeginAppend journals the rollback point before any batch bytes are written.
// The caller must hold the raw capture lock through cursor persistence.
func (w *RawWriter) BeginAppend(oldOffset, newOffset int64) error {
	return w.beginAppend(rawAppendCheckpoint{OldOffset: oldOffset, NewOffset: newOffset})
}

// BeginAppendAt is BeginAppend for a batch that may rebase the cursor onto
// another transcript epoch.
func (w *RawWriter) BeginAppendAt(oldOffset, newOffset int64, oldEpoch, newEpoch int) error {
	return w.beginAppend(rawAppendCheckpoint{OldOffset: oldOffset, NewOffset: newOffset, OldEpoch: &oldEpoch, NewEpoch: &newEpoch})
}

func (w *RawWriter) beginAppend(checkpoint rawAppendCheckpoint) error {
	info, err := w.file.Stat()
	if err != nil {
		return err
	}
	checkpoint.RawSize = info.Size()
	data, err := json.Marshal(checkpoint)
	if err != nil {
		return err
	}
	return fileutil.AtomicWriteBytes(w.file.Name()+rawAppendJournalSuffix, data, 0600)
}

// SealAppend persists the exact fsynced output length before the cursor can
// advance. Recovery must reject a replaced/truncated file behind a committed cursor.
func (w *RawWriter) SealAppend() error {
	if err := w.Sync(); err != nil {
		return err
	}
	path := w.file.Name() + rawAppendJournalSuffix
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var checkpoint rawAppendCheckpoint
	if err := json.Unmarshal(data, &checkpoint); err != nil {
		return err
	}
	info, err := w.file.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	if size < checkpoint.RawSize {
		return fmt.Errorf("captured file was truncated")
	}
	checkpoint.FinalSize = &size
	data, err = json.Marshal(checkpoint)
	if err != nil {
		return err
	}
	return fileutil.AtomicWriteBytes(path, data, 0600)
}

func (w *RawWriter) FinishAppend() error { return os.Remove(w.file.Name() + rawAppendJournalSuffix) }

// RecoverRawAppend discards only an unacknowledged batch. A cursor is committed
// after raw fsync; if its atomic replacement survived, its batch must survive too.
// Call under the capture lock before reading, stopping, or reopening the writer.
//
// Carrier footers (StampRawCarrier) are the one thing that may legitimately
// land on raw.jsonl between a crash and this recovery: a SessionEnd hook or
// `session native` stamps them without consulting the journal. They carry only
// identifiers and timestamps, never batch content, so a rollback keeps them and
// a committed check accepts them as the only bytes allowed past the sealed size.
func RecoverRawAppend(path string, persistedOffset int64) error {
	return RecoverRawAppendAt(path, persistedOffset, unknownEpoch)
}

// unknownEpoch is a caller that does not know the transcript epoch of the
// persisted cursor: a journal of a rebase cannot then be told committed from
// not by an equal offset.
const unknownEpoch = -1

// RecoverRawAppendAt is RecoverRawAppend for a caller that knows the
// persisted cursor's transcript epoch, which a rebase journal needs.
func RecoverRawAppendAt(path string, persistedOffset int64, persistedEpoch int) error {
	// Under the append lock as well: a stamp holds only that lock, and a
	// rollback must not truncate underneath one that is mid-write.
	return withRawAppendLock(path, func() error { return recoverRawAppend(path, persistedOffset, persistedEpoch) })
}

// footerTailAfter returns the complete footer lines found past offset. Anything
// else there -- a complete non-footer line, or a torn partial line -- is
// reported in other; the caller decides whether that content is the batch
// being rolled back (dropped) or a conflict with a committed batch (refused).
func footerTailAfter(path string, offset int64) (footers []byte, other bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	if _, err = f.Seek(offset, io.SeekStart); err != nil {
		return nil, false, err
	}
	tail, err := io.ReadAll(f)
	if err != nil {
		return nil, false, err
	}
	for len(tail) > 0 {
		nl := strings.IndexByte(string(tail), '\n')
		if nl < 0 {
			return footers, true, nil // torn partial line
		}
		line, rest := tail[:nl+1], tail[nl+1:]
		tail = rest
		if strings.TrimSpace(string(line)) == "" {
			continue
		}
		var record struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(line, &record) != nil || record.Type != "footer" {
			other = true
			continue
		}
		footers = append(footers, line...)
	}
	return footers, other, nil
}

func recoverRawAppend(path string, persistedOffset int64, persistedEpoch int) error {
	checkpointPath := path + rawAppendJournalSuffix
	data, err := os.ReadFile(checkpointPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var checkpoint rawAppendCheckpoint
	if err = json.Unmarshal(data, &checkpoint); err != nil {
		return err
	}
	// Mirror what the writer can produce. SealAppend never records a final size
	// below the size it started from, and cursors are byte offsets: a journal
	// claiming otherwise is corrupt, and "committed" read off it would bless a
	// raw file that has lost content since the batch began.
	withEpochs := checkpoint.OldEpoch != nil && checkpoint.NewEpoch != nil
	rebase := withEpochs && *checkpoint.OldEpoch != *checkpoint.NewEpoch
	if checkpoint.RawSize < 0 || checkpoint.OldOffset < 0 || (checkpoint.NewOffset <= checkpoint.OldOffset && !rebase) ||
		(checkpoint.FinalSize != nil && *checkpoint.FinalSize < checkpoint.RawSize) {
		return fmt.Errorf("invalid capture checkpoint")
	}
	// Where the persisted cursor stands: the batch's start, or its end. A
	// rebase can start and end at one offset, which only the epoch tells apart.
	atOld, atNew := persistedOffset == checkpoint.OldOffset, persistedOffset == checkpoint.NewOffset
	if withEpochs && persistedEpoch != unknownEpoch {
		atOld = atOld && persistedEpoch == *checkpoint.OldEpoch
		atNew = atNew && persistedEpoch == *checkpoint.NewEpoch
	} else if atOld && atNew {
		return fmt.Errorf("capture cursor conflicts with pending batch")
	}
	switch {
	case atOld:
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if info.Size() < checkpoint.RawSize {
			return fmt.Errorf("captured file was truncated")
		}
		// Everything past the journal's size is the batch that never committed,
		// except footers stamped after the crash: those go back on the end.
		footers, _, err := footerTailAfter(path, checkpoint.RawSize)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		if err = f.Truncate(checkpoint.RawSize); err == nil && len(footers) > 0 {
			_, err = f.WriteAt(footers, checkpoint.RawSize)
		}
		if err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	case atNew:
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if checkpoint.FinalSize == nil || info.Size() < *checkpoint.FinalSize {
			return fmt.Errorf("committed capture size conflicts with pending batch")
		}
		// A file longer than it was sealed at is only explained by footers
		// stamped since; any other content means it is not the file that was sealed.
		if info.Size() > *checkpoint.FinalSize {
			_, other, err := footerTailAfter(path, *checkpoint.FinalSize)
			if err != nil {
				return err
			}
			if other {
				return fmt.Errorf("committed capture size conflicts with pending batch")
			}
		}
	default:
		return fmt.Errorf("capture cursor conflicts with pending batch")
	}
	return os.Remove(checkpointPath)
}

// AppendRecordingBatch requires the raw capture lock; the nested state lock
// keeps a pause/resume from crossing the batch's sequence/cursor boundary.
// atRead is what CheckTranscript found just before entries were read.
//
// The whole journal sequence -- begin, entries, seal, cursor commit, finish --
// runs under one hold of the append lock, so a carrier stamp cannot land
// between the sizes the journal records and the size recovery later checks.
// Entries go through writeEntry: the lock is not re-entrant, and it is
// already held. Lock order everywhere is raw capture -> append -> state.
//
// It returns exactly the bytes the batch committed, for the live stream. A
// footer stamped later is never among them: the stamp waits for the lock.
func (w *RawWriter) AppendRecordingBatch(statePath string, entries []Entry, newOffset int64, atRead TranscriptCheck) (AppendedBatch, error) {
	var batch AppendedBatch
	err := w.withAppendLock(func() error {
		var err error
		batch, err = w.appendRecordingBatch(statePath, entries, newOffset, atRead)
		return err
	})
	return batch, err
}

func (w *RawWriter) appendRecordingBatch(statePath string, entries []Entry, newOffset int64, atRead TranscriptCheck) (AppendedBatch, error) {
	var batch AppendedBatch
	err := MutateRecordingStateFile(statePath, func(state *RecordingState) error {
		// a reconciled read rebases the cursor onto the compacted transcript,
		// so it may land below the old one; any other must move forward
		if newOffset <= state.SourceOffset && w.reconcileAfter == nil {
			return fmt.Errorf("capture cursor did not advance")
		}
		// a batch that failed after writing left its journal and its bytes;
		// settled against the cursor first, they are rolled back: never kept
		// beside this batch's copy of the same entries, and never counted as
		// captured when a reconcile matches its tie group against raw.jsonl
		if err := recoverRawAppend(w.file.Name(), state.SourceOffset, state.TranscriptEpoch); err != nil {
			return err
		}
		// Everything that can defer or refuse the batch is decided before a
		// byte is written: a failure after entries reached raw.jsonl would
		// leave them there with the journal pointing past them, and the retry
		// would append them again.
		//
		// A batch read from the persisted cursor is read from a cursor that
		// still names the bytes it pinned. One that moved is never committed
		// (and never re-pinned, which would hide the replacement): its reader
		// reconciles instead (ReconcileCompactedTail).
		if w.reconcileAfter != nil && state.IsSuspended() {
			return errReconcilePaused
		}
		if w.reconcileAfter == nil {
			if check, err := state.CheckCursor(); err != nil {
				return err
			} else if check == CursorMoved {
				slog.Warn("session_cursor_mark_moved", "session_id", state.SessionID, "agent_id", state.AgentID, "cursor", state.SourceOffset)
				return fmt.Errorf("the capture cursor no longer names the bytes it was pinned on: %w", ErrCaptureDeferred)
			}
		}
		// The new cursor's pin is taken, then the transcript is checked
		// against what the read saw: a replacement before the pin is found by
		// the check, so the pin provably describes the bytes the entries came
		// from. A reconciled read moves the epoch, which its pin belongs to.
		pinned := *state
		if w.reconcileAfter != nil {
			pinned.TranscriptEpoch++
			// nothing from before the recording began, whoever sets the cutoff
			if state.StartedAt.After(*w.reconcileAfter) {
				startedAt := state.StartedAt
				w.reconcileAfter = &startedAt
			}
			// the tie group is matched against what raw.jsonl holds now, each
			// batch: a retry after a rolled-back one consumes nothing twice
			lines, err := loadCaptured(w.file.Name())
			if err != nil {
				return err
			}
			w.reconcileTies = tieDigestsOf(lines, *w.reconcileAfter)
			w.reconcileCalls = w.capturedCalls(lines)
			w.PrepareReconcile(entries)
		}
		cursorMark, pinErr := NewCursorMark(&pinned, newOffset)
		// The transcript was pinned before the read, to its end then. An adapter
		// can read past that end (the agent kept writing), and the bytes beyond
		// it were never verified: a replacement of them before this commit would
		// be saved as a fingerprint of the replacement beside the entries read
		// from the original. The batch defers and the next capture, which pins
		// again, reads them settled.
		if cursorMark != nil && atRead.pastPin(newOffset) {
			return fmt.Errorf("the read went past the transcript's pinned end: %w", ErrCaptureDeferred)
		}
		suspended := state.IsSuspended()
		if !suspended {
			// what Place trusts this batch, against what was found before the
			// read (atRead); a transcript that changed around the read, or
			// cannot be read, fails the batch, and the next capture retries
			if err := checkTranscriptMarks(state, atRead); err != nil {
				return err
			}
		} else if err := atRead.stillRead(state); err != nil {
			return err
		}
		if pinErr != nil { // after the check, which says more about why
			return pinErr
		}
		// read against the transcript the check just vouched for; a read that
		// fails defers the batch, and the next capture asks again
		fence, err := readOtherProjectFence(state, w.projectRoot, entries)
		if err != nil {
			return err
		}
		// the fence reads the transcript by path, after the check: one replaced
		// in between would judge these entries by another file's records, and
		// a turn taken in another project could be written. The pinned bytes
		// still holding proves the fence read the file the entries came from.
		if err := atRead.stillRead(state); err != nil {
			return err
		}
		if err := w.RestoreCaptureRedaction(state, w.file.Name()); err != nil {
			return err
		}
		if orphans := w.SeedReconcileSuppression(entries); orphans > 0 {
			slog.Warn("reconcile_orphan_result_suppressed", "session_id", state.SessionID, "agent_id", state.AgentID, "results", orphans)
		}
		if err := w.BeginAppendAt(state.SourceOffset, newOffset, state.TranscriptEpoch, pinned.TranscriptEpoch); err != nil {
			return err
		}
		w.openBatch()
		defer w.closeBatch() // a failed batch hands nothing on
		before := w.lines
		if !suspended {
			BoundTitleTimes(entries)
		}
		if w.reconcileAfter != nil {
			// Positions recorded against the transcript before its compaction
			// name nothing in it: the cursor and the start boundary are rebased
			// onto it, and its epoch moves, so pauses and the stop place what
			// was read by time. Done after the marks were checked, as found.
			state.TranscriptEpoch++
			state.StartOffset, state.StartOffsetKnown = 0, false
		}
		for i := range entries {
			if entries[i].Type != SessionEntryTypeTitle {
				// Read while paused, a turn is written and its pause masks it
				// at publication. Written while paused (or before the start)
				// but read only after the resume, it would land past the
				// pause's mask: it is not captured at all, as it would not
				// have been had the capture run during the pause, but it is
				// read as it would have been then (passOver). One no time or
				// position places is not captured either, and leaves a gap.
				placement := Recorded
				if p, reconciled := w.reconcile(entries[i]); reconciled {
					placement = p
				} else if !suspended {
					placement = Place(state, entries[i])
				}
				// paused or not: another project's turn is never written, so no
				// publication mask is trusted to hide it
				placement = fence.place(entries[i], placement)
				if placement != Recorded {
					if err := w.passOver(entries[i], placement); err != nil {
						return err
					}
					continue
				}
				if err := w.writeEntry(&entries[i]); err != nil {
					return err
				}
				continue
			}
			// Each read resends the title it ends on; the stream wants one line
			// per change, against what this recording has seen (kept only if
			// the batch commits). A title read while paused, or written before
			// the start or while paused, describes off-the-record work: seen,
			// never written, so Claude Code rewriting it unchanged later does
			// not publish it either. Only a title that then changes is.
			line := TitleLine(entries[i])
			hidden := suspended || OutsideRecording(state, entries[i]) || fence.place(entries[i], Recorded) != Recorded
			wrote, err := w.putTitle(line, titleDecision{seen: &state.LastTitleSHA256, hidden: hidden})
			if err != nil {
				return err
			}
			entries[i].Content = ""
			if wrote {
				entries[i].Content, _ = line["title"].(string)
			}
		}
		written := w.lines - before
		fence.logSkipped(state, entries)
		if err := w.SealAppend(); err != nil {
			return err
		}
		batch = AppendedBatch{Bytes: w.closeBatch(), Suspended: state.IsSuspended(), SessionID: state.SessionID, Entries: written}
		state.CommandRedactionVersion = 1
		state.PendingCommandRedactions = w.cmdRedactor.pending
		state.SourceOffset = newOffset
		state.CursorMark = cursorMark
		state.EntryCount += written
		state.StoodInRepo = state.StoodInRepo || w.stoodInRepo
		return nil
	})
	if err != nil {
		return AppendedBatch{}, err
	}
	if err := w.FinishAppend(); err != nil {
		return AppendedBatch{}, err
	}
	return batch, nil
}

// withRawAppendLock serializes individual appends with checkpoint rollback.
// This is separate from the watcher's lifetime raw-file lock: hooks must be
// able to append a footer while the watcher is alive. Lock files use the
// existing fileutil temporary lock directory, never the session directory.
func withRawAppendLock(path string, fn func() error) error {
	// Resolve aliases before fileutil makes the key absolute and hashes it.
	// Keep the original path on failure so the writer reports its I/O error.
	if canonical, err := filepath.EvalSymlinks(path); err == nil {
		path = canonical
	}
	return fileutil.WithFileLock(context.Background(), path+".append", fn)
}

func (w *RawWriter) withAppendLock(fn func() error) error {
	if w == nil {
		return fmt.Errorf("raw writer: nil")
	}
	// A stream writer (NewRawStreamWriter) has no shared file to serialize on.
	if w.file == nil {
		return fn()
	}
	return withRawAppendLock(w.file.Name(), fn)
}
