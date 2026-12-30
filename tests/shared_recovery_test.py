"""Provisioning shares absent paths and preserves local overrides."""
import os
from pathlib import Path
import subprocess

import pytest

from support import HANG_TIMEOUT

ROOT = Path(__file__).resolve().parents[1]


def provision_override(tmp_path, name):
    # Exercise the public provisioning path with independent local and shared trees.
    state = tmp_path / "state"
    original = state / "profiles" / "gw" / name
    shared = tmp_path / ".claude" / name
    original.mkdir(parents=True)
    shared.mkdir(parents=True)
    (state / "gw.conf").write_text("type=sub\nemail=me@example.invalid\n")
    (original / "private").write_text("profile content")
    (shared / "private").write_text("shared content")
    (original / "new").write_text("new content")
    env = {k: v for k, v in os.environ.items()
           if not k.startswith(("CCMORPH_", "_CCMORPH_", "CLAUDE_", "ANTHROPIC_"))}
    env.update(HOME=str(tmp_path), ZDOTDIR=str(tmp_path),
               CCMORPH_STATE_DIR=str(state), CCMORPH_LIB_DIR=str(ROOT / "lib"))
    argv = ["zsh", "-fc", '. "$1"; ccmorph _env gw', "_", str(ROOT / "tests/harness/ccmorph.sh")]
    result = subprocess.run(argv, env=env, text=True, capture_output=True, timeout=HANG_TIMEOUT)
    return result, original, shared


@pytest.mark.parametrize("name", [
    "skills", "hooks", "plugins", "commands", "output-styles", "rules", "agents",
    "session-env", "file-history", "projects", "paste-cache",
])
def test_local_directory_overrides_are_preserved(tmp_path, name):
    result, local, shared = provision_override(tmp_path, name)
    assert result.returncode == 0, result.stderr
    assert local.is_dir() and not local.is_symlink()
    assert (local / "private").read_text() == "profile content"
    assert (local / "new").read_text() == "new content"
    assert (shared / "private").read_text() == "shared content"
    assert not (shared / "new").exists()
