"""Self-tests for scripts/ci/check-coverage."""
from importlib.machinery import SourceFileLoader
from importlib.util import module_from_spec, spec_from_loader
from pathlib import Path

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
        "ok  \tgithub.com/akleizor/ccmorph/types\t0.01s\tcoverage: [no statements]",
    ])
    measured, missing, below = mod.evaluate_output(sample, 80.0)
    assert measured == 3
    assert missing == ["github.com/akleizor/ccmorph/empty"]
    assert below == [("github.com/akleizor/ccmorph/cli", 79.9)]


def test_check_coverage_passes_when_all_packages_meet_floor():
    mod = _load()
    sample = "\n".join([
        "ok  \tgithub.com/akleizor/ccmorph/shim\t(cached)\tcoverage: 80.0% of statements",
        "ok  \tgithub.com/akleizor/ccmorph/util/budget\t0.10s\tcoverage: 100.0% of statements",
    ])
    measured, missing, below = mod.evaluate_output(sample, 80.0)
    assert measured == 2
    assert missing == []
    assert below == []
