"""Issue #13: the models error must not echo URL userinfo or query."""
import os
import subprocess
import tempfile
import unittest
from pathlib import Path

from support import HANG_TIMEOUT

ROOT = Path(__file__).resolve().parents[1]


def home_env(tmp, **extra):
    home = Path(tmp)
    state = home / ".config/ccmorph"
    state.mkdir(parents=True, exist_ok=True)
    (home / ".claude/projects").mkdir(parents=True, exist_ok=True)
    env = {k: v for k, v in os.environ.items()
           if not k.startswith(("CCMORPH", "_CCMORPH", "CLAUDE_", "ANTHROPIC_", "AWS_"))}
    env.update(HOME=tmp, XDG_CONFIG_HOME=str(home / ".config"), TMPDIR=tmp,
               CCMORPH_STATE_DIR=str(state), CCMORPH_LIB_DIR=str(ROOT / "lib"),
               LANG="C.UTF-8", LC_ALL="C.UTF-8", **extra)
    return env, state


class UrlRedaction(unittest.TestCase):
    def test_unreachable_endpoint_error_hides_url_userinfo_and_query(self):
        with tempfile.TemporaryDirectory() as tmp:
            env, state = home_env(tmp)
            (state / "gw.conf").write_text(
                "type=apikey\napi_key=sk-x\nbase_url=http://user:HUNTER2pw@127.0.0.1:1/?token=QTOK\n")
            result = subprocess.run([str(ROOT / "bin/ccmorph"), "models", "gw"], env=env,
                                    capture_output=True, text=True, timeout=HANG_TIMEOUT)
            log = Path(tmp, f"ccmorph-{os.getuid()}.log")
            text = result.stdout + result.stderr + (log.read_text() if log.exists() else "")
            self.assertIn("could not reach", text)
            self.assertIn("http://127.0.0.1:1", text)
            self.assertNotIn("curl:", text)
            self.assertNotIn("HUNTER2pw", text)
            self.assertNotIn("QTOK", text)


class InspectEndpointScheme(unittest.TestCase):
    """#1248 (finding 2): inspect printed the endpoint with its https://
    trimmed, so pasting the shown form back into add was refused. The line
    now shows the URL the commands take, under the same masking every other
    endpoint line uses."""

    def run_inspect(self, env, name):
        return subprocess.run([str(ROOT / "bin/ccmorph"), "inspect", name], env=env,
                              capture_output=True, text=True, timeout=HANG_TIMEOUT)

    def shown_endpoint(self, out):
        line = next(l for l in out.stdout.splitlines() if l.strip().startswith("endpoint"))
        return line.split("endpoint", 1)[1].strip()

    def test_shown_endpoint_keeps_the_scheme_for_plain_urls(self):
        with tempfile.TemporaryDirectory() as tmp:
            env, state = home_env(tmp)
            for url in ("https://gw.example.test:8443/v1", "http://127.0.0.1:9",
                        "https://gw.example.test"):
                (state / "gw.conf").write_text(
                    "type=apikey\napi_key=k\nbase_url=" + url + "\n")
                before = (state / "gw.conf").read_bytes()
                out = self.run_inspect(env, "gw")
                self.assertEqual(out.returncode, 0, out.stderr)
                self.assertEqual(self.shown_endpoint(out), url, out.stdout)
                self.assertEqual((state / "gw.conf").read_bytes(), before)

    def test_shown_endpoint_redacts_userinfo_query_and_fragment(self):
        with tempfile.TemporaryDirectory() as tmp:
            env, state = home_env(tmp)
            (state / "gw.conf").write_text(
                "type=apikey\napi_key=k\n"
                "base_url=https://user:{{PASSWORD_qw7rt8zyu1op}}@gw.invalid/v1?token=QTOK#frag\n")
            out = self.run_inspect(env, "gw")
            text = out.stdout + out.stderr
            self.assertNotIn("{{PASSWORD_qw7rt8zyu1op}}", text)
            self.assertNotIn("QTOK", text)
            self.assertNotIn("#frag", text)
            self.assertNotIn("user:", text)

    def test_the_shown_form_pastes_back_into_adds_custom_endpoint_input(self):
        # The walk's exact accident: the trimmed line was refused by add; the
        # displayed line must be one the endpoint question accepts.
        with tempfile.TemporaryDirectory() as tmp:
            env, state = home_env(tmp)
            url = "https://paste-back.invalid:8443/v1"
            (state / "src.conf").write_text(
                "type=apikey\napi_key=k\nbase_url=" + url + "\n")
            shown = self.shown_endpoint(self.run_inspect(env, "src"))
            self.assertEqual(shown, url)
            presets = [line for line in (ROOT / "share" / "provider-presets.tsv")
                       .read_text().splitlines()
                       if line and not line.startswith("#") and len(line.split("\t")) >= 3]
            key = "sk-ant-fixture-" + "k" * 20
            # The endpoint is .invalid, so every probe the add runs answers
            # offline, and the unchecked save stands.
            result = subprocess.run(
                [str(ROOT / "bin/ccmorph"), "add", "paste"], env=env,
                input="3\n%d\n%s\n%s\n" % (2 + len(presets), shown, key),
                capture_output=True, text=True, timeout=HANG_TIMEOUT)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertNotIn("must be an http://", result.stdout + result.stderr)
            self.assertIn("base_url=" + url, (state / "paste.conf").read_text())


if __name__ == "__main__":
    unittest.main()
