"""The repository root is the surface a public launch shows (issue #21).

GitHub and common tools look for their files at the root — README, LICENSE,
CHANGELOG, AGENTS.md, the installer, Makefile, pytest.ini — and everything
else lives under docs/ or .github/. The guard sits on the repo's own
product/machine-local line (the .gitignore header): a name at the root that is
not gitignored is product and must be in the list; one that is gitignored
(`dist/` from `make release`, `rc-hosts`) is this machine's, not the surface.
REVIEW.md is on the surface because the nightly ledger promoter reads
`git show origin/main:REVIEW.md` — only the root path keeps the ledger alive.
"""
import re
import subprocess
from pathlib import Path

from support import HANG_TIMEOUT

ROOT = Path(__file__).resolve().parents[1]

LAUNCH_SURFACE = {
    "AGENTS.md", "CHANGELOG.md", "INTENT.md", "LICENSE", "Makefile", "README.md",
    "REVIEW.md",
    "install.sh", "pytest.ini", "pyproject.toml", "go.mod", "go.sum",
    "adapter", "agyadapter", "addons", "ordjson", "profile", "cli", "ctxwindow", "settingscompose", "assets", "bin", "cmd", "docs", "libexec", "scripts",
    "agentproxy", "netroute", "quirks", "quota", "rc", "router", "shim", "share", "tests", "translator", "util",
}


def test_root_holds_exactly_the_launch_surface_issue_21():
    visible = {p.name for p in ROOT.iterdir() if not p.name.startswith(".")}
    extra = sorted(visible - LAUNCH_SURFACE)
    # Gitignored names are machine-local build or tooling output, not shipped
    # surface; `git check-ignore --no-index` answers by pattern, not by what
    # happens to be tracked right now.
    if extra:
        proc = subprocess.run(
            ["git", "check-ignore", "--no-index", "--", *extra],
            cwd=ROOT, capture_output=True, text=True, timeout=HANG_TIMEOUT)
        stray = [n for n in extra if n not in proc.stdout.split()]
        assert not stray, f"root carries files outside the launch surface: {stray}"
    missing = sorted(LAUNCH_SURFACE - visible)
    assert not missing, f"launch-surface entries missing from the root: {missing}"
    # The two dot-directories are part of the surface even though a plain `ls`
    # hides them: GitHub reads .github/SECURITY.md and .github/CONTRIBUTING.md,
    # Claude Code reads .claude/CLAUDE.md.
    assert (ROOT / ".github").is_dir(), ".github/ is part of the launch surface"
    assert (ROOT / ".claude").is_dir(), ".claude/ holds the Claude Code project memory"


def test_the_pytest_dependencies_travel_with_the_repo():
    """conftest.py turns xdist on only once it is installed, and the install
    must not depend on memorized `--with` flags: a session that types
    `uv run python -m pytest tests/` without them otherwise runs 1300+
    spawn-bound cases serially — about four minutes against the 60 s ceiling
    pytest.ini states. The default `test` group in pyproject.toml is what makes
    any uv run carry them; CI's pip installs stay serial by design."""
    text = (ROOT / "pyproject.toml").read_text()
    assert 'default-groups = ["test"]' in text, \
        "the test group must be a uv default, or a bare uv run stays serial"
    for name in ("pytest", "pytest-timeout", "pytest-xdist"):
        assert f'"{name}"' in text, f'{name} must stay in the default test group'


def test_claude_project_memory_include_resolves_issue_21():
    """.claude/CLAUDE.md routes to AGENTS.md through a relative @-include; the
    include is the only line, and a path that stops resolving silently drops
    the project instructions from every Claude Code session in the repo."""
    memory = (ROOT / ".claude" / "CLAUDE.md").read_text().strip()
    assert memory.startswith("@"), "the project memory must be one @-include"
    target = (ROOT / ".claude" / memory[1:]).resolve()
    assert target.is_file(), f"@-include {memory[1:]!r} does not resolve"


def test_libexec_tracks_no_build_output():
    # libexec/ is filled by `make shim` and `make dist`; a committed binary
    # once shipped inside the v0.4.0 tag and every brew install.
    tracked = subprocess.run(
        ["git", "ls-files", "--", "libexec"], cwd=ROOT,
        capture_output=True, text=True, timeout=HANG_TIMEOUT).stdout.split()
    assert tracked == ["libexec/.gitkeep"], f"libexec/ tracks build output: {tracked}"


def _makefile_head():
    """The bytes rig reads when it decides where a `make` job runs."""
    return (ROOT / "Makefile").read_bytes()[:4096].decode("utf-8", "replace")


def test_the_makefile_declares_its_rig_needs_issue_1408():
    """rig turns `make X` into this checkout's Makefile and ships it to a pool
    node only when that file carries a `# rig-needs:` line in its first 4096
    bytes (harness bin/rig carried_needs). With none, every `rig run cpu -- make
    …` — the suite run a checkout dispatches off the interactive Mac — is pinned
    to the submitting Mac with "it runs here" (#1408). The line names the tools
    the targets exec; a name no node has parks the job at exit 75 instead of
    pinning it, which is why the line must track what the targets actually run."""
    declared = re.findall(r"^#\s*rig-needs:(.*)$", _makefile_head(), re.M)
    assert declared, (
        "Makefile carries no `# rig-needs:` line in its first 4096 bytes, so rig "
        "pins every `make` job to the submitting Mac (#1408)")
    assert declared[0].split() == ["go", "uv", "zsh", "curl"], (
        "Makefile's `# rig-needs:` must name the tools its targets exec, "
        f"got {declared[0].split()!r}")


def test_the_makefile_records_the_rig_needs_trade_issue_1408():
    """A declared tool no node has parks the job at exit 75 rather than pinning
    it to the caller, so the line is only safe with that trade written beside
    it: the next editor who adds a hard tool dependency knows what the cost is
    before naming it."""
    head = _makefile_head()
    marker = re.search(r"^#\s*rig-needs:.*$", head, re.M)
    assert marker, "the rig-needs line is missing; see test_the_makefile_declares_its_rig_needs_issue_1408"
    beside = head[marker.end():].split("\n\n")[0]
    assert "exit 75" in beside, (
        "the comment beside `# rig-needs:` must name the exit 75 trade a tool "
        "no node has costs, or the next editor cannot know it (#1408)")


SLIM_19_RETIRED_RC_VERBS = (
    "rc-conf",
    "rc-probe",
    "rc-bridge-refusal",
    "rc-edge-name",
    "rc-safe-part",
    "rc-start-tag",
    "rc-route-edge",
    "rc-switch-edge",
)

SLIM_19_PROC_RENAMES = {
    "procargs.go": "proc_args.go",
    "procargs_test.go": "proc_args_test.go",
    "proctable_darwin.go": "proc_table_darwin.go",
    "proctable_darwin_test.go": "proc_table_darwin_test.go",
    "proctable_other.go": "proc_table_other.go",
    "proctable_other_test.go": "proc_table_other_test.go",
    "proctable_test.go": "proc_table_test.go",
    "proctable_complete_test.go": "proc_table_complete_test.go",
}

SLIM_19_CITATION_FILES = (
    "tests/go_helper_dedup_test.py",
    "docs/ARCHITECTURE.md",
    "docs/entropy-progress.md",
    "rc/profile.go",
    "rc/profile_test.go",
    "util/bridgedriver.go",
)


def test_slim_19_retired_rc_helpers_removed():
    util = ROOT / "util"
    for name in ("rcrules.go", "rcrules_test.go"):
        assert not (util / name).exists(), f"util/{name} must be deleted"
    main_src = (util / "main.go").read_text()
    for verb in ("rc-conf", "rc-probe", "rc-bridge-refusal"):
        assert f'"{verb}"' not in main_src, f"util/main.go still registers {verb}"
    rcverbs = (ROOT / "agentproxy" / "rcverbs.go").read_text()
    for verb in SLIM_19_RETIRED_RC_VERBS:
        assert f'"{verb}"' not in rcverbs, f"agentproxy/rcverbs.go still registers {verb}"
    assert '"rc-proc-started"' in rcverbs, "agentproxy/rcverbs.go must keep rc-proc-started"
    assert "ScriptedPopen" not in (ROOT / "tests" / "support.py").read_text(), \
        "tests/support.py still defines ScriptedPopen"
    me = Path(__file__).resolve()
    for path in sorted((ROOT / "tests").rglob("*.py")):
        if path.resolve() == me:
            continue
        assert "ScriptedPopen" not in path.read_text(errors="replace"), \
            f"{path.relative_to(ROOT)} still references ScriptedPopen"


def test_slim_19_proc_filenames_renamed():
    util = ROOT / "util"
    for old, new in SLIM_19_PROC_RENAMES.items():
        assert (util / new).is_file(), f"util/{old} must be renamed to util/{new}"
        assert not (util / old).exists(), f"old util/{old} still exists"
    old_pattern = re.compile(
        r"\b(" + "|".join(re.escape(old) for old in SLIM_19_PROC_RENAMES) + r")\b")
    me = Path(__file__).resolve()
    offenders = []
    for base in (ROOT / "tests", ROOT / "docs"):
        for path in sorted(base.rglob("*")):
            if not path.is_file() or path.resolve() == me:
                continue
            if path.suffix not in {".py", ".md", ".sh", ".zsh"}:
                continue
            for lineno, line in enumerate(path.read_text(errors="replace").splitlines(), 1):
                match = old_pattern.search(line)
                if match:
                    offenders.append(f"{path.relative_to(ROOT)}:{lineno}: {match.group(0)}")
    assert not offenders, "old util proc filename citations remain: " + "; ".join(offenders)


def test_slim_19_citations_retargeted():
    for rel in SLIM_19_CITATION_FILES:
        path = ROOT / rel
        if rel == "util/bridgedriver.go" and not path.exists():
            path = ROOT / "util" / "bridge_driver.go"
        assert path.is_file(), f"citation file missing: {rel}"
        text = path.read_text(errors="replace")
        for verb in SLIM_19_RETIRED_RC_VERBS:
            assert verb not in text, f"{path.relative_to(ROOT)} still cites {verb}"
    bridge_test = ROOT / "util" / "bridgedriver_test.go"
    if not bridge_test.exists():
        bridge_test = ROOT / "util" / "bridge_driver_test.go"
    assert bridge_test.is_file(), "bridge driver test missing"
    bridge_test_src = bridge_test.read_text(errors="replace")
    assert "rc-conf" not in bridge_test_src and "runRCVerb" not in bridge_test_src, \
        "bridge driver test must call BridgeDriverForIn directly instead of rc-conf"
    arch = (ROOT / "docs" / "ARCHITECTURE.md").read_text(errors="replace")
    assert "BridgeCoreStamped" in arch and "BridgeDriverForIn" in arch, \
        "ARCHITECTURE must describe the in-process stamped bridge read"
    assert "rc.ReadProfile" in arch or "ReadProfile" in arch, \
        "ARCHITECTURE must name the remote-control profile reader"

