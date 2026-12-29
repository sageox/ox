package main

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/lfs"
	"github.com/sageox/ox/internal/plan"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// TestRenderFreshHTML_ArtifactVerbatim pins the --artifact contract for an
// HTML-primary plan: the authored page is emitted BYTE-FOR-BYTE — no chrome,
// no meta stamp, no rewriting. Failure prevented: an "export" that silently
// mutates the author's page.
func TestRenderFreshHTML_ArtifactVerbatim(t *testing.T) {
	t.Setenv("SSH_CONNECTION", "test")
	t.Chdir(t.TempDir())

	srcDir := t.TempDir()
	authored := "<!doctype html>\n<html><head><title>T</title></head><body><h2>A</h2><script>go()</script></body></html>\n"
	planPath := filepath.Join(srcDir, "plan.html")
	if err := os.WriteFile(planPath, []byte(authored), 0o644); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(t.TempDir(), "out.html")

	cmd := planRenderCmd
	cmd.SetOut(&bytes.Buffer{})
	if err := runPlanRenderFresh(cmd, planPath, outPath, false, true, ""); err != nil {
		t.Fatalf("runPlanRenderFresh: %v", err)
	}
	got, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != authored {
		t.Error("artifact output differs from the authored bytes — verbatim contract broken")
	}
}

// TestRenderFreshHTML_InjectsChrome verifies the normal HTML-primary render:
// the emitted page is the authored one with the ox chrome bundle appended
// (review layer island + marker region), author markup preserved and NOT
// wrapped in the generated template.
func TestRenderFreshHTML_InjectsChrome(t *testing.T) {
	t.Setenv("SSH_CONNECTION", "test")
	t.Chdir(t.TempDir())

	srcDir := t.TempDir()
	authored := "<!doctype html>\n<html><head><title>Chrome T</title></head><body><h2>A</h2><p>body</p></body></html>\n"
	planPath := filepath.Join(srcDir, "plan.html")
	if err := os.WriteFile(planPath, []byte(authored), 0o644); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(t.TempDir(), "out.html")

	cmd := planRenderCmd
	cmd.SetOut(&bytes.Buffer{})
	if err := runPlanRenderFresh(cmd, planPath, outPath, false, false, ""); err != nil {
		t.Fatalf("runPlanRenderFresh: %v", err)
	}
	got, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	s := string(got)
	if !strings.Contains(s, plan.ChromeMarkerStart) || !strings.Contains(s, `id="ox-review-state"`) {
		t.Error("injected render missing the chrome bundle / review island")
	}
	if !strings.Contains(s, "<p>body</p>") {
		t.Error("authored markup lost")
	}
	if strings.Contains(s, `<nav class="toc">`) {
		t.Error("HTML-primary render must not be wrapped in the generated template")
	}
}

// TestRenderFresh_BundlesCompanionNextToOutput verifies Leg A end-to-end at the
// command layer: a plan whose markdown links a relative .html companion renders
// with the companion card AND the companion file is copied into companions/
// next to the -o output, so both the card link and the plan's own inline
// relative link resolve. Failure prevented: the hand-crafted interactive page
// orphaned as a dead href in a temp-file render.
func TestRenderFresh_BundlesCompanionNextToOutput(t *testing.T) {
	t.Setenv("SSH_CONNECTION", "test") // headless: never open a browser
	t.Chdir(t.TempDir())               // outside any git repo: findGitRoot()=="" so no ledger save

	srcDir := t.TempDir()
	companion := filepath.Join(srcDir, "deep-dive.html")
	if err := os.WriteFile(companion, []byte("<html>rich</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	planPath := filepath.Join(srcDir, "plan.md")
	planMD := "# Companion Plan\n\nSee [the deep-dive](deep-dive.html).\n\n## One\n\na\n\n## Two\n\nb\n"
	if err := os.WriteFile(planPath, []byte(planMD), 0o644); err != nil {
		t.Fatal(err)
	}

	outDir := t.TempDir()
	outPath := filepath.Join(outDir, "render.html")

	cmd := planRenderCmd
	cmd.SetOut(&bytes.Buffer{})
	if err := cmd.Flags().Set("file", planPath); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Flags().Set("file", "") })
	if err := runPlanRenderFresh(cmd, planPath, outPath, false, false, ""); err != nil {
		t.Fatalf("runPlanRenderFresh: %v", err)
	}

	html, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	if !strings.Contains(string(html), `href="companions/deep-dive.html"`) {
		t.Error("render missing the companion card link")
	}
	copied, err := os.ReadFile(filepath.Join(outDir, "companions", "deep-dive.html"))
	if err != nil {
		t.Fatalf("companion not copied next to output: %v", err)
	}
	if string(copied) != "<html>rich</html>" {
		t.Errorf("companion content rewritten: %q", copied)
	}
	inline, err := os.ReadFile(filepath.Join(outDir, "deep-dive.html"))
	if err != nil {
		t.Fatalf("companion not copied to preserve inline markdown link: %v", err)
	}
	if string(inline) != "<html>rich</html>" {
		t.Errorf("inline companion content rewritten: %q", inline)
	}
}

func TestPlanFileRenderAndReviewConfineCompanions(t *testing.T) {
	for _, mode := range []string{"render", "review"} {
		t.Run(mode, func(t *testing.T) {
			root := newPlanCaptureTestRepo(t)
			t.Setenv("SSH_CONNECTION", "test")
			src, outside, outDir := t.TempDir(), t.TempDir(), t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(outside, "details.html"), []byte("private local bytes"), 0o600))
			if err := os.Symlink(filepath.Join(outside, "details.html"), filepath.Join(src, "escape.html")); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			require.NoError(t, os.Symlink(outside, filepath.Join(src, "nested")))
			require.NoError(t, os.WriteFile(filepath.Join(src, "safe.html"), []byte("<p>safe</p>"), 0o600))
			file := filepath.Join(src, "plan.md")
			require.NoError(t, os.WriteFile(file, []byte("# Confined companions\n\n[file](escape.html) [nested](nested/details.html) [safe](safe.html)\n"), 0o600))
			cmd := &cobra.Command{}
			cmd.SetOut(&bytes.Buffer{})
			if mode == "render" {
				require.NoError(t, runPlanRenderFresh(cmd, file, filepath.Join(outDir, "render.html"), false, false, ""))
			} else {
				_, err := reviewSaveDraft(cmd, file)
				require.NoError(t, err)
			}
			plans, err := plan.List(root)
			require.NoError(t, err)
			require.Len(t, plans, 1, "file-backed path must actually save a plan")
			dirs := []string{plans[0].Dir}
			if mode == "render" {
				dirs = append(dirs, outDir)
			}
			for _, dir := range dirs {
				data, err := os.ReadFile(filepath.Join(dir, plan.CompanionsDir, "safe.html"))
				require.NoError(t, err)
				require.Equal(t, "<p>safe</p>", string(data))
				for _, rel := range []string{"companions/escape.html", "companions/details.html", "escape.html", "nested/details.html"} {
					require.NoFileExists(t, filepath.Join(dir, filepath.FromSlash(rel)))
				}
			}
		})
	}
}

func TestPlanFileReviewRecordsCleanCompanionsAfterRefusal(t *testing.T) {
	root := newPlanCaptureTestRepo(t)
	src := t.TempDir()
	for _, name := range []string{"overview.html", "private.html", "timeline.html"} {
		data := "<p>" + name + "</p>"
		if name == "private.html" {
			data = "<p>AKIA" + "QWERTYUIOPASDFGH</p>"
		}
		require.NoError(t, os.WriteFile(filepath.Join(src, name), []byte(data), 0o600))
	}
	file := filepath.Join(src, "plan.md")
	require.NoError(t, os.WriteFile(file, []byte("# Mixed companions\n\n[overview](overview.html) [private](private.html) [timeline](timeline.html)\n"), 0o600))
	cmd := &cobra.Command{}
	cmd.SetOut(&bytes.Buffer{})
	slug, err := reviewSaveDraft(cmd, file)
	require.NoError(t, err)
	_, _, info, err := plan.Load(root, slug)
	require.NoError(t, err)
	planDir := info.Dir
	meta, err := plan.LoadMeta(planDir)
	require.NoError(t, err)
	require.Equal(t, []string{"overview.html", "timeline.html"}, meta.Companions)
	require.NoFileExists(t, filepath.Join(planDir, "companions", "private.html"))
	require.NoFileExists(t, filepath.Join(planDir, "private.html"))
	srv, _, _ := newTestReviewServer(t, planDir)
	for _, name := range []string{"overview.html", "private.html", "timeline.html"} {
		resp, err := http.Get(srv.URL + "/companions/" + name)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		if name == "private.html" {
			require.Equal(t, http.StatusNotFound, resp.StatusCode)
		} else {
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Equal(t, "<p>"+name+"</p>", string(body))
		}
	}
}

func TestRenderFresh_LocalExportAllowsOversizedCompanion(t *testing.T) {
	t.Setenv("SSH_CONNECTION", "test")
	t.Chdir(t.TempDir()) // outside any git repo: capture disabled

	srcDir, outDir := t.TempDir(), t.TempDir()
	// Use whitespace-padded HTML so the file exceeds the 8 MiB companion cap
	// without creating an 8 MiB unbroken token that triggers NFA backtracking
	// in secretguard regexes.
	large := "<p>" + strings.Repeat(" ", (8<<20)-6) + "</p>"
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "timeline.html"), []byte(large), 0o600))
	planPath := filepath.Join(srcDir, "plan.md")
	require.NoError(t, os.WriteFile(planPath, []byte("# Local Export\n\nSee [timeline](timeline.html).\n"), 0o600))
	outPath := filepath.Join(outDir, "render.html")

	cmd := &cobra.Command{}
	cmd.SetOut(&bytes.Buffer{})
	require.NoError(t, runPlanRenderFresh(cmd, planPath, outPath, false, false, ""))

	html, err := os.ReadFile(outPath)
	require.NoError(t, err)
	require.Contains(t, string(html), `href="companions/timeline.html"`)
	require.FileExists(t, filepath.Join(outDir, plan.CompanionsDir, "timeline.html"))
	require.FileExists(t, filepath.Join(outDir, "timeline.html"))
}

func TestRenderFresh_SavedRenderOmitsOversizedCompanionCard(t *testing.T) {
	root := newPlanCaptureTestRepo(t)
	t.Setenv("SSH_CONNECTION", "test")

	srcDir, outDir := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "overview.html"), []byte("<p>overview</p>"), 0o600))
	oversized := []byte("<p>" + strings.Repeat(" ", (8<<20)-6) + "</p>")
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "timeline.html"), oversized, 0o600))
	planPath := filepath.Join(srcDir, "plan.md")
	require.NoError(t, os.WriteFile(planPath, []byte("# Captured Render\n\n[overview](overview.html) [timeline](timeline.html)\n"), 0o600))
	outPath := filepath.Join(outDir, "render.html")

	cmd := &cobra.Command{}
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	require.NoError(t, runPlanRenderFresh(cmd, planPath, outPath, true, false, ""))

	plans, err := plan.List(root)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	planDir := plans[0].Dir

	// In headless mode with --open and an explicit -o export whose companions
	// exceed the Ledger limit, the opened path must be the complete local export,
	// not the Ledger copy that omitted the oversized companion.
	require.Equal(t, 2, strings.Count(stdout.String(), "Rendered HTML: "+outPath))
	require.NotContains(t, stdout.String(), "Plan HTML:")

	meta, err := plan.LoadMeta(planDir)
	require.NoError(t, err)
	require.Equal(t, []string{"overview.html"}, meta.Companions)

	savedHTML, err := os.ReadFile(filepath.Join(planDir, "plan.html"))
	require.NoError(t, err)
	require.Contains(t, string(savedHTML), `href="companions/overview.html"`)
	require.NotContains(t, string(savedHTML), `href="companions/timeline.html"`)
	require.FileExists(t, filepath.Join(planDir, plan.CompanionsDir, "overview.html"))
	require.NoFileExists(t, filepath.Join(planDir, plan.CompanionsDir, "timeline.html"))

	// Local -o export still includes both companions.
	localHTML, err := os.ReadFile(outPath)
	require.NoError(t, err)
	require.Contains(t, string(localHTML), `href="companions/overview.html"`)
	require.Contains(t, string(localHTML), `href="companions/timeline.html"`)
	require.FileExists(t, filepath.Join(outDir, plan.CompanionsDir, "timeline.html"))
}

func TestRenderFresh_FailedExportFallsBackToSavedPlan(t *testing.T) {
	root := newPlanCaptureTestRepo(t)
	t.Setenv("SSH_CONNECTION", "test")

	srcDir, outDir := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "overview.html"), []byte("<p>overview</p>"), 0o600))
	oversized := []byte("<p>" + strings.Repeat(" ", (8<<20)-6) + "</p>")
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "timeline.html"), oversized, 0o600))
	planPath := filepath.Join(srcDir, "plan.md")
	require.NoError(t, os.WriteFile(planPath, []byte("# Fallback Render\n\n[overview](overview.html) [timeline](timeline.html)\n"), 0o600))
	missingOut := filepath.Join(outDir, "missing-dir", "render.html")

	cmd := &cobra.Command{}
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	require.NoError(t, runPlanRenderFresh(cmd, planPath, missingOut, true, false, ""))

	plans, err := plan.List(root)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	savedPath := filepath.Join(plans[0].Dir, "plan.html")

	// When the explicit -o export cannot be written, --open falls back to the
	// saved Ledger copy rather than reporting the nonexistent export path.
	require.Contains(t, stdout.String(), "Rendered HTML: "+savedPath)
	require.NotContains(t, stdout.String(), missingOut)
}

func TestSavedCompanionFilesConfinesToPlanDir(t *testing.T) {
	planDir, outside := t.TempDir(), t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(planDir, plan.CompanionsDir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(planDir, plan.CompanionsDir, "good.html"), []byte("<p>ok</p>"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.html"), []byte("outside"), 0o600))
	if err := os.Symlink(filepath.Join(outside, "secret.html"), filepath.Join(planDir, plan.CompanionsDir, "escape.html")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	require.NoError(t, os.WriteFile(filepath.Join(planDir, "meta.json"), []byte(`{"companions":["good.html","escape.html","../bad.html"]}`), 0o600))

	got := savedCompanionFiles(planDir)
	require.Len(t, got, 1)
	require.Equal(t, "good.html", got[0].Name)
	require.Equal(t, planDir, got[0].SrcRoot)
}

// TestEmitRenderedHTML_FallsBackFromPointerToFreshBytes verifies `ox plan render
// --open` still opens real HTML when the saved ledger copy is an LFS pointer.
// Failure prevented: image-heavy renders save as pointers, then `--open` only
// surfaces the pointer-backed ledger path instead of the fresh render bytes this
// process already has in hand.
func TestEmitRenderedHTML_FallsBackFromPointerToFreshBytes(t *testing.T) {
	t.Setenv("SSH_CONNECTION", "test")

	savedDir := t.TempDir()
	htmlPath := filepath.Join(savedDir, "plan.html")
	ref := lfs.NewFileRef([]byte(strings.Repeat("x", 400_000)))
	if err := lfs.WritePointerFile(htmlPath, lfs.AssertUploaded(ref)); err != nil {
		t.Fatalf("write pointer: %v", err)
	}

	htmlBytes := []byte("<html><body>fresh render</body></html>")
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)

	emitRenderedHTML(cmd, htmlBytes, savedDir, "", true, "large-plan", nil)

	got := strings.TrimSpace(out.String())
	const prefix = "Rendered HTML: "
	if !strings.HasPrefix(got, prefix) {
		t.Fatalf("expected rendered HTML path, got %q", got)
	}
	target := strings.TrimPrefix(got, prefix)
	if target == htmlPath {
		t.Fatalf("expected fallback path instead of pointer file %q", htmlPath)
	}
	b, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read fallback render: %v", err)
	}
	if string(b) != string(htmlBytes) {
		t.Fatalf("fallback render mismatch: got %q want %q", string(b), string(htmlBytes))
	}
}
