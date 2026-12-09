"""The rc-hosts LaunchAgent plist, as install.sh generates it, and the install
claims the add-on's page makes about that installer."""
import os
import re
from pathlib import Path
import plistlib
import subprocess
import shutil
import tempfile

import pytest

from support import HANG_TIMEOUT

INSTALL = Path(__file__).resolve().parent.parent / "addons" / "remote-control" / "install.sh"
README = INSTALL.parent / "README.md"

# A `ccmorph-rc` invocation on the page: the command, then its first argument.
# `ccmorph-rc-hosts` never matches (no whitespace after `ccmorph-rc`), and a
# mention in prose carries a backtick before the space, not whitespace.
INVOCATION = re.compile(r"(?<![\w-])ccmorph-rc\s+(\S+)")


@pytest.mark.parametrize("checkout", ["unlocked", "session-lock", "deployment-lock", "clone"])
def test_supervisor_plist_is_interactive_and_kept_alive(checkout):
    # A stub launchctl: bootstrap must not reach the operator's real launchd.
    with tempfile.TemporaryDirectory() as td:
        home = Path(td)
        (home / ".config/ccmorph").mkdir(parents=True)  # the core installer's dir
        stub = home / "bin"
        stub.mkdir()
        (stub / "launchctl").write_text("#!/bin/sh\nexit 0\n")
        (stub / "launchctl").chmod(0o755)
        env = {k: v for k, v in os.environ.items() if not k.startswith(("CCMORPH_", "_CCMORPH_"))}
        env.update(HOME=td, ZDOTDIR=td, XDG_CONFIG_HOME=str(home / ".config"),
                   PATH=f"{stub}:{Path(shutil.which('git')).parent}:/usr/bin:/bin")
        repo = home / "repo"
        tree = home / "release"
        git = ["git", "-C", str(repo), "-c", "core.hooksPath=/dev/null"]
        def setup_git(*args):
            subprocess.run([*git, *args], env=env, check=True, capture_output=True,
                           timeout=HANG_TIMEOUT)

        repo.mkdir()
        setup_git("init", "-q")
        addon = repo / "addons/remote-control"
        shutil.copytree(INSTALL.parent, addon, ignore=shutil.ignore_patterns("__pycache__"))
        setup_git("add", "addons")
        setup_git("-c", "user.name=test", "-c", "user.email=test@example.invalid",
                  "-c", "commit.gpgSign=false", "commit", "-qm", "fixture")
        if checkout == "clone":
            tree = repo
        else:
            reason = {"deployment-lock": "Remote Control deployment",
                      "session-lock": "assistant session (pid 42 start Mon Dec 7 05:00:00 2026)"}.get(checkout)
            lock = ["--lock", "--reason", reason] if reason else []
            setup_git("worktree", "add", "--detach", *lock, str(tree), "HEAD")
        installer = tree / INSTALL.relative_to(INSTALL.parents[2])
        done = subprocess.run(["zsh", str(installer)], env=env, text=True,
                              capture_output=True, timeout=HANG_TIMEOUT)
        plist_path = home / "Library/LaunchAgents/com.ccmorph.rc-hosts.plist"
        if checkout in {"unlocked", "session-lock"}:
            assert done.returncode != 0, done.stdout + done.stderr
            assert "not locked for deployment" in done.stderr
            assert not (home / ".local/bin").exists()
            assert not plist_path.exists()
            return
        assert done.returncode == 0, done.stdout + done.stderr
        plist = plistlib.loads(plist_path.read_bytes())
        # Interactive lifts launchd's CPU/IO throttling, so the poll loop keeps
        # its bridges online on a heavily loaded Mac.
        assert plist["ProcessType"] == "Interactive"
        assert plist["KeepAlive"] is True
        assert plist["ThrottleInterval"] == 2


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
    """Issue #276: the page opened with `addons/remote-control/install.sh`, a
    path that exists only inside a source checkout, although the main README
    installs ccmorph three ways — and Homebrew ships no addons folder, and the
    one-line installer deletes its download afterwards, so neither reader can
    run that line. It also never said what the add-on needs. Before the first
    `ccmorph-rc` invocation, the page must name its requirements and every
    install route, and carry the commands that get a working clone."""
    text = README.read_text(encoding="utf-8")
    opening = text.split("ccmorph-rc <route-profile>", 1)[0]
    for word in ("macOS", "Python", "Homebrew", "one-line", "clone"):
        assert word in opening, f"the opening no longer names {word}"
    assert "git clone" in opening and "addons/remote-control/install.sh" in opening
