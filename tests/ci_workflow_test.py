"""Check CI time bounds and the gate's verdict on job results."""
import importlib.machinery
import importlib.util
import json
import os
import re
import shutil
import subprocess
import sys
from pathlib import Path
from textwrap import dedent

import pytest

from support import HANG_TIMEOUT

CI = Path(__file__).resolve().parent.parent / ".github/workflows/ci.yml"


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


ROOT = Path(__file__).resolve().parent.parent
SCRIPTS = ROOT / "scripts/ci"
PRECOMPILE = SCRIPTS / "precompile-go"

STUB_GO = r'''#!/bin/sh
if [ "$1" = "list" ]; then
  if [ "$2" = "-m" ]; then
    echo example.com/synthetic
    exit 0
  fi
  if [ -n "$STUB_GO_NO_PACKAGES" ]; then
    exit 0
  fi
  printf '%s\n' example.com/synthetic example.com/synthetic/_root \
    example.com/synthetic/foo__bar example.com/synthetic/foo/bar
  exit 0
fi
if [ "$1" = "test" ]; then
  if [ -n "$STUB_GO_FAIL" ]; then
    case "$*" in
      *"./$STUB_GO_FAIL"*) echo "stub go: $STUB_GO_FAIL cannot compile" >&2; exit 1 ;;
    esac
  fi
  if [ -n "$STUB_GO_SILENT" ]; then
    case "$*" in
      *"./$STUB_GO_SILENT"*) exit 0 ;;
    esac
  fi
  out=""
  prev=""
  for arg in "$@"; do
    if [ "$prev" = "-o" ]; then out="$arg"; fi
    prev="$arg"
  done
  printf '#!/bin/sh\nprintf "fake %%s ran in %%s\\n" "${0##*/}" "$PWD"\n' > "$out"
  chmod +x "$out"
  exit 0
fi
exit 1
'''


def clean_env(path_value=None):
    env = {}
    for key in ("HOME", "TMPDIR", "TEMP", "TMP", "LANG", "LC_ALL"):
        if os.environ.get(key):
            env[key] = os.environ[key]
    env["PATH"] = path_value if path_value is not None else os.environ.get("PATH", "/usr/bin:/bin")
    return env


def make_repo(base, packages):
    repo = base / "repo"
    (repo / "scripts" / "ci").mkdir(parents=True)
    for name in ("test-go-variant", "precompile-go"):
        shutil.copyfile(str(SCRIPTS / name), str(repo / "scripts" / "ci" / name))
        os.chmod(str(repo / "scripts" / "ci" / name), 0o755)
    for rel in packages:
        (repo if rel == "." else repo / rel).mkdir(parents=True, exist_ok=True)
    return repo


def make_nogo_dir(base):
    nogo = base / "nogo"
    nogo.mkdir()
    return nogo


def run_variant(repo, extra, path_value=None):
    env = clean_env(path_value)
    env.update(extra)
    return subprocess.run(
        [sys.executable, "-I", str(repo / "scripts" / "ci" / "test-go-variant")],
        cwd=str(repo),
        env=env,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
        timeout=HANG_TIMEOUT,
    )


def run_precompile(repo, dest, path_value, extra=None):
    env = clean_env(path_value)
    env.update(extra or {})
    return subprocess.run(
        [sys.executable, "-I", str(repo / "scripts" / "ci" / "precompile-go"), str(dest)],
        cwd=str(repo),
        env=env,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
        timeout=HANG_TIMEOUT,
    )


def install_stub_go(base):
    bin_dir = base / "stub-bin"
    bin_dir.mkdir()
    stub = bin_dir / "go"
    stub.write_text(STUB_GO)
    stub.chmod(0o755)
    return bin_dir


def write_binary(path, label):
    path.write_text("#!/bin/sh\nprintf 'fake %s ran in %%s\\n' \"$PWD\"\n" % label)
    path.chmod(0o755)


def write_sharded_binary(path, label):
    path.write_text(
        "#!/bin/sh\n"
        "case \"$1\" in\n"
        "  -test.list) printf 'TestOne\\nTestTwo\\n'; exit 0 ;;\n"
        "esac\n"
        "printf 'fake %s ran in %%s\\n' \"$PWD\"\n" % label
    )
    path.chmod(0o755)


def write_manifest(prebuilt, pairs):
    (prebuilt / "packages.txt").write_text(
        "".join("%s\t%s\n" % pair for pair in pairs)
    )


def test_other_mode_rejects_prebuilt_dir_without_a_manifest(tmp_path):
    repo = make_repo(tmp_path, ["router"])
    prebuilt = tmp_path / "gotest"
    prebuilt.mkdir()
    write_binary(prebuilt / "router.test", "router")
    got = run_variant(repo, {
        "CCMORPH_GO_JOB_SHARD": "other",
        "CCMORPH_GO_PREBUILT_DIR": str(prebuilt),
        "CCMORPH_GO_INCLUDE_OTHER": "1",
    })
    assert got.returncode != 0, got.stdout + got.stderr
    assert "packages.txt" in got.stderr, got.stderr
    assert "fake router ran" not in got.stdout


def test_other_mode_names_every_missing_or_invalid_package(tmp_path):
    repo = make_repo(tmp_path, ["router", "adapter", "profile"])
    prebuilt = tmp_path / "gotest"
    prebuilt.mkdir()
    write_binary(prebuilt / "router.test", "router")
    write_manifest(prebuilt, [
        ("router", "router.test"),
        ("adapter", "adapter.test"),
        ("profile", "profile.test"),
    ])

    got = run_variant(repo, {
        "CCMORPH_GO_JOB_SHARD": "other",
        "CCMORPH_GO_PREBUILT_DIR": str(prebuilt),
    })
    assert got.returncode != 0, got.stdout + got.stderr
    assert "adapter" in got.stderr and "profile" in got.stderr, got.stderr
    assert "fake router ran" not in got.stdout

    got = run_variant(repo, {
        "CCMORPH_GO_JOB_SHARD": "other-2/3",
        "CCMORPH_GO_PREBUILT_DIR": str(prebuilt),
    })
    assert got.returncode != 0, got.stdout + got.stderr
    assert "adapter" in got.stderr and "profile" in got.stderr, got.stderr
    assert "fake router ran" not in got.stdout

    write_binary(prebuilt / "adapter.test", "adapter")
    write_binary(prebuilt / "profile.test", "profile")
    os.chmod(str(prebuilt / "adapter.test"), 0o644)
    got = run_variant(repo, {
        "CCMORPH_GO_JOB_SHARD": "other",
        "CCMORPH_GO_PREBUILT_DIR": str(prebuilt),
    })
    assert got.returncode != 0, got.stdout + got.stderr
    assert "adapter" in got.stderr and "not executable" in got.stderr, got.stderr
    assert "fake adapter ran" not in got.stdout

    os.chmod(str(prebuilt / "adapter.test"), 0o755)
    shutil.rmtree(str(repo / "profile"))
    got = run_variant(repo, {
        "CCMORPH_GO_JOB_SHARD": "other",
        "CCMORPH_GO_PREBUILT_DIR": str(prebuilt),
    })
    assert got.returncode != 0, got.stdout + got.stderr
    assert "profile" in got.stderr, got.stderr

    got = run_variant(repo, {
        "CCMORPH_GO_JOB_SHARD": "other",
        "CCMORPH_GO_PREBUILT_DIR": str(tmp_path / "absent"),
    })
    assert got.returncode != 0, got.stdout + got.stderr
    assert "absent" in got.stderr, got.stderr


def test_manifest_rejects_empty_malformed_duplicate_and_traversing_entries(tmp_path):
    repo = make_repo(tmp_path, ["router", "adapter"])
    prebuilt = tmp_path / "gotest"
    prebuilt.mkdir()
    write_binary(prebuilt / "router.test", "router")
    cases = [
        ("", "lists no packages"),
        ("router\n", "expected"),
        ("router\trouter.test\nrouter\trouter.test\n", "listed twice"),
        ("router\trouter.test\nadapter\trouter.test\n", "listed twice"),
        ("../router\trouter.test\n", "unsafe package path"),
        ("/etc/passwd\trouter.test\n", "unsafe package path"),
        ("router\t.hidden.test\n", "unsafe binary name"),
        ("router\tsub/router.test\n", "unsafe binary name"),
        ("router\trouter.txt\n", "unsafe binary name"),
    ]
    for content, expected in cases:
        (prebuilt / "packages.txt").write_text(content)
        got = run_variant(repo, {
            "CCMORPH_GO_JOB_SHARD": "other",
            "CCMORPH_GO_PREBUILT_DIR": str(prebuilt),
        })
        assert got.returncode != 0, content
        assert expected in got.stderr, (content, got.stderr)
        assert "fake router ran" not in got.stdout, content


def test_sharded_include_other_requires_every_expected_package(tmp_path):
    repo = make_repo(tmp_path, ["util", "cli", "ctxwindow", "router", "adapter"])
    prebuilt = tmp_path / "gotest"
    prebuilt.mkdir()
    for name in ("util", "cli", "ctxwindow", "router"):
        write_sharded_binary(prebuilt / (name + ".test"), name)
    write_manifest(prebuilt, [
        (name, name + ".test")
        for name in ("util", "cli", "ctxwindow", "router", "adapter")
    ])
    nogo = make_nogo_dir(tmp_path)

    got = run_variant(repo, {
        "CCMORPH_GO_JOB_SHARD": "1/2",
        "CCMORPH_GO_PREBUILT_DIR": str(prebuilt),
        "CCMORPH_GO_INCLUDE_OTHER": "1",
        "CCMORPH_GO_SHARDS": "1",
    }, path_value=str(nogo))
    assert got.returncode != 0, got.stdout + got.stderr
    assert "adapter" in got.stderr, got.stderr

    write_sharded_binary(prebuilt / "adapter.test", "adapter")
    os.remove(str(prebuilt / "util.test"))
    got = run_variant(repo, {
        "CCMORPH_GO_JOB_SHARD": "1/2",
        "CCMORPH_GO_PREBUILT_DIR": str(prebuilt),
        "CCMORPH_GO_INCLUDE_OTHER": "1",
        "CCMORPH_GO_SHARDS": "1",
    }, path_value=str(nogo))
    assert got.returncode != 0, got.stdout + got.stderr
    assert "util" in got.stderr, got.stderr

    got = run_variant(repo, {
        "CCMORPH_GO_JOB_SHARD": "1/2",
        "CCMORPH_GO_INCLUDE_OTHER": "1",
    }, path_value=str(nogo))
    assert got.returncode != 0, got.stdout + got.stderr
    assert "CCMORPH_GO_PREBUILT_DIR" in got.stderr, got.stderr


def test_sharded_include_other_complete_dir_runs_every_package_without_go(tmp_path):
    names = ("util", "cli", "ctxwindow", "router", "adapter")
    repo = make_repo(tmp_path, list(names))
    prebuilt = tmp_path / "gotest"
    prebuilt.mkdir()
    for name in names:
        write_sharded_binary(prebuilt / (name + ".test"), name)
    write_manifest(prebuilt, [(name, name + ".test") for name in names])
    nogo = make_nogo_dir(tmp_path)

    outputs = {}
    for shard in ("1/2", "2/2"):
        got = run_variant(repo, {
            "CCMORPH_GO_JOB_SHARD": shard,
            "CCMORPH_GO_PREBUILT_DIR": str(prebuilt),
            "CCMORPH_GO_INCLUDE_OTHER": "1",
            "CCMORPH_GO_SHARDS": "1",
        }, path_value=str(nogo))
        assert got.returncode == 0, got.stdout + got.stderr
        outputs[shard] = got.stdout

    combined = outputs["1/2"] + outputs["2/2"]
    for name in names:
        assert "fake %s ran" % name in combined, combined
    assert "fake ctxwindow ran" in outputs["1/2"]
    assert "fake ctxwindow ran" not in outputs["2/2"]


def test_precompile_go_manifest_names_packages_injectively(tmp_path):
    repo = make_repo(tmp_path, [".", "_root", "foo__bar", "foo/bar"])
    stub = install_stub_go(tmp_path)
    prebuilt = tmp_path / "gotest"
    got = run_precompile(repo, prebuilt, str(stub) + os.pathsep + "/usr/bin:/bin")
    assert got.returncode == 0, got.stdout + got.stderr

    pairs = dict(
        line.split("\t")
        for line in (prebuilt / "packages.txt").read_text().splitlines()
        if line
    )
    assert pairs == {
        ".": "_root.test",
        "_root": "_uroot.test",
        "foo__bar": "foo_u_ubar.test",
        "foo/bar": "foo_sbar.test",
    }, pairs
    for name in pairs.values():
        assert not name.startswith("."), name
        assert "/" not in name and "\\" not in name, name
        assert os.access(str(prebuilt / name), os.X_OK), name

    nogo = make_nogo_dir(tmp_path)
    got = run_variant(repo, {
        "CCMORPH_GO_JOB_SHARD": "other",
        "CCMORPH_GO_PREBUILT_DIR": str(prebuilt),
    }, path_value=str(nogo))
    assert got.returncode == 0, got.stdout + got.stderr
    for rel in (".", "_root", "foo__bar", "foo/bar"):
        pkg_dir = repo if rel == "." else repo / rel
        assert "ran in %s" % pkg_dir in got.stdout, (rel, got.stdout)
    assert "ran in %s/foo/bar" % repo in got.stdout
    assert "ran in %s/foo__bar" % repo in got.stdout


def test_precompile_go_leaves_no_manifest_when_a_compile_fails(tmp_path):
    repo = make_repo(tmp_path, [])
    stub = install_stub_go(tmp_path)
    prebuilt = tmp_path / "gotest"
    prebuilt.mkdir()
    (prebuilt / "packages.txt").write_text("stale\tentry\n")
    path_value = str(stub) + os.pathsep + "/usr/bin:/bin"

    got = run_precompile(repo, prebuilt, path_value, {"STUB_GO_FAIL": "foo__bar"})
    assert got.returncode != 0, got.stdout + got.stderr
    assert not (prebuilt / "packages.txt").exists()

    got = run_precompile(repo, prebuilt, path_value, {"STUB_GO_SILENT": "foo/bar"})
    assert got.returncode != 0, got.stdout + got.stderr
    assert not (prebuilt / "packages.txt").exists()

    got = run_precompile(repo, prebuilt, path_value, {"STUB_GO_NO_PACKAGES": "1"})
    assert got.returncode != 0, got.stdout + got.stderr
    assert "no test packages" in got.stderr, got.stderr
    assert not (prebuilt / "packages.txt").exists()


def test_precompile_go_binary_names_are_injective_and_dot_free():
    loader = importlib.machinery.SourceFileLoader("precompile_go", str(PRECOMPILE))
    spec = importlib.util.spec_from_loader("precompile_go", loader)
    module = importlib.util.module_from_spec(spec)
    loader.exec_module(module)
    packages = [".", "_root", "_", "foo__bar", "foo/bar", "foo", "root"]
    names = [module.bin_name_for_pkg(pkg) for pkg in packages]
    assert len(set(names)) == len(names), names
    for name in names:
        assert not name.startswith("."), name
        assert "/" not in name and "\\" not in name, name


def job_blocks(text):
    body = text.split("\njobs:\n", 1)[1]
    jobs, current = {}, None
    for line in body.splitlines():
        match = re.match(r"^  ([\w-]+):\s*$", line)
        if match:
            current = match.group(1)
            jobs[current] = []
        elif current is not None:
            jobs[current].append(line)
    return {name: "\n".join(lines) for name, lines in jobs.items()}


def named_step(block, name):
    """The step named NAME in a job block, so two jobs' copies can be compared."""
    lines, inside = [], False
    for line in block.splitlines():
        if re.match(r"^      - ", line):
            if inside:
                break
            inside = line.startswith("      - name: " + name)
        if inside:
            lines.append(line)
    return "\n".join(lines).strip()


def artifact_names(text):
    """Every name: value under an upload/download-artifact action, in file order."""
    lines, names = text.splitlines(), []
    for i, line in enumerate(lines):
        if "actions/upload-artifact@" not in line and "actions/download-artifact@" not in line:
            continue
        for follower in lines[i + 1:]:
            if re.match(r"^\s*- ", follower):
                break
            match = re.match(r"^\s*name: (.+)$", follower)
            if match:
                names.append(match.group(1).strip())
                break
    return names


def test_build_core_jobs_share_one_precompile_step_and_runner_os_artifacts():
    text = CI.read_text()
    jobs = job_blocks(text)
    linux, macos = jobs["build-core-linux"], jobs["build-core-macos"]
    title = "build ccmorph-core and precompiled Go test binaries"
    steps = []
    for block in (linux, macos):
        assert block.count("scripts/ci/precompile-go") == 1
        assert "python3 -" not in block
        assert "$RUNNER_TEMP/gotest" in block
        assert block.count("- name: " + title) == 1
        steps.append(named_step(block, title))
    assert steps[0] and steps[0] == steps[1], steps

    names = artifact_names(text)
    ours = [name for name in names if "ccmorph-core-" in name or "ccmorph-gotest-" in name]
    assert len(ours) == 12, ours
    for name in ours:
        assert name in (
            "ccmorph-core-${{ runner.os }}",
            "ccmorph-gotest-${{ runner.os }}",
        ), name
    legacy = re.findall(r"ccmorph-(?:core|gotest)-(?:ubuntu|macos)[\w.-]*", text)
    assert not legacy, legacy
