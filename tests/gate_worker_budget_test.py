"""Worker concurrency budget for `make gate` / `make test-go` (#2257).

`make gate` runs pytest and six Go variant passes at once. The budgets computed
by scripts/ci/gate-budget and passed through the Makefile must keep the total
Go + Python worker count at or below the host core count, while the gate still
launches gate-py and test-go in parallel rather than chaining them.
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
COVERAGE_SCRIPT = ROOT / "scripts" / "ci" / "check-coverage"
RACE_SCRIPT = ROOT / "scripts" / "ci" / "test-go-race"


def _budget_module():
    return load_script(BUDGET_SCRIPT, "gate_budget_under_test")


def _coverage_module():
    return load_script(COVERAGE_SCRIPT, "check_coverage_budget_under_test")


def _race_module():
    return load_script(RACE_SCRIPT, "test_go_race_shard_under_test")


@pytest.mark.parametrize("total", [1, 2, 3])
def test_race_shards_partition_every_package_and_test_once(total):
    race = _race_module()
    split = [pkg for pkg, _ in race.SPLIT_PKGS]
    pkgs = ["acpbridge", "adapter", *split, "util", "wire"]
    sizes = {pkg: len(pkg) * 100 for pkg in pkgs}
    tests_by_pkg = {
        pkg: [f"Test{pkg.replace('/', '_').title()}{i:02d}" for i in range(17)]
        for pkg in split
    }
    tagged = [f"TestTagged{i:02d}" for i in range(19)]
    seen_pkgs, seen_tests, seen_tagged = [], [], []
    for idx in range(total):
        for kind, payload in race.plan_shard(pkgs, sizes, tests_by_pkg, tagged, idx, total):
            if kind == "other":
                seen_pkgs.extend(payload)
            elif kind == "tests":
                pkg, tests = payload
                assert tests, f"empty race bucket for {pkg}"
                seen_tests.extend((pkg, test) for test in tests)
            elif kind == "tagged":
                assert payload, "empty tagged race bucket"
                seen_tagged.extend(payload)
            else:
                raise AssertionError(f"unexpected race shard job {kind!r}")
    assert sorted(seen_pkgs) == sorted(p for p in pkgs if p not in split), (
        "every whole package must run in exactly one race shard")
    assert sorted(seen_tests) == sorted(
        (pkg, test) for pkg, tests in tests_by_pkg.items() for test in tests), (
        "every test of a split package must run in exactly one race bucket")
    assert sorted(seen_tagged) == sorted(tagged), (
        "every tagged CLI harness race test must run in exactly one bucket")


def test_race_plan_skips_tagged_cli_without_the_cli_package():
    race = _race_module()
    kinds = [kind for kind, _ in race.plan_shard(["util"], {}, {}, ["TestT"], 0, 2)]
    assert kinds == ["other"]


def test_race_shard_spec_defaults_and_rejects_bad_specs():
    race = _race_module()
    assert race.parse_shard("") == (0, 1)
    assert race.parse_shard("2/3") == (1, 3)
    for bad in ("0/2", "3/2", "x/2", "1/2/3"):
        with pytest.raises(SystemExit):
            race.parse_shard(bad)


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


@pytest.mark.parametrize("cpus", [18, 8, 4, 3, 2, 1])
def test_gate_zsh_share_and_parallel_phase_fit_host_cores(cpus):
    budget = _budget_module()
    py, go = budget.gate_budget(cpus)
    zsh = budget.gate_zsh_workers(cpus)
    assert 1 <= zsh <= cpus
    assert py >= 1 and go >= 1
    if budget.gate_zsh_concurrent(cpus):
        assert zsh + py + go <= cpus, (
            f"gate on {cpus} cores budgets {zsh} zsh + {py} pytest + {go} Go workers")
    else:
        assert cpus < 3
        assert not budget.gate_zsh_concurrent(cpus)
        if cpus == 2:
            assert py + go <= cpus


def test_gate_zsh_share_uses_otherwise_idle_go_budget_on_18_cores():
    budget = _budget_module()
    py, go = budget.gate_budget(18)
    zsh = budget.gate_zsh_workers(18)
    variants, workers, p = budget.test_go_budget(go)
    go_concurrency = variants * (workers - 1 + p)
    assert zsh >= 8, f"18-core gate needs >=8 zsh shards to stay under 60 s, got {zsh}"
    assert py >= 4, f"18-core gate needs >=4 pytest workers to stay under 60 s, got {py}"
    assert py + go_concurrency + zsh == 18, (
        f"18-core gate stranded {18 - (py + go_concurrency + zsh)} idle cores: "
        f"py={py} go={go} (concurrency={go_concurrency}) zsh={zsh}")


@pytest.mark.parametrize("workers", [18, 8, 4, 3, 2, 1])
def test_coverage_split_keeps_combined_workers_within_budget(workers):
    shards, direct_p = _coverage_module().coverage_split(workers)
    assert shards >= 1 and direct_p >= 1
    if workers >= 2:
        assert shards + direct_p <= workers, (
            f"a {workers}-worker coverage budget peaks at {shards + direct_p} concurrent processes")
    else:
        assert shards == 1 and direct_p == 1, (
            "a 1-worker budget must serialize both coverage groups to one process")


def _make_dry_run(target, cpus):
    env = step_subprocess_env(CCMORPH_GATE_CPUS=str(cpus))
    for var in (
        "GATE_CPUS", "GATE_PY_WORKERS", "GATE_GO_BUDGET", "TEST_GO_BUDGET",
        "GATE_GO_VARIANTS", "GATE_GO_WORKERS", "GATE_GO_P",
        "GATE_ZSH_WORKERS", "GATE_HARNESS_READY", "CCMORPH_TEST_JOBS",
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


@pytest.mark.parametrize("cpus", [18, 4, 2])
def test_make_gate_dry_run_passes_bounded_workers_and_keeps_suites_parallel(cpus):
    out = _make_dry_run("gate", cpus)
    budget = _budget_module()
    expected_py, expected_go = budget.gate_budget(cpus)
    expected_zsh = budget.gate_zsh_workers(cpus)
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
    target_names = [t for t in targets if "=" not in t]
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

    # The coverage runner's total worker cap must be visible in the dry run
    # (its `go test -p` split happens inside Python, so --workers is the only
    # signal make -n can carry), and the two groups check-coverage runs
    # concurrently must together fit the host core count.
    coverage_workers = int(_find(
        r"python3 scripts/ci/check-coverage --floor 80 --workers (\d+)",
        out, "check-coverage worker budget").group(1))
    assert 1 <= coverage_workers <= cpus, (
        f"check-coverage gets {coverage_workers} workers on {cpus} cores")
    cov_shards, cov_direct_p = _coverage_module().coverage_split(coverage_workers)
    if coverage_workers >= 2:
        assert cov_shards + cov_direct_p <= cpus, (
            f"check-coverage peaks at {cov_shards + cov_direct_p} concurrent "
            f"workers on {cpus} cores")

    # Whole-schedule accounting: gate-configure and the test-harness build run
    # serially in the build-check phase, test-harness carries an explicit -p
    # bound, and the remaining parallel phase plus any serialized zsh phase
    # stay inside the host core count.
    assert "gate-configure" in build_line.split(), (
        f"gate-configure must be serialized with the build checks: {build_line}")
    assert "test-harness" in build_line.split(), (
        f"test-harness must be built in the serial phase before the suites: {build_line}")
    assert "gate-configure" not in target_names, (
        f"gate-configure must not run alongside the budgeted suites: {target_names}")
    assert "test-harness" not in target_names, (
        f"test-harness must not build alongside the budgeted suites: {target_names}")
    assert "build" in build_line.split() and "check-psgrace" in build_line.split(), (
        f"build and check-psgrace must be serialized in the build-check phase: {build_line}")
    assert "build" not in target_names and "check-psgrace" not in target_names, (
        f"build and check-psgrace must not run alongside the budgeted suites: {target_names}")
    harness_p = int(_find(r"^go build -p (\d+) -tags ccmorph_test_harness ", out,
                          "test-harness go build -p").group(1))
    assert 1 <= harness_p <= cpus

    zsh_lines = [line for line in out.splitlines() if "zsh tests/ccmorph_test.zsh" in line]
    assert len(zsh_lines) == 1, (
        f"expected one gate-launch command, got {len(zsh_lines)}:\n{out}")
    zsh_jobs = int(_find(r"CCMORPH_TEST_JOBS=(\d+)\s+zsh tests/ccmorph_test\.zsh",
                         zsh_lines[0], "gate-launch shard cap").group(1))
    assert zsh_jobs == expected_zsh, (
        f"gate-launch shards {zsh_jobs} do not match the budgeted {expected_zsh}")
    assert 1 <= zsh_jobs <= cpus
    if budget.gate_zsh_concurrent(cpus):
        assert "gate-launch" in target_names
        concurrent_zsh = zsh_jobs
    else:
        assert "gate-launch" not in target_names, (
            f"on {cpus} cores gate-launch must be serialized, not parallel: {target_names}")
        zsh_phase_line = next((line for line in out.splitlines()
                               if "-j1" in line and "gate-launch" in line.split()), "")
        assert zsh_phase_line, f"serialized gate-launch phase not found:\n{out}"
        assert out.splitlines().index(zsh_phase_line) > out.splitlines().index(gate_line), (
            f"gate-launch must run after the budgeted suite phase: {zsh_phase_line} / {gate_line}")
        concurrent_zsh = 0

    go_peak = max(gate_go_budget, concurrency)
    assert gate_py_workers + go_peak + concurrent_zsh <= cpus, (
        f"make gate on {cpus} cores schedules {gate_py_workers} pytest + "
        f"{go_peak} Go + {concurrent_zsh} zsh workers")
    assert gate_py_workers + max(vet_p, build_p) + concurrent_zsh <= cpus
    all_ps = [int(v) for v in re.findall(r"(?<![\w-])-p (\d+)\b", out)]
    assert all_ps and max(all_ps) <= cpus, (
        f"make gate on {cpus} cores asks for {max(all_ps)} workers in one go")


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


def test_conftest_skips_harness_build_when_preflight_asks(monkeypatch):
    conftest = _conftest_module()
    calls = []
    monkeypatch.setattr(conftest.subprocess, "call", lambda *a, **k: calls.append(a) or 0)
    monkeypatch.setenv("CCMORPH_PYTEST_NO_HARNESS", "1")
    config = _FakeConfig()
    config.option.collectonly = False
    conftest.pytest_cmdline_main(config)
    assert calls == [], "CCMORPH_PYTEST_NO_HARNESS=1 must skip the harness build"

    monkeypatch.delenv("CCMORPH_PYTEST_NO_HARNESS", raising=False)
    monkeypatch.delenv("_CCM_TEST_CORE_BUILT_ROOT", raising=False)
    building = _FakeConfig()
    building.option.collectonly = False
    conftest.pytest_cmdline_main(building)
    assert calls, "without the opt-out the session must still build libexec/ccmorph-test"
