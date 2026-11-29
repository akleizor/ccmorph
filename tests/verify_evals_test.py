"""The verify skill's eval cases still anchor to the code they plant regressions in.

The cases live in each skill (`evals/cases.json`); the runner is the harness's `verify-eval`, one copy for every
repo. `validate` reads files only: it fails when a planted-regression anchor no longer occurs once in its file, a
driven feature has no mutation, or a `--changed` case names an unknown feature. Where the harness is not installed
(a hosted runner) the test skips and says why; set VERIFY_EVAL to the runner to use another copy.
"""
import os
import subprocess
import sys
from pathlib import Path

import pytest
from support import HANG_TIMEOUT

ROOT = Path(__file__).resolve().parents[1]
RUNNER = Path(os.environ.get("VERIFY_EVAL") or Path.home() / ".agents/bin/verify-eval")
SKILLS = sorted((ROOT / ".agents/skills").glob("verify-*/evals/cases.json"))


@pytest.mark.skipif(not RUNNER.is_file(), reason=f"the harness's verify-eval is not at {RUNNER}")
@pytest.mark.parametrize("cases", SKILLS, ids=lambda p: p.parents[1].name)
def test_the_eval_cases_still_anchor_to_the_code(cases):
    p = subprocess.run([sys.executable, str(RUNNER), "validate", str(cases.parents[1])], cwd=ROOT,
                       capture_output=True, text=True, timeout=HANG_TIMEOUT)
    assert p.returncode == 0, f"update {cases} (bin/verify-eval run shows each case):\n{p.stderr}"


def test_a_verify_skill_ships_its_eval_cases():
    skills = sorted((ROOT / ".agents/skills").glob("verify-*/bin/verify-*"))
    assert skills and len(SKILLS) == len(skills), "every verify skill needs evals/cases.json"
