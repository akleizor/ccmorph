"""The settings log check measures a snapshot window, rotation, and Hive turns."""
import gzip
import json
import subprocess
import sys
from pathlib import Path

import pytest

from support import HANG_TIMEOUT

SCRIPT = Path(__file__).resolve().parents[1] / "scripts/check-harness-doctor-settings.py"
BASE = 1_800_000_000
WINDOW = 24 * 3600
BAD = "ccmorph router refused the route: unsupported worker argument --settings\n"
OLD_BAD = "ccmorph router refused the route: unsupported worker argument --model\n"
CLEAN = "harness-doctor: clean\n"


def run(*args):
    return subprocess.run([sys.executable, str(SCRIPT), *map(str, args)],
                          capture_output=True, text=True, timeout=HANG_TIMEOUT)


def paths(tmp_path):
    return tmp_path / "harness-doctor.log", tmp_path / "baseline.json"


def snapshot(tmp_path, now=BASE):
    log, state = paths(tmp_path)
    result = run("snapshot", "--log", log, "--state", state, "--now", now)
    assert result.returncode == 0, result.stderr
    return log, state


def write_turns(tmp_path, stamps):
    ledger = tmp_path / "runs.jsonl"
    rows = [{"event": "started", "task": f"ccmorph-{i}", "ts": stamp}
            for i, stamp in enumerate(stamps)]
    ledger.write_text("".join(json.dumps(row) + "\n" for row in rows))
    return ledger


def verify(tmp_path, now, turns=None, window=24):
    log, state = paths(tmp_path)
    ledger = turns or write_turns(tmp_path, [BASE + 60])
    return run("verify", "--log", log, "--state", state, "--turns-ledger", ledger,
               "--now", now, "--window-hours", window)


def replace_removed_baseline(log, content):
    pinned = log.with_name("pinned-baseline")
    log.rename(pinned)
    log.write_text(content)
    pinned.unlink()


def test_verify_passes_after_window_and_ignores_prebaseline_marker(tmp_path):
    log, _ = paths(tmp_path)
    log.write_text(OLD_BAD + CLEAN)
    snapshot(tmp_path)
    with log.open("a") as f:
        f.write(CLEAN)
    result = verify(tmp_path, BASE + WINDOW + 1)
    assert result.returncode == 0, result.stderr
    assert "0 new unsupported worker argument lines" in result.stdout
    assert "1 Hive turn(s)" in result.stdout


def test_verify_refuses_before_window_elapses(tmp_path):
    log, _ = paths(tmp_path)
    log.write_text(CLEAN)
    snapshot(tmp_path)
    result = verify(tmp_path, BASE + WINDOW - 1)
    assert result.returncode == 1
    assert "window not elapsed" in result.stderr


@pytest.mark.parametrize("where", ["active", "rotated", "new"])


def test_new_marker_fails_across_rotation(tmp_path, where):
    log, _ = paths(tmp_path)
    log.write_text(OLD_BAD + CLEAN)
    snapshot(tmp_path)
    if where == "active":
        with log.open("a") as f:
            f.write(BAD)
    else:
        if where == "rotated":
            with log.open("a") as f:
                f.write(BAD)
            log.rename(tmp_path / "harness-doctor.log.1")
            log.write_text(CLEAN)
        else:
            log.rename(tmp_path / "harness-doctor.log.1")
            log.write_text(BAD)
    result = verify(tmp_path, BASE + WINDOW + 1)
    assert result.returncode == 1
    assert "new unsupported worker argument lines after baseline: 1" in result.stderr


def test_clean_rotation_still_passes(tmp_path):
    log, _ = paths(tmp_path)
    log.write_text(OLD_BAD + CLEAN)
    snapshot(tmp_path)
    log.rename(tmp_path / "harness-doctor.log.1")
    log.write_text(CLEAN)
    result = verify(tmp_path, BASE + WINDOW + 1)
    assert result.returncode == 0, result.stderr


@pytest.mark.parametrize("bad_after", [False, True])


def test_gzip_rotation_follows_baseline_prefix(tmp_path, bad_after):
    log, _ = paths(tmp_path)
    log.write_text(OLD_BAD + CLEAN)
    snapshot(tmp_path)
    content = log.read_bytes() + (BAD if bad_after else CLEAN).encode()
    with gzip.open(tmp_path / "harness-doctor.log.1.gz", "wb") as f:
        f.write(content)
    replace_removed_baseline(log, CLEAN)
    result = verify(tmp_path, BASE + WINDOW + 1)
    if bad_after:
        assert result.returncode == 1
        assert "new unsupported worker argument lines after baseline: 1" in result.stderr
    else:
        assert result.returncode == 0, result.stderr


def test_missing_or_truncated_baseline_fails_closed(tmp_path):
    log, _ = paths(tmp_path)
    log.write_text(OLD_BAD + CLEAN)
    snapshot(tmp_path)
    replace_removed_baseline(log, CLEAN)
    result = verify(tmp_path, BASE + WINDOW + 1)
    assert result.returncode == 1
    assert "active baseline log cannot be accounted for" in result.stderr


def test_truncated_active_baseline_fails_closed(tmp_path):
    log, _ = paths(tmp_path)
    log.write_text(OLD_BAD + CLEAN)
    snapshot(tmp_path)
    log.write_text("short\n")
    result = verify(tmp_path, BASE + WINDOW + 1)
    assert result.returncode == 1
    assert "changed or truncated" in result.stderr


@pytest.mark.parametrize("turns", [
    [],
    [{"event": "ended", "task": "ccmorph-1", "ts": BASE + 60}],
    [{"event": "started", "task": "ccmorph-1", "ts": BASE + WINDOW + 60}],
    [{"event": "started", "task": "", "ts": BASE + 60}],
])


def test_window_requires_a_hive_turn_start(tmp_path, turns):
    log, _ = paths(tmp_path)
    log.write_text(CLEAN)
    snapshot(tmp_path)
    ledger = tmp_path / "runs.jsonl"
    ledger.write_text("".join(json.dumps(row) + "\n" for row in turns))
    result = verify(tmp_path, BASE + WINDOW + 1, turns=ledger)
    assert result.returncode == 1
    assert "no Hive turns started" in result.stderr


def test_snapshot_refuses_to_replace_baseline_without_force(tmp_path):
    log, state = paths(tmp_path)
    log.write_text(CLEAN)
    snapshot(tmp_path)
    result = run("snapshot", "--log", log, "--state", state, "--now", BASE + 1)
    assert result.returncode == 1
    assert "baseline already exists" in result.stderr
    result = run("snapshot", "--log", log, "--state", state, "--now", BASE + 1, "--force")
    assert result.returncode == 0, result.stderr


def test_zero_byte_baseline_cannot_be_rotated_away(tmp_path):
    log, _ = paths(tmp_path)
    log.write_text("")
    snapshot(tmp_path)
    with log.open("a") as f:
        f.write(BAD)
    log.rename(tmp_path / "harness-doctor.log.1")
    log.write_text(CLEAN)
    (tmp_path / "harness-doctor.log.1").unlink()
    result = verify(tmp_path, BASE + WINDOW + 1)
    assert result.returncode == 1
    assert "active baseline log cannot be accounted for" in result.stderr


def test_zero_byte_baseline_with_surviving_inode_fails_closed(tmp_path):
    log, _ = paths(tmp_path)
    log.write_text("")
    snapshot(tmp_path)
    with log.open("a") as f:
        f.write(CLEAN)
    log.rename(tmp_path / "harness-doctor.log.1")
    log.write_text(CLEAN)
    result = verify(tmp_path, BASE + WINDOW + 1)
    assert result.returncode == 1
    assert "active baseline log is empty" in result.stderr


def test_zero_byte_baseline_copytruncate_rotation_fails_closed(tmp_path):
    log, _ = paths(tmp_path)
    log.write_text("")
    snapshot(tmp_path)
    inode = log.stat().st_ino
    with log.open("a") as f:
        f.write(BAD)
    (tmp_path / "harness-doctor.log.1").write_bytes(log.read_bytes())
    log.write_text(CLEAN)
    assert log.stat().st_ino == inode
    (tmp_path / "harness-doctor.log.1").unlink()
    result = verify(tmp_path, BASE + WINDOW + 1)
    assert result.returncode == 1
    assert "active baseline log is empty" in result.stderr


def test_zero_byte_baseline_gzip_rotation_fails_closed(tmp_path):
    log, _ = paths(tmp_path)
    log.write_text("")
    snapshot(tmp_path)
    with gzip.open(tmp_path / "harness-doctor.log.1.gz", "wb") as f:
        f.write(CLEAN.encode())
    replace_removed_baseline(log, CLEAN)
    result = verify(tmp_path, BASE + WINDOW + 1)
    assert result.returncode == 1
    assert "active baseline log cannot be accounted for" in result.stderr


@pytest.mark.parametrize("compressed", [False, True])


def test_missing_rotation_slot_fails_even_when_baseline_survives(tmp_path, compressed):
    log, _ = paths(tmp_path)
    log.write_text(OLD_BAD + CLEAN)
    snapshot(tmp_path)
    if compressed:
        with gzip.open(tmp_path / "harness-doctor.log.2.gz", "wb") as f:
            f.write((OLD_BAD + CLEAN).encode())
        log.unlink()
    else:
        log.rename(tmp_path / "harness-doctor.log.2")
    log.write_text(BAD)
    log.rename(tmp_path / "harness-doctor.log.1")
    (tmp_path / "harness-doctor.log.1").unlink()
    log.write_text(CLEAN)
    result = verify(tmp_path, BASE + WINDOW + 1)
    assert result.returncode == 1
    assert "rotation sequence has missing log files: 1" in result.stderr


def test_zero_byte_baseline_still_detects_new_marker_in_place(tmp_path):
    log, _ = paths(tmp_path)
    log.write_text("")
    snapshot(tmp_path)
    with log.open("a") as f:
        f.write(BAD)
    result = verify(tmp_path, BASE + WINDOW + 1)
    assert result.returncode == 1
    assert "new unsupported worker argument lines after baseline: 1" in result.stderr


def test_changed_active_baseline_fails_closed(tmp_path):
    log, _ = paths(tmp_path)
    log.write_text(OLD_BAD + CLEAN)
    snapshot(tmp_path)
    original = OLD_BAD + CLEAN
    log.write_text("x" * (len(original) - 1) + "\n")
    result = verify(tmp_path, BASE + WINDOW + 1)
    assert result.returncode == 1
    assert "changed or truncated" in result.stderr
