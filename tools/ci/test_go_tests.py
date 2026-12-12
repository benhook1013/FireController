import contextlib
import importlib.util
import io
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

ROOT = Path(__file__).resolve().parents[2]
SCRIPT = Path(__file__).with_name("go-tests.py")
SPEC = importlib.util.spec_from_file_location("go_tests", SCRIPT)
GO = importlib.util.module_from_spec(SPEC)
sys.modules[SPEC.name] = GO
SPEC.loader.exec_module(GO)


class SelectionTests(unittest.TestCase):
    def test_every_recorded_and_new_name_has_one_owner(self):
        backup = GO.BACKUP
        ordinary = GO.MODULE + "/internal/whole"
        new = GO.MODULE + "/internal/new"
        recorded = {f"TestCase{i:03}": float(i % 7 + 1) for i in range(60)}
        durations = {backup: (200, recorded), ordinary: (50, {"TestWhole": 50})}
        packages = [backup, ordinary, new]
        plan = GO.pack(GO.units_for(packages, durations))
        self.assertEqual(plan, GO.pack(GO.units_for(reversed(packages), durations)))
        calls = [call for units in plan for call in GO.invocations(units, durations)]
        names = {backup: [*recorded, "TestCase000", "TestCase000Suffix", "ExampleNew", "FuzzNew"],
                 ordinary: ["TestWhole", "TestNewInWhole"], new: ["TestNew"]}
        for package, inventory in names.items():
            for name in inventory:
                count = sum(c.package == package and re.search(c.run, name) is not None and
                            not (c.skip and re.fullmatch(c.skip, name)) for c in calls)
                self.assertEqual(count, 1, (package, name))
        self.assertEqual(sum(c.remainder for c in calls), 1)

    def test_declared_new_tests_spread_and_each_runs_once(self):
        backup = GO.BACKUP
        recorded = {f"TestCase{i:03}": 20.0 for i in range(60)}
        added = {f"TestAdded{i:02}" for i in range(40)}
        durations = GO.with_declared({backup: (1200, recorded)}, lambda package: set(recorded) | added)
        self.assertEqual({n: durations[backup][1][n] for n in added}, {n: 20.0 for n in added})
        self.assertEqual(durations[backup][0], 1200 + 40 * 20.0)
        plan = GO.pack(GO.units_for([backup], durations))
        calls = [call for units in plan for call in GO.invocations(units, durations)]
        for name in [*recorded, *added, "TestUndeclared"]:
            count = sum(re.search(c.run, name) is not None and not (c.skip and re.fullmatch(c.skip, name)) for c in calls)
            self.assertEqual(count, 1, name)
        # The forty new tests no longer share one call.
        self.assertLess(max(c.seconds for c in calls), 40 * 20.0)

    def test_declared_tests_reads_package_sources(self):
        with tempfile.TemporaryDirectory() as root, mock.patch.object(GO, "ROOT", Path(root)):
            package = Path(root, "internal/pkg")
            package.mkdir(parents=True)
            package.joinpath("a_test.go").write_text("func TestMain(m *testing.M) {}\nfunc TestOne(t *testing.T) {}\nfunc Testing(t *testing.T) {}\n  func TestIndented() {}\nfunc ExampleOne() {}\nfunc FuzzOne(f *testing.F) {}\n")
            package.joinpath("a.go").write_text("func TestNotATestFile(t *testing.T) {}\n")
            self.assertEqual(GO.declared_tests(GO.MODULE + "/internal/pkg"), {"TestOne", "ExampleOne", "FuzzOne"})
            self.assertEqual(GO.declared_tests(GO.MODULE + "/internal/missing"), set())

    def test_remainder_and_its_recorded_names_share_one_invocation(self):
        durations = {GO.BACKUP: (15, {"TestA": 1, "TestB": 4})}
        units = list(GO.units_for([GO.BACKUP], durations))
        call, = GO.invocations([units[0], units[2]], durations)
        self.assertEqual(call.run, ".")
        self.assertEqual(call.skip, "^(TestB)$")
        self.assertEqual(call.timeout, "30m")
        ordinary, = GO.invocations([GO.Unit(GO.MODULE + "/internal/reviews", 1)], {})
        self.assertEqual(ordinary.timeout, "20m")
        self.assertEqual(call.command("go")[:6], ["go", "test", "-race", "-p=1", "-count=1", "-json"])

    def test_ordinary_budget_exclusions_do_not_drop_other_race_tests(self):
        budget = GO.ordinary_budget_tests()
        self.assertIn("TestCurrentSummaryBulkObservationReplacementUsesOrdinaryWriteBudget", budget)
        package = GO.MODULE + "/internal/reviews"
        unsharded = GO.MODULE + "/internal/coordimport"
        omitted = "TestCurrentSummaryBulkObservationReplacementUsesOrdinaryWriteBudget"
        durations = {package: (20, {omitted: 15, "TestRegular": 1})}
        units = list(GO.units_for([package, unsharded], durations, budget))
        self.assertNotIn(omitted, [u.test for u in units])
        calls = GO.invocations(units, durations, budget)
        for name in (package, unsharded):
            call, = [c for c in calls if c.package == name]
            self.assertIsNotNone(re.fullmatch(call.skip, omitted))
            self.assertIsNone(re.fullmatch(call.skip, omitted + "Other"))
            self.assertIsNotNone(re.search(call.run, "TestRegular"))

    def test_package_inventory_refuses_empty_invalid_and_duplicate_inputs(self):
        for raw in ["", "other.example/package\n", f"{GO.MODULE}/cmd/fcd\n{GO.MODULE}/cmd/fcd\n"]:
            with self.subTest(inventory=raw), mock.patch.object(GO.subprocess, "check_output", return_value=raw):
                with self.assertRaisesRegex(ValueError, "Go package inventory"):
                    GO.packages_from("go")

    def test_record_only_refreshes_from_complete_shard_evidence(self):
        with tempfile.TemporaryDirectory() as directory:
            source = Path(directory)
            output = source / "durations"
            case = {"Package": GO.BACKUP, "Action": "pass", "Elapsed": 1, "Test": "TestSameName"}
            package = {"Package": GO.BACKUP, "Action": "pass", "Elapsed": 2}
            for shard in range(GO.SHARDS - 1):
                (source / f"shard-{shard}.json").write_text(json.dumps(package) + "\n")
            with self.assertRaisesRegex(ValueError, "timing files"):
                GO.record(source, output, 1234)
            last = source / f"shard-{GO.SHARDS - 1}.json"
            last.write_text(json.dumps({**case, "Action": "fail"}) + "\n")
            with self.assertRaisesRegex(ValueError, "failed timing evidence"):
                GO.record(source, output, 1234)
            self.assertFalse(output.exists())
            last.write_text("\n".join(map(json.dumps, [case, case, package])) + "\n")
            self.assertIsNone(GO.record(source, output, 1234))
            self.assertEqual(GO.load_durations(output),
                             {GO.BACKUP: (GO.SHARDS * 2, {"TestSameName": 2})})

    @unittest.skipUnless(shutil.which(os.environ.get("GO", "go")), "go is not installed")
    def test_go_runs_remainder_and_propagates_failure(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "go.mod").write_text(f"module {GO.MODULE}\n\ngo 1.27\n")
            (root / "go_test.go").write_text("""package example

import "testing"

func TestKnown(t *testing.T) { t.Fatal("known case failure") }
func TestNew(t *testing.T) { t.Log("remainder case passed") }
""")
            passed_logs = root / "passed"
            failed_logs = root / "failed"
            picked = GO.Call(GO.MODULE, "^(TestKnown)$", "", 1, False)
            rest = GO.Call(GO.MODULE, ".", "^(TestKnown)$", 1, True)
            output = io.StringIO()
            go = os.environ.get("GO", "go")
            with mock.patch.object(GO, "ROOT", root), contextlib.redirect_stdout(output):
                self.assertEqual(GO.run_shard(go, [rest], passed_logs), 0)
                self.assertEqual(GO.run_shard(go, [picked], failed_logs), 1)
            self.assertIn("known case failure", output.getvalue())
            for logs, test, action in ((passed_logs, "TestNew", "pass"), (failed_logs, "TestKnown", "fail")):
                log, = logs.glob("*.json")
                events = [json.loads(line) for line in log.read_text().splitlines()]
                self.assertEqual([(e["Test"], e["Action"]) for e in events if "Test" in e], [(test, action)])

    def test_workflow_has_every_slice_and_requires_each_independent_job(self):
        workflow = (ROOT / ".github/workflows/ci.yml").read_text()
        matrix = re.search(r"^        shard: \[([^\]]+)\]$", workflow, re.MULTILINE)
        self.assertIsNotNone(matrix, "Explicit matrix inventory is required")
        actual = [name.strip() for name in matrix[1].split(",")]
        self.assertEqual(len(actual), len(set(actual)))
        self.assertEqual(set(actual), set(map(str, range(GO.SHARDS))))
        jobs = set(re.findall(r"^  ([\w-]+):$", workflow.split("\njobs:\n", 1)[1], re.MULTILINE))
        self.assertEqual(jobs, {"changes", "static", "linux", "qualification", "native-smoke", "validate"})
        gate = workflow.split("\n  validate:\n", 1)[1]
        needs = re.search(r"^    needs: \[([^\]]+)\]$", gate, re.MULTILINE)
        self.assertIsNotNone(needs)
        required = {name.strip() for name in needs[1].split(",")}
        self.assertEqual(required, jobs - {"validate"})
        for job in required:
            self.assertIn("needs." + job + ".result", gate)
        self.assertIn("if: ${{ always() }}", gate)
        self.assertIn("fail-fast: false", workflow)
        static = workflow.split("\n  static:\n", 1)[1].split("\n  linux:\n", 1)[0]
        linux = workflow.split("\n  linux:\n", 1)[1].split("\n  qualification:\n", 1)[0]
        self.assertEqual(len(re.findall(r"^        run: make vet$", static, re.MULTILINE)), 1)
        self.assertIn('run: python3 tools/ci/go-tests.py run --shard "$SHARD"', linux)
        self.assertNotIn("vet", linux)
        self.assertIn("run: make workflow-check ci-selection-check fmt-check docs-check browser-check", workflow)
        for command in ["make build", "make smoke", "make browser-smoke", 'make offsite-smoke RCLONE="$RUNNER_TEMP/rclone"']:
            self.assertIn("run: " + command, workflow)
        makefile = (ROOT / "Makefile").read_text()
        self.assertIn("test: test-race\n\t$(MAKE) vet", makefile)
        self.assertIn("GO_TEST_TIMEOUT ?= 20m", makefile)
        self.assertIn("test -race -p=2 -timeout='$(GO_TEST_TIMEOUT)' -run '$(GO_TEST_RUN)' $(GO_TEST_PACKAGES)", makefile)
        self.assertIn("GO_TEST_PACKAGES ?= ./...", makefile)
        self.assertIn("GO_TEST_RUN ?= .", makefile)
        self.assertIn(" -skip '^($(ORDINARY_BUDGET_TESTS))$$'", makefile)
        budget_target = makefile.split("\ntest-budgets:\n", 1)[1].split("\nvet:\n", 1)[0]
        for test in re.search(r"(?m)^ORDINARY_BUDGET_TESTS := (.+)$", makefile)[1].split("|"):
            self.assertRegex(test, r"^\$\([A-Z_]+\)$")
            self.assertIn(test, budget_target)
        qualification = workflow.split("\n  qualification:\n", 1)[1].split("\n  native-smoke:\n", 1)[0]
        self.assertIn("run: make test-budgets", qualification)
        self.assertNotIn("cache: true", workflow)
        # Only the selector reads earlier Actions runs, and only that.
        body = workflow.split("\njobs:\n", 1)[1]
        selector, checks = body.split("\n  static:\n", 1)
        self.assertEqual(selector.count("permissions:"), 1)
        self.assertIn("    permissions:\n      contents: read\n      actions: read\n    outputs:", selector)
        self.assertNotIn("permissions:", checks)
        self.assertNotIn("website_only", workflow)
        self.assertNotIn("secrets.", workflow)

    def test_validate_refuses_every_non_success_family_result(self):
        workflow = (ROOT / ".github/workflows/ci.yml").read_text()
        gate = workflow.split("\n  validate:\n", 1)[1]
        script = gate.split("        run: |\n", 1)[1]
        env = dict(CHANGES_RESULT="success", STATIC_RESULT="success", LINUX_RESULT="success", QUALIFICATION_RESULT="success", NATIVE_RESULT="success", DOCS_ONLY="false")
        def accepted(values):
            return subprocess.run(["bash", "-e", "-c", script], env=values, capture_output=True).returncode == 0
        self.assertTrue(accepted(env))
        for family in [name for name in env if name.endswith("_RESULT")]:
            for outcome in ["failure", "cancelled", "skipped", "", "timed_out", "neutral"]:
                with self.subTest(family=family, outcome=outcome):
                    self.assertFalse(accepted(env | {family: outcome}))



if __name__ == "__main__":
    unittest.main()
