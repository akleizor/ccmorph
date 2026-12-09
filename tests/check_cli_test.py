"""`ccmorph check` against a dead custom endpoint (issue #1298).

The plain line printed the route token as if it named the provider contacted
("refused on anthropic") and an "HTTP 0" status that was never received — on a
profile whose endpoint is a dead localhost URL, both read as lies about who was
called and what answered. The line now names the protocol dialect, says nothing
about a status when no response arrived, and lets the transport cause stand;
the --json contract (five fields, status 0, the cause in note) is unchanged.
"""
import json
import re
import socket
import subprocess
from pathlib import Path

from support import HANG_TIMEOUT

ROOT = Path(__file__).resolve().parents[1]
CANARY = "{{SECRET_7kq2xw4m8zt3}}"


def bind_dead_port():
    """A TCP socket bound to a loopback port and never listened on. Every
    connect to it is refused by the kernel, so both runs face the issue's
    transport failure — no hardcoded port, no host service behind it, and no
    close/rebind race that could turn the refusal into an answer."""
    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    sock.bind(("127.0.0.1", 0))
    return sock, sock.getsockname()[1]


def dead_endpoint_env(tmp_path, port):
    state = tmp_path / "state"
    state.mkdir()
    (tmp_path / "home").mkdir()
    (tmp_path / "xdg").mkdir()
    (tmp_path / "tmp").mkdir()
    (state / "typo.conf").write_text(
        "type=apikey\napi_key=" + CANARY + "\n"
        "base_url=http://127.0.0.1:" + str(port) + "/v1\nmodel=claude-sonnet-5\n")
    # A fresh env, not the runner's: env is a tool too, so no proxy, profile
    # or credential override may steer the probe or print a word into the
    # line under test.
    return {"HOME": str(tmp_path / "home"), "XDG_CONFIG_HOME": str(tmp_path / "xdg"),
            "PATH": "/usr/bin:/bin", "TMPDIR": str(tmp_path / "tmp"),
            "CCMORPH_STATE_DIR": str(state), "CCMORPH_LIB_DIR": str(ROOT / "lib"),
            "LC_ALL": "C"}


def run_check(env, *flags):
    return subprocess.run([str(ROOT / "bin/ccmorph"), "check", "typo", "claude-sonnet-5", *flags],
                          input="", text=True, capture_output=True, env=env, timeout=HANG_TIMEOUT)


def test_check_dead_custom_endpoint(tmp_path):
    sock, port = bind_dead_port()
    env = dead_endpoint_env(tmp_path, port)
    try:
        plain = run_check(env)
        js = run_check(env, "--json")
    finally:
        sock.close()

    assert plain.returncode == 1, plain.stdout + plain.stderr
    assert js.returncode == 1, js.stdout + js.stderr

    # Plain: the dialect is named as a dialect, the transport cause stands,
    # and no HTTP status is printed for a response that never arrived.
    assert re.fullmatch(
        r"typo claude-sonnet-5: refused \(anthropic dialect, \d+ ms\): "
        r"dial tcp 127\.0\.0\.1:\d+: connect: connection refused\n",
        plain.stdout), plain.stdout
    assert "HTTP" not in plain.stdout + plain.stderr, plain.stdout + plain.stderr
    assert CANARY not in plain.stdout + plain.stderr

    # --json: the same five fields and the same cause; its status 0 is the
    # contract's own sentinel and stays untouched.
    got = json.loads(js.stdout)
    assert set(got) == {"ok", "route", "status", "ms", "note"}, js.stdout
    assert got["ok"] is False, js.stdout
    assert got["route"] == "anthropic", js.stdout
    assert got["status"] == 0, js.stdout
    assert isinstance(got["ms"], int) and not isinstance(got["ms"], bool) and got["ms"] >= 0, js.stdout
    assert re.fullmatch(r"dial tcp 127\.0\.0\.1:\d+: connect: connection refused", got["note"]), js.stdout
    assert CANARY not in js.stdout + js.stderr
