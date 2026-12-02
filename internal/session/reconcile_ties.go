package session

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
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
func turnDigest(data map[string]any) string {
	sum := sha256.New()
	for _, key := range []string{"type", "content", "tool_name", "tool_input", "tool_output"} {
		value, _ := data[key].(string)
		fmt.Fprintf(sum, "%s=%d:%s;", key, len(value), value)
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// entryDigest is the digest of e as this writer would write it. A scratch
// writer redacts it, so the writer's own state (calls waiting for a result)
// is not touched by a turn that is only being compared.
func (w *RawWriter) entryDigest(e SessionEntry) (string, error) {
	// an entry always encodes, and what it encodes to always decodes
	encoded, _ := json.Marshal(e)
	var data map[string]any
	_ = json.Unmarshal(encoded, &data)
	scratch := &RawWriter{cmdRedactor: NewCommandRedactor(), redactor: w.redactor}
	if err := scratch.redactRaw(data); err != nil {
		return "", err
	}
	return turnDigest(data), nil
}

// capturedTieDigests counts, by digest, the captured turns of rawPath that
// tie with cutoff.
func capturedTieDigests(rawPath string, cutoff time.Time) (map[string]int, error) {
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
	return tieDigestsOf(lines, cutoff), nil
}

func tieDigestsOf(lines []map[string]any, cutoff time.Time) map[string]int {
	ties := map[string]int{}
	for _, line := range lines {
		switch line["type"] {
		case "header", "footer", string(SessionEntryTypeTitle), string(SessionEntryTypeGap), nil:
			continue
		}
		ts, _ := line["ts"].(string)
		at, valid := ParseTimestamp(ts)
		if !valid || !tiesWith(at, cutoff) {
			continue
		}
		ties[turnDigest(line)]++
	}
	return ties
}

// SetReconcileCaptured gives a writer that rebuilds a recording in memory (a
// recovery) the captured turns its reconcile matches the tie group against.
// Call it after ReconcileCompactedTail.
func (w *RawWriter) SetReconcileCaptured(captured []map[string]any) {
	if w.reconcileAfter != nil {
		w.reconcileTies = tieDigestsOf(captured, *w.reconcileAfter)
	}
}

// reconcileTie decides a turn at the reconcile cutoff's own time: skipped when
// a captured turn of the same content has not been matched yet (consuming it),
// new otherwise.
func (w *RawWriter) reconcileTie(e SessionEntry) bool {
	digest, err := w.entryDigest(e)
	if err != nil || w.reconcileTies[digest] <= 0 {
		return false
	}
	w.reconcileTies[digest]--
	return true
}
