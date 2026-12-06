import datetime
import http.server
import json
import os
import tempfile
import threading
import unittest

import heartbeat

NOW = datetime.datetime(2026, 12, 6, 0, 0, tzinfo=datetime.timezone.utc)


def mirror(observed_min_ago, snapshot_min_ago, max_age=10800, label="S3"):
    at = lambda m: (NOW - datetime.timedelta(minutes=m)).strftime("%Y-%m-%dT%H:%M:%S.123456789Z")
    return {"version": 1, "label": label, "observed_at": at(observed_min_ago), "last_snapshot_at": at(snapshot_min_ago), "max_age_seconds": max_age}


class Server:
    """Answers /readyz with a chosen status and records ping paths and bodies."""

    def __init__(self, ready_status=200):
        self.pings = []
        statuses = list(ready_status) if isinstance(ready_status, list) else [ready_status]
        outer = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                self.send_response(statuses.pop(0) if len(statuses) > 1 else statuses[0])
                self.end_headers()

            def do_POST(self):
                body = self.rfile.read(int(self.headers.get("Content-Length", 0))).decode()
                outer.pings.append((self.path, body))
                self.send_response(200)
                self.end_headers()

            def log_message(self, *args):
                pass

        self.httpd = http.server.HTTPServer(("127.0.0.1", 0), Handler)
        self.url = "http://127.0.0.1:%d" % self.httpd.server_address[1]
        threading.Thread(target=self.httpd.serve_forever, daemon=True).start()

    def close(self):
        self.httpd.shutdown()
        self.httpd.server_close()


class HeartbeatTests(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.health = os.path.join(self.dir.name, "health")
        os.mkdir(self.health)
        self.config = os.path.join(self.dir.name, "heartbeats.json")

    def tearDown(self):
        self.dir.cleanup()

    def write(self, name, value):
        with open(os.path.join(self.health, name), "w") as f:
            json.dump(value, f)

    def run_once(self, server, retry=0):
        with open(self.config, "w") as f:
            json.dump({"reachability_ping_url": server.url + "/r", "backup_ping_url": server.url + "/b"}, f)
        return heartbeat.main(["--config", self.config, "--health", self.health, "--readyz", server.url + "/readyz", "--timeout", "5", "--ready-retry-seconds", str(retry), "--ready-retry-interval", "0.05"], now=NOW)

    def test_healthy_sends_success_pings(self):
        self.write("s3.json", mirror(1, 60))
        self.write("restore-proof.json", {"state": "failed"})  # owned by instance health, ignored here
        server = Server()
        self.addCleanup(server.close)
        self.assertEqual(self.run_once(server), 0)
        self.assertEqual(sorted(p for p, _ in server.pings), ["/b", "/r"])

    def test_down_or_stale_sends_fail_pings(self):
        self.write("s3.json", mirror(1, 200))
        self.write("google.json", mirror(30, 10, label="Google Drive"))
        server = Server(ready_status=503)
        self.addCleanup(server.close)
        self.assertEqual(self.run_once(server), 0)
        pings = dict(server.pings)
        self.assertIn("/r/fail", pings)
        self.assertEqual(pings["/b/fail"], "Google Drive: health mirror stale\nS3: newest upload 200 min old")

    def test_brief_readyz_gap_is_retried_not_reported(self):
        # A deploy's pod swap: /readyz fails briefly, then answers again.
        self.write("s3.json", mirror(1, 60))
        server = Server(ready_status=[503, 503, 200])
        self.addCleanup(server.close)
        self.assertEqual(self.run_once(server, retry=1), 0)
        self.assertIn("/r", dict(server.pings))
        self.assertNotIn("/r/fail", dict(server.pings))

    def test_missing_config_does_nothing(self):
        self.assertEqual(heartbeat.main(["--config", self.config, "--health", self.health, "--readyz", "http://127.0.0.1:1/"], now=NOW), 0)


if __name__ == "__main__":
    unittest.main()
