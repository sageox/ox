package session

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/sageox/ox/internal/session/adapters"
	"io"
	"os"
	"strings"
	"time"
)

// A reconcile reads the transcript whole and imports what is newer than the
// newest captured turn. Some agents stamp every turn of a session with one
// time (aider's session start), so the uncaptured turns that follow a captured
// one can tie with it: a bare "after the cutoff" would drop them. The tie
// group (turns at the cutoff's time) is therefore matched against the captured
// turns of that time as a multiset of content digests: each captured turn
// consumes one occurrence, and any turn left over is new. Repeated identical
// text is counted, never collapsed.

// tiesWith reports whether t is at the same time as cutoff, to the precision
// either was recorded at: a time in whole seconds stands for its whole second
// (timeWidth), as everywhere else a boundary is compared.
func tiesWith(t, cutoff time.Time) bool {
	if t.Equal(cutoff) {
		return true
	}
	if t.Nanosecond() != 0 && cutoff.Nanosecond() != 0 {
		return false
	}
	return t.Unix() == cutoff.Unix()
}

// turnDigest identifies a turn by its redacted content alone: the digest of
// the fields that say what was said, so nothing of the session is kept and a
// time or a sequence number never makes two copies differ. data is a line as
// written (or as the writer would write it).
//
// A tool call and its result carry the agent's own call ID, which is their
// identity: a result's output may have been suppressed when it was captured
// (its call matched a credential rule), a state a comparison cannot rebuild,
// so the output is never part of the digest. The call and the result share the
// ID and differ in carrying the command, which a redaction never blanks.
func turnDigest(data map[string]any) string {
	sum := sha256.New()
	if callID, _ := data["call_id"].(string); callID != "" {
		input, _ := data["tool_input"].(string)
		kind, _ := data["type"].(string)
		fmt.Fprintf(sum, "call:%s:%s:%t", kind, callID, input != "")
		return hex.EncodeToString(sum.Sum(nil))
	}
	for _, key := range []string{"type", "content", "tool_name", "tool_input", "tool_output", "sha256", "mime"} {
		value, _ := data[key].(string)
		fmt.Fprintf(sum, "%s=%d:%s;", key, len(value), value)
	}
	// a media turn is told from another by what it references (its hash, type
	// and size), never by bytes: two images at one time have no other text
	fmt.Fprintf(sum, "size=%v;position=%v;", data["size"], data["position"])
	return hex.EncodeToString(sum.Sum(nil))
}

// entryDigest is the digest of e as this writer would write it. A scratch
// writer redacts it, so the writer's own state (calls waiting for a result)
// is not touched by a turn that is only being compared.
//
// A digest cannot fail: a redaction that could not be applied leaves the
// entry as it is, which then matches nothing captured, and a turn that matches
// nothing is imported, where it is redacted for real or refused.
func (w *RawWriter) entryDigest(e SessionEntry) string {
	// an entry always encodes, and what it encodes to always decodes
	encoded, _ := json.Marshal(e)
	var data map[string]any
	_ = json.Unmarshal(encoded, &data)
	if callID, _ := data["call_id"].(string); callID != "" {
		return turnDigest(data) // identified by its call, never by output
	}
	scratch := &RawWriter{cmdRedactor: NewCommandRedactor(), redactor: w.redactor}
	_ = scratch.redactRaw(data)
	return turnDigest(data)
}

// loadCaptured is every line of the captured raw.jsonl at rawPath.
func loadCaptured(rawPath string) ([]map[string]any, error) {
	f, err := os.Open(rawPath)
	if err != nil {
		return nil, fmt.Errorf("open captured session: %w", err)
	}
	defer f.Close()
	var lines []map[string]any
	dec := json.NewDecoder(f)
	dec.UseNumber()
	for {
		var line map[string]any
		if err := dec.Decode(&line); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("read captured session: %w", err)
		}
		lines = append(lines, line)
	}
	return lines, nil
}

// capturedTieDigests counts, by digest, the captured turns of rawPath that
// tie with cutoff.
func capturedTieDigests(rawPath string, cutoff time.Time) (map[string][]time.Time, error) {
	lines, err := loadCaptured(rawPath)
	if err != nil {
		return nil, err
	}
	return tieDigestsOf(lines, cutoff), nil
}

// tieDigestsOf lists, by digest, the times of the captured turns in the
// cutoff's own second: every one a turn that ties with the cutoff could match
// (matching is by the incoming turn's time, reconcileTie).
func tieDigestsOf(lines []map[string]any, cutoff time.Time) map[string][]time.Time {
	ties := map[string][]time.Time{}
	for _, line := range lines {
		switch line["type"] {
		case "header", "footer", string(SessionEntryTypeTitle), string(SessionEntryTypeGap), nil:
			continue
		}
		ts, _ := line["ts"].(string)
		at, valid := ParseTimestamp(ts)
		if !valid || at.Unix() != cutoff.Unix() {
			continue
		}
		digest := turnDigest(line)
		ties[digest] = append(ties[digest], at)
	}
	return ties
}

// SetReconcileCaptured gives a writer that rebuilds a recording in memory (a
// recovery) the captured turns its reconcile matches the tie group against.
// Call it after ReconcileCompactedTail.
func (w *RawWriter) SetReconcileCaptured(captured []map[string]any) {
	if w.reconcileAfter != nil {
		w.reconcileTies = tieDigestsOf(captured, *w.reconcileAfter)
		w.reconcileCalls = w.capturedCalls(captured)
	}
}

// orphanResultSlug replaces the whole output of a tool result whose call is
// nowhere: not in the transcript as it was read, not in what was captured.
const orphanResultSlug = "[REDACTED:credential-output:orphan-tool-result]"

// reconcileCallState is what the captured recording knows of tool calls: the
// whole-output slug a call's result was (or is to be) replaced with, and every
// call ID it holds at all.
type reconcileCallState struct {
	suppressed map[string]string
	known      map[string]bool
}

// capturedCalls derives the command-suppression decisions already taken from
// the captured lines, so a rewritten transcript that keeps a credential
// command's result but drops its call is suppressed the same way: a captured
// result that carries a slug, or a captured call that matched a rule, marks
// its call ID. Nothing new is persisted; raw.jsonl says it all.
func (w *RawWriter) capturedCalls(lines []map[string]any) reconcileCallState {
	calls := reconcileCallState{suppressed: map[string]string{}, known: map[string]bool{}}
	for _, line := range lines {
		callID, _ := line["call_id"].(string)
		if callID == "" {
			continue
		}
		calls.known[callID] = true
		if output, _ := line["tool_output"].(string); strings.HasPrefix(output, "[REDACTED:credential-output:") {
			calls.suppressed[callID] = output
			continue
		}
		if input, _ := line["tool_input"].(string); input != "" {
			if slug := w.cmdRedactor.matchRule(input); slug != "" {
				calls.suppressed[callID] = slug
			}
		}
	}
	return calls
}

// SeedReconcileSuppression is what a reconcile does before it writes anything,
// on the entries it is about to place: a result whose call is already known to
// be a credential command is suppressed like that call's result was, and a
// result with no call at all (neither in this read nor in the captured
// recording) is suppressed whole, as a credential result is: the transcript
// kept an output whose command can no longer be told, and losing it is
// acceptable where leaking a secret is not. Returns how many orphans it found.
// Call after the writer's command-redaction state is restored.
func (w *RawWriter) SeedReconcileSuppression(entries []SessionEntry) (orphans int) {
	if w.reconcileAfter == nil {
		return 0
	}
	inRead := map[string]bool{}
	for _, e := range entries {
		if e.CallID != "" && e.ToolInput != "" {
			inRead[e.CallID] = true
		}
	}
	for _, e := range entries {
		if e.CallID == "" || e.ToolOutput == "" || w.cmdRedactor.pending[e.CallID] != "" {
			continue
		}
		slug, suppressed := w.reconcileCalls.suppressed[e.CallID]
		contextSlug, inContext := w.reconcileContext[e.CallID]
		switch {
		case suppressed:
		case inContext && contextSlug != "":
			slug = contextSlug
		case inContext || inRead[e.CallID] || w.reconcileCalls.known[e.CallID]:
			continue
		default:
			slug = orphanResultSlug
			orphans++
		}
		if w.cmdRedactor.pending == nil {
			w.cmdRedactor.pending = make(map[string]string)
		}
		w.cmdRedactor.pending[e.CallID] = slug
	}
	return orphans
}

// claimKey identifies one exact replay: a turn's content at its own instant.
func claimKey(digest string, at time.Time) string {
	return fmt.Sprintf("%s@%d", digest, at.UnixNano())
}

// PrepareReconcile is the first of the two passes a reconcile matches the
// captured turns of the cutoff's second in, run over every turn of the read
// in that second, those the cutoff would discard included: a turn replayed
// exactly (same content, same instant) consumes its own captured twin and is
// never written again. Only what is left of the captured pool is then offered
// to a turn that matches by the looser whole-second rule (reconcileTie), so a
// new turn that merely repeats earlier text cannot absorb an exact replay's
// match. Call after the captured turns are known.
func (w *RawWriter) PrepareReconcile(entries []SessionEntry) {
	w.reconcileClaims = map[string]int{}
	if w.reconcileAfter == nil {
		return
	}
	for _, e := range entries {
		if e.Type == SessionEntryTypeTitle || e.Timestamp.IsZero() || e.Timestamp.Unix() != w.reconcileAfter.Unix() {
			continue
		}
		digest := w.entryDigest(e)
		captured := w.reconcileTies[digest]
		for i, at := range captured {
			if at.Equal(e.Timestamp) {
				w.reconcileTies[digest] = append(captured[:i:i], captured[i+1:]...)
				w.reconcileClaims[claimKey(digest, e.Timestamp)]++
				break
			}
		}
	}
}

// claimed reports whether e is an exact replay PrepareReconcile matched,
// consuming the claim.
func (w *RawWriter) claimed(e SessionEntry) bool {
	if len(w.reconcileClaims) == 0 {
		return false
	}
	key := claimKey(w.entryDigest(e), e.Timestamp)
	if w.reconcileClaims[key] <= 0 {
		return false
	}
	w.reconcileClaims[key]--
	return true
}

// SetReconcileContext gives the writer every tool call of the whole validated
// read, those filtered out of writing (calls from before the recording began)
// among them, with the decision each took: the whole-output slug a credential
// command's result is replaced with, or "" for a call that is benign. A result
// whose call is here is not an orphan: it is suppressed if its call was a
// credential command and kept, through the normal redaction, if it was not.
func (w *RawWriter) SetReconcileContext(read []adapters.RawEntry) {
	if w.reconcileContext == nil {
		w.reconcileContext = map[string]string{}
	}
	for _, e := range read {
		if e.CallID != "" && e.ToolInput != "" {
			w.reconcileContext[e.CallID] = w.cmdRedactor.matchRule(e.ToolInput)
		}
	}
}

// reconcileTie decides a turn at the reconcile cutoff's own time: skipped when
// a captured turn of the same content has not been matched yet (consuming it),
// new otherwise.
//
// A captured turn matches under the same precision rule as every boundary
// (tiesWith), by the incoming turn's own time: a turn the transcript now
// reports in whole seconds still matches the same turn captured with its
// fraction.
func (w *RawWriter) reconcileTie(e SessionEntry) bool {
	digest := w.entryDigest(e)
	captured := w.reconcileTies[digest]
	for i, at := range captured {
		if tiesWith(at, e.Timestamp) {
			w.reconcileTies[digest] = append(captured[:i:i], captured[i+1:]...)
			return true
		}
	}
	return false
}
