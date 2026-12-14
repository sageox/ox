//go:build !short

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/sageox/ox/internal/endpoint"
	"github.com/sageox/ox/internal/identity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateRepoMarker(t *testing.T) {
	tmpDir := initEmptyGitRepo(t)
	mustRunGit(t, tmpDir, "remote", "add", "origin", "https://github.com/example/project.git")
	requireSageoxDir(t, tmpDir)
	sageoxDir := filepath.Join(tmpDir, ".sageox")

	repoID := "repo_testUUID123"
	repoSalt := "abc123"
	primary := &identity.Identity{Name: "Test User", Email: "test@example.com"}
	identities := &identity.ResolvedIdentities{
		Primary: primary,
		GitHub:  &identity.Identity{Username: "octocat", Verified: true},
	}

	err := createRepoMarker(sageoxDir, repoID, repoSalt, identities, nil)
	require.NoError(t, err, "createRepoMarker failed")

	// verify marker file exists
	markerPath := filepath.Join(sageoxDir, ".repo_testUUID123")
	require.FileExists(t, markerPath, "marker file was not created")

	// read and verify content
	data, err := os.ReadFile(markerPath)
	require.NoError(t, err, "failed to read marker")

	var marker map[string]interface{}
	require.NoError(t, json.Unmarshal(data, &marker), "failed to unmarshal marker")

	// verify fields
	assert.Equal(t, repoID, marker["repo_id"], "repo_id mismatch")
	assert.Equal(t, "git", marker["type"], "type mismatch")
	assert.Equal(t, repoSalt, marker["repo_salt"], "repo_salt mismatch")
	assert.Equal(t, "octocat", marker["init_by_github"])
	assert.NotContains(t, marker, "init_by_name")
	assert.NotContains(t, marker, "init_by_email")
	assert.NotEmpty(t, marker["init_at"], "expected init_at to be set")
}

// A verified login can come from any remote. Keep it out of unrelated projects.
func TestCreateRepoMarker_Attribution(t *testing.T) {
	const origin = "git@github.com:example/project.git"
	personal := &identity.Identity{Name: "Test User", Email: "user@example.com", Username: "other-user", Verified: true}
	verified := &identity.ResolvedIdentities{Primary: personal, GitHub: &identity.Identity{Username: "octocat", Verified: true}}
	for _, tc := range []struct {
		name       string
		origin     string
		identities *identity.ResolvedIdentities
		wantLogin  bool
	}{
		{"SSH", origin, verified, true},
		{"SSH URL", "ssh://git@github.com/example/project.git", verified, true},
		{"SSH port", "ssh://git@github.com:22/example/project.git", verified, true},
		{"SSH over 443", "ssh://git@ssh.github.com:443/example/project.git", verified, true},
		{"SSH lookalike", "ssh://git@ssh.github.com.example.org:443/example/project.git", verified, false},
		{"SSH wrong port", "ssh://git@ssh.github.com:4430/example/project.git", verified, false},
		{"SSH missing port", "ssh://git@ssh.github.com/example/project.git", verified, false},
		{"SSH wrong host", "ssh://git@github.com:443/example/project.git", verified, false},
		{"missing identities", origin, nil, false},
		{"other providers only", origin, &identity.ResolvedIdentities{Primary: personal, GitLab: personal}, false},
		{"unverified GitHub login", origin, &identity.ResolvedIdentities{GitHub: &identity.Identity{Username: "octocat"}}, false},
		{"missing GitHub login", origin, &identity.ResolvedIdentities{GitHub: &identity.Identity{Verified: true, Name: "Test User", Email: "user@example.com"}}, false},
		{"no origin", "", verified, false},
		{"other host", "https://gitlab.com/example/project.git", verified, false},
		{"lookalike host", "https://github.com.example.org/example/project.git", verified, false},
		{"path contains GitHub", "https://example.org/github.com/project.git", verified, false},
		{"local path", "github.com/example/project.git", verified, false},
		{"leading space", " https://github.com/example/project.git", verified, false},
		{"trailing space", "https://github.com/example/project.git ", verified, false},
		{"dot segment", "https://github.com/example/.", verified, false},
		{"parent segment", "https://github.com/example/..", verified, false},
		{"userinfo", "https://github.com@example.org/example/project.git", verified, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			mustRunGit(t, root, "init")
			if tc.origin != "" {
				mustRunGit(t, root, "remote", "add", "origin", tc.origin)
			}
			mustRunGit(t, root, "remote", "add", "mirror", origin)
			requireSageoxDir(t, root)
			dir := filepath.Join(root, ".sageox")
			require.NoError(t, createRepoMarker(dir, "repo_private", "", tc.identities, nil))
			data, err := os.ReadFile(filepath.Join(dir, ".repo_private"))
			require.NoError(t, err)
			var marker map[string]any
			require.NoError(t, json.Unmarshal(data, &marker))
			assert.NotContains(t, marker, "init_by_name")
			assert.NotContains(t, marker, "init_by_email")
			if tc.wantLogin {
				assert.Equal(t, "octocat", marker["init_by_github"])
			} else {
				assert.NotContains(t, marker, "init_by_github")
			}
		})
	}
}

// Git can rewrite the configured fetch or push URL, or use multiple URLs.
// None of those ambiguous destinations should opt a user into public attribution.
func TestCreateRepoMarker_AmbiguousOrigin(t *testing.T) {
	const github = "https://github.com/example/project.git"
	const other = "https://example.org/example/project.git"
	for _, tc := range []struct {
		name   string
		origin string
		key    string
		value  string
	}{
		{"alias to GitHub", other, "url.https://github.com/.insteadOf", "https://example.org/"},
		{"alias from GitHub", github, "url.https://example.org/.insteadOf", "https://github.com/"},
		{"push rewrite", github, "url.https://example.org/.pushInsteadOf", "https://github.com/"},
		{"push elsewhere", github, "remote.origin.pushurl", other},
		{"additional URL", github, "remote.origin.url", other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			mustRunGit(t, root, "init")
			mustRunGit(t, root, "remote", "add", "origin", tc.origin)
			mustRunGit(t, root, "config", "--add", tc.key, tc.value)
			if tc.key == "remote.origin.pushurl" {
				// Even when the effective push URL is rewritten back to GitHub.
				mustRunGit(t, root, "config", "url.https://github.com/.insteadOf", "https://example.org/")
			}
			requireSageoxDir(t, root)
			dir := filepath.Join(root, ".sageox")
			ids := &identity.ResolvedIdentities{GitHub: &identity.Identity{Username: "octocat", Verified: true}}
			require.NoError(t, createRepoMarker(dir, "repo_private", "", ids, nil))
			data, err := os.ReadFile(filepath.Join(dir, ".repo_private"))
			require.NoError(t, err)
			assert.NotContains(t, string(data), "init_by_")
		})
	}
}

func TestCreateRepoMarker_EmptyRepoSalt(t *testing.T) {
	tmpDir := t.TempDir()
	requireSageoxDir(t, tmpDir)
	sageoxDir := filepath.Join(tmpDir, ".sageox")

	repoID := "repo_emptySalt"
	err := createRepoMarker(sageoxDir, repoID, "", nil, nil)
	require.NoError(t, err, "createRepoMarker failed")

	markerPath := filepath.Join(sageoxDir, ".repo_emptySalt")
	data, err := os.ReadFile(markerPath)
	require.NoError(t, err, "failed to read marker")

	var marker map[string]interface{}
	require.NoError(t, json.Unmarshal(data, &marker), "failed to unmarshal marker")

	// empty repo_salt should still be in the marker (as empty string)
	salt, exists := marker["repo_salt"]
	assert.True(t, exists, "repo_salt field should exist in marker")
	assert.Equal(t, "", salt, "expected empty repo_salt")
}

func TestExtractUUIDSuffix(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"repo_01jfk3mab", "01jfk3mab"},
		{"repo_abc123", "abc123"},
		{"repo_", ""},
		{"01jfk3mab", "01jfk3mab"}, // already without prefix
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result := extractUUIDSuffix(tt.input)
			assert.Equal(t, tt.expected, result, "extractUUIDSuffix(%s) mismatch", tt.input)
		})
	}
}

func TestExtractUUIDSuffix_EmptyString(t *testing.T) {
	result := extractUUIDSuffix("")
	assert.Equal(t, "", result, "extractUUIDSuffix(\"\") mismatch")
}

func TestExtractUUIDSuffix_NoPrefix(t *testing.T) {
	result := extractUUIDSuffix("justauuid")
	assert.Equal(t, "justauuid", result, "extractUUIDSuffix(\"justauuid\") mismatch")
}

func TestDetectExistingRepoMarkers(t *testing.T) {
	tmpDir := t.TempDir()
	requireSageoxDir(t, tmpDir)
	sageoxDir := filepath.Join(tmpDir, ".sageox")

	// create multiple marker files
	markers := []struct {
		filename string
		repoID   string
	}{
		{".repo_01jfk3mab", "repo_01jfk3mab"},
		{".repo_01jfk3mac", "repo_01jfk3mac"},
		{".repo_01jfk3mad", "repo_01jfk3mad"},
	}

	currentEndpoint := endpoint.Get()
	for _, m := range markers {
		markerData := map[string]string{
			"repo_id":  m.repoID,
			"type":     "git",
			"endpoint": currentEndpoint,
		}
		data, _ := json.Marshal(markerData)
		markerPath := filepath.Join(sageoxDir, m.filename)
		require.NoError(t, os.WriteFile(markerPath, data, 0644), "failed to write marker %s", m.filename)
	}

	// test detection
	repoIDs, err := detectExistingRepoMarkers(sageoxDir)
	require.NoError(t, err, "detectExistingRepoMarkers failed")

	require.Len(t, repoIDs, 3, "expected 3 repo IDs")

	// verify IDs are sorted (UUIDv7 time-sortable)
	expected := []string{"repo_01jfk3mab", "repo_01jfk3mac", "repo_01jfk3mad"}
	for i, id := range expected {
		assert.Equal(t, id, repoIDs[i], "repoIDs[%d] mismatch", i)
	}
}

func TestDetectExistingRepoMarkers_NoMarkers(t *testing.T) {
	tmpDir := t.TempDir()
	requireSageoxDir(t, tmpDir)
	sageoxDir := filepath.Join(tmpDir, ".sageox")

	repoIDs, err := detectExistingRepoMarkers(sageoxDir)
	require.NoError(t, err, "unexpected error")

	assert.Empty(t, repoIDs, "expected no repo IDs")
}

func TestDetectExistingRepoMarkers_NonExistentDir(t *testing.T) {
	tmpDir := t.TempDir()
	sageoxDir := filepath.Join(tmpDir, ".sageox")

	// don't create the directory
	repoIDs, err := detectExistingRepoMarkers(sageoxDir)
	require.NoError(t, err, "unexpected error")

	assert.Empty(t, repoIDs, "expected no repo IDs for non-existent dir")
}

func TestDetectExistingRepoMarkers_SkipsInvalidFiles(t *testing.T) {
	tmpDir := t.TempDir()
	requireSageoxDir(t, tmpDir)
	sageoxDir := filepath.Join(tmpDir, ".sageox")

	// create a valid marker with endpoint matching current endpoint
	currentEndpoint := endpoint.Get()
	validMarker := filepath.Join(sageoxDir, ".repo_valid")
	validData := map[string]string{"repo_id": "repo_valid", "endpoint": currentEndpoint}
	data, _ := json.Marshal(validData)
	require.NoError(t, os.WriteFile(validMarker, data, 0644), "failed to write valid marker")

	// create invalid markers that should be skipped
	invalidMarker := filepath.Join(sageoxDir, ".repo_invalid")
	require.NoError(t, os.WriteFile(invalidMarker, []byte("not json"), 0644), "failed to write invalid marker")

	emptyMarker := filepath.Join(sageoxDir, ".repo_empty")
	emptyData := map[string]string{}
	data, _ = json.Marshal(emptyData)
	require.NoError(t, os.WriteFile(emptyMarker, data, 0644), "failed to write empty marker")

	// create a regular file (not starting with .repo_)
	regularFile := filepath.Join(sageoxDir, "config.json")
	require.NoError(t, os.WriteFile(regularFile, []byte("{}"), 0644), "failed to write regular file")

	repoIDs, err := detectExistingRepoMarkers(sageoxDir)
	require.NoError(t, err, "unexpected error")

	// should only find the valid marker
	require.Len(t, repoIDs, 1, "expected 1 repo ID")

	assert.Equal(t, "repo_valid", repoIDs[0], "expected repo_valid")
}

func TestDetectExistingRepoMarkers_MalformedJSON(t *testing.T) {
	tmpDir := t.TempDir()
	requireSageoxDir(t, tmpDir)
	sageoxDir := filepath.Join(tmpDir, ".sageox")

	// create marker with malformed JSON
	markerPath := filepath.Join(sageoxDir, ".repo_malformed")
	require.NoError(t, os.WriteFile(markerPath, []byte("{not valid json"), 0644), "failed to write malformed marker")

	// create valid marker with endpoint matching current endpoint
	currentEndpoint := endpoint.Get()
	validMarker := filepath.Join(sageoxDir, ".repo_valid")
	validData := map[string]string{"repo_id": "repo_valid", "endpoint": currentEndpoint}
	data, _ := json.Marshal(validData)
	require.NoError(t, os.WriteFile(validMarker, data, 0644), "failed to write valid marker")

	repoIDs, err := detectExistingRepoMarkers(sageoxDir)
	require.NoError(t, err, "unexpected error")

	// should skip malformed and only return valid
	require.Len(t, repoIDs, 1, "expected 1 repo ID")

	assert.Equal(t, "repo_valid", repoIDs[0], "expected repo_valid")
}

func TestDetectExistingRepoMarkers_MissingRepoIDField(t *testing.T) {
	tmpDir := t.TempDir()
	requireSageoxDir(t, tmpDir)
	sageoxDir := filepath.Join(tmpDir, ".sageox")

	// create marker without repo_id field
	markerPath := filepath.Join(sageoxDir, ".repo_nofield")
	markerData := map[string]string{"type": "git"}
	data, _ := json.Marshal(markerData)
	require.NoError(t, os.WriteFile(markerPath, data, 0644), "failed to write marker")

	repoIDs, err := detectExistingRepoMarkers(sageoxDir)
	require.NoError(t, err, "unexpected error")

	// should skip marker with missing repo_id field
	assert.Empty(t, repoIDs, "expected 0 repo IDs")
}

func TestDetectExistingRepoMarkers_EmptyRepoID(t *testing.T) {
	tmpDir := t.TempDir()
	requireSageoxDir(t, tmpDir)
	sageoxDir := filepath.Join(tmpDir, ".sageox")

	// create marker with empty repo_id
	markerPath := filepath.Join(sageoxDir, ".repo_empty")
	markerData := map[string]string{"repo_id": "", "type": "git"}
	data, _ := json.Marshal(markerData)
	require.NoError(t, os.WriteFile(markerPath, data, 0644), "failed to write marker")

	repoIDs, err := detectExistingRepoMarkers(sageoxDir)
	require.NoError(t, err, "unexpected error")

	// should skip marker with empty repo_id
	assert.Empty(t, repoIDs, "expected 0 repo IDs")
}

func TestDetectExistingRepoMarkers_MultipleMarkers(t *testing.T) {
	tmpDir := t.TempDir()
	requireSageoxDir(t, tmpDir)
	sageoxDir := filepath.Join(tmpDir, ".sageox")

	// create multiple marker files (simulating concurrent inits from different devs)
	currentEndpoint := endpoint.Get()
	markers := []struct {
		repoID string
		initAt string
	}{
		{"repo_01aaa111", "2025-01-01T00:00:00Z"}, // oldest (should be first after sort)
		{"repo_01ccc333", "2025-01-03T00:00:00Z"}, // newest
		{"repo_01bbb222", "2025-01-02T00:00:00Z"}, // middle
	}

	for _, m := range markers {
		uuid := extractUUIDSuffix(m.repoID)
		markerPath := filepath.Join(sageoxDir, ".repo_"+uuid)
		data, _ := json.Marshal(map[string]string{
			"repo_id":  m.repoID,
			"type":     "git",
			"init_at":  m.initAt,
			"endpoint": currentEndpoint,
		})
		require.NoError(t, os.WriteFile(markerPath, data, 0644), "failed to write marker %s", m.repoID)
	}

	// detect all markers
	repoIDs, err := detectExistingRepoMarkers(sageoxDir)
	require.NoError(t, err, "detectExistingRepoMarkers failed")

	// should find all 3 markers
	require.Len(t, repoIDs, 3, "expected 3 repo IDs")

	// should be sorted (UUIDv7 is time-sortable, so alphabetical = chronological)
	assert.Equal(t, "repo_01aaa111", repoIDs[0], "expected first repo_id to be oldest")
}

func TestDetectExistingRepoMarkers_SortOrder(t *testing.T) {
	tmpDir := t.TempDir()
	requireSageoxDir(t, tmpDir)
	sageoxDir := filepath.Join(tmpDir, ".sageox")

	// create markers in reverse order to test sorting
	currentEndpoint := endpoint.Get()
	repoIDs := []string{"repo_zzz999", "repo_aaa111", "repo_mmm555"}
	for _, id := range repoIDs {
		uuid := extractUUIDSuffix(id)
		markerPath := filepath.Join(sageoxDir, ".repo_"+uuid)
		data, _ := json.Marshal(map[string]string{"repo_id": id, "endpoint": currentEndpoint})
		require.NoError(t, os.WriteFile(markerPath, data, 0644), "failed to write marker")
	}

	detected, err := detectExistingRepoMarkers(sageoxDir)
	require.NoError(t, err, "detectExistingRepoMarkers failed")

	// verify sorted order
	expected := []string{"repo_aaa111", "repo_mmm555", "repo_zzz999"}
	for i, id := range expected {
		assert.Equal(t, id, detected[i], "position %d mismatch", i)
	}
}
