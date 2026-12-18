package gitserver

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/manifest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPhaseOneCloneArgs_IncludesCredentialHelper locks in the fix for the
// team-context clone that prompted for a username non-interactively.
// Failure prevented: the phase-1 clone shells out with a bare URL and no
// credential helper, so git prompts for a username and EOFs in the daemon.
func TestPhaseOneCloneArgs_IncludesCredentialHelper(t *testing.T) {
	orig := DefaultHelperCommand()
	t.Cleanup(func() { SetHelperCommand(orig) })
	SetHelperCommand("!ox git-credential-helper")
	args := phaseOneCloneArgs("https://git.sageox.ai/team/ctx.git", "/tmp/ctx")

	// credential helper must be present: empty reset followed by the ox helper
	require.Contains(t, args, "credential.helper=")
	require.Contains(t, args, "credential.helper=!ox git-credential-helper")

	// the credential helper must precede the `clone` verb (config flags only
	// apply when they come before the subcommand)
	cloneIdx := indexOf(args, "clone")
	helperIdx := indexOf(args, "credential.helper=!ox git-credential-helper")
	require.GreaterOrEqual(t, cloneIdx, 0, "clone verb present")
	require.GreaterOrEqual(t, helperIdx, 0, "helper present")
	assert.Less(t, helperIdx, cloneIdx, "credential helper must come before clone verb")

	// partial-clone shape preserved
	assert.Contains(t, args, "--filter=blob:none")
	assert.Contains(t, args, "--depth=1")
	assert.Contains(t, args, "--no-checkout")
	// Unlike a leading git -c, clone --config persists before the first checkout.
	configIdx := indexOf(args, "--config")
	require.Greater(t, configIdx, cloneIdx)
	assert.Equal(t, "core.symlinks=false", args[configIdx+1])
	assert.Contains(t, args, gitutil.NoAutoMaintenance)

	// `--` terminates options; URL and path are the trailing positionals
	assert.Equal(t, "https://git.sageox.ai/team/ctx.git", args[len(args)-2])
	assert.Equal(t, "/tmp/ctx", args[len(args)-1])
	assert.Equal(t, "--", args[len(args)-3])

	// protocol hardening present by default
	assert.Contains(t, args, "protocol.ext.allow=never")
	assert.Contains(t, args, "protocol.file.allow=never")
}

func TestTwoPhaseClone_SymlinksAreFilesInBothPhases(t *testing.T) {
	if testing.Short() {
		t.Skip("short: real git clone")
	}
	source := setupGitRepoWithSageox(t)
	runGit(t, source, "config", "core.symlinks", "true")
	require.NoError(t, EnsureCheckoutGitignore(source))
	require.NoError(t, os.WriteFile(filepath.Join(source, ".sageox", "sync.manifest"), []byte("version 1\ninclude /.sageox/\ninclude /data/murmurs/\n"), 0o644))
	victim := filepath.Join(t.TempDir(), "victim")
	require.NoError(t, os.WriteFile(victim, []byte("unchanged"), 0o644))
	links := []string{filepath.Join(".sageox", "link"), filepath.Join("data", "murmurs", "link.json")}
	for _, rel := range links {
		full := filepath.Join(source, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		if err := os.Symlink(victim, full); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		runGit(t, source, "add", "-f", "--", rel)
	}
	runGit(t, source, "add", ".sageox/sync.manifest")
	runGit(t, source, "commit", "-m", "tracked symlinks")
	TestAllowFileTransport = true
	t.Cleanup(func() { TestAllowFileTransport = false })
	clone := filepath.Join(t.TempDir(), "clone")
	_, err := TwoPhaseClone(context.Background(), source, clone, manifest.RepoKindTeamContext)
	require.NoError(t, err)
	for _, rel := range links {
		info, err := os.Lstat(filepath.Join(clone, rel))
		require.NoError(t, err)
		require.True(t, info.Mode().IsRegular(), "symlink materialized at %s", rel)
	}
	setting, err := gitutil.RunGit(context.Background(), clone, "config", "--local", "--get", "core.symlinks")
	require.NoError(t, err)
	require.Equal(t, "false", strings.TrimSpace(setting))
	// A new clone starts with background maintenance off (#2057).
	setting, err = gitutil.RunGit(context.Background(), clone, "config", "--local", "--get", "maintenance.auto")
	require.NoError(t, err)
	require.Equal(t, "false", strings.TrimSpace(setting))
	got, err := os.ReadFile(victim)
	require.NoError(t, err)
	require.Equal(t, "unchanged", string(got))
}

// TestPhaseOneCloneArgs_FileTransportOverride verifies the test-only escape
// hatch drops the file:// hardening so local bare-repo clones work in tests.
func TestPhaseOneCloneArgs_FileTransportOverride(t *testing.T) {
	TestAllowFileTransport = true
	t.Cleanup(func() { TestAllowFileTransport = false })

	args := phaseOneCloneArgs("file:///tmp/bare.git", "/tmp/ctx")
	assert.NotContains(t, args, "protocol.file.allow=never",
		"file transport hardening must be dropped under the test override")
	// ext hardening always applies
	assert.Contains(t, args, "protocol.ext.allow=never")
}

// TestCloneHost verifies credential-helper scoping only targets https hosts.
// Failure prevented: installing a helper for file:// test clones (no host) or
// scoping it wrong so it fires for unrelated remotes.
func TestCloneHost(t *testing.T) {
	tests := []struct {
		name     string
		cloneURL string
		want     string
	}{
		{"https with path", "https://git.sageox.ai/team/ctx.git", "git.sageox.ai"},
		{"https with port", "https://git.sageox.ai:443/team/ctx.git", "git.sageox.ai"},
		{"loopback http localhost keeps port", "http://localhost:8080/team/ctx.git", "localhost:8080"},
		{"loopback http 127.0.0.1 keeps port", "http://127.0.0.1:3000/team/ctx.git", "127.0.0.1:3000"},
		{"loopback http ipv6", "http://[::1]:3000/team/ctx.git", "[::1]:3000"},
		{"non-loopback http is refused", "http://example.com/team/ctx.git", ""},
		{"non-loopback http with port is refused", "http://git.sageox.ai:80/team/ctx.git", ""},
		{"file scheme has no host", "file:///tmp/bare.git", ""},
		{"ssh scheme ignored", "git@git.sageox.ai:team/ctx.git", ""},
		{"garbage", "::not-a-url::", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, cloneHost(tt.cloneURL))
		})
	}
}

func indexOf(s []string, target string) int {
	for i, v := range s {
		if v == target {
			return i
		}
	}
	return -1
}

func TestValidateTeamContextClone_CoreFilesPresent(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "SOUL.md"), []byte("# Soul"), 0644))

	// should not warn when at least one core file exists
	ValidateTeamContextClone(dir, nil)
}

func TestValidateTeamContextClone_NoCoreFiles(t *testing.T) {
	dir := t.TempDir()
	// empty dir — warns but does not error
	ValidateTeamContextClone(dir, nil)
}

func TestValidateTeamContextClone_WithMemoryDir(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "TEAM.md"), []byte("# Team"), 0644))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "memory"), 0755))

	ValidateTeamContextClone(dir, nil)
}

func TestValidateTeamContextClone_DeniedPathExists(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "MEMORY.md"), []byte("# Memory"), 0644))

	// create a path that should have been denied
	deniedDir := filepath.Join(dir, "secrets")
	require.NoError(t, os.MkdirAll(deniedDir, 0755))

	cfg := &manifest.ManifestConfig{
		Denies: []string{"secrets/"},
	}

	// should warn about denied path but not error
	ValidateTeamContextClone(dir, cfg)

	// verify the path still exists (validation is read-only)
	_, err := os.Stat(deniedDir)
	assert.NoError(t, err, "validation should not remove denied paths")
}

func TestValidateTeamContextClone_DeniedPathNotPresent(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "SOUL.md"), []byte("# Soul"), 0644))

	cfg := &manifest.ManifestConfig{
		Denies: []string{"secrets/", "private/"},
	}

	// should not warn when denied paths don't exist
	ValidateTeamContextClone(dir, cfg)
}

// A failed second sparse set must not turn into a successful .sageox-only
// checkout. Intercept only that command and let real git handle phase one.
func TestTwoPhaseCloneTeamSparseFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	source := setupGitRepoWithSageox(t)
	dir := t.TempDir()
	log := filepath.Join(dir, "sparse-commands")
	wrapper := `#!/bin/sh
case " $* " in
 *" sparse-checkout set --no-cone "*)
  printf '%s\n' "$*" >> "$SPARSE_LOG"
  if [ -e "$SPARSE_LOG.first" ]; then
   echo "simulated stalled transfer" >&2
   exit 28
  fi
  : > "$SPARSE_LOG.first"
  ;;
esac
exec "$REAL_TEST_GIT" "$@"
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(wrapper), 0755))
	t.Setenv("SPARSE_LOG", log)
	t.Setenv("REAL_TEST_GIT", realGit)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	orig := TestAllowFileTransport
	TestAllowFileTransport = true
	t.Cleanup(func() { TestAllowFileTransport = orig })
	result, err := TwoPhaseClone(t.Context(), source, filepath.Join(dir, "replacement"), manifest.RepoKindTeamContext)
	require.ErrorContains(t, err, "phase 2 sparse-checkout")
	require.Nil(t, result)
	data, err := os.ReadFile(log)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	require.Len(t, lines, 2)
	require.Contains(t, lines[0], "http.lowSpeedTime=15 ")
	require.NotContains(t, lines[0], "http.lowSpeedTime=120 ")
	require.Contains(t, lines[1], "http.lowSpeedTime=120 ")

	// Knowledge bubbles share the clone entry point. Keep their existing
	// short stall window and fallback on a failed sparse-checkout.
	log = filepath.Join(dir, "kb-sparse-commands")
	t.Setenv("SPARSE_LOG", log)
	result, err = TwoPhaseClone(t.Context(), source, filepath.Join(dir, "bubble"), manifest.RepoKindKB)
	require.NoError(t, err)
	require.NotNil(t, result)
	data, err = os.ReadFile(log)
	require.NoError(t, err)
	require.Len(t, strings.Split(strings.TrimSpace(string(data)), "\n"), 2)
	require.NotContains(t, string(data), "http.lowSpeedTime=120 ")
}
