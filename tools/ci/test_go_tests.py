import contextlib
import importlib.util
import io
import shutil
import sys
import json
import os
import subprocess
import time
from unittest import mock
import re
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).with_name("go-tests.py")
SPEC = importlib.util.spec_from_file_location("go_tests", SCRIPT)
GO = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(GO)
P = GO.PREFIX


def durations():
    big = {f"TestBig{i:03}": float(i % 7 + 1) for i in range(60)}
    return {
        P + "internal/big": {"seconds": sum(big.values()), "tests": big},
        P + "internal/small": {"seconds": 5.0, "tests": {"TestSmall": 5.0}},
        P + "cmd/fc": {"seconds": 20.0, "tests": {"TestA": 10.0, "TestB": 10.0}},
    }


def plan(packages, record, shards, jobs):
    shard_units = GO.pack(GO.units_for(packages, record, shards * jobs), shards)
    return [[GO.invocations(units, ["TestBudget"]) for units in GO.pack(units, jobs)] for units in shard_units]


class PlanTests(unittest.TestCase):
    packages = [P + "internal/big", P + "internal/small", P + "cmd/fc", P + "internal/new"]

    def selected(self, call, names):
        run = re.compile(call["run"])
        skip = re.compile(GO.anchored(call["skip"])) if call["skip"] else None
        return {n for n in names if run.search(n) and not (skip and skip.fullmatch(n))}

    def test_pr_race_closure_uses_both_trees_and_falls_back_for_unmapped_changes(self):
        core, client, daemon, tool = (P + part for part in ("internal/core", "internal/client", "cmd/fcd", "cmd/tool"))
        owners = {"internal/core/service.go": {core}, "cmd/fcd/server_test.go": {daemon},
                  "internal/core/schema.sql": {core}}
        # A test-only importer lost its edge in the candidate. The base still
        # connects it to core, and the candidate adds the daemon's import.
        before = ({core: set(), client: {core}, daemon: set(), tool: set()}, owners)
        after = ({core: set(), client: set(), daemon: {client}, tool: set()}, owners)
        for status, path, expected in [
            ("M", "cmd/fcd/server_test.go", {daemon}),
            ("M", "internal/core/service.go", {core, client, daemon}),
            ("M", "internal/core/schema.sql", {core, client, daemon}),
        ]:
            with self.subTest(path=path):
                self.assertEqual(GO.affected_packages([(status, path)], before, after, lambda _: False), sorted(expected))
        for change in [[], [("M", "go.mod")], [("M", "tools/ci/README.md")],
                       [("M", "cmd/fcd/unknown.json")], [("T", "cmd/fcd/server_test.go")]]:
            with self.subTest(change=change), self.assertRaises(ValueError):
                GO.affected_packages(change, before, after, lambda _: False)

    def test_pr_race_scope_checks_the_merge_parents_in_a_shallow_checkout(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            source, shallow = root / "source", root / "shallow"

            def git(cwd, *args):
                return subprocess.check_output(["git", "-C", str(cwd), *args], text=True).strip()

            git(root, "init", "-q", str(source))
            git(source, "config", "user.name", "CI fixture")
            git(source, "config", "user.email", "ci@example.invalid")
            daemon = source / "cmd/fcd/main.go"
            daemon.parent.mkdir(parents=True)
            daemon.write_text("package main\n")
            git(source, "add", ".")
            git(source, "commit", "-qm", "base")
            base = git(source, "rev-parse", "HEAD")
            daemon.write_text("package main\n\nfunc main() {}\n")
            git(source, "commit", "-qam", "daemon")
            head = git(source, "rev-parse", "HEAD")
            tree = git(source, "rev-parse", "HEAD^{tree}")
            merge = git(source, "commit-tree", tree, "-p", base, "-p", head, "-m", "merge")
            git(source, "branch", "merge", merge)
            git(root, "clone", "-q", "--depth=1", "--branch", "merge", source.as_uri(), str(shallow))
            git(shallow, "fetch", "-q", "--depth=1", "origin", base)
            daemon_pkg = P + "cmd/fcd"
            inventory = ({daemon_pkg: set(), P + "cmd/fc": set()}, {"cmd/fcd/main.go": {daemon_pkg}})
            output = io.StringIO()
            with mock.patch.object(GO, "ROOT", shallow), mock.patch.object(GO, "race_inventory", return_value=inventory):
                with contextlib.redirect_stdout(output):
                    GO.pr_race_scope("go", base, merge, head, 12)
                self.assertIn("packages=" + daemon_pkg + "\n", output.getvalue())
                with self.assertRaisesRegex(ValueError, "expected PR merge"):
                    GO.pr_race_scope("go", base, merge, base, 12)

    def test_every_recorded_and_new_test_runs_exactly_once(self):
        record = durations()
        actual = {p: set(r["tests"]) for p, r in record.items()}
        actual[P + "internal/big"] |= {"TestBigNew", "ExampleBig", "FuzzBig"}
        actual[P + "internal/new"] = {"TestNew"}
        for shards, jobs in [(1, 1), (1, 8), (3, 4), (12, 3)]:
            seen = {}
            for workers in plan(self.packages, record, shards, jobs):
                for calls in workers:
                    for call in calls:
                        for name in self.selected(call, actual[call["package"]]):
                            key = (call["package"], name)
                            seen[key] = seen.get(key, 0) + 1
            expected = {(p, n) for p, names in actual.items() for n in names}
            self.assertEqual(set(seen), expected, (shards, jobs))
            self.assertEqual(set(seen.values()), {1}, (shards, jobs))

    def test_declared_new_tests_spread_as_their_own_units(self):
        # A slice adding many tests the record does not know (FireController
        # #139): each is planned at the package mean, not lumped into one
        # remainder, and every test still runs exactly once.
        record = durations()
        new = {f"TestBigAdded{i:02}" for i in range(30)}
        declared = lambda package: set(record[package]["tests"]) | new if package == P + "internal/big" else set()
        actual = {p: set(r["tests"]) for p, r in record.items()}
        actual[P + "internal/big"] |= new | {"TestBigUndeclared"}
        actual[P + "internal/new"] = {"TestNew"}
        units = GO.units_for(self.packages, record, 12, declared)
        mean = max(sum(record[P + "internal/big"]["tests"].values()) / 60, GO.UNKNOWN_TESTS_SECONDS)
        self.assertEqual({u["test"]: u["seconds"] for u in units if u.get("test", "").startswith("TestBigAdded")}, {n: mean for n in new})
        seen = {}
        for units in GO.pack(units, 12):
            for call in GO.invocations(units, []):
                for name in self.selected(call, actual[call["package"]]):
                    seen[(call["package"], name)] = seen.get((call["package"], name), 0) + 1
        self.assertEqual(set(seen), {(p, n) for p, names in actual.items() for n in names})
        self.assertEqual(set(seen.values()), {1})

    def test_declared_tests_reads_package_sources(self):
        self.assertEqual(GO.declared_tests(P + "internal/no-such-package"), set())
        with tempfile.TemporaryDirectory() as root, mock.patch.object(GO, "ROOT", Path(root)):
            package = Path(root, "internal/pkg")
            package.mkdir(parents=True)
            package.joinpath("a_test.go").write_text("func TestMain(m *testing.M) {}\nfunc TestOne(t *testing.T) {}\nfunc Testing(t *testing.T) {}\nfunc Testable() {}\n  func TestIndented() {}\nfunc ExampleOne() {}\nfunc FuzzOne(f *testing.F) {}\n")
            package.joinpath("a.go").write_text("func TestNotATestFile(t *testing.T) {}\n")
            self.assertEqual(GO.declared_tests(P + "internal/pkg"), {"TestOne", "ExampleOne", "FuzzOne"})

    def test_budget_tests_are_always_skipped(self):
        for workers in plan(self.packages, durations(), 3, 4):
            for calls in workers:
                for call in calls:
                    self.assertIn("TestBudget", call["skip"])

    def test_long_packages_split_and_bins_balance(self):
        units = GO.units_for(self.packages, durations(), 8)
        self.assertGreater(sum(u["package"] == P + "internal/big" for u in units), 1)
        self.assertEqual(sum(u["package"] == P + "internal/small" for u in units), 1)
        loads = [sum(u["seconds"] for u in b) for b in GO.pack(units, 8)]
        self.assertLess(max(loads) - min(loads), 8)

    def test_one_bin_runs_whole_packages(self):
        units = GO.units_for(self.packages, durations(), 1)
        self.assertEqual(len(units), len(self.packages))

    def test_plan_is_deterministic(self):
        self.assertEqual(plan(self.packages, durations(), 6, 4), plan(list(reversed(self.packages)), durations(), 6, 4))

    def test_record_keeps_top_level_tests_and_package_time(self):
        with tempfile.TemporaryDirectory() as directory:
            logs = Path(directory) / "logs"
            logs.mkdir()
            events = [
                {"Action": "pass", "Package": P + "internal/x", "Test": "TestOne", "Elapsed": 1.5},
                {"Action": "pass", "Package": P + "internal/x", "Test": "TestOne/sub", "Elapsed": 1.0},
                {"Action": "fail", "Package": P + "internal/x", "Test": "TestTwo", "Elapsed": 2.0},
                {"Action": "pass", "Package": P + "internal/x", "Elapsed": 4.0},
                {"Action": "output", "Package": P + "internal/x", "Output": "ok\n"},
            ]
            (logs / "0000.json").write_text("\n".join(map(json.dumps, events)) + "\nnot json\n")
            path = Path(directory) / "durations.json"
            GO.record(logs, path)
            loaded = GO.load_durations(path)[P + "internal/x"]
            self.assertEqual(loaded["tests"], {"TestOne": 1.5, "TestTwo": 2.0})
            self.assertEqual(loaded["seconds"], 4.0)

    def test_remainder_calls_run_first_in_their_worker(self):
        for workers in plan(self.packages, durations(), 1, 4):
            for calls in workers:
                flags = [bool(call.get("remainder")) for call in calls]
                self.assertEqual(flags, sorted(flags, reverse=True))

    def test_predeploy_split_runs_every_test_once_and_slow_tests_plain(self):
        record = durations()
        actual = {p: set(r["tests"]) for p, r in record.items()}
        actual[P + "internal/big"] |= {"TestBigNew"}
        actual[P + "internal/new"] = {"TestNew"}
        changed = [P + "internal/big", P + "cmd/fc", P + "internal/new"]
        slow = 6.0
        for jobs in (1, 4, 8):
            seen = {}
            for race in (False, True):
                packages, adjusted, package_skip, extra = GO.predeploy_split(self.packages, record, changed, slow, race)
                for units in GO.pack(GO.units_for(packages, adjusted, jobs) + extra, jobs):
                    for call in GO.invocations(units, ["TestBudget"], package_skip):
                        for name in self.selected(call, actual[call["package"]]):
                            seen.setdefault((call["package"], name), []).append(race)
            expected = {(p, n) for p, names in actual.items() for n in names}
            self.assertEqual(set(seen), expected, jobs)
            for (package, name), runs in seen.items():
                self.assertEqual(len(runs), 1, (package, name))
                recorded = record.get(package, {}).get("tests", {}).get(name)
                want_race = package in changed and not (recorded is not None and recorded >= slow)
                self.assertEqual(runs[0], want_race, (package, name))

    def test_temp_placement_uses_tmpfs_until_the_cap_then_disk(self):
        with tempfile.TemporaryDirectory() as directory:
            shm = Path(directory)
            env = dict(os.environ)
            env.pop("CI", None)
            with mock.patch.dict(os.environ, env, clear=True):
                placement = GO.TempPlacement(shm=shm, min_free=0, cap=1000)
                try:
                    first = placement.env()
                    self.assertEqual(Path(first["TMPDIR"]).parent, shm)
                    self.assertTrue(Path(first["TMPDIR"]).name.startswith(f"{GO.SHM_PREFIX}{os.getpid()}-"))
                    self.assertNotIn("GOTMPDIR", first)
                    (Path(first["TMPDIR"]) / "store.sqlite").write_bytes(b"x" * 1000)
                    self.assertIsNone(placement.env())
                finally:
                    placement.close()
                self.assertEqual(list(shm.iterdir()), [])
                # Too little free tmpfs, or CI, keeps the default temp directory.
                self.assertIsNone(GO.TempPlacement(shm=shm, min_free=1 << 62).env())
            with mock.patch.dict(os.environ, {**env, "CI": "true"}, clear=True):
                self.assertIsNone(GO.TempPlacement(shm=shm, min_free=0).env())
            self.assertIsNone(GO.TempPlacement(enabled=False, shm=shm, min_free=0).env())

    def test_stale_cleanup_removes_dead_runs_and_old_leftovers_only(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            dead = subprocess.Popen(["true"])
            dead.wait()
            for name in (f"{GO.SHM_PREFIX}{dead.pid}-x", f"{GO.SHM_PREFIX}{os.getpid()}-y", "other"):
                (root / name).mkdir()
            GO.clean_stale_runs(root)
            self.assertEqual(sorted(p.name for p in root.iterdir()), sorted([f"{GO.SHM_PREFIX}{os.getpid()}-y", "other"]))
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            for name in ("TestOld1", "go-build1", "TestNew2", "keep-old"):
                (root / name).mkdir()
            old = time.time() - 2 * GO.STALE_SECONDS
            for name in ("TestOld1", "go-build1", "keep-old"):
                os.utime(root / name, (old, old))
            self.assertEqual(GO.clean_stale_temp(root), 2)
            self.assertEqual(sorted(p.name for p in root.iterdir()), ["TestNew2", "keep-old"])

    def test_committed_durations_load(self):
        record = GO.load_durations()
        self.assertTrue(record)
        self.assertTrue(all(r["seconds"] >= 0 for r in record.values()))


if __name__ == "__main__":
    unittest.main()


GO_BIN = shutil.which(os.environ.get("GO", "go"))
FIXTURE_TEST = """package {name}

import (
	"os"
	"path/filepath"
	"testing"
)

func Test{title}(t *testing.T) {{
	dir := t.TempDir()
	if out := os.Getenv("FC_FIXTURE_TMP_OUT"); out != "" {{
		if err := os.WriteFile(filepath.Join(out, "{name}"), []byte(filepath.Dir(dir)), 0o600); err != nil {{
			t.Fatal(err)
		}}
	}}
	if "{name}" == "fail" {{
		t.Fatal("fixture failure marker")
	}}
}}
"""


@unittest.skipUnless(GO_BIN, "go is not installed")
class RunEndToEndTests(unittest.TestCase):
    """Run main() through `run` on a tiny Go module: build, tmpfs placement,
    logged calls, failure output, --record, --keep-logs and cleanup."""

    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.module = self.root / "module"
        for name in ("pass", "fail"):
            (self.module / name).mkdir(parents=True)
            (self.module / name / "fixture_test.go").write_text(FIXTURE_TEST.format(name=name, title=name.title()))
        (self.module / "go.mod").write_text("module example.com/fixture\n\ngo 1.22\n")
        self.shm = self.root / "shm"
        self.shm.mkdir()
        self.out = self.root / "out"
        self.out.mkdir()
        env = {"FIRECONTROLLER_MACHINE_LOCK": "off", "FC_FIXTURE_TMP_OUT": str(self.out), "GO": GO_BIN, "GOFLAGS": "-mod=mod"}
        env = {k: v for k, v in {**os.environ, **env}.items() if k != "CI"}
        for patcher in (mock.patch.dict(os.environ, env, clear=True), mock.patch.object(GO, "ROOT", self.module),
                        mock.patch.object(GO, "PREFIX", "example.com/fixture/"), mock.patch.object(GO, "SHM", self.shm),
                        mock.patch.object(GO, "SHM_MIN_FREE", 0), mock.patch.object(GO, "clean_stale_temp", lambda *a, **k: 0)):
            patcher.start()
            self.addCleanup(patcher.stop)

    def main(self, *argv):
        output = io.StringIO()
        with mock.patch.object(sys, "argv", ["go-tests.py", *argv]), contextlib.redirect_stdout(output):
            code = GO.main()
        return code, output.getvalue()

    def test_passing_run_uses_tmpfs_records_and_cleans_up(self):
        durations, logs = self.root / "durations.json", self.root / "logs"
        code, output = self.main("run", "--no-race", "--jobs", "2", "--packages", "./pass/...",
                                 "--durations", str(durations), "--record", "--keep-logs", str(logs))
        self.assertEqual(code, 0, output)
        self.assertIn("plain tests: 1 calls passed, 0 failed", output)
        used = Path((self.out / "pass").read_text())
        self.assertEqual(used.parent.parent, self.shm, "test temp files were not placed on the tmpfs directory")
        self.assertEqual(list(self.shm.iterdir()), [], "the run's tmpfs directory was not removed")
        self.assertIn("TestPass", GO.load_durations(durations)["example.com/fixture/pass"]["tests"])
        self.assertTrue(list(logs.glob("*.json")), "--keep-logs directory was not kept")

    def test_failing_run_reports_the_failure_on_disk_temp(self):
        code, output = self.main("run", "--no-race", "--jobs", "2", "--packages", "./...", "--disk-temp")
        self.assertEqual(code, 1, output)
        self.assertIn("FAIL fail", output)
        self.assertIn("fixture failure marker", output)
        self.assertIn("1 calls passed, 1 failed", output)
        self.assertNotEqual(Path((self.out / "pass").read_text()).parent.parent, self.shm)
        self.assertEqual(list(self.shm.iterdir()), [])

    def test_plan_lists_calls_without_running(self):
        code, output = self.main("plan", "--no-race", "--jobs", "1", "--packages", "./...")
        self.assertEqual(code, 0, output)
        self.assertIn("pass run=.", output)
        self.assertIn("fail run=.", output)
        self.assertEqual(list(self.out.iterdir()), [])

    def git_fixture(self):
        def git(*args):
            subprocess.run(["git", "-C", str(self.module), *args], check=True, capture_output=True)
        git("init", "-q")
        git("config", "user.name", "Fixture")
        git("config", "user.email", "fixture@example.invalid")
        git("add", ".")
        git("commit", "-qm", "base")
        with (self.module / "pass" / "fixture_test.go").open("a") as f:
            f.write("\n// changed\n")

    def test_changed_since_and_predeploy_split_select_packages_from_git(self):
        self.git_fixture()
        code, output = self.main("run", "--no-race", "--jobs", "1", "--changed-since", "HEAD", "--disk-temp")
        self.assertEqual((code, sorted(p.name for p in self.out.iterdir())), (0, ["pass"]), output)
        for path in self.out.iterdir():
            path.unlink()
        # The plain half of check-predeploy runs only unchanged packages here
        # (the changed one has no recorded slow tests), so only the failing one.
        code, output = self.main("run", "--no-race", "--jobs", "1", "--predeploy-base", "HEAD", "--disk-temp")
        self.assertEqual((code, sorted(p.name for p in self.out.iterdir())), (1, ["fail"]), output)

    def test_record_command_merges_kept_logs(self):
        logs, durations = self.root / "logs", self.root / "durations.json"
        self.assertEqual(self.main("run", "--no-race", "--jobs", "1", "--packages", "./pass/...", "--keep-logs", str(logs), "--disk-temp")[0], 0)
        self.assertEqual(self.main("record", str(logs), "--durations", str(durations))[0], 0)
        self.assertIn("TestPass", GO.load_durations(durations)["example.com/fixture/pass"]["tests"])

    def test_retry_failed_reports_a_flaky_test_and_keeps_real_failures(self):
        flaky = self.module / "flaky"
        flaky.mkdir()
        marker = self.root / "flaky-marker"
        (flaky / "fixture_test.go").write_text(f"""package flaky

import (
	"os"
	"testing"
)

func TestFlakyOnce(t *testing.T) {{
	if _, err := os.Stat({str(marker)!r}); err != nil {{
		_ = os.WriteFile({str(marker)!r}, nil, 0o600)
		t.Fatal("first run fails")
	}}
}}
""".replace("'", '"'))
        code, output = self.main("run", "--no-race", "--jobs", "1", "--packages", "./flaky/...", "--retry-failed", "--disk-temp")
        self.assertEqual(code, 0, output)
        self.assertIn("flaky retry flaky TestFlakyOnce", output)
        self.assertIn("--- flaky (failed, then passed on retry): example.com/fixture/flaky TestFlakyOnce", output)
        self.assertIn("0 calls passed, 1 flaky (passed on retry), 0 failed", output)
        # A test that fails again stays a failure; without the flag nothing retries.
        code, output = self.main("run", "--no-race", "--jobs", "1", "--packages", "./fail/...", "--retry-failed", "--disk-temp")
        self.assertEqual(code, 1, output)
        self.assertIn("FAIL  retry fail TestFail", output)
        self.assertIn("0 calls passed, 1 failed", output)
        marker.unlink()
        code, output = self.main("run", "--no-race", "--jobs", "1", "--packages", "./flaky/...", "--disk-temp")
        self.assertEqual(code, 1, output)
        self.assertNotIn("retry", output)
