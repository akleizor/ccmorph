"""A hand-copied helper drifts, and a durable contract splits in two.

Issue #303: `contains` was written out three times, `stateDir` twice (where
usage rows live) and `ccmorphScript` twice (where the driver script lives).
Identical copies pass every suite while they stay identical; the first edit to
one copy the others miss is a silent behaviour change. So each keeps one
definition: `contains` is the standard library's `slices.Contains`, and the two
path contracts are `paths.StateDir` and `paths.Script`. This guard fails on any
re-introduction of a hand-written copy.

Issue #422: the file predicates `exists`, `isDir`, `isFile` and `isSymlink`
were hand-written eleven times across six files. Their one definition each is
exported from `util/paths`; this guard fails on a new copy anywhere else.

Issue #423: `isDigits`, `isNumber`, `stripBOM`, `truthy` and `truncRunes` were
each written out twice because `util` imports `settingscompose`, so the latter
cannot reach `util`'s definitions. Their one definition each now lives in
`ordjson`, which both packages already import. `pyStr` stays split: its two
fallbacks marshal maps with different key orders, so merging it would change
behaviour.

Issue #415: the guard walked the checkout directory into `.claude/worktrees/`,
where sibling sessions keep their private worktrees, so a sibling's in-flight
copy of an old helper failed it on main (2026-11-10). The walk now skips
`.claude` whole (#449): a session's worktrees and state are never source this
tree ships. Everywhere else, it skips a directory only when git itself says it
is another working tree of this repository: `git worktree list` registers it,
and git run inside it finds its top level there. A `.git` entry alone marks
nothing, and a tracked file is always read; every other .go file under the
checkout, tracked, untracked or ignored, is still read, as before.

Issue #487: the strays the earlier sweeps missed. The shim spelled its UTC
stamp out three times (`isoNow`, the sidecar's start, `rowTime`); ctxwindow
kept `objOf` beside `asObj`, `posInt` beside `asPosInt`, `stemOf` beside
`stem`, and three hand-rolled conf-directory scans; profile and
settingscompose each had a `set`. One definition each: `shim.utcStamp`,
`ctxwindow.asObj`/`asPosInt`/`stem`/`confScan`, `profile.SetOf`. The inline
duplicates (the session capture in `swapDevice`, the argparse loops) leave no
name to ban, so the guard holds only the named ones. `cli/launch.go`'s
`posInt` parses a digit string into an int, not a JSON number into a window,
so it is a different function with the same name, not a copy — as #423's
`adapter`/`truthy` is.

Issue #486: the strays the util+cli batch carried. util's `isLink` was
`paths.IsSymlink` spelled out — the #422 predicate sweep had missed it; cli's
own `isLink` in `rm.go` was the same predicate and stayed for its own change
(#539): its ten call sites ask `paths.IsSymlink`, and the spelling is banned
with the others. `inList` joined
util's `hasString`; `mergedView` and `acwValid` became direct
`settingscompose` calls (`settingscompose`'s own `acwValid` judges its
internal `value`, not `any`, so it is a different function with the same
name). The rest leave no name to ban: the twice-compiled regexp, the
status-marker split, the home `.claude.json` fallback pair, and the ten verb
preambles are inline duplicates, which `requireProfile`/`judgeProfile` now
own.

Issue #520: inspect's model row hand-scanned the conf for a `model=` line the
readRaw above it had already parsed; the scan was a copy of the store's conf
parse that could not see the merged default the store seeds, so the row reads
the parsed copy first and asks the store only when the conf is silent.
invariantRecords parsed the settings twice — once for its model record, once
for the walk — and now holds one load. contextEnv spelled authKey's API-key
precedence into a pkey it discarded; the walk reads no key. The Stat and
Lstat existence predicates were spelled four ways more (`fileExists` in
cli/launch.go, `present` in cli/rm.go, `lexists` in util/setup.go, and
launch's profileLayer inlining its own Lstat) and the symlink resolver two
(`resolveLink` in util/misc.go, `resolvePath` in cli/hop.go); paths.Lexists
and paths.Resolve own them now. The tier-word set — opus, sonnet, haiku,
fable — was spelled six ways (cli's isTier, engine's aliases map, picker's
families slice and its inline check, and the served and refusal switches
in fetch and misc); util.IsTier owns it. EndRouteHold was endHold's pure
rename — one body, two names, the exported one for cli and the tests —
and is the one name now.

Issue #521: the write-temp-then-rename dance had two exported spellings
(util's and shim's AtomicWrite) and five hand-rolled copies in the packages
neither reaches — quota's two caches, settingscompose's projection, and
ctxwindow's conf rewrite and discovered tables. Its one definition is
`paths.AtomicWrite` in util/paths, the leaf every writer imports; util's and
shim's exported signatures stayed as thin delegations. `replaceFields`'
identity re-check rides along as the write's guard, run after the temp is
written and before the rename. The writes that are not the dance (a key
linked into place, a usage row's claim, configure's staged set, a streaming
copy, a readiness file, the session env file, the history repair's verified
copy) are named
with their reasons in `NOT_THE_DANCE`.

Issue #523: the profile-root ladder — `$CCMORPH_STATE_DIR`, else
`$XDG_CONFIG_HOME/ccmorph`, else `~/.config/ccmorph` over the account home
#138 made every reader use — was spelled three times: complete in the
launcher's `defaultPaths`, degraded in `ctxwindow`'s `StateDir` (HOME unset
answered `/.config/ccmorph`) and in the adapter's `defaultProfileDirs` (HOME
unset answered `.config/ccmorph` relative to the cwd). Its one definition is
`paths.ProfileRoot` over `paths.Home`, which carries the account-home
fallback and the HOME re-export; the adapter's private `home()` is gone and
`findTranslator` reads `paths.Home`. `bin/ccmorph` keeps a
deliberately-parallel derivation of its own — it must find `lib/ccmorph.sh`
from zsh before any Go code can run — so the guard bans only the Go env
reads, not the zsh spelling.

Issue #563: joining a base with a /v1 path — does a versioned SDK base
absorb the prefix, and is /v1/messages special? — was spelled three times.
util's `apiURL` stripped /v1 from every path, /v1/messages included; the
adapter's appended /v1/messages verbatim, the URL the serving client sends;
ctxwindow's `APIURL` agreed with the adapter's on every base a validated
profile can take and kept userinfo besides. Its one definition is
`ctxwindow.APIURL`; util's listings and the adapter's probes call it
directly, and `versioned` and `versionRE` went out with their spellings.

Issue #1774: seven hand-rolled os.Lstat/os.Stat existence and symlink checks
were left after #1770's eight: doctor's legacy profile-dirs gate, doctor's
rc-hosts row, secureDirs' legacy-home migration gate, runInstaller's
git-checkout gate, authDirQuiet's symlink gate, migrateContextPaths'
legacy-path gate, and indexOverNoContent's Stat-then-IsDir tail. One
definition each: paths.Lexists, paths.IsSymlink and paths.IsDir. Calls in
those same files that keep an answer — read FileInfo or distinguish
os.ErrNotExist — ask a different question and keep their os.Lstat/os.Stat.
The tables below pin the seven replacement sites and the answer-keeping
sites, so neither a new copy nor an over-applied sweep passes unseen.

Issue #1780: the last five boolean questions in shim/ and util/ —
indexOverNoContent's index-exists gate, writeLocked's two Mkdir-EEXIST gates,
migrateProjects' diverge-park symlink gate, and pruneEmpty's tree-gone tail —
moved to paths.Lexists, paths.IsDir and paths.IsSymlink, each answering false
exactly where the discarded Lstat/Stat answered an error. Every other
os.Lstat/os.Stat in those packages keeps a FileInfo read, a mode, or an error
kind, and stays; the table below pins the five and their replacements.

Issue #1791: the last boolean Lstat question — is the name itself a regular
file? — was hand-rolled eight times across four packages: diagnostics'
generated-settings gate, readActiveFile's active-file gate, projectPicker's
.claude.json gate, setupDir's status-line unwire gate, readConf's profile-conf
gate, findClipAuth's sign-in gate, ReadRelay's hop-request gate and
storedSignin's .credentials.json gate. One definition: paths.IsRegular —
os.Lstat + Mode().IsRegular(), which refuses a symlink where paths.IsFile
follows it. The table below pins the eight replacement sites: each replacement
spelling must stand exactly once in its function and the pre-fix line must be
gone from it. Calls keeping an answer — keyapproval's exists-and-not-regular
shape, usagerow's Stat FileInfo read, acp.go's ModTime compare — ask a
different question and keep their os.Lstat/os.Stat.

Issue #1796: the three boolean Stat questions asking whether a path's mode
carries an exec bit — probeNudge's libexec-core gate, adapterStart's
adapter-launch gate and adapterCommand's shebang-or-python pick — moved to
paths.IsExecutable, os.Stat + Mode().Perm()&0o111, which answers false exactly
where the discarded Stat answered an error or a mode without an exec bit, so
each site's boolean is unchanged. The shim's check masked Mode() rather than
Perm(); the 0o111 mask sits wholly inside the permission bits, so the answer
is the same. adapter/adapter.go's syscall.Access(p, 1) asks the effective
uid's X_OK, not mode bits, and stays. The table below pins the three
replacement sites.
"""
import os
import re
import subprocess
import sys
from pathlib import Path

import pytest

from support import HANG_TIMEOUT

ROOT = Path(__file__).resolve().parent.parent
# Names whose hand-written copies #303, #423 and #487 removed; the value says
# where the one definition now lives, for the failure message.
CONSOLIDATED = {
    "contains": "the standard library's slices.Contains",
    "stateDir": "paths.StateDir",
    "ccmorphScript": "paths.Script",
    "isDigits": "ordjson.IsDigits",
    "isNumber": "ordjson.IsNumber",
    "stripBOM": "ordjson.StripBOM",
    "truthy": "ordjson.Truthy",
    "truncRunes": "ordjson.TruncRunes",
    "isoNow": "shim.utcStamp",
    "posInt": "ctxwindow.asPosInt",
    "objOf": "ctxwindow.asObj",
    "stemOf": "ctxwindow.stem",
    "globConf": "ctxwindow.confScan",
    "set": "profile.SetOf",
    "inList": "util.hasString",
    "mergedView": "settingscompose.MergedView",
    "acwValid": "settingscompose.ACWValid",
    "resolveLink": "paths.Resolve",
    "resolvePath": "paths.Resolve",
    "isTier": "modelid.IsTier",
    "endHold": "util.EndRouteHold",
    "apiURL": "ctxwindow.APIURL",
    # The live-lock protocol util and settingscompose each spelled out, citing
    # the other's copy: one bounded take, one inode recheck, one open loop.
    "flockWithin": "paths.FlockWithin",
    "lockWithin": "paths.FlockWithin",
    "sameLockInode": "paths.LockNamesPath",
    "lockNamesFile": "paths.LockNamesPath",
    # Forwarders that only renamed the call: the exported name is the
    # implementation now (Deep Modules: no pure pass-through layer).
    "globQuote": "paths.GlobQuote",
    "findHopTarget": "util.HopTarget",
    "findSessionAdapter": "util.SessionAdapter",
    "procStartToken": "util.ProcStartToken",
    "sameTarget": "paths.SameFile",  # GH-1776: even a pure forwarder to it is a drifting copy.
}
# #422's predicates, and #520's strays beside them: the unexported spelling a
# new copy would take, mapped to the exported definition that replaced it.
# Only that exported spelling, and only inside util/paths, may be defined.
PREDICATES = {
    "exists": "Exists",
    "isdir": "IsDir",
    "isfile": "IsFile",
    "isregular": "IsRegular",
    "issymlink": "IsSymlink",
    "islink": "IsSymlink",
    "lexists": "Lexists",
    "present": "Lexists",
    "fileexists": "Exists",
}
PATHS_PACKAGE = ROOT / "util" / "paths"
# `adapter` decodes with encoding/json, so its `truthy` takes float64 and
# map[string]any; `cli`'s `posInt` parses a digit string into an int, not a
# JSON number into a window; `settingscompose`'s `acwValid` judges its
# internal `value`, not `any` (#423, #487, #486). Each is a different function
# with the same name, not a copy. They are the only allowed unexported
# definitions of a consolidated name.
NOT_COPIES = {(ROOT / "adapter" / "probe.go", "truthy"),
              (ROOT / "cli" / "launch.go", "posInt"),
              (ROOT / "settingscompose" / "compose.go", "acwValid")}
DEFINITION = re.compile(r"^func (\w+)\(", re.MULTILINE)


def git_output(where, *args):
    """git's stdout for `args` run in `where`, or None when git refuses there.

    None stands for "git does not see a tree here": no repository, an empty or
    broken `.git`, or no git at all."""
    try:
        done = subprocess.run(["git", "-C", str(where), *args],
                              stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                              timeout=HANG_TIMEOUT)
    except OSError:
        return None
    return done.stdout if done.returncode == 0 else None


# The three walks are not memoized (#449): a cache keyed on the root served a
# walk taken before a later .go file or worktree appeared, so a guard could
# pass a copy it never read. The walk is one glob and two git commands; every
# guard re-reading the tree is cheaper than a guard that can miss a file.
def tree_tracked_files(root):
    """The paths this tree's repository tracks, as a set of absolute paths.

    The index is the tree's record of what it ships, so a tracked file is always
    this tree's copy, whatever lies beside it."""
    listed = git_output(root, "ls-files", "-z") or b""
    return {root / os.fsdecode(rel) for rel in listed.split(b"\0") if rel}


def sibling_worktrees(root):
    """The roots of the other working trees of `root`'s repository below `root`.

    A directory is another tree's root only when git says so twice: `root`'s
    repository registers it (`git worktree list`), and git, run inside it, finds
    its top level there. A stray, empty or broken `.git`, or a repository of its
    own, is neither, so every file beneath it stays this tree's (#415)."""
    listed = git_output(root, "worktree", "list", "--porcelain") or b""
    found = set()
    for line in os.fsdecode(listed).splitlines():
        if not line.startswith("worktree "):
            continue
        tree = Path(line[len("worktree "):]).resolve()
        if root not in tree.parents:
            continue
        top = git_output(tree, "rev-parse", "--show-toplevel")
        if top is not None and Path(os.fsdecode(top).rstrip("\n")).resolve() == tree:
            found.add(tree)
    return found


def in_a_sibling_worktree(path, siblings, tracked):
    """Whether `path` is a sibling worktree's file, not this tree's: it lies under
    one of `siblings` and this tree's repository does not track it."""
    return path not in tracked and any(parent in siblings for parent in path.parents)


def go_sources():
    """Every .go file of this tree, by the walk `go_definitions` documents.

    ROOT is read at call time, so a test that pins it to its own fixture walks
    that fixture."""
    return go_sources_of(ROOT)


def go_sources_of(root):
    """The walk `go_sources` resolves ROOT into.

    Every .go file under the root is this tree's unless git says the directory
    is another working tree of this repository (#415). `.claude` is skipped
    whole: it holds session state and workspaces, never source this tree ships,
    so a live builder worktree there cannot fail the guard (#449)."""
    tracked = tree_tracked_files(root)
    siblings = sibling_worktrees(root)
    return [path for path in sorted(root.glob("**/*.go"))
            # parts below root only: a checkout that itself sits under .claude/worktrees is still source
            if ".git" not in path.relative_to(root).parts and ".claude" not in path.relative_to(root).parts
            and not in_a_sibling_worktree(path, siblings, tracked)]


def go_definitions():
    """[(file, name)] for every function or method a .go file of this tree defines.

    The walk reads every .go file under ROOT, tracked, untracked or ignored, as
    8a151a5's did. It skips only an untracked file inside a sibling worktree."""
    return [(path, name) for path in go_sources()
            for name in DEFINITION.findall(path.read_text())]


def test_the_consolidated_helpers_are_not_hand_written_again():
    offenders = [
        f"{path.relative_to(ROOT)}: func {name}("
        for path, name in go_definitions()
        if name in CONSOLIDATED and (path, name) not in NOT_COPIES
    ]
    assert not offenders, (
        "a consolidated helper is hand-written again (it must be "
        + ", ".join(f"{n} -> {home}" for n, home in CONSOLIDATED.items())
        + "; copies drift): " + "; ".join(offenders))


def test_the_file_predicates_are_defined_only_in_paths():
    offenders = []
    for path, name in go_definitions():
        shared = PREDICATES.get(name.lower())
        if shared is None:
            continue
        if PATHS_PACKAGE in path.parents and name == shared:
            continue
        offenders.append(f"{path.relative_to(ROOT)}: func {name}(")
    assert not offenders, (
        "a file predicate #422 consolidated is hand-written outside util/paths "
        "(it must be " + ", ".join(f"{n} -> paths.{p}" for n, p in PREDICATES.items())
        + "; copies drift): " + "; ".join(offenders))


# #516: the verdict a probe's HTTP status earns — a 2xx accepts, 401/403
# rejects, "000" or empty says nothing answered — was hand-spelled in cli and
# again in each of doctor's four route checks. It has one definition,
# util.ProbeVerdict, which cli and util both read; this guard fails on a new
# hand-spelled copy.
VERDICT_SWITCH = 'HasPrefix(code, "2")'


def test_the_probe_verdict_switch_is_spelled_once():
    home = ROOT / "util" / "fetch.go"
    spelled = [path for path in go_sources() if VERDICT_SWITCH in path.read_text()]
    offenders = [str(path.relative_to(ROOT)) for path in spelled if path != home]
    assert not offenders, (
        "the probe verdict's status switch is hand-spelled outside "
        f"util.ProbeVerdict (#516): {'; '.join(offenders)}")
    assert home in spelled, (
        f"the probe verdict's status switch (#516) is no longer in {home.relative_to(ROOT)}")


# #520: inspect's model row fell back to a hand scan of the conf for a `model=`
# line — a second read of a file the readRaw at the top of inspect had already
# parsed, and a copy of the store's own conf parse that cannot see the merged
# default the store seeds from the shared settings. The row reads the parsed
# copy first and asks the store only when the conf is silent; this guard fails
# on the scan's return.
MODEL_SCAN = 'HasPrefix(line, "model=")'


def test_the_conf_is_not_hand_scanned_for_the_model_line():
    offenders = [str(path.relative_to(ROOT)) for path in go_sources()
                 if MODEL_SCAN in path.read_text()]
    assert not offenders, (
        "a conf is hand-scanned for its model= line beside the reads that "
        f"already own it (#520): {'; '.join(offenders)}")


# #520: invariantRecords parsed the settings twice — once for the model
# record, once for the walk — two reads of one file that must agree. The
# function holds one load now; this guard fails on a second.
SETTINGS_LOAD = "loadJSON(settings)"


def test_the_invariants_load_the_settings_once():
    diag = ROOT / "util" / "diag.go"
    loads = diag.read_text().count(SETTINGS_LOAD)
    assert loads == 1, (
        f"util/diag.go loads the settings {loads} times; the model record and "
        "the walk read one load (#520)")


# #520: contextEnv collected ANTHROPIC_API_KEY into pkey and let
# ANTHROPIC_AUTH_TOKEN fill it when absent — authKey's precedence, spelled a
# second time — and then discarded the value (`_ = pkey`): the walk wants the
# base URL, the model and the tier aliases, never a key. This guard fails on
# the precedence's return.
AUTHKEY_ENV = ("ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN")


def test_contextenv_does_not_spell_authkeys_precedence():
    text = (ROOT / "cli" / "context.go").read_text()
    offenders = [name for name in AUTHKEY_ENV if name in text]
    assert not offenders, (
        "cli/context.go spells the API-key precedence that cli/run.go's "
        f"authKey owns (#520): {', '.join(offenders)}")


# #520: the tier-word set — opus, sonnet, haiku, fable — was spelled six ways:
# cli's isTier, engine's aliases map, picker's families slice and its inline
# check, and the served and refusal switches in fetch and misc. One predicate,
# util.IsTier, owns the set; the env walk's per-word case arms left with #517's
# resolveTier, so no other file spells a word. This guard fails on the set's
# return anywhere else (test fixtures may spell model names, so tests are not
# walked).
#
# #539: the two spellings the count could not see. The picker's alias rows
# spelled the words in a tab-separated literal, and the add wizard and the env
# allowlists spelled the uppercase keys; both are built from the word list now
# — the picker's rows and the wizard's env keys from util.TierWords and
# util.TierEnvKey — so the guard counts those spellings too: a word
# hand-spelled in either form fails it.
#
# #544: the words, the marker and the key builder moved to the leaf package
# util/modelid, so profile's and ctxwindow's env-key allowlists are built from
# modelid.TierEnvKey too and no file is an allowed home beside the builder.
TIER_DEFINITION = ROOT / "util" / "modelid" / "modelid.go"
# The picker-row spelling: a tier word and the tab that follows it.
TIER_ROWS = ("fable\\t", "opus\\t", "sonnet\\t", "haiku\\t")
# The env-key spelling: the prefix of every ANTHROPIC_DEFAULT_<word>_MODEL key,
# spelled whole or built by hand-built concatenation.
TIER_KEY = "ANTHROPIC_DEFAULT_"


def test_the_tier_words_are_spelled_once():
    words, rows, keys = [], [], []
    for path in go_sources():
        if path.name.endswith("_test.go"):
            continue
        text = path.read_text()
        if text.count('"fable"') > 0 and path != TIER_DEFINITION:
            words.append(f"{path.relative_to(ROOT)} spells the word")
        if any(row in text for row in TIER_ROWS):
            rows.append(f"{path.relative_to(ROOT)} spells a picker row")
        if TIER_KEY in text and path != TIER_DEFINITION:
            keys.append(f"{path.relative_to(ROOT)} spells the env key")
    assert not words, (
        "the tier-word set is hand-spelled outside util/modelid (#520): "
        + "; ".join(words))
    assert not rows, (
        "a picker alias row is hand-spelled instead of built from "
        "modelid.TierWords (#539): " + "; ".join(rows))
    assert not keys, (
        "the tier env key is hand-spelled outside modelid.TierEnvKey "
        "(#539, #544): " + "; ".join(keys))
    text = TIER_DEFINITION.read_text()
    assert text.count('"fable"') == 1, (
        "the tier-word set's one definition is no longer spelled once in "
        f"{TIER_DEFINITION.relative_to(ROOT)} (#520)")
    assert TIER_KEY in text, (
        f"the tier env key's builder is no longer in {TIER_DEFINITION.relative_to(ROOT)} (#539)")


# #544: the context-window marker had one strip, TrimWindowMarker, and
# fourteen hand-written ones beside it, case-sensitive, plus first-'[' cuts that
# truncated an id's own brackets (vendor[beta] -> vendor). Every surface now
# names modelid.TrimWindowMarker (or modelid.WindowMarker to append it); this
# guard fails on the quoted marker, its regexp spelling or the first-'[' cut anywhere else outside
# tests and comment lines.
MARKER_SPELLINGS = ('"[1m]"', '"[1M]"', '"[", 2)', '\\[1m\\]')


def test_the_window_marker_is_spelled_once_issue_544():
    offenders = []
    for path in go_sources():
        if path.name.endswith("_test.go") or path == TIER_DEFINITION:
            continue
        for n, line in enumerate(path.read_text().splitlines(), 1):
            if line.lstrip().startswith("//"):
                continue
            if any(m in line for m in MARKER_SPELLINGS):
                offenders.append(f"{path.relative_to(ROOT)}:{n}")
    assert not offenders, (
        "the window marker is stripped or cut by hand instead of through "
        "modelid.TrimWindowMarker (#544): " + "; ".join(offenders))
    assert '"[1m]"' in TIER_DEFINITION.read_text(), (
        "the window marker's one spelling left util/modelid (#544)")


# Claude Code's own directory is built on paths.Home through
# paths.ClaudeHome: a raw $HOME join made it relative to the cwd when HOME
# was unset (#138), and each copy was one more place to change.
#
# Issue #1065: raw HOME can arrive in an earlier assignment or, for
# NormalizePluginIndex, as install.sh's "$HOME" argument. Joining either when
# HOME is unset can touch the caller's cwd. Both halves cover every ".claude"
# prefix, ".claude-profiles" included: the direct-read check matches the prefix,
# not a quoted whole, so a one-line read-and-join cannot slip past (#1076).
RAW_CLAUDE_HOME = re.compile(r'Getenv\("HOME"\),\s*"\.claude')
GETENV_HOME = re.compile(r'os\.Getenv\("HOME"\)')
# One name on the left of an assignment: the home a $HOME read can flow into.
ONE_NAME = re.compile(r'\w+')


def home_names(line):
    """Names line assigned the result of a raw $HOME read, index-matched.

    `home, profiles := filepath.Clean(os.Getenv("HOME")), dir` binds home and not
    profiles, and a read wrapped in a call binds too."""
    m = re.search(r'([\w.,\s]+?)\s*:?=(?!=)\s*(.+)', line)
    if not m or not GETENV_HOME.search(m.group(2)):
        return []
    names = [n.strip() for n in m.group(1).split(",")]
    parts = [p.strip() for p in m.group(2).split(",")]
    return [names[i] for i, part in enumerate(parts) if i < len(names) and GETENV_HOME.search(part)
            and ONE_NAME.fullmatch(names[i])]


def installer_home_names(lines):
    """Track the installer-supplied home in NormalizePluginIndex's prologue.

    install.sh forwards "$HOME" as homeDir; filepath.Clean alone turns an
    empty argument into '.', not an absolute path. Recognize the fallback
    before any join, rather than looking for a Go Getenv the caller never made.
    This is a check of the repair's prologue, not general Go dataflow analysis.
    """
    in_repair = False
    for n, line in enumerate(lines):
        if line.startswith("func NormalizePluginIndex("):
            in_repair = True
        elif line == "}":
            in_repair = False
        if not in_repair:
            continue
        bind = re.match(r'\s*(\w+)\s*,\s*\w+\s*:=\s*filepath\.Clean\(homeDir\)\s*,', line)
        if not bind:
            continue
        home = bind.group(1)
        fallback = [f"if !filepath.IsAbs({home}) {{", f"{home} = filepath.Clean(paths.Home())", "}"]
        if [line.strip() for line in lines[n + 1:n + 4]] != fallback:
            yield n, home


def raw_home_claude_joins(text):
    """Line numbers of .claude joins on raw HOME reads or installer input."""
    lines = text.splitlines()
    hits, assigned = set(), list(installer_home_names(lines))
    for n, line in enumerate(lines):
        if line.lstrip().startswith("//"):
            continue
        if RAW_CLAUDE_HOME.search(line):
            hits.add(n + 1)
        assigned += [(n, name) for name in home_names(line)]
    for n, name in assigned:
        joined = re.compile(r'Join\(\s*' + re.escape(name) + r'\s*,\s*"\.claude')
        for later in range(n + 1, len(lines)):
            if lines[later] == "}":  # End of the gofmt-formatted function.
                break
            if lines[later].lstrip().startswith("//"):
                continue
            if joined.search(lines[later]):
                hits.add(later + 1)
    return sorted(hits)


def assert_claude_home_is_built_once(root, sources):
    # util/paths owns Home and ClaudeHome: it is where the join is allowed.
    offenders = [f"{path.relative_to(root)}:{n}"
                 for path in sources
                 if not path.name.endswith("_test.go") and root / "util" / "paths" not in path.parents
                 for n in raw_home_claude_joins(path.read_text())]
    assert not offenders, (
        "~/.claude is joined on a raw $HOME instead of paths.ClaudeHome: "
        + "; ".join(offenders))


def test_claude_home_is_built_once():
    assert_claude_home_is_built_once(ROOT, go_sources())


# Revert one fix at a time in copies of the real sources. In particular, the
# installer mutation deletes only the fallback: there is no Getenv to restore.
@pytest.mark.parametrize("path, fixed, original", [
    pytest.param("cli/main.go",
                 '\tlegacyHome := filepath.Join(paths.Home(), ".claude-profiles")',
                 '\thome := os.Getenv("HOME")\n'
                 '\tlegacyHome := filepath.Join(home, ".claude-profiles")',
                 id="legacy-profile-home"),
    pytest.param("cli/main.go",
                 '\thome := paths.Home()\n'
                 '\tfor _, name := range []string{"known_marketplaces.json", "installed_plugins.json"} {\n'
                 '\t\tb, err := os.ReadFile(filepath.Join(paths.ClaudeHome(), "plugins", name))',
                 '\thome := os.Getenv("HOME")\n'
                 '\tfor _, name := range []string{"known_marketplaces.json", "installed_plugins.json"} {\n'
                 '\t\tb, err := os.ReadFile(filepath.Join(home, ".claude", "plugins", name))',
                 id="launch-plugin-index"),
    pytest.param("util/misc.go",
                 '\tif !filepath.IsAbs(home) {\n\t\thome = filepath.Clean(paths.Home())\n\t}\n',
                 '', id="installer-plugin-index"),
])
def test_claude_home_guard_rejects_source_reversion_issue_1065(tmp_path, path, fixed, original):
    source = (ROOT / path).read_text()
    assert source.count(fixed) == 1, f"update the reversion for {path}"
    candidate = tmp_path / path
    candidate.parent.mkdir(parents=True)
    candidate.write_text(source)
    assert_claude_home_is_built_once(tmp_path, [candidate])
    candidate.write_text(source.replace(fixed, original, 1))
    with pytest.raises(AssertionError, match=re.escape(path) + r":\d+") as caught:
        assert_claude_home_is_built_once(tmp_path, [candidate])
    print(caught.value.args[0])


RAW_HOME_SITES = {
    "installer repair with the fallback after the join": '''
func NormalizePluginIndex(homeDir, profileDir string) bool {
	home, profileRoot := filepath.Clean(homeDir), filepath.Clean(profileDir)
	plugins := filepath.Join(home, ".claude", "plugins")
	if !filepath.IsAbs(home) {
		home = filepath.Clean(paths.Home())
	}
}
''',
    "the same read cleaned where it is read": '''
	home, profileRoot := filepath.Clean(os.Getenv("HOME")), filepath.Clean(profileDir)
	plugins := filepath.Join(home, ".claude", "plugins")
''',
    "a direct read joined with .claude": '''
	plugins := filepath.Join(os.Getenv("HOME"), ".claude", "plugins")
''',
    "a direct read joined with .claude-profiles": '''
	legacy := filepath.Join(os.Getenv("HOME"), ".claude-profiles")
''',
}

EXEMPT_HOME_SHAPES = {
    "paths.ClaudeHome's one definition":
        'func ClaudeHome() string { return filepath.Join(Home(), ".claude") }\n',
    "paths.InstallerSpelling's raw read, joined on .config":
        'home := os.Getenv("HOME")\n\t\troot = home + "/.config"\n',
    "doctor's ZDOTDIR rc path, a display file no one migrates":
        'zdot = os.Getenv("HOME")\n\trcFile := filepath.Join(zdot, ".zshrc")\n',
    "doctor's ~ spelling of that path":
        'if home := os.Getenv("HOME"); home != "" {\n'
        '\t\tif rest, ok := strings.CutPrefix(rcFile, home+"/"); ok {\n',
    "a home resolved through the helper":
        'home := paths.Home()\n\tlegacyHome := filepath.Join(home, ".claude-profiles")\n',
    "the guard's own comment about a join":
        '\t// filepath.Join(home, ".claude") was the old shape\n',
}


@pytest.mark.parametrize("shape", sorted(RAW_HOME_SITES))
def test_a_raw_home_claude_join_is_named_issue_1065(shape):
    assert raw_home_claude_joins(RAW_HOME_SITES[shape]), f"{shape} is no longer named"


@pytest.mark.parametrize("shape", sorted(EXEMPT_HOME_SHAPES))
def test_a_legitimate_home_shape_stays_exempt_issue_1065(shape):
    assert raw_home_claude_joins(EXEMPT_HOME_SHAPES[shape]) == [], f"{shape} is named"


# Every ps pass goes through util.psCmd, which runs it under a deadline with
# a WaitDelay (REVIEW.md kind 16): a bare exec of ps can hang the launch on a
# stalled table read, as util/gc.go's overlay scan could.
BARE_PS = re.compile(r'exec\.Command(?:Context)?\([^)]*"ps"')
PS_HOME = ROOT / "util" / "hop.go"


def test_ps_runs_only_through_ps_cmd():
    offenders = [f"{path.relative_to(ROOT)}:{n}"
                 for path in go_sources()
                 if not path.name.endswith("_test.go") and path != PS_HOME
                 for n, line in enumerate(path.read_text().splitlines(), 1)
                 if BARE_PS.search(line)]
    assert not offenders, "ps is run outside util.psCmd: " + "; ".join(offenders)
    assert BARE_PS.search(PS_HOME.read_text()), "psCmd left util/hop.go"


# A profile's settings file names and the composed-or-not rule live in
# settingscompose (GeneratedFile, LayerFile, BaseFile, PolicyFile, ProfileLayer);
# cli and util spelled them out and decided the layer on their own.
SETTINGS_NAMES = (
    '"settings.profile.json"',
    '"settings.base.json"',
    '"cache", "settings.base.json"',
    '"settings.policy.json"',
)
SETTINGS_HOME = ROOT / "settingscompose" / "compose.go"


def test_the_settings_file_names_are_spelled_once():
    offenders = [f"{path.relative_to(ROOT)}:{n}"
                 for path in go_sources()
                 if not path.name.endswith("_test.go") and path != SETTINGS_HOME
                 for n, line in enumerate(path.read_text().splitlines(), 1)
                 if not line.lstrip().startswith("//") and any(m in line for m in SETTINGS_NAMES)]
    assert not offenders, (
        "a settings file name is spelled outside settingscompose: " + "; ".join(offenders))


# Whether a recorded pid is alive is read through proc.Probe, which names the
# EPERM answer (Unknown) instead of folding it into alive at some sites and
# gone at others; each caller then writes which way it reads Unknown.
# The probe is matched in every spelling Go offers for signal 0 — a literal
# or syscall.Signal(0), on one line or split over several, or os.Process's
# Signal — with comments stripped first, so a note quoting the old call is
# not a probe.
ZERO_SIGNAL = r'(?:0|syscall\.Signal\(\s*0\s*\))'
BARE_LIVENESS = re.compile(
    r'Kill\(\s*[^,()]+(?:\([^)]*\))?\s*,\s*' + ZERO_SIGNAL + r'\s*\)'
    r'|\.Signal\(\s*' + ZERO_SIGNAL + r'\s*\)')
GO_COMMENT = re.compile(r'/\*.*?\*/|//[^\n]*', re.S)
LIVENESS_HOME = ROOT / "util" / "proc" / "proc.go"


def bare_liveness(text):
    """Line numbers of the probes in Go source text, comments blanked."""
    code = GO_COMMENT.sub(lambda m: re.sub(r'[^\n]', ' ', m.group()), text)
    return [code.count("\n", 0, m.start()) + 1 for m in BARE_LIVENESS.finditer(code)]


def test_the_liveness_guard_reads_every_spelling():
    probes = ["syscall.Kill(pid, 0)", "syscall.Kill(int(p), syscall.Signal(0))",
              "syscall.Kill(pid,\n\t0)", "p.Signal(syscall.Signal(0))"]
    for probe in probes:
        assert bare_liveness("x := " + probe + "\n"), probe
    for quiet in ["x := y // was syscall.Kill(pid, 0)\n", "/* Kill(pid, 0) */\n",
                  "syscall.Kill(pid, syscall.SIGTERM)\n"]:
        assert not bare_liveness(quiet), quiet


def test_liveness_is_probed_only_through_proc():
    offenders = [f"{path.relative_to(ROOT)}:{n}"
                 for path in go_sources()
                 if not path.name.endswith("_test.go") and path != LIVENESS_HOME
                 for n in bare_liveness(path.read_text())]
    assert not offenders, "kill(pid, 0) outside proc.Probe: " + "; ".join(offenders)


# #539: the response-identity Key — id, stamp and turn joined on NULs — was
# spelled twice, writer and reader (shim's rowIdentity, quota's readRow),
# both citing #298 and flagged in #514's handoff as belonging to that fix.
# One builder, util.ResponseKey, owns the join; this guard fails on the
# turn's append spelled anywhere else (tests may join other keys on NULs,
# so they are not walked).
IDENTITY_TURN = '"\\x00" + turn'
IDENTITY_HOME = ROOT / "util" / "identity.go"


def test_the_response_identity_key_is_spelled_once():
    spelled = [path for path in go_sources()
               if not path.name.endswith("_test.go") and IDENTITY_TURN in path.read_text()]
    offenders = [str(path.relative_to(ROOT)) for path in spelled if path != IDENTITY_HOME]
    assert not offenders, (
        "the response-identity key is hand-spelled outside util.ResponseKey "
        f"(#539): {'; '.join(offenders)}")
    assert IDENTITY_HOME in spelled, (
        f"the response-identity key's one definition (#539) is no longer in "
        f"{IDENTITY_HOME.relative_to(ROOT)}")


# The ccusage export (`ccmorph-core usage-export`, quota/export.go) counts a
# receipt the way quota's month read does. Its two halves of that rule are
# util.ResponseKey (which response a row is) and quota's priceOf (billed,
# estimated or unpriced). This guard fails when either reader stops calling the
# one definition, which is how a second copy of the rule starts: a reader that
# prices or keys a row its own way, and the two totals drift apart.
RECEIPT_READERS = [ROOT / "quota" / "spend.go", ROOT / "quota" / "export.go"]


def test_quota_and_the_export_count_a_receipt_by_one_rule():
    for path in RECEIPT_READERS:
        text = path.read_text()
        for shared in ("util.ResponseKey(", "priceOf("):
            assert shared in text, (
                f"{path.relative_to(ROOT)} no longer counts through {shared[:-1]}: "
                "a second copy of the receipt-counting rule is the way quota and "
                "the export stop agreeing")
    export = RECEIPT_READERS[1].read_text()
    assert "costLimit" not in export and "EstimatedCost" not in export, (
        "quota/export.go prices a receipt by its own cost bound; priceOf owns it")
    # The export reads the store through the one reader the report and quota use.
    assert "shim.ReadUsageReceipts(" in export, "the export walks the store its own way"


# #521: the write-temp-then-rename dance — a temp in the target's own
# directory, written, closed, chmod'ed and renamed over the target, the temp
# removed on every failure — was hand-rolled beside the two exported
# AtomicWrites util and shim each kept: quota's reading and spend caches,
# settingscompose's projection, ctxwindow's conf rewrite, discovered tables
# and Restamp, and the launcher's log rotation. One definition,
# paths.AtomicWrite, owns it; util/paths is the leaf every writer reaches,
# since settingscompose and ctxwindow cannot import util (#423) and nothing
# below cli imports shim. These guards fail on a new hand-rolled copy in
# either spelling: a temp file belongs to that definition, or to the few
# writes that are not the dance.
TEMP_FILE = re.compile(r"os\.CreateTemp\(")
# The temp files that are not the dance, each with its reason.
NOT_THE_DANCE = {
    "shim/mask.go": "a masking key linked into place: the name only ever holds a whole key",
    "shim/sidecar.go": "a usage row's claim: hardlink or exclusive create, never a blind rename",
    "util/store.go": "configure's staged set: temps staged, then committed as one transaction",
    "util/migrate.go": "a streaming copy that verifies its hash before it renames",
    "util/adapterstart.go": "the adapter's readiness file, written by the child process",
    "cli/run_env.go": "the session env file: the temp is the file, nothing is replaced",
    "adapter/adapter_test.go": "a test's own stdio capture",
    # #539: the repair names itself here though the scanners cannot see its
    # write — it spells no CreateTemp and no WriteFile, only copyVerified and
    # a fixed-name temp — so the record, not the guard, carries its reason.
    "util/setup.go": "the history repair's verified copy (#205): streamed, hashed and read "
                     "back at a temp beside the store, then renamed over the store's link, so "
                     "the shared path always names a file — semantics AtomicWrite cannot "
                     "express, its guard never seeing the temp nor streaming the bytes",
}


def test_the_temp_then_rename_dance_is_spelled_once():
    home = ROOT / "util" / "paths" / "atomic.go"
    spelled = [path for path in go_sources() if TEMP_FILE.search(path.read_text())]
    offenders = [str(path.relative_to(ROOT)) for path in spelled
                 if path != home and path.relative_to(ROOT).as_posix() not in NOT_THE_DANCE]
    assert not offenders, (
        "a temp file is created outside paths.AtomicWrite (#521) and the writes "
        "that are not the dance (each named with its reason in NOT_THE_DANCE): "
        + "; ".join(offenders))
    assert home in spelled, (
        f"the temp-then-rename dance (#521) is no longer in {home.relative_to(ROOT)}")


# The dance's other spelling, without CreateTemp: a fixed-name temp written
# whole and renamed over its target — Restamp's, the last to move to
# paths.AtomicWrite. A production file that both writes with os.WriteFile and
# renames is either that dance or names itself here with its reason; a test
# file is fixture setup, not a writer.
WRITE_FILE = re.compile(r"os\.WriteFile\(")
RENAME = re.compile(r"os\.Rename\(")
# The writes and renames that are not the dance, each with its reason.
WRITES_AND_RENAMES = {
    "settingscompose/compose.go": "backup writes a unique stamped name directly and settle "
                                  "moves the pending file: neither replaces a file through a temp",
}


def test_a_fixed_temp_write_then_rename_is_spelled_nowhere():
    offenders = []
    for path in go_sources():
        if path.name.endswith("_test.go"):
            continue
        text = path.read_text()
        if WRITE_FILE.search(text) and RENAME.search(text) \
                and path.relative_to(ROOT).as_posix() not in WRITES_AND_RENAMES:
            offenders.append(str(path.relative_to(ROOT)))
    assert not offenders, (
        "a production file both writes with os.WriteFile and renames (#521): "
        "replacing a file through a fixed-name temp is the dance "
        "paths.AtomicWrite owns — the files that are not it are named with "
        "their reason in WRITES_AND_RENAMES: " + "; ".join(offenders))


# #523: the profile-root ladder ($CCMORPH_STATE_DIR, else $XDG_CONFIG_HOME,
# else ~/.config/ccmorph over the account home) was spelled three times — the
# launcher's copy complete, the probe's answering /.config/ccmorph with HOME
# unset and the adapter's a path relative to the cwd. It has one definition,
# paths.ProfileRoot over paths.Home; this guard fails on a new hand-spelled
# copy.
LADDER_RUNGS = ('os.Getenv("CCMORPH_STATE_DIR")', 'os.Getenv("XDG_CONFIG_HOME")')


def test_the_profile_root_ladder_is_spelled_once():
    home = ROOT / "util" / "paths" / "paths.go"
    offenders = []
    spelled = []
    for path in go_sources():
        rungs = [rung for rung in LADDER_RUNGS if rung in path.read_text()]
        if not rungs:
            continue
        spelled.append(path)
        if path != home:
            offenders.append(f"{path.relative_to(ROOT)}: {', '.join(rungs)}")
    assert not offenders, (
        "the profile-root ladder (#523) is hand-spelled outside util/paths "
        "(it is paths.ProfileRoot there, over paths.Home): " + "; ".join(offenders))
    assert home in spelled, (
        f"the profile-root ladder (#523) is no longer spelled in {home.relative_to(ROOT)}")


COPY = ("package shim\n\n"
        "func contains(xs []string, x string) bool { return false }\n"
        "func stateDir() string { return \"\" }\n"
        "func isFile(p string) bool { return false }\n")

def git(repo, *args):
    """Run git in the fixture checkout `repo`; a failure fails the test."""
    subprocess.run(["git", "-C", str(repo), *args], check=True, timeout=HANG_TIMEOUT)


def checkout(tmp_path):
    """A throwaway checkout with one commit, so a worktree can be added to it.

    `.claude/worktrees/` is ignored there as this repo ignores it."""
    repo = tmp_path / "repo"
    (repo / "shim").mkdir(parents=True)
    (repo / "shim" / "mask.go").write_text(
        "package shim\n\nfunc mask(s string) string { return s }\n")
    (repo / ".gitignore").write_text(".claude/worktrees/\n")
    git(repo, "init", "-q")
    # -f: the operator's global ignore rules must not decide this fixture's tree.
    git(repo, "add", "-f", "--", "shim/mask.go", ".gitignore")
    git(repo, "-c", "user.email=a@b", "-c", "user.name=a", "commit", "-q", "-m", "init")
    return repo


def add_sibling(repo, *flags, where=".claude/worktrees"):
    """A sibling session's worktree, as `git worktree add` makes one."""
    sibling = repo / where / "sibling"
    git(repo, "worktree", "add", "-q", "--detach", *flags, str(sibling))
    return sibling


# How git holds a copy: in the index, untracked, excluded by .git/info/exclude,
# or ignored by .gitignore. The walk reads it every way.
HOW = ["tracked", "untracked", "excluded", "gitignored"]


def place_copy(repo, copy, how):
    """Write the hand-written copy at `copy` and hold it as `how` says."""
    target = repo / copy
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_text(COPY)
    if how == "tracked":
        git(repo, "add", "-f", "--", copy)
    elif how == "excluded":
        with (repo / ".git" / "info" / "exclude").open("a") as f:
            f.write("/" + copy + "\n")
    elif how == "gitignored":
        with (repo / ".gitignore").open("a") as f:
            f.write(copy + "\n")


def assert_both_guards_fail(name):
    """Both guards raise, naming the copy at `name`."""
    file = re.escape(name)
    with pytest.raises(AssertionError, match=file + r": func contains\("):
        test_the_consolidated_helpers_are_not_hand_written_again()
    with pytest.raises(AssertionError, match=file + r": func isFile\("):
        test_the_file_predicates_are_defined_only_in_paths()


# GH-932: `checkout` and `add_sibling` build a throwaway repository through a
# dozen git children, each HANG_TIMEOUT (120 s) bounded; on the night gate's
# saturated host `git worktree add` and `commit` alone ran past the 60 s
# ceiling. Per-test headroom; the ceiling stays 60 s everywhere else (#892).
@pytest.mark.timeout(300)
@pytest.mark.parametrize("where", [".claude/worktrees", "vendor/worktrees"])
@pytest.mark.parametrize("flags", [[], ["--lock"]], ids=["unlocked", "locked"])
def test_a_sibling_worktree_copy_does_not_fail_the_guard(tmp_path, monkeypatch, flags, where):
    repo = checkout(tmp_path)
    add_sibling(repo, *flags, where=where)
    place_copy(repo, where + "/sibling/shim/sidecar.go", "untracked")
    monkeypatch.setattr(sys.modules[__name__], "ROOT", repo)
    # The #415 reproduction: a sibling session's in-flight copy; neither guard reads it.
    # Under .claude the walk skips the copy whole (#449); under vendor/worktrees
    # only sibling recognition (#415) keeps it out, so that row proves recognition.
    test_the_consolidated_helpers_are_not_hand_written_again()
    test_the_file_predicates_are_defined_only_in_paths()


# GH-932: the same git-built checkout, then both guards walk it — each git
# child is HANG_TIMEOUT (120 s) bounded and the night gate's saturated host
# stretched the setup past the 60 s ceiling. Per-test headroom, ceiling
# unchanged.
@pytest.mark.timeout(300)
@pytest.mark.parametrize("how", HOW)
def test_a_copy_this_tree_holds_still_fails_both_guards(tmp_path, monkeypatch, how):
    repo = checkout(tmp_path)
    # A sibling worktree beside the copy must not hide it.
    add_sibling(repo)
    place_copy(repo, "shim/reintroduced.go", how)
    monkeypatch.setattr(sys.modules[__name__], "ROOT", repo)
    assert_both_guards_fail("shim/reintroduced.go")


# A `.git` entry in the copy's own parent that git does not take for a worktree
# of this repository: an empty file, an empty directory, a gitfile pointing
# nowhere, or a repository of its own.
STRAY = ["file", "dir", "gitfile", "repo"]


@pytest.mark.parametrize("how", ["tracked", "untracked"])
@pytest.mark.parametrize("stray", STRAY)
def test_a_copy_beside_a_stray_git_entry_still_fails_both_guards(
        tmp_path, monkeypatch, stray, how):
    repo = checkout(tmp_path)
    place_copy(repo, "shim/reintroduced.go", how)
    marker = repo / "shim" / ".git"
    if stray == "file":
        marker.write_text("")
    elif stray == "dir":
        marker.mkdir()
    elif stray == "gitfile":
        marker.write_text("gitdir: " + str(tmp_path / "nowhere") + "\n")
    else:
        git(repo / "shim", "init", "-q")
    monkeypatch.setattr(sys.modules[__name__], "ROOT", repo)
    assert_both_guards_fail("shim/reintroduced.go")


@pytest.mark.parametrize("damage", ["emptied", "removed"])
def test_a_copy_in_a_worktree_git_cannot_open_still_fails_both_guards(
        tmp_path, monkeypatch, damage):
    repo = checkout(tmp_path)
    # Outside .claude, which the walk skips whole (#449); the git test is the
    # subject here.
    add_sibling(repo, where="vendor/worktrees")
    place_copy(repo, "vendor/worktrees/sibling/shim/sidecar.go", "untracked")
    sibling = repo / "vendor" / "worktrees" / "sibling"
    # Registered still, but git no longer finds a tree at its root.
    if damage == "emptied":
        (sibling / ".git").write_text("")
    else:
        (sibling / ".git").unlink()
    monkeypatch.setattr(sys.modules[__name__], "ROOT", repo)
    assert_both_guards_fail("vendor/worktrees/sibling/shim/sidecar.go")


def test_a_claude_tree_copy_does_not_fail_the_guard(tmp_path, monkeypatch):
    # A session's tree under .claude is not this tree's source, whether or not
    # git registers it (#449).
    repo = checkout(tmp_path)
    place_copy(repo, ".claude/worktrees/sibling/shim/sidecar.go", "untracked")
    monkeypatch.setattr(sys.modules[__name__], "ROOT", repo)
    test_the_consolidated_helpers_are_not_hand_written_again()
    test_the_file_predicates_are_defined_only_in_paths()


def test_a_go_file_created_after_a_walk_is_seen(tmp_path, monkeypatch):
    # The walk is not cached across calls: a copy that appears after the first
    # guard ran is read by the next one (#449).
    repo = checkout(tmp_path)
    monkeypatch.setattr(sys.modules[__name__], "ROOT", repo)
    test_the_consolidated_helpers_are_not_hand_written_again()
    place_copy(repo, "shim/late.go", "untracked")
    assert_both_guards_fail("shim/late.go")


# The Remote Control add-on is Python on a 3.8 floor and, until the two changes
# that deleted rc_route.py and profile_field, kept its own readers for two rules
# the Go core owns. The Go guards above cannot see those files, so a reader that
# came back in Python would come back unseen. These two walk the add-on instead.
#
# Both rules are asked of the core by word now (`ccmorph-core util rc-probe`,
# `... rc-conf`), so each guard bans the hand-rolled shape and nothing else: a
# signal-sending kill is not a probe, and a line a script reads for any reason
# other than a conf field is not a conf reader.
ADDON = ROOT / "addons" / "remote-control"

# `os.kill(pid, 0)` in every spelling: signal 0 is a probe, never a signal. The
# whole argument is matched loosely because a pid is written as `pid`,
# `int(pid)`, `data["pid"]` and `self.proc.pid` across these files; only the
# trailing `, 0)` makes it a probe.
PY_BARE_LIVENESS = re.compile(r'os\.kill\(\s*[^,]+?\s*,\s*0\s*\)')
PY_COMMENT = re.compile(r'#[^\n]*')
PY_DOCSTRING = re.compile(r'"""(?:[^\\]|\\.)*?"""|\'\'\'(?:[^\\]|\\.)*?\'\'\'', re.S)


def addon_sources():
    """The add-on's two commands, which have no .py extension, and any module
    beside them. Named by what they are, so a third command added later is
    walked without an edit here."""
    return sorted(p for p in ADDON.iterdir()
                  if p.is_file() and (p.suffix == ".py" or p.name.startswith("ccmorph-rc")))


def _code_only(text):
    """Python source with comments and docstrings blanked, newlines kept, so a
    line number still points at the line it came from and prose quoting a banned
    shape is not read as one."""
    blank = lambda m: re.sub(r'[^\n]', ' ', m.group())
    return PY_COMMENT.sub(blank, PY_DOCSTRING.sub(blank, text))


def py_bare_liveness(text):
    """Line numbers of the liveness probes in Python source text."""
    code = _code_only(text)
    return [code.count("\n", 0, m.start()) + 1 for m in PY_BARE_LIVENESS.finditer(code)]


def test_the_addon_liveness_guard_reads_every_spelling():
    for probe in ['os.kill(pid, 0)', 'os.kill(int(pid), 0)',
                  'os.kill(data["pid"], 0)', 'os.kill( self.proc.pid , 0 )']:
        assert py_bare_liveness("x = " + probe + "\n"), probe
    for quiet in ['x = y  # os.kill(pid, 0) was here\n',
                  '"""os.kill(pid, 0)"""\n',
                  'os.kill(pid, signal.SIGTERM)\n',          # a signal, not a probe
                  'os.kill(os.getpid(), sig)\n']:
        assert not py_bare_liveness(quiet), quiet


def test_addon_liveness_is_probed_only_through_the_core():
    offenders = [f"{path.relative_to(ROOT)}:{n}"
                 for path in addon_sources()
                 for n in py_bare_liveness(path.read_text())]
    assert not offenders, (
        "os.kill(pid, 0) in the Remote Control add-on: ask the core instead "
        "(`ccmorph-core util rc-probe <pid>`, which is util/proc.Probe), and say "
        "at the call site how that site reads \"unknown\": " + "; ".join(offenders))


# A conf field read by matching `<field>=` at the start of a line: the shape
# profile_field had. It took the first such line and stripped the value, so it
# read a conf the launch refuses (a CR, a line without '=', a duplicate key, a
# whitespace key) as if it were fine. profile.ParseConf is the one syntax; the
# add-on asks for it by word.
PY_CONF_READER = re.compile(
    r'\.startswith\(\s*(?:[A-Za-z_][A-Za-z0-9_]*|f?["\'][^"\']*["\'])\s*\+\s*["\']=["\']\s*\)'
    r'|\.startswith\(\s*f["\'][^"\']*\{[^}]+\}=["\']\s*\)')


def py_conf_readers(text):
    """Line numbers of the hand-rolled conf-field reads in Python source text."""
    code = _code_only(text)
    return [code.count("\n", 0, m.start()) + 1 for m in PY_CONF_READER.finditer(code)]


def test_the_addon_conf_guard_reads_every_spelling():
    for reader in ['if line.startswith(field + "="):',
                   "if line.startswith(field + '='):",
                   'if line.startswith("type" + "="):',
                   'if line.startswith(f"{field}="):']:
        assert py_conf_readers(reader + "\n"), reader
    for quiet in ['x = y  # line.startswith(field + "=")\n',
                  '"""line.startswith(field + \'=\')"""\n',
                  'if line.startswith("#"):\n',               # a comment line, not a field
                  'if name.startswith("rc-"):\n']:
        assert not py_conf_readers(quiet), quiet


def test_the_addon_reads_a_conf_only_through_the_core():
    offenders = [f"{path.relative_to(ROOT)}:{n}"
                 for path in addon_sources()
                 for n in py_conf_readers(path.read_text())]
    assert not offenders, (
        "a profile conf is read line by line in the Remote Control add-on: ask "
        "the core instead (`ccmorph-core util rc-conf <profile> <field>...`, "
        "which is profile.Read over profile.ParseConf, the launch's own "
        "syntax): " + "; ".join(offenders))


# A transcript's model — the model that names a session's warm prompt cache —
# has one reader, util.TranscriptModel. It keeps the owner rule's edges the three
# util readers share through transcriptModelOf (assistant type and role,
# non-sidechain, never Claude Code's "<synthetic>"), so a synthetic record names
# no session's model and a pick's warm option stays the last real turn's. This
# guard fails on a second read of the record's model outside util, whatever Go
# names the copy chose: the tell is the transcript record's own JSON shape
# (`message` carrying `model`) and the field read, not a Go identifier, so
# renaming the struct field does not hide the copy.
#
# shim/usagerow.go names each line's own model to attribute that line's usage to
# it — every line answers for itself, synthetic turns included — so it is a
# different rule, not this scan's second spelling. quota/export.go writes the
# ccusage export record; it reads no transcript.
TRANSCRIPT_MODEL_READ = re.compile(r"\bMessage\.Model\b")
TRANSCRIPT_RECORD_TAGS = ('json:"message"', 'json:"model"')
# The same record read through ordjson or a decoded map: the message object and
# the model key by name, whichever accessor the copy chooses.
TRANSCRIPT_MESSAGE_KEY = re.compile(r'Get\(\s*"message"\s*\)|\[\s*"message"\s*\]')
TRANSCRIPT_MODEL_KEY = re.compile(r'Get\(\s*"model"\s*\)|\[\s*"model"\s*\]')
TRANSCRIPT_MODEL_HOME = ROOT / "util" / "misc.go"
TRANSCRIPT_MODEL_OTHER_RULES = {
    "shim/usagerow.go": "it attributes each line's usage to the model that line names; "
                        "every line answers for itself, not the session's one model",
    "quota/export.go": "it writes a ccusage export record; it reads no transcript",
    "shim/usagetap.go": "it parses an HTTP SSE/JSON response body, not a transcript",
    "router/run.go": "it parses live claude stream-json stdout events (using util.SyntheticModel) "
                     "to distinguish pre-inference synthetic turns from real turns, not a transcript",
}


def transcript_model_scans(text):
    """Line numbers of a transcript record's model being read, comments blanked.

    A copy is the record's JSON shape — a `message` object carrying a `model`
    field, whatever the Go fields are called — or that field read by name."""
    code = GO_COMMENT.sub(lambda m: re.sub(r'[^\n]', ' ', m.group()), text)
    hits = [code.count("\n", 0, m.start()) + 1 for m in TRANSCRIPT_MODEL_READ.finditer(code)]
    if all(tag in code for tag in TRANSCRIPT_RECORD_TAGS):
        hits += [code.count("\n", 0, code.index(tag)) + 1 for tag in TRANSCRIPT_RECORD_TAGS]
    if TRANSCRIPT_MESSAGE_KEY.search(code) and TRANSCRIPT_MODEL_KEY.search(code):
        hits += [code.count("\n", 0, m.start()) + 1
                 for m in TRANSCRIPT_MODEL_KEY.finditer(code)]
    return sorted(set(hits))


def test_a_transcripts_model_is_scanned_only_through_util_issue_1147():
    offenders = []
    for path in go_sources():
        if path.name.endswith("_test.go"):
            continue
        rel = path.relative_to(ROOT).as_posix()
        if rel in TRANSCRIPT_MODEL_OTHER_RULES:
            continue
        offenders += [f"{rel}:{n}" for n in transcript_model_scans(path.read_text())]
    assert not offenders, (
        "a transcript's model is scanned outside util.TranscriptModel (#1147): "
        "read it through util's reader, which carries the owner rule's edges "
        "(assistant type and role, non-sidechain, never \"<synthetic>\"): "
        + "; ".join(offenders))
    assert "func TranscriptModel(" in TRANSCRIPT_MODEL_HOME.read_text(), (
        "util.TranscriptModel (#1147) is no longer in "
        f"{TRANSCRIPT_MODEL_HOME.relative_to(ROOT)}")


def test_the_router_asks_util_for_the_sessions_model_issue_1147():
    hook = (ROOT / "router" / "hook.go").read_text()
    assert "util.TranscriptModel(" in hook, (
        "router/hook.go no longer reads the session's model through "
        "util.TranscriptModel (#1147): a second transcript scan drops the "
        "owner rule's edges")
    assert not transcript_model_scans(hook), (
        "router/hook.go scans transcript lines for message.model itself (#1147)")


# The copy the guard must keep seeing, with its Go fields renamed: the JSON
# shape still names the transcript record (`message` carrying `model`), which
# is the tell that survives a rename. The fixture test plants it outside util
# and proves the walk fails.
UNFILTERED_TRANSCRIPT_MODEL_SCAN = '''
func sessionModel(path string) string {
	var e struct {
		Envelope struct {
			Value string `json:"model"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &e) == nil && e.Envelope.Value != "" {
		return e.Envelope.Value
	}
	return ""
}
'''


ACCESSOR_TRANSCRIPT_MODEL_SCAN = '''
func sessionModel(path string) string {
	v, _ := ordjson.Parse(line)
	msg, _ := v.Get("message")
	model, _ := msg.Get("model")
	return model.(string)
}
'''


def test_the_transcript_model_guard_sees_an_unfiltered_scan_issue_1147():
    assert transcript_model_scans(UNFILTERED_TRANSCRIPT_MODEL_SCAN), (
        "the guard no longer sees an unfiltered sessionModel scan (#1147)")
    assert transcript_model_scans(ACCESSOR_TRANSCRIPT_MODEL_SCAN), (
        "the guard no longer sees an accessor-style transcript-model scan (#1147)")
    for quiet in ["// e.Message.Model is not read by this walk\n",
                  'x := struct{ Message Role string `json:"message"` }{}\n',
                  'x := struct{ Model string `json:"model"` }{}\n']:
        assert not transcript_model_scans(quiet), quiet


def test_a_planted_transcript_model_scan_fails_the_guard_issue_1147(tmp_path, monkeypatch):
    repo = checkout(tmp_path)
    planted = repo / "router" / "hook.go"
    planted.parent.mkdir(parents=True)
    planted.write_text("package router\n\n" + UNFILTERED_TRANSCRIPT_MODEL_SCAN)
    monkeypatch.setattr(sys.modules[__name__], "ROOT", repo)
    with pytest.raises(AssertionError, match=r"router/hook\.go:\d+"):
        test_a_transcripts_model_is_scanned_only_through_util_issue_1147()


# #1290: curlFed gained the loopback --noproxy * guard in #1243 while reachDial
# kept its own exec.Command("curl", ...) and leaked the profile key to ambient
# proxies. One builder (util.curlCmd in util/fetch.go) owns every curl exec.
BARE_CURL_EXEC = re.compile(
    r'exec\.Command(?:Context)?\([^)]*"curl"\s*[,)]')


def bare_curl_execs(text):
    """Line numbers of exec.Command(\"curl\"...) calls, comments blanked."""
    if '"curl"' not in text:
        return []
    code = GO_COMMENT.sub(lambda m: re.sub(r'[^\n]', ' ', m.group()), text)
    return [code.count("\n", 0, m.start()) + 1 for m in BARE_CURL_EXEC.finditer(code)]


def test_curl_is_execd_only_through_curl_cmd_issue_1290():
    curl_home = ROOT / "util" / "fetch.go"
    offenders = [f"{path.relative_to(ROOT)}:{n}"
                 for path in go_sources()
                 if not path.name.endswith("_test.go") and path != curl_home
                 for n in bare_curl_execs(path.read_text())]
    assert not offenders, (
        'exec.Command("curl", ...) outside util.curlCmd (#1290 — route every '
        "curl exec through util.curlCmd so loopback targets always bypass "
        "ambient proxies): " + "; ".join(offenders))
    assert bare_curl_execs(curl_home.read_text()), (
        f"util.curlCmd is no longer in {curl_home.relative_to(ROOT)}")


def test_a_planted_curl_exec_fails_the_guard_issue_1290(tmp_path, monkeypatch):
    repo = checkout(tmp_path)
    planted = repo / "util" / "reach.go"
    planted.parent.mkdir(parents=True)
    planted.write_text('package util\nimport "os/exec"\nfunc f() { _ = exec.Command("curl", "http://127.0.0.1") }\n')
    monkeypatch.setattr(sys.modules[__name__], "ROOT", repo)
    with pytest.raises(AssertionError, match=r"util/reach\.go:3"):
        test_curl_is_execd_only_through_curl_cmd_issue_1290()


# GH-1767: the pure existence question — can this path be stat'ed at all? — was
# hand-spelled inline five times across shim/compact.go, shim/usagerow.go and
# util/sharedbridge.go as `if _, err := os.Stat(p); err == nil` (or err != nil),
# discarding both the FileInfo and the error. Its one definition is paths.Exists.
# A call that keeps an answer — reads the FileInfo, or distinguishes
# os.ErrNotExist — is not that question and keeps its os.Stat; the guard exempts
# those shapes. The sweep covers the issue's three files: the same inline shape
# still stands in the agentproxy, agyadapter, cli and ctxwindow packages, and
# converting them is beyond these issues; GH-1776's catalogue gate joins the ban.
STAT_EXISTS = re.compile(r'\b_,\s*err\s*:?=\s*os\.Stat\([^;]*\)\s*;\s*err\s*(?:==|!=)\s*nil')
STAT_EXISTS_FILES = ("shim/compact.go", "shim/usagerow.go", "util/sharedbridge.go", "shim/catalogue.go")


def stat_existence_checks(text):
    """Line numbers of discarded-answer os.Stat existence checks, comments blanked."""
    code = GO_COMMENT.sub(lambda m: re.sub(r'[^\n]', ' ', m.group()), text)
    return [code.count("\n", 0, m.start()) + 1 for m in STAT_EXISTS.finditer(code)]


def test_pure_existence_checks_go_through_paths_exists_issue_1767():
    offenders = [f"{rel}:{n}" for rel in STAT_EXISTS_FILES
                 for n in stat_existence_checks((ROOT / rel).read_text())]
    assert not offenders, (
        "a pure existence check is hand-spelled as a discarded os.Stat again in "
        "a file GH-1767 consolidated (it is paths.Exists; calls that inspect "
        "FileInfo or distinguish os.ErrNotExist keep their os.Stat): "
        + "; ".join(offenders))


STAT_EXISTS_SHAPES = {
    "the err != nil gate": "if _, err := os.Stat(base); err != nil {\n",
    "the err == nil gate": "if _, err := os.Stat(base); err == nil {\n",
    "a compound tail": "if _, err := os.Stat(tmp); err == nil && strings.Contains(b, p) {\n",
    "the assignment, not declaration": "_, err = os.Stat(p); err != nil\n",
}
STAT_EXISTS_EXEMPT = {
    "a call whose FileInfo is kept": "if info, err := os.Stat(path); err == nil {\n",
    "a call that reads the mode before the size":
        "if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {\n",
    "a call that distinguishes os.ErrNotExist":
        "if _, err := os.Stat(base); errors.Is(err, os.ErrNotExist) {\n",
    "a call that answers for anything but a missing path":
        "if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {\n",
    "paths.Exists's own definition":
        'func Exists(path string) bool { _, err := os.Stat(path); return err == nil }\n',
    "a comment quoting the old shape": "// if _, err := os.Stat(p); err == nil {\n",
}


@pytest.mark.parametrize("shape", sorted(STAT_EXISTS_SHAPES))
def test_the_stat_existence_guard_reads_every_shape_issue_1767(shape):
    assert stat_existence_checks(STAT_EXISTS_SHAPES[shape]), f"{shape} is no longer named"


@pytest.mark.parametrize("shape", sorted(STAT_EXISTS_EXEMPT))
def test_a_stat_call_that_keeps_its_answer_stays_exempt_issue_1767(shape):
    assert not stat_existence_checks(STAT_EXISTS_EXEMPT[shape]), f"{shape} is named"


@pytest.mark.parametrize("path, fixed, original", [
    pytest.param("shim/compact.go",
                 "\tif !paths.Exists(base) {\n\t\treturn\n\t}",
                 "\tif _, err := os.Stat(base); err != nil {\n\t\treturn\n\t}",
                 id="compact-background-base-gate"),
    pytest.param("shim/compact.go",
                 "\tif paths.Exists(base) {",
                 "\tif _, err := os.Stat(base); err == nil {",
                 id="usage-compact-main-base-gate"),
    pytest.param("shim/usagerow.go",
                 "\tif paths.Exists(marker) {",
                 "\tif _, err := os.Stat(marker); err == nil {",
                 id="migrate-old-spills-marker"),
    pytest.param("shim/usagerow.go",
                 "\tif paths.Exists(cursorPath) {",
                 "\tif _, err := os.Stat(cursorPath); err == nil {",
                 id="start-transcript-cursor"),
    pytest.param("util/sharedbridge.go",
                 "\t\tif paths.Exists(tmp) && strings.Contains(filepath.Base(tmp), BridgeScratchPrefix) {",
                 "\t\tif _, err := os.Stat(tmp); err == nil && strings.Contains(filepath.Base(tmp), BridgeScratchPrefix) {",
                 id="stop-if-ours-scratch-removal"),
])
def test_the_stat_existence_guard_rejects_a_reversion_issue_1767(tmp_path, path, fixed, original):
    source = (ROOT / path).read_text()
    assert source.count(fixed) == 1, f"update the reversion for {path}"
    candidate = tmp_path / path
    candidate.parent.mkdir(parents=True)
    candidate.write_text(source)
    assert not stat_existence_checks(candidate.read_text()), f"{path} already spells the ban"
    candidate.write_text(source.replace(fixed, original, 1))
    assert stat_existence_checks(candidate.read_text()), f"reverting {path} is not named"


# The calls GH-1767 deliberately left alone, as the tree holds them today: each
# keeps an answer paths.Exists would throw away. This fails on a tree that
# over-applied the sweep — a converted FileInfo or ErrNotExist call both drops
# the answer and vanishes from the file.
STAT_INSPECT_SITES = {
    "shim/compact.go": [
        "if info, err := os.Stat(path); err == nil {",
        "if _, err := os.Stat(base); errors.Is(err, os.ErrNotExist) {",
        "if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {",
    ],
    "shim/usagerow.go": [
        "if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {",
    ],
}


def test_the_stat_calls_that_keep_their_answer_are_untouched_issue_1767():
    for rel, spellings in STAT_INSPECT_SITES.items():
        text = (ROOT / rel).read_text()
        for spelling in spellings:
            assert spelling in text, (
                f"{rel} no longer spells `{spelling}`: GH-1767 consolidated only "
                "the discarded-answer checks; a call that inspects FileInfo or "
                "distinguishes os.ErrNotExist keeps its os.Stat")
            assert not stat_existence_checks(spelling + "\n"), spelling


def _go_function_body(source, name):
    """The top-level Go function or method `name`: its `func` line through the
    closing brace at column zero."""
    head = re.search(r"^func (?:\([^)]*\) )?" + re.escape(name) + r"\(", source, re.M)
    assert head, f"no top-level func {name}"
    return source[head.start():source.index("\n}\n", head.start()) + 3]


def assert_paths_site(path, func_name, fixed, original, issue):
    """The sweep site the issue left: the call stands once in the function, the pre-fix line gone."""
    body = _go_function_body((ROOT / path).read_text(), func_name)
    assert body.count(original) == 0, f"{path} {func_name} spells `{original}` again: {issue} replaced this site"
    assert body.count(fixed) == 1, f"{path} {func_name} no longer spells `{fixed}` exactly once: {issue} left it here"


# GH-1770 replaced eight hand-rolled os.Stat checks with paths.Exists,
# paths.IsDir and paths.IsFile: two policy gates in cli/context.go, two
# directory answers in cli/rm.go, a dangling-symlink home check in
# cli/doctor.go, a profile-template check in cli/main_help.go, checkPrereq's
# auth directory in util/bridgedriver.go and physDir's evaluated root in
# util/migrate.go. The table below is those eight sites and nothing wider:
# each replacement spelling must stand exactly once in its file and the
# pre-fix line must be gone from it. A call that keeps an answer — reads
# FileInfo, asks os.Lstat or distinguishes an error kind — kept its os.Stat
# because it asks a different question, but its text is not pinned here: the
# issue named the eight replacements, not a source policy over the files
# holding them.
@pytest.mark.parametrize("path, fixed, original, func_name", [
    pytest.param("cli/context.go",
                 '\tif !paths.Exists(l.policy) {\n\t\treturn "75", true',
                 '\tif _, err := os.Stat(l.policy); err != nil {\n\t\treturn "75", true',
                 "compactionPercent",
                 id="compaction-percent-policy-gate"),
    pytest.param("cli/context.go",
                 '\tif !paths.Exists(l.policy) {\n\t\tpolicyPct = "75"',
                 '\tif _, err := os.Stat(l.policy); err != nil {\n\t\tpolicyPct = "75"',
                 "contextEnv",
                 id="diagnostics-policy-gate"),
    pytest.param("cli/rm.go",
                 "\t\tif paths.IsDir(auth) {",
                 "\t\tif fi, err := os.Stat(auth); err == nil && fi.IsDir() {",
                 "removeProfileDir",
                 id="rm-auth-dir-removal"),
    pytest.param("cli/rm.go",
                 "\tif ok && paths.IsDir(oldA) {",
                 "\tif fi, err := os.Stat(oldA); ok && err == nil && fi.IsDir() {",
                 "mv",
                 id="mv-auth-dir-rename"),
    pytest.param("cli/doctor.go",
                 "\t\t\t\tif !paths.IsDir(p) {",
                 "\t\t\t\tif s, e := os.Stat(p); e != nil || !s.IsDir() {",
                 "doctor",
                 id="doctor-dangling-symlink-home"),
    pytest.param("cli/main_help.go",
                 "\t\tif paths.IsFile(p) {",
                 "\t\tif fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {",
                 "profileTemplate",
                 id="profile-template-regular-file"),
    pytest.param("util/bridgedriver.go",
                 "\tif !paths.IsDir(auth) {",
                 "\tif fi, err := os.Stat(auth); err != nil || !fi.IsDir() {",
                 "CheckPrereq",
                 id="check-prereq-auth-dir"),
    pytest.param("util/migrate.go",
                 "\tif !paths.IsDir(r) {",
                 "\tif fi, err := os.Stat(r); err != nil || !fi.IsDir() {",
                 "physDir",
                 id="physdir-evaluated-root"),
])
def test_the_eight_stat_replacements_stand_issue_1770(path, fixed, original, func_name):
    assert_paths_site(path, func_name, fixed, original, "GH-1770")


# GH-1774: these seven sites ask existence or symlink-ness and discard both
# answers — doctor's legacy profile-dirs gate (an Lstat compound-gated with
# two paths predicates on the same line), doctor's rc-hosts row, secureDirs'
# legacy-home migration gate, runInstaller's git-checkout gate,
# authDirQuiet's symlink gate (fi.Mode()&os.ModeSymlink spelled inline),
# migrateContextPaths' legacy-path gate, and indexOverNoContent's two-line
# Stat-then-IsDir tail. One definition each: paths.Lexists, paths.IsSymlink,
# paths.IsDir. The table is those seven sites and nothing wider: each
# replacement spelling must stand exactly once in its function and the
# pre-fix line must be gone from it.
@pytest.mark.parametrize("path, fixed, original, func_name", [
    pytest.param("cli/doctor.go",
                 '\tif !paths.Lexists(l.profileDirs) && paths.IsDir(legacy) && !paths.IsSymlink(legacy) {',
                 '\tif _, err := os.Lstat(l.profileDirs); err != nil && paths.IsDir(legacy) && !paths.IsSymlink(legacy) {',
                 "doctorVerb",
                 id="doctor-legacy-profiledirs-gate"),
    pytest.param("cli/doctor_env.go",
                 '\tif paths.Lexists(filepath.Join(l.dir, "rc-hosts")) {',
                 '\tif _, err := os.Lstat(filepath.Join(l.dir, "rc-hosts")); err == nil {',
                 "doctorEnvironment",
                 id="doctor-env-rc-hosts-gate"),
    pytest.param("cli/main.go",
                 '\tif paths.Lexists(legacyHome) {',
                 '\tif _, err := os.Lstat(legacyHome); err == nil {',
                 "secureDirs",
                 id="secure-dirs-legacy-home-gate"),
    pytest.param("cli/main_env.go",
                 '\t\tif paths.Lexists(filepath.Join(root, ".git")) {',
                 '\t\tif _, err := os.Lstat(filepath.Join(root, ".git")); err == nil {',
                 "runInstaller",
                 id="installer-git-checkout-gate"),
    pytest.param("cli/quota.go",
                 '\t\tif paths.IsSymlink(p) {',
                 '\t\tif fi, err := os.Lstat(p); err == nil && fi.Mode()&os.ModeSymlink != 0 {',
                 "authDirQuiet",
                 id="auth-dir-symlink-gate"),
    pytest.param("cli/run_window.go",
                 '\tif !slices.ContainsFunc(legacy, paths.Lexists) {',
                 '\t\tif _, err := os.Lstat(p); err == nil {',
                 "migrateContextPaths",
                 id="migrate-context-legacy-path-gate"),
    pytest.param("shim/usagearchive.go",
                 '\treturn paths.IsDir(dir)',
                 '\tinfo, err := os.Stat(dir)\n\treturn err == nil && info.IsDir()',
                 "indexOverNoContent",
                 id="index-over-no-content-dir-tail"),
])
def test_the_seven_lstat_replacements_stand_issue_1774(path, fixed, original, func_name):
    assert_paths_site(path, func_name, fixed, original, "GH-1774")


# The calls GH-1774 and GH-1776 left standing: each keeps an answer a predicate
# would throw away — a FileInfo read (secureDirs' symlink, homeBlocker's IsDir,
# linkGivesWay's compare) or an os.ErrNotExist distinction; an over-applied
# sweep drops the answer and the line with it. Catalogue's executable bit left
# this table when GH-1796 moved that question to paths.IsExecutable, a
# predicate that keeps exactly that answer; the GH-1796 table below pins its
# replacement spelling in place.
STAT_KEEPERS = {
    "cli/doctor.go": ["fi, err := os.Lstat(p)"],
    "cli/main.go": ["if fi, err := os.Lstat(active); err == nil {"],
    "shim/usagearchive.go": [
        'if _, err := os.Lstat(archivePath); !errors.Is(err, os.ErrNotExist) {',
        '_, dataErr := os.Stat(dir + ".jsonl")',
        '_, metaErr := os.Stat(dir + ".jsonl.idx")',
    ],
    "util/migrate.go": ["o, err := os.Stat(f)"],
}


def missing_spellings(text, spellings):
    """The pinned lines that are not in `text`, in order."""
    return [line for line in spellings if line not in text]


def test_the_answer_keeping_stat_calls_stay_untouched_issue_1774():
    for rel, spellings in STAT_KEEPERS.items():
        missing = missing_spellings((ROOT / rel).read_text(), spellings)
        assert not missing, (
            f"{rel} no longer spells {missing}: GH-1774 and GH-1776 consolidated "
            "only the discarded-answer checks the issues named; a call that "
            "inspects FileInfo or distinguishes os.ErrNotExist keeps its "
            "os.Lstat/os.Stat")


# A pinned line replaced by the predicate form it is not (the tabs of its line
# stay; the mutation replaces the pinned substring itself). `kept` is exactly a
# STAT_KEEPERS entry, so the guard must name it and only it.
@pytest.mark.parametrize("path, kept, over_applied", [
    pytest.param("cli/doctor.go",
                 "fi, err := os.Lstat(p)",
                 "exists := paths.Lexists(p)",
                 id="homeblocker-errnotexist-lstat"),
    pytest.param("cli/main.go",
                 "if fi, err := os.Lstat(active); err == nil {",
                 "if paths.Lexists(active) {",
                 id="secure-dirs-active-mode-read"),
    pytest.param("shim/usagearchive.go",
                 'if _, err := os.Lstat(archivePath); !errors.Is(err, os.ErrNotExist) {',
                 'if !paths.Lexists(archivePath) {',
                 id="index-over-no-content-errnotexist-gate"),
    pytest.param("shim/usagearchive.go",
                 '_, dataErr := os.Stat(dir + ".jsonl")',
                 'dataErr := paths.Exists(dir + ".jsonl")',
                 id="usage-rows-for-primary-pair"),
    pytest.param("util/migrate.go", "o, err := os.Stat(f)", "exists := paths.Exists(f)", id="link-gives-way-fileinfo-compare"),
])
def test_the_untouched_guard_rejects_an_over_applied_sweep_issue_1774(tmp_path, path, kept, over_applied):
    source = (ROOT / path).read_text()
    assert source.count(kept) == 1, f"update the mutation for {path}"
    assert not missing_spellings(source, STAT_KEEPERS[path]), f"{path} already lost a keeper"
    candidate = tmp_path / path
    candidate.parent.mkdir(parents=True)
    candidate.write_text(source.replace(kept, over_applied, 1))
    assert missing_spellings(candidate.read_text(), STAT_KEEPERS[path]) == [kept], (
        f"over-applying the sweep at {path} is not named")


# GH-1776: sameTarget was paths.SameFile spelled out a second time (name now
# banned in CONSOLIDATED, forwarder included); below, its callers and the strays.
@pytest.mark.parametrize("path, fixed, original, func_name", [
    ("util/history.go", '\tif paths.SameFile(from, to) {', '\tif sameTarget(from, to) {', "mergeHistory"),
    ("util/migrate.go", '\t\t\tcase d.Type()&fs.ModeSymlink != 0 && paths.SameFile(f, dest):', '\t\t\tcase d.Type()&fs.ModeSymlink != 0 && sameTarget(f, dest):', "migrateProjects"),
    ("util/migrate.go", '\t\t\t\tcase d.Type()&fs.ModeSymlink != 0 && paths.SameFile(f, dest):', '\t\t\t\tcase d.Type()&fs.ModeSymlink != 0 && sameTarget(f, dest):', "mergeParks"),
    ("util/setup.go", '\t\tcase paths.SameFile(hLink, hSrc):', '\t\tcase sameTarget(hLink, hSrc):', "setupProfile"),
    ("cli/doctor_completion.go", '\tif paths.SameFile(spelled, dir) {', '\twant, err := os.Stat(dir)\n\tif err != nil {\n\t\treturn ""\n\t}\n\tif same, err := os.Stat(spelled); err == nil && os.SameFile(same, want) {', "completionSpelling"),
    ("shim/catalogue.go", '\tif !paths.Exists(r.adapter) {', '\tif _, err := os.Stat(r.adapter); err != nil {', "ensure"),
    ("util/paths/usagestore.go", '\t\tif IsDir(strings.TrimSuffix(dayPath, ".jsonl")) {', '\t\tif info, err := os.Stat(strings.TrimSuffix(dayPath, ".jsonl")); err == nil && info.IsDir() {', "ReadUsageArchive"),
])
def test_the_same_target_callers_and_three_sites_stand_issue_1776(path, fixed, original, func_name):
    assert_paths_site(path, func_name, fixed, original, "GH-1776")


# GH-1780: the last five boolean questions in shim/ and util/ that spelled
# existence, directory-ness or symlink-ness out of os.Lstat/os.Stat with both
# answers discarded: indexOverNoContent's index-exists gate, writeLocked's two
# Mkdir-EEXIST-then-IsDir gates, migrateProjects' diverge-park symlink gate, and
# pruneEmpty's did-the-tree-go tail. One definition each: paths.Lexists,
# paths.IsDir, paths.IsSymlink — every predicate answers false exactly where the
# discarded Lstat/Stat answered an error, so the boolean each site computes is
# unchanged. The table is those five sites and nothing wider: each replacement
# spelling must stand exactly once in its function and the pre-fix line must be
# gone from it. Calls keeping an answer — usagearchive's ErrNotExist gate,
# dropRow's two-branch Lstat, compact's FileInfo reads — ask a different
# question and keep their os.Lstat/os.Stat.
@pytest.mark.parametrize("path, fixed, original, func_name", [
    pytest.param("shim/usagearchive.go",
                 '\tif !paths.Lexists(archivePath + ".idx") {',
                 '\tif _, err := os.Lstat(archivePath + ".idx"); err != nil {',
                 "indexOverNoContent",
                 id="index-over-no-content-idx-gate"),
    pytest.param("shim/sidecar.go",
                 '\t\tif !errors.Is(err, fs.ErrExist) || !paths.IsDir(base) {',
                 '\t\tif st, serr := os.Stat(base); !errors.Is(err, fs.ErrExist) || serr != nil || !st.IsDir() {',
                 "writeLocked",
                 id="sidecar-base-mkdir-eexist-gate"),
    pytest.param("shim/sidecar.go",
                 '\t\tif !errors.Is(err, fs.ErrExist) || !paths.IsDir(dir) {',
                 '\t\tif st, serr := os.Stat(dir); !errors.Is(err, fs.ErrExist) || serr != nil || !st.IsDir() {',
                 "writeLocked",
                 id="sidecar-dir-mkdir-eexist-gate"),
    pytest.param("util/migrate.go",
                 '\t\t\tif paths.IsSymlink(f) {',
                 '\t\t\tif li, err := os.Lstat(f); err == nil && li.Mode()&fs.ModeSymlink != 0 {',
                 "migrateProjects",
                 id="migrate-diverge-park-symlink-gate"),
    pytest.param("util/migrate.go",
                 '\treturn !paths.Lexists(root)',
                 '\t_, err := os.Lstat(root)\n\treturn err != nil',
                 "pruneEmpty",
                 id="prune-empty-tree-gone-tail"),
])
def test_the_five_lstat_replacements_stand_issue_1780(path, fixed, original, func_name):
    assert_paths_site(path, func_name, fixed, original, "GH-1780")


# GH-1785: the six boolean questions in ctxwindow/, router/, settingscompose/
# and agyadapter/ that still spelled existence, directory-ness or symlink-ness
# out of os.Stat/os.Lstat with both answers discarded: Migrate's state
# directory gate, migrateLocked's cache directory scan, Dispatch's cwd gate,
# hasPoolRegistry's pools.json gate, refuseSymlinks' linked-conf gate and
# syncExistingStrictAuthSymlinks' isolated-gemini-dir gate. One definition
# each: paths.IsDir, paths.Lexists, paths.Exists, paths.IsSymlink — every
# predicate answers false exactly where the discarded Stat/Lstat answered an
# error, so the boolean each site computes is unchanged. The table is those
# six sites and nothing wider: each replacement spelling must stand exactly
# once in its function and the pre-fix line must be gone from it. Calls
# keeping an answer — readPolicy's ErrNotExist branch, acp.go's ModTime and
# SameFile reads — ask a different question and keep their os.Stat/os.Lstat.
@pytest.mark.parametrize("path, fixed, original, func_name", [
    pytest.param("ctxwindow/migrate.go",
                 '\tif !paths.IsDir(state) {',
                 '\tif fi, err := os.Stat(state); err != nil || !fi.IsDir() {',
                 "MigrateCtx",
                 id="migrate-state-dir-gate"),
    pytest.param("ctxwindow/migrate.go",
                 '\t\t\tif paths.Lexists(c) {',
                 '\t\t\tif _, err := os.Lstat(c); err == nil {',
                 "migrateLocked",
                 id="migrate-locked-cache-dir-scan"),
    pytest.param("router/run.go",
                 '\tif !paths.IsDir(cwd) {',
                 '\tif fi, err := os.Stat(cwd); err != nil || !fi.IsDir() {',
                 "Dispatch",
                 id="dispatch-cwd-dir-gate"),
    pytest.param("router/pools.go",
                 '\treturn paths.Exists(poolsPath())',
                 '\t_, err := os.Stat(poolsPath())\n\treturn err == nil',
                 "hasPoolRegistry",
                 id="pools-registry-exists-gate"),
    pytest.param("settingscompose/compose.go",
                 '\t\tif paths.IsSymlink(join(profileDir, name)) {',
                 '\t\tif fi, err := os.Lstat(join(profileDir, name)); err == nil && fi.Mode()&os.ModeSymlink != 0 {',
                 "refuseSymlinks",
                 id="refuse-symlinks-linked-conf-gate"),
    pytest.param("agyadapter/acp.go",
                 '\tif !paths.Exists(geminiDir) {',
                 '\tif _, err := os.Stat(geminiDir); err != nil {',
                 "syncExistingStrictAuthSymlinks",
                 id="acp-isolated-gemini-dir-gate"),
])
def test_the_six_stat_replacements_stand_issue_1785(path, fixed, original, func_name):
    assert_paths_site(path, func_name, fixed, original, "GH-1785")


# The calls GH-1785 leaves standing: each keeps an answer a predicate would
# throw away — readPolicy distinguishes os.ErrNotExist from a replaced link,
# syncStrictAuthSymlinks reads FileInfo for ModTime and SameFile compares;
# an over-applied sweep drops the answer and the line with it.
STAT_KEEPERS_1785 = {
    "settingscompose/compose.go": [
        "if _, lerr := os.Lstat(policy); lerr != nil {",
    ],
    "agyadapter/acp.go": [
        "srcInfo, srcErr := os.Stat(src)",
        "if dstInfo, err := os.Lstat(dst); err == nil && dstInfo.Mode().IsRegular() && dstInfo.ModTime().After(srcInfo.ModTime()) {",
        "if freshSrc, serr := os.Stat(src); serr == nil && !freshSrc.ModTime().After(srcInfo.ModTime()) && os.SameFile(srcInfo, freshSrc) {",
    ],
}


def test_the_answer_keeping_stat_calls_stay_untouched_issue_1785():
    for rel, spellings in STAT_KEEPERS_1785.items():
        missing = missing_spellings((ROOT / rel).read_text(), spellings)
        assert not missing, (
            f"{rel} no longer spells {missing}: GH-1785 consolidated only the "
            "discarded-answer checks the issue named; a call that inspects "
            "FileInfo or distinguishes os.ErrNotExist keeps its "
            "os.Lstat/os.Stat")


# A pinned keeper replaced by the predicate form it is not (the tabs of its
# line stay; the mutation replaces the pinned substring itself). `kept` is
# exactly a STAT_KEEPERS_1785 entry, so the guard must name it and only it.
@pytest.mark.parametrize("path, kept, over_applied", [
    pytest.param("settingscompose/compose.go",
                 "if _, lerr := os.Lstat(policy); lerr != nil {",
                 "if !paths.Lexists(policy) {",
                 id="read-policy-errnotexist-lstat"),
    pytest.param("agyadapter/acp.go",
                 "srcInfo, srcErr := os.Stat(src)",
                 "srcErr := paths.Exists(src)",
                 id="sync-src-fileinfo-read"),
    pytest.param("agyadapter/acp.go",
                 "if dstInfo, err := os.Lstat(dst); err == nil && dstInfo.Mode().IsRegular() && dstInfo.ModTime().After(srcInfo.ModTime()) {",
                 "if paths.IsFile(dst) {",
                 id="sync-dst-modtime-read"),
    pytest.param("agyadapter/acp.go",
                 "if freshSrc, serr := os.Stat(src); serr == nil && !freshSrc.ModTime().After(srcInfo.ModTime()) && os.SameFile(srcInfo, freshSrc) {",
                 "if paths.Exists(src) {",
                 id="sync-fresh-src-samefile-read"),
])
def test_the_untouched_guard_rejects_an_over_applied_sweep_issue_1785(tmp_path, path, kept, over_applied):
    source = (ROOT / path).read_text()
    assert source.count(kept) == 1, f"update the mutation for {path}"
    assert not missing_spellings(source, STAT_KEEPERS_1785[path]), f"{path} already lost a keeper"
    candidate = tmp_path / path
    candidate.parent.mkdir(parents=True)
    candidate.write_text(source.replace(kept, over_applied, 1))
    assert missing_spellings(candidate.read_text(), STAT_KEEPERS_1785[path]) == [kept], (
        f"over-applying the sweep at {path} is not named")


# GH-1791: the eight boolean Lstat questions asking whether a name is itself a
# regular file — diagnostics' generated-settings gate, readActiveFile's
# active-file gate, projectPicker's .claude.json gate, setupDir's status-line
# unwire gate, readConf's profile-conf gate, findClipAuth's sign-in gate,
# ReadRelay's hop-request gate and storedSignin's .credentials.json gate — now
# ask paths.IsRegular, which answers false exactly where the discarded Lstat
# answered an error or a non-regular mode, so each site's boolean is unchanged.
# The table is those eight sites and nothing wider: each replacement spelling
# must stand exactly once in its function and the pre-fix line must be gone
# from it. Calls keeping an answer — keyapproval's exists-and-not-regular
# gate, usagerow's Stat FileInfo read, acp.go's ModTime compare — ask a
# different question and keep their os.Lstat/os.Stat.
@pytest.mark.parametrize("path, fixed, original, func_name", [
    pytest.param("cli/context.go",
                 '\tif !paths.IsRegular(settings) || !paths.IsFile(l.conf(name)) {',
                 '\tif fi, err := os.Lstat(settings); err != nil || !fi.Mode().IsRegular() || !paths.IsFile(l.conf(name)) {',
                 "diagnostics",
                 id="diagnostics-generated-settings-gate"),
    pytest.param("cli/launch_profile.go",
                 '\tif !paths.IsRegular(f) {',
                 '\tif fi, err := os.Lstat(f); err != nil || !fi.Mode().IsRegular() {',
                 "readActiveFile",
                 id="active-file-gate"),
    pytest.param("cli/run_setup.go",
                 '\tif !paths.IsRegular(filepath.Join(home, ".claude.json")) {',
                 '\tif fi, err := os.Lstat(filepath.Join(home, ".claude.json")); err != nil || !fi.Mode().IsRegular() {',
                 "projectPicker",
                 id="project-picker-claude-json-gate"),
    pytest.param("cli/run_setup.go",
                 '\t\tif paths.IsRegular(file) {',
                 '\t\tif fi, err := os.Lstat(file); err == nil && fi.Mode().IsRegular() {',
                 "setupDir",
                 id="setup-dir-statusline-unwire-gate"),
    pytest.param("profile/profile.go",
                 '\tif !paths.IsRegular(path) {',
                 '\tif fi, err := os.Lstat(path); err != nil || !fi.Mode().IsRegular() {',
                 "readConf",
                 id="read-conf-profile-file-gate"),
    pytest.param("quota/refresh.go",
                 '\t\tif !paths.IsRegular(p) {',
                 '\t\tif fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {',
                 "findClipAuth",
                 id="find-clip-auth-signin-gate"),
    pytest.param("util/relay.go",
                 '\tif !paths.IsRegular(path) {',
                 '\tif fi, err := os.Lstat(path); err != nil || !fi.Mode().IsRegular() {',
                 "ReadRelay",
                 id="read-relay-hop-request-gate"),
    pytest.param("util/token.go",
                 '\t\tif !paths.IsRegular(path) {',
                 '\t\tif fi, e := os.Lstat(path); e != nil || !fi.Mode().IsRegular() {',
                 "storedSignin",
                 id="stored-signin-credentials-gate"),
])
def test_the_eight_lstat_regular_replacements_stand_issue_1791(path, fixed, original, func_name):
    assert_paths_site(path, func_name, fixed, original, "GH-1791")


# GH-1796: the three boolean Stat questions asking whether a mode carries an
# exec bit — probeNudge's libexec-core gate, adapterStart's adapter-launch
# gate and adapterCommand's shebang-or-python pick — now ask
# paths.IsExecutable, which answers false exactly where the discarded Stat
# answered an error or a mode without an 0o111 bit, so each site's boolean is
# unchanged. The table is those three sites and nothing wider: each
# replacement spelling must stand exactly once in its function and the pre-fix
# line must be gone from it. adapter/adapter.go's syscall.Access X_OK check
# asks the effective uid, not mode bits, and keeps its call.
@pytest.mark.parametrize("path, fixed, original, func_name", [
    pytest.param("cli/context.go",
                 '\tif !paths.IsExecutable(bin) {',
                 '\tif fi, err := os.Stat(bin); err != nil || fi.Mode().Perm()&0o111 == 0 {',
                 "probeNudge",
                 id="probe-nudge-libexec-core-gate"),
    pytest.param("cli/run_env.go",
                 '\tif !paths.IsExecutable(bin) {',
                 '\tif fi, err := os.Stat(bin); err != nil || fi.Mode().Perm()&0o111 == 0 {',
                 "adapterStart",
                 id="adapter-start-libexec-core-gate"),
    pytest.param("shim/catalogue.go",
                 '\tif paths.IsExecutable(adapter) {',
                 '\tif st, err := os.Stat(adapter); err == nil && st.Mode()&0o111 != 0 {',
                 "adapterCommand",
                 id="adapter-command-shebang-or-python-pick"),
])
def test_the_three_stat_executable_replacements_stand_issue_1796(path, fixed, original, func_name):
    assert_paths_site(path, func_name, fixed, original, "GH-1796")
