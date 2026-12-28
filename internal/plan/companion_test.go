package plan

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDetectCompanionLinks(t *testing.T) {
	dir := t.TempDir()
	present := filepath.Join(dir, "deep-dive.html")
	if err := os.WriteFile(present, []byte("<html></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "viz")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(sub, "timeline.html")
	if err := os.WriteFile(nested, []byte("<html></html>"), 0o644); err != nil {
		t.Fatal(err)
	}

	raw := `# Plan

See [the interactive companion](deep-dive.html) and [timeline](viz/timeline.html).
Also [the same again](deep-dive.html), [a URL](https://example.com/x.html),
[an absolute path](/etc/x.html), and [a dangling link](missing.html).
`
	got := DetectCompanionLinks(raw, dir)
	want := []string{present, nested}
	if len(got) != len(want) {
		t.Fatalf("DetectCompanionLinks = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("link[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	files := DetectCompanionFiles(raw, dir)
	wantRel := []string{"deep-dive.html", "viz/timeline.html"}
	if len(files) != len(wantRel) {
		t.Fatalf("DetectCompanionFiles = %+v, want %d files", files, len(wantRel))
	}
	for i := range wantRel {
		if files[i].RelPath != wantRel[i] {
			t.Errorf("file[%d].RelPath = %q, want %q", i, files[i].RelPath, wantRel[i])
		}
	}

	if got := DetectCompanionLinks(raw, ""); got != nil {
		t.Errorf("empty baseDir (stdin plan) must detect nothing, got %v", got)
	}
}

func TestCopyCompanions(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()
	a := filepath.Join(src, "a.html")
	if err := os.WriteFile(a, []byte("<html>A</html>"), 0o644); err != nil {
		t.Fatal(err)
	}

	names, err := CopyCompanions([]CompanionFile{{Name: "a.html", SrcPath: a, RelPath: "docs/a.html"}}, dst)
	if err != nil {
		t.Fatalf("CopyCompanions: %v", err)
	}
	if len(names) != 1 || names[0] != "a.html" {
		t.Fatalf("names = %v", names)
	}
	b, err := os.ReadFile(filepath.Join(dst, CompanionsDir, "a.html"))
	if err != nil {
		t.Fatalf("copied companion unreadable: %v", err)
	}
	if string(b) != "<html>A</html>" {
		t.Errorf("companion content rewritten: %q", b)
	}
	inline, err := os.ReadFile(filepath.Join(dst, "docs", "a.html"))
	if err != nil {
		t.Fatalf("inline companion link copy unreadable: %v", err)
	}
	if string(inline) != "<html>A</html>" {
		t.Errorf("inline companion content rewritten: %q", inline)
	}
}

func TestDetectCompanionFilesConfinement(t *testing.T) {
	src, outside := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "safe.html"), []byte("<p>safe</p>"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "details.html"), []byte("private local bytes"), 0o600))
	if err := os.Symlink(filepath.Join(outside, "details.html"), filepath.Join(src, "escape.html")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	relativeOutside, err := filepath.Rel(src, outside)
	require.NoError(t, err)
	require.NoError(t, os.Symlink(relativeOutside, filepath.Join(src, "nested")))
	require.NoError(t, os.Symlink("safe.html", filepath.Join(src, "local.html")))
	require.NoError(t, os.Mkdir(filepath.Join(src, "directory.html"), 0o700))
	raw := "[file](escape.html) [directory](nested/details.html) [not regular](directory.html) [local](local.html)"
	require.Nil(t, DetectCompanionFiles(raw, filepath.Join(src, "does-not-exist")))
	files := DetectCompanionFiles(raw, src)
	require.Len(t, files, 1)
	require.Equal(t, "local.html", files[0].Name)
	dst := t.TempDir()
	_, err = CopyCompanions(files, dst)
	require.NoError(t, err)
	data, err := os.ReadFile(filepath.Join(dst, CompanionsDir, "local.html"))
	require.NoError(t, err)
	require.Equal(t, "<p>safe</p>", string(data))
}

func TestCopyCompanionsRechecksConfinement(t *testing.T) {
	for _, swap := range []string{"file", "parent", "non-regular"} {
		t.Run(swap, func(t *testing.T) {
			src, outside, dst := t.TempDir(), t.TempDir(), t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(src, "nested"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(src, "nested", "details.html"), []byte("<p>safe</p>"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(outside, "details.html"), []byte("private local bytes"), 0o600))
			files := DetectCompanionFiles("[details](nested/details.html)", src)
			require.Len(t, files, 1)
			link, target := filepath.Join(src, "nested", "details.html"), filepath.Join(outside, "details.html")
			if swap == "parent" {
				link, target = filepath.Join(src, "nested"), outside
			}
			require.NoError(t, os.Rename(link, link+".old"))
			if swap == "non-regular" {
				require.NoError(t, os.Mkdir(link, 0o700))
			} else if err := os.Symlink(target, link); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			names, err := CopyCompanions(files, dst)
			require.Error(t, err)
			require.Empty(t, names)
			require.NoFileExists(t, filepath.Join(dst, CompanionsDir, "details.html"))
			require.NoFileExists(t, filepath.Join(dst, "nested", "details.html"))
		})
	}
}

func TestCopyCompanionsRefusesSecrets(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		src, dst := t.TempDir(), t.TempDir()
		const canary = "AKIA" + "QWERTYUIOPASDFGH"
		require.NoError(t, os.WriteFile(filepath.Join(src, "details.html"), []byte("<p>"+canary+"</p>"), 0o600))
		files := DetectCompanionFiles("[details](details.html)", src)
		require.Len(t, files, 1)
		if explicit {
			files[0].SrcRoot = ""
		}
		names, err := CopyCompanions(files, dst)
		require.ErrorContains(t, err, "refused")
		require.NotContains(t, err.Error(), canary)
		require.Empty(t, names)
		require.NoFileExists(t, filepath.Join(dst, CompanionsDir, "details.html"))
		require.NoFileExists(t, filepath.Join(dst, "details.html"))
	}
}

func TestCopyCompanions_PublicationSizeLimit(t *testing.T) {
	const limit = 8 << 20
	for _, size := range []int{limit, limit + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			src, dest := t.TempDir(), t.TempDir()
			// Use 'x' rather than 'a': an 8 MiB run of 'a' satisfies the
			// dropbox-long-lived-api-token literal pre-screen ("aaaaaaaaaa") and
			// forces a multi-second full-buffer regex scan.
			data := bytes.Repeat([]byte("x"), size)
			path := filepath.Join(src, "large.html")
			require.NoError(t, os.WriteFile(path, data, 0o600))
			names, err := CopyCompanions([]CompanionFile{{Name: "large.html", SrcPath: path, SrcRoot: src, RelPath: "docs/large.html"}}, dest)
			if size > limit {
				require.ErrorContains(t, err, "large.html")
				require.ErrorContains(t, err, "publication scan limit")
				require.Empty(t, names)
				require.NoFileExists(t, filepath.Join(dest, "companions", "large.html"))
				require.NoFileExists(t, filepath.Join(dest, "docs", "large.html"))
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{"large.html"}, names)
			for _, rel := range []string{"companions/large.html", "docs/large.html"} {
				got, err := os.ReadFile(filepath.Join(dest, rel))
				require.NoError(t, err)
				require.True(t, bytes.Equal(data, got), "copied %s bytes differ", rel)
			}
		})
	}
}

func TestCopyCompanions_ContinuesAfterRefusals(t *testing.T) {
	src, dest := t.TempDir(), t.TempDir()
	names := []string{"overview.html", "private.html", "other-private.html", "timeline.html"}
	var files []CompanionFile
	for _, name := range names {
		data := "<p>" + name + "</p>"
		if strings.Contains(name, "private") {
			data = "<p>AKIA" + "QWERTYUIOPASDFGH</p>"
		}
		path := filepath.Join(src, name)
		require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
		files = append(files, CompanionFile{Name: name, SrcPath: path, SrcRoot: src, RelPath: "docs/" + name})
	}
	got, err := CopyCompanions(files, dest)
	require.ErrorContains(t, err, "private.html")
	require.ErrorContains(t, err, "other-private.html")
	require.Equal(t, []string{"overview.html", "timeline.html"}, got)
	for _, name := range names {
		for _, dir := range []string{"companions", "docs"} {
			path := filepath.Join(dest, dir, name)
			if strings.Contains(name, "private") {
				require.NoFileExists(t, path)
			} else {
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, "<p>"+name+"</p>", string(data))
			}
		}
	}
}

func TestCopyCompanionsLocalAllowsOversizedAndRefusesSecrets(t *testing.T) {
	src, dest := t.TempDir(), t.TempDir()
	const canary = "AKIA" + "QWERTYUIOPASDFGH"
	large := bytes.Repeat([]byte("x"), (8<<20)+1)
	require.NoError(t, os.WriteFile(filepath.Join(src, "large.html"), large, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(src, "secret.html"), []byte("<p>"+canary+"</p>"), 0o600))
	files := DetectCompanionFiles("[large](large.html) [secret](secret.html)", src)
	require.Len(t, files, 2)
	require.Len(t, FilterCompanions(files, 0), 1)
	require.Empty(t, FilterCompanions(files, 8<<20))

	got, err := CopyCompanionsLocal(files, dest)
	require.ErrorContains(t, err, "refused")
	require.Equal(t, []string{"large.html"}, got)
	require.FileExists(t, filepath.Join(dest, CompanionsDir, "large.html"))
	require.NoFileExists(t, filepath.Join(dest, CompanionsDir, "secret.html"))
}

func TestCopyCompanionsAllowsBenignJSAndRefusesScriptCredentials(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	const canary = "AKIA" + "QWERTYUIOPASDFGH"
	benignHTML := `<!doctype html><script>const cache_key = "active-tab";</script>`
	credHTML := `<!doctype html><script>const api_key = "opaqueSentinel99xZ";</script>`
	awsHTML := `<!doctype html><script>const cache_key = "` + canary + `";</script>`
	require.NoError(t, os.WriteFile(filepath.Join(src, "tabs.html"), []byte(benignHTML), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(src, "cred.html"), []byte(credHTML), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(src, "aws.html"), []byte(awsHTML), 0o600))

	files := DetectCompanionFiles("[tabs](tabs.html) [cred](cred.html) [aws](aws.html)", src)
	require.Len(t, files, 3)

	names, err := CopyCompanions(files, dst)
	require.ErrorContains(t, err, "refused")
	require.NotContains(t, err.Error(), canary)
	require.Equal(t, []string{"tabs.html"}, names)
	require.FileExists(t, filepath.Join(dst, CompanionsDir, "tabs.html"))
	require.NoFileExists(t, filepath.Join(dst, CompanionsDir, "cred.html"))
	require.NoFileExists(t, filepath.Join(dst, CompanionsDir, "aws.html"))
}

func TestCopyCompanionsRejectsEscapingSymlinks(t *testing.T) {
	src := filepath.Join(t.TempDir(), "a.html")
	if err := os.WriteFile(src, []byte("<html>companion</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		link    string
		target  string
		relPath string
	}{
		{"companions directory", "companions", ".", ""},
		{"companion leaf", "companions/a.html", "a.html", ""},
		{"dangling companion leaf", "companions/a.html", "missing.html", ""},
		{"inline directory", "docs", ".", "docs/a.html"},
		{"inline directory creation", "docs", ".", "docs/nested/a.html"},
		{"inline leaf", "docs/a.html", "a.html", "docs/a.html"},
		{"dangling inline leaf", "docs/a.html", "missing.html", "docs/a.html"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, linkType := range []string{"absolute", "relative"} {
				t.Run(linkType, func(t *testing.T) {
					base := t.TempDir()
					dst := filepath.Join(base, "output")
					outside := filepath.Join(base, "outside")
					if err := os.Mkdir(outside, 0o755); err != nil {
						t.Fatal(err)
					}
					victim := filepath.Join(outside, "a.html")
					if err := os.WriteFile(victim, []byte("original"), 0o644); err != nil {
						t.Fatal(err)
					}
					link := filepath.Join(dst, filepath.FromSlash(tc.link))
					if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
						t.Fatal(err)
					}
					target := filepath.Join(outside, tc.target)
					if linkType == "relative" {
						var err error
						target, err = filepath.Rel(filepath.Dir(link), target)
						if err != nil {
							t.Fatal(err)
						}
					}
					if err := os.Symlink(target, link); err != nil {
						t.Skipf("symlinks unavailable: %v", err)
					}

					files := []CompanionFile{{Name: "a.html", SrcPath: src, RelPath: tc.relPath}}
					if _, err := CopyCompanions(files, dst); err == nil {
						t.Error("CopyCompanions accepted an escaping symlink")
					}
					data, err := os.ReadFile(victim)
					if err != nil {
						t.Fatal(err)
					}
					if string(data) != "original" {
						t.Errorf("file outside output directory overwritten: %q", data)
					}
					entries, err := os.ReadDir(outside)
					if err != nil {
						t.Fatal(err)
					}
					if len(entries) != 1 || entries[0].Name() != "a.html" {
						t.Errorf("created files or directories outside output directory: %v", entries)
					}
				})
			}
		})
	}
}

func TestCopyCompanionsRejectsInvalidPaths(t *testing.T) {
	src := filepath.Join(t.TempDir(), "a.html")
	if err := os.WriteFile(src, []byte("<html>companion</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		label   string
		name    string
		relPath string
	}{
		{"empty name", "", ""},
		{"dot name", ".", ""},
		{"parent name", "..", ""},
		{"nested name", "docs/a.html", ""},
		{"traversal name", "../a.html", ""},
		{"absolute name", src, ""},
		{"backslash name", `docs\a.html`, ""},
		{"nul name", "a\x00.html", ""},
		{"dot link", "a.html", "."},
		{"parent link", "a.html", ".."},
		{"traversal link", "a.html", "../a.html"},
		{"embedded traversal link", "a.html", "docs/../a.html"},
		{"absolute link", "a.html", src},
		{"backslash link", "a.html", `docs\a.html`},
		{"nul link", "a.html", "docs/a\x00.html"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			files := []CompanionFile{{Name: tc.name, SrcPath: src, RelPath: tc.relPath}}
			names, err := CopyCompanions(files, t.TempDir())
			if err == nil {
				t.Fatal("CopyCompanions accepted an invalid destination path")
			}
			if len(names) != 0 {
				t.Errorf("invalid companion recorded as copied: %v", names)
			}
		})
	}
}

func TestCopyCompanionsPreservesExistingInlineFile(t *testing.T) {
	dst := t.TempDir()
	src := filepath.Join(t.TempDir(), "a.html")
	if err := os.WriteFile(src, []byte("<html>companion</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	inline := filepath.Join(dst, "a.html")
	if err := os.WriteFile(inline, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := CopyCompanions([]CompanionFile{{Name: "a.html", SrcPath: src, RelPath: "a.html"}}, dst); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(inline)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "original" {
		t.Errorf("existing inline file overwritten: %q", data)
	}
}

func TestCompanionRefs(t *testing.T) {
	refs := CompanionRefs([]string{"a.html", "", "../evil.html", "b.html"})
	if len(refs) != 2 {
		t.Fatalf("refs = %+v, want 2 sane entries", refs)
	}
	if refs[0].Href != "companions/a.html" || refs[1].Href != "companions/b.html" {
		t.Errorf("hrefs = %q, %q", refs[0].Href, refs[1].Href)
	}
}

// TestSavePreservesCompanionsOnResave pins the read-merge rule: a re-save that
// carries no companions (the hook draft, a later `ox plan` run) must not wipe
// the list RecordCompanions already stored.
func TestSavePreservesCompanionsOnResave(t *testing.T) {
	ledger := t.TempDir()
	withLedger(t, ledger)

	created := time.Date(2026, 7, 25, 10, 0, 0, 0, time.UTC)
	in := Input{Raw: "# Companion plan\n\nBody."}
	meta := Meta{Topic: "Companion plan", CreatedAt: created}

	dir, _, err := Save("/fake/git/root", in, Result{}, nil, meta)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := RecordCompanions(dir, []string{"deep-dive.html"}); err != nil {
		t.Fatalf("RecordCompanions: %v", err)
	}
	// duplicate record must not double up
	if err := RecordCompanions(dir, []string{"deep-dive.html", "extra.html"}); err != nil {
		t.Fatalf("RecordCompanions (2nd): %v", err)
	}

	if _, _, err := Save("/fake/git/root", in, Result{}, nil, meta); err != nil {
		t.Fatalf("re-Save: %v", err)
	}
	got, err := LoadMeta(dir)
	if err != nil {
		t.Fatalf("LoadMeta: %v", err)
	}
	want := []string{"deep-dive.html", "extra.html"}
	if len(got.Companions) != len(want) {
		t.Fatalf("Companions after re-save = %v, want %v", got.Companions, want)
	}
	for i := range want {
		if got.Companions[i] != want[i] {
			t.Errorf("Companions[%d] = %q, want %q", i, got.Companions[i], want[i])
		}
	}
}
