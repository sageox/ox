package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPiHooksRejectEscapingSymlink(t *testing.T) {
	for _, action := range []string{"install", "uninstall"} {
		t.Run(action, func(t *testing.T) {
			repo := t.TempDir()
			t.Chdir(repo)
			target := filepath.Join(t.TempDir(), "private.md")
			content := "private content\n"
			if action == "uninstall" {
				content += "\n" + piPrimeBlock + "\n"
			}
			require.NoError(t, os.WriteFile(target, []byte(content), 0600))
			before, err := os.Stat(target)
			require.NoError(t, err)
			rel, err := filepath.Rel(repo, target)
			require.NoError(t, err)
			if err := os.Symlink(rel, filepath.Join(repo, agentsMDFileName)); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}

			assert.False(t, hasPiHooks(false))
			if action == "uninstall" {
				require.Error(t, uninstallPiHooks(false))
			} else {
				require.Error(t, installPiHooks(false))
			}
			data, err := os.ReadFile(target)
			require.NoError(t, err)
			assert.Equal(t, content, string(data))
			after, err := os.Stat(target)
			require.NoError(t, err)
			assert.Equal(t, before.Mode(), after.Mode())
		})
	}
}

// TestPiBlockAlreadyPresent_RecognizesAllMarkerGenerations guards the
// backward-compat legs of the #527 marker rename. The in-process
// installPiHooks path must recognize repos carrying markers from any
// of three install eras so it doesn't stack a duplicate block on top.
//
// Failure prevented: users upgrading through multiple ox versions end up
// with two or three overlapping Pi blocks in their AGENTS.md, each from
// a different install generation.
func TestPiBlockAlreadyPresent_RecognizesAllMarkerGenerations(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    bool
	}{
		{"empty file", "", false},
		{"unrelated content", "# readme\n\nhello", false},
		{"current marker", piPrimeMarkerStart + "\n...\n" + piPrimeMarkerEnd, true},
		{"legacy in-process marker", piLegacyInProcessMarkerStart + "\n...\n" + piLegacyInProcessMarkerEnd, true},
		{"legacy generic marker", piLegacyGenericMarkerStart + "\n...\n" + piLegacyGenericMarkerEnd, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := piBlockAlreadyPresent(tc.content)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestPiMarkers_UseUniqueNamespace ensures the in-process marker agrees
// with the external adapter's unique namespace so both paths converge
// on one block per AGENTS.md.
// Failure prevented: in-process and external Pi install paths write
// different markers, producing two blocks when both run.
func TestPiMarkers_UseUniqueNamespace(t *testing.T) {
	assert.Contains(t, piPrimeMarkerStart, ":pi:",
		"in-process Pi marker must carry :pi: namespace matching the external adapter")
	assert.NotEqual(t, "<!-- ox:prime:start -->", piPrimeMarkerStart,
		"must not revert to the generic pre-#527 pair")
}
