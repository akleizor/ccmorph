"""The release workflow's publish step must hand `gh` every asset the README one-liner fetches.

The one-liner at README.md:85 downloads install.sh from releases/latest before it
can download either tarball, so a release published without the installer asset
is not installable by the documented command (GH-2248, first seen on 96ef5308,
which handed `gh` only the two tarballs). These tests run the extracted publish
step with a stub `gh` — the same seam ci_workflow_test.py uses for ci.yml — and
also pin the shared asset list the branches cannot drift apart from.
"""
import os
import re
import shlex
import subprocess
from pathlib import Path

import pytest

from support import HANG_TIMEOUT, step_subprocess_env

ROOT = Path(__file__).resolve().parent.parent
RELEASE = ROOT / ".github/workflows/release.yml"
PUBLISH_STEP = "Publish GitHub Release"
RESOLVE_STEP = "Resolve tag and verify release guards"
TAG = "v9.9.9"

# the two archive names 96ef5308 shipped; the criterion says they stay unchanged
VERSIONED = f"dist/ccmorph-{TAG}.tar.gz"
STABLE = "dist/ccmorph.tar.gz"
INSTALLER = "install.sh"
# how the assets read inside the step body, before the shell expands the tag
EXPECTED_LITERALS = [f"dist/ccmorph-${{TAG}}.tar.gz", STABLE, INSTALLER]

# stand-in for gh: records each invocation on one line, and decides `release
# view` from the scenario so the three publish branches are all reachable.
STUB_GH = """#!/usr/bin/env bash
set -eu
printf '%s\\n' "$*" >> "$GH_STUB_LOG"
case "$1 $2" in
  "release view")
    if [ "${GH_STUB_RELEASE_EXISTS:-0}" = 1 ]; then exit 0; fi
    exit 1
    ;;
  "release create"|"release upload") exit 0 ;;
  *) echo "stub gh: unexpected invocation: $*" >&2; exit 64 ;;
esac
"""


def step_run_body(step_name):
    """The dedented `run:` body of a release.yml step, as GitHub's shell runs it."""
    lines = RELEASE.read_text().splitlines()
    try:
        name = lines.index(f"      - name: {step_name}")
    except ValueError:
        raise AssertionError(f"release.yml step {step_name!r} gone") from None
    runs = [i for i, l in enumerate(lines[name:], name) if l == "        run: |"]
    assert runs, f"{step_name} step lost its run: | block"
    body = []
    for line in lines[runs[0] + 1:]:
        if line.startswith("          "):
            body.append(line[10:])
        elif not line.strip():
            body.append("")
        else:
            break
    while body and not body[-1].strip():
        body.pop()
    assert body, f"{step_name} step has an empty run body"
    return "\n".join(body) + "\n"


def publish_body():
    return step_run_body(PUBLISH_STEP)


def run_publish_step(tmp_path, *, with_notes=True, release_exists=False):
    """Run the extracted publish step under GitHub's default shell in a stand-in
    tag checkout: dist/ tarballs, a tracked install.sh, and a CHANGELOG.md."""
    root = Path(tmp_path)
    (root / "bin").mkdir()
    stub = root / "bin" / "gh"
    stub.write_text(STUB_GH)
    stub.chmod(0o755)
    (root / "dist").mkdir()
    (root / VERSIONED).write_text("versioned tarball\n")
    (root / STABLE).write_text("stable tarball\n")
    (root / INSTALLER).write_text("#!/bin/sh\necho installer\n")
    sections = [f"## {TAG}\n\n- shipped\n"] if with_notes else []
    sections.append("## v0.1.0\n\n- older\n")
    (root / "CHANGELOG.md").write_text("# Changelog\n\n" + "\n".join(sections))
    script = root / "step.sh"
    script.write_text(publish_body())
    env = step_subprocess_env(
        PATH=f"{root / 'bin'}{os.pathsep}{os.environ['PATH']}",
        TAG=TAG,
        GH_TOKEN="stub-token",
        GH_STUB_LOG=str(root / "gh-calls.log"),
        GH_STUB_RELEASE_EXISTS="1" if release_exists else "0",
    )
    proc = subprocess.run(["bash", "-euo", "pipefail", str(script)], cwd=root,
                          env=env, capture_output=True, text=True, timeout=HANG_TIMEOUT)
    log = (root / "gh-calls.log").read_text() if (root / "gh-calls.log").exists() else ""
    return proc, log


def publish_calls(log):
    """The gh create/upload invocations (not the `release view` probe), as token lists."""
    return [l.split() for l in log.splitlines()
            if l.split()[:2] in (["release", "create"], ["release", "upload"])]


def asset_args(call):
    """Positional asset arguments: the tokens after the tag, before the first flag."""
    assets = []
    for tok in call[3:]:
        if tok.startswith("--"):
            break
        assets.append(tok)
    return assets


@pytest.mark.parametrize(("key", "value"), [
    pytest.param("SHELLOPTS", "noclobber", id="noclobber"),
    pytest.param("BASH_ENV", "/nonexistent/never-sourced", id="bash-env"),
])
def test_publish_step_ignores_the_operators_shell_controls(tmp_path, monkeypatch, key, value):
    """REVIEW.md rule 3: the local environment must not change gate results.
    A developer who exports SHELLOPTS=noclobber (or BASH_ENV) must see what CI
    sees: the step ran in the scenario's environment, and its `> "$notes"` did
    not refuse the file mktemp had just created."""
    monkeypatch.setenv(key, value)
    for with_notes, release_exists, where in (
            (True, False, "notes-file branch"),
            (False, False, "generate-notes branch"),
            (True, True, "upload branch")):
        root = tmp_path / f"n{int(with_notes)}e{int(release_exists)}"
        root.mkdir()
        proc, log = run_publish_step(root, with_notes=with_notes, release_exists=release_exists)
        assert proc.returncode == 0, (
            f"inherited {key}={value} changed the step's verdict on the {where}: "
            f"rc={proc.returncode}\n{proc.stdout}{proc.stderr}\ngh calls:\n{log}")
        assert len(publish_calls(log)) == 1, f"{where} did not reach its gh call:\n{log}"


@pytest.mark.parametrize(("with_notes", "release_exists"), [
    pytest.param(True, False, id="new-release-with-notes"),
    pytest.param(False, False, id="new-release-generate-notes"),
    pytest.param(True, True, id="existing-release-upload"),
])
def test_publish_branches_hand_gh_the_three_assets(tmp_path, with_notes, release_exists):
    """Every publish branch must pass gh the same three assets: the versioned
    tarball, the stable tarball, and the installer the one-liner fetches first.
    Red on 96ef5308, whose step passed only the two tarballs."""
    proc, log = run_publish_step(tmp_path, with_notes=with_notes, release_exists=release_exists)
    out = proc.stdout + proc.stderr
    assert proc.returncode == 0, f"publish step failed: rc={proc.returncode}\n{out}\ngh calls:\n{log}"
    calls = publish_calls(log)
    assert len(calls) == 1, f"expected exactly one publish call, got:\n{log}"
    call = calls[0]
    assert asset_args(call) == [VERSIONED, STABLE, INSTALLER], (
        f"the {call[1]} branch must pass the same three tag-derived assets "
        f"(versioned tarball, {STABLE}, {INSTALLER}); the README one-liner cannot "
        f"install without each:\n{' '.join(call)}")
    if release_exists:
        assert call[-1] == "--clobber", f"updates must clobber the old assets: {' '.join(call)}"
    elif with_notes:
        assert "--notes-file" in call and "--generate-notes" not in call, " ".join(call)
    else:
        assert "--generate-notes" in call and "--notes-file" not in call, " ".join(call)


def shared_asset_array(body):
    """(name, entries) of the one shared bash array in the publish step, comments
    stripped and quotes resolved; zero arrays — as on 96ef5308, which let each
    branch spell its own paths — is itself the drift this guards against."""
    code = "\n".join(l.split("#", 1)[0] for l in body.splitlines())
    defs = re.findall(r"^\s*(\w+)=\((.*)\)\s*$", code, re.M)
    assert len(defs) == 1, (
        f"the publish step must define exactly one shared asset array the gh "
        f"branches expand, so upload and create cannot drift; found {len(defs)}")
    name, inner = defs[0]
    return name, shlex.split(inner)


def test_publish_uses_one_shared_asset_list():
    """One asset list, three consumers: each path literal is written once in the
    publish code and every gh create/upload line expands the same shared array,
    so the branches cannot drift from each other's asset sets."""
    body = publish_body()
    code = "\n".join(l.split("#", 1)[0] for l in body.splitlines())
    name, entries = shared_asset_array(body)
    assert entries == EXPECTED_LITERALS, (
        f"the shared array must hold exactly the versioned tarball, the stable "
        f"tarball, and the installer; the one-liner cannot install without each:\n{entries}")
    for literal in EXPECTED_LITERALS:
        assert code.count(literal) == 1, (
            f"{literal!r} must appear exactly once in the publish step (defined in "
            f"one shared list, not re-listed per branch):\n{code}")
    expansions = set()
    publish_lines = 0
    for line in code.splitlines():
        if re.search(r"\bgh release (create|upload)\b", line):
            publish_lines += 1
            assert not re.search(r"dist/|\binstall\.sh\b", line), (
                f"a gh publish line lists an asset path itself instead of the shared list:\n{line}")
            found = re.findall(r"\$\{(\w+)\[@]\}", line)
            assert found, f"a gh publish line must expand one shared asset array:\n{line}"
            expansions.update(found)
    assert publish_lines == 3, f"expected the upload and two create branches, got {publish_lines}"
    assert expansions == {name}, (
        f"all three publish lines must expand the one shared array {name}, got {expansions}")


def test_installer_asset_comes_from_the_checked_out_tag():
    """The installer must be the copy the tag itself carries: it sits in the
    shared list as a plain path in the workspace the Resolve step detached onto
    refs/tags/<tag>, and publish never fetches or checks out a moving branch."""
    body = publish_body()
    _, entries = shared_asset_array(body)
    installer = [e for e in entries if os.path.basename(e) == INSTALLER]
    assert installer == [INSTALLER], (
        f"the installer asset must be the checked-out tag's own ./install.sh, "
        f"not a path pulled from elsewhere; array holds {entries}")
    assert not re.search(r"\bgit (show|checkout|fetch)\b", body), (
        f"publish must take the installer from the checked-out tag, not pull it from a ref:\n{body}")
    assert not re.search(r"origin/|refs/heads/", body), (
        f"publish names a branch, so the installer could move after tagging:\n{body}")
    resolve = step_run_body(RESOLVE_STEP)
    assert 'git checkout --detach "refs/tags/${tag}"' in resolve, (
        "the workspace publish runs in must be the tag itself")
    tracked = subprocess.run(["git", "ls-files", "--error-unmatch", INSTALLER],
                             cwd=ROOT, capture_output=True, text=True, timeout=HANG_TIMEOUT,
                             env=step_subprocess_env())
    assert tracked.returncode == 0, (
        f"{INSTALLER} must be tracked so every tag's tree carries the installer the "
        f"one-liner downloads:\n{tracked.stderr}")


def test_existing_archive_names_stay_unchanged():
    """The two archive entries in the shared list stay byte-identical to what
    96ef5308 shipped; installs already point at releases/latest/download/ccmorph.tar.gz."""
    _, entries = shared_asset_array(publish_body())
    assert entries[:2] == EXPECTED_LITERALS[:2], (
        "the versioned and stable archive names are how existing installs and the "
        f"one-liner address the release; the shared list renamed them: {entries}")
