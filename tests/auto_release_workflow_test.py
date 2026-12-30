"""Automated release cutting from merged feat:/fix: commits on main (GH-2310).

The auto-release workflow triggers only on pushes to main, guards the bot's
release-commit subject against re-triggering itself, bumps cli/version.go, adds the
matching newest CHANGELOG heading, commits and pushes the v* tag atomically, and
dispatches release.yml so the tag is actually published. A rerun whose event
commit is already covered by a pushed v* tag dispatches that existing tag again
without cutting a second release. Marker text in an ordinary feat/fix body is
prose, not a guard. These tests run the real workflow condition text and the real
cut-release script against scratch git repositories and prove the result against
the repository's own `make check-version` guard.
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
    env = step_subprocess_env(
        GIT_CONFIG_GLOBAL="/dev/null", GIT_CONFIG_SYSTEM="/dev/null")
    # Do not inherit a CI runner's event/output channels into scratch repos.
    env.pop("GITHUB_OUTPUT", None)
    env.pop("GITHUB_SHA", None)
    env.update(extra)
    return env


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
    for index, entry in enumerate(commits):
        subject, body = (entry, None) if isinstance(entry, str) else entry
        change = repo / ("change-%d.txt" % index)
        change.write_text("change %d\n" % index, encoding="utf-8")
        _git(repo, "add", "--", change.name)
        args = ["commit", "-qm", subject]
        if body:
            args += ["-m", body]
        _git(repo, *args)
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
    assert [line.rstrip() for line in trigger.splitlines() if line.strip()] == [
        "  push:",
        "    branches: [main]",
    ], trigger
    job = job_block(text, "cut-release")
    assert re.search(r"(?m)^    timeout-minutes:\s*\d+", job)
    assert "contents: write" in job and "actions: write" in job
    assert "fetch-depth: 0" in job
    assert "scripts/ci/cut-release" in job


def eval_workflow_condition(condition, message):
    """Evaluate the workflow's GitHub-expression `if:` against a commit message."""
    expr = condition.split("if:", 1)[1].strip()
    assert expr.startswith("${{") and expr.endswith("}}"), condition
    expr = expr[3:-2].strip()
    assert github_condition_shape(expr), expr
    py = expr.replace("github.event.head_commit.message", "message")
    py = py.replace("startsWith", "startsWith_").replace("contains", "contains_")
    py = py.replace("&&", " and ").replace("||", " or ")
    py = re.sub(r"!(?!=)", " not ", py)
    allowed = {
        "message": message,
        "startsWith_": lambda text, prefix: text.startswith(prefix),
        "contains_": lambda text, needle: needle in text,
        "__builtins__": {},
    }
    return bool(eval(py, allowed))


def github_condition_shape(expr):
    return bool(re.fullmatch(r"[A-Za-z0-9_.(),' :!-]+", expr))


def workflow_guard_condition(text=None):
    job = job_block(text or workflow_text(), "cut-release")
    return next(line for line in job.splitlines() if line.strip().startswith("if:"))


def test_auto_release_workflow_guards_release_commits():
    condition = workflow_guard_condition()
    assert condition.strip() == (
        "if: ${{ !startsWith(github.event.head_commit.message, 'chore(release):') }}"
    ), condition
    allowed_messages = [
        "fix(cli): mention [skip release] in prose",
        "fix(cli): body mentions markers\n\nSee [skip release] and chore(release): v9.9.9",
        "feat(ci): add notes\n\nchore(release): v0.6.80 [skip release]",
        "chore: prepare release [skip release]",
    ]
    denied_messages = [
        "chore(release): v0.6.80 [skip release]",
        "chore(release): v0.6.80",
        "chore(release): v0.6.80\n\n[skip release]",
    ]
    for message in allowed_messages:
        assert eval_workflow_condition(condition, message) is True, message
    for message in denied_messages:
        assert eval_workflow_condition(condition, message) is False, message


def run_dispatch_step(text, base_dir, tag):
    base_dir.mkdir(parents=True, exist_ok=True)
    (base_dir / "bin").mkdir(exist_ok=True)
    stub = base_dir / "bin" / "gh"
    stub.write_text("#!/usr/bin/env bash\nset -eu\nprintf '%s\\n' \"$*\" >> \"$GH_STUB_LOG\"\n",
                    encoding="utf-8")
    stub.chmod(0o755)
    script = base_dir / "step.sh"
    script.write_text(step_run_body(text, "Dispatch release publish"), encoding="utf-8")
    log = base_dir / "gh-calls.log"
    env = step_subprocess_env(
        PATH=str(base_dir / "bin") + os.pathsep + os.environ["PATH"],
        GH_TOKEN="stub-token", GITHUB_REPOSITORY="akleizor/ccmorph",
        TAG=tag, GH_STUB_LOG=str(log))
    proc = subprocess.run(
        ["bash", "-euo", "pipefail", str(script)], cwd=str(base_dir), env=env,
        stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
        universal_newlines=True, timeout=HANG_TIMEOUT)
    return proc, log


def test_auto_release_dispatches_release_publish_with_the_cut_tag(tmp_path):
    text = workflow_text()
    step = step_block(text, "Dispatch release publish")
    assert "if: steps.cut.outputs.tag != ''" in step
    assert "TAG: ${{ steps.cut.outputs.tag }}" in step
    assert "workflow_dispatch:" in RELEASE_WORKFLOW.read_text(encoding="utf-8")
    proc, log = run_dispatch_step(text, tmp_path, "v9.9.9")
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
    assert second_output.read_text(encoding="utf-8") == "tag=%s\n" % NEXT_TAG
    clone = tmp_path / "clone"
    _git(tmp_path, "clone", "-q", str(origin), str(clone))
    third_output = tmp_path / "third-output.txt"
    third = run_cut(clone, third_output)
    assert third.returncode == 0, third.stdout
    assert _git(clone, "rev-parse", "HEAD").stdout.strip() == head
    assert _git(clone, "tag", "--list").stdout.split() == tags
    assert third_output.read_text(encoding="utf-8") == "tag=%s\n" % NEXT_TAG


def test_cut_release_rerun_dispatches_existing_tag_without_cutting_again(tmp_path):
    repo, origin = make_release_repo(tmp_path, commits=["fix: ship me (#1)"])
    event = _git(repo, "rev-parse", "HEAD").stdout.strip()
    output = tmp_path / "github-output.txt"
    first = run_cut(repo, output)
    assert first.returncode == 0, first.stdout
    assert output.read_text(encoding="utf-8") == "tag=%s\n" % NEXT_TAG
    release_head = _git(repo, "rev-parse", "HEAD").stdout.strip()
    assert release_head != event
    # A workflow rerun checks out the original event commit, fetches all tags,
    # and sees the already-pushed tag covering that event commit.
    rerun = tmp_path / "rerun"
    _git(tmp_path, "clone", "-q", str(origin), str(rerun))
    _git(rerun, "checkout", "-q", event)
    rerun_output = tmp_path / "rerun-output.txt"
    proc = run_cut(rerun, rerun_output, extra_env={"GITHUB_SHA": event})
    assert proc.returncode == 0, proc.stdout
    assert rerun_output.read_text(encoding="utf-8") == "tag=%s\n" % NEXT_TAG
    assert _git(rerun, "rev-parse", "HEAD").stdout.strip() == event
    assert _git(rerun, "tag", "--list").stdout.split() == ["v0.6.79", "v0.6.80"]
    assert _git(origin, "rev-parse", "refs/heads/main").stdout.strip() == release_head
    assert _git(origin, "rev-parse", "refs/tags/v0.6.80^{commit}").stdout.strip() == release_head
    # A rerun resolves GITHUB_SHA even when the local checkout has newer
    # untagged work, and emits the existing tag without cutting another release.
    _git(repo, "commit", "--allow-empty", "-qm", "fix: later untagged work")
    ahead = _git(repo, "rev-parse", "HEAD").stdout.strip()
    inplace_output = tmp_path / "inplace-output.txt"
    inplace = run_cut(repo, inplace_output, extra_env={"GITHUB_SHA": event})
    assert inplace.returncode == 0, inplace.stdout
    assert inplace_output.read_text(encoding="utf-8") == "tag=%s\n" % NEXT_TAG
    assert _git(repo, "rev-parse", "HEAD").stdout.strip() == ahead
    assert _git(repo, "tag", "--list").stdout.split() == ["v0.6.79", "v0.6.80"]
    assert _git(origin, "rev-parse", "refs/heads/main").stdout.strip() == release_head


def test_auto_release_rerun_step_dispatches_existing_tag_without_cut(tmp_path):
    text = workflow_text()
    repo, origin = make_release_repo(tmp_path, commits=["fix: shipped then rerun"])
    event = _git(repo, "rev-parse", "HEAD").stdout.strip()
    first_output = tmp_path / "first-output.txt"
    first = run_cut(repo, first_output)
    assert first.returncode == 0, first.stdout
    assert first_output.read_text(encoding="utf-8") == "tag=%s\n" % NEXT_TAG
    release_head = _git(repo, "rev-parse", "HEAD").stdout.strip()
    rerun = tmp_path / "rerun"
    _git(tmp_path, "clone", "-q", str(origin), str(rerun))
    _git(rerun, "checkout", "-q", event)
    rerun_output = tmp_path / "rerun-output.txt"
    rerun_proc = run_cut(rerun, rerun_output, extra_env={"GITHUB_SHA": event})
    assert rerun_proc.returncode == 0, rerun_proc.stdout
    lines = rerun_output.read_text(encoding="utf-8").splitlines()
    assert lines == ["tag=%s" % NEXT_TAG], lines
    tag = lines[0].split("=", 1)[1]
    dispatch_proc, log = run_dispatch_step(text, tmp_path / "dispatch", tag)
    assert dispatch_proc.returncode == 0, dispatch_proc.stdout
    assert log.read_text(encoding="utf-8").splitlines() == [
        "workflow run release.yml --repo akleizor/ccmorph -f tag=%s" % NEXT_TAG]
    assert _git(rerun, "rev-parse", "HEAD").stdout.strip() == event
    assert _git(rerun, "tag", "--list").stdout.split() == ["v0.6.79", "v0.6.80"]
    assert _git(origin, "rev-parse", "refs/heads/main").stdout.strip() == release_head
    assert _git(origin, "rev-parse", "refs/tags/v0.6.80^{commit}").stdout.strip() == release_head


def test_cut_release_skips_head_already_tagged_with_current_version(tmp_path):
    repo, _ = make_release_repo(
        tmp_path, commits=["fix: already tagged"], tag_current=False)
    # A newer tag on an ancestor keeps the commit range non-empty, so only the
    # existing-tag retry guard can stop a second cut.
    _git(repo, "tag", "-a", "v0.6.80", "-m", "ccmorph v0.6.80", "HEAD~1")
    _git(repo, "tag", "-a", "v0.6.79", "-m", "ccmorph v0.6.79")
    head = _git(repo, "rev-parse", "HEAD").stdout.strip()
    output = tmp_path / "github-output.txt"
    proc = run_cut(repo, output)
    assert proc.returncode == 0, proc.stdout
    assert "dispatching existing tag" in proc.stdout
    assert _git(repo, "rev-parse", "HEAD").stdout.strip() == head
    assert _git(repo, "tag", "--list").stdout.split() == ["v0.6.79", "v0.6.80"]
    assert output.read_text(encoding="utf-8") == "tag=v0.6.79\n"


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


@pytest.mark.parametrize("commit", [
    pytest.param(
        ("fix(cli): mention marker in prose",
         "Notes: use [skip release] only as a subject suffix."),
        id="fix-body-skip-marker"),
    pytest.param(
        ("feat(ci): explain release subjects",
         "The bot uses chore(release): v0.6.80 [skip release]."),
        id="feat-body-release-prefix"),
])
def test_cut_release_body_text_mentioning_markers_still_cuts(tmp_path, commit):
    message = "%s\n\n%s" % commit
    assert eval_workflow_condition(workflow_guard_condition(), message) is True, message
    repo, origin = make_release_repo(tmp_path, commits=[commit])
    head = _git(repo, "rev-parse", "HEAD").stdout.strip()
    output = tmp_path / "github-output.txt"
    proc = run_cut(repo, output)
    assert proc.returncode == 0, proc.stdout
    assert "skipping loop" not in proc.stdout, proc.stdout
    assert output.read_text(encoding="utf-8") == "tag=%s\n" % NEXT_TAG
    assert 'const Version = "0.6.80"' in (repo / "cli" / "version.go").read_text(encoding="utf-8")
    assert _git(repo, "rev-parse", "HEAD").stdout.strip() != head
    assert _git(repo, "rev-parse", "refs/tags/v0.6.80^{commit}").stdout.strip() == _git(
        repo, "rev-parse", "HEAD").stdout.strip()
    assert _git(origin, "rev-parse", "refs/tags/v0.6.80^{commit}").stdout.strip() == _git(
        origin, "rev-parse", "refs/heads/main").stdout.strip()
    _git(repo, "fetch", "-q", "origin", "--tags", "--force")
    guard = check_version(repo)
    assert guard.returncode == 0, guard.stdout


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
