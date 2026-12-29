package gitutil

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGitHTTPTimeoutFlags_DefaultAndTestOverride(t *testing.T) {
	require.Equal(t, []string{
		"-c", "http.connectTimeout=10",
		"-c", "http.lowSpeedLimit=1000",
		"-c", "http.lowSpeedTime=15",
	}, GitHTTPTimeoutFlags())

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
