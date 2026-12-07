"""settings-compose through the built helper: a profile's settings.json = canonical + its layer + saved defaults.

The composition rules are asserted in settingscompose/compose_port_test.go; these two keep the
binary entry point and the on-disk layout honest."""
import json
from pathlib import Path
import subprocess

import pytest

from support import HANG_TIMEOUT, helper_cmd

ADVISE = '[ -n "$CCMORPH_ADVISE" ] && printf "%s" "$CCMORPH_ADVISE" || true'


@pytest.fixture
def home(tmp_path):
    canonical = tmp_path / "claude" / "settings.json"
    canonical.parent.mkdir()
    profile = tmp_path / "profile"
    profile.mkdir()
    return canonical, profile


def put(path: Path, doc: dict) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(doc))


def get(path: Path) -> dict:
    return json.loads(path.read_text())


def run(canonical, profile, *extra, saved=None, raw=False):
    """Project, and return settings.json without the advisory hook every projection adds."""
    cmd = [*helper_cmd("settings-compose"), "materialize", str(profile), "--canonical", str(canonical),
           "--saved", json.dumps(saved or {}), *extra]
    result = subprocess.run(cmd, capture_output=True, text=True, timeout=HANG_TIMEOUT)
    assert result.returncode == 0, result.stderr
    doc = get(profile / "settings.json")
    if raw:
        return doc
    # The status line naming the profile is the projection's too (#275).
    sl = doc.get("statusLine")
    if isinstance(sl, dict) and sl.get("command") == f"printf 'profile: {profile.name}'":
        del doc["statusLine"]
    start = doc.get("hooks", {}).get("SessionStart", [])
    kept = [e for e in start if not any(h.get("command") == ADVISE for h in e.get("hooks", []))]
    if kept:
        doc["hooks"]["SessionStart"] = kept
    elif "hooks" in doc:
        doc["hooks"].pop("SessionStart", None)
        if not doc["hooks"]:
            del doc["hooks"]
    return doc


def fold(canonical, profile):
    subprocess.run([*helper_cmd("settings-compose"), "fold", str(profile), "--canonical", str(canonical)],
                   check=True, timeout=HANG_TIMEOUT)


def test_first_run_turns_the_old_settings_into_the_layer(home):
    canonical, profile = home
    put(canonical, {"theme": "dark", "hooks": {"Stop": [{"hooks": []}]}})
    put(profile / "settings.json", {"availableModels": ["gw-a"], "env": {"NO_PROXY": "x"}})
    doc = run(canonical, profile)
    assert doc == {"theme": "dark", "hooks": {"Stop": [{"hooks": []}]},
                   "availableModels": ["gw-a"], "env": {"NO_PROXY": "x"}}
    assert get(profile / "settings.profile.json") == {"availableModels": ["gw-a"], "env": {"NO_PROXY": "x"}}


def test_fold_makes_pending_edits_visible_before_the_next_projection(home):
    canonical, profile = home
    put(canonical, {"theme": "dark"})
    doc = run(canonical, profile)
    doc["env"] = {"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE": "70"}
    put(profile / "settings.json", doc)
    fold(canonical, profile)
    assert get(profile / "settings.profile.json")["env"] == {"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE": "70"}
    # Folding again, or projecting afterwards, must not fold the same edit twice.
    fold(canonical, profile)
    assert run(canonical, profile)["env"] == {"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE": "70"}


# GH-1249: one source of truth for settings — a profile layer must not silently
# unset a base env key. The Bash timeouts are one such key: the machine's
# canonical settings carry them, so the session a profile runs must carry them
# too, whatever a layer's older tombstone asks for. An explicit string is still
# a profile choice; a deletion returns to inheritance, never to a new tombstone.

BASH = {"BASH_DEFAULT_TIMEOUT_MS": "15000", "BASH_MAX_TIMEOUT_MS": "15000"}


def test_a_layer_tombstone_of_an_inherited_env_key_still_inherits_it(home):
    canonical, profile = home
    put(canonical, {"theme": "dark", "env": BASH})
    put(profile / "settings.profile.json",
        {"$ccmorphUnset": [["theme"], ["env", "BASH_DEFAULT_TIMEOUT_MS"], ["env", "BASH_MAX_TIMEOUT_MS"]]})
    doc = run(canonical, profile)
    assert doc["env"] == BASH, "a base env key must reach the generated settings through an old tombstone"
    assert "theme" not in doc, "a tombstone on a non-env key still deletes it"


def test_a_whole_env_tombstone_still_inherits_the_canonical_env(home):
    canonical, profile = home
    put(canonical, {"theme": "dark", "env": BASH})
    put(profile / "settings.profile.json",
        {"$ccmorphUnset": [["env"]], "availableModels": ["gw-a"]})
    doc = run(canonical, profile)
    assert doc["env"] == BASH
    assert doc["theme"] == "dark" and doc["availableModels"] == ["gw-a"], "the other keys are untouched"


def test_deleting_an_inherited_env_key_returns_to_inheritance(home):
    canonical, profile = home
    put(canonical, {"env": BASH})
    run(canonical, profile)
    doc = get(profile / "settings.json")
    del doc["env"]["BASH_MAX_TIMEOUT_MS"]
    put(profile / "settings.json", doc)
    fold(canonical, profile)
    layer = get(profile / "settings.profile.json")
    assert not any(p and p[0] == "env" for p in layer.get("$ccmorphUnset", [])), \
        "a deleted inherited env key is a return to inheritance, not a tombstone"
    assert run(canonical, profile)["env"] == BASH


def test_deleting_the_whole_env_block_returns_to_inheritance(home):
    canonical, profile = home
    put(canonical, {"env": {"ENABLE_TOOL_SEARCH": "true"}})
    put(profile / "settings.profile.json", {"env": {"NO_PROXY": "x"}})
    run(canonical, profile)
    doc = get(profile / "settings.json")
    del doc["env"]
    put(profile / "settings.json", doc)
    fold(canonical, profile)
    layer = get(profile / "settings.profile.json")
    assert "env" not in layer, "the local override is deleted"
    assert layer.get("$ccmorphUnset") in (None, []), "a deleted whole-env block must not tombstone"
    assert run(canonical, profile)["env"] == {"ENABLE_TOOL_SEARCH": "true"}


def test_an_explicit_override_wins_and_a_deletion_returns_to_inheritance(home):
    canonical, profile = home
    put(canonical, {"env": BASH})
    put(profile / "settings.profile.json", {"env": {"BASH_MAX_TIMEOUT_MS": "600000"}})
    assert run(canonical, profile)["env"] == {**BASH, "BASH_MAX_TIMEOUT_MS": "600000"}
    doc = get(profile / "settings.json")
    del doc["env"]["BASH_MAX_TIMEOUT_MS"]
    put(profile / "settings.json", doc)
    fold(canonical, profile)
    assert "BASH_MAX_TIMEOUT_MS" not in get(profile / "settings.profile.json").get("env", {})
    assert run(canonical, profile)["env"] == BASH
    fold(canonical, profile)  # the same edits are never folded twice
    assert run(canonical, profile)["env"] == BASH


def test_two_profiles_follow_one_canonical_change_independently(tmp_path):
    canonical = tmp_path / "claude" / "settings.json"
    canonical.parent.mkdir()
    put(canonical, {"env": BASH})
    overrider, follower = tmp_path / "a", tmp_path / "b"
    overrider.mkdir(), follower.mkdir()
    put(overrider / "settings.profile.json", {"env": {"BASH_MAX_TIMEOUT_MS": "600000"}})
    run(canonical, overrider)
    run(canonical, follower)
    changed = {"BASH_DEFAULT_TIMEOUT_MS": "20000", "BASH_MAX_TIMEOUT_MS": "20000"}
    put(canonical, {"env": changed})
    assert run(canonical, follower)["env"] == changed, "the unoverridden profile follows the new canonical value"
    assert run(canonical, overrider)["env"] == {**changed, "BASH_MAX_TIMEOUT_MS": "600000"}


def check(canonical, profile, *extra, generated=None, saved=None):
    """Ask the read-only probe whether a projection carries this machine's env."""
    cmd = [*helper_cmd("settings-compose"), "check-env", str(profile), "--canonical", str(canonical)]
    if saved is not None:
        cmd += ["--saved", json.dumps(saved)]
    cmd += list(extra)
    if generated is not None:
        cmd += ["--generated", str(generated)]
    return subprocess.run(cmd, capture_output=True, text=True, timeout=HANG_TIMEOUT)


def snapshot(root: Path) -> dict:
    return {str(p.relative_to(root)): p.read_bytes() for p in sorted(root.rglob("*")) if p.is_file()}


def test_check_env_passes_on_a_healthy_projection_and_writes_nothing(home):
    canonical, profile = home
    put(canonical, {"env": BASH})
    put(profile / "settings.profile.json", {"env": {"BASH_MAX_TIMEOUT_MS": "600000"}})
    assert run(canonical, profile)["env"] == {**BASH, "BASH_MAX_TIMEOUT_MS": "600000"}
    doc = get(profile / "settings.json")
    doc["spinnerTipsEnabled"] = True  # a pending edit a probe must fold into nothing
    put(profile / "settings.json", doc)
    before = snapshot(profile)
    result = check(canonical, profile, generated=profile / "settings.json")
    assert (result.returncode, result.stderr) == (0, ""), result.stderr
    assert snapshot(profile) == before, "the probe reads: no fold, no settle, no write"


def test_check_env_names_a_stripped_or_changed_env_key_without_its_values(home):
    canonical, profile = home
    put(canonical, {"env": BASH})
    run(canonical, profile)
    result = check(canonical, profile, generated=profile / "settings.json")
    assert (result.returncode, result.stderr) == (0, ""), result.stderr  # the projection of the fixed code passes
    doc = get(profile / "settings.json")
    del doc["env"]["BASH_DEFAULT_TIMEOUT_MS"]
    doc["env"]["BASH_MAX_TIMEOUT_MS"] = "3600000"
    put(profile / "settings.json", doc)
    result = check(canonical, profile, generated=profile / "settings.json")
    assert result.returncode == 1
    assert "unset: BASH_DEFAULT_TIMEOUT_MS" in result.stderr
    assert "changed: BASH_MAX_TIMEOUT_MS" in result.stderr
    assert str(profile / "settings.json") in result.stderr
    assert "materialize" in result.stderr  # the check to rerun
    assert "15000" not in result.stderr and "3600000" not in result.stderr, "diagnostics name keys, never values"


def test_check_env_holds_a_projection_to_the_profiles_explicit_override(home):
    canonical, profile = home
    put(canonical, {"env": BASH})
    put(profile / "settings.profile.json", {"env": {"BASH_MAX_TIMEOUT_MS": "600000"}})
    run(canonical, profile)
    doc = get(profile / "settings.json")
    doc["env"]["BASH_MAX_TIMEOUT_MS"] = "15000"
    put(profile / "settings.json", doc)
    result = check(canonical, profile, generated=profile / "settings.json")
    assert result.returncode == 1
    assert "changed: BASH_MAX_TIMEOUT_MS" in result.stderr, "the layer's override is what must be carried"


def test_check_env_requires_a_mapped_key_only_when_the_saved_projection_supplies_it(home):
    canonical, profile = home
    put(canonical, {"env": {**BASH, "CUSTOM": "inherited"}})
    run(canonical, profile, "--mapping", "CUSTOM")
    assert "CUSTOM" not in run(canonical, profile, "--mapping", "CUSTOM")["env"]
    result = check(canonical, profile, "--mapping", "CUSTOM", generated=profile / "settings.json")
    assert (result.returncode, result.stderr) == (0, ""), result.stderr  # dropping a mapped key is legitimate
    result = check(canonical, profile, "--mapping", "CUSTOM", saved={"env": {"CUSTOM": "saved"}},
                   generated=profile / "settings.json")
    assert result.returncode == 1
    assert "unset: CUSTOM" in result.stderr
    assert "saved" not in result.stderr and "inherited" not in result.stderr


def test_check_env_honours_the_launchs_stripped_keys(home):
    canonical, profile = home
    put(canonical, {"env": {**BASH, "CUSTOM": "inherited"}})
    run(canonical, profile, "--strip", "CUSTOM")
    assert "CUSTOM" not in run(canonical, profile, "--strip", "CUSTOM")["env"]
    result = check(canonical, profile, "--strip", "CUSTOM", generated=profile / "settings.json")
    assert (result.returncode, result.stderr) == (0, ""), result.stderr  # a stripped key is expected absent
    result = check(canonical, profile, generated=profile / "settings.json")
    assert result.returncode == 1
    assert "unset: CUSTOM" in result.stderr, "undeclared, the projection's omission is the bug"
    assert "inherited" not in result.stderr


def test_check_env_reads_a_missing_layer_as_empty_and_fails_on_malformed_input(home):
    canonical, profile = home
    put(canonical, {"env": BASH})
    result = check(canonical, profile)  # no layer, no generated file named: nothing to fail
    assert (result.returncode, result.stderr) == (0, ""), result.stderr
    put(profile / "settings.profile.json", "{not json")
    assert check(canonical, profile).returncode == 1
    put(profile / "settings.profile.json", "{}")
    put(profile / "settings.policy.json", "{not json")
    assert check(canonical, profile).returncode == 1
    (profile / "settings.policy.json").unlink()
    put(canonical, "{not json")
    assert check(canonical, profile).returncode == 1


def test_check_env_refuses_a_missing_or_malformed_generated_file(home):
    canonical, profile = home
    put(canonical, {"env": BASH})
    run(canonical, profile)
    result = check(canonical, profile, generated=profile / "gone.json")
    assert result.returncode == 1 and str(profile / "gone.json") in result.stderr
    put(profile / "broken.json", "not json")
    assert check(canonical, profile, generated=profile / "broken.json").returncode == 1


def test_check_env_requires_a_stripped_key_to_be_absent_from_the_generated_env(home):
    canonical, profile = home
    put(canonical, {"env": {**BASH, "CUSTOM": "inherited"}})
    run(canonical, profile)  # no strip here: the key is inherited, carried and must be readable
    assert "CUSTOM" in get(profile / "settings.json")["env"]
    result = check(canonical, profile, "--strip", "CUSTOM", generated=profile / "settings.json")
    assert result.returncode == 1
    assert "present despite the launch's strip: CUSTOM" in result.stderr, "the strip rule is two-sided"
    assert "inherited" not in result.stderr, "diagnostics name keys, never values"
    assert "materialize" in result.stderr  # the check to rerun
    assert run(canonical, profile, "--strip", "CUSTOM")  # the launch's own rendering
    assert check(canonical, profile, "--strip", "CUSTOM", generated=profile / "settings.json").returncode == 0


def test_check_env_requires_a_policy_env_choice_the_canonical_file_lacks(home):
    canonical, profile = home
    put(canonical, {"env": BASH})
    put(profile / "settings.policy.json", {"env": {"POLICY_ONLY": "policy-value"}})
    assert run(canonical, profile)["env"]["POLICY_ONLY"] == "policy-value", "the projection carries it first"
    doc = get(profile / "settings.json")
    del doc["env"]["POLICY_ONLY"]  # a projection that lost the policy's own choice
    put(profile / "settings.json", doc)
    result = check(canonical, profile, generated=profile / "settings.json")
    assert result.returncode == 1
    assert "unset: POLICY_ONLY" in result.stderr
    assert "policy-value" not in result.stderr, "diagnostics name keys, never values"


def test_check_env_owes_mapped_saved_values_even_when_the_canonical_names_no_env(home):
    canonical, profile = home
    put(canonical, {"theme": "dark"})  # a canonical file that names no env at all
    doc = run(canonical, profile, "--mapping", "CUSTOM", saved={"env": {"CUSTOM": "saved"}})
    assert doc["env"]["CUSTOM"] == "saved", "the production carry first"
    del doc["env"]["CUSTOM"]
    put(profile / "settings.json", doc)
    result = check(canonical, profile, "--mapping", "CUSTOM", saved={"env": {"CUSTOM": "saved"}},
                   generated=profile / "settings.json")
    assert result.returncode == 1
    assert "unset: CUSTOM" in result.stderr
    assert "saved" not in result.stderr and "dark" not in result.stderr


def test_check_env_does_not_treat_an_unsplit_projection_as_an_explicit_choice(home):
    canonical, profile = home
    put(canonical, {"env": {"CUSTOM": "base-value"}})
    generated = profile / "settings.json"
    put(generated, {"env": {"CUSTOM": "stale-value"}})
    result = check(canonical, profile, generated=generated)
    assert result.returncode == 1
    assert "changed: CUSTOM" in result.stderr
    assert "base-value" not in result.stderr and "stale-value" not in result.stderr


def test_check_env_accepts_extra_choices_and_strip_takes_precedence_over_saved(home):
    canonical, profile = home
    put(canonical, {"env": {"CUSTOM": "base-value"}})
    put(profile / "settings.profile.json", {"env": {"UNRELATED": "profile-choice"}})
    flags = ("--mapping", "CUSTOM", "--strip", "CUSTOM")
    saved = {"env": {"CUSTOM": "saved-value"}}
    assert run(canonical, profile, *flags, saved=saved)["env"] == {"UNRELATED": "profile-choice"}
    result = check(canonical, profile, *flags, saved=saved, generated=profile / "settings.json")
    assert (result.returncode, result.stderr) == (0, "")


def test_check_env_is_a_real_command_and_usage_stays_two(home):
    canonical, profile = home
    result = subprocess.run([*helper_cmd("settings-compose"), "check-en", str(profile)],
                            capture_output=True, text=True, timeout=HANG_TIMEOUT)
    assert result.returncode == 2  # commands take no abbreviation
    assert "invalid choice" in result.stderr
    result = subprocess.run([*helper_cmd("settings-compose"), "check-env", str(profile), "--nope", "x"],
                            capture_output=True, text=True, timeout=HANG_TIMEOUT)
    assert result.returncode == 2


def fail_home(home, *extra, saved=None):
    """Run a materialize that fails after its checks, so the run lands on the
    fallback decision; returns the helper's result."""
    canonical, profile = home
    cmd = [*helper_cmd("settings-compose"), "materialize", str(profile),
           "--canonical", str(canonical), "--saved", json.dumps(saved or {}),
           "--acw", "bogus", *extra]
    return subprocess.run(cmd, capture_output=True, text=True, timeout=HANG_TIMEOUT)


def test_a_failed_projection_falls_back_on_its_valid_pending_override(home):
    canonical, profile = home
    put(canonical, {"env": BASH})
    put(profile / "settings.profile.json", {"env": {"BASH_DEFAULT_TIMEOUT_MS": "15000"}})
    run(canonical, profile)
    doc = get(profile / "settings.json")
    doc["env"]["BASH_DEFAULT_TIMEOUT_MS"] = "30000"  # the person's edit, pending in the generated file
    put(profile / "settings.json", doc)
    before = snapshot(profile)
    result = fail_home(home)
    assert (result.returncode, "no longer carry" in result.stderr) == (1, False), result.stderr
    assert snapshot(profile) == before, "the failure path settles and saves nothing"


def test_a_failed_projection_refuses_settings_that_dropped_an_inherited_key(home):
    canonical, profile = home
    put(canonical, {"env": BASH})
    run(canonical, profile)
    doc = get(profile / "settings.json")
    del doc["env"]["BASH_DEFAULT_TIMEOUT_MS"]  # the projection no longer carries a key this machine sets
    put(profile / "settings.json", doc)
    before = snapshot(profile)
    result = fail_home(home)
    assert result.returncode == 4, result.stderr
    assert "unset: BASH_DEFAULT_TIMEOUT_MS" in result.stderr
    assert "15000" not in result.stderr, "diagnostics name keys, never values"
    assert str(profile / "settings.json") in result.stderr
    assert snapshot(profile) == before, "the refusal rewrites nothing"


def test_a_failed_projection_keeps_the_old_fallback_when_no_env_is_inherited(home):
    canonical, profile = home
    put(canonical, {"theme": "dark"})
    run(canonical, profile)
    result = fail_home(home)
    assert (result.returncode, "no longer carry" in result.stderr) == (1, False), result.stderr


def test_a_failed_projection_refuses_when_the_established_comparison_cannot_run(home):
    canonical, profile = home
    put(canonical, {"env": BASH})
    run(canonical, profile)
    put(profile / "settings.profile.json", "{not json")  # the comparison cannot read the layer
    before = snapshot(profile)
    result = fail_home(home)
    assert result.returncode == 4, result.stderr
    assert "cannot prove" in result.stderr, "a comparison that proves nothing is refusing"
    assert "BASH_DEFAULT_TIMEOUT_MS" in result.stderr, "the established inherited keys are named"
    assert "15000" not in result.stderr, "diagnostics name keys, never values"
    assert str(profile / "settings.json") in result.stderr
    assert snapshot(profile) == before, "the refusal rewrites nothing"


def test_a_failed_projection_keeps_the_old_fallback_when_the_base_cannot_be_read(home):
    canonical, profile = home
    put(canonical, {"env": BASH})
    run(canonical, profile)
    put(canonical, "{not json")  # no expectation can be established at all
    result = fail_home(home)
    assert (result.returncode, "no longer carry" in result.stderr) == (1, False), result.stderr


@pytest.mark.parametrize("broken_file", ("settings.json", "cache/settings.base.json"))
def test_materialize_refuses_if_generated_read_or_capture_fails(home, broken_file):
    canonical, profile = home
    put(canonical, {"env": BASH})
    run(canonical, profile)
    (profile / broken_file).write_text("{broken json")
    before = snapshot(profile)
    result = subprocess.run([*helper_cmd("settings-compose"), "materialize", str(profile),
                             "--canonical", str(canonical)], capture_output=True, text=True,
                            timeout=HANG_TIMEOUT)
    assert result.returncode == 4, result.stderr
    assert "cannot prove" in result.stderr and "BASH_MAX_TIMEOUT_MS" in result.stderr
    assert "15000" not in result.stderr
    assert snapshot(profile) == before


def test_failed_projection_preserves_policy_refusal_precedence(home):
    canonical, profile = home
    put(canonical, {"env": BASH})
    run(canonical, profile)
    put(profile / "settings.policy.json", {"env": {"POLICY_ONLY": "policy-value"}})
    before = snapshot(profile)
    result = fail_home(home)
    assert result.returncode == 3, result.stderr
    assert "do not carry this policy" in result.stderr
    assert "policy-value" not in result.stderr
    assert snapshot(profile) == before
