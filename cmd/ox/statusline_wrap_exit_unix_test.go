//go:build !windows

package main

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure prevented: wrapping an app in the status line changes its exit code
// or output when there is no terminal (scripts, CI), or leaves state behind.
func TestStatuslineWrapCmd_NoTerminalPassThrough(t *testing.T) {
	answerStdin(t, "")

	var code int
	var err error
	out := captureStdoutForPlanCLI(t, func() {
		code, err = runStatuslineWrap(context.Background(),
			[]string{"/bin/sh", "-c", `printf '%s' "$` + envStatuslineWrapSession + `"; exit 3`})
	})

	require.NoError(t, err)
	assert.Equal(t, 3, code)
	require.NotEmpty(t, out, "the app is told where to note its session")
	assert.NotContains(t, out, "\x1b", "no scroll-region escapes without a terminal")
	_, statErr := os.Stat(out)
	assert.True(t, os.IsNotExist(statErr), "session file must be removed after the app exits")

	code, err = runStatuslineWrap(context.Background(), nil)
	require.ErrorContains(t, err, "usage")
	assert.Equal(t, 2, code)
}
