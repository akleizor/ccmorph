#!/usr/bin/env python3
"""What a 200 from an over-limit request actually means.

The generator used to read every 200 as "accepted, therefore this model truncates
silently and has no observable ceiling". Three different things arrive as 200 and only
one of them is that:

  - the model refuses in 200 clothing, naming the reason in stop_reason
  - the model took the whole prompt, so the ceiling is merely above what was sent
  - the model quietly kept a prefix, and the tokens it reports are the ceiling

Conflating them cost a real probe: glm-5.2 was recorded as unmeasurable when it
had in fact reported its own limit through stop_reason. These tests pin each case
without sending anything, so the classification can be trusted before it is paid for.
"""

from __future__ import annotations

import os
import pathlib
import io
import json
import shutil
import sys
import tempfile
import unittest
import unittest.mock
import urllib.error
import urllib.request
from pathlib import Path

from support import HANG_TIMEOUT, helper_cmd, needs_loopback, stub_core







def _alive(pid):
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    return True


class MetadataCompatibility(unittest.TestCase):

    def test_real_route_subprocess_is_killed_on_deadline(self):
        import subprocess
        with tempfile.TemporaryDirectory() as tmp:
            lib = Path(tmp) / "lib"
            lib.mkdir()
            (lib / "ccmorph.sh").write_text('ccmorph() { exec sleep 30; }\n')
            stub_core(lib)
            # The outer wait includes cold interpreter startup; the deadline must
            # interrupt the blocking route, not benchmark the host's scheduler.
            env = {**os.environ, "CCMORPH_LIB_DIR": str(lib),
                   "CCMORPH_STATE_DIR": tmp}
            result = subprocess.run([*helper_cmd("context-probe"), "--profile", "gw",
                                     "--deadline", "0.2"], env=env,
                                    capture_output=True, text=True, timeout=HANG_TIMEOUT)
            self.assertIn("deadline reached", result.stderr)
            self.assertNotEqual(result.returncode, 0)


@needs_loopback  # the discovery gateway is a real listener: #611
class DiscoveryHTTP(unittest.TestCase):
    def setUp(self):
        import http.server
        import threading
        self.requests = []
        self.release = threading.Event()
        self.got = threading.Event()
        self.block_body = False
        # Fully declared chat models need no external catalogue. The vision-only
        # row is deliberately excluded by the listing contract.
        self.rows = [
            {"id": "a", "max_input_tokens": 128000},
            {"id": "b", "context_length": 128000},
            {"id": "unknown", "capabilities": {
                "vision": True, "chat_completion": False}}
        ]
        fixture = self
        class Gateway(http.server.BaseHTTPRequestHandler):
            def log_message(self, format, *args):
                pass
            def do_GET(self):
                fixture.requests.append((self.command, self.path,
                                         self.headers.get("anthropic-version")))
                fixture.got.set()
                self.send_response(200)
                self.end_headers()
                if fixture.block_body:
                    fixture.release.wait(30)
                    return
                self.wfile.write(json.dumps({"data": fixture.rows}).encode())
            def do_POST(self):
                fixture.requests.append((self.command, self.path, None))
                self.send_error(500)
        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Gateway)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.addCleanup(self.thread.join)
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)
        self.addCleanup(self.release.set)
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.base = f"http://127.0.0.1:{self.server.server_port}"
        (self.root / "lib").mkdir()
        self.script = self.root / "lib" / "ccmorph.sh"
        self.script.write_text(
            'ccmorph() { printf "%s\\n" "ANTHROPIC_API_KEY=canary" '
            f'"ANTHROPIC_BASE_URL={self.base}"; }}\n')
        stub_core(self.root / "lib")
        self.conf = self.root / "gw.conf"
        self.conf.write_text("type=apikey\napi_key=canary\n")
        self.env = {**os.environ, "CCMORPH_LIB_DIR": str(self.root / "lib"),
                    "CCMORPH_STATE_DIR": tmp.name}
        self.command = [*helper_cmd("context-probe"), "--profile", "gw"]

    def test_real_cli_gets_metadata_without_post_and_persists_it(self):
        import subprocess
        first = subprocess.run(self.command, env=self.env, capture_output=True,
                               text=True, timeout=HANG_TIMEOUT)
        self.assertEqual(first.returncode, 0, first.stderr)
        stored = (self.conf.parent / "profiles" / self.conf.stem / "models.json").read_text().replace(" ", "").replace("\n", "")
        self.assertIn('"a":128000', stored)
        self.assertIn('"b":128000', stored)
        self.assertNotIn('"unknown":', stored)
        self.assertFalse((self.root / "registry").exists())
        self.assertEqual(self.requests, [("GET", "/v1/models", "2023-06-01")])

    def test_ctrl_c_mid_run_retires_the_provider_bridge(self):
        # Python ran stop_route() in a finally: block, so Ctrl-C left neither a
        # bridge process nor its key-bearing /tmp config. The Go port had no
        # handler at all: SIGINT killed the registry and the bridge kept the
        # profile's OAuth login alive on a loopback port.
        import signal
        import stat
        import subprocess
        root = self.root
        bridge, auth = root / "bridge", root / "auth"
        auth.mkdir()
        (auth / "token.json").write_text("{}\n")
        (auth / "token.json").chmod(0o644)
        repo = Path(__file__).resolve().parent.parent
        # _route_env starts a bridge and hands back its handle; _route_stop is
        # the real one, so the assertions see the product's own cleanup. The
        # fake bridge runs through {bridge}/config.yaml, as cliproxyapi runs
        # its rendered config, so the retirement's ownership check can prove
        # the PID before it stops it (#408). It announces itself from inside
        # the running process and the handle waits for that announcement:
        # between fork and exec a pid still carries this shell's argv — no
        # bridge in it — and under load that window outlives the whole run,
        # so a handle naming it names a pid the ownership check cannot prove.
        # The retirement then correctly refuses to touch it, the bridge execs
        # into existence afterwards, and Ctrl-C is what retired nothing
        # (GH-933). A ready file the bridge itself writes closes the window:
        # by the time the handle exists, the kernel already shows that PID
        # running {bridge}/config.yaml. The fake bridge is zsh, so it says -f:
        # a machine's own ZDOTDIR/.zshenv is read by every nested zsh, and one
        # that exits for a nested shell kills the fake bridge before its ready
        # file, leaving the test red only where the operator has such a file
        # (REVIEW.md rule 3). -f (NO_RCS) reads none of the operator's startup
        # files, exactly as the real bridge — a Go binary — reads none.
        self.script.write_text(f"""ccmorph() {{
  case "$1" in
    _route_env)
      mkdir -p "{bridge}"
      ln -s "$(command -v zsh)" "{bridge}/config.yaml"
      "{bridge}/config.yaml" -f -c ': > "$1"; exec -a "$2" sleep "$3"' \\
          x "{root}/ready" "{bridge}/config.yaml" 300 </dev/null >/dev/null 2>&1 &
      local pid=$!
      for i in {{1..600}}; do
        [[ -e "{root}/ready" ]] && break
        sleep 0.05
      done
      if [[ ! -e "{root}/ready" ]]; then
        print -u2 "the fake bridge never execed its config"
        return 1
      fi
      print -r -- "$pid" > "{root}/bridge.pid"
      print "ANTHROPIC_API_KEY=canary"
      print "ANTHROPIC_BASE_URL={self.base}"
      print "CCMORPH_ROUTE_HANDLE=provider|$pid|{bridge}|{auth}"
      ;;
    _route_stop)
      unfunction ccmorph
      export CCMORPH_LIB_DIR="{repo}/lib"
      source "{repo}/tests/harness/ccmorph.sh" && ccmorph _route_stop "$2"
      ;;
  esac
}}
""")
        self.block_body = True
        env = {**self.env, "HOME": str(root)}
        proc = subprocess.Popen(self.command, env=env, stdout=subprocess.PIPE,
                                stderr=subprocess.PIPE, text=True)
        pid = None
        try:
            self.assertTrue(self.got.wait(HANG_TIMEOUT), "the listing request never started")
            proc.send_signal(signal.SIGINT)
            _, err = proc.communicate(timeout=HANG_TIMEOUT)
            pid = int((root / "bridge.pid").read_text())
            self.assertEqual(proc.returncode, 130, err)
            self.assertIn("interrupted", err)
            self.assertFalse(_alive(pid), "the provider bridge outlived Ctrl-C")
            self.assertFalse(bridge.exists(), "the bridge's /tmp config outlived Ctrl-C")
            self.assertEqual(stat.S_IMODE((auth / "token.json").stat().st_mode), 0o600)
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.communicate()
            if pid and _alive(pid):
                os.kill(pid, signal.SIGKILL)

    def test_issue_259_route_deadline_can_expire_before_any_get(self):
        import subprocess
        stored = self.conf.read_text()
        # Route setup is inside the whole-run deadline. It cannot promise a GET.
        self.script.write_text('ccmorph() { exec sleep 30; }\n')
        slow = subprocess.run(self.command + ["--deadline", "0.2"], env=self.env,
                              capture_output=True, text=True, timeout=HANG_TIMEOUT)
        self.assertIn("deadline reached", slow.stderr)
        self.assertNotEqual(slow.returncode, 0)
        self.assertEqual(self.conf.read_text(), stored)
        self.assertFalse((self.root / "registry").exists())
        self.assertEqual(self.requests, [])






if __name__ == "__main__":
    unittest.main(verbosity=2)





if __name__ == "__main__":  # pragma: no cover
    raise SystemExit(unittest.main())













