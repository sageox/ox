package main

import (
	"errors"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReplaceRunningDaemon_PreflightBeforeStop pins the order in `ox daemon
// restart` and `ox daemon start --foreground` (sageox/ox#2081): a caller with
// IPC access but no Ledger write asked the healthy daemon to stop, then its
// replacement failed the Ledger probe and exited, leaving no daemon at all.
func TestReplaceRunningDaemon_PreflightBeforeStop(t *testing.T) {
	t.Parallel()
	denied := errors.New("write probe in Ledger: " + syscall.EACCES.Error())

	tests := []struct {
		name         string
		preflightErr error
		wantStops    int
		wantErr      error
	}{
		{name: "preflight fails: the running daemon is never asked to stop", preflightErr: denied, wantStops: 0, wantErr: denied},
		{name: "preflight passes: the running daemon is stopped once", wantStops: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var stops int
			stop := func() (daemonStopOutcome, error) {
				stops++
				return daemonStopGraceful, nil
			}

			err := replaceRunningDaemon(func() error { return tt.preflightErr }, stop)

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantStops, stops, "stop requests sent to the running daemon")
		})
	}
}
