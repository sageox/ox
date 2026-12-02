package main

// plan_cli_parity_test.go drives the real `ox plan` commands for the three CLI
// findings in sageox/ox#2085 where `ox plan` and the web app disagreed about a
// plan, or where ox added to a plan what the author already knew. Each test
// asserts on what a coworker sees: the command's result and the saved plan.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/cli"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/ledger"
	"github.com/sageox/ox/internal/plan"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// savedPlanDir returns the one saved plan's directory.
func savedPlanDir(t *testing.T) plan.PlanInfo {
	t.Helper()
	plans, err := plan.List(findGitRoot())
	require.NoError(t, err)
	require.Len(t, plans, 1, "want exactly one saved plan")
	return plans[0]
}

// savedPlanBySlug returns the saved plan with slug.
func savedPlanBySlug(t *testing.T, slug string) plan.PlanInfo {
	t.Helper()
	plans, err := plan.List(findGitRoot())
	require.NoError(t, err)
	for _, p := range plans {
		if p.Slug == slug {
			return p
		}
	}
	t.Fatalf("no saved plan with slug %q among %d plans", slug, len(plans))
	return plan.PlanInfo{}
}

// TestPlanReview_AcceptsThePlanIDFromAWebLink runs `ox plan review` with the
// pln_ id a web link carries, and with the slug.
// Failure prevented: the id from the plan's web URL is rejected as "plan not
// found", so the coworker runs `ox plan list` to find the slug the link
// already names.
func TestPlanReview_AcceptsThePlanIDFromAWebLink(t *testing.T) {
	if testing.Short() {
		t.Skip("short: saves a plan through the real command")
	}
	root := newPlanCaptureTestRepo(t)
	initPlanTestLedger(t, root)
	t.Setenv("SAGEOX_AGENT_ID", "")
	t.Setenv("TMPDIR", t.TempDir()) // where the static export is written
	saved := cliCtx
	t.Cleanup(func() { cliCtx = saved })

	page := filepath.Join(root, ".context", "plan.html")
	writeAuthoredPage(t, page, "Review By Identifier")
	_, err := runPlanSaveCLI(t, "--file", page)
	require.NoError(t, err)
	info := savedPlanDir(t)
	require.True(t, strings.HasPrefix(info.PlanID, "pln_"), "saved plan has no pln_ id: %+v", info)

	for _, ref := range []string{info.PlanID, info.Slug} {
		t.Run(ref, func(t *testing.T) {
			cliCtx = &cli.Context{}
			cmd := &cobra.Command{}
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetContext(context.Background())
			// --no-serve: the review page is written and its path printed
			require.NoError(t, runPlanReview(cmd, ref, true, time.Second))
			assert.Contains(t, out.String(), "Rendered review page")
		})
	}

	t.Run("an id from another ledger names the way to find the slug", func(t *testing.T) {
		cmd := &cobra.Command{}
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetContext(context.Background())
		err := runPlanReview(cmd, "pln_019d0000-0000-7000-8000-000000000000", true, time.Second)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ox plan list")
	})
}

// writeAnnotationsFile writes body as the file --annotations names.
func writeAnnotationsFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "annotations.json")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
	return path
}

// TestPlanSaveFile_RefusesAnnotationsItCannotUse saves a page with an
// --annotations file that is a bare array, malformed, or missing.
// Failure prevented: the command exits 0, saves the plan with ox's own badges
// only, and prints a one-line hint a coworker scrolls past, so the judgment
// badges they wrote exist in no saved plan and nobody notices.
func TestPlanSaveFile_RefusesAnnotationsItCannotUse(t *testing.T) {
	tests := []struct {
		name    string
		body    string // "" with missing=true means no file
		missing bool
		want    []string
	}{
		{
			name: "bare array of badges",
			body: `[{"section":"Risk","kind":"judgment","type":"risk","why":"x"}]`,
			want: []string{"JSON array", `{"annotations":[`},
		},
		{
			name: "one badge not wrapped in the annotations object",
			body: `{"kind":"judgment","type":"risk","why":"duplicate directory"}`,
			want: []string{`no "annotations" key`, `{"annotations":[`},
		},
		{
			name: "annotations that are not a list",
			body: `{"annotations":"see the risk section"}`,
			want: []string{"parse annotations", "cannot unmarshal"},
		},
		{
			name: "json null",
			body: `null`,
			want: []string{`no "annotations" key`},
		},
		{
			name: "malformed json",
			body: `{"annotations": [`,
			want: []string{"parse annotations", "unexpected end of JSON input", `{"annotations":[`},
		},
		{
			name:    "file does not exist",
			missing: true,
			want:    []string{"read annotations"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newPlanCaptureTestRepo(t)
			initPlanTestLedger(t, root)
			t.Setenv("SAGEOX_AGENT_ID", "")
			page := filepath.Join(root, ".context", "plan.html")
			writeAuthoredPage(t, page, "Annotations Refused")

			annPath := filepath.Join(t.TempDir(), "absent.json")
			if !tt.missing {
				annPath = writeAnnotationsFile(t, tt.body)
			}
			out, err := runPlanSaveCLI(t, "--file", page, "--annotations", annPath)
			require.Error(t, err, "the save must fail, not fall back to ox's own badges; output:\n%s", out)
			for _, want := range tt.want {
				assert.Contains(t, err.Error(), want)
			}
			plans, lerr := plan.List(findGitRoot())
			require.NoError(t, lerr)
			assert.Empty(t, plans, "a refused save must leave nothing in the ledger")
		})
	}
}

// TestPlanSaveFile_KeepsTheAnnotationsObjectItIsGiven is the control: the
// merged annotations object ox documents is still saved as written.
// Failure prevented: tightening the refusals above also drops a good file.
func TestPlanSaveFile_KeepsTheAnnotationsObjectItIsGiven(t *testing.T) {
	if testing.Short() {
		t.Skip("short: saves a plan through the real command")
	}
	root := newPlanCaptureTestRepo(t)
	initPlanTestLedger(t, root)
	t.Setenv("SAGEOX_AGENT_ID", "")
	page := filepath.Join(root, ".context", "plan.html")
	writeAuthoredPage(t, page, "Annotations Kept")

	body := `{"annotations":[{"section":"Risk","kind":"judgment","type":"risk","why":"the ledger grows a duplicate directory"}]}`
	_, err := runPlanSaveCLI(t, "--file", page, "--annotations", writeAnnotationsFile(t, body))
	require.NoError(t, err)

	raw, err := os.ReadFile(filepath.Join(savedPlanDir(t).Dir, "annotations.json"))
	require.NoError(t, err)
	assert.Contains(t, string(raw), "the ledger grows a duplicate directory")
}

// TestPlanSaveFile_AcceptsAnEmptyAnnotationsList is the control for the
// wrapper check: a file that names the wrapper and holds no badges is a valid
// "I have none to add", the shape `ox plan enrich --json` prints for a plan
// with no badges.
// Failure prevented: requiring the wrapper also refuses an empty list.
func TestPlanSaveFile_AcceptsAnEmptyAnnotationsList(t *testing.T) {
	if testing.Short() {
		t.Skip("short: saves a plan through the real command")
	}
	for name, body := range map[string]string{
		"empty list": `{"annotations":[]}`,
		"null list":  `{"annotations":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			root := newPlanCaptureTestRepo(t)
			initPlanTestLedger(t, root)
			t.Setenv("SAGEOX_AGENT_ID", "")
			page := filepath.Join(root, ".context", "plan.html")
			writeAuthoredPage(t, page, "Annotations Empty")

			_, err := runPlanSaveCLI(t, "--file", page, "--annotations", writeAnnotationsFile(t, body))
			require.NoError(t, err)
		})
	}
}

// setGitIdentity sets the repo-local git identity the plan author runs under.
func setGitIdentity(t *testing.T, root, name, email string) {
	t.Helper()
	for _, kv := range [][2]string{{"user.name", name}, {"user.email", email}} {
		c := exec.Command("git", "config", "--local", kv[0], kv[1])
		c.Dir = root
		out, err := c.CombinedOutput()
		require.NoError(t, err, string(out))
	}
}

// writeCitingPage writes an authored page whose first section cites files.
func writeCitingPage(t *testing.T, path, title, heading string, files ...string) {
	t.Helper()
	var cites strings.Builder
	for _, f := range files {
		fmt.Fprintf(&cites, "<li><code>%s</code></li>", f)
	}
	body := fmt.Sprintf(`<!doctype html><html><head><meta charset="utf-8"></head><body>
<h1>%s</h1>
<h2>%s</h2><p>The %s work changes these files; keep the %s steady.</p><ul>%s</ul>
<h2>Risk</h2><p>Nothing else moves.</p>
<!-- %s -->
</body></html>`, title, heading, heading, heading, cites.String(), strings.Repeat("padding to clear the authored-page size floor. ", 600))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
}

// annotationsIn reads the annotations the plan saved in dir carries.
func annotationsIn(t *testing.T, dir string) []plan.Annotation {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "annotations.json"))
	require.NoError(t, err)
	var res plan.Result
	require.NoError(t, json.Unmarshal(raw, &res))
	return res.Annotations
}

// savedAnnotations reads the annotations the one saved plan carries.
func savedAnnotations(t *testing.T) []plan.Annotation {
	t.Helper()
	return annotationsIn(t, savedPlanDir(t).Dir)
}

// TestPlanSaveFile_LeavesOutTheAuthorsOwnMurmurs saves a plan that cites files
// the author and teammates murmured about.
// Failure prevented: on a team of one, every murmur the author wrote about
// their own work becomes a "collision" badge naming the author, so the plan
// fills with badges that carry nothing the author did not already know. The
// other direction matters as much: a teammate whose account name differs from
// the author's only by a separator ("johndoe" and "john-doe") is someone else,
// and dropping their collision hides real overlap.
func TestPlanSaveFile_LeavesOutTheAuthorsOwnMurmurs(t *testing.T) {
	if testing.Short() {
		t.Skip("short: saves a plan through the real command")
	}
	root := newPlanCaptureTestRepo(t)
	ledgerPath := initPlanTestLedger(t, root)
	t.Setenv("SAGEOX_AGENT_ID", "")
	setGitIdentity(t, root, "John Doe", "john-doe@test.sageox.ai")

	// the principal id a murmur carries is the author's git slug, "john-doe"
	now := time.Now().UTC()
	for i, m := range []ledger.MurmurFile{
		{ID: "own-1", PrincipalID: "john-doe", Topic: "wip", Metadata: map[string]string{"files": "internal/auth/token.go"}},
		{ID: "own-2", PrincipalID: "john-doe", Topic: "wip", Metadata: map[string]string{"files": "cmd/ox/plan.go"}},
		{ID: "mate-1", PrincipalID: "alice", Topic: "wip", Metadata: map[string]string{"files": "cmd/ox/plan.go"}},
		{ID: "mate-2", PrincipalID: "johndoe", Topic: "wip", Metadata: map[string]string{"files": "cmd/ox/plan.go"}},
	} {
		m.Timestamp = now.Add(-time.Duration(i+1) * time.Minute)
		_, err := ledger.WriteMurmur(ledgerPath, m)
		require.NoError(t, err)
	}
	// a test that finds no murmur at all proves nothing
	ctx, err := config.LoadProjectContext(root)
	require.NoError(t, err)
	require.Equal(t, ledgerPath, ctx.DefaultLedgerPath())
	murmurs, err := ledger.ReadMurmursInWindow(ledgerPath, 24)
	require.NoError(t, err)
	require.Len(t, murmurs, 4)

	page := filepath.Join(root, ".context", "plan.html")
	writeCitingPage(t, page, "Auth And Plan Changes", "Edit the token and plan files", "internal/auth/token.go", "cmd/ox/plan.go")
	_, err = runPlanSaveCLI(t, "--file", page)
	require.NoError(t, err)

	var collisions []string
	for _, a := range savedAnnotations(t) {
		if a.Type == plan.BadgeCollision {
			collisions = append(collisions, a.Why)
		}
	}
	require.Len(t, collisions, 2, "want only the two teammates' collisions, got %v", collisions)
	joined := strings.Join(collisions, "\n")
	assert.Contains(t, joined, "alice murmured editing cmd/ox/plan.go")
	assert.Contains(t, joined, "johndoe murmured editing cmd/ox/plan.go")
	assert.NotContains(t, joined, "john-doe murmured")
}

// TestPlanSaveFile_ResaveFromAnotherFileIsNotPriorArtForItself saves a plan,
// then saves a rewritten page under the same --slug from a different file, with
// an unrelated plan on the same topic already in the ledger.
// Failure prevented: the plan's first save comes back as "prior art" for its own
// revision, because ox recognizes a plan's own entry only by the file it was
// saved from. The unrelated plan must stay: it is real prior art, and the
// assertion that it surfaces proves prior art fired at all.
func TestPlanSaveFile_ResaveFromAnotherFileIsNotPriorArtForItself(t *testing.T) {
	if testing.Short() {
		t.Skip("short: saves three plans through the real command")
	}
	root := newPlanCaptureTestRepo(t)
	initPlanTestLedger(t, root)
	t.Setenv("SAGEOX_AGENT_ID", "")

	const heading = "Quarantine widget reconciliation pipeline"
	// one title and heading: ox's prior-art query must match every word of it
	save := func(file, slug string) {
		t.Helper()
		page := filepath.Join(root, ".context", file)
		writeCitingPage(t, page, "Widget Reconciliation", heading, "internal/widget/reconcile.go")
		_, err := runPlanSaveCLI(t, "--file", page, "--slug", slug)
		require.NoError(t, err)
	}

	save("other.html", "widget-notes")
	other := filepath.Base(savedPlanBySlug(t, "widget-notes").Dir)
	save("first.html", "widget-reconciliation")
	firstDir := savedPlanBySlug(t, "widget-reconciliation").Dir
	save("second.html", "widget-reconciliation")
	secondDir := savedPlanBySlug(t, "widget-reconciliation").Dir
	require.Equal(t, firstDir, secondDir, "the second save must revise the first plan in place")

	var priorArt []string
	for _, a := range annotationsIn(t, secondDir) {
		if a.Type == plan.BadgePriorArt {
			priorArt = append(priorArt, a.SourceURL)
		}
	}
	assert.Contains(t, priorArt, other, "the unrelated plan on the same topic is real prior art and must stay")
	assert.NotContains(t, priorArt, filepath.Base(firstDir), "the plan's own earlier save surfaced as prior art for itself")
}

// TestSplitAuthoredHTML_CarriesThePageDeclaredSlug verifies the input that
// `ox plan review --file` and the capture hook enrich names the slug the page
// declares, the same slug their save then revises.
// Failure prevented: a page that declares <meta name="ox-plan-slug"> and is
// re-saved through these routes lists its own earlier save as prior art.
func TestSplitAuthoredHTML_CarriesThePageDeclaredSlug(t *testing.T) {
	page := `<!doctype html><html><head><meta name="ox-plan-slug" content="Widget Plan"></head><body><h1>Widget</h1><h2>Steps</h2><p>Do it.</p></body></html>`
	got, authored := splitAuthoredHTML(plan.Input{Path: "/tmp/page.html", Raw: page})
	assert.NotNil(t, authored)
	assert.Equal(t, "widget-plan", got.Slug)

	undeclared, _ := splitAuthoredHTML(plan.Input{Path: "/tmp/page.html", Raw: `<!doctype html><html><body><h1>Widget</h1></body></html>`})
	assert.Empty(t, undeclared.Slug, "a title-derived slug is not identity")
}
