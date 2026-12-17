"""scripts/ci/main-verdict is the post-landing launch check: per-job, fail-closed.

The workflow-level conclusion a `gh run list --json conclusion` check reads can
be "success" while a required lane failed inside the run, and the macOS lanes
are excluded from PR runs (`.github/workflows/ci.yml`), so PR green never
proves them; a missing or unconcluded required job must never read as success
(GH-1308).
"""
import importlib.machinery
import importlib.util
import io
import re
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
_PATH = str(ROOT / "scripts/ci/main-verdict")
_spec = importlib.util.spec_from_loader("main_verdict", importlib.machinery.SourceFileLoader("main_verdict", _PATH))
mv = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(mv)

ALL_OK = [
    {"name": "ci-gate", "conclusion": "success", "status": "completed"},
    {"name": "test (macos-latest, core)", "conclusion": "success", "status": "completed"},
    {"name": "test (macos-latest, env)", "conclusion": "success", "status": "completed"},
    {"name": "build-core (macos-latest)", "conclusion": "success", "status": "completed"},
]


def verdict(jobs, workflow_conclusion=None):
    out = io.StringIO()
    return mv.evaluate(jobs, workflow_conclusion, out=out), out.getvalue()


def test_all_required_lanes_success_is_a_verdict_zero():
    code, text = verdict(ALL_OK)
    assert code == 0, text


def test_workflow_level_success_does_not_mask_a_failed_macos_lane():
    jobs = [dict(j) for j in ALL_OK]
    for j in jobs:
        if j["name"] == "test (macos-latest, env)":
            j["conclusion"] = "failure"
    code, text = verdict(jobs, workflow_conclusion="success")
    assert code == 1, f"a run-level success hid a failed lane: {text}"
    assert "test (macos-latest, env): failure" in text


def test_missing_required_lane_is_never_read_as_success():
    # exactly the PR-run shape: ci.yml excludes the macOS lanes from PRs.
    jobs = [j for j in ALL_OK if not j["name"].startswith("test (macos-latest")]
    code, text = verdict(jobs, workflow_conclusion="success")
    assert code == 1, f"absent lanes must fail the verdict: {text}"
    assert "test (macos-latest, core): MISSING" in text
    assert "test (macos-latest, env): MISSING" in text


def test_lane_without_conclusion_is_fail_closed():
    jobs = [dict(j) for j in ALL_OK]
    for j in jobs:
        if j["name"] == "ci-gate":
            j["conclusion"] = ""
            j["status"] = "queued"
    code, text = verdict(jobs)
    assert code == 1, f"a queued job is not a success: {text}"
    assert "ci-gate: queued" in text


def test_required_jobs_match_the_workflow_they_read():
    """The lane names cannot drift from ci.yml: the check must read exactly the
    jobs the launch actually depends on (matrix-expanded names included)."""
    text = (ROOT / ".github/workflows/ci.yml").read_text()
    m = re.search(r"^  test-go-macos:\n(?:.*\n)*?    name: test \(macos-latest, \$\{\{ matrix\.group \}\}\)\n", text, re.M)
    assert m, "test-go-macos must render lanes as test (macos-latest, ${{ matrix.group }})"
    groups = re.search(r"^  test-go-macos:\n(?:.*\n)*?        group: \[([\w, -]+)\]", text, re.M).group(1)
    lanes = [f"test (macos-latest, {g.strip()})" for g in groups.split(",")]
    assert {"ci-gate"} | set(lanes) == set(mv.REQUIRED_JOBS)
