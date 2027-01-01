"""Automated release cutting from merged feat:/fix: commits on main (GH-2310).

The auto-release workflow triggers only on pushes to main, guards the bot's
release-commit subject against re-triggering itself, bumps cli/version.go, adds the
matching newest CHANGELOG heading, merges that release commit through a pull
request into protected main, tags the merged release commit, pushes the tag, and
dispatches release.yml so the tag is actually published (GH-2328). A rerun whose
event commit is already covered by a pushed v* tag dispatches that existing tag
again without cutting a second release. Marker text in an ordinary feat/fix body
is prose, not a guard. These tests run the real workflow condition text and the
real cut-release script against scratch git repositories whose main refuses direct
writes, and prove the result against the repository's own `make check-version`
guard.
"""
import json
import os
import re
import shutil
import subprocess
from pathlib import Path

import pytest

from support import HANG_TIMEOUT, step_subprocess_env

ROOT = Path(__file__).resolve().parents[1]
WORKFLOW = ROOT / ".github/workflows/auto-release.yml"
RELEASE_WORKFLOW = ROOT / ".github/workflows/release.yml"
SCRIPT = ROOT / "scripts/ci/cut-release"
IDENTITY_SCRIPT = ROOT / "scripts/ci/release-identity"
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


PROTECTED_MAIN_HOOK = """#!/bin/sh
while read old new ref; do
  if [ "$ref" = "refs/heads/main" ]; then
    echo "GH006: Protected branch update failed for $ref" >&2
    echo "Changes must be made through a pull request" >&2
    exit 1
  fi
done
"""

# A stand-in for gh: release.yml dispatch is logged, pull requests are recorded
# and merged into the bare origin main through the repository API path (a
# squash commit, bypassing the pre-receive hook that rejects direct pushes).
STUB_GH = r"""#!/usr/bin/env python3
import json
import os
import subprocess
import sys
from pathlib import Path


def origin_git(*args, env=None, check=True):
    proc = subprocess.run(
        ["git", "--git-dir", os.environ["GH_STUB_ORIGIN"], *args],
        env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        universal_newlines=True)
    if check and proc.returncode != 0:
        sys.stderr.write(proc.stderr or proc.stdout)
        raise SystemExit(proc.returncode)
    return proc


def state_path():
    return Path(os.environ["GH_STUB_STATE"])


def load_state():
    path = state_path()
    if path.exists():
        return json.loads(path.read_text(encoding="utf-8"))
    return {"next_number": 1, "prs": {}}


def save_state(state):
    state_path().write_text(json.dumps(state), encoding="utf-8")


def parse_opts(args, value_flags):
    opts, positional = {}, []
    i = 0
    while i < len(args):
        arg = args[i]
        if arg in value_flags:
            opts[arg] = args[i + 1]
            i += 2
        elif arg.startswith("--") and "=" in arg:
            key, value = arg.split("=", 1)
            opts[key] = value
            i += 1
        elif arg.startswith("-"):
            opts[arg] = True
            i += 1
        else:
            positional.append(arg)
            i += 1
    return opts, positional


def find_pr(state, selector):
    if selector in state["prs"]:
        return selector, state["prs"][selector]
    matches = [(url, pr) for url, pr in state["prs"].items()
               if pr.get("head") == selector]
    if matches:
        return matches[-1]
    return None, None


def main(argv):
    log = os.environ.get("GH_STUB_LOG")
    if log:
        with open(log, "a", encoding="utf-8") as handle:
            handle.write(" ".join(argv) + "\n")
    expected_token = os.environ.get("GH_STUB_EXPECT_TOKEN")
    if expected_token is not None and os.environ.get("GH_TOKEN", "") != expected_token:
        sys.stderr.write("stub gh: invocation used a different identity than the fixture release identity\n")
        return 1
    if len(argv) >= 2 and argv[0] == "auth" and argv[1] == "git-credential":
        action = argv[2] if len(argv) > 2 else ""
        if action in ("store", "erase"):
            return 0
        if action != "get":
            sys.stderr.write("stub gh: unsupported auth git-credential action\n")
            return 64
        if "GH_STUB_GIT_CREDENTIAL_TOKEN" in os.environ:
            password = os.environ["GH_STUB_GIT_CREDENTIAL_TOKEN"]
        else:
            password = os.environ.get("GH_TOKEN", "")
        if not password:
            sys.stderr.write("stub gh: no credential available\n")
            return 1
        print("username=x-access-token")
        print("password=%s" % password)
        print("")
        return 0
    if len(argv) >= 1 and argv[0] == "api":
        opts, positional = parse_opts(argv[1:], {"--jq", "--method", "-X"})
        method = opts.get("--method", opts.get("-X", "GET"))
        if method.upper() != "GET":
            sys.stderr.write("stub gh: non-GET api invocation\n")
            return 64
        if not positional:
            sys.stderr.write("stub gh: api needs an endpoint\n")
            return 64
        endpoint = positional[0]
        if os.environ.get("GH_STUB_API_FAIL") == "1":
            sys.stderr.write("HTTP 403: Resource not accessible by integration\n")
            return 1
        repository = os.environ.get("GITHUB_REPOSITORY", "akleizor/ccmorph")
        if endpoint == "repos/%s" % repository:
            full_name = os.environ.get("GH_STUB_REPO_FULL_NAME", repository)
            push = os.environ.get("GH_STUB_REPO_PUSH", "true") == "true"
            payload = {
                "full_name": full_name,
                "permissions": {"admin": False, "maintain": False,
                                "push": push, "triage": False, "pull": True},
            }
            print(json.dumps(payload))
            return 0
        if endpoint == "repos/%s/actions/secrets" % repository:
            if "GH_STUB_SECRET_NAMES" in os.environ:
                names = [name for name in os.environ["GH_STUB_SECRET_NAMES"].split(",")
                         if name]
            else:
                names = ["AUTO_RELEASE_TOKEN"]
            if opts.get("--jq") == ".secrets[].name":
                for name in names:
                    print(name)
                return 0
            payload = {"total_count": len(names),
                       "secrets": [{"name": name} for name in names]}
            print(json.dumps(payload))
            return 0
        sys.stderr.write("stub gh: unknown api endpoint %s\n" % endpoint)
        return 1
    if len(argv) >= 2 and argv[0] == "workflow" and argv[1] == "run":
        return 0
    if len(argv) >= 2 and argv[0] == "pr" and argv[1] == "create":
        opts, _ = parse_opts(argv[2:], {"--repo", "--base", "--head", "--title", "--body"})
        state = load_state()
        for other in state["prs"].values():
            if other.get("head") == opts.get("--head") and other.get("state") == "OPEN":
                sys.stderr.write("a pull request for branch %s already exists\n" % opts.get("--head"))
                return 1
        number = state["next_number"]
        state["next_number"] = number + 1
        url = "https://github.com/%s/pull/%d" % (opts.get("--repo", "fixture/repo"), number)
        state["prs"][url] = {
            "head": opts.get("--head"),
            "title": opts.get("--title"),
            "state": "OPEN",
            "checks": "pending",
        }
        save_state(state)
        print(url)
        return 0
    if len(argv) >= 2 and argv[0] == "pr" and argv[1] == "checks":
        opts, positional = parse_opts(argv[2:], {"--repo", "--interval"})
        if not positional:
            sys.stderr.write("stub gh: pr checks needs a pull request\n")
            return 64
        if not opts.get("--required") or not opts.get("--watch"):
            sys.stderr.write("stub gh: pr checks requires --required and --watch\n")
            return 64
        url, pr = find_pr(load_state(), positional[0])
        if pr is None:
            sys.stderr.write("stub gh: unknown PR %s\n" % positional[0])
            return 1
        if pr["state"] != "OPEN":
            sys.stderr.write("stub gh: PR %s is not open\n" % url)
            return 1
        state = load_state()
        _, pr = find_pr(state, url)
        # Like gh, answer at once (never entering watch mode) until the first
        # required check has reported on the freshly opened pull request.
        pr["check_calls"] = pr.get("check_calls", 0) + 1
        if pr["check_calls"] <= int(os.environ.get("GH_STUB_UNREPORTED", "1")):
            save_state(state)
            sys.stderr.write("no required checks reported on the '%s' branch\n" % pr["head"])
            return 1
        if os.environ.get("GH_STUB_CHECKS") == "fail":
            pr["checks"] = "failed"
            save_state(state)
            print("ci-gate\tfail\trequired check failed")
            return 1
        pr["checks"] = "success"
        save_state(state)
        print("ci-gate\tpass\trequired check passed")
        return 0
    if len(argv) >= 2 and argv[0] == "pr" and argv[1] == "merge":
        opts, positional = parse_opts(
            argv[2:], {"--repo", "--subject", "--body", "--match-head-commit"})
        if not positional:
            sys.stderr.write("stub gh: pr merge needs a pull request\n")
            return 64
        state = load_state()
        url, pr = find_pr(state, positional[0])
        if pr is None:
            sys.stderr.write("stub gh: unknown PR %s\n" % positional[0])
            return 1
        if pr["state"] == "MERGED":
            return 0
        if pr["state"] != "OPEN":
            sys.stderr.write("stub gh: PR %s is %s and cannot be merged\n" % (url, pr["state"]))
            return 1
        if os.environ.get("GH_STUB_MERGE_IGNORE") == "1":
            return 0
        if pr.get("checks") != "success":
            sys.stderr.write('GraphQL: Required status check "ci-gate" is pending\n')
            return 1
        head_commit = origin_git("rev-parse", "refs/heads/%s" % pr["head"]).stdout.strip()
        main_commit = origin_git("rev-parse", "refs/heads/main").stdout.strip()
        tree = origin_git("rev-parse", "%s^{tree}" % head_commit).stdout.strip()
        subject = opts.get("--subject") or pr["title"]
        env = dict(os.environ)
        env.update({
            "GIT_AUTHOR_NAME": "github-actions[bot]",
            "GIT_AUTHOR_EMAIL": "41898282+github-actions[bot]@users.noreply.github.com",
            "GIT_COMMITTER_NAME": "GitHub",
            "GIT_COMMITTER_EMAIL": "noreply@github.com",
        })
        merged = origin_git(
            "commit-tree", tree, "-p", main_commit, "-m", subject, env=env).stdout.strip()
        proc = origin_git(
            "update-ref", "refs/heads/main", merged, main_commit, check=False)
        if proc.returncode != 0:
            sys.stderr.write(proc.stderr or proc.stdout)
            return proc.returncode
        pr["state"] = "MERGED"
        pr["merge_commit"] = merged
        save_state(state)
        print("Merged pull request %s" % url)
        return 0
    if len(argv) >= 2 and argv[0] == "pr" and argv[1] == "view":
        opts, positional = parse_opts(argv[2:], {"--repo", "--json", "--jq"})
        if not positional:
            sys.stderr.write("stub gh: pr view needs a pull request\n")
            return 64
        selector = positional[0]
        url, pr = find_pr(load_state(), selector)
        if pr is None:
            if selector.startswith("https://"):
                sys.stderr.write("stub gh: unknown PR %s\n" % selector)
            else:
                sys.stderr.write('no pull requests found for branch "%s"\n' % selector)
            return 1
        if opts.get("--jq") == ".mergeCommit.oid":
            oid = pr.get("merge_commit") if pr["state"] == "MERGED" else None
            if not oid:
                return 1
            print(oid)
            return 0
        fields = [field for field in (opts.get("--json") or "url,state,mergeCommit").split(",")
                  if field]
        payload = {}
        for field in fields:
            if field == "url":
                payload["url"] = url
            elif field == "state":
                payload["state"] = pr["state"]
            elif field == "mergeCommit":
                oid = pr.get("merge_commit") if pr["state"] == "MERGED" else None
                payload["mergeCommit"] = {"oid": oid} if oid else None
            else:
                sys.stderr.write("stub gh: unsupported --json field %s\n" % field)
                return 64
        print(json.dumps(payload))
        return 0
    sys.stderr.write("stub gh: unexpected invocation: %s\n" % " ".join(argv))
    return 64


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
"""


def install_gh_stub(root):
    bindir = root / "bin"
    bindir.mkdir(exist_ok=True)
    stub = bindir / "gh"
    stub.write_text(STUB_GH, encoding="utf-8")
    stub.chmod(0o755)


GIT_WRAPPER = r"""#!/usr/bin/env python3
import hmac
import os
import subprocess
import sys

real = os.environ["GIT_FIXTURE_REAL"]
args = sys.argv[1:]
if "push" in args:
    fill = subprocess.run(
        [real, "credential", "fill"],
        input="protocol=https\nhost=github.com\n\n",
        stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        universal_newlines=True)
    credential = ""
    for line in fill.stdout.splitlines():
        if line.startswith("password="):
            credential = line[len("password="):]
            break
    expected = os.environ.get("GIT_FIXTURE_EXPECT_TOKEN", "")
    ok = fill.returncode == 0 and hmac.compare_digest(
        credential.encode("utf-8"), expected.encode("utf-8"))
    log = os.environ.get("GIT_FIXTURE_LOG")
    if log:
        with open(log, "a", encoding="utf-8") as handle:
            handle.write("push %s identity=%s\n" % (
                " ".join(args), "ok" if ok else "mismatch"))
    if not ok:
        sys.stderr.write(
            "fixture git wrapper: push credential did not match the release identity\n")
        sys.exit(1)
os.execv(real, [real] + args)
"""


def install_git_wrapper(root, real_git):
    bindir = root / "bin"
    bindir.mkdir(exist_ok=True)
    wrapper = bindir / "git"
    wrapper.write_text(GIT_WRAPPER, encoding="utf-8")
    wrapper.chmod(0o755)
    return real_git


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
    hook = origin / "hooks" / "pre-receive"
    hook.write_text(PROTECTED_MAIN_HOOK, encoding="utf-8")
    hook.chmod(0o755)
    install_gh_stub(tmp_path)
    return repo, origin


def fixture_env(repo, **extra):
    origin_url = _git(repo, "remote", "get-url", "origin").stdout.strip()
    root = Path(origin_url).parent
    env = _env(
        RELEASE_DATE=RELEASE_DATE,
        GITHUB_REPOSITORY="akleizor/ccmorph",
        GH_TOKEN="stub-token",
        GH_STUB_ORIGIN=origin_url,
        GH_STUB_STATE=str(root / "gh-state.json"),
        GH_STUB_LOG=str(root / "gh-calls.log"),
        CUT_RELEASE_CHECKS_REPORT_WAIT="30",
        CUT_RELEASE_CHECKS_REPORT_INTERVAL="0.01",
    )
    env["PATH"] = str(root / "bin") + os.pathsep + env.get("PATH", "")
    env.update(extra)
    return env


def run_cut(repo, output_file=None, extra_env=None):
    extra = {}
    if output_file is not None:
        extra["GITHUB_OUTPUT"] = str(output_file)
    if extra_env:
        extra.update(extra_env)
    env = fixture_env(repo, **extra)
    return subprocess.run(
        [str(SCRIPT)], cwd=str(repo), env=env, check=False,
        stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
        universal_newlines=True, timeout=HANG_TIMEOUT)


def copy_script(repo, source, name):
    dest = repo / "scripts" / "ci" / name
    dest.parent.mkdir(parents=True, exist_ok=True)
    dest.write_text(source.read_text(encoding="utf-8"), encoding="utf-8")
    dest.chmod(0o755)


def step_script(name):
    return {
        "Initialize release identity": (IDENTITY_SCRIPT, "release-identity"),
        "Cut release commit and tag": (SCRIPT, "cut-release"),
    }.get(name)


def run_workflow_step(repo, name, output_file=None, extra_env=None, text=None,
                      install=True):
    if install:
        script = step_script(name)
        if script is not None:
            copy_script(repo, *script)
    body = step_run_body(text or workflow_text(), name)
    extra = {}
    if output_file is not None:
        extra["GITHUB_OUTPUT"] = str(output_file)
    if extra_env:
        extra.update(extra_env)
    env = fixture_env(repo, **extra)
    return subprocess.run(
        ["bash", "-euo", "pipefail", "-c", body], cwd=str(repo), env=env,
        check=False, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
        universal_newlines=True, timeout=HANG_TIMEOUT)


def run_workflow_cut_step(repo, output_file=None, extra_env=None, text=None):
    return run_workflow_step(
        repo, "Cut release commit and tag", output_file=output_file,
        extra_env=extra_env, text=text)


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
    run = next(i for i, line in enumerate(lines) if line.strip().startswith("run:"))
    head = lines[run].strip()[len("run:"):].strip()
    if head and head != "|":
        return head + "\n"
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
    timeout = re.search(r"(?m)^    timeout-minutes:\s*(\d+)", job)
    assert timeout and int(timeout.group(1)) >= 45, job
    assert "contents: write" in job and "actions: write" in job
    assert "pull-requests: write" not in job
    assert "fetch-depth: 0" in job
    assert "scripts/ci/cut-release" in job
    cut_step = step_block(text, "Cut release commit and tag")
    assert "GH_TOKEN: ${{ secrets.AUTO_RELEASE_TOKEN }}" in cut_step, cut_step
    assert "github.token" not in cut_step, cut_step
    dispatch_step = step_block(text, "Dispatch release publish")
    assert "GH_TOKEN: ${{ github.token }}" in dispatch_step


def job_step_names(text):
    job = job_block(text, "cut-release")
    return re.findall(r"(?m)^\s+- name:\s*(.+?)\s*$", job)


def job_step_blocks(text):
    lines = job_block(text, "cut-release").splitlines()
    starts = [i for i, line in enumerate(lines) if re.match(r"^      - ", line)]
    assert starts, "cut-release job has no steps"
    return [
        "\n".join(lines[start:end])
        for start, end in zip(starts, starts[1:] + [len(lines)])
    ]


def step_block_name(block):
    match = re.search(r"(?m)^      - name:\s*(.+?)\s*$", block)
    return match.group(1) if match else None


def step_block_id(block):
    match = re.search(r"(?m)^\s+id:\s*(\S+)\s*$", block)
    return match.group(1) if match else None


def step_condition(block):
    match = re.search(r"(?m)^\s+if\s*:\s*(.+?)\s*$", block)
    return match.group(1) if match else None


def step_continue_on_error(block):
    match = re.search(r"(?m)^\s+continue-on-error\s*:\s*(.*?)\s*$", block)
    if not match:
        return False
    value = match.group(1).lower()
    assert value in ("true", "false"), (
        "unsupported continue-on-error value in workflow step: %s" % block)
    return value == "true"


def step_condition_passes(condition, step_outputs):
    expr = condition.strip()
    if expr.startswith("${{") and expr.endswith("}}"):
        expr = expr[3:-2].strip()
    match = re.fullmatch(
        r"steps\.([A-Za-z0-9_-]+)\.outputs\.([A-Za-z0-9_-]+)\s*!=\s*''",
        expr)
    assert match, "unsupported workflow step condition: %s" % condition
    return bool(step_outputs.get(match.group(1), {}).get(match.group(2), ""))


def github_output_values(path):
    output_path = Path(path)
    if not output_path.exists():
        return {}
    values = {}
    for line in output_path.read_text(encoding="utf-8").splitlines():
        if "=" in line:
            key, value = line.split("=", 1)
            values[key] = value
    return values


def replay_cut_release_job(repo, text, extra_env=None, output_dir=None):
    """Run the job's named steps with GitHub failure and condition semantics."""
    output_dir = Path(output_dir or (Path(repo).parent / "replay-output"))
    output_dir.mkdir(parents=True, exist_ok=True)
    step_outputs = {}
    results = []
    for block in job_step_blocks(text):
        name = step_block_name(block)
        if name is None:
            assert "uses: actions/checkout@" in block, block
            continue
        condition = step_condition(block)
        if condition is not None and not step_condition_passes(
                condition, step_outputs):
            continue
        output_file = output_dir / ("%d.out" % len(results))
        proc = run_workflow_step(
            repo, name, output_file=output_file, extra_env=extra_env,
            text=text, install=False)
        results.append((name, proc))
        step_id = step_block_id(block)
        if step_id:
            step_outputs[step_id] = github_output_values(output_file)
        if proc.returncode != 0 and not step_continue_on_error(block):
            break
    return results


def test_auto_release_workflow_preflight_precedes_cutter_without_default_token():
    text = workflow_text()
    names = job_step_names(text)
    assert "Initialize release identity" in names, names
    assert "Cut release commit and tag" in names, names
    assert names.index("Initialize release identity") < names.index(
        "Cut release commit and tag"), names
    job = job_block(text, "cut-release")
    checkout = job.split("- uses: actions/checkout", 1)[1].split("- name:", 1)[0]
    assert "fetch-depth: 0" in checkout, checkout
    assert "persist-credentials: false" in checkout, checkout
    assert not re.search(r"(?m)^\s*continue-on-error\s*:", job), job
    preflight = step_block(text, "Initialize release identity")
    assert "GH_TOKEN: ${{ secrets.AUTO_RELEASE_TOKEN }}" in preflight, preflight
    assert "github.token" not in preflight, preflight
    assert "scripts/ci/release-identity" in preflight, preflight
    assert not re.search(r"(?m)^\s*if\s*:", preflight), preflight
    assert step_run_body(text, "Initialize release identity").strip() == (
        "scripts/ci/release-identity"), preflight
    cut_step = step_block(text, "Cut release commit and tag")
    assert "GH_TOKEN: ${{ secrets.AUTO_RELEASE_TOKEN }}" in cut_step, cut_step
    assert "github.token" not in cut_step, cut_step
    assert not re.search(r"(?m)^\s*if\s*:", cut_step), cut_step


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
    tagged = _git(repo, "rev-parse", "refs/tags/v0.6.80^{commit}").stdout.strip()
    main = _git(origin, "rev-parse", "refs/heads/main").stdout.strip()
    assert tagged == main
    assert tagged != head
    assert _git(origin, "rev-parse", "refs/tags/v0.6.80^{commit}").stdout.strip() == tagged
    assert _git(repo, "rev-parse", "refs/remotes/origin/main").stdout.strip() == main
    assert 'const Version = "0.6.80"' in _git(
        repo, "show", "%s:cli/version.go" % tagged).stdout
    merged_changelog = _git(repo, "show", "%s:CHANGELOG.md" % tagged).stdout
    merged_headings = [line for line in merged_changelog.splitlines()
                       if line.startswith("## ")]
    assert merged_headings[:2] == [
        "## Unreleased",
        "## v0.6.80 \u2014 %s" % RELEASE_DATE,
    ], merged_headings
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
    released = _git(origin, "rev-parse", "refs/heads/main").stdout.strip()
    assert released != head
    clone = tmp_path / "clone"
    _git(tmp_path, "clone", "-q", str(origin), str(clone))
    third_output = tmp_path / "third-output.txt"
    third = run_cut(clone, third_output)
    assert third.returncode == 0, third.stdout
    assert _git(clone, "rev-parse", "HEAD").stdout.strip() == released
    assert _git(clone, "tag", "--list").stdout.split() == tags
    assert third_output.read_text(encoding="utf-8") == "tag=%s\n" % NEXT_TAG


def test_cut_release_rerun_dispatches_existing_tag_without_cutting_again(tmp_path):
    repo, origin = make_release_repo(tmp_path, commits=["fix: ship me (#1)"])
    event = _git(repo, "rev-parse", "HEAD").stdout.strip()
    output = tmp_path / "github-output.txt"
    first = run_cut(repo, output)
    assert first.returncode == 0, first.stdout
    assert output.read_text(encoding="utf-8") == "tag=%s\n" % NEXT_TAG
    release_head = _git(origin, "rev-parse", "refs/heads/main").stdout.strip()
    assert release_head != event
    assert _git(origin, "rev-parse", "refs/tags/v0.6.80^{commit}").stdout.strip() == release_head
    assert _git(repo, "rev-parse", "HEAD").stdout.strip() != release_head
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
    release_head = _git(origin, "rev-parse", "refs/heads/main").stdout.strip()
    assert _git(origin, "rev-parse", "refs/tags/v0.6.80^{commit}").stdout.strip() == release_head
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
    released = _git(origin, "rev-parse", "refs/heads/main").stdout.strip()
    assert _git(repo, "rev-parse", "refs/tags/v0.6.80^{commit}").stdout.strip() == released
    assert _git(repo, "rev-parse", "HEAD").stdout.strip() != released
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

def test_protected_main_release_integration_dispatches_once_via_pr_merge(tmp_path):
    text = workflow_text()
    repo, origin = make_release_repo(
        tmp_path, commits=["fix(cli): ship through protected main (#2328)"])
    event = _git(repo, "rev-parse", "HEAD").stdout.strip()

    # The fixture itself rejects direct writes to main; only the simulated PR
    # merge path may advance it. Tags are pushed normally through git.
    probe = tmp_path / "probe"
    _git(tmp_path, "clone", "-q", str(origin), str(probe))
    (probe / "probe.txt").write_text("direct write\n", encoding="utf-8")
    _git(probe, "add", "probe.txt")
    _git(probe, "commit", "-qm", "probe: bypass protection")
    direct = _git(probe, "push", "origin", "HEAD:refs/heads/main", check=False)
    assert direct.returncode != 0
    assert "GH006" in direct.stderr and "pull request" in direct.stderr
    assert _git(origin, "rev-parse", "refs/heads/main").stdout.strip() == event

    output = tmp_path / "github-output.txt"
    cut = run_workflow_cut_step(
        repo, output, extra_env={"GITHUB_SHA": event}, text=text)
    assert cut.returncode == 0, cut.stdout
    lines = output.read_text(encoding="utf-8").splitlines()
    assert lines == ["tag=%s" % NEXT_TAG], lines
    tag = lines[0].split("=", 1)[1]

    dispatch_proc, log = run_dispatch_step(text, tmp_path / "dispatch", tag)
    assert dispatch_proc.returncode == 0, dispatch_proc.stdout
    assert log.read_text(encoding="utf-8").splitlines() == [
        "workflow run release.yml --repo akleizor/ccmorph -f tag=%s" % NEXT_TAG]

    calls = (tmp_path / "gh-calls.log").read_text(encoding="utf-8").splitlines()
    creates = [i for i, line in enumerate(calls) if line.startswith("pr create ")]
    checks = [i for i, line in enumerate(calls) if line.startswith("pr checks ")]
    merges = [i for i, line in enumerate(calls) if line.startswith("pr merge ")]
    assert len(creates) == 1 and len(merges) == 1, calls
    # The first check query lands before any required check has reported; the
    # cut retries it and merges only after the second query passes.
    assert len(checks) == 2, calls
    assert creates[0] < checks[0] < checks[1] < merges[0], calls
    assert "--required" in calls[checks[0]] and "--watch" in calls[checks[0]], calls
    assert any(
        i > merges[0] and line.startswith("pr view ") and "state,mergeCommit" in line
        for i, line in enumerate(calls)), calls
    state_data = json.loads((tmp_path / "gh-state.json").read_text(encoding="utf-8"))
    pr_states = list(state_data["prs"].values())
    assert len(pr_states) == 1 and pr_states[0]["checks"] == "success", pr_states
    assert pr_states[0]["state"] == "MERGED", pr_states

    main = _git(origin, "rev-parse", "refs/heads/main").stdout.strip()
    tagged = _git(origin, "rev-parse", "refs/tags/v0.6.80^{commit}").stdout.strip()
    assert tagged == main
    assert tagged != event
    assert _git(repo, "rev-parse", "HEAD").stdout.strip() != tagged
    assert 'const Version = "0.6.80"' in _git(
        repo, "show", "%s:cli/version.go" % tagged).stdout
    merged_changelog = _git(repo, "show", "%s:CHANGELOG.md" % tagged).stdout
    headings = [line for line in merged_changelog.splitlines()
                if line.startswith("## ")]
    assert headings[:2] == [
        "## Unreleased",
        "## v0.6.80 \u2014 %s" % RELEASE_DATE,
    ], headings

    clone = tmp_path / "released"
    _git(tmp_path, "clone", "-q", str(origin), str(clone))
    guard = check_version(clone)
    assert guard.returncode == 0, guard.stdout
    assert "source, changelog and tag agree" in guard.stdout


def test_cut_release_requires_nonempty_auto_release_token(tmp_path):
    repo, origin = make_release_repo(
        tmp_path, commits=["fix(cli): require unattended PR identity (#2328)"])
    event = _git(repo, "rev-parse", "HEAD").stdout.strip()
    output = tmp_path / "github-output.txt"
    proc = run_cut(repo, output, extra_env={"GH_TOKEN": ""})
    assert proc.returncode != 0, proc.stdout
    assert "AUTO_RELEASE_TOKEN" in proc.stdout, proc.stdout
    assert not (tmp_path / "gh-calls.log").exists()
    assert _git(origin, "rev-parse", "refs/heads/main").stdout.strip() == event
    assert _git(origin, "tag", "--list").stdout.split() == ["v0.6.79"]
    assert not output.exists()


def install_cutter_sentinel(repo, marker):
    dest = repo / "scripts" / "ci" / "cut-release"
    dest.parent.mkdir(parents=True, exist_ok=True)
    dest.write_text(
        "#!/usr/bin/env python3\n"
        "from pathlib import Path\n"
        "Path(%r).write_text('ran')\n" % str(marker),
        encoding="utf-8")
    dest.chmod(0o755)


@pytest.mark.parametrize("configured", ["", "   "], ids=["empty", "whitespace"])
def test_auto_release_preflight_requires_configured_identity_before_cutter(
        tmp_path, configured):
    text = workflow_text()
    repo, origin = make_release_repo(
        tmp_path, commits=["fix(cli): preflight empty release identity (#2349)"])
    event = _git(repo, "rev-parse", "HEAD").stdout.strip()
    copy_script(repo, IDENTITY_SCRIPT, "release-identity")
    marker = tmp_path / "cutter-invoked"
    install_cutter_sentinel(repo, marker)
    output_dir = tmp_path / "replay-output"
    results = replay_cut_release_job(
        repo, text, output_dir=output_dir,
        extra_env={"GH_TOKEN": configured,
                   "GITHUB_TOKEN": "checkout-default-token"})
    names = [name for name, _ in results]
    assert names == ["Initialize release identity"], names
    proc = results[0][1]
    assert proc.returncode != 0, proc.stdout
    assert "AUTO_RELEASE_TOKEN" in proc.stdout, proc.stdout
    assert "not configured" in proc.stdout, proc.stdout
    assert ".github/CONTRIBUTING.md" in proc.stdout, proc.stdout
    assert "checkout-default-token" not in proc.stdout, proc.stdout
    assert "Traceback" not in proc.stdout, proc.stdout
    assert not marker.exists()
    assert not (tmp_path / "gh-calls.log").exists()
    assert not list(output_dir.glob("*.out")), list(output_dir.glob("*.out"))
    assert _git(origin, "rev-parse", "refs/heads/main").stdout.strip() == event
    assert _git(origin, "tag", "--list").stdout.split() == ["v0.6.79"]
    assert _git(repo, "rev-parse", "HEAD").stdout.strip() == event


def test_auto_release_preflight_rejects_git_gh_identity_mismatch(tmp_path):
    text = workflow_text()
    repo, origin = make_release_repo(
        tmp_path, commits=["fix(cli): preflight mismatched release identity (#2349)"])
    event = _git(repo, "rev-parse", "HEAD").stdout.strip()
    copy_script(repo, IDENTITY_SCRIPT, "release-identity")
    marker = tmp_path / "cutter-invoked"
    install_cutter_sentinel(repo, marker)
    token = "ghp_fixture_approved_release_2349"
    other = "ghp_different_git_identity_2349"
    results = replay_cut_release_job(
        repo, text, output_dir=tmp_path / "replay-output",
        extra_env={"GH_TOKEN": token, "GH_STUB_GIT_CREDENTIAL_TOKEN": other})
    names = [name for name, _ in results]
    assert names == ["Initialize release identity"], names
    proc = results[0][1]
    assert proc.returncode != 0, proc.stdout
    assert "AUTO_RELEASE_TOKEN" in proc.stdout, proc.stdout
    assert "does not match" in proc.stdout, proc.stdout
    assert token not in proc.stdout, proc.stdout
    assert other not in proc.stdout, proc.stdout
    assert not marker.exists()
    calls = (tmp_path / "gh-calls.log").read_text(encoding="utf-8").splitlines()
    assert not any(
        line.startswith(("pr ", "workflow ")) for line in calls), calls
    assert _git(origin, "rev-parse", "refs/heads/main").stdout.strip() == event
    assert _git(origin, "tag", "--list").stdout.split() == ["v0.6.79"]


@pytest.mark.parametrize("extra, needle", [
    pytest.param({"GH_STUB_API_FAIL": "1"}, "cannot read repository", id="api-error"),
    pytest.param({"GH_STUB_REPO_FULL_NAME": "someone/else"},
                 "resolved repository", id="wrong-repository"),
    pytest.param({"GH_STUB_REPO_PUSH": "false"}, "push", id="no-push"),
])
def test_auto_release_preflight_rejects_unusable_gh_identity(tmp_path, extra, needle):
    text = workflow_text()
    repo, origin = make_release_repo(
        tmp_path, commits=["fix(cli): preflight unusable release identity (#2349)"])
    event = _git(repo, "rev-parse", "HEAD").stdout.strip()
    copy_script(repo, IDENTITY_SCRIPT, "release-identity")
    marker = tmp_path / "cutter-invoked"
    install_cutter_sentinel(repo, marker)
    token = "ghp_fixture_unusable_release_2349"
    env = {"GH_TOKEN": token}
    env.update(extra)
    results = replay_cut_release_job(
        repo, text, output_dir=tmp_path / "replay-output", extra_env=env)
    names = [name for name, _ in results]
    assert names == ["Initialize release identity"], names
    proc = results[0][1]
    assert proc.returncode != 0, proc.stdout
    assert "AUTO_RELEASE_TOKEN" in proc.stdout, proc.stdout
    assert needle in proc.stdout, proc.stdout
    assert token not in proc.stdout, proc.stdout
    assert not marker.exists()
    assert _git(origin, "rev-parse", "refs/heads/main").stdout.strip() == event


def test_auto_release_initialized_identity_reaches_protected_main_git_and_gh_without_disclosure(tmp_path):
    text = workflow_text()
    repo, origin = make_release_repo(
        tmp_path, commits=["fix(cli): initialized identity through protected main (#2349)"])
    event = _git(repo, "rev-parse", "HEAD").stdout.strip()
    probe = tmp_path / "probe"
    _git(tmp_path, "clone", "-q", str(origin), str(probe))
    (probe / "probe.txt").write_text("direct write\n", encoding="utf-8")
    _git(probe, "add", "probe.txt")
    _git(probe, "commit", "-qm", "probe: bypass protection")
    direct = _git(probe, "push", "origin", "HEAD:refs/heads/main", check=False)
    assert direct.returncode != 0
    assert "GH006" in direct.stderr, direct.stderr

    token = "ghp_fixture_release_identity_2349"
    checkout_token = "ghs_checkout_default_must_not_be_used_2349"
    real_git = shutil.which("git")
    assert real_git
    install_git_wrapper(tmp_path, real_git)
    default_helper = tmp_path / "default-git-credential"
    default_helper.write_text(
        "#!/bin/sh\nprintf 'username=x-access-token\\npassword=%s\\n\\n' '%s'\n"
        % (checkout_token, checkout_token), encoding="utf-8")
    default_helper.chmod(0o755)
    _git(repo, "config", "--local", "http.https://github.com/.extraheader",
         "AUTHORIZATION: basic Z2hzX2NoZWNrb3V0")
    _git(repo, "config", "--local", "credential.helper", str(default_helper))
    git_log = tmp_path / "git-stub.log"
    extra = {
        "GH_TOKEN": token,
        "GITHUB_TOKEN": checkout_token,
        "GH_STUB_EXPECT_TOKEN": token,
        "GH_STUB_UNREPORTED": "1",
        "GIT_FIXTURE_REAL": real_git,
        "GIT_FIXTURE_EXPECT_TOKEN": token,
        "GIT_FIXTURE_LOG": str(git_log),
    }
    preflight = run_workflow_step(
        repo, "Initialize release identity", extra_env=extra, text=text)
    assert preflight.returncode == 0, preflight.stdout
    assert "initialized" in preflight.stdout, preflight.stdout
    assert token not in preflight.stdout, preflight.stdout
    assert checkout_token not in preflight.stdout, preflight.stdout
    local_config = _git(repo, "config", "--local", "--list").stdout
    assert token not in local_config, local_config
    assert checkout_token not in local_config, local_config
    assert "http.https://github.com/.extraheader" not in local_config, local_config
    assert "credential.helper=" not in local_config, local_config
    helpers = _git(
        repo, "config", "--local", "--get-all",
        "credential.https://github.com.helper").stdout.splitlines()
    assert any("gh auth git-credential" in line for line in helpers), helpers
    preflight_calls = (tmp_path / "gh-calls.log").read_text(encoding="utf-8").splitlines()
    assert any(line.startswith("api repos/akleizor/ccmorph") for line in preflight_calls), preflight_calls
    assert any(line.startswith("auth git-credential get") for line in preflight_calls), preflight_calls

    output = tmp_path / "github-output.txt"
    cut = run_workflow_step(
        repo, "Cut release commit and tag", output_file=output,
        extra_env=extra, text=text)
    assert cut.returncode == 0, cut.stdout
    assert output.read_text(encoding="utf-8") == "tag=%s\n" % NEXT_TAG
    pushes = [line for line in git_log.read_text(encoding="utf-8").splitlines()
              if line.startswith("push ")]
    branch_pushes = [line for line in pushes
                     if "refs/heads/auto-release/v0.6.80" in line]
    tag_pushes = [line for line in pushes if "refs/tags/v0.6.80" in line]
    assert branch_pushes and all(
        line.endswith("identity=ok") for line in branch_pushes), pushes
    assert tag_pushes and all(
        line.endswith("identity=ok") for line in tag_pushes), pushes
    calls = (tmp_path / "gh-calls.log").read_text(encoding="utf-8").splitlines()
    api_repo = [i for i, line in enumerate(calls)
                if line.startswith("api repos/akleizor/ccmorph")]
    creates = [i for i, line in enumerate(calls) if line.startswith("pr create ")]
    checks = [i for i, line in enumerate(calls) if line.startswith("pr checks ")]
    merges = [i for i, line in enumerate(calls) if line.startswith("pr merge ")]
    assert api_repo and creates and checks and merges, calls
    assert api_repo[0] < creates[0] < checks[0] < merges[0], calls
    assert all("--required" in calls[i] and "--watch" in calls[i]
                       for i in checks), calls
    state_data = json.loads((tmp_path / "gh-state.json").read_text(encoding="utf-8"))
    pr_states = list(state_data["prs"].values())
    assert len(pr_states) == 1 and pr_states[0]["state"] == "MERGED", pr_states
    main = _git(origin, "rev-parse", "refs/heads/main").stdout.strip()
    tagged = _git(origin, "rev-parse", "refs/tags/v0.6.80^{commit}").stdout.strip()
    assert tagged == main and tagged != event
    artifacts = {
        "preflight": preflight.stdout,
        "cut": cut.stdout,
        "gh-calls": (tmp_path / "gh-calls.log").read_text(encoding="utf-8"),
        "git-wrapper": git_log.read_text(encoding="utf-8"),
        "local-config": local_config,
        "gh-state": (tmp_path / "gh-state.json").read_text(encoding="utf-8"),
        "github-output": output.read_text(encoding="utf-8"),
    }
    for name, content in artifacts.items():
        assert token not in content, name
        assert checkout_token not in content, name


def test_release_identity_repository_prerequisite_check_is_non_mutating(tmp_path):
    install_gh_stub(tmp_path)
    log = tmp_path / "gh-calls.log"
    env = _env(
        PATH=str(tmp_path / "bin") + os.pathsep + os.environ["PATH"],
        GH_STUB_LOG=str(log),
        GH_STUB_STATE=str(tmp_path / "gh-state.json"),
        GITHUB_REPOSITORY="akleizor/ccmorph",
    )
    env.pop("GH_TOKEN", None)
    env.pop("GITHUB_TOKEN", None)

    def check(**extra):
        if log.exists():
            log.unlink()
        run_env = dict(env)
        run_env.update(extra)
        proc = subprocess.run(
            [str(IDENTITY_SCRIPT), "--check-repository",
             "--repo", "akleizor/ccmorph"],
            cwd=str(tmp_path), env=run_env, check=False,
            stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
            universal_newlines=True, timeout=HANG_TIMEOUT)
        calls = log.read_text(encoding="utf-8").splitlines() if log.exists() else []
        return proc, calls

    present, calls = check(GH_STUB_SECRET_NAMES="OTHER_SECRET,AUTO_RELEASE_TOKEN")
    assert present.returncode == 0, present.stdout
    assert "AUTO_RELEASE_TOKEN" in present.stdout, present.stdout
    assert "configured" in present.stdout, present.stdout
    assert calls == [
        "api --paginate repos/akleizor/ccmorph/actions/secrets --jq .secrets[].name"
    ], calls

    missing, calls = check(GH_STUB_SECRET_NAMES="OTHER_SECRET")
    assert missing.returncode != 0, missing.stdout
    assert "AUTO_RELEASE_TOKEN" in missing.stdout, missing.stdout
    assert "not configured" in missing.stdout, missing.stdout
    assert ".github/CONTRIBUTING.md" in missing.stdout, missing.stdout
    assert calls == [
        "api --paginate repos/akleizor/ccmorph/actions/secrets --jq .secrets[].name"
    ], calls

    failed, calls = check(GH_STUB_API_FAIL="1")
    assert failed.returncode != 0, failed.stdout
    assert "AUTO_RELEASE_TOKEN" in failed.stdout, failed.stdout
    assert "403" in failed.stdout, failed.stdout
    assert calls == [
        "api --paginate repos/akleizor/ccmorph/actions/secrets --jq .secrets[].name"
    ], calls


def test_fixture_rejects_release_merge_while_required_checks_pending(tmp_path):
    repo, origin = make_release_repo(
        tmp_path, commits=["fix(cli): pending required checks (#2328)"])
    branch = "auto-release/v0.6.80"
    title = "chore(release): v0.6.80 [skip release]"
    _git(repo, "checkout", "-qb", branch)
    (repo / "cli" / "version.go").write_text(_version_go("0.6.80"), encoding="utf-8")
    _git(repo, "commit", "-qam", title)
    _git(repo, "push", "-q", "origin", "refs/heads/%s" % branch)
    main_before = _git(origin, "rev-parse", "refs/heads/main").stdout.strip()
    env = fixture_env(repo)

    def gh(*args):
        return subprocess.run(
            ["gh", *args], cwd=str(repo), env=env,
            stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            universal_newlines=True, timeout=HANG_TIMEOUT)

    created = gh(
        "pr", "create", "--repo", "akleizor/ccmorph", "--base", "main",
        "--head", branch, "--title", title, "--body", "Automated release v0.6.80")
    assert created.returncode == 0, created.stderr
    url = created.stdout.strip().splitlines()[-1]
    pending = gh("pr", "view", url, "--repo", "akleizor/ccmorph",
                 "--json", "state,mergeCommit")
    assert json.loads(pending.stdout) == {
        "state": "OPEN", "mergeCommit": None}, pending.stdout
    blocked = gh("pr", "merge", url, "--repo", "akleizor/ccmorph",
                 "--squash", "--subject", title)
    assert blocked.returncode != 0
    assert "pending" in (blocked.stderr + blocked.stdout).lower(), blocked.stderr
    assert _git(origin, "rev-parse", "refs/heads/main").stdout.strip() == main_before
    unreported = gh("pr", "checks", url, "--repo", "akleizor/ccmorph",
                    "--required", "--watch", "--fail-fast")
    assert unreported.returncode != 0
    assert "no required checks reported" in unreported.stderr, unreported.stderr
    blocked = gh("pr", "merge", url, "--repo", "akleizor/ccmorph",
                 "--squash", "--subject", title)
    assert blocked.returncode != 0
    checked = gh("pr", "checks", url, "--repo", "akleizor/ccmorph",
                 "--required", "--watch", "--fail-fast")
    assert checked.returncode == 0, checked.stdout + checked.stderr
    assert "ci-gate" in checked.stdout
    merged = gh("pr", "merge", url, "--repo", "akleizor/ccmorph",
                "--squash", "--subject", title)
    assert merged.returncode == 0, merged.stdout + merged.stderr
    main_after = _git(origin, "rev-parse", "refs/heads/main").stdout.strip()
    assert main_after != main_before
    done = gh("pr", "view", url, "--repo", "akleizor/ccmorph",
              "--json", "state,mergeCommit")
    assert json.loads(done.stdout) == {
        "state": "MERGED", "mergeCommit": {"oid": main_after}}, done.stdout


def test_protected_main_release_resumes_open_pr_after_checks_pass(tmp_path):
    text = workflow_text()
    repo, origin = make_release_repo(
        tmp_path, commits=["fix(cli): resume release after checks (#2328)"])
    event = _git(repo, "rev-parse", "HEAD").stdout.strip()
    first_output = tmp_path / "first-output.txt"
    first = run_workflow_cut_step(
        repo, first_output, extra_env={"GITHUB_SHA": event, "GH_STUB_CHECKS": "fail"},
        text=text)
    assert first.returncode != 0, first.stdout
    assert "ci-gate" in first.stdout, first.stdout
    assert _git(origin, "rev-parse", "refs/heads/main").stdout.strip() == event
    assert _git(origin, "tag", "--list").stdout.split() == ["v0.6.79"]
    assert not first_output.exists()
    calls_first = (tmp_path / "gh-calls.log").read_text(encoding="utf-8").splitlines()
    assert sum(line.startswith("pr create ") for line in calls_first) == 1, calls_first
    assert any(line.startswith("pr checks ") for line in calls_first), calls_first
    assert not any(line.startswith("pr merge ") for line in calls_first), calls_first

    resume = tmp_path / "resume"
    _git(tmp_path, "clone", "-q", str(origin), str(resume))
    _git(resume, "checkout", "-q", event)
    second_output = tmp_path / "second-output.txt"
    second = run_workflow_cut_step(
        resume, second_output, extra_env={"GITHUB_SHA": event}, text=text)
    assert second.returncode == 0, second.stdout
    assert second_output.read_text(encoding="utf-8") == "tag=%s\n" % NEXT_TAG
    calls = (tmp_path / "gh-calls.log").read_text(encoding="utf-8").splitlines()
    assert sum(line.startswith("pr create ") for line in calls) == 1, calls
    second_calls = calls[len(calls_first):]
    lookups = [i for i, line in enumerate(second_calls)
               if line.startswith("pr view auto-release/v0.6.80 ")]
    checks = [i for i, line in enumerate(second_calls) if line.startswith("pr checks ")]
    merges = [i for i, line in enumerate(second_calls) if line.startswith("pr merge ")]
    assert lookups and checks and merges, second_calls
    assert lookups[0] < checks[0] < merges[0], second_calls
    assert "--required" in second_calls[checks[0]] and "--watch" in second_calls[checks[0]], second_calls
    main = _git(origin, "rev-parse", "refs/heads/main").stdout.strip()
    tagged = _git(origin, "rev-parse", "refs/tags/v0.6.80^{commit}").stdout.strip()
    assert tagged == main and tagged != event
    released = tmp_path / "released"
    _git(tmp_path, "clone", "-q", str(origin), str(released))
    guard = check_version(released)
    assert guard.returncode == 0, guard.stdout


def test_protected_main_release_does_not_tag_when_merge_not_completed(tmp_path):
    text = workflow_text()
    repo, origin = make_release_repo(
        tmp_path, commits=["fix(cli): merge must complete before tagging (#2328)"])
    event = _git(repo, "rev-parse", "HEAD").stdout.strip()
    output = tmp_path / "github-output.txt"
    proc = run_workflow_cut_step(
        repo, output, extra_env={"GITHUB_SHA": event, "GH_STUB_MERGE_IGNORE": "1"},
        text=text)
    assert proc.returncode != 0, proc.stdout
    assert "not MERGED" in proc.stdout, proc.stdout
    assert _git(origin, "rev-parse", "refs/heads/main").stdout.strip() == event
    assert _git(origin, "tag", "--list").stdout.split() == ["v0.6.79"]
    assert not output.exists()


def test_protected_main_release_replay_adds_no_commit_or_tag(tmp_path):
    text = workflow_text()
    repo, origin = make_release_repo(
        tmp_path, commits=["fix(cli): replay protected release (#2328)"])
    event = _git(repo, "rev-parse", "HEAD").stdout.strip()
    output = tmp_path / "github-output.txt"
    first = run_workflow_cut_step(
        repo, output, extra_env={"GITHUB_SHA": event}, text=text)
    assert first.returncode == 0, first.stdout
    assert output.read_text(encoding="utf-8") == "tag=%s\n" % NEXT_TAG
    main_before = _git(origin, "rev-parse", "refs/heads/main").stdout.strip()
    tags_before = sorted(_git(origin, "tag", "--list").stdout.split())
    commits_before = _git(origin, "rev-list", "--count", "refs/heads/main").stdout.strip()
    calls_before = (tmp_path / "gh-calls.log").read_text(encoding="utf-8").splitlines()
    assert any(line.startswith("pr merge ") for line in calls_before), calls_before

    replay = tmp_path / "replay"
    _git(tmp_path, "clone", "-q", str(origin), str(replay))
    _git(replay, "checkout", "-q", event)
    replay_output = tmp_path / "replay-output.txt"
    replay_proc = run_workflow_cut_step(
        replay, replay_output, extra_env={"GITHUB_SHA": event}, text=text)
    assert replay_proc.returncode == 0, replay_proc.stdout
    assert replay_output.read_text(encoding="utf-8") == "tag=%s\n" % NEXT_TAG
    assert _git(replay, "rev-parse", "HEAD").stdout.strip() == event
    assert _git(origin, "rev-parse", "refs/heads/main").stdout.strip() == main_before
    assert sorted(_git(origin, "tag", "--list").stdout.split()) == tags_before
    assert _git(origin, "rev-list", "--count", "refs/heads/main").stdout.strip() == commits_before
    assert _git(origin, "rev-parse", "refs/tags/v0.6.80^{commit}").stdout.strip() == main_before
    assert (tmp_path / "gh-calls.log").read_text(encoding="utf-8").splitlines() == calls_before


def check_calls(tmp_path):
    log = (tmp_path / "gh-calls.log").read_text(encoding="utf-8").splitlines()
    return [line for line in log if line.startswith("pr checks ")]


def test_protected_main_release_retries_checks_not_yet_reported(tmp_path):
    repo, origin = make_release_repo(
        tmp_path, commits=["fix(cli): wait for the first required check (#2328)"])
    event = _git(repo, "rev-parse", "HEAD").stdout.strip()
    output = tmp_path / "github-output.txt"
    proc = run_cut(repo, output, extra_env={"GITHUB_SHA": event, "GH_STUB_UNREPORTED": "3"})
    assert proc.returncode == 0, proc.stdout
    assert proc.stdout.count("no required checks reported") == 3, proc.stdout
    assert len(check_calls(tmp_path)) == 4, check_calls(tmp_path)
    assert output.read_text(encoding="utf-8") == "tag=%s\n" % NEXT_TAG
    calls = (tmp_path / "gh-calls.log").read_text(encoding="utf-8").splitlines()
    assert sum(line.startswith("pr create ") for line in calls) == 1, calls
    assert sum(line.startswith("pr merge ") for line in calls) == 1, calls
    main = _git(origin, "rev-parse", "refs/heads/main").stdout.strip()
    assert _git(origin, "rev-parse", "refs/tags/%s^{commit}" % NEXT_TAG).stdout.strip() == main


def test_protected_main_release_gives_up_when_no_check_ever_reports(tmp_path):
    repo, origin = make_release_repo(
        tmp_path, commits=["fix(cli): bounded wait for required checks (#2328)"])
    event = _git(repo, "rev-parse", "HEAD").stdout.strip()
    output = tmp_path / "github-output.txt"
    proc = run_cut(repo, output, extra_env={
        "GITHUB_SHA": event, "GH_STUB_UNREPORTED": "1000000",
        "CUT_RELEASE_CHECKS_REPORT_WAIT": "0.2"})
    assert proc.returncode != 0, proc.stdout
    assert "no required checks reported" in proc.stdout, proc.stdout
    assert "within 0.2s" in proc.stdout, proc.stdout
    calls = (tmp_path / "gh-calls.log").read_text(encoding="utf-8").splitlines()
    assert not any(line.startswith("pr merge ") for line in calls), calls
    assert _git(origin, "rev-parse", "refs/heads/main").stdout.strip() == event
    assert _git(origin, "tag", "--list").stdout.split() == ["v0.6.79"]
    assert not output.exists()


def test_protected_main_release_failed_check_is_not_retried(tmp_path):
    repo, origin = make_release_repo(
        tmp_path, commits=["fix(cli): a failed required check is final (#2328)"])
    event = _git(repo, "rev-parse", "HEAD").stdout.strip()
    proc = run_cut(repo, tmp_path / "out.txt", extra_env={
        "GITHUB_SHA": event, "GH_STUB_CHECKS": "fail", "GH_STUB_UNREPORTED": "1"})
    assert proc.returncode != 0, proc.stdout
    assert len(check_calls(tmp_path)) == 2, check_calls(tmp_path)
    assert _git(origin, "rev-parse", "refs/heads/main").stdout.strip() == event


def test_cut_release_rejects_a_malformed_checks_wait(tmp_path):
    repo, origin = make_release_repo(
        tmp_path, commits=["fix(cli): validate the check wait (#2328)"])
    event = _git(repo, "rev-parse", "HEAD").stdout.strip()
    proc = run_cut(repo, tmp_path / "out.txt", extra_env={
        "GITHUB_SHA": event, "CUT_RELEASE_CHECKS_REPORT_WAIT": "soon"})
    assert proc.returncode != 0, proc.stdout
    assert "CUT_RELEASE_CHECKS_REPORT_WAIT" in proc.stdout, proc.stdout
    assert _git(origin, "rev-parse", "refs/heads/main").stdout.strip() == event
