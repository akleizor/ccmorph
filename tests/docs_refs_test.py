"""Tracked Markdown docs must cite live repo paths, tests, and Go symbols without line numbers.

Cite a Go method as `Type.method` (`pkg/file.go`) or `Type.method` in `pkg/file.go`.

Exempt:
- CHANGELOG.md and REVIEW.md (release/review history)
- Fenced code blocks (example commands/snippets)
- Sections headed with 'Historical' (past design notes)
"""
import json
import os
import re
import subprocess
from dataclasses import dataclass
from collections.abc import Iterator
from pathlib import Path

import pytest

from support import HANG_TIMEOUT

ROOT = Path(__file__).resolve().parents[1]
EXEMPT_FILES = {"CHANGELOG.md", "REVIEW.md"}

# Backticked Go Test* or Python/zsh test_* function names.
TEST_NAME_RE = re.compile(r"`((?:Test[A-Z][A-Za-z0-9_]+|test_[a-z0-9_]+))`")

# Non-test identifiers that start with Test/test_ in docs (e.g. Go stdlib or example slugs).
NON_TEST_LITERALS = {"TestMain"}


def _live_repo_files(root: Path) -> Iterator[Path]:
    result = subprocess.run(
        ["git", "ls-files", "--cached", "--others", "--exclude-standard", "-z"],
        cwd=root, capture_output=True, text=True, timeout=HANG_TIMEOUT,
    )
    if result.returncode == 0:
        paths = (root / p for p in set(result.stdout.split("\0")) if p)
    else:
        def walk():
            for directory, dirs, files in os.walk(root):
                dirs[:] = [d for d in dirs if not d.startswith(".")]
                yield from (Path(directory) / name for name in files)
        paths = walk()
    yield from (p for p in paths if p.is_file()
                and not any(part.startswith(".") for part in p.relative_to(root).parts))


def _index_live_tests(root: Path) -> tuple[set[str], set[str]]:
    go_tests: set[str] = set()
    py_zsh_tests: set[str] = set()
    for p in _live_repo_files(root):
        if p.name.endswith("_test.go"):
            text = p.read_text(encoding="utf-8", errors="ignore")
            go_tests.update(re.findall(r"^func (Test[A-Z][A-Za-z0-9_]+)\(", text, re.M))
        elif p.parts[len(root.parts)] == "tests":
            if p.suffix == ".py":
                text = p.read_text(encoding="utf-8", errors="ignore")
                py_zsh_tests.update(re.findall(r"^\s*def (test_[a-z0-9_]+)\(", text, re.M))
            elif p.suffix == ".zsh":
                text = p.read_text(encoding="utf-8", errors="ignore")
                py_zsh_tests.update(re.findall(r"^(test_[a-z0-9_]+)\(\)", text, re.M))
    return go_tests, py_zsh_tests


def _live_markdown_lines(text: str) -> Iterator[tuple[int, str]]:
    fence = ""
    hist_level: int | None = None

    for lineno, line in enumerate(text.splitlines(), 1):
        marker = re.match(r"(`{3,}|~{3,})(.*)$", line.strip())
        if fence:
            if marker and marker[1].startswith(fence) and not marker[2]:
                fence = ""
            continue
        if marker:
            fence = marker[1]
            continue

        heading = re.match(r"^(#{1,6})\s+(.*)$", line)
        if heading:
            level = len(heading.group(1))
            if hist_level is not None and level <= hist_level:
                hist_level = None
            if hist_level is None and re.search(r"\bhistorical\b", heading.group(2), re.I):
                hist_level = level
        if hist_level is None:
            yield lineno, line


def _scan_markdown_text(
    rel_doc: str,
    text: str,
    root: Path,
    go_tests: set[str],
    py_zsh_tests: set[str],
) -> list[str]:
    findings: list[str] = []
    for lineno, line in _live_markdown_lines(text):
        for m in REPO_PATH_RE.finditer(line):
            rel = m.group(1)
            if "*" in rel or "<" in rel:
                continue
            if not (root / rel).exists():
                findings.append(f"{rel_doc}:{lineno}: missing path `{rel}`")

        for m in TEST_NAME_RE.finditer(line):
            name = m.group(1)
            if name in NON_TEST_LITERALS:
                continue
            if name.startswith("Test") and name not in go_tests:
                findings.append(f"{rel_doc}:{lineno}: missing Go test `{name}`")
            elif name.startswith("test_") and name not in py_zsh_tests:
                findings.append(f"{rel_doc}:{lineno}: missing Python/zsh test `{name}`")

    return findings


def _tracked_markdown(root: Path) -> list[str]:
    out = subprocess.run(
        ["git", "ls-files", "--", "*.md"],
        cwd=root,
        capture_output=True,
        text=True,
        check=True,
        timeout=HANG_TIMEOUT,
    )
    return [line for line in out.stdout.splitlines() if line and line not in EXEMPT_FILES]


# --- Import-boundary table guard -------------------------------------------------
# The "Import boundaries" tier table in docs/ARCHITECTURE.md and the component
# list in .go-arch-lint.yml must name exactly the same Go packages, and every
# table package must still exist on disk. A package that joins or leaves a tier
# in one file but not the other is caught here.

ARCH_YML_REL = ".go-arch-lint.yml"
ARCH_DOC_REL = "docs/ARCHITECTURE.md"
ARCH_HEADING = "### Import boundaries"


def _arch_lint_section(text: str, section: str) -> str:
    match = re.search(rf"^{section}:\s*$\n((?:^[ \t].*\n|^\n|^#.*\n)*)", text + "\n", re.M)
    assert match, f"{ARCH_YML_REL}: no {section} section"
    return match[1]


def _lint_packages(text: str) -> tuple[dict[str, str], set[tuple[str, str]]]:
    """component package -> component name, plus glob components (name, prefix)."""
    body = _arch_lint_section(text, "components")
    pkg_comp: dict[str, str] = {}
    globs: set[tuple[str, str]] = set()
    for comp, block in re.findall(r"^  ([\w-]+):\n    in:\n((?:      - .*\n)+)", body, re.M):
        for p in re.findall(r"^      - (\S+)\s*$", block, re.M):
            pkg_comp[p] = comp
    for comp, val in re.findall(r"^  ([\w-]+):\n    in: (\S.*)$", body, re.M):
        for item in (v.strip("[] ") for v in val.split(",")):
            if not item:
                continue
            if item.endswith("/**"):
                globs.add((comp, item[: -len("/**")] + "/"))
            else:
                pkg_comp[item] = comp
    parsed = set(pkg_comp.values()) | {comp for comp, _ in globs}
    headers = set(re.findall(r"^  ([\w-]+):", body, re.M))
    assert parsed and parsed == headers, f"{ARCH_YML_REL}: could not parse components {headers - parsed}"
    return pkg_comp, globs


# Repo roots follow the import-boundary source of truth, including glob packages.
_packages, _globs = _lint_packages((ROOT / ARCH_YML_REL).read_text(encoding="utf-8"))
_path_roots = {p.split("/", 1)[0] for p in (*_packages, *(p for _, p in _globs))}
_path_roots |= {"docs", "tests", "scripts", "addons", "share"}
REPO_PATH_RE = re.compile(
    r"`((?:" + "|".join(re.escape(p) for p in sorted(_path_roots))
    + r")/[\w./-]+(?:\.(?:go|py|zsh|sh|md|json|yml|tsv)))`"
)


def _lint_deps(text: str) -> dict[str, set[str]]:
    """per-component mayDependOn grant sets from .go-arch-lint.yml."""
    body = _arch_lint_section(text, "deps")
    deps = {
        comp: {n.strip() for n in names.split(",") if n.strip()}
        for comp, names in re.findall(
            r"^  ([\w-]+):\n    mayDependOn: \[([^\]]*)\]", body, re.M
        )
    }
    headers = set(re.findall(r"^  ([\w-]+):", body, re.M))
    assert deps.keys() == headers, f"{ARCH_YML_REL}: could not parse deps for {headers - deps.keys()}"
    return deps


def _expand_pkg_token(token: str) -> list[str]:
    m = re.match(r"^(.*)\{([^}]*)\}$", token)
    if m:
        return [f"{m.group(1)}{part}" for part in m.group(2).split(",")]
    return [token]


def _parse_table_rows(doc_text: str) -> list[tuple[list[str], str]]:
    """(packages, May-import cell) per row of the Import boundaries table."""
    lines = doc_text.splitlines()
    start = next((i for i, l in enumerate(lines) if l.strip() == ARCH_HEADING), None)
    if start is None:
        return []
    rows: list[tuple[list[str], str]] = []
    seen_table = False
    for line in lines[start + 1 :]:
        stripped = line.strip()
        if not stripped.startswith("|"):
            if seen_table:
                break
            continue
        seen_table = True
        if set(stripped) <= set("-:| "):
            continue
        cells = [c.strip() for c in stripped.strip("|").split("|")]
        if len(cells) < 3:
            continue
        pkgs = [t for tok in re.findall(r"`([^`]+)`", cells[1]) for t in _expand_pkg_token(tok)]
        if pkgs:
            rows.append((pkgs, cells[2]))
    return rows


def _grant_findings(
    rows: list[tuple[list[str], str]],
    pkg_comp: dict[str, str],
    lint_globs: set[tuple[str, str]],
    deps: dict[str, set[str]],
) -> list[str]:
    """Exact comparison: each row's May-import cell lists backticked component
    names and nothing else, and must equal the mayDependOn set the row's
    component holds in .go-arch-lint.yml. A component with no `deps` entry
    grants nothing; the cell then reads `none`. Unknown names and missing
    grants both fail — no prose is parsed and no row is skipped."""
    comps = set(pkg_comp.values()) | {c for c, _ in lint_globs}

    def comp_of(pkg: str) -> str | None:
        if pkg in pkg_comp:
            return pkg_comp[pkg]
        hits = {c for c, prefix in lint_globs if pkg.startswith(prefix)}
        return hits.pop() if len(hits) == 1 else None

    findings: list[str] = []
    for pkgs, cell in rows:
        claimed: set[str] = set()
        unknown: list[str] = []
        if cell.strip().lower() != "none":
            for tok in re.findall(r"`([^`]+)`", cell):
                if tok in comps:
                    claimed.add(tok)
                else:
                    unknown.append(tok)
            for tok in re.findall(r"[A-Za-z][\w-]*", re.sub(r"`[^`]*`", " ", cell)):
                if tok in comps:
                    claimed.add(tok)
                else:
                    unknown.append(tok)
        for tok in sorted(set(unknown)):
            findings.append(f"{pkgs[0]}: May-import column cites unknown grant `{tok}`")
        for pkg in pkgs:
            comp = comp_of(pkg)
            if comp is None:
                continue  # already flagged by the coverage check
            allowed = deps.get(comp, set())
            if claimed == allowed:
                continue
            for label, names, tail in (
                ("cites", claimed - allowed, f"which {ARCH_YML_REL} does not grant to {comp}"),
                ("misses", allowed - claimed, f"which {ARCH_YML_REL} grants to {comp}"),
            ):
                if names:
                    cited = ", ".join(f"`{c}`" for c in sorted(names))
                    findings.append(f"{pkg}: May-import column {label} {cited}, {tail}")
    return findings


def _check_import_boundaries(
    root: Path, yml_text: str | None = None, doc_text: str | None = None
) -> list[str]:
    if yml_text is None:
        yml_text = (root / ARCH_YML_REL).read_text(encoding="utf-8", errors="ignore")
    if doc_text is None:
        doc_text = (root / ARCH_DOC_REL).read_text(encoding="utf-8", errors="ignore")

    pkg_comp, lint_globs = _lint_packages(yml_text)
    deps = _lint_deps(yml_text)
    components = set(pkg_comp.values()) | {comp for comp, _ in lint_globs}
    unknown_components = (deps.keys() | set().union(*deps.values())) - components
    assert not unknown_components, f"{ARCH_YML_REL}: deps references unknown components {unknown_components}"
    rows = _parse_table_rows(doc_text)
    if not rows:
        raise RuntimeError(f"{ARCH_DOC_REL}: no '{ARCH_HEADING}' table parsed")

    findings: list[str] = []
    table_pkgs = [p for pkgs, _ in rows for p in pkgs]
    covered_prefixes = {prefix for _, prefix in lint_globs}
    for pkg in sorted(set(table_pkgs)):
        if pkg not in pkg_comp and not any(pkg.startswith(p) for p in covered_prefixes):
            findings.append(
                f"{pkg}: in the ARCHITECTURE.md table but not covered by any {ARCH_YML_REL} component"
            )
        pkg_dir = root / pkg
        if not any(
            p.name.endswith(".go") and not p.name.endswith("_test.go")
            for p in pkg_dir.glob("*.go")
        ):
            findings.append(f"{pkg}: table package directory has no non-test Go files")
    for pkg, comp in sorted(pkg_comp.items()):
        if pkg not in set(table_pkgs) and not any(pkg.startswith(p) for p in covered_prefixes):
            findings.append(
                f"{pkg}: covered by {ARCH_YML_REL} component {comp!r} but missing from the ARCHITECTURE.md table"
            )
    for comp, prefix in sorted(lint_globs):
        if not any(p.startswith(prefix) for p in table_pkgs):
            findings.append(
                f"{comp}: glob component `{prefix}**` covers no package in the ARCHITECTURE.md table"
            )
    findings.extend(_grant_findings(rows, pkg_comp, lint_globs, deps))
    return sorted(set(findings))


def test_import_boundaries_table_matches_arch_lint():
    problems = _check_import_boundaries(ROOT)
    assert not problems, "import-boundary table and .go-arch-lint.yml disagree:\n  " + "\n  ".join(problems)


def test_import_boundaries_guard_self_test(tmp_path):
    for pkg in ("netroute", "util", "extra/pkg", "cmd/testdata/fakedriver"):
        (tmp_path / pkg).mkdir(parents=True)
        (tmp_path / pkg / "code.go").write_text("package pkg\n", encoding="utf-8")
    (tmp_path / "docs").mkdir()

    yml = (
        "components:\n"
        "  leaf:\n"
        "    in:\n"
        "      - netroute\n"
        "  mid:\n"
        "    in: util\n"
        "  extra:\n"
        "    in: extra/pkg\n"
        "  fixture:\n"
        "    in: cmd/testdata/**\n"
        "deps:\n"
        "  leaf:\n"
        "    mayDependOn: [leaf]\n"
        "  mid:\n"
        "    mayDependOn: [leaf]\n"
        "  extra:\n"
        "    mayDependOn: [leaf, mid]\n"
    )
    doc = "\n".join(
        [
            ARCH_HEADING,
            "",
            "| Tier | Packages | May import |",
            "|---|---|---|",
            "| leaf | `netroute` | `leaf`, `mystery` |",
            "| mid | `util` | `leaf` |",
            "| extra | `extra/pkg` | `leaf` |",
            "| ghost | `ghost/pkg` | `leaf` |",
            "| fixture | `cmd/testdata/fakedriver` | `mid` |",
            "",
            "### Next section",
        ]
    )

    got = _check_import_boundaries(tmp_path, yml_text=yml, doc_text=doc)
    assert got == [
        # a component with no deps entry grants nothing; the fixture row still claims
        "cmd/testdata/fakedriver: May-import column cites `mid`, which"
        " .go-arch-lint.yml does not grant to fixture",
        # a grant present in the yml but missing from the row
        "extra/pkg: May-import column misses `mid`, which .go-arch-lint.yml grants to extra",
        "ghost/pkg: in the ARCHITECTURE.md table but not covered by any"
        " .go-arch-lint.yml component",
        "ghost/pkg: table package directory has no non-test Go files",
        # a name no component owns is never ignored
        "netroute: May-import column cites unknown grant `mystery`",
    ], got

    # the clean table this fixture describes passes with no findings
    clean = "\n".join(
        [
            ARCH_HEADING,
            "",
            "| Tier | Packages | May import |",
            "|---|---|---|",
            "| leaf | `netroute` | `leaf` |",
            "| mid | `util` | `leaf` |",
            "| extra | `extra/pkg` | `leaf`, `mid` |",
            "| fixture | `cmd/testdata/fakedriver` | none |",
            "",
            "### Next section",
        ]
    )
    assert _check_import_boundaries(tmp_path, yml_text=yml, doc_text=clean) == []


def test_tracked_markdown_cites_only_existing_paths_and_tests():
    go_tests, py_zsh_tests = _index_live_tests(ROOT)
    assert go_tests and py_zsh_tests, "failed to index live test names"

    findings: list[str] = []
    for rel in _tracked_markdown(ROOT):
        doc = ROOT / rel
        if not doc.is_file():
            continue
        findings.extend(
            _scan_markdown_text(rel, doc.read_text(encoding="utf-8", errors="ignore"), ROOT, go_tests, py_zsh_tests)
        )
    assert not findings, "stale doc references found:\n  " + "\n  ".join(findings)


@pytest.mark.parametrize("inventory_commands", [
    pytest.param((), id="walk-synthetic-tree"),
    pytest.param((("init", "-q"), ("add", ".")), id="git-tracked-and-untracked"),
])
def test_live_test_index_uses_visible_existing_inventory(tmp_path, inventory_commands):
    (tmp_path / "tests").mkdir()
    (tmp_path / ".hidden").mkdir()
    (tmp_path / "live_test.go").write_text("package sample\nfunc TestLive() {}\n")
    (tmp_path / "gone_test.go").write_text("package sample\nfunc TestGone() {}\n")
    (tmp_path / ".hidden/hidden_test.go").write_text("package sample\nfunc TestHidden() {}\n")
    for command in inventory_commands:
        subprocess.run(["git", *command], cwd=tmp_path, check=True,
                       capture_output=True, timeout=HANG_TIMEOUT)
    (tmp_path / "gone_test.go").unlink()
    (tmp_path / "tests/live_test.py").write_text("def test_live(): pass\n")
    (tmp_path / "tests/live_test.zsh").write_text("test_live_shell() {}\n")

    assert _index_live_tests(tmp_path) == ({"TestLive"}, {"test_live", "test_live_shell"})


def test_docs_refs_guard_self_test(tmp_path):
    (tmp_path / "pkg").mkdir()
    (tmp_path / "pkg/real.go").write_text("package pkg\n", encoding="utf-8")
    (tmp_path / "docs").mkdir()
    (tmp_path / "docs/real.md").write_text("# Real\n", encoding="utf-8")

    go_tests = {"TestRealGuard"}
    py_zsh_tests = {"test_real_case"}

    doc = "\n".join([
        "# Live doc",
        "Valid path `docs/real.md` and valid tests `TestRealGuard`, `test_real_case`.",
        "Broken path `docs/missing.md`.",
        "Broken Go test `TestMissingGuard`.",
        "Broken Python test `test_missing_case`.",
        "```sh",
        "Ignored inside fence: `docs/fenced_missing.md` `TestFencedMissing`",
        "```",
        "## Historical notes",
        "Ignored historical `docs/old.md` and `TestOldGone`.",
        "## Back to live",
        "Caught again: `tests/gone_test.py`.",
    ])

    got = _scan_markdown_text("docs/sample.md", doc, tmp_path, go_tests, py_zsh_tests)
    assert got == [
        "docs/sample.md:3: missing path `docs/missing.md`",
        "docs/sample.md:4: missing Go test `TestMissingGuard`",
        "docs/sample.md:5: missing Python/zsh test `test_missing_case`",
        "docs/sample.md:12: missing path `tests/gone_test.py`",
    ]


# Use Go's parser so grouped declarations, receivers, comments, and build tags
# do not need a second grammar in Python. Parse sources without building them.
GO_SYMBOL_INDEXER = r'''
package main

import (
    "encoding/json"
    "go/ast"
    "go/parser"
    "go/token"
    "os"
    "path/filepath"
    "strconv"
    "strings"
)

func receiverName(expr ast.Expr) string {
    switch recv := expr.(type) {
    case *ast.Ident:
        return recv.Name
    case *ast.StarExpr:
        return receiverName(recv.X)
    case *ast.IndexExpr:
        return receiverName(recv.X)
    case *ast.IndexListExpr:
        return receiverName(recv.X)
    }
    return ""
}

func main() {
    var paths []string
    if err := json.NewDecoder(os.Stdin).Decode(&paths); err != nil {
        panic(err)
    }
    packages := map[string]map[string]bool{}
    methods := map[string][]string{}
    imports := map[string][]string{}
    files := token.NewFileSet()
    for _, path := range paths {
        file, err := parser.ParseFile(files, path, nil, parser.SkipObjectResolution)
        if err != nil {
            panic(err)
        }
        dir := filepath.ToSlash(filepath.Dir(path))
        if packages[dir] == nil {
            packages[dir] = map[string]bool{}
        }
        test := strings.HasSuffix(path, "_test.go")
        name := file.Name.Name
        if test {
            name = strings.TrimSuffix(name, "_test")
        }
        if packages[name] == nil {
            packages[name] = map[string]bool{}
        }
        add := func(nameOfSymbol string) {
            packages[dir][nameOfSymbol] = true
            packages[name][nameOfSymbol] = true
        }
        for _, imp := range file.Imports {
            if imp.Name != nil {
                imports[path] = append(imports[path], imp.Name.Name)
            } else if imported, err := strconv.Unquote(imp.Path.Value); err == nil {
                imports[path] = append(imports[path], filepath.Base(imported))
            }
        }
        for _, decl := range file.Decls {
            switch d := decl.(type) {
            case *ast.FuncDecl:
                if !test || (d.Recv == nil && strings.HasPrefix(d.Name.Name, "Test")) {
                    add(d.Name.Name)
                }
                if d.Recv != nil {
                    if recv := receiverName(d.Recv.List[0].Type); recv != "" {
                        methods[path] = append(methods[path], recv+"."+d.Name.Name)
                    }
                }
            case *ast.GenDecl:
                if test {
                    continue
                }
                for _, spec := range d.Specs {
                    switch s := spec.(type) {
                    case *ast.TypeSpec:
                        add(s.Name.Name)
                    case *ast.ValueSpec:
                        for _, ident := range s.Names {
                            add(ident.Name)
                        }
                    }
                }
            }
        }
    }
    if err := json.NewEncoder(os.Stdout).Encode(map[string]any{
        "packages": packages, "methods": methods, "imports": imports,
    }); err != nil {
        panic(err)
    }
}
'''

CODE_SPAN_RE = re.compile(r"(?<!`)(`+)(?!`)(.+?)(?<!`)\1(?!`)")
GO_REFERENCE_RE = re.compile(
    r"(?:(?:(?P<pkg>[\w/-]+)|\(\*(?P<recv>[A-Za-z_]\w*)\))\.)?"
    r"(?P<name>[A-Za-z_]\w*)(?P<call>\([^`]*\))?"
)
# A bare word is ambiguous unless it has an internal case transition (or is
# written as a call). Package qualifiers give us a stronger signal.
GO_MIXED_CASE_RE = re.compile(r"[a-z0-9][A-Z]|[A-Z]{2}[a-z]")
NON_GO_LITERALS = {
    # Claude Code hooks, tools, settings, and picker state.
    "SessionStart", "SessionEnd", "PreToolUse", "SubagentStop", "UserPromptSubmit",
    "SendMessage", "bypassPermissions", "availableModels", "autoCompactWindow",
    "effortLevel", "modelSettings", "disableAllHooks", "mcpServers", "statusLine",
    "updatedInput", "installLocation", "installPath", "modelOverrides",
    "modelPicker", "additionalModelOptionsCache", "effectiveWindow",
    # Wire/schema keys and a test-data example.
    "functionCall", "sessionId", "requestId", "mayDependOn", "A123456(7)",
    # Go language names and standard library fields, not repository declarations.
    "init", "min", "TestMain", "ReadHeaderTimeout",
}
# File extensions validated by REPO_PATH_RE (or root scripts like install.sh);
# `<pkg>.<ext>` without a call is a filename, not a Go package-qualified symbol.
FILE_EXTENSIONS = {"go", "py", "zsh", "sh", "md", "json", "yml", "tsv"}


LINE_RANGE = r"[0-9]+(?:-[0-9]+)?"
COLON_LINE_REF = rf":{LINE_RANGE}(?:,{LINE_RANGE})*"
COLON_LINE_REF_RE = re.compile(COLON_LINE_REF)
PATH_LINE_REF_RE = re.compile(
    rf"(?<![\w./-])(?P<path>[\w./-]+)(?:{COLON_LINE_REF}|#L[0-9]+(?:-L[0-9]+)?)(?![\w-])"
)


def _bare_line_ref_findings(rel_doc: str, text: str, root: Path) -> list[str]:
    findings = []
    for lineno, line in _live_markdown_lines(text):
        refs = []
        for match in PATH_LINE_REF_RE.finditer(line):
            path = match["path"].lstrip("/")
            if "/" in path or re.search(r"\.[A-Za-z][\w-]*$", path) or (root / path).is_file():
                refs.append((match.start(), match[0]))
        for span in CODE_SPAN_RE.finditer(line):
            ref = span[2].strip()
            if COLON_LINE_REF_RE.fullmatch(ref):
                refs.append((span.start(), ref))
        findings.extend(
            f"{rel_doc}:{lineno}: cite a file and symbol instead of `{ref}`"
            for _, ref in sorted(refs)
        )
    return findings


def test_tracked_markdown_has_no_bare_line_refs():
    findings = []
    for rel in _tracked_markdown(ROOT):
        doc = ROOT / rel
        if doc.is_file():
            findings.extend(_bare_line_ref_findings(rel, doc.read_text(encoding="utf-8"), ROOT))
    assert not findings, "bare line references found:\n  " + "\n  ".join(findings)


def test_bare_line_ref_guard_self_test(tmp_path):
    doc = "\n".join([
        "Valid: `cli/run.go`, `runSession`, `127.0.0.1:1`, and [section](cli/run.go#overview).",
        "Invalid: cli/run.go:12 and cli/run.go:12-34.",
        "Invalid: `:701` and `:701-714`.",
        "Invalid: `cli/run.go:12 runSession` and `cli/run.go:461`.",
        "Invalid: [foo](cli/run.go#L12) and cli/run.go#L12-L34.",
        "```sh",
        "Ignored fence: cli/run.go:1 and `:2`.",
        "```",
        "## Historical notes",
        "Ignored history: [foo](cli/run.go#L2) and `cli/run.go:2 runSession`.",
    ])
    assert _bare_line_ref_findings("docs/sample.md", doc, tmp_path) == [
        f"docs/sample.md:{lineno}: cite a file and symbol instead of `{ref}`"
        for lineno, ref in [
            (2, "cli/run.go:12"), (2, "cli/run.go:12-34"),
            (3, ":701"), (3, ":701-714"),
            (4, "cli/run.go:12"), (4, "cli/run.go:461"),
            (5, "cli/run.go#L12"), (5, "cli/run.go#L12-L34"),
        ]
    ]


@dataclass(frozen=True)
class GoSymbols:
    packages: dict[str, set[str]]
    methods: dict[str, set[str]]
    imports: dict[str, set[str]]


def _index_go_symbols(root: Path, paths: list[str], work: Path) -> GoSymbols:
    program = work / "index.go"
    program.write_text(GO_SYMBOL_INDEXER, encoding="utf-8")
    result = subprocess.run(
        ["go", "run", str(program)],
        cwd=root,
        input=json.dumps(paths),
        capture_output=True,
        text=True,
        timeout=HANG_TIMEOUT,
    )
    assert result.returncode == 0, f"Go symbol index failed:\n{result.stderr}"
    index = json.loads(result.stdout)
    return GoSymbols(**{
        kind: {key: set(names) for key, names in entries.items()}
        for kind, entries in index.items()
    })


def _scan_go_references(
    rel_doc: str, text: str, symbols: GoSymbols, live: set[str] | None = None,
) -> list[str]:
    packages = symbols.packages
    if live is None:
        live = set().union(*packages.values())
    findings = []
    for lineno, line in _live_markdown_lines(text):
        spans = list(CODE_SPAN_RE.finditer(line))
        citations = {
            symbol.start(): file[2]
            for symbol, file in zip(spans, spans[1:])
            if file[2].endswith(".go") and REPO_PATH_RE.fullmatch(file[0])
            and re.fullmatch(r"\s+(?:in\s+|\()", line[symbol.end():file.start()])
        }
        for span in spans:
            code = span[2].strip()
            if code in NON_GO_LITERALS:
                continue
            ref = GO_REFERENCE_RE.fullmatch(code)
            if not ref:
                continue
            pkg, recv, name, call = ref.group("pkg", "recv", "name", "call")
            if pkg and not call and name in FILE_EXTENSIONS:
                continue
            # A receiver-qualified citation must resolve in its cited file, not
            # merely share a name with some other method. Imported package
            # qualifiers (e.g. strings.HasPrefix) are not receivers.
            cited_file = citations.get(span.start())
            if cited_file and (recv or (pkg and pkg not in packages and
                                       pkg not in symbols.imports.get(cited_file, ()))):
                if f"{recv or pkg}.{name}" in symbols.methods.get(cited_file, ()):
                    continue
                findings.append(f"{rel_doc}:{lineno}: missing Go method `{code}` in `{cited_file}`")
                continue
            if pkg is not None:
                if pkg not in packages or name in packages[pkg]:
                    continue
            elif recv is None and (name in NON_GO_LITERALS or name in live or (
                not call and ("_" in name or not GO_MIXED_CASE_RE.search(name))
            )):
                continue
            findings.append(f"{rel_doc}:{lineno}: missing Go symbol `{code}`")
    return findings


def test_tracked_markdown_cites_only_existing_go_symbols(tmp_path):
    raw_go = subprocess.run(
        ["git", "ls-files", "--cached", "--others", "--exclude-standard", "--", "*.go"],
        cwd=ROOT,
        capture_output=True,
        text=True,
        check=True,
        timeout=HANG_TIMEOUT,
    ).stdout.splitlines()
    live_go = sorted({p for p in raw_go if (ROOT / p).is_file()})
    symbols = _index_go_symbols(ROOT, live_go, tmp_path)
    assert symbols.packages, "failed to index live Go symbols"
    live = set().union(*symbols.packages.values())
    findings = []
    for rel in _tracked_markdown(ROOT):
        doc = ROOT / rel
        if doc.is_file():
            findings.extend(_scan_go_references(rel, doc.read_text(encoding="utf-8"), symbols, live))
    assert not findings, "stale Go references found:\n  " + "\n  ".join(findings)


def test_go_references_guard_self_test(tmp_path):
    (tmp_path / "util/pkg").mkdir(parents=True)
    (tmp_path / "util/pkg/symbols.go").write_text('''package pkg
const LiveConstant = 1
var (
    LiveVariable, OtherVariable = 1, 2
)
type (
    Statusline struct{}
)
func (s *Statusline) UnwireStatusline() {}
func normalizeGeminiSignatures() {}
''', encoding="utf-8")
    (tmp_path / "util/pkg/symbols_test.go").write_text('''package pkg_test
func TestLiveGuard() {}
func testOnlyHelper() {}
''', encoding="utf-8")
    symbols = _index_go_symbols(tmp_path, ["util/pkg/symbols.go", "util/pkg/symbols_test.go"], tmp_path)
    doc = "\n".join([
        "Live: `normalizeGeminiSignatures`, `UnwireStatusline()`, `util/pkg.UnwireStatusline`,",
        "`pkg.LiveConstant`, `pkg.LiveVariable`, `pkg.OtherVariable`, `pkg.Statusline`, `pkg.TestLiveGuard`,",
        "`pkg.sh`, `util/pkg.go`, `pkg.json`.",
        "Stale: `normalizeSignatures`, `unwireStatusLine`, `pkg.MissingFunc`, `testOnlyHelper`.",
        "```go",
        "Ignored code: `pkg.FencedMissing`.",
        "```",
        "## Historical notes",
        "Ignored history: `pkg.OldMissing`.",
        "## Live again",
        "Stale call: `pkg.MissingFunc(arg)`.",
        "Live: `Statusline.UnwireStatusline` (`util/pkg/symbols.go`).",
        "Live: `(*Statusline).UnwireStatusline()` in `util/pkg/symbols.go`.",
        "Wrong receiver: `oldStatusline.UnwireStatusline` in `util/pkg/symbols.go`.",
        "Wrong file: `Statusline.UnwireStatusline` in `util/pkg/symbols_test.go`.",
    ])
    assert _scan_go_references("sample.md", doc, symbols) == [
        "sample.md:4: missing Go symbol `normalizeSignatures`",
        "sample.md:4: missing Go symbol `unwireStatusLine`",
        "sample.md:4: missing Go symbol `pkg.MissingFunc`",
        "sample.md:4: missing Go symbol `testOnlyHelper`",
        "sample.md:11: missing Go symbol `pkg.MissingFunc(arg)`",
        "sample.md:14: missing Go method `oldStatusline.UnwireStatusline` in `util/pkg/symbols.go`",
        "sample.md:15: missing Go method `Statusline.UnwireStatusline` in `util/pkg/symbols_test.go`",
    ]
