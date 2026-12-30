"""The profile-owned resolver's launch-stage contract."""
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

from support import CORE, HANG_TIMEOUT, write_discovered

ROOT = Path(__file__).resolve().parents[1]
UNKNOWN_BUDGET = 128_000
DECLARED_FIELDS = ("max_input_tokens", "max_context_length", "context_length", "context_window")


def run(profile, model, windows=None, manual=None, env=None, model_map=None, base_url=None, with_cli=None):
    """One resolver run through `ccmorph --internal launch --model-window`.
    `model_map` is written before the fingerprint, as the conf writer does; it is
    not part of the route, so the order only keeps the doc shaped like a real one.
    `base_url` overrides the default routed gateway when a case needs a native one.
    When `with_cli` is given, it runs `bin/ccmorph *with_cli` in the same state dir."""
    with tempfile.TemporaryDirectory() as tmp:
        fields_doc = {"type": "apikey", "api_key": "canary", "base_url": "https://gateway.invalid"}
        if base_url is not None:
            fields_doc["base_url"] = base_url
        fields_doc.update({f"context_window.{key}": str(value) for key, value in (manual or {}).items()})
        if model_map is not None:
            fields_doc["model_map"] = json.dumps(model_map)
        Path(tmp, f"{profile}.conf").write_text("".join(f"{key}={value}\n" for key, value in fields_doc.items()))
        write_discovered(tmp, profile, windows or {})
        e = {key: value for key, value in os.environ.items()
             if key not in ("CLAUDE_CODE_MAX_CONTEXT_TOKENS", "MODEL_WINDOW_PROFILE_CONF", "MODEL_WINDOW_ENDPOINT_JSON")}
        e.update(CCMORPH_STATE_DIR=tmp, HOME=tmp)
        e.update(env or {})
        argv = [str(ROOT / "libexec/ccmorph-test"), "--internal", "launch", "--model-window", profile, model]
        result = subprocess.run(argv, env=e, capture_output=True, text=True, timeout=HANG_TIMEOUT)
        if with_cli is not None:
            cli_res = subprocess.run([str(ROOT / "bin/ccmorph"), *with_cli], env=e,
                                     capture_output=True, text=True, timeout=HANG_TIMEOUT)
            return result.returncode, json.loads(result.stdout), cli_res
        return result.returncode, json.loads(result.stdout), result.stderr


class Resolver(unittest.TestCase):
    def test_claude_at_1m_gets_suffix_but_haiku_below_does_not(self):
        for model, value, expected in (("claude-opus-5", 1000000, "claude-opus-5[1m]"),
                                       ("claude-haiku-4-5", 200000, "claude-haiku-4-5"),
                                       ("gpt-5.6-sol", 922000, "gpt-5.6-sol")):
            with self.subTest(model=model):
                rc, result, _ = run("gw", model, {model: value})
                self.assertEqual(rc, 0)
                self.assertEqual(result["window"], value)
                self.assertEqual(result["send_id"], expected)

    def test_manual_pin_beats_discovery_and_uses_common_suffix_finalization(self):
        rc, result, _ = run("gw", "claude-opus-5", {"claude-opus-5": 200000}, {"claude-opus-5": 1000000})
        self.assertEqual(result["source"], "conf-manual")
        self.assertEqual(result["send_id"], "claude-opus-5[1m]")

    def test_launch_stage_ignores_the_parent_sessions_cap(self):
        _, result, _ = run("gw", "m", {"m": 300000}, {"m": 400000}, {"CLAUDE_CODE_MAX_CONTEXT_TOKENS": "150000"})
        self.assertEqual(result, {"window": 400000, "send_id": "m", "source": "conf-manual"})

    def test_manual_keys_are_exact_and_colon_model_ids_survive(self):
        _, result, _ = run("gw", "qwen3-coder:64k", {"qwen3-coder:64k": 128000}, {"qwen3-coder": 300000})
        self.assertEqual(result["window"], 128000)
        _, result, _ = run("gw", "qwen3-coder:64k", {}, {"qwen3-coder:64k": 65536})
        self.assertEqual(result["window"], 65536)

    def test_equal_gateway_declarations_are_valid_when_no_stored_value(self):
        rows = [{"id": "a", "context_length": 200000}, {"id": "b", "context_length": 200000}]
        _, result, _ = run("gw", "b", env={"MODEL_WINDOW_ENDPOINT_JSON": json.dumps(rows)})
        self.assertEqual(result["source"], "endpoint")
        self.assertEqual(result["window"], 200000)

    def test_declared_field_spellings_and_invalid_values(self):
        for field in DECLARED_FIELDS:
            with self.subTest(field=field):
                _, result, _ = run("gw", "m", env={"MODEL_WINDOW_ENDPOINT_JSON": json.dumps([{"id": "m", field: 321000}])})
                self.assertEqual(result["window"], 321000)
        for value in (0, -1, True, "300000"):
            with self.subTest(value=value):
                _, result, _ = run("gw", "m", env={"MODEL_WINDOW_ENDPOINT_JSON": json.dumps([{"id": "m", "context_length": value}])})
                self.assertTrue(result["unprobed"])

    def test_stored_value_beats_supplied_metadata(self):
        _, result, _ = run("gw", "m", {"m": 983616}, env={"MODEL_WINDOW_ENDPOINT_JSON": '[{"id":"m","context_length":200000}]'})
        self.assertEqual(result["window"], 983616)
        self.assertEqual(result["source"], "conf-discovered")

    def test_bundled_family_alias_resolves_when_all_variants_share_a_window(self):
        _, result, _ = run("gw", "deepseek-flash")
        self.assertEqual(result["window"], 1000000)
        self.assertEqual(result["source"], "catalogue-bundled")
        self.assertNotIn("unprobed", result)

    def test_unknown_is_explicit_and_never_silent(self):
        _, result, cli_res = run("gw", "claude-sonnet-9",
                                 with_cli=("models", "context", "gw", "claude-sonnet-9"))
        self.assertEqual(result["window"], 200000)
        self.assertEqual(result["source"], "default")
        self.assertTrue(result["unprobed"])
        self.assertEqual(cli_res.returncode, 0, cli_res.stderr)
        self.assertIn("left at Claude Code's default", cli_res.stdout)

    def test_existing_suffix_is_not_doubled(self):
        _, result, _ = run("gw", "claude-opus-5[1m]", {"claude-opus-5": 1000000})
        self.assertEqual(result["send_id"], "claude-opus-5[1m]")


class MappedTarget(unittest.TestCase):
    """A profile whose `model_map` rewrites the wire id is sized for the model the
    shim actually serves, not for the id the session asked for.

    The gateway rewrite is final (`shim` `_resolve`): it replaces the body's
    model with the map's target before the request leaves, so the window that matters
    is the target's. Sizing the source instead hands a 1M-labelled alias a 1,000,000
    compaction budget behind a 128,000 wall, and the session dies past the wall
    without ever compacting. The client-facing identity is a separate fact and stays
    the requested one.
    """
    MAP = {"claude-opus-5": "small-target"}

    def test_a_1m_source_mapped_to_a_128k_target_budgets_the_target(self):
        _, result, _ = run("gw", "claude-opus-5", {"claude-opus-5": 1000000, "small-target": 128000},
                           model_map=self.MAP)
        self.assertEqual(result["window"], 128000)
        self.assertEqual(result["source"], "conf-discovered")
        self.assertEqual(result["send_id"], "claude-opus-5")

    def test_a_1m_suffixed_request_maps_like_its_bare_id(self):
        # The shim strips the marker before its one map lookup, so `src[1m]` and
        # `src` are the same request and must not size differently.
        _, result, _ = run("gw", "claude-opus-5[1m]", {"claude-opus-5": 1000000, "small-target": 128000},
                           model_map=self.MAP)
        self.assertEqual(result["window"], 128000)
        self.assertEqual(result["send_id"], "claude-opus-5")

    def test_the_targets_own_1m_suffix_is_stripped_before_sizing(self):
        # A map value may carry the marker; the shim strips it before serving, so
        # the lookup key must be the bare target or the window is missed entirely.
        _, result, _ = run("gw", "claude-opus-5", {"small-target": 128000},
                           model_map={"claude-opus-5": "small-target[1m]"})
        self.assertEqual(result["window"], 128000)

    def test_a_1m_target_keeps_the_1m_send_id(self):
        _, result, _ = run("gw", "claude-opus-5", {"claude-opus-5": 200000, "big-target": 1000000},
                           model_map={"claude-opus-5": "big-target"})
        self.assertEqual(result["window"], 1000000)
        self.assertEqual(result["send_id"], "claude-opus-5[1m]")

    def test_an_unmapped_model_resolves_as_before(self):
        _, result, _ = run("gw", "claude-opus-5", {"claude-opus-5": 1000000},
                           model_map={"other": "small-target"})
        self.assertEqual(result["window"], 1000000)
        self.assertEqual(result["send_id"], "claude-opus-5[1m]")

    def test_the_parent_sessions_cap_does_not_hide_the_target(self):
        _, result, _ = run("gw", "claude-opus-5", {"claude-opus-5": 1000000, "small-target": 128000},
                           model_map=self.MAP, env={"CLAUDE_CODE_MAX_CONTEXT_TOKENS": "150000"})
        self.assertEqual(result, {"window": 128000, "send_id": "claude-opus-5", "source": "conf-discovered"})

    def test_a_manual_source_pin_beats_the_target(self):
        _, result, _ = run("gw", "claude-opus-5", {"small-target": 128000}, {"claude-opus-5": 300000},
                           model_map=self.MAP)
        self.assertEqual(result["window"], 300000)
        self.assertEqual(result["source"], "conf-manual")

    def test_a_manual_target_pin_beats_target_discovery(self):
        _, result, _ = run("gw", "claude-opus-5", {"small-target": 128000}, {"small-target": 150000},
                           model_map=self.MAP)
        self.assertEqual(result["window"], 150000)
        self.assertEqual(result["source"], "conf-manual")

    def test_an_unknown_target_falls_back_to_the_unknown_budget(self):
        # Never the source's 1M: the shim serves the target, so a window nothing
        # knows for the target is the target's unknown, not the source's known.
        _, result, _ = run("gw", "claude-opus-5", {"claude-opus-5": 1000000}, model_map=self.MAP)
        self.assertTrue(result["unprobed"])
        self.assertEqual(result["budget"], UNKNOWN_BUDGET)
        self.assertEqual(result["source"], "default")
        self.assertNotEqual(result["window"], 1000000)

    def test_a_native_route_ignores_the_map(self):
        # The shell drops model_map on a native route (ccmorph-models `_ccm_models_…`
        # gate): no shim runs there, so the map decides nothing and must not be
        # consulted here either.
        _, result, _ = run("gw", "claude-opus-5", {"claude-opus-5": 1000000, "small-target": 128000},
                           model_map=self.MAP, base_url="https://api.anthropic.com")
        self.assertEqual(result["window"], 1000000)
        self.assertEqual(result["send_id"], "claude-opus-5[1m]")


if __name__ == "__main__":
    unittest.main()
