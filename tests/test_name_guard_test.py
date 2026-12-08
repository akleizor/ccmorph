"""The deleted-test-name guard (scripts/ci/test-name-guard) on real throwaway repos.

Issue #1275: d2a67289 deleted the def line of
test_adapter_keeps_the_ambient_proxy_but_no_inherited_credential and added
none: the body ran on as the tail of another test, the suite stayed green,
and the name a reviewer greps for was gone. The guard reads a pushed
change's test-file diff and fails on any `test_<name>` the change stops
defining that survives nowhere at HEAD -- unless the change says so.

Each case builds a scratch repo, commits one change, and judges the guard's
exit and output: the seam CI uses. The first case is d2a67289's shape itself.
"""
import subprocess
import sys
from pathlib import Path

from support import HANG_TIMEOUT

GUARD = Path(__file__).resolve().parent.parent / "scripts" / "ci" / "test-name-guard"

ALPHA = '''def test_alpha(monkeypatch):
    # the adapter keeps the ambient proxy but no inherited credential
    monkeypatch.setenv("HTTPS_PROXY", "http://bridge:1")
    assert "HTTPS_PROXY" in {}
'''
TAIL = "\n\ndef test_zzz():\n    assert 1\n"


def git(repo, *args):
    r = subprocess.run(("git", *args), cwd=repo, capture_output=True, text=True, timeout=HANG_TIMEOUT)
    assert r.returncode == 0, (args, r.stderr)
    return r.stdout


def make_repo(tmp_path):
    repo = tmp_path / "repo"
    repo.mkdir()
    git(repo, "init", "-q", "--initial-branch=main")
    git(repo, "config", "user.email", "guard@example.invalid")
    git(repo, "config", "user.name", "guard")
    return repo


def commit(repo, message):
    git(repo, "add", "-A")
    git(repo, "commit", "-q", "-m", message)


def head(repo):
    return git(repo, "rev-parse", "HEAD").strip()


def run_guard(repo, base, ref=None):
    args = [sys.executable, str(GUARD), base] + ([ref] if ref else [])
    return subprocess.run(args, cwd=repo, capture_output=True, text=True, timeout=HANG_TIMEOUT)


def test_a_def_deleted_with_its_body_absorbed_is_refused(tmp_path):
    repo = make_repo(tmp_path)
    (repo / "tests").mkdir()
    (repo / "tests" / "x_test.py").write_text(ALPHA.format("env") + TAIL)
    commit(repo, "add the ambient-proxy test")
    first = head(repo)
    # d2a67289's shape: the def line is replaced by another test's def and
    # the body stays, now running inside that other test.
    absorbed = ('def test_beta(tmp_path, monkeypatch, kind):\n'
                '    assert kind\n'
                + ALPHA.format("env")[len("def test_alpha(monkeypatch):\n"):]
                + TAIL)
    (repo / "tests" / "x_test.py").write_text(absorbed)
    commit(repo, "feat: a new parametrized test (4 new tests, 525 passed)")
    r = run_guard(repo, first)
    assert r.returncode != 0
    assert "test_alpha" in r.stderr, r.stderr
    assert "restore the def" in r.stderr, r.stderr


def test_restoring_the_def_turns_it_green_again(tmp_path):
    repo = make_repo(tmp_path)
    (repo / "tests").mkdir()
    (repo / "tests" / "x_test.py").write_text(ALPHA.format("env") + TAIL)
    commit(repo, "add the ambient-proxy test")
    first = head(repo)
    (repo / "tests" / "x_test.py").write_text(ALPHA.format("env") + TAIL)  # untouched
    (repo / "tests" / "new_test.py").write_text("def test_new():\n    assert 1\n")
    commit(repo, "add another test")
    assert run_guard(repo, first).returncode == 0


def test_a_renamed_or_moved_file_passes(tmp_path):
    repo = make_repo(tmp_path)
    (repo / "tests").mkdir()
    (repo / "tests" / "x_test.py").write_text(ALPHA.format("env") + TAIL)
    commit(repo, "one")
    first = head(repo)
    git(repo, "mv", "tests/x_test.py", "tests/y_test.py")
    commit(repo, "rename the test file")
    assert run_guard(repo, first).returncode == 0
    # and a test moved into a different file keeps its name in the tree
    git(repo, "mv", "tests/y_test.py", "tests/x_test.py")
    (repo / "tests" / "moved_test.py").write_text(ALPHA.format("env"))
    git(repo, "add", "-A")
    commit(repo, "split test_alpha out")
    # remove the original copy so only the moved one defines test_alpha
    (repo / "tests" / "x_test.py").write_text(TAIL.lstrip("\n"))
    commit(repo, "drop the old copy")
    assert run_guard(repo, first).returncode == 0


def test_an_in_place_rename_with_the_same_body_passes(tmp_path):
    repo = make_repo(tmp_path)
    (repo / "tests").mkdir()
    (repo / "tests" / "x_test.py").write_text(ALPHA.format("env") + TAIL)
    commit(repo, "one")
    first = head(repo)
    text = (repo / "tests" / "x_test.py").read_text().replace(
        "def test_alpha(monkeypatch):", "def test_alpha_renamed(monkeypatch):")
    (repo / "tests" / "x_test.py").write_text(text)
    commit(repo, "rename the test")
    assert run_guard(repo, first).returncode == 0


def test_a_zsh_test_deleted_without_saying_so_is_refused(tmp_path):
    repo = make_repo(tmp_path)
    (repo / "tests").mkdir()
    body = "test_alpha() {\n    assert_contains out hello\n}\n\nrun_test test_alpha\n"
    (repo / "tests" / "x_test.zsh").write_text(body)
    commit(repo, "one")
    first = head(repo)
    (repo / "tests" / "x_test.zsh").write_text("run_test test_alpha\n")  # def gone, call left
    commit(repo, "clean the suite")
    r = run_guard(repo, first)
    assert r.returncode != 0
    assert "test_alpha" in r.stderr, r.stderr


def test_a_whole_deleted_test_file_is_refused(tmp_path):
    repo = make_repo(tmp_path)
    (repo / "tests").mkdir()
    (repo / "tests" / "x_test.py").write_text(ALPHA.format("env") + TAIL)
    commit(repo, "one")
    first = head(repo)
    (repo / "tests" / "x_test.py").unlink()
    commit(repo, "remove a stale test file")
    r = run_guard(repo, first)
    assert r.returncode != 0
    assert "test_alpha" in r.stderr, r.stderr
    # the same deletion, said so in the commit message, is the fix the guard names
    (repo / "tests" / "x_test.py").write_text(ALPHA.format("env"))  # only test_alpha now
    commit(repo, "restore")
    base = head(repo)
    (repo / "tests" / "x_test.py").unlink()
    commit(repo, "delete the stale test_alpha on purpose: the adapter_env rule it pinned moved to rc")
    assert run_guard(repo, base).returncode == 0


def test_removals_that_keep_every_name_pass(tmp_path):
    repo = make_repo(tmp_path)
    (repo / "tests").mkdir()
    (repo / "tools").mkdir()
    (repo / "tests" / "x_test.py").write_text(ALPHA.format("env") + TAIL)
    (repo / "tools" / "helper.py").write_text(ALPHA.format("env"))
    commit(repo, "one")
    first = head(repo)
    # a non-def line removed from a test file: only the call/comment moved
    (repo / "tests" / "x_test.py").write_text(
        (repo / "tests" / "x_test.py").read_text().replace(
            "    # the adapter keeps the ambient proxy but no inherited credential\n", ""))
    # a test-named def outside the suite is nobody's test coverage
    (repo / "tools" / "helper.py").unlink()
    commit(repo, "drop comments and an example")
    assert run_guard(repo, first).returncode == 0


def test_a_base_that_is_not_there_skips_loudly(tmp_path):
    repo = make_repo(tmp_path)
    (repo / "tests").mkdir()
    (repo / "tests" / "x_test.py").write_text(ALPHA.format("env") + TAIL)
    commit(repo, "one")
    r = run_guard(repo, "0" * 40)
    assert r.returncode == 0 and "skipping" in r.stdout, r.stdout
    r = run_guard(repo, "deadbeef" * 5)
    assert r.returncode == 0 and "skipping" in r.stdout, r.stdout
