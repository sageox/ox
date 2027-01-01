package adapters

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/testutil/fakecli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// isolateAdapterDirs makes dirs the only adapter directories and returns the
// file each test adapter logs its runs to.
func isolateAdapterDirs(t *testing.T, dirs ...string) string {
	t.Helper()
	ResetRegistry()
	t.Cleanup(ResetRegistry)
	t.Setenv("OX_ADAPTER_PATH", strings.Join(dirs, string(os.PathListSeparator)))
	t.Setenv("HOME", t.TempDir()) // no user adapters
	bundled := filepath.Join(t.TempDir(), "ox")
	old := executableFunc
	executableFunc = func() (string, error) { return bundled, nil }
	t.Cleanup(func() { executableFunc = old })
	return filepath.Join(t.TempDir(), "runs.log")
}

// writeAdapter writes an adapter binary that logs "<dir>/<file>" each time it
// runs and answers info with name and protocol, or fails when protocol < 0.
func writeAdapter(t *testing.T, dir, file, name string, protocol int, log string) string {
	t.Helper()
	path := filepath.Join(dir, file)
	answer := fmt.Sprintf(`echo '{"protocol_version":%d,"name":"%s","version":"0.1.0","type":"session"}'`, protocol, name)
	if protocol < 0 {
		answer = "exit 1"
	}
	script := fmt.Sprintf("#!/bin/sh\necho '%s/%s' >> '%s'\n%s\n", filepath.Base(dir), file, log, answer)
	require.NoError(t, fakecli.WriteFile(path, []byte(script), 0o755))
	return path
}

// writeTaggedAdapter writes an ox-adapter-alpha into dir that logs tag when
// it runs, for layouts whose two copies sit in directories of the same name.
func writeTaggedAdapter(t *testing.T, dir, tag, log string) {
	t.Helper()
	script := fmt.Sprintf("#!/bin/sh\necho %s >> '%s'\necho '{\"protocol_version\":1,\"name\":\"alpha\",\"version\":\"0.1.0\",\"type\":\"session\"}'\n", tag, log)
	require.NoError(t, fakecli.WriteFile(filepath.Join(dir, "ox-adapter-alpha"), []byte(script), 0o755))
}

func runsLogged(t *testing.T, log string) []string {
	t.Helper()
	data, err := os.ReadFile(log)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return strings.Fields(string(data))
}

// TestGetAdapter_AsksOnlyTheBinaryNamedForTheAdapter verifies GetAdapter runs
// info on the named adapter's binary alone, once per process, and leaves the
// registry as it found it.
// Failure prevented: every hook that captures runs info on every installed
// adapter binary, a subprocess each (130 ms for the eleven an install
// bundles), before it reads an entry; and DetectAdapter's guess comes to
// depend on which adapter the process asked for first.
func TestGetAdapter_AsksOnlyTheBinaryNamedForTheAdapter(t *testing.T) {
	dir := t.TempDir()
	log := isolateAdapterDirs(t, dir)
	for _, name := range []string{"alpha", "beta", "gamma"} {
		writeAdapter(t, dir, "ox-adapter-"+name, name, 1, log)
	}
	registered := ListAdapters()

	for range 2 {
		a, err := GetAdapter("beta")
		require.NoError(t, err)
		assert.Equal(t, "beta", a.Name())
	}
	assert.Equal(t, []string{filepath.Base(dir) + "/ox-adapter-beta"}, runsLogged(t, log))
	assert.ElementsMatch(t, registered, ListAdapters(), "only discovery registers adapters")

	// Unregister forgets it too: tests clean up with it, and the next one may
	// install another binary under the same name.
	Unregister("beta")
	_, err := GetAdapter("beta")
	require.NoError(t, err)
	assert.Len(t, runsLogged(t, log), 2)
}

// TestGetAdapter_ByNameFindsTheBinaryDiscoveryWould checks which binary
// GetAdapter returns on the layouts where the lookup by name and discovery
// could part, and that it is the one discovery returns.
// Failure prevented: a hook reads a session with another adapter binary than
// the one every other command uses for it, or with one that failed its checks.
func TestGetAdapter_ByNameFindsTheBinaryDiscoveryWould(t *testing.T) {
	tests := []struct {
		name   string
		layout func(t *testing.T, high, low, log string)
		get    string
		from   string // "high" or "low": the directory whose binary is returned; "" for none
		byName bool   // answered without discovery
	}{
		{
			name: "the higher-priority directory wins",
			layout: func(t *testing.T, high, low, log string) {
				writeAdapter(t, high, "ox-adapter-alpha", "alpha", 1, log)
				writeAdapter(t, low, "ox-adapter-alpha", "alpha", 1, log)
			},
			get: "alpha", from: "high", byName: true,
		},
		{
			name: "a binary whose info fails is passed over",
			layout: func(t *testing.T, high, low, log string) {
				writeAdapter(t, high, "ox-adapter-alpha", "alpha", -1, log)
				writeAdapter(t, low, "ox-adapter-alpha", "alpha", 1, log)
			},
			get: "alpha", from: "low", byName: true,
		},
		{
			name: "a binary with a protocol too old is passed over",
			layout: func(t *testing.T, high, low, log string) {
				writeAdapter(t, high, "ox-adapter-alpha", "alpha", 0, log)
				writeAdapter(t, low, "ox-adapter-alpha", "alpha", 1, log)
			},
			get: "alpha", from: "low", byName: true,
		},
		{
			name: "a .exe binary is found as discovery finds it",
			layout: func(t *testing.T, high, low, log string) {
				writeAdapter(t, low, "ox-adapter-delta.exe", "delta", 1, log)
			},
			get: "delta", from: "low", byName: true,
		},
		{
			name: "an alias is left to discovery",
			layout: func(t *testing.T, high, low, log string) {
				writeAdapter(t, low, "ox-adapter-claude-code", "claude-code", 1, log)
			},
			get: "claude", from: "low", byName: false,
		},
		{
			name: "an adapter reporting the alias itself wins over the canonical one",
			layout: func(t *testing.T, high, low, log string) {
				writeAdapter(t, high, "ox-adapter-other", "claude", 1, log)
				writeAdapter(t, low, "ox-adapter-claude-code", "claude-code", 1, log)
			},
			get: "claude", from: "high", byName: false,
		},
		{
			name: "a binary reporting another name is left to discovery",
			layout: func(t *testing.T, high, low, log string) {
				writeAdapter(t, high, "ox-adapter-alpha", "beta", 1, log)
			},
			get: "alpha", from: "", byName: false,
		},
		{
			name: "an adapter found only under another file name is left to discovery",
			layout: func(t *testing.T, high, low, log string) {
				writeAdapter(t, high, "ox-adapter-other", "alpha", 1, log)
			},
			get: "alpha", from: "high", byName: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			high, low := t.TempDir(), t.TempDir()
			log := isolateAdapterDirs(t, high, low)
			tt.layout(t, high, low, log)

			require.NoError(t, RegisterExternalAdapters())
			want := lookupAdapter(tt.get)
			ResetRegistry()

			byName := findNamedExternalAdapter(tt.get)
			assert.Equal(t, tt.byName, byName != nil, "answered by name")
			ResetRegistry()

			got, err := GetAdapter(tt.get)
			if tt.from == "" {
				assert.ErrorIs(t, err, ErrAdapterNotFound)
				assert.Nil(t, want, "discovery finds no adapter either")
				return
			}
			require.NoError(t, err)
			dir := map[string]string{"high": high, "low": low}[tt.from]
			assert.Equal(t, dir, filepath.Dir(got.(*ExternalAdapter).BinaryPath()), "returned from the %s directory", tt.from)
			require.NotNil(t, want, "discovery finds an adapter too")
			assert.Equal(t, want.(*ExternalAdapter).BinaryPath(), got.(*ExternalAdapter).BinaryPath(), "the binary discovery returns")
		})
	}
}

// TestGetAdapter_RunsOnlyAFileListedInAnAdapterDir verifies the lookup by
// name runs only a file it listed in an adapter directory, by that file's path.
// Failure prevented: an empty OX_ADAPTER_PATH entry (an unset variable joined
// with ":") runs a binary from the repository a hook runs in, or a "." entry
// runs a same-named binary from PATH instead of the one it checked.
func TestGetAdapter_RunsOnlyAFileListedInAnAdapterDir(t *testing.T) {
	t.Run("an empty entry searches nothing", func(t *testing.T) {
		repo, onPath, other := t.TempDir(), t.TempDir(), t.TempDir()
		log := isolateAdapterDirs(t, "", other)
		writeAdapter(t, repo, "ox-adapter-alpha", "alpha", 1, log)
		writeAdapter(t, onPath, "ox-adapter-alpha", "alpha", 1, log)
		t.Setenv("PATH", onPath+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Chdir(repo)

		_, err := GetAdapter("alpha")
		assert.ErrorIs(t, err, ErrAdapterNotFound)
		assert.Empty(t, runsLogged(t, log))
	})
	t.Run("a relative entry runs the file it listed, not one on PATH", func(t *testing.T) {
		repo, onPath := t.TempDir(), t.TempDir()
		log := isolateAdapterDirs(t, ".")
		writeAdapter(t, repo, "ox-adapter-alpha", "alpha", 1, log)
		writeAdapter(t, onPath, "ox-adapter-alpha", "alpha", 1, log)
		t.Setenv("PATH", onPath+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Chdir(repo)

		_, err := GetAdapter("alpha")
		require.NoError(t, err)
		assert.Equal(t, []string{filepath.Base(repo) + "/ox-adapter-alpha"}, runsLogged(t, log))
	})
	t.Run("a relative entry through a symlinked working directory runs the file it listed", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("creating a symlink needs privileges on Windows")
		}
		base := t.TempDir()
		work, listed, planted := filepath.Join(base, "real", "work"), filepath.Join(base, "real", "adapters"), filepath.Join(base, "checkout", "adapters")
		for _, d := range []string{work, listed, planted} {
			require.NoError(t, os.MkdirAll(d, 0o755))
		}
		link := filepath.Join(base, "checkout", "link")
		require.NoError(t, os.Symlink(work, link))
		log := isolateAdapterDirs(t, filepath.Join("..", "adapters"))
		writeTaggedAdapter(t, listed, "listed", log)
		writeTaggedAdapter(t, planted, "planted", log)
		// the kernel's working directory is real/work; $PWD names the link,
		// so "../adapters" cleaned against it is checkout/adapters
		t.Chdir(link)
		t.Setenv("PWD", link)

		_, err := GetAdapter("alpha")
		require.NoError(t, err)
		assert.Equal(t, []string{"listed"}, runsLogged(t, log))
	})
	t.Run("an entry with .. after a symlink runs the file it listed", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("creating a symlink needs privileges on Windows")
		}
		base := t.TempDir()
		checkout, outside := filepath.Join(base, "checkout"), filepath.Join(base, "outside")
		require.NoError(t, os.MkdirAll(filepath.Join(outside, "target"), 0o755))
		require.NoError(t, os.MkdirAll(checkout, 0o755))
		require.NoError(t, os.Symlink(filepath.Join(outside, "target"), filepath.Join(checkout, "link")))
		// not filepath.Join, which would clean the entry to "."
		log := isolateAdapterDirs(t, "link"+string(filepath.Separator)+"..")
		writeTaggedAdapter(t, outside, "listed", log)
		writeTaggedAdapter(t, checkout, "planted", log)
		t.Chdir(checkout)

		_, err := GetAdapter("alpha")
		require.NoError(t, err)
		assert.Equal(t, []string{"listed"}, runsLogged(t, log))
	})
}

// TestGetAdapter_NameCannotReachOutsideTheAdapterDirs verifies a name with
// path separators runs nothing outside the adapter directories.
// Failure prevented: a name from a recording or an --adapter flag runs a
// program outside the controlled directories (ADR-006).
func TestGetAdapter_NameCannotReachOutsideTheAdapterDirs(t *testing.T) {
	dir := t.TempDir()
	log := isolateAdapterDirs(t, dir)
	writeAdapter(t, filepath.Dir(dir), "evil", "x/../../evil", 1, log)

	for _, name := range []string{"x/../../evil", "x/../../../" + filepath.Base(filepath.Dir(dir)) + "/evil"} {
		_, err := GetAdapter(name)
		assert.ErrorIs(t, err, ErrAdapterNotFound, name)
	}
	assert.Empty(t, runsLogged(t, log))
}
