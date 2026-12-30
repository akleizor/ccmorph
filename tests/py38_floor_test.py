"""GH-2300: the actual-3.8 floor smoke accepts the tree and rejects landed 3.9+ forms.

The PR job verifies Python 3.13, so a 3.9+ API in the suite only turns red on the
post-landing python-floor job. scripts/ci/py38-floor-smoke runs the floor before
landing; this file proves that check keeps its teeth: each of the three landed
forms goes into a copy of the tree and the check must exit red, naming
the incompatible method/type and the floor-compatible replacement.

These tests need a Python 3.8 floor interpreter with the suite's test packages:
`CCMORPH_PY38=<that interpreter>` (CI's 3.8 floor job and the floor smoke's venv
both qualify; the current interpreter counts when it is itself 3.8).
"""
import os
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
# and what the red must name (incompatible method/type, and the replacement).
LANDED_FORMS = {
    "doctor-removeprefix-fixture": (
        "tests/doctor_test.py",
        'default_route = line[len("route="):].strip()',
        'default_route = line.removeprefix("route=").strip()',
        ["removeprefix", "floor-compatible replacement", "phase fixture-smoke"],
    ),
    "docs-subscripted-annotation": (
        "tests/docs_refs_test.py",
        "from __future__ import annotations  # 3.8 floor: evaluated Iterator[Path] needs 3.9+ (GH-2300)",
        "",
        ["not subscriptable", "floor-compatible replacement", "phase collection"],
    ),
    "fake-daemon-silent-swallow": (
        "tests/fake_daemon.py",
        "return (out[len(prefix):] if out.startswith(prefix) else out).strip()",
        'return out.removeprefix("ccmorph ").strip()',
        ["read_core_version", "removeprefix", "floor-compatible replacement", "phase fixture-smoke"],
    ),
}


def floor_tree(tmp_path, form):
    """A copy of the live tests/ with one floor break re-landed: the fixed line of
    `form` replaced by the landed text, with the real core linked where the fixture
    stamps process starts through it."""
    rel, fixed, landed, _ = LANDED_FORMS[form]
    shutil.copytree(ROOT / "tests", tmp_path / "tests")
    shutil.copy2(ROOT / "pytest.ini", tmp_path / "pytest.ini")
    (tmp_path / "bin").mkdir()
    (tmp_path / "bin" / "ccmorph").symlink_to(ROOT / "bin" / "ccmorph")
    path = tmp_path / rel
    text = path.read_text()
    assert fixed in text, f"the fixed line the mutation replaces drifted in {rel}"
    path.write_text(text.replace(fixed, landed, 1))
    return tmp_path


@needs_floor
@needs_core
def test_floor_smoke_accepts_the_tree():
    proc = run_smoke(ROOT)
    assert proc.returncode == 0, f"green tree went red:\n{proc.stdout}{proc.stderr}"
    assert "py38-floor-smoke: green on Python 3.8" in proc.stdout
    assert "phase collection" in proc.stdout and "phase fixture-smoke" in proc.stdout
    assert "read_core_version" in proc.stdout, "the fake daemon version read must be part of the smoke"


@needs_floor
@needs_core
@pytest.mark.parametrize("form", list(LANDED_FORMS))
def test_floor_smoke_rejects_the_landed_form(tmp_path, form):
    tree = floor_tree(tmp_path, form)
    proc = run_smoke(tree)
    out = proc.stdout + proc.stderr
    assert proc.returncode == 1, f"{form} landed but the check passed (exit {proc.returncode}):\n{out}"
    for needle in LANDED_FORMS[form][3]:
        assert needle in out, f"{form}: the red must name {needle!r}:\n{out}"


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
