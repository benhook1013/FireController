"""Every file the Dockerfile copies from the build context must reach the build.

deploy.py builds from a git archive of its CONTEXT paths, and .dockerignore is an
allowlist, so a new COPY source needs both. CI's container job only exercises
.dockerignore, so this keeps the local deploy path in step with the Dockerfile.
"""

import fnmatch
import unittest
from pathlib import Path

import deploy

REPO = Path(__file__).resolve().parents[2]


def copy_sources():
    sources = []
    for line in (REPO / "Dockerfile").read_text().splitlines():
        words = line.split()
        if not words or words[0].upper() not in ("COPY", "ADD"):
            continue
        args = [w for w in words[1:] if not w.startswith("--")]
        if any(w.startswith("--from") for w in words[1:]):
            continue
        sources.extend(a.rstrip("/") for a in args[:-1])
    return sources


def covered_by_context(path):
    return any(path == c or path.startswith(c.rstrip("/") + "/") for c in deploy.CONTEXT)


def allowed_by_dockerignore(path):
    allowed = False
    for raw in (REPO / ".dockerignore").read_text().splitlines():
        rule = raw.strip()
        if not rule or rule.startswith("#"):
            continue
        negate = rule.startswith("!")
        pattern = rule[1:] if negate else rule
        pattern = pattern.rstrip("/")
        if fnmatch.fnmatchcase(path, pattern) or fnmatch.fnmatchcase(path, pattern + "/**") or path.startswith(pattern + "/") and not pattern.startswith("**"):
            allowed = negate
    return allowed


class BuildContext(unittest.TestCase):
    def test_dockerfile_sources_reach_the_build(self):
        sources = copy_sources()
        self.assertIn("LICENSE", sources)
        for source in sources:
            with self.subTest(source=source):
                self.assertTrue((REPO / source).exists(), "Dockerfile copies a missing path")
                self.assertTrue(covered_by_context(source), "add it to CONTEXT in tools/deploy/deploy.py")
                self.assertTrue(allowed_by_dockerignore(source), "allow it in .dockerignore")


if __name__ == "__main__":
    unittest.main()
