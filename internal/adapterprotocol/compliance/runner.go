package compliance

import (
	"context"
	"fmt"
	"io"
	"runtime"
)

// TestContext is the subset of testing.T used by the compliance checks. Keeping
// the checks independent of go test lets the CLI ship and run the trusted suite.
type TestContext interface {
	Helper()
	Error(...any)
	Errorf(string, ...any)
	Fatal(...any)
	Fatalf(string, ...any)
	Skip(...any)
	Cleanup(func())
}

// Verify runs the compiled-in suite against binary. Only the adapter is executed
// as a subprocess, with a sanitized environment; no runner is resolved from the
// working directory or PATH.
func Verify(ctx context.Context, binary string, output io.Writer) error {
	suite := &Suite{Binary: binary, Context: ctx, AgentID: "compliance-test-OxA1b2"}
	ran, failed := 0, 0
	suite.RunAll(func(name string, test func(TestContext)) {
		fmt.Fprintf(output, "=== RUN   %s\n", name)
		c := &check{output: output}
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
		<-done

		switch {
		case c.failed:
			ran++
			failed++
			fmt.Fprintf(output, "--- FAIL: %s\n", name)
		case c.skipped:
			fmt.Fprintf(output, "--- SKIP: %s\n", name)
		default:
			ran++
			fmt.Fprintf(output, "--- PASS: %s\n", name)
		}
	})
	if ran == 0 {
		return fmt.Errorf("no compliance tests ran")
	}
	if failed != 0 {
		return fmt.Errorf("%d of %d compliance tests failed", failed, ran)
	}
	return nil
}

// Each check runs in its own goroutine so Fatal and Skip stop only that check,
// while still running its cleanups before the next adapter process is started.
type check struct {
	output   io.Writer
	failed   bool
	skipped  bool
	cleanups []func()
}

func (c *check) Helper() {}

func (c *check) Error(args ...any) {
	c.failed = true
	fmt.Fprintln(c.output, args...)
}

func (c *check) Errorf(format string, args ...any) {
	c.Error(fmt.Sprintf(format, args...))
}

func (c *check) Fatal(args ...any) {
	c.Error(args...)
	runtime.Goexit()
}

func (c *check) Fatalf(format string, args ...any) {
	c.Fatal(fmt.Sprintf(format, args...))
}

func (c *check) Skip(args ...any) {
	c.skipped = true
	fmt.Fprintln(c.output, args...)
	runtime.Goexit()
}

func (c *check) Cleanup(f func()) {
	c.cleanups = append(c.cleanups, f)
}
