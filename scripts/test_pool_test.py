import contextlib
import io
import json
import os
import shutil
import subprocess
import sys
import tempfile
import textwrap
import time
import unittest
from argparse import Namespace
from collections import Counter
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import test_pool  # noqa: E402

SCRIPT = Path(__file__).resolve().parent / "test_pool.py"


class DurationTest(unittest.TestCase):
    def test_reads_go_durations(self):
        for text, want in {"10m": 600, "1h30m": 5400, "500ms": 0.5, "1.5s": 1.5, "250us": 0.00025, "0": 0, "0s": 0}.items():
            with self.subTest(text=text):
                self.assertAlmostEqual(want, test_pool.parse_duration(text))
        for text in ("", "5", "ten"):
            with self.subTest(text=text), self.assertRaises(SystemExit):
                test_pool.parse_duration(text)


class CutTest(unittest.TestCase):
    def test_slices_keep_order_and_hold_every_test_once(self):
        names = [f"Test{i:03}" for i in range(50)]
        slices = test_pool.cut("p", names, {"Test007": 9.0}, 0.5, target=4.0)
        self.assertEqual(names, [name for piece in slices for name in piece.tests])
        self.assertTrue(all(piece.seconds <= 4.0 or len(piece.tests) == 1 for piece in slices))

    def test_a_run_pattern_never_outgrows_one_argument(self):
        names = [f"Test{'x' * 200}{i}" for i in range(2000)]
        slices = test_pool.cut("p", names, {}, 0.0)
        self.assertGreater(len(slices), 1)
        for piece in slices:
            self.assertLessEqual(len(test_pool.test_split.run_pattern(piece.tests)), test_pool.test_split.MAX_RUN_BYTES)


class AssignTest(unittest.TestCase):
    def test_every_runner_computes_the_same_even_plan(self):
        costs = [5.0, 1.0, 1.0, 1.0, 1.0, 1.0, 5.0, 5.0]
        chosen = test_pool.assign(costs, 4)
        self.assertEqual(chosen, test_pool.assign(costs, 4))
        load = Counter()
        for slot, cost in zip(chosen, costs):
            load[slot] += cost
        self.assertEqual({0, 1, 2, 3}, set(load))
        self.assertEqual(5.0, max(load.values()))


class CollectTest(unittest.TestCase):
    def events(self, *events):
        return "".join(json.dumps({"Package": "p", **event}) + "\n" for event in events)

    def test_exit_zero_without_every_result_is_a_failure(self):
        """Failure prevented: os.Exit(0) inside a test ends the slice early and green."""
        text = self.events({"Action": "pass", "Test": "TestA"})
        _, problem = test_pool.collect(text, ["TestA", "TestB"], 0)
        self.assertIn("TestB", problem)

    def test_a_subtest_result_does_not_stand_in_for_its_parent(self):
        _, problem = test_pool.collect(self.events({"Action": "pass", "Test": "TestA/sub"}), ["TestA"], 0)
        self.assertIn("TestA", problem)

    def test_slice_verdicts_are_dropped_so_the_package_has_one(self):
        text = self.events({"Action": "pass", "Test": "TestA"}, {"Action": "output", "Output": "PASS\n"}, {"Action": "pass"})
        lines, problem = test_pool.collect(text, ["TestA"], 0)
        self.assertEqual("", problem)
        self.assertEqual(["TestA"], [json.loads(line).get("Test") for line in lines])

    def test_a_crash_with_no_failed_test_shows_its_output(self):
        text = self.events({"Action": "output", "Test": "TestA", "Output": "WARNING: DATA RACE\n"}, {"Action": "pass", "Test": "TestA"})
        self.assertIn("DATA RACE", test_pool.unexplained(text))
        self.assertEqual("", test_pool.unexplained(text + self.events({"Action": "fail", "Test": "TestB"})))


class WeightsTest(unittest.TestCase):
    def test_repository_weights_cover_both_unit_tiers(self):
        for tier in ("fast", "full"):
            with self.subTest(tier=tier):
                weights = test_pool.load_weights(test_pool.DEFAULT_WEIGHTS, tier)
                self.assertIn("github.com/sageox/ox/cmd/ox", weights.tests)

    def test_update_replaces_one_tier_and_slices_only_heavy_packages(self):
        with tempfile.TemporaryDirectory() as directory:
            timings, output = Path(directory) / "t.json", Path(directory) / "w.json"
            output.write_text(json.dumps({"version": 1, "tiers": {"full": {"kept": {"seconds": 1}}}}), encoding="utf-8")
            timings.write_text("".join(json.dumps({"Action": "pass", "Package": p, "Test": t, "Elapsed": e}) + "\n" for p, t, e in (
                ("heavy", "TestSlow", 30.0), ("heavy", "TestQuick", 0.1), ("light", "TestA", 1.0))), encoding="utf-8")
            test_pool.update_weights(Namespace(tier="fast", timings=[timings], output=output))
            weights = test_pool.load_weights(output, "fast")
            self.assertEqual({"heavy": {"TestSlow": 30.0}}, weights.tests)
            self.assertEqual(1.0, weights.seconds["light"])
            self.assertIn("kept", json.loads(output.read_text(encoding="utf-8"))["tiers"]["full"])


class MergeSlotsTest(unittest.TestCase):
    def merge(self, parts):
        with contextlib.redirect_stderr(io.StringIO()):
            return test_pool.merge_slots(Namespace(slots=2, parts=parts, out=parts / "all.out"))

    def test_refuses_a_missing_empty_or_unexpected_part(self):
        """Failure prevented: a slot that never ran, or recorded nothing, merges as if it had covered its share."""
        with tempfile.TemporaryDirectory() as directory:
            parts = Path(directory)
            (parts / "coverage-1.out").write_text("mode: atomic\nx.go:1.1,2.2 1 1\n", encoding="utf-8")
            self.assertEqual(1, self.merge(parts))
            (parts / "coverage-2.out").write_text("mode: atomic\n", encoding="utf-8")
            self.assertEqual(1, self.merge(parts))
            self.assertFalse((parts / "all.out").exists())
            (parts / "coverage-2.out").write_text("mode: atomic\nx.go:1.1,2.2 1 2\n", encoding="utf-8")
            self.assertEqual(0, self.merge(parts))
            self.assertEqual("mode: atomic\nx.go:1.1,2.2 1 3\n", (parts / "all.out").read_text(encoding="utf-8"))
            (parts / "coverage-9.out").write_text("mode: atomic\nx.go:1.1,2.2 1 1\n", encoding="utf-8")
            self.assertEqual(1, self.merge(parts))


class RaceSettingsTest(unittest.TestCase):
    def test_exemptions_never_go_without_their_experiment(self):
        # Failure prevented: reports of a race between two tests that share nothing.
        flags, env = test_pool.race_settings(["-short", "-race", "-count=1"])
        self.assertEqual(["-short", "-race", "-gcflags=regexp=-race=false"], flags[:3])
        self.assertIn("nosizespecializedmalloc", env["GOEXPERIMENT"])

    def test_without_race_nothing_changes(self):
        self.assertEqual((["-count=1"], {}), test_pool.race_settings(["-count=1"]))


class LightRunsTest(unittest.TestCase):
    def runs(self, *flags):
        args = Namespace(go_flags=list(flags), coverprofile=None)
        runner = test_pool.Run(args)
        self.addCleanup(shutil.rmtree, runner.work)
        return runner.light_runs(["m/a", "m/internal/pet"])

    def test_rendering_runs_whole_without_race_and_short_with_it(self):
        race, _ = test_pool.race_settings(["-race", "-count=1"])
        self.assertEqual([(race, ["m/a"]),
                          ([*race, "-short"], ["m/internal/pet"]),
                          (["-count=1"], ["m/internal/pet"])], self.runs("-race", "-count=1", "-p=8"))

    def test_other_tiers_need_one_run(self):
        for flags in (["-short", "-race"], ["-count=1"]):
            self.assertEqual([(test_pool.race_settings(flags)[0], ["m/a", "m/internal/pet"])], self.runs(*flags))


@unittest.skipUnless(shutil.which("go"), "go is not installed")
class MakeTest(unittest.TestCase):
    def test_make_test_hands_the_runner_the_timing_file_it_then_reads(self):
        recipe = subprocess.run(["make", "-n", "test", "TEST_TIMINGS="], cwd=SCRIPT.parents[1], check=True, capture_output=True, text=True).stdout
        self.assertEqual(1, recipe.count('--jsonfile-timing-events "$timings"'))


class RunTest(unittest.TestCase):
    """The runner end to end, on a two-package module."""

    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.write("go.mod", "module m\n\ngo 1.21\n")
        self.write("heavy/h.go", "package heavy\n\nfunc F(i int) int {\n\tif i > 2 {\n\t\treturn 1\n\t}\n\treturn 0\n}\n")
        self.write("heavy/h_test.go", "package heavy\n\nimport \"testing\"\n" +
                   "".join(f"\nfunc Test{i}(t *testing.T) {{ F({i}) }}\n" for i in range(6)))
        self.write("light/l_test.go", "package light\n\nimport \"testing\"\n\nfunc TestLight(t *testing.T) {}\n")
        self.write("w.json", json.dumps({"version": 1, "tiers": {"fast": {
            "m/heavy": {"seconds": 30, "default_seconds": 3.0, "tests": {}}, "m/light": {"seconds": 1}}}}))

    def write(self, name, content):
        path = self.root / name
        path.parent.mkdir(exist_ok=True)
        path.write_text(textwrap.dedent(content), encoding="utf-8")

    def run_pool(self, *options, flags=()):
        env = {**os.environ, "OX_TEST_RAM_DISK": "0", "GOFLAGS": "-mod=mod", "GOWORK": "off"}
        done = subprocess.run([sys.executable, str(SCRIPT), "run", "--tier", "fast", "--weights", str(self.root / "w.json"), *options, "--", "-count=1", "-timeout=60s", *flags],
                              cwd=self.root, env=env, capture_output=True, text=True, timeout=300)
        return done, [json.loads(line) for line in done.stdout.splitlines()]

    def passed(self, events):
        return Counter(e["Test"] for e in events if e["Action"] == "pass" and "Test" in e)

    def test_every_test_runs_once_and_each_package_has_one_verdict(self):
        done, events = self.run_pool()
        self.assertEqual(0, done.returncode, done.stderr)
        self.assertEqual(Counter([*(f"Test{i}" for i in range(6)), "TestLight"]), self.passed(events))
        self.assertEqual(Counter({"m/heavy": 1, "m/light": 1}), Counter(e["Package"] for e in events if e["Action"] == "pass" and "Test" not in e))

    def test_slots_partition_the_tier(self):
        ran = Counter()
        for slot in ("1/3", "2/3", "3/3"):
            done, events = self.run_pool("--slot", slot)
            self.assertEqual(0, done.returncode, done.stderr)
            ran += self.passed(events)
        self.assertEqual(Counter([*(f"Test{i}" for i in range(6)), "TestLight"]), ran)

    def test_a_failure_and_an_early_exit_both_fail_the_run(self):
        for body in ('t.Fatal("no")', "os.Exit(0)"):
            with self.subTest(body=body):
                self.write("heavy/x_test.go", f'package heavy\n\nimport (\n\t"os"\n\t"testing"\n)\n\nvar _ = os.Exit\n\nfunc TestX(t *testing.T) {{ {body} }}\n')
                done, events = self.run_pool()
                self.assertEqual(1, done.returncode)
                self.assertIn("m/heavy", [e["Package"] for e in events if e["Action"] == "fail" and "Test" not in e])

    def test_an_interrupt_reaches_the_code_under_test(self):
        # test2json ignores SIGINT; a binary it starts would too
        self.write("heavy/x_test.go", 'package heavy\n\nimport (\n\t"os"\n\t"os/signal"\n\t"testing"\n)\n\n'
                   'func TestX(t *testing.T) {\n\tif signal.Ignored(os.Interrupt) {\n\t\tt.Fatal("SIGINT is ignored")\n\t}\n}\n')
        done, _ = self.run_pool()
        self.assertEqual(0, done.returncode, done.stdout)

    def test_a_process_left_behind_does_not_hold_the_run(self):
        self.write("heavy/x_test.go", 'package heavy\n\nimport (\n\t"os"\n\t"os/exec"\n\t"strconv"\n\t"testing"\n)\n\n'
                   'func TestX(t *testing.T) {\n\tc := exec.Command("sleep", "40")\n\tc.Stdout, c.Stderr = os.Stdout, os.Stderr\n'
                   '\tif err := c.Start(); err != nil {\n\t\tt.Fatal(err)\n\t}\n'
                   '\tif err := os.WriteFile("../pid", []byte(strconv.Itoa(c.Process.Pid)), 0o600); err != nil {\n\t\tt.Fatal(err)\n\t}\n}\n')
        started = time.monotonic()
        done, events = self.run_pool()
        self.assertEqual(0, done.returncode, done.stdout)
        self.assertIn("TestX", self.passed(events))
        self.assertLess(time.monotonic() - started, 35)
        pid = int((self.root / "pid").read_text(encoding="utf-8"))
        for _ in range(100):  # the kill may take a moment to show
            state = subprocess.run(["ps", "-o", "stat=", "-p", str(pid)], capture_output=True, text=True).stdout.strip()
            if not state or state.startswith("Z"):  # dead, and maybe not collected yet
                break
            time.sleep(0.05)
        else:
            self.fail(f"process {pid} outlived its slice: {state}")

    def test_a_count_reaches_sliced_and_unsliced_packages(self):
        done, events = self.run_pool(flags=("-count=2",))
        self.assertEqual(0, done.returncode, done.stdout)
        self.assertEqual({2}, set(self.passed(events).values()))

    def test_a_flag_that_slices_would_ignore_is_refused(self):
        done, _ = self.run_pool(flags=("-failfast",))
        self.assertNotEqual(0, done.returncode)
        self.assertIn("-failfast", done.stderr)

    def test_a_killed_go_test_fails_the_run(self):
        # the race-and-short split makes several `go test` runs; one killed, one passing
        pool = test_pool.Run.__new__(test_pool.Run)
        pool.cover, pool.env, pool.race_env, pool.events = False, {}, {}, test_pool.Events(io.StringIO())
        pool.args = Namespace(go="go")
        pool.reap = lambda child: child.stdout.close()
        pool.spawn = lambda *args, **kwargs: subprocess.Popen(["/bin/sh", "-c", "kill -9 $$"], stdout=subprocess.PIPE, text=True)
        self.assertGreater(pool.run_light(0, [], ["m/light"], 1), 0)

    def test_coverage_equals_one_go_test_run(self):
        self.write("untested/u.go", "package untested\n\nfunc F() int { return 1 }\n")
        done, _ = self.run_pool("--coverprofile", str(self.root / "pool.out"))
        self.assertEqual(0, done.returncode, done.stderr)
        subprocess.run(["go", "test", "-count=1", "-coverprofile=go.out", "./..."], cwd=self.root, check=True, capture_output=True)
        read = lambda name: {line.rsplit(" ", 1)[0]: int(line.rsplit(" ", 1)[1]) > 0 for line in (self.root / name).read_text(encoding="utf-8").splitlines()[1:]}  # noqa: E731
        self.assertEqual(read("go.out"), read("pool.out"))
        self.assertTrue(any(read("pool.out").values()))
        self.assertTrue(any("untested/u.go" in block for block in read("pool.out")))

    def test_workers_limits_everything_that_runs_at_once(self):
        # every test holds a file while it runs, and fails if two are there
        body = ('\n\nimport (\n\t"os"\n\t"testing"\n\t"time"\n)\n\nfunc alone(t *testing.T) {\n\tt.Parallel()\n'
                '\tf, err := os.OpenFile("../busy", os.O_CREATE|os.O_EXCL, 0o600)\n\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n'
                '\t_ = f.Close()\n\ttime.Sleep(50 * time.Millisecond)\n\t_ = os.Remove("../busy")\n}\n')
        for package in ("heavy", "light", "light2"):
            self.write(f"{package}/b_test.go", f"package {package}" + body + "".join(f"\nfunc TestBusy{i}(t *testing.T) {{ alone(t) }}\n" for i in range(4)))
        done, _ = self.run_pool("--workers", "1", flags=("-parallel=1",))
        self.assertEqual(0, done.returncode, done.stdout)


if __name__ == "__main__":
    unittest.main()
