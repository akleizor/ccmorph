"""Repo-owned guard: every planted-regression anchor in a verify skill's cases occurs exactly once.

The harness's `verify-eval validate` checks these anchors only where that runner is installed, so a green
hosted job proves nothing about them: router/cli.go was rewritten at 0876025c and the router case's anchor
went stale there, invisible to every gate this repo runs (#2137). This test keeps verify-eval's anchor rule
inside the repo — each mutation's `old` text must occur exactly once in its file — so `make gate` catches a
stale anchor on any host, and its failure names the case, the source file, and the need to re-anchor. The
stamped template test (tests/test_verify_evals.py) keeps the full installed-runner validate test; this one
needs no runner and never skips.
"""
import json
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
SKILLS = sorted((ROOT / ".agents/skills").glob("verify-*/evals/cases.json"))


def anchor_problem(skill, mutation, root):
    """Problem string when MUTATION's `old` text does not occur exactly once in its file under ROOT; None = sound."""
    case, rel = mutation["id"], mutation["file"]
    path = root / rel
    if not path.is_file():
        return f"{case}: source file {rel} is gone from the tree — re-anchor {case} in {skill}'s evals/cases.json"
    count = path.read_text(encoding="utf-8").count(mutation["old"])
    if count == 1:
        return None
    return (f'{case}: the old text occurs {count} times in {rel}, it must occur once — '
            f're-anchor {case} in {skill}\'s evals/cases.json to the current {rel}')


def _mutations():
    for cases in SKILLS:
        skill = cases.parents[1].name
        for m in json.loads(cases.read_text(encoding="utf-8")).get("mutations", []):
            yield pytest.param(skill, m, id=f"{skill}/{m['id']}")


@pytest.mark.parametrize("skill,mutation", list(_mutations()))
def test_planted_regression_anchor_occurs_once_in_its_file(skill, mutation):
    assert anchor_problem(skill, mutation, ROOT) is None


def _write(root, rel, text):
    path = root / rel
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")
    return path


def test_a_stale_anchor_fails_naming_the_case_file_and_re_anchor(tmp_path):
    _write(tmp_path, "pkg/x.go", 'state := "on"\n')
    problem = anchor_problem("verify-demo", {"id": "misnames-state", "file": "pkg/x.go", "old": 'state := "off"'},
                             tmp_path)
    assert problem and "misnames-state" in problem and "pkg/x.go" in problem and "re-anchor" in problem


def test_a_duplicated_anchor_fails_because_must_be_once(tmp_path):
    _write(tmp_path, "pkg/x.go", "ab\ndoc\nab\n")
    problem = anchor_problem("verify-demo", {"id": "dup", "file": "pkg/x.go", "old": "ab"}, tmp_path)
    assert problem and "dup" in problem and "pkg/x.go" in problem and "2 times" in problem


def test_a_missing_source_file_fails_naming_the_file(tmp_path):
    problem = anchor_problem("verify-demo", {"id": "orphan", "file": "pkg/gone.go", "old": "x"}, tmp_path)
    assert problem and "orphan" in problem and "pkg/gone.go" in problem and "re-anchor" in problem


def test_a_sound_anchor_reports_nothing(tmp_path):
    _write(tmp_path, "pkg/x.go", 'state, word := "off", "if enabled"\n')
    sound = {"id": "ok", "file": "pkg/x.go", "old": 'state, word := "off", "if enabled"'}
    assert anchor_problem("verify-demo", sound, tmp_path) is None
