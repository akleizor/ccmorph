"""The verify skill's eval cases still anchor to the code they plant regressions in, and route to their features.

The cases live in each skill (`evals/cases.json`); the runner is the harness's `verify-eval`, one copy for every repo.
`validate` reads files and asks the driver's `--route`: it fails when a planted-regression anchor no longer occurs
once in its file, a driven feature has no mutation, a `--changed` case names an unknown feature, or a mutation's file
does not route to its own feature (the gate would land that regression with no evidence). Where the harness is not
installed (a hosted runner) the test skips and says why; set VERIFY_EVAL to the runner to use another copy.
This file is the Hive repo template's (agents-harness templates/hive-repo); `hive stamp` writes it, never edit a copy.
"""
import os
import subprocess
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
SKILLS = sorted((ROOT / ".agents/skills").glob("verify-*/evals/cases.json"))


def _runner_candidates():
    """Where verify-eval may live, best-known first: VERIFY_EVAL, this repo's own copy (the harness), then the
    harness installed in the real home. $HOME is relocated under `uv run` (observed /tmp), so the passwd entry names
    the real home whatever the environment says; a uid with no passwd entry falls through to $HOME."""
    if os.environ.get("VERIFY_EVAL"):
        yield Path(os.environ["VERIFY_EVAL"])
    yield ROOT / "bin" / "verify-eval"
    try:
        import pwd
        yield Path(pwd.getpwuid(os.getuid()).pw_dir, ".agents", "bin", "verify-eval")
    except KeyError:
        pass
    yield Path.home() / ".agents" / "bin" / "verify-eval"


CANDIDATES = list(_runner_candidates())
RUNNER = next((c for c in CANDIDATES if c.is_file()), None)


@pytest.mark.skipif(RUNNER is None, reason=f"no verify-eval at: {', '.join(map(str, CANDIDATES))}")
@pytest.mark.parametrize("cases", SKILLS, ids=lambda p: p.parents[1].name)
def test_the_eval_cases_still_anchor_and_route(cases):
    p = subprocess.run([sys.executable, str(RUNNER), "validate", str(cases.parents[1])], cwd=ROOT,
                       capture_output=True, text=True, timeout=60)
    assert p.returncode == 0, f"update {cases} or the skill's features.json (verify-eval run shows each case):\n{p.stderr}"


def test_a_verify_skill_ships_its_eval_cases():
    drivers = sorted((ROOT / ".agents/skills").glob("verify-*/bin/verify-*"))
    assert drivers and len(SKILLS) == len(drivers), "every verify skill needs evals/cases.json"
