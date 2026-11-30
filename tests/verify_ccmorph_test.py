"""Check path mapping and the build precondition via the driver's public CLI.

Clone before adding a worktree so the fixture does not write to the caller's
shared Git metadata. Copy the driver from the working tree so the fixture tests
that exact source, including uncommitted edits.
"""
import json
import shutil
import subprocess
from pathlib import Path

import pytest

from support import HANG_TIMEOUT

ROOT = Path(__file__).resolve().parents[1]
DRIVER = ROOT / ".agents/skills/verify-ccmorph/bin/verify-ccmorph"
DRIVER_REL = DRIVER.relative_to(ROOT)
PASS_FEATURES = {"profiles", "default", "settings", "launch", "doctor", "help"}
ALL_GATE = PASS_FEATURES | {"router"}


def drive(*args):
    """Run the driver the way the merge gate does: a real subprocess, its own argv."""
    return subprocess.run([str(DRIVER), *args], cwd=str(ROOT), capture_output=True,
                          text=True, timeout=HANG_TIMEOUT)


def driven(evidence):
    """The features that wrote an evidence JSON under `evidence`."""
    return {path.stem for path in Path(evidence).glob("*.json")}


def test_a_change_to_the_skill_drives_the_skill(tmp_path):
    """The gate passes a git path; a `.agents/` path must survive normalization."""
    evidence = tmp_path / "evidence"
    got = drive("--changed", ".agents/skills/verify-ccmorph/SKILL.md",
                "--evidence", str(evidence))
    assert got.returncode == 0, got.stderr
    assert driven(evidence) == {"profiles", "launch"}
    for feature in ("profiles", "launch"):
        record = json.loads((evidence / f"{feature}.json").read_text(encoding="utf-8"))
        assert record["passed"] is True, record
    assert [line.split()[0] for line in got.stdout.splitlines()] == ["PASS", "PASS"]
    assert "FAIL" not in got.stdout


@pytest.mark.parametrize("operand", ["lib", "lib/", "./lib", "./lib/ccmorph.sh"])
def test_a_changed_directory_maps_its_features(tmp_path, operand):
    """A bare directory operand maps like its contents, `lib/` and `./lib/…` too."""
    evidence = tmp_path / "evidence"
    got = drive("--changed", operand, "--evidence", str(evidence))
    assert got.returncode == 0, got.stderr
    assert driven(evidence) == PASS_FEATURES
    assert "FAIL" not in got.stdout


@pytest.mark.parametrize("operand", ["bin/ccmorphx", "library/ccmorph.sh",
                                     "cli/list.go.bak"])
def test_a_lookalike_path_maps_nothing(tmp_path, operand):
    """A file entry names one path: a longer name beside it is not that path."""
    evidence = tmp_path / "evidence"
    got = drive("--changed", operand, "--evidence", str(evidence))
    assert got.returncode == 0, got.stderr
    assert got.stdout == ""
    assert driven(evidence) == set()


def test_the_exact_file_path_maps_its_features(tmp_path):
    """The entry itself still matches, per component, with two features behind it."""
    evidence = tmp_path / "evidence"
    got = drive("--changed", "bin/ccmorph", "--evidence", str(evidence))
    assert got.returncode == 0, got.stderr
    assert driven(evidence) == {"launch", "help"}


def test_a_directory_of_file_entries_maps_them(tmp_path):
    evidence = tmp_path / "evidence"
    got = drive("--changed", "cli", "--evidence", str(evidence))
    assert got.returncode == 0, (got.stdout, got.stderr)
    assert driven(evidence) == ALL_GATE


@pytest.mark.parametrize("operand", [".agents/skills/verify-ccmorph", ".agents"])
def test_a_directory_holding_the_skill_drives_the_skill(tmp_path, operand):
    evidence = tmp_path / "evidence"
    got = drive("--changed", operand, "--evidence", str(evidence))
    assert got.returncode == 0, (got.stdout, got.stderr)
    assert driven(evidence) == {"profiles", "launch"}


@pytest.mark.parametrize("operand", [str(ROOT / "lib"), "../lib", "library"])
def test_an_operand_outside_the_checkout_maps_nothing(tmp_path, operand):
    evidence = tmp_path / "evidence"
    got = drive("--changed", operand, "--evidence", str(evidence))
    assert (got.returncode, got.stdout, got.stderr) == (0, "", "")
    assert not evidence.exists()


def test_an_evidence_directory_is_not_an_operand():
    got = drive("--changed", "README.md", "--evidence", str(ROOT / "lib"))
    assert (got.returncode, got.stdout, got.stderr) == (0, "", "")


@pytest.mark.timeout(120)
def test_an_unbuilt_landing_checkout_names_the_precondition(tmp_path):
    """A landing tree has no libexec/ccmorph-core until make shim: say so once."""
    clone = tmp_path / "clone"
    subprocess.run(["git", "clone", "-q", "--no-checkout", str(ROOT), str(clone)],
                   check=True, timeout=HANG_TIMEOUT)
    tree = tmp_path / "landing"
    subprocess.run(["git", "-C", str(clone), "worktree", "add", "-q", "--detach",
                    str(tree), "HEAD"], check=True, timeout=HANG_TIMEOUT)
    try:
        core = tree / "libexec/ccmorph-core"
        shutil.copy2(DRIVER, tree / DRIVER_REL)

        def run(name, *paths):
            evidence = tmp_path / name
            got = subprocess.run([str(tree / DRIVER_REL), "--changed", *paths,
                                  "--evidence", str(evidence)],
                                 cwd=tree, capture_output=True, text=True,
                                 timeout=HANG_TIMEOUT)
            return got, evidence

        def assert_precondition(got, evidence):
            assert got.returncode == 3, (got.returncode, got.stdout, got.stderr)
            lines = got.stdout.splitlines()
            assert len(lines) == 1, lines
            assert lines[0].startswith("PRECONDITION:"), lines[0]
            assert "libexec/ccmorph-core" in lines[0] and "make shim" in lines[0]
            assert "FAIL" not in got.stdout + got.stderr
            assert not evidence.exists() or not any(evidence.iterdir())

        assert not core.exists()
        got, evidence = run("unmapped", "README.md")
        assert (got.returncode, got.stdout, got.stderr) == (0, "", "")
        assert not evidence.exists()
        assert not core.exists()

        assert_precondition(*run("lib", "lib/ccmorph.sh"))
        assert not core.exists()
        assert_precondition(*run("gate", ".agents/skills/verify-ccmorph/SKILL.md",
                                 str(DRIVER_REL),
                                 ".agents/skills/verify-ccmorph/features/README.md",
                                 "tests/verify_ccmorph_test.py"))
        assert not core.exists()

        stub = b"#!/bin/sh\nexit 0\n"
        core.parent.mkdir(exist_ok=True)
        core.write_bytes(stub)
        core.chmod(0o644)
        assert_precondition(*run("non-executable", "lib/ccmorph.sh"))
        assert core.read_bytes() == stub
        assert core.stat().st_mode & 0o777 == 0o644
    finally:
        subprocess.run(["git", "-C", str(clone), "worktree", "remove", "--force",
                        str(tree)], check=True, timeout=HANG_TIMEOUT)
    assert not tree.exists()
