"""Worker concurrency budget for `make gate` / `make test-go` (#2257).

`make gate` runs pytest, the zsh launch suite and six Go variant passes at
once. The budgets computed by scripts/ci/gate-budget and passed through the
Makefile must keep the total Go + Python + zsh worker count at or below the
host core count, while the gate still launches the suites in parallel rather
than chaining them. The guards also pin the fast `make check` and the
delegation `make test` uses so a rig-aware make on PATH can offload the gate.
"""
from __future__ import annotations

import json
import os
import re
import shutil
import subprocess
import sys
from pathlib import Path

import pytest

from support import HANG_TIMEOUT, load_script, step_subprocess_env

ROOT = Path(__file__).resolve().parents[1]
BUDGET_SCRIPT = ROOT / "scripts" / "ci" / "gate-budget"
VARIANT_SCRIPT = ROOT / "scripts" / "ci" / "test-go-variant"


def _budget_module():
    return load_script(BUDGET_SCRIPT, "gate_budget_under_test")


@pytest.mark.parametrize("cpus", [18, 8, 4, 3, 2])
def test_gate_budget_fits_host_cores(cpus):
    budget = _budget_module()
    py, go = budget.gate_budget(cpus)
    variants, workers, p = budget.test_go_budget(go)
    assert py >= 1 and go >= 1
    assert variants == min(budget.TEST_GO_VARIANTS, go)
    assert workers >= 1 and p >= 1
    go_concurrency = variants * (workers - 1 + p)
    assert go_concurrency <= go, (
        f"gate Go share {go} on {cpus} cores allows {go_concurrency} concurrent workers")
    assert py + go_concurrency <= cpus, (
        f"gate on {cpus} cores budgets {py} pytest + {go_concurrency} Go workers")


@pytest.mark.parametrize("cpus", [18, 8, 4, 3, 2])
def test_standalone_test_go_budget_fits_host_cores(cpus):
    budget = _budget_module()
    variants, workers, p = budget.test_go_budget(cpus)
    assert variants == min(budget.TEST_GO_VARIANTS, cpus)
    assert variants * (workers - 1 + p) <= cpus


@pytest.mark.parametrize("cpus", [1, 2, 3])
def test_low_core_floors_keep_every_worker_count_positive(cpus):
    budget = _budget_module()
    py, go = budget.gate_budget(cpus)
    variants, workers, p = budget.test_go_budget(go)
    assert py >= 1 and go >= 1
    assert variants >= 1 and workers >= 1 and p >= 1


def _make_dry_run(target, cpus, extra_env=None):
    env = step_subprocess_env(CCMORPH_GATE_CPUS=str(cpus), **(extra_env or {}))
    for var in (
        "GATE_CPUS", "GATE_PY_WORKERS", "GATE_ZSH_JOBS", "GATE_GO_BUDGET",
        "TEST_GO_BUDGET", "GATE_GO_VARIANTS", "GATE_GO_WORKERS", "GATE_GO_P",
        "MAKEFLAGS", "MFLAGS", "MAKELEVEL", "GNUMAKEFLAGS",
    ):
        env.pop(var, None)
    proc = subprocess.run(
        ["make", "-n", target], cwd=ROOT, env=env,
        capture_output=True, text=True, timeout=HANG_TIMEOUT)
    assert proc.returncode == 0, (
        f"make -n {target} failed (rc={proc.returncode}):\n{proc.stdout}\n{proc.stderr}")
    return proc.stdout


def _find(pattern, text, what):
    match = re.search(pattern, text, re.M)
    assert match, f"{what} missing from the dry-run output:\n{text}"
    return match


@pytest.mark.parametrize("cpus", [18, 4])
def test_make_gate_dry_run_passes_bounded_workers_and_keeps_suites_parallel(cpus):
    out = _make_dry_run("gate", cpus)
    budget = _budget_module()
    expected_py, expected_go = budget.gate_budget(cpus)
    expected_variants, expected_workers, expected_p = budget.test_go_budget(expected_go)

    gate_line = next((line for line in out.splitlines()
                      if "GATE_PY_WORKERS=" in line and "TEST_GO_BUDGET=" in line), "")
    assert gate_line, f"gate recursive make line not found:\n{out}"
    jobs_match = re.search(r"\s-j(\d+)\s", gate_line)
    assert jobs_match and int(jobs_match.group(1)) > 1, (
        f"gate must launch its suites under parallel make: {gate_line}")
    match = re.search(r"GATE_PY_WORKERS=(\d+) TEST_GO_BUDGET=(\d+) (.*)$", gate_line)
    assert match, f"gate did not pass the worker budget to its sub-make: {gate_line}"
    gate_py_workers, gate_go_budget = int(match.group(1)), int(match.group(2))
    targets = match.group(3).split()
    assert "gate-py" in targets and "test-go" in targets, (
        f"gate must keep gate-py and test-go in one parallel invocation: {targets}")
    assert "&&" not in gate_line, f"gate chains its suites instead of overlapping them: {gate_line}"
    assert gate_py_workers == expected_py
    assert gate_go_budget == expected_go

    _find(rf"CCMORPH_PYTEST_WORKERS={gate_py_workers}\s+uv run python -m pytest", out,
          "gate-py pytest worker cap")
    go_line = _find(
        r"--no-print-directory -j(\d+) GATE_GO_WORKERS=(\d+) GATE_GO_P=(\d+) test-go-default",
        out, "test-go recursive make line")
    variants, workers, go_p = (int(go_line.group(i)) for i in (1, 2, 3))
    assert (variants, workers, go_p) == (expected_variants, expected_workers, expected_p)
    concurrency = variants * (workers - 1 + go_p)
    assert gate_py_workers + concurrency <= cpus, (
        f"make gate on {cpus} cores schedules {gate_py_workers} pytest + {concurrency} Go workers")

    vet_p = int(_find(r"^go vet -p (\d+) \./\.\.\.$", out, "test-go-vet go vet -p").group(1))
    build_p = int(_find(r"^go build -p (\d+) \./\.\.\.$", out, "test-go-vet go build -p").group(1))
    assert max(vet_p, build_p) <= expected_go
    assert gate_py_workers + max(vet_p, build_p) <= cpus

    variant_lines = [line for line in out.splitlines() if "scripts/ci/test-go-variant" in line]
    assert len(variant_lines) == 6, f"expected six test-go variant commands, got {len(variant_lines)}"
    for line in variant_lines:
        assert f"CCMORPH_GO_WORKERS={workers}" in line, f"variant line lost its worker cap: {line}"
        assert f"CCMORPH_GO_P={go_p}" in line, f"variant line lost its -p cap: {line}"
    assert f"go test -c -p {go_p} -ldflags" in out, "test-go-legacyhome compile is not -p bounded"

    build_line = next((line for line in out.splitlines()
                       if "-j1" in line and "boundaries deadcode" in line), "")
    assert build_line, f"gate build-check sub-make line not found:\n{out}"
    assert f"GATE_GO_BUDGET={expected_go}" in build_line, (
        f"gate build-check sub-make lost its Go budget: {build_line}")
    assert build_line in out.splitlines()[:out.splitlines().index(gate_line)], (
        f"build checks must finish before the suites start: {build_line} / {gate_line}")
    assert "boundaries" not in targets and "deadcode" not in targets, (
        f"gate must not run build checks alongside the worker-budgeted suites: {targets}")

    go_run_lines = [line for line in out.splitlines() if "go run " in line]
    assert go_run_lines, "gate dry run did not exercise any go run build check"
    for line in go_run_lines:
        assert re.search(r"\bgo run -p \d+ ", line), (
            f"gate build check runs go without a worker bound: {line}")
    arch_lint_p = int(_find(
        rf"^go run -p (\d+) github\.com/fe3dback/go-arch-lint@v1\.19\.3 check\b",
        out, "boundaries go run -p").group(1))
    deadcode_p = int(_find(
        rf"\bgo run -p (\d+) golang\.org/x/tools/cmd/deadcode@v0\.54\.0 -test \./\.\.\.",
        out, "deadcode go run -p").group(1))
    assert max(arch_lint_p, deadcode_p) <= expected_go, (
        f"gate build checks exceed the Go budget {expected_go}: {arch_lint_p}, {deadcode_p}")
    assert max(arch_lint_p, deadcode_p) <= cpus


@pytest.mark.parametrize("cpus", [18, 8, 3])
def test_make_test_go_dry_run_bounds_standalone_concurrency(cpus):
    out = _make_dry_run("test-go", cpus)
    go_line = _find(
        r"--no-print-directory -j(\d+) GATE_GO_WORKERS=(\d+) GATE_GO_P=(\d+) test-go-default",
        out, "test-go recursive make line")
    variants, workers, go_p = (int(go_line.group(i)) for i in (1, 2, 3))
    assert variants >= 1 and workers >= 1 and go_p >= 1
    assert variants * (workers - 1 + go_p) <= cpus
    vet_p = int(_find(r"^go vet -p (\d+) \./\.\.\.$", out, "test-go-vet go vet -p").group(1))
    build_p = int(_find(r"^go build -p (\d+) \./\.\.\.$", out, "test-go-vet go build -p").group(1))
    assert max(vet_p, build_p) <= cpus


FAKE_GO = '''#!__PYTHON__
import json
import os
import shutil
import sys
import time

args = sys.argv[1:]
log = os.environ["FAKE_GO_LOG"]
invocations = os.environ.get("FAKE_GO_INVOCATIONS")


def rec(kind, weight):
    line = ("%s %d %.6f %d\\n" % (kind, weight, time.monotonic(), os.getpid())).encode()
    fd = os.open(log, os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600)
    os.write(fd, line)
    os.close(fd)


if args[:1] == ["list"]:
    rec("start", 1)
    time.sleep(float(os.environ.get("FAKE_GO_SLEEP", "0.05")))
    rec("end", 1)
    print("example.com/m/cli")
    print("example.com/m/util")
    print("example.com/m/acpbridge")
    print("example.com/m/ctxwindow")
    print("example.com/m/other1")
    print("example.com/m/other2")
    raise SystemExit(0)

if args[:1] == ["test"]:
    if invocations:
        with open(invocations, "a") as handle:
            handle.write(json.dumps(args) + "\\n")
    p = int(args[args.index("-p") + 1])
    if "-c" in args:
        out = args[args.index("-o") + 1]
        rec("start", p)
        time.sleep(float(os.environ.get("FAKE_GO_SLEEP", "0.05")))
        rec("end", p)
        shutil.copyfile(os.environ["FAKE_GO_TEST_BINARY"], out)
        os.chmod(out, 0o755)
        raise SystemExit(0)
    rec("start", p)
    time.sleep(float(os.environ.get("FAKE_GO_SLEEP", "0.05")))
    rec("end", p)
    print("ok")
    raise SystemExit(0)

print("fake go: unsupported args %r" % (args,), file=sys.stderr)
raise SystemExit(2)
'''

FAKE_TEST = '''#!__PYTHON__
import os
import sys
import time

log = os.environ["FAKE_GO_LOG"]
args = sys.argv[1:]


def rec(kind):
    line = ("%s 1 %.6f %d\\n" % (kind, time.monotonic(), os.getpid())).encode()
    fd = os.open(log, os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600)
    os.write(fd, line)
    os.close(fd)


rec("start")
time.sleep(float(os.environ.get("FAKE_GO_SLEEP", "0.05")))
if "-test.list" in args:
    for i in range(20):
        print("TestFake%02d" % i)
    rec("end")
    raise SystemExit(0)
rec("end")
'''


def _write_fake_executable(path, source):
    path.write_text(source.replace("__PYTHON__", sys.executable))
    path.chmod(0o755)


def _max_weighted_concurrency(events):
    parsed = []
    for line in events.splitlines():
        kind, weight, stamp, _pid = line.split()
        weight = int(weight)
        parsed.append((float(stamp), -weight if kind == "end" else weight))
    parsed.sort(key=lambda item: (item[0], item[1]))
    current = peak = 0
    for _stamp, delta in parsed:
        current += delta
        peak = max(peak, current)
    return peak


@pytest.mark.parametrize(
    ("extra_env", "cpus", "max_allowed", "expected_p"),
    [
        ({}, 4, 4, 4),
        ({"CCMORPH_GO_WORKERS": "1", "CCMORPH_GO_P": "1"}, 4, 1, 1),
        ({"CCMORPH_GO_WORKERS": "2", "CCMORPH_GO_P": "1"}, 18, 2, 1),
    ],
    ids=["default-fit-host", "explicit-override", "gate-18-core-variant"],
)
def test_test_go_variant_bounds_workers_and_go_test_p(tmp_path, extra_env, cpus, max_allowed, expected_p):
    bin_dir = tmp_path / "bin"
    bin_dir.mkdir()
    events = tmp_path / "events.log"
    invocations = tmp_path / "invocations.jsonl"
    fake_test = tmp_path / "fake_test.py"
    _write_fake_executable(fake_test, FAKE_TEST)
    _write_fake_executable(bin_dir / "go", FAKE_GO)

    env = step_subprocess_env(
        PATH=f"{bin_dir}{os.pathsep}{os.environ.get('PATH', '')}",
        CCMORPH_GATE_CPUS=str(cpus),
        FAKE_GO_LOG=str(events),
        FAKE_GO_INVOCATIONS=str(invocations),
        FAKE_GO_TEST_BINARY=str(fake_test),
        FAKE_GO_SLEEP="0.08",
    )
    for var in (
        "CCMORPH_GO_WORKERS", "CCMORPH_GO_P", "CCMORPH_GO_SHARDS",
        "CCMORPH_GO_JOB_SHARD", "CCMORPH_GO_PREBUILT_DIR", "CCMORPH_GO_INCLUDE_OTHER",
    ):
        env.pop(var, None)
    env.update(extra_env)

    proc = subprocess.run(
        [str(VARIANT_SCRIPT)], cwd=ROOT, env=env,
        capture_output=True, text=True, timeout=HANG_TIMEOUT)
    assert proc.returncode == 0, (
        f"test-go-variant failed (rc={proc.returncode}):\n{proc.stdout}\n{proc.stderr}")

    peak = _max_weighted_concurrency(events.read_text())
    assert peak <= max_allowed, (
        f"observed {peak} concurrent weighted Go workers, cap is {max_allowed}")

    calls = [json.loads(line) for line in invocations.read_text().splitlines() if line.strip()]
    assert calls, "fake go recorded no `go test` invocations"
    assert any("-c" in call for call in calls), "no compile invocation was exercised"
    for call in calls:
        assert "-p" in call, f"`go test` invocation has no -p bound: {call}"
        p = int(call[call.index("-p") + 1])
        assert p == expected_p, f"`go test -p {p}` does not match the budgeted -p {expected_p}"
    if extra_env:
        assert peak == max_allowed


def _variant_limits(monkeypatch, cpus, **overrides):
    monkeypatch.setenv("CCMORPH_GATE_CPUS", str(cpus))
    for name in ("CCMORPH_GO_WORKERS", "CCMORPH_GO_P"):
        monkeypatch.delenv(name, raising=False)
    for name, value in overrides.items():
        monkeypatch.setenv(name, str(value))
    return load_script(VARIANT_SCRIPT, "test_go_variant_budget_under_test")._limits()


@pytest.mark.parametrize(
    ("cpus", "overrides", "expected"),
    [
        (1, {}, (1, 1, 1)),
        (4, {}, (4, 1, 4)),
        (4, {"CCMORPH_GO_WORKERS": 99, "CCMORPH_GO_P": 99}, (4, 1, 4)),
        (8, {"CCMORPH_GO_WORKERS": 3, "CCMORPH_GO_P": 2}, (8, 3, 2)),
        (8, {"CCMORPH_GO_WORKERS": 99, "CCMORPH_GO_P": 2}, (8, 7, 2)),
    ],
)
def test_variant_limits_default_bounded_and_overrides_clamped(monkeypatch, cpus, overrides, expected):
    cpus_seen, workers, p = _variant_limits(monkeypatch, cpus, **overrides)
    assert (cpus_seen, workers, p) == expected
    assert workers >= 1 and p >= 1
    assert workers - 1 + p <= cpus


@pytest.mark.parametrize("overrides", [
    {"CCMORPH_GO_WORKERS": 0},
    {"CCMORPH_GO_P": 0},
    {"CCMORPH_GO_WORKERS": "nope"},
    {"CCMORPH_GO_P": "-1"},
])
def test_variant_limits_reject_non_positive_overrides(monkeypatch, overrides):
    with pytest.raises(SystemExit):
        _variant_limits(monkeypatch, 4, **overrides)


class _FakePluginManager:
    def hasplugin(self, name):
        return name == "xdist"


class _FakeOptions:
    def __init__(self, numprocesses=None):
        self.numprocesses = numprocesses
        self.dist = None


class _FakeConfig:
    def __init__(self, numprocesses=None):
        self.pluginmanager = _FakePluginManager()
        self.option = _FakeOptions(numprocesses)


def _conftest_module():
    return load_script(ROOT / "tests" / "conftest.py", "ccmorph_conftest_budget_under_test")


def test_conftest_honors_gate_pytest_worker_cap(monkeypatch):
    conftest = _conftest_module()
    monkeypatch.setenv("CCMORPH_PYTEST_WORKERS", "6")
    config = _FakeConfig()
    conftest.pytest_cmdline_main(config)
    assert config.option.numprocesses == 6
    assert config.option.dist == "worksteal"


def test_conftest_keeps_auto_without_cap_and_cli_wins(monkeypatch):
    conftest = _conftest_module()
    monkeypatch.delenv("CCMORPH_PYTEST_WORKERS", raising=False)
    config = _FakeConfig()
    conftest.pytest_cmdline_main(config)
    assert config.option.numprocesses == "auto"

    monkeypatch.setenv("CCMORPH_PYTEST_WORKERS", "6")
    explicit = _FakeConfig(numprocesses=3)
    conftest.pytest_cmdline_main(explicit)
    assert explicit.option.numprocesses == 3


def test_conftest_rejects_invalid_pytest_worker_cap(monkeypatch):
    conftest = _conftest_module()
    monkeypatch.setenv("CCMORPH_PYTEST_WORKERS", "0")
    with pytest.raises(pytest.UsageError):
        conftest.pytest_cmdline_main(_FakeConfig())


CHECK_CHANGED_SCRIPT = ROOT / "scripts" / "ci" / "check-changed"


def _shim_tree(tmp_path):
    """A PATH that puts a rig-aware `make` shim in front of the real make.

    The shim records each invocation (target, MAKELEVEL, RIG_LOCAL) and then
    behaves as the delegation comment in the Makefile promises: in "offload"
    mode it answers as a held rig would and never runs the command locally;
    in "local" mode it execs the real make (with -n, so the nested call proves
    the gate expands here without re-running it), as no-rig fallback does.
    `shutil.which` resolves the real make before the PATH is changed."""
    shim_dir = tmp_path / "shim-bin"
    shim_dir.mkdir(parents=True)
    log = tmp_path / "shim.log"
    shim = shim_dir / "make"
    shim.write_text(
        "#!/bin/sh\n"
        'echo "args=$* MAKELEVEL=${MAKELEVEL:-0} RIG_LOCAL=${RIG_LOCAL:-}" >> "$SHIM_LOG"\n'
        'case "$SHIM_MODE" in\n'
        "  offload) exit 0 ;;\n"
        '  local) exec "$SHIM_REAL_MAKE" -n "$@" ;;\n'
        "esac\n"
        'echo "fake make shim: unknown SHIM_MODE" >&2\n'
        "exit 9\n",
        encoding="utf-8")
    shim.chmod(0o755)
    return shim_dir, log


def _run_make_test_with_shim(tmp_path, mode, extra_env=None):
    real_make = shutil.which("make")
    assert real_make, "no real make to place behind the shim"
    shim_dir, log = _shim_tree(tmp_path)
    env = step_subprocess_env(
        PATH=f"{shim_dir}{os.pathsep}{os.environ.get('PATH', '')}",
        SHIM_MODE=mode, SHIM_LOG=str(log), SHIM_REAL_MAKE=real_make,
        CCMORPH_GATE_CPUS="4", **(extra_env or {}))
    for var in (
        "GATE_CPUS", "GATE_PY_WORKERS", "GATE_ZSH_JOBS", "GATE_GO_BUDGET",
        "TEST_GO_BUDGET", "GATE_GO_VARIANTS", "GATE_GO_WORKERS", "GATE_GO_P",
        "MAKEFLAGS", "MFLAGS", "MAKELEVEL", "GNUMAKEFLAGS",
    ):
        env.pop(var, None)
    proc = subprocess.run(
        [real_make, "-C", str(ROOT), "test"], cwd=ROOT, env=env,
        capture_output=True, text=True, timeout=HANG_TIMEOUT)
    return proc, (log.read_text(encoding="utf-8") if log.exists() else "")


def test_make_test_delegation_reaches_path_shim_as_nested_make(tmp_path):
    """The rig-aware make on PATH is the delegating surface: `make test` must
    hand the gate to it as a nested `make gate`, never as prerequisites of the
    outer make (which would run the whole gate before any shim is consulted)."""
    proc, log = _run_make_test_with_shim(tmp_path, "local")
    assert proc.returncode == 0, (
        f"make test with a path shim failed (rc={proc.returncode}):\n"
        f"{proc.stdout}\n{proc.stderr}")
    assert "args=gate MAKELEVEL=1" in log, (
        f"the gate must reach PATH's make as a nested call:\n{log}")
    assert "zsh tests/ccmorph_test.zsh" in proc.stdout, (
        "with no rig to hold (the shim's local branch), the nested make must "
        f"expand the gate on this host:\n{proc.stdout}")


def test_make_test_offload_branch_runs_no_gate_locally(tmp_path):
    """When the shim holds (offload available), `make test` must schedule the
    whole gate with it: nothing of the gate — not one recipe line — may also
    run on this host."""
    proc, log = _run_make_test_with_shim(tmp_path, "offload")
    assert proc.returncode == 0, (
        f"make test with an offloading shim failed (rc={proc.returncode}):\n"
        f"{proc.stdout}\n{proc.stderr}")
    assert "args=gate MAKELEVEL=1" in log, (
        f"make test must hand `make gate` to PATH's make:\n{log}")
    combined = proc.stdout + proc.stderr
    for forbidden in ("test-go-variant", "pytest tests/", "zsh tests/ccmorph_test.zsh",
                      "go build", "deadcode"):
        assert forbidden not in combined, (
            f"make test ran the gate locally instead of leaving it with the shim: {forbidden}")


def test_make_test_fallback_still_hands_gate_to_path_make_with_rig_local(tmp_path):
    """RIG_LOCAL=1 is a decision of the PATH shim, so the delegation must not
    bypass it: the shim sees the nested `make gate` and RIG_LOCAL together, and
    takes its local branch there. MAKELEVEL>=1 alone must not re-offload."""
    for idx, extra in enumerate(({"RIG_LOCAL": "1"}, {})):
        proc, log = _run_make_test_with_shim(tmp_path / f"case{idx}", "local", extra)
        assert proc.returncode == 0, (
            f"make test under {extra} failed:\n{proc.stdout}\n{proc.stderr}")
        assert "MAKELEVEL=1" in log, (
            f"the nested gate call must carry MAKELEVEL>=1 for the shim's no-re-offload rule:\n{log}")
        if extra.get("RIG_LOCAL"):
            assert "RIG_LOCAL=1" in log, (
                f"the shim must still see RIG_LOCAL at the nested call:\n{log}")


def test_makefile_keeps_rig_needs_header_in_first_4096_bytes():
    """The rig places `make` by reading the `# rig-needs:` header in the first
    4096 bytes; `make test` delegates to the gate through that shim, so the
    header must stay where the shim can read it."""
    head = (ROOT / "Makefile").read_text(encoding="utf-8")[:4096]
    assert "# rig-needs:" in head


@pytest.mark.parametrize("cpus", [18, 8, 4, 3])
def test_make_gate_dry_run_bounds_zsh_shards_within_host_cores(cpus):
    out = _make_dry_run("gate", cpus)
    budget = _budget_module()
    expected_zsh = budget.gate_zsh_budget(cpus)
    zsh_jobs = int(_find(
        r"CCMORPH_TEST_JOBS=(\d+)\s+zsh tests/ccmorph_test\.zsh",
        out, "gate-launch zsh shard bound").group(1))
    assert zsh_jobs == expected_zsh and zsh_jobs >= 1

    gate_line = next((line for line in out.splitlines()
                      if "GATE_PY_WORKERS=" in line and "TEST_GO_BUDGET=" in line), "")
    budget_match = re.search(r"GATE_PY_WORKERS=(\d+) TEST_GO_BUDGET=(\d+)", gate_line)
    assert budget_match, f"gate worker budget missing: {gate_line}"
    gate_py_workers, gate_go_budget = (int(budget_match.group(i)) for i in (1, 2))
    expected_py, expected_go = budget.gate_budget(cpus)
    assert (gate_py_workers, gate_go_budget) == (expected_py, expected_go)

    go_line = _find(
        r"--no-print-directory -j(\d+) GATE_GO_WORKERS=(\d+) GATE_GO_P=(\d+) test-go-default",
        out, "test-go recursive make line")
    variants, workers, go_p = (int(go_line.group(i)) for i in (1, 2, 3))
    go_concurrency = variants * (workers - 1 + go_p)
    assert gate_py_workers + go_concurrency + zsh_jobs <= cpus, (
        f"make gate on {cpus} cores schedules {gate_py_workers} pytest + "
        f"{go_concurrency} Go + {zsh_jobs} zsh shards")


@pytest.mark.parametrize("cpus", [1, 2, 3, 4, 8, 18])
def test_gate_zsh_budget_is_positive(cpus):
    budget = _budget_module()
    zsh = budget.gate_zsh_budget(cpus)
    assert zsh >= 1
    py, go = budget.gate_budget(cpus)
    assert py >= 1 and go >= 1
    if cpus >= 3:
        assert py + zsh + go <= cpus


@pytest.mark.parametrize("cpus", [18, 4])
def test_make_check_dry_run_is_lightweight_and_does_not_launch_gate(cpus):
    out = _make_dry_run("check", cpus)
    assert "scripts/ci/check-changed" in out
    for forbidden in (
        "test-go-variant", "gate-py", "GATE_PY_WORKERS=", "GATE_GO_WORKERS=",
        "TEST_GO_BUDGET=", "CCMORPH_PYTEST_WORKERS=", "boundaries", "deadcode",
    ):
        assert forbidden not in out, f"make check expands the full gate: {forbidden}\n{out}"


def test_make_test_delegates_to_rig_offloadable_gate():
    out = _make_dry_run("test", 18)
    lines = [line.strip() for line in out.splitlines() if line.strip()]
    assert "make gate" in lines, f"make test must delegate through the shim: {lines}"
    assert not any(
        token in line
        for line in lines
        for token in ("test-go-variant", "gate-py", "GATE_PY_WORKERS=", "boundaries")
    ), f"make test ran the gate locally instead of delegating: {lines}"


def test_check_changed_plan_with_no_changes_keeps_fast_static_check(tmp_path):
    mod = load_script(CHECK_CHANGED_SCRIPT, "check_changed_under_test")
    steps = mod.plan(tmp_path, [], cpus=4)
    assert [step["name"] for step in steps] == ["gofmt"]
    assert steps[0]["argv"] == ["gofmt", "-l", "."]


def test_check_changed_plan_runs_static_checks_and_only_touched_tests(tmp_path):
    root = tmp_path
    (root / "util").mkdir()
    (root / "util" / "x.go").write_text("package util\n", encoding="utf-8")
    (root / "tests").mkdir()
    (root / "tests" / "demo_test.py").write_text("", encoding="utf-8")
    (root / "tests" / "gate_worker_budget_test.py").write_text("", encoding="utf-8")
    (root / "Makefile").write_text("", encoding="utf-8")
    mod = load_script(CHECK_CHANGED_SCRIPT, "check_changed_under_test")
    steps = mod.plan(root, ["util/x.go", "tests/demo_test.py", "Makefile"], cpus=2)
    commands = [step["argv"] for step in steps]

    assert any(argv and "gofmt" in argv[0] for argv in commands), commands
    go_steps = [argv for argv in commands if argv[:2] == ["go", "test"]]
    assert go_steps, commands
    assert "./util" in go_steps[0]
    assert "-p" in go_steps[0]

    pytest_steps = [argv for argv in commands if "pytest" in " ".join(argv)]
    assert pytest_steps, commands
    pytest_argv = pytest_steps[0]
    assert "tests/demo_test.py" in pytest_argv
    assert "tests/gate_worker_budget_test.py" in pytest_argv
    assert "tests/" not in pytest_argv
    assert "-n" in pytest_argv
    n = int(pytest_argv[pytest_argv.index("-n") + 1])
    assert 0 <= n <= 2, f"xdist workers {n} exceed the touched-test count"


def test_check_changed_dry_run_never_runs_commands(tmp_path):
    repo = tmp_path / "repo"
    repo.mkdir()
    (repo / "util").mkdir()
    (repo / "util" / "x.go").write_text("package util\n", encoding="utf-8")
    (repo / "tests").mkdir()
    (repo / "tests" / "demo_test.py").write_text("", encoding="utf-8")
    subprocess.run(["git", "init", "-q"], cwd=repo, check=True,
                   env=step_subprocess_env(), timeout=HANG_TIMEOUT)
    subprocess.run(["git", "config", "user.email", "t@example.invalid"],
                   cwd=repo, check=True, env=step_subprocess_env(), timeout=HANG_TIMEOUT)
    subprocess.run(["git", "config", "user.name", "T"], cwd=repo, check=True,
                   env=step_subprocess_env(), timeout=HANG_TIMEOUT)
    subprocess.run(["git", "add", "."], cwd=repo, check=True,
                   env=step_subprocess_env(), timeout=HANG_TIMEOUT)
    subprocess.run(["git", "commit", "-qm", "base"], cwd=repo, check=True,
                   env=step_subprocess_env(), timeout=HANG_TIMEOUT)
    (repo / "tests" / "demo_test.py").write_text("# changed\n", encoding="utf-8")
    (repo / "util" / "x.go").write_text("package util\n// changed\n", encoding="utf-8")

    proc = subprocess.run(
        [str(CHECK_CHANGED_SCRIPT), "--root", str(repo), "--dry-run"],
        cwd=repo, env=step_subprocess_env(), capture_output=True, text=True,
        timeout=HANG_TIMEOUT)
    assert proc.returncode == 0, f"{proc.stdout}\n{proc.stderr}"
    assert "go test" in proc.stdout and "./util" in proc.stdout
    assert "tests/demo_test.py" in proc.stdout
    assert "gate-py" not in proc.stdout and "test-go-variant" not in proc.stdout
    assert not (repo / ".pytest_cache").exists(), "dry-run executed the pytest step"
