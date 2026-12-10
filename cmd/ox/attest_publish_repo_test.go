package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sageox/ox/internal/attestpublication"
	"github.com/sageox/ox/internal/auth"
	"github.com/sageox/ox/internal/config"
	"github.com/sageox/ox/internal/repotools"
	"github.com/stretchr/testify/require"
)

const (
	attestFlagRepo  = "repo_01936d5a-0000-7abc-8def-0123456789ab"
	attestOtherRepo = "repo_01936d5a-0001-7abc-8def-0123456789ab"
	attestTestRunID = "bdd_00000000-0000-7000-8000-000000000001"
)

// attestResumableOutput builds an --out directory holding a completed journal,
// so a publish is exactly one status read against whichever repo it resolves.
// journaledRepo "" leaves the journal as releases before --repo wrote it.
func attestResumableOutput(t *testing.T, journaledRepo string) (export, out string, pkg attestpublication.Package) {
	t.Helper()
	raw, err := os.ReadFile(repoPath("..", "..", "internal", "attestpublication", "contract", "testdata", "conformance", "valid", "run-all-outcomes.json"))
	require.NoError(t, err)
	export, out = t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(export, "run.json"), raw, 0o600))
	pkg, err = attestpublication.BuildPackage(export, filepath.Join(out, "attest-run.zip"))
	require.NoError(t, err)
	journal, err := attestpublication.NewPendingJournal(pkg)
	require.NoError(t, err)
	journal.RunID, journal.Completed, journal.RepoID = attestTestRunID, true, journaledRepo
	require.NoError(t, attestpublication.SaveJournal(filepath.Join(out, "attest-upload.json"), journal))
	return export, out, pkg
}

// attestStatusServer answers every request with a published run and records
// the request paths, so a test can assert which repo was addressed.
func attestStatusServer(t *testing.T, pkg attestpublication.Package) (*httptest.Server, *[]string) {
	t.Helper()
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"run_id": attestTestRunID, "status": "published", "source_run_id": pkg.Run.SourceRunID,
			"corpus_key": pkg.Run.Corpus.Key, "created_at": "2026-01-01T00:00:00Z", "diagnostics": []any{},
		}})
	}))
	t.Cleanup(server.Close)
	return server, &paths
}

func attestSignIn(t *testing.T, ep string) {
	t.Helper()
	t.Setenv("SAGEOX_TOKEN", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	require.NoError(t, auth.SaveTokenForEndpoint(ep, &auth.StoredToken{AccessToken: "test-access-token", ExpiresAt: time.Now().Add(time.Hour)}))
}

// --- A. --repo names the destination ---

// Failure prevented: a directory holding several suites cannot publish each to
// its own repo, because the destination can only come from a checkout's config.
func TestAttestPublishRepoFlagOutsideAnyCheckout(t *testing.T) {
	// The journal carries no destination, as one written before --repo existed.
	export, out, pkg := attestResumableOutput(t, "")
	server, paths := attestStatusServer(t, pkg)
	attestSignIn(t, server.URL)
	t.Setenv("SAGEOX_ENDPOINT", server.URL)
	t.Chdir(t.TempDir())
	_, err := repotools.FindRepoRoot(repotools.VCSGit)
	require.Error(t, err, "test directory must be outside any git checkout for this test to mean anything")

	cmd := attestBoundaryCommand(export, out)
	require.NoError(t, cmd.Flags().Set("repo", attestFlagRepo))
	cmd.SetOut(&bytes.Buffer{})
	require.NoError(t, runAttestPublish(cmd, nil))
	require.Equal(t, []string{"GET /api/v1/repos/" + attestFlagRepo + "/attest/runs/" + attestTestRunID}, *paths)
}

// Failure prevented: the checkout's own registration overrides the repo the
// caller named, and the run lands in the wrong team's repo.
func TestAttestPublishRepoFlagWinsOverCheckoutRegistration(t *testing.T) {
	export, out, pkg := attestResumableOutput(t, attestFlagRepo)
	server, paths := attestStatusServer(t, pkg)
	attestSignIn(t, server.URL)
	// No SAGEOX_ENDPOINT: the request reaching the server proves the checkout
	// still supplies the endpoint while the flag supplies the repo.
	t.Setenv("SAGEOX_ENDPOINT", "")
	project := testGitRepo(t)
	requireSageoxDir(t, project)
	require.NoError(t, config.SaveProjectConfig(project, &config.ProjectConfig{RepoID: attestOtherRepo, Endpoint: server.URL}))
	t.Chdir(project)

	cmd := attestBoundaryCommand(export, out)
	require.NoError(t, cmd.Flags().Set("repo", attestFlagRepo))
	cmd.SetOut(&bytes.Buffer{})
	require.NoError(t, runAttestPublish(cmd, nil))
	require.Equal(t, []string{"GET /api/v1/repos/" + attestFlagRepo + "/attest/runs/" + attestTestRunID}, *paths)
}

// Failure prevented: a mistyped --repo falls through to the checkout's repo and
// publishes somewhere the caller did not name.
func TestAttestPublishRejectsMalformedRepoFlag(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"empty", ""},
		{"prefix only", "repo_"},
		{"bare uuid", "01936d5a-0000-7abc-8def-0123456789ab"},
		{"not a uuid", "repo_attest_examples"},
		{"filesystem path", "/srv/checkouts/examples"},
		{"team id", "team_01936d5a-0000-7abc-8def-0123456789ab"},
		// Other spellings of a real repo: accepting them would journal a
		// destination that the canonical spelling can never resume.
		{"uppercase", "repo_01936D5A-0000-7ABC-8DEF-0123456789AB"},
		{"unhyphenated", "repo_01936d5a00007abc8def0123456789ab"},
		{"braced", "repo_{01936d5a-0000-7abc-8def-0123456789ab}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			export, out, pkg := attestResumableOutput(t, "")
			server, paths := attestStatusServer(t, pkg)
			attestSignIn(t, server.URL)
			t.Setenv("SAGEOX_ENDPOINT", server.URL)
			// A fully working checkout: without the refusal this publish succeeds.
			project := testGitRepo(t)
			requireSageoxDir(t, project)
			require.NoError(t, config.SaveProjectConfig(project, &config.ProjectConfig{RepoID: attestOtherRepo, Endpoint: server.URL}))
			t.Chdir(project)

			cmd := attestBoundaryCommand(export, out)
			require.NoError(t, cmd.Flags().Set("repo", tc.value))
			require.ErrorContains(t, runAttestPublish(cmd, nil), "--repo must be a canonical repo_<uuid>")
			require.Empty(t, *paths, "a refused --repo must not reach the service")
		})
	}
}

// Failure prevented: inside a checkout git cannot read, the publish quietly
// moves to the default endpoint instead of the checkout's.
func TestAttestPublishRepoFlagDoesNotMistakeBrokenCheckoutForNone(t *testing.T) {
	export, out, pkg := attestResumableOutput(t, "")
	server, paths := attestStatusServer(t, pkg)
	attestSignIn(t, server.URL)
	t.Setenv("SAGEOX_ENDPOINT", server.URL)
	// A .git that is not a repository: the shape an interrupted clone leaves.
	checkout := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(checkout, ".git"), []byte("not a gitdir pointer"), 0o600))
	nested := filepath.Join(checkout, "suite")
	require.NoError(t, os.Mkdir(nested, 0o755))
	t.Chdir(nested)
	_, err := repotools.FindRepoRoot(repotools.VCSGit)
	require.Error(t, err, "git must fail here for this test to reach the branch it names")

	cmd := attestBoundaryCommand(export, out)
	require.NoError(t, cmd.Flags().Set("repo", attestFlagRepo))
	require.ErrorContains(t, runAttestPublish(cmd, nil), "find repository")
	require.Empty(t, *paths, "an unreadable checkout must not publish anywhere")
}

// Failure prevented: a checkout whose directories cannot be inspected reads as
// "no checkout", and the publish moves to the fallback endpoint.
func TestAttestPublishRepoFlagTreatsUninspectableCheckoutAsCheckout(t *testing.T) {
	export, out, pkg := attestResumableOutput(t, "")
	server, paths := attestStatusServer(t, pkg)
	attestSignIn(t, server.URL)
	t.Setenv("SAGEOX_ENDPOINT", server.URL)
	locked := filepath.Join(t.TempDir(), "locked")
	suite := filepath.Join(locked, "suite")
	require.NoError(t, os.MkdirAll(suite, 0o755))
	t.Chdir(suite)
	require.NoError(t, os.Chmod(locked, 0))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	// Removing search permission does nothing on Windows or for root. Assert
	// the restriction took hold instead of assuming it.
	if _, err := os.Lstat(filepath.Join(locked, ".git")); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Skip("this platform or user can still inspect a directory without search permission")
	}

	cmd := attestBoundaryCommand(export, out)
	require.NoError(t, cmd.Flags().Set("repo", attestFlagRepo))
	require.ErrorContains(t, runAttestPublish(cmd, nil), "find repository")
	require.Empty(t, *paths, "an uninspectable checkout must not publish anywhere")
}

// Failure prevented: a checkout on a private deployment has a config ox cannot
// parse, and --repo sends its run to the default endpoint instead of stopping
// as the same publish without --repo does.
func TestAttestPublishRepoFlagStopsOnUnreadableCheckoutConfig(t *testing.T) {
	export, out, pkg := attestResumableOutput(t, "")
	server, paths := attestStatusServer(t, pkg)
	// Signed in to the test server only, and no SAGEOX_ENDPOINT: were the
	// default endpoint chosen, the publish would stop at sign-in, not here.
	attestSignIn(t, server.URL)
	t.Setenv("SAGEOX_ENDPOINT", "")
	project := testGitRepo(t)
	requireSageoxDir(t, project)
	require.NoError(t, os.WriteFile(filepath.Join(project, ".sageox", "config.json"), []byte("{ not json"), 0o600))
	t.Chdir(project)

	cmd := attestBoundaryCommand(export, out)
	require.NoError(t, cmd.Flags().Set("repo", attestFlagRepo))
	require.ErrorContains(t, runAttestPublish(cmd, nil), "read this checkout's SageOx config")
	require.Empty(t, *paths)
}

// --- B. A journal resumes only against its own destination ---

// Failure prevented: re-running with a different --repo (or from a different
// checkout) continues another repo's publication.
func TestAttestPublishRefusesResumeAgainstAnotherRepo(t *testing.T) {
	for _, tc := range []struct {
		name string
		flag string // "" publishes to the checkout's repo
	}{
		{"flag names another repo", attestOtherRepo},
		{"checkout is registered to another repo", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			export, out, pkg := attestResumableOutput(t, attestFlagRepo)
			server, paths := attestStatusServer(t, pkg)
			attestSignIn(t, server.URL)
			t.Setenv("SAGEOX_ENDPOINT", server.URL)
			project := testGitRepo(t)
			requireSageoxDir(t, project)
			require.NoError(t, config.SaveProjectConfig(project, &config.ProjectConfig{RepoID: attestOtherRepo, Endpoint: server.URL}))
			t.Chdir(project)
			journalPath := filepath.Join(out, "attest-upload.json")
			before, err := os.ReadFile(journalPath)
			require.NoError(t, err)

			cmd := attestBoundaryCommand(export, out)
			if tc.flag != "" {
				require.NoError(t, cmd.Flags().Set("repo", tc.flag))
			}
			err = runAttestPublish(cmd, nil)
			require.ErrorIs(t, err, attestpublication.ErrDestinationMismatch)
			require.ErrorContains(t, err, attestFlagRepo)
			require.ErrorContains(t, err, attestOtherRepo)
			require.NotContains(t, err.Error(), "S3 transfer", "a local refusal must not read as a transfer failure")
			require.Empty(t, *paths, "a refused resume must not reach the service")
			after, err := os.ReadFile(journalPath)
			require.NoError(t, err)
			require.Equal(t, before, after, "a refused resume must leave the journal for its real destination")
		})
	}
}
