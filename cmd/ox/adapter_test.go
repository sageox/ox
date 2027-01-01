package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sageox/ox/internal/session/adapters"
	"github.com/sageox/ox/internal/testutil/fakecli"
)

// --- A. List behavior ---

// TestAdapterList_NoAdapters verifies list returns cleanly when no adapters exist.
// Failure prevented: panic or error when adapter directories are empty.
func TestAdapterList_NoAdapters(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("OX_ADAPTER_PATH", dir)

	cmd := adapterListCmd
	if err := cmd.RunE(cmd, nil); err != nil {
		t.Fatalf("list with no adapters should not error: %v", err)
	}
}

// TestAdapterList_WithDiscoveredAdapters verifies list finds adapters from OX_ADAPTER_PATH.
// Failure prevented: discovery integration broken in CLI layer.
func TestAdapterList_WithDiscoveredAdapters(t *testing.T) {
	if testing.Short() {
		t.Skip("adapter discovery executes a subprocess")
	}

	dir := t.TempDir()
	createFakeAdapter(t, dir, "test-list", "0.2.0", "session")

	t.Setenv("OX_ADAPTER_PATH", dir)

	cmd := adapterListCmd
	if err := cmd.RunE(cmd, nil); err != nil {
		t.Fatalf("list should succeed: %v", err)
	}
}

// --- B. Info behavior ---

// TestAdapterInfo_KnownAdapter verifies info shows details for a discovered adapter.
// Failure prevented: info command fails to find adapter that list shows.
func TestAdapterInfo_KnownAdapter(t *testing.T) {
	if testing.Short() {
		t.Skip("adapter discovery executes a subprocess")
	}

	dir := t.TempDir()
	createFakeAdapter(t, dir, "test-info", "1.0.0", "session")

	t.Setenv("OX_ADAPTER_PATH", dir)

	cmd := adapterInfoCmd
	if err := cmd.RunE(cmd, []string{"test-info"}); err != nil {
		t.Fatalf("info for known adapter should succeed: %v", err)
	}
}

// TestAdapterInfo_UnknownAdapter verifies info returns an error for a missing adapter.
// Failure prevented: silent success when querying nonexistent adapter.
func TestAdapterInfo_UnknownAdapter(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("OX_ADAPTER_PATH", dir)

	cmd := adapterInfoCmd
	err := cmd.RunE(cmd, []string{"nonexistent"})
	if err == nil {
		t.Fatal("info for unknown adapter should return an error")
	}
}

// --- C. Remove guards ---

// TestAdapterRemove_RefusesBundled verifies remove rejects bundled adapters.
// Failure prevented: user accidentally deletes adapter shipped with ox.
func TestAdapterRemove_RefusesBundled(t *testing.T) {
	// create an adapter in the same directory as the test binary (simulates bundled)
	exe, err := os.Executable()
	if err != nil {
		t.Skip("cannot determine test executable path")
	}
	exeDir := filepath.Dir(exe)

	script := fakeAdapterScript("bundled-test", "1.0.0", "session")
	binaryPath := filepath.Join(exeDir, "ox-adapter-bundled-test")
	if err := fakecli.WriteFile(binaryPath, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(binaryPath) })

	t.Setenv("OX_ADAPTER_PATH", exeDir)

	cmd := adapterRemoveCmd
	err = cmd.RunE(cmd, []string{"bundled-test"})
	if err == nil {
		t.Fatal("remove should refuse bundled adapters")
	}
	// the fixture's name holds "bundled" too, which a not-found error repeats
	if !strings.Contains(err.Error(), "cannot remove bundled adapter") {
		t.Errorf("error should come from the bundled guard, got: %s", err.Error())
	}
}

// TestAdapterRemove_RefusesBundledReachedThroughAnEntry verifies remove refuses
// a bundled adapter that discovery reached through an OX_ADAPTER_PATH entry
// naming the ox directory indirectly. Discovery keeps such an entry as listed.
// Failure prevented: the bundled check cleans "link/.." away or compares "."
// with an absolute path, misses the ox directory, and the bundled binary is deleted.
func TestAdapterRemove_RefusesBundledReachedThroughAnEntry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating a symlink needs privileges on Windows")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Skip("cannot determine test executable path")
	}
	exeDir := filepath.Dir(exe)
	child, err := os.MkdirTemp(exeDir, "link-target-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(child) })
	checkout := t.TempDir()
	if err := os.Symlink(child, filepath.Join(checkout, "link")); err != nil {
		t.Fatal(err)
	}
	sep := string(filepath.Separator)

	for _, tc := range []struct{ name, entry, cwd string }{
		// not filepath.Join, which would clean the entry to the checkout
		{"a symlink followed by ..", checkout + sep + "link" + sep + "..", ""},
		{"the working directory", ".", exeDir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binaryPath := createFakeAdapter(t, exeDir, "bundled-entry-test", "1.0.0", "session")
			t.Cleanup(func() { os.Remove(binaryPath) })
			t.Setenv("OX_ADAPTER_PATH", tc.entry)
			if tc.cwd != "" {
				t.Chdir(tc.cwd)
			}
			// the bundled directory lists the fixture too, and finding it
			// there would pass this test without the entry
			var found string
			for _, a := range adapters.ListExternalAdapters() {
				if a.Name == "bundled-entry-test" {
					found = a.BinaryPath
					break
				}
			}
			if want := tc.entry + sep + "ox-adapter-bundled-entry-test"; found != want {
				t.Fatalf("discovery should reach the adapter through the entry: got %q, want %q", found, want)
			}

			err := adapterRemoveCmd.RunE(adapterRemoveCmd, []string{"bundled-entry-test"})
			if err == nil || !strings.Contains(err.Error(), "cannot remove bundled adapter") {
				t.Errorf("remove should refuse a bundled adapter, got: %v", err)
			}
			if _, err := os.Stat(binaryPath); err != nil {
				t.Errorf("bundled adapter should survive remove: %v", err)
			}
		})
	}
}

// TestAdapterRemove_GuardsEveryBundledDir verifies remove refuses an adapter in
// any bundled directory, including the real binary's directory behind a
// symlinked launcher, and still removes one installed elsewhere.
// Failure prevented: on macOS os.Executable returns the launcher as invoked, so
// a guard comparing only its directory let remove delete an adapter beside the
// real binary, one that ships with ox.
func TestAdapterRemove_GuardsEveryBundledDir(t *testing.T) {
	launcherDir, realDir, otherDir := t.TempDir(), t.TempDir(), t.TempDir()
	// what adapters.BundledAdapterDirs returns for a symlinked launcher; see
	// TestAdapterDirs_ResolvesSymlinkedExecutable
	old := bundledAdapterDirs
	bundledAdapterDirs = func() []string { return []string{launcherDir, realDir} }
	t.Cleanup(func() { bundledAdapterDirs = old })

	for _, tc := range []struct {
		name, dir   string
		wantRefused bool
	}{
		{"beside the real binary", realDir, true},
		{"outside the bundled directories", otherDir, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binaryPath := createFakeAdapter(t, tc.dir, "guard-test", "1.0.0", "session")
			t.Setenv("OX_ADAPTER_PATH", tc.dir)

			err := adapterRemoveCmd.RunE(adapterRemoveCmd, []string{"guard-test"})
			_, statErr := os.Stat(binaryPath)
			if tc.wantRefused {
				if err == nil || !strings.Contains(err.Error(), "cannot remove bundled adapter") {
					t.Errorf("remove should refuse a bundled adapter, got: %v", err)
				}
				if statErr != nil {
					t.Errorf("bundled adapter should survive remove: %v", statErr)
				}
				return
			}
			if err != nil {
				t.Errorf("remove should delete an adapter installed elsewhere: %v", err)
			}
			if !os.IsNotExist(statErr) {
				t.Errorf("adapter installed elsewhere should be gone, stat: %v", statErr)
			}
		})
	}
}

// TestAdapterRemove_UnknownAdapter verifies remove returns error for nonexistent adapter.
// Failure prevented: silent success when removing adapter that doesn't exist.
func TestAdapterRemove_UnknownAdapter(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("OX_ADAPTER_PATH", dir)

	cmd := adapterRemoveCmd
	err := cmd.RunE(cmd, []string{"nonexistent"})
	if err == nil {
		t.Fatal("remove should fail for unknown adapter")
	}
}

// --- D. Link validation ---

// TestAdapterLink_ValidatesBinaryBeforeLinking verifies link checks the binary runs info.
// Failure prevented: symlink created to invalid/non-adapter binary.
func TestAdapterLink_ValidatesBinaryBeforeLinking(t *testing.T) {
	dir := t.TempDir()

	badBinary := filepath.Join(dir, "ox-adapter-bad")
	if err := fakecli.WriteFile(badBinary, []byte("#!/bin/sh\necho 'not json'"), 0755); err != nil {
		t.Fatal(err)
	}

	cmd := adapterLinkCmd
	err := cmd.RunE(cmd, []string{badBinary})
	if err == nil {
		t.Fatal("link should fail for invalid binary")
	}
}

// TestAdapterLink_RequiresPrefix verifies link rejects binaries without ox-adapter- prefix.
// Failure prevented: non-adapter binary gets linked and confuses discovery.
func TestAdapterLink_RequiresPrefix(t *testing.T) {
	dir := t.TempDir()
	createFakeAdapter(t, dir, "myagent", "1.0.0", "session")

	// rename to remove prefix
	oldPath := filepath.Join(dir, "ox-adapter-myagent")
	newPath := filepath.Join(dir, "myagent")
	if err := os.Rename(oldPath, newPath); err != nil {
		t.Fatal(err)
	}

	cmd := adapterLinkCmd
	err := cmd.RunE(cmd, []string{newPath})
	if err == nil {
		t.Fatal("link should fail for binary without ox-adapter- prefix")
	}
}

// --- E. Unlink behavior ---

// TestAdapterUnlink_NonexistentAdapter verifies unlink returns error for missing adapter.
// Failure prevented: silent success when unlinking adapter that doesn't exist.
func TestAdapterUnlink_NonexistentAdapter(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink behavior differs on Windows")
	}

	cmd := adapterUnlinkCmd
	err := cmd.RunE(cmd, []string{"nonexistent"})
	if err == nil {
		t.Fatal("unlink should fail for nonexistent adapter")
	}
}

// --- F. GitHub URL parsing ---

// TestParseGitHubRepo verifies owner/repo extraction from various URL formats.
// Failure prevented: install fails to parse valid GitHub URLs.
func TestParseGitHubRepo(t *testing.T) {
	tests := []struct {
		input     string
		wantOwner string
		wantRepo  string
		wantTag   string
		wantErr   bool
	}{
		{input: "github.com/sageox/ox-adapters", wantOwner: "sageox", wantRepo: "ox-adapters"},
		{input: "https://github.com/sageox/ox-adapters", wantOwner: "sageox", wantRepo: "ox-adapters"},
		{input: "https://github.com/sageox/ox-adapters/", wantOwner: "sageox", wantRepo: "ox-adapters"},
		{input: "http://github.com/sageox/ox-adapters", wantOwner: "sageox", wantRepo: "ox-adapters"},
		{input: "github.com/sageox/ox-adapters@v1.2.3", wantOwner: "sageox", wantRepo: "ox-adapters", wantTag: "v1.2.3"},
		{input: "https://github.com/me/x@v0.1.0", wantOwner: "me", wantRepo: "x", wantTag: "v0.1.0"},
		{input: "gitlab.com/foo/bar", wantErr: true},
		{input: "github.com/", wantErr: true},
		{input: "github.com/owner-only", wantErr: true},
		{input: "not-a-url", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			owner, repo, tag, err := parseGitHubRepo(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Errorf("expected error for %q", tt.input)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if owner != tt.wantOwner {
				t.Errorf("owner = %q, want %q", owner, tt.wantOwner)
			}
			if repo != tt.wantRepo {
				t.Errorf("repo = %q, want %q", repo, tt.wantRepo)
			}
			if tag != tt.wantTag {
				t.Errorf("tag = %q, want %q", tag, tt.wantTag)
			}
		})
	}
}

// --- G. Binary name derivation ---

// TestDeriveAdapterBinaryName verifies platform suffix stripping from asset names.
// Failure prevented: downloaded binary gets wrong filename in adapters dir.
func TestDeriveAdapterBinaryName(t *testing.T) {
	tests := []struct {
		asset    string
		platform string
		want     string
	}{
		{asset: "ox-adapter-claude-code_darwin_arm64", platform: "darwin_arm64", want: "ox-adapter-claude-code"},
		{asset: "ox-adapter-claude-code_linux_amd64", platform: "linux_amd64", want: "ox-adapter-claude-code"},
		{asset: "ox-adapter-foo_darwin_amd64", platform: "darwin_amd64", want: "ox-adapter-foo"},
	}

	for _, tt := range tests {
		t.Run(tt.asset, func(t *testing.T) {
			got := deriveAdapterBinaryName(tt.asset, tt.platform)
			// on non-Windows, no .exe suffix
			if runtime.GOOS != "windows" && got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// --- H. Verify adapter binary ---

// TestAdapterVerify_UsesBundledSuite prevents checkout-controlled Go execution,
// false success without protocol checks, and credential inheritance by checks.
func TestAdapterVerify_UsesBundledSuite(t *testing.T) {
	if testing.Short() {
		t.Skip("adapter verification executes subprocesses")
	}

	dir := t.TempDir()
	binary := createFakeAdapter(t, dir, "verify-test", "1.0.0", "session")
	calls := filepath.Join(dir, "adapter-calls")
	leak := filepath.Join(dir, "credential-leaked")
	projectRan := filepath.Join(dir, "project-code-ran")
	// This adapter is discoverable, but only implements info. All verification
	// subprocesses record their invocation and flag any inherited credential.
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$1" >> %q
if [ -n "$SAGEOX_TOKEN" ]; then printf leaked > %q; fi
%s`, calls, leak, strings.TrimPrefix(fakeAdapterScript("verify-test", "1.0.0", "session"), "#!/bin/sh\n"))
	if err := fakecli.WriteFile(binary, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	// A project-controlled go command pretends that its suite passed. The
	// bundled runner must not invoke it, even when it is first on PATH.
	if err := fakecli.WriteFile(filepath.Join(dir, "go"), []byte(fmt.Sprintf("#!/bin/sh\nprintf ran > %q\nexit 0\n", projectRan)), 0755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("PATH", dir)
	t.Setenv("OX_ADAPTER_PATH", dir)
	t.Setenv("SAGEOX_TOKEN", "verify-test-secret")

	if err := runAdapterVerify(adapterVerifyCmd, []string{"verify-test"}); err == nil {
		t.Error("info-only adapter must fail the bundled compliance checks")
	}
	for _, path := range []string{projectRan, leak} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("unexpected project execution or credential inheritance: %s (stat: %v)", path, err)
		}
	}
	got, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	for _, subcommand := range []string{"detect\n", "--serve\n", "find-session\n"} {
		if !strings.Contains(string(got), subcommand) {
			t.Errorf("compliance check %q did not run; calls: %s", subcommand, got)
		}
	}
}

// TestVerifyAdapterBinary_InvalidBinary verifies verification rejects bad binaries.
// Failure prevented: broken adapter gets installed without validation catching it.
func TestVerifyAdapterBinary_InvalidBinary(t *testing.T) {
	dir := t.TempDir()
	badBinary := filepath.Join(dir, "ox-adapter-bad")
	if err := fakecli.WriteFile(badBinary, []byte("#!/bin/sh\necho 'not json'"), 0755); err != nil {
		t.Fatal(err)
	}

	err := verifyAdapterProtocol(badBinary)
	if err == nil {
		t.Fatal("should reject binary with invalid info response")
	}
}

// TestVerifyAdapterBinary_ValidBinary verifies verification accepts good binaries.
// Failure prevented: valid adapter rejected during install.
func TestVerifyAdapterBinary_ValidBinary(t *testing.T) {
	dir := t.TempDir()
	createFakeAdapter(t, dir, "valid", "1.0.0", "session")

	err := verifyAdapterProtocol(filepath.Join(dir, "ox-adapter-valid"))
	if err != nil {
		t.Fatalf("should accept valid adapter: %v", err)
	}
}

// TestVerifyAdapterBinary_OldProtocol verifies verification rejects old protocol versions.
// Failure prevented: adapter with incompatible protocol gets installed.
func TestVerifyAdapterBinary_OldProtocol(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
echo '{"protocol_version":0,"name":"old","display_name":"Old","version":"1.0.0","type":"session","capabilities":["session_reader"]}'`
	binaryPath := filepath.Join(dir, "ox-adapter-old")
	if err := fakecli.WriteFile(binaryPath, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}

	err := verifyAdapterProtocol(binaryPath)
	if err == nil {
		t.Fatal("should reject adapter with old protocol version")
	}
	if !strings.Contains(err.Error(), "protocol version") {
		t.Errorf("error should mention protocol version, got: %s", err.Error())
	}
}

// --- Helpers ---

// fakeAdapterScript returns a shell script that mimics a valid adapter info response.
func fakeAdapterScript(name, version, adapterType string) string {
	return fmt.Sprintf(`#!/bin/sh
echo '{"protocol_version":1,"name":"%s","display_name":"%s","version":"%s","type":"%s","capabilities":["session_reader"]}'`,
		name, name, version, adapterType)
}

// createFakeAdapter writes a fake adapter binary script to the given directory.
// Skips on Windows since these are shell scripts.
func createFakeAdapter(t *testing.T, dir, name, version, adapterType string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script adapters require unix")
	}
	script := fakeAdapterScript(name, version, adapterType)
	binaryPath := filepath.Join(dir, "ox-adapter-"+name)
	if err := fakecli.WriteFile(binaryPath, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	return binaryPath
}

// fakeAdapterWithHooksScript returns a shell script that handles info, install-hooks,
// check-hooks, and uninstall-hooks subcommands. configDir is the dot-directory name
// (e.g., ".codex") where the fake install-hooks writes a hooks.json file.
func fakeAdapterWithHooksScript(name, version, adapterType, configDir string) string {
	return fmt.Sprintf(`#!/bin/sh
set -e
case "$1" in
  info)
    echo '{"protocol_version":1,"name":"%s","display_name":"%s","version":"%s","type":"%s","capabilities":["session_reader","hook_installer"]}'
    ;;
  detect)
    echo '{"detected":true,"reason":"test adapter"}'
    ;;
  install-hooks)
    repo_root=""
    shift
    while [ $# -gt 0 ]; do
      case "$1" in
        --repo-root) repo_root="$2"; shift 2 ;;
        --scope) shift 2 ;;
        *) shift ;;
      esac
    done
    if [ -n "$repo_root" ]; then
      mkdir -p "$repo_root/%s"
      echo '{"hooks":{}}' > "$repo_root/%s/hooks.json"
    fi
    echo '{"installed":true,"files_written":["hooks.json"],"hooks":["PostToolUse","Stop"]}'
    ;;
  check-hooks)
    repo_root=""
    shift
    while [ $# -gt 0 ]; do
      case "$1" in
        --repo-root) repo_root="$2"; shift 2 ;;
        --scope) shift 2 ;;
        *) shift ;;
      esac
    done
    if [ -n "$repo_root" ] && [ -f "$repo_root/%s/hooks.json" ]; then
      echo '{"installed":true,"scope":"project","hook_files":["hooks.json"]}'
    else
      echo '{"installed":false,"scope":"project","hook_files":[]}'
    fi
    ;;
  uninstall-hooks)
    repo_root=""
    shift
    while [ $# -gt 0 ]; do
      case "$1" in
        --repo-root) repo_root="$2"; shift 2 ;;
        --scope) shift 2 ;;
        *) shift ;;
      esac
    done
    if [ -n "$repo_root" ]; then
      rm -f "$repo_root/%s/hooks.json"
    fi
    echo '{"uninstalled":true,"files_modified":[]}'
    ;;
  *)
    echo '{}'
    ;;
esac`, name, name, version, adapterType, configDir, configDir, configDir, configDir)
}

// createFakeAdapterWithHooks writes a fake adapter script that supports hook operations.
// Skips on Windows since these are shell scripts.
func createFakeAdapterWithHooks(t *testing.T, dir, name, version, adapterType, configDir string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script adapters require unix")
	}
	script := fakeAdapterWithHooksScript(name, version, adapterType, configDir)
	binaryPath := filepath.Join(dir, "ox-adapter-"+name)
	if err := fakecli.WriteFile(binaryPath, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	return binaryPath
}
