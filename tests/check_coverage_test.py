"""Self-tests for scripts/ci/check-coverage."""
from importlib.machinery import SourceFileLoader
from importlib.util import module_from_spec, spec_from_loader
from pathlib import Path
from subprocess import STDOUT, CompletedProcess

import pytest

ROOT = Path(__file__).resolve().parents[1]
SCRIPT = ROOT / "scripts" / "ci" / "check-coverage"


def _load():
    loader = SourceFileLoader("check_coverage", str(SCRIPT))
    spec = spec_from_loader("check_coverage", loader)
    mod = module_from_spec(spec)
    loader.exec_module(mod)
    return mod


def test_check_coverage_evaluates_passing_and_failing_packages():
    mod = _load()
    sample = "\n".join([
        "ok  \tgithub.com/akleizor/ccmorph/shim\t0.42s\tcoverage: 86.8% of statements",
        "ok  \tgithub.com/akleizor/ccmorph/cli\t1.20s\tcoverage: 79.9% of statements",
        "?   \tgithub.com/akleizor/ccmorph/empty\t[no test files]",
        "github.com/akleizor/ccmorph/untested\t\tcoverage: 0.0% of statements",
        "ok  \tgithub.com/akleizor/ccmorph/types\t0.01s\tcoverage: [no statements]",
    ])
    measured, missing, below = mod.evaluate_output(sample, 80.0)
    assert measured == 3
    assert missing == ["github.com/akleizor/ccmorph/empty", "github.com/akleizor/ccmorph/untested"]
    assert below == [("github.com/akleizor/ccmorph/cli", 79.9)]


@pytest.mark.parametrize(
    ("result", "exit_code", "message"),
    [
        pytest.param("{pkg}\t\tcoverage: 0.0% of statements", 1, "0.0%", id="go-1-27-no-tests"),
        pytest.param("?\t{pkg}\t[no test files]", 1, "no test files", id="legacy-no-tests"),
        pytest.param("", 1, "missing", id="omitted-package"),
        pytest.param("{pkg}\tunrecognized output", 1, "missing", id="unrecognized-package"),
        pytest.param("ok\t{pkg}\t0.10s\tcoverage: [no statements]", 0, "all 2", id="no-statements"),
        pytest.param("ok\t{pkg}\t0.10s\tcoverage: 100.0% of statements", 0, "all 2", id="above-floor"),
    ],
)
def test_check_coverage_accounts_for_every_listed_package(monkeypatch, capsys, result, exit_code, message):
    mod = _load()
    passing = "github.com/akleizor/ccmorph/shim"
    pkg = "github.com/akleizor/ccmorph/other"
    outputs = {
        ("go", "list", "./..."): f"{passing}\n{pkg}\n",
        ("go", "test", "-p", "1", "-cover", passing, pkg): (
            f"ok\t{passing}\t(cached)\tcoverage: 80.0% of statements\n" + result.format(pkg=pkg)
        ),
    }

    def run(argv, *, stderr, **_kwargs):
        stdout = outputs[tuple(argv)]
        if argv == ["go", "list", "./..."]:
            noise = "go: downloading example.org/dependency v1.0.0\n"
            if stderr == STDOUT:
                return CompletedProcess(argv, 0, noise + stdout)
            return CompletedProcess(argv, 0, stdout, noise)
        return CompletedProcess(argv, 0, stdout)

    monkeypatch.setattr(mod.subprocess, "run", run)
    # --workers 1 pins the budget so the fake sees one bounded `go test -p 1`
    # instead of a host-core-dependent fan-out.
    assert mod.main(["--workers", "1"]) == exit_code
    captured = capsys.readouterr()
    if exit_code:
        assert pkg in captured.err
        assert message in captured.err
    else:
        assert message in captured.out


def test_check_coverage_shards_cli_and_merges_covdata(monkeypatch, capsys):
    mod = _load()
    cli = "github.com/akleizor/ccmorph/cli"
    shim = "github.com/akleizor/ccmorph/shim"
    seen_covdirs = []

    def fake_run(argv, **_kwargs):
        if argv == ["go", "list", "./..."]:
            return CompletedProcess(argv, 0, f"{cli}\n{shim}\n")
        if argv[:4] == ["go", "test", "-c", "-cover"]:
            return CompletedProcess(argv, 0, "")
        if len(argv) >= 2 and argv[1] == "-test.list":
            return CompletedProcess(argv, 0, "TestOne\nTestTwo\nTestThree\n")
        if any(a.startswith("-test.gocoverdir=") for a in argv):
            seen_covdirs.append(next(a.split("=", 1)[1] for a in argv if a.startswith("-test.gocoverdir=")))
            return CompletedProcess(argv, 0, "PASS\n")
        if argv[:3] == ["go", "tool", "covdata"]:
            return CompletedProcess(argv, 0, f"\t{cli}\t\tcoverage: 81.2% of statements\n")
        # A 4-worker budget splits into 2 shard buckets + `go test -p 2`, so
        # the two concurrent groups together never exceed the budget.
        if argv[:4] == ["go", "test", "-p", "2"]:
            return CompletedProcess(argv, 0, f"ok\t{shim}\t0.10s\tcoverage: 86.0% of statements\n")
        raise AssertionError(f"unexpected command: {argv}")

    monkeypatch.delenv("CCMORPH_COVERAGE_WORKERS", raising=False)
    monkeypatch.setattr(mod.subprocess, "run", fake_run)
    assert mod.main(["--workers", "4"]) == 0
    assert len(seen_covdirs) == 2
    assert "all 2 Go packages >= 80.0%" in capsys.readouterr().out


def test_check_coverage_shards_multiple_packages_within_shard_budget(monkeypatch, capsys):
    import threading

    mod = _load()
    cli = "github.com/akleizor/ccmorph/cli"
    ops = "github.com/akleizor/ccmorph/cli/ops"
    shim = "github.com/akleizor/ccmorph/shim"
    covdirs_by_pkg = {cli: [], ops: []}
    active = 0
    peak = 0
    lock = threading.Lock()

    def fake_run(argv, **kwargs):
        nonlocal active, peak
        if argv == ["go", "list", "./..."]:
            return CompletedProcess(argv, 0, f"{cli}\n{ops}\n{shim}\n")
        if argv[:4] == ["go", "test", "-c", "-cover"]:
            return CompletedProcess(argv, 0, "")
        if len(argv) >= 2 and argv[1] == "-test.list":
            return CompletedProcess(argv, 0, "TestA\nTestB\nTestC\nTestD\nTestE\n")
        if any(a.startswith("-test.gocoverdir=") for a in argv):
            covdir = next(a.split("=", 1)[1] for a in argv if a.startswith("-test.gocoverdir="))
            rel = Path(kwargs["cwd"]).relative_to(ROOT).as_posix()
            pkg = f"github.com/akleizor/ccmorph/{rel}"
            with lock:
                covdirs_by_pkg[pkg].append(covdir)
                active += 1
                peak = max(peak, active)
            try:
                return CompletedProcess(argv, 0, "PASS\n")
            finally:
                with lock:
                    active -= 1
        if argv[:3] == ["go", "tool", "covdata"]:
            for pkg, covdirs in covdirs_by_pkg.items():
                if any(d in arg for arg in argv for d in covdirs):
                    return CompletedProcess(argv, 0, f"\t{pkg}\t\tcoverage: 84.0% of statements\n")
            raise AssertionError(f"unexpected covdata call: {argv}")
        if argv[:4] == ["go", "test", "-p", "4"]:
            return CompletedProcess(argv, 0, f"ok\t{shim}\t0.10s\tcoverage: 86.0% of statements\n")
        raise AssertionError(f"unexpected command: {argv}")

    monkeypatch.delenv("CCMORPH_COVERAGE_WORKERS", raising=False)
    monkeypatch.setattr(mod.subprocess, "run", fake_run)
    assert mod.main(["--workers", "8"]) == 0
    assert len(covdirs_by_pkg[cli]) == 4
    assert len(covdirs_by_pkg[ops]) == 4
    assert peak <= 4
    assert "all 3 Go packages >= 80.0%" in capsys.readouterr().out
