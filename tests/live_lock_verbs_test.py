"""The live lock gates sessions, not the verbs that start no session (#217).

The refusal #205 wired into setupDir ran in every caller, so `use` failed with
a message about sessions it never starts and `add` rolled the profile it had
just written back over a lock it could not even make. The lock is the session's
cover: only the paths that start claude refuse without it.
"""
import fcntl
import json
import os
from pathlib import Path
import subprocess

from support import HANG_TIMEOUT

ROOT = Path(__file__).resolve().parents[1]


def run(home, state, verb, input="", path=None):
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
    if path is not None:
        env['PATH'] = path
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


def test_key_preflight_rejection_creates_no_profile_locks(tmp_path):
    for base in ('https://api.anthropic.com', 'https://gateway.example.invalid'):
        for code in ('401', '403'):
            home = tmp_path / f'home-{base.split(".")[0].split("//")[1]}-{code}'
            state = home.with_name(home.name + '-redirected-state')
            state.mkdir()
            bindir = home / 'bin'
            bindir.mkdir(parents=True)
            (state / 'gw.conf').write_text(f'type=apikey\nbase_url={base}\napi_key=fixture-only\n')
            for name, body in {
                'claude': 'case "$1" in --help) exit 0;; esac; touch "$HOME/claude-started"; exit 1',
                'curl': f'touch "$HOME/curl-ran"; printf "%s\\n" "__CCMORPH_STATUS__{code}"',
            }.items():
                tool = bindir / name
                tool.write_text(f'#!/bin/sh\n{body}\n')
                tool.chmod(0o755)
            result = run(home, state, 'run gw', path=f'{bindir}:/usr/bin:/bin')
            assert result.returncode == 1, result.stdout + result.stderr
            assert f"rejected the API key for 'gw' (HTTP {code})" in result.stderr, result.stderr
            assert (home / 'curl-ran').exists()
            assert not (home / 'claude-started').exists()
            assert not (state / '.locks/gw.live').exists()
            assert not (state / '.locks/gw.lock').exists()


def test_key_preflight_preserves_existing_locks_and_does_not_probe_a_stored_no(tmp_path):
    home, state = fresh_state(tmp_path)
    key = 'fixture-refused-key'
    (state / 'gw.conf').write_text(f'type=apikey\nbase_url=https://gateway.example.invalid\napi_key={key}\n')
    profile_home = state / 'profiles/gw'
    profile_home.mkdir()
    bindir = home / 'bin'
    bindir.mkdir()
    for name, body in {
        'claude': 'touch "$HOME/claude-started"; exit 1',
        'curl': 'touch "$HOME/curl-ran"; printf "%s\\n" __CCMORPH_STATUS__401',
    }.items():
        tool = bindir / name
        tool.write_text(f'#!/bin/sh\n{body}\n')
        tool.chmod(0o755)
    path = f'{bindir}:/usr/bin:/bin'
    with shared_holder(state) as holder, (state / '.locks/gw.lock').open('a+') as setup:
        fcntl.flock(setup, fcntl.LOCK_EX)
        before = [os.fstat(f.fileno()).st_ino for f in (holder, setup)]
        result = run(home, state, 'run gw', path=path)
        assert result.returncode == 1 and 'HTTP 401' in result.stderr, result.stderr
        marker = home / 'curl-ran'
        marker.unlink()
        (profile_home / '.claude.json').write_text(
            '{"customApiKeyResponses":{"rejected":["' + key + '"]}}')
        result = run(home, state, 'run gw -i', path=path)
        assert result.returncode == 1 and 'ccmorph login gw' in result.stderr, result.stderr
        assert not marker.exists()
        assert not (home / 'claude-started').exists()
        for name, ino in zip(('gw.live', 'gw.lock'), before):
            with (state / '.locks' / name).open() as check:
                assert os.fstat(check.fileno()).st_ino == ino
                try:
                    fcntl.flock(check, fcntl.LOCK_EX | fcntl.LOCK_NB)
                except BlockingIOError:
                    pass
                else:
                    raise AssertionError(f'{name} no longer excludes a writer')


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
