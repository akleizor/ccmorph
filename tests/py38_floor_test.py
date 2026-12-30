"""GH-2300: the actual-3.8 floor smoke accepts the tree and rejects landed 3.9+ forms.

The PR job verifies Python 3.13, so a 3.9+ API in the suite only turns red on the
post-landing python-floor job. scripts/ci/py38-floor-smoke runs the floor before
landing; this file proves that check keeps its teeth: each landed form goes into
a tree that first smokes green (whole repo via symlinks, tests/ copied), and the
run must then go red with its one phase failed and that phase's own diagnostics
naming the incompatible method/type and the floor-compatible replacement — a red
caused by the incomplete tree or matched in another phase's text proves nothing.

These tests need a Python 3.8 floor interpreter with the suite's test packages:
`CCMORPH_PY38=<that interpreter>` (CI's 3.8 floor job and the floor smoke's venv
both qualify; the current interpreter counts when it is itself 3.8).
"""
import os
import re
import shutil
import subprocess
import sys
from pathlib import Path

import pytest

from support import HANG_TIMEOUT

ROOT = Path(__file__).resolve().parents[1]
SMOKE = ROOT / "scripts" / "ci" / "py38-floor-smoke"


def _runs_38_with_pytest(exe):
    if not exe or not Path(exe).exists():
        return False
    probe = subprocess.run(
        [exe, "-c", "import sys\nimport pytest\n"
                    "raise SystemExit(0 if sys.version_info[:2] == (3, 8) else 1)"],
        capture_output=True, text=True, timeout=HANG_TIMEOUT,
    )
    return probe.returncode == 0


def find_floor():
    """The 3.8 interpreter the check may drive: an explicit one, this interpreter when it
    is itself the floor (CI's python-floor 3.8 job), or floor-named interpreters on PATH."""
    cands = [os.environ.get("CCMORPH_PY38", "").strip()]
    if sys.version_info[:2] == (3, 8):
        cands.insert(0, sys.executable)
    cands += [shutil.which("python3.8"), shutil.which("python3.8.20")]
    for exe in cands:
        if _runs_38_with_pytest(exe):
            return exe
    return None


FLOOR = find_floor()
needs_floor = pytest.mark.skipif(
    FLOOR is None,
    reason="no Python 3.8 interpreter with pytest found "
           "(set CCMORPH_PY38 to one; CI's python-floor 3.8 job carries it)",
)

needs_core = pytest.mark.skipif(
    not (ROOT / "bin" / "ccmorph").exists(),
    reason="bin/ccmorph is not built: run `make build` first",
)


def run_smoke(repo, extra_env=None):
    env = {**os.environ, "CCMORPH_LIB_DIR": str(ROOT / "lib")}
    env.update(extra_env or {})
    return subprocess.run(
        [FLOOR, str(SMOKE), "--repo", str(repo)],
        cwd=str(ROOT), capture_output=True, text=True, timeout=HANG_TIMEOUT * 2, env=env,
    )


# Each landed form: the fixed line -> the landed 3.9+ line, the file it lives in,
# the one phase that must go FAIL, and what that phase's own failure block must
# name (the incompatible method/type, and the floor-compatible replacement).
# Form ids land in collected node ids, so no id may contain a diagnostic needle.
LANDED_FORMS = {
    "doctor-prefix-fixture": (
        "tests/doctor_test.py",
        'default_route = line[len("route="):].strip()',
        'default_route = line.removeprefix("route=").strip()',
        "fixture-smoke",
        ["removeprefix", "floor-compatible replacement"],
    ),
    "docs-subscripted-annotation": (
        "tests/docs_refs_test.py",
        "from __future__ import annotations  # 3.8 floor: evaluated Iterator[Path] needs 3.9+ (GH-2300)",
        "",
        "collection",
        ["not subscriptable", "floor-compatible replacement"],
    ),
    "fake-daemon-silent-swallow": (
        "tests/fake_daemon.py",
        "return (out[len(prefix):] if out.startswith(prefix) else out).strip()",
        'return out.removeprefix("ccmorph ").strip()',
        "fixture-smoke",
        ["read_core_version", "removeprefix", "floor-compatible replacement"],
    ),
}

# The smoke's per-phase verdict lines: "ok   phase <name> ..." / "FAIL phase <name> ...".
PHASE_VERDICT = re.compile(r"^(ok|FAIL)\s+phase ([a-z][a-z-]*)")


def phase_verdicts(output):
    """{phase: "ok" | "FAIL"} as the smoke reported each phase."""
    verdicts = {}
    for line in output.splitlines():
        m = PHASE_VERDICT.match(line)
        if m:
            verdicts[m.group(2)] = m.group(1)
    return verdicts


def phase_failure_block(output, phase):
    """The lines the smoke echoed under `FAIL phase <phase>` — that phase's own
    echoed output plus its hints — up to the next verdict or the summary."""
    lines = output.splitlines()
    start = None
    for i, line in enumerate(lines):
        m = PHASE_VERDICT.match(line)
        if m and m.group(1) == "FAIL" and m.group(2) == phase:
            start = i
            break
    assert start is not None, f"the smoke never printed FAIL for phase {phase}:\n{output}"
    block = []
    for line in lines[start + 1:]:
        if PHASE_VERDICT.match(line) or line.startswith("py38-floor-smoke:"):
            break
        block.append(line)
    return "\n".join(block)


def floor_tree(tmp_path, form):
    """The repo as the smoke sees it, with one landed 3.9+ form re-landed.

    Every top-level entry except tests/ and .git is symlinked in and tests/ is
    copied for the mutation: collection imports repo-level inputs (the docs
    guard reads .go-arch-lint.yml, the verify-eval cases parametrize from
    .agents/skills), so a bare tests/ copy goes collection-red for reasons
    unrelated to any landed form. The unmutated tree must run the smoke green
    first — a tree that is already red cannot show the smoke rejecting the
    mutation — and only then is the landed text applied."""
    rel, fixed, landed, _phase, _needles = LANDED_FORMS[form]
    repo = tmp_path / "repo"
    repo.mkdir()
    for entry in ROOT.iterdir():
        if entry.name not in {"tests", ".git"}:
            os.symlink(entry.resolve(), repo / entry.name)
    shutil.copytree(ROOT / "tests", repo / "tests",
                    ignore=shutil.ignore_patterns("__pycache__", ".pytest_cache"))
    pre = run_smoke(repo)
    assert pre.returncode == 0, (
        f"the mutation tree did not smoke green before mutating {form}; a tree that is "
        f"already red proves nothing about the landed form:\n{pre.stdout}{pre.stderr}")
    path = repo / rel
    text = path.read_text()
    assert fixed in text, f"the fixed line the mutation replaces drifted in {rel}"
    path.write_text(text.replace(fixed, landed, 1))
    return repo


@needs_floor
@needs_core
def test_floor_smoke_accepts_the_tree():
    proc = run_smoke(ROOT)
    assert proc.returncode == 0, f"green tree went red:\n{proc.stdout}{proc.stderr}"
    assert "py38-floor-smoke: green on Python 3.8" in proc.stdout
    assert "phase collection" in proc.stdout and "phase fixture-smoke" in proc.stdout
    assert phase_verdicts(proc.stdout) == {"collection": "ok", "fixture-smoke": "ok"}, (
        f"every phase must report its own ok verdict:\n{proc.stdout}")
    assert "read_core_version" in proc.stdout, "the fake daemon version read must be part of the smoke"


@needs_floor
@needs_core
@pytest.mark.parametrize("form", list(LANDED_FORMS))
def test_floor_smoke_rejects_the_landed_form(tmp_path, form):
    _rel, _fixed, _landed, phase, needles = LANDED_FORMS[form]
    tree = floor_tree(tmp_path, form)
    proc = run_smoke(tree)
    out = proc.stdout + proc.stderr
    assert proc.returncode == 1, f"{form} landed but the check passed (exit {proc.returncode}):\n{out}"
    verdicts = phase_verdicts(out)
    other = "collection" if phase == "fixture-smoke" else "fixture-smoke"
    assert verdicts == {phase: "FAIL", other: "ok"}, (
        f"{form}: only phase {phase} may fail — the tree smoked green before the mutation, "
        f"so anything else red is the tree, not the landed form; got {verdicts}:\n{out}")
    block = phase_failure_block(out, phase)
    for needle in needles:
        assert needle in block, (
            f"{form}: the phase {phase} failure must name {needle!r} in its own diagnostics:\n{block}")


@pytest.mark.skipif(
    sys.version_info[:2] == (3, 8), reason="the current interpreter is the floor itself"
)
def test_floor_smoke_refuses_a_wrong_floor_interpreter():
    # The check exists to prove the floor, so it may not prove it on a stand-in:
    # running it under this non-3.8 interpreter must go red on the check itself,
    # before any phase could look green through the wrong lens.
    proc = subprocess.run(
        [sys.executable, str(SMOKE), "--repo", str(ROOT)],
        cwd=str(ROOT), capture_output=True, text=True, timeout=HANG_TIMEOUT,
    )
    assert proc.returncode == 2, f"a non-3.8 check interpreter went through:\n{proc.stdout}{proc.stderr}"
    assert "actual 3.8 floor" in proc.stdout
