#!/usr/bin/env python3
"""Issue #1118 — /ccmorph:profile and bare /ccmorph:hop must answer locally.

A real-Claude Code TUI check, not auto-run by pytest (the file is *_smoke.py).
It runs the built branch's `bin/ccmorph run work2` against a fresh scratch
home and a loopback fixture that counts every inference POST, and it asks
what the issue asked: does the informational slash command reach the model?

Ground truth is the fixture's counter and the TUI's own frames: for each
informational submission the answer must appear as the hook's block reason
(the native "blocked by hook" label), the inference counter must not move,
the fixture's distinctive fake reply must never render, no relay may be
queued, and the session that started must still be the one answering. One
final ordinary prompt proves the counter can move at all — it must rise and
the fake reply must render for it.

The behaviour is pinned to Claude Code 2.1.332, the version the fix was
proven against; other versions are reported, not assumed.

Run:  python3 tests/native_slash_commands_smoke.py --claude /path/to/claude
"""
import argparse
import fcntl
import json
import os
import pty
import re
import select
import signal
import struct
import subprocess
import sys
import tempfile
import termios
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
VERSION = '2.1.332'
FAKE = 'FAKE-GATEWAY-REPLY-7c1e'  # what the fixture says the model "answered"
BLOCK = 'UserPromptSubmitoperationblockedbyhook:'  # 2.1.332's block label, compact
ANSI = re.compile(r'\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07]*(?:\x07)|\x1b[78]')

PROFILE_CMD, HOP_CMD = '/ccmorph:profile', '/ccmorph:hop'
PROFILE_MENU = 'Showwhichccmorphprofilethisconversationrunson'  # commands/profile.md
HOP_MENU = 'Movethisconversationtoanotherccmorphprofile'  # commands/hop.md


def sse(events):
    return ''.join(f'event:{e}\ndata:{json.dumps(d)}\n\n' for e, d in events).encode()


def stream_body(model):
    return sse([
        ('message_start', {'type': 'message_start', 'message': {
            'id': 'msg_fixture', 'type': 'message', 'role': 'assistant', 'model': model,
            'content': [], 'stop_reason': None, 'stop_sequence': None,
            'usage': {'input_tokens': 10, 'output_tokens': 0}}}),
        ('content_block_start', {'type': 'content_block_start', 'index': 0,
                                 'content_block': {'type': 'text', 'text': ''}}),
        ('content_block_delta', {'type': 'content_block_delta', 'index': 0,
                                 'delta': {'type': 'text_delta', 'text': FAKE}}),
        ('content_block_stop', {'type': 'content_block_stop', 'index': 0}),
        ('message_delta', {'type': 'message_delta',
                           'delta': {'stop_reason': 'end_turn', 'stop_sequence': None},
                           'usage': {'input_tokens': 10, 'output_tokens': 5}}),
        ('message_stop', {'type': 'message_stop'})])


def json_body(model):
    return json.dumps({
        'id': 'msg_fixture', 'type': 'message', 'role': 'assistant', 'model': model,
        'content': [{'type': 'text', 'text': FAKE}], 'stop_reason': 'end_turn',
        'stop_sequence': None, 'usage': {'input_tokens': 10, 'output_tokens': 5}}).encode()


LISTING = json.dumps({'data': [{
    'type': 'model', 'id': 'claude-sonnet-5', 'display_name': 'Claude Sonnet 5',
    'created_at': '2025-01-01T00:00:00Z'}], 'has_more': False}).encode()


class Fixture(BaseHTTPRequestHandler):
    """The issue's local test endpoint: every /v1/messages answers FAKE."""

    protocol_version = 'HTTP/1.1'
    records = []  # one entry per POST: the request path, including its query string

    def log_message(self, format, *args):  # noqa: A002 - stdlib signature
        pass

    @staticmethod
    def inferences():
        return len([r for r in Fixture.records
                    if r.startswith('/v1/messages') and not r.startswith('/v1/messages/count_tokens')])

    def do_GET(self):
        payload, ctype = ((LISTING, 'application/json') if self.path.startswith('/v1/models')
                          else (b'{"data":[]}', 'application/json'))
        self._reply(200, payload, ctype)

    def do_POST(self):
        raw = self.rfile.read(int(self.headers.get('content-length') or 0))
        Fixture.records.append(self.path)
        if self.path.startswith('/v1/messages/count_tokens'):
            self._reply(200, json.dumps({'input_tokens': 123}).encode(), 'application/json')
            return
        if self.path.startswith('/v1/messages'):
            model, streaming = 'claude-sonnet-5', True
            try:
                body = json.loads(raw)
                model = body.get('model', model)
                streaming = bool(body.get('stream', True))
            except ValueError:
                pass
            if streaming:
                self._reply(200, stream_body(model), 'text/event-stream')
            else:
                self._reply(200, json_body(model), 'application/json')
            return
        self._reply(404, b'{}', 'application/json')

    def _reply(self, code, payload, ctype):
        self.send_response(code)
        self.send_header('content-type', ctype)
        self.send_header('content-length', str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)


def scrub_env(home, extra_path, tmpdir):
    env = {k: v for k, v in os.environ.items()
           if not (k.startswith(('CLAUDE', 'ANTHROPIC', 'CCMORPH', '_CCMORPH'))
                   or k.lower().endswith('_proxy') or k in ('no_proxy', 'NO_PROXY'))}
    env.update(HOME=str(home), ZDOTDIR=str(home), XDG_CONFIG_HOME=str(home / '.config'),
               CCMORPH_LIB_DIR=str(ROOT / 'lib'), TERM='xterm-256color', TMPDIR=str(tmpdir),
               CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC='1',
               no_proxy='*', NO_PROXY='*', PATH=f'{extra_path}{os.pathsep}{env["PATH"]}')
    return env


def make_state(state, port, names, default):
    """Profiles like the issue made: API keys on one always-FAKE loopback endpoint.

    The context_window pin is the smoke's only concession to speed: an unsized
    listing buys the launch a bounded sizing probe, and this check is about
    where an answer comes from, not about window discovery.
    """
    state.mkdir(parents=True)
    for name in names:
        (state / f'{name}.conf').write_text(
            'type=apikey\n'
            'api_key=fixture-key-not-a-secret\n\n\n\n'
            f'base_url=http://127.0.0.1:{port}\n'
            'model=claude-sonnet-5\n'
            'context_window.claude-sonnet-5=200000\n', encoding='utf-8')
    (state / 'active').write_text(default + '\n', encoding='utf-8')
    return state


def seed_profile_home(profile_dir, workspace):
    """Onboarding setup copied from native_session_defaults_smoke.py."""
    profile_dir.mkdir(parents=True, exist_ok=True)
    (profile_dir / '.claude.json').write_text(json.dumps({
        'hasCompletedOnboarding': True, 'theme': 'dark',
        'projects': {str(workspace): {'hasTrustDialogAccepted': True,
                                      'hasCompletedProjectOnboarding': True}}}), encoding='utf-8')


class Session:
    """`ccmorph run work2` on a private PTY, with fixture trust/key dialogs."""

    def __init__(self, cli, run_name, home, workspace, env):
        master, slave = pty.openpty()
        fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack('HHHH', 50, 160, 0, 0))
        self.proc = subprocess.Popen([str(cli), 'run', run_name], cwd=str(workspace), env=env,
                                     stdin=slave, stdout=slave, stderr=slave,
                                     start_new_session=True)
        os.close(slave)
        self.master = master
        self.buf = b''
        self.trusted = self.keyed = False

    def pump(self, limit=0.2):
        if select.select([self.master], [], [], limit)[0]:
            try:
                self.buf += os.read(self.master, 65536)
            except OSError:
                pass

    @property
    def text(self):
        return ANSI.sub('', self.buf.decode(errors='replace'))

    @property
    def compact(self):
        return ''.join(self.text.split())

    def wait(self, pred, why, timeout):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            self.pump()
            if self.proc.poll() is not None:
                raise AssertionError(f'ccmorph run exited while waiting for {why}: {self.text[-3000:]}')
            compact = self.compact
            if not self.trusted and 'Yes,Itrustthisfolder' in compact:
                # This test created the empty workspace itself.
                os.write(self.master, b'\x1b[B\r')
                self.trusted = True
            elif not self.keyed and 'DoyouwanttousethisAPIkey?' in compact:
                os.write(self.master, b'\x1b[A\r')
                self.keyed = True
            if pred(compact):
                return compact
        raise AssertionError(f'timed out waiting for {why}: {self.text[-3000:]}')

    def wait_ready(self):
        def ready(compact):
            return 'profile:work2' in compact and 'claudecodev2.1' in compact.lower()
        self.wait(ready, 'the TUI status line naming profile work2', 240)
        # Frames settle only after the start-up animation ends and the plugin
        # path is loaded; late frames must not land in a later capture.
        self.wait_quiet(3.0)

    def wait_quiet(self, seconds):
        deadline, quiet_since = time.monotonic() + 90, None
        while time.monotonic() < deadline:
            mark = len(self.buf)
            self.pump(seconds / 4)
            if len(self.buf) == mark:
                if quiet_since is None:
                    quiet_since = time.monotonic()
                if time.monotonic() - quiet_since >= seconds:
                    return
            else:
                quiet_since = None
        raise AssertionError(f'frames never settled: {self.text[-3000:]}')

    def submit(self, command, menu, timeout=60):
        """Send one literal line; wait for its autocomplete, then Enter, then idle.

        Returns (capture_compact_since_submit, inference_count_before_submit).
        """
        count_before = Fixture.inferences()
        mark = len(self.buf)
        os.write(self.master, command.encode())
        if menu:
            # Plugin command discovery: the autocomplete description must show
            # for the exact command before Enter, or the skill never loaded.
            self.wait(lambda c: menu in c, f'autocomplete description for {command!r}', 25)
        os.write(self.master, b'\r')
        self.pump(0.5)  # let the first frame after Enter land before judging quiet
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if self.proc.poll() is not None:
                raise AssertionError(
                    f'ccmorph run exited during {command!r}: {self.text[-3000:]}')
            self.wait_quiet(2.5)
            capture = ''.join(ANSI.sub('', self.buf[mark:].decode(errors='replace')).split())
            if capture:
                return capture, count_before
        raise AssertionError(f'submission {command!r} never settled: {self.text[-3000:]}')

    def close(self):
        try:
            os.killpg(os.getpgid(self.proc.pid), signal.SIGTERM)
        except (ProcessLookupError, PermissionError):
            self.proc.kill()
        try:
            self.proc.wait(timeout=15)
        except subprocess.TimeoutExpired:
            try:
                os.killpg(os.getpgid(self.proc.pid), signal.SIGKILL)
            except (ProcessLookupError, PermissionError):
                self.proc.kill()
            self.proc.wait()
        os.close(self.master)


def open_session(name, home, state, claude, fixture_port, scratch):
    workspace = home / 'workspace'
    workspace.mkdir(parents=True)
    bindir = home / 'bin'
    bindir.mkdir(parents=True)
    (bindir / 'claude').symlink_to(claude)
    seed_profile_home(state / 'profiles' / name, workspace)
    env = scrub_env(home, bindir, scratch)
    env['CCMORPH_STATE_DIR'] = str(state)
    session = Session(ROOT / 'bin/ccmorph', name, home, workspace, env)
    session.wait_ready()
    return session


def check_informational(session, state, command, menu, answer_compact):
    capture, before = session.submit(command, menu)
    problems = []
    if BLOCK not in capture:
        problems.append('the answer did not arrive as the hook block reason')
    if answer_compact not in capture:
        problems.append(f'the local answer {answer_compact!r} was not displayed')
    if FAKE in capture:
        problems.append('the fixture fake reply rendered (a model turn answered)')
    after = Fixture.inferences()
    if after != before:
        problems.append(f'inference requests moved {before} -> {after}')
    if list(state.glob('.reswitch.*')):
        problems.append('a relay file appeared (a switch was queued)')
    if session.proc.poll() is not None:
        problems.append('the session that started is not the one that answered')
    if problems:
        raise AssertionError(f'{command!r}: ' + '; '.join(problems) + f'\ncapture tail: {capture[-1500:]}')
    print(f'  PASS {command!r}: local answer, zero inference, same session')


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument('--claude', required=True, help='the Claude Code binary to drive')
    args = ap.parse_args()
    native = Path(args.claude).resolve()
    if not native.exists():
        print(f'LIMIT: no claude binary at {native} — cannot run.')
        return 1
    version = subprocess.run([str(native), '--version'], capture_output=True, text=True,
                             timeout=30).stdout.strip()
    if VERSION not in version:
        print(f'LIMIT: {native} reports {version!r}; this smoke pins {VERSION}, '
              'the version the hook block was proven on. Not claiming other versions.')
        return 1
    print(f'native slash-commands smoke against {version} ({native})')

    srv = ThreadingHTTPServer(('127.0.0.1', 0), Fixture)
    srv.daemon_threads = True
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    port = srv.server_address[1]
    rc = 0
    top = Path(tempfile.mkdtemp(prefix='ccmorph-slash-smoke-'))
    try:
        # Case 1: two API-key profiles, work is the default, the session runs on
        # work2. The informational commands must answer without touching the
        # endpoint; a final ordinary prompt must still reach it.
        Fixture.records.clear()
        home = top / 'multi'
        (home / '.config').mkdir(parents=True)
        state = make_state(home / 'state', port, ['work', 'work2'], 'work')
        (home / 'scratch').mkdir()
        session = open_session('work2', home, state, native, port, home / 'scratch')
        print(f'  launch reached the idle TUI with {Fixture.inferences()} inference requests')
        try:
            check_informational(session, state, PROFILE_CMD, PROFILE_MENU, 'blockedbyhook:work2')
            # Whitespace variants: sent as literal input; the trailing space can
            # keep the autocomplete menu away, so no menu wait there.
            check_informational(session, state, PROFILE_CMD + '  ', None,
                                'blockedbyhook:work2')
            check_informational(session, state, HOP_CMD, HOP_MENU,
                                'blockedbyhook:Nameaprofiletohopto(nowonwork2):work')
            check_informational(session, state, HOP_CMD + '  ', None,
                                'blockedbyhook:Nameaprofiletohopto(nowonwork2):work')
            capture, before = session.submit('reply with the single word: ok', None)
            if FAKE not in capture:
                raise AssertionError('the ordinary prompt never rendered the fixture reply; '
                                     'zero counts would be meaningless')
            if Fixture.inferences() <= before:
                raise AssertionError('the ordinary prompt did not reach the endpoint')
            print('  PASS ordinary prompt: the fixture saw the turn, so the zero counts above are real')
        finally:
            session.close()

        # Case 2: work2 is the only profile. Bare hop must answer with the
        # existing add-another hint, still with zero inference.
        Fixture.records.clear()
        home = top / 'single'
        (home / '.config').mkdir(parents=True)
        state = make_state(home / 'state', port, ['work2'], 'work2')
        (home / 'scratch').mkdir()
        session = open_session('work2', home, state, native, port, home / 'scratch')
        try:
            check_informational(session, state, HOP_CMD, HOP_MENU,
                                'work2istheonlyprofile—addanotherwith:ccmorphadd<name>')
        finally:
            session.close()
    except AssertionError as failure:
        print(f'ASSERTION FAIL: {failure}')
        rc = 1
    finally:
        srv.shutdown()
        srv.server_close()
    if rc == 0:
        print(f'PASS #1118: /ccmorph:profile and bare /ccmorph:hop answered locally '
              f'with zero inference requests in {version}')
    return rc


if __name__ == '__main__':
    sys.exit(main())
