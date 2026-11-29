"""The verify skill's eval cases still anchor to the code they plant regressions in.

The cases live in each skill (`evals/cases.json`); the runner is the harness's `verify-eval`, one copy for every
repo. `validate` reads files only: it fails when a planted-regression anchor no longer occurs once in its file, a
driven feature has no mutation, or a `--changed` case names an unknown feature. Where the harness is not installed
(a hosted runner) the test skips and says why; set VERIFY_EVAL to the runner to use another copy.
"""
import importlib.util
import json
import os
import subprocess
import sys
from importlib.machinery import SourceFileLoader
from pathlib import Path

import pytest
from support import HANG_TIMEOUT

ROOT = Path(__file__).resolve().parents[1]
SKILLS = sorted((ROOT / ".agents/skills").glob("verify-*/evals/cases.json"))


def _runner_candidates():
    """Where the harness's verify-eval may live, best-known first.

    $HOME is relocated for `uv run python -m pytest` (observed /tmp), so Path.home()
    alone hides an installed runner and the validate check skipped silently on the very
    machines that run the gate (#1114). The passwd entry names the real home whatever
    the environment says; a uid with no passwd entry raises KeyError and falls through.
    The skip fires only when no candidate exists, which is a hosted runner."""
    env = os.environ.get("VERIFY_EVAL")
    if env:
        yield Path(env)
    try:
        import pwd
        yield Path(pwd.getpwuid(os.getuid()).pw_dir, ".agents", "bin", "verify-eval")
    except KeyError:
        pass
    yield Path.home() / ".agents/bin/verify-eval"


CANDIDATES = list(_runner_candidates())
RUNNER = next((c for c in CANDIDATES if c.is_file()), CANDIDATES[0])


@pytest.mark.skipif(not RUNNER.is_file(),
                    reason=f"no harness's verify-eval at: {', '.join(map(str, CANDIDATES))}")
@pytest.mark.parametrize("cases", SKILLS, ids=lambda p: p.parents[1].name)
def test_the_eval_cases_still_anchor_to_the_code(cases):
    p = subprocess.run([sys.executable, str(RUNNER), "validate", str(cases.parents[1])], cwd=ROOT,
                       capture_output=True, text=True, timeout=HANG_TIMEOUT)
    assert p.returncode == 0, f"update {cases} (bin/verify-eval run shows each case):\n{p.stderr}"


def test_a_verify_skill_ships_its_eval_cases():
    skills = sorted((ROOT / ".agents/skills").glob("verify-*/bin/verify-*"))
    assert skills and len(SKILLS) == len(skills), "every verify skill needs evals/cases.json"


def _load_driver(skill):
    """Import a skill's own driver (the `bin/verify-*` script) as a module.

    These scripts are stdlib-only and import-clean, so the test can ask the driver
    itself which features `--changed` would drive — no built tree, no harness."""
    drivers = sorted(skill.glob("bin/verify-*"))
    assert len(drivers) == 1, f"{skill} must ship exactly one bin/verify-* driver, found {drivers}"
    path = str(drivers[0])
    name = drivers[0].name.replace("-", "_")
    loader = SourceFileLoader(name, path)  # the script has no .py extension
    spec = importlib.util.spec_from_file_location(name, path, loader=loader)
    module = importlib.util.module_from_spec(spec)
    loader.exec_module(module)
    return module


@pytest.mark.parametrize("cases", SKILLS, ids=lambda p: p.parents[1].name)
def test_a_mutation_file_routes_to_its_feature(cases):
    """The gate must be able to drive the feature each planted regression flips.

    The eval's premise is one regression per feature; it only holds if `--changed <file>`
    maps to the feature whose check the mutation turns red. A mutation planted in a file
    absent from the driver's path table is a silent bypass: the change lands with the
    VERIFY step exiting 0 and zero evidence written. The driver's own `touched` answers
    that question, so this check needs no harness and no built tree."""
    driver = _load_driver(cases.parents[1])
    silent = [m for m in json.loads(cases.read_text(encoding="utf-8"))["mutations"]
              if m["feature"] not in driver.touched([m["file"]])]
    assert not silent, "mutations sit in files --changed cannot route (add the path to the " \
        "feature's entry in the driver's FEATURES): " + "; ".join(
            f'{m["id"]}: {m["file"]} -> drives {driver.touched([m["file"]]) or "nothing"}, '
            f'not {m["feature"]}' for m in silent)
