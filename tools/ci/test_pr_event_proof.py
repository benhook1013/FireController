"""Local boundary tests for the reusable proof; no GitHub API or provider writes."""

import json
import os
from pathlib import Path
import subprocess
import tempfile
import textwrap
import unittest

ROOT = Path(__file__).resolve().parents[2]
WORKFLOW = ROOT / ".github/workflows/pr-event-proof.yml"
VERIFY = ROOT / ".github/actions/verify-pr-comparison/verify.sh"


class PREventProofTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.directory = Path(self.temp.name)
        repo = self.directory / "repo"
        subprocess.run(["git", "init", "-q", str(repo)], check=True)
        self.repo = repo
        self.git("config", "user.name", "CI fixture")
        self.git("config", "user.email", "fixture@example.invalid")
        self.git("commit", "--allow-empty", "-qm", "base")
        self.base = self.git("rev-parse", "HEAD")
        tree = self.git("rev-parse", "HEAD^{tree}")
        self.head = self.git("commit-tree", tree, "-m", "head", "-p", self.base)
        self.merge = self.git("commit-tree", tree, "-m", "test merge", "-p", self.base, "-p", self.head)
        self.git("checkout", "-q", "--detach", self.merge)
        self.output = self.directory / "outputs"
        self.event = self.directory / "event.json"
        self.env = dict(
            os.environ,
            GITHUB_EVENT_NAME="pull_request",
            GITHUB_EVENT_PATH=str(self.event),
            GITHUB_OUTPUT=str(self.output),
            GITHUB_SHA=self.merge,
        )
        self.fixture = {
            "number": 5,
            "action": "opened",
            "pull_request": {
                "number": 5,
                "base": {"ref": "main", "sha": self.base},
                "head": {"sha": self.head},
            },
        }
        # Exercise the literal reusable-workflow step, not a second implementation.
        script = WORKFLOW.read_text().split("        run: |\n", 1)[1].split(
            "      - name: Attest metadata-only event v1", 1
        )[0]
        self.probe = self.directory / "probe.sh"
        self.probe.write_text(textwrap.dedent(script))

    def git(self, *args):
        return subprocess.check_output(["git", *args], cwd=self.repo, text=True).strip()

    def run_proof(self, script, action, changes=None):
        self.fixture["action"] = action
        self.fixture["changes"] = changes
        self.event.write_text(json.dumps(self.fixture))
        self.output.unlink(missing_ok=True)
        result = subprocess.run(
            ["bash", str(script)], cwd=self.repo, env=self.env, capture_output=True, text=True
        )
        return result, self.output.read_text() if self.output.exists() else ""

    def assert_kind(self, script, action, changes, expected):
        result, outputs = self.run_proof(script, action, changes)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(f"kind={expected}\n", outputs)
        return outputs

    def assert_no_proof(self, script, action, changes):
        result, outputs = self.run_proof(script, action, changes)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(outputs, "")

    def test_metadata_attestation_is_separate_from_source_proof(self):
        edit = {"title": {"from": "old title"}, "body": {"from": None}}
        self.assert_kind(self.probe, "edited", edit, "metadata-only")
        self.assert_no_proof(VERIFY, "edited", edit)
        for altered in ({}, {"title": {}}, {"base": {}}, {"unknown": {}}, None):
            self.assert_no_proof(self.probe, "edited", altered)

    def test_retarget_and_source_pin_both_ordered_parents(self):
        changes = {"base": {"ref": {"from": "develop"}}, "title": {"from": "old title"}}
        for action, edit, kind in (("edited", changes, "retarget"), ("synchronize", None, "source")):
            self.assert_kind(self.probe, action, edit, kind)
            outputs = self.assert_kind(VERIFY, action, edit, kind)
            self.assertIn(f"base_sha={self.base}\nhead_sha={self.head}\nmerge_sha={self.merge}\n", outputs)
        self.fixture["pull_request"]["base"]["sha"] = self.head
        self.fixture["pull_request"]["head"]["sha"] = self.base
        self.assert_no_proof(VERIFY, "edited", changes)

    def test_shallow_checkout_verifies_raw_commit_but_rejects_old_checkout(self):
        target = self.directory / "shallow"
        self.git("branch", "event-merge", self.merge)
        subprocess.run(
            ["git", "clone", "-q", "--depth=1", "--branch", "event-merge", self.repo.as_uri(), str(target)],
            check=True,
        )
        self.repo = target
        self.assertEqual(self.git("rev-list", "--parents", "-n", "1", "HEAD"), self.merge)
        self.assert_kind(VERIFY, "opened", None, "source")
        self.env["GITHUB_SHA"] = self.base
        self.assert_no_proof(VERIFY, "opened", None)

    def test_probe_is_read_only_and_marker_is_not_the_required_check(self):
        text = WORKFLOW.read_text()
        self.assertIn("\npermissions: {}\n", text)
        self.assertNotIn("secrets.", text)
        self.assertNotIn("validate:", text)
        self.assertIn("if: steps.classify.outputs.kind == 'metadata-only'", text)


if __name__ == "__main__":
    unittest.main()
