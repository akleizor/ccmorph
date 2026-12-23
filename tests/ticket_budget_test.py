"""Drive the real CLI; count attempts on the fake provider, not the shim."""
import copy
import json
import os
import sys
import threading
from concurrent.futures import ThreadPoolExecutor
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest

from behaviour_coverage_test import Box
from support import needs_loopback, needs_shim

pytestmark = [needs_loopback, needs_shim]
REMAINING = "CCMORPH_REMAINING_BUDGET_MICRO_USD"
BOUND = "CCMORPH_MAX_ATTEMPT_MICRO_USD"
SESSION = "f16000aa-86a9-42ac-baf2-56af72912cf4"
KEY = "fixture-gateway-key"

CLIENT = r'''import concurrent.futures, http.client, json, os, subprocess, sys, urllib.error, urllib.parse, urllib.request
if "--help" in sys.argv:
    sys.exit(0)
base = os.environ["ANTHROPIC_BASE_URL"]
keys = ["CCMORPH_REMAINING_BUDGET_MICRO_USD", "CCMORPH_MAX_ATTEMPT_MICRO_USD",
        "CCMORPH_METERED_BUDGET_MICRO_USD", "CCMORPH_METERED_RESERVE_MICRO_USD"]
assert not set(keys) & os.environ.keys()
assert not any(k+"=" in subprocess.check_output(["/bin/sh", "-c", "env"], text=True) for k in keys)
assert os.environ["ANTHROPIC_API_KEY"] not in sys.argv
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
headers = {"x-api-key": os.environ["ANTHROPIC_API_KEY"], "content-type": "application/json",
           "anthropic-version": "2023-06-01", "x-claude-code-session-id": os.environ["FIXTURE_SESSION"]}
for line in os.getenv("ANTHROPIC_CUSTOM_HEADERS", "").splitlines():
    k, v = line.split(":", 1)
    headers[k] = v.strip()

def send(model, stream=False, path="messages", attempt=1):
    data = {"model": model, "max_tokens": 16, "stream": stream,
            "messages": [{"role": "user", "content": "hello"}]}
    hh = dict(headers)
    hh["x-ccmorph-attempt"] = str(attempt)
    if attempt > 1:
        hh["x-claude-code-session-id"] = "different-session"
    req = urllib.request.Request(base+"/v1/"+path, json.dumps(data).encode(), hh)
    try:
        with opener.open(req, timeout=12) as resp:
            return resp.status, resp.read().decode()
    except urllib.error.HTTPError as exc:
        return exc.code, exc.read().decode()

mode, model = os.environ["FIXTURE_MODE"], os.environ["FIXTURE_MODEL"]
if mode == "parallel":
    with concurrent.futures.ThreadPoolExecutor(2) as pool:
        results = list(pool.map(lambda i: send(model, attempt=i), (1, 2)))
elif mode == "count":
    results = [send(model, path="messages/count_tokens"), send(model)]
elif mode == "cancel":
    connection = http.client.HTTPConnection(urllib.parse.urlsplit(base).netloc, timeout=12)
    data = json.dumps({"model": model, "max_tokens": 16, "messages": [{"role": "user", "content": "hello"}]})
    connection.request("POST", "/v1/messages", data, headers)
    response = connection.getresponse()
    assert response.read(1) == b"e"
    response.close()
    connection.close()
    results = [(200, "cancelled"), send(model)]
elif mode == "live":
    results = [send("m-new"), send(model), send(model)]
elif mode == "heartbeat":
    results = [send(model), send(model, attempt=2), send(model)]
else:
    results = [send(model, stream=mode in ("stream", "truncated")), send(model, attempt=2)]
with open(os.environ["FIXTURE_RESULT"], "w") as f:
    json.dump(dict(results=results, argv=sys.argv[1:], base=base), f)
'''


@pytest.fixture
def gateway():
    hits = []

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def reply(self, code, body, content_type="application/json", location=None):
            if not isinstance(body, bytes):
                body = json.dumps(body).encode()
            self.send_response(code)
            self.send_header("Content-Type", content_type)
            self.send_header("Content-Length", str(len(body)))
            if location:
                self.send_header("Location", location)
            self.end_headers()
            self.wfile.write(body)

        def do_GET(self):
            assert self.path.split("?")[0].endswith("/models"), self.path
            self.reply(200, {"data": self.server.models})

        def do_POST(self):
            raw = self.rfile.read(int(self.headers["Content-Length"]))
            body = json.loads(raw)
            hits.append((self.path, dict((k.lower(), v) for k, v in self.headers.items()), body))
            mode = self.server.mode
            if mode in ("retry", "eof"):
                self.reply(503 if mode == "retry" else 500, {"error": {"message": "unexpected EOF"}})
                return
            if mode == "redirect":
                self.reply(307, {}, location=f"http://127.0.0.1:{self.server.server_port}/prefix/v1/messages")
                return
            if self.path.endswith("/count_tokens"):
                self.reply(200, {"input_tokens": 4})
                return
            if self.path.endswith("/chat/completions"):
                self.reply(200, {"id": "msg_reused", "object": "chat.completion", "model": body["model"],
                                 "choices": [{"index": 0, "message": {"role": "assistant", "content": "ok"},
                                              "finish_reason": "stop"}],
                                 "usage": {"prompt_tokens": 4, "completion_tokens": 1, "total_tokens": 5}})
                return
            if self.path.endswith("/responses"):
                response = {"id": "msg_reused", "object": "response", "model": body["model"],
                            "status": "completed", "output": [{"type": "message", "role": "assistant",
                                "id": "item_1", "content": [{"type": "output_text", "text": "ok"}]}],
                            "usage": {"input_tokens": 4, "output_tokens": 1, "total_tokens": 5}}
                event = {"type": "response.completed", "response": response}
                self.reply(200, ("event: response.completed\ndata: " + json.dumps(event) + "\n\n").encode(),
                           "text/event-stream")
                return
            msg = {"id": "msg_reused", "type": "message", "role": "assistant", "model": body["model"],
                   "content": [{"type": "text", "text": "ok"}], "stop_reason": "end_turn",
                   "usage": {"input_tokens": 4, "output_tokens": 1, "cost": 0.317}}
            if mode == "missing-usage":
                del msg["usage"]
            if mode == "cancel":
                wire = f"event: message_start\ndata: {json.dumps({'type': 'message_start', 'message': msg})}\n\n".encode()
                self.send_response(200)
                self.send_header("content-type", "text/event-stream")
                self.send_header("content-length", str(len(wire) + 10000))
                self.end_headers()
                self.wfile.write(wire)
                return
            if mode == "heartbeat":
                msg["usage"]["cost"] = 0.1
                events = [{"type": "message_start", "message": msg}, {"type": "message_stop"}]
                wire = ("event: message_start\ndata: " + json.dumps(events[0]) + "\n\n" +
                        "data:\n\n" +
                        "event: message_stop\ndata: " + json.dumps(events[1]) + "\n\n").encode()
                self.reply(200, wire, "text/event-stream")
                return
            if body.get("stream"):
                events = [{"type": "message_start", "message": msg}]
                if mode != "truncated":
                    events += [{"type": "message_stop"}]
                wire = "".join(f"event: {e['type']}\ndata: {json.dumps(e)}\n\n" for e in events).encode()
                self.reply(200, wire, "text/event-stream")
            else:
                self.reply(200, msg)

    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
        server.models = [{"id": "m-wire", "supported_endpoints": ["/v1/messages"]}]
        server.mode = "json"
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield server, hits
        finally:
            server.shutdown()
            thread.join()


def setup_box(home, server, mode="json", model="m-wire", extra_conf=""):
    home.mkdir(exist_ok=True)
    box = Box(home)
    box.conf("gw", f"type=apikey\napi_key={KEY}\nbase_url=http://127.0.0.1:{server.server_port}/prefix\nmodel={model}\n{extra_conf}")
    client = home / "bin/claude"
    client.write_text(f"#!{sys.executable}\n" + CLIENT)
    box.env.update(FIXTURE_RESULT=str(home / "result.json"), FIXTURE_MODE=mode, FIXTURE_MODEL=model,
                   FIXTURE_SESSION=SESSION, XDG_STATE_HOME=str(home / "state"),
                   CCMORPH_RETRY_BASE="0.001", CCMORPH_TASK="fixture-task", CCMORPH_ATTEMPT="1",
                   CLAUDE_CODE_SESSION_ID="fixture-parent")
    return box


def run(box, remaining, *extra):
    box.env.pop(REMAINING, None)
    box.env.pop(BOUND, None)
    if remaining is not None:
        box.env.update({REMAINING: str(remaining), BOUND: "317000"})
    path = box.home / os.path.basename(box.env["FIXTURE_RESULT"])
    path.unlink(missing_ok=True)
    result = box.run("run", "gw", *extra)
    assert result.returncode == 0, (result.stdout, result.stderr)
    assert KEY not in result.stdout + result.stderr
    return json.loads(path.read_text())


def rows(box):
    return [json.loads(p.read_text()) for p in (box.home / "state/ccmorph/usage").rglob("*.json")]


def test_ticket_budget_launch_resume_and_receipts(tmp_path, gateway):
    server, hits = gateway
    box = setup_box(tmp_path, server)
    assert [s for s, _ in run(box, 178000)["results"]] == [402, 402]
    assert [s for s, _ in run(box, 178000, "--resume", SESSION)["results"]] == [402, 402]
    assert not hits and not rows(box)
    exact = run(box, 317000)
    assert [s for s, _ in exact["results"]] == [200, 402]
    assert "billing_error" in exact["results"][1][1]
    assert len(hits) == 1
    short = run(box, 316999, "--resume", SESSION)
    assert short["argv"][-2:] == ["--resume", SESSION]
    assert [s for s, _ in short["results"]] == [402, 402]
    assert len(hits) == len(rows(box)) == 1
    resumed = run(box, 317000, "--resume", SESSION)
    assert [s for s, _ in resumed["results"]] == [200, 402]
    assert len(hits) == 2
    receipt_rows = rows(box)
    assert len(receipt_rows) == 2 and len({r["turn_id"] for r in receipt_rows}) == 2
    for row in receipt_rows:
        assert row["response_id"] == "msg_reused" and row["usage"]["cost"] == 0.317
        assert [row[k] for k in ("requested_model", "served_model", "response_model")] == ["m-wire"] * 3
        assert row["task"] == "fixture-task" and row["attempt"] == 1 and row["session"] == SESSION
        assert row["parent"] == "fixture-parent" and row["timestamp"] and row["complete"]
    for path, headers, body in hits:
        assert path == "/prefix/v1/messages" and body["model"] == "m-wire"
        assert headers["x-api-key"] == KEY
        assert not any(k.startswith("x-ccmorph-") for k in headers)
    assert [s for s, _ in run(box, None)["results"]] == [200, 200]


@pytest.mark.parametrize("mode,statuses", [
    ("parallel", [200, 402]), ("stream", [200, 402]), ("truncated", [200, 402]),
    ("cancel", [200, 402]), ("retry", [402, 402]), ("eof", [402, 402]), ("missing-usage", [200, 402]),
    ("count", [200, 402]), ("redirect", [307, 402]),
])
def test_ticket_budget_launch_never_refunds(tmp_path, gateway, mode, statuses):
    server, hits = gateway
    server.mode = mode
    box = setup_box(tmp_path, server, mode)
    result = run(box, 317000)
    assert sorted(s for s, _ in result["results"]) == statuses
    assert len(hits) == 1
    if mode in ("stream", "truncated"):
        assert len(rows(box)) == 1 and rows(box)[0]["complete"] == (mode == "stream")
    elif mode in ("retry", "eof", "count", "redirect"):
        assert not rows(box)


@pytest.mark.parametrize("remaining,bound", [("", ""), ("", "1"), ("-1", "1"), ("01", "1"),
                                              ("9223372036854775808", "1"), ("1", None)])
def test_ticket_budget_launch_refuses_invalid_pair(tmp_path, gateway, remaining, bound):
    server, hits = gateway
    box = setup_box(tmp_path, server)
    box.env[REMAINING] = remaining
    if bound is not None:
        box.env[BOUND] = bound
    result = box.run("run", "gw")
    assert result.returncode != 0 and REMAINING in result.stderr
    assert not hits and not (box.home / "result.json").exists()


@pytest.mark.parametrize("route,reason", [("router", "agent router"), ("edge", "Remote Control"),
                                           ("native", "shim-fronted"), ("cold", "no known dialect"),
                                           ("provider", "shim-fronted"), ("custom", "custom shim")])
def test_ticket_budget_launch_refuses_unguarded_path(tmp_path, gateway, route, reason):
    server, hits = gateway
    box = setup_box(tmp_path, server)
    box.env.update({REMAINING: "0", BOUND: "317000"})
    if route == "router":
        (box.state / "router.json").write_text('{"enabled":true}')
    elif route == "edge":
        box.env["CCMORPH_EDGE_ROUTE_ENV"] = "CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1"
    elif route == "native":
        box.conf("gw", f"type=apikey\napi_key={KEY}\n")
    elif route == "provider":
        box.conf("gw", "type=provider\nprovider=agy\n")
    elif route == "custom":
        with (box.state / "gw.conf").open("a") as conf:
            conf.write("env.CCMORPH_SHIM_HOOKS=/bin/false\n")
    else:
        server.models = [{"id": "m-wire"}]
    result = box.run("run", "gw")
    assert result.returncode != 0 and reason in result.stderr, result.stderr
    assert not hits and not (box.home / "result.json").exists()


@pytest.mark.parametrize("dialect", ["chat/completions", "responses", "messages"])
def test_ticket_budget_real_translator(tmp_path, gateway, dialect):
    server, hits = gateway
    server.models = [{"id": "m-wire", "supported_endpoints": ["/v1/" + dialect]}]
    if dialect == "messages":
        # Include a Chat row to force the mixed-dialect translator path, even
        # though the test is exercising its Anthropic entry.
        server.models.append({"id": "m-chat", "supported_endpoints": ["/v1/chat/completions"]})
    box = setup_box(tmp_path, server, "live")
    if dialect == "messages":
        box.conf("gw", f"type=apikey\napi_key={KEY}\nbase_url=http://127.0.0.1:{server.server_port}/prefix\n")
    exact = run(box, 317000)
    assert [s for s, _ in exact["results"]] == [400, 200, 402], exact
    assert len(hits) == 1 and hits[0][0] == "/prefix/v1/" + dialect
    assert hits[0][2]["model"] == "m-wire"
    observed_key = hits[0][1].get("x-api-key") or hits[0][1].get("authorization", "").removeprefix("Bearer ")
    assert observed_key == KEY
    assert not any(k.startswith("x-ccmorph-") for k in hits[0][1])
    receipts = rows(box)
    assert len(receipts) == 1 and receipts[0]["response_id"] == "msg_reused"
    assert [receipts[0][k] for k in ("requested_model", "served_model", "response_model")] == ["m-wire"] * 3
    server.mode = "retry"
    error = run(box, 317000, "--resume", SESSION)
    assert error["results"][-1][0] == 402, error
    assert len(hits) == 2


TRANSLATOR_STUB = r'''import json, os, sys, urllib.error, urllib.request
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
assert not any(k in os.environ for k in ("CCMORPH_REMAINING_BUDGET_MICRO_USD", "CCMORPH_MAX_ATTEMPT_MICRO_USD"))
assert sys.argv[1] == "-config", sys.argv
config = Path(sys.argv[2])
original = config.read_text()
cfg = json.loads(original)
assert cfg["request_retry"] == 3, cfg
assert "317000" not in original
assert isinstance(cfg["port"], int) and cfg["api_key"]
assert cfg["models"] and all("name" in m and "dialect" in m for m in cfg["models"]), cfg["models"]
base = cfg["openai_base"]
port = cfg["port"]
class Handler(BaseHTTPRequestHandler):
    def result(self, code, data):
        self.send_response(code)
        self.send_header("content-type", "application/json")
        self.end_headers()
        self.wfile.write(data)
    def do_GET(self):
        self.result(200, b'{"data":[{"id":"m-wire"}]}')
    def do_POST(self):
        assert config.read_text() == original
        data = self.rfile.read(int(self.headers["Content-Length"]))
        key = self.headers["x-api-key"]
        assert key == cfg["api_key"]
        auth = {"authorization": "Bearer " + key, "content-type": "application/json",
                "x-ccmorph-test-private": "not-for-provider"}
        op = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        replies = []
        for n in (1, 2):
            path = base + "/chat/completions?attempt=" + str(n)
            try:
                with op.open(urllib.request.Request(path, data, auth), timeout=6) as resp:
                    replies.append((resp.status, resp.read()))
            except urllib.error.HTTPError as err:
                replies.append((err.code, err.read()))
        assert replies[1][0] == 402, replies
        if replies[0][0] == 200:
            self.result(200, b'{"id":"msg_reused","model":"m-wire","usage":{"input_tokens":4,"output_tokens":1}}')
        else:
            self.result(*replies[0])
HTTPServer(("127.0.0.1", port), Handler).serve_forever()
'''


def test_ticket_budget_translator_retry_and_live_preparation(tmp_path, gateway):
    server, hits = gateway
    server.models = [{"id": "m-wire", "supported_endpoints": ["/v1/chat/completions"]}]
    box = setup_box(tmp_path, server, "live")
    # The advertised model is deliberately cold at startup, then a model the
    # shim did not prepare is requested while the translator is already live.
    stub = box.home / "bin/translator-stub"
    stub.write_text(f"#!{sys.executable}\n" + TRANSLATOR_STUB)
    stub.chmod(0o755)
    box.env["CCMORPH_TRANSLATOR"] = str(stub)
    result = run(box, 317000)
    assert [s for s, _ in result["results"]] == [400, 200, 402], result
    assert "not prepared" in result["results"][0][1]
    assert len(hits) == 1 and hits[0][0] == "/prefix/v1/chat/completions?attempt=1"
    assert hits[0][1]["authorization"] == "Bearer " + KEY
    assert "x-ccmorph-test-private" not in hits[0][1]
    assert len(rows(box)) == 1


def test_ticket_budget_isolated_from_shared_listener(tmp_path, gateway):
    server, hits = gateway
    # Pin m-wire's context window so the unguarded launch exercises only its two
    # client requests rather than a cold-profile sizing probe.
    ordinary = setup_box(tmp_path / "ordinary", server, extra_conf="context_window.m-wire=200000\n")
    # Both processes use the same profile and shared adapter registry, with
    # different client result files so each listener can be identified.
    guarded = copy.copy(ordinary)
    guarded.env = {**ordinary.env, "FIXTURE_RESULT": str(ordinary.home / "guarded.json")}
    with ThreadPoolExecutor(2) as pool:
        open_ = pool.submit(run, ordinary, None)
        capped = pool.submit(run, guarded, 0)
        a, b = open_.result(), capped.result()
    assert a["base"] != b["base"]
    assert [s for s, _ in a["results"]] == [200, 200]
    assert [s for s, _ in b["results"]] == [402, 402]
    assert len(hits) == 2


@pytest.mark.parametrize("mode", ["json", "stream"])
def test_metered_private_gateway(tmp_path, gateway, mode):
    server, hits = gateway
    box = setup_box(tmp_path, server, mode)
    keys = ["CCMORPH_METERED_BUDGET_MICRO_USD", "CCMORPH_METERED_RESERVE_MICRO_USD"]
    box.env.update({keys[0]: "317000", keys[1]: "1"})
    result = run(box, None)
    assert result["base"].startswith("http://127.0.0.1:")
    assert [r[0] for r in result["results"]] == [200, 402]
    assert len(hits) == 1


@pytest.mark.parametrize("reserve", [None, "250000"])
def test_metered_private_gateway_denies_budget_below_hold(tmp_path, gateway, reserve):
    server, hits = gateway
    box = setup_box(tmp_path, server)
    box.env["CCMORPH_METERED_BUDGET_MICRO_USD"] = "100000"
    if reserve is not None:
        box.env["CCMORPH_METERED_RESERVE_MICRO_USD"] = reserve
    result = run(box, None)
    assert [r[0] for r in result["results"]] == [402, 402]
    assert all("billing_error" in body for _, body in result["results"])
    assert not hits and not rows(box)


def test_metered_private_gateway_settles_heartbeat_before_next_hold(tmp_path, gateway):
    server, hits = gateway
    server.mode = "heartbeat"
    box = setup_box(tmp_path, server, "heartbeat")
    box.env.update(CCMORPH_METERED_BUDGET_MICRO_USD="500000", CCMORPH_METERED_RESERVE_MICRO_USD="300000")
    result = run(box, None)
    assert [r[0] for r in result["results"]] == [200, 200, 200]
    assert len(hits) == 3


def test_metered_gateway_allows_router_enabled_and_safe_settings(tmp_path, gateway):
    server, hits = gateway
    box = setup_box(tmp_path, server, "json")
    (box.state / "router.json").write_text('{"enabled":true}')
    safe = tmp_path / "safe-settings.json"
    safe.write_text(json.dumps({
        "autoCompactWindow": 180000,
        "env": {"OTEL_TRACES_EXPORTER": "otlp", "CLAUDE_ENV_FILE": "/tmp/env.sh"},
        "permissions": {"deny": ["Read(~/**/.env)"]},
    }))
    box.env.update(CCMORPH_METERED_BUDGET_MICRO_USD="317000", CCMORPH_METERED_RESERVE_MICRO_USD="1")
    result = run(box, None, "--", "--settings", str(safe))
    assert result["base"].startswith("http://127.0.0.1:")
    assert [r[0] for r in result["results"]] == [200, 402]
    assert len(hits) == 1

    unsafe = tmp_path / "unsafe-settings.json"
    unsafe.write_text(json.dumps({"env": {"ANTHROPIC_BASE_URL": f"http://127.0.0.1:{server.server_port}"}}))
    bad = box.run("run", "gw", "--", "--settings", str(unsafe))
    assert bad.returncode != 0 and "ANTHROPIC_BASE_URL" in bad.stderr, bad.stderr
    assert len(hits) == 1
