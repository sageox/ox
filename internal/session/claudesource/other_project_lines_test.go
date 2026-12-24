package claudesource

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An Amp sidecar holds a thread wherever it is continued. Only the lines that
// name another project are passed over, and a line whose folder cannot be
// judged stops the read, so it is retried rather than kept or dropped.
func TestOtherProjectLines(t *testing.T) {
	root := t.TempDir()
	repo, other := filepath.Join(root, "repo"), filepath.Join(root, "other")
	for _, dir := range []string{repo, other} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git"), 0o755))
	}
	loop := filepath.Join(root, "loop")
	require.NoError(t, os.Symlink(loop, loop))
	line := func(cwd string) string {
		return `{"type":"user","content":"hi","cwd":` + strconv.Quote(cwd) + "}\n"
	}
	sidecar := func(lines ...string) (string, int64) {
		path := filepath.Join(t.TempDir(), "T-1.jsonl")
		data := strings.Join(lines, "")
		require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
		return path, int64(len(data))
	}

	for _, released := range []bool{false, true} {
		old := `{"type":"user","content":"from an older plugin"}` + "\n"
		path, size := sidecar(line(repo), line(other), old, line(other), line(repo))
		skipped, err := OtherProjectLines(path, repo, 0, size, released)
		require.NoError(t, err)
		first := int64(len(line(repo)))
		second := first + int64(len(line(other))+len(old))
		assert.Equal(t, map[int64]bool{first: true, second: true}, skipped)
	}

	path, size := sidecar(line(repo), line(loop))
	_, err := OtherProjectLines(path, repo, 0, size, false)
	require.ErrorIs(t, err, ErrUncheckable)

	_, err = OtherProjectLines(path, loop, 0, size, false)
	require.ErrorIs(t, err, ErrUncheckable)

	_, err = OtherProjectLines(path+".gone", repo, 0, size, false)
	require.ErrorIs(t, err, os.ErrNotExist)
}
