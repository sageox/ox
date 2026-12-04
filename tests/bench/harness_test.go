//go:build unix

package bench

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/sageox/ox/internal/testguard"
)

// testing runs a benchmark function several times while it picks b.N, and
// b.Cleanup and b.TempDir end with each of those runs. Fixtures that take
// seconds to build (a seeded project, a long session, a cloned corpus) are
// built once per process instead, and removed when the process exits.
var (
	exitMu    sync.Mutex
	exitFuncs []func()
)

func TestMain(m *testing.M) {
	code := m.Run()
	exitMu.Lock()
	for i := len(exitFuncs) - 1; i >= 0; i-- {
		exitFuncs[i]()
	}
	exitMu.Unlock()
	os.Exit(code)
}

func atExit(f func()) {
	exitMu.Lock()
	defer exitMu.Unlock()
	exitFuncs = append(exitFuncs, f)
}

// lazy is a fixture built once per process, by the first benchmark that
// needs it.
type lazy[T any] struct {
	once  sync.Once
	val   T
	err   error
	build func(testing.TB) (T, error)
}

func (l *lazy[T]) get(tb testing.TB) T {
	tb.Helper()
	l.once.Do(func() {
		// A build that stops its benchmark (a nested get's Fatal) never
		// returns; later benchmarks then get this error, not a zero value.
		l.err = errors.New("fixture setup stopped in an earlier benchmark; see its failure")
		l.val, l.err = l.build(tb)
	})
	if l.err != nil {
		tb.Fatal(l.err)
	}
	return l.val
}

// oxBinary is the binary under test. ox finds an agent's adapter beside it.
var oxBinary = &lazy[string]{build: func(testing.TB) (string, error) {
	path := os.Getenv(testguard.TestOxBinaryEnv)
	if path == "" {
		return "", fmt.Errorf("set %s to the ox binary to measure, with its adapters beside it (make build puts them all in bin/), or run make bench", testguard.TestOxBinaryEnv)
	}
	return filepath.Abs(path)
}}

const seedScript = "claude-plugin/evals/scaffold/seed.sh"

// repoRoot is the checkout these benchmarks run from; go test starts them in
// tests/bench. The seeded fixture and the CodeDB corpus come from it.
var repoRoot = &lazy[string]{build: func(testing.TB) (string, error) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(root, seedScript)); err != nil {
		return "", fmt.Errorf("run from tests/bench in an ox checkout: %w", err)
	}
	return root, nil
}}

// sandbox runs ox with a HOME of its own and nothing that reaches the
// network, a daemon, or the developer's sessions.
type sandbox struct {
	bin    string
	dir    string // the project the commands run in
	home   string
	env    []string // on top of testguard.MinimalEnv, which these override
	remove func()   // deletes the sandbox; also run at process exit
}

func newSandbox(tb testing.TB) (*sandbox, error) {
	tmp, err := os.MkdirTemp("", "ox-bench-")
	if err != nil {
		return nil, err
	}
	// Session markers live in /tmp/$USER/sageox, outside HOME. A USER of our
	// own keeps them apart from the developer's live sessions.
	user := "oxbench-" + filepath.Base(tmp)
	remove := func() {
		_ = os.RemoveAll(tmp)
		_ = os.RemoveAll(filepath.Join("/tmp", user))
	}
	atExit(remove)
	s := &sandbox{bin: oxBinary.get(tb), dir: filepath.Join(tmp, "project"), home: filepath.Join(tmp, "home"), remove: remove}
	for _, d := range []string{s.dir, s.home, filepath.Join(tmp, "tmp"), filepath.Join(tmp, "run")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	s.env = []string{
		"HOME=" + s.home,
		"USER=" + user,
		"TMPDIR=" + filepath.Join(tmp, "tmp"),
		"XDG_CONFIG_HOME=" + filepath.Join(s.home, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(s.home, ".local", "share"),
		"XDG_CACHE_HOME=" + filepath.Join(s.home, ".cache"),
		"XDG_STATE_HOME=" + filepath.Join(s.home, ".local", "state"),
		"XDG_RUNTIME_DIR=" + filepath.Join(tmp, "run"),
		"OX_GIT_CREDENTIALS_FILE=" + filepath.Join(s.home, ".config", "sageox", "git-credentials"),
		"SAGEOX_DAEMON=false",
		// Port 9 on loopback has no listener, so a cloud call fails at once
		// instead of measuring the network. The proxy does the same for any
		// other host.
		"SAGEOX_ENDPOINT=http://127.0.0.1:9",
		"HTTPS_PROXY=http://127.0.0.1:9",
		"HTTP_PROXY=http://127.0.0.1:9",
		"SAGEOX_TELEMETRY=false",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Bench", "GIT_AUTHOR_EMAIL=bench@example.com",
		"GIT_COMMITTER_NAME=Bench", "GIT_COMMITTER_EMAIL=bench@example.com",
		"AGENT_ENV=claude-code",
	}
	return s, nil
}

// seededSandbox is a sandbox whose project is initialized for SageOx from the
// eval scaffold's offline fixture: team context, a local-only Ledger with
// sixteen sessions, and fake auth.
func seededSandbox(tb testing.TB) (*sandbox, error) {
	s, err := newSandbox(tb)
	if err != nil {
		return nil, err
	}
	seed := exec.Command("bash", filepath.Join(repoRoot.get(tb), seedScript))
	seed.Dir, seed.Env = s.dir, testguard.MinimalEnv(s.env)
	if out, err := seed.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("seed the sandbox: %v\n%s", err, out)
	}
	return s, nil
}

// result is one command's output and its process's peak resident memory.
type result struct {
	stdout, stderr string
	rss            int64 // bytes
}

// call runs ox in the sandbox's project.
func (s *sandbox) call(tb testing.TB, stdin string, args ...string) (result, error) {
	cmd := testguard.OxCmd(tb, s.bin, s.dir, s.env, args...)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return result{}, fmt.Errorf("ox %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return result{stdout: stdout.String(), stderr: stderr.String(), rss: peakRSS(cmd.ProcessState)}, nil
}

// run is call for a measured loop. A command that fails ends the benchmark:
// failing early is fast, and would read as a speedup.
func (s *sandbox) run(b *testing.B, stdin string, args ...string) result {
	b.Helper()
	r, err := s.call(b, stdin, args...)
	if err != nil {
		b.Fatal(err)
	}
	return r
}

// recordingFor returns the directory of the recording ox started for an
// agent's native session.
func recordingFor(home, sessionID string) (string, error) {
	var dirs []string
	_ = filepath.WalkDir(home, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.Name() != ".recording.json" {
			return nil
		}
		data, err := os.ReadFile(path)
		var state struct {
			AgentSessionID string `json:"agent_session_id"`
		}
		if err == nil && json.Unmarshal(data, &state) == nil && state.AgentSessionID == sessionID {
			dirs = append(dirs, filepath.Dir(path))
		}
		return nil
	})
	if len(dirs) != 1 {
		return "", fmt.Errorf("session %s has %d recordings, want 1: %v", sessionID, len(dirs), dirs)
	}
	return dirs[0], nil
}

// peakRSS is the process's maximum resident set size in bytes.
func peakRSS(ps *os.ProcessState) int64 {
	ru, ok := ps.SysUsage().(*syscall.Rusage)
	if !ok {
		return 0
	}
	if runtime.GOOS == "darwin" {
		return ru.Maxrss // bytes on darwin
	}
	return ru.Maxrss * 1024 // KiB on Linux and the BSDs
}

// reportPeakRSS reports the mean of the b.N runs' peak resident memory. A
// maximum would grow with b.N, which differs between builds that run at
// different speeds.
func reportPeakRSS(b *testing.B, total int64) {
	b.ReportMetric(float64(total)/float64(b.N), "peak-RSS-B")
}
