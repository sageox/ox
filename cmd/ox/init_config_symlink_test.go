//go:build !short

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnsureSageoxConfig_RejectsSymlink(t *testing.T) {
	for _, content := range []string{"not JSON", `{"config_version":"1","update_frequency_hours":24}`} {
		t.Run(content, func(t *testing.T) {
			repo := t.TempDir()
			dir := filepath.Join(repo, ".sageox")
			require.NoError(t, os.Mkdir(dir, 0755))
			target := filepath.Join(t.TempDir(), "target")
			require.NoError(t, os.WriteFile(target, []byte(content), 0600))
			if err := os.Symlink(target, filepath.Join(dir, "config.json")); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}

			assert.Equal(t, configError, ensureSageoxConfig(repo))
			data, err := os.ReadFile(target)
			require.NoError(t, err)
			assert.Equal(t, content, string(data))
		})
	}
}

func TestCheckConfigFile_FixRejectsLinkedOldVersion(t *testing.T) {
	repo := testGitRepoWithSageox(t)
	t.Chdir(repo)
	path := filepath.Join(repo, ".sageox", "config.json")
	// The repo fixture may already have a config; replace only that fixture file.
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	const oldConfig = `{"config_version":"1","update_frequency_hours":24}`
	target := filepath.Join(t.TempDir(), "target")
	require.NoError(t, os.WriteFile(target, []byte(oldConfig), 0600))
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	result := checkConfigFile(true)
	assert.False(t, result.passed)
	assert.False(t, result.skipped)
	assert.Contains(t, result.detail, "symlink")
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, oldConfig, string(data))
	link, err := os.Readlink(path)
	require.NoError(t, err)
	assert.Equal(t, target, link)
}
