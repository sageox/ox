# Benchmarks and performance regressions

`make bench-compare` measures this checkout against the latest release and
reports what got slower or bigger. It builds both as releases are built
(stripped, no cgo, every bundled adapter), runs the benchmark suite on each,
and compares the results with [benchstat]. A scheduled heimdall coworker runs
it and posts the report; it never blocks a merge.

The suite is the counterpart of the per-PR guard: a PR that makes something
faster adds a test that fails when the speedup is reverted (see
[Per-PR guards](#per-pr-guards)). That catches a change in complexity at
review time. The scheduled comparison catches what a test cannot assert: the
same work done 20% slower.

## What is measured

| Benchmark | What someone waits on |
|---|---|
| `tests/bench` `Startup` | `ox version`: process start, package init, command setup |
| `tests/bench` `HookPreToolUse` | the hook before every tool call |
| `tests/bench` `HookPostToolUse_LongSession/agent=…` | the hook after every tool call, capturing it, in a session that already holds 1,000 tool calls; once per agent |
| `tests/bench` `SessionStart/agent=…` | an agent's SessionStart hook, in a project that has had one session: prime's context and starting a recording |
| `tests/bench` `Statusline`, `SessionList` | each Claude Code status bar redraw; `ox session list` |
| `tests/bench` `CodeIndex` | `ox index code --full` of this repo at `v0.5.0`: time, peak memory, index size |
| `tests/bench` `CodeSearch/…` | one `ox code search` of each kind, end to end |
| `tests/bench` `BinarySize` | the stripped `ox` binary |
| `internal/codedb/…` | indexing, search with dirty overlays, symbol extraction from large files |
| `internal/secretguard`, `internal/session` | redacting secrets from session text |
| `internal/ledgersearch` | searching the Ledger's sessions |

`BENCH_PACKAGES` in the Makefile is the list. Each package's benchmarks come
from that side's own test files. `tests/bench` is built once, from the
checkout, and runs the same benchmarks against both sides' binaries, so a
benchmark added there has a baseline at once.

`tests/bench` runs the real binary in a sandbox: its own `HOME`, no daemon,
telemetry off, and the endpoint on a loopback port with no listener. Cloud
calls fail at once, so the numbers measure ox, not the network: an offline
prime is faster than an online one. The project is the eval scaffold's
offline fixture (`claude-plugin/evals/scaffold/seed.sh`).

## Run it

```sh
make bench                              # one pass on this checkout
make bench BENCH_ARGS="--bench Hook"    # only benchmarks matching a -bench regexp
make bench-compare                      # vs the latest release, 6 runs a side
make bench-compare BENCH_BASE=v0.27.2 BENCH_OUT=/tmp/bench
```

`BENCH_BASE` defaults to the newest `v*` tag before HEAD, so on a release
commit it is the release before. The comparison needs Go, git, Python 3, the
release tags (`git fetch --tags`), and network access to fetch benchstat and
modules. Run it on an otherwise idle machine:
load that comes and goes widens the spread of every measurement, and a
change has to stand out from that spread to count.

One pass of the suite takes about 2.5 minutes on an Apple M5 Max, and
`make bench-compare` runs 12 (6 a side) plus the builds. Comparing v0.28.0
with v0.27.2 there took 71 minutes, 39 of them in the base's CodeDB store
benchmarks: until a release contains their faster fixtures, the base seeds
Bleve one document at a time. Without that, the runs take about 34 minutes.

## Read the report

A change counts when benchstat finds it significant (p < 0.05 over the runs)
and it is at least 15% in time or 10% in memory or size (`B/op`,
`peak-RSS-B`, `index-B`, `binary-B`). `allocs/op` is listed, not judged: a
change can make more, smaller allocations and use less memory.
`B/s` moves with time and is not judged twice.

| `status` | Script exit | Meaning |
|---|---|---|
| `ok` | 0 | no regression |
| `regression` | 1 | at least one regression |
| `error` | 2 | the comparison is incomplete: a build failed, a benchmark failed on the checkout, or benchstat failed |

`make` exits 2 whenever its recipe fails, so through `make bench-compare`
a regression and an incomplete comparison both exit 2. Read `status` in
`summary.json`, or the last line the script prints, to tell them apart.

The output directory holds `report.md` (regressions first, then improvements,
new and missing benchmarks, and smaller changes), `summary.json` (the same,
for a program), `benchstat.txt`, and the raw `base.txt` and `head.txt`.

To find the commit behind a regression, compare commits directly and narrow
to the benchmark:

```sh
git log --oneline v0.28.0..HEAD -- internal/secretguard
make bench-compare BENCH_BASE=<commit> BENCH_ARGS="--bench RedactText"
```

## Add a benchmark

- **Measure a path someone waits on**, through the code that ships. A
  benchmark of an inline copy of a query measures the copy.
- **Give it the input that shows the cost.** `BenchmarkParseSymbols_Wide` (25
  functions per file) did not move when symbol extraction went quadratic;
  `BenchmarkExtract_LargeFile` (4,000 functions in one file) took 20 times
  as long.
- **Fail when the work did not happen.** An early return is fast and reads as
  a speedup: check the result (symbols extracted, lines captured, search
  hits).
- **Keep setup out of the timing and cheap.** testing calls a benchmark
  function several times while it picks `b.N`, and repeats its setup each
  time. `tests/bench` builds slow fixtures once per process.
- **Rename a benchmark when you change what it measures** (its input, its
  fixture, or what is timed). The comparison pairs benchmarks by name, so a
  changed workload under an old name reads as a change in ox.
- **Add the package to `BENCH_PACKAGES`** if it is not there.

A new agent in the capture and SessionStart benchmarks is one entry in
`agents` in `tests/bench/agents_bench_test.go`: its SessionStart command, where
it writes its transcript, and one tool call in its format.

## Per-PR guards

A performance fix also adds a test in the normal tiers that fails when the fix
is reverted. Assert what does not depend on the machine: a count (daemon dials,
rebuilds, subprocesses, queries), a ratio of two timings in one process, or
live heap. `TestAgentHookInvocationDialBudget`, `TestLedgerIndexRebuild_StormCoalesced`,
`TestExtract_LargeFile` and `TestExtract_ParseMemoryIsReleased` are examples.
A fixed millisecond limit breaks on a slower machine; the real-binary status
line test asserts its limit only when `CI` is unset.

## Scheduled runs (heimdall)

A heimdall coworker with the ox repository runs the comparison on a schedule.
Use the `heimdall-base-large` E2B template (8 vCPU): the base image has git,
Python and make, and the coworker's `setup.sh` adds Go:

```sh
# Go to build ox. A newer toolchain named in go.mod downloads itself.
curl -fsSL https://go.dev/dl/go1.27.4.linux-amd64.tar.gz | sudo tar -C /usr/local -xz
sudo ln -sf /usr/local/go/bin/go /usr/local/bin/go
```

The schedule's prompt:

```text
Compare ox's benchmarks with the last release and report here.

1. In the ox repository: git fetch --tags --force origin, then
   git checkout --detach origin/main.
2. Run make bench-compare BENCH_OUT=$HOME/bench/$(date +%F) in the
   background and wait for it to finish; it can take over an hour.
3. Read "status" in summary.json in that directory: ok (no regression),
   regression, or error (the comparison is incomplete). Not make's exit
   code: make exits 2 for both regression and error.
4. Post report.md's title and bold summary line, then its Regressions and
   Improvements tables. On error, post its Errors section instead: a broken
   build or benchmark on main, not a slowdown.
5. For each regression, list the commits since the base that touched its
   package (git log --oneline <base>..HEAD -- <package>).
```

[benchstat]: https://pkg.go.dev/golang.org/x/perf/cmd/benchstat
