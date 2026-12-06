#!/usr/bin/env python3
"""Dead-man heartbeats for an external monitor such as healthchecks.io.

Every run sends two pings, each to its own check:

- reachability: the public /readyz answered 200, so the host, its network,
  TLS, the proxy and the controller are up. Otherwise, after retrying for
  --ready-retry-seconds (a deploy's pod swap takes a few seconds), /fail.
- backup: every offsite destination mirror is fresh and its newest uploaded
  snapshot is within that destination's own maximum age. Otherwise /fail.

When the host or its network is down no ping arrives, and the monitor alerts
after its grace time. The configuration file holds the two ping URLs and is
owner-private; without it the run does nothing. Ping URLs are never printed.
No model or provider calls.
"""
import argparse
import datetime
import glob
import json
import os
import sys
import time
import urllib.error
import urllib.request

MIRROR_STALE_SECONDS = 15 * 60  # the backup-health publisher refreshes every minute
SKIP_MIRRORS = {"restore-proof.json"}  # instance health owns the weekly proof


def parse_time(value):
    head, _, frac = str(value).rstrip("Z").partition(".")
    parsed = datetime.datetime.strptime(head, "%Y-%m-%dT%H:%M:%S").replace(tzinfo=datetime.timezone.utc)
    return parsed + datetime.timedelta(microseconds=int((frac + "000000")[:6]) if frac else 0)


def backup_problems(health_dir, now):
    """Short labels for stale or missing offsite destinations; empty when healthy."""
    problems = []
    paths = sorted(p for p in glob.glob(os.path.join(health_dir, "*.json")) if os.path.basename(p) not in SKIP_MIRRORS)
    if not paths:
        return ["no offsite mirrors"]
    for path in paths:
        name = os.path.basename(path)[:-5]
        try:
            with open(path, encoding="utf-8") as f:
                mirror = json.load(f)
            label = str(mirror.get("label") or name)[:40]
            if (now - parse_time(mirror["observed_at"])).total_seconds() > MIRROR_STALE_SECONDS:
                problems.append(label + ": health mirror stale")
                continue
            age = (now - parse_time(mirror["last_snapshot_at"])).total_seconds()
            if age > int(mirror["max_age_seconds"]):
                problems.append("%s: newest upload %d min old" % (label, round(age / 60)))
        except (OSError, ValueError, KeyError, TypeError):
            problems.append(name + ": unreadable mirror")
    return problems


def ready_once(url, timeout):
    try:
        with urllib.request.urlopen(url, timeout=timeout) as response:
            return response.status == 200
    except (urllib.error.URLError, OSError, ValueError):
        return False


def ready(url, timeout, retry_seconds, interval):
    """Retry within retry_seconds so a deploy's few-second pod swap is not an outage."""
    deadline = time.monotonic() + retry_seconds
    while True:
        if ready_once(url, timeout):
            return True
        if time.monotonic() + interval > deadline:
            return False
        time.sleep(interval)


def ping(url, ok, body, timeout):
    """Send one ping; a failed ping is reported but the other check still runs."""
    target = url if ok else url.rstrip("/") + "/fail"
    request = urllib.request.Request(target, data=body.encode("utf-8")[:9000], method="POST",
                                     headers={"User-Agent": "firecontroller-heartbeat"})
    for _ in range(2):
        try:
            with urllib.request.urlopen(request, timeout=timeout):
                return True
        except (urllib.error.URLError, OSError, ValueError):
            continue
    return False


def main(argv=None, now=None):
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--config", required=True, help="owner-private JSON with reachability_ping_url and backup_ping_url")
    p.add_argument("--health", required=True, help="directory of redacted offsite health mirrors")
    p.add_argument("--readyz", required=True, help="public readiness URL")
    p.add_argument("--timeout", type=float, default=10)
    p.add_argument("--ready-retry-seconds", type=float, default=45,
                   help="keep retrying /readyz this long before sending the reachability /fail ping")
    p.add_argument("--ready-retry-interval", type=float, default=15)
    a = p.parse_args(argv)
    try:
        with open(a.config, encoding="utf-8") as f:
            config = json.load(f)
    except FileNotFoundError:
        print(json.dumps({"state": "not_configured"}))
        return 0
    now = now or datetime.datetime.now(datetime.timezone.utc)
    report = {}
    failed = False
    url = config.get("reachability_ping_url", "")
    if url:
        up = ready(a.readyz, a.timeout, a.ready_retry_seconds, a.ready_retry_interval)
        sent = ping(url, up, "readyz ok" if up else "readyz did not answer 200", a.timeout)
        report["reachability"] = {"ok": up, "sent": sent}
        failed = failed or not sent
    url = config.get("backup_ping_url", "")
    if url:
        problems = backup_problems(a.health, now)
        sent = ping(url, not problems, "\n".join(problems) or "offsite backups current", a.timeout)
        report["backup"] = {"ok": not problems, "problems": problems, "sent": sent}
        failed = failed or not sent
    print(json.dumps(report))
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
