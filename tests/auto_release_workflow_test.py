"""Automated release cutting from merged feat:/fix: commits on main (GH-2310).

The auto-release workflow triggers only on pushes to main, guards release
commits against re-triggering themselves, bumps cli/version.go, adds the matching
newest CHANGELOG heading, commits and pushes the v* tag atomically, and dispatches
release.yml so the tag is actually published. These tests run the real workflow
condition text and the real cut-release script against scratch git repositories
and prove the result against the repository's own `make check-version` guard.
"""
import os
import re
import subprocess
from pathlib import Path

import pytest

from support import HANG_TIMEOUT, step_subprocess_env

ROOT = Path(__file__).resolve().parents[1]
WORKFLOW = ROOT / ".github/workflows/auto-release.yml"
RELEASE_WORKFLOW = ROOT / ".github/workflows/release.yml"
SCRIPT = ROOT / "scripts/ci/cut-release"
BASE_VERSION = "0.6.79"
NEXT_TAG = "v0.6.80"
RELEASE_DATE = "2026-12-31"


def _env(**extra):
    return step_subprocess_env(
        GIT_CONFIG_GLOBAL="/dev/null", GIT_CONFIG_SYSTEM="/dev/null", **extra)


def _git(cwd, *args, **kwargs):
    return subprocess.run(
        ["git", "-c", "user.name=fixture", "-c", "user.email=fixture@example",
         "-c", "commit.gpgsign=false", *args],
        cwd=str(cwd), env=_env(), check=kwargs.get("check", True),
        stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        universal_newlines=True, timeout=HANG_TIMEOUT)


def _changelog(version=BASE_VERSION):
    return (
        "# Changelog\n\n"
        "## Unreleased\n\n"
        "- pending note\n\n"
        "## v%s \u2014 2026-12-30\n\n"
        "- previous release\n" % version
    )


def _version_go(version=BASE_VERSION):
    return 'package cli\n\nconst Version = "%s"\n' % version


def make_release_repo(tmp_path, *, version=BASE_VERSION, commits=(),
                      changelog_text=None, tag_current=True, tagged_as=None):
    repo = tmp_path / "repo"
    repo.mkdir()
    (repo / "cli").mkdir()
    (repo / "cli" / "version.go").write_text(_version_go(version), encoding="utf-8")
    (repo / "CHANGELOG.md").write_text(changelog_text or _changelog(version), encoding="utf-8")
    (repo / "README.md").write_text("fixture\n", encoding="utf-8")
    _git(repo, "init", "-q")
    _git(repo, "symbolic-ref", "HEAD", "refs/heads/main")
    _git(repo, "add", "-A")
    _git(repo, "commit", "-qm", "chore: fixture base")
    if tag_current:
        tag = tagged_as or ("v" + version)
        _git(repo, "tag", "-a", tag, "-m", "ccmorph " + tag)
    for index, subject in enumerate(commits):
        change = repo / ("change-%d.txt" % index)
        change.write_text("change %d\n" % index, encoding="utf-8")
        _git(repo, "add", "--", change.name)
        _git(repo, "commit", "-qm", subject)
    origin = tmp_path / "origin.git"
    _git(tmp_path, "init", "-q", "--bare", str(origin))
    _git(origin, "symbolic-ref", "HEAD", "refs/heads/main")
    _git(repo, "remote", "add", "origin", str(origin))
    _git(repo, "push", "-q", "-u", "origin", "main", "--tags")
    return repo, origin


def run_cut(repo, output_file=None, extra_env=None):
    env = _env(RELEASE_DATE=RELEASE_DATE)
    if output_file is not None:
        env["GITHUB_OUTPUT"] = str(output_file)
    if extra_env:
        env.update(extra_env)
    return subprocess.run(
        [str(SCRIPT)], cwd=str(repo), env=env, check=False,
        stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
        universal_newlines=True, timeout=HANG_TIMEOUT)


def check_version(repo):
    return subprocess.run(
        ["make", "--no-print-directory", "-f", str(ROOT / "Makefile"), "-C", str(repo),
         "check-version"],
        env=_env(), stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
        universal_newlines=True, timeout=HANG_TIMEOUT)


def workflow_text():
    assert WORKFLOW.is_file(), "auto-release workflow is missing"
    return WORKFLOW.read_text(encoding="utf-8")


def on_block(text):
    lines = text.splitlines()
    start = next(i for i, line in enumerate(lines) if line.strip() == "on:")
    out = []
    for line in lines[start + 1:]:
        if line and not line[0].isspace():
            break
        out.append(line)
    return "\n".join(out)


def job_block(text, name):
    lines = text.splitlines()
    start = next(i for i, line in enumerate(lines) if line == "  %s:" % name)
    out = [lines[start]]
    for line in lines[start + 1:]:
        if re.match(r"^  [A-Za-z0-9_-]+:\s*$", line):
            break
        out.append(line)
    return "\n".join(out)


def step_block(text, name):
    lines = text.splitlines()
    start = next(i for i, line in enumerate(lines) if line.strip() == "- name: %s" % name)
    out = [lines[start]]
    for line in lines[start + 1:]:
        if re.match(r"^      - ", line):
            break
        out.append(line)
    return "\n".join(out)


def step_run_body(text, name):
    lines = step_block(text, name).splitlines()
    run = next(i for i, line in enumerate(lines) if line.strip() == "run: |")
    body = []
    for line in lines[run + 1:]:
        if line.startswith("          "):
            body.append(line[10:])
        elif not line.strip():
            body.append("")
        else:
            break
    while body and not body[-1].strip():
        body.pop()
    assert body, "step %s has an empty run body" % name
    return "\n".join(body) + "\n"


def test_auto_release_workflow_triggers_only_on_main_pushes():
    text = workflow_text()
    trigger = on_block(text)
    assert re.search(r"(?m)^  push:\s*$", trigger), trigger
    assert re.search(r"(?m)^    branches:\s*(?:\[\s*main\s*\]|)$", trigger), trigger
    if not re.search(r"^    branches:\s*\[\s*main\s*\]", trigger, re.M):
        assert re.search(r"(?m)^      - main\s*$", trigger), trigger
    assert "pull_request:" not in trigger and "tags:" not in trigger, trigger
    job = job_block(text, "cut-release")
    assert re.search(r"(?m)^    timeout-minutes:\s*\d+", job)
    assert "contents: write" in job and "actions: write" in job
    assert "fetch-depth: 0" in job
    assert "scripts/ci/cut-release" in job


def test_auto_release_workflow_guards_release_commits():
    job = job_block(workflow_text(), "cut-release")
    condition = next(line for line in job.splitlines() if line.strip().startswith("if:"))
    assert re.search(
        r"!startsWith\(\s*github\.event\.head_commit\.message\s*,\s*'chore\(release\):'\s*\)",
        condition), condition
    assert re.search(
        r"!contains\(\s*github\.event\.head_commit\.message\s*,\s*'\[skip release\]'\s*\)",
        condition), condition


def test_auto_release_dispatches_release_publish_with_the_cut_tag(tmp_path):
    text = workflow_text()
    step = step_block(text, "Dispatch release publish")
    assert "if: steps.cut.outputs.tag != ''" in step
    assert "TAG: ${{ steps.cut.outputs.tag }}" in step
    assert "workflow_dispatch:" in RELEASE_WORKFLOW.read_text(encoding="utf-8")
    (tmp_path / "bin").mkdir()
    stub = tmp_path / "bin" / "gh"
    stub.write_text("#!/usr/bin/env bash\nset -eu\nprintf '%s\\n' \"$*\" >> \"$GH_STUB_LOG\"\n",
                    encoding="utf-8")
    stub.chmod(0o755)
    script = tmp_path / "step.sh"
    script.write_text(step_run_body(text, "Dispatch release publish"), encoding="utf-8")
    log = tmp_path / "gh-calls.log"
    env = step_subprocess_env(
        PATH=str(tmp_path / "bin") + os.pathsep + os.environ["PATH"],
        GH_TOKEN="stub-token", GITHUB_REPOSITORY="akleizor/ccmorph",
        TAG="v9.9.9", GH_STUB_LOG=str(log))
    proc = subprocess.run(
        ["bash", "-euo", "pipefail", str(script)], cwd=str(tmp_path), env=env,
        stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
        universal_newlines=True, timeout=HANG_TIMEOUT)
    assert proc.returncode == 0, proc.stdout
    assert log.read_text(encoding="utf-8").splitlines() == [
        "workflow run release.yml --repo akleizor/ccmorph -f tag=v9.9.9"]


@pytest.mark.parametrize("subject", [
    pytest.param("fix(shim): keep overlapping debt (#2302)", id="fix"),
    pytest.param("feat(cli): add release automation (#2303)", id="feat"),
    pytest.param("fix!: drop legacy flag", id="breaking-fix"),
])
def test_cut_release_bumps_version_changelog_and_pushes_matching_tag(tmp_path, subject):
    repo, origin = make_release_repo(tmp_path, commits=[subject, "docs: note"])
    output = tmp_path / "github-output.txt"
    proc = run_cut(repo, output)
    assert proc.returncode == 0, proc.stdout
    assert output.read_text(encoding="utf-8") == "tag=%s\n" % NEXT_TAG
    assert 'const Version = "0.6.80"' in (repo / "cli" / "version.go").read_text(encoding="utf-8")
    changelog = (repo / "CHANGELOG.md").read_text(encoding="utf-8")
    headings = [line for line in changelog.splitlines() if line.startswith("## ")]
    assert headings[:3] == [
        "## Unreleased",
        "## v0.6.80 \u2014 %s" % RELEASE_DATE,
        "## v0.6.79 \u2014 2026-12-30",
    ], headings
    assert "- %s" % subject in changelog
    head = _git(repo, "rev-parse", "HEAD").stdout.strip()
    assert _git(repo, "log", "-1", "--format=%s").stdout.strip() == (
        "chore(release): v0.6.80 [skip release]")
    changed = _git(repo, "show", "--name-only", "--format=", "HEAD").stdout.split()
    assert sorted(changed) == ["CHANGELOG.md", "cli/version.go"]
    assert _git(repo, "rev-parse", "refs/tags/v0.6.80^{commit}").stdout.strip() == head
    assert _git(origin, "rev-parse", "refs/heads/main").stdout.strip() == head
    assert _git(origin, "rev-parse", "refs/tags/v0.6.80^{commit}").stdout.strip() == head
    _git(repo, "fetch", "-q", "origin", "--tags", "--force")
    guard = check_version(repo)
    assert guard.returncode == 0, guard.stdout
    assert "source, changelog and tag agree" in guard.stdout


def test_cut_release_is_idempotent_on_rerun_and_already_released_tree(tmp_path):
    repo, origin = make_release_repo(tmp_path, commits=["fix: ship me (#1)"])
    output = tmp_path / "github-output.txt"
    first = run_cut(repo, output)
    assert first.returncode == 0, first.stdout
    assert output.read_text(encoding="utf-8") == "tag=%s\n" % NEXT_TAG
    head = _git(repo, "rev-parse", "HEAD").stdout.strip()
    tags = _git(repo, "tag", "--list").stdout.split()
    second_output = tmp_path / "second-output.txt"
    second = run_cut(repo, second_output)
    assert second.returncode == 0, second.stdout
    assert _git(repo, "rev-parse", "HEAD").stdout.strip() == head
    assert _git(repo, "tag", "--list").stdout.split() == tags
    assert not second_output.exists() or not second_output.read_text(encoding="utf-8").strip()
    clone = tmp_path / "clone"
    _git(tmp_path, "clone", "-q", str(origin), str(clone))
    third_output = tmp_path / "third-output.txt"
    third = run_cut(clone, third_output)
    assert third.returncode == 0, third.stdout
    assert _git(clone, "rev-parse", "HEAD").stdout.strip() == head
    assert _git(clone, "tag", "--list").stdout.split() == tags


def test_cut_release_skips_head_already_tagged_with_current_version(tmp_path):
    repo, _ = make_release_repo(
        tmp_path, commits=["fix: already tagged"], tag_current=False)
    # A newer tag on an ancestor keeps the commit range non-empty, so only the
    # HEAD-tagged-with-current-version guard can stop the cut.
    _git(repo, "tag", "-a", "v0.6.80", "-m", "ccmorph v0.6.80", "HEAD~1")
    _git(repo, "tag", "-a", "v0.6.79", "-m", "ccmorph v0.6.79")
    head = _git(repo, "rev-parse", "HEAD").stdout.strip()
    output = tmp_path / "github-output.txt"
    proc = run_cut(repo, output)
    assert proc.returncode == 0, proc.stdout
    assert "already tagged" in proc.stdout
    assert _git(repo, "rev-parse", "HEAD").stdout.strip() == head
    assert _git(repo, "tag", "--list").stdout.split() == ["v0.6.79", "v0.6.80"]
    assert not output.exists()


def test_cut_release_skips_pushes_without_feat_or_fix_commits(tmp_path):
    repo, _ = make_release_repo(
        tmp_path, commits=["docs: describe release flow", "chore: tidy fixture"])
    head = _git(repo, "rev-parse", "HEAD").stdout.strip()
    output = tmp_path / "github-output.txt"
    proc = run_cut(repo, output)
    assert proc.returncode == 0, proc.stdout
    assert _git(repo, "rev-parse", "HEAD").stdout.strip() == head
    assert _git(repo, "tag", "--list").stdout.split() == ["v0.6.79"]
    assert 'const Version = "0.6.79"' in (repo / "cli" / "version.go").read_text(encoding="utf-8")
    assert not output.exists()


@pytest.mark.parametrize("guard_subject", [
    pytest.param("chore(release): v0.6.80 [skip release]", id="release-prefix"),
    pytest.param("release prep [skip release]", id="skip-marker"),
    pytest.param("chore(release): v0.6.80", id="release-prefix-only"),
])
def test_cut_release_loop_guard_skips_release_commits(tmp_path, guard_subject):
    repo, _ = make_release_repo(
        tmp_path, commits=["fix: pending work (#2)", guard_subject])
    head = _git(repo, "rev-parse", "HEAD").stdout.strip()
    output = tmp_path / "github-output.txt"
    proc = run_cut(repo, output)
    assert proc.returncode == 0, proc.stdout
    assert "skipping loop" in proc.stdout
    assert _git(repo, "rev-parse", "HEAD").stdout.strip() == head
    assert _git(repo, "tag", "--list").stdout.split() == ["v0.6.79"]
    assert not output.exists()


def test_cut_release_inserts_changelog_without_unreleased_heading(tmp_path):
    changelog = "# Changelog\n\n## v0.6.79 \u2014 2026-12-30\n\n- older\n"
    repo, _ = make_release_repo(tmp_path, commits=["fix: no unreleased heading"],
                                changelog_text=changelog)
    proc = run_cut(repo)
    assert proc.returncode == 0, proc.stdout
    headings = [line for line in (repo / "CHANGELOG.md").read_text(encoding="utf-8").splitlines()
                if line.startswith("## ")]
    assert headings == [
        "## v0.6.80 \u2014 %s" % RELEASE_DATE,
        "## v0.6.79 \u2014 2026-12-30",
    ], headings
    _git(repo, "fetch", "-q", "origin", "--tags", "--force")
    guard = check_version(repo)
    assert guard.returncode == 0, guard.stdout


def test_cut_release_tags_an_existing_bumped_version_from_cli_version_go(tmp_path):
    repo, _ = make_release_repo(
        tmp_path, version="0.6.80", tagged_as="v0.6.79",
        commits=["fix: version already advanced"],
        changelog_text=_changelog("0.6.79"))
    proc = run_cut(repo)
    assert proc.returncode == 0, proc.stdout
    assert 'const Version = "0.6.80"' in (repo / "cli" / "version.go").read_text(encoding="utf-8")
    assert _git(repo, "rev-parse", "refs/tags/v0.6.80^{commit}").returncode == 0
    _git(repo, "fetch", "-q", "origin", "--tags", "--force")
    guard = check_version(repo)
    assert guard.returncode == 0, guard.stdout
