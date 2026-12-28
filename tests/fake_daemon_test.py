"""Unit tests for tests/fake_daemon.py so removing isScriptFile from production
leaves every shell-script fake adapter exercising the real daemon.sock protocol."""
import http.client
import json
import os
import socket
import subprocess
import sys
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
FAKE_DAEMON = ROOT / "tests/fake_daemon.py"
REAL_CORE = ROOT / "libexec/ccmorph-core"


class UnixHTTPConnection(http.client.HTTPConnection):
    def __init__(self, sock_path: str, timeout: float = 5.0):
        super().__init__("daemon", timeout=timeout)
        self.sock_path = sock_path

    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(self.timeout)
        self.sock.connect(self.sock_path)


def _wait_sock(sock_path: Path, deadline: float = 5.0):
    end = time.monotonic() + deadline
    while time.monotonic() < end:
        if sock_path.exists():
            try:
                conn = UnixHTTPConnection(str(sock_path), timeout=1.0)
                conn.request("GET", "/health")
                resp = conn.getresponse()
                resp.read()
                conn.close()
                if resp.status == 200:
                    return
            except OSError:
                pass
        time.sleep(0.05)
    raise AssertionError(f"fake_daemon did not listen on {sock_path}")


def test_fake_daemon_serves_health_lease_and_drain(tmp_path):
    state = tmp_path / "state"
    state.mkdir()
    fake_core = tmp_path / "fake-core"
    fake_core.write_text(
        "#!/bin/sh\n"
        "if [ \"$2\" = native ]; then echo 'NATIVE=1'; exit 0; fi\n"
        "if [ \"$2\" = refuse ]; then echo 'EXIT=bad model'; exit 1; fi\n"
        "echo 'PORT=45123'\n"
        "trap 'exit 0' TERM INT\n"
        "while :; do sleep 0.2; done\n"
    )
    fake_core.chmod(0o755)

    proc = subprocess.Popen(
        [sys.executable, str(FAKE_DAEMON), str(fake_core), str(REAL_CORE), "--state-dir", str(state)],
        stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
    )
    try:
        import fake_daemon
        sock_path = Path(fake_daemon.daemon_socket_path(str(state)))
        _wait_sock(sock_path)

        # 1. Health check
        c = UnixHTTPConnection(str(sock_path))
        c.request("GET", "/health")
        r = c.getresponse()
        health = json.loads(r.read())
        c.close()
        assert r.status == 200
        assert health["pid"] == proc.pid
        assert health["draining"] is False

        # 2. Live port lease + /sessions visibility
        lease_conn = UnixHTTPConnection(str(sock_path), timeout=5.0)
        body = json.dumps({"profile": "gw", "model": "gpt-6", "role": "session", "launcher_pid": os.getpid()})
        lease_conn.request("POST", "/lease", body=body, headers={"Content-Type": "application/json"})
        lease_resp = lease_conn.getresponse()
        first_line = lease_resp.fp.readline()
        lr = json.loads(first_line)
        assert lr["ok"] is True and lr["port"] == "45123" and lr["pid"] > 0

        c = UnixHTTPConnection(str(sock_path))
        c.request("GET", "/sessions")
        sess = json.loads(c.getresponse().read())
        c.close()
        assert sess["sessions"].get(str(os.getpid())) == "gw"
        lease_resp.close()
        lease_conn.close()
        # Closing the lease stream must reap the adapter child process promptly.
        deadline = time.monotonic() + 3.0
        while time.monotonic() < deadline:
            try:
                os.kill(lr["pid"], 0)
            except ProcessLookupError:
                break
            time.sleep(0.05)
        else:
            raise AssertionError(f"adapter child {lr['pid']} outlived closed lease")

        # 3. Native lease
        c = UnixHTTPConnection(str(sock_path))
        c.request("POST", "/lease", body=json.dumps({"profile": "native"}), headers={"Content-Type": "application/json"})
        r_nat = c.getresponse()
        lr_nat = json.loads(r_nat.readline())
        c.close()
        assert lr_nat["ok"] is True and lr_nat["native"] is True

        # 4. Refused lease
        c = UnixHTTPConnection(str(sock_path))
        c.request("POST", "/lease", body=json.dumps({"profile": "refuse"}), headers={"Content-Type": "application/json"})
        lr_ref = json.loads(c.getresponse().read())
        c.close()
        assert lr_ref["ok"] is False and lr_ref["refused"] is True and lr_ref["error"] == "bad model"

        # 5. Drain shuts daemon down cleanly
        c = UnixHTTPConnection(str(sock_path))
        c.request("POST", "/drain", body="{}", headers={"Content-Type": "application/json"})
        r = c.getresponse()
        r.read()
        c.close()
        assert r.status == 200
        assert proc.wait(timeout=5) == 0
    finally:
        if proc.poll() is None:
            proc.terminate()
            proc.wait(timeout=5)
