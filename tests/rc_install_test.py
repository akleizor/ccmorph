"""The rc-hosts LaunchAgent plist, as install.sh generates it, the install
claims the add-on's page makes about that installer, and — issue #1280 — how
install.sh brings the supervisor up: it probes the registration first,
restarts a registered job in place, and a refused bootstrap leaves it saying
the service is down instead of declaring one that is gone to be running."""
import os
import re
from pathlib import Path
import plistlib
import shutil
import subprocess
import tempfile

import pytest

from support import HANG_TIMEOUT

INSTALL = Path(__file__).resolve().parent.parent / "addons" / "remote-control" / "install.sh"
README = INSTALL.parent / "README.md"
ZSH = shutil.which("zsh")

LABEL = "com.ccmorph.rc-hosts"
DOMAIN = "gui/501"
TARGET = f"{DOMAIN}/{LABEL}"
RUNNING = f"running {LABEL}"

# A stateful launchctl, per REVIEW.md a test that needs a tool writes its own
# stub — the marker file exists while the job is registered, and every call is
# logged as one exact argument list. Only the shapes this installer may use are
# accepted; anything else exits 64, so the tests cannot pass on a silent stub
# or reach the operator's launchd. STUB_* variables script this run's outcomes:
#   probe      ok | permission | domain | ambiguous2 (every print after the
#              first fails without answering, so registration cannot be proven)
#   bootstrap  ok | refuse | refuse-concurrent (this bootstrap is refused, yet
#              the job ends up registered by someone else) | ok-unregistered
#              (exit zero, and still no job)
#   kickstart  ok | refuse | refuse-dies (refused, and the job is gone from
#              the registration afterwards, so before and after states differ)
LAUNCHCTL_STUB = r"""#!/bin/sh
printf '%s\n' "$*" >> "$STUB_CALLS"
missing() {
  printf 'Could not find service "%s" in domain for %s\n' "$STUB_LABEL" "$STUB_DOMAIN" >&2
}
reject() {
  printf 'unexpected launchctl call: %s\n' "$*" >&2
  exit 64
}
case "$1" in
  print)
    { [ "$#" -eq 2 ] && [ "$2" = "$STUB_TARGET" ]; } || reject "$@"
    n=$(( $(cat "$STUB_PRINTS") + 1 ))
    printf '%s\n' "$n" > "$STUB_PRINTS"
    if [ "$n" -gt 1 ] && [ "$STUB_PROBE" = ambiguous2 ]; then
      printf 'Could not get service for domain %s: No such device or address\n' "$STUB_DOMAIN" >&2
      exit 1
    fi
    case "$STUB_PROBE:$n" in
      permission:1)
        printf 'Could not get service for domain %s: Operation not permitted\n' "$STUB_DOMAIN" >&2
        exit 1
        ;;
      domain:1)
        printf 'Unable to obtain GUI domain for uid 501: No such file or directory\n' >&2
        exit 1
        ;;
    esac
    if [ -e "$STUB_MARKER" ]; then
      printf '%s = {\n  state = running\n}\n' "$STUB_LABEL"
      exit 0
    fi
    missing
    exit 113
    ;;
  bootout)
    { [ "$#" -eq 2 ] && [ "$2" = "$STUB_TARGET" ]; } || reject "$@"
    if [ -e "$STUB_MARKER" ]; then
      rm -f "$STUB_MARKER"
      exit 0
    fi
    printf 'Boot-out failed: 3: No such process\n' >&2
    exit 3
    ;;
  bootstrap)
    { [ "$#" -eq 3 ] && [ "$2" = "$STUB_DOMAIN" ] && [ "$3" = "$STUB_PLIST" ]; } || reject "$@"
    case "$STUB_BOOTSTRAP" in
      refuse)
        printf 'Bootstrap failed: 5: Input/output error\n' >&2
        exit 5
        ;;
      refuse-concurrent)
        : > "$STUB_MARKER"
        printf 'Bootstrap failed: 5: Input/output error\n' >&2
        exit 5
        ;;
      ok-unregistered)
        exit 0
        ;;
    esac
    if [ -e "$STUB_MARKER" ]; then
      printf 'Bootstrap failed: 5: service already registered\n' >&2
      exit 5
    fi
    : > "$STUB_MARKER"
    exit 0
    ;;
  kickstart)
    { [ "$#" -eq 3 ] && [ "$2" = "-k" ] && [ "$3" = "$STUB_TARGET" ]; } || reject "$@"
    if [ ! -e "$STUB_MARKER" ]; then
      missing
      exit 113
    fi
    if [ "$STUB_KICKSTART" = refuse ]; then
      printf 'Could not kickstart service "%s": 5: Input/output error\n' "$STUB_LABEL" >&2
      exit 5
    fi
    if [ "$STUB_KICKSTART" = refuse-dies ]; then
      rm -f "$STUB_MARKER"
      printf 'Could not kickstart service "%s": 5: Input/output error\n' "$STUB_LABEL" >&2
      exit 5
    fi
    exit 0  # restarts the job in place; the registration is kept
    ;;
  *)
    reject "$@"
    ;;
esac
"""

ID_STUB = r"""#!/bin/sh
# Answer only the installer's `id -u`, with the uid every stub path is built
# for; anything else fails loudly rather than consults the machine.
if [ "$#" -eq 1 ] && [ "$1" = "-u" ]; then
  echo 501
  exit 0
fi
printf 'unexpected id call: %s\n' "$*" >&2
exit 64
"""


class InstallRun:
    """One run of the real installer against the stateful launchctl stub in an
    isolated home: the temporary HOME/ZDOTDIR/XDG root and scrubbed CCMORPH
    overrides, the stubs first on a fixed PATH, zsh invoked by name. No run
    touches a real launchd or the operator's home.

    loaded pre-registers the job; probe, bootstrap and kickstart script the
    stub's outcomes (see LAUNCHCTL_STUB)."""

    def __init__(self, home: Path, *, loaded: bool = False, probe: str = "ok",
                 bootstrap: str = "ok", kickstart: str = "ok"):
        assert ZSH, "install.sh is a zsh script: zsh must be on PATH to run it"
        self.home = home
        self.marker = home / "launchd-registration"
        self.calls_log = home / "launchctl-calls"
        (home / ".config/ccmorph").mkdir(parents=True)  # the core installer's dir
        stub = home / "bin"
        stub.mkdir()
        for name, body in (("launchctl", LAUNCHCTL_STUB), ("id", ID_STUB)):
            (stub / name).write_text(body)
            (stub / name).chmod(0o755)
        self.calls_log.write_text("")
        (home / "launchctl-prints").write_text("0\n")
        if loaded:
            self.marker.write_text("")
        env = {k: v for k, v in os.environ.items()
               if not k.startswith(("CCMORPH_", "_CCMORPH_"))}
        env.update(HOME=str(home), ZDOTDIR=str(home),
                   XDG_CONFIG_HOME=str(home / ".config"),
                   PATH=f"{stub}:/usr/bin:/bin",
                   STUB_LABEL=LABEL, STUB_DOMAIN=DOMAIN, STUB_TARGET=TARGET,
                   STUB_PLIST=self.plist, STUB_MARKER=str(self.marker),
                   STUB_CALLS=str(self.calls_log),
                   STUB_PRINTS=str(home / "launchctl-prints"),
                   STUB_PROBE=probe, STUB_BOOTSTRAP=bootstrap,
                   STUB_KICKSTART=kickstart)
        self.env = env
        self.done = None

    @property
    def plist(self) -> str:
        return str(self.home / "Library/LaunchAgents" / f"{LABEL}.plist")

    def run(self):
        self.done = subprocess.run([ZSH, str(INSTALL)], env=self.env, text=True,
                                   capture_output=True, timeout=HANG_TIMEOUT)
        return self

    def launchctl(self, *args: str):
        """Call the stub directly: the same registration the installer sees."""
        return subprocess.run([str(self.home / "bin/launchctl"), *args], env=self.env,
                              text=True, capture_output=True, timeout=HANG_TIMEOUT)

    @property
    def calls(self) -> list:
        return self.calls_log.read_text().splitlines()

    @property
    def registered(self) -> bool:
        return self.marker.exists()


def test_supervisor_plist_is_interactive_and_kept_alive():
    """The absent job bootstraps, and only then: probe, bootstrap, probe."""
    with tempfile.TemporaryDirectory() as td:
        home = Path(td)
        run = InstallRun(home).run()
        assert run.done.returncode == 0, run.done.stdout + run.done.stderr
        assert run.calls == [f"print {TARGET}", f"bootstrap gui/501 {run.plist}",
                             f"print {TARGET}"], run.calls
        assert run.registered, "a bootstrap that answered zero must leave the job registered"
        assert RUNNING in run.done.stdout, run.done.stdout
        plist = plistlib.loads((home / "Library/LaunchAgents/com.ccmorph.rc-hosts.plist").read_bytes())
        # Interactive lifts launchd's CPU/IO throttling, so the poll loop keeps
        # its bridges online on a heavily loaded Mac.
        assert plist["ProcessType"] == "Interactive"
        assert plist["KeepAlive"] is True
        assert plist["ThrottleInterval"] == 2


def test_loaded_job_is_restarted_in_place_when_bootstrap_would_refuse():
    """Issue #1280: the installer booted the job out before bootstrapping the
    replacement, and a gateway that refuses launchctl submit/bootstrap (the
    supervised ccmorph gateway does, for every label) left all nine hosts down
    for 25 minutes with no supervisor. A registered job must instead be
    restarted in place — no bootout, and the refused bootstrap never reached."""
    with tempfile.TemporaryDirectory() as td:
        run = InstallRun(Path(td), loaded=True, bootstrap="refuse").run()
        assert run.done.returncode == 0, run.done.stdout + run.done.stderr
        assert run.calls == [f"print {TARGET}", f"kickstart -k {TARGET}", f"print {TARGET}"], run.calls
        assert run.registered, "restarting a registered job must not unregister it"
        assert RUNNING in run.done.stdout, run.done.stdout
        # The registration this run proved real is the stub's: bootout clears it.
        assert run.launchctl("bootout", TARGET).returncode == 0
        assert not run.registered, "the marker the run asserted is not the stub's registration"


def test_refused_bootstrap_reports_the_service_down_and_fails():
    """Issue #1280: a bootstrap actually invoked and refused while the job is
    absent must exit nonzero naming the label and the observed state, and must
    never print the running success line for a supervisor that is gone."""
    with tempfile.TemporaryDirectory() as td:
        run = InstallRun(Path(td), bootstrap="refuse").run()
        assert run.done.returncode != 0, run.done.stdout
        assert run.calls == [f"print {TARGET}", f"bootstrap gui/501 {run.plist}",
                             f"print {TARGET}"], run.calls
        assert not run.registered, "a refused bootstrap must not register the job"
        assert LABEL in run.done.stderr, run.done.stderr
        assert f"launchctl bootstrap gui/501 {run.plist}" in run.done.stderr, run.done.stderr
        assert "is now not loaded" in run.done.stderr, run.done.stderr
        assert "Bootstrap failed" in run.done.stderr, "launchctl's own refusal must stay visible"
        assert RUNNING not in run.done.stdout, run.done.stdout


def test_refused_bootstrap_reports_unknown_when_the_final_probe_cannot_answer():
    """A probe that cannot answer is not proof of absence: the failure names
    the state it actually observed — unknown — not the absence it assumed."""
    with tempfile.TemporaryDirectory() as td:
        run = InstallRun(Path(td), bootstrap="refuse", probe="ambiguous2").run()
        assert run.done.returncode != 0, run.done.stdout
        assert run.calls == [f"print {TARGET}", f"bootstrap gui/501 {run.plist}",
                             f"print {TARGET}"], run.calls
        assert "is now unknown" in run.done.stderr, run.done.stderr
        assert "not loaded" not in run.done.stderr, run.done.stderr
        assert RUNNING not in run.done.stdout, run.done.stdout


def test_refused_bootstrap_reports_a_registration_it_did_not_make():
    """A concurrent registration does not make this install's refused action
    a success: the state after the failure is reported as loaded, and the
    installer still exits nonzero without the success line."""
    with tempfile.TemporaryDirectory() as td:
        run = InstallRun(Path(td), bootstrap="refuse-concurrent").run()
        assert run.done.returncode != 0, run.done.stdout
        assert run.calls == [f"print {TARGET}", f"bootstrap gui/501 {run.plist}",
                             f"print {TARGET}"], run.calls
        assert "is now loaded" in run.done.stderr, run.done.stderr
        assert "not loaded" not in run.done.stderr, run.done.stderr
        assert run.registered, "a registration this install did not make must be left in place"
        assert RUNNING not in run.done.stdout, run.done.stdout


def test_refused_kickstart_fails_without_a_bootout_or_a_fallback_bootstrap():
    """The loaded job is the thing to restart; a refused kickstart is reported
    with the state observed after it — loaded — and must not be retried by
    booting the job out or reaching for bootstrap (both scripted to refuse)."""
    with tempfile.TemporaryDirectory() as td:
        run = InstallRun(Path(td), loaded=True, kickstart="refuse", bootstrap="refuse").run()
        assert run.done.returncode != 0, run.done.stdout
        assert run.calls == [f"print {TARGET}", f"kickstart -k {TARGET}", f"print {TARGET}"], run.calls
        assert f"launchctl kickstart -k {TARGET}" in run.done.stderr, run.done.stderr
        assert "is now loaded" in run.done.stderr, run.done.stderr
        assert "not loaded" not in run.done.stderr, run.done.stderr
        assert run.registered, "a refused kickstart must leave the registration intact"
        assert RUNNING not in run.done.stdout, run.done.stdout
    with tempfile.TemporaryDirectory() as td:
        # And the state named is the one observed after the failure: when the
        # refused restart finds the job gone, the report says not loaded.
        run = InstallRun(Path(td), loaded=True, kickstart="refuse-dies").run()
        assert run.done.returncode != 0, run.done.stdout
        assert run.calls == [f"print {TARGET}", f"kickstart -k {TARGET}", f"print {TARGET}"], run.calls
        assert "is now not loaded" in run.done.stderr, run.done.stderr
        assert not run.registered, "the stub, not the installer, unregistered this job"
        assert RUNNING not in run.done.stdout, run.done.stdout


@pytest.mark.parametrize("loaded", [True, False])
@pytest.mark.parametrize("probe", ["permission", "domain"])
def test_an_ambiguous_initial_probe_touches_nothing(probe, loaded):
    """A print that fails for permission or domain reasons says nothing about
    whether the job is there: no action of any kind, a nonzero exit, and the
    unknown stated as the problem."""
    with tempfile.TemporaryDirectory() as td:
        run = InstallRun(Path(td), loaded=loaded, probe=probe).run()
        assert run.done.returncode != 0, run.done.stdout
        assert run.calls == [f"print {TARGET}"], run.calls
        assert run.registered is loaded, "an unanswerable lookup must not change the job"
        assert "unknown" in run.done.stderr, run.done.stderr
        assert RUNNING not in run.done.stdout, run.done.stdout


def test_a_successful_action_must_still_show_the_job_registered():
    """Zero from the action is not the promise; the registration is. When the
    probe after a zero action cannot see the job — or cannot answer at all —
    the install says so and fails instead of printing the success line."""
    with tempfile.TemporaryDirectory() as td:
        run = InstallRun(Path(td), loaded=True, probe="ambiguous2").run()
        assert run.done.returncode != 0, run.done.stdout
        assert run.calls == [f"print {TARGET}", f"kickstart -k {TARGET}", f"print {TARGET}"], run.calls
        assert "cannot confirm" in run.done.stderr and "unknown" in run.done.stderr, run.done.stderr
        assert RUNNING not in run.done.stdout, run.done.stdout
    with tempfile.TemporaryDirectory() as td:
        run = InstallRun(Path(td), bootstrap="ok-unregistered").run()
        assert run.done.returncode != 0, run.done.stdout
        assert run.calls == [f"print {TARGET}", f"bootstrap gui/501 {run.plist}",
                             f"print {TARGET}"], run.calls
        assert "cannot confirm" in run.done.stderr and "not loaded" in run.done.stderr, run.done.stderr
        assert RUNNING not in run.done.stdout, run.done.stdout


# A `ccmorph-rc` invocation on the page: the command, then its first argument.
# `ccmorph-rc-hosts` never matches (no whitespace after `ccmorph-rc`), and a
# mention in prose carries a backtick before the space, not whitespace.
INVOCATION = re.compile(r"(?<![\w-])ccmorph-rc\s+(\S+)")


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
