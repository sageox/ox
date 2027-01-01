package gitutil

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
)

// sessionSummaryState lists the sessions/*/meta.json fields that together
// describe one summarization attempt. They are only meaningful as a set ("failed"
// with the other side's error text describes nothing that happened), so when any
// of them conflicts all three come from one side: the side that finished the
// attempt (summaryFinished) if there is one, else upstream.
var sessionSummaryState = []string{"summary_status", "validation_error", "summary_attempts"}

// sessionDraftOnly lists the fields a session has only while it is a draft. With
// them, a finished session reads as a placeholder that doctor may remove.
var sessionDraftOnly = []string{"draft", "turn_count", "updated_at"}

// mergeSessionMeta merges two edits of a sessions/*/meta.json field by field
// against their common base. A field only one side changed takes that change,
// including a removal. A field both sides changed differently takes upstream's
// value, which teammates already have, and clean is false: the caller must keep
// the local version somewhere.
//
// summary_attempts is the exception, and the larger count wins: it is ox's own
// retry counter, bumped independently by every clone, so this is the one
// conflict ox reliably creates against itself (#956). The larger count is a
// lower bound on the attempts made. That is the cheap direction to be wrong in:
// too low costs a few extra LLM calls, too high marks a session that could
// still be summarized as unrecoverable.
func mergeSessionMeta(base, upstream, local []byte) (merged []byte, clean bool, err error) {
	var fields [3]map[string]any
	for i, raw := range [][]byte{base, upstream, local} {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber() // preserve large IDs and sizes exactly
		if !json.Valid(raw) || decoder.Decode(&fields[i]) != nil || fields[i] == nil {
			return nil, false, errors.New("invalid JSON in session metadata")
		}
	}
	// a finished session never goes back to being a draft
	for side, other := range map[int]int{1: 2, 2: 1} {
		if fields[side]["draft"] == true && fields[other]["draft"] != true {
			for _, key := range sessionDraftOnly {
				delete(fields[side], key)
			}
		}
	}
	out, conflicts := mergeObjects(fields[0], fields[1], fields[2], func(key string) bool { return key == "files" })
	left, leftOK := counterValue(fields[1]["summary_attempts"])
	right, rightOK := counterValue(fields[2]["summary_attempts"])
	countersClash := conflicts["summary_attempts"] && leftOK && rightOK
	// a finished attempt brings its own counter, so the larger one loses to it
	if countersClash && !summaryFinished(fields[0], fields[1]) && !summaryFinished(fields[0], fields[2]) {
		if right > left {
			out["summary_attempts"] = fields[2]["summary_attempts"]
		}
		delete(conflicts, "summary_attempts")
	}
	for _, key := range sessionSummaryState {
		if !conflicts[key] {
			continue
		}
		from := fields[1]
		if summaryFinished(fields[0], fields[2]) && !summaryFinished(fields[0], fields[1]) {
			from = fields[2]
		}
		for _, k := range sessionSummaryState {
			if v, ok := from[k]; ok {
				out[k] = v
			} else {
				delete(out, k)
			}
		}
		break
	}
	if countersClash {
		delete(conflicts, "summary_attempts") // a retry count alone is not worth keeping aside
	}
	merged, err = json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, false, err
	}
	return append(merged, '\n'), len(conflicts) == 0, nil
}

// summaryFinished reports whether side ended the run of failures base was in:
// it has a summary, cleared the status, or set the counter back. That is always the later
// observation, so the other side's extra failed attempt must not override it.
func summaryFinished(base, side map[string]any) bool {
	_, had := base["summary_status"]
	status, has := side["summary_status"]
	if status == "ok" || had && !has {
		return true
	}
	before, _ := counterValue(base["summary_attempts"])
	after, _ := counterValue(side["summary_attempts"])
	return after < before
}

// mergeObjects is a three-way merge of JSON objects. conflicts names the
// top-level keys both sides changed differently, where upstream's value stands.
// Only objects nested says so for are merged key by key. Any other object is one
// value: an artifact reference holds an object ID and its size, and half of each
// side's would describe neither file.
func mergeObjects(base, upstream, local map[string]any, nested func(key string) bool) (out map[string]any, conflicts map[string]bool) {
	out, conflicts = map[string]any{}, map[string]bool{}
	keys := map[string]struct{}{}
	for _, m := range []map[string]any{base, upstream, local} {
		for k := range m {
			keys[k] = struct{}{}
		}
	}
	for k := range keys {
		b, inBase := base[k]
		u, inUpstream := upstream[k]
		l, inLocal := local[k]
		same := func(x any, inX bool, y any, inY bool) bool {
			return inX == inY && (!inX || reflect.DeepEqual(x, y))
		}
		switch {
		case same(l, inLocal, b, inBase), same(l, inLocal, u, inUpstream):
			if inUpstream {
				out[k] = u
			}
		case same(u, inUpstream, b, inBase):
			if inLocal {
				out[k] = l
			}
		default:
			uMap, uOK := u.(map[string]any)
			lMap, lOK := l.(map[string]any)
			if uOK && lOK && nested(k) {
				bMap, _ := b.(map[string]any)
				sub, subConflicts := mergeObjects(bMap, uMap, lMap, func(string) bool { return false })
				out[k] = sub
				if len(subConflicts) > 0 {
					conflicts[k] = true
				}
				continue
			}
			conflicts[k] = true
			if inUpstream {
				out[k] = u
			}
		}
	}
	return out, conflicts
}
