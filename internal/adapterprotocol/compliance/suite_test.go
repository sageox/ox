package compliance

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/testutil/fakecli"
	"github.com/sageox/ox/pkg/adapterprotocol"
)

func scriptAdapter(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fixture requires a POSIX shell")
	}
	path := filepath.Join(t.TempDir(), "adapter")
	if err := fakecli.WriteFile(path, []byte("#!/bin/sh\n"+body), 0755); err != nil {
		t.Fatal(err)
	}
	return path
}

// Run expected-to-fail checks without failing the enclosing Go test, including
// their cleanup callbacks and Fatal's runtime.Goexit behavior.
func runCheckForTest(t *testing.T, test func(TestContext)) (bool, string) {
	t.Helper()
	var output bytes.Buffer
	c := &check{output: &output}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			for i := len(c.cleanups) - 1; i >= 0; i-- {
				c.cleanups[i]()
			}
		}()
		test(c)
	}()
	select {
	case <-done:
	case <-time.After(time.Minute): // only a hang gets here; a busy machine must not
		t.Fatal("compliance check did not finish, including process cleanup")
	}
	return c.failed, output.String()
}

func TestServeDeadline(t *testing.T) {
	for _, operation := range []string{"read", "write", "cancel"} {
		t.Run(operation, func(t *testing.T) {
			// The adapter keeps both pipes open but never reads or replies.
			binary := scriptAdapter(t, "exec sleep 5\n")
			var ctx context.Context
			var cancel context.CancelFunc
			want := "context deadline exceeded"
			if operation == "cancel" {
				ctx, cancel = context.WithCancel(context.Background())
				timer := time.AfterFunc(100*time.Millisecond, cancel)
				defer timer.Stop()
				want = "context canceled"
			} else {
				ctx, cancel = context.WithTimeout(context.Background(), 100*time.Millisecond)
			}
			defer cancel()
			suite := &Suite{Binary: binary, Context: ctx}
			test := suite.TestServeStartup
			if operation == "write" {
				test = func(c TestContext) {
					ss := suite.startServe(c)
					ss.send(c, adapterprotocol.Request{
						ID: 1, Method: "blocked-write",
						Params: json.RawMessage(`{"data":"` + strings.Repeat("x", 1<<20) + `"}`),
					})
				}
			}
			failed, output := runCheckForTest(t, test)
			if !failed || !strings.Contains(output, want) {
				t.Fatalf("failed = %v, output = %q; want failure containing %q", failed, output, want)
			}
		})
	}
}

func TestServeShutdownExitStatus(t *testing.T) {
	for _, tc := range []struct {
		name string
		exit string
		want string
	}{
		{name: "clean", exit: "exit 0"},
		{name: "nonzero", exit: "exit 1", want: "exit status 1"},
		{name: "no-exit", exit: "exec sleep 5", want: "did not exit after shutdown within 2s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binary := scriptAdapter(t, "read -r request\nprintf '%s\\n' '{\"id\":1,\"result\":{}}'\n"+tc.exit+"\n")
			suite := &Suite{Binary: binary}
			failed, output := runCheckForTest(t, suite.TestServeShutdown)
			if failed != (tc.want != "") || !strings.Contains(output, tc.want) {
				t.Fatalf("failed = %v, output = %q; want error %q", failed, output, tc.want)
			}
		})
	}
}

func TestFindSessionBadRepoRootExecutionErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		missing bool
		want    string
	}{
		{name: "adapter-rejection", body: "exit 1\n"},
		{name: "timeout", body: "exec sleep 5\n", want: "context deadline exceeded"},
		{name: "launch-failure", missing: true, want: "run find-session:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var binary string
			if tc.missing {
				binary = filepath.Join(t.TempDir(), "missing-adapter")
			} else {
				binary = scriptAdapter(t, tc.body)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			suite := &Suite{Binary: binary, Context: ctx}
			failed, output := runCheckForTest(t, suite.TestFindSessionBadRepoRoot)
			if failed != (tc.want != "") || !strings.Contains(output, tc.want) {
				t.Fatalf("failed = %v, output = %q; want error %q", failed, output, tc.want)
			}
		})
	}
}

func TestVerifyCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var output bytes.Buffer
	if err := Verify(ctx, filepath.Join(t.TempDir(), "unused-adapter"), &output); err == nil {
		t.Fatal("verification with a canceled context must fail")
	}
	if !strings.Contains(output.String(), "context canceled") {
		t.Fatalf("verification did not propagate cancellation: %s", &output)
	}
}

func TestOneShotCancellationWithInheritedPipes(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*Suite) func(TestContext)
	}{
		{name: "execOnce", run: func(s *Suite) func(TestContext) { return s.TestDetect }},
		{name: "execOnceAllowError", run: func(s *Suite) func(TestContext) { return s.TestFindSessionBadRepoRoot }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "helper.pid")
			// Spawn a background helper that inherits stdout and stderr, then wait.
			// Killing only the direct adapter leaves the pipe write ends open until WaitDelay.
			binary := scriptAdapter(t, "sleep 30 &\necho $! > '"+pidFile+"'\nwait\n")
			t.Cleanup(func() {
				data, err := os.ReadFile(pidFile)
				if err != nil {
					return
				}
				if p, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && p > 0 {
					if proc, err := os.FindProcess(p); err == nil {
						_ = proc.Kill()
					}
				}
			})

			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()

			suite := &Suite{Binary: binary, Context: ctx}
			start := time.Now()
			failed, output := runCheckForTest(t, tc.run(suite))
			elapsed := time.Since(start)

			if !failed || !strings.Contains(output, "context deadline exceeded") {
				t.Fatalf("failed = %v, output = %q; want context deadline exceeded", failed, output)
			}
			if elapsed > 2*time.Second {
				t.Fatalf("cancellation took %v, blocked on inherited output pipes", elapsed)
			}
		})
	}
}
