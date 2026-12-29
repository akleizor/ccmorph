"""CCMORPH_HOME and --home keep every ccmorph write inside one directory.

In sandboxed or network-segregated environments where $HOME is read-only or
inaccessible, setting CCMORPH_HOME=<dir> (or passing `ccmorph --home <dir>`)
redirects profile config, derived state (usage/quota/masking) and the shared
Claude harness layer into <dir>/{config,state,claude} with zero writes to $HOME.
"""
from __future__ import annotations

import json
import os
from pathlib import Path
import shutil
import stat
import subprocess
import time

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


CLAUDE_STOP_TURN = r"""#!/usr/bin/env python3
import json, os, subprocess, sys
home = os.environ["HOME"]
cfg = os.environ["CLAUDE_CONFIG_DIR"]
with open(os.path.join(cfg, "settings.json")) as f:
    settings = json.load(f)
commands = [h["command"]
            for entry in settings.get("hooks", {}).get("Stop", [])
            for h in entry.get("hooks", [])]
usage = {"input_tokens": 10, "output_tokens": 25, "cache_read_input_tokens": 0}
blocks = [("u1", "thinking"), ("u2", "text"), ("u3", "tool_use")]
transcript = os.path.join(home, "transcript.jsonl")
with open(transcript, "w") as f:
    f.write(json.dumps({"type": "user", "uuid": "u0",
                        "message": {"role": "user", "content": "hi"}}) + "\n")
    for uuid, block in blocks:
        f.write(json.dumps({
            "type": "assistant", "uuid": uuid, "requestId": "req_ccmorph_home",
            "timestamp": "2026-11-05T10:00:00.000Z",
            "message": {"id": "msg_ccmorph_home", "model": "claude-opus-5-5",
                        "usage": usage},
            "content": [{"type": block}]}) + "\n")
hook_input = json.dumps({"session_id": "s1", "transcript_path": transcript,
                         "hook_event_name": "Stop"})
for command in commands:
    done = subprocess.run(["sh", "-c", command], input=hook_input, text=True,
                          capture_output=True, timeout=60)
    if done.returncode != 0:
        sys.stderr.write(done.stderr)
        sys.exit(done.returncode)
sys.exit(0)
"""


def _make_stop_turn_stub(stub_bin: Path) -> None:
    stub_bin.mkdir(parents=True, exist_ok=True)
    claude = stub_bin / "claude"
    claude.write_text(CLAUDE_STOP_TURN, encoding="utf-8")
    claude.chmod(0o755)
    security = stub_bin / "security"
    security.write_text("#!/bin/sh\nexit 1\n", encoding="utf-8")
    security.chmod(0o755)


def _write_receipt(usage: Path, name: str, rid: str, profile: str) -> None:
    usage.mkdir(parents=True, exist_ok=True)
    (usage / name).write_text(json.dumps({
        "schema": 1,
        "response_id": rid,
        "response_model": "claude-opus-5-5",
        "timestamp": "2026-10-16T10:00:00.000Z",
        "task": None,
        "attempt": 1,
        "profile": profile,
        "complete": True,
        "usage": {
            "input_tokens": 1000,
            "output_tokens": 100,
            "cache_read_input_tokens": 0,
            "cost": 1.25,
        },
    }), encoding="utf-8")


def _seed_prices(state: Path) -> None:
    state.mkdir(parents=True, exist_ok=True)
    now = int(time.time())
    for label in ("anthropic", "any"):
        (state / ("prices-owned-%s.json" % label)).write_text(json.dumps({
            "host": "owned:" + label,
            "fetched": now,
            "models": {"claude-opus-5-5": {
                "input": 4, "output": 20, "cache_read": 0.2, "cache_write": 5,
            }},
        }), encoding="utf-8")


def _receipt_rows(usage: Path) -> list[dict]:
    rows = []
    if not usage.exists():
        return rows
    for path in sorted(usage.rglob("*.json")):
        rows.append(json.loads(path.read_text(encoding="utf-8")))
    return rows


def _symlink_roots(base: Path):
    physical = base / "physical" / "target"
    physical_child = physical / "child"
    physical_child.mkdir(parents=True)
    lex = base / "lex"
    lex.mkdir(parents=True)
    (lex / "link").symlink_to(physical_child, target_is_directory=True)
    physical_home = physical / "box"
    lexical_home = lex / "box"
    (physical_home / "config").mkdir(parents=True)
    (physical_home / "config" / "os_only.conf").write_text(
        "type=sub\nemail=user@example.com\n", encoding="utf-8"
    )
    (lexical_home / "config").mkdir(parents=True)
    (lexical_home / "config" / "lex_only.conf").write_text(
        "type=sub\nemail=user@example.com\n", encoding="utf-8"
    )
    physical_usage = physical_home / "state" / "usage"
    lexical_usage = lexical_home / "state" / "usage"
    _write_receipt(physical_usage, "physical-fixture.json",
                   "physical-fixture", "physical_fixture")
    _write_receipt(lexical_usage, "lexical-fixture.json",
                   "lexical-fixture", "lexical_fixture")
    _seed_prices(physical_home / "state")
    _seed_prices(lexical_home / "state")
    return physical_home, lexical_home, physical_usage, lexical_usage


def _fresh_roots(base: Path):
    physical = base / "physical" / "fresh-target"
    physical_child = physical / "child"
    physical_child.mkdir(parents=True)
    lex = base / "fresh-lex"
    lex.mkdir(parents=True)
    (lex / "link").symlink_to(physical_child, target_is_directory=True)
    return physical / "freshbox", lex / "freshbox"


def test_ccmorph_home_symlink_dotdot_agrees_across_list_runtime_and_default_export(tmp_path):
    """One OS-resolved CCMORPH_HOME root is used by env, both --home flags, the
    Stop hook's runtime usage row, and default usage-export, for relative
    spellings and fresh nonexistent roots. A symlink followed by `..` names the
    physical `box`, never the lexically collapsed one."""
    tmp_path = tmp_path.resolve()
    home = tmp_path / "runner-home"
    core = home / ".config" / "ccmorph" / "libexec" / "ccmorph-core"
    core.parent.mkdir(parents=True)
    shutil.copy2(ROOT / "libexec" / "ccmorph-core", core)
    core.chmod(0o755)
    stub_bin = tmp_path / "bin"
    _make_stop_turn_stub(stub_bin)
    base_env = _base_env(home, stub_bin)

    interfaces = (
        ("env", lambda spelling: []),
        ("--home", lambda spelling: ["--home", spelling]),
        ("--home=", lambda spelling: ["--home=" + spelling]),
    )
    for label, flag_args in interfaces:
        base = tmp_path / label.replace("=", "_")
        base.mkdir()
        physical_home, lexical_home, physical_usage, lexical_usage = _symlink_roots(base)
        spelling = "lex/link/../box"
        env = dict(base_env)
        if label == "env":
            env["CCMORPH_HOME"] = spelling
        else:
            env["CCMORPH_HOME"] = str(lexical_home)

        listed = subprocess.run(
            [str(CCMORPH), *flag_args(spelling), "list"],
            env=env, cwd=base, text=True, capture_output=True, timeout=HANG_TIMEOUT,
        )
        assert listed.returncode == 0, (label, listed.stderr)
        assert "os_only" in listed.stdout, (label, listed.stdout)
        assert "lex_only" not in listed.stdout, (label, listed.stdout)

        ran = subprocess.run(
            [str(CCMORPH), *flag_args(spelling), "run", "os_only"],
            env=env, cwd=base, text=True, capture_output=True, timeout=HANG_TIMEOUT,
        )
        assert ran.returncode == 0, (label, ran.stderr, ran.stdout)
        physical_rows = _receipt_rows(physical_usage)
        lexical_rows = _receipt_rows(lexical_usage)
        assert any(r.get("profile") == "os_only" for r in physical_rows), (label, physical_rows)
        assert not any(r.get("profile") == "os_only" for r in lexical_rows), (label, lexical_rows)
        assert any(r.get("profile") == "physical_fixture" for r in physical_rows)
        assert any(r.get("profile") == "lexical_fixture" for r in lexical_rows)

        export_env = {**base_env, "CCMORPH_HOME": spelling}
        helped = subprocess.run(
            [str(EXPORTER), "--help"],
            env=export_env, cwd=base, text=True, capture_output=True, timeout=HANG_TIMEOUT,
        )
        assert helped.returncode == 0, (label, helped.stderr)
        assert f"Default --source: {physical_home / 'state' / 'usage'}" in helped.stdout.splitlines(), (
            label, helped.stdout
        )

        output = base / "export"
        exported = subprocess.run(
            [str(EXPORTER), "--output", str(output)],
            env=export_env, cwd=base, text=True, capture_output=True, timeout=HANG_TIMEOUT,
        )
        assert exported.returncode == 0, (label, exported.stderr, exported.stdout)
        assert str(physical_home / "state" / "usage") in exported.stdout, (label, exported.stdout)
        assert str(lexical_home / "state" / "usage") not in exported.stdout, (label, exported.stdout)
        folders = sorted(p.name for p in (output / "projects").iterdir())
        assert folders == ["os_only", "physical_fixture"], (label, folders)
        exported_records = [json.loads(line)
                            for p in (output / "projects").rglob("*.jsonl")
                            for line in p.read_text(encoding="utf-8").splitlines() if line]
        exported_profiles = {r["ccmorph"]["profile"] for r in exported_records}
        assert exported_profiles == {"os_only", "physical_fixture"}, (
            label, exported_profiles
        )

        fresh_physical, fresh_lexical = _fresh_roots(base)
        fresh_env = dict(base_env)
        if label == "env":
            fresh_env["CCMORPH_HOME"] = "fresh-lex/link/../freshbox"
        else:
            fresh_env["CCMORPH_HOME"] = str(fresh_lexical)
        fresh = subprocess.run(
            [str(CCMORPH), *flag_args("fresh-lex/link/../freshbox"), "list"],
            env=fresh_env, cwd=base, text=True, capture_output=True, timeout=HANG_TIMEOUT,
        )
        assert fresh.returncode == 0, (label, fresh.stderr)
        assert (fresh_physical / "config" / "profiles").is_dir(), (label, fresh.stdout)
        assert not fresh_lexical.exists(), (label, fresh.stdout)


def test_ccmorph_home_runs_end_to_end_with_readonly_home(tmp_path):
    """All ccmorph operations succeed inside CCMORPH_HOME when $HOME is 0500."""
    tmp_path = tmp_path.resolve()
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
