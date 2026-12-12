#!/usr/bin/env python3
"""Plan and run the main workflow's duration-balanced Go race shards."""
import argparse
import json
import math
import os
import re
import subprocess
import sys
from dataclasses import dataclass
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
DURATIONS = Path(__file__).with_name("go-test-durations.json")
MODULE = "github.com/benhook1013/FireController"
SHARDS = 12
BACKUP = MODULE + "/internal/backup"
# Only packages already sharded on main are eligible for test-level splitting.
SPLIT_PACKAGES = {MODULE + "/internal/" + p for p in ("backup", "reviewexec", "reviews", "reviewruntime")}
UNKNOWN_PACKAGE_SECONDS = 30.0
UNKNOWN_TESTS_SECONDS = 10.0
NAME = re.compile(r"(?:Test|Example|Fuzz)\w*")


def relative_package(package):
    return "." if package == MODULE else package.removeprefix(MODULE + "/")


def anchored(names):
    return "^(" + "|".join(re.escape(name) for name in sorted(names)) + ")$"


def duration(seconds):
    if not isinstance(seconds, (int, float)) or not math.isfinite(seconds) or seconds < 0:
        raise ValueError("invalid test duration")
    return seconds


def load_durations(path=DURATIONS):
    result = {}
    for name, entry in json.loads(path.read_text(encoding="utf-8"))["packages"].items():
        tests = {test: duration(seconds) for test, seconds in entry.get("tests", {}).items()}
        if any(not NAME.fullmatch(test) for test in tests):
            raise ValueError(f"invalid top-level test name in {name}")
        package = MODULE if name == "." else MODULE + "/" + name
        result[package] = (duration(entry["seconds"]), tests)
    return result


DECLARED = re.compile(r"^func ((?:Test|Example|Fuzz)(?:[^a-z\W]\w*)?)\(", re.M)


def declared_tests(package):
    """Top-level test names declared in a package's _test.go files."""
    directory = ROOT / relative_package(package)
    names = set()
    for path in sorted(directory.glob("*_test.go")):
        names.update(DECLARED.findall(path.read_text(encoding="utf-8")))
    names.discard("TestMain")
    return names


def with_declared(durations, declared=declared_tests):
    """Plan tests a split package declares but the record does not name yet.

    A slice that adds many tests (#139) would otherwise put all of them in the
    one remainder call at a ten-second estimate. Each new name is planned as
    its own unit at the package's mean recorded test time, so new tests
    spread across shards; the remainder still runs anything undeclared.
    """
    result = dict(durations)
    for package in SPLIT_PACKAGES:
        if package not in durations or not durations[package][1]:
            continue
        seconds, tests = durations[package]
        mean = max(sum(tests.values()) / len(tests), UNKNOWN_TESTS_SECONDS)
        new = sorted(declared(package) - set(tests))
        result[package] = (seconds + mean * len(new), {**tests, **{name: mean for name in new}})
    return result


@dataclass(frozen=True)
class Unit:
    package: str
    seconds: float
    test: str = ""
    remainder: bool = False


def ordinary_budget_tests(path=ROOT / "Makefile"):
    """Read the same exact-name exclusions as make test-race.

    The packaged qualification job executes these tests without race
    instrumentation and verifies every literal test name is discoverable.
    """
    assignments = dict(re.findall(r"(?m)^([A-Z_]+) := (.+)$", path.read_text(encoding="utf-8")))
    names = set()
    for value in assignments["ORDINARY_BUDGET_TESTS"].split("|"):
        match = re.fullmatch(r"\$\(([A-Z_]+)\)", value)
        if match is None or not NAME.fullmatch(assignments.get(match[1], "")):
            raise ValueError("invalid ordinary budget test name")
        name = assignments[match[1]]
        if name in names:
            raise ValueError("duplicate ordinary budget test name")
        names.add(name)
    return names


def units_for(packages, durations, ordinary=()):
    for package in packages:
        seconds, tests = durations.get(package, (UNKNOWN_PACKAGE_SECONDS, {}))
        if package in SPLIT_PACKAGES and tests:
            for test, test_seconds in tests.items():
                if test not in ordinary:
                    yield Unit(package, test_seconds, test)
            yield Unit(package, max(seconds - sum(tests.values()), UNKNOWN_TESTS_SECONDS), remainder=True)
        else:
            yield Unit(package, seconds)


def pack(units):
    """Use the develop planner's deterministic longest-processing-time-first rule."""
    loads = [0.0] * SHARDS
    bins = [[] for _ in loads]
    for unit in sorted(units, key=lambda u: (-u.seconds, u.package, u.test, u.remainder)):
        shard = min(range(SHARDS), key=lambda index: (loads[index], index))
        bins[shard].append(unit)
        loads[shard] += unit.seconds
    return bins


@dataclass(frozen=True)
class Call:
    package: str
    run: str
    skip: str
    seconds: float
    remainder: bool

    @property
    def timeout(self):
        # Preserve main's current backup headroom and other invocation deadlines.
        return "30m" if self.package == BACKUP else "20m"

    def command(self, go):
        command = [go, "test", "-race", "-p=1", "-count=1", "-json", "-timeout=" + self.timeout, "-run", self.run]
        if self.skip:
            command.extend(["-skip", self.skip])
        return command + [self.package]


def invocations(units, durations, ordinary=()):
    """Coalesce each package into one invocation per shard."""
    groups = {}
    for unit in units:
        groups.setdefault(unit.package, []).append(unit)
    calls = []
    for package, group in groups.items():
        selected = {unit.test for unit in group if unit.test}
        remainder = any(unit.remainder for unit in group)
        # The remainder runs every unrecorded test and any recorded test
        # assigned to its own shard. Only names assigned elsewhere are skipped.
        skip = set(durations[package][1]) - selected if remainder else set()
        if remainder or not selected:
            skip.update(ordinary)
        calls.append(Call(package, anchored(selected) if selected and not remainder else ".",
                          anchored(skip) if skip else "", sum(unit.seconds for unit in group), remainder))
    return sorted(calls, key=lambda c: (not c.remainder, -c.seconds, c.package))


def packages_from(go):
    packages = subprocess.check_output([go, "list", "./..."], cwd=ROOT, text=True).splitlines()
    if not packages or len(packages) != len(set(packages)) or any(
        p != MODULE and not p.startswith(MODULE + "/") for p in packages
    ):
        raise ValueError("empty, duplicate or unexpected Go package inventory")
    return packages


def read_event(line):
    try:
        event = json.loads(line)
        return event if isinstance(event, dict) else {}
    except json.JSONDecodeError:
        return {}


def run_shard(go, calls, log_dir):
    log_dir.mkdir(parents=True, exist_ok=True)
    failed = False
    for index, call in enumerate(calls):
        command = call.command(go)
        with (log_dir / f"{index:03}.json").open("w", encoding="utf-8") as log:
            with subprocess.Popen(command, cwd=ROOT, stdout=subprocess.PIPE, encoding="utf-8", errors="replace") as child:
                for line in child.stdout:
                    event = read_event(line)
                    if not event:
                        print(line, end="", flush=True)
                    elif "Output" in event:
                        print(event["Output"], end="", flush=True)
                    elif event.get("Action") in {"pass", "fail", "skip"} and "Elapsed" in event:
                        log.write(line)
                failed = child.wait() != 0 or failed
    return int(failed)


def record(directory, output, run_id):
    """Collect elapsed events from the 12 artifacts of one successful run."""
    logs = sorted(directory.glob("*.json"))
    if {log.name for log in logs} != {f"shard-{shard}.json" for shard in range(SHARDS)}:
        raise ValueError(f"expected {SHARDS} shard timing files from the same run")
    packages = {}
    for log in logs:
        if not log.stat().st_size:
            raise ValueError(f"empty shard timing file: {log.name}")
        for line in log.read_text(encoding="utf-8").splitlines():
            event = read_event(line)
            package, test = event.get("Package", ""), event.get("Test")
            if event.get("Action") not in {"pass", "skip"} or "Elapsed" not in event:
                raise ValueError(f"incomplete or failed timing evidence: {log.name}")
            if package != MODULE and not package.startswith(MODULE + "/"):
                raise ValueError(f"unknown package in {log.name}")
            entry = packages.setdefault(relative_package(package), {"seconds": 0.0})
            elapsed = duration(event["Elapsed"])
            if test is None:
                entry["seconds"] = round(entry["seconds"] + elapsed, 2)
            elif package in SPLIT_PACKAGES and NAME.fullmatch(test):
                # Multiple Go implementations of one name are one scheduling unit.
                tests = entry.setdefault("tests", {})
                tests[test] = round(tests.get(test, 0.0) + elapsed, 2)
    output.write_text(json.dumps({"source": f"main CI run {run_id}", "packages": packages},
                                 indent=1, sort_keys=True) + "\n", encoding="utf-8")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    for command in ("plan", "run"):
        shard = sub.add_parser(command)
        shard.add_argument("--shard", type=int, choices=range(SHARDS), required=True)
        if command == "run":
            shard.add_argument("--logs", type=Path, required=True)
    refresh = sub.add_parser("record")
    refresh.add_argument("directory", type=Path)
    refresh.add_argument("--run-id", type=int, required=True)
    args = parser.parse_args()
    try:
        if args.command == "record":
            record(args.directory, DURATIONS, args.run_id)
            return 0
        go = os.environ.get("GO", "go")
        durations = with_declared(load_durations())
        ordinary = ordinary_budget_tests()
        calls = invocations(pack(units_for(packages_from(go), durations, ordinary))[args.shard], durations, ordinary)
        if not calls:
            raise ValueError(f"empty Go race shard {args.shard}")
        if args.command == "plan":
            for call in calls:
                print(json.dumps(call.__dict__))
            return 0
        return run_shard(go, calls, args.logs)
    except (ValueError, KeyError, OSError, subprocess.CalledProcessError) as error:
        parser.exit(1, f"Go race planning failed: {error}\n")


if __name__ == "__main__":
    sys.exit(main())
