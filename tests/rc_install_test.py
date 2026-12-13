"""The rc-hosts LaunchAgent plist, as install.sh generates it, and the install
claims the add-on's page makes about that installer."""
import os
import re
import shutil
from pathlib import Path
import plistlib
import subprocess
import tempfile

from support import HANG_TIMEOUT

INSTALL = Path(__file__).resolve().parent.parent / "addons" / "remote-control" / "install.sh"
README = INSTALL.parent / "README.md"

# A `ccmorph-rc` invocation on the page: the command, then its first argument.
# `ccmorph-rc-hosts` never matches (no whitespace after `ccmorph-rc`), and a
# mention in prose carries a backtick before the space, not whitespace.
INVOCATION = re.compile(r"(?<![\w-])ccmorph-rc\s+(\S+)")


def _invoke_install(script: Path, home: Path) -> subprocess.CompletedProcess:
    # A stub launchctl: bootstrap must not reach the operator's real launchd.
    stub = home / "bin"
    stub.mkdir(parents=True, exist_ok=True)
    (stub / "launchctl").write_text("#!/bin/sh\nexit 0\n")
    (stub / "launchctl").chmod(0o755)
    env = {k: v for k, v in os.environ.items() if not k.startswith(("CCMORPH_", "_CCMORPH_"))}
    env.update(HOME=str(home), ZDOTDIR=str(home), XDG_CONFIG_HOME=str(home / ".config"),
               PATH=f"{stub}:/usr/bin:/bin")
    return subprocess.run(["zsh", str(script)], env=env, text=True,
                          capture_output=True, timeout=HANG_TIMEOUT)


def _run_install(script: Path, home: Path) -> dict:
    done = _invoke_install(script, home)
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
        if m and m.group(1) != "<route-profile>":
            bad.append(line.strip())
    assert not bad, f"ccmorph-rc examples not naming the route as a profile: {bad}"
    assert "ccmorph-rc <route-profile>" in text, "the page no longer shows the invocation"


def test_the_page_opens_with_requirements_and_reach_before_the_first_command():
    """Issue #276: before the first `ccmorph-rc` invocation, the page must name
    its requirements and every install route (Homebrew opt-in add-on, source
    clone, and one-line installer caveat) with runnable install commands."""
    text = README.read_text(encoding="utf-8")
    opening = text.split("ccmorph-rc <route-profile>", 1)[0]
    for word in ("macOS", "Python", "Homebrew", "one-line", "clone"):
        assert word in opening, f"the opening no longer names {word}"
    assert '"$(brew --prefix ccmorph)/libexec/addons/remote-control/install.sh"' in opening
    assert "git clone" in opening and "addons/remote-control/install.sh" in opening
