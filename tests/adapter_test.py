#!/usr/bin/env python3
"""Tests for ccmorph-adapter against a stub endpoint.

No network: a stdlib HTTP server stands in for the gateway. Most serving tests
exercise the built-in translator directly; lifecycle and error-path tests install
a stub via CCMORPH_TRANSLATOR so the tests assert the adapter's own behaviour.
"""

from __future__ import annotations

import errno
import io
import json
import os
import re
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer, ThreadingHTTPServer
from pathlib import Path
from unittest import mock
from weakref import WeakKeyDictionary

import pytest

from support import (CORE, stub_core, FAKE_SERVER_NO_DNS, HANG_TIMEOUT, adapter_cmd,
                     needs_loopback, port_outside_the_ephemeral_pool, wait_until)

REPO = Path(__file__).resolve().parent.parent

# One model per dialect the adapter must distinguish, one stably dead, and one
# whose failure looks transient (an indeterminate verdict that must not be cached).
MODELS = ["m-anthropic", "m-responses", "m-noreason", "m-dead", "m-shaky",
          "m-reasoner", "m-always-reasoner"]


class Gateway(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    extra_models: list[str] = []
    # (status, body) when the whole gateway refuses every message — the
    # stand-ins of #375: an empty balance, a rate limit, a broken upstream.
    # None answers each request normally.
    message_refusal: tuple[int, dict] | None = None
    # True when /v1/messages answers 501 while the chat paths still work: a
    # chat-only gateway, for the dialect-fallback half of #375.
    messages_not_implemented = False
    # True when /v1/messages rejects any tool missing input_schema (matching a
    # strict non-first-party upstream) and answers valid requests with clean text.
    strict_tool_schema = False
    # Set when a stalled probe's client goes away.
    # `test_selected_launch_has_its_own_global_deadline` reads it instead of
    # racing the stall with a client timeout.
    stall_released = threading.Event()
    # Every arrival is stamped with the test generation ACCEPTING its
    # connection (see _GatewayServer). An adapter terminated mid-probe (#454:
    # the fixed-port test ends while its sweep is in flight) leaves request
    # bytes in the kernel's socket buffer, and a handler starved by a loaded
    # runner records them after the next test has begun — an arrival no
    # running test asked for. Only the stamp tells such a leftover from the
    # running test's own probe, and turn_window() fences the kernel's accept
    # queue before a window turns, so a connection still waiting there is
    # stamped with its own window rather than the next one.
    generation = 0
    # Held by the #454 regression tests only: a handler sits between reading a
    # /v1/messages request's head and recording it (read_started), until the
    # test releases it after turning the window — the starvation a loaded
    # runner causes, on demand, with no clock in the ordering.
    hold_reads = False
    read_started = threading.Event()
    read_release = threading.Event()

    def setup(self):
        super().setup()
        self.gen = ACCEPT_GEN.get(self.connection, Gateway.generation)

    def _drop(self, path, model):
        # An arrival of an earlier window: counted nowhere, logged for
        # attribution, and closed unanswered.
        self.close_connection = True
        STALE.append((path.split("?")[0], model, self.gen, Gateway.generation))

    def log_message(self, format, *args):  # noqa: A002
        pass

    def _json(self, code, obj):
        payload = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("content-type", "application/json")
        self.send_header("content-length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def do_GET(self):
        ids = list(MODELS) + list(Gateway.extra_models)
        payload = {"data": [{"id": i, "object": "model"} for i in ids]}
        xff = self.headers.get("X-Forwarded-For")
        # Record only at the moment of recording, atomically against the
        # next test's turn: reading the head can itself span the switch
        # (#454), and then this arrival belongs to the window that accepted
        # it, never to the one running now.
        with RECORD:
            if self.gen != Gateway.generation:
                self._drop(self.path, "")
                return
            XFF_SEEN.append(xff)
        self._json(200, payload)

    def do_POST(self):
        # No entry pre-check here: the body is read before any drop, so a
        # dropped arrival is always logged with the model really on it.
        if Gateway.hold_reads and self.path.startswith("/v1/messages"):
            # The loaded runner's starvation, held open for the regression
            # tests: the request is accepted and stamped, and the read below
            # completes only when the test releases it after the turn. No
            # clock: reaping a slow child and fencing the accept queue may
            # each fit inside the shared bound while their sum does not, and a
            # hold that expired would record in the window the turn then
            # clears — a correct drop reported as 'never dropped' (the gate's
            # finding). setUp and every holding test release it.
            Gateway.read_started.set()
            Gateway.read_release.wait()
        raw = self.rfile.read(int(self.headers.get("content-length") or 0))
        body = json.loads(raw or b"{}")
        model = body.get("model", "")
        # Decide at the moment of recording, not of reading: the next test's
        # window may have turned — and cleared the lists — while this handler
        # was still reading, the exact race of #454. The lock makes the check
        # and the appends one step against the turn; the accept-time stamp is
        # the whole decision.
        with RECORD:
            if self.gen != Gateway.generation:
                self._drop(self.path, model)
                return
            # What the upstream really received — path, headers (lowercased),
            # raw body — so a test can assert on the wire the shim produced.
            XFF_SEEN.append(self.headers.get("X-Forwarded-For"))
            UPSTREAM.append((self.path, {k.lower(): v for k, v in self.headers.items()}, raw))
            PROBES.append((self.path.split("?")[0], model))
        # A gateway-level refusal answers before any model-specific handling:
        # it is the account or the gateway saying no, whatever the model.
        if Gateway.message_refusal is not None:
            code, refusal = Gateway.message_refusal
            self._json(code, refusal)
            return
        # A 501 names an operation this gateway does not implement on this
        # path — a property of the path, not a refusal of the model, so the
        # dialect sweep must walk past it to the working API.
        if Gateway.messages_not_implemented and self.path.startswith("/v1/messages"):
            self._json(501, {"error": {"message":
                "Messages API not implemented; use chat completions"}})
            return

        def ok():
            self._json(200, {"type": "message", "role": "assistant",
                             "model": model, "content": [], "usage": {}})

        # A model whose probe never returns inside a reasonable time, so the
        # selected-model launch deadline has something real to fire against.
        if model == "m-stall":
            # Send no response, but stop waiting as soon as the deadline kills
            # the client. A fixed sleep blocks this shared server's next test.
            self.connection.settimeout(30)
            try:
                self.connection.recv(1)
            except TimeoutError:
                pass
            Gateway.stall_released.set()
            return

        # An id carrying JSON/YAML metacharacters, answering Anthropic cleanly:
        # without id validation it would reach the rendered config.
        if model.startswith("m-evil"):
            ok()
            return

        # A model whose every probe returns 503 looks transient, not dead: its
        # verdict is indeterminate and must not be cached, but it must not poison
        # the verdicts of the models that answered cleanly either.
        if model == "m-shaky":
            # A REAL 5xx body, with no status number anywhere in the text: what a
            # gateway actually sends. The adapter must call this indeterminate from
            # the numeric status alone. An earlier version matched "^5\d\d" against
            # the note, which no real 5xx body starts with, so genuinely transient
            # models were cached as permanently unusable.
            self._json(503, {"error_message": "no healthy upstream"})
            return

        if self.path.startswith("/v1/messages"):
            # The cap probe sends a large max_tokens; answer it the way a capped
            # model does so the adapter can read the number back.
            if body.get("max_tokens", 0) > 20000 and model == "m-anthropic":
                self._json(400, {"error": {"message":
                    "max_tokens is too large: 32000. This model supports at "
                    "most 8192 completion tokens."}})
                return
            # m-anthropic recycles tool_use ids (observed on a real gateway):
            # every tools-bearing probe gets the same deterministic id.
            if model == "m-anthropic" and body.get("tools"):
                if Gateway.strict_tool_schema:
                    for tool in body.get("tools") or []:
                        if isinstance(tool, dict) and "input_schema" not in tool:
                            self._json(400, {"code": 400, "msg": "client_error",
                                             "detailMsg": "gateway 400 client error",
                                             "error": {"type": "invalid_request_error",
                                                       "message": "body.tools.0.input_schema: Field required"}})
                            return
                    self._json(200, {"type": "message", "role": "assistant",
                                     "model": model,
                                     "content": [{"type": "text", "text": "clean reply"}],
                                     "usage": {}})
                    return
                self._json(200, {"type": "message", "role": "assistant",
                                 "model": model,
                                 "content": [{"type": "tool_use", "id": "Bash_0",
                                              "name": "probe_tool",
                                              "input": {"x": "1"}}],
                                 "usage": {}})
                return
            # m-reasoner thinks when omitted but accepts an explicit disabled
            # control. m-always-reasoner rejects disabled, so the adapter must
            # leave its native always-thinking behavior alone.
            if model in ("m-reasoner", "m-always-reasoner"):
                if (model == "m-always-reasoner"
                        and body.get("thinking", {}).get("type") == "disabled"):
                    self._json(400, {"error": {"message":
                        "This model always engages in thinking and cannot be disabled"}})
                    return
                self._json(200, {"type": "message", "role": "assistant",
                                 "model": model,
                                 "content": [{"type": "thinking",
                                              "thinking": "hmm"},
                                             {"type": "text", "text": "hi"}],
                                 "usage": {}})
                return
            ok() if model == "m-anthropic" else self._json(
                400, {"error": {"message": "MESSAGES_API not supported"}})
            return
        if self.path.startswith("/v1/responses"):
            ok() if model == "m-responses" else self._json(
                400, {"error": {"message": "no"}})
            return
        if self.path.startswith("/v1/chat/completions"):
            # m-noreason works only when reasoning_effort is absent.
            if model == "m-noreason" and "reasoning_effort" not in body:
                ok()
            else:
                self._json(400, {"error": {"message":
                    "Unrecognized request argument supplied: reasoning_effort"}})
            return
        self._json(404, {"error": "no route"})


PROBES: list[tuple[str, str]] = []
XFF_SEEN: list[str | None] = []
UPSTREAM: list[tuple[str, dict, bytes]] = []
# Arrivals of an earlier window, dropped instead of counted: path, model, the
# generation that accepted the connection, the generation running when it was
# read. Attribution only (#454) — no count asserts on it.
STALE: list[tuple[str, str, int, int]] = []
# A window turn and the clears that begin a test hold this lock, and an
# arrival is checked-and-recorded while holding it: no handler may pass the
# stamp check and then append into a window that has already turned over.
RECORD = threading.Lock()
# The generation that ACCEPTED each live connection, keyed by its socket;
# gone with the socket. The handler thread can start only after the next
# test has begun, and a stamp taken there would name the wrong window for a
# leftover that was already waiting (#454).
ACCEPT_GEN: "WeakKeyDictionary[socket.socket, int]" = WeakKeyDictionary()
# The class stub gateway, set by setUpClass: the window a test turns is the
# one its handlers record into. The gate's socket-free repros never run
# setUpClass, so turn_window() must work with no server at all.
SERVING = None


def fence_accepts(srv=None):
    """Wait until the serve loop has accepted every connection queued so far.

    The kernel's accept queue is first-in first-out, so one connection queued
    now is accepted after everything already waiting. A loaded runner can
    starve the serve loop past the switch, and an accept then stamps a
    connection with the new window although its bytes arrived for the old one
    — the one signal the handler has would name the wrong window. Queueing
    this fence and waiting for its accept makes every earlier arrival stamped
    under the window it belongs to (#454).
    """
    if srv is None:
        srv = SERVING
    if srv is not None:
        fence = socket.socket()
        try:
            fence.settimeout(HANG_TIMEOUT)
            fence.bind(("127.0.0.1", 0))
            srv.fenced.clear()
            srv.fence = fence.getsockname()
            fence.connect(srv.server_address)
            if not srv.fenced.wait(HANG_TIMEOUT):
                raise AssertionError("the stub gateway never accepted the window's fence")
        finally:
            fence.close()


def turn_now():
    """Turn the generation and clear the lists: the next test's window begins."""
    with RECORD:
        Gateway.generation += 1
        PROBES.clear()
        XFF_SEEN.clear()
        UPSTREAM.clear()
        STALE.clear()


def turn_window(srv=None):
    """Begin a test's window: every arrival queued before it is stamped first,
    then the turn cannot relabel one as belonging to the new window (#454)."""
    fence_accepts(srv)
    turn_now()


class _GatewayServer(ThreadingHTTPServer):
    # The address turn_window()'s fence connects from; set just before the
    # connect and compared here.
    fence = None

    def __init__(self, *args, **kwargs):
        super().__init__(*args, **kwargs)
        self.fenced = threading.Event()

    def process_request(self, request, client_address):
        # On the serve thread, at the moment of accept: this is the last
        # point that still knows which window the bytes arrived in.
        ACCEPT_GEN[request] = Gateway.generation
        if client_address == self.fence:
            self.fenced.set()
        super().process_request(request, client_address)


def listener_outside_the_ephemeral_pool(addr: str) -> tuple[socket.socket, int]:
    """A bound socket on addr and its port number, where the number is one no
    parallel process can be handed. Every port the gate's processes hold — an
    xdist worker's fake gateway or endpoint, a zsh or Go suite's listener — is
    a bind-to-zero draw from the OS's ephemeral range (49152-65535 on macOS,
    32768-60999 on Linux), and a number held on one address does not stop the
    OS handing it out on another, so a draw can land on the very number held
    here; the endpoint then finds its loopback port taken and refuses to start
    (#176). A number below every range's floor cannot be drawn by anyone; the
    loopback probe skips the fixed services that do live down there, and a
    bind that loses its number draws again."""
    for _ in range(64):
        p = port_outside_the_ephemeral_pool()
        other = socket.socket()
        other.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        try:
            other.bind((addr, p))
        except OSError:
            other.close()
            continue
        return other, p
    raise RuntimeError(f"no port below the ephemeral ranges is free on {addr}")


@needs_loopback  # the stub gateway is a real listener: #611
class AdapterTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        global SERVING
        # Threaded: on a single-threaded server a stalled probe queued the
        # next requests, and a dead client's queued probe then landed in a
        # later test's PROBES (seen as six stray /v1/messages on macOS CI).
        # _GatewayServer stamps each connection with its arrival's window, so
        # the same landing under load cannot be counted twice (#454).
        cls.srv = _GatewayServer(("127.0.0.1", 0), Gateway)
        SERVING = cls.srv
        cls.port = cls.srv.server_address[1]
        threading.Thread(target=cls.srv.serve_forever, daemon=True).start()
        cls.base = f"http://127.0.0.1:{cls.port}"

    @classmethod
    def tearDownClass(cls):
        global SERVING
        cls.srv.shutdown()
        SERVING = None

    def setUp(self):
        # The test that begins here counts only arrivals of its own window:
        # everything stamped earlier is a dead client's leftover arriving
        # late, and must not enter this test's lists. turn_window bumps and
        # clears under RECORD, so an in-flight handler cannot append into a
        # window that has already turned (#454).
        Gateway.hold_reads = False
        # Always released: a handler a failed test left held must never block
        # the next one. setUp is the only place that clears read_started, so
        # a gate repro may pre-set it.
        Gateway.read_release.set()
        turn_window()
        Gateway.read_started.clear()
        Gateway.extra_models = []
        Gateway.message_refusal = None
        Gateway.messages_not_implemented = False
        Gateway.strict_tool_schema = False
        self.home = Path(tempfile.mkdtemp())
        # The home leaves with its test: before GH-196 every one of them
        # stayed in TMPDIR for good.
        self.addCleanup(shutil.rmtree, str(self.home), True)
        # A fake ccmorph whose _env reports the stub endpoint, so the adapter's
        # "credential comes from the profile" path is exercised for real.
        cc = self.home / ".config/ccmorph"
        (cc / "lib").mkdir(parents=True)
        (cc / "lib/ccmorph.sh").write_text(
            "ccmorph() {\n"
            '  [[ "$1" == _env ]] || return 1\n'
            f'  print "ANTHROPIC_BASE_URL={self.base}"\n'
            '  print "ANTHROPIC_API_KEY=stub-key"\n'
            "}\n")
        stub_core(cc / "lib")
        self.profiles = self.home / "profiles"
        self.profiles.mkdir()
        self.path_bin = self.home / "bin"
        self.path_bin.mkdir()
        self.adapter_env = {"PATH": f"{self.path_bin}:{os.environ.get('PATH', '')}"}

    def test_ticket_budget_rejects_empty_pair_before_profile_read(self):
        lib = self.home / ".config/ccmorph/lib/ccmorph.sh"
        marker = self.home / "profile-read"
        lib.write_text(f"ccmorph() {{ touch '{marker}'; return 1; }}\n")
        result = self.run_adapter("--auto", env={
            "CCMORPH_REMAINING_BUDGET_MICRO_USD": "",
            "CCMORPH_MAX_ATTEMPT_MICRO_USD": "",
        })
        assert result.returncode != 0, result
        assert result.stdout.startswith("EXIT=") and "CCMORPH_REMAINING_BUDGET_MICRO_USD" in result.stdout
        assert not marker.exists() and not PROBES

    def _install_fake_translator(self, source=None):
        target = self.path_bin / "stub-translator"
        if source is None:
            source = self.home / "stub-translator"
        if Path(source).exists():
            shutil.copy2(source, target)
        target.chmod(0o755)
        self.adapter_env["CCMORPH_TRANSLATOR"] = str(target)
        return target

    def cache_file(self, base=None):
        """The shared endpoint-keyed classification cache the adapter writes —
        keyed by base_url hash, not per-profile, so profiles on one gateway share
        one classification. Mirrors the keying in ccmorph-adapter main()."""
        import hashlib
        key = hashlib.sha256((base or self.base).encode()).hexdigest()[:16]
        return self.profiles / ".adapter-cache" / f"{key}.json"

    def write_ccmorph(self, key: str) -> None:
        """Repoint the stub ccmorph at a different credential."""
        (self.home / ".config/ccmorph/lib/ccmorph.sh").write_text(
            "ccmorph() {\n"
            '  [[ "$1" == _env ]] || return 1\n'
            f'  print "ANTHROPIC_BASE_URL={self.base}"\n'
            f"  print 'ANTHROPIC_API_KEY={key}'\n"
            "}\n")

    def _launch_env(self, **extra) -> dict:
        """The launch context every adapter invocation in these tests shares:
        a fake HOME, the stub ccmorph, the test state root, and the PATH
        holding any stub translator. Extras win over the shared keys, so a
        caller can still override any of them."""
        env = dict(os.environ, **self.adapter_env)
        env.update(HOME=str(self.home),
                   XDG_STATE_HOME=str(self.home / ".local/state"),
                   CCMORPH_LIB_DIR=str(self.home / ".config/ccmorph/lib"),
                   CCMORPH_STATE_DIR=str(self.home))
        env.update(extra)
        return env

    def run_adapter(self, *args, **kw):
        constants = kw.pop("_constants", {})
        shim = kw.pop("_shim", None)
        cmd = adapter_cmd()
        env = self._launch_env()
        if constants or shim:
            fixture = self.home / "adapter-fixture"
            fixture.mkdir(exist_ok=True)
            # The adapter takes its two timings from the environment.
            binary = fixture / "ccmorph-core"
            binary.unlink(missing_ok=True)  # a new inode: macOS kills a signed binary rewritten in place
            shutil.copy2(CORE, binary)
            env.update({f"CCMORPH_ADAPTER_{name}": str(value) for name, value in constants.items()})
            cmd = adapter_cmd(binary)
        env.update(kw.pop("env", {}))
        return subprocess.run([*cmd, "p", *args],
                              capture_output=True, text=True, env=env,
                              timeout=HANG_TIMEOUT, **kw)

    def classification(self):
        return {r["model"]: r["dialect"] for r in json.loads(
            self.cache_file().read_text())["rows"]}

    def token_file(self, text="t" * 40, mode=0o600) -> Path:
        """A fresh token file under the test home; one path per call, so the
        refusal cases can hold a symlink, a directory and a missing path at
        the same time."""
        self._token_n = getattr(self, "_token_n", 0) + 1
        f = self.home / f"inbound-token-{self._token_n}"
        f.write_text(text)
        f.chmod(mode)
        return f

    def seeded_cache(self, id_recycle=False, *, base=None, legacy=False, **row):
        """Seed one classification; legacy omits the probe metadata."""
        base = base or self.base
        cache = self.cache_file(base)
        cache.parent.mkdir(parents=True, exist_ok=True)
        defaults = dict(model="m-anthropic", dialect="anthropic", note="",
                        status=200, cap=None, nothink=False, id_recycle=id_recycle)
        defaults.update(row)
        data = dict(endpoint=base, rows=[defaults])
        if not legacy:
            data.update(anthropic_path="/v1/messages", thinking_probe=2)
        cache.write_text(json.dumps(data))
        return cache

    def start_endpoint(self, *args, env=None) -> tuple[subprocess.Popen, str]:
        """Run the adapter as a real serving process; return it with its first
        stdout line (the PORT= contract). Cleanup terminates it and drains both
        pipes — communicate(), never a bare wait(), so a full pipe cannot hang
        the test. XDG_STATE_HOME keeps shim usage rows inside the test home.
        env widens that launch context, never replacing it."""
        launch = self._launch_env(XDG_STATE_HOME=str(self.home / ".local/state"))
        if env:
            launch.update(env)
        proc = subprocess.Popen(
            [*adapter_cmd(), "p", *args],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
            env=launch)

        def stop():
            if proc.poll() is None:
                proc.terminate()
            proc.communicate(timeout=HANG_TIMEOUT)

        self.addCleanup(stop)
        return proc, proc.stdout.readline().strip()

    def test_each_dialect_is_identified_by_probing(self):
        out = self.run_adapter("--print-config")
        self.assertEqual(out.returncode, 0, out.stderr)
        got = self.classification()
        self.assertEqual(got["m-anthropic"], "anthropic")
        self.assertEqual(got["m-responses"], "responses")
        self.assertEqual(got["m-noreason"], "chat-noreason")
        self.assertEqual(got["m-dead"], "unusable")
        cfg = json.loads(out.stdout)
        self.assertEqual(cfg["host"], "127.0.0.1")
        self.assertEqual(cfg["api_key"], "<redacted>")
        self.assertEqual(cfg["upstream"], self.base)
        self.assertEqual(cfg["openai_base"], f"{self.base}/v1")
        self.assertEqual(cfg["request_retry"], 3)
        self.assertNotIn("proxy_url", cfg)
        routes = {m["name"]: m for m in cfg["models"]}
        self.assertEqual(routes["m-anthropic"]["dialect"], "anthropic")
        self.assertEqual(routes["m-anthropic"]["max_tokens"], 8192)
        self.assertNotIn("nothink", routes["m-anthropic"])
        self.assertEqual(routes["m-responses"], {"name": "m-responses", "dialect": "responses"})
        self.assertEqual(routes["m-noreason"], {"name": "m-noreason", "dialect": "chat-noreason"})
        self.assertNotIn("m-dead", routes)

    def test_no_x_forwarded_for_header_is_ever_added(self):
        # The adapter forwards nothing of its own: no header on probes, no headers
        # block in the rendered config. There is no profile-driven path left that
        # can add a spoofable X-Forwarded-For.
        out = self.run_adapter("--print-config")
        self.assertEqual(out.returncode, 0, out.stderr)
        self.assertTrue(XFF_SEEN, "no upstream probe was made")
        self.assertTrue(all(x is None for x in XFF_SEEN),
                        f"a probe carried an unexpected X-Forwarded-For: {XFF_SEEN}")
        self.assertNotIn("X-Forwarded-For", out.stdout)

    def test_print_config_never_prints_the_upstream_proxy_credentials(self):
        # A rendered proxy: the gateway is remote, so the knob reaches the
        # config and GH-65's redaction must cut its userinfo and its query
        # before either can print (GH-580).
        base = "https://gateway.example"
        proxy = "http://user:s3cretpw@127.0.0.1:8118/p?token=qq"
        (self.home / ".config/ccmorph/lib/ccmorph.sh").write_text(
            "ccmorph() {\n"
            '  [[ "$1" == _env ]] || return 1\n'
            f'  print "ANTHROPIC_BASE_URL={base}"\n'
            '  print "ANTHROPIC_API_KEY=stub-key"\n'
            f'  print "CCMORPH_UPSTREAM_PROXY={proxy}"\n'
            "}\n")
        # m-anthropic is known from the cache, so --print-config renders without
        # contacting the remote gateway.
        self.seeded_cache(base=base)
        out = self.run_adapter("--print-config", "--model", "m-anthropic",
                               env={"NO_PROXY": "", "no_proxy": ""})
        self.assertEqual(out.returncode, 0, out.stderr)
        for leak in ("s3cretpw", "user:", "token=qq", "stub-key"):
            self.assertNotIn(leak, out.stdout)
        cfg = json.loads(out.stdout)
        self.assertEqual(cfg["api_key"], "<redacted>")
        self.assertEqual(cfg["proxy_url"], "http://127.0.0.1:8118/p")

    def test_print_config_never_renders_the_upstream_proxy_for_a_loopback_gateway(self):
        # The stub gateway is on 127.0.0.1, which no proxy may be asked to
        # reach (GH-580): the profile's knob is not rendered at all, so no part
        # of it — password placeholder, user or query token — can print.
        proxy = "http://user:s3cretpw@127.0.0.1:8118/p?token=qq"
        stub = self.home / ".config/ccmorph/lib/ccmorph.sh"
        stub.write_text(stub.read_text().rstrip().rstrip("}")
                        + f"  print 'CCMORPH_UPSTREAM_PROXY={proxy}'\n}}\n")
        out = self.run_adapter("--print-config")
        self.assertEqual(out.returncode, 0, out.stderr)
        for leak in ("s3cretpw", "user:", "token=qq", "8118", "stub-key"):
            self.assertNotIn(leak, out.stdout)
        cfg = json.loads(out.stdout)
        self.assertNotIn("proxy_url", cfg)
        self.assertEqual(cfg["api_key"], "<redacted>")
        # GH-592's promise holds here too: the proxy's credentials stay off
        # stderr as well as stdout, rendered or not.
        password = proxy.split("user:", 1)[1].split("@", 1)[0]
        for leak in (password, "user:", "token=qq"):
            self.assertNotIn(leak, out.stderr)

    def test_print_config_prints_through_a_dead_profile_proxy(self):
        # GH-592's contract: with the profile's proxy unreachable, --print-config
        # still prints the redacted config and names the failed probe on stderr,
        # exit 0; a launch on the same profile still refuses, naming the same
        # dial. The endpoint is not loopback, so the probe takes the proxy
        # (#580), and nothing listens on 127.0.0.1:1.
        password = "pw592dead"
        proxy = f"http://user:{password}@127.0.0.1:1/p?token=qq"
        (self.home / ".config/ccmorph/lib/ccmorph.sh").write_text(
            "ccmorph() {\n"
            '  [[ "$1" == _env ]] || return 1\n'
            '  print "ANTHROPIC_BASE_URL=http://gateway.invalid"\n'
            '  print "ANTHROPIC_API_KEY=stub-key"\n'
            f"  print 'CCMORPH_UPSTREAM_PROXY={proxy}'\n"
            "}\n")
        base = "http://gateway.invalid"
        cache = self.cache_file(base)

        # Cold cache first: the shipped GH-592 promise -- a fresh profile with
        # a dead proxy still prints its redacted config, names the dial and
        # exits 0. The built-in translator config carries the single redacted
        # proxy_url even with no models yet.
        out = self.run_adapter("--print-config")
        self.assertEqual(out.returncode, 0, out.stderr)
        cfg = json.loads(out.stdout)
        self.assertEqual(cfg["api_key"], "<redacted>")
        self.assertEqual(cfg["proxy_url"], "http://127.0.0.1:1/p")
        self.assertEqual(cfg["models"], [])
        self.assertIn("compatibility probes failed", out.stderr)
        self.assertIn("proxyconnect tcp: dial tcp 127.0.0.1:1", out.stderr)
        self.assertIn("0 cached model(s)", out.stderr)
        for leak in (password, "user:", "token=qq", "stub-key"):
            self.assertNotIn(leak, out.stdout)
            self.assertNotIn(leak, out.stderr)

        # A cached row, as after a real first launch: proxy_url and api_key
        # remain redacted.
        self.seeded_cache(base=base)
        out = self.run_adapter("--print-config")
        self.assertEqual(out.returncode, 0, out.stderr)
        cfg = json.loads(out.stdout)
        self.assertEqual(cfg["proxy_url"], "http://127.0.0.1:1/p")
        self.assertEqual(cfg["api_key"], "<redacted>")
        self.assertIn("compatibility probes failed", out.stderr)
        self.assertIn("proxyconnect tcp: dial tcp 127.0.0.1:1", out.stderr)
        for leak in (password, "user:", "token=qq", "stub-key"):
            self.assertNotIn(leak, out.stdout)
            self.assertNotIn(leak, out.stderr)
        # A fresh profile again for the launch half: the print's cache would
        # otherwise hand it a model to launch instead of the dead dial.
        cache.unlink()
        launch = self.run_adapter()
        self.assertEqual(launch.returncode, 1, launch.stderr)
        self.assertIn("proxyconnect tcp: dial tcp 127.0.0.1:1", launch.stderr)
        self.assertNotIn("compatibility probes failed", launch.stderr)

    def test_reason_by_default_model_gets_thinking_disabled(self):
        # kimi-k3 pathology (2026-08-16): the gateway reasons even when
        # thinking is absent, so CC's effort knob cannot bound it — 36-minute
        # thinking streams and thinking-only empty turns. The adapter must
        # set nothink for such models; models that only think when asked keep
        # the knob (and omit the false zero field).
        cfg = json.loads(self.run_adapter("--print-config").stdout)
        by_name = {m["name"]: m for m in cfg["models"]}
        self.assertTrue(by_name["m-reasoner"].get("nothink"),
                        "m-reasoner must carry nothink=true")
        self.assertNotIn("nothink", by_name["m-anthropic"])
        self.assertNotIn("nothink", by_name["m-always-reasoner"],
                         "a model that rejects disabled must retain native thinking")

    def test_legacy_thinking_verdict_is_reprobed_once(self):
        self.run_adapter("--print-config")
        cache = self.cache_file()
        blob = json.loads(cache.read_text())
        blob.pop("thinking_probe", None)
        for row in blob["rows"]:
            if row["model"] == "m-always-reasoner":
                row["nothink"] = True
        cache.write_text(json.dumps(blob))
        PROBES.clear()

        cfg = json.loads(self.run_adapter("--print-config").stdout)
        by_name = {m["name"]: m for m in cfg["models"]}
        self.assertNotIn("nothink", by_name["m-always-reasoner"])
        probed = {model for _, model in PROBES}
        self.assertEqual(probed,
                         {"m-reasoner", "m-always-reasoner", "m-shaky"},
                         "only legacy force-disabled and unsettled models should re-probe")
        self.assertEqual(json.loads(cache.read_text())["thinking_probe"], 2)

    def test_real_5xx_body_is_indeterminate_by_status_not_by_prose(self):
        # m-shaky answers 503 with a body that contains no status number at all —
        # what a gateway really sends. Classification must key on the numeric
        # status: the old note regex ("^5\d\d") never matched such a body, so a
        # transiently-down model was cached as permanently unusable and never
        # re-probed.
        out = self.run_adapter("--print-config")
        self.assertEqual(out.returncode, 0, out.stderr)
        rows = json.loads(
            self.cache_file().read_text())["rows"]
        by_model = {r["model"]: r for r in rows}
        self.assertNotIn("m-shaky", by_model,
                         "a real 5xx body must be read as indeterminate and not "
                         "cached, whatever its prose says")
        # A 4xx refusal is a settled verdict and IS cached, so the two are really
        # being told apart rather than everything being called shaky.
        self.assertEqual(by_model["m-dead"]["dialect"], "unusable")
        self.assertEqual(by_model["m-dead"]["status"], 400)

    def test_cached_rows_from_an_older_schema_are_dropped_not_read(self):
        # A row written before a field existed used to reach sort/render and raise
        # KeyError mid-launch. Such rows are dropped at load and re-probed instead.
        self.run_adapter("--print-config")
        cache = self.cache_file()
        blob = json.loads(cache.read_text())
        for row in blob["rows"]:
            if row["model"] == "m-anthropic":
                del row["cap"]
            if row["model"] == "m-responses":
                del row["dialect"]
        cache.write_text(json.dumps(blob))

        PROBES.clear()
        out = self.run_adapter("--print-config")
        self.assertEqual(out.returncode, 0, out.stderr)
        reprobed = {m for _p, m in PROBES}
        self.assertIn("m-anthropic", reprobed)
        self.assertIn("m-responses", reprobed)
        # Intact rows still come from cache — the drop is per row, not per file.
        self.assertNotIn("m-noreason", reprobed)
        # And the re-probe restored a complete row.
        rows = json.loads(cache.read_text())["rows"]
        by_model = {r["model"]: r for r in rows}
        self.assertEqual(by_model["m-anthropic"]["cap"], 8192)
        self.assertEqual(by_model["m-responses"]["dialect"], "responses")

    def test_an_unwritable_cache_dir_degrades_instead_of_killing_the_launch(self):
        # The lock is an optimisation, not a precondition. Opening it is a write,
        # and a write can be refused for reasons unrelated to contention: a
        # sandboxed launch context (observed as "[Errno 1] Operation not permitted"
        # on a path an ordinary shell can write), a read-only volume, a
        # full disk. That used to raise out of classify() and kill the adapter one
        # second into a launch — "adapter for 'gateway' did not become ready" —
        # even though the cache beside the lock held everything needed to serve.
        self.run_adapter("--print-config")
        cache = self.cache_file()
        self.assertTrue(cache.exists(), "first run must populate the cache")
        expected = len(json.loads(cache.read_text())["rows"])

        # Remove the sidecar before locking the directory: an EXISTING lock file
        # can still be opened for writing in a non-writable directory, so leaving
        # it in place would not exercise the refusal at all. The real sandbox failure
        # was on first contact in that context, with no lock yet.
        lock = cache.with_name(cache.name + ".lock")
        lock.unlink(missing_ok=True)
        mode = cache.parent.stat().st_mode
        os.chmod(cache.parent, 0o500)          # readable, not writable
        try:
            PROBES.clear()
            out = self.run_adapter("--print-config")
            self.assertEqual(out.returncode, 0,
                             f"an unwritable cache dir must not fail the launch:\n{out.stderr}")
            self.assertIn("lock unavailable", out.stderr,
                          "the degradation must be stated, not silent")
            # Served from the cache, without re-probing: PROBES is the real oracle
            # here. (Counting "- name:" in the config would be wrong — it appears in
            # the passthrough allowlist AND in each per-model params/addon block.)
            reprobed = {m for _p, m in PROBES}
            self.assertEqual(reprobed, {"m-shaky"},
                             "settled cached rows must not be re-probed just "
                             "because the lock could not be taken (m-shaky is "
                             "never cached by design — its verdict is "
                             "indeterminate — so it alone re-probes)")
            # And the config it rendered is a real one, naming a cached model.
            self.assertIn("m-anthropic", out.stdout,
                          "the rendered config must still carry the cached models")
        finally:
            os.chmod(cache.parent, mode)

    def test_id_recycling_upstream_is_classified_for_the_shim_addon(self):
        # Two probes, same deterministic id both times = recycling upstream;
        # the shim add-on is interposed only for those (m-reasoner answers
        # without a tool call at all, so it is not flagged).
        self.run_adapter("--print-config")
        rows = json.loads(
            self.cache_file().read_text())["rows"]
        by_model = {r["model"]: r for r in rows}
        self.assertTrue(by_model["m-anthropic"]["id_recycle"])
        self.assertFalse(by_model["m-reasoner"]["id_recycle"])

    def test_runtime_state_uses_temp_but_classification_cache_persists(self):
        runtime_root = self.home / "runtime"
        runtime_root.mkdir()
        out = self.run_adapter("--print-config", env={"TMPDIR": str(runtime_root)})
        self.assertEqual(out.returncode, 0, out.stderr)

        # Classification persists in the shared endpoint-keyed cache; runtime
        # state (config.json) lives only under TMPDIR and never beside it.
        persistent = self.cache_file()
        self.assertTrue(persistent.exists())
        self.assertFalse((persistent.parent / "config.json").exists())
        self.assertFalse((persistent.parent / "config.yaml").exists())
        self.assertFalse((persistent.parent / "auth").exists())
        self.assertFalse((persistent.parent / "config.json.chat-models").exists())
        self.assertNotIn(str(persistent), out.stdout)
        cfg = json.loads(out.stdout)
        self.assertEqual(cfg["host"], "127.0.0.1")
        self.assertNotIn("auth_dir", cfg)

    def test_second_start_probes_only_models_it_has_not_seen(self):
        self.run_adapter("--print-config")
        first = len(PROBES)
        self.assertGreater(first, 0)

        PROBES.clear()
        Gateway.extra_models = ["m-new"]
        out = self.run_adapter("--print-config")
        self.assertEqual(out.returncode, 0, out.stderr)
        probed = {m for _p, m in PROBES}
        self.assertIn("m-new", probed)
        self.assertNotIn("m-anthropic", probed,
                         "a known model must not be re-probed when a new one appears")

    def test_indeterminate_verdict_does_not_block_caching_the_rest(self):
        # m-shaky returns 503 on every probe: an indeterminate verdict. The old
        # behaviour refused to cache the whole sweep, so all 5 models were re-probed
        # every launch. The settled four must be cached; only the shaky one is not.
        out = self.run_adapter("--print-config")
        self.assertEqual(out.returncode, 0, out.stderr)
        cache = self.cache_file()
        self.assertTrue(cache.exists(),
                        "a lone indeterminate model must not suppress the cache")
        cached = {r["model"] for r in json.loads(cache.read_text())["rows"]}
        for settled in ("m-anthropic", "m-responses", "m-noreason", "m-dead"):
            self.assertIn(settled, cached,
                          f"{settled} settled and must be cached")
        self.assertNotIn("m-shaky", cached,
                         "an indeterminate verdict must not be cached")

    def test_next_launch_reprobes_only_the_shaky_model(self):
        self.run_adapter("--print-config")
        PROBES.clear()
        out = self.run_adapter("--print-config")
        self.assertEqual(out.returncode, 0, out.stderr)
        reprobed = {m for _p, m in PROBES}
        # The four settled models come from cache; only the uncached shaky one is
        # probed again. This is what turns a 42-model re-sweep into a 1-model one.
        self.assertIn("m-shaky", reprobed)
        for settled in ("m-anthropic", "m-responses", "m-noreason", "m-dead"):
            self.assertNotIn(settled, reprobed,
                             f"{settled} was cached and must not be re-probed")

    def test_selected_model_already_cached_bypasses_inventory_and_probing(self):
        # Live regression: a launch waited out a full sweep of models it never
        # selected because ONE other model on the endpoint was new. Once
        # m-anthropic is cached, selecting it must do no inventory GET and no
        # probes at all -- the cached row is returned before either runs.
        self.run_adapter("--print-config")  # first contact: populates the cache
        PROBES.clear()
        XFF_SEEN.clear()
        out = self.run_adapter("--print-config", "--model", "m-anthropic")
        self.assertEqual(out.returncode, 0, out.stderr)
        self.assertEqual(PROBES, [], "a cached selected model must not be probed")
        self.assertEqual(XFF_SEEN, [], "a cached selected model must not hit "
                         "the gateway's inventory endpoint either")
        # And every other previously-cached row is still on disk and selectable
        # (m-dead is correctly absent from the rendered config -- it is
        # unusable -- so the cache, not stdout, is the oracle here).
        cached = {r["model"] for r in
                  json.loads(self.cache_file().read_text())["rows"]}
        for m in ("m-responses", "m-noreason", "m-dead"):
            self.assertIn(m, cached)
        self.assertIn("m-responses", out.stdout)

    def test_selected_model_absent_from_cache_probes_only_itself(self):
        # No prior run: the cache is empty, so m-anthropic is not in it. The
        # adapter must classify only m-anthropic -- no /v1/models inventory call,
        # no probing of the other six stub models.
        out = self.run_adapter("--print-config", "--model", "m-anthropic")
        self.assertEqual(out.returncode, 0, out.stderr)
        probed = {m for _p, m in PROBES}
        self.assertEqual(probed, {"m-anthropic"},
                         f"only the selected model may be probed, got {probed}")
        self.assertEqual(len(XFF_SEEN), len(PROBES),
                         "no GET /v1/models (inventory) call must have been made")
        self.assertIn("m-anthropic", out.stdout)

    def test_selected_model_probe_preserves_other_cached_rows(self):
        # Cache m-responses and m-noreason via a full sweep, then start a second
        # run selecting a model NOT yet cached. Its own probe must not evict or
        # ignore the rows already on disk. "m-evil-brand-new" answers cleanly
        # (matches the stub's m-evil* passthrough) so this exercises preservation
        # on a USABLE new model, not the separate unusable-requested-model path.
        self.run_adapter("--print-config")
        PROBES.clear()
        Gateway.extra_models = ["m-evil-brand-new"]
        out = self.run_adapter("--print-config", "--model", "m-evil-brand-new")
        self.assertEqual(out.returncode, 0, out.stderr)
        probed = {m for _p, m in PROBES}
        self.assertEqual(probed, {"m-evil-brand-new"})
        rows = json.loads(self.cache_file().read_text())["rows"]
        cached = {r["model"] for r in rows}
        self.assertIn("m-evil-brand-new", cached)
        for kept in ("m-anthropic", "m-responses", "m-noreason", "m-dead"):
            self.assertIn(kept, cached, f"{kept} must survive a selected-model probe")

    def test_selected_model_cached_unusable_raises_a_precise_failure(self):
        # m-dead is cached as unusable dialect. Selecting it must fail loudly and
        # namedly, not silently launch against a config lacking it or, worse,
        # fall through to whichever other models happen to be cached.
        self.run_adapter("--print-config")
        out = self.run_adapter("--print-config", "--model", "m-dead")
        self.assertNotEqual(out.returncode, 0,
                            "an unusable requested model must fail the launch")
        self.assertIn("m-dead", out.stderr)
        self.assertIn("unusable", out.stderr)

    def test_selected_model_that_probes_unusable_raises_not_silently_starts(self):
        # m-dead is not yet cached at all: its own probe classifies it unusable,
        # and that must still be a named failure, not a launch on other models.
        out = self.run_adapter("--print-config", "--model", "m-dead")
        self.assertNotEqual(out.returncode, 0)
        self.assertIn("m-dead", out.stderr)

    def test_no_model_flag_keeps_the_full_diagnostic_sweep(self):
        # Omitting --model is the existing warmup/diagnostic path: every model
        # on the endpoint is still probed, unchanged from before this feature.
        out = self.run_adapter("--print-config")
        self.assertEqual(out.returncode, 0, out.stderr)
        probed = {m for _p, m in PROBES}
        for m in MODELS:
            self.assertIn(m, probed, f"{m} must still be probed with no --model")

    def test_selected_launch_has_its_own_global_deadline(self):
        # A cold translator's probe can stall well past any single request's own
        # PROBE_TIMEOUT (60s) because the CHAIN -- lock wait + several probes --
        # has no cap of its own otherwise. The selected-model deadline bounds the
        # whole classification, so a stalled probe fails the
        # launch in seconds, not minutes.
        Gateway.extra_models = ["m-stall"]
        Gateway.stall_released.clear()
        out = self.run_adapter("--print-config", "--model", "m-stall",
                               _constants={"SELECT_DEADLINE": 2})
        self.assertNotEqual(out.returncode, 0,
                            "a stalled selected-model probe must not hang past "
                            "its own deadline")
        self.assertIn("m-stall", out.stderr)
        # Timing out the client must not leave the shared, single-threaded test
        # gateway holding the stall for the next test's inventory or
        # selected-model probe: the probe's own deadline drops the connection,
        # which is what frees the server. A client timeout would only race the
        # stall's 30 s backstop, so ask the stall itself.
        import urllib.request
        self.assertTrue(Gateway.stall_released.wait(HANG_TIMEOUT),
                        "the stalled probe never released the shared gateway")
        with urllib.request.urlopen(f"{self.base}/v1/models", timeout=HANG_TIMEOUT) as response:
            self.assertEqual(response.status, 200)

    def test_parent_death_stops_the_translator_and_removes_the_config(self):
        stub = self.home / "stub-translator"
        stub.write_text("#!/bin/sh\nexec sleep 300\n")
        stub.chmod(0o755)

        self._install_fake_translator(stub)

        tmp = self.home / "tmp-parent-death"
        tmp.mkdir()
        adapters_root = self.home / ".local/state/ccmorph/adapters"
        before_adapters = set(adapters_root.glob("*")) if adapters_root.exists() else set()
        # A parent that exits immediately: the adapter must notice and clean up.
        parent = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(0.5)"])
        proc = subprocess.Popen(
            [*adapter_cmd(), "p", "--parent-pid", str(parent.pid)],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
            env=self._launch_env(TMPDIR=str(tmp)))
        parent.wait(timeout=HANG_TIMEOUT)
        try:
            proc.wait(timeout=HANG_TIMEOUT)
        except subprocess.TimeoutExpired:
            proc.kill()
            self.fail("adapter did not exit after its parent died")
        self.assertFalse(list(tmp.glob("ccmorph-adapter-*/config.json")),
                         "rendered config holding the credential was left behind")
        self.assertFalse((self.profiles / "p/adapter/config.json").exists(),
                         "rendered config holding the credential was left behind")
        after_adapters = set(adapters_root.glob("*")) if adapters_root.exists() else set()
        self.assertEqual(after_adapters - before_adapters, set(),
                         "per-adapter state and log directory was left behind")

    @staticmethod
    def _pid_alive(pid):
        try:
            os.kill(pid, 0)
        except ProcessLookupError:
            return False
        return True

    def _tethers(self, adapter_pid):
        """The `ccmorph-core tether <adapter_pid> ...` processes running now.

        -ww because ps truncates its command column to $COLUMNS when it is
        not a tty -- pytest's capture exports COLUMNS=80, and on a host whose
        checkout path is long (CI runners are ~55 chars; a nomad rig worker's
        is ~110) the default 80-column line cuts off before `tether <pid>`,
        so the readiness wait below could never see its own tether (#892
        gate investigation, 2026-11-26: the Linux-rig failure was this, not
        a leaked process).
        """
        out = subprocess.run(["ps", "-ww", "-A", "-o", "pid=,command="],
                             capture_output=True, text=True, check=True,
                             timeout=HANG_TIMEOUT).stdout
        pattern = re.compile(rf"\stether {adapter_pid}(\s|$)")
        return {int(line.split(None, 1)[0]) for line in out.splitlines()
                if pattern.search(line)}

    # #892: this case keeps an adapter, a stub translator (and a hooks build)
    # and their tethers alive across waits whose own budgets are HANG_TIMEOUT —
    # double the suite-wide ceiling — so on a loaded gate a clean run can
    # legitimately pass the one-minute mark (the 2026-11-25 night gate struck
    # exactly this test). The marker is its per-test headroom: the ceiling
    # stays 60 s everywhere else, and a timeout here is still a verdict for
    # this test alone, never a session killer.
    @pytest.mark.timeout(300)
    def test_sigkilled_adapter_does_not_leak_its_children(self):
        # SIGKILL skips every handler and atexit in the adapter, which is how 40
        # translator+shim pairs were found reparented to launchd on 2026-10-02.
        # One tether per adapter now watches every child it starts (#29), so a
        # profile's own hooks build is covered by the same guarantee and the
        # whole session costs one tether process, not one per child.
        self.seeded_cache(id_recycle=True, legacy=True, cap=0)
        script = self.home / ".config/ccmorph/lib/ccmorph.sh"
        base_script = script.read_text()

        def stub(path, marker, port_line):
            """A translator/shim stand-in: serves /v1/models, records its pid."""
            path.write_text(
                f"#!{sys.executable}\n"
                "import json, os, re, sys\n"
                "if len(sys.argv) > 1 and sys.argv[1] == '-h':\n"
                "    sys.exit(0)\n"
                "from http.server import BaseHTTPRequestHandler, HTTPServer\n"
                + FAKE_SERVER_NO_DNS +
                f"open({str(marker)!r}, 'w').write(str(os.getpid()))\n"
                "class H(BaseHTTPRequestHandler):\n"
                "    def log_message(self, *a): pass\n"
                "    def do_GET(self):\n"
                "        body = json.dumps({'data': [{'id': 'm-anthropic'}]}).encode()\n"
                "        self.send_response(200)\n"
                "        self.send_header('content-length', str(len(body)))\n"
                "        self.end_headers()\n"
                "        self.wfile.write(body)\n"
                + port_line +
                "HTTPServer(('127.0.0.1', port), H).serve_forever()\n")
            path.chmod(0o755)

        translator_port = "port = json.load(open(sys.argv[2]))['port']\n"
        for hooks in (False, True):
            with self.subTest(hooks=hooks):
                tmp = self.home / f"tmp-hooks-{hooks}"
                tmp.mkdir()
                adapters_root = self.home / ".local/state/ccmorph/adapters"
                before_adapters = set(adapters_root.glob("*")) if adapters_root.exists() else set()
                tpid = self.home / f"translator-{hooks}.pid"
                spid = self.home / f"shim-{hooks}.pid"
                stub(self.home / f"stub-translator-{hooks}", tpid, translator_port)
                self._install_fake_translator(self.home / f"stub-translator-{hooks}")
                if hooks:
                    hooks_shim = self.home / f"hooks-shim-{hooks}"
                    stub(hooks_shim, spid, "port = int(sys.argv[1])\n")
                    script.write_text(base_script.replace(
                        "}\n", f'  print "CCMORPH_SHIM_HOOKS={hooks_shim}"\n}}\n'))
                else:
                    script.write_text(base_script)
                out = tmp / "adapter.out"
                with open(out, "w") as log:
                    proc = subprocess.Popen(
                        [*adapter_cmd(), "p"], stdout=log, stderr=subprocess.DEVNULL,
                        env=self._launch_env(TMPDIR=str(tmp)))
                child_pids, seen, seen_logs, seen_configs, seen_log_dirs = [], set(), [], [], []
                try:
                    def served():
                        # PORT= follows both children's readiness, so every pid
                        # has reached the tether by then.
                        seen.update(self._tethers(proc.pid))
                        new_dirs = (set(adapters_root.glob("*")) - before_adapters
                                    if adapters_root.exists() else set())
                        logs = [d / "translator.log" for d in new_dirs
                                if (d / "translator.log").exists()]
                        log_dirs = [p.parent for p in logs]
                        configs = list(tmp.glob("ccmorph-adapter-*/config.json"))
                        ready = (tpid.exists() and (not hooks or spid.exists())
                                 and "PORT=" in out.read_text())
                        if ready and seen and logs and configs:
                            seen_logs[:] = logs
                            seen_log_dirs[:] = log_dirs
                            seen_configs[:] = configs
                            return True
                        if proc.poll() is not None:
                            self.fail(f"hooks={hooks}: adapter exited "
                                      f"{proc.returncode}: {out.read_text()}")
                        return False
                    self.assertTrue(wait_until(served, HANG_TIMEOUT),
                                    f"hooks={hooks}: adapter never served: "
                                    f"{out.read_text()}")
                    self.assertTrue(seen_logs,
                                    f"hooks={hooks}: adapter did not create its persistent log")
                    self.assertTrue(seen_configs,
                                    f"hooks={hooks}: adapter did not create its rendered config")
                    for p in seen_logs:
                        self.assertTrue(str(p).startswith(str(adapters_root)),
                                        f"hooks={hooks}: {p} is not in the persistent log root")
                        self.assertFalse(str(p).startswith(str(tmp)),
                                         f"hooks={hooks}: translator.log {p} is under the temp root")
                        self.assertEqual(p.stat().st_mode & 0o777, 0o600,
                                         f"hooks={hooks}: {p} mode")
                        self.assertEqual(p.parent.stat().st_mode & 0o777, 0o700,
                                         f"hooks={hooks}: {p.parent} mode")
                        self.assertTrue((p.parent / "ccmorph-owner").exists(),
                                        f"hooks={hooks}: {p.parent} has no owner record")
                    for p in seen_configs:
                        self.assertTrue(str(p).startswith(str(tmp)),
                                        f"hooks={hooks}: unredacted config {p} escaped the temp root")
                        self.assertNotIn(p.parent, seen_log_dirs,
                                         f"hooks={hooks}: config shares the persistent log directory")
                        self.assertFalse(str(p).startswith(str(adapters_root)),
                                         f"hooks={hooks}: unredacted config {p} is persistent state")
                        self.assertEqual(p.stat().st_mode & 0o777, 0o600,
                                         f"hooks={hooks}: {p} mode")
                        self.assertEqual(p.parent.stat().st_mode & 0o777, 0o700,
                                         f"hooks={hooks}: {p.parent} mode")
                    child_pids = [int(tpid.read_text())]
                    if hooks:
                        child_pids.append(int(spid.read_text()))
                    self.assertEqual(len(seen), 1,
                                     f"one tether per adapter, saw {sorted(seen)}")
                    proc.kill()
                    proc.wait(timeout=HANG_TIMEOUT)
                    survivors, tethers, state, left = [], [], [], []

                    def cleaned():
                        nonlocal survivors, tethers, state, left
                        seen.update(self._tethers(proc.pid))
                        survivors = [p for p in child_pids if self._pid_alive(p)]
                        tethers = [p for p in seen if self._pid_alive(p)]
                        state = list(tmp.glob("ccmorph-adapter-*"))
                        after = set(adapters_root.glob("*")) if adapters_root.exists() else set()
                        left = sorted(after - before_adapters)
                        return not survivors and not tethers and not state and not left
                    self.assertTrue(wait_until(cleaned, HANG_TIMEOUT),
                                    f"hooks={hooks}: children alive {survivors}, "
                                    f"tethers alive {tethers}, temp state left {state}, "
                                    f"persistent state/log left {left}")
                finally:
                    if proc.poll() is None:
                        proc.kill()
                        proc.wait(timeout=HANG_TIMEOUT)
                    for pid in child_pids + sorted(seen):
                        if self._pid_alive(pid):
                            os.kill(pid, signal.SIGKILL)

    @pytest.mark.timeout(300)
    def test_power_loss_orphan_log_is_swept_by_next_adapter(self):
        # Power loss kills both the adapter and its tether, so neither exit nor
        # tether cleanup runs. The unredacted config is left to OS temp cleanup
        # under TMPDIR, while the persistent translator log carries an owner
        # record that the next adapter allocation sweeps once the owner is gone.
        self.seeded_cache(id_recycle=True, legacy=True, cap=0)
        translator = self.home / "stub-power-loss"
        tpid = self.home / "translator-power-loss.pid"
        translator.write_text(
            f"#!{sys.executable}\n"
            "import json, os, sys\n"
            "if len(sys.argv) > 1 and sys.argv[1] == '-h':\n"
            "    sys.exit(0)\n"
            "from http.server import BaseHTTPRequestHandler, HTTPServer\n"
            + FAKE_SERVER_NO_DNS +
            f"open({str(tpid)!r}, 'w').write(str(os.getpid()))\n"
            "port = json.load(open(sys.argv[2]))['port']\n"
            "class H(BaseHTTPRequestHandler):\n"
            "    def log_message(self, *a): pass\n"
            "    def do_GET(self):\n"
            "        body = json.dumps({'data': [{'id': 'm-anthropic'}]}).encode()\n"
            "        self.send_response(200)\n"
            "        self.send_header('content-length', str(len(body)))\n"
            "        self.end_headers()\n"
            "        self.wfile.write(body)\n"
            "HTTPServer(('127.0.0.1', port), H).serve_forever()\n")
        translator.chmod(0o755)
        self._install_fake_translator(translator)

        adapters_root = self.home / ".local/state/ccmorph/adapters"
        before = set(adapters_root.glob("*")) if adapters_root.exists() else set()
        tmp1 = self.home / "tmp-power-loss-1"
        tmp1.mkdir()
        proc, line = self.start_endpoint(env={"TMPDIR": str(tmp1)})
        self.assertTrue(line.startswith("PORT="), line)
        seen = {}

        def served():
            seen.update(tethers=self._tethers(proc.pid))
            new_dirs = (set(adapters_root.glob("*")) - before
                        if adapters_root.exists() else set())
            logs = [d / "translator.log" for d in new_dirs
                    if (d / "translator.log").exists()]
            configs = list(tmp1.glob("ccmorph-adapter-*/config.json"))
            ready = tpid.exists() and logs and configs and seen["tethers"]
            if ready:
                seen.update(logs=logs, configs=configs)
                return True
            return False
        self.assertTrue(wait_until(served, HANG_TIMEOUT),
                        "power-loss adapter never served")
        orphan_log = seen["logs"][0].parent
        orphan_config = seen["configs"][0].parent
        tethers = sorted(seen["tethers"])
        self.assertEqual(len(tethers), 1, f"want one tether, saw {tethers}")
        child_pids = [int(tpid.read_text())]
        # SIGKILL the tether first, then the adapter and translator: no handler
        # or tether remains to clean up, matching a power loss.
        for pid in tethers:
            os.kill(pid, signal.SIGKILL)
        proc.kill()
        proc.wait(timeout=HANG_TIMEOUT)
        for pid in child_pids + tethers:
            if self._pid_alive(pid):
                os.kill(pid, signal.SIGKILL)
        self.assertTrue(wait_until(
            lambda: not any(self._pid_alive(pid) for pid in child_pids + tethers),
            HANG_TIMEOUT), "power-loss processes survived SIGKILL")
        self.assertTrue((orphan_log / "translator.log").exists(),
                        "persistent log should remain when both adapter and tether are killed")
        self.assertTrue(orphan_config.exists(),
                        "ephemeral config should remain for OS temp cleanup after power loss")

        old = 120
        past = time.time() - old
        os.utime(orphan_log, (past, past))
        tmp2 = self.home / "tmp-power-loss-2"
        tmp2.mkdir()
        proc2, line2 = self.start_endpoint(env={"TMPDIR": str(tmp2)})
        self.assertTrue(line2.startswith("PORT="), line2)
        self.assertFalse(orphan_log.exists(),
                         "next adapter allocation did not sweep the power-loss orphan log")
        fresh = [d for d in set(adapters_root.glob("*")) - before
                 if d != orphan_log and (d / "translator.log").exists()]
        self.assertEqual(len(fresh), 1,
                         f"want one fresh log directory, saw {fresh}")
        self.assertTrue((fresh[0] / "ccmorph-owner").exists(),
                        "fresh log directory has no owner record")
        self.assertTrue(list(tmp2.glob("ccmorph-adapter-*/config.json")),
                        "second adapter did not create its ephemeral config")

    def test_ready_timeout_exits_non_zero(self):
        # The contract with ccmorph: anything short of "printed PORT and served"
        # exits non-zero, so the caller aborts the launch. A translator that starts
        # but never serves used to exit 0, which read as success and left Claude
        # Code pointed at a port nothing listened on.
        stub = self.home / "stub-translator"
        stub.write_text("#!/bin/sh\nexec sleep 300\n")  # alive, never serves
        stub.chmod(0o755)
        self._install_fake_translator(stub)
        out = self.run_adapter(_constants={"READY_TIMEOUT": 3})
        self.assertNotEqual(out.returncode, 0,
                            "a ready-timeout must not look like success")
        self.assertNotIn("PORT=", out.stdout)

    def test_shim_readiness_failure_stops_the_translator(self):
        marker = self.home / "translator.pid"
        translator = self.home / "stub-translator"
        translator.write_text(
            "#!/usr/bin/env python3\n"
            "import json, os, sys\n"
            "from http.server import BaseHTTPRequestHandler, HTTPServer\n" + FAKE_SERVER_NO_DNS +
            f"open({str(marker)!r}, 'w').write(str(os.getpid()))\n"
            "class H(BaseHTTPRequestHandler):\n"
            "    def log_message(self, *a): pass\n"
            "    def do_GET(self):\n"
            "        body = json.dumps({'data': [{'id': 'm-anthropic'}]}).encode()\n"
            "        self.send_response(200)\n"
            "        self.send_header('content-length', str(len(body)))\n"
            "        self.end_headers()\n"
            "        self.wfile.write(body)\n"
            "port = json.load(open(sys.argv[2]))['port']\n"
            "HTTPServer(('127.0.0.1', port), H).serve_forever()\n")
        translator.chmod(0o755)
        self.seeded_cache(id_recycle=True, legacy=True, cap=0)
        dead_shim = self.home / "dead-shim"
        dead_shim.write_text("#!/bin/sh\nexit 1\n")
        dead_shim.chmod(0o755)
        self._install_fake_translator(translator)

        # The stock shim runs inside the adapter; a profile's hooks build is the
        # spawned one, and this one dies before it serves.
        script = self.home / ".config/ccmorph/lib/ccmorph.sh"
        script.write_text(script.read_text().replace(
            "}\n", f'  print "CCMORPH_SHIM_HOOKS={dead_shim}"\n}}\n'))
        out = self.run_adapter()
        self.assertNotEqual(out.returncode, 0)
        self.assertTrue(marker.exists())
        pid = int(marker.read_text())
        with self.assertRaises(ProcessLookupError):
            os.kill(pid, 0)

    def test_profile_keys_ferry_into_the_shim_env_not_new_flags(self):
        shim = self.home / "argv-shim"
        argv_file = self.home / "shim.argv"
        env_file = self.home / "shim.env"
        shim.write_text(f"#!{sys.executable}\n"
                        "import json, os, sys\n"
                        f"open({str(argv_file)!r}, 'w').write(' '.join(sys.argv[1:]))\n"
                        f"open({str(env_file)!r}, 'w').write(json.dumps("
                        "{k: v for k, v in os.environ.items() if k.startswith('CCMORPH_')}))\n"
                        "sys.exit(1)\n")
        shim.chmod(0o755)
        # A hooks build is a whole shim: with CCMORPH_SHIM_HOOKS set the adapter
        # runs that binary in place of the stock one, so the recorder stands in
        # behind the built-in translator.
        hooks = shim
        self.seeded_cache(id_recycle=True, legacy=True, cap=0)
        script = self.home / ".config/ccmorph/lib/ccmorph.sh"
        base = script.read_text()
        for extra in ("", '  print "CCMORPH_RANDOM_DEVICE_ID=1"\n'
                           '  print "CCMORPH_USER_AGENT=ua/{version}"\n'
                           '  print "CCMORPH_AFFINITY_HEADER=X-Session-Affinity"\n'
                           f'  print "CCMORPH_SHIM_HOOKS={hooks}"\n'):
            script.write_text(base.replace("}\n", extra + "}\n") if extra else base)
            argv_file.unlink(missing_ok=True)
            env_file.unlink(missing_ok=True)
            if not extra:
                continue  # the stock shim runs inside the adapter: no process to record
            self.run_adapter(_shim=shim)
            seen = argv_file.read_text()
            self.assertEqual("--random-device-id" in seen, bool(extra), seen)
            self.assertNotIn("--affinity-header", seen)
            self.assertNotIn("--repair-tool-references", seen)
            ferried = json.loads(env_file.read_text())
            for k, v in (("CCMORPH_RANDOM_DEVICE_ID", "1"),
                         ("CCMORPH_USER_AGENT", "ua/{version}"),
                         ("CCMORPH_AFFINITY_HEADER", "X-Session-Affinity"),
                         ("CCMORPH_SHIM_HOOKS", str(hooks))):
                if extra:
                    self.assertEqual(ferried.get(k), v, ferried)
                else:
                    self.assertNotIn(k, ferried)

    def test_a_profile_pointing_at_missing_hooks_refuses_to_start(self):
        # The hooks path is validated before anything is spawned, so a stale
        # profile fails loudly at launch instead of through the shim later.
        script = self.home / ".config/ccmorph/lib/ccmorph.sh"
        base = script.read_text()
        not_executable = self.home / "hooks-shim"
        not_executable.write_text("#!/bin/sh\n")
        for path in ("/nonexistent/hooks-shim", str(not_executable)):
            script.write_text(base.replace(
                "}\n", f'  print "CCMORPH_SHIM_HOOKS={path}"\n}}\n'))
            out = self.run_adapter()
            self.assertNotEqual(out.returncode, 0, out.stdout + out.stderr)
            self.assertIn("CCMORPH_SHIM_HOOKS", out.stdout + out.stderr)

    def test_profile_name_is_not_executed_as_shell(self):
        # The profile name arrives on a command line and is handed to `zsh -c`.
        # Interpolating it into the script would execute anything it contains; it
        # is passed as a positional argument instead.
        canary = self.home / "canary"
        env = dict(os.environ,
                   HOME=str(self.home),
                   CCMORPH_LIB_DIR=str(self.home / ".config/ccmorph/lib"),
                   CCMORPH_STATE_DIR=str(self.home))
        out = subprocess.run(
            [*adapter_cmd(),
             f'p; touch "{canary}"', "--print-config"],
            capture_output=True, text=True, env=env, timeout=HANG_TIMEOUT)
        self.assertFalse(canary.exists(),
                         "the profile name was executed by the shell")
        # The stub ccmorph answers any _env call, so the launch itself may well
        # succeed; what matters is that the injected command never ran.
        self.assertNotIn("Traceback", out.stderr)

    def test_claude_code_faces_the_gateway_shim_not_the_translator(self):
        # The built-in translator and shim run together with no stub override.
        # Claude Code must be handed the shim's port, and that port must serve
        # the routed models from the translator.
        import urllib.request

        parent = subprocess.Popen([sys.executable, "-c",
                                   "import time; time.sleep(30)"])
        proc, line = self.start_endpoint("--parent-pid", str(parent.pid))
        try:
            self.assertTrue(line.startswith("PORT="),
                            f"no PORT contract line: {line!r}")
            shim_port = int(line[5:])
            req = urllib.request.Request(
                f"http://127.0.0.1:{shim_port}/v1/models",
                headers={"x-api-key": "stub-key"})
            with urllib.request.urlopen(req, timeout=HANG_TIMEOUT) as r:
                listing = json.loads(r.read())
            ids = {m["id"] for m in listing["data"]}
            self.assertIn("m-anthropic", ids)
            self.assertIn("m-responses", ids)
            self.assertIn("m-noreason", ids)
            self.assertNotIn("m-dead", ids)
        finally:
            parent.terminate()
            parent.wait(timeout=HANG_TIMEOUT)
            proc.wait(timeout=HANG_TIMEOUT)

    @staticmethod
    def web_search_request(shim_port, max_tokens, question):
        import urllib.request

        body = {
            "model": "m-anthropic", "max_tokens": max_tokens,
            "tools": [
                {"name": "Read", "input_schema": {"type": "object"}},
                {"type": "web_search_20250305", "name": "web_search", "max_uses": 8},
            ],
            "messages": [{"role": "user", "content": question}],
        }
        return urllib.request.Request(
            f"http://127.0.0.1:{shim_port}/v1/messages",
            data=json.dumps(body).encode(),
            headers={"content-type": "application/json", "x-api-key": "stub-key",
                     "anthropic-version": "2023-06-01"},
            method="POST")

    def test_web_search_server_tool_is_not_forwarded_on_a_non_first_party_route(self):
        # A WebSearch turn on a translated gateway route: Claude Code declares
        # web_search_20250305 with no input_schema. A non-first-party upstream
        # refuses the whole request for it, so the shim must drop the server
        # tool before the built-in translator forwards the request.
        import urllib.request
        self.seeded_cache(id_recycle=True)
        proc, line = self.start_endpoint("--auto", "--model", "m-anthropic")
        self.assertTrue(line.startswith("PORT="), f"no PORT contract line: {line!r}")
        shim_port = int(line[5:])
        req = self.web_search_request(shim_port, 32, "q")
        with urllib.request.urlopen(req, timeout=HANG_TIMEOUT) as r:
            self.assertEqual(r.status, 200)
        forwarded = [json.loads(raw) for path, _hdrs, raw in UPSTREAM
                     if path.split("?")[0] == "/v1/messages"]
        self.assertTrue(forwarded, "the request never reached the upstream gateway")
        tools = forwarded[-1].get("tools", [])
        for tool in tools:
            if "input_schema" not in tool:
                self.assertNotEqual(tool.get("type"), "web_search_20250305", forwarded[-1])
        self.assertEqual([t.get("name") for t in tools], ["Read"], forwarded[-1])

    def test_market_pulse_web_search_gets_a_clean_reply_not_aliyun_qwen_400(self):
        # The market-pulse worker's WebSearch turn on a translated gateway
        # route: a strict non-first-party upstream returns the reported
        # aliyun-qwen 400 for any tool without input_schema. The shim must drop
        # web_search_20250305 so the turn gets a clean message, never that 400.
        import urllib.request
        Gateway.strict_tool_schema = True
        self.seeded_cache(id_recycle=True)
        proc, line = self.start_endpoint("--auto", "--model", "m-anthropic")
        self.assertTrue(line.startswith("PORT="), f"no PORT contract line: {line!r}")
        shim_port = int(line[5:])
        req = self.web_search_request(shim_port, 64, "search today's market news")
        with urllib.request.urlopen(req, timeout=HANG_TIMEOUT) as r:
            self.assertEqual(r.status, 200)
            reply = json.loads(r.read())
        self.assertEqual(reply.get("content"), [{"type": "text", "text": "clean reply"}])
        forwarded = [json.loads(raw) for path, _hdrs, raw in UPSTREAM
                     if path.split("?")[0] == "/v1/messages"]
        self.assertEqual([t.get("name") for t in forwarded[-1].get("tools", [])], ["Read"])

    def test_fixed_port_and_token_file_serve_the_translator_path(self):
        # The long-lived endpoint on the translator path (Hermes, #176): the
        # shim serves on exactly --port, the file's token is the only accepted
        # credential — the profile key itself is refused inbound — and the
        # token is never printed. The cached row carries id_recycle, which is
        # what forces the translator path; the built-in translator answering
        # /v1/models locally with only the routed model (without hitting the
        # upstream gateway) proves it ran.
        import urllib.error
        import urllib.request
        self.seeded_cache(id_recycle=True)
        p = port_outside_the_ephemeral_pool()
        token = "h" * 40
        f = self.token_file(token)
        proc, line = self.start_endpoint("--auto", "--model", "m-anthropic",
                                         "--port", str(p),
                                         "--inbound-token-file", str(f))
        self.assertEqual(line, f"PORT={p}")

        def get(headers):
            req = urllib.request.Request(f"http://127.0.0.1:{p}/v1/models",
                                         headers=headers)
            try:
                with urllib.request.urlopen(req, timeout=HANG_TIMEOUT) as r:
                    return r.status, json.loads(r.read())
            except urllib.error.HTTPError as e:
                return e.code, None

        status, body = get({"Authorization": f"Bearer {token}"})
        self.assertEqual(status, 200)
        self.assertEqual(body, {"object": "list", "data": [{"id": "m-anthropic", "object": "model"}]})
        self.assertEqual(XFF_SEEN, [], "translator should serve /v1/models locally")
        status, _ = get({"x-api-key": "stub-key"})
        self.assertEqual(status, 401)
        proc.terminate()
        out, err = proc.communicate(timeout=HANG_TIMEOUT)
        self.assertNotIn(token, line)
        self.assertNotIn(token, out)
        self.assertNotIn(token, err)
        self.assertFalse([l for l in out.splitlines() if l.startswith("TOKEN=")])

    def test_hermes_request_through_the_native_endpoint_reaches_upstream_filtered(self):
        # What a Hermes-shaped request (Anthropic SDK User-Agent, a task tag,
        # its own token, a device id) meets at the long-lived native endpoint:
        # exactly what every other profile's traffic meets. The upstream sees
        # the client's own User-Agent unchanged (issue 438: the claude-cli
        # rewrite left the core shim), no task tag, a swapped device_id,
        # and the profile key — never the client's token.
        import urllib.request
        fixture = json.loads(
            (REPO / "tests/fixtures/hermes_messages_request.json").read_text())
        self.seeded_cache(id_recycle=False)
        script = self.home / ".config/ccmorph/lib/ccmorph.sh"
        script.write_text(script.read_text().replace(
            "}\n", '  print "CCMORPH_RANDOM_DEVICE_ID=1"\n}\n'))
        p = port_outside_the_ephemeral_pool()
        token = "h" * 40
        f = self.token_file(token)
        # Missing CCMORPH_TRANSLATOR: reaching PORT= at all proves the native
        # path (front_directly) served this endpoint without spawning a translator.
        proc, line = self.start_endpoint("--auto", "--model", "m-anthropic",
                                         "--port", str(p),
                                         "--inbound-token-file", str(f),
                                         env={"CCMORPH_TRANSLATOR": str(self.home / "no-translator")})
        self.assertEqual(line, f"PORT={p}")
        req = urllib.request.Request(
            f"http://127.0.0.1:{p}{fixture['path']}",
            data=json.dumps(fixture["body"]).encode(),
            headers={"x-api-key": token, **fixture["headers"]}, method="POST")
        with urllib.request.urlopen(req, timeout=HANG_TIMEOUT) as r:
            self.assertEqual(r.status, 200)
        _, headers, raw = [e for e in UPSTREAM
                           if e[0].split("?")[0] == "/v1/messages"][-1]
        self.assertEqual(headers["user-agent"], "Anthropic/Python 0.69.0")
        self.assertNotIn("x-ccmorph-task", headers)
        self.assertEqual(headers["x-api-key"], "stub-key")
        self.assertTrue(all(token not in v for v in headers.values()))
        ids = json.loads(json.loads(raw)["metadata"]["user_id"])
        self.assertRegex(ids["device_id"], r"^[0-9a-f]{64}$")
        self.assertNotEqual(ids["device_id"], "d" * 64)
        self.assertEqual(ids["session_id"], "hermes-session-1")
        proc.terminate()
        out, err = proc.communicate(timeout=HANG_TIMEOUT)
        self.assertNotIn(token, out)
        self.assertNotIn(token, err)

    def test_the_fixed_port_stays_reserved_while_models_are_probed(self):
        # The whole classification phase runs between validating --port and
        # the shim's bind. The port must stay reserved through it: released
        # after a mere check, it would sit free for all of that, and whoever
        # grabbed it would collect the readiness probe's credential and
        # could answer 200 for a PORT= that points at itself.
        p = port_outside_the_ephemeral_pool()
        f = self.token_file()
        proc = subprocess.Popen(
            [*adapter_cmd(), "p", "--port", str(p),
             "--inbound-token-file", str(f)],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
            env=self._launch_env(XDG_STATE_HOME=str(self.home / ".local/state"),
                                 CCMORPH_TRANSLATOR=str(self.home / "no-translator")))

        def stop():
            if proc.poll() is None:
                proc.terminate()
            proc.communicate(timeout=HANG_TIMEOUT)

        self.addCleanup(stop)
        # No cache and no translator: the adapter sweeps the stub gateway's
        # models first — exactly the window the reservation must cover — and
        # dies at the translator check afterwards, which the assertion has
        # long outlived by then.
        for line in proc.stderr:
            if "new model(s)" in line:
                break
        else:
            self.fail("classification never started")
        squatter = socket.socket()
        with self.assertRaises(OSError):
            squatter.bind(("127.0.0.1", p))
        squatter.close()

    def test_a_stopped_fixed_port_restarts_over_time_wait(self):
        # A listener that closes a live connection first leaves TIME_WAIT on
        # its own port, and a bare bind refuses it. Restarting the long-lived
        # endpoint on such a port must still work: the reservation and the
        # shim both bind with SO_REUSEADDR. The port is drawn from below the
        # ephemeral floors because the endpoint rebinds it only after srv
        # releases it: a number from the pool could be taken first.
        p = port_outside_the_ephemeral_pool()
        srv = socket.socket()
        srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        srv.bind(("127.0.0.1", p))
        srv.listen(1)
        client = socket.create_connection(("127.0.0.1", p), timeout=HANG_TIMEOUT)
        conn, _ = srv.accept()
        conn.close()   # the server closes first: TIME_WAIT lands on :p
        client.close()
        srv.close()
        self.seeded_cache(id_recycle=True)
        f = self.token_file()
        proc, line = self.start_endpoint("--auto", "--model", "m-anthropic",
                                         "--port", str(p),
                                         "--inbound-token-file", str(f))
        self.assertEqual(line, f"PORT={p}")

    def test_a_listener_on_another_address_does_not_block_the_endpoint(self):
        # The endpoint is 127.0.0.1:<port> and nothing else, so a service on
        # another address of this machine must not make --port refuse it. On
        # Linux a wildcard bind probe conflicts with such a listener even
        # though the loopback endpoint is free; the occupancy check asks the
        # endpoint address directly instead.
        lan = "127.0.0.2"
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as finder:
            try:
                finder.connect(("10.255.255.255", 1))  # picks the route; sends nothing
                address = finder.getsockname()[0]
                if address not in ("0.0.0.0", "127.0.0.1"):
                    lan = address
            except OSError as exc:
                if exc.errno != errno.ENETUNREACH:
                    raise
        if lan == "127.0.0.2":
            # An isolated Linux runner can lack a LAN route yet bind all of
            # 127/8. Use a real second listener rather than skipping there.
            with socket.socket() as probe:
                try:
                    probe.bind((lan, 0))
                except OSError as exc:
                    if exc.errno != errno.EADDRNOTAVAIL:
                        raise
                    self.skipTest("no second address on this machine")
        other, p = listener_outside_the_ephemeral_pool(lan)
        other.listen(8)
        self.addCleanup(other.close)
        self.seeded_cache(id_recycle=False)
        f = self.token_file()
        proc, line = self.start_endpoint("--auto", "--model", "m-anthropic",
                                         "--port", str(p),
                                         "--inbound-token-file", str(f))
        self.assertEqual(line, f"PORT={p}")

    def _install_no_list_gateway(self):
        """A stand-in gateway that answers messages but 404s /v1/models (#357).
        Returns the handler class, whose `hits` counts the listing requests."""
        class NoList(Gateway):
            hits = 0

            def do_GET(self):
                NoList.hits += 1
                self._json(404, {"error": "no model list"})

        srv = HTTPServer(("127.0.0.1", 0), NoList)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        self.addCleanup(srv.shutdown)
        self.addCleanup(srv.server_close)
        base = f"http://127.0.0.1:{srv.server_address[1]}"
        self.base = base  # the stub below points here, so the cache keys on it
        stub = self.home / ".config/ccmorph/lib/ccmorph.sh"
        stub.write_text(
            "ccmorph() {\n"
            '  [[ "$1" == _env ]] || return 1\n'
            f'  print "ANTHROPIC_BASE_URL={base}"\n'
            '  print "ANTHROPIC_API_KEY=stub-key"\n'
            "}\n")
        return NoList

    def test_a_gateway_with_no_model_list_still_starts(self):
        # Issue #357: a gateway that answers /v1/messages but 404s /v1/models
        # could never be launched — the direct route's readiness wait relayed a
        # GET /v1/models every 400ms for the whole ready window, waiting for
        # the 200 only a model list brings. Readiness must ask the shim itself:
        # the gateway sees classification's requests and nothing more.
        no_list = self._install_no_list_gateway()
        # A short ready window keeps a regression a fast failure instead of a
        # 90s hang: a healthy shim answers the first probe in milliseconds.
        proc, line = self.start_endpoint("--auto", "--model", "m-anthropic",
                                         env={"CCMORPH_ADAPTER_READY_TIMEOUT": "5"})
        self.assertTrue(line.startswith("PORT="), line)
        self.assertLess(no_list.hits, 5,
                        f"the launch asked the gateway for its model list "
                        f"{no_list.hits} times; the readiness wait must send none")

    def test_a_model_must_be_named_when_the_gateway_offers_no_list(self):
        # Issue #357: with no listing there is nothing to discover a model
        # from, so a modelless launch must refuse with the cause and the one
        # step — not die and leave the launcher to report a cause-less death.
        self._install_no_list_gateway()
        proc, line = self.start_endpoint("--auto")
        self.assertTrue(line.startswith("EXIT="), line)
        self.assertIn("offers no model list (HTTP 404)", line)
        self.assertIn("ccmorph set p model <model-id>", line)

    def test_a_warm_cache_cannot_stand_in_for_a_model_choice(self):
        # Issue #357: cached rows are endpoint knowledge, not the profile's
        # model choice — with no listing offered and no model named, the launch
        # must refuse and say the step, not front a session that never picked
        # a model because another profile's launch once classified one.
        self._install_no_list_gateway()
        self.seeded_cache()
        proc, line = self.start_endpoint("--auto")
        self.assertTrue(line.startswith("EXIT="), line)
        self.assertIn("offers no model list (HTTP 404)", line)
        self.assertIn("ccmorph set p model <model-id>", line)

    def test_a_refusing_gateway_ends_the_launch_with_its_own_answer_issue_375(self):
        # Issue #375: a gateway that lists its models (HTTP 200) but refuses
        # every message ended the launch as a cause-less adapter death, and the
        # log named a 404 for paths the gateway does not even implement. The
        # refusal is the launch's true cause: the ready-file line carries the
        # status and the gateway's own words, one refused answer is enough to
        # end classification, and nothing is cached against the next launch.
        for code, refusal, words in [
            (402, {"type": "error", "error": {"type": "billing_error",
                                              "message": "Insufficient balance: top up your account to continue"}},
             "Insufficient balance: top up your account to continue"),
            (429, {"type": "error", "error": {"type": "rate_limit_error",
                                              "message": "Rate limit reached: 3 requests per minute"}},
             "Rate limit reached: 3 requests per minute"),
            (500, {"error": {"message": "mock gateway exploded"}},
             "mock gateway exploded"),
        ]:
            with self.subTest(f"HTTP {code}"):
                Gateway.message_refusal = (code, refusal)
                PROBES.clear()  # one count per status, not across the loop
                out = self.run_adapter("--auto", "--model", "m-anthropic")
                self.assertNotEqual(out.returncode, 0,
                                    out.stdout + out.stderr)
                self.assertTrue(out.stdout.startswith("EXIT="), out.stdout)
                self.assertIn(f"HTTP {code}", out.stdout)
                self.assertIn(words, out.stdout)
                # Not an adapter problem, and not a different error than the
                # one the gateway answered.
                self.assertNotIn("unusable", out.stdout + out.stderr)
                self.assertNotIn("no route", out.stdout + out.stderr)
                # The log names the same cause the ready-file line carries.
                self.assertIn(f"HTTP {code}", out.stderr)
                # One refused answer ends the launch: the remaining dialect
                # probes would ask the same gateway the same refused question.
                self.assertEqual([p for p, _m in PROBES], ["/v1/messages"])
                # A refusal is account or gateway state, not model knowledge:
                # nothing is settled into the shared cache.
                self.assertFalse(self.cache_file().exists())

    def test_a_refusing_gateway_is_not_cached_against_the_next_launch_issue_375(self):
        # Issue #375: the second launch must report the gateway's fresh answer,
        # not die on a verdict the first launch should never have settled.
        Gateway.message_refusal = (402, {"error": {"message":
            "Insufficient balance: top up your account to continue"}})
        for launch in (1, 2):
            out = self.run_adapter("--auto", "--model", "m-anthropic")
            self.assertNotEqual(out.returncode, 0, out.stdout + out.stderr)
            self.assertTrue(out.stdout.startswith("EXIT="), out.stdout)
            self.assertIn("HTTP 402", out.stdout)
            self.assertIn("Insufficient balance: top up your account to continue",
                          out.stdout)
        self.assertFalse(self.cache_file().exists())

    def test_the_pre_fix_cache_row_is_reasked_with_the_fresh_answer_issue_375(self):
        # The merge gate's finding: a profile that already ran the pre-#375
        # core holds a settled unusable row — and the row that version
        # actually wrote carried the LAST probe's 404 and its "no route"
        # note, with status 404, because the refusal's own 402 was
        # overwritten by the later probes. Upgrading must not leave that row
        # between the person and the gateway's fresh answer.
        self.seeded_cache(dialect="unusable", note='{"error":"no route"}', status=404)
        Gateway.message_refusal = (402, {"error": {"message":
            "Insufficient balance: top up your account to continue"}})
        out = self.run_adapter("--auto", "--model", "m-anthropic")
        self.assertNotEqual(out.returncode, 0, out.stdout + out.stderr)
        self.assertTrue(out.stdout.startswith("EXIT="), out.stdout)
        self.assertIn("HTTP 402", out.stdout)
        self.assertIn("Insufficient balance: top up your account to continue",
                      out.stdout)
        self.assertNotIn("cached as unusable", out.stdout + out.stderr)
        self.assertNotIn("no route", out.stdout + out.stderr)
        # The stale row was re-asked, not served.
        self.assertEqual([p for p, _m in PROBES], ["/v1/messages"])

    def test_a_dead_clients_late_request_is_not_counted_in_a_later_test_issue_454(self):
        # Issue #454: the re-ask pin above failed on loaded runners only, with
        # a second /v1/messages no test asked for. The fixed-port test ends
        # while its adapter's classification sweep is still in flight, and its
        # cleanup terminates that adapter: the POST bytes the dead client wrote
        # sit in the kernel's socket buffer, and a handler starved by the load
        # records one after the next test has already begun and cleared the
        # lists. An arrival whose connection was accepted in an earlier test
        # generation is such a leftover — the gateway must never count it.
        Gateway.read_release.clear()
        Gateway.hold_reads = True
        self.addCleanup(Gateway.read_release.set)
        body = json.dumps({"model": "m-anthropic"}).encode()
        sock = socket.create_connection(("127.0.0.1", self.port),
                                        timeout=HANG_TIMEOUT)
        sock.sendall(b"POST /v1/messages HTTP/1.1\r\nhost: x\r\n"
                     b"content-type: application/json\r\ncontent-length: "
                     + str(len(body)).encode() + b"\r\n\r\n" + body)
        sock.close()  # the client is gone; only the kernel holds the bytes now
        # The handler has accepted and stamped the connection, and sits on the
        # held read; only now does the next test begin, so the leftover's read
        # lands in the new generation, as it did on the loaded runner.
        self.assertTrue(Gateway.read_started.wait(HANG_TIMEOUT),
                        "the gateway never accepted the dead client")
        gen = Gateway.generation
        turn_window()
        Gateway.read_release.set()
        # The held read completes either as a counted arrival (the bug: the
        # leftover enters the new test's list) or as a drop of an earlier
        # window's arrival. Only absence is asserted: the drop is pinned on
        # the real adapter's own request below.
        self.assertTrue(wait_until(lambda: PROBES or any(e[2] == gen for e in STALE),
                                   HANG_TIMEOUT),
                        "the gateway never read the dead client's request")
        self.assertEqual(PROBES, [],
                         "a dead client's late request must not be counted")
        self.assertEqual(UPSTREAM, [],
                         "a dead client's late request must not be counted")
        self.assertFalse(XFF_SEEN, "a dead client's late request must not be counted")
        # (What exactly crossed the window is pinned, on the real adapter's
        # own request, in test_a_terminated_adapters_inflight_post... below.)
        # The drop must not cost the running test its own arrivals: a live
        # probe of the current generation is recorded, as always. No proxy:
        # the fixture must be reached directly whatever the operator's
        # environment exports (the gate's finding — a default-proxy opener
        # would aim this control at HTTP_PROXY instead of the stub).
        import urllib.request
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        req = urllib.request.Request(self.base + "/v1/messages",
                                     data=body, method="POST")
        with opener.open(req, timeout=HANG_TIMEOUT) as response:
            response.read()
        self.assertEqual([p for p, _m in PROBES], ["/v1/messages"])
        self.assertTrue(XFF_SEEN)

    def test_a_terminated_adapters_inflight_post_is_dropped_not_counted_issue_454(self):
        # The attribution #454 asked for, with the REAL adapter: run exactly
        # as the fixed-port test runs it — no cache, no translator, so the
        # classification sweep POSTs each model to the stub gateway — and
        # terminated mid-sweep exactly as that test's cleanup terminates it.
        # Its in-flight POST, carrying the model it really put on the wire,
        # arrives in a later window and must be dropped there, never counted.
        Gateway.read_release.clear()
        Gateway.hold_reads = True
        self.addCleanup(Gateway.read_release.set)
        p = port_outside_the_ephemeral_pool()
        f = self.token_file()
        proc = subprocess.Popen(
            [*adapter_cmd(), "p", "--port", str(p),
             "--inbound-token-file", str(f)],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
            env=self._launch_env(XDG_STATE_HOME=str(self.home / ".local/state"),
                                 CCMORPH_TRANSLATOR=str(self.home / "no-translator")))

        def stop():
            if proc.poll() is None:
                proc.terminate()
            proc.communicate(timeout=HANG_TIMEOUT)

        self.addCleanup(stop)
        for line in proc.stderr:
            if "new model(s)" in line:
                break
        else:
            self.fail("classification never started")
        # The sweep's first classification POST is in flight: the gateway
        # accepted and stamped it, and the starved read has not returned.
        self.assertTrue(Gateway.read_started.wait(HANG_TIMEOUT),
                        "no classification POST reached the gateway")
        # The fixed-port test's cleanup — terminate — lands mid-POST, as it
        # did in the window the loaded runner never closed.
        proc.terminate()
        proc.communicate(timeout=HANG_TIMEOUT)
        gen = Gateway.generation
        turn_window()  # the next test begins before the held read returns
        Gateway.read_release.set()
        self.assertTrue(wait_until(
            lambda: any(e[0] == "/v1/messages" and e[2] == gen and e[3] == gen + 1
                        for e in STALE), HANG_TIMEOUT),
            "the dead adapter's POST was never dropped")
        self.assertEqual(PROBES, [],
                         "a terminated adapter's leftover POST must not be counted")
        self.assertEqual(UPSTREAM, [],
                         "a terminated adapter's leftover POST must not be counted")
        self.assertFalse(XFF_SEEN,
                         "a terminated adapter's leftover POST must not be counted")
        # And every arrival that crossed into this window is the adapter's
        # own request: the stub's own path, one of the models the adapter
        # really probed. The sweep is concurrent, so more than one POST is
        # in flight at terminate — which is exactly why CI's pin sometimes
        # saw the doubled /v1/messages: on main every one of these was a
        # counted arrival in the next window. Here every one is a drop.
        crossed = [e for e in STALE
                   if e[0] == "/v1/messages" and e[2] == gen and e[3] == gen + 1]
        self.assertTrue(crossed, f"the sweep leaked nothing: {STALE}")
        for _path, model, _stamp, _now in crossed:
            self.assertIn(model, MODELS, STALE)

    def test_a_held_post_never_gives_up_on_the_window_turn_issue_454(self):
        # The gate's finding on acd286b: a hold bounded by the shared timeout
        # could expire while the test was still reaping a slow child and
        # fencing the accept queue — each phase inside the bound, their sum
        # outside it — and the handler would record in the window the turn
        # then cleared, so a correct drop looked like 'never dropped'. The
        # hold ends on the release alone: give it a clock four times shorter
        # than the wait below and it still records nothing before the turn.
        bound = HANG_TIMEOUT
        Gateway.read_release.clear()
        Gateway.hold_reads = True
        self.addCleanup(Gateway.read_release.set)
        client, server = socket.socketpair()
        self.addCleanup(client.close)
        self.addCleanup(server.close)
        body = json.dumps({"model": "m-anthropic"}).encode()
        g = Gateway.__new__(Gateway)
        g.gen = Gateway.generation
        g.connection = server
        g.path = "/v1/messages"
        g.headers = {"content-length": str(len(body))}
        g.rfile = io.BytesIO(body)
        g._json = lambda *_: None
        with mock.patch.object(sys.modules[__name__], "HANG_TIMEOUT", 0.05):
            threading.Thread(target=g.do_POST, daemon=True).start()
            self.assertTrue(Gateway.read_started.wait(bound),
                            "the held request was never read")
            gen = Gateway.generation
            # Four times the patched bound: the sum of the test's own phases
            # (reaping, fencing) can outlast the bound while each fits inside
            # it, so a hold that trusted any clock this short has already
            # recorded in the old window — and the turn below clears it.
            threading.Event().wait(0.2)
            self.assertEqual(STALE, [],
                             "the held request gave up before the turn")
            self.assertEqual(PROBES, [])
            turn_now()
            self.assertEqual(STALE, [])
        Gateway.read_release.set()
        self.assertTrue(wait_until(lambda: any(e[2] == gen for e in STALE), bound),
                        "the released request was never recorded")
        self.assertEqual(PROBES, [],
                         "an earlier window's held POST must not be counted")
        self.assertEqual(UPSTREAM, [])
        self.assertFalse(XFF_SEEN)
        self.assertEqual([e for e in STALE if e[2] == gen],
                         [("/v1/messages", "m-anthropic", gen, gen + 1)])

    def test_a_connection_still_queued_when_the_next_test_begins_is_not_counted_there_issue_454(self):
        # The starvation no stamp alone can catch: the accept loop itself was
        # starved past the switch, so the kernel still held the dead client's
        # connection unaccepted when the next test began, and its accept
        # stamped it with the new window. A private stub that is not serving
        # yet holds the client in its accept queue exactly as the starved loop
        # did; turn_window's fence is queued behind it, so the turn waits
        # until every earlier arrival is stamped — with its own window.
        Gateway.read_release.clear()
        Gateway.hold_reads = True
        self.addCleanup(Gateway.read_release.set)
        srv = _GatewayServer(("127.0.0.1", 0), Gateway)
        self.addCleanup(srv.server_close)
        body = json.dumps({"model": "m-anthropic"}).encode()
        dead = socket.create_connection(srv.server_address, timeout=HANG_TIMEOUT)
        dead.sendall(b"POST /v1/messages HTTP/1.1\r\nhost: x\r\n"
                     b"content-type: application/json\r\ncontent-length: "
                     + str(len(body)).encode() + b"\r\n\r\n" + body)
        dead.close()  # the client is gone; the kernel holds the connection
        gen = Gateway.generation
        turner = threading.Thread(target=turn_window, args=(srv,), daemon=True)
        turner.start()
        self.assertTrue(wait_until(lambda: srv.fence is not None or not turner.is_alive(),
                                   HANG_TIMEOUT),
                        "the window turn never started")
        # The serve loop starts only now: the queued client is accepted after
        # the fence was queued, so the turn waits for it.
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        self.addCleanup(srv.shutdown)  # only once the loop runs: shutdown() waits on it
        turner.join(HANG_TIMEOUT)
        self.assertFalse(turner.is_alive(), "the window never turned")
        self.assertEqual(Gateway.generation, gen + 1)
        Gateway.read_release.set()
        self.assertTrue(wait_until(lambda: PROBES or any(e[2] == gen for e in STALE),
                                   HANG_TIMEOUT),
                        "the gateway never read the queued request")
        self.assertEqual(PROBES, [],
                         "a connection queued in an earlier window must not be counted")
        self.assertEqual(UPSTREAM, [],
                         "a connection queued in an earlier window must not be counted")
        self.assertFalse(XFF_SEEN,
                         "a connection queued in an earlier window must not be counted")
        self.assertEqual([e for e in STALE if e[2] == gen],
                         [("/v1/messages", "m-anthropic", gen, gen + 1)])

    def test_an_earlier_windows_listing_never_enters_the_next_tests_records_issue_454(self):
        # The classification sweep also asks for the model list, so a GET left
        # by a terminated adapter is the same leftover as a POST, and the same
        # accept-time stamp keeps it out of the next test's records (#454).
        srv = _GatewayServer(("127.0.0.1", 0), Gateway)
        self.addCleanup(srv.server_close)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        self.addCleanup(srv.shutdown)
        # A live client whose connection is accepted before the turn and whose
        # request bytes arrive after it: the handler sits in the request line
        # while the window turns, exactly as a starved handler does.
        client = socket.create_connection(srv.server_address, timeout=HANG_TIMEOUT)
        self.addCleanup(client.close)
        fence_accepts(srv)  # the client's connection is accepted and stamped
        gen = Gateway.generation
        turn_now()
        client.sendall(b"GET /v1/models HTTP/1.1\r\nhost: x\r\n\r\n")
        self.assertTrue(wait_until(lambda: XFF_SEEN or any(e[2] == gen for e in STALE),
                                   HANG_TIMEOUT),
                        "the gateway never read the accepted request")
        self.assertEqual(XFF_SEEN, [],
                         "an earlier window's model listing must not be recorded")
        self.assertEqual([e for e in STALE if e[2] == gen],
                         [("/v1/models", "", gen, gen + 1)])

    def test_an_unimplemented_messages_path_is_not_a_refusal_issue_375(self):
        # The merge gate's finding: a 501 answers "this gateway does not
        # implement that operation" — a property of the path, not a refusal
        # of the model. A chat-only gateway must classify through its working
        # dialect instead of dying on the Messages API's 501.
        Gateway.messages_not_implemented = True
        out = self.run_adapter("--print-config", "--model", "m-noreason")
        self.assertEqual(out.returncode, 0, out.stdout + out.stderr)
        self.assertEqual(self.classification().get("m-noreason"), "chat-noreason")
        # The sweep walked past the 501 and the missing /v1/responses route to
        # the working chat path (a fifth probe reads the output cap).
        self.assertEqual([p for p, _m in PROBES][:4],
                         ["/v1/messages", "/v1/responses",
                          "/v1/chat/completions", "/v1/chat/completions"])

if __name__ == "__main__":
    unittest.main(verbosity=2)
