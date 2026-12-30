//go:build browser

package main

import (
	"testing"

	"github.com/chromedp/chromedp"
	"github.com/sageox/ox/internal/session/nativeimport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Prevents "Select all ready" ticking a recording the coworker removed, or a
// removed one that cannot be ticked at all.
func TestImportBrowserChromeSelectAllLeavesARemovedRecording(t *testing.T) {
	ctx := importBrowserChrome(t)
	const removed, missed = "aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa", "bbbbbbbb-2222-4222-8222-bbbbbbbbbbbb"
	cand := func(id string) *importCandidate {
		return &importCandidate{Session: nativeimport.Session{NativeID: id, Agent: nativeimport.AgentCodex, Prompts: 1, Replies: 1}, State: stateReady}
	}
	cands := []*importCandidate{cand(removed), cand(missed)}
	cands[0].Removed = true
	ln := mustLoopbackListener(t)
	b, err := newImportBrowser(ln.Addr().String(), "secret", importDestination{Team: "Test team", RepoID: "repo_removed", Visibility: "private"}, cands, browserFixturePreview)
	require.NoError(t, err)
	go serveUntilClosed(t, ln, b.handler())

	ticked := func(id string) string { return `document.querySelector('[data-select="` + id + `"]').checked` }
	var removedTicked, missedTicked bool
	var label string
	require.NoError(t, chromedp.Run(ctx,
		chromedp.Navigate(b.origin+"/#token=secret"), chromedp.WaitVisible(".quote", chromedp.ByQuery),
		chromedp.Click("#all", chromedp.ByQuery),
		chromedp.Evaluate(ticked(removed), &removedTicked),
		chromedp.Evaluate(ticked(missed), &missedTicked),
		chromedp.Text("#session-list", &label, chromedp.ByQuery),
	))
	assert.False(t, removedTicked)
	assert.True(t, missedTicked)
	assert.Contains(t, label, "Recording removed")

	require.NoError(t, chromedp.Run(ctx,
		chromedp.Click(`[data-select="`+removed+`"]`, chromedp.ByQuery),
		chromedp.Evaluate(ticked(removed), &removedTicked),
	))
	assert.True(t, removedTicked, "picked by hand")
}
