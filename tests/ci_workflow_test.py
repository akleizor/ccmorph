"""Check CI time bounds, the macOS zsh-suites step, and the gate's verdict on job results."""
import json
import os
import re
import subprocess
from collections import defaultdict
from concurrent.futures import ThreadPoolExecutor
from fnmatch import fnmatchcase
from functools import lru_cache
from pathlib import Path, PurePosixPath
from textwrap import dedent
from types import SimpleNamespace

import pytest

from support import HANG_TIMEOUT, step_subprocess_env

try:
    import tomllib
except ImportError:  # pytest installs tomli on Python < 3.11
    import tomli as tomllib

ROOT = Path(__file__).resolve().parents[1]
CI = ROOT / ".github/workflows/ci.yml"
LOCAL_CI = ROOT / ".github/ci.toml"


def jobs_by_name(text):
    """{job: body lines}; jobs are the two-space keys under `jobs:`."""
    jobs, job = {}, None
    for line in text.split("jobs:\n", 1)[1].splitlines():
        if m := re.match(r"  ([\w-]+):\s*$", line):
            job = m.group(1)
            jobs[job] = []
        elif job:
            jobs[job].append(line)
    return jobs


def job_timeouts(text):
    """{job: timeout-minutes or None} for every job under `jobs:`."""
    out = {}
    for job, lines in jobs_by_name(text).items():
        found = next((int(m.group(1)) for l in lines if (m := re.match(r"    timeout-minutes:\s*(\d+)", l))), None)
        out[job] = found
    return out


def test_every_job_ends_inside_merge_gates_30_minutes():
    jobs = job_timeouts(CI.read_text())
    assert {"test", "python-floor"} <= jobs.keys()
    late = {j: t for j, t in jobs.items() if t is None or t > 30}
    assert not late, f"set timeout-minutes <= 30 on {late}: a hung step otherwise holds CI for GitHub's 6 h default"


@pytest.mark.parametrize(("target", "job"), [
    ("test-go-race", "lint-go"),
    ("check-coverage", "lint-go"),
    ("test-go-legacyhome", "test"),
    pytest.param("deadcode", "lint-go", id="deadcode"),
])
def test_both_ci_configs_run_required_go_gates(target, job):
    jobs = jobs_by_name(CI.read_text(encoding="utf-8"))
    # The workflow can pass Make variable overrides (e.g. a cached tool path).
    command = rf"(?:run: )?make {re.escape(target)}(?:\s+\w+=\S+)*(?:\s+#.*)?"
    assert any(re.fullmatch(command, line.strip())
               for line in jobs[job]), f"{CI.name} job {job} must run make {target}"

    checks = tomllib.loads(LOCAL_CI.read_text(encoding="utf-8"))["checks"]["commands"]
    assert f"make {target}" in {check["cmd"] for check in checks}, (
        f"{LOCAL_CI.name} must run make {target}"
    )


def test_lint_go_splits_the_race_suite_and_coverage_onto_separate_vms():
    lint = "\n".join(jobs_by_name(CI.read_text(encoding="utf-8"))["lint-go"])
    matrix = lint.split("matrix:", 1)[1].split("steps:", 1)[0]
    assert all(shard in matrix for shard in ("race-1/3", "race-2/3", "race-3/3")), (
        "lint-go must split the race suite into three shards so it stops holding the PR critical path")
    assert "coverage" in matrix, "coverage must run on its own lint-go VM"
    assert re.search(r"make test-go-race RACE_SHARD=", lint), (
        "the race shards must pass RACE_SHARD to make test-go-race")
    assert re.search(r"make check-coverage\s+GATE_CPUS=\d+", lint), (
        "the coverage VM must size its worker split to the whole VM")


def test_local_ci_discovers_the_full_python_suite(request):
    suites = tomllib.loads(LOCAL_CI.read_text(encoding="utf-8"))["suite"]
    suite = next(s for s in suites if s["name"] == "pytest-linux")
    assert "{targets}" in suite["run"].split(), "pytest must receive the discovered targets"
    discovered = subprocess.run(
        ["sh", "-c", suite["discover"]], cwd=ROOT, check=True, capture_output=True,
        text=True, timeout=HANG_TIMEOUT,
    )
    targets = set(discovered.stdout.splitlines())
    expected = {
        p.relative_to(ROOT).as_posix()
        for pattern in request.config.getini("python_files")
        for p in (ROOT / "tests").rglob(pattern)
        # Explicit pytest file arguments bypass conftest.py's directory exclusions.
        if p.is_file() and p.name != "timeout_verdict_test.py"
    }
    assert expected, "pytest test-file patterns matched nothing under tests/"
    assert targets == expected, f"missing: {sorted(expected - targets)}; extra: {sorted(targets - expected)}"


def test_plan_exports_scope_for_gate_but_cannot_stamp_an_unchecked_tree():
    text = CI.read_text()
    plan = text.split("\n  plan:\n", 1)[1].split("\n  build-core-linux:\n", 1)[0]
    outputs = plan.split("    outputs:\n", 1)[1].split("    steps:\n", 1)[0]
    for key in ("skip", "tree_sha", "scope_hash", "stamp_name"):
        assert re.search(rf"^      {key}:", outputs, re.M), f"plan must export {key}"
    assert "steps.dedupe.outputs.scope_hash" in outputs
    assert "steps.dedupe.outputs.stamp_name" in outputs
    assert "./.github/actions/ci-stamp" not in plan
    inline = plan.split("- id: inline\n", 1)[1]
    assert "if: success() && steps.dedupe.outputs.skip == 'true'" in inline.splitlines()[0]
    gate = text.split("\n  ci-gate:\n", 1)[1]
    assert "needs.plan.outputs.scope_hash != ''" in gate
    assert "needs.plan.outputs.stamp_name != ''" in gate
    assert "name: ${{ needs.plan.outputs.stamp_name }}" in gate
    assert "ci-green-tree-${{ needs.plan.outputs.tree_sha }}" not in gate


def scope_step():
    plan = "\n".join(jobs_by_name(CI.read_text())["plan"])
    scope = plan.split("        id: scope\n", 1)[1].split("\n      - ", 1)[0]
    return (dedent(scope.split("        run: |\n", 1)[1])
            .replace("${{ github.event_name }}", "pull_request")
            .replace("${{ github.event.pull_request.base.sha }}", "base")
            .replace("${{ github.event.before }}", ""))


# GitHub supplies the base; Git supplies the changed paths. Run the actual Bash
# step without depending on the checkout's history.
SCOPE_GIT = """git() {
  case "$1" in
    cat-file) return 0 ;;
    diff) printf '%s\\n' "$CHANGED_PATHS" ;;
    *) return 99 ;;
  esac
}
"""


@pytest.mark.parametrize(("paths", "enabled"), [
    (".go-arch-lint.yml", {"go", "shell", "python"}),
    pytest.param("docs/guide.md", {"go", "shell", "python"}, id="guide"),
    ("docs/ARCHITECTURE.md", {"go", "shell", "python"}),
    ("bin/ccmorph", {"go", "shell", "python"}),
    ("lib/ccmorph.sh", {"go", "shell", "python"}),
    ("tests/harness/new-helper.zsh", {"go", "shell", "python"}),
    (".github/ci.toml", {"go", "shell", "python"}),
    *(
        pytest.param(f"scripts/ci/{script}", {"go", "shell", "python"},
                     id=f"audit-14-{script}")
        for script in ("check-coverage", "test-go-variant")
    ),
    ("new/unclassified.asset", {"go", "shell", "python"}),
    ("docs/ARCHITECTURE.md\nnew/unclassified.asset", {"go", "shell", "python"}),
    ("docs/ARCHITECTURE.md\ntests/smoke.zsh", {"go", "shell", "python"}),
    (".go-arch-lint.yml\nlib/ccmorph.sh", {"go", "shell", "python"}),
    ("", {"go", "shell", "python"}),
])
def test_plan_scope_selects_suites(tmp_path, paths, enabled):
    output = tmp_path / "outputs"
    subprocess.run(
        ["bash", "-eo", "pipefail", "-c", SCOPE_GIT + scope_step()],
        cwd=tmp_path, env={**os.environ, "CHANGED_PATHS": paths, "GITHUB_OUTPUT": str(output)},
        check=True, capture_output=True, text=True, timeout=HANG_TIMEOUT,
    )
    assert dict(line.split("=", 1) for line in output.read_text().splitlines()) == {
        f"run_{suite}": str(suite in enabled).lower()
        for suite in ("go", "shell", "python")
    }


# A lexical scan, not a Go/Python/zsh interpreter. Resolve only paths in the
# checkout; this filters system paths, synthetic home files and URL fragments.
# Recognize split literals in pathlib expressions and filepath.Join calls too.
PATH_TOKEN = re.compile(r"(?<![\w./*-])[\w.*?-]+(?:/[\w.*?-]+)*")
PATH_JOIN = re.compile(r'([\'\"])(?:\s*/\s*|,\s*)([\'\"])')


def suite_references(tracked):
    root_files = {path for path in tracked if "/" not in path}

    @lru_cache(maxsize=None)
    def globbed(pattern):
        prefix, _, _ = pattern.partition("/")
        if not any(path.startswith(prefix + "/") for path in tracked):
            return ()
        return tuple(path for path in sorted(tracked) if fnmatchcase(path, pattern))

    references = defaultdict(dict)
    for name in sorted(tracked):
        source = PurePosixPath(name)
        if name.endswith("_test.go"):
            suites = ("go",)
        elif source.parent == PurePosixPath("tests") and source.suffix == ".py":
            suites = ("python",)
        elif name.startswith("tests/harness/") or (
                source.parent == PurePosixPath("tests") and source.suffix in {".sh", ".zsh"}):
            suites = ("shell",)
        else:
            continue
        references[name]["python"] = "routing check scans this suite source"
        parent = source.parent.as_posix() + "/" if source.parent.parts else ""
        for number, line in enumerate((ROOT / name).read_text().splitlines(), 1):
            for token in PATH_TOKEN.findall(PATH_JOIN.sub("/", line)):
                parts = token.split("/")
                for i in range(len(parts)):
                    path = "/".join(parts[i:])
                    if i and "/" not in path and path not in root_files:
                        continue
                    candidates = (path, parent + path) if not i and parent else (path,)
                    for candidate in candidates:
                        if candidate in tracked:
                            matches = (candidate,)
                        elif "/" in path and ("*" in path or "?" in path):
                            matches = globbed(candidate)
                        else:
                            continue
                        for match in matches:
                            if not match.endswith(".go"):
                                for suite in suites:
                                    references[match].setdefault(suite, f"{name}:{number}")
    # test_source_carries_no_host_specific_defaults scans the tracked tree, not
    # a fixed list of paths (tests/ccmorph_test.zsh, the git ls-files loop).
    for path in tracked:
        references[path].setdefault("shell", "tests/ccmorph_test.zsh: tracked-source scan")
    return references


def test_plan_scope_covers_suite_references(tmp_path):
    listed = subprocess.run(
        ["git", "ls-files", "-z"], cwd=ROOT, check=True, capture_output=True,
        text=True, timeout=HANG_TIMEOUT,
    )
    tracked = set(listed.stdout.rstrip("\0").split("\0"))
    references = suite_references(tracked)
    assert {suite for readers in references.values() for suite in readers} == {
        "go", "python", "shell",
    }
    # Use one Bash process for the inventory, but feed each path separately so
    # one path cannot mask a missing route for another path.
    script = SCOPE_GIT + "scope() (\n" + scope_step() + "\n)\n" + '''
while IFS= read -r -d '' CHANGED_PATHS; do
  printf '%s\\0' "$CHANGED_PATHS"
  scope 3>&1 >/dev/null
  printf '\\0'
done
'''
    refs = sorted(references)
    workers = min(4, len(refs)) or 1
    chunks = [refs[i::workers] for i in range(workers)]

    def _run_chunk(chunk):
        result = subprocess.run(
            ["bash", "-eo", "pipefail", "-c", script],
            cwd=tmp_path, env={**os.environ, "GITHUB_OUTPUT": "/dev/fd/3"},
            input="".join(path + "\0" for path in chunk),
            check=True, capture_output=True, text=True, timeout=HANG_TIMEOUT,
        )
        rows = iter(result.stdout.rstrip("\0").split("\0"))
        return {
            path: {line[4:-5] for line in flags.splitlines() if line.endswith("=true")}
            for path, flags in zip(rows, rows)
        }

    enabled = {}
    with ThreadPoolExecutor(max_workers=workers) as pool:
        for part in pool.map(_run_chunk, chunks):
            enabled.update(part)
    assert enabled.keys() == references.keys()
    missing = [f"{path}: {suite} ({source})"
               for path, readers in sorted(references.items())
               for suite, source in sorted(readers.items()) if suite not in enabled[path]]
    assert not missing, "Missing CI routes:\n" + "\n".join(missing)


def test_workflow_does_not_suppress_pytest_failures():
    workflow = CI.read_text()
    assert re.search(r"(?m)^ +python3 -m pytest .*tests/repo_layout_test\.py .*tests/ci_workflow_test\.py", workflow)
    assert not re.search(r"\bpytest\b[^\n]*(?:\\\n[^\n]*)*\|\|\s*true\b", workflow)
    plan = jobs_by_name(workflow)["plan"]
    assert [
        line.strip() for line in plan
        if line.strip().startswith("python3 -m pip install ")
    ] == ["python3 -m pip install -q -r scripts/ci/requirements-test.txt"]


def test_pr_python_job_smokes_the_actual_38_floor_before_landing():
    # GH-2300: the python-floor job runs only after landing, so the PR python
    # job must smoke the actual 3.8 floor itself, cheaply (one shard): a
    # Python 3.9+ test-floor break must be caught before it can burn main, and
    # the supported floor must stay 3.8.
    text = CI.read_text()
    jobs = jobs_by_name(text)
    py = "\n".join(jobs["test-python-linux"])
    assert re.search(r'python-version: "3\.8"', py), (
        "the PR python job must set up the actual 3.8 floor: python-floor runs only after "
        "landing, so without this a 3.9+ test-floor break lands and burns main (GH-2300)")
    smoke = ROOT / "scripts/ci/py38-floor-smoke"
    assert smoke.exists(), f"{smoke.relative_to(ROOT)} must exist: the PR floor smoke runs it"
    assert os.access(smoke, os.X_OK), "scripts/ci/py38-floor-smoke must stay executable"
    assert "scripts/ci/py38-floor-smoke" in py, "the PR python job must run the floor smoke"
    assert py.count("matrix.shard == 1") >= 3, \
        "floor smoke steps must be gated to one shard, else every PR pays for them twice"
    suite = py.index("python suite, shard")
    assert py.index('python-version: "3.8"') > suite, \
        "the floor smoke must come after the 3.13 suite step: setup-python would otherwise " \
        "move `python` to 3.8 out from under the py313 venv build and the shard deal"
    floor = "\n".join(jobs["python-floor"])
    assert 'github.event_name != \'pull_request\'' in floor, \
        "the full floor job stays post-landing; the PR smoke is the cheap pre-landing guard, not a replacement"
    assert re.search(r'python: \["3\.8", "3\.12"\]', floor), \
        "the supported floor stays Python 3.8 — raising it is not how a floor break gets fixed (GH-2300)"


def test_apt_gives_up_on_a_dead_mirror():
    apt_updates = [line for line in CI.read_text().splitlines()
                   if re.search(r"\bapt-get\b.*\bupdate\b", line)]
    assert apt_updates, "no apt-get update line matched in ci.yml: the matcher drifted, so this guard enforced nothing"
    for line in apt_updates:
        assert "Acquire::http::Timeout" in line, line
        assert "Acquire::Retries" in line, line


@pytest.mark.parametrize(("result", "status"), [
    ("success", None), ("skipped", None), ("failure", 1),
    pytest.param("startup_failure", 1, id="unknown-result-1419"),
])
def test_ci_gate_accepts_only_success_or_skip(monkeypatch, result, status):
    gate = CI.read_text().split("\n  ci-gate:\n", 1)[1]
    verdict = gate.split("<<'PY'\n", 1)[1].split("\n          PY", 1)[0]
    monkeypatch.setenv("NEEDS_JSON", json.dumps({"plan": {"result": "success"}, "test": {"result": result}}))
    try:
        exec(compile(dedent(verdict), str(CI), "exec"), {})
    except SystemExit as exc:
        assert exc.code == status
    else:
        assert status is None


def test_macos_ci_runs_on_single_vm():
    jobs = jobs_by_name(CI.read_text())
    macos_jobs = [name for name, lines in jobs.items() if any("macos-latest" in l for l in lines)]
    assert macos_jobs == ["test-macos"], f"expected single macOS job to avoid Free-tier queue eviction, got {macos_jobs}"
    assert "matrix:" not in "\n".join(jobs["test-macos"])
    assert "test-macos" in "\n".join(jobs["ci-gate"])


ZSH_STEP = "zsh suites (launch and configure)"
SYNTAX_FIRST = [
    "syntax tests/harness/ccmorph.sh",
    "syntax tests/harness/ccmorph-launch.zsh",
    "syntax tests/ccmorph_test.zsh",
    "syntax tests/cli_configure_test.zsh",
]

# Stand-in for zsh: record invocation order and inject a named suite failure.
FAKE_ZSH = r"""#!/usr/bin/env bash
set -eu
log="$FAKE_ZSH_LOG"
if [ "$1" = "-n" ]; then
  printf 'syntax %s\n' "$2" >> "$log"
  if [ -n "${FAKE_ZSH_SYNTAX_FAIL:-}" ]; then
    echo "syntax: refusing $2" >&2
    exit 7
  fi
  exit 0
fi
printf 'start %s jobs=%s\n' "$1" "${CCMORPH_TEST_JOBS-}" >> "$log"
case "$1" in
  *ccmorph_test.zsh)
    echo 'launch-suite: ran'
    case ",${FAKE_ZSH_FAIL-}," in *,launch,*) echo 'launch-suite: boom' >&2; exit 9;; esac
    ;;
  *cli_configure_test.zsh)
    echo 'configure-suite: ran'
    case ",${FAKE_ZSH_FAIL-}," in *,configure,*) echo 'configure-suite: boom' >&2; exit 9;; esac
    ;;
  *) echo "fake zsh: unexpected invocation: $*" >&2; exit 64;;
esac
printf 'end %s\n' "$1" >> "$log"
"""


def step_run_body(step_name):
    """The dedented `run:` body of the named step, as GitHub runs it."""
    lines = CI.read_text().splitlines()
    try:
        name = lines.index(f"      - name: {step_name}")
    except ValueError:
        raise AssertionError(f"step {step_name!r} gone from ci.yml") from None
    runs = [i for i, l in enumerate(lines[name:], name) if l == "        run: |"]
    assert runs, f"{step_name} step lost its run: | block"
    body = []
    for line in lines[runs[0] + 1:]:
        if line.startswith("          "):
            body.append(line[10:])
        elif not line.strip():
            body.append("")
        else:
            break
    while body and not body[-1].strip():
        body.pop()
    assert body, f"{step_name} step has an empty run body"
    return "\n".join(body) + "\n"


def zsh_suites_step_body():
    return step_run_body(ZSH_STEP)


def run_zsh_suites_step(tmp_path, *, fail="", syntax_fail=False):
    """Run the extracted step under GitHub's `bash -e` default shell with a fake zsh."""
    root = Path(tmp_path)
    (root / "bin").mkdir()
    fake = root / "bin" / "zsh"
    fake.write_text(FAKE_ZSH)
    fake.chmod(0o755)
    for rel in ("tests/harness/ccmorph.sh", "tests/harness/ccmorph-launch.zsh",
                "tests/ccmorph_test.zsh", "tests/cli_configure_test.zsh"):
        suite = root / rel
        suite.parent.mkdir(parents=True, exist_ok=True)
        suite.write_text("#!/bin/zsh\n")
    runner_temp = root / "runner-temp"
    runner_temp.mkdir()
    scratch = root / "scratch"
    scratch.mkdir()
    script = root / "step.sh"
    script.write_text(zsh_suites_step_body())
    env = step_subprocess_env(
        PATH=f"{root / 'bin'}{os.pathsep}{os.environ['PATH']}",
        RUNNER_TEMP=str(runner_temp),
        FAKE_ZSH_LOG=str(scratch / "calls.log"),
        FAKE_ZSH_FAIL=fail,
    )
    env.pop("CCMORPH_TEST_JOBS", None)
    if syntax_fail:
        env["FAKE_ZSH_SYNTAX_FAIL"] = "1"
    try:
        proc = subprocess.run(["bash", "-e", str(script)], cwd=root, env=env,
                              capture_output=True, text=True, timeout=HANG_TIMEOUT)
    except subprocess.TimeoutExpired as exc:
        def read(v):
            return v.decode(errors="replace") if isinstance(v, bytes) else (v or "")
        proc = SimpleNamespace(returncode=124, stdout=read(exc.stdout),
                               stderr=read(exc.stderr) + "\nstep outlived HANG_TIMEOUT")
    calls_file = scratch / "calls.log"
    calls = calls_file.read_text() if calls_file.exists() else ""
    return proc, calls


def test_zsh_suites_step_runs_the_suites_sequentially(tmp_path):
    code = "\n".join(l.split("#", 1)[0] for l in zsh_suites_step_body().splitlines())
    assert "&&" not in code, \
        "every suite must be its own bash -e command: on the runner's bash -e a failing " \
        f"left side of `&&` does not exit, so a later command decides the step's status:\n{code}"
    for line in code.splitlines():
        assert not line.rstrip().endswith("&"), \
            f"step backgrounds a job, running the two groups concurrently again:\n{line}"
        assert "$!" not in line and not re.search(r"\bwait\b", line), \
            f"step tracks a background pid, so the groups overlap:\n{line}"
    proc, calls = run_zsh_suites_step(tmp_path)
    out = proc.stdout + proc.stderr
    assert proc.returncode == 0, f"step failed: rc={proc.returncode}\n{out}\ncalls:\n{calls}"
    assert calls.splitlines() == [
        *SYNTAX_FIRST,
        "start tests/ccmorph_test.zsh jobs=8",
        "end tests/ccmorph_test.zsh",
        "start tests/cli_configure_test.zsh jobs=",
        "end tests/cli_configure_test.zsh",
    ], f"the step must run syntax checks, then launch and configure — one at a time:\n{calls}"
    for line in ("launch-suite: ran", "configure-suite: ran"):
        assert line in out, f"{line!r} missing from step output — a suite never ran:\n{out}"


def test_zsh_suites_step_comment_requires_a_successful_combined_run():
    lines = CI.read_text().splitlines()
    name = lines.index(f"      - name: {ZSH_STEP}")
    comments = []
    for line in reversed(lines[:name]):
        if not line.lstrip().startswith("#"):
            break
        comments.append(line.lstrip()[1:].strip())
    comment = " ".join(reversed(comments))
    assert "needs a successful run" in comment, (
        "the macOS zsh-suites step comment must require a successful run of the "
        f"combined load before a concurrency or worker-count change lands:\n{comment}")
    assert "combined load" in comment and "same runner class" in comment
    assert "REVIEW.md kind 72" in comment


@pytest.mark.parametrize(("fail", "must_not_run"), [
    ("launch", ("configure-suite: ran",)),
    ("configure", ()),
])
def test_zsh_suites_step_fails_when_a_suite_fails(tmp_path, fail, must_not_run):
    proc, calls = run_zsh_suites_step(tmp_path, fail=fail)
    out = proc.stdout + proc.stderr
    assert proc.returncode != 0, f"{fail} suite failed but the step passed:\n{out}\ncalls:\n{calls}"
    assert f"{fail}-suite: boom" in out, f"failure output of {fail} hidden:\n{out}"
    assert "launch-suite: ran" in out, f"launch suite must still run first:\n{out}"
    for line in must_not_run:
        assert line not in out, \
            f"the step must stop at the failing {fail} suite, but {line!r} ran:\n{out}"


def test_zsh_suites_step_keeps_syntax_checks_first(tmp_path):
    proc, calls = run_zsh_suites_step(tmp_path, syntax_fail=True)
    assert proc.returncode != 0, "step passed although the syntax check failed"
    lines = calls.splitlines()
    assert lines == [SYNTAX_FIRST[0]], \
        f"a suite started although the first syntax check failed:\n{calls}"


LINT_GO_STEP = "run ${{ matrix.check }}"

# Stand-in for make: record every invocation, fail the targets named in FAKE_MAKE_FAIL.
FAKE_MAKE = r"""#!/usr/bin/env bash
printf 'make %s\n' "$*" >> "${FAKE_MAKE_LOG:?}"
case ",${FAKE_MAKE_FAIL-}," in
  *",$1,"*) printf 'make %s: boom\n' "$1" >&2; exit 7;;
esac
"""


def lint_go_check_step_body(check):
    """The lint-go `run ${{ matrix.check }}` body for `check`, as GitHub renders it.

    The arch-lint cache always hits, so the step never reaches `go install`."""
    return (step_run_body(LINT_GO_STEP)
            .replace("${{ matrix.check }}", check)
            .replace("${{ steps.archlint.outputs.cache-hit }}", "true"))


def run_lint_go_check_step(tmp_path, *, check="boundaries-deadcode", fail=""):
    """Run the extracted step under GitHub's `bash -e` default shell with a fake make."""
    root = Path(tmp_path)
    (root / "bin").mkdir()
    fake = root / "bin" / "make"
    fake.write_text(FAKE_MAKE)
    fake.chmod(0o755)
    scratch = root / "scratch"
    scratch.mkdir()
    script = root / "step.sh"
    script.write_text(lint_go_check_step_body(check))
    env = step_subprocess_env(
        PATH=f"{root / 'bin'}{os.pathsep}{os.environ['PATH']}",
        FAKE_MAKE_LOG=str(scratch / "make.log"),
        FAKE_MAKE_FAIL=fail,
    )
    try:
        proc = subprocess.run(["bash", "-e", str(script)], cwd=root, env=env,
                              capture_output=True, text=True, timeout=HANG_TIMEOUT)
    except subprocess.TimeoutExpired as exc:
        def read(v):
            return v.decode(errors="replace") if isinstance(v, bytes) else (v or "")
        proc = SimpleNamespace(returncode=124, stdout=read(exc.stdout),
                               stderr=read(exc.stderr) + "\nstep outlived HANG_TIMEOUT")
    log = scratch / "make.log"
    calls = log.read_text() if log.exists() else ""
    return proc, calls


@pytest.mark.parametrize("fail", ["boundaries", "test-go-vet", "deadcode"])
def test_lint_go_check_step_fails_when_a_required_check_fails(tmp_path, fail):
    # GH-2327: on the runner's `bash -e`, a false first test in `[ … ] && [ … ]`
    # is exempt from errexit, so at 763bc61e a green `make deadcode` after that
    # chain decided the step's status while `make boundaries` had failed.
    proc, calls = run_lint_go_check_step(tmp_path, fail=fail)
    out = proc.stdout + proc.stderr
    assert proc.returncode != 0, \
        f"{fail} failed but the lint-go step passed (rc={proc.returncode}):\n{out}\ncalls:\n{calls}"
    assert f"make {fail}: boom" in out, \
        f"failure output of the {fail} check is hidden from the job log:\n{out}"


def test_lint_go_check_step_passes_when_all_checks_pass(tmp_path):
    proc, calls = run_lint_go_check_step(tmp_path)
    out = proc.stdout + proc.stderr
    assert proc.returncode == 0, \
        f"all-green lint-go step failed (rc={proc.returncode}):\n{out}\ncalls:\n{calls}"
    targets = {line.split()[1] for line in calls.splitlines()}
    assert targets == {"boundaries", "test-go-vet", "deadcode"}, (
        f"the boundaries-deadcode arm must run all three required checks:\n{calls}")
