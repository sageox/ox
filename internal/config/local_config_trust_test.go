package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	_ "github.com/sageox/ox/internal/testenv"
	"github.com/stretchr/testify/require"
)

func localConfigGit(t *testing.T, root string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", root,
		"-c", "user.name=Local Config Test", "-c", "user.email=test@example.com",
		"-c", "commit.gpgsign=false"}, args...)...)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
}

// trackLocalConfig puts path into the index under exactly that spelling. On a
// case-insensitive filesystem `git add .SAGEOX/...` matches nothing once .sageox
// exists, and the alias would silently stay untracked.
func trackLocalConfig(t *testing.T, root, path string) {
	t.Helper()
	blob, err := exec.Command("git", "-C", root, "hash-object", "-w", "--", path).Output()
	require.NoError(t, err)
	localConfigGit(t, root, "update-index", "--add", "--cacheinfo",
		"100644,"+strings.TrimSpace(string(blob))+","+filepath.ToSlash(path))
}

func localConfigRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	localConfigGit(t, root, "init")
	require.NoError(t, os.MkdirAll(filepath.Join(root, sageoxDir), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(root, sageoxDir, ".gitignore"), []byte(localConfigFilename+"\n"), 0644))
	return root
}

func TestLoadLocalConfig_RejectsForceTrackedPaths(t *testing.T) {
	for _, path := range []string{".", "../unrelated", t.TempDir()} {
		t.Run(path, func(t *testing.T) {
			root := localConfigRepo(t)
			cfg := &LocalConfig{
				Ledger:       &LedgerConfig{Path: path},
				TeamContexts: []TeamContext{{TeamID: "team_test", Path: path}},
			}
			require.NoError(t, SaveLocalConfig(root, cfg))

			// User-created, ignored config remains supported, including custom
			// paths. The same content must not be accepted from the repository.
			loaded, err := LoadLocalConfig(root)
			require.NoError(t, err)
			require.Equal(t, path, loaded.Ledger.Path)
			localConfigGit(t, root, "add", "-f", "--", filepath.Join(sageoxDir, localConfigFilename))
			loaded, err = LoadLocalConfig(root)
			require.ErrorContains(t, err, "refusing tracked local config")
			require.Nil(t, loaded)
		})
	}
}

func TestLoadLocalConfig_RejectsTrackedConfigInWorktree(t *testing.T) {
	root := localConfigRepo(t)
	require.NoError(t, SaveLocalConfig(root, &LocalConfig{Ledger: &LedgerConfig{Path: "."}}))
	localConfigGit(t, root, "add", "-f", "--", filepath.Join(sageoxDir, localConfigFilename))
	localConfigGit(t, root, "commit", "-m", "tracked local config")
	worktree := filepath.Join(t.TempDir(), "worktree")
	localConfigGit(t, root, "worktree", "add", "-b", "local-config-test", worktree)
	cfg, err := LoadLocalConfig(worktree)
	require.ErrorContains(t, err, "refusing tracked local config")
	require.Nil(t, cfg)
}

func TestLoadLocalConfig_RejectsStagedDeletion(t *testing.T) {
	for _, trackedPath := range []string{
		filepath.Join(sageoxDir, localConfigFilename),
		filepath.Join(".SAGEOX", "config.LOCAL.toml"),
	} {
		t.Run(trackedPath, func(t *testing.T) {
			root := localConfigRepo(t)
			require.NoError(t, SaveLocalConfig(root, &LocalConfig{Ledger: &LedgerConfig{Path: "."}}))
			path := filepath.Join(root, trackedPath)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
			require.NoError(t, os.WriteFile(path, []byte("[ledger]\npath = '.'\n"), 0644))
			trackLocalConfig(t, root, trackedPath)
			localConfigGit(t, root, "commit", "-m", "tracked local config")
			localConfigGit(t, root, "rm", "--cached", "--", trackedPath)
			require.FileExists(t, path)

			cfg, err := LoadLocalConfig(root)
			require.ErrorContains(t, err, "refusing tracked local config")
			require.Nil(t, cfg)

			// Once the removal is committed, the remaining ignored file can be
			// used as machine-local configuration again.
			localConfigGit(t, root, "commit", "-m", "stop tracking local config")
			cfg, err = LoadLocalConfig(root)
			require.NoError(t, err)
			require.Equal(t, ".", cfg.Ledger.Path)
		})
	}
}

func TestLoadLocalConfig_RejectsSubmoduleSource(t *testing.T) {
	root := localConfigRepo(t)
	require.NoError(t, SaveLocalConfig(root, &LocalConfig{Ledger: &LedgerConfig{Path: "."}}))
	submodule := filepath.Join(root, sageoxDir)
	localConfigGit(t, submodule, "init")
	localConfigGit(t, submodule, "add", "-f", "--", localConfigFilename)
	localConfigGit(t, submodule, "commit", "-m", "tracked local config")
	localConfigGit(t, root, "add", "--", sageoxDir)
	cfg, err := LoadLocalConfig(root)
	require.ErrorContains(t, err, "refusing tracked local config")
	require.Nil(t, cfg)

	localConfigGit(t, root, "commit", "-m", "tracked sageox submodule")
	localConfigGit(t, root, "rm", "--cached", "--", sageoxDir)
	cfg, err = LoadLocalConfig(root)
	require.ErrorContains(t, err, "refusing tracked local config")
	require.Nil(t, cfg)
}

func TestLoadLocalConfig_RejectsSymlinkSources(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on Windows")
	}
	for _, directory := range []bool{false, true} {
		name := "config file"
		if directory {
			name = "sageox directory"
		}
		t.Run(name, func(t *testing.T) {
			root := localConfigRepo(t)
			payload := filepath.Join(root, "payload")
			require.NoError(t, os.MkdirAll(payload, 0755))
			require.NoError(t, os.WriteFile(filepath.Join(payload, localConfigFilename), []byte("[ledger]\npath = '.'\n"), 0644))
			link := filepath.Join(root, sageoxDir, localConfigFilename)
			target := filepath.Join(payload, localConfigFilename)
			if directory {
				link = filepath.Join(root, sageoxDir)
				target = payload
				require.NoError(t, os.RemoveAll(link))
			}
			require.NoError(t, os.Symlink(target, link))
			localConfigGit(t, root, "add", "-f", "--", link, payload)
			cfg, err := LoadLocalConfig(root)
			require.ErrorContains(t, err, "refusing symlinked local config source")
			require.Nil(t, cfg)
		})
	}
}

func TestLoadLocalConfig_UsesRepositoryIndex(t *testing.T) {
	root := localConfigRepo(t)
	require.NoError(t, SaveLocalConfig(root, &LocalConfig{Ledger: &LedgerConfig{Path: "."}}))
	localConfigGit(t, root, "add", "-f", "--", filepath.Join(sageoxDir, localConfigFilename))
	other := localConfigRepo(t)
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(t.TempDir(), "alternate-index"))
	t.Setenv("GIT_LITERAL_PATHSPECS", "1")
	cfg, err := LoadLocalConfig(root)
	require.ErrorContains(t, err, "refusing tracked local config")
	require.Nil(t, cfg)
}

func TestLoadLocalConfig_RejectsTrackedCaseAlias(t *testing.T) {
	root := localConfigRepo(t)
	require.NoError(t, SaveLocalConfig(root, &LocalConfig{}))
	// On case-insensitive filesystems this is the same file LoadLocalConfig
	// reads. Conservatively reject the alias on other filesystems as well.
	alias := filepath.Join(".SAGEOX", "config.LOCAL.toml")
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".SAGEOX"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(root, alias), []byte("[ledger]\npath = '.'\n"), 0644))
	trackLocalConfig(t, root, alias)
	cfg, err := LoadLocalConfig(root)
	require.ErrorContains(t, err, "refusing tracked local config")
	require.Nil(t, cfg)
}

func TestLoadLocalConfig_FailsClosedOnInvalidIndex(t *testing.T) {
	root := localConfigRepo(t)
	require.NoError(t, SaveLocalConfig(root, &LocalConfig{Ledger: &LedgerConfig{Path: "."}}))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "index"), []byte("invalid index"), 0644))
	cfg, err := LoadLocalConfig(root)
	require.ErrorContains(t, err, "check whether local config is tracked")
	require.Nil(t, cfg)
}
