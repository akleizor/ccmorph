"""Unix-socket conformance contract shared by tests/fake_daemon.py and the
compiled `libexec/ccmorph-core daemon`.

Both backends speak the wire schema defined in util/daemonclient/daemonclient.go
and served by cli/gatewayd/daemon.go:

  GET  /health   -> 200 JSON {pid, binary, proxy_env, version, supervised,
                              draining, leases, profiles} (real also emits outdated)
  POST /lease    -> 200 application/x-ndjson first line {ok, pid, port, ...}
                    stream stays open until client closes it or daemon exits
  GET  /sessions -> 200 JSON {sessions: {<launcher_pid>: <profile>}}
                    (tracks role="session" with launcher_pid > 0 only)
  POST /drain    -> 200 JSON {ok: true}, unlinks daemon.sock, rejects new
                    /lease requests with 503 + X-Ccmorph-Draining: 1 +
                    {draining: true}, keeps live leases open until released,
                    then exits 0.

Note: `DaemonHealth` and `fake_daemon.py` expose `binary`/`proxy_env`/`profiles`
(not `bin_path`/`bin_mtime`/`adapters`).
"""
from __future__ import annotations

import http.client
import http.server
import json
import os
import socket
import socketserver
import subprocess
import sys
import threading
from pathlib import Path

import pytest

import fake_daemon
from support import CORE, HANG_TIMEOUT, can_bind_loopback, wait_until

ROOT = Path(__file__).resolve().parents[1]
FAKE_DAEMON = ROOT / "tests/fake_daemon.py"
BACKENDS = ["fake", "real"]

# Distinct non-zero PID key for the subagent lease (never collides with session key).
SUBAGENT_PID_OFFSET = 1_000_000


class _UnixHTTPConnection(http.client.HTTPConnection):
    """HTTP/1.1 client over an AF_UNIX socket, bounded by HANG_TIMEOUT."""

    def __init__(self, sock_path: str, timeout: float = HANG_TIMEOUT):
        super().__init__("daemon", timeout=timeout)
        self.sock_path = sock_path

    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(self.timeout)
        self.sock.connect(self.sock_path)


class _LoopbackUpstream:
    """Minimal loopback HTTP origin so the real daemon classifies a profile
    without touching the network."""

    def __init__(self):
        class _Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, _fmt, *_args):
                pass

            def do_GET(self):
                if self.path.endswith("/models"):
                    body = json.dumps({
                        "object": "list",
                        "data": [{
                            "id": "demo-chat",
                            "object": "model",
                            "supported_endpoints": ["/v1/chat/completions"],
                        }],
                    }).encode("utf-8")
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", str(len(body)))
                    self.end_headers()
                    self.wfile.write(body)
                    return
                self.send_response(404)
                self.send_header("Content-Length", "0")
                self.end_headers()

        class _Server(socketserver.ThreadingMixIn, http.server.HTTPServer):
            daemon_threads = True
            allow_reuse_address = True

            def server_bind(self):
                socketserver.TCPServer.server_bind(self)
                self.server_name, self.server_port = self.server_address[:2]

        self._srv = _Server(("127.0.0.1", 0), _Handler)
        self.port = self._srv.server_address[1]
        self.url = f"http://127.0.0.1:{self.port}"
        self._thread = threading.Thread(target=self._srv.serve_forever, daemon=True)
        self._thread.start()

    def close(self):
        self._srv.shutdown()
        self._srv.server_close()
        self._thread.join()


def _isolated_env(home: Path, state: Path) -> dict[str, str]:
    """Keep daemon processes completely out of the real user home directory."""
    env = dict(os.environ)
    for key in ("CCMORPH_DAEMON_LOCK_FD", "HTTP_PROXY", "http_proxy",
                "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy",
                "NO_PROXY", "no_proxy"):
        env.pop(key, None)
    env["HOME"] = str(home)
    env["XDG_STATE_HOME"] = str(state)
    env["XDG_CONFIG_HOME"] = str(home / ".config")
    env["XDG_CACHE_HOME"] = str(home / ".cache")
    env["CCMORPH_LIB_DIR"] = str(ROOT / "lib")
    return env


def _write_fake_core(tmp_path: Path, port: str) -> Path:
    fake_core = tmp_path / "fake-core"
    fake_core.write_text(
        "#!/bin/sh\n"
        f"echo 'PORT={port}'\n"
        "trap 'exit 0' TERM INT\n"
        "while :; do sleep 0.2; done\n"
    )
    fake_core.chmod(0o755)
    return fake_core


def _write_gateway_profile(state: Path, upstream_url: str) -> None:
    conf = state / "gw.conf"
    # Build minimal config lines matching daemon_test.go without real credentials.
    conf.write_text(
        "type=apikey\n"
        f"base_url={upstream_url}\n"
        "api_key=synthetic\n"
        "model=demo-chat\n"
    )
    (state / "profiles").mkdir(parents=True, exist_ok=True)


def _health_get(sock_path: Path) -> tuple[int, str, dict]:
    conn = _UnixHTTPConnection(str(sock_path), timeout=HANG_TIMEOUT)
    try:
        conn.request("GET", "/health")
        resp = conn.getresponse()
        body = resp.read()
        return resp.status, resp.getheader("Content-Type") or "", json.loads(body)
    finally:
        conn.close()


def _sessions_get(sock_path: Path) -> tuple[int, dict]:
    conn = _UnixHTTPConnection(str(sock_path), timeout=HANG_TIMEOUT)
    try:
        conn.request("GET", "/sessions")
        resp = conn.getresponse()
        body = resp.read()
        return resp.status, json.loads(body)
    finally:
        conn.close()


def _open_lease(sock_path: Path, profile: str, role: str, launcher_pid: int):
    conn = _UnixHTTPConnection(str(sock_path), timeout=HANG_TIMEOUT)
    payload = json.dumps({
        "profile": profile,
        "model": "demo-chat",
        "role": role,
        "launcher_pid": launcher_pid,
    })
    resp = None
    try:
        conn.request("POST", "/lease", body=payload, headers={"Content-Type": "application/json"})
        resp = conn.getresponse()
        return conn, resp, json.loads(resp.readline())
    except BaseException:
        if resp is not None:
            resp.close()
        conn.close()
        raise


def _pid_gone(pid: int) -> bool:
    try:
        os.kill(pid, 0)
        return False
    except ProcessLookupError:
        return True


def _reap_daemon(proc: subprocess.Popen, sock_path: Path) -> None:
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=HANG_TIMEOUT)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=HANG_TIMEOUT)
    try:
        sock_path.unlink()
    except OSError:
        pass


@pytest.fixture
def daemon_env(backend: str, tmp_path: Path):
    if backend == "real":
        if not CORE.exists():
            pytest.skip(f"{CORE} is not built: run `make shim` first")
        if not can_bind_loopback():
            pytest.skip("SKIP: loopback bind denied in this sandbox (runs in CI)")

    home = tmp_path / "home"
    state = tmp_path / "state"
    home.mkdir()
    state.mkdir()
    (state / "profiles").mkdir()
    env = _isolated_env(home, state)

    upstream = None
    if backend == "fake":
        stub_port = "45123"
        fake_core = _write_fake_core(tmp_path, stub_port)
        cmd = [sys.executable, str(FAKE_DAEMON), str(fake_core), str(CORE),
               "--state-dir", str(state)]
    else:
        upstream = _LoopbackUpstream()
        _write_gateway_profile(state, upstream.url)
        cmd = [str(CORE), "daemon", "--state-dir", str(state),
               "--profile-dirs", str(state / "profiles")]

    sock_path = Path(fake_daemon.daemon_socket_path(str(state)))
    stderr_path = tmp_path / "daemon.stderr"
    try:
        with stderr_path.open("wb") as stderr:
            proc = subprocess.Popen(
                cmd,
                env=env,
                stdin=subprocess.DEVNULL,
                stdout=subprocess.DEVNULL,
                stderr=stderr,
            )
        try:
            def _ready() -> bool:
                if proc.poll() is not None or not sock_path.exists():
                    return False
                try:
                    status, _ctype, _body = _health_get(sock_path)
                    return status == 200
                except (OSError, http.client.HTTPException, ValueError):
                    return False

            assert wait_until(_ready, HANG_TIMEOUT), (
                f"{backend} daemon failed to listen on {sock_path} "
                f"(rc={proc.poll()}, stderr={stderr_path.read_text(errors='replace')})"
            )
            yield backend, proc, sock_path
        finally:
            _reap_daemon(proc, sock_path)
    finally:
        if upstream is not None:
            upstream.close()


@pytest.mark.parametrize("backend", BACKENDS)
def test_health_contract(daemon_env):
    backend, proc, sock_path = daemon_env
    status, ctype, health = _health_get(sock_path)
    assert status == 200
    assert "application/json" in ctype

    required_keys = {
        "pid", "binary", "proxy_env", "version",
        "supervised", "draining", "leases", "profiles",
    }
    missing = required_keys - health.keys()
    assert not missing, f"{backend} /health missing keys: {sorted(missing)}"

    assert health["pid"] == proc.pid
    assert isinstance(health["binary"], str) and len(health["binary"].split("|")) == 3
    assert isinstance(health["proxy_env"], str) and health["proxy_env"] != ""
    assert isinstance(health["version"], str)
    assert health["supervised"] is False
    assert health["draining"] is False
    assert health["leases"] == 0
    assert isinstance(health["profiles"], list)


@pytest.mark.parametrize("backend", BACKENDS)
def test_lease_ndjson_sessions_and_release(daemon_env):
    backend, _proc, sock_path = daemon_env
    session_key = str(os.getpid())
    subagent_pid = os.getpid() + SUBAGENT_PID_OFFSET
    subagent_key = str(subagent_pid)

    open_handles = []
    try:
        conn_s, resp_s, lr_s = _open_lease(sock_path, "gw", "session", os.getpid())
        open_handles.append((conn_s, resp_s))
        assert resp_s.status == 200
        assert "application/x-ndjson" in (resp_s.getheader("Content-Type") or "")
        assert lr_s["ok"] is True, f"{backend} session lease failed: {lr_s}"
        assert isinstance(lr_s["pid"], int) and lr_s["pid"] > 0
        assert isinstance(lr_s["port"], str) and lr_s["port"].isdigit() and int(lr_s["port"]) > 0

        _st, _ct, health = _health_get(sock_path)
        assert health["leases"] == 1

        sess_status, sess = _sessions_get(sock_path)
        assert sess_status == 200
        assert sess["sessions"].get(session_key) == "gw"

        conn_sub, resp_sub, lr_sub = _open_lease(sock_path, "gw", "subagent", subagent_pid)
        open_handles.append((conn_sub, resp_sub))
        assert resp_sub.status == 200
        assert lr_sub["ok"] is True, f"{backend} subagent lease failed: {lr_sub}"
        assert isinstance(lr_sub["port"], str) and lr_sub["port"].isdigit()

        _st, _ct, health = _health_get(sock_path)
        assert health["leases"] == 2
        _sess_status, sess = _sessions_get(sock_path)
        assert session_key in sess["sessions"]
        assert subagent_key not in sess["sessions"]

        # Closing the streaming response must release the session lease and clear /sessions.
        resp_s.close()
        conn_s.close()
        open_handles.remove((conn_s, resp_s))

        def _session_cleared() -> bool:
            st, body = _sessions_get(sock_path)
            return st == 200 and session_key not in body["sessions"]

        assert wait_until(_session_cleared, HANG_TIMEOUT), f"{backend} kept closed session lease"
        if backend == "fake":
            assert wait_until(lambda: _pid_gone(lr_s["pid"]), HANG_TIMEOUT), (
                f"fake adapter child {lr_s['pid']} outlived closed lease"
            )

        resp_sub.close()
        conn_sub.close()
        open_handles.remove((conn_sub, resp_sub))

        def _zero_leases() -> bool:
            st, _ct, body = _health_get(sock_path)
            return st == 200 and body["leases"] == 0

        assert wait_until(_zero_leases, HANG_TIMEOUT), f"{backend} did not drop leases to 0"
        if backend == "fake":
            assert wait_until(lambda: _pid_gone(lr_sub["pid"]), HANG_TIMEOUT), (
                f"fake adapter child {lr_sub['pid']} outlived closed lease"
            )
    finally:
        for conn, resp in open_handles:
            try:
                resp.close()
            finally:
                conn.close()


@pytest.mark.parametrize("backend", BACKENDS)
def test_drain_rejects_new_lease_and_exits_after_last_lease(daemon_env):
    backend, proc, sock_path = daemon_env

    lease_conn, lease_resp, lr = _open_lease(sock_path, "gw", "session", os.getpid())
    ctrl = _UnixHTTPConnection(str(sock_path), timeout=HANG_TIMEOUT)
    try:
        assert lease_resp.status == 200 and lr["ok"] is True, f"{backend} lease failed: {lr}"

        # Keep-alive control connection lets us send POST /lease after POST /drain
        # even though /drain immediately unlinks daemon.sock and closes the listener.
        ctrl.request("POST", "/drain", body="{}", headers={"Content-Type": "application/json"})
        drain_resp = ctrl.getresponse()
        drain_body = json.loads(drain_resp.read())
        assert drain_resp.status == 200
        assert "application/json" in (drain_resp.getheader("Content-Type") or "")
        assert drain_body.get("ok") is True

        assert wait_until(lambda: not sock_path.exists(), HANG_TIMEOUT), (
            f"{backend} did not unlink {sock_path} on /drain"
        )
        # Daemon must remain alive while the active lease is still held.
        assert proc.poll() is None, f"{backend} exited while lease was still open"

        # Subsequent POST /lease on the established connection must get 503 draining.
        ctrl.request(
            "POST", "/lease",
            body=json.dumps({"profile": "gw", "model": "demo-chat", "role": "session", "launcher_pid": os.getpid()}),
            headers={"Content-Type": "application/json"},
        )
        ref_resp = ctrl.getresponse()
        ref_body = json.loads(ref_resp.read())
        assert ref_resp.status == 503
        assert ref_resp.getheader("X-Ccmorph-Draining") == "1"
        assert ref_body.get("draining") is True

        # Closing the last lease lets the daemon exit gracefully with status 0.
        lease_resp.close()
        lease_conn.close()
        assert proc.wait(timeout=HANG_TIMEOUT) == 0
    finally:
        ctrl.close()
        try:
            lease_resp.close()
        finally:
            lease_conn.close()
