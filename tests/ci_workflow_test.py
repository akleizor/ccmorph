"""Every CI job ends inside merge-gate's 30 minutes, so a hung step fails and is retried (#827)."""
import os
import re
from pathlib import Path

CI = Path(__file__).resolve().parent.parent / ".github/workflows/ci.yml"
GUARD = Path(__file__).resolve().parent.parent / "scripts" / "ci" / "test-name-guard"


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


def test_every_job_ends_inside_merge_gates_30_minutes():
    jobs = job_timeouts(CI.read_text())
    assert {"test", "python-floor", "install-check"} <= jobs.keys()
    late = {j: t for j, t in jobs.items() if t is None or t > 30}
    assert not late, f"set timeout-minutes <= 30 on {late}: a hung step otherwise holds CI for GitHub's 6 h default"


def test_apt_gives_up_on_a_dead_mirror():
    apt_updates = [line for line in CI.read_text().splitlines()
                   if re.search(r"\bapt-get\b.*\bupdate\b", line)]
    assert apt_updates, "no apt-get update line matched in ci.yml: the matcher drifted, so this guard enforced nothing"
    for line in apt_updates:
        assert "Acquire::http::Timeout" in line, line
        assert "Acquire::Retries" in line, line


def test_ci_runs_the_deleted_test_name_guard():
    """#1275: #1273 deleted a test's def line, its body ran on as the tail of
    another test, and the green suite named nothing -- only the diff showed
    the deletion. CI must run scripts/ci/test-name-guard itself, from a job
    that pushes and PRs both hit, on a checkout deep enough to carry the
    change's base commit."""
    assert GUARD.exists() and os.access(GUARD, os.X_OK), "scripts/ci/test-name-guard must exist and be executable"
    syntax = CI.read_text().split("jobs:\n", 1)[1].split("\n  test:")[0]
    assert "scripts/ci/test-name-guard" in syntax, "the syntax job must run the deleted-test guard"
    assert "fetch-depth: 0" in syntax, "the guard diffs the change against its base, so the checkout must carry it"
