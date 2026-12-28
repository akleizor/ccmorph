"""Tracked Markdown docs must not cite missing repo paths or missing test names.

Exempt:
- CHANGELOG.md and REVIEW.md (release/review history)
- Fenced code blocks (example commands/snippets)
- Sections headed with 'Historical' (past design notes)
"""
import re
import subprocess
from pathlib import Path

import pytest

from support import HANG_TIMEOUT

ROOT = Path(__file__).resolve().parents[1]
EXEMPT_FILES = {"CHANGELOG.md", "REVIEW.md"}

# Backticked repo-relative paths rooted at a real repo directory.
REPO_PATH_RE = re.compile(
    r"`((?:docs|tests|scripts|addons|share|cmd|cli|util|shim|adapter|agentproxy|"
    r"agyadapter|acpbridge|quota|ctxwindow|router|rc|profile|quirks|translator|"
    r"settingscompose|ordjson|netroute)/[\w./-]+(?:\.(?:go|py|zsh|sh|md|json|yml|tsv)))`"
)

# Backticked Go Test* or Python/zsh test_* function names.
TEST_NAME_RE = re.compile(r"`((?:Test[A-Z][A-Za-z0-9_]+|test_[a-z0-9_]+))`")

# Non-test identifiers that start with Test/test_ in docs (e.g. Go stdlib or example slugs).
NON_TEST_LITERALS = {"TestMain"}


def _index_live_tests(root: Path) -> tuple[set[str], set[str]]:
    go_tests: set[str] = set()
    py_zsh_tests: set[str] = set()
    for p in root.rglob("*"):
        if any(part.startswith(".") for part in p.relative_to(root).parts):
            continue
        if not p.is_file():
            continue
        if p.name.endswith("_test.go"):
            text = p.read_text(encoding="utf-8", errors="ignore")
            go_tests.update(re.findall(r"^func (Test[A-Z][A-Za-z0-9_]+)\(", text, re.M))
        elif p.parts[len(root.parts)] == "tests":
            if p.suffix == ".py":
                text = p.read_text(encoding="utf-8", errors="ignore")
                py_zsh_tests.update(re.findall(r"^\s*def (test_[a-z0-9_]+)\(", text, re.M))
            elif p.suffix == ".zsh":
                text = p.read_text(encoding="utf-8", errors="ignore")
                py_zsh_tests.update(re.findall(r"^(test_[a-z0-9_]+)\(\)", text, re.M))
    return go_tests, py_zsh_tests


def _scan_markdown_text(
    rel_doc: str,
    text: str,
    root: Path,
    go_tests: set[str],
    py_zsh_tests: set[str],
) -> list[str]:
    findings: list[str] = []
    in_fence = False
    hist_level: int | None = None

    for lineno, line in enumerate(text.splitlines(), 1):
        stripped = line.strip()
        if stripped.startswith("```"):
            in_fence = not in_fence
            continue
        if in_fence:
            continue

        heading = re.match(r"^(#{1,6})\s+(.*)$", line)
        if heading:
            level = len(heading.group(1))
            title = heading.group(2)
            if re.search(r"\bhistorical\b", title, re.I):
                hist_level = level
                continue
            if hist_level is not None and level <= hist_level:
                hist_level = None
        if hist_level is not None:
            continue

        for m in REPO_PATH_RE.finditer(line):
            rel = m.group(1)
            if "*" in rel or "<" in rel:
                continue
            if not (root / rel).exists():
                findings.append(f"{rel_doc}:{lineno}: missing path `{rel}`")

        for m in TEST_NAME_RE.finditer(line):
            name = m.group(1)
            if name in NON_TEST_LITERALS:
                continue
            if name.startswith("Test") and name not in go_tests:
                findings.append(f"{rel_doc}:{lineno}: missing Go test `{name}`")
            elif name.startswith("test_") and name not in py_zsh_tests:
                findings.append(f"{rel_doc}:{lineno}: missing Python/zsh test `{name}`")

    return findings


def _tracked_markdown(root: Path) -> list[str]:
    out = subprocess.run(
        ["git", "ls-files", "--", "*.md"],
        cwd=root,
        capture_output=True,
        text=True,
        check=True,
        timeout=HANG_TIMEOUT,
    )
    return [line for line in out.stdout.splitlines() if line and line not in EXEMPT_FILES]


def test_tracked_markdown_cites_only_existing_paths_and_tests():
    go_tests, py_zsh_tests = _index_live_tests(ROOT)
    assert go_tests and py_zsh_tests, "failed to index live test names"

    findings: list[str] = []
    for rel in _tracked_markdown(ROOT):
        doc = ROOT / rel
        if not doc.is_file():
            continue
        findings.extend(
            _scan_markdown_text(rel, doc.read_text(encoding="utf-8", errors="ignore"), ROOT, go_tests, py_zsh_tests)
        )
    assert not findings, "stale doc references found:\n  " + "\n  ".join(findings)


def test_docs_refs_guard_self_test(tmp_path):
    (tmp_path / "pkg").mkdir()
    (tmp_path / "pkg/real.go").write_text("package pkg\n", encoding="utf-8")
    (tmp_path / "docs").mkdir()
    (tmp_path / "docs/real.md").write_text("# Real\n", encoding="utf-8")

    go_tests = {"TestRealGuard"}
    py_zsh_tests = {"test_real_case"}

    doc = "\n".join([
        "# Live doc",
        "Valid path `docs/real.md` and valid tests `TestRealGuard`, `test_real_case`.",
        "Broken path `docs/missing.md`.",
        "Broken Go test `TestMissingGuard`.",
        "Broken Python test `test_missing_case`.",
        "```sh",
        "Ignored inside fence: `docs/fenced_missing.md` `TestFencedMissing`",
        "```",
        "## Historical notes",
        "Ignored historical `docs/old.md` and `TestOldGone`.",
        "## Back to live",
        "Caught again: `tests/gone_test.py`.",
    ])

    got = _scan_markdown_text("docs/sample.md", doc, tmp_path, go_tests, py_zsh_tests)
    assert got == [
        "docs/sample.md:3: missing path `docs/missing.md`",
        "docs/sample.md:4: missing Go test `TestMissingGuard`",
        "docs/sample.md:5: missing Python/zsh test `test_missing_case`",
        "docs/sample.md:12: missing path `tests/gone_test.py`",
    ]
