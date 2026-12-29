"""Self-tests for scripts/ci/check-coverage."""
from importlib.machinery import SourceFileLoader
from importlib.util import module_from_spec, spec_from_loader
from pathlib import Path
from subprocess import CompletedProcess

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
        ("go", "test", "-cover", passing, pkg): (
            f"ok\t{passing}\t(cached)\tcoverage: 80.0% of statements\n" + result.format(pkg=pkg)
        ),
    }

    def run(argv, **_kwargs):
        return CompletedProcess(argv, 0, outputs[tuple(argv)])

    monkeypatch.setattr(mod.subprocess, "run", run)
    assert mod.main([]) == exit_code
    captured = capsys.readouterr()
    if exit_code:
        assert pkg in captured.err
        assert message in captured.err
    else:
        assert message in captured.out
