"""A reader of the bridge auth dir discovers sign-ins through util.SignInFiles.

Issue #1204: the bridge's Antigravity-only guard decided whether to hand over
models.catalog by scanning the auth dir's top level only, while the login
credential finder and the quota sign-in reader globbed one account directory
down as well. A mixed dir whose other provider signed in below the top read as
Antigravity-only, and the catalogue handed to the bridge blanked that
provider's models. The fix gave the sign-in pattern set one owner
(util/signin_files.go: SignInFiles, with AuthJSONFiles sharing its first two
patterns for the login's umask repair); this guard fails when a tracked Go file
spells the pattern set itself again, because a private spelling is how the
readers drifted apart in the first place.

The scan reads whole calls, not lines: the parens of a filepath.Join are
balanced and string literals are skipped, so the same private spelling is named
one-line, nested (`paths.GlobQuote(dir)` inlined) or formatted across lines.
A copy is named by file and line, with the cause and the fix. Test files are
exempt: a fixture may spell a pattern to exercise the owner
(util/paths/glob_test.go does), and a _test.go change cannot make a shipped
reader miss a sign-in.
"""
import os
import re
import subprocess
from pathlib import Path

import pytest

from support import HANG_TIMEOUT

ROOT = Path(__file__).resolve().parent.parent
# The one file allowed to spell the auth dir's JSON patterns.
OWNER = Path("util") / "signin_files.go"
# The one-level-down literal: a sign-in pattern set always carries it.
SIGNIN_DEEP = "*/*.json"
# A Go string literal that is a sign-in-shaped JSON glob: the wildcard starts a
# path component, so "*.json", "/*.json" and "accounts/*.json" match while
# "switch-*.json" does not.
SIGNIN_GLOB = re.compile(r'"([^"]*/)?\*\.json"')
# The identifier spellings of the bridge auth dir a reader roots its glob at.
AUTH_TOKEN = re.compile(r"(?i)(?<![\w])(auth|authdir|authroot)(?![\w])")


def _skip_string(text, i):
    """The index just past the Go string literal starting at i."""
    quote = text[i]
    i += 1
    while i < len(text):
        c = text[i]
        if quote == '"' and c == "\\":
            i += 2
            continue
        if c == quote:
            return i + 1
        i += 1
    return i


def _calls(text, name):
    """(argument offset, argument text) for every `name(...)` call in text.

    Parens are balanced and string literals and comments skipped, so a call
    wrapped across lines and a call nesting another call read exactly like the
    one-line spelling."""
    found = []
    for m in re.finditer(re.escape(name) + r"\(", text):
        i, depth, start = m.end(), 1, m.end()
        while i < len(text) and depth:
            c = text[i]
            if c in ('"', "`"):
                i = _skip_string(text, i)
                continue
            if text.startswith("//", i):
                n = text.find("\n", i)
                i = len(text) if n < 0 else n + 1
                continue
            if text.startswith("/*", i):
                n = text.find("*/", i + 2)
                i = len(text) if n < 0 else n + 2
                continue
            if c == "(":
                depth += 1
            elif c == ")":
                depth -= 1
                if depth == 0:
                    break
            i += 1
        found.append((start, text[start:i]))
    return found


def _args(args):
    """The top-level comma-separated arguments of a call's argument text."""
    parts, start, i, depth = [], 0, 0, 0
    while i < len(args):
        c = args[i]
        if c in ('"', "`"):
            i = _skip_string(args, i)
            continue
        if c == "(":
            depth += 1
        elif c == ")":
            depth -= 1
        elif c == "," and depth == 0:
            parts.append(args[start:i].strip())
            start = i + 1
        i += 1
    parts.append(args[start:].strip())
    return parts


def _line(text, pos):
    return text.count("\n", 0, pos) + 1


def private_auth_globs(text):
    """Line numbers of sign-in patterns a reader spelled instead of calling the owner."""
    hits = set()
    # The one-level-down literal, wherever it sits (a list, a joined path, a
    # pattern built in parts): the literal is contiguous however the code around
    # it is formatted.
    for m in re.finditer(re.escape(SIGNIN_DEEP), text):
        if text.splitlines()[_line(text, m.start()) - 1].lstrip().startswith("//"):
            continue
        hits.add(_line(text, m.start()))
    # The joined spelling of the same shape: filepath.Join(<dir>, "*", "*.json").
    for start, args in _calls(text, "filepath.Join"):
        parts = _args(args)
        if '"*"' in parts:
            literal = SIGNIN_GLOB.search(args)
            if literal:
                hits.add(_line(text, start + literal.start()))
    # A top-level-only glob rooted at an auth dir: the half-set that reproduces
    # the miss even without the deep literal.
    for start, args in _calls(text, "filepath.Glob"):
        literal = SIGNIN_GLOB.search(args)
        if literal and AUTH_TOKEN.search(args):
            hits.add(_line(text, start + literal.start()))
    return sorted(hits)


def tracked_go_files(root=ROOT):
    """The .go paths this tree's repository tracks, relative to `root`."""
    listed = subprocess.run(
        ["git", "-C", str(root), "ls-files", "-z", "--", "*.go"],
        stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=HANG_TIMEOUT)
    assert listed.returncode == 0, "git ls-files refused: the owner guard cannot see the tree"
    return [Path(os.fsdecode(rel)) for rel in listed.stdout.split(b"\0") if rel]


def assert_signin_globs_have_one_owner(root=ROOT, files=None):
    files = tracked_go_files(root) if files is None else files
    offenders = [
        f"{rel}:{n}"
        for rel in files
        if not rel.name.endswith("_test.go") and rel != OWNER
        for n in private_auth_globs((root / rel).read_text())
    ]
    assert not offenders, (
        "a reader of the bridge auth dir globs its own sign-in pattern set instead of util.SignInFiles "
        "(cause: the spellings drift apart, and a reader that misses */*.json hands a mixed bridge the "
        "Antigravity-only catalogue, blanking the other provider's models; fix: discover sign-ins through "
        "util.SignInFiles — AuthJSONFiles owns the login repair's deeper sweep): " + "; ".join(offenders))


def test_signin_discovery_has_one_owner_issue_1204():
    assert_signin_globs_have_one_owner(ROOT, tracked_go_files())


# The three spellings the fix removed, each one a shape a new reader can take,
# and the owner calls that are the fix. A shape is judged only by whether, and
# on which line, it is named, so a test can pin the check's reach without a Go
# tree. The private shapes carry the formatting the earlier line-based guard
# missed: the quoting call inlined inside Join, and a call spread across lines.
PRIVATE_SHAPES = {
    "the pattern list at the top level": (
        'for _, pat := range []string{"*.json", "*/*.json"} {\n', [1]),
    "the joined spelling, quoting call inlined": (
        'filepath.Glob(filepath.Join(paths.GlobQuote(dir), "*", "*.json"))\n', [1]),
    "the joined spelling across lines": (
        'filepath.Glob(filepath.Join(\n\tpaths.GlobQuote(dir),\n\t"*",\n\t"*.json"))\n', [4]),
    "the joined spelling across lines, trailing commas": (
        'files := filepath.Join(\n\tqdir,\n\t"*",\n\t"*.json",\n)\n', [4]),
    "a top-level-only glob on an auth dir": (
        'filepath.Glob(filepath.Join(authDir, "*.json"))\n', [1]),
    "a top-level-only glob on a quoted auth dir": (
        'filepath.Glob(filepath.Join(paths.GlobQuote(auth), "*.json"))\n', [1]),
    "a format-built auth glob": (
        'filepath.Glob(fmt.Sprintf("%s/*.json", auth))\n', [1]),
    "a pattern list spread across lines": (
        'patterns := []string{\n\t"*.json",\n\t"*/*.json",\n}\n', [3]),
}

OWNED_SHAPES = {
    "the owner's discovery call": "for _, f := range util.SignInFiles(auth) {\n",
    "the owner's repair call": "for _, f := range util.AuthJSONFiles(auth) {\n",
    "the owner call spread across lines": "for _, f := range util.SignInFiles(\n\tauth) {\n",
    "a *.json glob on another directory": 'filepath.Glob(filepath.Join(paths.GlobQuote(edges), "*.json"))\n',
    "a one-level glob of another name": 'filepath.Glob(filepath.Join(paths.GlobQuote(edges), "*", "name.json"))\n',
    "a prefixed json glob on an auth dir": 'filepath.Glob(filepath.Join(authDir, "switch-*.json"))\n',
}


@pytest.mark.parametrize("shape", sorted(PRIVATE_SHAPES))
def test_a_private_auth_glob_is_named_issue_1204(shape):
    text, lines = PRIVATE_SHAPES[shape]
    assert private_auth_globs(text) == lines, f"{shape} is no longer named as {lines}"


@pytest.mark.parametrize("shape", sorted(OWNED_SHAPES))
def test_an_owned_auth_glob_is_exempt_issue_1204(shape):
    assert private_auth_globs(OWNED_SHAPES[shape]) == [], f"{shape} is named"


def test_the_owner_file_may_spell_the_patterns_issue_1204(tmp_path):
    owner = tmp_path / OWNER
    owner.parent.mkdir(parents=True)
    owner.write_text('var signInPatterns = []string{"*.json", "*/*.json"}\n')
    assert_signin_globs_have_one_owner(tmp_path, [OWNER])


def test_a_test_file_may_fixture_the_patterns_issue_1204(tmp_path):
    fixture = tmp_path / "util" / "glob_test.go"
    fixture.parent.mkdir(parents=True)
    fixture.write_text('case := []string{"*.json", "*/*.json"}\n')
    assert_signin_globs_have_one_owner(tmp_path, [Path("util/glob_test.go")])


def test_the_guard_rejects_a_planted_private_glob_issue_1204(tmp_path):
    reader = tmp_path / "cli" / "add.go"
    reader.parent.mkdir(parents=True)
    reader.write_text("for _, f := range util.SignInFiles(auth) {\n\tcred = f\n}\n")
    assert_signin_globs_have_one_owner(tmp_path, [Path("cli/add.go")])
    reader.write_text(reader.read_text()
                      + 'for _, pat := range []string{"*.json", "*/*.json"} {\n\t_ = pat\n}\n')
    with pytest.raises(AssertionError) as caught:
        assert_signin_globs_have_one_owner(tmp_path, [Path("cli/add.go")])
    message = caught.value.args[0]
    assert "cli/add.go:4" in message
    assert "cause:" in message and "fix:" in message and "util.SignInFiles" in message
    print(message)