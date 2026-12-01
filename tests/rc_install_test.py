"""The rc-hosts LaunchAgent plist, as install.sh generates it, the install
claims the add-on's page makes about that installer, and the installed
generation the job now runs from (issue #1156: a running add-on must not be
reachable by checkout updates, and --check must say so with digests, not mtimes).
"""
import hashlib
import json
import os
import re
import shutil
import socket
import subprocess
import tempfile
from pathlib import Path

import plistlib

import pytest

from support import HANG_TIMEOUT, load_script

REPO = Path(__file__).resolve().parent.parent
INSTALL = REPO / "addons" / "remote-control" / "install.sh"
README = INSTALL.parent / "README.md"

# A `ccmorph-rc` invocation on the page: the command, then its first argument.
# `ccmorph-rc-hosts` never matches (no whitespace after `ccmorph-rc`), and a
# mention in prose carries a backtick before the space, not whitespace.
INVOCATION = re.compile(r"(?<![\w-])ccmorph-rc\s+(\S+)")


def test_supervisor_plist_is_interactive_and_kept_alive():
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
                   PATH=f"{stub}:/usr/bin:/bin")
        done = subprocess.run(["zsh", str(INSTALL)], env=env, text=True,
                              capture_output=True, timeout=HANG_TIMEOUT)
        assert done.returncode == 0, done.stdout + done.stderr
        plist = plistlib.loads((home / "Library/LaunchAgents/com.ccmorph.rc-hosts.plist").read_bytes())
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


# ---------------------------------------------------------------------------
# The installed generation (issue #1156).
#
# Every test here drives the real installer through a fixture checkout whose
# PATH carries a fake launchctl -- never the machine's launchd, keychain or
# network. The fixture checkout deliberately sits at a path containing spaces
# and XML metacharacters: the plist escapes them, the fake launchctl echoes the
# running supervisor's path verbatim, and a reader that split an argument line
# on spaces would prove nothing on a tame path.


CHECKOUT_NAME = "checkout with & spaces <xml>"
FAKE_CORE = b"#!/bin/sh\nexit 0\n"


def make_checkout(root: Path, real_core: bool = False) -> Path:
    """A checkout holding the four add-on files, a built core and share/ data.
    real_core stages the built libexec/ccmorph-core so the installed scripts
    can actually ask the core; the rest take a tiny stand-in, because the
    digest must move when the core's BYTES move, not when it runs."""
    base = root / CHECKOUT_NAME
    (base / "addons" / "remote-control").mkdir(parents=True, exist_ok=True)
    for name in ("install.sh", "install_runtime.py", "ccmorph-rc", "ccmorph-rc-hosts"):
        src = REPO / "addons" / "remote-control" / name
        dst = base / "addons" / "remote-control" / name
        shutil.copyfile(src, dst)
        shutil.copymode(src, dst)            # git keeps the RC scripts executable
    (base / "libexec").mkdir(exist_ok=True)
    core = base / "libexec" / "ccmorph-core"
    if real_core:
        shutil.copyfile(REPO / "libexec" / "ccmorph-core", core)
    else:
        core.write_bytes(FAKE_CORE)
    core.chmod(0o755)
    for rel, body in (("share/claude-plugin/.claude-plugin/plugin.json", '{"name":"ccmorph"}'),
                      ("share/claude-plugin-router/.claude-plugin/plugin.json", '{"name":"router"}'),
                      ("share/model-catalogue.json", "{}")):
        f = base / rel
        f.parent.mkdir(parents=True, exist_ok=True)
        f.write_text(body)
    return base


def fake_launchctl(home: Path):
    """A launchctl that records every call and answers from a state file the
    test writes: its contents are echoed as `print`'s report (exit 0), and the
    words ABSENT / UNREADABLE / BOOTOUTFAIL / BOOTSTRAPFAIL choose the other
    answers a real launchd gives."""
    stub = home / "bin"
    stub.mkdir(parents=True, exist_ok=True)
    s = stub / "launchctl"
    s.write_text(
        "#!/usr/bin/env python3\n"
        "import sys, os, pathlib\n"
        'pathlib.Path(os.environ["FAKE_LAUNCHD_LOG"]).open("a").write(" ".join(sys.argv[1:]) + "\\n")\n'
        'sp = pathlib.Path(os.environ["FAKE_LAUNCHD_STATE"])\n'
        "st = sp.read_text() if sp.exists() else \"\"\n"
        'if sys.argv[1] == "print":\n'
        '    if "ABSENT" in st: sys.stderr.write("Could not find service\\n"); sys.exit(113)\n'
        '    if "UNREADABLE" in st: sys.stderr.write("launchctl: weird\\n"); sys.exit(99)\n'
        "    print(st)\n"
        "    sys.exit(0)\n"
        'if "BOOTOUTFAIL" in st and sys.argv[1] == "bootout": sys.stderr.write("5: I/O error\\n"); sys.exit(5)\n'
        'if "BOOTSTRAPFAIL" in st and sys.argv[1] == "bootstrap": sys.stderr.write("Bootstrap failed: 5\\n"); sys.exit(5)\n'
        "sys.exit(0)\n")
    s.chmod(0o755)


def clean_env(home: Path, state_root: Path, extra=None):
    """A scrubbed operator environment (no CCMORPH/CLAUDE/ANTHROPIC/proxy
    residue), an isolated home and state root, and the fake launchctl's
    channels."""
    env = {k: v for k, v in os.environ.items()
           if not k.startswith(("CCMORPH_", "_CCMORPH_", "CLAUDE_", "ANTHROPIC_"))
           and k.upper() not in ("HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
                                 "HOME", "USER", "LOGNAME", "PATH", "XDG_CONFIG_HOME")}
    env.update(HOME=str(home), XDG_CONFIG_HOME=str(home / ".config"),
               CCMORPH_STATE_DIR=str(state_root),
               PATH=f"{home}/bin:/usr/bin:/bin",
               FAKE_LAUNCHD_STATE=str(home / "launchd-state"),
               FAKE_LAUNCHD_LOG=str(home / "launchd-log"))
    if extra:
        env.update(extra)
    return env


def run_installer(checkout: Path, home: Path, state_root: Path, args=(), extra=None):
    return subprocess.run(["zsh", str(checkout / "addons" / "remote-control" / "install.sh"), *args],
                          env=clean_env(home, state_root, extra), text=True,
                          capture_output=True, timeout=HANG_TIMEOUT)


def report(supervisor: "str | Path", pid: int = 4242, tcc: "str | None" = None) -> str:
    """A `launchctl print` report for the running job: each argument on its own
    whole line, the optional tcc-host first, exactly as launchd spells them."""
    lines = ["gui/501/com.ccmorph.rc-hosts = {", f"\tpid = {pid}", "\targuments = {"]
    if tcc:
        lines.append(f"\t\t{tcc}")
    lines.append(f"\t\t{supervisor}")
    lines += ["\t}", "}"]
    return "\n".join(lines) + "\n"


def set_state(home: Path, text: str):
    (home / "launchd-state").write_text(text)


def launchd_calls(home: Path):
    log = home / "launchd-log"
    return log.read_text().splitlines() if log.exists() else []


def seeded_checkout_install(home: Path, checkout: Path) -> bytes:
    """What the host that hit #1156 carried: the old installer's plist and two
    links straight into the checkout, with the job loaded and running."""
    (home / "Library/LaunchAgents").mkdir(parents=True)
    sup = str(checkout / "addons/remote-control/ccmorph-rc-hosts")
    legacy = {"Label": "com.ccmorph.rc-hosts", "ProcessType": "Interactive",
              "ProgramArguments": [sup],
              "EnvironmentVariables": {"PATH": f"{home}/.local/bin:/usr/bin:/bin"},
              "RunAtLoad": True, "KeepAlive": True, "ThrottleInterval": 2,
              "WorkingDirectory": str(home), "StandardOutPath": "/tmp/rc.log",
              "StandardErrorPath": "/tmp/rc.log"}
    old = plistlib.dumps(legacy)
    (home / "Library/LaunchAgents/com.ccmorph.rc-hosts.plist").write_bytes(old)
    b = home / ".local/bin"
    b.mkdir(parents=True)
    for cmd in ("ccmorph-rc", "ccmorph-rc-hosts"):
        os.symlink(str(checkout / "addons/remote-control" / cmd), str(b / cmd))
    set_state(home, report(sup, pid=999))
    return old


def plist_of(home: Path):
    return plistlib.loads((home / "Library/LaunchAgents/com.ccmorph.rc-hosts.plist").read_bytes())


def running_generation(home: Path) -> Path:
    """The generation the plist names -- its ABSOLUTE path, not through
    `current`."""
    return Path(plist_of(home)["ProgramArguments"][-1]).parents[2]


def test_migration_replaces_the_checkout_job_with_an_immutable_generation(tmp_path):
    """The #1156 host, migrated: the old stop is recorded, the new job bootstraps
    from the canonical plist, and every path -- plist, links, the copied
    files -- names ONE generation inside this runtime, not the checkout."""
    checkout = make_checkout(tmp_path)
    home = tmp_path / "home & <x>"
    state = tmp_path / "state & <redirect>"
    fake_launchctl(home)
    old = seeded_checkout_install(home, checkout)
    tcc = home / ".local/libexec/tcc-host"
    tcc.parent.mkdir(parents=True)
    tcc.write_text("#!/bin/sh\nexec \"$@\"\n")
    tcc.chmod(0o755)

    done = run_installer(checkout, home, state)
    assert done.returncode == 0, done.stdout + done.stderr

    calls = launchd_calls(home)
    assert [c.split()[0] for c in calls] == ["print", "bootout", "bootstrap"]
    assert calls[0] == f"print gui/{os.getuid()}/com.ccmorph.rc-hosts"
    assert calls[2] == f"bootstrap gui/{os.getuid()} {home}/Library/LaunchAgents/com.ccmorph.rc-hosts.plist"

    plist = plist_of(home)
    gen = running_generation(home)
    runtime = home / ".local/libexec/ccmorph-rc-runtime"
    assert plist["ProgramArguments"] == [str(tcc), str(gen / "addons/remote-control/ccmorph-rc-hosts")]
    assert plist["ProcessType"] == "Interactive" and plist["KeepAlive"] is True
    assert plist["ThrottleInterval"] == 2 and plist["RunAtLoad"] is True
    assert plist["EnvironmentVariables"]["CCMORPH_STATE_DIR"] == str(state)
    assert plist["EnvironmentVariables"]["PATH"].startswith(str(home / ".local/bin") + ":")
    # The generation is a copy, self-contained and marked.
    assert (gen / ".ccmorph-rc-runtime").is_file()
    assert (gen / "addons/remote-control/ccmorph-rc").read_bytes() == \
        (checkout / "addons/remote-control/ccmorph-rc").read_bytes()
    assert (gen / "share/claude-plugin-router/.claude-plugin/plugin.json").is_file()
    assert os.access(gen / "libexec/ccmorph-core", os.X_OK)
    assert not any(p.is_symlink() for p in gen.rglob("*"))   # nothing links back to the checkout
    # And the public commands select that same generation through `current`.
    assert os.readlink(home / ".local/bin/ccmorph-rc") == \
        str(runtime / "current/addons/remote-control/ccmorph-rc")
    assert Path(os.readlink(runtime / "current")).resolve() == gen.resolve()
    assert (state / "rc-hosts").read_text().startswith("# One Remote Control host")
    assert plist != old and (home / "Library/LaunchAgents/com.ccmorph.rc-hosts.plist").read_bytes() != old


def test_migration_without_the_tcc_wrapper(tmp_path):
    checkout = make_checkout(tmp_path)
    home = tmp_path / "home"
    fake_launchctl(home)
    seeded_checkout_install(home, checkout)
    done = run_installer(checkout, home, tmp_path / "state")
    assert done.returncode == 0, done.stdout + done.stderr
    assert plist_of(home)["ProgramArguments"] == [
        str(running_generation(home) / "addons/remote-control/ccmorph-rc-hosts")]


def test_the_installed_copy_survives_the_checkout_it_came_from(tmp_path, monkeypatch):
    """The failure itself: after the checkout updates (or vanishes) the running
    add-on still runs what was staged -- including when the caller's own
    CCMORPH_LIB_DIR still points into the checkout."""
    checkout = make_checkout(tmp_path)
    home = tmp_path / "home"
    fake_launchctl(home)
    set_state(home, "ABSENT")
    assert run_installer(checkout, home, tmp_path / "state").returncode == 0
    gen = running_generation(home)

    (checkout / "addons/remote-control/ccmorph-rc").write_text("# git pulled into something else\n")
    shutil.rmtree(checkout / "libexec")
    shutil.rmtree(checkout / "share")

    done = subprocess.run([str(home / ".local/bin/ccmorph-rc"), "--help"],
                          env=clean_env(home, tmp_path / "state",
                                        {"CCMORPH_LIB_DIR": str(checkout / "lib")}),
                          text=True, capture_output=True, timeout=HANG_TIMEOUT)
    assert done.returncode == 0, done.stdout + done.stderr
    assert "zsh:source" not in done.stdout + done.stderr

    # an ambient checkout override must not move the installed paths: the
    # generation's marker outranks it, for the script and every child it spawns.
    monkeypatch.setenv("CCMORPH_LIB_DIR", str(checkout / "lib"))
    hosts = load_script(gen / "addons/remote-control/ccmorph-rc-hosts", "installed_hosts")
    launcher = load_script(gen / "addons/remote-control/ccmorph-rc", "installed_launcher")
    assert str(hosts.CORE) == str(gen / "libexec/ccmorph-core")
    assert str(launcher.ADAPTER) == str(gen / "libexec/ccmorph-core")


def test_a_checkout_without_a_built_core_is_refused_with_the_shim_guidance(tmp_path):
    checkout = make_checkout(tmp_path)
    (checkout / "libexec/ccmorph-core").unlink()
    home = tmp_path / "home"
    fake_launchctl(home)
    set_state(home, "ABSENT")
    done = run_installer(checkout, home, tmp_path / "state")
    assert done.returncode != 0
    assert "make shim" in done.stderr
    assert not (home / ".local/libexec/ccmorph-rc-runtime/current").exists()
    assert not (home / "Library/LaunchAgents/com.ccmorph.rc-hosts.plist").exists()


def test_a_launchd_that_cannot_answer_stops_the_install(tmp_path):
    """A print that fails for a reason other than "not found" is not evidence
    of no job: booting a second supervisor beside a live one is the doubling
    REVIEW.md rule 4 refuses."""
    checkout = make_checkout(tmp_path)
    home = tmp_path / "home"
    fake_launchctl(home)
    set_state(home, "UNREADABLE")
    for args in ([], ["--uninstall"], ["--check"]):
        done = run_installer(checkout, home, tmp_path / "state", args)
        assert done.returncode != 0, args
        assert "could not verify" in done.stderr.lower(), (args, done.stderr)
    assert [c.split()[0] for c in launchd_calls(home)] == ["print", "print", "print"]
    assert not (home / "Library/LaunchAgents/com.ccmorph.rc-hosts.plist").exists()


def test_a_failed_bootout_changes_nothing(tmp_path):
    checkout = make_checkout(tmp_path)
    home = tmp_path / "home"
    fake_launchctl(home)
    old = seeded_checkout_install(home, checkout)
    (home / "launchd-state").write_text("BOOTOUTFAIL\n" + report(
        checkout / "addons/remote-control/ccmorph-rc-hosts", pid=999))
    done = run_installer(checkout, home, tmp_path / "state")
    assert done.returncode != 0 and "bootout" in done.stderr
    assert (home / "Library/LaunchAgents/com.ccmorph.rc-hosts.plist").read_bytes() == old
    assert os.readlink(home / ".local/bin/ccmorph-rc") == str(checkout / "addons/remote-control/ccmorph-rc")
    assert [c.split()[0] for c in launchd_calls(home)] == ["print", "bootout"]
    assert not (home / ".local/libexec/ccmorph-rc-runtime/current").exists()


def test_a_failed_bootstrap_restores_the_previous_selection(tmp_path):
    checkout = make_checkout(tmp_path)
    home = tmp_path / "home"
    fake_launchctl(home)
    old = seeded_checkout_install(home, checkout)
    old_sup = str(checkout / "addons/remote-control/ccmorph-rc-hosts")
    (home / "launchd-state").write_text("BOOTSTRAPFAIL\n" + report(old_sup, pid=999))
    done = run_installer(checkout, home, tmp_path / "state")
    assert done.returncode != 0 and "bootstrap" in done.stderr.lower()
    # The old plist is back byte for byte and its job was bootstrapped once
    # more: the host is left exactly as found except that its job is stopped.
    assert (home / "Library/LaunchAgents/com.ccmorph.rc-hosts.plist").read_bytes() == old
    calls = [c.split()[0] for c in launchd_calls(home)]
    assert calls == ["print", "bootout", "bootstrap", "bootstrap"]
    assert launchd_calls(home)[-1].startswith("bootstrap ")   # the restore, from the canonical plist
    assert os.readlink(home / ".local/bin/ccmorph-rc") == str(checkout / "addons/remote-control/ccmorph-rc")
    assert not (home / ".local/libexec/ccmorph-rc-runtime/current").exists()


def test_a_foreign_command_link_is_refused_and_untouched(tmp_path):
    checkout = make_checkout(tmp_path)
    home = tmp_path / "home"
    fake_launchctl(home)
    set_state(home, "ABSENT")
    b = home / ".local/bin"
    b.mkdir(parents=True)
    (b / "ccmorph-rc").write_text("#!/bin/sh\nexit 0\n")   # somebody's own file
    done = run_installer(checkout, home, tmp_path / "state")
    assert done.returncode != 0 and "only replaces its own links" in done.stderr
    assert (b / "ccmorph-rc").read_text() == "#!/bin/sh\nexit 0\n"
    assert launchd_calls(home) == []          # refused before even asking launchd


def test_a_damaged_generation_is_refused_never_rewritten(tmp_path):
    checkout = make_checkout(tmp_path)
    home = tmp_path / "home"
    fake_launchctl(home)
    set_state(home, "ABSENT")
    assert run_installer(checkout, home, tmp_path / "state").returncode == 0
    gen = running_generation(home)
    sup = gen / "addons/remote-control/ccmorph-rc-hosts"
    sup.write_bytes(sup.read_bytes() + b"# quietly damaged\n")
    done = run_installer(checkout, home, tmp_path / "state")
    assert done.returncode != 0 and "damaged" in done.stderr
    assert "damaged" in sup.read_text()       # not rewritten in place
    assert running_generation(home) == gen    # the selection still names it, loudly repairable


def test_reinstall_and_uninstall_keep_the_old_generation_and_all_state(tmp_path):
    """Old generations are code a live session may still be exec'ing; nothing
    prunes them. And neither install nor uninstall touches the operator's
    profile state -- sentinel files prove what a following rm must not eat."""
    checkout = make_checkout(tmp_path)
    home = tmp_path / "home"
    state = tmp_path / "state"
    fake_launchctl(home)
    set_state(home, "ABSENT")
    assert run_installer(checkout, home, state).returncode == 0
    gen1 = running_generation(home)
    (state / "acct.conf").write_text("type=sub\nemail=a@b.c\n")     # sentinel profile state
    (state / "rc-hosts").write_text("route=gw\n~/hosted\n")         # user-edited, never a template
    runtime = home / ".local/libexec/ccmorph-rc-runtime"

    # an update lands: only the launcher changes, so the digest moves
    (checkout / "addons/remote-control/ccmorph-rc-hosts").write_text(
        (checkout / "addons/remote-control/ccmorph-rc-hosts").read_text() + "# update\n")
    report2 = report(gen1 / "addons/remote-control/ccmorph-rc-hosts")
    set_state(home, report2)
    done = run_installer(checkout, home, state)
    assert done.returncode == 0, done.stdout + done.stderr
    gen2 = running_generation(home)
    assert gen2 != gen1 and (runtime / gen1.name).is_dir() and (runtime / gen2.name).is_dir()
    assert Path(os.readlink(runtime / "current")).name == gen2.name
    assert (state / "acct.conf").read_text() == "type=sub\nemail=a@b.c\n"
    assert (state / "rc-hosts").read_text() == "route=gw\n~/hosted\n"

    # a reinstall of an unchanged checkout reuses -- never restages -- the digest
    calls_before = len(launchd_calls(home))
    set_state(home, report(gen2 / "addons/remote-control/ccmorph-rc-hosts"))
    assert run_installer(checkout, home, state).returncode == 0
    assert running_generation(home) == gen2
    assert len(launchd_calls(home)) > calls_before

    set_state(home, "ABSENT")
    done = run_installer(checkout, home, state, ["--uninstall"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert not (home / ".local/bin/ccmorph-rc").exists()
    assert not (home / ".local/bin/ccmorph-rc-hosts").exists()
    assert not (home / "Library/LaunchAgents/com.ccmorph.rc-hosts.plist").exists()
    assert (runtime / gen1.name).is_dir() and (runtime / gen2.name).is_dir()
    assert str(runtime) in done.stdout                       # uninstall says where they live
    assert (state / "acct.conf").read_text() == "type=sub\nemail=a@b.c\n"
    assert (state / "rc-hosts").read_text() == "route=gw\n~/hosted\n"


# ---------------------------------------------------------------- --check


def installed(tmp_path, tag="a"):
    """A fresh install with the fake launchctl reporting the new job running."""
    root = tmp_path / tag
    root.mkdir(parents=True, exist_ok=True)
    checkout = make_checkout(root)
    home = root / "home & <x>"
    state = root / "state"
    fake_launchctl(home)
    set_state(home, "ABSENT")
    done = run_installer(checkout, home, state)
    assert done.returncode == 0, done.stdout + done.stderr
    gen = running_generation(home)
    set_state(home, report(gen / "addons/remote-control/ccmorph-rc-hosts"))
    return checkout, home, state, gen


def preserve_mtime(path: Path):
    st = path.stat()
    return lambda: os.utime(path, ns=(st.st_atime_ns, st.st_mtime_ns))


def test_check_is_green_only_for_the_running_matching_generation(tmp_path):
    checkout, home, state, gen = installed(tmp_path)
    done = run_installer(checkout, home, state, ["--check"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert "fresh" in done.stdout
    assert [c.split()[0] for c in launchd_calls(home)] == ["print", "bootstrap", "print"]   # --check only prints

    # an unrelated checkout edit stays green: the digest covers the runtime
    # inputs, not the installer or the page.
    (checkout / "addons/remote-control/install.sh").write_text(
        (checkout / "addons/remote-control/install.sh").read_text() + "# unrelated\n")
    (checkout / "addons/remote-control/README.md").write_text("page\n")
    done = run_installer(checkout, home, state, ["--check"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert [c.split()[0] for c in launchd_calls(home)] == ["print", "bootstrap", "print", "print"]


@pytest.mark.parametrize("indexed", [False, True])
def test_check_reads_wrapped_arguments_even_after_the_wrapper_is_removed(tmp_path, indexed):
    checkout, home, state, gen = installed(tmp_path, tag="with {braces}")
    supervisor = gen / "addons/remote-control/ccmorph-rc-hosts"
    wrapper = home / ".local/libexec/tcc-host"
    assert not wrapper.exists()  # launchd remembers the wrapper even if the file is gone
    status = report(supervisor, tcc=str(wrapper))
    if indexed:
        status = status.replace(f"\t\t{wrapper}", f"\t\t0 = {wrapper}")
        status = status.replace(f"\t\t{supervisor}", f"\t\t1 = {supervisor}")
    set_state(home, status)
    done = run_installer(checkout, home, state, ["--check"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert "fresh" in done.stdout


def test_check_rejects_arguments_without_a_matching_close(tmp_path):
    checkout, home, state, gen = installed(tmp_path)
    supervisor = gen / "addons/remote-control/ccmorph-rc-hosts"
    status = report(supervisor).replace("\n\t}\n", "\n\t\t}\n")
    set_state(home, status)
    done = run_installer(checkout, home, state, ["--check"])
    assert done.returncode != 0 and "could not verify" in done.stderr


def test_check_fails_for_each_way_the_running_code_can_lag(tmp_path):
    cases = []

    def edit(rel, body):
        def apply(checkout):
            f = checkout / rel
            keep = preserve_mtime(f) if f.exists() else None
            f.parent.mkdir(parents=True, exist_ok=True)
            f.write_bytes((f.read_bytes() if f.exists() else b"") + body)
            f.chmod(0o755 if rel.endswith("ccmorph-core") else 0o644)
            if keep:
                keep()                                       # staleness with a preserved mtime
        cases.append(apply)

    edit("addons/remote-control/ccmorph-rc", b"# only the launcher moved\n")
    edit("libexec/ccmorph-core", b"# only the core moved\n")
    edit("share/window-sources.json", b"{}")                 # only share data moved
    for i, apply in enumerate(cases):
        checkout, home, state, gen = installed(tmp_path, tag=f"case{i}")
        apply(checkout)
        done = run_installer(checkout, home, state, ["--check"])
        assert done.returncode != 0, f"case {i} stayed green"
        assert "predates" in done.stderr and "addons/remote-control/install.sh" in done.stderr, \
            (i, done.stderr)


def test_check_reads_the_running_job_not_the_files_on_disk(tmp_path):
    """A plist and links already switched while the OLD job still runs is the
    #1156 state exactly: every file on disk says "fresh", only launchd says
    otherwise -- so only launchd is read."""
    checkout, home, state, gen1 = installed(tmp_path)
    (checkout / "addons/remote-control/ccmorph-rc").write_text(
        (checkout / "addons/remote-control/ccmorph-rc").read_text() + "# update\n")
    set_state(home, report(gen1 / "addons/remote-control/ccmorph-rc-hosts"))
    assert run_installer(checkout, home, state).returncode == 0
    gen2 = running_generation(home)
    assert gen2 != gen1
    done = run_installer(checkout, home, state, ["--check"])     # launchd still names gen1
    assert done.returncode != 0 and gen1.name[:12] in done.stderr
    # the reinstall the failure names, now with launchd reporting the new job:
    set_state(home, report(gen2 / "addons/remote-control/ccmorph-rc-hosts"))
    done = run_installer(checkout, home, state, ["--check"])
    assert done.returncode == 0 and gen2.name[:12] in done.stdout


def test_check_refuses_to_call_a_legacy_or_unanswerable_job_fresh(tmp_path):
    checkout, home, state, gen = installed(tmp_path)

    set_state(home, report(checkout / "addons/remote-control/ccmorph-rc-hosts"))
    done = run_installer(checkout, home, state, ["--check"])
    assert done.returncode != 0 and "unverifiable" in done.stderr.lower()
    assert "addons/remote-control/install.sh" in done.stderr

    set_state(home, report(gen / "addons/remote-control/ccmorph-rc-hosts", pid=0))
    done = run_installer(checkout, home, state, ["--check"])
    assert done.returncode != 0 and "not running" in done.stderr

    set_state(home, "gui/501/com.ccmorph.rc-hosts = {\n\tstate = not running\n}\n")
    done = run_installer(checkout, home, state, ["--check"])     # no pid, no arguments
    assert done.returncode != 0 and "could not verify" in done.stderr.lower()

    set_state(home, "ABSENT")
    done = run_installer(checkout, home, state, ["--check"])
    assert done.returncode != 0 and "not loaded" in done.stderr
    assert "addons/remote-control/install.sh" in done.stderr


# ------------------------------------------------- the handoff through _env


@pytest.fixture()
def rc_core():
    core = REPO / "libexec/ccmorph-core"
    if not core.exists():
        pytest.skip(f"{core} is not built: run `make shim` first")
    return core


def test_a_reconnect_handoff_on_the_installed_generation_starts_its_child(tmp_path, monkeypatch,
                                                                          rc_core):
    """The acceptance line for #1156, end to end on installed code and nothing
    else: the installed supervisor hands a disconnected session back (its real
    keychain_service() resolved through the installed core's `_env`, its
    `security` stub the only lie), and the installed launcher, asked for that
    session, execs its claude with exactly that session id and that account's
    config dir -- no zsh, and nothing under the checkout it was installed from.
    """
    checkout = make_checkout(tmp_path, real_core=True)
    home = tmp_path / "home & <x>"
    state = tmp_path / "state"
    fake_launchctl(home)
    set_state(home, "ABSENT")
    assert run_installer(checkout, home, state).returncode == 0
    gen = running_generation(home)
    core = gen / "libexec/ccmorph-core"

    # the test account and route, seeded as the core reads them; the account's
    # Claude config dir is real state the launcher writes into.
    state.mkdir(parents=True, exist_ok=True)
    (state / "acct.conf").write_text("type=sub\nemail=a@b.c\n")
    (state / "gw.conf").write_text("type=apikey\napi_key=sk-test\n")
    account_dir = state / "profiles/acct"
    account_dir.mkdir(parents=True)

    stubs = home / "stubs"
    stubs.mkdir()
    security_log = stubs / "security.log"
    sec = stubs / "security"
    sec.write_text("#!/usr/bin/env python3\n"
                   "import sys, os, json, time\n"
                   "a = sys.argv\n"
                   "open(os.environ['SECURITY_LOG'], 'a').write(' '.join(a) + '\\n')\n"
                   "print(json.dumps({'claudeAiOauth': {'accessToken': 'tok', 'refreshToken': 'r',\n"
                   "        'expiresAt': int(time.time() * 1000) + 3600000}}))\n")
    sec.chmod(0o755)
    claude = stubs / "claude"
    child = stubs / "child.json"
    claude.write_text("#!/usr/bin/env python3\n"
                      "import sys, os, json\n"
                      "json.dump({'argv': sys.argv[1:],\n"
                      "            'config': os.environ.get('CLAUDE_CONFIG_DIR'),\n"
                      "            'proxy': os.environ.get('HTTPS_PROXY'),\n"
                      "            'lib': os.environ.get('CCMORPH_LIB_DIR'),\n"
                      "            'plugins': os.environ.get('CLAUDE_CODE_PLUGIN_DIRS')},\n"
                      "          open(os.environ['CHILD_FILE'], 'w'))\n")
    claude.chmod(0o755)

    # a fake already-ready edge for route `gw`: the core's own name for it, the
    # core's own liveness rule (alive pid, dialable port, CA file present).
    edges = state / "profiles/.rc-bridge/edges"
    edges.mkdir(parents=True)
    name = subprocess.run([str(core), "util", "rc-edge-name"], input=b"gw",
                          capture_output=True, timeout=HANG_TIMEOUT).stdout.decode().strip()
    listener = socket.socket()
    listener.bind(("127.0.0.1", 0))
    listener.listen(8)
    ca = state / "ca.pem"
    ca.write_bytes(b"stub ca")
    (edges / f"{name}.json").write_text(json.dumps(
        {"route": "gw", "pid": os.getpid(), "port": listener.getsockname()[1],
         "ca": str(ca), "upstream": "https://gw.example", "route_env": {}}))
    try:
        # the whole run in the fixture home: the core's shared-store links hang
        # off $HOME/.claude, and a test must not provision the operator's.
        monkeypatch.setenv("HOME", str(home))
        monkeypatch.setenv("XDG_CONFIG_HOME", str(home / ".config"))
        # the ambient shell of a host whose CCMORPH_LIB_DIR still names the
        # checkout -- the installed copy must ignore it.
        monkeypatch.setenv("CCMORPH_LIB_DIR", str(checkout / "lib"))
        monkeypatch.setenv("CCMORPH_STATE_DIR", str(state))
        monkeypatch.setenv("SECURITY_LOG", str(security_log))
        monkeypatch.setenv("PATH", f"{stubs}:/usr/bin:/bin")
        m = load_script(gen / "addons/remote-control/ccmorph-rc-hosts", "gen_hosts")
        assert str(m.CORE) == str(core)              # the marker outranked the override

        # the recover fixture: a disconnected pinned session, the API stubbed,
        # `security` stubbed -- but account_token, keychain_service and the
        # profile resolution run for real, through the installed core.
        repo = tmp_path / "repo"
        (repo / ".claude").mkdir(parents=True)
        (repo / ".claude/rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
        active = [{"id": "cse_01BACK", "environment_id": "env_01R",
                   "connection_status": "disconnected", "external_metadata": {}}]
        posts = []

        def api(method, path, token, body=None):
            if method == "POST":
                assert path == "/v1/environments/env_01R/bridge/reconnect"
                posts.append(body["session_id"])
                return {}
            assert "statuses=active" in path
            return {"data": active}
        monkeypatch.setattr(m, "api", api)
        m.recover_processless([str(repo)], {}, {str(repo)})
        assert posts == ["cse_01BACK"]               # the hand-back went out

        assert m.keychain_service() == "Claude Code-credentials-" + \
            hashlib.sha256(str(account_dir).encode()).hexdigest()[:8]
        assert "-s Claude Code-credentials-" in security_log.read_text()
        # ... and that name is the installed core's own `_env` answer:
        env_done = subprocess.run(["ccmorph", "_env", "acct"], executable=str(core),
                                  capture_output=True, text=True, timeout=HANG_TIMEOUT,
                                  env=clean_env(home, state,
                                                {"CCMORPH_LIB_DIR": str(gen / "lib")}))
        assert env_done.returncode == 0, env_done.stderr
        account = dict(line.split("=", 1) for line in env_done.stdout.splitlines())
        assert account["CLAUDE_CONFIG_DIR"] == str(account_dir)

        # the handoff's child: the installed launcher, exec'ing the stub claude
        # with exactly the session handed back.
        done = subprocess.run([str(gen / "addons/remote-control/ccmorph-rc"), "gw",
                               "--", "--session-id", "cse_01BACK"],
                              env=clean_env(home, state, {
                                  "CCMORPH_LIB_DIR": str(checkout / "lib"),
                                  "PATH": f"{stubs}:/usr/bin:/bin",
                                  "CHILD_FILE": str(child)}),
                              text=True, capture_output=True, timeout=HANG_TIMEOUT)
        assert done.returncode == 0, done.stdout + done.stderr
        assert "zsh:source" not in done.stdout + done.stderr
        seen = json.loads(child.read_text())
        assert seen["argv"] == ["remote-control", "--session-id", "cse_01BACK"]
        assert seen["config"] == str(account_dir)
        assert seen["proxy"] == f"http://127.0.0.1:{listener.getsockname()[1]}"
        assert seen["lib"] is None
        assert seen["plugins"] == str(gen / "share/claude-plugin")

        # an unknown account names its problem and starts no child.
        child.unlink()
        done = subprocess.run([str(gen / "addons/remote-control/ccmorph-rc"), "gw",
                               "--as", "nosuch", "--", "--session-id", "cse_01BACK"],
                              env=clean_env(home, state, {
                                  "CCMORPH_LIB_DIR": str(checkout / "lib"),
                                  "PATH": f"{stubs}:/usr/bin:/bin",
                                  "CHILD_FILE": str(child)}),
                              text=True, capture_output=True, timeout=HANG_TIMEOUT)
        assert done.returncode != 0
        assert "zsh:source" not in done.stdout + done.stderr
        assert not child.exists()
    finally:
        listener.close()
