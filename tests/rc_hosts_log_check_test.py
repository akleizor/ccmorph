"""The post-rollout check reads the latest supervisor run, not older loops."""
import subprocess
import sys
from pathlib import Path

import pytest

from support import HANG_TIMEOUT


SCRIPT = Path(__file__).with_name("rc_hosts_log_check.py")
SID = "cse_fixture"
RESTART = "2026-12-08 01:00:00 watching /fixture/rc-hosts\n"
PREFIX = f"2026-12-08 01:01:00 /repo: {SID} "
POST = PREFIX + "had no process; handed back to its host\n"
INTERRUPTED = PREFIX + "was cut off mid-turn; handed back to its host\n"
PARK = PREFIX + "still had no process after 3 hand-backs; parked until it gets input\n"


@pytest.mark.parametrize("count", [0, 2, 3])
def test_latest_supervisor_run_meets_cap(tmp_path, count):
    earlier = RESTART.replace("12-08", "12-07") + POST * 20 + PARK
    current = (INTERRUPTED + POST * (count - 1)) if count else ""
    original = earlier + RESTART + current + PARK + POST.replace(SID, SID + "_other")
    log = tmp_path / "rc-hosts.log"
    log.write_text(original)
    result = run_check(log)
    assert result.returncode == 0, result.stderr
    assert f"Restart: 2026-12-08 01:00:00; hand-backs: {count}" in result.stdout
    assert PARK.strip() in result.stdout
    assert log.read_text() == original


@pytest.mark.parametrize("log, error", [
    (RESTART + POST * 3 + INTERRUPTED + PARK, "4 hand-backs"),
    (RESTART + POST + PARK + INTERRUPTED, "hand-back after park"),
    (RESTART + POST, "0 retry park lines"),
    (RESTART + PARK * 2, "2 retry park lines"),
    (RESTART + PARK.replace("after 3", "after 2"), "wrong park reason"),
    (POST + PARK, "no supervisor restart marker"),
])
def test_live_check_rejects_bad_run(tmp_path, log, error):
    path = tmp_path / "rc-hosts.log"
    path.write_text(log)
    result = run_check(path)
    assert result.returncode == 1
    assert error in result.stderr


def run_check(log):
    return subprocess.run([sys.executable, "-I", str(SCRIPT), str(log), SID, "--tries", "3"],
                          capture_output=True, text=True, timeout=HANG_TIMEOUT)
