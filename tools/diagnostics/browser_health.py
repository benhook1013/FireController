#!/usr/bin/env python3
"""Read-only FireController queue and event-stream probe for a Unix monitor host."""

import argparse
import http.client
import json
import os
from pathlib import Path
import re
import signal
import stat
import time
from urllib.error import HTTPError, URLError
from urllib.parse import urlencode, urlsplit
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener


QUEUE_LIMIT = 20
FINITE_TIMEOUT = 5
STREAM_TIMEOUT = 25
MAX_EVENT_LINE = 1 << 20
MAX_STREAM_BYTES = 4 << 20


class Refuse(ValueError):
    """A safe diagnostic independent of provider content."""


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


def validate_binding(origin, instance, project):
    if any(ord(character) <= 32 or ord(character) >= 127 or character == "\\" for character in origin):
        raise Refuse("invalid_https_origin")
    try:
        url = urlsplit(origin)
        port = url.port
    except ValueError:
        raise Refuse("invalid_https_origin") from None
    if (url.scheme != "https" or not url.hostname or url.username is not None
            or url.password is not None or url.path not in ("", "/")
            or "?" in origin or "#" in origin or port == 0):
        raise Refuse("invalid_https_origin")
    if not re.fullmatch(r"instance_[0-9a-f]{32}", instance):
        raise Refuse("invalid_instance_id")
    if not re.fullmatch(r"project_[0-9a-f]{32}", project):
        raise Refuse("invalid_project_id")
    return f"https://{url.netloc}"


def read_token(path):
    # Reject symlinks and special files before reading any credential bytes.
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as source:
        info = os.fstat(source.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_uid != os.geteuid() or info.st_mode & 0o077:
            raise Refuse("credential_file_not_owner_only")
        token = source.read(4097)
    if len(token) > 4096 or not re.fullmatch(rb"[!-~]+\r?\n?", token):
        raise Refuse("invalid_credential_file")
    return token.rstrip(b"\r\n").decode("ascii")


def read_json(response, limit):
    if response.headers.get_content_type() != "application/json":
        raise Refuse("unexpected_content_type")
    raw = response.read(limit + 1)
    if len(raw) > limit:
        raise Refuse("response_too_large")
    try:
        value = json.loads(raw)
    except (ValueError, RecursionError):
        raise Refuse("invalid_response") from None
    if not isinstance(value, dict):
        raise Refuse("invalid_response")
    return value


def pull_numbers(payload, project, field, limit):
    items = payload.get("items")
    if payload.get("project_id") != project or not isinstance(items, list) or len(items) > limit:
        raise Refuse("invalid_project_response")
    numbers = []
    for item in items:
        number = item.get(field) if isinstance(item, dict) else None
        if type(number) is not int or not 1 <= number <= 2147483647:
            raise Refuse("invalid_pull_number")
        numbers.append(number)
    if len(set(numbers)) != len(numbers):
        raise Refuse("duplicate_pull_number")
    return sorted(numbers)


def read_heartbeat(response):
    if response.headers.get_content_type() != "text/event-stream":
        raise Refuse("unexpected_content_type")
    total = 0
    first_line = b""
    frame_lines = 0
    event_data = False
    initial_event = False
    while total < MAX_STREAM_BYTES:
        line = response.readline(MAX_EVENT_LINE + 1)
        if not line:
            raise Refuse("stream_ended_before_heartbeat")
        total += len(line)
        if len(line) > MAX_EVENT_LINE or total > MAX_STREAM_BYTES:
            raise Refuse("stream_response_too_large")
        line = line.rstrip(b"\r\n")
        if line == b"event: error":
            raise Refuse("stream_error")
        if not line:
            if initial_event and frame_lines == 1 and first_line == b": keepalive":
                return
            initial_event = initial_event or first_line == b"event: project-events" and event_data
            first_line = b""
            frame_lines = 0
            event_data = False
        else:
            if frame_lines == 0:
                first_line = line
            frame_lines += 1
            event_data = event_data or line.startswith(b"data:")
    raise Refuse("stream_response_too_large")


def deadline_expired(_signum, _frame):
    raise TimeoutError()


def probe(origin, instance, project, token, *, opener=None):
    # Disable environment proxies and redirects for this explicitly bound origin.
    if opener is None:
        opener = build_opener(ProxyHandler({}), NoRedirect())
    stages = []
    stage = None
    started = time.monotonic()
    status = None
    headers = {"Accept": "application/json", "Cache-Control": "no-store"}
    auth = {**headers, "Authorization": f"Bearer {token}", "X-FC-Instance": instance}
    prefix = f"/api/v1/projects/{project}"

    def read(name, suffix, parse, request_headers=headers, timeout=FINITE_TIMEOUT):
        nonlocal stage, started, status
        stage = name
        started = time.monotonic()
        status = None
        signal.setitimer(signal.ITIMER_REAL, timeout)
        try:
            request = Request(origin + suffix, headers=request_headers, method="GET")
            with opener.open(request, timeout=timeout) as response:
                status = response.status
                if status != 200:
                    raise Refuse("unexpected_http_status")
                result = parse(response)
        finally:
            signal.setitimer(signal.ITIMER_REAL, 0)
        stages.append(dict(stage=stage, status=status, elapsed_ms=round((time.monotonic() - started) * 1000)))
        return result

    def ready(response, expected):
        if read_json(response, 1024).get("status") != expected:
            raise Refuse("invalid_health_response")

    def active_page(response):
        payload = read_json(response, 128 << 10)
        pulls = pull_numbers(payload, project, "number", QUEUE_LIMIT)
        if (type(payload.get("configured")) is not bool or type(payload.get("has_more")) is not bool
                or not pulls and payload["has_more"] or pulls and not payload["configured"]):
            raise Refuse("invalid_queue_response")
        return pulls

    def progress(response, expected):
        payload = read_json(response, 128 << 10)
        if pull_numbers(payload, project, "pull_number", len(expected)) != expected:
            raise Refuse("incomplete_round_progress")
        for item in payload["items"]:
            channels = item.get("channels")
            if (not isinstance(channels, list) or len(channels) != 2
                    or not all(isinstance(channel, dict) and isinstance(channel.get("channel"), str)
                               for channel in channels)
                    or {channel["channel"] for channel in channels} != {"hosted", "cli"}):
                raise Refuse("incomplete_round_progress")

    def event_cursor(response):
        payload = read_json(response, 32 << 10)
        presentation = payload.get("presentation")
        cursor = payload.get("event_cursor")
        if (not isinstance(presentation, dict) or presentation.get("project_id") != project
                or not isinstance(cursor, str) or not re.fullmatch(r"[A-Za-z0-9_.=-]{1,4096}", cursor)):
            raise Refuse("invalid_project_cursor")
        return cursor

    old_alarm = signal.signal(signal.SIGALRM, deadline_expired)
    try:
        read("health", "/healthz", lambda response: ready(response, "ok"))
        read("readiness", "/readyz", lambda response: ready(response, "ready"))
        pulls = read("active_queue", f"{prefix}/reviews/queue/active?limit={QUEUE_LIMIT}", active_page, auth)
        if pulls:
            query = urlencode(dict(pull_numbers=",".join(map(str, pulls)), view="stages",
                                   include_activity_evidence="true", include_source_retry="true"))
            read("round_progress", f"{prefix}/reviews/rounds/progress?{query}",
                 lambda response: progress(response, pulls),
                 {**auth, "X-FC-Review-Start": "v2", "X-FC-Operation-Wait": "5",
                  "X-FC-Review-Queue-Details": "v2", "X-FC-Review-Fix-Status": "v2"})
        else:
            stages.append(dict(stage="round_progress", status="skipped", reason="empty_active_queue"))
        cursor = read("presentation", f"{prefix}/presentation", event_cursor, auth)
        query = urlencode(dict(cursor=cursor, limit=25))
        read("event_heartbeat", f"{prefix}/project-events/stream?{query}", read_heartbeat,
             auth, timeout=STREAM_TIMEOUT)
    except (Refuse, HTTPError, TimeoutError, URLError, OSError, http.client.HTTPException) as error:
        if isinstance(error, HTTPError):
            status = error.code
            error.close()
            reason = "http_error"
        elif isinstance(error, Refuse):
            reason = str(error)
        elif isinstance(error, TimeoutError):
            reason = "deadline_exceeded"
        else:
            reason = "transport_failed"
        stages.append(dict(stage=stage, status=status, reason=reason,
                           elapsed_ms=round((time.monotonic() - started) * 1000)))
        return dict(state="unhealthy", stages=stages)
    finally:
        signal.signal(signal.SIGALRM, old_alarm)
    return dict(state="healthy", stages=stages)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--origin", required=True, help="Explicit HTTPS origin of the intended Controller.")
    parser.add_argument("--instance-id", required=True, help="Expected Controller instance ID.")
    parser.add_argument("--project-id", required=True, help="Exact project ID to monitor.")
    parser.add_argument("--token-file", required=True, type=Path,
                        help="Owner-only file containing an existing project-read bearer credential.")
    args = parser.parse_args()
    try:
        origin = validate_binding(args.origin, args.instance_id, args.project_id)
        token = read_token(args.token_file)
    except (Refuse, OSError) as error:
        reason = str(error) if isinstance(error, Refuse) else "credential_file_unavailable"
        print(json.dumps(dict(state="unhealthy", stages=[dict(stage="configuration", reason=reason)])))
        return 1
    result = probe(origin, args.instance_id, args.project_id, token)
    print(json.dumps(result, separators=(",", ":")))
    return 0 if result["state"] == "healthy" else 1


if __name__ == "__main__":
    raise SystemExit(main())
