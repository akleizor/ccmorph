"""A profile write stays inside the suite's scratch roots (GH-1305).

A session that exports ccmorph's profile-path handoff (_CCMORPH_DIR,
_CCMORPH_PROFILE_DIRS) or the public roots (XDG_CONFIG_HOME, CCMORPH_STATE_DIR)
reaches every child the suite starts. The CLI's fromEnv prefers the private
handoff over the public roots, so a test that pins only CCMORPH_STATE_DIR in its
subprocess env still writes wherever the invoking session points. That is a
mechanism which can leave profiles a person does not recognise; it demonstrates
the escape, not where the profiles in the December report came from.

The suite discards those four inherited overrides at session start (conftest's
pytest_sessionstart); a test that sets one itself, after that point, keeps it.
This witness runs one real add through a fresh pytest process with all four
inherited, each naming a distinct synthetic operator root. The child test pins
its own scratch CCMORPH_STATE_DIR, so the run passes only when the inherited
handoff was discarded and the intentional override still worked — and the
operator roots, seeded with a .conf sentinel, are byte-for-byte unchanged.
"""

from __future__ import annotations

import os
import re
import subprocess
import sys
from pathlib import Path

import pytest

from support import HANG_TIMEOUT, needs_shim

REPO = Path(__file__).resolve().parent.parent
NODE = ("tests/cli_messages_test.py::"
        "test_add_claude_account_without_claude_names_the_missing_cli_gh_789")
OVERRIDES = ("XDG_CONFIG_HOME", "CCMORPH_STATE_DIR", "_CCMORPH_DIR", "_CCMORPH_PROFILE_DIRS")
SENTINEL = b"sentinel: operator profile: do not touch\n"


def _seed(root: Path, label: str) -> Path:
    """A synthetic operator root holding one .conf sentinel, named for its role."""
    root.mkdir(parents=True)
    (root / f"operator-{label}.conf").write_bytes(SENTINEL)
    return root


def _snapshot(root: Path) -> dict:
    """Every relative entry under root, and the bytes of every file in it."""
    return {str(p.relative_to(root)): (p.read_bytes() if p.is_file() else None)
            for p in sorted(root.rglob("*"))}


@needs_shim
def test_an_inherited_profile_handoff_cannot_steer_a_test_writer(tmp_path, monkeypatch):
    home, zdotdir, tmpdir = (tmp_path / name for name in ("home", "zdotdir", "tmp"))
    for d in (home, zdotdir, tmpdir):
        d.mkdir()
    # Distinct roots: the state root XDG_CONFIG_HOME selects is
    # $XDG_CONFIG_HOME/ccmorph, while CCMORPH_STATE_DIR is the state root
    # itself, and the private handoff's state and profile dirs are separate
    # again — a write through any one cannot be mistaken for another's.
    xdg_config = tmp_path / "xdg"
    _seed(xdg_config / "ccmorph", "xdg")
    state = _seed(tmp_path / "state", "state")
    private_state = _seed(tmp_path / "operator roots" / "private-state", "private-state")
    private_profiles = _seed(tmp_path / "operator roots" / "private-profiles", "private-profiles")
    roots = (xdg_config, state, private_state, private_profiles)
    before = [_snapshot(root) for root in roots]

    monkeypatch.setenv("PYTEST_ADDOPTS", "-k no_such_test")
    env = {name: value for name, value in os.environ.items() if name not in OVERRIDES}
    env.pop("PYTEST_ADDOPTS", None)  # the witness runs its own argv
    env.update({
        "HOME": str(home),
        "ZDOTDIR": str(zdotdir),
        "TMPDIR": str(tmpdir),
        "XDG_STATE_HOME": str(tmpdir / "state"),
        "XDG_CONFIG_HOME": str(xdg_config),
        "CCMORPH_STATE_DIR": str(state),
        "_CCMORPH_DIR": str(private_state),
        "_CCMORPH_PROFILE_DIRS": str(private_profiles),
    })
    proc = subprocess.run(
        [sys.executable, "-m", "pytest", "-q", "--color=no", "-p", "no:cacheprovider", "-p", "no:xdist", NODE],
        cwd=REPO, env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT)
    # A skipped, unselected or failing run proves nothing: the child's own
    # assertions are the evidence that its add succeeded in the scratch state.
    assert proc.returncode == 0, proc.stdout[-3000:] + proc.stderr[-3000:]
    lines = proc.stdout.splitlines()
    assert lines and re.fullmatch(r"1 passed in [0-9]+(?:\.[0-9]+)?s", lines[-1]), proc.stdout
    assert "skipped" not in proc.stdout, proc.stdout[-3000:]
    assert "no tests ran" not in proc.stdout, proc.stdout[-3000:]

    after = [_snapshot(root) for root in roots]
    for root, was, now in zip(roots, before, after):
        assert now == was, f"the child wrote into the synthetic operator root {root}: {now!r}"