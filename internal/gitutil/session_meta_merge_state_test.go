package gitutil

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The summary fields describe one attempt. Failure prevented: a merged record
// that says "failed" beside a finished summary, which sends the session back
// for summarizing for ever, or marks it unrecoverable.
func TestMergeSessionMeta_SummaryStateComesFromOneSide(t *testing.T) {
	t.Parallel()
	const base = `{"summary_status":"failed","validation_error":"old","summary_attempts":2}`
	for _, tc := range []struct{ name, base, upstream, local, want string }{
		{"local finished", base,
			`{"summary_status":"retry","validation_error":"theirs","summary_attempts":3}`,
			`{"summary_status":"ok","summary_attempts":0}`,
			`{"summary_status":"ok","summary_attempts":0}`},
		{"local cleared the status", base,
			`{"summary_status":"retry","validation_error":"theirs","summary_attempts":3}`,
			`{"title":"Done"}`,
			`{"title":"Done"}`},
		{"upstream finished", base,
			`{"summary_status":"ok"}`,
			`{"summary_status":"retry","validation_error":"mine","summary_attempts":3}`,
			`{"summary_status":"ok"}`},
		{"local finished, only the counters clash", `{"summary_status":"failed","summary_attempts":2}`,
			`{"summary_status":"failed","summary_attempts":3}`,
			`{"summary_status":"ok","summary_attempts":0}`,
			`{"summary_status":"ok","summary_attempts":0}`},
		{"upstream finished, only the counters clash", `{"summary_status":"failed","summary_attempts":2}`,
			`{"summary_status":"ok","summary_attempts":0}`,
			`{"summary_status":"failed","summary_attempts":3,"validation_error":"mine"}`,
			`{"summary_status":"ok","summary_attempts":0}`},
		{"a local draft never reopens a finished session", `{}`,
			`{"session_id":"s","files":{"raw.jsonl":{"oid":"a"}}}`,
			`{"session_id":"s","draft":true,"turn_count":4,"updated_at":"2026-01-01T00:00:00Z"}`,
			`{"session_id":"s","files":{"raw.jsonl":{"oid":"a"}}}`},
		{"nor does upstream's draft", `{}`,
			`{"session_id":"s","draft":true,"turn_count":4,"updated_at":"2026-01-01T00:00:00Z"}`,
			`{"session_id":"s","files":{"raw.jsonl":{"oid":"a"}}}`,
			`{"session_id":"s","files":{"raw.jsonl":{"oid":"a"}}}`},
		{"two drafts stay a draft", `{}`,
			`{"draft":true,"turn_count":4}`, `{"draft":true}`, `{"draft":true,"turn_count":4}`},
		{"nested objects merge by key, upstream wins a clash", `{"files":{"a":1,"b":1}}`,
			`{"files":{"a":2,"b":1,"up":1}}`,
			`{"files":{"a":3,"b":1,"mine":1}}`,
			`{"files":{"a":2,"b":1,"up":1,"mine":1}}`},
		{"an artifact reference is never mixed", `{"files":{"raw.jsonl":{"oid":"base","size":100}}}`,
			`{"files":{"raw.jsonl":{"oid":"theirs","size":100}}}`,
			`{"files":{"raw.jsonl":{"oid":"mine","size":130}}}`,
			`{"files":{"raw.jsonl":{"oid":"theirs","size":100}}}`},
		{"neither finished: upstream's attempt", base,
			`{"summary_status":"retry","validation_error":"theirs","summary_attempts":3}`,
			`{"summary_status":"gone","validation_error":"mine","summary_attempts":4}`,
			`{"summary_status":"retry","validation_error":"theirs","summary_attempts":3}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			merged, _, err := mergeSessionMeta([]byte(tc.base), []byte(tc.upstream), []byte(tc.local))
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, string(merged))
		})
	}
	for _, bad := range []string{"", "null", "[]", "{", `{"a":1} trailing`} {
		_, _, err := mergeSessionMeta([]byte(`{}`), []byte(`{}`), []byte(bad))
		assert.Error(t, err, "%q is not a metadata record", bad)
	}
}
