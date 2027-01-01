package main

import (
	"bytes"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/conversation/read"
	"github.com/sageox/ox/internal/endpoint"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: search hits lose their citation or date, or text from a
// shared transcript injects terminal escapes.
func TestSearchTextRender_ResultsAndHostileText(t *testing.T) {
	t.Parallel()
	render := func(data any) string {
		var buf bytes.Buffer
		renderConversationSearchText(&buf, &read.Envelope{Data: data})
		return buf.String()
	}
	raw := render(&read.SearchData{
		Terms: []string{"relay", "batch"}, Searched: 9, Summarized: 12, Truncated: true,
		Results: []read.SearchResult{{
			ConversationID: "cnv_1", Title: "Relay\x1b]0;pwn\x07 sync", RecordedAt: "2026-03-04T10:00:00Z",
			Participants: []string{"Inferred"}, Speakers: []string{"Person A"},
			MatchedIn: []string{"title", "transcript"}, AlsoRecordedAs: []string{"rec_2"},
			Hits: []read.SearchHit{{Kind: "cue", Start: "00:01:02.500", Speaker: "Person A", Text: "batch\x1b[2Jit", Citation: "cnv_1#t=62"}},
		}, {ConversationID: "cnv_2", Title: "Later", Participants: []string{"Person B"},
			Hits: []read.SearchHit{{Kind: "summary", Text: "s", Citation: "cnv_2#summary"}}}},
	})
	assert.NotContains(t, raw, "\x1b]0;")
	assert.NotContains(t, raw, "\x1b[2J")
	out := ansi.Strip(raw)
	for _, want := range []string{
		"2026-03-04  cnv_1  Relay sync", "unknown", "Person A · matched in title, transcript · also recorded as rec_2",
		"[00:01:02 Person A] batch", "cnv_1#t=62", "[summary] s", "Person B",
		"2 shown · 9 searched · 12 summarized on disk · terms: relay batch · truncated by --limit",
	} {
		assert.Contains(t, out, want)
	}
	assert.NotContains(t, out, "Inferred", "real speakers replace inferred participants")

	assert.Contains(t, ansi.Strip(render(&read.SearchData{})), "(no matching conversations)")
	assert.Empty(t, render("not search data"))
}

// Failure prevented: `ox login` silently targets the wrong server: with several
// endpoints and no prompt allowed it must refuse, not pick one.
func TestLoginEndpointSelection_NoInput(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	prev := cli.NoInput()
	cli.SetNoInput(true)
	t.Cleanup(func() { cli.SetNoInput(prev) })

	got, err := selectLoginEndpoint()
	require.NoError(t, err)
	assert.Equal(t, endpoint.Default, got, "a fresh machine logs in to production without asking")

	require.NoError(t, auth.SaveTokenForEndpoint("https://test.sageox.ai", &auth.StoredToken{
		AccessToken: "fixture-token", ExpiresAt: time.Now().Add(time.Hour),
	}))
	got, err = selectLoginEndpoint()
	require.ErrorContains(t, err, "--endpoint")
	assert.Empty(t, got)
}
