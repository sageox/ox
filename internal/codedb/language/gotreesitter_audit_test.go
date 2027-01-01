package language

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/testutil/gobuild"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// expectedGotreesitterSum is the content hash from go.sum for the pinned
// fork version of github.com/odvcencio/gotreesitter. Per ox-abtj: this
// dependency is a personal fork; the supply-chain risk is that the
// upstream account is compromised and a new tag retags the pinned version
// to point at malicious content. Our go.sum entry would reject that on `go mod
// download`, but a developer who runs `go get` and refreshes go.sum
// without auditing would silently miss the change. This test pins the
// expected sum so any drift (including legitimate updates) triggers a
// loud failure and forces a human review.
//
// If you ever bump this dependency:
//  1. Compare the diff against upstream tree-sitter / tree-sitter-go.
//  2. Update the constant to match the new go.sum line.
//  3. Note the audit findings in the commit message.
const expectedGotreesitterSum = `github.com/odvcencio/gotreesitter v1.0.0-rc.2 h1:0UJ4pMqCGJSkjx3tb+bpr/HscrFGmWzyl02CESoVv3s=`

// TestGotreesitterPinned asserts the expected content-hash line is
// present in go.sum. If this test fails, someone changed the dependency
// version or content and the supply-chain audit needs to be redone.
func TestGotreesitterPinned(t *testing.T) {
	// walk up from this test file to find the repo root (the dir
	// containing go.sum). Test runs from package dir so /../../.. lands
	// at the module root.
	_, thisFile, _, ok := runtime.Caller(0)
	require.True(t, ok, "could not resolve runtime caller")
	root := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", "..", ".."))

	sum, err := os.ReadFile(filepath.Join(root, "go.sum"))
	require.NoError(t, err, "go.sum should exist at module root")

	if !strings.Contains(string(sum), expectedGotreesitterSum) {
		t.Fatalf(
			"go.sum no longer contains the expected pin for "+
				"github.com/odvcencio/gotreesitter.\n\n"+
				"This is a personal-fork dependency (see ox-abtj). Any drift "+
				"requires human audit BEFORE the test pin is updated:\n"+
				"  1. Diff the new tag against upstream tree-sitter / tree-sitter-go.\n"+
				"  2. Confirm no malicious changes have been introduced.\n"+
				"  3. Update expectedGotreesitterSum with the new go.sum line.\n\n"+
				"Expected line:\n  %s",
			expectedGotreesitterSum,
		)
	}
}

// copyleftGrammarSymbol matches symbols of the grammars gotreesitter's
// licenses/grammars.json marks copyleft: caddy, disassembly and jq
// (GPL-3.0) and nim (MPL-2.0). jq and nim match only as a whole word of a Go
// identifier (nimLexExact, NimExternalScanner, grammars/jq.Language), so a
// name such as "minimum" does not.
var copyleftGrammarSymbol = regexp.MustCompile(`[Cc]addy|[Dd]isassembly|(^|[^A-Za-z])(jq|nim)([^a-z]|$)|(Jq|Nim)([^a-z]|$)`)

// TestReleaseBuildLinksNoCopyleftGrammar builds ox with the build tags of
// the ox builds in .config/goreleaser.yml and reads the binary's symbol
// table. Failure prevented: release binaries ship copyleft grammar code
// again, because a change imported gotreesitter's catch-all grammars package
// or a copyleft grammar, or a gotreesitter upgrade made its standalone
// grammar packages link other grammars' runtime support again (v1.0.0-rc.1
// stopped that, which is why the ox builds no longer set grammar_subset tags).
func TestReleaseBuildLinksNoCopyleftGrammar(t *testing.T) {
	if testing.Short() {
		t.Skip("short: builds the ox binary")
	}
	_, thisFile, _, ok := runtime.Caller(0)
	require.True(t, ok, "could not resolve runtime caller")
	root := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", "..", ".."))

	data, err := os.ReadFile(filepath.Join(root, ".config", "goreleaser.yml"))
	require.NoError(t, err)
	var config struct {
		Builds []struct {
			ID   string   `yaml:"id"`
			Main string   `yaml:"main"`
			Tags []string `yaml:"tags"`
		} `yaml:"builds"`
	}
	require.NoError(t, yaml.Unmarshal(data, &config))
	var tags []string
	oxBuilds := 0
	for _, b := range config.Builds {
		if b.Main != "./cmd/ox" {
			continue
		}
		if oxBuilds == 0 {
			tags = b.Tags
		}
		oxBuilds++
		require.Equal(t, tags, b.Tags, "goreleaser build %s must set the same tags as the other ox builds", b.ID)
	}
	require.NotZero(t, oxBuilds, "no ox build in .config/goreleaser.yml")

	bin := filepath.Join(t.TempDir(), "ox")
	build := exec.Command("go", "build", "-tags="+strings.Join(tags, ","), "-o", bin, "./cmd/ox")
	build.Dir = root
	build.Env = append(gobuild.Env(), "CGO_ENABLED=0") // safe: go build only; the built ox never runs
	out, err := build.CombinedOutput()
	require.NoError(t, err, "build ox with the goreleaser tags %v:\n%s", tags, out)

	nm, err := exec.Command("go", "tool", "nm", bin).Output()
	require.NoError(t, err)
	var catchAll, copyleft []string
	for _, sym := range strings.Split(string(nm), "\n") {
		switch {
		case !strings.Contains(sym, "odvcencio/gotreesitter"):
		case strings.Contains(sym, "odvcencio/gotreesitter/grammars."):
			catchAll = append(catchAll, sym)
		case copyleftGrammarSymbol.MatchString(sym):
			copyleft = append(copyleft, sym)
		}
	}
	if len(catchAll) > 0 {
		t.Errorf("ox links %d symbols of gotreesitter's catch-all grammars package, which compiles in "+
			"every bundled grammar, GPL-3.0 ones included. Import the per-language grammars/<language> "+
			"packages instead. First symbols:\n%s", len(catchAll), strings.Join(catchAll[:min(10, len(catchAll))], "\n"))
	}
	if len(copyleft) > 0 {
		t.Errorf("ox links %d symbols of copyleft grammars (caddy, disassembly, jq, nim). Keep them out of langs "+
			"(internal/codedb/symbols/extract.go). If langs has none, this gotreesitter version links other "+
			"grammars' runtime support into the standalone grammar packages ox imports. First symbols:\n%s",
			len(copyleft), strings.Join(copyleft[:min(10, len(copyleft))], "\n"))
	}
}
