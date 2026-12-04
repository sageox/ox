//go:build unix

package bench

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// statuslineSession is primed in sharedSandbox, so the status line has a
// recording session to show.
const statuslineSession = "bench-statusline"

// sharedSandbox is the seeded project the benchmarks that change nothing share.
var sharedSandbox = sync.OnceValues(func() (*sandbox, error) {
	s, err := seededSandbox()
	if err != nil {
		return nil, err
	}
	start := `{"session_id":"` + statuslineSession + `","hook_event_name":"SessionStart","source":"startup"}`
	if _, err := s.call(start, "agent", "prime", "--agent", "claude-code"); err != nil {
		return nil, err
	}
	return s, nil
})

// BenchmarkStartup runs `ox version`: process start, package init, and the
// command setup every hook and command but the status line does before its
// own work.
func BenchmarkStartup(b *testing.B) {
	s := get(b, sharedSandbox)
	b.ResetTimer()
	var peak int64
	for range b.N {
		peak = max(peak, s.run(b, "", "version").rss)
	}
	b.ReportMetric(float64(peak), "peak-RSS-B")
}

// BenchmarkHookPreToolUse runs the hook Claude Code and Codex call before
// every tool call. For a tool call that is not ox's own, the hook classifies
// it and returns: what each such call pays before it runs.
func BenchmarkHookPreToolUse(b *testing.B) {
	s := get(b, sharedSandbox)
	in := `{"session_id":"` + statuslineSession + `","hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"go test ./..."}}`
	b.ResetTimer()
	var peak int64
	for range b.N {
		peak = max(peak, s.run(b, in, "agent", "hook", "PreToolUse").rss)
	}
	b.ReportMetric(float64(peak), "peak-RSS-B")
}

// BenchmarkStatusline runs `ox statusline` as Claude Code does each time it
// redraws its status bar, for a session that is recording.
func BenchmarkStatusline(b *testing.B) {
	s := get(b, sharedSandbox)
	dir, err := filepath.EvalSymlinks(s.dir)
	if err != nil {
		b.Fatal(err)
	}
	in, _ := json.Marshal(map[string]any{
		"session_id": statuslineSession,
		"cwd":        dir,
		"workspace":  map[string]string{"current_dir": dir, "project_dir": dir},
	})
	b.ResetTimer()
	var peak int64
	for range b.N {
		r := s.run(b, string(in), "statusline")
		if !strings.Contains(r.stdout, "ox") {
			b.Fatalf("the status line shows no ox segment: %q", r.stdout)
		}
		peak = max(peak, r.rss)
	}
	b.ReportMetric(float64(peak), "peak-RSS-B")
}

// BenchmarkSessionList runs `ox session list --json`, which AI coworkers call
// to find recent work in the Ledger.
func BenchmarkSessionList(b *testing.B) {
	s := get(b, sharedSandbox)
	b.ResetTimer()
	var peak int64
	for range b.N {
		r := s.run(b, "", "session", "list", "--limit", "20", "--json")
		var out struct {
			LedgerAvailable bool `json:"ledger_available"`
		}
		if err := json.Unmarshal([]byte(r.stdout), &out); err != nil || !out.LedgerAvailable {
			b.Fatalf("session list did not read the seeded Ledger (%v): %s", err, r.stdout)
		}
		peak = max(peak, r.rss)
	}
	b.ReportMetric(float64(peak), "peak-RSS-B")
}

// BenchmarkBinarySize reports the size of the binary under test. make bench
// builds it as releases are (stripped, without cgo), so it tracks what people
// download.
func BenchmarkBinarySize(b *testing.B) {
	bin := get(b, oxBinary)
	info, err := os.Stat(bin)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportMetric(0, "ns/op") // nothing is timed
	b.ReportMetric(float64(info.Size()), "binary-B")
}
