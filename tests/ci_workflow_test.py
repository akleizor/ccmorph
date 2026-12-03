"""Every CI job ends inside merge-gate's 30 minutes, so a hung step fails and is retried (#827)."""
import re
from pathlib import Path

CI = Path(__file__).resolve().parent.parent / ".github/workflows/ci.yml"

MACOS_RUNNER = "macos-15-intel"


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


def job_macos_legs(text):
    """{job: [(leg name, runner)]} for each macOS matrix leg in a job.

    An include entry names its runner; a bare `os: [..]` list uses the leg name
    as the runner (the shape that asked for the arm64 pool)."""
    jobs, job, leg = {}, None, None
    for line in text.splitlines():
        if m := re.match(r"  ([\w-]+):\s*$", line):
            job = m.group(1)
        if m := re.match(r"\s+- os: (macos\S*)", line):
            leg = m.group(1)
        elif leg and job and (m := re.match(r"\s+runner: (\S+)", line)):
            jobs.setdefault(job, []).append((leg, m.group(1)))
            leg = None
        elif job and (m := re.search(r"\bos:\s*\[([^\]]*)\]", line)):
            jobs.setdefault(job, []).extend(
                (value, value) for value in (v.strip() for v in m.group(1).split(","))
                if value.startswith("macos"))
    return {name: legs for name, legs in jobs.items() if legs}


def test_the_macos_test_leg_keeps_its_name_and_names_the_x64_image_acquired():
    """GitHub cancels a queued macOS arm64 job that acquires no runner ("The job was not acquired
    by Runner of type hosted"), and no step runs, so main carries no verdict. The test leg keeps
    the name its check is reported under and asks for the x64 image that is acquired; the install
    check keeps the arm64 image that acquired a runner, so the clean Apple Silicon install stays."""
    text = CI.read_text()
    legs = job_macos_legs(text)
    assert legs.get("test") == [("macos-latest", MACOS_RUNNER)], (
        f"the test job's macOS legs are {legs.get('test')}: it must keep the `test (macos-latest)` "
        f"name and ask for {MACOS_RUNNER}, the x64 image GitHub acquires")
    assert legs.get("install-check") == [("macos-latest", "macos-latest")], (
        f"the install-check macOS legs are {legs.get('install-check')}: it keeps the arm64 image "
        f"that acquired a runner, so the clean-machine Apple Silicon install is not dropped")
    routed = [line.strip() for line in text.splitlines() if re.match(r"\s*runs-on:\s*macos", line)]
    assert not routed, f"a job asks for a macOS runner directly ({routed}); name the leg's runner in an include entry"
