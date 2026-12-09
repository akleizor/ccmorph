#!/usr/bin/env python3
"""`ccmorph-rc TARGET --health-switch --from SOURCE --as ACCOUNT` (issue #1303).

The MacBook report could not say which endpoint had ever answered a turn, and
nothing on the machine could answer it either: the switch file says what was
asked, `served.<pid>.json` counts edge-wide, and a 200 proves only that someone
replied. These tests run the operator's preflight for real — a real edge proxy
(the Go core), real `--switch --session` subprocesses, a real bounded Messages
POST through an explicit loopback CONNECT, TLS on the edge CA alone — against
fake Messages gateways on loopback. What they refuse to fake is the proving
itself: the reply counts only with `X-Ccmorph-Health-Verdict` stamped by this
edge with the exact id and word the probe demanded.
"""

from __future__ import annotations

import json
import os
import runpy
import shutil
import socket
import subprocess
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from types import SimpleNamespace

import pytest

from support import CORE, HANG_TIMEOUT, HERMETIC_TOOLS, needs_loopback, needs_shim, path_without, wait_until

REPO = Path(__file__).resolve().parent.parent
RC = str(REPO / "addons" / "remote-control" / "ccmorph-rc")

# One fake Messages gateway per profile, each with its own key. MODES picks how
# a marker answers /v1/messages: normally, with a 500, with a non-JSON body, or
# by stalling past the probe's own clock. Captures and GET hits are stamped with
# a generation so one test never reads another's leftover arrival.
MODES = {"edge": "ok", "src": "ok", "dst": "ok"}
POSTS: list = []          # (generation, marker, headers, body)
GETS: list = []           # (generation, marker)
GEN = [0]
LOCK = threading.Lock()
ERROR_CANARY = "RAW-ENDPOINT-CANARY"
CHILD_CANARY = "RAW_CHILD_CANARY"
POISON = "INHERITED-POISON-KEY"      # a credential the caller owns and must never see flow


class Gateway(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    marker = "gw"

    def log_message(self, *a):
        pass

    def _json(self, code, obj):
        payload = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("content-type", "application/json")
        self.send_header("content-length", str(len(payload)))
        if getattr(self, "first_party_reply", False):
            self.send_header("anthropic-organization-id", "org-fixture")
        self.end_headers()
        self.wfile.write(payload)

    def do_GET(self):
        with LOCK:
            GETS.append((GEN[0], self.marker))
        self._json(200, {"data": [{"id": "m-" + self.marker, "object": "model"}]})

    def do_POST(self):
        raw = self.rfile.read(int(self.headers.get("content-length") or 0))
        is_probe = self.headers.get("X-Claude-Code-Session-Id", "").startswith("ccmorph-health-")
        mode = MODES[self.marker] if is_probe else "ok"
        with LOCK:
            POSTS.append((GEN[0], self.marker, dict(self.headers), raw))
        self.first_party_reply = mode == "unproved"
        if mode == "slow":
            time.sleep(25)                     # past the probe's 20s, inside the run's own budget
        if mode == "500":
            self._json(500, {"type": "error", "error": {"type": "overloaded_error", "message": ERROR_CANARY}})
            return
        if mode == "junk":
            payload = b"not a messages reply"
            self.send_response(200)
            self.send_header("content-type", "application/json")
            self.send_header("content-length", str(len(payload)))
            self.end_headers()
            self.wfile.write(payload)
            return
        if mode == "empty":
            self._json(200, {"type": "message", "content": []})
            return
        self._json(200, {"type": "message", "role": "assistant", "id": "msg_" + self.marker,
                         "model": json.loads(raw or b"{}").get("model", ""),
                         "content": [{"type": "text", "text": "reply-" + self.marker}],
                         "usage": {"input_tokens": 1, "output_tokens": 1}})


def _serve(marker):
    srv = ThreadingHTTPServer(("127.0.0.1", 0), type("G", (Gateway,), {"marker": marker}))
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    return srv


@pytest.fixture(scope="module")
def rig(tmp_path_factory):
    """A machine-shaped state dir: one account profile, three endpoint profiles
    on fake gateways, a `ccmorph`/`claude` PATH, poisoned proxy variables (the
    probe must reach the edge by an explicit CONNECT, not by what the shell
    exported) and a poisoned credential (nothing may leak it)."""
    root = tmp_path_factory.mktemp("rc-health-switch")
    state, bin_, home = root / "state", root / "bin", root / "home"
    state.mkdir()
    bin_.mkdir()
    (bin_ / "ccmorph").symlink_to(CORE)
    (bin_ / "claude").write_text("#!/bin/sh\necho fake-claude\n")
    (bin_ / "claude").chmod(0o755)
    (bin_ / "security").write_text("#!/bin/sh\nexit 1\n")
    (bin_ / "security").chmod(0o755)
    servers = {}
    for marker in ("edge", "src", "dst"):
        servers[marker] = _serve(marker)
    (state / "acct.conf").write_text("type=sub\nemail=a@b.c\n")
    (state / "acct2.conf").write_text("type=apikey\nbase_url=http://127.0.0.1:9\napi_key=K\n")
    for name, marker, key in (("edgegw", "edge", "KEY-EDGE"),
                              ("srcp", "src", "KEY-SRC"), ("dstp", "dst", "KEY-DST")):
        (state / f"{name}.conf").write_text(
            f"type=apikey\nbase_url=http://127.0.0.1:{servers[marker].server_address[1]}\n"
            f"api_key={key}\nmodel=m-{marker}\n")
    env = {k: v for k, v in os.environ.items()
           if not k.startswith(("CCMORPH_", "CLAUDE_", "ANTHROPIC_", "RC_"))}
    env.update(HOME=str(home), XDG_CONFIG_HOME=str(root / "xdg"), CCMORPH_STATE_DIR=str(state),
               CCMORPH_LIB_DIR=str(REPO / "lib"),
               PATH=str(bin_) + os.pathsep + path_without("security", "claude", "ccmorph", *HERMETIC_TOOLS),
               ANTHROPIC_API_KEY=POISON)
    for key in ("HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"):
        env[key] = env[key.lower()] = "http://127.0.0.1:1"
    env["NO_PROXY"] = env["no_proxy"] = "localhost,127.0.0.1,::1"
    assert shutil.which("security", path=env["PATH"]) == str(bin_ / "security")
    yield {"state": state, "env": env, "root": root}
    for srv in servers.values():
        srv.shutdown()
        srv.server_close()


@pytest.fixture
def fresh(rig):
    """A generation per test: captures below filter on it, so a late arrival
    from an earlier run cannot satisfy (or sink) this one. An edge left dying by
    a previous test is waited out and its record removed, so each test starts
    from "no live edge" — the health run's own rule, never a fixture's hope."""
    GEN[0] += 1
    for m in MODES:
        MODES[m] = "ok"
    state = rig["state"]
    for f in sessions_dir(state).glob("*") if sessions_dir(state).exists() else ():
        f.unlink()
    bridge = state / "profiles" / ".rc-bridge" / "edges"
    for rec in bridge.glob("*.json"):
        try:
            port = int(json.loads(rec.read_text())["port"])
        except (OSError, ValueError, KeyError):
            port = None
        if port is not None:
            def silent():
                try:
                    socket.create_connection(("127.0.0.1", port), timeout=HANG_TIMEOUT).close()
                    return False
                except OSError:
                    return True
            assert wait_until(silent, HANG_TIMEOUT), "an edge from an earlier test still answers"
        rec.unlink()
    yield


def posts(marker):
    with LOCK:
        return [p for g, m, h, b in POSTS if g == GEN[0] and m == marker for p in [(h, b)]]


def edge_up(rig, route="edgegw"):
    """Start this machine's one shared edge and wait for its published record,
    exactly as the supervisor would; the health run must find and use it, never
    start its own."""
    # Let the real edge pick an ephemeral port, not its production fixed port
    # which all xdist workers would otherwise try to bind for the same profile.
    launch = """import runpy, sys
main = runpy.run_path(sys.argv[1])["main"]
main.__globals__["edge_port"] = lambda route: 0
main(sys.argv[2:])
"""
    proc = subprocess.Popen([sys.executable, "-c", launch, RC, route, "--edge", "--as", "acct"],
                            env=rig["env"], stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    rec_path = rig["state"] / "profiles" / ".rc-bridge" / "edges" / f"{route}.json"

    def ready():
        if proc.poll() is not None:
            raise AssertionError("edge died: " + (proc.stderr.read() or "")[-3000:])
        return rec_path.exists()

    try:
        assert wait_until(ready, HANG_TIMEOUT), "edge did not publish its record"
        return proc, json.loads(rec_path.read_text())
    except BaseException:
        proc.terminate()
        proc.wait(timeout=HANG_TIMEOUT)
        raise


def run_rc(rig, *args, timeout=HANG_TIMEOUT):
    return subprocess.run([sys.executable, RC, *args], env=rig["env"], capture_output=True,
                          text=True, timeout=timeout)


def sessions_dir(state):
    """Where the edge's proxies read per-session words: under the bridge state,
    not under the state root the environment variable names."""
    return state / "profiles" / ".rc-bridge" / "sessions"


def probe_ids(state):
    return [p.name for p in sessions_dir(state).glob("ccmorph-health-*")]


@pytest.mark.timeout(300)
@needs_shim
@needs_loopback
@pytest.mark.usefixtures("fresh")
def test_the_health_switch_proves_both_endpoints_answered_its_own_session(rig):
    edge, rec = edge_up(rig)
    try:
        operator = sessions_dir(rig["state"]) / "cse_operator"
        operator.parent.mkdir(parents=True, exist_ok=True)
        operator.write_bytes(b"dstp\n")            # a person's real session word
        inference = operator.parent.parent / "inference"
        inference.write_bytes(b"route\n")
        before = inference.read_bytes(), operator.read_bytes()
        out = run_rc(rig, "dstp", "--health-switch", "--from", "srcp", "--as", "acct")
        assert out.returncode == 0, out.stderr[-4000:]
        assert "health switch ok" in out.stderr
        assert f"edge {rec['pid']}" in out.stderr  # named by the very record it re-proved

        def probes(marker):
            # Only the run's own requests carry the reserved session id: the
            # sidecar's model verification is an "hi" POST of its own at every
            # gateway, and it must not count either way.
            return [(h, b) for h, b in posts(marker)
                    if any(k.lower() == "x-claude-code-session-id" and v.startswith("ccmorph-health-")
                           for k, v in h.items())]
        for marker in ("edge", "src", "dst"):
            assert len(posts(marker)) == (2 if marker in ("src", "dst") else 1), \
                f"{marker}: {posts(marker)}"   # its verification, and (src, dst) exactly one probe
        src, dst = probes("src"), probes("dst")
        assert len(src) == len(dst) == 1
        for (hdrs, body), key, word in ((src[0], "KEY-SRC", "srcp"), (dst[0], "KEY-DST", "dstp")):
            assert word.encode() in body           # this phase's own prompt reached this backend
            assert any(key in v for v in hdrs.values())      # answered with its own key
            assert POISON not in json.dumps([hdrs, body.decode("utf-8", "replace")])
            lower = {k.lower() for k in hdrs}
            assert "x-ccmorph-health-expect" not in lower     # stripped before forwarding
            assert "x-ccmorph-health-verdict" not in lower    # the endpoint never saw or set it
        assert not probes("edge")                  # no fallback: the route itself answered nothing
        assert not probe_ids(rig["state"])       # only the generated word, and it is gone
        assert operator.read_bytes() == b"dstp\n"             # the operator's word untouched
        assert (inference.read_bytes(), operator.read_bytes()) == before
    finally:
        edge.terminate()
        edge.wait(timeout=HANG_TIMEOUT)


@pytest.mark.timeout(300)
@needs_shim
@needs_loopback
@pytest.mark.usefixtures("fresh")
def test_a_500_from_the_target_backend_cannot_print_success(rig):
    MODES["dst"] = "500"
    edge, _ = edge_up(rig)
    try:
        out = run_rc(rig, "dstp", "--health-switch", "--from", "srcp", "--as", "acct")
        assert out.returncode != 0
        assert "health switch ok" not in out.stderr + out.stdout
        assert "FAIL phase=target: the endpoint did not return 2xx" in out.stderr
        assert any(b"ccmorph health switch probe dstp" in body for _, body in posts("dst"))
        assert ERROR_CANARY not in out.stdout + out.stderr
        assert not probe_ids(rig["state"])       # cleaned up anyway
    finally:
        edge.terminate()
        edge.wait(timeout=HANG_TIMEOUT)


@pytest.mark.timeout(300)
@needs_shim
@needs_loopback
@pytest.mark.usefixtures("fresh")
@pytest.mark.parametrize("mode,reason", [("junk", "could not be read"), ("empty", "not a Messages answer")])
def test_a_reply_that_is_not_a_messages_answer_cannot_print_success(rig, mode, reason):
    MODES["dst"] = mode
    edge, _ = edge_up(rig)
    try:
        out = run_rc(rig, "dstp", "--health-switch", "--from", "srcp", "--as", "acct")
        assert out.returncode != 0
        assert "health switch ok" not in out.stderr + out.stdout
        assert "FAIL phase=target" in out.stderr
        assert reason in out.stderr
        assert any(b"ccmorph health switch probe dstp" in body for _, body in posts("dst"))
        assert not probe_ids(rig["state"])
    finally:
        edge.terminate()
        edge.wait(timeout=HANG_TIMEOUT)


@pytest.mark.timeout(300)
@needs_shim
@needs_loopback
@pytest.mark.usefixtures("fresh")
def test_a_stalled_backend_ends_at_the_probes_own_clock_not_the_run(rig):
    MODES["dst"] = "slow"
    edge, _ = edge_up(rig)
    try:
        started = time.monotonic()
        out = run_rc(rig, "dstp", "--health-switch", "--from", "srcp", "--as", "acct")
        assert out.returncode != 0
        assert "health switch ok" not in out.stderr
        assert "FAIL phase=target" in out.stderr
        assert any(b"ccmorph health switch probe dstp" in body for _, body in posts("dst"))
        assert any(reason in out.stderr for reason in ("probe request failed", "time budget expired"))
        assert time.monotonic() - started < 140       # and the run's 150s budget held it under
        assert not probe_ids(rig["state"])
    finally:
        edge.terminate()
        edge.wait(timeout=HANG_TIMEOUT)


@needs_shim
@needs_loopback
@pytest.mark.usefixtures("fresh")
def test_the_run_refuses_without_a_live_edge_and_starts_none(rig):
    out = run_rc(rig, "dstp", "--health-switch", "--from", "srcp", "--as", "acct", timeout=HANG_TIMEOUT)
    assert out.returncode != 0
    assert "FAIL phase=edge" in out.stderr
    assert "health switch ok" not in out.stderr
    # Not one of the core's helpers ran against the edge route's gateway: starting
    # an edge here would have tested a machine the phone does not use.
    assert [g for g, m in GETS if g == GEN[0] and m == "edge"] == []
    assert not (rig["state"] / "profiles" / ".rc-bridge" / "edges" / "edgegw.json").exists()


@pytest.mark.parametrize("args,expect", [
    (("dstp", "--health-switch", "--from", "srcp"), "needs --as"),
    (("dstp", "--health-switch", "--as", "acct"), "needs --from"),
    (("dstp", "--health-switch", "--from", "dstp", "--as", "acct"), "other than the target"),
    (("dstp", "--health-switch", "--from", "nosuch", "--as", "acct"), "phase=setup"),
    (("acct", "--health-switch", "--from", "srcp", "--as", "acct"), "phase=setup"),
    (("dstp", "--health-switch", "--from", "srcp", "--as", "acct2"), "phase=setup"),
    (("dstp", "--health-switch", "--from", "srcp", "--as", "acct", "--edge"), "runs alone"),
    (("dstp", "--health-switch", "--from", "srcp", "--as", "acct", "--unswitch", "cse_operator"),
     "runs alone"),
])
@needs_shim
@needs_loopback
@pytest.mark.usefixtures("fresh")
def test_the_run_refuses_before_touching_anything(rig, args, expect):
    operator = sessions_dir(rig["state"]) / "cse_operator"
    operator.parent.mkdir(parents=True, exist_ok=True)
    operator.write_bytes(b"dstp\n")
    out = run_rc(rig, *args, timeout=HANG_TIMEOUT)
    assert operator.read_bytes() == b"dstp\n"
    assert out.returncode != 0
    assert expect in out.stderr + out.stdout
    assert "health switch ok" not in out.stderr
    assert not probe_ids(rig["state"])


@pytest.mark.timeout(300)
@needs_shim
@needs_loopback
@pytest.mark.usefixtures("fresh")
@pytest.mark.parametrize("replace_at", ["source", "cleanup"])
def test_an_edge_replaced_mid_run_stops_the_run_from_succeeding(rig, replace_at):
    """Replace the singleton with a live edge during switching or cleanup."""
    edge, rec = edge_up(rig)
    try:
        other, other_rec = edge_up(rig, "srcp")
        try:
            records = rig["state"] / "profiles" / ".rc-bridge" / "edges"
            candidate = records / "srcp.json"
            saved = candidate.with_suffix(".standby")
            candidate.rename(saved)
            assert rec["pid"] != other_rec["pid"]
            launch = """import runpy, sys
main = runpy.run_path(sys.argv[1])["main"]
g = main.__globals__
probe = g["health_probe"]
child = g["health_child"]
def replace():
    (g["EDGES"] / "edgegw.json").unlink()
    (g["EDGES"] / "srcp.standby").rename(g["EDGES"] / "srcp.json")
def on_probe(edge, hid, word, phase, deadline):
    probe(edge, hid, word, phase, deadline)
    if phase == "source" and sys.argv[2] == "source":
        replace()
def on_child(args, phase, *rest):
    child(args, phase, *rest)
    if phase == "cleanup" and sys.argv[2] == "cleanup":
        replace()
g.update(health_probe=on_probe, health_child=on_child)
main(sys.argv[3:])
"""
            out = subprocess.run([sys.executable, "-c", launch, RC, replace_at,
                                  "dstp", "--health-switch", "--from", "srcp", "--as", "acct"],
                                 env=rig["env"], capture_output=True, text=True, timeout=HANG_TIMEOUT)
            assert out.returncode != 0
            assert "health switch ok" not in out.stderr
            assert "FAIL phase=edge: the live shared edge changed" in out.stderr
            assert not probe_ids(rig["state"])
            assert bool(posts("dst")) == (replace_at == "cleanup")
            assert edge.poll() is None and other.poll() is None
        finally:
            other.terminate()
            other.wait(timeout=HANG_TIMEOUT)
    finally:
        edge.terminate()
        edge.wait(timeout=HANG_TIMEOUT)


@needs_shim
@needs_loopback
@pytest.mark.usefixtures("fresh")
def test_health_refuses_two_live_edges(rig):
    edge, _ = edge_up(rig)
    try:
        other, _ = edge_up(rig, "srcp")
        try:
            out = run_rc(rig, "dstp", "--health-switch", "--from", "srcp", "--as", "acct")
            assert out.returncode != 0
            assert "FAIL phase=edge" in out.stderr
            assert not probe_ids(rig["state"])
        finally:
            other.terminate()
            other.wait(timeout=HANG_TIMEOUT)
    finally:
        edge.terminate()
        edge.wait(timeout=HANG_TIMEOUT)


@needs_shim
@needs_loopback
@pytest.mark.usefixtures("fresh")
@pytest.mark.parametrize("replace_on_recheck", [False, True])
def test_health_refuses_substituted_source_word(rig, replace_on_recheck):
    edge, _ = edge_up(rig)
    try:
        # Hand a third endpoint to the edge, so its substituted word really
        # would answer 200 with its own valid proof if the probe demanded it.
        (rig["state"] / "other.conf").write_bytes((rig["state"] / "dstp.conf").read_bytes())
        hand = run_rc(rig, "other", "--switch", "--session", "cse_operator", "--as", "acct")
        assert hand.returncode == 0, hand.stderr
        launch = """import runpy, sys
main = runpy.run_path(sys.argv[1])["main"]
g = main.__globals__
child = g["health_child"]
identity = g["health_identity"]
word_path = None
def land(args, *a):
    global word_path
    child(args, *a)
    if args[0] == "srcp":
        word_path = g["STATE"] / "sessions" / args[3]
        if sys.argv[2] == "False":
            word_path.write_text("other\\n")
def recheck(*a):
    if word_path is not None and sys.argv[2] == "True":
        word_path.write_text("other\\n")
    return identity(*a)
g.update(health_child=land, health_identity=recheck)
main(sys.argv[3:])
"""
        out = subprocess.run([sys.executable, "-c", launch, RC, str(replace_on_recheck),
                              "dstp", "--health-switch", "--from", "srcp", "--as", "acct"],
                             env=rig["env"], capture_output=True, text=True, timeout=HANG_TIMEOUT)
        assert out.returncode != 0, out.stderr
        assert "FAIL phase=source: the landed session word did not match" in out.stderr
        assert "health switch ok" not in out.stderr
        assert sessions_dir(rig["state"]).joinpath("cse_operator").read_bytes() == b"other\n"
        assert not probe_ids(rig["state"])
        assert not any(b"ccmorph health switch probe" in body for _, body in posts("dst"))
    finally:
        edge.terminate()
        edge.wait(timeout=HANG_TIMEOUT)


@needs_shim
@needs_loopback
@pytest.mark.usefixtures("fresh")
def test_health_hides_profile_and_failed_switch_diagnostics(rig):
    bad = rig["state"] / f"{CHILD_CANARY}.conf"
    bad.write_text("type=not_a_profile_type\n")
    invalid = run_rc(rig, "dstp", "--health-switch", "--from", CHILD_CANARY, "--as", "acct")
    assert invalid.returncode != 0
    assert "FAIL phase=setup" in invalid.stderr
    assert CHILD_CANARY not in invalid.stdout + invalid.stderr
    edge, _ = edge_up(rig)
    try:
        conf = bad
        conf.write_text("type=apikey\napi_key=synthetic-key\nbase_url=http://127.0.0.1:1\n")
        raw = run_rc(rig, conf.stem, "--switch", "--session", "cse_operator", "--as", "acct")
        assert raw.returncode != 0
        assert "adapter exited without a port" in raw.stderr
        out = run_rc(rig, "dstp", "--health-switch", "--from", conf.stem, "--as", "acct")
        assert out.returncode != 0
        assert "FAIL phase=source: the switch command failed" in out.stderr
        assert raw.stderr.strip() not in out.stdout + out.stderr
        assert not probe_ids(rig["state"])
    finally:
        edge.terminate()
        edge.wait(timeout=HANG_TIMEOUT)


@pytest.mark.parametrize("hang_cleanup", [False, True])
def test_health_reserves_cleanup_time_and_reaps_owned_children(tmp_path, hang_cleanup):
    main = runpy.run_path(RC)["main"]
    g = main.__globals__
    clock = [0.0]
    children = []
    word = tmp_path / "sessions" / ("ccmorph-health-" + "ab" * 16)
    word.parent.mkdir()

    class Child:
        def __init__(self, args, **kwargs):
            assert kwargs["stderr"] == subprocess.DEVNULL
            self.cleanup = args[2] == "--unswitch"
            self.returncode = None
            self.actions = []
            if self.cleanup:
                assert args[3:] == [word.name]
                assert children[-1].returncode == -9
            else:
                assert args[2:6] == ["srcp", "--switch", "--session", word.name]
                word.write_text("srcp\n")
            children.append(self)

        def wait(self, timeout):
            self.actions.append(("wait", timeout))
            if self.returncode is not None:
                return self.returncode
            if self.cleanup and not hang_cleanup:
                word.unlink()
                self.returncode = 0
                return 0
            clock[0] += timeout
            raise subprocess.TimeoutExpired("fake-owned-child", timeout)

        def poll(self):
            return self.returncode

        def terminate(self):
            self.actions.append(("TERM", None))

        def kill(self):
            self.actions.append(("KILL", None))
            self.returncode = -9

    def fields(name, field, **kwargs):
        # Spend setup time before either switch starts; it counts against the
        # same budget, so the first switch has only ten seconds to wait.
        clock[0] += 100 / 3
        return {field: "sub" if name == "acct" else "apikey"}

    g.update(time=SimpleNamespace(monotonic=lambda: clock[0]), STATE=tmp_path,
             os=SimpleNamespace(urandom=lambda n: bytes.fromhex("ab" * n)),
             profile_fields=fields, health_identity=lambda _: g["HealthEdge"](1, "start", 2, "edge", "ca", b"pem"),
             subprocess=SimpleNamespace(Popen=Child, DEVNULL=subprocess.DEVNULL,
                                        TimeoutExpired=subprocess.TimeoutExpired))
    with pytest.raises(g["HealthFailure"]) as failed:
        g["health_run"]("srcp", "dstp", "acct")
    assert [child.cleanup for child in children] == [False, True]
    assert children[0].actions == [("wait", pytest.approx(10)), ("TERM", None),
                                   ("wait", pytest.approx(4)), ("KILL", None), ("wait", pytest.approx(1))]
    assert children[1].actions[0] == ("wait", 30)
    assert failed.value.phase == ("cleanup" if hang_cleanup else "source")
    assert clock[0] <= 150
    assert word.exists() == hang_cleanup
    if hang_cleanup:
        assert children[1].actions[-2:] == [("KILL", None), ("wait", pytest.approx(1))]


@needs_shim
@needs_loopback
@pytest.mark.usefixtures("fresh")
def test_health_can_start_on_the_live_edges_own_route(rig):
    edge, _ = edge_up(rig)
    try:
        out = run_rc(rig, "dstp", "--health-switch", "--from", "edgegw", "--as", "acct")
        assert out.returncode == 0, out.stderr
        assert "health switch ok" in out.stderr
        assert any(b"ccmorph health switch probe route" in body for _, body in posts("edge"))
        assert any(b"ccmorph health switch probe dstp" in body for _, body in posts("dst"))
        assert not probe_ids(rig["state"])
    finally:
        edge.terminate()
        edge.wait(timeout=HANG_TIMEOUT)


@needs_shim
@needs_loopback
@pytest.mark.usefixtures("fresh")
def test_health_refuses_a_well_formed_200_without_route_proof(rig):
    MODES["dst"] = "unproved"
    edge, _ = edge_up(rig)
    try:
        out = run_rc(rig, "dstp", "--health-switch", "--from", "srcp", "--as", "acct")
        assert out.returncode != 0
        assert "health switch ok" not in out.stdout + out.stderr
        assert "FAIL phase=target: the reply lacked this probe's route proof" in out.stderr
        assert any(b"ccmorph health switch probe dstp" in body for _, body in posts("dst"))
        assert not probe_ids(rig["state"])
    finally:
        edge.terminate()
        edge.wait(timeout=HANG_TIMEOUT)
