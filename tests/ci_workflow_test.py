"""Check CI time bounds and the gate's verdict on job results."""
import json
import re
from pathlib import Path
from textwrap import dedent

import pytest

CI = Path(__file__).resolve().parent.parent / ".github/workflows/ci.yml"


def job_timeouts(text):
    """{job: timeout-minutes or None}; jobs are the two-space keys under `jobs:`."""
    jobs, job = {}, None
    for line in text.split("jobs:\n", 1)[1].splitlines():
        if m := re.match(r"  ([\w-]+):\s*$", line):
            job = m.group(1)
            jobs[job] = None
        elif job and (m := re.match(r"    timeout-minutes:\s*(\d+)", line)):
            jobs[job] = int(m.group(1))
    return jobs


def job_blocks(text):
    """{job: block text}; jobs are the two-space keys under `jobs:`."""
    blocks, job, lines = {}, None, []
    for line in text.split("jobs:\n", 1)[1].splitlines():
        if m := re.match(r"  ([\w-]+):\s*$", line):
            if job:
                blocks[job] = "\n".join(lines)
            job, lines = m.group(1), []
        elif job:
            lines.append(line)
    if job:
        blocks[job] = "\n".join(lines)
    return blocks


def test_every_job_reads_the_dedupe_skip_from_plan():
    jobs = job_blocks(CI.read_text())
    assert {"plan", "ci-gate", "build-core-linux"} <= jobs.keys()
    missing = [j for j, block in jobs.items()
               if j not in ("plan", "ci-gate") and "needs.plan.outputs.skip" not in block]
    assert not missing, (f"{missing} run without reading `needs.plan.outputs.skip`: a green-tree "
                        "dedupe cannot skip them and CI burns runners on an unchanged tree")


def test_every_job_ends_inside_merge_gates_30_minutes():
    jobs = job_timeouts(CI.read_text())
    assert {"test", "python-floor", "install-check"} <= jobs.keys()
    late = {j: t for j, t in jobs.items() if t is None or t > 30}
    assert not late, f"set timeout-minutes <= 30 on {late}: a hung step otherwise holds CI for GitHub's 6 h default"


def test_plan_exports_scoped_stamp_and_inline_stamp_uses_it():
    text = CI.read_text()
    plan = text.split("\n  plan:\n", 1)[1].split("\n  build-core-linux:\n", 1)[0]
    outputs = plan.split("    outputs:\n", 1)[1].split("    steps:\n", 1)[0]
    for key in ("skip", "tree_sha", "scope_hash", "stamp_name"):
        assert re.search(rf"^      {key}:", outputs, re.M), f"plan must export {key}"
    assert "steps.dedupe.outputs.scope_hash" in outputs
    assert "steps.dedupe.outputs.stamp_name" in outputs
    inline = plan.split("uses: ./.github/actions/ci-stamp\n", 1)[1].split("- id: inline", 1)[0]
    assert "stamp_name: ${{ steps.dedupe.outputs.stamp_name }}" in inline
    gate = text.split("\n  ci-gate:\n", 1)[1]
    assert "needs.plan.outputs.scope_hash != ''" in gate
    assert "needs.plan.outputs.stamp_name != ''" in gate
    assert "name: ${{ needs.plan.outputs.stamp_name }}" in gate
    assert "ci-green-tree-${{ needs.plan.outputs.tree_sha }}" not in gate


def test_apt_gives_up_on_a_dead_mirror():
    apt_updates = [line for line in CI.read_text().splitlines()
                   if re.search(r"\bapt-get\b.*\bupdate\b", line)]
    assert apt_updates, "no apt-get update line matched in ci.yml: the matcher drifted, so this guard enforced nothing"
    for line in apt_updates:
        assert "Acquire::http::Timeout" in line, line
        assert "Acquire::Retries" in line, line


@pytest.mark.parametrize(("result", "status"), [
    ("success", None), ("skipped", None), ("failure", 1),
    pytest.param("startup_failure", 1, id="unknown-result-1419"),
])
def test_ci_gate_accepts_only_success_or_skip(monkeypatch, result, status):
    gate = CI.read_text().split("\n  ci-gate:\n", 1)[1]
    verdict = gate.split("<<'PY'\n", 1)[1].split("\n          PY", 1)[0]
    monkeypatch.setenv("NEEDS_JSON", json.dumps({"plan": {"result": "success"}, "test": {"result": result}}))
    try:
        exec(compile(dedent(verdict), str(CI), "exec"), {})
    except SystemExit as exc:
        assert exc.code == status
    else:
        assert status is None


def test_macos_test_jobs_require_build_core_macos_success():
    text = CI.read_text().split("jobs:\n", 1)[1]
    jobs, job = {}, None
    for line in text.splitlines():
        if m := re.match(r"  ([\w-]+):\s*$", line):
            job = m.group(1)
            jobs[job] = {"needs": "", "if": ""}
        elif job and (m := re.match(r"    (needs|if):\s*(.+)$", line)):
            jobs[job][m.group(1)] = m.group(2)
    checked = [
        name for name, cfg in jobs.items()
        if name != "ci-gate" and "build-core-macos" in cfg["needs"]
    ]
    assert {"test-go-macos", "test-shell-macos", "test-python-macos", "install-check"} <= set(checked)
    unguarded = [
        name for name in checked
        if "needs.build-core-macos.result == 'success'" not in jobs[name]["if"]
    ]
    assert not unguarded, f"jobs depending on build-core-macos must require its success: {unguarded}"
