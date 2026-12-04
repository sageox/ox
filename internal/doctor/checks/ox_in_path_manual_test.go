package checks

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sageox/ox/internal/doctor"
)

// A warning offers `--fix-slug ox-in-path` only when that repair can change
// it. When the person opted out, ~/.zshenv is off limits, the shell is not
// zsh, the repair already ran, or the cause is one an appended PATH entry
// cannot fix, the result is ManualOnly and doctor shows the steps instead.
// Failure prevented: doctor tells the person to run the repair they just ran,
// and the warning comes back unchanged.
func TestOxInPathCheck_OffersTheRepairOnlyWhereItCanRun(t *testing.T) {
	const exe = "/opt/ox/bin/ox"
	runningOx := func() (string, error) { return exe, nil }

	tests := []struct {
		name       string
		setup      func(t *testing.T, home string)
		probe      ShellProbeFunc
		executable func() (string, error)
		callerPath func(t *testing.T) string
		fix        bool
		wantManual bool
	}{
		{
			name:  "off the hook PATH, zsh, ~/.zshenv writable: the repair applies",
			probe: probeSequence(notFound),
		},
		{
			name:       "off the hook PATH, opted out",
			setup:      func(t *testing.T, _ string) { t.Setenv(NoModifyPathEnv, "1") },
			probe:      probeSequence(notFound),
			wantManual: true,
		},
		{
			name:       "off the hook PATH, opted out, repair already ran",
			setup:      func(t *testing.T, _ string) { t.Setenv(NoModifyPathEnv, "1") },
			probe:      probeSequence(notFound),
			fix:        true,
			wantManual: true,
		},
		{
			name:       "off the hook PATH, ZDOTDIR moves the file zsh reads",
			setup:      func(t *testing.T, _ string) { t.Setenv("ZDOTDIR", t.TempDir()) },
			probe:      probeSequence(notFound),
			wantManual: true,
		},
		{
			name: "off the hook PATH, ~/.zshenv is a dotfile manager's symlink",
			setup: func(t *testing.T, home string) {
				target := filepath.Join(t.TempDir(), "zshenv")
				require.NoError(t, os.WriteFile(target, nil, 0o600))
				require.NoError(t, os.Symlink(target, filepath.Join(home, ".zshenv")))
			},
			probe:      probeSequence(notFound),
			wantManual: true,
		},
		{
			name:       "off the hook PATH, bash: only a line to add",
			setup:      func(t *testing.T, _ string) { t.Setenv("SHELL", "/bin/bash") },
			probe:      probeSequence(notFound),
			wantManual: true,
		},
		{
			name:       "the repair wrote the block, but zsh still cannot find ox",
			probe:      probeSequence(notFound),
			fix:        true,
			wantManual: true,
		},
		{
			name:       "ox is not installed",
			probe:      probeSequence(notFound),
			executable: func() (string, error) { return "", assertErrNotFound() },
			wantManual: true,
		},
		{
			name:       "another ox comes first on the caller's PATH",
			probe:      probeSequence(found(exe)),
			callerPath: func(t *testing.T) string { return filepath.Dir(fakeExecutable(t, "ox")) },
			wantManual: true,
		},
		{
			name: "hooks run an old ox that our block names: the repair moves it",
			setup: func(t *testing.T, home string) {
				require.NoError(t, os.WriteFile(filepath.Join(home, ".zshenv"), []byte(zshenvBlock("/old/bin")), 0o600))
			},
			probe: probeSequence(found("/old/bin/ox")),
		},
		{
			name:       "hooks run an old ox that no block of ours names",
			probe:      probeSequence(found("/old/bin/ox")),
			wantManual: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := isolateHome(t)
			if tt.setup != nil {
				tt.setup(t, home)
			}
			executable := tt.executable
			if executable == nil {
				executable = runningOx
			}
			check := NewOxInPathCheckForTest(
				func(string) (string, error) { return "", assertErrNotFound() },
				tt.probe, executable)
			if tt.callerPath != nil {
				check = check.WithCallerPath(tt.callerPath(t))
			}

			result := check.Run(context.Background(), tt.fix)

			require.Equal(t, doctor.StatusWarn, result.Status, result.Message)
			assert.Equal(t, tt.wantManual, result.ManualOnly, "%s\n%s", result.Message, result.Fix)
		})
	}
}
