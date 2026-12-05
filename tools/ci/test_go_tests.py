import importlib.util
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
                    self.assertNotEqual(first["GOTMPDIR"], first["TMPDIR"])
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
