#!/usr/bin/env python3
"""#1286: an agy profile's quota view must show every pool its CLI reports.

`ccmorph quota agy --json` used to list only the pools whose model catalogue
resolved, and it named each surviving window after its first model family, so
an independently reported Codex pool (9% used in the report) never reached the
screen. These tests drive the checkout's own binary against one isolated
profile and two fixtures of `agy usage --json` / `agy models`: a Claude pool at
40% used and a Codex pool at 9%, each with its own reset, then the same pair
with a long Codex pool name. The text view must print both, on two quota lines,
each label with its own percentage on the same line; the JSON must keep the
provider's full pool names and both measured shares.

The fake `agy` answers only `usage --json` and `models` and fails anything
else. A `security` stub keeps quota's keychain migration off the operator's
login Keychain (REVIEW.md rule 3), and PATH carries no host `agy`, `security`,
fzf or cliproxyapi.
"""

from __future__ import annotations

import datetime as dt
import json
import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

from support import HERMETIC_TOOLS, HANG_TIMEOUT, path_without

ROOT = Path(__file__).resolve().parents[1]

# A scratch HOME has no default keychain; the stub says so, as macOS does, so
# KeychainMigrate skips every conf and no fixture key reaches the real one.
SECURITY = (
    "#!/bin/sh\n"
    "printf 'security: SecKeychainCopyDefault: A default keychain could not be found.\\n' >&2\n"
    "exit 1\n"
)

MODELS = (
    "claude-opus-5-5-high\tClaude Opus 5.5 (High)\n"
    "gpt-5-1-codex-high\tGPT-5.1 Codex (High)\n"
)

CLAUDE_RESET = "2099-01-02T03:04:05Z"
CODEX_RESET = "2099-02-03T04:05:06Z"

PROXY_AND_CA = {
    "HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy",
    "NO_PROXY", "no_proxy", "ALL_PROXY", "all_proxy",
    "NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "SSL_CERT_DIR",
    "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE",
}


def usage_reply(codex_name: str) -> dict:
    """The CLI's own reply: two independent pools, one weekly bucket each."""
    return {
        "status": "SUCCESS",
        "command": {"name": "usage", "data": {"groups": [
            {
                "name": "Claude",
                "description": "Models within this group: Claude Opus 5.5",
                "buckets": [{
                    "id": "claude-weekly",
                    "name": "Weekly Limit Remaining",
                    "window": "weekly",
                    "remaining_fraction": 0.60,
                    "reset_time": CLAUDE_RESET,
                }],
            },
            {
                "name": codex_name,
                "description": "Models within this group: GPT-5.1 Codex",
                "buckets": [{
                    "id": "codex-weekly",
                    "name": "Weekly Limit Remaining",
                    "window": "weekly",
                    "remaining_fraction": 0.91,
                    "reset_time": CODEX_RESET,
                }],
            },
        ]}},
    }


def epoch(iso: str) -> int:
    return int(dt.datetime.fromisoformat(iso.replace("Z", "+00:00")).timestamp())


class QuotaAgyPools(unittest.TestCase):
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
        self.agy_log = root / "agy.log"
        security = self.bindir / "security"
        security.write_text(SECURITY)
        security.chmod(0o755)

    def write_fixture(self, codex_name: str):
        """One mode-0600 provider=agy conf and the CLI that answers for it."""
        conf = self.state / "agy.conf"
        conf.write_text("type=provider\nprovider=agy\n")
        conf.chmod(0o600)
        reply = json.dumps(usage_reply(codex_name))
        agy = self.bindir / "agy"
        agy.write_text(
            "#!/bin/sh\n"
            f'printf \'%s\\n\' "$*" >> "{self.agy_log}"\n'
            'if [ "$#" -eq 2 ] && [ "$1" = "usage" ] && [ "$2" = "--json" ]; then\n'
            "cat <<'AGY_USAGE'\n" + reply + "\nAGY_USAGE\n"
            "exit 0\n"
            "fi\n"
            'if [ "$#" -eq 1 ] && [ "$1" = "models" ]; then\n'
            "cat <<'AGY_MODELS'\n" + MODELS + "AGY_MODELS\n"
            "exit 0\n"
            "fi\n"
            'echo "unsupported agy invocation: $*" >&2\n'
            "exit 3\n")
        agy.chmod(0o755)

    def env(self):
        """A home of this test's own, and none of the operator's tools or env.

        Every setting the subject reads is pinned (REVIEW.md rule 3): HOME,
        TMPDIR, the XDG roots, and no proxy or extra-CA variable from the
        shell running the tests. The fixture's `agy` and `security` come first
        on PATH; every other host tool stays, except the names a test must
        never reach by accident."""
        env = {key: value for key, value in os.environ.items()
               if not key.startswith(("CCMORPH_", "ANTHROPIC_", "CLAUDE_"))
               and key not in PROXY_AND_CA
               and key not in ("TMPDIR", "ZDOTDIR", "FPATH")}
        env.update({
            "HOME": str(self.home),
            "TMPDIR": str(self.tmpdir),
            "PATH": str(self.bindir) + os.pathsep
                    + path_without("agy", "security", *HERMETIC_TOOLS),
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
        # One run, its own call log: a run that reaches `agy` any other way
        # leaves a line this test's assertion names.
        self.agy_log.write_text("")
        return subprocess.run(
            [str(ROOT / "bin/ccmorph"), *args], env=self.env(),
            capture_output=True, text=True, timeout=HANG_TIMEOUT)

    def assert_only_the_stubbed_reads(self):
        calls = self.agy_log.read_text().splitlines()
        self.assertEqual(sorted(calls), ["models", "usage --json"], calls)

    def check_fixture(self, codex_name: str):
        self.write_fixture(codex_name)

        machine = self.run_cli("quota", "agy", "--json")
        self.assertEqual(machine.returncode, 0, machine.stderr)
        self.assertEqual(machine.stderr, "")
        doc = json.loads(machine.stdout)
        self.assertEqual(len(doc["profiles"]), 1, doc)
        row = doc["profiles"][0]
        self.assertEqual(row["profile"], "agy")
        self.assertEqual(row["kind"], "agy")
        self.assertEqual(row["error"], "")
        self.assertFalse(row["stale"])
        windows = row["windows"]
        self.assertEqual(len(windows), 2, windows)
        self.assertEqual([w["id"] for w in windows], ["7d", "7d"])
        self.assertEqual([w["label"] for w in windows],
                         ["7d Claude", "7d " + codex_name])
        self.assertEqual([w["models"] for w in windows],
                         [["claude-opus-5-5", "claude-opus-5-5-high"],
                          ["gpt-5-1-codex", "gpt-5-1-codex-high"]])
        for got, want in zip([w["used"] for w in windows], [0.4, 0.09]):
            self.assertLessEqual(abs(got - want), 1e-9)
        self.assertEqual([w["resets_at"] for w in windows],
                         [epoch(CLAUDE_RESET), epoch(CODEX_RESET)])
        self.assertTrue(all(not w.get("display_only") for w in windows))
        self.assert_only_the_stubbed_reads()

        text = self.run_cli("quota", "agy")
        self.assertEqual(text.returncode, 0, text.stderr)
        self.assertEqual(text.stderr, "")
        lines = text.stdout.splitlines()
        self.assertEqual(lines[0], "Antigravity CLI plans")
        self.assertEqual(lines[1], "agy")
        self.assertEqual(len(lines), 4, text.stdout)
        quota_lines = [line for line in lines if "█" in line or "░" in line]
        self.assertEqual(len(quota_lines), 2, text.stdout)
        for line in quota_lines:
            self.assertLessEqual(len(line), 60, line)
        claude_line = next(line for line in quota_lines if "7d Claude" in line)
        self.assertIn("40%", claude_line.split())
        codex_line = next(line for line in quota_lines if "7d Codex" in line)
        self.assertIn("9%", codex_line.split())
        self.assert_only_the_stubbed_reads()

    def test_agy_quota_reports_and_renders_both_pools(self):
        self.check_fixture("Codex")

    def test_a_long_pool_name_cannot_push_the_percentage_off_the_view(self):
        self.check_fixture("Codex subscription weekly allowance for the whole team")

    def test_the_env_reaches_only_the_tests_own_tools(self):
        # REVIEW.md rule 3: the host's `security` and `agy` are never in reach.
        self.write_fixture("Codex")
        env = self.env()
        self.assertEqual(shutil.which("agy", path=env["PATH"]),
                         str(self.bindir / "agy"))
        self.assertEqual(shutil.which("security", path=env["PATH"]),
                         str(self.bindir / "security"))

    def test_a_long_pool_name_is_shortened_only_in_the_text_view(self):
        name = "Codex subscription weekly allowance for the whole team"
        self.write_fixture(name)
        text = self.run_cli("quota", "agy")
        self.assertEqual(text.returncode, 0, text.stderr)
        line = next(line for line in text.stdout.splitlines() if "7d Codex" in line)
        self.assertLessEqual(len(line), 60, line)
        self.assertIn("9%", line)
        self.assertIn("…", line)

        machine = self.run_cli("quota", "agy", "--json")
        self.assertEqual(machine.returncode, 0, machine.stderr)
        windows = json.loads(machine.stdout)["profiles"][0]["windows"]
        self.assertEqual(windows[1]["label"], "7d " + name)


if __name__ == "__main__":
    unittest.main()