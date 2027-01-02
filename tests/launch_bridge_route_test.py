"""Managed launch route selection across reach probe, adapter, shim, and bridge.

Only Claude Code, the profile's HTTP bridge, and the upstream gateway behind it
are test fixtures. Each case copies the shipped ccmorph binary
into a private HOME and invokes the real `ccmorph run` entry point with real
curl, the real adapter, and the real gateway shim:
- When a profile names an explicit `env.CCMORPH_UPSTREAM_PROXY` bridge and the
  managed launch inherits a `NO_PROXY` exemption for its unreachable upstream,
  the reachability probe, adapter compatibility probes, and reviewer
  `POST /v1/messages` all pass through the profile's bridge and return the
  upstream's own answer.
- When the profile's upstream is loopback, the launch dials it directly and the
  configured bridge receives zero requests.
- When the profile names no explicit bridge, an inherited `NO_PROXY` exemption
  keeps routing ordinary clients direct instead of taking the ambient proxy.
"""
import http.client
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import shutil
import signal
import socket
import subprocess
import sys
import threading
from urllib.parse import urlsplit
import uuid

import pytest

from support import HANG_TIMEOUT, needs_loopback, needs_shim

pytestmark = [needs_loopback, needs_shim]

ROOT = Path(__file__).resolve().parents[1]
MODEL = "claude-sonnet-5-5"
API_KEY = "fixture-reviewer-key"
PROMPT = "review the change"
LIB_FILES = (
    "bin/ccmorph",
    "share/window-sources.json", "share/model-catalogue.json",
)

CLAUDE = r'''import json, os, pathlib, sys, urllib.error, urllib.request
if "--help" in sys.argv[1:]:
    raise SystemExit(0)
args = sys.argv[1:]
model = args[args.index("--model") + 1] if "--model" in args else None
if model is None:
    raise SystemExit("launch did not pass --model")
wire = model[:-4] if model.endswith("[1m]") else model
headers = {
    "content-type": "application/json",
    "anthropic-version": "2023-06-01",
    "x-api-key": os.environ["ANTHROPIC_API_KEY"],
    "x-reviewer-test": "inference",
}
row = {
    "argv": args,
    "base_url": os.environ["ANTHROPIC_BASE_URL"],
    "leaked_proxy_env": "CCMORPH_UPSTREAM_PROXY" in os.environ,
}
log = pathlib.Path(os.environ["HOME"]) / "launch.json"
try:
    request = urllib.request.Request(
        row["base_url"].rstrip("/") + "/v1/messages",
        data=json.dumps({
            "model": wire,
            "max_tokens": 16,
            "messages": [{"role": "user", "content": "review the change"}],
        }).encode(),
        headers=headers,
    )
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    with opener.open(request, timeout=float(os.environ.get(
        "CCMORPH_TEST_HANG_TIMEOUT", "120"))) as response:
        row["status"] = response.status
        row["response"] = json.load(response)
except urllib.error.HTTPError as error:
    row["status"] = error.code
    row["error"] = error.read().decode()
finally:
    log.write_text(json.dumps(row))
raise SystemExit(0 if row.get("status") == 200 else 1)
'''

HOP_BY_HOP = frozenset({
    "connection", "keep-alive", "proxy-authenticate", "proxy-authorization",
    "proxy-connection", "te", "trailers", "transfer-encoding", "upgrade",
})


def _relay(src, dst):
    try:
        while True:
            chunk = src.recv(16384)
            if not chunk:
                break
            dst.sendall(chunk)
    except OSError:
        pass
    finally:
        try:
            dst.shutdown(socket.SHUT_WR)
        except OSError:
            pass


@pytest.fixture
def managed_env(tmp_path):
    """Own one loopback upstream gateway, one loopback HTTP/CONNECT bridge,
    and one isolated HOME carrying the real ccmorph binary."""
    lock = threading.Lock()
    upstream_hits = []
    bridge_hits = []
    answer_text = f"upstream review answer {uuid.uuid4().hex}"

    class Upstream(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, *_args):
            pass

        def reply(self, status, body):
            payload = json.dumps(body).encode()
            self.send_response(status)
            self.send_header("content-type", "application/json")
            self.send_header("content-length", str(len(payload)))
            self.send_header("connection", "close")
            self.end_headers()
            self.wfile.write(payload)

        def do_GET(self):
            path_only = urlsplit(self.path).path
            if path_only != "/v1/models":
                self.reply(404, {"error": "unknown route"})
                return
            with lock:
                upstream_hits.append({"method": "GET", "path": self.path})
            self.reply(200, {"data": [{
                "id": MODEL,
                "object": "model",
                "context_window": 200000,
                "supported_endpoints": ["/v1/messages"],
            }]})

        def do_POST(self):
            length = int(self.headers.get("content-length", "0"))
            raw = self.rfile.read(length) if length else b"{}"
            body = json.loads(raw)
            path_only = urlsplit(self.path).path
            messages = body.get("messages") or []
            content = messages[0].get("content", "") if messages else ""
            with lock:
                upstream_hits.append({
                    "method": "POST",
                    "path": path_only,
                    "model": body.get("model"),
                    "content": content,
                    "api_key": self.headers.get("x-api-key", ""),
                    "phase": "inference" if self.headers.get("x-reviewer-test") == "inference" else "classification",
                })
            if path_only != "/v1/messages" or body.get("model") != MODEL:
                self.reply(400, {"error": {"message": "model or endpoint is not served"}})
                return
            self.reply(200, {
                "id": "msg_bridge_review",
                "type": "message",
                "role": "assistant",
                "model": MODEL,
                "content": [{"type": "text", "text": answer_text}],
                "stop_reason": "end_turn",
                "stop_sequence": None,
                "usage": {"input_tokens": 1, "output_tokens": 1},
            })

    upstream_server = ThreadingHTTPServer(("127.0.0.1", 0), Upstream)
    upstream_port = upstream_server.server_address[1]

    class Bridge(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, *_args):
            pass

        def _forward_http(self):
            length = int(self.headers.get("content-length", "0"))
            raw = self.rfile.read(length) if length else b""
            parsed = urlsplit(self.path)
            rel_path = parsed.path or "/"
            if parsed.query:
                rel_path += "?" + parsed.query
            with lock:
                bridge_hits.append({
                    "method": self.command,
                    "url": self.path,
                    "authority": parsed.netloc,
                    "path": parsed.path,
                    "body": raw.decode("utf-8", "replace"),
                })
            fwd_headers = {
                k: v for k, v in self.headers.items()
                if k.lower() not in HOP_BY_HOP and k.lower() != "host"
            }
            fwd_headers["Connection"] = "close"
            conn = http.client.HTTPConnection("127.0.0.1", upstream_port, timeout=HANG_TIMEOUT)
            try:
                conn.request(self.command, rel_path, body=raw if length else None, headers=fwd_headers)
                resp = conn.getresponse()
                resp_body = resp.read()
                self.send_response(resp.status, resp.reason)
                for k, v in resp.getheaders():
                    if k.lower() not in HOP_BY_HOP and k.lower() != "content-length":
                        self.send_header(k, v)
                self.send_header("content-length", str(len(resp_body)))
                self.send_header("connection", "close")
                self.end_headers()
                self.wfile.write(resp_body)
            finally:
                conn.close()

        do_GET = _forward_http
        do_POST = _forward_http
        do_HEAD = _forward_http

        def do_CONNECT(self):
            with lock:
                bridge_hits.append({
                    "method": "CONNECT",
                    "url": self.path,
                    "authority": self.path,
                    "path": "",
                    "body": "",
                })
            peer = socket.create_connection(("127.0.0.1", upstream_port), timeout=HANG_TIMEOUT)
            try:
                self.wfile.write(b"HTTP/1.1 200 Connection Established\r\n\r\n")
                self.wfile.flush()
                t1 = threading.Thread(target=_relay, args=(self.connection, peer), daemon=True)
                t2 = threading.Thread(target=_relay, args=(peer, self.connection), daemon=True)
                t1.start()
                t2.start()
                t1.join()
                t2.join()
            finally:
                peer.close()

    bridge_server = ThreadingHTTPServer(("127.0.0.1", 0), Bridge)
    bridge_url = f"http://127.0.0.1:{bridge_server.server_address[1]}"

    state = tmp_path / ".config/ccmorph"
    state.mkdir(parents=True)
    (tmp_path / ".claude").mkdir()
    bin_dir = tmp_path / "bin"
    bin_dir.mkdir()
    temp_dir = tmp_path / "tmp"
    temp_dir.mkdir()
    (state / "libexec").mkdir(exist_ok=True)
    for name in LIB_FILES:
        (state / name).parent.mkdir(exist_ok=True)
        shutil.copy2(ROOT / name, state / name)
    (bin_dir / "python3").symlink_to(sys.executable)
    zsh = shutil.which("zsh")
    assert zsh, "zsh is required for the public shell entry point"
    (bin_dir / "zsh").symlink_to(zsh)
    (bin_dir / "claude.py").write_text(CLAUDE)
    claude = bin_dir / "claude"
    claude.write_text('#!/bin/sh\nexec python3 -I "$HOME/bin/claude.py" "$@"\n')
    claude.chmod(0o755)

    def run_launch(base_url, *, profile_proxy=None, extra_env=None):
        with lock:
            upstream_hits.clear()
            bridge_hits.clear()
        log = tmp_path / "launch.json"
        if log.exists():
            log.unlink()
        conf = f"type=apikey\nbase_url={base_url}\napi_key={API_KEY}\n"
        if profile_proxy:
            conf += f"env.CCMORPH_UPSTREAM_PROXY={profile_proxy}\n"
        (state / "gw.conf").write_text(conf)
        env = {
            "HOME": str(tmp_path),
            "PATH": f"{bin_dir}:/usr/bin:/bin",
            "LANG": "C.UTF-8",
            "XDG_CONFIG_HOME": str(tmp_path / ".config"),
            "TMPDIR": str(temp_dir),
            "CCMORPH_STATE_DIR": str(state),
            "CCMORPH_LIB_DIR": str(state / "lib"),
            "CCMORPH_TEST_HANG_TIMEOUT": str(HANG_TIMEOUT),
        }
        if extra_env:
            env.update(extra_env)
        process = subprocess.Popen(
            [str(state / "bin/ccmorph"), "run", "gw", "--model", MODEL],
            cwd=tmp_path,
            env=env,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            start_new_session=True,
        )
        try:
            stdout, stderr = process.communicate(timeout=HANG_TIMEOUT)
        except subprocess.TimeoutExpired as expired:
            stdout, stderr = expired.stdout or "", expired.stderr or ""
        finally:
            try:
                os.killpg(process.pid, signal.SIGKILL)
            except (ProcessLookupError, PermissionError):
                process.kill()
            try:
                process.communicate(timeout=HANG_TIMEOUT)
            except subprocess.TimeoutExpired:
                pass
        row = json.loads(log.read_text()) if log.exists() else None
        adapter_text = "".join(p.read_text() for p in sorted((state / "auth").glob(".gw.adapter.*.log")))
        with lock:
            u_hits = list(upstream_hits)
            b_hits = list(bridge_hits)
        detail = (
            f"exit={process.returncode}\nstdout={stdout}\nstderr={stderr}\n"
            f"launch={row}\nbridge={b_hits}\nupstream={u_hits}\nadapter={adapter_text}"
        )
        return {
            "rc": process.returncode,
            "stdout": stdout,
            "stderr": stderr,
            "row": row,
            "bridge_hits": b_hits,
            "upstream_hits": u_hits,
            "detail": detail,
        }

    up_thread = threading.Thread(target=upstream_server.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True)
    br_thread = threading.Thread(target=bridge_server.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True)
    try:
        up_thread.start()
        br_thread.start()
        yield {
            "run": run_launch,
            "upstream_url": f"http://127.0.0.1:{upstream_port}",
            "bridge_url": bridge_url,
            "answer": answer_text,
        }
    finally:
        bridge_server.shutdown()
        bridge_server.server_close()
        upstream_server.shutdown()
        upstream_server.server_close()
        br_thread.join(timeout=3)
        up_thread.join(timeout=3)


@pytest.mark.parametrize(("base_url", "no_proxy"), [
    pytest.param("http://gateway.invalid:8080", "gateway.invalid", id="hostname-exempt"),
    pytest.param("http://10.0.0.5:8080", "10.0.0.0/8", id="private-cidr-exempt"),
    pytest.param("http://gateway.invalid:8080", "*", id="wildcard-exempt"),
])
def test_managed_reviewer_passes_through_profile_bridge_despite_no_proxy(managed_env, base_url, no_proxy):
    """A real managed launch whose profile configures env.CCMORPH_UPSTREAM_PROXY
    completes its reach probe, starts its adapter/shim, sends the reviewer's
    POST /v1/messages through the configured bridge, and returns the upstream's
    answer even when inherited NO_PROXY exempts the upstream."""
    res = managed_env["run"](
        base_url,
        profile_proxy=managed_env["bridge_url"],
        extra_env={"NO_PROXY": no_proxy, "no_proxy": no_proxy},
    )
    detail = res["detail"]
    assert res["rc"] == 0, detail
    row = res["row"]
    assert row is not None, detail
    assert row["status"] == 200, detail
    assert row["base_url"] != base_url, "launch bypassed the gateway shim\n" + detail
    assert not row["leaked_proxy_env"], "profile proxy env leaked into reviewer\n" + detail
    assert "could not reach" not in res["stderr"], "launch reach probe bypassed the profile bridge\n" + detail
    assert row["response"]["content"][0]["text"] == managed_env["answer"], detail

    # Launch reach probe, model probes, and the reviewer's inference request all crossed the bridge.
    authority = urlsplit(base_url).netloc
    bridge_reach = [h for h in res["bridge_hits"] if h["method"] == "GET" and h["url"] == f"{base_url}/v1/models?limit=1000"]
    bridge_models = [h for h in res["bridge_hits"] if h["method"] == "GET" and h["path"] == "/v1/models" and h["authority"] == authority]
    bridge_infer = [h for h in res["bridge_hits"] if h["method"] == "POST" and h["path"] == "/v1/messages" and h["authority"] == authority and PROMPT in h["body"]]
    assert bridge_reach, "launch reachability probe did not cross the configured bridge\n" + detail
    assert len(bridge_reach) >= 2, "launch key pre-flight probe bypassed the configured bridge\n" + detail
    assert bridge_models, "launch reach/inventory probes did not cross the configured bridge\n" + detail
    assert len(bridge_infer) == 1, "reviewer inference POST did not cross the configured bridge\n" + detail

    # And the upstream behind the bridge actually received the reviewer's prompt and key.
    upstream_infer = [h for h in res["upstream_hits"] if h["method"] == "POST" and h["phase"] == "inference"]
    assert len(upstream_infer) == 1, detail
    assert upstream_infer[0]["content"] == PROMPT, detail
    assert upstream_infer[0]["api_key"] == API_KEY, detail


def test_managed_launch_keeps_loopback_direct_even_with_profile_bridge(managed_env):
    """A loopback gateway is always dialed directly: even when the profile names
    env.CCMORPH_UPSTREAM_PROXY, the bridge receives zero requests."""
    res = managed_env["run"](
        managed_env["upstream_url"],
        profile_proxy=managed_env["bridge_url"],
        extra_env={"NO_PROXY": "*", "no_proxy": "*"},
    )
    detail = res["detail"]
    assert res["rc"] == 0, detail
    assert res["row"] is not None and res["row"]["status"] == 200, detail
    assert res["row"]["response"]["content"][0]["text"] == managed_env["answer"], detail
    assert res["bridge_hits"] == [], "loopback gateway was sent through the profile bridge\n" + detail
    assert any(h["method"] == "POST" and h["phase"] == "inference" for h in res["upstream_hits"]), detail


def test_managed_launch_without_profile_bridge_keeps_no_proxy_exemption(managed_env):
    """Without an explicit profile bridge, ordinary ambient proxy resolution
    keeps honoring NO_PROXY: an exempt upstream is dialed directly (zero bridge
    hits), while without NO_PROXY the same ambient proxy carries the launch."""
    base_url = "http://gateway.invalid:8080"
    ambient = {
        "HTTP_PROXY": managed_env["bridge_url"],
        "HTTPS_PROXY": managed_env["bridge_url"],
    }
    exempt = managed_env["run"](
        base_url,
        profile_proxy=None,
        extra_env={**ambient, "NO_PROXY": "gateway.invalid", "no_proxy": "gateway.invalid"},
    )
    assert exempt["rc"] != 0, "exempt unreachable upstream unexpectedly succeeded\n" + exempt["detail"]
    assert exempt["bridge_hits"] == [], "NO_PROXY-exempt client was routed through ambient proxy\n" + exempt["detail"]
    assert exempt["upstream_hits"] == [], exempt["detail"]

    # Control: dropping NO_PROXY lets the same ambient proxy carry the full launch.
    proxied = managed_env["run"](
        base_url,
        profile_proxy=None,
        extra_env={**ambient, "NO_PROXY": "", "no_proxy": ""},
    )
    assert proxied["rc"] == 0, proxied["detail"]
    assert proxied["row"] is not None and proxied["row"]["status"] == 200, proxied["detail"]
    assert proxied["row"]["response"]["content"][0]["text"] == managed_env["answer"], proxied["detail"]
    assert any(h["method"] == "POST" and PROMPT in h["body"] for h in proxied["bridge_hits"]), proxied["detail"]
