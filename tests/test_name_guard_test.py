"""#1368: test-name-guard's deletion whitelist must survive a squash-merge.

GitHub's squash-merge replaces a PR's commits with one commit whose message is
the PR body. A deletion named on the branch (so the pull_request run is green)
then reads as silent on the push run, and main goes red on the same tree. The
seam is the real guard, and the real syntax job's run block from ci.yml, over a
scratch repo shaped exactly like that pair of ranges: the push head is a commit
with the branch's tree and a message that names nothing, and the merged PR's
text (body + head-branch commit messages) is what the workflow hands back.
"""
import os
import re
import shutil
import subprocess
import sys
import tempfile
import unittest

from support import HANG_TIMEOUT

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
GUARD = os.path.join(ROOT, "scripts", "ci", "test-name-guard")
CI = os.path.join(ROOT, ".github", "workflows", "ci.yml")
STEP = "- name: guard against silent test-def deletions (#1275)"
DELETED = "test_pin_x"
KEPT = "test_keep_y"
BRANCH_MSG = f"retire {DELETED}, the verb it pinned is gone\n\n{DELETED} was removed on purpose"
SQUASH_MSG = "refactor: retire the old verb"
GIT_ENV = {
    "GIT_CONFIG_GLOBAL": "/dev/null",
    "GIT_CONFIG_SYSTEM": "/dev/null",
}


def _env():
    env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
    env.update(GIT_ENV)
    return env


def _git(cwd, *args):
    subprocess.run(
        ["git", "-c", "user.name=fixture", "-c", "user.email=fixture@example",
         "-c", "commit.gpgsign=false", *args],
        cwd=cwd, env=_env(), check=True,
        stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        timeout=HANG_TIMEOUT)


def _rev(cwd, *args):
    return subprocess.run(
        ["git", "-c", "user.name=fixture", "-c", "user.email=fixture@example",
         "-c", "commit.gpgsign=false", *args],
        cwd=cwd, env=_env(), check=True,
        stdout=subprocess.PIPE, universal_newlines=True,
        timeout=HANG_TIMEOUT).stdout.strip()


def _scratch():
    """A PR-shaped scratch repo: (path, merge base, branch head, squash head).

    The branch head deletes ``test_pin_x`` and its message names it; the squash
    head has the same tree, parented on the merge base, and its message names
    nothing — the two commits GitHub shows the guard on either side of a merge.
    """
    d = tempfile.mkdtemp(prefix="ccmorph-name-guard.")
    try:
        os.makedirs(os.path.join(d, "tests"))
        os.makedirs(os.path.join(d, "scripts", "ci"))
        path = os.path.join(d, "tests", "picker_test.py")
        with open(path, "w", encoding="utf-8") as f:
            f.write(f"def {DELETED}():\n    pass\n\n\ndef {KEPT}():\n    pass\n")
        _git(d, "init", "-q")
        _git(d, "add", "-A")
        _git(d, "commit", "-qm", "add the picker tests")
        base = _rev(d, "rev-parse", "HEAD")
        with open(path, "w", encoding="utf-8") as f:
            f.write(f"def {KEPT}():\n    pass\n")
        _git(d, "add", "-A")
        _git(d, "commit", "-qm", BRANCH_MSG)
        branch = _rev(d, "rev-parse", "HEAD")
        squash = _rev(d, "commit-tree", f"{branch}^{{tree}}", "-p", base, "-m", SQUASH_MSG)
        # The workflow runs the guard from the checkout root.
        shutil.copy(GUARD, os.path.join(d, "scripts", "ci", "test-name-guard"))
        return d, base, branch, squash
    except BaseException:
        shutil.rmtree(d, ignore_errors=True)
        raise


def _run_guard(repo, *args):
    p = subprocess.run(
        [sys.executable, GUARD, *args], cwd=repo, env=_env(),
        stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        universal_newlines=True, timeout=HANG_TIMEOUT)
    return p.returncode, p.stdout + p.stderr


def _guard_step():
    """The syntax job's guard step's run: block, dedented, from the real ci.yml.

    The expressions are left in place for _expand: the test substitutes the
    event values GitHub would, so the executed shell is the one CI runs.
    """
    with open(CI, encoding="utf-8") as f:
        lines = f.read().splitlines()
    start = lines.index("      " + STEP)
    step = []
    for line in lines[start + 1:]:
        if re.match(r"^      - ", line):
            break
        step.append(line)
    at = next(i for i, line in enumerate(step) if line.strip() == "run: |")
    body = step[at + 1:]
    while body and not body[-1].strip():
        body.pop()
    indent = min(len(line) - len(line.lstrip()) for line in body if line.strip())
    return "\n".join(line[indent:] for line in body) + "\n"


def _expand(script, values):
    def repl(match):
        key = match.group(1).strip()
        if key not in values:
            raise AssertionError(f"the guard step gained an unhandled expression: {key}")
        return values[key]
    return re.sub(r"\$\{\{\s*(.*?)\s*\}\}", repl, script)


def _run_step(repo, *, event="push", before="", sha="", pr_base="", pr_head="",
              merged="", all_prs="", body="", commits="", body2="", commits2="",
              open_body="", open_commits="", gh_fails=False):
    """Run ci.yml's guard step with a stub `gh` that answers like the API."""
    script = _expand(_guard_step(), {
        "github.event_name": event,
        "github.sha": sha,
        "github.event.before": before,
        "github.event.pull_request.base.sha": pr_base,
        "github.event.pull_request.head.sha": pr_head,
    })
    bindir = os.path.join(repo, "stub-bin")
    os.makedirs(bindir, exist_ok=True)
    gh = os.path.join(bindir, "gh")
    with open(gh, "w", encoding="utf-8") as f:
        # gh applies --jq itself, so the stub answers with the filtered text.
        # The PR list follows the callsite's own filter: when the step stops
        # selecting merged PRs, the stub offers the open one too, exactly as
        # the API would, so the merged_at filter cannot silently disappear.
        f.write(
            "#!/bin/sh\n"
            '[ "${GH_FAIL-}" = 1 ] && exit 1\n'
            'case "$*" in\n'
            '  *"/commits/"*"/pulls"*)\n'
            '    case "$*" in\n'
            '      *merged_at*) printf \'%s\\n\' "${GH_MERGED-}" ;;\n'
            '      *) printf \'%s\\n\' "${GH_ALL-}" ;;\n'
            "    esac ;;\n"
            '  *"/pulls/7/commits"*) printf \'%s\\n\' "${GH_COMMITS-}" ;;\n'
            '  *"/pulls/9/commits"*) printf \'%s\\n\' "${GH_COMMITS2-}" ;;\n'
            '  *"/pulls/8/commits"*) printf \'%s\\n\' "${GH_OPEN_COMMITS-}" ;;\n'
            '  *"/pulls/7"*) printf \'%s\\n\' "${GH_BODY-}" ;;\n'
            '  *"/pulls/9"*) printf \'%s\\n\' "${GH_BODY2-}" ;;\n'
            '  *"/pulls/8"*) printf \'%s\\n\' "${GH_OPEN_BODY-}" ;;\n'
            "  *) exit 1 ;;\n"
            "esac\n")
    os.chmod(gh, 0o755)
    env = _env()
    env.update(
        GITHUB_EVENT_NAME=event, GITHUB_SHA=sha,
        GITHUB_REPOSITORY="acme/fixture", GH_TOKEN="stub-token",
        GH_MERGED=merged, GH_ALL=all_prs, GH_BODY=body, GH_COMMITS=commits,
        GH_BODY2=body2, GH_COMMITS2=commits2,
        GH_OPEN_BODY=open_body, GH_OPEN_COMMITS=open_commits,
        GH_FAIL="1" if gh_fails else "",
        PATH=bindir + os.pathsep + env.get("PATH", ""))
    p = subprocess.run(
        ["bash", "-e", "-o", "pipefail", "-c", script], cwd=repo, env=env,
        stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        universal_newlines=True, timeout=HANG_TIMEOUT)
    return p.returncode, p.stdout + p.stderr


class TestNameGuardProvenance(unittest.TestCase):
    def setUp(self):
        self.repo, self.base, self.branch, self.squash = _scratch()
        self.addCleanup(shutil.rmtree, self.repo, True)

    def _provenance(self, text):
        path = os.path.join(self.repo, "provenance.txt")
        with open(path, "w", encoding="utf-8") as f:
            f.write(text)
        return path

    def test_a_squash_merge_named_on_the_pull_request_is_green_issue_1368(self):
        # The branch named the deletion, so the pull_request run was green; the
        # squash message does not, so the push run alone is red.
        rc, out = _run_guard(self.repo, self.base, self.squash)
        self.assertEqual(rc, 1, out)
        self.assertIn(f"deleted test '{DELETED}'", out)
        self.assertNotIn(KEPT, out)
        rc, out = _run_guard(
            self.repo, "--provenance", self._provenance(BRANCH_MSG),
            self.base, self.squash)
        self.assertEqual(rc, 0, out)

    def test_the_pull_requests_body_is_whitelist_text_too_issue_1368(self):
        rc, out = _run_guard(
            self.repo, "--provenance",
            self._provenance(f"Retire the picker and its {DELETED} case.\n"),
            self.base, self.squash)
        self.assertEqual(rc, 0, out)

    def test_a_deletion_named_nowhere_stays_red_issue_1368(self):
        rc, out = _run_guard(
            self.repo, "--provenance", self._provenance(SQUASH_MSG),
            self.base, self.squash)
        self.assertEqual(rc, 1, out)
        self.assertIn(f"deleted test '{DELETED}'", out)

    def test_the_pull_request_shaped_run_is_unchanged_issue_1368(self):
        rc, out = _run_guard(self.repo, self.base, self.branch)
        self.assertEqual(rc, 0, out)

    def test_the_push_run_reads_the_merged_pull_requests_body_issue_1368(self):
        rc, out = _run_step(
            self.repo, before=self.base, sha=self.squash, merged="7", all_prs="7",
            body=f"Retire the picker and its {DELETED} case.\n",
            commits=SQUASH_MSG)
        self.assertEqual(rc, 0, out)

    def test_the_push_run_reads_the_pull_requests_head_commit_messages_issue_1368(self):
        rc, out = _run_step(
            self.repo, before=self.base, sha=self.squash, merged="7", all_prs="7",
            body=SQUASH_MSG, commits=BRANCH_MSG)
        self.assertEqual(rc, 0, out)

    def test_every_merged_pull_request_associated_with_the_head_is_read_issue_1368(self):
        rc, out = _run_step(
            self.repo, before=self.base, sha=self.squash, merged="7 9", all_prs="7 9",
            body=SQUASH_MSG, commits=SQUASH_MSG,
            body2=f"Retire {DELETED} on purpose.\n")
        self.assertEqual(rc, 0, out)

    def test_an_open_pull_requests_text_is_not_provenance_issue_1368(self):
        # Only a still-open PR is associated with the push; its text never
        # merged, so the deletion stays silent while the merged_at filter holds.
        rc, out = _run_step(
            self.repo, before=self.base, sha=self.squash,
            merged="", all_prs="8", open_body=f"Retire {DELETED} on purpose.\n")
        self.assertEqual(rc, 1, out)
        self.assertIn(f"deleted test '{DELETED}'", out)

    def test_an_api_failure_still_runs_the_commit_message_whitelist_issue_1368(self):
        # gh dies: the step must not fail on that, and the push whose own
        # message names the deletion stays green as it did before.
        rc, out = _run_step(self.repo, before=self.base, sha=self.branch, gh_fails=True)
        self.assertEqual(rc, 0, out)

    def test_the_push_run_stays_red_when_nothing_names_the_deletion_issue_1368(self):
        rc, out = _run_step(
            self.repo, before=self.base, sha=self.squash, merged="7", all_prs="7",
            body=SQUASH_MSG, commits=SQUASH_MSG)
        self.assertEqual(rc, 1, out)
        self.assertIn(f"deleted test '{DELETED}'", out)

    def test_a_push_with_no_merged_pull_request_keeps_the_commit_whitelist_issue_1368(self):
        rc, out = _run_step(self.repo, before=self.base, sha=self.squash)
        self.assertEqual(rc, 1, out)
        self.assertIn(f"deleted test '{DELETED}'", out)
        # A direct push that names the deletion in its own message stays green.
        rc, out = _run_step(self.repo, before=self.base, sha=self.branch)
        self.assertEqual(rc, 0, out)

    def test_the_pull_request_event_is_unchanged_issue_1368(self):
        rc, out = _run_step(
            self.repo, event="pull_request",
            pr_base=self.base, pr_head=self.branch)
        self.assertEqual(rc, 0, out)