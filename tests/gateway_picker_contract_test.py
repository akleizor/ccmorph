"""Documented gateway-picker behaviour (docs/guide.md "Exclude unwanted gateway models")
that model_exclusions_test.py does not reach: the real `set ... -i` and `run` entry points."""
import fcntl
import json
import os
from pathlib import Path
import shutil
import signal
import socket
import subprocess
import sys
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

import pytest

from httpstub import StubServer
from support import HANG_TIMEOUT, LOOPBACK_SKIP, can_bind_loopback, stdin_a_terminal, wait_until

ROOT = Path(__file__).resolve().parents[1]
FZF = '#!/usr/bin/env python3\nimport sys\nsys.stdout.write(sys.stdin.read())\n'


def copied_lib(tmp_path):
    """A throwaway install root, so a test can stub one libexec program in place.

    The copy is the repository's own source — what git tracks, plus libexec's
    build output — never the checkout's incidental contents: tool data a
    machine's global gitignore hides (.codegraph's 21 MB database, a daemon's
    Unix socket, which cannot be copied at all) used to land in every test home
    and fail the copy itself (#220)."""
    inst = tmp_path / 'inst'
    tracked = subprocess.run(['git', '-C', str(ROOT), 'ls-files', '-z'],
                             stdout=subprocess.PIPE, check=True,
                             timeout=HANG_TIMEOUT).stdout
    for rel in tracked.split(b'\0'):
        if not rel or rel.startswith((b'tests/', b'.claude/')):
            continue
        src = ROOT / os.fsdecode(rel)
        if not src.is_file():  # a tracked path may be gone from the working tree
            continue
        dst = inst / os.fsdecode(rel)
        dst.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy2(src, dst)
    # bin and libexec hold gitignored build output (`make build`), so the copy
    # needs both.
    for sub in ('bin', 'libexec'):
        for built in (ROOT / sub).iterdir():
            # Dotfiles are the directory's own markers and the build lock, not
            # install content.
            if built.is_file() and not built.name.startswith('.'):
                dst = inst / sub / built.name
                dst.parent.mkdir(parents=True, exist_ok=True)
                shutil.copy2(built, dst)
    return inst / 'lib'


# A cold `go build` is not a hang: this checkout's cold build takes about 100 s,
# and a loaded CI host can be slower. This bound only stops a wedged make;
# HANG_TIMEOUT alone (a per-spawn hang detector, 120 s) is too tight for a
# compile.
BUILD_TIMEOUT = HANG_TIMEOUT * 5


def ensure_compiled_core(root=ROOT, build_timeout=BUILD_TIMEOUT):
    """Build `root`'s bin/ccmorph when a fresh checkout has none.

    bin holds gitignored build output, so a checkout starts without the binary
    (only `make build` makes it). Five tests here drive the real CLI or copy
    the install root; without the binary they fail with a FileNotFoundError on
    the copied file (#714).

    Callers take the lock before looking at the binary and hold it across the
    whole build, so one worker builds and the rest wait for it. `make build`
    publishes the binary only once it is built and signed; this helper holds the
    same line for a recipe that does not: a nonzero exit or a timeout removes
    whatever the recipe left, and a timeout first kills every process the build
    started, so none of them can write the binary after the lock is released."""
    bindir = root / 'bin'
    core = bindir / 'ccmorph'
    bindir.mkdir(parents=True, exist_ok=True)
    with open(bindir / '.ccmorph-build.lock', 'a') as lock:
        fcntl.flock(lock.fileno(), fcntl.LOCK_EX)
        if core.is_file():
            return core
        # Its own session, so the build's processes share one group: a timeout
        # in subprocess.run killed make alone, and the go build under it went on
        # to write the binary after this lock was released (#714).
        build = subprocess.Popen(
            ['make', '-C', str(root), 'build'], stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT, text=True, start_new_session=True)
        try:
            out, _ = build.communicate(timeout=build_timeout)
        except BaseException:
            try:
                os.killpg(build.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            # The build's processes hold this pipe open, so reading it to its
            # end waits until the group is gone.
            build.communicate(timeout=HANG_TIMEOUT)
            core.unlink(missing_ok=True)
            raise
        if build.returncode != 0:
            core.unlink(missing_ok=True)
            raise RuntimeError(
                f'`make build` failed (exit {build.returncode}), so {core} is '
                f'not usable:\n{out}')
        if not core.is_file():
            raise RuntimeError(
                f'`make build` exited 0 but wrote no {core}:\n{out}')
    return core


# Build once, at collection. A session fixture would run inside the first
# test's setup, on pytest.ini's 60 s clock, and a cold `make build` outlasts it:
# the first parallel run on a cold Go cache timed out every waiting worker. The
# collection phase is not on that clock, so the workers block there until the
# build finishes and every test runs against a completed core.
ensure_compiled_core()


_STUBS = []


@pytest.fixture(autouse=True)
def _stop_stubs():
    yield
    while _STUBS:
        _STUBS.pop().stop()


def setup(tmp_path, excluded):
    stub = StubServer(rules={
        'default': {
            'status': 200,
            'body': json.dumps({'data': [{'id': m} for m in IDS]}),
            'content_type': 'application/json'},
        # The catalogue is not this suite's subject: answer it with a refusal
        # so a discovery pass ends at once.
        'hosts': {'models.dev': {'status': 404, 'body': '{}'}},
    })
    _STUBS.append(stub)
    state = tmp_path / 'state'
    (state / 'profiles/demo').mkdir(parents=True)
    (state / 'demo.conf').write_text(
        'type=apikey\n'
        'api_key=synthetic\n'
        'base_url=https://api.anthropic.com\n'
        f'excluded_models={excluded}\n')
    bindir = tmp_path / 'bin'
    bindir.mkdir()
    (bindir / 'fzf').write_text(FZF)
    (bindir / 'claude').write_text(f'#!/bin/sh\necho "$@" >> "{tmp_path}/claude.ran"\n'
                                  f'env > "{tmp_path}/claude.env"\n')
    for f in bindir.iterdir():
        f.chmod(0o755)
    env = {**os.environ, 'HOME': str(tmp_path), 'CCMORPH_STATE_DIR': str(state),
           'CCMORPH_LIB_DIR': str(ROOT / "lib"), 'PATH': f'{bindir}:{os.environ["PATH"]}'}
    return state, stub.apply(env), stub


IDS = ['blocked', 'allowed', 'future-model']


def claude_calls(tmp_path):
    f = tmp_path / 'claude.ran'
    return f.read_text() if f.exists() else ''


def zsh(script, env, stdin=subprocess.DEVNULL):
    return subprocess.run(['zsh', '-fc', 'source "$1"\n' + script, '_',
                           str(ROOT / 'tests/harness/ccmorph.sh')],
                          env=env, text=True, capture_output=True, timeout=HANG_TIMEOUT, stdin=stdin)


def set_model_i(tmp_path, excluded):
    state, env, _ = setup(tmp_path, excluded)
    # fzf stub echoes every row; the picker returns the first (sorted) one it was offered.
    # A pick needs a terminal (#725): stdin is a pty, stdout/stderr stay pipes.
    with stdin_a_terminal() as tty:
        r = zsh('ccmorph set demo model -i', env, stdin=tty)
    assert r.returncode == 0, r.stderr
    return (state / 'demo.conf').read_text()


def test_set_model_interactive_honours_exclusions(tmp_path):
    assert 'model=blocked' in set_model_i(tmp_path, 'allowed')   # `allowed` sorts first but is excluded


def test_set_model_interactive_offers_everything_not_excluded(tmp_path):
    assert 'model=allowed' in set_model_i(tmp_path, 'blocked')


def test_launch_stops_when_exclusions_leave_no_rows(tmp_path):
    state, env, _ = setup(tmp_path, 'blocked,allowed,future-model')
    r = zsh('ccmorph run demo -p hi', env)
    assert r.returncode != 0
    assert 'no cached or served picker models remain' in r.stderr
    assert '-p hi' not in claude_calls(tmp_path)
    settings = state / 'profiles/demo/settings.json'
    assert not settings.exists() or 'availableModels' not in json.loads(settings.read_text()) \
        or json.loads(settings.read_text())['availableModels']


def test_run_on_a_silent_gateway_waits_then_exits_the_gateway_class(tmp_path):
    # The 2026-11-20 outage (#723): a gateway answering nothing emptied the
    # picker (cache empty, excluded_models set) and the run died as a generic
    # crash — exit 1 with the "revise the list" message. A caller must be able
    # to tell the outage from a build crash: the run waits on the listing, and
    # if the gateway never answers, exits the retry-later class naming the route.
    state, env, stub = setup(tmp_path, 'blocked')
    (state / 'profiles/demo/.claude.json').write_text(
        json.dumps({'additionalModelOptionsCache': []}))
    stub.set_rules({'default': {'status': 200, 'body': ''}})
    r = zsh('ccmorph run demo -p hi', env)
    assert 'no cached or served picker models remain' not in r.stderr
    assert "waiting for 'demo'" in r.stderr
    assert 'could not reach' in r.stderr
    assert 'ccmorph doctor demo' in r.stderr
    assert r.returncode == 75, r.stderr
    assert '-p hi' not in claude_calls(tmp_path)


def test_run_on_a_200_error_body_exits_the_gateway_class(tmp_path):
    # #747: a gateway that answers 200 with an error object has answered no
    # listing, exactly as silence is no listing. The picker once read the
    # missing data as an authoritative empty one, skipped the cache and died
    # with the "revise the list" config message. It must take the silence
    # route: the cache is judged, then the run exits 75 naming the route.
    state, env, stub = setup(tmp_path, 'blocked')
    (state / 'profiles/demo/.claude.json').write_text(
        json.dumps({'additionalModelOptionsCache': []}))
    stub.set_rules({'default': {
        'status': 200,
        'body': json.dumps({'error': {'message': 'upstream is unwell'}}),
        'content_type': 'application/json'}})
    r = zsh('ccmorph run demo -p hi', env)
    assert 'no cached or served picker models remain' not in r.stderr
    assert 'could not reach' in r.stderr
    assert 'ccmorph doctor demo' in r.stderr
    assert r.returncode == 75, r.stderr
    assert '-p hi' not in claude_calls(tmp_path)


def test_launch_projects_filtered_rows_and_keeps_discovery_off(tmp_path):
    state, env, _ = setup(tmp_path, 'blocked')
    r = zsh('ccmorph run demo -p hi', env)
    assert r.returncode == 0, r.stderr
    assert '-p hi' in claude_calls(tmp_path)
    assert 'GATEWAY_MODEL_DISCOVERY' not in (tmp_path / 'claude.env').read_text()
    home = state / 'profiles/demo'
    rows = [x['model'] for x in json.loads((home / 'settings.json').read_text())['modelPicker']['options']]
    assert rows == ['allowed', 'future-model']
    assert 'blocked' not in json.loads((home / 'settings.json').read_text())['availableModels']


def test_probe_model_interactive_honours_exclusions(tmp_path):
    # `--model -i` is the probe flag; it must offer the same filtered rows as `set ... -i`.
    if not can_bind_loopback():
        pytest.skip(LOOPBACK_SKIP)
    listing = json.dumps({'data': [
        {'id': 'blocked', 'max_input_tokens': 128000},
        {'id': 'allowed', 'max_input_tokens': 64000},
    ]}).encode()

    class Gateway(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def do_GET(self):
            self.send_response(200)
            self.send_header('content-length', str(len(listing)))
            self.end_headers()
            self.wfile.write(listing)

    server = HTTPServer(('127.0.0.1', 0), Gateway)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    try:
        state, env, _ = setup(tmp_path, 'allowed')
        conf = state / 'demo.conf'
        conf.write_text(''.join(
            f'base_url=http://127.0.0.1:{server.server_port}\n' if line.startswith('base_url=') else line
            for line in conf.read_text().splitlines(keepends=True)))
        env['HTTPS_PROXY'] = 'http://127.0.0.1:9'
        with stdin_a_terminal() as tty:
            r = zsh('ccmorph models probe demo --model -i', env, stdin=tty)
        assert r.returncode == 0, r.stderr
        stored = json.loads((state / 'profiles/demo/models.json').read_text())
        assert stored['models'] == {'blocked': 128000}
    finally:
        server.shutdown()
        server.server_close()


def test_a_fresh_checkout_builds_the_core_the_tests_drive(tmp_path):
    """A checkout has no bin/ccmorph until `make build` builds it, and
    five tests here used to fail with FileNotFoundError on the copied binary when
    it was absent (#714). `ensure_compiled_core` builds it once; a checkout that
    already has one builds nothing."""
    checkout = tmp_path / 'checkout'
    (checkout / 'bin').mkdir(parents=True)
    (checkout / 'Makefile').write_text(
        'build:\n'
        '\t@printf "built\\n" >> calls\n'
        '\t@printf core > bin/ccmorph\n')
    ensure_compiled_core(checkout)
    assert (checkout / 'bin/ccmorph').read_text() == 'core'
    ensure_compiled_core(checkout)
    assert (checkout / 'calls').read_text() == 'built\n'


def test_a_failed_core_build_is_never_used_as_the_core(tmp_path):
    """A recipe that writes the binary and then fails (this fake one, or the
    build before #714, which signed the binary in place) leaves a file on
    disk. That file is not usable: the failure is raised, the file is removed,
    and the next caller builds again instead of trusting it (#714)."""
    checkout = tmp_path / 'checkout'
    (checkout / 'bin').mkdir(parents=True)
    (checkout / 'Makefile').write_text(
        'build:\n'
        '\t@printf "build\\n" >> calls\n'
        '\t@printf partial > bin/ccmorph\n'
        '\t@exit 1\n')
    for _ in range(2):
        with pytest.raises(RuntimeError, match='make build'):
            ensure_compiled_core(checkout)
        assert not (checkout / 'bin/ccmorph').exists()
    assert (checkout / 'calls').read_text() == 'build\nbuild\n'


def builder_is_gone(pid):
    """Whether `pid` no longer names a process. Signal 0 asks without sending:
    ProcessLookupError says the pid is free, PermissionError says another user
    owns it now (so the builder is gone either way). `ps` is not used because a
    sandboxed runner may refuse to spawn it."""
    try:
        os.kill(pid, 0)
    except (ProcessLookupError, PermissionError):
        return True
    return False


def test_a_timed_out_core_build_leaves_no_process_to_write_the_core(tmp_path):
    """A timeout used to kill make alone: the build under it kept running,
    wrote the binary after the lock was released, and the next caller took that
    unsigned file (#714). The whole build is killed, and gone, before the
    helper returns."""
    checkout = tmp_path / 'checkout'
    (checkout / 'bin').mkdir(parents=True)
    (checkout / 'Makefile').write_text(
        'build:\n'
        '\t@echo $$$$ > builder.pid; while [ ! -e go-on ]; do sleep 0.05; done; '
        'printf late > bin/ccmorph\n')
    try:
        with pytest.raises(subprocess.TimeoutExpired):
            ensure_compiled_core(checkout, build_timeout=HANG_TIMEOUT / 24)
        pid = int((checkout / 'builder.pid').read_text())
        assert wait_until(lambda: builder_is_gone(pid), HANG_TIMEOUT / 24), \
            f'builder {pid} still running'
    finally:
        (checkout / 'go-on').touch()
    assert not (checkout / 'bin/ccmorph').exists()


def shim_checkout(tmp_path, go_body, codesign_body):
    """A scratch checkout holding this repository's Makefile, with stub `go`
    and `codesign` on PATH: `go` runs `go_body` with $out set to its -o path,
    `codesign` runs `codesign_body` with $last set to the file it signs."""
    checkout = tmp_path / 'checkout'
    (checkout / 'bin').mkdir(parents=True)
    (checkout / 'libexec').mkdir(parents=True)
    (checkout / 'cli').mkdir()
    (checkout / 'cli/version.go').write_text('package cli\n\nconst Version = "0.0.0"\n')
    shutil.copy2(ROOT / 'Makefile', checkout / 'Makefile')
    stubs = tmp_path / 'stubs'
    stubs.mkdir()
    (stubs / 'go').write_text(
        '#!/bin/sh\nwhile [ $# -gt 0 ]; do [ "$1" = -o ] && out=$2; shift; done\n' + go_body)
    (stubs / 'codesign').write_text('#!/bin/sh\nfor a; do last=$a; done\n' + codesign_body)
    for stub in stubs.iterdir():
        stub.chmod(0o755)
    env = {**os.environ, 'PATH': f'{stubs}:{os.environ["PATH"]}'}
    return checkout, env


def run_make(checkout, env, target):
    return subprocess.run(['make', '-C', str(checkout), target,
                           'CCMORPH_CODESIGN_IDENTITY=test-identity'],
                          env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT)


def run_make_build(checkout, env):
    return run_make(checkout, env, 'build')


def test_make_shim_target_builds_the_core_in_a_fresh_checkout_issue_2342(tmp_path):
    """`make shim` is the build the landing gate and verify-eval run. A tracked
    `shim/` directory matched make's implicit rule and satisfied `make shim`
    without building anything (#2342): on a checkout whose shim/ directory is
    present, `make shim` must still build bin/ccmorph and its bundled driver."""
    checkout, env = shim_checkout(tmp_path, 'printf core > "$out"\n', 'exit 0\n')
    (checkout / 'shim').mkdir()  # tracked directory on origin/main; shadows an implicit target
    r = run_make(checkout, env, 'shim')
    assert r.returncode == 0, r.stdout + r.stderr
    assert (checkout / 'bin/ccmorph').read_text() == 'core'
    assert (checkout / 'libexec/ccmorph-driver-agy').read_text() == 'core'


def test_make_shim_then_verify_doctor_in_a_fresh_checkout_issue_2342(tmp_path):
    """The acceptance command in a fresh checkout: `make shim` then
    `verify-ccmorph --changed cli/doctor.go` exits 0 with doctor.json passed
    true (#2342). Without the shim target, make treats the tracked shim/
    directory as up to date, builds no binary, and the driver fails at 0.0 s."""
    go_body = ("printf '%s\\n' '#!/bin/sh' "
               "'printf \"work\\nclaude executable\\nendpoint\\n\"' > \"$out\"; "
               "chmod +x \"$out\"\n")
    checkout, env = shim_checkout(tmp_path, go_body, 'exit 0\n')
    (checkout / 'shim').mkdir()
    shutil.copytree(ROOT / '.agents/skills/verify-ccmorph',
                    checkout / '.agents/skills/verify-ccmorph')
    r = run_make(checkout, env, 'shim')
    assert r.returncode == 0, r.stdout + r.stderr
    evidence = tmp_path / 'evidence'
    p = subprocess.run(
        [sys.executable, str(checkout / '.agents/skills/verify-ccmorph/bin/verify-ccmorph'),
         '--changed', 'cli/doctor.go', '--evidence', str(evidence)],
        cwd=checkout, env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT)
    assert p.returncode == 0, p.stdout + p.stderr
    doc = json.loads((evidence / 'doctor.json').read_text())
    assert doc['passed'] is True, doc


def test_make_shim_publishes_the_core_only_after_signing_it(tmp_path):
    """The build used to write the binary and sign it in place, so a
    reader could take the file between the two steps (#714). `make build` signs
    a private copy and publishes it after, and leaves no build directory."""
    checkout, env = shim_checkout(
        tmp_path, 'printf core > "$out"\n',
        'if [ -e bin/ccmorph ]; then w=published; else w=unpublished; fi\n'
        'printf \'%s %s\\n\' "$(basename "$last")" "$w" > signed\n')
    r = run_make_build(checkout, env)
    assert r.returncode == 0, r.stdout + r.stderr
    assert (checkout / 'signed').read_text() == 'ccmorph unpublished\n'
    assert (checkout / 'bin/ccmorph').read_text() == 'core'
    assert sorted(p.name for p in (checkout / 'bin').iterdir()) == ['ccmorph']
    assert sorted(p.name for p in (checkout / 'libexec').iterdir()) == ['ccmorph-driver-agy']


def test_a_failed_make_shim_leaves_the_published_core_as_it_was(tmp_path):
    """A signing failure used to leave the new, unsigned binary published.
    The published binary stays the one that was there (#714)."""
    checkout, env = shim_checkout(tmp_path, 'printf partial > "$out"\n', 'exit 1\n')
    (checkout / 'bin/ccmorph').write_text('old')
    r = run_make_build(checkout, env)
    assert r.returncode != 0
    assert (checkout / 'bin/ccmorph').read_text() == 'old'
    assert sorted(p.name for p in (checkout / 'bin').iterdir()) == ['ccmorph']
    assert sorted(p.name for p in (checkout / 'libexec').iterdir()) == []


# The landing gate's runner refuses every new name inside the checkout; only
# the caller's ${TMPDIR} takes one (#840, rounds 5 to 8). The recipe reserves a
# staging name with `mkdir` alone, so an entry already at that name — a file, a
# FIFO, a symlink — is refused without ever being opened.
REFUSING_MKDIR = (
    '#!/bin/sh\n'
    'case "$2" in\n'
    '  bin/.build.*|bin/build.*|libexec/.build.*|libexec/build.*|.build.*|build.*)\n'
    '    echo "mkdir: $2: Operation not permitted" >&2; exit 1;;\n'
    'esac\n'
    'exec /bin/mkdir "$@"\n')

# A runner where every directory is refused: no staging name is available and
# the build must say so at once, without opening anything in ${TMPDIR}.
NO_MKDIR = '#!/bin/sh\necho "mkdir: $2: Operation not permitted" >&2\nexit 1\n'


def refusing_checkout(tmp_path, mkdir_stub=REFUSING_MKDIR, go_body='printf new-core > "$out"\n'):
    """A checkout that refuses the checkout's staging names, as the gate
    runner's sandbox does, with an empty operator ${TMPDIR} beside it."""
    checkout, env = shim_checkout(tmp_path, go_body, 'exit 0\n')
    (checkout / 'bin/ccmorph').write_text('old')
    (checkout / 'ccmorph').mkdir()  # the root file candidate cannot be made
    stubs = Path(env['PATH'].split(os.pathsep)[0])
    (stubs / 'mkdir').write_text(mkdir_stub)
    (stubs / 'mkdir').chmod(0o755)
    operator_tmp = tmp_path / 'operator-tmp'
    operator_tmp.mkdir()
    env['TMPDIR'] = str(operator_tmp)
    return checkout, env, operator_tmp


@pytest.mark.parametrize('build', ['published', 'failed'])
def test_make_shim_staged_under_tmpdir_removes_only_what_it_made_issue_840(tmp_path, build):
    """GH-840 gate: when the checkout refuses every new name the build stages
    a directory under the caller's ${TMPDIR}. Cleanup must remove what the
    build made there — its own staging directory — and never the caller's temp
    directory, which `rmdir "$(dirname "$stage")"` removed."""
    go_body = 'printf new-core > "$out"\n' if build == 'published' else 'exit 1\n'
    checkout, env, operator_tmp = refusing_checkout(tmp_path, go_body=go_body)
    r = run_make_build(checkout, env)
    core = (checkout / 'bin/ccmorph').read_text()
    if build == 'published':
        assert r.returncode == 0, r.stdout + r.stderr
        assert core == 'new-core'
    else:
        assert r.returncode != 0, r.stdout + r.stderr
        assert core == 'old'
    assert operator_tmp.is_dir(), r.stdout + r.stderr
    assert sorted(p.name for p in operator_tmp.iterdir()) == [], r.stdout + r.stderr


@pytest.mark.parametrize('occupied', ['file', 'fifo'])
def test_make_shim_refuses_an_occupied_staging_name_without_opening_it_issue_840(tmp_path, occupied):
    """GH-840 gate: a staging name is reserved with `mkdir` only, which refuses
    an entry already there without opening it. A fixed-name fallback opened
    $TMPDIR/ccmorph with a redirection, and a FIFO planted there (a shared
    temporary directory is not the build's) made `make build` wait forever for a
    reader — the REVIEW.md failure kind "a trust boundary crossed on a
    predictable path in a shared temporary directory". The build must fail
    promptly, leave the entry exactly as it was, and leave the binary alone."""
    checkout, env, operator_tmp = refusing_checkout(tmp_path, mkdir_stub=NO_MKDIR)
    theirs = operator_tmp / 'ccmorph'
    if occupied == 'file':
        theirs.write_text('theirs')
    else:
        os.mkfifo(theirs)
    r = subprocess.run(['make', '-C', str(checkout), 'build', 'CCMORPH_CODESIGN_IDENTITY=test-identity'],
                       env=env, capture_output=True, text=True,
                       timeout=HANG_TIMEOUT)  # the suite's bound: an opened FIFO never returns
    assert r.returncode != 0, r.stdout + r.stderr
    assert 'no staging name' in r.stderr, r.stderr
    assert (theirs.is_fifo() if occupied == 'fifo' else theirs.read_text() == 'theirs')
    assert (checkout / 'bin/ccmorph').read_text() == 'old'


def test_copied_lib_copies_source_not_the_checkouts_incidental_contents_issue_220(tmp_path, monkeypatch):
    """`copied_lib` copies the repository's own source, never the checkout's
    incidental contents: local tooling leaves data git ignores in the root — on
    this machine codegraph's `.codegraph/` — and its Unix socket cannot be
    copied at all, which failed every test that used the scaffold (#220)."""
    planted = ROOT / '.copied-lib-regression-220'
    shutil.rmtree(planted, ignore_errors=True)
    planted.mkdir()
    (planted / 'tool.db').write_text('untracked tool data, not source')
    # Bind the relative name from inside the planted dir: the absolute one is
    # len(ROOT)+39 bytes and macOS refuses an AF_UNIX path of 104 or more, so a
    # checkout root longer than 64 bytes failed the gate on this bind itself,
    # not on the regression (#715). Eleven bytes answers the limit on every
    # checkout, and the socket still lands inside the checkout, where the
    # copy must not reach it.
    monkeypatch.chdir(planted)
    sock = None
    try:
        try:
            sock = socket.socket(socket.AF_UNIX)
            sock.bind('daemon.sock')
        except PermissionError:
            # A sandboxed runner refuses the socket itself or its bind — the same
            # refusal that skips temp_hygiene's witnesses there; the landing gate
            # runs outside any sandbox.
            pytest.skip("this runner refuses unix sockets; the landing gate "
                        "runs this test outside any sandbox")
        lib = copied_lib(tmp_path)
    finally:
        if sock is not None:
            sock.close()
        shutil.rmtree(planted, ignore_errors=True)
    assert (lib.parent / 'libexec').is_dir()  # the runtime is copied
    assert not (lib.parent / planted.name).exists()  # the planted tool data is not
    # The filing machine's case: a live .codegraph database in the root. Absent
    # elsewhere, where this holds vacuously.
    assert not (lib.parent / '.codegraph').exists()
