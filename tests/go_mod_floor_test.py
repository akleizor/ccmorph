"""go.mod must floor a patch, so a machine on an older patch can't silently embed its stdlib (#1349).

`go 1.27` names no patch, so a 1.27.4 machine considers the floor already met and
builds against 1.27.4's stdlib — which carries the five called GO-2026 holes the
#1349 probe found in agentproxy's reverse proxy, shim's relay and settingscompose.
CI cannot see it: setup-go resolves `go-version-file: go.mod` to the newest 1.27.x,
so the gate is green while the local binary is vulnerable (REVIEW.md kind 3). Only a
floor that names a patch — `go 1.27.5`, or a `toolchain go1.27.5` — makes every
resolving machine fetch the patched toolchain instead of embedding its own.
"""
import re
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]

# The floor itself must already carry a patched stdlib; 1.27.5 is the earliest
# release whose stdlib ships fixed. A later floor is fine, a lower one is not.
MIN_PATCHED = (1, 27, 5)


def floor_violation(go_mod_text):
    """The reason this go.mod lets a machine build an unpatched stdlib, or None.

    The version a go command resolves is the `toolchain` directive when one is
    present, else the `go` directive. Anything that is not a full major.minor.
    patch at or above MIN_PATCHED is met by an older installed patch and embeds
    that patch's stdlib.
    """
    go = re.search(r"^go (\S+)$", go_mod_text, re.M)
    toolchain = re.search(r"^toolchain (\S+)$", go_mod_text, re.M)
    if toolchain:
        name, version = "toolchain", toolchain.group(1).removeprefix("go")
    elif go:
        name, version = "go", go.group(1)
    else:
        return "go.mod carries neither a go nor a toolchain directive"
    parts = version.split(".")
    if len(parts) != 3 or not all(p.isdigit() for p in parts):
        return (f"{name} {version!r} names no patch: a two-component floor is met by "
                "whatever older patch is installed, which then embeds its own stdlib")
    if tuple(int(p) for p in parts) < MIN_PATCHED:
        return (f"{name} {version} is below the patched floor {'.'.join(map(str, MIN_PATCHED))} "
                "from #1349")
    return None


def test_the_launch_repo_floors_a_patched_go_issue_1349():
    violation = floor_violation((ROOT / "go.mod").read_text())
    assert violation is None, f"go.mod must floor a patched Go (see #1349): {violation}"


@pytest.mark.parametrize("text,expect_violation", [
    # A patch-less floor is met by whatever older patch is installed, which then
    # builds against its own stdlib.
    ("module m\ngo 1.27\n", True),
    # The go directive itself names the patch.
    ("module m\ngo 1.27.5\n", False),
    # The accepted alternative: a toolchain line names the fixed toolchain.
    ("module m\ngo 1.27\ntoolchain go1.27.5\n", False),
    # A toolchain line below the fixed release still ships the holes.
    ("module m\ngo 1.27\ntoolchain go1.27.4\n", True),
    # A patch-less toolchain line resolves no fixed toolchain.
    ("module m\ngo 1.27\ntoolchain go1.27\n", True),
    # A later floor is fine — the guard is the floor, not the issue's number.
    ("module m\ngo 1.28.0\n", False),
    pytest.param("module m\n", True, id="no-directive"),
])
def test_the_floor_guard_detects_each_patch_less_shape_issue_1349(text, expect_violation):
    assert (floor_violation(text) is not None) is expect_violation
