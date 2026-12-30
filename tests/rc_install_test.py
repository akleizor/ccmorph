"""Remote Control installer, launch wrappers, and documented install routes."""
import os
import re
import shutil
from pathlib import Path
import plistlib
import subprocess
import tempfile

import pytest

from support import HANG_TIMEOUT

INSTALL = Path(__file__).resolve().parent.parent / "addons" / "remote-control" / "install.sh"
README = INSTALL.parent / "README.md"

# A `ccmorph-rc` invocation on the page: the command, then its first argument.
# `ccmorph-rc-hosts` never matches (no whitespace after `ccmorph-rc`), and a
# mention in prose carries a backtick before the space, not whitespace.
INVOCATION = re.compile(r"(?<![\w-])ccmorph-rc\s+(\S+)")

RC_VERBS = [pytest.param(verb, id=f"audit-26-r4-{verb}") for verb in ("rc", "rc-hosts")]


@pytest.fixture
def shell_env(tmp_path):
    tools = tmp_path / "tools"
    tools.mkdir()
    for name in ("dirname", "readlink"):
        (tools / name).symlink_to(shutil.which(name, path=os.defpath))
    assert shutil.which("python3", path=str(tools)) is None
    return {"PATH": str(tools), "HOME": str(tmp_path), "LC_ALL": "C"}


def _invoke_install(script: Path, home: Path, **overrides: str) -> subprocess.CompletedProcess:
    # A stub launchctl: bootstrap must not reach the operator's real launchd.
    stub = home / "bin"
    stub.mkdir(parents=True, exist_ok=True)
    (stub / "launchctl").write_text("#!/bin/sh\nexit 0\n")
    (stub / "launchctl").chmod(0o755)
    env = {k: v for k, v in os.environ.items() if not k.startswith(("CCMORPH_", "_CCMORPH_"))}
    env.update(HOME=str(home), ZDOTDIR=str(home), XDG_CONFIG_HOME=str(home / ".config"),
               PATH=f"{stub}:/usr/bin:/bin")
    env.update(overrides)
    return subprocess.run(["zsh", str(script)], env=env, text=True,
                          capture_output=True, timeout=HANG_TIMEOUT)


def _run_install(script: Path, home: Path, **overrides: str) -> dict:
    done = _invoke_install(script, home, **overrides)
    assert done.returncode == 0, done.stdout + done.stderr
    return plistlib.loads((home / "Library/LaunchAgents/com.ccmorph.rc-hosts.plist").read_bytes())


def test_supervisor_plist_is_interactive_and_kept_alive():
    with tempfile.TemporaryDirectory() as td:
        plist = _run_install(INSTALL, Path(td))
        # Interactive lifts launchd's CPU/IO throttling, so the poll loop keeps
        # its bridges online on a heavily loaded Mac.
        assert plist["ProcessType"] == "Interactive"
        assert plist["KeepAlive"] is True
        assert plist["ThrottleInterval"] == 2


@pytest.mark.parametrize(("setting", "suffix"), [
    pytest.param("CCMORPH_STATE_DIR", "", id="audit-34-d1-state-dir"),
    pytest.param("XDG_CONFIG_HOME", "ccmorph", id="audit-34-d1-xdg-config-home"),
])
def test_supervisor_plist_uses_the_installed_state_dir(tmp_path, setting, suffix):
    custom = tmp_path / "custom & <state>"
    state = custom / suffix
    plist = _run_install(INSTALL, tmp_path / "home", **{setting: str(custom)})
    assert (state / "rc-hosts").is_file()
    assert plist["EnvironmentVariables"]["CCMORPH_STATE_DIR"] == str(state)


def test_supervisor_plist_honors_ccmorph_home(tmp_path):
    custom_home = tmp_path / "root & <home>"
    plist = _run_install(INSTALL, tmp_path / "home", CCMORPH_HOME=str(custom_home))
    assert (custom_home / "config" / "rc-hosts").is_file()
    env = plist["EnvironmentVariables"]
    assert env["CCMORPH_HOME"] == str(custom_home)
    assert "CCMORPH_STATE_DIR" not in env

    override_state = tmp_path / "explicit-state"
    plist_both = _run_install(
        INSTALL, tmp_path / "home2",
        CCMORPH_HOME=str(custom_home), CCMORPH_STATE_DIR=str(override_state),
    )
    assert (override_state / "rc-hosts").is_file()
    env_both = plist_both["EnvironmentVariables"]
    assert env_both["CCMORPH_HOME"] == str(custom_home)
    assert env_both["CCMORPH_STATE_DIR"] == str(override_state)


def test_install_escapes_special_chars_in_script_and_home_paths(tmp_path):
    addons = tmp_path / "R&D" / "<rc>"
    addons.mkdir(parents=True)
    for name in ("install.sh", "ccmorph-rc", "ccmorph-rc-hosts"):
        shutil.copy2(INSTALL.parent / name, addons / name)
    home = tmp_path / "home & <user>"
    plist = _run_install(addons / "install.sh", home, CCMORPH_HOME="   ")
    assert plist["ProgramArguments"][-1] == str(addons / "ccmorph-rc-hosts")
    assert plist["WorkingDirectory"] == str(home)
    assert plist["StandardOutPath"] == str(home / "Library/Logs/ccmorph/rc-hosts.log")
    assert "CCMORPH_HOME" not in plist["EnvironmentVariables"]
    assert plist["EnvironmentVariables"]["CCMORPH_STATE_DIR"] == str(home / ".config/ccmorph")


def test_install_preserves_homebrew_opt_symlink(tmp_path):
    """install.sh invoked through a Homebrew opt symlink must write the logical
    opt path (not the versioned Cellar path) into ~/.local/bin and the plist."""
    cellar = tmp_path / "Cellar" / "ccmorph" / "0.6.4"
    addons = cellar / "libexec" / "addons" / "remote-control"
    addons.mkdir(parents=True)
    for name in ("install.sh", "ccmorph-rc", "ccmorph-rc-hosts"):
        shutil.copy(INSTALL.parent / name, addons / name)
    opt = tmp_path / "opt" / "ccmorph"
    opt.parent.mkdir(parents=True)
    opt.symlink_to(cellar)
    opt_addons = opt / "libexec" / "addons" / "remote-control"

    home = tmp_path / "home"
    plist = _run_install(opt_addons / "install.sh", home)
    for cmd in ("ccmorph-rc", "ccmorph-rc-hosts"):
        assert os.readlink(home / ".local" / "bin" / cmd) == str(opt_addons / cmd)
    assert plist["ProgramArguments"][-1] == str(opt_addons / "ccmorph-rc-hosts")


@pytest.mark.parametrize("verb", RC_VERBS)
def test_wrapper_execs_core_via_logical_opt_path_without_python(tmp_path, shell_env, verb):
    cmd = f"ccmorph-{verb}"
    wrapper = INSTALL.with_name(cmd)
    cellar = tmp_path / "Cellar" / "ccmorph" / "0.6.4"
    addons = cellar / "libexec" / "addons" / "remote-control"
    addons.mkdir(parents=True)
    shutil.copy(wrapper, addons / cmd)
    core = cellar / "libexec" / "bin" / "ccmorph"
    core.parent.mkdir()
    core.write_text('#!/bin/sh\nprintf "<%s>\\n" "$0" "$@"\n')
    core.chmod(0o755)
    opt = tmp_path / "opt" / "ccmorph"
    opt.parent.mkdir()
    opt.symlink_to(cellar)
    entry = tmp_path / cmd
    entry.symlink_to(f"opt/ccmorph/libexec/addons/../addons/remote-control/{cmd}")

    done = subprocess.run([f"./{cmd}", "two words", ""], cwd=tmp_path, env=shell_env,
                          capture_output=True, text=True, timeout=HANG_TIMEOUT)
    assert done.returncode == 0, done.stderr
    assert done.stdout.splitlines() == [f"<{opt / core.relative_to(cellar)}>",
                                        "<--internal>", f"<{verb}>", "<two words>", "<>"]
    assert wrapper.read_bytes().splitlines()[0] == b"#!/bin/sh"
    syntax = subprocess.run(["/bin/sh", "-n", str(wrapper)], env=shell_env,
                            capture_output=True, text=True, timeout=HANG_TIMEOUT)
    assert syntax.returncode == 0, syntax.stderr


@pytest.mark.parametrize("verb", RC_VERBS)
def test_wrapper_reports_symlink_loop(tmp_path, shell_env, verb):
    cmd = f"ccmorph-{verb}"
    loop = tmp_path / cmd
    loop.symlink_to(cmd)
    # The kernel refuses a looping executable before its shebang can run.
    done = subprocess.run(["/bin/sh", "-c", '. "$1"', str(loop), str(INSTALL.with_name(cmd))],
                          env=shell_env, capture_output=True, text=True, timeout=HANG_TIMEOUT)
    assert done.returncode == 1
    assert f"{cmd}: too many levels of symbolic links" in done.stderr


def test_install_refuses_foreign_symlink_with_uninstall_hint(tmp_path):
    """Migrating from a clone to Homebrew refuses to clobber the old link:
    names the existing target and quotes its --uninstall command when present,
    or advises removing the link when the old installer is gone."""
    home = tmp_path / "home"
    old_dir = tmp_path / "old clone" / "addons" / "remote-control"
    old_dir.mkdir(parents=True)
    old_installer = old_dir / "install.sh"
    old_installer.write_text("#!/bin/zsh\n")
    local_bin = home / ".local" / "bin"
    local_bin.mkdir(parents=True)
    (local_bin / "ccmorph-rc").symlink_to(old_dir / "ccmorph-rc")

    done = _invoke_install(INSTALL, home)
    assert done.returncode != 0
    assert str(old_dir / "ccmorph-rc") in done.stderr
    assert f'"{old_installer}" --uninstall' in done.stderr

    old_installer.unlink()
    gone = _invoke_install(INSTALL, home)
    assert gone.returncode != 0
    assert str(old_dir / "ccmorph-rc") in gone.stderr
    assert "--uninstall" not in gone.stderr
    assert "remove it" in gone.stderr


def test_every_example_writes_the_profile_where_a_profile_goes():
    """Issue #276: the page's first examples read `ccmorph-rc gateway` as though
    `gateway` were a subcommand, when it is the operator's profile name — the
    script's own usage line spells the argument `<route-profile>`, and so must
    every invocation on the page."""
    text = README.read_text(encoding="utf-8")
    bad = []
    for line in text.splitlines():
        m = INVOCATION.search(line)
        if m and m.group(1) not in ("<route-profile>", "<account-profile>"):
            bad.append(line.strip())
    assert not bad, f"ccmorph-rc examples not naming the route as a profile: {bad}"
    assert "ccmorph-rc <route-profile>" in text, "the page no longer shows the invocation"


def test_the_page_opens_with_requirements_and_reach_before_the_first_command():
    """Issue #276: before the first `ccmorph-rc` invocation, the page must name
    its requirements and every install route (Homebrew opt-in add-on, source
    clone, and one-line installer caveat) with runnable install commands."""
    text = README.read_text(encoding="utf-8")
    opening = text.split("ccmorph-rc <route-profile>", 1)[0]
    for word in ("macOS", "Homebrew", "one-line", "clone"):
        assert word in opening, f"the opening no longer names {word}"
    assert '"$(brew --prefix ccmorph)/libexec/addons/remote-control/install.sh"' in opening
    assert "git clone" in opening and "addons/remote-control/install.sh" in opening


def test_install_and_wrappers_trim_padded_root_env_vars(tmp_path, shell_env):
    """Padded CCMORPH_STATE_DIR in install.sh and padded CCMORPH_LIB_DIR in the
    POSIX sh wrappers match Go's trimmed root-env semantics."""
    home = tmp_path / "home"
    home.mkdir()
    state = tmp_path / "custom-state"
    plist = _run_install(INSTALL, home, CCMORPH_STATE_DIR=f"  {state}  ")
    assert plist["EnvironmentVariables"]["CCMORPH_STATE_DIR"] == str(state)
    assert (state / "rc-hosts").is_file()

    inst = tmp_path / "inst"
    (inst / "lib").mkdir(parents=True)
    core = inst / "bin" / "ccmorph"
    core.parent.mkdir(parents=True)
    core.write_text("#!/bin/sh\nprintf 'CORE:%s:%s\\n' \"$1\" \"$2\"\n")
    core.chmod(0o755)
    for wrapper, verb in (("ccmorph-rc", "rc"), ("ccmorph-rc-hosts", "rc-hosts")):
        env = dict(shell_env, CCMORPH_LIB_DIR=f"  {inst / 'lib'}  ")
        done = subprocess.run(
            ["/bin/sh", str(INSTALL.parent / wrapper)],
            env=env, text=True, capture_output=True, timeout=HANG_TIMEOUT,
        )
        assert done.returncode == 0, done.stderr
        assert done.stdout.strip() == f"CORE:--internal:{verb}"
