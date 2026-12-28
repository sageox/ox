package gitutil

import (
	"fmt"
	"sync/atomic"
)

const defaultHTTPLowSpeedTime = 15

var httpLowSpeedTimeOverride atomic.Int64

// GitHTTPTimeoutFlags returns git config flags that bound DNS/TCP/TLS connection
// time and detect stalled transfers. Without these, git inherits the OS DNS resolver
// timeout (~13 min on macOS) which blocks background operations.
//
//   - http.connectTimeout=10: fail DNS+TCP+TLS within 10s
//   - http.lowSpeedLimit=1000: minimum bytes/sec during transfer
//   - http.lowSpeedTime=15: abort if below lowSpeedLimit for 15s
func GitHTTPTimeoutFlags() []string {
	lowSpeedTime := httpLowSpeedTimeOverride.Load()
	if lowSpeedTime <= 0 {
		lowSpeedTime = defaultHTTPLowSpeedTime
	}
	return []string{
		"-c", "http.connectTimeout=10",
		"-c", "http.lowSpeedLimit=1000",
		"-c", fmt.Sprintf("http.lowSpeedTime=%d", lowSpeedTime),
	}
}

// SetHTTPLowSpeedTimeForTest overrides http.lowSpeedTime returned by
// GitHTTPTimeoutFlags for the duration of a test, returning a restore function.
// Passing seconds <= 0 restores the production default (15s).
func SetHTTPLowSpeedTimeForTest(seconds int) func() {
	prev := httpLowSpeedTimeOverride.Swap(int64(seconds))
	return func() {
		httpLowSpeedTimeOverride.Store(prev)
	}
}
