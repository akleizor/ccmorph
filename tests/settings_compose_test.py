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
