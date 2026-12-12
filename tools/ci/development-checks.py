#!/usr/bin/env python3
"""Select reduced CI for changes confined to the website or to documentation.

Both selections compare the candidate with a source whose CI already
succeeded. Anything else, including a missing or unavailable comparison,
selects the full suite.
"""
import argparse
import re
import subprocess

# Documentation that code embeds, reads in tests or packages as behavior. A
# change to these runs the full suite. test_development_checks.py scans the
# repository for relative Markdown reads and fails when one is missing here.
CODE_READ_DOCS = frozenset({
    "docs/mcp.md",
})
DOCS_PATH = re.compile(
    r"[^/]+\.md"
    r"|docs/(?:[^/]+/)*[^/]+\.md"
    r"|\.github/pull_request_template\.md"
    r"|\.github/ISSUE_TEMPLATE/[^/]+\.(?:md|ya?ml)"
)


def website_only(paths):
    return bool(paths) and all(
        path.startswith(("webapp/", "internal/webui/assets/"))
        or path == "docs/browser-experience.md"
        for path in paths
    )


def docs_eligible(path):
    return DOCS_PATH.fullmatch(path) is not None and path not in CODE_READ_DOCS


def docs_only(changes):
    """Added or modified documentation only. Deletions keep the full suite
    because code and help text name documentation paths."""
    return bool(changes) and all(status in ("A", "M") and docs_eligible(path) for status, path in changes)


def diff(base, head, *, cwd=None):
    """(status, path) pairs between two exact commits, renames split."""
    result = subprocess.run(
        ["git", "diff", "--name-status", "--no-renames", "-z", base, head, "--"],
        cwd=cwd, capture_output=True, check=True, timeout=30,
    )
    fields = result.stdout.decode("utf-8").rstrip("\0").split("\0")
    if fields == [""]:
        return []
    if len(fields) % 2:
        raise ValueError("unexpected git diff output")
    return [(fields[i][:1], fields[i + 1]) for i in range(0, len(fields), 2)]


def classify(base, head, allow_website=True):
    """Return (website_only, docs_only) for an exact qualified base and head."""
    if not all(re.fullmatch(r"[0-9a-f]{40}", value) for value in (base, head)):
        return False, False
    try:
        changes = diff(base, head)
    except (subprocess.SubprocessError, UnicodeDecodeError, ValueError):
        return False, False
    # Missing or unavailable qualification always falls back to the full suite.
    paths = [path for _, path in changes]
    return allow_website and website_only(paths), docs_only(changes)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base", default="", help="Source of a successful CI run")
    parser.add_argument("--head", required=True)
    parser.add_argument("--website", action=argparse.BooleanOptionalAction, default=True,
                        help="allow the website-only selection (development pushes only)")
    args = parser.parse_args()
    website, docs = classify(args.base, args.head, args.website)
    print("website_only=" + str(website).lower())
    print("docs_only=" + str(docs).lower())


if __name__ == "__main__":
    main()
