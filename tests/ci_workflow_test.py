"""Every CI job ends inside merge-gate's 30 minutes, so a hung step fails and is retried (#827)."""
import re
import subprocess
import sys
import tomllib
from pathlib import Path

from support import HANG_TIMEOUT

ROOT = Path(__file__).resolve().parent.parent
CI = ROOT / ".github/workflows/ci.yml"


def job_timeouts(text):
    """{job: timeout-minutes or None}; jobs are the two-space keys under `jobs:`."""
    jobs, job = {}, None
    for line in text.split("jobs:\n", 1)[1].splitlines():
        if m := re.match(r"  ([\w-]+):\s*$", line):
            job = m.group(1)
            jobs[job] = None
        elif job and (m := re.match(r"    timeout-minutes:\s*(\d+)", line)):
            jobs[job] = int(m.group(1))
    return jobs


def test_every_job_ends_inside_merge_gates_30_minutes():
    jobs = job_timeouts(CI.read_text())
    assert {"test", "python-floor", "install-check"} <= jobs.keys()
    late = {j: t for j, t in jobs.items() if t is None or t > 30}
    assert not late, f"set timeout-minutes <= 30 on {late}: a hung step otherwise holds CI for GitHub's 6 h default"


def test_apt_gives_up_on_a_dead_mirror():
    apt_updates = [line for line in CI.read_text().splitlines()
                   if re.search(r"\bapt-get\b.*\bupdate\b", line)]
    assert apt_updates, "no apt-get update line matched in ci.yml: the matcher drifted, so this guard enforced nothing"
    for line in apt_updates:
        assert "Acquire::http::Timeout" in line, line
        assert "Acquire::Retries" in line, line


def _sh(cmd):
    return subprocess.run(["/bin/sh", "-c", cmd], cwd=ROOT, capture_output=True,
                          text=True, timeout=HANG_TIMEOUT)


def test_the_ci_manifest_suites_cover_the_suite_they_name():
    # Each rig-ci discover line is one work unit, so a suite's discover IS the suite: a glob
    # that matches nothing the repo runs reports green with the real files never executed.
    # The suite must cover what ci.yml runs.
    manifest_path = ROOT / "ci.toml"  # rig-ci's default manifest path, at the repo root
    if not manifest_path.is_file():  # an older tree keeps it under .github, where this must witness too
        manifest_path = ROOT / ".github/ci.toml"
    manifest = tomllib.loads(manifest_path.read_text())
    suites = {s["name"]: s for s in manifest.get("suite", [])}
    assert {"go-linux", "pytest-linux"} <= suites.keys(), f"manifest suites are {sorted(suites)}"

    discovered = {}
    for name, suite in suites.items():
        r = _sh(suite["discover"])
        assert r.returncode == 0, f"suite {name}: discover exited {r.returncode}: {r.stderr.strip()}"
        discovered[name] = {ln.strip() for ln in r.stdout.splitlines() if ln.strip()}

    # pytest-linux must discover exactly the union of ci.yml's shard-tests shards, minus the
    # file conftest.py collect_ignores — the set each shard's files come from.
    suite_files = set()
    for shard in range(1, 9):
        r = subprocess.run([sys.executable, "scripts/ci/shard-tests", str(shard), "8"],
                           cwd=ROOT, capture_output=True, text=True, timeout=HANG_TIMEOUT)
        assert r.returncode == 0, f"shard-tests {shard}/8: {r.stderr.strip()}"
        suite_files |= {ln.strip() for ln in r.stdout.splitlines() if ln.strip()}
    suite_files -= {"tests/timeout_verdict_test.py"}
    missing = sorted(suite_files - discovered["pytest-linux"])
    extra = sorted(discovered["pytest-linux"] - suite_files)
    assert not missing and not extra, (
        f"pytest-linux suite is broken: discovers {len(discovered['pytest-linux'])} of the suite's "
        f"{len(suite_files)} files; missing {missing[:5]}, extra {extra[:5]}")

    go_list = {ln.strip() for ln in _sh("go list ./...").stdout.splitlines() if ln.strip()}
    assert discovered["go-linux"] == go_list, "go-linux discovers a package set other than `go list ./...`"

    # The discovered files must be runnable where the worker runs them: ci.yml builds the shim
    # and passes an absolute CCMORPH_LIB_DIR; the manifest must carry both, in a form the
    # worker's `/bin/sh -c` expands — a literal "$PWD/lib" in an `env` table is never expanded.
    pytest_suite = suites["pytest-linux"]
    assert "make shim" in pytest_suite.get("setup", ""), (
        "pytest-linux declares no setup building libexec/ccmorph-core: the files red on a missing shim")
    assert 'CCMORPH_LIB_DIR="$PWD' in pytest_suite.get("run", ""), (
        "pytest-linux run does not carry CCMORPH_LIB_DIR at the absolute value ci.yml passes ($PWD/lib)")

    # With coverage restored, a ceiling under the slowest single unit turns the real suite red:
    # `go test -count=1 ./util` runs 91 s serial, the heaviest single pytest file (doctor_test.py)
    # ~45 s. Ceilings must nest, and the per-file pytest ceiling must clear pytest.ini's own 60 s
    # per-test timeout to be the one that ever fires.
    for name, suite in suites.items():
        assert suite["unit_timeout_s"] <= suite["timeout_s"] <= manifest["run_timeout_s"], (
            f"suite {name}: unit_timeout_s/timeout_s/run_timeout_s do not nest")
    assert suites["go-linux"]["unit_timeout_s"] >= 120, (
        "go-linux unit_timeout_s is under the measured 91 s serial `go test ./util` run")
    assert suites["pytest-linux"]["unit_timeout_s"] >= 60, (
        "pytest-linux unit_timeout_s is under a measured single-file run (doctor_test.py ~45 s); "
        "under pytest.ini's 60 s per-test ceiling it could never time out a hung file")
