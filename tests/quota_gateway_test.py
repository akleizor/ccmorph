#!/usr/bin/env python3
"""#1213: a gateway answering 401 or a 5xx is not an idle, healthy profile.

`ccmorph quota` asks a gateway's own listing endpoint with the profile's key.
The probe used to keep only whether *any* HTTP answer came back, so a refused
credential or a broken gateway printed exactly the row of a healthy profile
that had spent nothing, and `--json` claimed `checked: true` on a key the
gateway refused. Only silence changed the wording.

These tests drive the real checkout binary against a loopback stub, one status
at a time, then against the same profile with the listener stopped. Each live
invocation must send exactly one `GET /v1/models?limit=1` with the profile's
own key, and no response body or key may reach the screen.
"""

from __future__ import annotations

import http.server
import json
import os
import shutil
import socket
import subprocess
import tempfile
import threading
import unittest
from pathlib import Path

from support import HANG_TIMEOUT, needs_loopback, path_without, wait_until

ROOT = Path(__file__).resolve().parents[1]

# macOS reaches the login Keychain through `security`, and an isolated HOME
# does not isolate it: quota's first secureDirs migrates a plaintext api_key
# through security, which would write this fixture's key into the operator's
# login keychain. The stub answers the way a scratch HOME does, "no default
# keychain", so KeychainMigrate skips every conf and nothing leaves the test.
SECURITY = (
    "#!/bin/sh\n"
    "printf 'security: SecKeychainCopyDefault: A default keychain could not be found.\\n' >&2\n"
    "exit 1\n"
)

# Two canaries: the key must never be printed, and the stub's body is a secret
# shape the verdict must not echo (INTENT 5).
KEY = "sk-secret"
BODY_CANARY = "secret"

# The fresh home's row, before any receipt exists: the verdict prints beside
# this report without replacing it.
NO_RECEIPTS = (
    "API key and provider profiles\n"
    "gw\n"
    "  no session has written a receipt yet\n"
    "  launch one: ccmorph run gw\n"
)

PROXY_AND_CA = {
    "HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy",
    "NO_PROXY", "no_proxy", "ALL_PROXY", "all_proxy",
    "NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "SSL_CERT_DIR",
    "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE",
}


@needs_loopback  # the stub gateway binds a real port
class QuotaGatewayVerdicts(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        root = Path(self.temp.name)
        self.home = root / "home"
        self.tmpdir = root / "tmp"
        self.state = root / "state"
        self.xdg_config = root / "xdg-config"
        self.xdg_state = root / "xdg-state"
        self.xdg_cache = root / "xdg-cache"
        self.bindir = root / "bin"
        for directory in (self.home, self.tmpdir, self.state, self.xdg_config,
                          self.xdg_state, self.xdg_cache, self.bindir):
            directory.mkdir()
        security = self.bindir / "security"
        security.write_text(SECURITY)
        security.chmod(0o755)

        self.requests = []
        self.lock = threading.Lock()
        self.status = 200
        fixture = self

        class Gateway(http.server.BaseHTTPRequestHandler):
            def log_message(self, format, *args):
                pass

            def do_GET(self):
                with fixture.lock:
                    fixture.requests.append({
                        "method": self.command,
                        "path": self.path,
                        "x_api_key": self.headers.get("x-api-key"),
                        "authorization": self.headers.get("Authorization"),
                    })
                    status = fixture.status
                body = json.dumps({"error": BODY_CANARY}).encode()
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                try:
                    self.wfile.write(body)
                except OSError:
                    pass

        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Gateway)
        self.port = self.server.server_port
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.addCleanup(self.thread.join)
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)
        self.base = f"http://127.0.0.1:{self.port}"
        self.conf = self.state / "gw.conf"
        self.write_conf()

    def write_conf(self):
        # A named API-key profile pointing at the loopback stub, exactly as
        # config would leave it: mode 0600, the key on its own line.
        self.conf.write_text(
            f"type=apikey\nbase_url={self.base}\napi_key={KEY}\n")
        self.conf.chmod(0o600)

    def env(self):
        """A home of this test's own, and none of the operator's tools.

        The suite's rule (#774, REVIEW.md): every setting a subject reads is
        pinned here — HOME, TMPDIR, the XDG roots, and no proxy or extra-CA
        variable from the shell running the tests. PATH carries this test's
        own `security` first, and no host `security` at all: an isolated HOME
        still shares the operator's login Keychain (REVIEW.md rule 3)."""
        env = {key: value for key, value in os.environ.items()
               if not key.startswith(("CCMORPH_", "ANTHROPIC_", "CLAUDE_"))
               and key not in PROXY_AND_CA
               and key not in ("TMPDIR", "ZDOTDIR", "FPATH")}
        env.update({
            "HOME": str(self.home),
            "SHELL": "/bin/bash",
            "TMPDIR": str(self.tmpdir),
            "PATH": str(self.bindir) + os.pathsep + path_without("security"),
            "CCMORPH_STATE_DIR": str(self.state),
            # The install this checkout is: libexec/ sits beside it.
            "CCMORPH_LIB_DIR": str(ROOT / "lib"),
            "XDG_CONFIG_HOME": str(self.xdg_config),
            "XDG_STATE_HOME": str(self.xdg_state),
            "XDG_CACHE_HOME": str(self.xdg_cache),
            "NO_COLOR": "1",
        })
        return env

    def run_cli(self, *args):
        before = len(self.requests)
        result = subprocess.run(
            [str(ROOT / "bin/ccmorph"), *args], env=self.env(),
            capture_output=True, text=True, timeout=HANG_TIMEOUT)
        with self.lock:
            return result, self.requests[before:]

    def assert_no_canary(self, result):
        for stream in (result.stdout, result.stderr):
            self.assertNotIn(KEY, stream)
            self.assertNotIn(BODY_CANARY, stream)

    def assert_one_probe(self, requests):
        self.assertEqual(len(requests), 1, requests)
        request = requests[0]
        self.assertEqual(request["method"], "GET")
        self.assertEqual(request["path"], "/v1/models?limit=1")
        self.assertEqual(request["x_api_key"], KEY)
        self.assertEqual(request["authorization"], "Bearer " + KEY)

    def test_the_env_reaches_only_the_tests_own_security(self):
        # REVIEW.md rule 3: the host's `security` talks to the real login
        # Keychain, which an isolated HOME does not isolate.
        self.assertEqual(shutil.which("security", path=self.env()["PATH"]),
                         str(self.bindir / "security"))

    def assert_live(self, status, verdict, reason=None, next_step=None):
        """A reachable gateway's row in text and JSON, and its one probe."""
        self.status = status
        text, requests = self.run_cli("quota", "gw")
        self.assertEqual(text.returncode, 0, text.stderr)
        self.assertEqual(text.stderr, "")
        self.assert_no_canary(text)
        self.assert_one_probe(requests)
        expected = NO_RECEIPTS + (verdict + "\n" if verdict else "")
        self.assertEqual(text.stdout, expected)

        machine, requests = self.run_cli("quota", "gw", "--json")
        self.assertEqual(machine.returncode, 0, machine.stderr)
        self.assertEqual(machine.stderr, "")
        self.assert_no_canary(machine)
        self.assert_one_probe(requests)
        doc = json.loads(machine.stdout)
        self.assertEqual(len(doc["profiles"]), 1, doc)
        row = doc["profiles"][0]
        self.assertEqual(row["profile"], "gw")
        # The no-receipts report is unchanged by the probe's verdict.
        self.assertTrue(row["spend"]["no_receipts_yet"])
        self.assertEqual(row["spend"]["month_usd"], 0)
        self.assertEqual(row["error"], "")
        self.assertEqual(row["checked"], status < 400)
        if reason is None:
            self.assertNotIn("gateway_probe_error", row)
        else:
            self.assertEqual(row["gateway_probe_error"], {
                "status": status, "reason": reason, "next_step": next_step})

    def test_200_idle_gateway_stays_healthy(self):
        self.assert_live(200, "")

    def test_401_refusal_names_the_config_command(self):
        self.assert_live(401,
                         "  sign-in refused — replace it: ccmorph config gw",
                         "sign-in refused", "replace it: ccmorph config gw")

    def test_500_server_error_names_doctor(self):
        self.assert_live(500,
                         "  gateway answered 500 — check it: ccmorph doctor gw",
                         "gateway answered 500", "check it: ccmorph doctor gw")

    def test_503_keeps_its_own_status(self):
        self.assert_live(503,
                         "  gateway answered 503 — check it: ccmorph doctor gw",
                         "gateway answered 503", "check it: ccmorph doctor gw")

    def test_unreachable_keeps_its_wording_and_earns_no_diagnostic(self):
        self.server.shutdown()
        self.thread.join(HANG_TIMEOUT)
        self.server.server_close()

        def closed():
            try:
                with socket.create_connection(("127.0.0.1", self.port),
                                              timeout=HANG_TIMEOUT):
                    return False
            except OSError:
                return True

        self.assertTrue(wait_until(closed, HANG_TIMEOUT))

        text, requests = self.run_cli("quota", "gw")
        self.assertEqual(text.returncode, 0, text.stderr)
        self.assertEqual(text.stderr, "")
        self.assert_no_canary(text)
        self.assertEqual(requests, [])
        self.assertEqual(text.stdout, NO_RECEIPTS +
                         "  gateway not reachable — spend from local receipts only\n"
                         "  check it: ccmorph doctor gw\n")

        machine, requests = self.run_cli("quota", "gw", "--json")
        self.assertEqual(machine.returncode, 0, machine.stderr)
        self.assertEqual(machine.stderr, "")
        self.assert_no_canary(machine)
        self.assertEqual(requests, [])
        row = json.loads(machine.stdout)["profiles"][0]
        self.assertEqual(row["checked"], False)
        self.assertNotIn("gateway_probe_error", row)
        self.assertTrue(row["spend"]["no_receipts_yet"])
        self.assertEqual(row["spend"]["month_usd"], 0)
        self.assertEqual(row["error"], "")

    # quota's endpoint question must dial the route the profile's own session
    # takes, decided by the same netroute resolver the shims use: a gateway
    # reachable only through the profile's env.CCMORPH_UPSTREAM_PROXY is
    # answered by that proxy — never "gateway not reachable" from the
    # machine's own route, and never a verdict an ambient route's answer
    # decides for it. The knob profile below is that live probe.
    KNOB_BASE = "http://203.0.113.9:8080"  # TEST-NET-3: no route by any other path

    PROXY_PASSWORD = "proxy-canary-pass"

    def proxy_url(self, port):
        return f"http://proxy-canary-user:{self.PROXY_PASSWORD}@127.0.0.1:{port}"

    def assert_no_proxy_canary(self, result, port):
        self.assert_no_canary(result)
        for stream in (result.stdout, result.stderr):
            for value in (self.proxy_url(port), "proxy-canary-user", self.PROXY_PASSWORD):
                self.assertNotIn(value, stream)

    def start_proxy(self, status):
        """A loopback forward proxy answering plain http:// targets: both curl
        and the Go probe ask a proxied gateway with its absolute URL."""
        seen = []
        fixture = self

        class Proxy(http.server.BaseHTTPRequestHandler):
            def log_message(self, format, *args):
                pass

            def do_GET(self):
                with fixture.lock:
                    seen.append({
                        "path": self.path,
                        "x_api_key": self.headers.get("x-api-key"),
                        "authorization": self.headers.get("Authorization"),
                    })
                body = json.dumps({"data": [{"id": BODY_CANARY}]}).encode()
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                try:
                    self.wfile.write(body)
                except OSError:
                    pass

        server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Proxy)
        self.addCleanup(server.server_close)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(thread.join)
        self.addCleanup(server.shutdown)
        return server.server_address[1], seen

    def write_knob_conf(self, proxy_port):
        # The issue's profile above: no route to base_url by any other path,
        # the proxy the only way there.
        self.conf.write_text(
            "type=apikey\nbase_url=" + self.KNOB_BASE + "\napi_key=" + KEY +
            "\nenv.CCMORPH_UPSTREAM_PROXY=" + self.proxy_url(proxy_port) + "\n")
        self.conf.chmod(0o600)

    def test_knob_profile_reports_the_listing_the_proxy_serves(self):
        port, seen = self.start_proxy(200)
        self.write_knob_conf(port)

        text, requests = self.run_cli("quota", "gw")
        self.assertEqual(text.returncode, 0, text.stderr)
        self.assertEqual(text.stderr, "")
        self.assert_no_proxy_canary(text, port)
        self.assertEqual(requests, [])  # the machine's own route is never dialed
        self.assertEqual(text.stdout, NO_RECEIPTS)  # the listing answered: no verdict

        self.assertEqual(len(seen), 1, seen)  # one probe, through the proxy
        self.assertEqual(seen[0]["path"], self.KNOB_BASE + "/v1/models?limit=1")
        self.assertEqual(seen[0]["x_api_key"], KEY)
        self.assertEqual(seen[0]["authorization"], "Bearer " + KEY)

        machine, _ = self.run_cli("quota", "gw", "--json")
        self.assertEqual(machine.returncode, 0, machine.stderr)
        self.assert_no_proxy_canary(machine, port)
        row = json.loads(machine.stdout)["profiles"][0]
        self.assertEqual(row["checked"], True)
        self.assertNotIn("gateway_probe_error", row)
        self.assertEqual(len(seen), 2, seen)  # this invocation's own single probe

    def test_knob_profile_proxy_401_says_sign_in_refused(self):
        port, seen = self.start_proxy(401)
        self.write_knob_conf(port)

        text, _ = self.run_cli("quota", "gw")
        self.assertEqual(text.returncode, 0, text.stderr)
        self.assert_no_proxy_canary(text, port)
        self.assertEqual(text.stdout, NO_RECEIPTS +
                         "  sign-in refused — replace it: ccmorph config gw\n")
        self.assertEqual(len(seen), 1, seen)
        machine, _ = self.run_cli("quota", "gw", "--json")
        self.assert_no_proxy_canary(machine, port)
        row = json.loads(machine.stdout)["profiles"][0]
        self.assertEqual(row["checked"], False)
        self.assertEqual(row["gateway_probe_error"], {
            "status": 401, "reason": "sign-in refused",
            "next_step": "replace it: ccmorph config gw"})
        self.assertEqual(len(seen), 2, seen)

    def test_knob_profile_proxy_500_names_its_own_status(self):
        port, seen = self.start_proxy(500)
        self.write_knob_conf(port)

        text, _ = self.run_cli("quota", "gw")
        self.assertEqual(text.returncode, 0, text.stderr)
        self.assert_no_proxy_canary(text, port)
        self.assertEqual(text.stdout, NO_RECEIPTS +
                         "  gateway answered 500 — check it: ccmorph doctor gw\n")
        self.assertEqual(len(seen), 1, seen)
        machine, _ = self.run_cli("quota", "gw", "--json")
        self.assert_no_proxy_canary(machine, port)
        row = json.loads(machine.stdout)["profiles"][0]
        self.assertEqual(row["checked"], False)
        self.assertEqual(row["gateway_probe_error"], {
            "status": 500, "reason": "gateway answered 500",
            "next_step": "check it: ccmorph doctor gw"})
        self.assertEqual(len(seen), 2, seen)

    def test_knob_profile_proxy_403_stays_an_answer_without_verdict(self):
        # A listing permission refusal through the proxy proves the endpoint
        # is there; it is not a dead credential.
        port, seen = self.start_proxy(403)
        self.write_knob_conf(port)

        text, _ = self.run_cli("quota", "gw")
        self.assertEqual(text.returncode, 0, text.stderr)
        self.assert_no_proxy_canary(text, port)
        self.assertEqual(text.stdout, NO_RECEIPTS)
        machine, _ = self.run_cli("quota", "gw", "--json")
        self.assert_no_proxy_canary(machine, port)
        row = json.loads(machine.stdout)["profiles"][0]
        self.assertEqual(row["checked"], True)
        self.assertNotIn("gateway_probe_error", row)
        self.assertEqual(len(seen), 2, seen)

    def test_knob_profile_with_an_unreachable_proxy_stays_unreachable(self):
        # The knob routing a probe does not invent an endpoint: when even the
        # proxy it names answers nothing, the unreachable pair stands.
        # Keep the dead port reserved without listening, and give the ambient
        # route a healthy answer: it must not rescue a dead profile proxy.
        with socket.socket() as probe:
            probe.bind(("127.0.0.1", 0))
            port = probe.getsockname()[1]
            self.write_knob_conf(port)
            ambient_port, seen = self.start_proxy(200)
            env = self.env()
            env.update(HTTP_PROXY=f"http://127.0.0.1:{ambient_port}",
                       http_proxy=f"http://127.0.0.1:{ambient_port}")
            cmd = [str(ROOT / "bin/ccmorph"), "quota", "gw"]
            text = subprocess.run(cmd, env=env, capture_output=True, text=True,
                                  timeout=HANG_TIMEOUT)
            self.assertEqual(text.returncode, 0, text.stderr)
            self.assert_no_proxy_canary(text, port)
            self.assertEqual(self.requests, [])
            self.assertEqual(text.stdout, NO_RECEIPTS +
                             "  gateway not reachable — spend from local receipts only\n"
                             "  check it: ccmorph doctor gw\n")
            machine = subprocess.run(cmd + ["--json"], env=env, capture_output=True,
                                     text=True, timeout=HANG_TIMEOUT)
            self.assertEqual(machine.returncode, 0, machine.stderr)
            self.assert_no_proxy_canary(machine, port)
            self.assertEqual(self.requests, [])
            row = json.loads(machine.stdout)["profiles"][0]
            self.assertEqual(row["checked"], False)
            self.assertNotIn("gateway_probe_error", row)
            self.assertEqual(seen, [])

    def test_the_default_route_never_decides_while_the_knob_is_set(self):
        # The hypothesis above, made observable: an ambient route an outside
        # thing answers with 401 must not speak for a profile whose own
        # proxy answers 200.
        refuse_port, refused = self.start_proxy(401)
        ok_port, served = self.start_proxy(200)
        self.write_knob_conf(ok_port)

        env = self.env()
        env.update(NO_PROXY="other.invalid", no_proxy="*")
        for name in ("HTTP_PROXY", "http_proxy"):
            env[name] = f"http://127.0.0.1:{refuse_port}"
        result = subprocess.run([str(ROOT / "bin/ccmorph"), "quota", "gw"],
                                env=env, capture_output=True, text=True,
                                timeout=HANG_TIMEOUT)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assert_no_proxy_canary(result, ok_port)
        self.assertEqual(result.stdout, NO_RECEIPTS)  # no "sign-in refused"
        self.assertEqual(refused, [])                 # the ambient route was never dialed
        self.assertEqual(len(served), 1, served)      # the profile's route answered
