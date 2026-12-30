"""Unit tests for tests/fake_daemon.py so removing isScriptFile from production
leaves every shell-script fake adapter exercising the real daemon.sock protocol."""
import json
import os
import subprocess
import sys
from pathlib import Path

from support import HANG_TIMEOUT, UnixHTTPConnection, wait_until, write_fake_core

ROOT = Path(__file__).resolve().parents[1]
FAKE_DAEMON = ROOT / "tests/fake_daemon.py"
REAL_CORE = ROOT / "libexec/ccmorph-core"


def _health_ready(sock_path: Path) -> bool:
    if not sock_path.exists():
        return False
    try:
        conn = UnixHTTPConnection(str(sock_path), timeout=HANG_TIMEOUT)
        conn.request("GET", "/health")
        resp = conn.getresponse()
        resp.read()
        conn.close()
        return resp.status == 200
    except OSError:
        return False


def _wait_sock(sock_path: Path):
    assert wait_until(lambda: _health_ready(sock_path), HANG_TIMEOUT), (
        f"fake_daemon did not listen on {sock_path}"
    )


def test_fake_daemon_serves_health_lease_and_drain(tmp_path):
    state = tmp_path / "state"
    state.mkdir()
    fake_core = write_fake_core(tmp_path, "45123")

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
        lease_conn = UnixHTTPConnection(str(sock_path), timeout=HANG_TIMEOUT)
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
        def _reaped() -> bool:
            try:
                os.kill(lr["pid"], 0)
                return False
            except ProcessLookupError:
                return True

        assert wait_until(_reaped, HANG_TIMEOUT), f"adapter child {lr['pid']} outlived closed lease"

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
        assert proc.wait(timeout=HANG_TIMEOUT) == 0
    finally:
        if proc.poll() is None:
            proc.terminate()
            proc.wait(timeout=HANG_TIMEOUT)


def test_fake_daemon_honors_idle_secs_override_and_ver_tag(tmp_path):
    import time

    state = tmp_path / "state"
    state.mkdir()
    fake_core = write_fake_core(tmp_path, "45124")
    env = os.environ.copy()
    env["CCMORPH_TEST_FAKE_DAEMON_IDLE_SECS"] = "0.05"

    proc = subprocess.Popen(
        [sys.executable, str(FAKE_DAEMON), str(fake_core), "ver:0.0.0-test", "--state-dir", str(state)],
        stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, env=env,
    )
    try:
        import fake_daemon
        sock_path = Path(fake_daemon.daemon_socket_path(str(state)))
        _wait_sock(sock_path)

        c = UnixHTTPConnection(str(sock_path), timeout=HANG_TIMEOUT)
        c.request("GET", "/health")
        health = json.loads(c.getresponse().read())
        c.close()
        assert health["version"] == "0.0.0-test"

        # Pre-first-lease idle must not drain before the client takes its first
        # lease even when post-lease idle is 50ms.
        time.sleep(0.1)

        c = UnixHTTPConnection(str(sock_path), timeout=HANG_TIMEOUT)
        c.request("POST", "/lease", body=json.dumps({"profile": "native"}), headers={"Content-Type": "application/json"})
        r_nat = c.getresponse()
        lr_nat = json.loads(r_nat.readline())
        c.close()
        assert lr_nat["ok"] is True

        assert proc.wait(timeout=HANG_TIMEOUT) == 0
    finally:
        if proc.poll() is None:
            proc.terminate()
            proc.wait(timeout=HANG_TIMEOUT)
