#!/usr/bin/env python3
"""Test-only Unix-socket daemon adapter that lets shell-script fake adapters
exercise the real production daemon.sock /lease protocol without requiring any
test-double branch (such as `#!` script sniffing) in production Go code.
"""
import hashlib
import http.server
import json
import os
import signal
import socket
import socketserver
import subprocess
import sys
import threading
import time
from pathlib import Path

MAX_UNIX_SOCK_LEN = 95
PROXY_KEYS = (
    "HTTP_PROXY", "http_proxy",
    "HTTPS_PROXY", "https_proxy",
    "ALL_PROXY", "all_proxy",
    "NO_PROXY", "no_proxy",
)


def daemon_socket_path(state_dir: str) -> str:
    real = os.path.realpath(state_dir)
    direct = os.path.join(real, "run", "daemon.sock")
    if len(direct) <= MAX_UNIX_SOCK_LEN:
        return direct
    tag = hashlib.sha256(real.encode("utf-8")).digest()[:8].hex()
    return f"/tmp/ccmd-{os.geteuid()}-{tag}.sock"


def binary_identity(core_path: str, version: str) -> str:
    real = os.path.realpath(core_path)
    st = os.stat(real)
    h = hashlib.sha256()
    with open(real, "rb") as f:
        while True:
            chunk = f.read(65536)
            if not chunk:
                break
            h.update(chunk)
    return f"{version}|{st.st_mtime_ns}|{h.digest()[:8].hex()}"


def ambient_proxy_fingerprint() -> str:
    h = hashlib.sha256()
    for k in PROXY_KEYS:
        if k in os.environ:
            h.update(f"{k}=1:{os.environ[k]}\x00".encode("utf-8"))
        else:
            h.update(f"{k}=0:\x00".encode("utf-8"))
    return h.digest()[:8].hex()


def read_core_version(real_core: str) -> str:
    if real_core.startswith("ver:"):
        return real_core[4:].strip()
    if not real_core:
        return ""
    try:
        out = subprocess.check_output([real_core, "--version"], text=True, stderr=subprocess.DEVNULL).strip()
        # 3.8 floor: str.removeprefix is 3.9+ (GH-2300); the bare call raised
        # AttributeError, and the except below turned it into a silent "".
        prefix = "ccmorph "
        return (out[len(prefix):] if out.startswith(prefix) else out).strip()
    except Exception:
        return ""


class ThreadingUnixHTTPServer(socketserver.ThreadingMixIn, http.server.HTTPServer):
    address_family = socket.AF_UNIX
    daemon_threads = True
    allow_reuse_address = True

    def server_bind(self):
        try:
            os.unlink(self.server_address)
        except FileNotFoundError:
            pass
        self.socket.bind(self.server_address)
        os.chmod(self.server_address, 0o600)
        self.server_name = "daemon"
        self.server_port = 0


def parse_args(argv):
    state_dir = ""
    i = 0
    while i < len(argv):
        if argv[i] == "--state-dir" and i + 1 < len(argv):
            state_dir = argv[i + 1]
            i += 2
        elif argv[i].startswith("--state-dir="):
            state_dir = argv[i].split("=", 1)[1]
            i += 1
        else:
            i += 1
    return state_dir


def main() -> int:
    if len(sys.argv) < 3:
        return 2
    fake_core = sys.argv[1]
    real_core = sys.argv[2]
    state_dir = parse_args(sys.argv[3:])
    if not state_dir:
        return 2

    os.makedirs(os.path.join(state_dir, "run"), mode=0o700, exist_ok=True)
    sock_path = daemon_socket_path(state_dir)
    version = read_core_version(real_core)
    bin_id = binary_identity(fake_core, version)
    proxy_fp = ambient_proxy_fingerprint()

    lock = threading.Lock()
    state = {"leases": 0, "had_lease": False, "sessions": {}, "draining": False, "idle_timer": None, "procs": set()}
    stop_event = threading.Event()

    def stop_proc(p):
        if p is None or p.poll() is not None:
            return
        try:
            os.killpg(p.pid, signal.SIGTERM)
        except OSError:
            try:
                p.terminate()
            except OSError:
                pass
        try:
            p.wait(timeout=1.5)
        except Exception:
            try:
                os.killpg(p.pid, signal.SIGKILL)
            except OSError:
                try:
                    p.kill()
                except OSError:
                    pass
            try:
                p.wait(timeout=1.0)
            except Exception:
                pass

    idle_secs = 1.5
    raw_idle = os.environ.get("CCMORPH_TEST_FAKE_DAEMON_IDLE_SECS", "").strip()
    if raw_idle:
        try:
            idle_secs = max(0.01, float(raw_idle))
        except ValueError:
            pass

    def schedule_idle_locked():
        t = state["idle_timer"]
        if t is not None:
            t.cancel()
        if state["leases"] == 0 and not state["draining"]:
            delay = idle_secs if state["had_lease"] else max(idle_secs, 5.0)
            timer = threading.Timer(delay, on_idle)
            timer.daemon = True
            state["idle_timer"] = timer
            timer.start()

    def begin_drain_locked():
        if not state["draining"]:
            state["draining"] = True
            try:
                os.unlink(sock_path)
            except FileNotFoundError:
                pass

    def on_idle():
        with lock:
            if state["leases"] > 0 or state["draining"]:
                return
            begin_drain_locked()
            stop_event.set()

    class Handler(http.server.BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, format, *args):
            pass

        def _send_json(self, code: int, payload: dict, extra_headers=None, *, keep_alive=False):
            raw = json.dumps(payload).encode("utf-8") + b"\n"
            self.send_response(code)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            if not keep_alive:
                self.send_header("Connection", "close")
            for k, v in (extra_headers or {}).items():
                self.send_header(k, v)
            self.end_headers()
            self.wfile.write(raw)
            self.wfile.flush()

        def do_GET(self):
            if self.path == "/health":
                with lock:
                    if not state["had_lease"] and not state["draining"]:
                        schedule_idle_locked()
                    payload = {
                        "pid": os.getpid(),
                        "binary": bin_id,
                        "proxy_env": proxy_fp,
                        "version": version,
                        "supervised": False,
                        "draining": state["draining"],
                        "leases": state["leases"],
                        "profiles": [],
                    }
                self._send_json(200, payload)
                return
            if self.path == "/sessions":
                with lock:
                    payload = {"sessions": dict(state["sessions"])}
                self._send_json(200, payload)
                return
            self._send_json(404, {"error": "not found"})

        def do_POST(self):
            length = int(self.headers.get("Content-Length") or "0")
            body = self.rfile.read(length) if length > 0 else b"{}"
            if self.path == "/evict":
                self._send_json(200, {"ok": True})
                return
            if self.path == "/drain":
                with lock:
                    begin_drain_locked()
                    try:
                        self._send_json(200, {"ok": True}, keep_alive=True)
                    finally:
                        if state["leases"] == 0:
                            stop_event.set()
                return
            if self.path != "/lease":
                self._send_json(404, {"error": "not found"})
                return

            with lock:
                if state["draining"]:
                    self._send_json(503, {"ok": False, "draining": True, "error": "daemon draining"},
                                    {"X-Ccmorph-Draining": "1"})
                    return
                if state["idle_timer"] is not None:
                    state["idle_timer"].cancel()
                    state["idle_timer"] = None
                state["had_lease"] = True
                state["leases"] += 1

            proc = None
            session_key = ""
            try:
                req = json.loads(body.decode("utf-8") or "{}")
                profile = req.get("profile", "")
                model = req.get("model", "")
                role = req.get("role", "session")
                launcher_pid = int(req.get("launcher_pid") or 0)
                session_key = str(launcher_pid) if (role == "session" and launcher_pid > 0) else ""

                cmd = [fake_core, "--internal", "adapter", profile, "--auto"]
                if model:
                    cmd.extend(["--model", model])
                cmd.extend(["--parent-pid", str(os.getpid())])

                proc = subprocess.Popen(
                    cmd,
                    stdin=subprocess.DEVNULL,
                    stdout=subprocess.PIPE,
                    stderr=subprocess.DEVNULL,
                    text=True,
                    start_new_session=True,
                )
                with lock:
                    state["procs"].add(proc)
                port = ""
                native = False
                refused = False
                err_msg = ""
                assert proc.stdout is not None
                for line in proc.stdout:
                    s = line.strip()
                    if s.startswith("PORT="):
                        port = s.split("=", 1)[1]
                        break
                    if s == "NATIVE=1":
                        native = True
                        break
                    if s.startswith("EXIT="):
                        refused = True
                        err_msg = s.split("=", 1)[1]
                        break
                if not port and not native:
                    proc.wait(timeout=5)
                    msg = err_msg or f"'{profile}': adapter exited before readiness; session not started."
                    resp = {"ok": False, "refused": refused, "error": msg}
                    self._send_json(200, resp)
                    return

                if session_key and not native:
                    with lock:
                        state["sessions"][session_key] = profile

                resp = {"ok": True, "pid": proc.pid, "port": port, "native": native}
                line_bytes = (json.dumps(resp) + "\n").encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/x-ndjson")
                self.send_header("Connection", "close")
                self.end_headers()
                self.wfile.write(line_bytes)
                self.wfile.flush()

                if native:
                    return

                # Hold connection open until the lease holder disconnects.
                self.connection.settimeout(0.25)
                while not stop_event.is_set():
                    try:
                        chunk = self.connection.recv(1)
                        if not chunk:
                            break
                    except socket.timeout:
                        if proc.poll() is not None:
                            break
                    except OSError:
                        break
            finally:
                stop_proc(proc)
                with lock:
                    if proc is not None:
                        state["procs"].discard(proc)
                    if session_key:
                        state["sessions"].pop(session_key, None)
                    state["leases"] -= 1
                    if state["draining"] and state["leases"] == 0:
                        stop_event.set()
                    else:
                        schedule_idle_locked()

    srv = ThreadingUnixHTTPServer(sock_path, Handler)
    # Release inherited DaemonLockPath FD now that daemon.sock is listening.
    lock_fd_env = os.environ.get("CCMORPH_DAEMON_LOCK_FD", "")
    if lock_fd_env.isdigit():
        try:
            os.close(int(lock_fd_env))
        except OSError:
            pass

    with lock:
        schedule_idle_locked()

    def handle_sig(_signum, _frame):
        stop_event.set()

    signal.signal(signal.SIGTERM, handle_sig)
    signal.signal(signal.SIGINT, handle_sig)

    poll_interval = min(0.1, max(0.01, idle_secs / 2.0))
    t = threading.Thread(target=srv.serve_forever, kwargs={"poll_interval": poll_interval}, daemon=True)
    t.start()
    stop_event.wait()
    srv.shutdown()
    srv.server_close()
    with lock:
        live = list(state["procs"])
    for p in live:
        stop_proc(p)
    with lock:
        begin_drain_locked()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
