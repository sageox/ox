package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"testing"

	"github.com/sageox/ox/internal/errkind"
	"github.com/stretchr/testify/require"
)

// Failure prevented: a child's raw error or terminal output reaches telemetry.
func TestPrimeFailureReport(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code int
		want primeFailure
	}{
		{"classified", errkind.Errorf(errkind.NotInitialized, "no ledger for %q", "private"), 1, primeFailure{errkind.NotInitialized, "no ledger for %q"}},
		{"plain", errors.New("private"), 1, primeFailure{errkind.Other, "agent prime failed"}},
		{"usage", errors.New("private"), 2, primeFailure{errkind.Usage, "agent prime failed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			reportPrimeFailure(&buf, tc.err, tc.code)
			require.NotContains(t, buf.String(), "private")
			var got primeFailure
			require.NoError(t, json.Unmarshal(buf.Bytes(), &got))
			require.Equal(t, tc.want, got)
		})
	}
	var buf bytes.Buffer
	reportPrimeFailure(&buf, nil, 0)
	require.Empty(t, buf.String())
}

// Failure prevented: a child that exits before reporting loses its actual
// exit status, or has a diagnostic on stderr mistaken for the report.
func TestPrimeChildWithoutReport(t *testing.T) {
	if os.Getenv("OX_TEST_PRIME_EARLY_EXIT") == "1" {
		_, _ = os.Stderr.WriteString(`{"Kind":"usage","Detail":"private"}`)
		os.Exit(7)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestPrimeChildWithoutReport$")
	// Bypass the async ANSI stripper since the helper exits without flushing.
	cmd.Env = []string{"HOME=" + t.TempDir(), "OX_TEST_PRIME_EARLY_EXIT=1", "CLICOLOR_FORCE=1"}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := runPrimeChild(cmd)
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 7, exit.ExitCode())
	require.Contains(t, stderr.String(), "private")
	require.Equal(t, "*exec.ExitError", postHogErrorDetail(err))
}

// A stale descriptor must never redirect a report to an unrelated file.
func TestPrimeFailureInvalidDescriptor(t *testing.T) {
	t.Setenv(primeFailureFD, "not-a-descriptor")
	require.Nil(t, takePrimePipe())
	require.Empty(t, os.Getenv(primeFailureFD))
	require.Nil(t, openPrimePipe(^uintptr(0)))
}
