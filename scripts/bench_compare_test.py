import argparse
import contextlib
import io
import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import bench_compare

# Real `benchstat -format csv v0.27.2=base.txt 38ea518dc2=head.txt` output for
# synthetic results with six runs a side: RedactText 40% slower and 29% more
# B/op, ContainsSecrets twice as fast, Scan 5% slower, Old only in the base,
# CodeIndex with 24% more peak memory, a 13% smaller binary, and a symbols
# package only the head has, which benchstat prints as a one-column table.
FIXTURE = """goos: linux
goarch: amd64
pkg: github.com/sageox/ox/internal/codedb/symbols
cpu: AMD EPYC 9B14
,38ea518dc2,
,sec/op,CI
Extract_LargeFile/go/functions=4000-8,0.07310999600000001,1%
geomean,0.07310999600000001,

,38ea518dc2,
,B/op,CI
Extract_LargeFile/go/functions=4000-8,2.8329448e+07,0%
geomean,2.8329447999999955e+07,

,38ea518dc2,
,allocs/op,CI
Extract_LargeFile/go/functions=4000-8,124679,0%
geomean,124678.99999999999,

pkg: github.com/sageox/ox/internal/secretguard
,v0.27.2,,38ea518dc2,,,
,sec/op,CI,sec/op,CI,vs base,P
RedactText/bytes=8192-8,0.0010012655,1%,0.0013981825000000002,1%,+39.64%,p=0.002 n=6
ContainsSecrets-8,0.0019900605,1%,0.000995526,1%,-49.98%,p=0.002 n=6
Scan-8,0.000998714,0%,0.0010500795,0%,+5.14%,p=0.002 n=6
Old-8,0.000500317,1%
geomean,0.0009989079794772149,,0.0011348702630775173,,-9.77%,

,v0.27.2,,38ea518dc2,,,
,B/s,CI,B/s,CI,vs base,P
RedactText/bytes=8192-8,8.194999999999999e+06,1%,5.855e+06,1%,-28.55%,p=0.002 n=6
geomean,8.195000000000001e+06,,5.854999999999998e+06,,-28.55%,

,v0.27.2,,38ea518dc2,,,
,B/op,CI,B/op,CI,vs base,P
RedactText/bytes=8192-8,4019,1%,5188.5,1%,+29.10%,p=0.002 n=6
ContainsSecrets-8,999.5,1%,1000,1%,~,p=0.909 n=6
Scan-8,100,0%,100,0%,~,p=1.000 n=6
Old-8,10,0%
geomean,251.75331688959713,,803.5519148700541,,+8.90%,

,v0.27.2,,38ea518dc2,,,
,allocs/op,CI,allocs/op,CI,vs base,P
RedactText/bytes=8192-8,18,0%,30,0%,+66.67%,p=0.002 n=6
ContainsSecrets-8,5,0%,5,0%,~,p=1.000 n=6
Scan-8,2,0%,2,0%,~,p=1.000 n=6
Old-8,1,0%
geomean,3.6628415014847064,,6.694329500821694,,+18.56%,

pkg: github.com/sageox/ox/tests/bench
,v0.27.2,,38ea518dc2,,,
,sec/op,CI,sec/op,CI,vs base,P
CodeIndex-8,6.990015219,1%,7.063504976500001,1%,+1.05%,p=0.026 n=6
geomean,6.990015219,,7.063504976500001,,+1.05%,

,v0.27.2,,38ea518dc2,,,
,peak-RSS-B,CI,peak-RSS-B,CI,vs base,P
CodeIndex-8,4.60100477e+08,1%,5.700621915e+08,1%,+23.90%,p=0.002 n=6
geomean,4.601004769999997e+08,,5.700621915000002e+08,,+23.90%,

,v0.27.2,,38ea518dc2,,,
,index-B,CI,index-B,CI,vs base,P
CodeIndex-8,6.8e+07,0%,6.8e+07,0%,~,p=1.000 n=6
geomean,6.799999999999993e+07,,6.799999999999993e+07,,+0.00%,

,v0.27.2,,38ea518dc2,,,
,binary-B,CI,binary-B,CI,vs base,P
BinarySize-8,1.1538586e+08,0%,1.00143506e+08,0%,-13.21%,p=0.002 n=6
geomean,1.1538585999999997e+08,,1.0014350599999988e+08,,-13.21%,
"""


def names(findings):
    return sorted(f"{f.name} {f.unit}" for f in findings)


class ParseTest(unittest.TestCase):
    def test_reads_columns_by_label(self):
        rows = bench_compare.parse_benchstat_csv(FIXTURE, "v0.27.2", "38ea518dc2")
        by_key = {(r.pkg.rsplit("/", 1)[-1], r.name, r.unit): r for r in rows}

        redact = by_key[("secretguard", "RedactText/bytes=8192-8", "sec/op")]
        self.assertAlmostEqual(0.0010012655, redact.base)
        self.assertAlmostEqual(0.0013981825, redact.head)
        self.assertEqual(("+39.64%", "p=0.002 n=6"), (redact.delta, redact.p))

        # A package the base lacks is a one-column table: its value is the head's.
        new = by_key[("symbols", "Extract_LargeFile/go/functions=4000-8", "sec/op")]
        self.assertIsNone(new.base)
        self.assertAlmostEqual(0.073109996, new.head)

        old = by_key[("secretguard", "Old-8", "sec/op")]
        self.assertAlmostEqual(0.000500317, old.base)
        self.assertIsNone(old.head)

        self.assertNotIn("geomean", {r.name for r in rows})


class ClassifyTest(unittest.TestCase):
    def setUp(self):
        rows = bench_compare.parse_benchstat_csv(FIXTURE, "v0.27.2", "38ea518dc2")
        self.found = bench_compare.classify(rows, time_threshold=15, bytes_threshold=10)

    def test_regressions_cross_their_unit_threshold(self):
        self.assertEqual(
            ["CodeIndex-8 peak-RSS-B", "RedactText/bytes=8192-8 B/op", "RedactText/bytes=8192-8 sec/op"],
            names(self.found.regressions),
        )

    def test_improvements_cross_their_unit_threshold(self):
        self.assertEqual(["BinarySize-8 binary-B", "ContainsSecrets-8 sec/op"], names(self.found.improvements))

    def test_small_or_unjudged_changes_never_fail(self):
        # 5% and 1% are significant but small; allocs/op is reported, not judged;
        # B/s moves with sec/op and is not judged twice.
        self.assertEqual(
            ["CodeIndex-8 sec/op", "RedactText/bytes=8192-8 allocs/op", "Scan-8 sec/op"],
            names(self.found.other),
        )

    def test_new_and_missing_benchmarks(self):
        self.assertEqual(["internal/codedb/symbols Extract_LargeFile/go/functions=4000-8"], self.found.new)
        self.assertEqual(["internal/secretguard Old-8"], self.found.missing)

    def test_a_benchmark_whose_base_run_failed_is_not_new(self):
        # A new benchmark is compared from the next release on; one whose base
        # run failed never will be unless someone looks, so it is listed apart.
        rows = bench_compare.parse_benchstat_csv(FIXTURE, "v0.27.2", "38ea518dc2")
        found = bench_compare.classify(rows, 15, 10, frozenset({"internal/codedb/symbols"}))
        self.assertEqual([], found.new)
        self.assertEqual(["internal/codedb/symbols Extract_LargeFile/go/functions=4000-8"], found.unmeasured)

    def test_a_change_from_zero_is_a_regression_written_as_null(self):
        row = bench_compare.Row("p", "X-8", "B/op", 0.0, 64.0, "+Inf%", "p=0.002 n=6")
        found = bench_compare.classify([row], 15, 10)
        self.assertEqual(["X-8 B/op"], names(found.regressions))
        written = json.dumps(bench_compare.summary_row(found.regressions[0]), allow_nan=False)
        self.assertIsNone(json.loads(written)["change_pct"])

    def test_thresholds_are_inclusive(self):
        rows = [bench_compare.Row("p", "X-8", "sec/op", 1.0, 1.15, "+15.00%", "p=0.002 n=6"),
                bench_compare.Row("p", "Y-8", "B/op", 1.0, 0.9, "-10.00%", "p=0.002 n=6")]
        found = bench_compare.classify(rows, time_threshold=15, bytes_threshold=10)
        self.assertEqual(["X-8 sec/op"], names(found.regressions))
        self.assertEqual(["Y-8 B/op"], names(found.improvements))


class ReportTest(unittest.TestCase):
    def summary(self, status):
        return {
            "status": status,
            "head": {"label": "38ea518dc2", "sha": "38ea518dc2aa", "dirty": False},
            "base": {"label": "v0.27.2", "sha": "68e4e446c1bb"},
            "count": 6,
            "thresholds": {"time_pct": 15.0, "bytes_pct": 10.0},
            "machine": "linux/x86_64, 8 CPUs",
            "duration_minutes": 31.0,
        }

    def test_status_and_exit_code(self):
        found = bench_compare.classify(bench_compare.parse_benchstat_csv(FIXTURE, "v0.27.2", "38ea518dc2"), 15, 10)
        self.assertEqual("regression", bench_compare.status_of(found, []))
        self.assertEqual("error", bench_compare.status_of(found, ["head ./tests/bench failed"]))
        self.assertEqual("ok", bench_compare.status_of(bench_compare.Findings(), []))
        self.assertEqual({"ok": 0, "regression": 1, "error": 2}, bench_compare.EXIT_CODES)

    def test_report_leads_with_regressions(self):
        found = bench_compare.classify(bench_compare.parse_benchstat_csv(FIXTURE, "v0.27.2", "38ea518dc2"), 15, 10)
        report = bench_compare.render_report(self.summary("regression"), found, [], [], "raw benchstat")
        self.assertIn("# ox benchmarks: 38ea518dc2 vs v0.27.2", report)
        self.assertIn("**3 regression(s).**", report)
        self.assertLess(report.index("## Regressions"), report.index("## Improvements"))
        self.assertIn("| tests/bench `CodeIndex-8` | peak-RSS-B | 439 MiB | 544 MiB | +23.9% | p=0.002 n=6 |", report)
        self.assertIn("| internal/secretguard `RedactText/bytes=8192-8` | sec/op | 1 ms | 1.4 ms | +39.6% |", report)
        self.assertIn("raw benchstat", report)

    def test_report_lists_errors(self):
        report = bench_compare.render_report(self.summary("error"), bench_compare.Findings(),
                                             ["head ./tests/bench failed:\n    boom"], [], "")
        self.assertIn("The comparison is incomplete", report)
        self.assertIn("## Errors", report)


class SetupFailureTest(unittest.TestCase):
    def test_a_run_that_cannot_start_replaces_the_last_report(self):
        # Under 4 runs a side benchstat calls nothing significant, so the
        # comparison is refused. A scheduled job reads summary.json from a
        # reused directory: it must not find the last run's "ok" there.
        with tempfile.TemporaryDirectory() as d:
            out = Path(d)
            (out / "summary.json").write_text('{"status": "ok"}')
            (out / "report.md").write_text("# an earlier run")
            with contextlib.redirect_stderr(io.StringIO()):
                code = bench_compare.main(["--packages", "./internal/session", "--count", "3", "--out", d])
            self.assertEqual(2, code)
            self.assertEqual("error", json.loads((out / "summary.json").read_text())["status"])
            self.assertIn("--count must be at least 4", (out / "report.md").read_text())


class CompareStatusTest(unittest.TestCase):
    """compare() with Go stubbed out: a run that measured nothing is an error."""

    def compare(self, build, run_package):
        with tempfile.TemporaryDirectory() as d:
            out, work = Path(d) / "out", Path(d) / "work"
            out.mkdir()
            work.mkdir()
            args = argparse.Namespace(head_only=True, base=None, count=1, bench=".", benchtime="",
                                      time_threshold=15.0, bytes_threshold=10.0, adapters="")
            with mock.patch.object(bench_compare, "git", return_value="0123456789abcdef"), \
                    mock.patch.object(bench_compare, "build", side_effect=build), \
                    mock.patch.object(bench_compare, "run_package", side_effect=run_package), \
                    mock.patch.object(bench_compare, "benchstat", return_value=""), \
                    mock.patch.object(bench_compare, "machine", return_value="test machine"), \
                    contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
                code = bench_compare.compare(args, ["./x"], Path(d), out, work, 0.0)
            return code, json.loads((out / "summary.json").read_text())

    @staticmethod
    def built(side, packages, adapters, head_src, errors):
        side.bin.mkdir(parents=True)
        (side.bin / "ox").touch()
        side.tests["./x"] = side.bin / "x.test"

    def test_no_benchmark_results_is_an_error(self):
        def ran_nothing(side, pkg, head, args, env, out, failures, n):
            with (out / f"{side.name}.txt").open("a") as f:
                f.write("PASS\n")
        code, summary = self.compare(self.built, ran_nothing)
        self.assertEqual((2, "error"), (code, summary["status"]))
        self.assertIn("no benchmark results", summary["errors"][0])

    def test_a_failed_build_is_an_error(self):
        def failed(side, packages, adapters, head_src, errors):
            errors.append(f"{side.label}: go build ./cmd/ox failed: boom")
        code, summary = self.compare(failed, lambda *a: self.fail("nothing to run without a binary"))
        self.assertEqual((2, "error"), (code, summary["status"]))
        self.assertIn("go build ./cmd/ox failed", summary["errors"][0])


class LatestReleaseTest(unittest.TestCase):
    def git(self, repo, *args):
        env = {"GIT_CONFIG_NOSYSTEM": "1", "HOME": str(repo), "PATH": "/usr/bin:/bin:/usr/local/bin:/opt/homebrew/bin",
               "GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.com",
               "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.com"}
        subprocess.run(["git", *args], cwd=repo, env=env, check=True, capture_output=True)

    def test_base_is_the_release_before_head(self):
        with tempfile.TemporaryDirectory() as d:
            repo = Path(d)
            self.git(repo, "init", "-q")
            self.git(repo, "commit", "-q", "--allow-empty", "-m", "start")
            with self.assertRaises(bench_compare.SetupError):  # no release yet
                bench_compare.latest_release(repo)
            for tag in ("v0.1.0", "v0.2.0"):
                self.git(repo, "commit", "-q", "--allow-empty", "-m", tag)
                self.git(repo, "tag", tag)
            # HEAD is itself the v0.2.0 release: compare with the one before.
            self.assertEqual("v0.1.0", bench_compare.latest_release(repo))
            self.git(repo, "commit", "-q", "--allow-empty", "-m", "work")
            self.git(repo, "tag", "packages/plan-review/v9.0.0")  # not an ox release
            self.assertEqual("v0.2.0", bench_compare.latest_release(repo))


class HumanTest(unittest.TestCase):
    def test_units(self):
        self.assertEqual("1.4 ms", bench_compare.human(0.0014, "sec/op"))
        self.assertEqual("7.06 s", bench_compare.human(7.06, "sec/op"))
        self.assertEqual("95.5 MiB", bench_compare.human(100143506, "binary-B"))
        self.assertEqual("512 B", bench_compare.human(512, "B/op"))
        self.assertEqual("30", bench_compare.human(30, "allocs/op"))


if __name__ == "__main__":
    unittest.main()
