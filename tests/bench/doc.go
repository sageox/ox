//go:build unix

// Package bench measures the ox binary on the commands people and AI
// coworkers wait on: the hooks Claude Code runs around every tool call,
// prime, the status line, session list, and CodeDB index and search.
//
// Every command runs in a sandbox with its own HOME, no daemon, telemetry
// off, and the endpoint on a loopback port with no listener, so nothing
// leaves the machine. OX_TEST_OX_BINARY names the binary to measure, with
// the bundled agent adapters beside it; `make bench` and `make bench-compare`
// build both and set it. See docs/guides/benchmarks.md.
package bench
