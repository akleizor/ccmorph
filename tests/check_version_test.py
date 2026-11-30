"""check-version's version probes: the newest CHANGELOG entry (GH-610) and the
newest shipped tag (GH-928).

The live `## Unreleased` block sits above every release heading and grows with
every landing, so the gate must decide "newest" by content (the first heading
that is not exactly `## Unreleased`), never by a fixed line window. A release
can also ship without main recording it: the newest v* tag then names a tree
main never carried, so check-version must resolve that tag and refuse unless its
commit is an ancestor of origin/main. Carrying the version and `## vX` section
is not enough: main lands squashed, so a record can be on main while the tagged
commit stays off it. `make dist` reads the same ancestry through tag-on-main.
Refs are read by exact full name (show-ref --verify), never through git's revision lookup, so a branch never stands in for a tag or for origin/main.
The seam is the real Makefile's targets run against scratch git repos.
"""
import os
import shutil
import subprocess
import tarfile
import tempfile
import unittest

from support import HANG_TIMEOUT

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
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


def _scratch(changelog, version, main_tag=None, side_tag=None,
             origin_main=True):
    """Build a scratch repo; return its path.

    `main_tag` names the tag on the committed line (default `v<version>`).
    `side_tag`, when given, is tagged on a release branch that is never merged
    into it: the shipped-tag-off-main shape (#928).
    `origin_main`, when true, points refs/remotes/origin/main at the main line's
    commit, as a clone of origin would.
    """
    d = tempfile.mkdtemp(prefix="ccmorph-check-version.")
    try:
        os.makedirs(os.path.join(d, "cli"))
        with open(os.path.join(d, "CHANGELOG.md"), "w", encoding="utf-8") as f:
            f.write(changelog)
        with open(os.path.join(d, "cli", "version.go"), "w") as f:
            f.write('package cli\n\nconst Version = "%s"\n' % version)
        _git(d, "init", "-q")
        _git(d, "add", "-A")
        _git(d, "commit", "-qm", "fixture")
        _git(d, "tag", main_tag or ("v" + version))
        if origin_main:
            _git(d, "update-ref", "refs/remotes/origin/main", "HEAD")
        if side_tag:
            branch = subprocess.run(
                ["git", "symbolic-ref", "--short", "HEAD"], cwd=d, env=_env(),
                stdout=subprocess.PIPE, universal_newlines=True,
                timeout=HANG_TIMEOUT).stdout.strip()
            _git(d, "checkout", "-qb", "release")
            _git(d, "commit", "-qm", "release", "--allow-empty")
            _git(d, "tag", side_tag)
            _git(d, "checkout", "-q", branch)
        return d
    except BaseException:
        shutil.rmtree(d, ignore_errors=True)
        raise


def _make(d, *args):
    """Run a Makefile target in scratch repo `d`; return (rc, output)."""
    p = subprocess.run(
        ["make", "--no-print-directory", "-f",
         os.path.join(ROOT, "Makefile"), "-C", d, *args],
        env=_env(), stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
        universal_newlines=True, timeout=HANG_TIMEOUT)
    return p.returncode, p.stdout


def _run(changelog, version, main_tag=None, side_tag=None, origin_main=True):
    """Run check-version in a scratch repo; return (rc, output)."""
    d = _scratch(changelog, version, main_tag, side_tag, origin_main)
    try:
        return _make(d, "check-version")
    finally:
        shutil.rmtree(d, ignore_errors=True)


def _log(unreleased_heading="## Unreleased", bullets=15, version="0.9.0"):
    lines = ["# Changelog", ""]
    if unreleased_heading:
        lines += [unreleased_heading, "", "### Fixed", ""]
        lines += ["- bullet %d" % i for i in range(bullets)] + [""]
    lines += ["## v%s — 2026-11-18" % version, "", "Current.", "",
              "## v0.8.0 — 2026-11-10", "", "Earlier.", ""]
    return "\n".join(lines)


class CheckVersionTest(unittest.TestCase):
    def test_newest_heading_below_line_20_passes_issue_610(self):
        text = _log()
        self.assertGreater(text.split("\n").index(
            "## v0.9.0 — 2026-11-18") + 1, 20)
        rc, out = _run(text, "0.9.0")
        self.assertEqual(rc, 0, out)
        self.assertIn("source, changelog and tag agree", out)

    def test_stale_tag_inside_old_window_fails_issue_610(self):
        text = _log(bullets=1)
        self.assertLessEqual(text.split("\n").index(
            "## v0.8.0 — 2026-11-10") + 1, 20)
        rc, out = _run(text, "0.8.0")
        self.assertNotEqual(rc, 0, out)
        self.assertIn("is not the newest CHANGELOG entry", out)

    def test_only_the_exact_live_unreleased_heading_is_skipped_issue_610(self):
        # "## Unreleased notes" is a real heading, not the live block: it is
        # the newest entry, so v0.9.0 below it must be refused.
        rc, out = _run(_log("## Unreleased notes", bullets=1), "0.9.0")
        self.assertNotEqual(rc, 0, out)
        self.assertIn("is not the newest CHANGELOG entry", out)

    def test_a_changelog_without_unreleased_passes_issue_610(self):
        rc, out = _run(_log(None), "0.9.0")
        self.assertEqual(rc, 0, out)

    def test_the_real_changelog_names_the_current_version_issue_610(self):
        with open(os.path.join(ROOT, "CHANGELOG.md"), encoding="utf-8") as f:
            text = f.read()
        with open(os.path.join(ROOT, "cli", "version.go"),
                  encoding="utf-8") as f:
            version = next(l for l in f if l.startswith("const Version = "))
        version = version.split('"')[1]
        rc, out = _run(text, version)
        self.assertEqual(rc, 0, out)

    def test_a_shipped_tag_off_main_fails_issue_928(self):
        # v0.10.0 shipped from a release branch while the scratch main still
        # records 0.9.0: the guard must read origin's newest tag, not main's
        # own version, and name the sync branch it needs.
        rc, out = _run(_log(), "0.9.0", side_tag="v0.10.0")
        self.assertNotEqual(rc, 0, out)
        self.assertIn("tag v0.10.0 is not on main — record the release", out)
        self.assertIn("chore/sync-0100", out)

    def test_a_recorded_release_whose_tag_is_off_main_fails_issue_928(self):
        # Main carries v0.10.0's version and section but not its commit (the
        # squashed-sync shape): the record alone is not ancestry, so the guard
        # must still refuse.
        rc, out = _run(_log(version="0.10.0"), "0.10.0",
                       main_tag="v0.9.0", side_tag="v0.10.0")
        self.assertNotEqual(rc, 0, out)
        self.assertIn("tag v0.10.0 is not on main — record the release", out)
        self.assertNotIn("source, changelog and tag agree", out)

    def test_check_version_refuses_without_origin_main_issue_928(self):
        # No fallback to HEAD: without origin/main there is no main to compare
        # against, so the guard names the fetch and refuses.
        rc, out = _run(_log(), "0.9.0", origin_main=False)
        self.assertNotEqual(rc, 0, out)
        self.assertIn("git fetch origin main", out)
        self.assertNotIn("agree", out)

    def test_the_newest_tag_is_read_by_version_not_creation_issue_928(self):
        # A backport tag created after the release must not mask it: v0.9.5
        # is newer by creation date, v0.10.0 is the newest release.
        rc, out = _run(_log(version="0.10.0"), "0.10.0", side_tag="v0.9.5")
        self.assertEqual(rc, 0, out)

    def test_a_release_cut_on_main_is_green_and_described_issue_928(self):
        # The post-record state: the newest tag sits on origin/main, so
        # check-version is green, tag-on-main passes and describe names it.
        d = _scratch(_log(version="0.10.0"), "0.10.0")
        try:
            rc, out = _make(d, "check-version")
            self.assertEqual(rc, 0, out)
            self.assertIn("source, changelog and tag agree", out)
            rc, out = _make(d, "tag-on-main")
            self.assertEqual(rc, 0, out)
            described = subprocess.run(
                ["git", "describe", "--tags", "refs/remotes/origin/main"],
                cwd=d, env=_env(), stdout=subprocess.PIPE,
                universal_newlines=True, check=True, timeout=HANG_TIMEOUT)
            self.assertEqual(described.stdout.strip(), "v0.10.0")
        finally:
            shutil.rmtree(d, ignore_errors=True)

    def test_dist_refuses_a_tag_off_main_issue_928(self):
        d = _scratch(_log(version="0.10.0"), "0.10.0", main_tag="v0.9.0",
                     side_tag="v0.10.0")
        out_dir = os.path.join(d, "out")
        try:
            rc, out = _make(d, "dist", "DIST=" + out_dir)
            self.assertNotEqual(rc, 0, out)
            self.assertIn("tag v0.10.0 is not on main", out)
            self.assertFalse(os.path.exists(out_dir))
        finally:
            shutil.rmtree(d, ignore_errors=True)

    def test_dist_refuses_a_missing_tag_issue_928(self):
        d = _scratch(_log(), "0.9.0")
        out_dir = os.path.join(d, "out")
        try:
            rc, out = _make(d, "dist", "TAG=v0.0.1", "DIST=" + out_dir)
            self.assertNotEqual(rc, 0, out)
            self.assertIn("tag v0.0.1 does not exist", out)
            self.assertFalse(os.path.exists(out_dir))
        finally:
            shutil.rmtree(d, ignore_errors=True)

    def test_a_missing_tag_whose_name_matches_a_branch_is_refused_issue_928(self):
        # An unqualified revision also resolves a branch: a branch named like
        # the tag must not satisfy the guard or stand in for the archive.
        d = _scratch(_log(), "0.9.0")
        out_dir = os.path.join(d, "out")
        try:
            _git(d, "branch", "v0.11.0")
            rc, out = _make(d, "tag-on-main", "TAG=v0.11.0")
            self.assertNotEqual(rc, 0, out)
            self.assertIn("tag v0.11.0 does not exist", out)
            rc, out = _make(d, "dist", "TAG=v0.11.0", "DIST=" + out_dir,
                            "PLATFORMS=")
            self.assertNotEqual(rc, 0, out)
            self.assertIn("tag v0.11.0 does not exist", out)
            self.assertFalse(os.path.exists(out_dir))
            # origin/main resolves as a remote-tracking ref, never as a tag.
            rc, out = _make(d, "tag-on-main", "TAG=origin/main")
            self.assertNotEqual(rc, 0, out)
            self.assertIn("tag origin/main does not exist", out)
        finally:
            shutil.rmtree(d, ignore_errors=True)


class ExactRefTest(unittest.TestCase):
    """The release guards read refs by exact full name (#928): a branch never
    stands in for a tag or for origin/main, and dist archives the commit the
    tag's own ref names."""

    def test_a_tag_and_branch_sharing_a_name_on_main_pass_issue_928(self):
        d = _scratch(_log(), "0.9.0")
        try:
            _git(d, "branch", "v0.9.0")
            rc, out = _make(d, "check-version")
            self.assertEqual(rc, 0, out)
            self.assertIn("source, changelog and tag agree", out)
        finally:
            shutil.rmtree(d, ignore_errors=True)

    def test_a_branch_on_main_does_not_stand_in_for_an_off_main_tag_issue_928(self):
        d = _scratch(_log(version="0.10.0"), "0.10.0", main_tag="v0.9.0",
                     side_tag="v0.10.0")
        try:
            _git(d, "update-ref", "refs/heads/v0.10.0", "refs/remotes/origin/main")
            rc, out = _make(d, "check-version")
            self.assertNotEqual(rc, 0, out)
            self.assertIn("tag v0.10.0 is not on main — record the release", out)
            self.assertNotIn("tags/v0.10.0", out)
            rc, out = _make(d, "tag-on-main")
            self.assertNotEqual(rc, 0, out)
            self.assertIn("tag v0.10.0 is not on main", out)
        finally:
            shutil.rmtree(d, ignore_errors=True)

    def test_a_branch_spelled_like_origin_main_is_not_origin_main_issue_928(self):
        d = _scratch(_log(), "0.9.0", origin_main=False)
        try:
            _git(d, "update-ref", "refs/heads/refs/remotes/origin/main", "HEAD")
            for target in ("check-version", "tag-on-main"):
                rc, out = _make(d, target)
                self.assertNotEqual(rc, 0, target + ": " + out)
                self.assertIn("git fetch origin main", out)
                self.assertNotIn("agree", out)
        finally:
            shutil.rmtree(d, ignore_errors=True)

    def test_an_annotated_tag_on_main_passes_issue_928(self):
        d = _scratch(_log(), "0.9.0")
        try:
            _git(d, "tag", "-d", "v0.9.0")
            _git(d, "tag", "-a", "v0.9.0", "-m", "release")
            rc, out = _make(d, "check-version")
            self.assertEqual(rc, 0, out)
            rc, out = _make(d, "tag-on-main")
            self.assertEqual(rc, 0, out)
        finally:
            shutil.rmtree(d, ignore_errors=True)

    def test_dist_refuses_a_branch_spelled_refs_tags_issue_928(self):
        d = _scratch(_log(), "0.9.0")
        out_dir = os.path.join(d, "out")
        try:
            _git(d, "update-ref", "refs/heads/refs/tags/v0.11.0", "HEAD")
            for target in ("tag-on-main", "dist"):
                rc, out = _make(d, target, "TAG=v0.11.0", "DIST=" + out_dir,
                                "PLATFORMS=")
                self.assertNotEqual(rc, 0, target + ": " + out)
                self.assertIn("tag v0.11.0 does not exist", out)
                self.assertFalse(os.path.exists(out_dir))
        finally:
            shutil.rmtree(d, ignore_errors=True)

    def test_tag_commit_cannot_be_set_from_the_command_line_issue_928(self):
        d = _scratch(_log(), "0.9.0")
        out_dir = os.path.join(d, "out")
        try:
            head = subprocess.run(
                ["git", "rev-parse", "HEAD"], cwd=d, env=_env(),
                stdout=subprocess.PIPE, universal_newlines=True, check=True,
                timeout=HANG_TIMEOUT).stdout.strip()
            rc, out = _make(d, "dist", "TAG=v0.11.0", "TAG_COMMIT=" + head,
                            "MAIN_COMMIT=" + head, "DIST=" + out_dir,
                            "PLATFORMS=")
            self.assertNotEqual(rc, 0, out)
            self.assertIn("tag v0.11.0 does not exist", out)
            self.assertFalse(os.path.exists(out_dir))
        finally:
            shutil.rmtree(d, ignore_errors=True)

    def test_dist_archives_the_tags_own_commit_issue_928(self):
        d = _scratch(_log(), "0.9.0", main_tag="v0.0.0-unused")
        out_dir = os.path.join(d, "out")
        try:
            with open(os.path.join(d, "which"), "w") as f:
                f.write("tag\n")
            _git(d, "add", "which")
            _git(d, "commit", "-qm", "tagged")
            _git(d, "tag", "v0.9.0")
            with open(os.path.join(d, "which"), "w") as f:
                f.write("later\n")
            _git(d, "commit", "-qam", "later")
            _git(d, "update-ref", "refs/remotes/origin/main", "HEAD")
            rc, out = _make(d, "dist", "DIST=" + out_dir, "PLATFORMS=")
            self.assertEqual(rc, 0, out)
            with tarfile.open(os.path.join(out_dir, "ccmorph-v0.9.0.tar.gz")) as t:
                member = t.extractfile("ccmorph-v0.9.0/which")
                self.assertEqual(member.read(), b"tag\n")
        finally:
            shutil.rmtree(d, ignore_errors=True)

    def test_make_help_outside_a_git_repo_prints_no_git_error_issue_928(self):
        d = tempfile.mkdtemp(prefix="ccmorph-check-version.")
        try:
            os.makedirs(os.path.join(d, "cli"))
            with open(os.path.join(d, "cli", "version.go"), "w") as f:
                f.write('package cli\n\nconst Version = "0.9.0"\n')
            rc, out = _make(d, "help")
            self.assertEqual(rc, 0, out)
            self.assertNotIn("fatal", out)
            self.assertIn("ccmorph 0.9.0", out)
        finally:
            shutil.rmtree(d, ignore_errors=True)


if __name__ == "__main__":
    unittest.main()
