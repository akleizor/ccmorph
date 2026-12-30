"""On-selection preparation is bounded and never replays an inference request.

Black-box: the compiled `ccmorph --internal adapter` runs its in-process translator
and shim against a fake loopback gateway, so the HTTP requests reaching the
gateway (and the client responses) are the whole observation.
"""
import json
import os
import subprocess
import threading
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import pytest

from support import HANG_TIMEOUT, adapter_cmd, needs_loopback, needs_shim, stub_core

# every rig is a fake gateway on a real listener: #611
pytestmark = [needs_shim, needs_loopback]

KEY = "lazy-model-key"


class Gateway(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def _reply(self, status, body):
        if isinstance(body, (dict, list)):
            body = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("content-type", "application/json")
        self.send_header("content-length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        self.server.catalogue_reads.append(self.path)
        self._reply(200, {"object": "list", "data": list(self.server.models)})

    def do_POST(self):
        raw = self.rfile.read(int(self.headers.get("content-length") or 0))
        self.server.received.append((self.path, self.headers.get("x-api-key") or self.headers.get("Authorization"), raw))
        if self.path.split("?")[0].endswith("/count_tokens"):
            self._reply(200, {"input_tokens": 4})
            return
        if self.path.split("?")[0].endswith("/chat/completions"):
            body = json.loads(raw or b"{}")
            self._reply(200, {
                "id": "chatcmpl_1", "object": "chat.completion", "model": body.get("model", ""),
                "choices": [{"index": 0, "message": {"role": "assistant", "content": "OK"}, "finish_reason": "stop"}],
                "usage": {"prompt_tokens": 4, "completion_tokens": 1, "total_tokens": 5},
            })
            return
        body = json.loads(raw or b"{}")
        self._reply(200, {
            "id": "msg_1", "type": "message", "role": "assistant", "model": body.get("model", ""),
            "content": [{"type": "text", "text": "OK"}], "stop_reason": "end_turn",
            "usage": {"input_tokens": 4, "output_tokens": 1},
        })


class Rig:
    """One in-process `ccmorph --internal adapter` fronting one fake gateway."""

    def __init__(self, tmp, models=(), model_map=None, advertised=()):
        self.home = Path(tmp) / f"home-{id(self)}"
        self.state = self.home / "state"
        self.profiles = self.state / "profiles"
        self.profiles.mkdir(parents=True)
        self.gateway = ThreadingHTTPServer(("127.0.0.1", 0), Gateway)
        self.gateway.received = []
        self.gateway.catalogue_reads = []
        initial = list(models) if models else ["seed-chat"]
        self.gateway.models = [
            {"id": m, "object": "model", "supported_endpoints": ["/v1/chat/completions"]}
            for m in initial
        ]
        threading.Thread(target=self.gateway.serve_forever, daemon=True).start()
        self.upstream = f"http://127.0.0.1:{self.gateway.server_port}"

        lib = self.home / ".config/ccmorph/lib"
        lib.mkdir(parents=True)
        model_map_line = f"  print 'CCMORPH_MODEL_MAP={json.dumps(model_map)}'\n" if model_map else ""
        (lib / "ccmorph.sh").write_text(
            "ccmorph() {\n"
            '  [[ "$1" == _env ]] || return 1\n'
            f'  print "ANTHROPIC_BASE_URL={self.upstream}"\n'
            f"  print 'ANTHROPIC_API_KEY={KEY}'\n"
            + model_map_line +
            "}\n")
        stub_core(lib)

        env = {k: v for k, v in os.environ.items()
               if not k.upper().endswith("_PROXY")}
        env.update(
            HOME=str(self.home),
            CCMORPH_LIB_DIR=str(lib),
            CCMORPH_STATE_DIR=str(self.state),
            XDG_STATE_HOME=str(self.state / "xdg"),
            CCMORPH_MODELSDEV_OFFLINE="1",
            NO_PROXY="*",
            no_proxy="*",
        )
        self.proc = subprocess.Popen(
            [*adapter_cmd(), "p", "--auto", f"--parent-pid={os.getpid()}"],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, env=env)
        line = ""
        while not line.startswith("PORT="):
            line = self.proc.stdout.readline()
            if not line:
                err = self.proc.stderr.read()
                raise RuntimeError(f"adapter exited without PORT: {err}")
        self.port = int(line.strip().split("=", 1)[1])
        self.opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        # Advertise mid-session models after startup so only ensureModel prepares them.
        self.gateway.models = [
            {"id": m, "object": "model",
             "supported_endpoints": ["/v1/chat/completions"] if m in models or m == "seed-chat" else ["/v1/messages"]}
            for m in advertised
        ]
        # Reset reads performed during startup classification.
        self.gateway.catalogue_reads.clear()
        self.gateway.received.clear()

    def close(self):
        self.proc.terminate()
        self.proc.wait(HANG_TIMEOUT)
        self.proc.stdout.close()
        self.proc.stderr.close()
        self.gateway.shutdown()
        self.gateway.server_close()

    def post(self, path, body, key=KEY):
        req = urllib.request.Request(f"http://127.0.0.1:{self.port}{path}", data=body,
                                     headers={"x-api-key": key, "content-type": "application/json"})
        try:
            response = self.opener.open(req, timeout=HANG_TIMEOUT)
        except urllib.error.HTTPError as error:
            response = error
        with response:
            response.read()
            return response.status


@pytest.fixture
def rig(tmp_path):
    made = []

    def make(**kwargs):
        made.append(Rig(tmp_path, **kwargs))
        return made[-1]
    yield make
    for r in made:
        r.close()


def test_explicit_map_prepares_its_target_once_without_family_substitution(rig):
    r = rig(model_map={"claude-opus-5-5": "claude-opus-5"},
            advertised=["seed-chat", "claude-opus-5-6", "claude-opus-5"])
    body = b'{"model":"claude-opus-5-5","messages":[]}'
    # The gateway serves a newer Opus, but an explicit map is final.
    assert r.post("/v1/messages", body) == 200
    assert r.post("/v1/messages", body) == 200
    assert [json.loads(b)["model"] for _, _, b in r.gateway.received] == ["claude-opus-5"] * 2
    assert len(r.gateway.catalogue_reads) == 1
    # A doubled window marker is not the map's key (issue #250): the marker
    # is stripped once, so the request is no map hit and keeps its own model:
    # the adapter tries to prepare that model and refuses because it is absent.
    assert r.post("/v1/messages", b'{"model":"claude-opus-5-5[1m][1m]","messages":[]}') == 400
    assert len(r.gateway.received) == 2
    assert len(r.gateway.catalogue_reads) == 2


@pytest.mark.parametrize("body,key,status,target,prepared", [
    (b'{ "model": "claude-opus-5", "messages": [] }', KEY, 404, None, False),
    (b'{ "model": "no-map", "messages": [] }', KEY, 404, None, False),
    (b'{ "model": "claude-opus-5[1m]" }', "wrong", 401, None, False),
    (b'{"model":"unrelated"}', KEY, 404, None, False),
    (b'{"model":"null-map"}', KEY, 404, None, False),
    (b'{broken', "wrong", 401, None, False),
    (b'{"messages":[]}', "wrong", 401, None, False),
    (b'{"model":null}', "wrong", 401, None, False),
    (b'[]', "wrong", 401, None, False),
    (b'{"model":"claude-sonnet-5-5"}', KEY, 200, "gpt-6.1-sol", True),
    (b'{"model":"claude-sonnet-5-5[1m]"}', KEY, 200, "gpt-6.1-sol", True),
    (b'{"model":"bare-only[1m]"}', KEY, 200, "bare-target", True),
    (b'{"model":"claude-sonnet-5-5"}', "wrong", 401, None, False),
])
def test_count_tokens_only_prepares_explicit_map_hits(rig, body, key, status, target, prepared):
    r = rig(model_map={"claude-sonnet-5-5": "gpt-6.1-sol", "bare-only": "bare-target[1m]",
                       "null-map": None, "gpt-6.1-sol": "do-not-chain"},
            advertised=["seed-chat", "gpt-6.1-sol", "bare-target"])
    assert r.post("/v1/messages/count_tokens?beta=true", body, key) == status
    assert not (r.state / "xdg" / "ccmorph" / "usage").exists()  # count_tokens is never a usage row
    assert len(r.gateway.catalogue_reads) == (1 if prepared else 0)
    if target:
        path, forwarded_key, forwarded_body = r.gateway.received[0]
        # The in-process translator forwards count_tokens to the canonical path (no query string).
        assert (path, forwarded_key) == ("/v1/messages/count_tokens", key)
        assert json.loads(forwarded_body)["model"] == target
    else:
        assert r.gateway.received == []


def test_unknown_model_prepared_once_before_forwarding(rig):
    r = rig(models=["known"], advertised=["known", "new"])

    def request(model, key=KEY):
        body = json.dumps({"model": model, "messages": []}).encode()
        return r.post("/v1/messages", body, key), body

    code, body = request("known")
    assert code == 200 and json.loads(r.gateway.received[-1][2])["model"] == "known"
    assert len(r.gateway.catalogue_reads) == 0

    code, body = request("new")
    assert code == 200 and json.loads(r.gateway.received[-1][2])["model"] == "new"
    assert len(r.gateway.catalogue_reads) == 1

    code, body = request("new")
    assert code == 200 and json.loads(r.gateway.received[-1][2])["model"] == "new"
    assert len(r.gateway.catalogue_reads) == 1
    assert len(r.gateway.received) == 3

    assert request("unauthorized", "wrong")[0] == 401
    assert len(r.gateway.catalogue_reads) == 1

    assert request("bad")[0] == 400
    assert len(r.gateway.catalogue_reads) == 2
    assert request("bad")[0] == 400  # failures can recover on a later request
    assert len(r.gateway.catalogue_reads) == 3
    assert len(r.gateway.received) == 3
