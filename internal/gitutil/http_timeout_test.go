package gitutil

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGitHTTPTimeoutFlags_DefaultAndTestOverride(t *testing.T) {
	require.Equal(t, []string{
		"-c", "http.connectTimeout=10",
		"-c", "http.lowSpeedLimit=1000",
		"-c", "http.lowSpeedTime=15",
	}, GitHTTPTimeoutFlags())

	ctx := WithHTTPLowSpeedTime(context.Background(), 3)
	require.Equal(t, []string{
		"-c", "http.connectTimeout=10",
		"-c", "http.lowSpeedLimit=1000",
		"-c", "http.lowSpeedTime=3",
	}, GitHTTPTimeoutFlagsForContext(ctx))

	restore := SetHTTPLowSpeedTimeForTest(2)
	t.Cleanup(restore)
	require.Equal(t, []string{
		"-c", "http.connectTimeout=10",
		"-c", "http.lowSpeedLimit=1000",
		"-c", "http.lowSpeedTime=2",
	}, GitHTTPTimeoutFlags())

	restore()
	require.Equal(t, []string{
		"-c", "http.connectTimeout=10",
		"-c", "http.lowSpeedLimit=1000",
		"-c", "http.lowSpeedTime=15",
	}, GitHTTPTimeoutFlags())
}

func TestWithGitWaitDelay(t *testing.T) {
	t.Parallel()
	defaultCmd := commandContext(context.Background(), "git", "status")
	require.Equal(t, gitWaitDelay, defaultCmd.WaitDelay)

	ctx := WithGitWaitDelay(context.Background(), 150*time.Millisecond)
	overrideCmd := commandContext(ctx, "git", "status")
	require.Equal(t, 150*time.Millisecond, overrideCmd.WaitDelay)
}
