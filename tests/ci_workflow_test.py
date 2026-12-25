"""Check CI time bounds, the public contract template, and the gate's verdict on job results."""
import hashlib
import json
import re
from pathlib import Path
from textwrap import dedent

import pytest

ROOT = Path(__file__).resolve().parent.parent
WORKFLOWS = ROOT / ".github/workflows"
CI = WORKFLOWS / "ci.yml"
SUITES = WORKFLOWS / "ci-suites.yml"
MAKEFILE = ROOT / "Makefile"
# sha256 of harness.hive_repo.render_ci_workflow("ccmorph", trust="public", kind="cli")
CANONICAL_PUBLIC_CI_SHA256 = "0107544480f3d012badced88cd21ce682e7bdf3afe220703c79bc17c46eeddbd"


def jobs_by_name(text):
    """{job: body lines}; jobs are the two-space keys under `jobs:`."""
    jobs, job = {}, None
    for line in text.split("jobs:\n", 1)[1].splitlines():
        if m := re.match(r"  ([\w-]+):\s*$", line):
            job = m.group(1)
            jobs[job] = []
        elif job:
            jobs[job].append(line)
    return jobs


def job_timeouts(text):
    """{job: timeout-minutes or None} for every job under `jobs:`."""
    out = {}
    for job, lines in jobs_by_name(text).items():
        found = next((int(m.group(1)) for l in lines if (m := re.match(r"    timeout-minutes:\s*(\d+)", l))), None)
        out[job] = found
    return out


def make_rule(target):
    """The recipe lines of Makefile TARGET, joined as text."""
    text = MAKEFILE.read_text()
    m = re.search(rf"^{re.escape(target)}:(?:[^\n]*)\n((?:\t[^\n]*\n)*)", text, re.M)
    assert m, f"Makefile has no {target} target"
    return m.group(1)


def test_public_ci_workflow_matches_canonical_template():
    """The Hive repo contract requires ci.yml to be the public sibling template byte for byte: only plan and ci-gate."""
    raw = CI.read_bytes()
    assert hashlib.sha256(raw).hexdigest() == CANONICAL_PUBLIC_CI_SHA256, (
        "ci.yml must match harness.hive_repo.render_ci_workflow('ccmorph', trust='public', kind='cli') byte for byte; "
        "run `PYTHONPATH=~/.agents/lib python3 -m harness.hive_repo init-ci --gate <root>`")
    text = raw.decode()
    assert text.startswith(
        "name: ci\n"
        "on:\n"
        "  push:\n"
        "    branches: [main]\n"
        "  pull_request:\n"
        "    branches: [main]\n"
        "  workflow_dispatch:\n"
        "concurrency:\n"
    )
    jobs = jobs_by_name(text)
    assert list(jobs) == ["plan", "ci-gate"], (
        "ci.yml must be the canonical public Hive CI template; custom suites belong in ci-suites.yml")
    plan = "\n".join(jobs["plan"])
    assert "uses: ./.github/actions/ci-dedupe" in plan
    assert "run: make gate" in plan
    gate = "\n".join(jobs["ci-gate"])
    assert re.search(r"^    needs: \[plan\]$", gate, re.M)
    assert "self-hosted" not in text


def test_every_job_ends_inside_merge_gates_30_minutes():
    jobs = job_timeouts(SUITES.read_text())
    assert {"test", "python-floor", "install-check"} <= jobs.keys()
    late = {j: t for j, t in jobs.items() if t is None or t > 30}
    assert not late, f"set timeout-minutes <= 30 on {late}: a hung step otherwise holds CI for GitHub's 6 h default"
    ci_late = {j: t for j, t in job_timeouts(CI.read_text()).items() if t is None or t > 30}
    assert not ci_late, f"set timeout-minutes <= 30 on {ci_late} in ci.yml"


def test_plan_exports_scoped_stamp_and_inline_stamp_uses_it():
    text = SUITES.read_text()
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


def test_ci_suites_gate_needs_every_job_in_definition_order():
    jobs = jobs_by_name(SUITES.read_text())
    gate = "\n".join(jobs["ci-gate"])
    m = re.search(r"^    needs: \[(.+)\]$", gate, re.M)
    assert m, "ci-suites ci-gate must list its needs"
    needs = [name.strip() for name in m.group(1).split(",")]
    assert needs == [name for name in jobs if name != "ci-gate"]


def test_apt_gives_up_on_a_dead_mirror():
    apt_updates = [line for line in SUITES.read_text().splitlines()
                   if re.search(r"\bapt-get\b.*\bupdate\b", line)]
    assert apt_updates, "no apt-get update line matched in ci-suites.yml: the matcher drifted, so this guard enforced nothing"
    for line in apt_updates:
        assert "Acquire::http::Timeout" in line, line
        assert "Acquire::Retries" in line, line


@pytest.mark.parametrize("workflow", [CI, SUITES], ids=lambda path: path.name)
@pytest.mark.parametrize(("result", "status"), [
    ("success", None), ("skipped", None), ("failure", 1),
    pytest.param("startup_failure", 1, id="unknown-result-1419"),
])
def test_ci_gate_accepts_only_success_or_skip(workflow, monkeypatch, result, status):
    gate = workflow.read_text().split("\n  ci-gate:\n", 1)[1]
    verdict = gate.split("<<'PY'\n", 1)[1].split("\n          PY", 1)[0]
    monkeypatch.setenv("NEEDS_JSON", json.dumps({"plan": {"result": "success"}, "test": {"result": result}}))
    try:
        exec(compile(dedent(verdict), str(workflow), "exec"), {})
    except SystemExit as exc:
        assert exc.code == status
    else:
        assert status is None


def test_macos_ci_runs_on_single_vm():
    text = SUITES.read_text()
    jobs = jobs_by_name(text)
    macos_jobs = [name for name, lines in jobs.items() if any("macos-latest" in l for l in lines)]
    assert macos_jobs == ["test-macos"], f"expected single macOS job to avoid Free-tier queue eviction, got {macos_jobs}"
    body = "\n".join(jobs["test-macos"])
    assert "matrix:" not in body
    assert "test-macos" in "\n".join(jobs["ci-gate"])
    assert "CCMORPH_TEST_SECOND_FS" in body
    assert "make shim" in body
    assert body.index("make shim") < body.index("make test-go-default")


def test_ci_suites_preserves_full_matrix_and_unfiltered_pull_requests():
    text = SUITES.read_text()
    jobs = jobs_by_name(text)
    assert {
        "build-core-linux", "build-core-linux-main", "lint-go", "test-macos", "test",
        "test-shell-linux", "test-python-linux", "python-floor", "install-check",
    } <= jobs.keys()
    on = text.split("\non:\n", 1)[1].split("\njobs:\n", 1)[0]
    pull_request = re.search(r"^  pull_request:(.*?)(?=^  \S|\Z)", on, re.M | re.S)
    assert pull_request, "ci-suites.yml must keep the former pull_request trigger"
    assert not pull_request.group(1).strip(), "ci-suites.yml pull_request must stay unfiltered"
    floor = "\n".join(jobs["python-floor"])
    assert re.search(r'python:\s*\["3\.8",\s*"3\.12"\]', floor), floor
    assert "py_compile" in floor and "pytest" in floor
    assert "scripts/ci/install-check" in "\n".join(jobs["install-check"])
    assert "scripts/ci/install-check" in "\n".join(jobs["test-macos"])


def test_make_gate_runs_the_restored_checks():
    gate = make_rule("gate")
    for target in ("check-gofmt", "check-archive", "check-test-names"):
        assert target in gate, f"make gate must run {target}"


@pytest.mark.parametrize(("target", "needle"), [
    ("check-gofmt", "gofmt -l ."),
    ("check-gofmt", "exit 1"),
    ("check-archive", "git archive"),
    ("check-archive", "model-registry"),
    ("check-test-names", "scripts/ci/test-name-guard"),
])
def test_make_guard_targets_enforce_their_check(target, needle):
    assert needle in make_rule(target)
