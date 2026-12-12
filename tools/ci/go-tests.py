#!/usr/bin/env python3
"""Plan and run Go tests as duration-balanced slices on concurrent workers.

Most FireController tests do not call t.Parallel, so one `go test` process
uses about one core. This tool packs whole packages, or the individual
top-level tests of long packages, into bins by recorded duration and runs one
`go test` process per worker at a time. CI uses it for each race shard and
local checks use it to fill every core. See tools/ci/README.md.
"""
import argparse
import concurrent.futures
import importlib
import json
import math
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
PREFIX = "github.com/FireController-FireDevOps/FireController/"
DURATIONS = Path(__file__).with_name("go-test-durations.json")
# Unrecorded packages and the unrecorded tests of a split package are planned
# with these estimates. They still run; only their placement is approximate.
UNKNOWN_PACKAGE_SECONDS = 30.0
UNKNOWN_TESTS_SECONDS = 10.0
NAME = re.compile(r"(?:Test|Example|Fuzz)\w*")
PACKAGE_NAME = re.compile(r"[\w./-]+", re.ASCII)
NONSPACE = re.compile(r"\S")
# Local runs keep test temp files (mostly SQLite stores, fsync-heavy) in RAM:
# on the WSL disk two SQLite-heavy packages took 35-106 s, on tmpfs about 5 s.
SHM = Path("/dev/shm")
SHM_PREFIX = "fc-go-tests-"
SHM_MIN_FREE = 1536 << 20  # use RAM only while this much tmpfs stays free
SHM_RUN_CAP = 1 << 30  # new calls fall back to disk once a run holds this much
STALE_SECONDS = 24 * 3600


def anchored(names):
    return "^(" + "|".join(re.escape(name) for name in sorted(set(names))) + ")$"


def load_durations(path=DURATIONS):
    try:
        raw = json.loads(Path(path).read_text(encoding="utf-8"))
    except FileNotFoundError:
        return {}
    packages = raw.get("packages", {})
    result = {}
    for package, record in packages.items():
        tests = {name: float(seconds) for name, seconds in record.get("tests", {}).items() if NAME.fullmatch(name)}
        result[PREFIX + package] = {"seconds": float(record.get("seconds", sum(tests.values()))), "tests": tests}
    return result


DECLARED = re.compile(r"^func ((?:Test|Example|Fuzz)(?:[^a-z\W]\w*)?)\(", re.M)


def declared_tests(package):
    """Top-level test names declared in a package's _test.go files."""
    directory = ROOT / package.removeprefix(PREFIX) if package.startswith(PREFIX) else ROOT
    names = set()
    for path in sorted(directory.glob("*_test.go")):
        names.update(DECLARED.findall(path.read_text(encoding="utf-8")))
    names.discard("TestMain")
    return names


def units_for(packages, durations, bins, declared=declared_tests):
    """Return planning units: whole packages, or one test of a split package.

    A package is split when it alone would take more than half a bin. Its
    recorded tests become separate units. Tests its source declares that the
    record does not name yet (a slice or PR adding tests) also become separate
    units, each estimated at the package's mean recorded test time, so a batch
    of new tests spreads across bins instead of landing in one call. One
    remainder unit still runs every test neither list names, so nothing is
    left out.
    """
    total = sum(durations.get(p, {}).get("seconds", UNKNOWN_PACKAGE_SECONDS) for p in packages)
    target = total / bins
    units = []
    for package in packages:
        record = durations.get(package)
        if record is None:
            units.append({"package": package, "seconds": UNKNOWN_PACKAGE_SECONDS})
        elif bins > 1 and record["seconds"] > target / 2 and len(record["tests"]) > 1:
            for name, seconds in record["tests"].items():
                units.append({"package": package, "test": name, "seconds": seconds})
            mean = max(sum(record["tests"].values()) / len(record["tests"]), UNKNOWN_TESTS_SECONDS)
            new = sorted(declared(package) - set(record["tests"]))
            for name in new:
                units.append({"package": package, "test": name, "seconds": mean})
            units.append({"package": package, "remainder": sorted(set(record["tests"]).union(new)), "seconds": UNKNOWN_TESTS_SECONDS})
        else:
            units.append({"package": package, "seconds": record["seconds"]})
    return units


def pack(units, bins):
    """Longest-processing-time-first: deterministic and near-balanced."""
    def key(unit):
        return (-unit["seconds"], unit["package"], unit.get("test", ""), "remainder" in unit)
    loads = [0.0] * bins
    result = [[] for _ in range(bins)]
    for unit in sorted(units, key=key):
        index = min(range(bins), key=lambda i: (loads[i], i))
        result[index].append(unit)
        loads[index] += unit["seconds"]
    return result


def invocations(units, skip, package_skip=None):
    """Merge one bin's units into `go test` calls: one per package and kind.

    package_skip adds exact top-level names to every call of that package.
    """
    package_skip = package_skip or {}
    whole, tests, rest = {}, {}, {}
    for unit in units:
        package = unit["package"]
        if "test" in unit:
            entry = tests.setdefault(package, [0.0, []])
            entry[1].append(unit["test"])
        elif "remainder" in unit:
            entry = rest.setdefault(package, [0.0, unit["remainder"]])
        else:
            entry = whole.setdefault(package, [0.0, None])
        entry[0] += unit["seconds"]
    def skips(package, *names):
        return sorted(set(skip).union(package_skip.get(package, ()), *names))

    calls = []
    for package, (seconds, _) in whole.items():
        calls.append({"package": package, "run": ".", "skip": skips(package), "seconds": seconds})
    for package, (seconds, names) in tests.items():
        calls.append({"package": package, "run": anchored(names), "skip": skips(package), "seconds": seconds})
    for package, (seconds, known) in rest.items():
        calls.append({"package": package, "run": ".", "skip": skips(package, known), "seconds": seconds, "remainder": True})
    # Remainders hold unrecorded tests whose real length is unknown; run them
    # first so a long one does not finish alone after every other call.
    return sorted(calls, key=lambda call: (not call.get("remainder"), -call["seconds"], call["package"], call["run"]))


def predeploy_split(packages, durations, changed, slow, race):
    """Split check-predeploy between a plain and a race run.

    In changed packages, tests recorded at `slow` race seconds or more run
    without race instrumentation and every other test runs with it.
    Unchanged packages run whole in the plain run only. Returns this run's
    packages, planning durations, per-package extra skips and extra
    single-test units.
    """
    changed = set(changed)
    slow_names = {p: sorted(n for n, s in durations.get(p, {}).get("tests", {}).items() if s >= slow) for p in changed}
    if race:
        selected = [p for p in packages if p in changed]
        adjusted = dict(durations)
        for p in selected:
            if slow_names[p]:
                record = durations[p]
                tests = {n: s for n, s in record["tests"].items() if n not in slow_names[p]}
                adjusted[p] = {"seconds": max(0.0, record["seconds"] - sum(record["tests"][n] for n in slow_names[p])), "tests": tests}
        return selected, adjusted, {p: names for p, names in slow_names.items() if names}, []
    selected = [p for p in packages if p not in changed]
    units = [{"package": p, "test": n, "seconds": durations[p]["tests"][n]} for p in packages if p in changed for n in slow_names[p]]
    return selected, durations, {}, units


def go_packages(go, patterns, race=False):
    output = subprocess.run([go, "list", *(["-race"] if race else []), *patterns],
                            cwd=ROOT, check=True, capture_output=True, text=True).stdout
    packages = output.split()
    if not packages or len(packages) != len(set(packages)) or any(not p.startswith(PREFIX) for p in packages):
        raise ValueError("invalid or duplicate Go package inventory")
    return packages


def changed_packages(go, packages, base):
    """Packages whose directory has changes since base, including uncommitted work."""
    def lines(*args):
        return subprocess.run(["git", *args], cwd=ROOT, check=True, capture_output=True, text=True).stdout.splitlines()
    files = set(lines("diff", "--name-only", base)) | set(lines("ls-files", "--others", "--exclude-standard"))
    if {"go.mod", "go.sum"} & files:
        return packages
    dirs = {str(Path(name).parent) for name in files}
    selected = []
    for package in packages:
        relative = package[len(PREFIX):]
        if any(d == relative or d.startswith(relative + "/testdata") for d in dirs):
            selected.append(package)
    return selected


def race_inventory(go, root):
    """Ordinary packages and their active sources, embeds and imports for Linux CI."""
    fields = ("GoFiles", "CgoFiles", "TestGoFiles", "XTestGoFiles", "EmbedFiles", "TestEmbedFiles", "XTestEmbedFiles")
    output = subprocess.check_output(
        [go, "list", "-mod=readonly", "-race", "-json", "./..."],
        cwd=root, text=True, timeout=70,
    )
    packages, owners = {}, {}
    decode = json.JSONDecoder().raw_decode
    offset = 0
    while (start := NONSPACE.search(output, offset)) is not None:
        record, offset = decode(output, start.start())
        package = record["ImportPath"]
        if not package.startswith(PREFIX) or not PACKAGE_NAME.fullmatch(package) or package in packages:
            raise ValueError("invalid or duplicate Go package")
        directory = Path(record["Dir"]).relative_to(root)
        packages[package] = set().union(*(record.get(field) or () for field in ("Imports", "TestImports", "XTestImports")))
        for field in fields:
            for name in record.get(field) or ():
                owners.setdefault((directory / name).as_posix(), set()).add(package)
    if not packages:
        raise ValueError("empty Go package inventory")
    return packages, owners


def affected_packages(changes, before, after, docs_eligible):
    old_packages, old_owners = before
    new_packages, new_owners = after
    selected = set()
    for status, path in changes:
        if status in ("A", "M") and docs_eligible(path):
            continue
        if path.startswith((".github/", "tools/", "webapp/", "internal/webui/assets/")):
            raise ValueError(f"shared build or CI input changed: {path!r}")
        if (status not in ("A", "M", "D")
                or status != "A" and path not in old_owners
                or status != "D" and path not in new_owners):
            raise ValueError(f"no exact race package mapping for {path!r}")
        selected.update(old_owners.get(path, ()))
        selected.update(new_owners.get(path, ()))
    if not selected:
        raise ValueError("no affected Go packages")
    reverse = {}
    for graph in (old_packages, new_packages):
        for package, imports in graph.items():
            for imported in imports:
                reverse.setdefault(imported, set()).add(package)
    pending = list(selected)
    while pending:
        dependents = reverse.get(pending.pop(), set()) - selected
        selected.update(dependents)
        pending.extend(dependents)
    if not selected <= new_packages.keys():
        raise ValueError("a selected package was removed")
    return sorted(selected)


def pr_race_scope(go, base, head, pr_head, max_shards):
    """Print a complete scoped matrix or fail so CI uses its full matrix."""
    checks = importlib.import_module("development-checks")

    def git(*args):
        return subprocess.check_output(["git", *args], cwd=ROOT, text=True, timeout=30).strip()

    if not all(re.fullmatch(r"[0-9a-f]{40}", sha) for sha in (base, head, pr_head)):
        raise ValueError("missing exact comparison")
    # A shallow Actions checkout hides parents from git log/show.
    headers = git("cat-file", "commit", head).split("\n\n", 1)[0].splitlines()
    parents = [line.removeprefix("parent ") for line in headers if line.startswith("parent ")]
    if git("rev-parse", "HEAD") != head or parents != [base, pr_head]:
        raise ValueError("checkout is not the expected PR merge")
    changes = checks.diff(base, head, cwd=ROOT)
    if any(path in ("go.mod", "go.sum") for _, path in changes):
        raise ValueError("Go module inputs changed")
    with tempfile.TemporaryDirectory(prefix="fc-race-base-") as directory:
        git("worktree", "add", "--quiet", "--detach", directory, base)
        try:
            before = race_inventory(go, Path(directory))
            after = race_inventory(go, ROOT)
        finally:
            git("worktree", "remove", "--force", directory)
    selected = affected_packages(changes, before, after, checks.docs_eligible)
    if len(selected) == len(after[0]):
        raise ValueError("the affected packages cover the full suite")
    durations = load_durations()
    seconds = sum(durations.get(p, {}).get("seconds", UNKNOWN_PACKAGE_SECONDS) for p in selected)
    shards = min(max_shards, max(1, math.ceil(seconds / 480)))
    if not all(pack(units_for(selected, durations, shards), shards)):
        raise ValueError("the scoped race matrix contains an empty shard")
    print("packages=" + " ".join(selected))
    print("shards=" + json.dumps(list(range(shards)), separators=(",", ":")))


class TempPlacement:
    """Choose each go test call's TMPDIR: a per-run tmpfs directory while it
    has room, otherwise the default disk temp directory. CI (CI=true) always
    uses the default."""

    def __init__(self, enabled=True, shm=SHM, min_free=SHM_MIN_FREE, cap=SHM_RUN_CAP):
        self.shm, self.min_free, self.cap = shm, min_free, cap
        self.dir = None
        if enabled and os.environ.get("CI") != "true" and shm.is_dir() and os.access(shm, os.W_OK):
            clean_stale_runs(shm)
            if self.free() >= min_free:
                self.dir = Path(tempfile.mkdtemp(prefix=f"{SHM_PREFIX}{os.getpid()}-", dir=shm))

    def free(self):
        stats = os.statvfs(self.shm)
        return stats.f_bavail * stats.f_frsize

    def env(self):
        """Environment for the next call, or None for the inherited one."""
        if self.dir is None or directory_bytes(self.dir) >= self.cap or self.free() < self.min_free:
            return None
        # go test gives the test binary GOTMPDIR as its TMPDIR when GOTMPDIR is
        # set, so the go command's short-lived link directory shares the run
        # directory (and its cap) with the test files.
        env = {**os.environ, "TMPDIR": str(self.dir)}
        env.pop("GOTMPDIR", None)
        return env

    def close(self):
        if self.dir is not None:
            shutil.rmtree(self.dir, ignore_errors=True)
            self.dir = None


def directory_bytes(path):
    total = 0
    for root, _, files in os.walk(path):
        for name in files:
            try:
                total += os.lstat(os.path.join(root, name)).st_size
            except OSError:
                pass
    return total


def pid_alive(pid):
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except PermissionError:
        return True
    return True


def clean_stale_runs(shm=SHM):
    """Remove tmpfs directories of runs that are no longer alive (a killed run cannot clean up)."""
    for entry in shm.glob(SHM_PREFIX + "*"):
        match = re.fullmatch(re.escape(SHM_PREFIX) + r"(\d+)-.*", entry.name)
        if match and entry.is_dir() and not entry.is_symlink() and entry.stat().st_uid == os.getuid() and not pid_alive(int(match[1])):
            shutil.rmtree(entry, ignore_errors=True)


def clean_stale_temp(root=None, now=None, age=STALE_SECONDS):
    """Remove this user's Test* and go-build* temp leftovers older than a day."""
    root = Path(root or tempfile.gettempdir())
    now = time.time() if now is None else now
    removed = 0
    for pattern in ("Test*", "go-build*"):
        for entry in root.glob(pattern):
            try:
                info = entry.lstat()
            except OSError:
                continue
            if entry.is_dir() and not entry.is_symlink() and info.st_uid == os.getuid() and now - info.st_mtime > age:
                shutil.rmtree(entry, ignore_errors=True)
                removed += 1
    return removed


def run_call(go, call, race, timeout, log_dir, index, cache=False, env=None):
    command = [go, "test", "-json", *([] if cache else ["-count=1"]), f"-timeout={timeout}", "-run", call["run"]]
    if race:
        command.append("-race")
    if call["skip"]:
        command += ["-skip", anchored(call["skip"])]
    command.append(call["package"])
    log = Path(log_dir) / f"{index:04}.json"
    started = time.monotonic()
    with log.open("w", encoding="utf-8") as output:
        code = subprocess.run(command, cwd=ROOT, stdout=output, stderr=subprocess.STDOUT, env=env).returncode
    return code, time.monotonic() - started, log


# A call whose failures look like a real breakage is not retried.
RETRY_MAX_TESTS = 5


def failed_tests(log):
    """Top-level test names that failed in a go test -json log."""
    names = set()
    for line in log.read_text(encoding="utf-8", errors="replace").splitlines():
        try:
            event = json.loads(line)
        except json.JSONDecodeError:
            continue
        test = event.get("Test")
        if event.get("Action") == "fail" and test and "/" not in test and NAME.fullmatch(test):
            names.add(test)
    return sorted(names)


def failure_text(log):
    """Plain go test output for a failed call, from its JSON events."""
    text = []
    for line in log.read_text(encoding="utf-8", errors="replace").splitlines():
        try:
            event = json.loads(line)
        except json.JSONDecodeError:
            text.append(line + "\n")
            continue
        if event.get("Action") == "output":
            text.append(event.get("Output", ""))
    return "".join(text)


def record(log_dir, path=DURATIONS):
    """Merge top-level test and package durations from JSON logs into the file."""
    try:
        existing = json.loads(Path(path).read_text(encoding="utf-8"))
    except FileNotFoundError:
        existing = {"packages": {}}
    packages = existing.setdefault("packages", {})
    observed = {}
    for log in sorted(Path(log_dir).glob("*.json")):
        for line in log.read_text(encoding="utf-8", errors="replace").splitlines():
            try:
                event = json.loads(line)
            except json.JSONDecodeError:
                continue
            package, test, action = event.get("Package", ""), event.get("Test"), event.get("Action")
            if not package.startswith(PREFIX) or action not in ("pass", "fail", "skip") or "Elapsed" not in event:
                continue
            entry = observed.setdefault(package[len(PREFIX):], {"seconds": 0.0, "tests": {}})
            if test is None:
                entry["seconds"] += event["Elapsed"]
            elif "/" not in test:
                entry["tests"][test] = round(entry["tests"].get(test, 0.0) + event["Elapsed"], 2)
    for package, entry in observed.items():
        current = packages.setdefault(package, {"seconds": 0.0, "tests": {}})
        current["tests"].update(entry["tests"])
        # Split runs report each call separately; keep the larger whole figure.
        current["seconds"] = round(max(entry["seconds"], sum(current["tests"].values())), 2)
    existing["packages"] = dict(sorted(packages.items()))
    Path(path).write_text(json.dumps(existing, indent=1, sort_keys=True) + "\n", encoding="utf-8")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    plan_parser = sub.add_parser("plan", help="print the calls one shard would run")
    scope_parser = sub.add_parser("pr-race-scope", help="select race packages and shards for an exact PR merge")
    scope_parser.add_argument("--base", required=True)
    scope_parser.add_argument("--head", required=True, help="tested merge commit")
    scope_parser.add_argument("--pr-head", required=True, help="pull request head commit")
    scope_parser.add_argument("--max-shards", type=int, required=True)
    run_parser = sub.add_parser("run", help="run a shard's calls on concurrent workers")
    record_parser = sub.add_parser("record", help="merge go test -json timing logs (*.json in a directory) into the durations file")
    record_parser.add_argument("logs", type=Path)
    record_parser.add_argument("--durations", type=Path, default=DURATIONS)
    for p in (plan_parser, run_parser):
        p.add_argument("--packages", default="./...", help="go list patterns, space separated")
        p.add_argument("--shards", type=int, default=1)
        p.add_argument("--shard", type=int, default=0)
        p.add_argument("--jobs", type=int, default=0, help="concurrent go test processes (default: CPU count, at most 8)")
        p.add_argument("--race", action=argparse.BooleanOptionalAction, default=True)
        p.add_argument("--run", default=".", help="custom -run filter; disables test splitting")
        p.add_argument("--skip", default="", help="exact top-level test names to skip, separated by |")
        p.add_argument("--changed-since", metavar="REF", help="only packages with changes since REF, including uncommitted work")
        p.add_argument("--durations", type=Path, default=DURATIONS)
        p.add_argument("--predeploy-base", metavar="REF", help="check-predeploy split: with --race, changed packages minus slow tests; with --no-race, unchanged packages plus the slow tests of changed ones")
        p.add_argument("--slow-seconds", type=float, default=10.0, help="recorded race seconds from which --predeploy-base runs a test without race")
    run_parser.add_argument("--timeout", default="20m")
    run_parser.add_argument("--keep-logs", type=Path, help="write go test -json logs here")
    run_parser.add_argument("--record", action="store_true", help="update the durations file from this run")
    run_parser.add_argument("--cache", action="store_true", help="allow go test result caching (local reruns); CI always runs fresh")
    run_parser.add_argument("--retry-failed", action="store_true", help="rerun each failed test once; report one that then passes as flaky instead of failing (local checks only)")
    run_parser.add_argument("--disk-temp", action="store_true", help="keep test temp files on disk instead of a capped tmpfs directory")
    args = parser.parse_args()
    if args.command == "record":
        record(args.logs, args.durations)
        return 0
    go = os.environ.get("GO", "go")
    if args.command == "pr-race-scope":
        try:
            pr_race_scope(go, args.base, args.head, args.pr_head, args.max_shards)
        except (OSError, subprocess.SubprocessError, ValueError, TypeError, KeyError) as e:
            print(f"Full race suite selected: {e}", file=sys.stderr)
            return 1
        return 0
    if args.shards < 1 or not 0 <= args.shard < args.shards:
        parser.error("invalid shard selection")
    jobs = args.jobs or min(8, os.cpu_count() or 1)
    skip = [name for name in args.skip.split("|") if name]
    if any(not NAME.fullmatch(name) for name in skip):
        parser.error("--skip takes exact top-level test names")
    if args.predeploy_base and (args.changed_since or args.run != "." or args.shards != 1):
        parser.error("--predeploy-base excludes --changed-since, --run and sharding")
    packages = go_packages(go, args.packages.split(), race=args.race)
    if args.changed_since:
        packages = changed_packages(go, packages, args.changed_since)
        if not packages:
            print("No Go packages changed since " + args.changed_since)
            return 0
    durations = load_durations(args.durations)
    if args.run != ".":
        durations = {p: {"seconds": r["seconds"], "tests": {}} for p, r in durations.items()}
    package_skip, extra_units = {}, []
    if args.predeploy_base:
        changed = changed_packages(go, packages, args.predeploy_base)
        packages, durations, package_skip, extra_units = predeploy_split(packages, durations, changed, args.slow_seconds, args.race)
        if not packages and not extra_units:
            print("No Go tests for this half of check-predeploy")
            return 0
    shard_units = pack(units_for(packages, durations, args.shards * jobs) + extra_units, args.shards)[args.shard]
    workers = [invocations(units, skip, package_skip) for units in pack(shard_units, jobs)]
    if args.run != ".":
        workers = [[dict(call, run=args.run) for call in calls] for calls in workers]
    if args.command == "plan":
        for index, calls in enumerate(workers):
            print(f"worker {index}: {sum(c['seconds'] for c in calls):.0f}s planned")
            for call in calls:
                print(f"  {call['package'][len(PREFIX):]} run={call['run'][:80]} skip={len(call['skip'])} ~{call['seconds']:.0f}s")
        return 0
    if not any(workers):
        parser.error("empty shard")
    sys.path.insert(0, str(Path(__file__).resolve().parent))
    import machine_lock
    with machine_lock.held("go-tests.py " + " ".join(sys.argv[1:])):
        if os.environ.get("CI") != "true":
            clean_stale_temp()
        placement = TempPlacement(enabled=not args.disk_temp, shm=SHM)
        try:
            return run_workers(go, args, jobs, workers, skip, placement)
        finally:
            placement.close()


def run_workers(go, args, jobs, workers, skip, placement=None):
    mode = "race" if args.race else "plain"
    all_packages = sorted({call["package"] for calls in workers for call in calls})
    print(f"Building {len(all_packages)} {mode} test packages", flush=True)
    build = [go, "test", "-count=1", "-run", "^$", f"-p={jobs}", *(["-race"] if args.race else []), *all_packages]
    if subprocess.run(build, cwd=ROOT, stdout=subprocess.DEVNULL).returncode != 0:
        subprocess.run(build, cwd=ROOT)
        return 1
    temp_dir = None if args.keep_logs else Path(tempfile.mkdtemp(prefix="fc-go-tests-"))
    log_dir = args.keep_logs or temp_dir
    try:
        return run_logged(go, args, jobs, workers, skip, mode, log_dir, placement)
    finally:
        # Logs are only read during the run; a kept directory is the caller's.
        if temp_dir:
            shutil.rmtree(temp_dir, ignore_errors=True)


def run_logged(go, args, jobs, workers, skip, mode, log_dir, placement=None):
    log_dir.mkdir(parents=True, exist_ok=True)
    started = time.monotonic()
    failed = []
    counter = iter(range(1_000_000))

    def worker(calls):
        results = []
        for call in calls:
            env = placement.env() if placement else None
            code, seconds, log = run_call(go, call, args.race, args.timeout, log_dir, next(counter), args.cache, env)
            label = call["package"][len(PREFIX):] + ("" if call["run"] == "." and len(call["skip"]) <= len(skip) else " (slice)")
            print(f"{'ok  ' if code == 0 else 'FAIL'} {label} {seconds:.0f}s", flush=True)
            results.append((code, call, log))
        return results

    with concurrent.futures.ThreadPoolExecutor(max_workers=jobs) as pool:
        for results in pool.map(worker, workers):
            failed += [(call, log) for code, call, log in results if code != 0]
    # --retry-failed: run each failed test once more, alone. One that passes
    # is reported as flaky rather than failing the whole check; it is never
    # hidden. More than RETRY_MAX_TESTS failures in a call, or a failure with
    # no named test (build error, panic), are treated as real and not retried.
    flaky = []
    if args.retry_failed and failed:
        still = []
        for call, log in failed:
            names = failed_tests(log)
            if not names or len(names) > RETRY_MAX_TESTS:
                still.append((call, log))
                continue
            retry = dict(call, run=anchored(names), skip=skip)
            env = placement.env() if placement else None
            code, seconds, retry_log = run_call(go, retry, args.race, args.timeout, log_dir, next(counter), False, env)
            label = call["package"][len(PREFIX):]
            print(f"{'flaky' if code == 0 else 'FAIL '} retry {label} {' '.join(names)} {seconds:.0f}s", flush=True)
            if code == 0:
                flaky.append((call, log, names))
            else:
                still.append((call, retry_log))
        failed = still
    for call, log, names in flaky:
        print(f"\n--- flaky (failed, then passed on retry): {call['package']} {' '.join(names)}", flush=True)
        sys.stdout.write(failure_text(log))
    for call, log in failed:
        print(f"\n--- output of failed {call['package']} -run {call['run'][:200]}", flush=True)
        sys.stdout.write(failure_text(log))
    flaky_note = f", {len(flaky)} flaky (passed on retry)" if flaky else ""
    print(f"\n{mode} tests: {sum(map(len, workers)) - len(failed) - len(flaky)} calls passed{flaky_note}, {len(failed)} failed, {time.monotonic() - started:.0f}s on {jobs} workers")
    if args.record:
        record(log_dir, args.durations)
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
