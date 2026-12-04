"""The live lock gates sessions, not the verbs that start no session (#217).

The refusal #205 wired into setupDir ran in every caller, so `use` failed with
a message about sessions it never starts and `add` rolled the profile it had
just written back over a lock it could not even make. The lock is the session's
cover: only the paths that start claude refuse without it.

The tests after the #837 block hold the line an unfinished sign-in must keep
(#1209): a caught cancellation frees the name whole, an abandoned attempt
stays visible and removable only after `rm` reviews it, and one name's verbs
never cut across each other or a sign-in's rollback.
"""
import fcntl
import hashlib
import json
import os
from pathlib import Path
import pytest
import signal
import subprocess

from support import HANG_TIMEOUT, wait_until

ROOT = Path(__file__).resolve().parents[1]


def run(home, state, verb, input=""):
    """Run one ccmorph verb through the sourced library, as an operator does."""
    env = {k: v for k, v in os.environ.items()
           if not k.startswith(("CCMORPH_", "_CCMORPH_", "CLAUDE_", "ANTHROPIC_"))}
    env.update(HOME=str(home), ZDOTDIR=str(home),
               CCMORPH_STATE_DIR=str(state), CCMORPH_LIB_DIR=str(ROOT / "lib"))
    # `add` offers a pasted credential to its endpoint before saving it; point
    # that fetch at a port nothing owns so the box stays offline and the answer
    # is always "not checked" (setup_home does the same for the zsh suite).
    env.update(HTTP_PROXY='http://127.0.0.1:1', HTTPS_PROXY='http://127.0.0.1:1',
               http_proxy='http://127.0.0.1:1', https_proxy='http://127.0.0.1:1')
    env.pop('NO_PROXY', None)
    env.pop('no_proxy', None)
    return subprocess.run(["zsh", "-fc", f'. "$1"; ccmorph {verb}', "_", str(ROOT / "tests/harness/ccmorph.sh")],
                          env=env, input=input, text=True, capture_output=True, timeout=HANG_TIMEOUT)


def fresh_state(tmp_path, conf=False):
    """An isolated state dir; with conf, the profile exists for verbs that
    need one (`add` creates its own and must find no leftover)."""
    home = tmp_path / "home"
    state = home / ".config/ccmorph"
    (state / "profiles").mkdir(parents=True)
    if conf:
        (state / "gw.conf").write_text("type=sub\nemail=me@example.invalid\n")
    return home, state


def exclusive_holder(state, name="gw"):
    """Hold the profile's live lock the way a launch's merge does: exclusively,
    past the launch path's wait."""
    lock = state / ".locks" / f"{name}.live"
    lock.parent.mkdir(parents=True, exist_ok=True)
    holder = open(lock, "a+")
    fcntl.flock(holder, fcntl.LOCK_EX)
    return holder


def shared_holder(state, name="gw"):
    """Hold the profile's live lock the way a running session does: shared."""
    lock = state / ".locks" / f"{name}.live"
    lock.parent.mkdir(parents=True, exist_ok=True)
    holder = open(lock, "a+")
    fcntl.flock(holder, fcntl.LOCK_SH)
    return holder


def test_use_sets_the_default_while_another_launch_holds_the_live_lock(tmp_path):
    # `use` only sets state; before 2026-11-06 it proceeded while another
    # launch linked the profile's shared history.
    home, state = fresh_state(tmp_path, conf=True)
    holder = exclusive_holder(state)
    try:
        result = run(home, state, "use gw")
    finally:
        holder.close()
    assert result.returncode == 0, result.stderr
    assert (state / "active").read_text().strip() == "gw"
    # Says nothing about sessions: no refusal, no launch talk.
    assert result.stderr == "", result.stderr


def test_add_keeps_its_conf_while_another_launch_holds_the_live_lock(tmp_path):
    # The conf and the profile dir `add` just wrote stay; the message names the
    # real cause — a stuck holder — instead of refusing over it.
    home, state = fresh_state(tmp_path)
    holder = exclusive_holder(state)
    try:
        result = run(home, state, "add gw", "token\nsk-ant-oat01-live-lock-fixture-not-real-00000000000000000")
    finally:
        holder.close()
    assert result.returncode == 0, result.stderr
    assert (state / "gw.conf").read_text() == "type=token\ntoken=sk-ant-oat01-live-lock-fixture-not-real-00000000000000000\n"
    assert (state / "profiles" / "gw").is_dir()
    assert "another launch" in result.stderr
    assert "nothing started" not in result.stderr


def test_add_keeps_its_conf_when_the_lock_dir_cannot_be_made(tmp_path):
    # A regular file at <state>/.locks: the lock cannot be made at all, and the
    # message names that, not a holder.
    home, state = fresh_state(tmp_path)
    (state / ".locks").write_text("not a directory\n")
    result = run(home, state, "add gw", "token\nsk-ant-oat01-live-lock-fixture-not-real-00000000000000000")
    assert result.returncode == 0, result.stderr
    assert (state / "gw.conf").read_text() == "type=token\ntoken=sk-ant-oat01-live-lock-fixture-not-real-00000000000000000\n"
    assert (state / "profiles" / "gw").is_dir()
    assert "could not be created" in result.stderr
    assert "another launch" not in result.stderr


def test_a_launch_still_refuses_without_its_live_lock(tmp_path):
    # #205 kept: a session must not start claude through the window the live
    # lock covers, and the 2026-11-06 message still says so.
    home, state = fresh_state(tmp_path, conf=True)
    holder = exclusive_holder(state)
    try:
        result = run(home, state, "_env gw")
    finally:
        holder.close()
    assert result.returncode == 1
    assert "another launch of 'gw' is holding its live lock" in result.stderr
    assert "nothing started" in result.stderr


def test_a_launch_refusal_names_a_lock_file_that_cannot_be_made(tmp_path):
    # The refusal no longer blames a launch for a lock file that could not be
    # created: the reason is plain and truthful (promise 8).
    home, state = fresh_state(tmp_path, conf=True)
    (state / ".locks").write_text("not a directory\n")
    result = run(home, state, "_env gw")
    assert result.returncode == 1
    assert "could not be created" in result.stderr
    assert "nothing started" in result.stderr
    assert "another launch" not in result.stderr


def test_login_while_a_session_runs_saves_the_approval_and_leaves_the_file_alone(tmp_path):
    # #299: a session holds the live lock shared and rewrites .claude.json
    # itself, so the approval must not rewrite the file under it. login saves
    # the answer for the next launch to record; the file is left alone.
    home, state = fresh_state(tmp_path)
    key = "sk-issue-299-test-key-0001"
    (state / "gw.conf").write_text(f"type=apikey\napi_key={key}\n")
    (state / "profiles" / "gw").mkdir(parents=True)
    claude_json = state / "profiles" / "gw" / ".claude.json"
    body = json.dumps({"numStartups": 3,
                       "customApiKeyResponses": {"approved": [], "rejected": [key[-20:]]}})
    claude_json.write_text(body)

    holder = shared_holder(state)
    try:
        result = run(home, state, "login gw")
    finally:
        holder.close()

    assert result.returncode == 0, result.stderr
    assert "next launch" in result.stdout, result.stdout
    assert result.stderr == "", result.stderr
    assert claude_json.read_text() == body
    markers = list((state / ".locks").glob("gw.approve-*"))
    assert len(markers) == 1, markers
    marker = markers[0]
    assert key not in marker.name and key[-20:] not in marker.name, marker.name
    assert marker.stat().st_size == 0, marker.name
    assert marker.stat().st_mode & 0o777 == 0o600, marker.name


def test_a_launch_refuses_a_live_lock_that_is_a_symlink(tmp_path):
    # GH-837: a link at the lock path is never a live lock, since an rm may
    # unlink it under a launch that locked through it. The launch takes no
    # lock through it, leaves its target alone and says what is in the way.
    home, state = fresh_state(tmp_path, conf=True)
    lock = state / ".locks" / "gw.live"
    lock.parent.mkdir(parents=True)
    lock.symlink_to(state / "nowhere")
    result = run(home, state, "_env gw")
    assert result.returncode == 1
    assert f"could not be created at {lock}" in result.stderr
    assert "symlink" in result.stderr
    assert "nothing started" in result.stderr
    assert not (state / "nowhere").exists()


def test_rm_of_a_leftover_names_only_paths_that_exist_and_takes_the_live_lock(tmp_path):
    """GH-837: Ctrl-C at a sign-in left profiles/<name> and .locks/<name>.live.
    rm offered auth/<name> too, which the Claude-account sign-in never makes,
    and left the lock behind; the next add then still found the name held.
    What rm offers is what it removes, and the lock is one of those pieces."""
    home, state = fresh_state(tmp_path)
    leftover = state / "profiles" / "gw"
    leftover.mkdir(parents=True)
    lock = state / ".locks" / "gw.live"
    lock.parent.mkdir(parents=True)
    lock.write_text("")
    result = run(home, state, "rm gw", "y\n")
    assert result.returncode == 0, result.stderr
    assert "Removed gw" in result.stdout
    assert str(leftover) in result.stderr
    assert str(lock) in result.stderr
    assert not leftover.exists()
    assert not lock.exists()
    assert str(state / "auth" / "gw") not in result.stderr


def test_rm_of_a_complete_profile_takes_its_live_lock_too(tmp_path):
    # The lock is the profile's, so the removal the help caps with "This cannot
    # be undone" leaves none of it behind (GH-837).
    home, state = fresh_state(tmp_path, conf=True)
    lock = state / ".locks" / "gw.live"
    lock.parent.mkdir(parents=True)
    lock.write_text("")
    result = run(home, state, "rm gw", "y\n")
    assert result.returncode == 0, result.stderr
    assert not (state / "gw.conf").exists()
    assert not lock.exists()


def test_rm_of_a_leftover_auth_dir_names_it_and_not_a_missing_home(tmp_path):
    # A provider sign-in leaves auth/<name> and no profile home; the offer
    # follows the disk in this direction too (GH-837).
    home, state = fresh_state(tmp_path)
    auth = state / "auth" / "gw"
    auth.mkdir(parents=True)
    result = run(home, state, "rm gw", "y\n")
    assert result.returncode == 0, result.stderr
    assert str(auth) in result.stderr
    assert str(state / "profiles" / "gw") not in result.stderr
    assert not auth.exists()


def test_rm_of_a_leftover_lock_alone_offers_and_takes_it(tmp_path):
    # The probe counts the live lock as leftover state, so rm can clean up
    # what an older build left behind (GH-837).
    home, state = fresh_state(tmp_path)
    lock = state / ".locks" / "gw.live"
    lock.parent.mkdir(parents=True)
    lock.write_text("")
    result = run(home, state, "rm gw", "y\n")
    assert result.returncode == 0, result.stderr
    assert str(lock) in result.stderr
    assert not lock.exists()
    # The guard rm takes its turns under is the state dir's, never a leftover
    # of the name: a second rm finds nothing to offer (GH-837).
    again = run(home, state, "rm gw", "y\n")
    assert again.returncode == 1
    assert "no profile 'gw'" in again.stderr
    assert ".live-removal" not in again.stderr


def test_rm_of_a_leftover_dangling_live_link_offers_and_takes_it(tmp_path):
    # A link naming nothing lexists, so the offer names it; rm must then
    # take it, or the same leftover is offered on every run (GH-837).
    home, state = fresh_state(tmp_path)
    lock = state / ".locks" / "gw.live"
    lock.parent.mkdir(parents=True)
    lock.symlink_to(state / "nowhere")
    result = run(home, state, "rm gw", "y\n")
    assert result.returncode == 0, result.stderr
    assert str(lock) in result.stderr
    assert not os.path.lexists(lock)
    assert not (state / "nowhere").exists()


def test_rm_answered_no_keeps_the_leftover_and_its_lock(tmp_path):
    home, state = fresh_state(tmp_path)
    leftover = state / "profiles" / "gw"
    leftover.mkdir(parents=True)
    lock = state / ".locks" / "gw.live"
    lock.parent.mkdir(parents=True)
    lock.write_text("")
    result = run(home, state, "rm gw", "n\n")
    assert result.returncode == 1
    assert "cancelled; nothing removed" in result.stderr
    assert leftover.exists()
    assert lock.exists()


def test_rm_keeps_a_live_lock_a_running_launch_holds(tmp_path):
    # GH-837's removal must not undercut #185: a lock another launch holds is
    # that session's cover, so rm leaves the file and says why.
    home, state = fresh_state(tmp_path, conf=True)
    lock = state / ".locks" / "gw.live"
    lock.parent.mkdir(parents=True)
    lock.write_text("")
    holder = open(lock, "a+")
    fcntl.flock(holder, fcntl.LOCK_SH)
    try:
        result = run(home, state, "rm gw", "y\n")
    finally:
        holder.close()
    assert result.returncode == 0, result.stderr
    assert not (state / "gw.conf").exists()
    assert lock.exists()
    assert f"kept {lock}" in result.stderr
    assert "still holds it" in result.stderr


HOLDER_GO = '''package main
import ("fmt"; "os"; "github.com/akleizor/ccmorph/util"; "github.com/akleizor/ccmorph/util/paths")
func main() {
 p := os.Args[1]
 f, err := util.HoldLive(p,"p",nil)
 if err != nil { panic(err) }
 fmt.Println("held")
 _, _ = os.Stdin.Read(make([]byte,1))
 a, ea := f.Stat(); b, eb := os.Lstat(paths.LiveLockPath(p,"p"))
 if ea != nil || eb != nil || !os.SameFile(a,b) { fmt.Fprintln(os.Stderr,"first rm detached the replacement live lock"); os.Exit(1) }
}'''


def test_two_rm_runs_and_a_launch_never_detach_the_live_lock(tmp_path):
    """GH-837 merge gate (d7c78c0), kept as its test. A first `rm` is stopped
    by strace after its O_NOFOLLOW open saw the link at .locks/p.live and before
    its unlink; a second `rm` runs to the end; a launch then takes the live
    lock; the first `rm` finishes. The launch must still hold the file the path
    names. strace pins the interleaving, so the test needs it (Linux)."""
    import shutil
    import pytest
    if not shutil.which("strace") or not shutil.which("go"):
        pytest.skip("needs strace and go to force the interleaving")
    core = ROOT / "libexec" / "ccmorph-core"
    if not core.exists():
        pytest.skip("needs the built core: make shim")
    holder = tmp_path / "hold"
    (tmp_path / "hold.go").write_text(HOLDER_GO)
    subprocess.run(["go", "build", "-o", str(holder), str(tmp_path / "hold.go")],
                   check=True, cwd=ROOT, timeout=HANG_TIMEOUT)
    state = tmp_path / "state"
    profiles = state / "profiles"
    profiles.mkdir(parents=True)
    lock = state / ".locks" / "p.live"
    lock.parent.mkdir()
    target = tmp_path / "target"
    target.touch()
    lock.symlink_to(target)
    env = {k: v for k, v in os.environ.items()
           if not k.startswith(("CCMORPH_", "_CCMORPH_", "CLAUDE_", "ANTHROPIC_"))}
    env.update(HOME=str(tmp_path), CCMORPH_STATE_DIR=str(state),
               _CCMORPH_LIBEXEC_DIR=str(core.parent))
    rm = [str(core), "cli", "rm", "p"]
    trace = ["strace", "-f", "-qq", "-P", str(lock), "-e", "trace=%file",
             "-e", "inject=unlinkat:delay_enter=4s"]
    with subprocess.Popen(trace + rm, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                          stderr=subprocess.PIPE, text=True) as first:
        first.stdin.write("y\n")
        first.stdin.flush()
        for line in first.stderr:
            if "openat(" in line and "ELOOP" in line:
                break
        else:
            assert first.wait(timeout=HANG_TIMEOUT) == 0 and not os.path.lexists(lock)
            return
        second = subprocess.run(rm, env=env, input="y\n", capture_output=True, text=True, timeout=HANG_TIMEOUT)
        assert second.returncode == 0 or ("no profile" in second.stderr and not os.path.lexists(lock)), second.stderr
        with subprocess.Popen([str(holder), str(profiles)], stdin=subprocess.PIPE,
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True) as launch:
            assert launch.stdout.readline().strip() == "held"
            first.communicate(timeout=HANG_TIMEOUT)
            assert first.returncode == 0
            _, err = launch.communicate(input="\n", timeout=HANG_TIMEOUT)
            assert launch.returncode == 0, err
    assert target.exists()


# ---------------------------------------------------------------------------
# A cancelled browser sign-in frees its name whole; an abandoned one stays
# visible and removable only after `rm` reviews it, and one name's verbs —
# add, rm, mv — never cut across each other or a sign-in's rollback.
#
# The stubs below stand in for the native tools the add flow shells out to;
# isolated_path hides any real one by name (its PATH entry is mirrored with
# the tool removed, never dropped whole). The waits land on readiness
# files, not sleeps, and every spawned process is torn down.
# ---------------------------------------------------------------------------

CLAUDE_STUB = """#!/bin/sh
# Fake Claude Code: every step answers; the step named by STUB_HOLD (or the
# login, always) waits for $HOME/go, so a cancellation lands inside a wait.
# The waits are open-ended like the suite's other stubs: teardown touches go
# before anything else, so a stub is never the thing that times out.
case "$1 $2" in
  "auth logout")
    echo $PPID > "$HOME/core.pid"
    : > "$HOME/logout.ran"
    while [ "$STUB_HOLD" = logout ] && [ ! -e "$HOME/go" ]; do sleep 0.05; done
    exit 0 ;;
  "auth login")
    echo $PPID > "$HOME/core.pid"
    echo $$ > "$HOME/claude.pid"
    : > "$HOME/login.ran"
    while [ ! -e "$HOME/go" ]; do sleep 0.05; done
    exit 0 ;;
  "auth status")
    echo $PPID > "$HOME/core.pid"
    echo $$ > "$HOME/status.pid"
    while [ -e "$HOME/statuswait" ]; do sleep 0.05; done
    printf '%s\\n' '{"loggedIn": true, "authMethod": "claude.ai", "email": "a@example.com"}'
    exit 0 ;;
esac
exit 0
"""

CLIPROXY_STUB = """#!/bin/sh
# Fake provider bridge: --help advertises exactly one login; the sign-in
# leaves a partial credential where its config points and waits for go.
if [ "$1" = "--help" ]; then echo "  -codex-login <bool>  sign in to Codex"; exit 0; fi
conf=""
prev=""
for a in "$@"; do
  case "$prev" in -config) conf="$a" ;; esac
  prev="$a"
done
auth=""
[ -f "$conf" ] && auth=$(sed -n 's/^auth-dir: "\\(.*\\)"$/\\1/p' "$conf")
case " $* " in
  *" -codex-login "*)
    echo $PPID > "$HOME/core.pid"
    : > "$HOME/login.ran"
    printf '%s' '{"partial": true}' > "$auth/partial.json"
    while [ ! -e "$HOME/go" ]; do sleep 0.05; done
    exit 0 ;;
esac
exit 0
"""


def isolated_path(tmp_path, stubs):
    """A PATH whose front names the given stubs, and whose inherited entries
    carrying claude or cliproxyapi are mirrored with those names hidden — the
    entry's other tools stay reachable; no PATH entry is dropped (#476)."""
    stubdir = tmp_path / "stubbin"
    stubdir.mkdir(exist_ok=True)
    for name, body in stubs.items():
        p = stubdir / name
        p.write_text(body)
        p.chmod(0o755)
    out = [str(stubdir)]
    n = 0
    for d in os.environ.get("PATH", "").split(os.pathsep):
        if not d:
            continue
        hidden = {t for t in ("claude", "cliproxyapi") if os.path.lexists(os.path.join(d, t))}
        if hidden:
            n += 1
            mirror = tmp_path / f"pathmirror{n}"
            mirror.mkdir(exist_ok=True)
            try:
                for e in os.scandir(d):
                    if e.name not in hidden:
                        os.symlink(e.path, mirror / e.name)
            except OSError:
                pass
            out.append(str(mirror))
        else:
            out.append(d)
    return os.pathsep.join(out)


def run2(home, state, verb, input="", path=None, env_extra=None,
         popen=False, stdin_pipe=False, new_session=False):
    """One verb through the sourced library as `run` runs it, with the add
    flow's extras: a stub-carrying PATH and an optional un-closed stdin."""
    env = {k: v for k, v in os.environ.items()
           if not k.startswith(("CCMORPH_", "_CCMORPH_", "CLAUDE_", "ANTHROPIC_"))}
    env.update(HOME=str(home), ZDOTDIR=str(home),
               CCMORPH_STATE_DIR=str(state), CCMORPH_LIB_DIR=str(ROOT / "lib"))
    env.update(HTTP_PROXY='http://127.0.0.1:1', HTTPS_PROXY='http://127.0.0.1:1',
               http_proxy='http://127.0.0.1:1', https_proxy='http://127.0.0.1:1')
    env.pop('NO_PROXY', None)
    env.pop('no_proxy', None)
    if path is not None:
        env["PATH"] = path
    if env_extra:
        env.update({k: str(v) for k, v in env_extra.items()})
    argv = ["zsh", "-fc", f'. "$1"; ccmorph {verb}', "_", str(ROOT / "tests/harness/ccmorph.sh")]
    if popen:
        return subprocess.Popen(argv, env=env,
                                stdin=subprocess.PIPE if stdin_pipe else subprocess.DEVNULL,
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
                                start_new_session=new_session)
    return subprocess.run(argv, env=env, input=input, text=True,
                          capture_output=True, timeout=HANG_TIMEOUT)


def run_core(home, state, profile_dirs, args, input="", path=None):
    """One core verb through the same handoff the product's launcher uses, so
    a redirected state root and a distinct profiles root are read by every
    verb the same way."""
    core = ROOT / "libexec" / "ccmorph-core"
    env = {k: v for k, v in os.environ.items()
           if not k.startswith(("CCMORPH_", "_CCMORPH_", "CLAUDE_", "ANTHROPIC_"))}
    env.update(HOME=str(home), CCMORPH_LIB_DIR=str(ROOT / "lib"),
               _CCMORPH_DIR=str(state), _CCMORPH_PROFILE_DIRS=str(profile_dirs),
               _CCMORPH_LIBEXEC_DIR=str(core.parent))
    if path is not None:
        env["PATH"] = path
    return subprocess.run([str(core), "cli"] + args, env=env, input=input,
                          text=True, capture_output=True, timeout=HANG_TIMEOUT)


def add_home(tmp_path):
    home = tmp_path / "home"
    state = home / ".config/ccmorph"
    (state / "profiles").mkdir(parents=True)
    return home, state


def wait_file(path, timeout=HANG_TIMEOUT):
    assert wait_until(lambda: os.path.exists(path), timeout), f"{path} never appeared"


def read_pid(path):
    return int(Path(path).read_text().strip())


def name_mutex_held(state):
    """True while any name mutex file under the state root is flocked by a
    live process — the witness that a verb holds it, read with the same
    non-blocking flock the verbs use."""
    d = state / ".name-locks"
    if not d.is_dir():
        return False
    held = False
    for f in d.iterdir():
        try:
            fd = os.open(f, os.O_RDONLY)
        except OSError:
            continue
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            held = True
        finally:
            os.close(fd)
    return held


def wait_name_mutex_held(state, timeout=HANG_TIMEOUT):
    assert wait_until(lambda: name_mutex_held(state), timeout), \
        "no name mutex was ever held"


def sigint_core_and_wait(home, proc):
    """Ctrl-C as the #837 witness sends it: to the core process itself."""
    os.kill(read_pid(home / "core.pid"), signal.SIGINT)
    return proc.communicate(timeout=HANG_TIMEOUT)


def teardown_add(home, *procs):
    (home / "statuswait").unlink(missing_ok=True)
    (home / "go").touch()  # touch updates an existing file; it never raises on one
    for p in procs:
        if p.poll() is None:
            p.kill()
        try:
            p.communicate(timeout=HANG_TIMEOUT)
        except Exception:
            pass


def test_sigint_during_claude_browser_add_frees_the_name_for_retry(tmp_path):
    home, state = add_home(tmp_path)
    path = isolated_path(tmp_path, {"claude": CLAUDE_STUB})
    p = run2(home, state, "add zzz", path=path, popen=True, stdin_pipe=True)
    try:
        p.stdin.write("1\n")
        p.stdin.close()
        wait_file(home / "login.ran")
        out, err = sigint_core_and_wait(home, p)
        assert p.returncode == 1, p.returncode
        assert "login failed" in err, err
        assert not (state / "zzz.conf").exists(), "a cancelled sign-in saved a profile"
        assert not (state / "profiles" / "zzz").exists(), "the cancelled attempt left its home"
        assert not (state / ".locks" / "zzz.live").exists(), "the cancelled attempt left its live lock"
        listing = run2(home, state, "list")
        assert listing.returncode == 0 and "zzz" not in listing.stdout, listing.stdout
        (home / "go").touch()
        retry = run2(home, state, "add zzz", input="1\n", path=path)
        assert retry.returncode == 0, retry.stderr
        saved = (state / "zzz.conf").read_text()
        assert "type=sub" in saved and "email=a@example.com" in saved
    finally:
        teardown_add(home, p)


@pytest.mark.parametrize("sig", [signal.SIGTERM, signal.SIGHUP])
def test_dropped_terminal_during_claude_browser_add_frees_the_name(tmp_path, sig):
    # A closed terminal sends HUP and TERM to the whole foreground process
    # group — launcher, core and sign-in child (GH-649). The add runs in its
    # own session here so the group is exactly that: the attempt must roll
    # back whole, and the caught HUP/TERM is the core's to catch.
    home, state = add_home(tmp_path)
    path = isolated_path(tmp_path, {"claude": CLAUDE_STUB})
    p = run2(home, state, "add zzz", path=path, popen=True, stdin_pipe=True,
             new_session=True)
    try:
        p.stdin.write("1\n")
        p.stdin.close()
        wait_file(home / "login.ran")
        os.killpg(os.getpgid(p.pid), sig)
        out, err = p.communicate(timeout=HANG_TIMEOUT)
        assert "login failed" in err, err
        assert not (state / "zzz.conf").exists()
        assert not (state / "profiles" / "zzz").exists()
        assert not (state / ".locks" / "zzz.live").exists()
    finally:
        teardown_add(home, p)


def test_interrupted_logout_leaves_nothing_behind(tmp_path):
    home, state = add_home(tmp_path)
    path = isolated_path(tmp_path, {"claude": CLAUDE_STUB})
    p = run2(home, state, "add zzz", path=path, env_extra={"STUB_HOLD": "logout"},
           popen=True, stdin_pipe=True)
    try:
        p.stdin.write("1\n")
        p.stdin.close()
        wait_file(home / "logout.ran")
        out, err = sigint_core_and_wait(home, p)
        assert p.returncode == 1, p.returncode
        assert "logout failed" in err, err
        assert not (state / "profiles" / "zzz").exists(), "the attempt's home survived the rollback"
        assert not (state / ".locks" / "zzz.live").exists()
        # A cancellation already held refuses the next child before it starts
        # (addSub checks the context between logout and login): the sign-in
        # the user cancelled must not be launched behind their back.
        assert not (home / "login.ran").exists(), "the login child started after the cancellation"
    finally:
        teardown_add(home, p)


def test_cancelled_status_read_saves_nothing_even_after_a_zero_login(tmp_path):
    # The login child exits zero in response to the release file; the status
    # read is held by its own gate so the cancellation lands between them:
    # the cancelled attempt may not accept any child's result, least of all
    # the login that exited zero.
    home, state = add_home(tmp_path)
    path = isolated_path(tmp_path, {"claude": CLAUDE_STUB})
    (home / "statuswait").touch()
    p = run2(home, state, "add zzz", path=path, popen=True, stdin_pipe=True)
    try:
        p.stdin.write("1\n")
        p.stdin.close()
        wait_file(home / "login.ran")
        (home / "go").touch()  # the login child answers zero now
        wait_file(home / "status.pid")  # the attempt sits in the status read
        os.kill(read_pid(home / "core.pid"), signal.SIGINT)
        out, err = p.communicate(timeout=HANG_TIMEOUT)
        assert p.returncode == 1, p.returncode
        assert "login failed" in err, err
        assert not (state / "zzz.conf").exists(), "a cancelled attempt saved the zero-exit login"
        assert not (state / "profiles" / "zzz").exists()
    finally:
        teardown_add(home, p)


@pytest.mark.parametrize("sig", [signal.SIGINT, signal.SIGHUP, signal.SIGTERM])
def test_cancel_during_provider_browser_add_frees_the_name(tmp_path, sig):
    # The bridge stub leaves a PARTIAL credential before it waits: the caught
    # cancellation takes the auth directory with it, and the retry completes.
    home, state = add_home(tmp_path)
    path = isolated_path(tmp_path, {"cliproxyapi": CLIPROXY_STUB})
    p = run2(home, state, "add zzz", path=path, popen=True, stdin_pipe=True)
    try:
        p.stdin.write("4\n")
        p.stdin.close()
        wait_file(state / "auth" / "zzz" / "partial.json")
        os.kill(read_pid(home / "core.pid"), sig)
        out, err = p.communicate(timeout=HANG_TIMEOUT)
        assert p.returncode == 1, p.returncode
        assert "login failed" in err, err
        assert not (state / "auth" / "zzz").exists(), "the partial credential was left behind"
        assert not (state / "zzz.conf").exists()
        assert not (state / ".locks" / "zzz.live").exists()
        (home / "go").touch()
        retry = run2(home, state, "add zzz", input="4\n", path=path)
        assert retry.returncode == 0, retry.stderr
        saved = (state / "zzz.conf").read_text()
        assert "type=provider" in saved and "provider=codex" in saved
        assert (state / "auth" / "zzz" / "partial.json").exists()
    finally:
        teardown_add(home, p)


def test_cancelled_standalone_login_keeps_the_existing_profile(tmp_path):
    # An interrupted sign-in to an EXISTING profile renews nothing and rolls
    # back nothing: the saved conf is untouched (the add rollback is not
    # login's, and login's signal behavior stays its own).
    home, state = add_home(tmp_path)
    (state / "g.conf").write_text("type=sub\nemail=old@example.com\n")
    (state / "profiles" / "g").mkdir()
    path = isolated_path(tmp_path, {"claude": CLAUDE_STUB})
    p = run2(home, state, "login g", path=path, popen=True)
    try:
        wait_file(home / "login.ran")
        os.kill(read_pid(home / "core.pid"), signal.SIGINT)
        out, err = p.communicate(timeout=HANG_TIMEOUT)
        assert (state / "g.conf").read_text() == "type=sub\nemail=old@example.com\n"
    finally:
        teardown_add(home, p)


def test_a_running_add_blocks_the_same_name_and_only_it(tmp_path):
    home, state = add_home(tmp_path)
    path = isolated_path(tmp_path, {"claude": CLAUDE_STUB})
    a1 = run2(home, state, "add zzz", path=path, popen=True, stdin_pipe=True)
    tok = None
    try:
        a1.stdin.write("1\n")
        a1.stdin.close()
        wait_file(home / "login.ran")
        # A token add holding its credential prompt holds the same kind of
        # mutex with nothing yet on disk: its second... its preflight passed,
        # so a rival's refusal here can only be the mutex.
        tok = run2(home, state, "add other", popen=True, stdin_pipe=True)
        tok.stdin.write("2\n")
        tok.stdin.flush()
        # Same-name add: refused promptly, nothing touched.
        a2 = run2(home, state, "add zzz", input="1\n", path=path)
        assert a2.returncode == 1 and "being added, removed or renamed" in a2.stderr, a2.stderr
        assert "try again" in a2.stderr
        # Case-fold collision on this (case-sensitive) volume.
        a3 = run2(home, state, "add ZZZ", input="1\n", path=path)
        assert a3.returncode == 1 and "being added, removed or renamed" in a3.stderr, a3.stderr
        # rm with the yes already piped cannot touch the pending attempt.
        r = run2(home, state, "rm zzz", input="y\n")
        assert r.returncode == 1 and "try again" in r.stderr, r.stderr
        assert (state / "profiles" / "zzz").exists(), "rm deleted a running add's files"
        assert not (state / "zzz.conf").exists()
        # mv into the held name refuses and leaves its source whole...
        m = run2(home, state, "mv other zzz")
        assert m.returncode == 1 and "try again" in m.stderr, m.stderr
        # ...and an unrelated name still finishes while zzz is held.
        tok.stdin.write("sk-ant-oat01-live-lock-fixture-not-real-00000000000000000" + chr(10))
        o_out, o_err = tok.communicate(timeout=HANG_TIMEOUT)
        assert tok.returncode == 0, o_err
        assert (state / "other.conf").exists()
        assert m.returncode == 1  # the refused mv moved nothing
        assert (state / "other.conf").exists()
    finally:
        teardown_add(home, a1, tok)


def test_add_cannot_pass_a_name_whose_rm_review_is_open(tmp_path):
    home, state = add_home(tmp_path)
    (state / "profiles" / "qq").mkdir()
    path = isolated_path(tmp_path, {"claude": CLAUDE_STUB})
    r = run2(home, state, "rm qq", popen=True, stdin_pipe=True)
    try:
        wait_name_mutex_held(state)  # the inner rm sits at its confirmation
        a = run2(home, state, "add qq", input="1\n", path=path)
        assert a.returncode == 1, a.stderr
        # The state under review is not abandoned — rm holds the name — so
        # add says so instead of pointing at an rm that is already running.
        assert "being added, removed or renamed" in a.stderr, a.stderr
        assert "try again" in a.stderr
        assert "ccmorph rm qq" not in a.stderr
        assert (state / "profiles" / "qq").exists(), "add changed what rm had under review"
        r.stdin.close()
        out, err = r.communicate(timeout=HANG_TIMEOUT)
        assert r.returncode == 1 and "cancelled; nothing removed" in err, err
        assert (state / "profiles" / "qq").exists()
    finally:
        if r.poll() is None:
            r.kill()
            r.communicate()


def test_list_shows_each_blocked_name_once_with_its_review(tmp_path):
    home, state = add_home(tmp_path)
    (state / "ok.conf").write_text("type=apikey\napi_key=sk-test-0001\n")
    (state / "bad.conf").write_text("this is not a conf\n")
    (state / "profiles" / "z1").mkdir()                 # profile-home leftover
    (state / "auth" / "z2").mkdir(parents=True)         # provider-auth leftover
    (state / "profiles" / "z3").mkdir()                 # both, ONE row
    (state / "auth" / "z3").mkdir()
    (state / ".locks").mkdir()
    (state / ".locks" / "z4.live").write_text("")       # lock-only: not a blocker
    (state / "profiles" / "1x-bad").mkdir()             # not a valid name
    (state / "GW.conf").write_text("type=apikey\napi_key=sk-test-0002\n")
    (state / "profiles" / "gw").mkdir()                 # a saved profile's case twin
    out = run2(home, state, "list")
    assert out.returncode == 0, out.stderr
    lines = out.stdout.splitlines()
    rows = [l for l in lines if "sign-in not finished" in l]
    for n in ("z1", "z2", "z3"):
        hits = [l for l in rows if f"ccmorph rm {n})" in l]
        assert len(hits) == 1, f"{n} rows: {rows}"
        assert f"{n} (sign-in not finished — ccmorph rm {n})" in hits[0], hits[0]
    assert not any("z4" in l for l in rows), "lock-only state is not a blocker"
    assert not any("1x-bad" in l for l in out.stdout.splitlines()), "an invalid basename was listed"
    assert "ccmorph rm gw" not in out.stdout, "a saved profile's case twin was listed as unfinished"
    assert "No profiles yet" not in out.stdout, "a home with state is not empty"
    ok_row = next(i for i, l in enumerate(lines) if " ok " in l or "ok (" in l)
    first_unfinished = min(i for i, l in enumerate(lines) if "sign-in not finished" in l)
    assert ok_row < first_unfinished, "unfinished rows must sit below the usable profiles"
    # An unfinished name is never a default and never a picker row: the
    # marker belongs to a usable profile alone, and the picker's walk is the
    # conf walk these names have no conf to join (cli_picker_test witnesses
    # the picker itself).
    (state / "active").write_text("ok\n")
    marked = run2(home, state, "list")
    assert any(l.startswith(" * ok") for l in marked.stdout.splitlines()), marked.stdout
    assert not any("*" in l and "sign-in not finished" in l
                   for l in marked.stdout.splitlines()), "an unfinished name wore the default marker"
    # A genuinely empty home keeps the one hint, unchanged.
    fresh_home, fresh_state = add_home(tmp_path / "fresh")
    empty = run2(fresh_home, fresh_state, "list")
    assert empty.returncode == 0 and "No profiles yet" in empty.stdout, empty.stdout


def test_list_does_not_traverse_a_linked_auth_root(tmp_path):
    home, state = add_home(tmp_path)
    real = tmp_path / "elsewhere"
    (real / "z9").mkdir(parents=True)
    (real / "z9" / "cred.json").write_text("CANARY-SECRET")
    (state / "auth").symlink_to(real)
    (state / "profiles" / "z8").mkdir()
    path = isolated_path(tmp_path, {"cliproxyapi": CLIPROXY_STUB, "claude": CLAUDE_STUB})
    out = run2(home, state, "list")
    assert out.returncode == 0, out.stderr
    assert "z8 (sign-in not finished — ccmorph rm z8)" in out.stdout
    assert "z9" not in out.stdout, "a linked auth root was enumerated"
    assert "CANARY" not in out.stdout and "CANARY" not in out.stderr
    # add of a name under the linked root reports the ROOT, not a removal it
    # cannot perform.
    a = run2(home, state, "add z9", input="4\n", path=path)
    assert a.returncode == 1
    assert "auth directory root is a symlink, refusing:" in a.stderr, a.stderr
    assert "ccmorph rm z9" not in a.stderr
    assert (real / "z9" / "cred.json").read_text() == "CANARY-SECRET"
    (real / "z8").mkdir()
    bridge = real / ".z8.bridge"
    adapter = real / ".z8.adapter.test"
    bridge.write_text("KEEP BRIDGE")
    adapter.write_text("KEEP ADAPTER")
    r = run2(home, state, "rm z8", input="y\n")
    assert r.returncode == 0 and "Removed z8" in r.stdout, r.stderr
    assert str(state / "auth" / "z8") not in r.stderr, r.stderr
    assert not (state / "profiles" / "z8").exists()
    assert (real / "z8").is_dir()
    assert bridge.read_text() == "KEEP BRIDGE"
    assert adapter.read_text() == "KEEP ADAPTER"


def test_inspect_of_an_unfinished_name_names_only_the_review(tmp_path):
    home, state = add_home(tmp_path)
    (state / "ok.conf").write_text("type=apikey\napi_key=sk-test-0001\n")
    (state / "bad.conf").write_text("this is not a conf\n")
    (state / "profiles" / "z1").mkdir()
    (state / "auth" / "z2").mkdir(parents=True)
    (state / "auth" / "z2" / "cred.json").write_text("CANARY-SECRET")
    i1 = run2(home, state, "inspect z1")
    assert i1.returncode == 1
    assert "z1 is not configured" in i1.stderr and "ccmorph rm z1" in i1.stderr, i1.stderr
    assert i1.stdout == "", f"inspect read something for an unfinished name: {i1.stdout!r}"
    i2 = run2(home, state, "inspect z2")
    assert i2.returncode == 1 and "ccmorph rm z2" in i2.stderr, i2.stderr
    assert "CANARY" not in i2.stdout + i2.stderr
    # The active file naming unfinished state answers the same way, no args.
    listing = run2(home, state, "list")
    assert "No profiles yet" not in listing.stdout
    (state / "active").write_text("z1\n")
    i3 = run2(home, state, "inspect")
    assert i3.returncode == 1 and "z1 is not configured" in i3.stderr, i3.stderr
    assert "ccmorph rm z1" in i3.stderr
    os.remove(state / "active")
    # The saved-profile and unknown-name paths are the ones they always were.
    ok = run2(home, state, "inspect ok")
    assert ok.returncode == 0 and "ok" in ok.stdout, ok.stderr
    unknown = run2(home, state, "inspect none")
    assert unknown.returncode == 1 and "no profile 'none'" in unknown.stderr, unknown.stderr
    bad = run2(home, state, "inspect bad")
    assert bad.returncode == 1 and "is not configured" not in bad.stderr


def test_core_verbs_agree_with_redirected_roots(tmp_path):
    # CCMORPH_STATE_DIR outside HOME, holding glob characters, and a distinct
    # _CCMORPH_PROFILE_DIRS, read through the core handoff: add, list, inspect
    # and rm must agree before and after the yes, and the add must then work.
    home = tmp_path / "home2"
    home.mkdir()
    state = tmp_path / "root [x]" / "ccmorph"
    profiles = tmp_path / "profile-home"
    state.mkdir(parents=True)
    (profiles / "zz").mkdir(parents=True)
    r_list = run_core(home, state, profiles, ["list"])
    assert r_list.returncode == 0, r_list.stderr
    assert "zz (sign-in not finished — ccmorph rm zz)" in r_list.stdout, r_list.stdout
    r_add = run_core(home, state, profiles, ["add", "zz"], input="2\n")
    assert r_add.returncode == 1 and "leftover private state for 'zz'" in r_add.stderr, r_add.stderr
    r_ins = run_core(home, state, profiles, ["inspect", "zz"])
    assert r_ins.returncode == 1 and "ccmorph rm zz" in r_ins.stderr, r_ins.stderr
    r_rm = run_core(home, state, profiles, ["rm", "zz"], input="y\n")
    assert r_rm.returncode == 0 and "Removed zz" in r_rm.stdout, r_rm.stderr
    assert not (profiles / "zz").exists()
    after = run_core(home, state, profiles, ["list"])
    assert "sign-in not finished" not in after.stdout
    assert "No profiles yet" in after.stdout
    path = isolated_path(tmp_path, {"claude": CLAUDE_STUB})
    (home / "go").touch()
    (profiles).mkdir(exist_ok=True)
    r_ok = subprocess.run(
        [str(ROOT / "libexec" / "ccmorph-core"), "cli", "add", "fresh"],
        env={**os.environ, "HOME": str(home), "PATH": path,
             "_CCMORPH_DIR": str(state), "_CCMORPH_PROFILE_DIRS": str(profiles),
             "_CCMORPH_LIBEXEC_DIR": str(ROOT / "libexec")},
        input="1\n", text=True, capture_output=True, timeout=HANG_TIMEOUT)
    assert r_ok.returncode == 0, r_ok.stderr
    assert (state / "fresh.conf").read_text().strip() == "type=sub\nemail=a@example.com"


def test_reviewed_removal_clears_the_blocker_and_keeps_history(tmp_path):
    home, state = add_home(tmp_path)
    # The abandoned attempt: profile home with a session transcript, provider
    # auth with a credential, and the live lock it made.
    (state / "profiles" / "w1" / "projects").mkdir(parents=True)
    (state / "profiles" / "w1" / "projects" / "s1.jsonl").write_text('{"session": 1}\n')
    (state / "auth" / "w1").mkdir(parents=True)
    (state / "auth" / "w1" / "cred.json").write_text("CRED")
    (state / ".locks").mkdir()
    (state / ".locks" / "w1.live").write_text("")
    path = isolated_path(tmp_path, {"claude": CLAUDE_STUB})
    a = run2(home, state, "add w1", input="1\n", path=path)
    assert a.returncode == 1 and "leftover private state for 'w1'" in a.stderr, a.stderr
    assert "ccmorph rm w1" in a.stderr
    assert (state / "profiles" / "w1" / "projects" / "s1.jsonl").exists(), "add touched the leftovers"
    # Closed stdin: the review defaults to No and nothing moves.
    closed = run2(home, state, "rm w1")
    assert closed.returncode == 1 and "cancelled; nothing removed" in closed.stderr, closed.stderr
    assert (state / "profiles" / "w1").exists() and (state / "auth" / "w1").exists()
    # An explicit No, same answer.
    no = run2(home, state, "rm w1", input="n\n")
    assert no.returncode == 1 and "cancelled; nothing removed" in no.stderr, no.stderr
    assert (state / "profiles" / "w1").exists()
    # The review names exactly the three pieces that exist.
    yes = run2(home, state, "rm w1", input="y\n")
    assert yes.returncode == 0 and "Removed w1" in yes.stdout, yes.stderr
    assert str(state / "profiles" / "w1") in yes.stderr
    assert str(state / "auth" / "w1") in yes.stderr
    assert str(state / ".locks" / "w1.live") in yes.stderr
    assert not (state / "profiles" / "w1").exists()
    assert not (state / "auth" / "w1").exists()
    assert not (state / ".locks" / "w1.live").exists()
    # Conversation history is preserved the same way rm preserves it for a
    # configured profile: rescued into the native history home.
    native = home / ".claude" / "projects" / "s1.jsonl"
    assert native.exists(), "the leftover session transcript was deleted, not rescued"
    # With the blocker removed the verbs agree again, and a fresh add works.
    listing = run2(home, state, "list")
    assert "sign-in not finished" not in listing.stdout and "No profiles yet" in listing.stdout
    insp = run2(home, state, "inspect w1")
    assert insp.returncode == 1 and "no profile 'w1'" in insp.stderr, insp.stderr
    (home / "go").touch()
    ok = run2(home, state, "add w1", input="1\n", path=path)
    assert ok.returncode == 0, ok.stderr
    assert (state / "w1.conf").read_text().strip() == "type=sub\nemail=a@example.com"


def test_reviewed_removal_of_an_auth_only_leftover_names_only_what_exists(tmp_path):
    # A cancelled provider sign-in can leave ONLY the auth directory. The
    # review lists exactly the paths that exist — not the profile home or the
    # live lock that were never made — and the yes clears the blocker for add.
    home, state = add_home(tmp_path)
    (state / "auth" / "p1").mkdir(parents=True)
    (state / "auth" / "p1" / "cred.json").write_text("CRED")
    listing = run2(home, state, "list")
    assert "p1 (sign-in not finished — ccmorph rm p1)" in listing.stdout, listing.stdout
    r = run2(home, state, "rm p1", input="y\n")
    assert r.returncode == 0 and "Removed p1" in r.stdout, r.stderr
    assert str(state / "auth" / "p1") in r.stderr
    assert str(state / "profiles" / "p1") not in r.stderr, "the review listed a path that does not exist"
    assert not (state / "auth" / "p1").exists()
    after = run2(home, state, "list")
    assert "sign-in not finished" not in after.stdout and "No profiles yet" in after.stdout
    insp = run2(home, state, "inspect p1")
    assert insp.returncode == 1 and "no profile 'p1'" in insp.stderr, insp.stderr


def test_orphan_state_with_a_live_holder_keeps_its_lock_and_state(tmp_path):
    # A stale-looking profile with a live lock some launch still holds: the
    # removal may not delete under the holder — the callback never runs.
    home, state = add_home(tmp_path)
    (state / "profiles" / "h1").mkdir()
    lock = state / ".locks" / "h1.live"
    lock.parent.mkdir(exist_ok=True)
    holder = open(lock, "a+")
    fcntl.flock(holder, fcntl.LOCK_SH)
    try:
        r = run2(home, state, "rm h1", input="y\n")
        assert r.returncode == 1, r.stderr
        assert "still holds it" in r.stderr and "nothing was removed" in r.stderr, r.stderr
        assert (state / "profiles" / "h1").exists(), "the holder's profile state was deleted"
        assert lock.exists()
    finally:
        holder.close()


@pytest.mark.parametrize("root", ["profiles", "auth"])
def test_symlinked_leftover_goes_as_a_link_not_its_target(tmp_path, root):
    # A reviewed blocker may itself be a link — in the profile home or under
    # a real auth root. It goes as a link; its target, someone else's, stays.
    home, state = add_home(tmp_path)
    target = tmp_path / "someone-elses-dir"
    target.mkdir()
    (target / "keep.txt").write_text("KEEP")
    parked = target / "projects.premigration.1"
    parked.mkdir()
    transcript = parked / "keep.jsonl"
    transcript.write_text("KEEP HISTORY")
    leaf = state / root / "lk"
    leaf.parent.mkdir(parents=True, exist_ok=True)
    leaf.symlink_to(target)
    r = run2(home, state, "rm lk", input="y\n")
    assert r.returncode == 0, r.stderr
    assert not os.path.lexists(leaf)
    assert (target / "keep.txt").read_text() == "KEEP"
    assert transcript.read_text() == "KEEP HISTORY"
    assert not (home / ".claude" / "projects" / "keep.jsonl").exists()
    after = run2(home, state, "list")
    assert "sign-in not finished" not in after.stdout, "the link blocker was left behind"


def test_a_sign_in_child_outliving_a_killed_add_keeps_the_name_busy(tmp_path):
    # SIGKILL runs no cleanup — the promise is only that the leftovers STAY
    # VISIBLE and guarded: the sign-in child carries the name mutex as an
    # inherited descriptor, so while it owns it rm refuses and says try again;
    # once it exits, the review is offered and completes.
    home, state = add_home(tmp_path)
    path = isolated_path(tmp_path, {"claude": CLAUDE_STUB})
    p = run2(home, state, "add zzz", path=path, popen=True, stdin_pipe=True)
    try:
        p.stdin.write("1\n")
        p.stdin.close()
        wait_file(home / "login.ran")
        os.kill(read_pid(home / "core.pid"), signal.SIGKILL)
        # wait, not communicate: the orphaned sign-in child inherited the
        # attempt's stdout/stderr pipes too, so EOF on them only comes when
        # the child gives up its wait — and this witness must catch the
        # mutex while that child still owns it. teardown drains the pipes.
        p.wait(timeout=HANG_TIMEOUT)
        assert (state / "profiles" / "zzz").exists(), "the killed attempt's state vanished"
        r = run2(home, state, "rm zzz", input="y\n")
        assert r.returncode == 1 and "being added, removed or renamed" in r.stderr, r.stderr
        assert (state / "profiles" / "zzz").exists(), "rm deleted state a live sign-in owns"
        (home / "go").touch()  # the child finishes and releases the mutex
        assert wait_until(lambda: not name_mutex_held(state), HANG_TIMEOUT)
        r2 = run2(home, state, "rm zzz", input="y\n")
        assert r2.returncode == 0 and "Removed zzz" in r2.stdout, r2.stderr
        assert not (state / "profiles" / "zzz").exists()
    finally:
        teardown_add(home, p)


def test_list_and_inspect_give_a_busy_name_the_same_answer_as_add(tmp_path):
    # The recovery a surface prints must be the recovery actually available.
    # While a verb owns the name, rm refuses it as busy, so list's row and
    # inspect's refusal say the wait — the same words add answers — and never
    # advertise an rm that would refuse the name they name. Once no verb
    # holds it, the abandoned state is reviewable and every surface says so.
    home, state = add_home(tmp_path)
    (state / "profiles" / "zz").mkdir()
    locks = state / ".name-locks"
    locks.mkdir()
    key = hashlib.sha256(b"zz").hexdigest()  # the key the verbs derive
    holder = open(locks / key, "a+")
    fcntl.flock(holder, fcntl.LOCK_EX)
    try:
        out = run2(home, state, "list")
        assert out.returncode == 0, out.stderr
        assert "zz (being added, removed or renamed right now" in out.stdout, out.stdout
        assert "ccmorph rm zz" not in out.stdout, out.stdout
        assert "No profiles yet" not in out.stdout, out.stdout
        i = run2(home, state, "inspect zz")
        assert i.returncode == 1, i.stderr
        assert ("zz is not configured (being added, removed or renamed right now"
                in i.stderr), i.stderr
        assert "ccmorph rm zz" not in i.stderr, i.stderr
        a = run2(home, state, "add zz", input="1\n")
        assert a.returncode == 1 and "being added, removed or renamed" in a.stderr, a.stderr
    finally:
        holder.close()
    out = run2(home, state, "list")
    assert "zz (sign-in not finished — ccmorph rm zz)" in out.stdout, out.stdout
    i = run2(home, state, "inspect zz")
    assert i.returncode == 1 and "ccmorph rm zz" in i.stderr, i.stderr


@pytest.mark.parametrize("kind", ["fifo", "symlink", "directory"])
def test_invalid_name_mutex_is_refused_wherever_it_is_read(tmp_path, kind):
    # The never-hang half of the recovery promise: no verb opens a name mutex
    # in a way that waits. A fifo planted at the key answers add at its
    # leftover check, rm at its take, list and inspect at their probe — each
    # from the leaf's type, none from a blocked open. Without the type-before-
    # open answers, one of these calls parks until the run times out.
    home, state = add_home(tmp_path)
    (state / "profiles" / "zz").mkdir()
    locks = state / ".name-locks"
    locks.mkdir()
    key = hashlib.sha256(b"zz").hexdigest()
    leaf = locks / key
    if kind == "fifo":
        os.mkfifo(leaf)
    elif kind == "symlink":
        leaf.symlink_to(state / "profiles" / "zz")
    else:
        leaf.mkdir()
    for verb, answer, rc in [("add zz", "2\n", 1), ("rm zz", "y\n", 1),
                              ("list", "", 0), ("inspect zz", "", 1)]:
        result = run2(home, state, verb, input=answer)
        assert result.returncode == rc, result.stderr
        output = result.stdout + result.stderr
        assert "not a regular file" in output, output
        assert "ccmorph rm zz" not in output, output
        assert str(leaf) in output and "move that entry aside" in output, output
        assert (state / "profiles" / "zz").is_dir()
    assert os.path.lexists(leaf)


def test_reviewed_removal_clears_a_plain_file_at_the_provider_state_path(tmp_path):
    # The blocker check counts any entry standing at the provider's state
    # path, so removal must clear every entry type it counts: a sign-in cut
    # short can leave a plain file there, and a "Removed" printed over a
    # blocker that stayed is the contradiction this review exists to close.
    # The yes takes the file and the home, the row goes, and the name adds.
    home, state = add_home(tmp_path)
    (state / "auth").mkdir()
    (state / "auth" / "f1").write_text("not a directory\n")
    (state / "profiles" / "f1").mkdir()
    a = run2(home, state, "add f1", input="2\n")
    assert a.returncode == 1 and "leftover private state for 'f1'" in a.stderr, a.stderr
    r = run2(home, state, "rm f1", input="y\n")
    assert r.returncode == 0 and "Removed f1" in r.stdout, r.stdout + r.stderr
    assert not os.path.lexists(state / "auth" / "f1"), "the reviewed blocker stayed"
    assert not (state / "profiles" / "f1").exists()
    after = run2(home, state, "list")
    assert "sign-in not finished" not in after.stdout and "No profiles yet" in after.stdout
    insp = run2(home, state, "inspect f1")
    assert insp.returncode == 1 and "no profile 'f1'" in insp.stderr, insp.stderr


@pytest.mark.skipif(hasattr(os, "geteuid") and os.geteuid() == 0,
                    reason="a superuser deletes what this witness makes undeletable")
def test_reviewed_removal_reports_a_blocker_it_cannot_delete(tmp_path):
    # Success is measured against every reviewed blocker, not against the
    # profile home alone: a piece that refuses to go is said as kept with a
    # nonzero exit, the row stays in list, and no Removed is printed over
    # state that still blocks add.
    home, state = add_home(tmp_path)
    auth = state / "auth" / "d1"
    (auth / "inner").mkdir(parents=True)
    (auth / "inner" / "cred.json").write_text("C")
    os.chmod(auth, 0o500)  # no write permission: the child inside cannot go
    try:
        r = run2(home, state, "rm d1", input="y\n")
        assert r.returncode == 1, r.stdout + r.stderr
        assert "Removed d1" not in r.stdout, r.stdout
        assert "could not remove the private sign-in state for 'd1'" in r.stderr, r.stderr
        assert "kept the leftover private state for 'd1'" in r.stderr, r.stderr
        assert auth.exists()
        after = run2(home, state, "list")
        assert "d1 (sign-in not finished — ccmorph rm d1)" in after.stdout, after.stdout
    finally:
        os.chmod(auth, 0o700)


def test_configured_rm_preserves_a_plain_file_at_the_provider_state_path(tmp_path):
    home, state = add_home(tmp_path)
    (state / "f1.conf").write_text("type=sub\nemail=a@example.com\n")
    auth = state / "auth" / "f1"
    auth.parent.mkdir()
    auth.write_text("not a provider auth directory")
    result = run2(home, state, "rm f1", input="y\n")
    assert result.returncode == 0 and "Removed f1" in result.stdout, result.stderr
    assert not (state / "f1.conf").exists()
    assert auth.read_text() == "not a provider auth directory"
