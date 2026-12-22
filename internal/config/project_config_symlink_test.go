package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectConfig_RejectsSymlinkFiles(t *testing.T) {
	for _, name := range []string{projectConfigFilename, projectConfigYAMLFilename} {
		for _, targetKind := range []string{"external", "git-metadata", "dangling"} {
			t.Run(name+"/"+targetKind, func(t *testing.T) {
				repo := t.TempDir()
				dir := filepath.Join(repo, sageoxDir)
				require.NoError(t, os.Mkdir(dir, 0755))
				target := filepath.Join(t.TempDir(), "target")
				linkTarget := target
				if targetKind == "git-metadata" {
					require.NoError(t, os.Mkdir(filepath.Join(repo, ".git"), 0755))
					target = filepath.Join(repo, ".git", "config")
					linkTarget = filepath.Join("..", ".git", "config")
				}
				if targetKind != "dangling" {
					require.NoError(t, os.WriteFile(target, []byte("{}"), 0600))
				}
				path := filepath.Join(dir, name)
				if err := os.Symlink(linkTarget, path); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}

				cfg, err := LoadProjectConfig(repo)
				require.ErrorContains(t, err, "symlink")
				assert.NotErrorIs(t, err, ErrInvalidProjectConfigJSON)
				assert.Nil(t, cfg)
				if name == projectConfigFilename {
					require.ErrorContains(t, SaveProjectConfig(repo, GetDefaultProjectConfig()), "symlink")
				}
				if targetKind == "dangling" {
					_, err := os.Lstat(target)
					assert.ErrorIs(t, err, os.ErrNotExist)
				} else {
					data, err := os.ReadFile(target)
					require.NoError(t, err)
					assert.Equal(t, "{}", string(data))
				}
				link, err := os.Readlink(path)
				require.NoError(t, err)
				assert.Equal(t, linkTarget, link)
			})
		}
	}
}

func TestProjectConfig_RejectsSymlinkDirectory(t *testing.T) {
	for _, targetKind := range []string{"external", "internal", "dangling"} {
		t.Run(targetKind, func(t *testing.T) {
			repo := t.TempDir()
			target := filepath.Join(t.TempDir(), "config-dir")
			linkTarget := target
			if targetKind == "internal" {
				target = filepath.Join(repo, "config-dir")
				linkTarget = "config-dir"
			}
			if targetKind != "dangling" {
				require.NoError(t, os.Mkdir(target, 0755))
				require.NoError(t, os.WriteFile(filepath.Join(target, projectConfigFilename), []byte("{}"), 0600))
			}
			if err := os.Symlink(linkTarget, filepath.Join(repo, sageoxDir)); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}

			_, err := LoadProjectConfig(repo)
			require.ErrorContains(t, err, "symlink")
			require.ErrorContains(t, SaveProjectConfig(repo, GetDefaultProjectConfig()), "symlink")
			if targetKind == "dangling" {
				_, err := os.Lstat(target)
				assert.ErrorIs(t, err, os.ErrNotExist)
			} else {
				data, err := os.ReadFile(filepath.Join(target, projectConfigFilename))
				require.NoError(t, err)
				assert.Equal(t, "{}", string(data))
				entries, err := os.ReadDir(target)
				require.NoError(t, err)
				assert.Len(t, entries, 1, "must not create temporary files in the linked directory")
			}
		})
	}
}

func TestProjectConfigIO_PinsDirectory(t *testing.T) {
	repo := t.TempDir()
	dir, err := openProjectConfigDir(repo, true)
	require.NoError(t, err)
	defer dir.Close()

	original := filepath.Join(repo, "original")
	require.NoError(t, os.Rename(filepath.Join(repo, sageoxDir), original))
	external := t.TempDir()
	target := filepath.Join(external, projectConfigFilename)
	require.NoError(t, os.WriteFile(target, []byte("external"), 0600))
	if err := os.Symlink(external, filepath.Join(repo, sageoxDir)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	require.NoError(t, writeProjectConfigFile(dir, projectConfigFilename, []byte("{}")))
	data, err := readProjectConfigFile(dir, projectConfigFilename)
	require.NoError(t, err)
	assert.Equal(t, "{}", string(data))
	data, err = os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "external", string(data))
	data, err = os.ReadFile(filepath.Join(original, projectConfigFilename))
	require.NoError(t, err)
	assert.Equal(t, "{}", string(data))
}
