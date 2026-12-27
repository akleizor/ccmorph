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


# SLIM-18: util filenames are snake_case, with matched test files renamed too.
# The RC files are pinned at their old names; they must not be renamed.
UTIL_RENAMES_SLIM_18 = {
    "confs.go": "profile_confs.go",
    "gc.go": "stale_gc.go",
    "personanswers.go": "person_answers.go",
    "profilejson.go": "profile_json.go",
    "adapterstart.go": "adapter_start.go",
    "bridgedriver.go": "bridge_driver.go",
    "plugindriver.go": "plugin_driver.go",
    "envseconds.go": "env_seconds.go",
    "installstep.go": "install_step.go",
    "keyapproval.go": "key_approval.go",
    "launchenv.go": "launch_env.go",
    "modelblock.go": "model_block.go",
    "sharedbridge.go": "shared_bridge.go",
    "shareddaemon.go": "shared_daemon.go",
    "signinfiles.go": "signin_files.go",
    "skipnotice.go": "skip_notice.go",
    "ticketbudget.go": "ticket_budget.go",
}
UTIL_TEST_RENAMES_SLIM_18 = {
    "gc_test.go": "stale_gc_test.go",
    "gc_agentproxy_test.go": "stale_gc_agentproxy_test.go",
    "gc_darwin_test.go": "stale_gc_darwin_test.go",
    "gc_overlay_test.go": "stale_gc_overlay_test.go",
    "personanswers_test.go": "person_answers_test.go",
    "profilejson_test.go": "profile_json_test.go",
    "adapterstart_test.go": "adapter_start_test.go",
    "bridgedriver_test.go": "bridge_driver_test.go",
    "plugindriver_test.go": "plugin_driver_test.go",
    "envseconds_test.go": "env_seconds_test.go",
    "installstep_test.go": "install_step_test.go",
    "keyapproval_test.go": "key_approval_test.go",
    "launchenv_test.go": "launch_env_test.go",
    "modelblock_test.go": "model_block_test.go",
    "modelblock_mapping_test.go": "model_block_mapping_test.go",
    "sharedbridge_test.go": "shared_bridge_test.go",
    "shareddaemon_test.go": "shared_daemon_test.go",
    "signinfiles_test.go": "signin_files_test.go",
    "skipnotice_test.go": "skip_notice_test.go",
    "ticketbudget_test.go": "ticket_budget_test.go",
}
FROZEN_UTIL_SLIM_18 = (
    "hop.go", "rc.go", "edge.go", "rcrules.go", "procargs.go",
    "proctable_darwin.go", "proctable_other.go",
)


def test_util_tidy_filenames_slim_18():
    util = ROOT / "util"
    renames = {**UTIL_RENAMES_SLIM_18, **UTIL_TEST_RENAMES_SLIM_18}
    for old, new in renames.items():
        assert (util / new).is_file(), f"SLIM-18: util/{old} must exist as util/{new}"
        assert not (util / old).exists(), f"SLIM-18: old util/{old} still exists"
    for frozen in FROZEN_UTIL_SLIM_18:
        assert (util / frozen).is_file(), f"#1991-frozen util/{frozen} must stay in place"
        assert frozen not in renames, f"#1991-frozen util/{frozen} must not be renamed"
    assert sorted(util.glob("proctable_*.go")), "#1991 proctable_*.go files must stay"


def test_util_tidy_citations_retargeted_slim_18():
    old_names = sorted({
        Path(name).stem for name in (*UTIL_RENAMES_SLIM_18, *UTIL_TEST_RENAMES_SLIM_18)
    })
    pattern = re.compile(r"\b(" + "|".join(re.escape(n) for n in old_names) + r")\.go\b")
    me = Path(__file__).resolve()
    offenders = []
    for base in (ROOT / "tests", ROOT / "docs"):
        for path in sorted(base.rglob("*")):
            if not path.is_file() or path.resolve() == me:
                continue
            if path.suffix not in {".py", ".zsh", ".sh", ".md"}:
                continue
            for n, line in enumerate(path.read_text(errors="replace").splitlines(), 1):
                match = pattern.search(line)
                if match:
                    offenders.append(f"{path.relative_to(ROOT)}:{n}: {match.group(0)}")
    assert not offenders, "SLIM-18 left old util filename citations: " + "; ".join(offenders)
