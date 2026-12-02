"""#1190: a routed subagent's long tool loop through the launcher's agent proxy.

A pick on another profile (a non-`sonnet` word) joins the picked profile's own
route; the session's conversation then ends on a model turn on every tool round,
and on the last round Claude Code adds an assistant text prefill. The incident
(ux-walk, 2026-12-03) was the routed endpoint answering that final request with
a 400 "requests ending with a model turn": the launcher proxy forwarded the
assistant-tailed body unchanged, and the walk lost all five parallel walkers.

This box launches a real `ccmorph run` on an apikey profile whose base is a
strict loopback double, seeds the classification caches the way
tests/adapter_test.py seeds them (one Anthropic-native non-recycling row per
base, so the real adapter takes its native shim path with no translator and no
network), leaves one pending pick through CCMORPH_AGENT_PROXY the way the
router's hook leaves one, and runs a 21-request tool loop through the proxy:
20 tool call/result pairs and a final request whose history ends on an
assistant text prefill. The fake 400s any request ending on an assistant
message, so the loop can only finish when the launcher repairs the prefill
before sending. The second case refuses the (already repaired) final request
with an unrelated 400 and checks the launcher log names the responding hop,
the picked profile and the outbound shape — without the conversation, the
keys or the upstream's words reaching it.
"""
import hashlib
import json
import os
import stat
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parent))
from behaviour_coverage_test import Box  # noqa: E402

# Allow for two real adapter bring-ups (a fork+exec and readiness poll each)
# and 21 sequential requests through the proxy, shim and fake.
pytestmark = pytest.mark.timeout(300)

SESSION_MODEL = 'session-fixture'
PICK_MODEL = 'deepseek-v4.1-flash'
SESSION_KEY = 'sk-session-9f2c41e0'
PICK_KEY = 'sk-picked-77ab13c4'
PROMPT = 'walk every screen and name what each one shows CANARY-PROMPT-51d'
PREFILL = 'Three screens walked; here is the running summary so far:'
CONTINUATION = 'Continue from the preceding assistant message.'
TOOL_CANARY = 'CANARY-TOOLPAYLOAD-88c'
UPSTREAM_CANARY = 'CANARY-UPSTREAMBODY-13e'
TOOL_ROUNDS = 20
AGENT = 'walker-1'
SESSION = 's1'


def cache_blob(base, model):
    """The seeded classification cache tests/adapter_test.py:seeded_cache writes:
    one row, Anthropic-native and non-recycling, so serve() takes the native
    fast path (frontDirectly) with no translator."""
    return json.dumps({'endpoint': base, 'anthropic_path': '/v1/messages', 'thinking_probe': 2,
                       'refusal_verdicts': 1,
                       'rows': [{'model': model, 'dialect': 'anthropic', 'note': '', 'status': 200,
                                 'cap': None, 'nothink': False, 'id_recycle': False}]})


def listing(model):
    return json.dumps({'data': [{'type': 'model', 'id': model, 'display_name': model,
                                 'created_at': '2026-01-01T00:00:00Z'}]})


class Backend:
    """One threaded loopback server for both bases: /home is the session's own
    gateway (a loop request there is a failure), /pick answers the routed loop.

    Strict the way the incident's backend was: a request whose messages end on
    an assistant turn gets the issue's 400; the tool loop gets one tool_use per
    request; the request holding all TOOL_ROUNDS results (plus the prefill,
    repaired or not) gets the final message_stop — unless refuse_final, which
    stands for an unrelated upstream refusal on the now user-ending request.
    """

    def __init__(self, refuse_final=False):
        self.refuse_final = refuse_final
        self.lock = threading.Lock()
        self.pick_requests = []   # one dict per loop POST that reached the pick
        self.home_requests = []   # loop-shaped POSTs that reached the session origin
        self.probes = []          # /v1/models reads and bodiless readiness asks
        outer = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = 'HTTP/1.1'

            def log_message(self, *args):
                pass

            def _send(self, status, body, ctype='application/json'):
                self.send_response(status)
                self.send_header('content-type', ctype)
                self.send_header('content-length', str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def do_GET(self):
                for base, model in (('home', SESSION_MODEL), ('pick', PICK_MODEL)):
                    if self.path == f'/{base}/v1/models':
                        outer._note_probe(('GET', self.path))
                        self._send(200, listing(model).encode())
                        return
                self._send(404, b'{"error":"no path"}')

            def do_HEAD(self):
                self.send_response(200)
                self.send_header('content-length', '0')
                self.end_headers()

            def do_POST(self):
                raw = self.rfile.read(int(self.headers.get('content-length', 0) or 0))
                if not raw:  # a bodiless readiness ask: never loop traffic
                    outer._note_probe(('POST', self.path))
                    self._send(200, b'{}')
                    return
                if self.path == '/home/v1/messages':
                    with outer.lock:
                        outer.home_requests.append({'body': raw})
                    self._send(500, b'{"error":"a routed request reached the session origin"}')
                    return
                if self.path == '/pick/v1/messages':
                    self._loop(raw)
                    return
                self._send(404, b'{"error":"no path"}')

            def _loop(self, raw):
                try:
                    body = json.loads(raw)
                except ValueError:
                    self._send(400, b'{"error":"not JSON"}')
                    return
                msgs = body.get('messages') or []
                tail_role = msgs[-1].get('role') if msgs and isinstance(msgs[-1], dict) else None
                rec = {'api_key': self.headers.get('x-api-key'),
                       'authorization': self.headers.get('authorization'),
                       'model': body.get('model'), 'tail': tail_role, 'body': body}
                if tail_role == 'assistant':
                    # The incident's refusal, word for word.
                    rec['status'] = 400
                    outer._record(rec)
                    self._send(400, json.dumps({'type': 'error', 'error': {
                        'type': 'invalid_request_error',
                        'message': 'requests ending with a model turn'}}).encode())
                    return
                results = sum(1 for m in msgs if isinstance(m, dict) and _tool_results(m))
                if results >= TOOL_ROUNDS:
                    rec['status'] = 400 if outer.refuse_final else 200
                    outer._record(rec)
                    if outer.refuse_final:
                        self._send(400, json.dumps({'type': 'error', 'error': {
                            'type': 'api_error', 'message': f'content filter: {UPSTREAM_CANARY}'}}).encode())
                    else:
                        self._send(200, _sse_final().encode(), 'text/event-stream')
                    return
                rec['status'] = 200
                outer._record(rec)
                self._send(200, _sse_tool(results + 1).encode(), 'text/event-stream')

        self.httpd = ThreadingHTTPServer(('127.0.0.1', 0), Handler)
        self.port = self.httpd.server_address[1]
        self.thread = threading.Thread(target=self.httpd.serve_forever, daemon=True)
        self.thread.start()

    def _record(self, rec):
        with self.lock:
            self.pick_requests.append(rec)

    def _note_probe(self, what):
        with self.lock:
            self.probes.append(what)

    def stop(self):
        self.httpd.shutdown()
        self.httpd.server_close()
        self.thread.join(timeout=10)


def _tool_results(msg):
    out = []
    if isinstance(msg.get('content'), list):
        for b in msg['content']:
            if isinstance(b, dict) and b.get('type') == 'tool_result':
                out.append(b)
    return out


def _sse(*events):
    return ''.join(f'event: {name}\ndata: {json.dumps(data)}\n\n' for name, data in events)


def _sse_tool(n):
    block = {'type': 'tool_use', 'id': f'toolu_{n:04d}', 'name': 'Bash',
             'input': {'command': f'echo step {n} {TOOL_CANARY}-{n}'}}
    return _sse(
        ('message_start', {'type': 'message_start', 'message': {'id': f'msg_{n:04d}', 'role': 'assistant', 'content': []}}),
        ('content_block_start', {'type': 'content_block_start', 'index': 0, 'content_block': {'type': 'thinking', 'thinking': f'considering step {n}', 'signature': f'sig-{n:04d}'}}),
        ('content_block_stop', {'type': 'content_block_stop', 'index': 0}),
        ('content_block_start', {'type': 'content_block_start', 'index': 1, 'content_block': block}),
        ('content_block_delta', {'type': 'content_block_delta', 'index': 1, 'delta': {'type': 'input_json_delta', 'partial_json': ''}}),
        ('content_block_stop', {'type': 'content_block_stop', 'index': 1}),
        ('message_delta', {'type': 'message_delta', 'delta': {'stop_reason': 'tool_use'}}),
        ('message_stop', {'type': 'message_stop'}))


def _sse_final():
    return _sse(
        ('message_start', {'type': 'message_start', 'message': {'id': 'msg_final', 'role': 'assistant', 'content': []}}),
        ('content_block_start', {'type': 'content_block_start', 'index': 0, 'content_block': {'type': 'text', 'text': 'walk complete'}}),
        ('content_block_stop', {'type': 'content_block_stop', 'index': 0}),
        ('message_delta', {'type': 'message_delta', 'delta': {'stop_reason': 'end_turn'}}),
        ('message_stop', {'type': 'message_stop'}))


# The stub Claude Code: one session, one bound pick, one growing tool history.
# Written by the test so its interpreter is the test's own absolute one; the
# kernel hands a shebang's arguments as one word, so the path carries no flags.
STUB = '''#!PYTHON_INTERPRETER
import hashlib, json, os, sys, urllib.error, urllib.request

if len(sys.argv) > 1 and sys.argv[1] == '--help':
    sys.exit(0)  # discovery: not a launch, not a session, not counted

BASE = os.environ['ANTHROPIC_BASE_URL']
PICKS = os.environ['CCMORPH_AGENT_PROXY']
KEY = os.environ.get('ANTHROPIC_API_KEY', '')
PROMPT = PROMPT_TEXT
PREFILL = PREFILL_TEXT
TOOL_ROUNDS = TOOL_ROUNDS_N
PICK_MODEL = PICK_MODEL_TEXT
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
log = open(os.path.join(os.environ['HOME'], 'stub.log'), 'a', buffering=1)


def note(**fields):
    log.write(json.dumps(fields) + chr(10))


note(kind='session', agent=AGENT_ID, session=SESSION_ID)

# The pick the router's hook left for this agent's prompt, in this session's folder.
folder = os.path.join(PICKS, 'pending', SESSION_ID)
os.makedirs(folder, exist_ok=True)
name = hashlib.sha256(PROMPT.strip().encode()).hexdigest() + '.json'
with open(os.path.join(folder, name), 'w') as f:
    json.dump({'word': 'pick', 'model': PICK_MODEL}, f)

messages = [{'role': 'user', 'content': [{'type': 'text', 'text': PROMPT}]}]
seen_ids = []
for i in range(1, TOOL_ROUNDS + 2):
    history = list(messages)
    if i == TOOL_ROUNDS + 1:
        # The prefill: Claude Code continues an assistant answer it began itself.
        history.append({'role': 'assistant', 'content': PREFILL})
    body = json.dumps({
        'model': 'session-fixture',
        'system': [{'type': 'text', 'text': 'You are a screen walker.'}],
        'tools': [{'name': 'Bash', 'input_schema': {'type': 'object', 'properties': {'command': {'type': 'string'}}}}],
        'messages': history,
        'max_tokens': 512,
        'stream': True,
    }).encode()
    req = urllib.request.Request(BASE + '/v1/messages', data=body, method='POST', headers={
        'content-type': 'application/json',
        'accept': 'text/event-stream',
        'anthropic-version': '2023-06-01',
        'x-api-key': KEY,
        'authorization': 'Bearer ' + KEY,
        'x-claude-code-agent-id': AGENT_ID,
        'x-claude-code-session-id': SESSION_ID,
    })
    try:
        with opener.open(req, timeout=60) as resp:
            raw = resp.read()
            status = resp.status
    except urllib.error.HTTPError as e:
        note(kind='request', n=i, status=e.code, detail=e.read().decode(errors='replace')[:400])
        note(kind='exited', ok=False)
        sys.exit(3)
    tool, done = None, False
    for chunk in raw.decode(errors='replace').split(chr(10) + chr(10)):
        for line in chunk.splitlines():
            if not line.startswith('data: '):
                continue
            ev = json.loads(line[6:])
            if ev.get('type') == 'content_block_start' and ev['content_block'].get('type') == 'tool_use':
                tool = ev['content_block']
            elif ev.get('type') == 'message_stop':
                done = True
    note(kind='request', n=i, status=status, tool=bool(tool), done=done)
    if not done:
        note(kind='exited', ok=False)
        sys.exit(4)
    if tool is None:
        note(kind='exited', ok=True)
        sys.exit(0)
    seen_ids.append(tool['id'])
    messages.append({'role': 'assistant', 'content': [
        {'type': 'thinking', 'thinking': 'considering step %d' % len(seen_ids), 'signature': 'sig-%04d' % len(seen_ids)},
        {'type': 'tool_use', 'id': tool['id'], 'name': tool['name'], 'input': tool['input']}]})
    messages.append({'role': 'user', 'content': [
        {'type': 'tool_result', 'tool_use_id': tool['id'], 'content': 'output of step %d' % len(seen_ids)}]})
note(kind='exited', ok=False)
sys.exit(5)
'''


class Routed:
    """One box: fake backend, two seeded apikey profiles, the router on, a stub
    Claude that walks the tool loop through the launcher's agent proxy."""

    def __init__(self, tmp_path, refuse_final=False):
        self.backend = Backend(refuse_final=refuse_final)
        base = f'http://127.0.0.1:{self.backend.port}'
        self.home_base, self.pick_base = base + '/home', base + '/pick'
        self.box = Box(tmp_path)
        # The launcher log follows TMPDIR; keep it inside the box so the test
        # reads the box's own log and nothing the host left there.
        tmp = self.box.home / 'tmp'
        tmp.mkdir()
        self.box.env['TMPDIR'] = str(tmp)
        # Box points the host's proxy env at a port nothing owns; the launch
        # reads its route's listing through curl, and curl needs the exemption
        # to keep the box's own fake reachable. Pinned by name, not dropped:
        # every other host stays behind the dead proxy.
        self.box.env['NO_PROXY'] = '127.0.0.1'
        self.box.env['no_proxy'] = '127.0.0.1'
        self.log = tmp / f'ccmorph-{os.getuid()}.log'
        self.box.conf('home', f'type=apikey\nbase_url={self.home_base}\napi_key={SESSION_KEY}\n'
                              f'model={SESSION_MODEL}\ncontext_window.{SESSION_MODEL}=200000\n')
        self.box.conf('pick', f'type=apikey\nbase_url={self.pick_base}\napi_key={PICK_KEY}\n'
                              f'model={PICK_MODEL}\ncontext_window.{PICK_MODEL}=200000\n')
        for base_url, model in ((self.home_base, SESSION_MODEL), (self.pick_base, PICK_MODEL)):
            cache = (self.box.state / 'profiles' / '.adapter-cache' /
                     (hashlib.sha256(base_url.encode()).hexdigest()[:16] + '.json'))
            cache.parent.mkdir(parents=True, exist_ok=True)
            cache.write_text(cache_blob(base_url, model))
        (self.box.state / 'router.json').write_text('{"enabled": true}')
        stub = self.box.home / 'bin' / 'claude'
        stub.write_text(STUB
                        .replace('PYTHON_INTERPRETER', sys.executable)
                        .replace('PROMPT_TEXT', json.dumps(PROMPT))
                        .replace('PREFILL_TEXT', json.dumps(PREFILL))
                        .replace('PICK_MODEL_TEXT', json.dumps(PICK_MODEL))
                        .replace('AGENT_ID', json.dumps(AGENT))
                        .replace('SESSION_ID', json.dumps(SESSION))
                        .replace('TOOL_ROUNDS_N', str(TOOL_ROUNDS)))
        stub.chmod(stub.stat().st_mode | stat.S_IXUSR)
        self.result = None

    def run(self):
        self.result = self.box.run('run', 'home', '--model', SESSION_MODEL)
        return self.result

    def stub_lines(self):
        log = self.box.home / 'stub.log'
        if not log.exists():
            return []
        return [json.loads(line) for line in log.read_text().splitlines()]

    def launcher_log(self):
        return self.log.read_text() if self.log.exists() else ''

    def close(self):
        self.backend.stop()


@pytest.fixture
def routed(tmp_path):
    r = Routed(tmp_path)
    yield r
    r.close()


@pytest.fixture
def routed_refused(tmp_path):
    r = Routed(tmp_path, refuse_final=True)
    yield r
    r.close()


def test_a_routed_subagent_tool_loop_ends_on_a_model_turn_and_survives_it(routed):
    out = routed.run()
    lines = routed.stub_lines()
    b = routed.backend
    context = (f'rc={out.returncode}\nstdout={out.stdout}\nstderr={out.stderr}\n'
               f'stub={lines}\nlog={routed.launcher_log()}\n'
               f'pick_requests={[(r_["tail"], r_["status"]) for r_ in b.pick_requests]}\n'
               f'home_requests={len(b.home_requests)}')

    assert out.returncode == 0, context
    # One stub session; it ended by reading the final message_stop.
    assert [x['kind'] for x in lines].count('session') == 1, context
    assert lines[-1] == {'kind': 'exited', 'ok': True}, context

    # Twenty tool rounds plus the prefilled final request; nothing loop-shaped
    # reached the session's own origin, and none of it retried or fell back.
    assert len(b.pick_requests) == TOOL_ROUNDS + 1, context
    assert b.home_requests == [], context
    for req in b.pick_requests:
        assert req['api_key'] == PICK_KEY, context
        assert req['authorization'] == 'Bearer ' + PICK_KEY, context
        assert req['model'] == PICK_MODEL, context
        assert SESSION_KEY not in json.dumps({k: v for k, v in req.items() if k != 'body'}), context

    # The final body reached the backend repaired, not rewritten: every
    # thinking, tool_use and tool_result turn intact, the assistant prefill
    # second-to-last, the launcher's appended continuation the only new turn.
    final = b.pick_requests[-1]['body']
    msgs = final['messages']
    assert msgs[-1] == {'role': 'user', 'content': CONTINUATION}, context
    assert msgs[-2] == {'role': 'assistant', 'content': PREFILL}, context
    assert len(msgs) == 1 + 2 * TOOL_ROUNDS + 2, context
    assert msgs[0]['content'][0]['text'] == PROMPT, context
    thinking = [b_ for m in msgs for b_ in (m.get('content') or [])
                if isinstance(m.get('content'), list) and b_.get('type') == 'thinking']
    assert len(thinking) == TOOL_ROUNDS, context
    assert all(t['signature'] for t in thinking), context
    used = [b_['id'] for m in msgs for b_ in (m.get('content') or [])
            if isinstance(m.get('content'), list) and b_.get('type') == 'tool_use']
    answered = [b_['tool_use_id'] for m in msgs for b_ in _tool_results(m)]
    assert len(used) == len(set(used)) == len(answered) == TOOL_ROUNDS, context
    assert used == answered, context
    assert final['tools'][0]['name'] == 'Bash', context


def test_a_routed_refusal_names_the_hop_the_profile_and_the_shape_it_sent(routed_refused):
    out = routed_refused.run()
    lines = routed_refused.stub_lines()
    b = routed_refused.backend
    context = (f'rc={out.returncode}\nstdout={out.stdout}\nstderr={out.stderr}\n'
               f'stub={lines}\nlog={routed_refused.launcher_log()}')

    # The refusal reaches the caller as it stands: the caller's one request
    # gets the upstream's 400 and body. The only second visit at the backend is
    # the stock shim's default thinking-strip resend after a 400 (quirks): the
    # caller still sees one exchange, and the repair is not undone.
    assert out.returncode != 0, context
    errors = [x for x in lines if x['kind'] == 'request' and x['status'] == 400]
    assert len(errors) == 1, context
    assert UPSTREAM_CANARY in errors[-1]['detail'], context
    kinds = [(r_['tail'], r_['status']) for r_ in b.pick_requests]
    assert kinds[:TOOL_ROUNDS] == [('user', 200)] * TOOL_ROUNDS, context
    assert kinds[TOOL_ROUNDS:] == [('user', 400), ('user', 400)], context
    assert b.home_requests == [], context
    assert [x['kind'] for x in lines].count('session') == 1, context
    assert errors[0]['n'] == TOOL_ROUNDS + 1, context
    original, stripped = [r_['body']['messages'] for r_ in b.pick_requests[-2:]]
    for msgs in (original, stripped):
        assert msgs[-2:] == [{'role': 'assistant', 'content': PREFILL},
                             {'role': 'user', 'content': CONTINUATION}], context
    def thinking_in(msgs):
        return [block for m in msgs if isinstance(m.get('content'), list)
                for block in m['content'] if block['type'] == 'thinking']
    assert len(thinking_in(original)) == TOOL_ROUNDS, context
    assert thinking_in(stripped) == [], context

    log = routed_refused.launcher_log()
    refused = [line for line in log.splitlines() if 'agent proxy: upstream refused' in line]
    assert len(refused) == 1, context
    line = refused[0]
    # The responding hop, the picked profile, and the shape actually sent —
    # after the repair: a user tail with the continuation counted in.
    assert ' status=400' in line, line
    assert ' profile="pick"' in line, line
    assert f' provider="127.0.0.1:{routed_refused.backend.port}"' in line, line
    assert ' hop=adapter host=127.0.0.1:' in line, line
    assert f' host=127.0.0.1:{routed_refused.backend.port}' not in line, line
    assert f' messages={1 + 2 * TOOL_ROUNDS + 2} tail=user content=string' in line, line
    # And nothing of the conversation, the keys or the upstream's words.
    for canary in (SESSION_KEY, PICK_KEY, PROMPT, TOOL_CANARY, UPSTREAM_CANARY, PREFILL):
        assert canary not in line, line
