#!/usr/bin/env python3
"""Queue heavy local work (full test runs, pre-deploy checks, deploys) on one machine.

Several agents often share one development machine. Running two race suites or
a race suite and a deploy build at once starves both, and deadline-bound tests
then fail for reasons that have nothing to do with the change under test.
Heavy entry points take one user-wide exclusive lock and wait for it; the
holder is printed while waiting. See tools/ci/README.md#machine-lock.

    python3 tools/ci/machine_lock.py run -- make check-predeploy-steps
    python3 tools/ci/machine_lock.py status

Nested heavy steps started under the holder (for example go-tests.py inside
`make check-predeploy`) reuse its lock instead of waiting on themselves. CI
(CI=true) never takes the lock. FIRECONTROLLER_MACHINE_LOCK=off disables it.
"""
import contextlib
import fcntl
import json
import os
import subprocess
import sys
import time
from pathlib import Path

ENV_HOLDER = "FIRECONTROLLER_MACHINE_LOCK_HOLDER"
ENV_SWITCH = "FIRECONTROLLER_MACHINE_LOCK"
ENV_PATH = "FIRECONTROLLER_MACHINE_LOCK_PATH"
REPORT_SECONDS = 60


def lock_path():
    configured = os.environ.get(ENV_PATH, "").strip()
    if configured:
        return Path(configured)
    cache = os.environ.get("XDG_CACHE_HOME", "").strip() or str(Path.home() / ".cache")
    return Path(cache) / "firecontroller" / "heavy-work.lock"


def disabled():
    return os.environ.get("CI", "").lower() == "true" or os.environ.get(ENV_SWITCH, "").lower() == "off"


def _ancestors():
    pid, seen = os.getpid(), set()
    while pid > 1 and pid not in seen:
        seen.add(pid)
        try:
            stat = Path(f"/proc/{pid}/stat").read_text()
        except OSError:
            break
        pid = int(stat[stat.rindex(")") + 2:].split()[1])
    return seen


def _inherited(path):
    """True when an ancestor process holds this exact lock file."""
    value = os.environ.get(ENV_HOLDER, "")
    holder, _, held = value.partition(":")
    if not holder.isdigit() or held != str(path):
        return False
    return int(holder) in _ancestors()


def _describe(meta):
    try:
        info = json.loads(meta.read_text())
    except (OSError, ValueError):
        return "holder unknown (no metadata yet)"
    return "pid {pid} since {started} in {cwd}: {command}".format(**{k: info.get(k, "?") for k in ("pid", "started", "cwd", "command")})


@contextlib.contextmanager
def held(label, out=sys.stderr):
    """Hold the machine lock for the duration of the block, waiting as long as needed."""
    path = lock_path()
    if disabled() or _inherited(path):
        yield
        return
    path.parent.mkdir(parents=True, exist_ok=True)
    meta = path.with_suffix(".json")
    with open(path, "a+") as handle:
        try:
            fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            started = time.monotonic()
            print(f"machine lock busy, waiting: {_describe(meta)}", file=out, flush=True)
            while True:
                try:
                    fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
                    break
                except BlockingIOError:
                    time.sleep(2)
                    waited = int(time.monotonic() - started)
                    if waited and waited % REPORT_SECONDS < 2:
                        print(f"machine lock still busy after {waited}s: {_describe(meta)}", file=out, flush=True)
            print(f"machine lock acquired after {int(time.monotonic() - started)}s", file=out, flush=True)
        info = {"pid": os.getpid(), "started": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), "cwd": os.getcwd(), "command": label}
        temp = meta.with_suffix(".json.tmp")
        temp.write_text(json.dumps(info) + "\n")
        temp.replace(meta)
        previous = os.environ.get(ENV_HOLDER)
        os.environ[ENV_HOLDER] = f"{os.getpid()}:{path}"
        try:
            yield
        finally:
            if previous is None:
                os.environ.pop(ENV_HOLDER, None)
            else:
                os.environ[ENV_HOLDER] = previous
            with contextlib.suppress(OSError):
                if json.loads(meta.read_text()).get("pid") == os.getpid():
                    meta.unlink()


def main(argv):
    if argv[:1] == ["status"]:
        path = lock_path()
        meta = path.with_suffix(".json")
        with open(path, "a+") if path.parent.exists() else contextlib.nullcontext() as handle:
            if handle is None:
                print("free")
                return 0
            try:
                fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
                print("free")
            except BlockingIOError:
                print("held: " + _describe(meta))
        return 0
    if argv[:1] != ["run"] or "--" not in argv or argv.index("--") + 1 >= len(argv):
        print(__doc__, file=sys.stderr)
        return 2
    command = argv[argv.index("--") + 1:]
    with held(" ".join(command)):
        return subprocess.run(command).returncode


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
