"""A session's inline plugin registration outlives the package upgrade.

Claude Code loads ccmorph's plugin from the directory `CLAUDE_CODE_PLUGIN_DIRS`
names when the session starts, and the running session keeps that path. Under
Homebrew the path was the versioned Cellar keg, which an upgrade moves and a
cleanup deletes; the session's hooks then run a missing core. The registration
must name brew's stable opt/ccmorph keg, so a session that loaded it before the
upgrade still runs its hooks after, and a fresh launch names it too.

The session is a stub that registers what Claude Code would: the plugin path it
was handed and the profile's SessionStart hook command from the settings the
launch wrote. The upgrade is a second keg, the opt link re-pointed at it, and
the first keg deleted — the running session's registration is never rewritten.
"""
import json
import os
import shutil
import subprocess
from pathlib import Path

import pytest

from support import HANG_TIMEOUT, needs_shim

pytestmark = needs_shim
ROOT = Path(__file__).resolve().parents[1]

# What a Claude Code session keeps from its start: the plugin directory it was
# launched with, and the SessionStart hook command its settings carried.
SESSION = '''#!/usr/bin/env python3
import json, os, sys
if any(a == "--help" for a in sys.argv[1:]):
    sys.exit(0)
settings = {}
path = os.path.join(os.environ.get("CLAUDE_CONFIG_DIR", ""), "settings.json")
if os.path.exists(path):
    settings = json.load(open(path))
start = [h["command"] for entry in settings.get("hooks", {}).get("SessionStart", [])
         for h in entry.get("hooks", []) if "ccmorph-core" in h.get("command", "")]
json.dump({"plugin_dirs": os.environ.get("CLAUDE_CODE_PLUGIN_DIRS", ""),
           "session_start": start},
          open(os.path.join(os.environ["HOME"], "registration.json"), "w"))
sys.exit(0)
'''


def keg(brew, version):
    """One Homebrew keg: the core and the plugin under libexec/, as the formula
    lays them out."""
    root = brew / "Cellar/ccmorph" / version
    libexec = root / "libexec"
    (libexec / "libexec").mkdir(parents=True)
    shutil.copy2(ROOT / "libexec/ccmorph-core", libexec / "libexec/ccmorph-core")
    (libexec / "libexec/ccmorph-core").chmod(0o755)
    shutil.copytree(ROOT / "share/claude-plugin", libexec / "share/claude-plugin")
    return root


def env_for(home, state, lib):
    (home / "bin").mkdir(parents=True, exist_ok=True)
    (home / "bin/claude").write_text(SESSION)
    (home / "bin/claude").chmod(0o755)
    (home / ".claude/projects").mkdir(parents=True, exist_ok=True)
    (home / "tmp").mkdir(exist_ok=True)
    return {"HOME": str(home), "PATH": f"{home}/bin:/usr/bin:/bin",
            "LANG": "C.UTF-8", "LC_ALL": "C.UTF-8", "TMPDIR": str(home / "tmp"),
            "XDG_CONFIG_HOME": str(home / ".config"),
            "CCMORPH_STATE_DIR": str(state), "CCMORPH_LIB_DIR": str(lib),
            "CCMORPH_CONTEXT_LOCKED": "1"}


def test_a_session_registered_before_an_upgrade_runs_its_hooks_after(tmp_path):
    brew = tmp_path / "brew"
    keg(brew, "0.6.14")
    opt = brew / "opt/ccmorph"
    opt.parent.mkdir(parents=True)
    opt.symlink_to(brew / "Cellar/ccmorph/0.6.14")
    state = tmp_path / "state"
    state.mkdir()
    (state / "sub.conf").write_text('type=sub\nemail={{EMAIL_pluginupgrade}}\n')
    env = env_for(tmp_path / "home", state, brew / "Cellar/ccmorph/0.6.14/libexec/lib")

    # The session starts before the upgrade and keeps what it registered.
    ran = subprocess.run([str(ROOT / "bin/ccmorph"), "run", "sub", "--", "-p", "hi"],
                         env=env, stdin=subprocess.DEVNULL, capture_output=True, text=True,
                         timeout=HANG_TIMEOUT)
    assert ran.returncode == 0, ran.stdout + ran.stderr
    registration = json.loads((tmp_path / "home/registration.json").read_text())
    plugin = str(opt / "libexec/share/claude-plugin")
    assert registration["plugin_dirs"] == plugin, registration["plugin_dirs"]
    (start,) = registration["session_start"]
    hooks = json.loads((Path(registration["plugin_dirs"]) / "hooks/hooks.json").read_text())
    command = hooks["hooks"]["UserPromptSubmit"][0]["hooks"][0]["command"]

    # The upgrade: a new keg, the opt link re-pointed at it, the old keg gone.
    keg(brew, "0.6.15")
    opt.unlink()
    opt.symlink_to(brew / "Cellar/ccmorph/0.6.15")
    shutil.rmtree(brew / "Cellar/ccmorph/0.6.14")

    # The running session's SessionStart hook still runs, and records its cursor.
    transcript = tmp_path / "transcript.jsonl"
    transcript.write_text("")
    payload = json.dumps({"session_id": "s1", "hook_event_name": "SessionStart",
                          "transcript_path": str(transcript)})
    ran = subprocess.run(["sh", "-c", start], env=env, input=payload, text=True,
                         capture_output=True, timeout=HANG_TIMEOUT)
    assert ran.returncode == 0, ran.stderr
    assert list((tmp_path / "home/.local/state/ccmorph/usage-cursors").glob("*.json")), \
        "the pre-upgrade SessionStart hook did not run the core after the upgrade"

    # The plugin registration the session loaded still answers a prompt.
    prompt = json.dumps({"session_id": "s1", "hook_event_name": "UserPromptSubmit",
                         "prompt": "/ccmorph:profile"})
    hook_env = dict(env, CLAUDE_PLUGIN_ROOT=registration["plugin_dirs"], CCMORPH_PROFILE="sub")
    ran = subprocess.run(["sh", "-c", command], env=hook_env, input=prompt, text=True,
                         capture_output=True, timeout=HANG_TIMEOUT)
    assert ran.returncode == 0, ran.stderr
    assert json.loads(ran.stdout) == {"decision": "block", "reason": "sub"}

    # And the same registered command answers a SessionStart event afterwards
    # without running a missing file: the criterion's event on the plugin.
    ran = subprocess.run(["sh", "-c", command], env=hook_env,
                         input=json.dumps({"session_id": "s1", "hook_event_name": "SessionStart"}),
                         text=True, capture_output=True, timeout=HANG_TIMEOUT)
    assert ran.returncode == 0, ran.stderr
    assert ran.stdout == ""

    # A fresh launch after the upgrade names the same stable keg.
    fresh = env_for(tmp_path / "home", state, brew / "Cellar/ccmorph/0.6.15/libexec/lib")
    ran = subprocess.run([str(ROOT / "bin/ccmorph"), "run", "sub", "--", "-p", "hi"],
                         env=fresh, stdin=subprocess.DEVNULL, capture_output=True, text=True,
                         timeout=HANG_TIMEOUT)
    assert ran.returncode == 0, ran.stdout + ran.stderr
    registration = json.loads((tmp_path / "home/registration.json").read_text())
    assert registration["plugin_dirs"] == plugin, registration["plugin_dirs"]
    (start,) = registration["session_start"]
    assert start.split()[0] == plugin.replace("/share/claude-plugin", "") + \
        "/libexec/ccmorph-core", start
    ran = subprocess.run(["sh", "-c", start], env=fresh, input=payload, text=True,
                         capture_output=True, timeout=HANG_TIMEOUT)
    assert ran.returncode == 0, ran.stderr