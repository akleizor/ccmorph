"""Check CI time bounds, the macOS zsh-suites step, and the gate's verdict on job results."""
import json
import os
import re
import subprocess
from pathlib import Path
from textwrap import dedent
from types import SimpleNamespace

import pytest

from support import HANG_TIMEOUT

CI = Path(__file__).resolve().parent.parent / ".github/workflows/ci.yml"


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


def test_macos_ci_runs_on_single_vm():
    jobs = jobs_by_name(CI.read_text())
    macos_jobs = [name for name, lines in jobs.items() if any("macos-latest" in l for l in lines)]
    assert macos_jobs == ["test-macos"], f"expected single macOS job to avoid Free-tier queue eviction, got {macos_jobs}"
    assert "matrix:" not in "\n".join(jobs["test-macos"])
    assert "test-macos" in "\n".join(jobs["ci-gate"])


ZSH_STEP = "zsh suites (launch and install)"
SYNTAX_FIRST = [
    "syntax tests/harness/ccmorph.sh",
    "syntax tests/harness/ccmorph-launch.zsh",
    "syntax tests/ccmorph_test.zsh",
    "syntax tests/install_test.zsh",
]

# stand-in for zsh: records every call, makes the launch group and install rendezvous
# through start markers (waited to the shared hang bound, so a serial step fails the
# success scenario with a named cause instead of a hang), and fails the suites the
# scenario names.
FAKE_ZSH = r"""#!/usr/bin/env bash
set -eu
log="$FAKE_ZSH_LOG"
if [ "$1" = "-n" ]; then
  printf 'syntax %s\n' "$2" >> "$log"
  if [ -n "${FAKE_ZSH_SYNTAX_FAIL:-}" ]; then
    echo "syntax: refusing $2" >&2
    exit 7
  fi
  exit 0
fi
printf 'run %s jobs=%s install_jobs=%s\n' "$1" "${CCMORPH_TEST_JOBS-}" "${CCMORPH_INSTALL_JOBS-}" >> "$log"
wait_for_marker() {
  local end=$(( $(date +%s) + FAKE_ZSH_BOUND ))
  while [ ! -e "$1" ]; do
    [ "$(date +%s)" -ge "$end" ] && break
    sleep 0.1
  done
  [ -e "$1" ]
}
case "$1" in
  *ccmorph_test.zsh)
    touch "$FAKE_ZSH_DIR/started-launch"
    wait_for_marker "$FAKE_ZSH_DIR/started-install" || { echo 'serial: the launch group waited its whole bound without install starting' >&2; exit 8; }
    echo 'launch-suite: ran'
    case ",${FAKE_ZSH_FAIL-}," in *,launch,*) echo 'launch-suite: boom' >&2; exit 9;; esac
    ;;
  *cli_configure_test.zsh)
    echo 'configure-suite: ran'
    case ",${FAKE_ZSH_FAIL-}," in *,configure,*) echo 'configure-suite: boom' >&2; exit 9;; esac
    ;;
  *install_test.zsh)
    touch "$FAKE_ZSH_DIR/started-install"
    wait_for_marker "$FAKE_ZSH_DIR/started-launch" || { echo 'serial: install waited its whole bound without the launch group starting' >&2; exit 8; }
    echo 'install-suite: ran'
    case ",${FAKE_ZSH_FAIL-}," in *,install,*) echo 'install-suite: boom' >&2; exit 9;; esac
    ;;
  *) echo "fake zsh: unexpected invocation: $*" >&2; exit 64;;
esac
"""


def zsh_suites_step_body():
    """The dedented `run:` body of the test-macos zsh-suites step, as GitHub runs it."""
    lines = CI.read_text().splitlines()
    try:
        name = lines.index(f"      - name: {ZSH_STEP}")
    except ValueError:
        raise AssertionError(f"test-macos step {ZSH_STEP!r} gone from ci.yml") from None
    runs = [i for i, l in enumerate(lines[name:], name) if l == "        run: |"]
    assert runs, f"{ZSH_STEP} step lost its run: | block"
    body = []
    for line in lines[runs[0] + 1:]:
        if line.startswith("          "):
            body.append(line[10:])
        elif not line.strip():
            body.append("")
        else:
            break
    while body and not body[-1].strip():
        body.pop()
    assert body, f"{ZSH_STEP} step has an empty run body"
    return "\n".join(body) + "\n"


def run_zsh_suites_step(tmp_path, *, fail="", syntax_fail=False):
    """Run the extracted step under GitHub's `bash -e` default shell with a fake zsh."""
    root = Path(tmp_path)
    (root / "bin").mkdir()
    fake = root / "bin" / "zsh"
    fake.write_text(FAKE_ZSH)
    fake.chmod(0o755)
    for rel in ("tests/harness/ccmorph.sh", "tests/harness/ccmorph-launch.zsh",
                "tests/ccmorph_test.zsh", "tests/cli_configure_test.zsh", "tests/install_test.zsh"):
        suite = root / rel
        suite.parent.mkdir(parents=True, exist_ok=True)
        suite.write_text("#!/bin/zsh\n")
    runner_temp, scratch = root / "runner-temp", root / "scratch"
    runner_temp.mkdir()
    scratch.mkdir()
    script = root / "step.sh"
    script.write_text(zsh_suites_step_body())
    env = {k: v for k, v in os.environ.items() if k not in ("CCMORPH_TEST_JOBS", "CCMORPH_INSTALL_JOBS")}
    env.update(
        PATH=f"{root / 'bin'}{os.pathsep}{env['PATH']}",
        RUNNER_TEMP=str(runner_temp),
        FAKE_ZSH_LOG=str(scratch / "calls.log"),
        FAKE_ZSH_DIR=str(scratch),
        FAKE_ZSH_FAIL=fail,
        FAKE_ZSH_BOUND=str(int(HANG_TIMEOUT) + 1),
    )
    if syntax_fail:
        env["FAKE_ZSH_SYNTAX_FAIL"] = "1"
    try:
        proc = subprocess.run(["bash", "-e", str(script)], cwd=root, env=env,
                              capture_output=True, text=True, timeout=HANG_TIMEOUT)
    except subprocess.TimeoutExpired as exc:
        def read(v):
            return v.decode(errors="replace") if isinstance(v, bytes) else (v or "")
        proc = SimpleNamespace(returncode=124, stdout=read(exc.stdout),
                               stderr=read(exc.stderr) + "\nstep outlived HANG_TIMEOUT")
    calls_file = scratch / "calls.log"
    calls = calls_file.read_text() if calls_file.exists() else ""
    return proc, calls


def test_zsh_suites_step_runs_both_groups_concurrently_and_prints_both_logs(tmp_path):
    proc, calls = run_zsh_suites_step(tmp_path)
    out = proc.stdout + proc.stderr
    assert proc.returncode == 0, f"step failed: rc={proc.returncode}\n{out}\ncalls:\n{calls}"
    lines = calls.splitlines()
    assert lines[:4] == SYNTAX_FIRST, f"syntax checks must run first, unchanged:\n{calls}"
    assert "run tests/ccmorph_test.zsh jobs=8 install_jobs=" in lines
    assert "run tests/cli_configure_test.zsh jobs= install_jobs=" in lines
    assert "run tests/install_test.zsh jobs= install_jobs=8" in lines
    order = [l.split()[1] for l in lines if l.startswith("run ")]
    assert order.index("tests/ccmorph_test.zsh") < order.index("tests/cli_configure_test.zsh"), \
        "cli_configure must stay in the launch group, after ccmorph_test succeeds"
    assert (tmp_path / "scratch" / "started-launch").exists() and (tmp_path / "scratch" / "started-install").exists()
    for line in ("launch-suite: ran", "configure-suite: ran", "install-suite: ran"):
        assert line in out, f"{line!r} missing from step output — a suite's log is hidden:\n{out}"


@pytest.mark.parametrize(("fail", "boom", "completed_elsewhere", "must_not_run"), [
    ("launch", "launch-suite: boom", ["install-suite: ran"], "configure-suite: ran"),
    ("install", "install-suite: boom", ["launch-suite: ran", "configure-suite: ran"], None),
    ("configure", "configure-suite: boom", ["launch-suite: ran", "install-suite: ran"], None),
])
def test_zsh_suites_step_fails_and_prints_both_logs(tmp_path, fail, boom, completed_elsewhere, must_not_run):
    proc, calls = run_zsh_suites_step(tmp_path, fail=fail)
    out = proc.stdout + proc.stderr
    assert proc.returncode != 0, f"{fail} suite failed but the step passed:\n{calls}"
    assert boom in out, f"failure output of {fail} hidden:\n{out}"
    for line in completed_elsewhere:
        assert line in out, f"step must wait on both groups and print the other's log, {line!r} missing:\n{out}"
    if must_not_run:
        assert must_not_run not in out, f"launch group must short-circuit on first-suite failure like &&"


def test_zsh_suites_step_keeps_syntax_checks_first(tmp_path):
    proc, calls = run_zsh_suites_step(tmp_path, syntax_fail=True)
    assert proc.returncode != 0, "step passed although the syntax check failed"
    lines = calls.splitlines()
    assert lines and lines[0] == SYNTAX_FIRST[0]
    assert all(l.startswith("syntax ") for l in lines), \
        f"a suite started although the syntax check failed:\n{calls}"
    assert not (tmp_path / "scratch" / "started-launch").exists()
    assert not (tmp_path / "scratch" / "started-install").exists()
