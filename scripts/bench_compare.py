#!/usr/bin/env python3
"""Compare ox's benchmarks between a release and this checkout.

The checkout is the head side. The base side is a release tag (by default the
latest v* tag before HEAD), exported with git archive. Both sides are built
as releases are, and their benchmarks run alternately on this machine, so
load that comes and goes lands on both sides alike. benchstat decides which
differences are real; a real difference counts as a regression only when it
also crosses a threshold: 15% for time, 10% for memory and size.

Each package's benchmarks run from that side's own test files, except
tests/bench: it is built once from the head checkout and runs against each
side's ox binary, so a benchmark added there has a baseline at once.

Exit status: 0 no regression, 1 a regression, 2 the comparison is incomplete
(a build failed, a head benchmark failed, or benchstat failed).

docs/guides/benchmarks.md explains the suite and how to read the report.
"""

from __future__ import annotations

import argparse
import csv
import io
import json
import math
import os
import platform
import re
import shutil
import subprocess
import sys
import tempfile
import time
from dataclasses import asdict, dataclass, field
from pathlib import Path

BENCHSTAT = "golang.org/x/perf/cmd/benchstat@v0.0.0-20261117185222-4febdb082b2c"
BINARY_PACKAGE = "./tests/bench"
# As .config/goreleaser.yml builds releases: stripped, no cgo.
RELEASE_FLAGS = ["-trimpath", "-ldflags=-s -w"]
RUN_TIMEOUT = "30m"
# Everything a run writes to --out; cleared first, so an earlier run's report
# never stands in for one that failed.
ARTIFACTS = ("base.txt", "head.txt", "benchstat.txt", "report.md", "summary.json")


class SetupError(Exception):
    """The comparison could not start."""


@dataclass
class Row:
    """One benchstat comparison: a benchmark's metric on both sides."""

    pkg: str
    name: str
    unit: str
    base: float | None
    head: float | None
    delta: str  # benchstat's "vs base": "+12.30%", or "~" when not significant
    p: str
    change_pct: float | None = None  # delta as a number, once classified


@dataclass
class Findings:
    regressions: list[Row] = field(default_factory=list)
    improvements: list[Row] = field(default_factory=list)
    other: list[Row] = field(default_factory=list)  # significant, below threshold or not judged
    new: list[str] = field(default_factory=list)  # benchmarks with no base result
    unmeasured: list[str] = field(default_factory=list)  # no base result because the base run failed
    missing: list[str] = field(default_factory=list)  # benchmarks with no head result


def unit_kind(unit: str) -> str:
    """time, bytes, or other."""
    if unit.startswith(("sec/", "ns/")):
        return "time"
    if unit == "B/op" or unit.endswith("-B"):
        return "bytes"
    return "other"


def parse_number(value: str) -> float | None:
    try:
        return float(value)
    except ValueError:
        return None


def parse_benchstat_csv(text: str, base_label: str, head_label: str) -> list[Row]:
    """Rows of `benchstat -format csv base=... head=...`, one per benchmark and unit.

    Columns are found by their labels: a table drops the column of a side
    with no results for that package, as for a package new since the base."""
    rows: list[Row] = []
    pkg, unit = "", ""
    columns: dict[str, int] = {}
    delta_at = p_at = -1
    for line in csv.reader(io.StringIO(text)):
        if not line:
            unit, columns = "", {}
            continue
        first = line[0]
        if len(line) == 1:
            key, _, value = first.partition(":")
            if key == "pkg":
                pkg = value.strip()
            continue
        if first == "":
            if "CI" in line:  # ,sec/op,CI,sec/op,CI,vs base,P
                unit = line[1]
                delta_at = line.index("vs base") if "vs base" in line else -1
                p_at = line.index("P") if "P" in line else -1
            else:  # ,<base label>,,<head label>,,,
                columns = {label: i for i, label in enumerate(line) if label}
            continue
        if first == "geomean" or not unit:
            continue

        def at(i: int) -> str:
            return line[i] if 0 <= i < len(line) else ""

        rows.append(Row(pkg, first, unit, parse_number(at(columns.get(base_label, -1))),
                        parse_number(at(columns.get(head_label, -1))), at(delta_at), at(p_at)))
    return rows


def classify(rows: list[Row], time_threshold: float, bytes_threshold: float,
             base_failed: frozenset[str] = frozenset()) -> Findings:
    """Sort rows into findings. base_failed holds the packages whose base run
    failed: their benchmarks with no base result were not compared, not new."""
    found = Findings()
    new, unmeasured, missing = set(), set(), set()
    for row in rows:
        label = f"{short_pkg(row.pkg)} {row.name}"
        if row.base is None and row.head is not None:
            (unmeasured if short_pkg(row.pkg) in base_failed else new).add(label)
            continue
        if row.head is None and row.base is not None:
            missing.add(label)
            continue
        # Throughput (B/s) moves with time, so it is not judged twice.
        if row.delta in ("", "~") or row.unit == "B/s":
            continue
        row.change_pct = pct = parse_number(row.delta.rstrip("%"))
        limit = {"time": time_threshold, "bytes": bytes_threshold}.get(unit_kind(row.unit))
        if pct is None or limit is None:
            found.other.append(row)
        elif pct >= limit:
            found.regressions.append(row)
        elif pct <= -limit:
            found.improvements.append(row)
        else:
            found.other.append(row)
    found.new, found.unmeasured, found.missing = sorted(new), sorted(unmeasured), sorted(missing)
    return found


def summary_row(row: Row) -> dict:
    """A row for summary.json. A change from zero is +Inf%, which JSON has no
    number for; it is written as null and stays a regression."""
    return {k: None if isinstance(v, float) and not math.isfinite(v) else v for k, v in asdict(row).items()}


def short_pkg(pkg: str) -> str:
    return pkg.removeprefix("github.com/sageox/ox/")


def human(value: float | None, unit: str) -> str:
    if value is None:
        return ""
    kind = unit_kind(unit)
    if kind == "time":
        for scale, suffix in ((1, "s"), (1e-3, "ms"), (1e-6, "µs")):
            if value >= scale:
                return f"{value / scale:.3g} {suffix}"
        return f"{value / 1e-9:.3g} ns"
    if kind == "bytes":
        for scale, suffix in ((1 << 30, "GiB"), (1 << 20, "MiB"), (1 << 10, "KiB")):
            if value >= scale:
                return f"{value / scale:.3g} {suffix}"
        return f"{value:.0f} B"
    return f"{value:.4g}"


def status_of(findings: Findings, errors: list[str]) -> str:
    if errors:
        return "error"
    if findings.regressions:
        return "regression"
    return "ok"


EXIT_CODES = {"ok": 0, "regression": 1, "error": 2}


def finding_table(findings: list[Row], base_label: str, head_label: str) -> list[str]:
    lines = [f"| Benchmark | Metric | {base_label} | {head_label} | Change | Significance |", "|---|---|---|---|---|---|"]
    for f in sorted(findings, key=lambda f: -abs(f.change_pct or 0)):
        change = f"{f.change_pct:+.1f}%" if f.change_pct is not None else "?"
        lines.append(f"| {short_pkg(f.pkg)} `{f.name}` | {f.unit} | {human(f.base, f.unit)} | {human(f.head, f.unit)} | {change} | {f.p} |")
    return lines


def render_report(summary: dict, findings: Findings, errors: list[str], warnings: list[str], benchstat_text: str) -> str:
    base, head = summary["base"]["label"], summary["head"]["label"]
    headline = {
        "ok": "No regressions.",
        "regression": f"{len(findings.regressions)} regression(s).",
        "error": "The comparison is incomplete; see Errors.",
    }[summary["status"]]
    t = summary["thresholds"]
    lines = [
        f"# ox benchmarks: {head} vs {base}",
        "",
        f"**{headline}** A change counts when benchstat finds it significant (p < 0.05, "
        f"{summary['count']} runs a side) and it is at least {t['time_pct']:g}% in time or "
        f"{t['bytes_pct']:g}% in memory or size.",
        "",
        f"- **Head:** {head} ({summary['head']['sha']}{', uncommitted changes' if summary['head']['dirty'] else ''})",
        f"- **Base:** {base} ({summary['base']['sha']})",
        f"- **Machine:** {summary['machine']}",
        f"- **Took:** {summary['duration_minutes']:.0f} min",
    ]
    if errors:
        lines += ["", "## Errors", ""] + [f"- {e}" for e in errors]
    if findings.regressions:
        lines += ["", "## Regressions", ""] + finding_table(findings.regressions, base, head)
    if findings.improvements:
        lines += ["", "## Improvements", ""] + finding_table(findings.improvements, base, head)
    if warnings:
        lines += ["", "## Warnings", ""] + [f"- {w}" for w in warnings]
    if findings.unmeasured:
        lines += ["", f"## Failed on {base}, not compared", "", "Their run on the base failed (see Warnings); a benchmark that needs something newer than the base fails there until the next release."]
        lines += [""] + [f"- {u}" for u in findings.unmeasured]
    if findings.new:
        lines += ["", f"## New since {base} (no baseline yet)", ""] + [f"- {n}" for n in findings.new]
    if findings.missing:
        lines += ["", f"## In {base} but not measured on head", ""] + [f"- {m}" for m in findings.missing]
    if findings.other:
        lines += ["", "## Smaller significant changes", "", "Below the thresholds, or in a metric that is not judged (allocs/op)."]
        lines += [""] + finding_table(findings.other, base, head)
    lines += ["", "<details><summary>Full benchstat output</summary>", "", "```", benchstat_text.rstrip(), "```", "", "</details>", ""]
    return "\n".join(lines)


# --- running -----------------------------------------------------------------


def git(repo: Path, *args: str) -> str:
    return subprocess.run(["git", *args], cwd=repo, check=True, capture_output=True, text=True).stdout.strip()


def latest_release(repo: Path) -> str:
    """The newest v* tag before HEAD: the previous release when HEAD is itself one."""
    try:
        return git(repo, "describe", "--tags", "--abbrev=0", "--match", "v[0-9]*", "HEAD^")
    except subprocess.CalledProcessError as e:
        raise SetupError(f"no v* release tag before HEAD to compare with (fetch tags: git fetch --tags): {e.stderr.strip()}")


def export_tree(repo: Path, rev: str, dest: Path) -> None:
    dest.mkdir(parents=True)
    archive = subprocess.Popen(["git", "archive", rev], cwd=repo, stdout=subprocess.PIPE)
    untar = subprocess.run(["tar", "-x", "-C", str(dest)], stdin=archive.stdout, check=False)
    archive.stdout.close()
    if archive.wait() != 0 or untar.returncode != 0:
        raise SetupError(f"could not export {rev} with git archive")


def setup_failed(out: Path, message: str) -> int:
    """Report a comparison that could not start the way finish reports one."""
    print(f"error: {message}", file=sys.stderr)
    (out / "summary.json").write_text(json.dumps({"status": "error", "errors": [message], "out": str(out)}, indent=2) + "\n")
    (out / "report.md").write_text(f"# ox benchmarks: the comparison did not start\n\n**The comparison is incomplete; see Errors.**\n\n## Errors\n\n- {message}\n")
    return EXIT_CODES["error"]


def slug(pkg: str) -> str:
    return pkg.strip("./").replace("/", "_") or "root"


def run_env(work: Path) -> dict[str, str]:
    """The environment benchmarks run in: their own HOME, no daemon, nothing sent out.

    tests/bench gives every ox command a sandbox of its own; this guards the
    package benchmarks, which run ox code in-process."""
    home = work / "home"
    env = dict(os.environ)
    env.update({
        "HOME": str(home),
        "TMPDIR": str(work / "tmp"),
        "XDG_CONFIG_HOME": str(home / ".config"),
        "XDG_DATA_HOME": str(home / ".local" / "share"),
        "XDG_CACHE_HOME": str(home / ".cache"),
        "XDG_STATE_HOME": str(home / ".local" / "state"),
        "XDG_RUNTIME_DIR": str(work / "run"),
        "OX_NO_DAEMON": "1",
        "SAGEOX_DAEMON": "false",
        "SAGEOX_ENDPOINT": "http://127.0.0.1:9",
        "DO_NOT_TRACK": "1",
        "SAGEOX_TELEMETRY": "false",
        "GIT_CONFIG_NOSYSTEM": "1",
        "GIT_AUTHOR_NAME": "Bench", "GIT_AUTHOR_EMAIL": "bench@example.com",
        "GIT_COMMITTER_NAME": "Bench", "GIT_COMMITTER_EMAIL": "bench@example.com",
    })
    for d in ("home", "tmp", "run"):
        (work / d).mkdir(parents=True, exist_ok=True)
    return env


@dataclass
class Side:
    name: str  # base or head
    label: str
    sha: str
    src: Path
    bin: Path
    tests: dict[str, Path] = field(default_factory=dict)  # package -> test binary


def build(side: Side, packages: list[str], adapters: list[str], head_src: Path, errors: list[str]) -> None:
    """Build the side's ox, its bundled adapters, and the package test binaries.

    ox finds an agent's adapter beside its own binary, as installs ship them."""
    env = dict(os.environ, CGO_ENABLED="0")
    side.bin.mkdir(parents=True)
    for name in ["ox", *adapters]:
        if not (side.src / "cmd" / name).is_dir():
            if name == "ox":
                errors.append(f"{side.label}: no cmd/ox to build")
            continue  # an adapter newer than this side
        r = subprocess.run(["go", "build", *RELEASE_FLAGS, "-o", str(side.bin / name), f"./cmd/{name}"],
                           cwd=side.src, env=env, capture_output=True, text=True, check=False)
        if r.returncode != 0:
            errors.append(f"{side.label}: go build ./cmd/{name} failed: {tail(r.stderr)}")
    for pkg in packages:
        src = head_src if pkg == BINARY_PACKAGE else side.src
        if pkg == BINARY_PACKAGE and side.name == "base":
            continue  # the head's tests/bench measures both sides' binaries
        if not (src / pkg).is_dir():
            continue  # not in this side yet: its benchmarks appear as new
        out = side.bin / f"{slug(pkg)}.test"
        r = subprocess.run(["go", "test", "-c", "-o", str(out), pkg], cwd=src, env=env, capture_output=True, text=True, check=False)
        if r.returncode != 0:
            errors.append(f"{side.label}: go test -c {pkg} failed: {tail(r.stderr)}")
        elif out.exists():
            side.tests[pkg] = out


def tail(text: str, lines: int = 15) -> str:
    return "\n    ".join(text.strip().splitlines()[-lines:])


def run_package(side: Side, pkg: str, head: Side, args: argparse.Namespace, env: dict[str, str], out: Path,
                failures: dict[tuple[str, str], str], round_no: int) -> None:
    """Run one side's benchmarks of one package once, appending to <side>.txt."""
    flags = ["-test.run=^$", f"-test.bench={args.bench}", "-test.count=1", f"-test.timeout={RUN_TIMEOUT}"]
    if args.benchtime:
        flags.append(f"-test.benchtime={args.benchtime}")
    cwd = (head.src if pkg == BINARY_PACKAGE else side.src) / pkg
    run_env = dict(env)
    if pkg == BINARY_PACKAGE:
        # tests/bench measures this side's ox, with its adapters beside it.
        # Its allocations are the harness's, the same on both sides.
        run_env["OX_TEST_OX_BINARY"] = str(side.bin / "ox")
    else:
        flags.append("-test.benchmem")
    started = time.monotonic()
    r = subprocess.run([str(side.tests[pkg]), *flags], cwd=cwd, env=run_env, capture_output=True, text=True, check=False)
    took = time.monotonic() - started
    with (out / f"{side.name}.txt").open("a") as f:
        f.write(r.stdout)
    state = "ok" if r.returncode == 0 else "FAILED"
    print(f"  round {round_no}/{args.count}  {side.name:4}  {pkg:28}  {took:6.1f}s  {state}", flush=True)
    if r.returncode != 0 and (side.name, pkg) not in failures:
        failures[(side.name, pkg)] = tail(r.stdout + r.stderr, 25)


def benchstat(*inputs: str, fmt: str = "text") -> str:
    """Run the pinned benchstat; `go run pkg@version` ignores the current module."""
    r = subprocess.run(["go", "run", BENCHSTAT, "-format", fmt, *inputs],
                       env=dict(os.environ, GOFLAGS=""), capture_output=True, text=True, check=False)
    if r.returncode != 0:
        raise RuntimeError(f"benchstat failed: {tail(r.stderr)}")
    return r.stdout


def machine(bench_file: Path) -> str:
    cpu = ""
    if bench_file.exists():
        m = re.search(r"^cpu: (.+)$", bench_file.read_text(), re.MULTILINE)
        cpu = m.group(1).strip() if m else ""
    go_version = subprocess.run(["go", "version"], capture_output=True, text=True).stdout.strip()
    return f"{platform.system().lower()}/{platform.machine()}, {os.cpu_count()} CPUs{', ' + cpu if cpu else ''}; {go_version}"


def main(argv: list[str] | None = None) -> int:
    p = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    p.add_argument("--packages", required=True, help="space-separated ./package paths (Makefile BENCH_PACKAGES)")
    p.add_argument("--adapters", default="", help="space-separated adapter commands to build beside ox (Makefile ADAPTERS)")
    p.add_argument("--base", help="rev to compare with (default: the latest v* tag before HEAD)")
    p.add_argument("--head-only", action="store_true", help="measure this checkout alone; no comparison")
    p.add_argument("--count", type=int, default=6, help="runs of each package a side (benchstat wants 6+)")
    p.add_argument("--bench", default=".", help="-bench regexp for the runs")
    p.add_argument("--benchtime", default="", help="-benchtime for the runs (default: go test's 1s)")
    p.add_argument("--out", help="directory for the report and raw results (default: a new temp dir)")
    p.add_argument("--time-threshold", type=float, default=15.0, help="percent slower that counts")
    p.add_argument("--bytes-threshold", type=float, default=10.0, help="percent more memory or size that counts")
    p.add_argument("--keep-work", action="store_true", help="keep the exported tree and builds")
    args = p.parse_args(argv)

    out = Path(args.out) if args.out else Path(tempfile.mkdtemp(prefix="ox-bench-results-"))
    out.mkdir(parents=True, exist_ok=True)
    for name in ARTIFACTS:
        (out / name).unlink(missing_ok=True)
    work = Path(tempfile.mkdtemp(prefix="ox-bench-work-"))
    started = time.monotonic()
    try:
        packages = args.packages.split()
        if not packages or any(not pkg.startswith("./") for pkg in packages):
            raise SetupError("--packages takes ./package paths")
        if not args.head_only and args.count < 4:
            # benchstat needs 4 runs a side to call any difference significant;
            # fewer would always report no regression.
            raise SetupError("--count must be at least 4 to compare (6 is the default)")
        try:
            repo = Path(git(Path.cwd(), "rev-parse", "--show-toplevel"))
        except subprocess.CalledProcessError:
            raise SetupError("run from inside an ox checkout")
        return compare(args, packages, repo, out, work, started)
    except SetupError as e:
        return setup_failed(out, str(e))
    finally:
        if args.keep_work:
            print(f"work kept in {work}")
        else:
            shutil.rmtree(work, ignore_errors=True)


def compare(args: argparse.Namespace, packages: list[str], repo: Path, out: Path, work: Path, started: float) -> int:
    head_sha = git(repo, "rev-parse", "HEAD")
    dirty = bool(git(repo, "status", "--porcelain", "--untracked-files=no"))
    head = Side("head", head_sha[:10] + ("-dirty" if dirty else ""), head_sha, repo, work / "head")
    sides = [head]
    base = None
    if not args.head_only:
        base_ref = args.base or latest_release(repo)
        try:
            base_sha = git(repo, "rev-parse", f"{base_ref}^{{commit}}")
        except subprocess.CalledProcessError:
            raise SetupError(f"unknown base revision {base_ref!r}")
        label = base_ref if re.fullmatch(r"[\w.-]+", base_ref) else base_sha[:10]
        if label == head.label:  # benchstat would read two inputs with one label as one
            label += "-base"
        base = Side("base", label, base_sha, work / "base-src", work / "base")
        print(f"exporting {base_ref} ({base_sha[:10]})", flush=True)
        export_tree(repo, base_sha, base.src)
        sides.insert(0, base)

    errors: list[str] = []
    warnings: list[str] = []
    for side in sides:
        print(f"building {side.label}", flush=True)
        build(side, packages, args.adapters.split(), repo, errors)
    if base is not None and BINARY_PACKAGE in head.tests:
        base.tests[BINARY_PACKAGE] = head.tests[BINARY_PACKAGE]
    if any(not (side.bin / "ox").exists() for side in sides):
        return finish(args, out, base, head, Findings(), errors, warnings, "", started)

    env = run_env(work)
    failures: dict[tuple[str, str], str] = {}
    packages_run = sorted(set().union(*(side.tests for side in sides)))
    for n in range(1, args.count + 1):
        # Each package runs on both sides back to back, so a burst of load on
        # the machine falls on both; which side goes first alternates.
        order = sides if n % 2 else list(reversed(sides))
        for pkg in packages_run:
            for side in order:
                if pkg in side.tests:
                    run_package(side, pkg, head, args, env, out, failures, n)
    for (side_name, pkg), log in sorted(failures.items()):
        message = f"{side_name} {pkg} failed:\n    {log}"
        (errors if side_name == "head" else warnings).append(message)
    for side in sides:
        results = out / f"{side.name}.txt"
        if not results.exists() or "\nBenchmark" not in "\n" + results.read_text():
            # nothing measured reads as nothing regressed
            errors.append(f"{side.label}: no benchmark results (does --bench {args.bench!r} match any?)")

    try:
        if base is None:
            text = benchstat(f"{head.label}={out / 'head.txt'}")
            findings = Findings()
        else:
            inputs = (f"{base.label}={out / 'base.txt'}", f"{head.label}={out / 'head.txt'}")
            text = benchstat(*inputs)
            rows = parse_benchstat_csv(benchstat(*inputs, fmt="csv"), base.label, head.label)
            base_failed = frozenset(pkg.removeprefix("./") for side_name, pkg in failures if side_name == "base")
            findings = classify(rows, args.time_threshold, args.bytes_threshold, base_failed)
    except RuntimeError as e:
        errors.append(str(e))
        text, findings = "", Findings()
    (out / "benchstat.txt").write_text(text)
    return finish(args, out, base, head, findings, errors, warnings, text, started)


def finish(args: argparse.Namespace, out: Path, base: Side | None, head: Side, findings: Findings,
           errors: list[str], warnings: list[str], benchstat_text: str, started: float) -> int:
    status = status_of(findings, errors)
    summary = {
        "status": status,
        "head": {"label": head.label, "sha": head.sha, "dirty": head.label.endswith("-dirty")},
        "base": {"label": base.label, "sha": base.sha} if base else None,
        "count": args.count,
        "thresholds": {"time_pct": args.time_threshold, "bytes_pct": args.bytes_threshold},
        "machine": machine(out / "head.txt"),
        "duration_minutes": (time.monotonic() - started) / 60,
        "regressions": [summary_row(r) for r in findings.regressions],
        "improvements": [summary_row(r) for r in findings.improvements],
        "new": findings.new,
        "unmeasured": findings.unmeasured,
        "missing": findings.missing,
        "errors": errors,
        "warnings": warnings,
        "out": str(out),
    }
    (out / "summary.json").write_text(json.dumps(summary, indent=2) + "\n")
    if base is None:
        print(benchstat_text)
        for e in errors:
            print(f"error: {e}", file=sys.stderr)
        print(f"results: {out}")
        return EXIT_CODES["error" if errors else "ok"]
    report = render_report(summary, findings, errors, warnings, benchstat_text)
    (out / "report.md").write_text(report)
    print(f"\n{status}: {len(findings.regressions)} regression(s), {len(findings.improvements)} improvement(s), "
          f"{len(errors)} error(s) — {head.label} vs {base.label}")
    print(f"report: {out / 'report.md'}")
    return EXIT_CODES[status]


if __name__ == "__main__":
    sys.exit(main())
