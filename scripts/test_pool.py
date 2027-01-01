#!/usr/bin/env python3
"""Run a Go test tier as one pool of processes, and print `go test -json` events.

    gotestsum --raw-command -- python3 scripts/test_pool.py run --tier fast -- <go test flags>

Why not plain `go test ./...`: most of cmd/ox's tests need t.Setenv or os.Chdir,
which are process-wide and forbid t.Parallel, so that package runs one test at a
time on one core. Go also lets only one goroutine per process fork at a time, so
tests that spawn git queue behind each other even when they are parallel. More
processes fix both.

  * A heavy package (listed with its tests in the weights file) is compiled once
    and cut into contiguous slices of its own test order, about SLICE_SECONDS
    each. All slices of all heavy packages share one queue, longest first.
  * Every other package runs under one ordinary `go test`, so Go still serves
    unchanged packages from its test cache.

Nothing may go missing quietly: a slice that exits 0 without a result for every
test it was given fails its package.

`--slot I/N` runs one deterministic N-th of the tier, for a CI matrix.
"""

from __future__ import annotations

import argparse
import concurrent.futures
import contextlib
import json
import os
import platform
import re
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time
from dataclasses import dataclass, field
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import test_split  # noqa: E402

DEFAULT_WEIGHTS = Path(__file__).resolve().parents[1] / ".config/test-pool-weights.json"
# A slice is a process, and one of cmd/ox costs about a second of CPU before and
# after its tests: start-up, and writing a coverage profile. So slices are at
# least this long, and a tier is cut into about this many, which still leaves
# enough short ones to keep every core busy to the end. The count matters
# because recorded seconds include the load of the run that recorded them.
SLICE_SECONDS = 4.0
SLICES = 150
DEFAULT_TEST_SECONDS = 0.02
DEFAULT_PACKAGE_SECONDS = 1.0
# Tests inside a slice that do call t.Parallel. The pool already fills the
# cores; this only overlaps tests that wait.
SLICE_PARALLEL = 4
# Threads running Go code in one slice. Left alone, every process assumes it owns
# all the cores, and the collector and race runtime of a full pool fight over them.
SLICE_GOMAXPROCS = os.environ.get("OX_TEST_SLICE_GOMAXPROCS", "2")
# A package costing less than this in total stays under `go test`, whose cache
# then skips it whenever nothing it depends on changed.
HEAVY_PACKAGE_SECONDS = 20.0
# Packages whose full tier is single-threaded rendering of the shipped art, which
# the race detector slows about a hundredfold (8 CPU seconds to 836: every worker
# also fights over the same coverage counters, once per pixel). The detector sees
# their -short tests, which drive the same goroutines over tiny sheets; the whole
# package then runs without it.
RACE_SHORT_ONLY = ("internal/pet",)
# How long output may keep arriving after a slice's process exits: a child the
# test left behind holds the pipe open for as long as it lives.
DRAIN_SECONDS = 5
# Grace after -test.timeout, for the binary to print its own goroutine dump.
KILL_GRACE_SECONDS = 30
DIAGNOSTIC_CHARS = 64 * 1024
RAM_DISK_BYTES = 16 << 30
RAM_DISK_MIN_MEMORY = 32 << 30
BUILD_FLAGS = ("-race", "-tags", "-covermode", "-coverpkg", "-cover", "-ldflags", "-gcflags", "-mod")
# What a slice honors beside them (-p and -v shape the run, not the binary).
RUN_FLAGS = ("-timeout", "-parallel", "-short", "-count", "-p", "-v")


@dataclass
class Weights:
    seconds: dict[str, float] = field(default_factory=dict)  # import path -> total
    defaults: dict[str, float] = field(default_factory=dict)  # heavy import path -> seconds of an unlisted test
    tests: dict[str, dict[str, float]] = field(default_factory=dict)  # heavy import path -> test -> seconds


@dataclass
class Slice:
    package: str
    tests: list[str]
    seconds: float


def load_weights(path: Path, tier: str) -> Weights:
    weights = Weights()
    if not path.is_file():
        return weights
    for package, entry in json.loads(path.read_text(encoding="utf-8"))["tiers"].get(tier, {}).items():
        weights.seconds[package] = entry["seconds"]
        if "tests" in entry:
            weights.defaults[package] = entry["default_seconds"]
            weights.tests[package] = entry["tests"]
    return weights


def cut(package: str, names: list[str], tests: dict[str, float], default: float, target: float = SLICE_SECONDS) -> list[Slice]:
    """Contiguous slices of about `target` seconds, each test in exactly one."""
    slices: list[Slice] = []
    for name in names:
        seconds = tests.get(name, default)
        last = slices[-1] if slices else None
        full = last is None or last.seconds + seconds > target or \
            len(test_split.run_pattern([*last.tests, name]).encode()) > test_split.MAX_RUN_BYTES
        if full:
            slices.append(Slice(package, [name], seconds))
        else:
            last.tests.append(name)
            last.seconds += seconds
    return slices


def assign(costs: list[float], slots: int) -> list[int]:
    """Slot for each item: longest first onto the least-loaded slot.

    Ties break on position, so every runner of a matrix computes the same plan.
    """
    load = [0.0] * slots
    chosen = [0] * len(costs)
    for index in sorted(range(len(costs)), key=lambda i: (-costs[i], i)):
        slot = min(range(slots), key=lambda s: (load[s], s))
        chosen[index] = slot
        load[slot] += costs[index]
    return chosen


def normalize_flags(flags: list[str]) -> list[str]:
    """`-p 8` and `-p=8` are the same to go; keep one spelling."""
    joined: list[str] = []
    for flag in flags:
        if flag.startswith("-") or not joined:
            joined.append(flag)
        else:
            joined[-1] += f"={flag}"
    return joined


# Standard library leaf packages compiled without race instrumentation. They are
# pure computation and internally safe, yet instrumented regexp alone was most of
# the secret scanner's test time (14.7s to 4.4s for one test). Only packages whose
# memory ox code cannot share by mistake belong here: bytes, bufio, strings and
# encoding/json stay instrumented because callers do race on their values.
RACE_EXEMPT = ("regexp", "regexp/syntax", "unicode", "unicode/utf8")
# A package compiled this way would call allocators specialized by size, which
# never tell the race detector that memory was reused: a later reader of it then
# "races" with a goroutine long gone (Go 1.27, cmd/compile/internal/ssagen
# sizeSpecializedMallocEnabled). The two settings are only sound together.
EXEMPT_EXPERIMENT = "nosizespecializedmalloc"


def race_settings(flags: list[str]) -> tuple[list[str], dict[str, str]]:
    """flags with the exemptions added to -race, and the go environment they need."""
    if "-race" not in flags:
        return flags, {}
    at = flags.index("-race") + 1
    exempt = [f"-gcflags={package}=-race=false" for package in RACE_EXEMPT]
    experiments = [e for e in (os.environ.get("GOEXPERIMENT"), EXEMPT_EXPERIMENT) if e]
    return [*flags[:at], *exempt, *flags[at:]], {"GOEXPERIMENT": ",".join(experiments)}


def split_flags(flags: list[str]) -> tuple[list[str], dict[str, str]]:
    """Separate what `go test -c` takes from what the compiled binary takes."""
    build, run = [], {}
    for flag in flags:
        name, _, value = flag.partition("=")
        if name in BUILD_FLAGS:
            build.append(flag)
        elif name not in RUN_FLAGS:  # light packages would honor it and heavy ones not
            raise SystemExit(f"test-pool: unsupported flag {flag}")
        else:
            run[name.lstrip("-")] = value or "true"
    return build, run


def parse_duration(text: str) -> float:
    """Seconds in a Go duration such as 1m30s, 500ms or 0."""
    units = {"h": 3600.0, "m": 60.0, "s": 1.0, "ms": 1e-3, "us": 1e-6, "µs": 1e-6, "ns": 1e-9}
    if not re.fullmatch(r"0|([\d.]+(ns|us|µs|ms|s|m|h))+", text):
        raise SystemExit(f"test-pool: bad duration {text}")
    return sum(float(number) * units[unit] for number, unit in re.findall(r"([\d.]+)(ns|us|µs|ms|s|m|h)", text))


class Events:
    """Serializes event lines from every producer onto one stream."""

    def __init__(self, out) -> None:
        self.out = out
        self.lock = threading.Lock()

    def write(self, lines: list[str]) -> None:
        with self.lock:
            self.out.writelines(lines)
            self.out.flush()

    def emit(self, **event) -> None:
        now = time.strftime("%Y-%m-%dT%H:%M:%S", time.gmtime()) + f".{time.time_ns() % 10**9:09d}Z"
        self.write([json.dumps({"Time": now, **event}) + "\n"])


class Package:
    """One heavy package's slices, reported as the single package they are."""

    def __init__(self, name: str, slices: int, events: Events) -> None:
        self.name, self.remaining, self.events = name, slices, events
        self.failed = False
        self.started: float | None = None
        self.lock = threading.Lock()

    def begin(self) -> None:
        with self.lock:
            if self.started is None:
                self.started = time.monotonic()
                self.events.emit(Action="start", Package=self.name)

    def finish(self, lines: list[str], failed: bool) -> None:
        self.events.write(lines)
        with self.lock:
            self.failed = self.failed or failed
            self.remaining -= 1
            if self.remaining:
                return
            elapsed = round(time.monotonic() - self.started, 3)
            word, action = ("FAIL", "fail") if self.failed else ("ok  ", "pass")
            self.events.emit(Action="output", Package=self.name, Output=f"{word}\t{self.name}\t{elapsed}s\n")
            self.events.emit(Action=action, Package=self.name, Elapsed=elapsed)


def collect(text: str, owed: list[str], exit_code: int) -> tuple[list[str], str]:
    """A slice's events minus its package verdict, and why it failed ("" if not).

    Each slice ends with its own package-level pass or fail; the package has one
    verdict, written by Package.finish.
    """
    lines, reported = [], set()
    for line in text.splitlines(keepends=True):
        try:
            event = json.loads(line)
        except json.JSONDecodeError:
            continue
        if "Test" not in event:
            if event.get("Action") != "output":
                continue
            if exit_code == 0 and event.get("Output", "").startswith(("PASS", "coverage:", "ok ")):
                continue
        elif "/" not in event["Test"] and event["Action"] in ("pass", "fail", "skip"):
            reported.add(event["Test"])
        lines.append(line)
    if exit_code:
        return lines, f"exit status {exit_code}"
    missing = [name for name in owed if name not in reported and not name.startswith("Example")]
    if missing:
        return lines, f"{len(missing)} of {len(owed)} tests never reported a result (first: {', '.join(missing[:5])})"
    return lines, ""


def unexplained(text: str) -> str:
    """The end of a failed slice's output when no test in it failed.

    A crash, or a race between tests that passed, is otherwise filed under a
    passing test, whose output gotestsum does not print.
    """
    output = []
    for line in text.splitlines():
        try:
            event = json.loads(line)
        except json.JSONDecodeError:
            output.append(line + "\n")  # the binary's own stderr
            continue
        if event.get("Action") == "fail" and "Test" in event:
            return ""
        if event.get("Action") == "output":
            output.append(event.get("Output", ""))
    return "".join(output)[-DIAGNOSTIC_CHARS:]


class Run:
    def __init__(self, args: argparse.Namespace) -> None:
        self.args = args
        self.go_flags, self.race_env = race_settings(args.go_flags)
        self.build_flags, self.run_flags = split_flags(self.go_flags)
        self.cover = args.coverprofile is not None
        self.events = Events(sys.stdout)
        self.work = Path(tempfile.mkdtemp(prefix="ox-pool-"))
        self.env = dict(os.environ)
        # A race-instrumented process sleeps a second before it exits, so a thread
        # still running can report. Ten milliseconds keeps the report and drops
        # most of a second from each of a few hundred processes.
        self.env.setdefault("GORACE", "atexit_sleep_ms=10")
        # Linking ox takes seconds and a few dozen processes need it; see
        # internal/testutil/gobuild.
        shared = self.work / "shared-bin"
        shared.mkdir()
        self.env["OX_TEST_SHARED_BIN_DIR"] = str(shared)
        self.children: set[subprocess.Popen] = set()
        self.children_lock = threading.Lock()
        self.stopping = False

    # -- processes ---------------------------------------------------------

    def spawn(self, command: list[str], env: dict[str, str] | None = None, **kwargs) -> subprocess.Popen:
        with self.children_lock:
            if self.stopping:
                raise SystemExit("test-pool: interrupted")
            child = subprocess.Popen(command, env=env or self.env, start_new_session=True, **{"stdin": subprocess.DEVNULL, **kwargs})
            self.children.add(child)
        return child

    def reap(self, child: subprocess.Popen) -> None:
        with self.children_lock:
            self.children.discard(child)

    def stop(self) -> None:
        with self.children_lock:
            self.stopping = True
            for child in self.children:
                with contextlib.suppress(ProcessLookupError, PermissionError):
                    os.killpg(child.pid, signal.SIGKILL)

    def go(self, *args: str) -> str:
        return subprocess.run([self.args.go, *args], env={**self.env, **self.race_env}, check=True, stdout=subprocess.PIPE, text=True).stdout

    # -- planning ----------------------------------------------------------

    def packages(self) -> dict[str, str]:
        """Import path -> directory, for every package in the tier that has tests.

        With coverage, packages without tests too: `go test` reports their
        statements as uncovered, and leaving them out would inflate the total.
        """
        code = ".GoFiles .CgoFiles " if self.cover else ""
        context = test_split.build_context(self.build_flags)
        listing = self.go("list", *context, "-f", '{{if or ' + code + '.TestGoFiles .XTestGoFiles}}{{.ImportPath}}\t{{.Dir}}{{end}}', *self.args.packages)
        return dict(line.split("\t") for line in listing.splitlines() if line)

    def compile(self, packages: list[str]) -> dict[str, Path]:
        """Link every heavy test binary, in as few `go test -c` calls as names allow."""
        binaries: dict[str, Path] = {}
        batches: list[dict[str, str]] = []
        for package in packages:  # -o DIR/ refuses two packages with one base name
            base = package.rsplit("/", 1)[-1]
            batch = next((b for b in batches if base not in b), None)
            if batch is None:
                batch = {}
                batches.append(batch)
            batch[base] = package
        for index, batch in enumerate(batches):
            directory = self.work / f"bin{index}"
            directory.mkdir()
            cover = ["-cover"] if self.cover else []
            # Debug info doubles link time; stack traces do not need it.
            self.go("test", "-c", "-ldflags=-w", *cover, *self.build_flags, "-o", f"{directory}{os.sep}", *batch.values())
            binaries.update({package: directory / f"{base}.test" for base, package in batch.items()})
        return binaries

    def plan(self, directories: dict[str, str], weights: Weights) -> tuple[list[Slice], list[str], dict[str, Path]]:
        heavy = [package for package in directories if package in weights.tests]
        light = [package for package in directories if package not in weights.tests]
        binaries = self.compile(heavy) if heavy else {}

        def names(package: str) -> list[str]:
            short = ["-test.short"] if "short" in self.run_flags else []
            listing = subprocess.run([binaries[package], *short, "-test.list", "."], cwd=directories[package], env=self.env,
                                     check=True, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, text=True).stdout
            return test_split.parse_list_output(listing)

        slices: list[Slice] = []
        target = max(SLICE_SECONDS, sum(weights.seconds[p] for p in heavy) / SLICES)
        with concurrent.futures.ThreadPoolExecutor() as pool:
            for package, found in zip(heavy, pool.map(names, heavy)):
                slices += cut(package, found, weights.tests[package], weights.defaults[package], target)
        if self.args.slot:
            index, count = (int(part) for part in self.args.slot.split("/"))
            if not 1 <= index <= count:
                raise SystemExit(f"test-pool: bad --slot {self.args.slot}; want I/N with 1 <= I <= N")
            costs = [s.seconds for s in slices] + [weights.seconds.get(p, DEFAULT_PACKAGE_SECONDS) for p in light]
            chosen = assign(costs, count)
            light = [p for p, slot in zip(light, chosen[len(slices):]) if slot == index - 1]
            slices = [s for s, slot in zip(slices, chosen) if slot == index - 1]
        return slices, light, binaries

    # -- running -----------------------------------------------------------

    def run_slice(self, number: int, piece: Slice, binary: Path, directory: str, package: Package, test2json: str) -> None:
        package.begin()
        # Its own path for the same file: a test that looks for leaked children of
        # its own executable must not find the package's other slices.
        own = self.work / f"slice-{number}" / binary.name
        own.parent.mkdir()
        os.link(binary, own)
        timeout = self.run_flags.get("timeout", "10m")
        command = [str(own), "-test.v=test2json", "-test.paniconexit0", f"-test.timeout={timeout}", f"-test.parallel={min(SLICE_PARALLEL, int(self.run_flags.get('parallel', SLICE_PARALLEL)))}",
                   # One argument, as `go test` passes it: cobra reads os.Args, and a
                   # separate pattern would reach the commands under test as an argument.
                   f"-test.run={test_split.run_pattern(piece.tests)}"]
        if "short" in self.run_flags:
            command.append("-test.short")
        if "count" in self.run_flags:
            command.append(f"-test.count={self.run_flags['count']}")
        if self.cover:
            command.append(f"-test.coverprofile={self.work / f'cover-{number}.out'}")
        output = self.work / f"slice-{number}.json"
        with output.open("wb") as sink:
            # test2json reads a pipe rather than starting the binary itself: it
            # ignores SIGINT, its child would inherit that, and a test that
            # interrupts ox would wait for an exit that never comes.
            converter = self.spawn([test2json, "-t", "-p", piece.package], stdin=subprocess.PIPE, stdout=sink, stderr=sink)
            # A shell leads the process group so that the test binary does not, as
            # under `go test`: a test of what ox does when it is not the leader
            # has to skip otherwise. The trailing exit keeps the shell from
            # replacing itself with the binary.
            child = self.spawn(["/bin/sh", "-c", '"$@"; exit $?', "sh", *command], cwd=directory, env={**self.env, "PWD": directory, "GOMAXPROCS": SLICE_GOMAXPROCS},
                               stdout=converter.stdin, stderr=converter.stdin)
            converter.stdin.close()
            limit = parse_duration(timeout)
            try:
                code = child.wait(limit + KILL_GRACE_SECONDS if limit else None)  # 0 is no limit
            except subprocess.TimeoutExpired:
                os.killpg(child.pid, signal.SIGKILL)
                code = child.wait()
            finally:
                # Whatever a test left running would outlive the run, and hold
                # the pipe test2json reads to its end.
                with contextlib.suppress(ProcessLookupError, PermissionError):
                    os.killpg(child.pid, signal.SIGKILL)
                self.reap(child)
            try:
                converter.wait(DRAIN_SECONDS)
            except subprocess.TimeoutExpired:
                os.killpg(converter.pid, signal.SIGKILL)
                converter.wait()
            finally:
                self.reap(converter)
        text = output.read_text(encoding="utf-8", errors="replace")
        lines, problem = collect(text, piece.tests, code)
        if problem:
            note = f"test-pool: slice {piece.tests[0]} .. {piece.tests[-1]}: {problem}\n" + unexplained(text)
            lines.append(json.dumps({"Action": "output", "Package": piece.package, "Output": note}) + "\n")
        package.finish(lines, bool(problem))

    def light_runs(self, packages: list[str]) -> list[tuple[list[str], list[str]]]:
        """(flags, packages) of each `go test` the unsliced packages need."""
        flags = [f for f in self.go_flags if not f.startswith("-p=")]
        if "-race" not in flags or "short" in self.run_flags:
            return [(flags, packages)] if packages else []
        art = [p for p in packages if p.endswith(RACE_SHORT_ONLY)]
        rest = [p for p in packages if p not in art]
        plain = [f for f in flags if f != "-race" and not f.endswith("=-race=false")]
        return [run for run in ((flags, rest), ([*flags, "-short"], art), (plain, art)) if run[1]]

    def run_light(self, number: int, flags: list[str], packages: list[str], parallelism: int) -> int:
        cover = [f"-coverprofile={self.work / f'cover-light-{number}.out'}"] if self.cover else []
        child = self.spawn([self.args.go, "test", "-json", *flags, f"-p={parallelism}", *cover, *packages],
                           env={**self.env, **self.race_env},
                           stdout=subprocess.PIPE, text=True, encoding="utf-8", errors="replace")
        for line in child.stdout:
            self.events.write([line])
        code = child.wait()
        self.reap(child)
        return abs(code)  # a signal is negative, and must not lose to a 0 in max()

    def run(self) -> int:
        cores = os.cpu_count() or 4
        started = time.monotonic()
        directories = self.packages()
        if not directories:
            raise SystemExit("test-pool: no packages with tests")
        slices, light, binaries = self.plan(directories, load_weights(self.args.weights, self.args.tier))
        if not slices and not light:
            raise SystemExit("test-pool: this slot has nothing to run")
        planned = time.monotonic() - started

        packages = {name: Package(name, sum(s.package == name for s in slices), self.events) for name in {s.package for s in slices}}
        # Built here: on CI runners `go tool -n test2json` printed a path in a
        # temporary go-build directory that was already gone.
        test2json = str(self.work / "test2json")
        if slices:
            self.go("build", "-o", test2json, "cmd/test2json")
        workers = self.args.workers or cores
        light_runs = self.light_runs(light)
        light_code = 0
        if self.args.workers:  # a limit on the whole run, so one kind of work at a time
            light_code = max((self.run_light(i, flags, chosen, workers) for i, (flags, chosen) in enumerate(light_runs)), default=0)
        with concurrent.futures.ThreadPoolExecutor(workers + (0 if self.args.workers else len(light_runs))) as pool:
            rest = [pool.submit(self.run_light, i, flags, chosen, max(2, cores // 2 if slices else cores))
                    for i, (flags, chosen) in enumerate(light_runs) if not self.args.workers]
            futures = [pool.submit(self.run_slice, i, s, binaries[s.package], directories[s.package], packages[s.package], test2json)
                       for i, s in sorted(enumerate(slices), key=lambda item: -item[1].seconds)]
            for future in concurrent.futures.as_completed(futures):
                future.result()
            light_code = max([light_code, *(run.result() for run in rest)])
        if self.cover:
            profiles = sorted(self.work.glob("cover-*.out"))
            expected = len(slices) + len(light_runs)
            failed = light_code or any(p.failed for p in packages.values())
            if len(profiles) != expected and not failed:
                raise SystemExit(f"test-pool: {len(profiles)} coverage profiles for {expected} processes")
            destination = Path(self.args.coverprofile)
            destination.parent.mkdir(parents=True, exist_ok=True)
            test_split.merge_cover(profiles, destination)
        # Opt-in: gotestsum reports anything on stderr as an error.
        if os.environ.get("OX_TEST_POOL_STATS") == "1":
            print(f"test-pool: {len(slices)} slices of {len(packages)} packages on {workers} workers, {len(light)} packages under go test; "
                  f"{planned:.1f}s to plan, {time.monotonic() - started:.1f}s total", file=sys.stderr)
        return 1 if light_code or any(p.failed for p in packages.values()) else 0


@contextlib.contextmanager
def ram_disk(env: dict[str, str]):
    """Point TMPDIR at a RAM disk for the run, on a Mac with memory to spare.

    macOS turns every fsync by git and by Go's File.Sync into a full drive flush
    of about 5 ms that the whole machine takes one at a time. The suite issues
    thousands. Any failure to set the disk up leaves the normal TMPDIR.
    OX_TEST_RAM_DISK=0 turns it off.
    """
    if platform.system() != "Darwin" or os.environ.get("OX_TEST_RAM_DISK") == "0" or \
            os.sysconf("SC_PHYS_PAGES") * os.sysconf("SC_PAGE_SIZE") < RAM_DISK_MIN_MEMORY:
        yield
        return
    device = mount = None
    quiet = {"stdout": subprocess.DEVNULL, "stderr": subprocess.DEVNULL}
    try:
        try:
            device = subprocess.run(["hdiutil", "attach", "-nomount", f"ram://{RAM_DISK_BYTES // 512}"],
                                    check=True, capture_output=True, text=True).stdout.split()[0]
            name = f"ox-test-{os.getpid()}"
            subprocess.run(["diskutil", "quiet", "eraseVolume", "APFS", name, device], check=True, **quiet)
            # A new volume is mounted ignoring file ownership, which ox's tests
            # check. Mount it again honoring it, open to this user.
            root = Path("/Volumes") / name
            # Spotlight would index every scratch repository.
            (root / ".metadata_never_index").touch()
            root.chmod(0o1777)
            volume = next(line.split()[0] for line in subprocess.run(["mount"], check=True, capture_output=True, text=True).stdout.splitlines()
                          if f" on {root} " in line)
            subprocess.run(["diskutil", "quiet", "unmount", volume], check=True, **quiet)
            mount = Path(tempfile.mkdtemp(prefix="ox-ram-", dir="/tmp"))  # short: tests put unix sockets under it
            subprocess.run(["mount", "-t", "apfs", "-o", "nobrowse,owners", volume, str(mount)], check=True, **quiet)
            temp = mount / "t"
            temp.mkdir()
            env["TMPDIR"] = str(temp)
        except (OSError, subprocess.CalledProcessError, IndexError, StopIteration) as error:
            print(f"test-pool: no RAM disk ({error}); using {tempfile.gettempdir()}", file=sys.stderr)
        yield
    finally:
        if device:
            subprocess.run(["hdiutil", "detach", "-force", device], check=False, **quiet)
        if mount:
            with contextlib.suppress(OSError):
                mount.rmdir()  # rmdir, never rmtree: a failed detach leaves the disk here


def run(args: argparse.Namespace) -> int:
    runner = Run(args)

    def interrupted(signum, _frame):
        runner.stop()
        raise SystemExit(128 + signum)

    for signum in (signal.SIGINT, signal.SIGTERM):
        signal.signal(signum, interrupted)
    try:
        with ram_disk(runner.env):
            return runner.run()
    finally:
        runner.stop()
        shutil.rmtree(runner.work, ignore_errors=True)


def slot_part(directory: Path, slot: int) -> Path:
    return directory / f"coverage-{slot}.out"


def merge_slots(args: argparse.Namespace) -> int:
    """Merge one coverage part per slot, refusing if a slot is missing or recorded nothing."""
    expected = {slot: slot_part(args.parts, slot) for slot in range(1, args.slots + 1)}
    missing = [slot for slot, path in expected.items() if not path.is_file()]
    extra = sorted(path.name for path in args.parts.glob("coverage-*.out") if path not in expected.values())
    if missing or extra:
        print(f"test-pool: coverage parts missing for slots {missing}, unexpected {extra}", file=sys.stderr)
        return 1
    empty = [slot for slot, path in expected.items()
             if not any(line and not line.startswith("mode:") for line in path.read_text(encoding="utf-8").splitlines())]
    if empty:
        print(f"test-pool: coverage parts with no coverage blocks: slots {empty}", file=sys.stderr)
        return 1
    test_split.merge_cover(list(expected.values()), args.out)
    return 0


def update_weights(args: argparse.Namespace) -> int:
    """Rewrite one tier's weights from timing events (gotestsum --jsonfile-timing-events)."""
    tests: dict[str, dict[str, float]] = {}
    for path in args.timings:
        for _, event in test_split._test_event_records(Path(path)):
            test = event.get("Test", "")
            if test and "/" not in test and event.get("Action") in ("pass", "fail", "skip"):
                found = tests.setdefault(event["Package"], {})
                found[test] = max(found.get(test, 0.0), float(event.get("Elapsed", 0)))
    tier = {}
    for package, seconds in sorted(tests.items()):
        total = sum(seconds.values())
        entry: dict = {"seconds": round(total, 1)}
        if total >= HEAVY_PACKAGE_SECONDS and not package.endswith(RACE_SHORT_ONLY):
            listed = {name: round(value, 1) for name, value in seconds.items() if value >= test_split.WEIGHT_FLOOR_SECONDS}
            rest = [value for name, value in seconds.items() if name not in listed]
            entry["default_seconds"] = round(sum(rest) / len(rest), 4) if rest else DEFAULT_TEST_SECONDS
            entry["tests"] = dict(sorted(listed.items(), key=lambda item: (-item[1], item[0])))
        tier[package] = entry
    payload = json.loads(args.output.read_text(encoding="utf-8")) if args.output.is_file() else {"version": 1, "tiers": {}}
    payload["tiers"][args.tier] = tier
    args.output.write_text(json.dumps(payload, indent=1, sort_keys=False) + "\n", encoding="utf-8")
    return 0


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    sub = parser.add_subparsers(dest="command", required=True)
    run_parser = sub.add_parser("run", help="run a tier, or one slot of it")
    run_parser.add_argument("--tier", required=True, help="which weights to plan with")
    run_parser.add_argument("--slot", metavar="I/N", help="run the I-th of N equal parts")
    run_parser.add_argument("--go", default="go")
    run_parser.add_argument("--weights", type=Path, default=DEFAULT_WEIGHTS)
    run_parser.add_argument("--workers", type=int, default=int(os.environ.get("OX_TEST_WORKERS", "0")), help="processes at once (default: one per core)")
    run_parser.add_argument("--coverprofile")
    run_parser.add_argument("--packages", nargs="+", default=["./..."])
    run_parser.add_argument("go_flags", nargs=argparse.REMAINDER, help="-- then go test flags")
    weights_parser = sub.add_parser("update-weights", help="rebuild a tier's weights from timing events")
    weights_parser.add_argument("--tier", required=True)
    weights_parser.add_argument("--timings", action="append", required=True)
    weights_parser.add_argument("--output", type=Path, default=DEFAULT_WEIGHTS)
    merge_parser = sub.add_parser("merge-slots", help="merge coverage-<slot>.out parts, one per slot")
    merge_parser.add_argument("--slots", type=int, required=True)
    merge_parser.add_argument("--parts", type=Path, required=True, help="directory holding coverage-<slot>.out")
    merge_parser.add_argument("--out", type=Path, required=True)
    go_parser = sub.add_parser("go", help="run a go command with the settings `run` compiles with, to warm its build cache")
    go_parser.add_argument("go_flags", nargs=argparse.REMAINDER, help="-- then the go command's arguments")
    args = parser.parse_args()
    if args.command == "update-weights":
        return update_weights(args)
    if args.command == "merge-slots":
        return merge_slots(args)
    if args.go_flags[:1] == ["--"]:
        args.go_flags = args.go_flags[1:]
    if args.command == "go":
        flags, env = race_settings(args.go_flags)
        return subprocess.run(["go", *flags], env={**os.environ, **env}).returncode
    args.go_flags = normalize_flags(args.go_flags)
    return run(args)


if __name__ == "__main__":
    raise SystemExit(main())
