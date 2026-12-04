#!/usr/bin/env python3
"""Weekly restore proof: fetch the newest offsite bundle, inspect it, restore
it inactive into a scratch directory, check SQLite integrity and a few
representative reads, then delete the scratch copy and write a redacted
mirror for the daemon (--restore-proof-health-file).

The mirror holds only times, a state, a short reason code and the bundle
size. It never holds paths, provider names or credentials.
"""
import argparse
import datetime
import json
import os
import re
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import time

INSTANCE = re.compile(r"^instance_[0-9a-f]{32}$")
MIN_FREE_FACTOR = 3  # fetched archive + bundle + restored copy, with margin


def now():
    return datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%fZ").replace(".000000Z", "Z")


def stamp(value):
    """RFC 3339 with trimmed fraction, matching Go's RFC3339Nano output."""
    head, _, frac = value.rstrip("Z").partition(".")
    frac = frac.rstrip("0")
    return head + ("." + frac if frac else "") + "Z"


class Failure(Exception):
    def __init__(self, reason):
        super().__init__(reason)
        self.reason = reason


def read_mirror(path):
    try:
        with open(path, encoding="utf-8") as f:
            return json.load(f)
    except (OSError, ValueError):
        return {}


def write_mirror(path, uid, value):
    directory = os.path.dirname(path)
    fd, temp = tempfile.mkstemp(prefix=".restore-proof-", dir=directory)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            json.dump(value, f, separators=(",", ":"))
            f.write("\n")
            f.flush()
            os.fsync(f.fileno())
        os.chmod(temp, 0o600)
        if uid is not None:
            os.chown(temp, uid, uid)
        os.replace(temp, path)
    finally:
        if os.path.exists(temp):
            os.unlink(temp)


def fcd(binary, *args, timeout):
    result = subprocess.run([binary, *args], capture_output=True, text=True, timeout=timeout)
    if result.returncode != 0:
        try:
            code = json.loads(result.stderr.strip().splitlines()[-1])["error"]["code"]
        except (ValueError, KeyError, IndexError, TypeError):
            code = "command_failed"
        raise Failure(re.sub(r"[^a-z0-9_]", "_", str(code).lower())[:60] or "command_failed")
    return json.loads(result.stdout)


def tree_bytes(root):
    total = 0
    for base, _, files in os.walk(root):
        for name in files:
            try:
                total += os.lstat(os.path.join(base, name)).st_size
            except OSError:
                pass
    return total


def check_database(path):
    db = sqlite3.connect("file:" + path + "?mode=ro", uri=True)
    try:
        if db.execute("PRAGMA integrity_check").fetchone()[0] != "ok":
            raise Failure("integrity_check_failed")
        if db.execute("PRAGMA foreign_key_check").fetchone() is not None:
            raise Failure("foreign_key_check_failed")
        # Representative reads across coordination, access and review domains.
        jobs = db.execute("SELECT count(*) FROM jobs").fetchone()[0]
        db.execute("SELECT id,title,status FROM jobs ORDER BY updated_at DESC LIMIT 1").fetchall()
        db.execute("SELECT count(*) FROM grants").fetchone()
        db.execute("SELECT id,state,updated_at FROM review_operations ORDER BY updated_at DESC LIMIT 1").fetchall()
        if jobs < 1:
            raise Failure("restored_jobs_missing")
    except sqlite3.Error:
        raise Failure("representative_read_failed")
    finally:
        db.close()


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--fcd", help="fcd helper; default: the current helper generation")
    p.add_argument("--selector", default="/var/lib/firecontroller/operator-offsite-v1/helper-generation.json")
    p.add_argument("--releases", default="/var/lib/firecontroller/operator-offsite-v1/releases")
    p.add_argument("--config", required=True, help="one offsite destination configuration")
    p.add_argument("--work", required=True, help="private scratch root, emptied after every run")
    p.add_argument("--mirror", required=True, help="redacted result mirror read by the daemon")
    p.add_argument("--mirror-uid", type=int, help="daemon user that must own the mirror")
    p.add_argument("--fetch-attempts", type=int, default=3)
    p.add_argument("--retry-seconds", type=int, default=600)
    a = p.parse_args(argv)
    binary = a.fcd
    if not binary:
        with open(a.selector, encoding="utf-8") as f:
            source = json.load(f)["current"]["source"]
        if not re.fullmatch(r"[0-9a-f]{40}", source):
            raise SystemExit("invalid helper selector")
        binary = os.path.join(a.releases, source, "fcd")
    previous = read_mirror(a.mirror)
    with open(a.config, encoding="utf-8") as f:
        instance = json.load(f).get("instance_id", "")
    if not INSTANCE.match(instance):
        raise SystemExit("offsite configuration has no instance identity")
    started = stamp(now())
    mirror = {"version": 1, "instance_id": instance, "observed_at": started, "state": "running", "last_attempt_at": started}
    if previous.get("instance_id") == instance and previous.get("last_success_at"):
        mirror["last_success_at"] = previous["last_success_at"]
    write_mirror(a.mirror, a.mirror_uid, mirror)
    os.makedirs(a.work, mode=0o700, exist_ok=True)
    scratch = tempfile.mkdtemp(prefix="run-", dir=a.work)
    report = {"state": "failed"}
    try:
        stat = os.statvfs(a.work)
        free = stat.f_bavail * stat.f_frsize
        expected = int(previous.get("bundle_bytes") or 0)
        report["free_bytes_before"] = free
        if expected and free < expected * MIN_FREE_FACTOR:
            raise Failure("insufficient_disk")
        fetched = os.path.join(scratch, "fetched")
        for attempt in range(1, a.fetch_attempts + 1):
            try:
                summary = fcd(binary, "backup-fetch", "--config", a.config, "--destination", fetched, timeout=3600)
                break
            except (Failure, subprocess.TimeoutExpired):
                shutil.rmtree(fetched, ignore_errors=True)
                if attempt == a.fetch_attempts:
                    raise Failure("fetch_failed")
                time.sleep(a.retry_seconds)
        bundle = summary["path"]
        if summary.get("source_instance_id") != instance:
            raise Failure("bundle_instance_mismatch")
        inspected = fcd(binary, "backup-inspect", "--bundle", bundle, "--timeout", "45m", timeout=3000)
        if inspected.get("id") != summary.get("id") or inspected.get("state") != "verified":
            raise Failure("inspect_mismatch")
        restored = os.path.join(scratch, "restored")
        result = fcd(binary, "restore", "--bundle", bundle, "--data-dir", restored, "--timeout", "45m", timeout=3000)
        if result.get("source_instance_id") != instance or result.get("bundle_id") != summary.get("id"):
            raise Failure("restore_mismatch")
        check_database(os.path.join(restored, "firecontroller.sqlite"))
        mirror["bundle_bytes"] = tree_bytes(bundle)
        report.update(state="succeeded", bundle_id=summary.get("id"), snapshot_finished_at=summary.get("snapshot_finished_at"),
                      bundle_bytes=mirror["bundle_bytes"], restored_bytes=tree_bytes(restored), scratch_peak_bytes=tree_bytes(scratch))
        mirror["state"] = "succeeded"
        mirror["last_success_at"] = stamp(now())
    except Failure as failure:
        mirror["state"], mirror["reason"] = "failed", failure.reason
        report["reason"] = failure.reason
    except Exception:  # noqa: BLE001 - every unexpected failure must still publish a failed state
        mirror["state"], mirror["reason"] = "failed", "unexpected_error"
        report["reason"] = "unexpected_error"
    finally:
        shutil.rmtree(scratch, ignore_errors=True)
        mirror["observed_at"] = stamp(now())
        write_mirror(a.mirror, a.mirror_uid, mirror)
    print(json.dumps(report))
    return 0 if mirror["state"] == "succeeded" else 1


if __name__ == "__main__":
    sys.exit(main())
