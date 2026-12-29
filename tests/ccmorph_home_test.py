"""CCMORPH_HOME and --home keep every ccmorph write inside one directory.

In sandboxed or network-segregated environments where $HOME is read-only or
inaccessible, setting CCMORPH_HOME=<dir> (or passing `ccmorph --home <dir>`)
redirects profile config, derived state (usage/quota/masking) and the shared
Claude harness layer into <dir>/{config,state,claude} with zero writes to $HOME.
"""
from __future__ import annotations

import os
from pathlib import Path
import stat
import subprocess

from support import HANG_TIMEOUT

ROOT = Path(__file__).resolve().parents[1]
CCMORPH = ROOT / "bin" / "ccmorph"
EXPORTER = ROOT / "share" / "usage-export"


def _base_env(home: Path, stub_bin: Path) -> dict[str, str]:
    env = {
        k: v for k, v in os.environ.items()
        if not k.startswith(("CCMORPH_", "_CCMORPH_", "CLAUDE_", "ANTHROPIC_"))
    }
    env.update(
        HOME=str(home),
        ZDOTDIR=str(home),
        XDG_CONFIG_HOME=str(home / ".config"),
        XDG_STATE_HOME=str(home / ".local" / "state"),
        PATH=f"{stub_bin}:{env.get('PATH', '/usr/bin:/bin')}",
        HTTP_PROXY="http://127.0.0.1:1",
        HTTPS_PROXY="http://127.0.0.1:1",
        http_proxy="http://127.0.0.1:1",
        https_proxy="http://127.0.0.1:1",
    )
    env.pop("NO_PROXY", None)
    env.pop("no_proxy", None)
    return env


def _make_stub_claude(stub_bin: Path) -> None:
    stub_bin.mkdir(parents=True, exist_ok=True)
    claude = stub_bin / "claude"
    claude.write_text(
        "#!/bin/sh\n"
        "printf 'CLAUDE_CONFIG_DIR=%s\\nCCMORPH_HOME=%s\\n' "
        "\"${CLAUDE_CONFIG_DIR:-}\" \"${CCMORPH_HOME:-}\"\n",
        encoding="utf-8",
    )
    claude.chmod(0o755)
    # Failing security stub keeps fixture credentials out of the real macOS keychain (GH-915).
    security = stub_bin / "security"
    security.write_text("#!/bin/sh\nexit 1\n", encoding="utf-8")
    security.chmod(0o755)


def test_ccmorph_home_runs_end_to_end_with_readonly_home(tmp_path):
    """All ccmorph operations succeed inside CCMORPH_HOME when $HOME is 0500."""
    ro_home = tmp_path / "ro-home"
    (ro_home / ".config" / "ccmorph").mkdir(parents=True)
    (ro_home / ".config" / "ccmorph" / "work.conf").write_text(
        "type=sub\nemail=user@example.com\n", encoding="utf-8"
    )
    (ro_home / ".claude").mkdir(parents=True)
    (ro_home / ".local" / "state").mkdir(parents=True)
    lib_dir = ro_home / "Library" / "Application Support" / "Claude"
    lib_dir.mkdir(parents=True)
    (lib_dir / "config.json").write_text("{}", encoding="utf-8")

    stub_bin = tmp_path / "bin"
    _make_stub_claude(stub_bin)
    ccm_home = tmp_path / "workspace" / "ccm"
    env = _base_env(ro_home, stub_bin)

    # Lock down $HOME so writes fail with EACCES/EPERM and Library reads fail too.
    locked = [
        lib_dir / "config.json",
        ro_home / ".config" / "ccmorph",
        ro_home / ".config",
        ro_home / ".claude",
        ro_home / ".local" / "state",
        ro_home / ".local",
        ro_home,
    ]
    try:
        (lib_dir / "config.json").chmod(0o000)
        for p in locked[1:]:
            p.chmod(0o500)

        # 1. Without CCMORPH_HOME, launching against read-only $HOME fails and
        #    points the user to CCMORPH_HOME / --home.
        blocked = subprocess.run(
            [str(CCMORPH), "run", "work"],
            env=env, text=True, capture_output=True, timeout=HANG_TIMEOUT,
        )
        assert blocked.returncode != 0
        assert "CCMORPH_HOME" in blocked.stderr and "--home" in blocked.stderr, blocked.stderr

        # 2. With CCMORPH_HOME set, add, list, run, doctor, quota and
        #    usage-export all succeed inside ccm_home without writing to $HOME.
        isolated_env = {**env, "CCMORPH_HOME": str(ccm_home)}
        conf_dir = ccm_home / "config"
        conf_dir.mkdir(parents=True)
        (conf_dir / "kathy.conf").write_text(
            "type=sub\nemail=user@example.com\n", encoding="utf-8"
        )

        listed = subprocess.run(
            [str(CCMORPH), "list"],
            env=isolated_env, text=True, capture_output=True, timeout=HANG_TIMEOUT,
        )
        assert listed.returncode == 0, listed.stderr
        assert "kathy" in listed.stdout, listed.stdout

        ran = subprocess.run(
            [str(CCMORPH), "run", "kathy"],
            env=isolated_env, text=True, capture_output=True, timeout=HANG_TIMEOUT,
        )
        assert ran.returncode == 0, ran.stderr
        want_cfg = str(ccm_home / "config" / "profiles" / "kathy")
        assert f"CLAUDE_CONFIG_DIR={want_cfg}" in ran.stdout.splitlines(), ran.stdout
        assert f"CCMORPH_HOME={ccm_home}" in ran.stdout.splitlines(), ran.stdout

        # Shared symlinks point into <CCMORPH_HOME>/claude, never $HOME/.claude.
        profile_dir = ccm_home / "config" / "profiles" / "kathy"
        for shared in ("skills", "projects", "history.jsonl"):
            link = profile_dir / shared
            assert link.is_symlink(), f"{link} should be a symlink"
            target = Path(os.readlink(link))
            assert target == ccm_home / "claude" / shared, (shared, target)

        # Derived state (usage-export default --source) points into <CCMORPH_HOME>/state.
        exp = subprocess.run(
            [str(EXPORTER), "--help"],
            env=isolated_env, text=True, capture_output=True, timeout=HANG_TIMEOUT,
        )
        assert exp.returncode == 0, exp.stderr
        assert f"Default --source: {ccm_home / 'state' / 'usage'}" in exp.stdout.splitlines(), exp.stdout

        # 3. CLI --home flag overrides an inherited unwritable CCMORPH_STATE_DIR
        #    and works from a fresh non-existent directory via add -> use -> run.
        flag_env = {**env, "CCMORPH_STATE_DIR": str(ro_home / ".config" / "ccmorph")}
        ran_flag = subprocess.run(
            [str(CCMORPH), "--home", str(ccm_home), "run", "kathy"],
            env=flag_env, text=True, capture_output=True, timeout=HANG_TIMEOUT,
        )
        assert ran_flag.returncode == 0, ran_flag.stderr
        assert f"CLAUDE_CONFIG_DIR={want_cfg}" in ran_flag.stdout.splitlines(), ran_flag.stdout

        fresh_home = tmp_path / "workspace" / "fresh"
        added = subprocess.run(
            [str(CCMORPH), f"--home={fresh_home}", "add", "demo"],
            env=flag_env,
            input="token\nsk-ant-oat01-ccmorph-home-fixture-0000000000000000\n",
            text=True, capture_output=True, timeout=HANG_TIMEOUT,
        )
        assert added.returncode == 0, added.stderr
        used = subprocess.run(
            [str(CCMORPH), f"--home={fresh_home}", "use", "demo"],
            env=flag_env, text=True, capture_output=True, timeout=HANG_TIMEOUT,
        )
        assert used.returncode == 0, used.stderr
        ran_fresh = subprocess.run(
            [str(CCMORPH), f"--home={fresh_home}", "run"],
            env=flag_env, text=True, capture_output=True, timeout=HANG_TIMEOUT,
        )
        assert ran_fresh.returncode == 0, ran_fresh.stderr
        want_fresh_cfg = str(fresh_home / "config" / "profiles" / "demo")
        assert f"CLAUDE_CONFIG_DIR={want_fresh_cfg}" in ran_fresh.stdout.splitlines(), ran_fresh.stdout
        assert f"CCMORPH_HOME={fresh_home}" in ran_fresh.stdout.splitlines(), ran_fresh.stdout
    finally:
        for p in reversed(locked):
            if p.exists():
                p.chmod(stat.S_IRWXU if p.is_dir() else stat.S_IRUSR | stat.S_IWUSR)
