#!/usr/bin/env python3
"""#1250: the model listing, the quota reading and the router agree per model.

`ccmorph quota gultra --json` once reported only the pools the plan's summary
placed, while the profile served a wider list through its bridge — so Gemini
models ran unpaced and the router's numbers described someone else's quota.
These tests put ONE fixture (tests/fixtures/antigravity_quota_1250.json: the
bridge listing, the plan summary and the per-id model list) under all three
surfaces and demand exact set equality:

  * `ccmorph models gultra` answers through a fake cliproxyapi bridge that
    serves only that fixture — it 404s every other path and rejects a wrong
    key, so nothing can be inferred about a serve;
  * the quota JSON is the real quota.Main's, written by a Go subtest of this
    same package onto the same fixture;
  * `ccmorph router status` reads a snapshot built from that JSON and lists a
    per-ID verdict for every served ID, the configured exclusion included.

Every ID appears in all three, exactly once each, and is either paced by a
window that names it or exempted with its reason — an exempt row never shows
a slack. The router's read stays on the fresh snapshot: the fake bridge logs
no request after the listing command ends.

Run it against a built checkout:  make shim
         CCMORPH_LIB_DIR="$PWD/lib" uv run python -m pytest tests/antigravity_quota_test.py -q
"""

from __future__ import annotations

import json
import math
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path

from support import HANG_TIMEOUT, needs_loopback, path_without, wait_until

ROOT = Path(__file__).resolve().parents[1]
FIXTURE = ROOT / "tests" / "fixtures" / "antigravity_quota_1250.json"
EXEMPT = "no usable Antigravity quota window reported"

# The same keychain stub quota_gateway_test.py needs: an isolated HOME does
# not isolate the macOS login Keychain (REVIEW.md rule 3).
SECURITY = (
    "#!/bin/sh\n"
    "printf 'security: SecKeychainCopyDefault: A default keychain could not be found.\\n' >&2\n"
    "exit 1\n"
)

# The fake cliproxyapi: `-h` answers the version banner the bridge config is
# gated on; `-config <yaml>` binds the config's own port and key and serves
# ONLY the fixture's listing at /v1/models. Any other path, or a wrong key,
# is a miss the test can see in the request log: the bridge cannot invent a
# model this file does not list.
FAKE_BRIDGE = '''#!%s
import http.server, json, os, sys
if "-h" in sys.argv:
    print("CLIProxyAPI Version: v8.0.76-akleizor.7")
    sys.exit(0)
conf = sys.argv[sys.argv.index("-config") + 1]
port, key = None, None
keys = False
for line in open(conf):
    if line.startswith("port:"):
        port = int(line.split(":", 1)[1])
    if line.startswith("api-keys:"):
        keys = True
        continue
    if keys and line.strip().startswith("- "):
        key = line.strip()[2:].strip().strip('"')
        keys = False
data = json.load(open(os.environ["FAKE_BRIDGE_FIXTURE"]))["bridge_listing"]
log = os.environ["FAKE_BRIDGE_LOG"]

class Bridge(http.server.BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        pass

    def do_GET(self):
        self.respond()

    def do_POST(self):
        self.respond()

    def respond(self):
        ok = self.headers.get("Authorization") == "Bearer " + key
        with open(log, "a") as f:
            f.write(self.command + " " + self.path + " " + ("ok" if ok else "reject") + "\\n")
        listed = ok and self.command == "GET" and self.path.split("?")[0] == "/v1/models"
        body = json.dumps(data).encode() if listed else b"{}"
        self.send_response(200 if listed else 404)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        try:
            self.wfile.write(body)
        except OSError:
            pass

http.server.ThreadingHTTPServer(("127.0.0.1", port), Bridge).serve_forever()
''' % sys.executable

PROXY_AND_CA = {
    "HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy",
    "NO_PROXY", "no_proxy", "ALL_PROXY", "all_proxy",
    "NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "SSL_CERT_DIR",
    "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE",
}

# The profile: an Antigravity provider whose conf routes a few of the served
# IDs and excludes one of them. The exclusion must stay in coverage while
# routing drops it.
GULTRA_CONF = """type=provider
provider=antigravity
model=gemini-4-carbon-high
env.ANTHROPIC_DEFAULT_SONNET_MODEL=claude-sonnet-4-6
env.ANTHROPIC_DEFAULT_OPUS_MODEL=gemini-4-hydrogen
excluded_models=gemini-4-neon-low
"""

# A sign-in of the fixture's own: the bridge check only reads its kind.
CRED = '{"type":"antigravity","access_token":"fixture-token","project_id":"p-fixture"}'


@needs_loopback  # the fake bridge binds a real port, as the real one does
class AntigravityQuotaCrossCheck(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        if not (ROOT / "libexec" / "ccmorph-core").exists():
            raise unittest.SkipTest("run `make shim` first: bin/ccmorph needs libexec/ccmorph-core")

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        root = Path(self.temp.name)
        self.home, self.tmpdir = root / "home", root / "tmp"
        self.state = root / "state"
        self.xdg_config, self.xdg_state, self.xdg_cache = (
            root / "xdg-config", root / "xdg-state", root / "xdg-cache")
        self.bindir = root / "bin"
        self.bridge_log = root / "bridge-requests"
        for d in (self.home, self.tmpdir, self.state, self.xdg_config,
                  self.xdg_state, self.xdg_cache, self.bindir):
            d.mkdir()
        stubs = {"security": SECURITY, "cliproxyapi": FAKE_BRIDGE,
                 "agy": "#!/bin/sh\nexit 127\n"}
        for name, body in stubs.items():
            p = self.bindir / name
            p.write_text(body)
            p.chmod(0o755)
        (self.state / "gultra.conf").write_text(GULTRA_CONF)
        auth = self.state / "auth" / "gultra"
        auth.mkdir(parents=True)
        (auth / "a.json").write_text(CRED)
        self.fixture_ids = [m["id"] for m in
                            json.loads(FIXTURE.read_text())["bridge_listing"]["data"]]

    def env(self):
        """The suite's isolated home (quota_gateway_test.py's pattern): none of
        the operator's CCMORPH/ANTHROPIC/CLAUDE settings, no proxy or extra-CA
        variable, and PATH with this test's own cliproxyapi, its own security
        and no host agy, security or cliproxyapi at all (REVIEW.md rule 3)."""
        env = {k: v for k, v in os.environ.items()
               if not k.startswith(("CCMORPH_", "ANTHROPIC_", "CLAUDE_"))
               and k not in PROXY_AND_CA
               and not k.startswith("MODEL_WINDOW_")
               and k not in ("CLAUDECODE", "TMPDIR", "ZDOTDIR", "FPATH")}
        env.update({
            "HOME": str(self.home),
            "TMPDIR": str(self.tmpdir),
            "PATH": str(self.bindir) + os.pathsep + path_without("cliproxyapi", "agy", "security"),
            "CCMORPH_STATE_DIR": str(self.state),
            "CCMORPH_LIB_DIR": str(ROOT / "lib"),
            "XDG_CONFIG_HOME": str(self.xdg_config),
            "XDG_STATE_HOME": str(self.xdg_state),
            "XDG_CACHE_HOME": str(self.xdg_cache),
            "NO_COLOR": "1",
            "FAKE_BRIDGE_FIXTURE": str(FIXTURE),
            "FAKE_BRIDGE_LOG": str(self.bridge_log),
        })
        return env

    def run_cli(self, *args):
        result = subprocess.run([str(ROOT / "bin/ccmorph"), *args], env=self.env(),
                                capture_output=True, text=True, timeout=HANG_TIMEOUT)
        for stream in (result.stdout, result.stderr):
            self.assertNotIn("fixture-token", stream)
            self.assertIsNone(re.search(r"\b[0-9a-f]{32}\b", stream),
                              "a bridge key reached the screen")
        return result

    def requests(self):
        if not self.bridge_log.exists():
            return []
        return [line for line in self.bridge_log.read_text().splitlines() if line]

    def quota_entry(self):
        """The real quota.Main's JSON over the same fixture, written by the Go
        subtest that drives quota.Main (not just the parser) with it."""
        if hasattr(self, "_entry"):
            return self._entry
        out = Path(self.temp.name) / "quota.json"
        env = os.environ.copy()
        env["CCMORPH_TEST_ANTIGRAVITY_QUOTA_JSON"] = str(out)
        result = subprocess.run(
            ["go", "test", "./quota", "-count=1",
             "-run", r"^TestAntigravityQuotaFixture$/^write-quota-json$"],
            cwd=ROOT, env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        doc = json.loads(out.read_text())
        self.assertEqual(len(doc["profiles"]), 1)
        self._entry = doc["profiles"][0]
        return self._entry

    def listed_ids(self):
        result = self.run_cli("models", "gultra")
        self.assertEqual(result.returncode, 0, result.stderr)
        printed = [line.split("\t")[0] for line in result.stdout.splitlines() if line.strip()]
        self.assertEqual(sorted(printed), sorted(self.fixture_ids),
                         "the unfiltered models listing is not the fixture's serve")
        # The fake served only the fixture, only at /v1/models, and only to
        # the key its own config carried: no inference, no wrong-key hit.
        self.assertTrue(wait_until(lambda: len(self.requests()) >= 2, HANG_TIMEOUT))
        for line in self.requests():
            self.assertEqual(line.split(" ")[0], "GET")
            self.assertEqual(line.split(" ")[1].split("?")[0], "/v1/models")
        self.assertNotIn("reject", [line.split(" ")[2] for line in self.requests()])
        # One command's bridge: released when the command ended.
        self.assertFalse((self.state / "auth" / ".gultra.bridge").exists())
        return printed

    def test_models_lists_exactly_the_fixture(self):
        self.assertTrue(self.listed_ids())

    def test_quota_covers_every_served_id(self):
        entry = self.quota_entry()
        self.assertEqual(entry["kind"], "antigravity")
        self.assertEqual(entry.get("error", ""), "")
        self.assertEqual(entry.get("coverage_error", ""), "")
        served = entry["served_models"]
        self.assertEqual(sorted(served), sorted(self.listed_ids()),
                         "quota's inventory is not the same listing models prints")
        paced = set()
        for w in entry["windows"]:
            if w["id"] in ("5h", "7d") and w.get("models") and w.get("used") is not None \
                    and math.isfinite(w["used"]) and 0 <= w["used"] <= 1 \
                    and (w.get("resets_at") or 0) > 0:
                paced.update(w["models"])
        exempt = entry["pacing_exemptions"]
        self.assertEqual({r for r in exempt.values()}, {EXEMPT},
                         "every exemption carries the reader's own reason")
        self.assertEqual(paced | set(exempt), set(served),
                         "every served ID has a window naming it or an exemption")
        self.assertEqual(paced & set(exempt), set())

    def test_router_status_agrees_per_id(self):
        entry = self.quota_entry()
        listed = self.listed_ids()
        self.assertEqual(sorted(entry["served_models"]), sorted(listed))
        before = len(self.requests())
        snapshot = {"read_at": time.time(), "entries": [entry]}
        # The snapshot lives under the state root (XDG_STATE_HOME/ccmorph/router),
        # not the profile root CCMORPH_STATE_DIR names: the two roots differ
        # exactly as paths.StateDir and paths.ProfileRoot spell them.
        router_dir = self.xdg_state / "ccmorph" / "router"
        router_dir.mkdir(parents=True)
        (router_dir / "quota.json").write_text(json.dumps(snapshot))
        result = self.run_cli("router", "status")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(self.requests()), before,
                         "a fresh snapshot must not start a bridge")
        rows = {}
        for line in result.stdout.splitlines():
            m = re.match(r"^    (\S+)\s+(paced|exempt|unknown)\b(.*)$", line)
            if m:
                self.assertNotIn(m.group(1), rows, "duplicate status verdict")
                rows[m.group(1)] = (m.group(2), m.group(3))
        self.assertEqual(set(rows), set(listed),
                         "status lists one verdict per served ID, exclusion included")
        status, rest = rows["gemini-4-neon-low"]
        self.assertEqual(status, "exempt")
        self.assertIn(EXEMPT, rest)
        self.assertNotIn("slack", rest, "an exempt model never shows a slack")
        status, rest = rows["gemini-4-argon-high"]  # listed, no usable reading
        self.assertEqual(status, "exempt")
        self.assertIn(EXEMPT, rest)
        self.assertNotIn("slack", rest)
        for model in ("gemini-4-carbon-high", "claude-sonnet-4-6", "gemini-4-hydrogen"):
            self.assertEqual(rows[model][0], "paced", model)
            self.assertIn("slack", rows[model][1], model)
        for model, (status, _) in rows.items():
            self.assertNotEqual(status, "unknown", f"{model} was left without a verdict")

    def test_the_env_hides_the_host_bridge_and_agy(self):
        # What the subject can find is only this test's own stubs: the host's
        # cliproxyapi, agy and security answer nowhere on this PATH (rule 3).
        env = self.env()["PATH"]
        self.assertEqual(shutil.which("cliproxyapi", path=env), str(self.bindir / "cliproxyapi"))
        self.assertEqual(shutil.which("agy", path=env), str(self.bindir / "agy"))
        self.assertEqual(shutil.which("security", path=env), str(self.bindir / "security"))


if __name__ == "__main__":
    unittest.main()
