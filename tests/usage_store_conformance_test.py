#!/usr/bin/env python3
"""Quota, export and compaction agree on damaged usage stores (#654, #804).

Quota and export name unreadable receipts without hanging or losing the
readable total. Quota carries the total alongside its error; export leaves
its previous output untouched. Compaction must diagnose damage under the
archive names without hanging or losing a row.
"""
import datetime as dt
import hashlib
import json
import os
import pathlib
import re
import subprocess
import sys

import pytest

from support import CORE, HANG_TIMEOUT, needs_shim, store_month_first

pytestmark = needs_shim

EXPORTER = pathlib.Path(__file__).resolve().parent.parent / "share/usage-export"

# One instant for every fixture row, shared by quota and export.
NOW = dt.datetime.now(dt.timezone.utc).replace(microsecond=0)
STAMP = NOW.strftime("%Y-%m-%dT%H:%M:%SZ")
TODAY = NOW.strftime("%Y-%m-%d")
TOMORROW = (NOW + dt.timedelta(days=1)).strftime("%Y-%m-%d")


def receipt(response_id, turn, cost, stamp=STAMP):
    """One row every reader counts. `cost` is written as given, so a float NaN
    becomes the bare token the Go readers normalize and the exporter parses."""
    return {
        "schema": 1, "response_id": response_id, "turn_id": turn,
        "response_model": "claude-opus-5-5", "profile": "ledger",
        "timestamp": stamp, "complete": True,
        "usage": {"input_tokens": 10, "output_tokens": 5, "cost": cost},
    }


def write(path, data):
    path.parent.mkdir(parents=True, exist_ok=True)
    if isinstance(data, dict):
        data = json.dumps(data)
    path.write_text(data if isinstance(data, str) else data.decode())


def archive(root, day, rows):
    """Publish day's archive exactly as shim.writeUsageArchiveWithPrevious does:
    one JSON line per row, names sorted, and the hash that binds the index."""
    rows = sorted(rows, key=lambda row: row[0])
    data = "".join(json.dumps(row, allow_nan=True) + "\n" for _, row in rows)
    write(root / (day + ".jsonl"), data)
    write(root / (day + ".jsonl.idx"), json.dumps({
        "v": 1,
        "sha256": hashlib.sha256(data.encode()).hexdigest(),
        # An older stamp than any live overlay, so the overlay is the newer row.
        "files": [{"name": name, "mtime_ns": 1} for name, _ in rows],
    }))


def build_store(root):
    """The fixture store under root/ccmorph/usage, one copy per reader (quota's
    maintenance may rewrite the store it reads). Returns the usage directory."""
    usage = root / "ccmorph" / "usage"
    day = usage / TODAY
    day.mkdir(parents=True)
    write(day / "good1.json", receipt("good1", "t-good1", 5))
    write(day / "zero.json", "")
    write(day / "trunc.json", '{"response_id":"truncated"')
    write(day / "nan.json", receipt("nan", "t-nan", float("nan")))
    archive(usage, TODAY, [
        ("good2.json", receipt("good2", "t-good2", 4)),
        ("nan.json", receipt("nan", "t-nan", 1)),
    ])
    # An index over no content beside its folder: the first publication died
    # between the two writes. The folder holds the day whole, so every reader
    # answers from it. A future day so no windowed reader stops on its absence
    # of rows; the export, which owns every day, still walks it.
    future = usage / TOMORROW
    future.mkdir(parents=True)
    write(usage / (TOMORROW + ".jsonl.idx"), json.dumps({
        "v": 1, "sha256": hashlib.sha256(b"").hexdigest(), "files": []}))
    # A store lock this run cannot open: the root-owned .move.lock one sudo'd
    # compaction leaves. Every reader opens it, so each must clear or bypass
    # it and still answer the same total (#654). Root reads mode 0, so there
    # the file is merely present.
    lock = usage / ".move.lock"
    lock.write_text("")
    lock.chmod(0)
    # An unreadable file in a day folder that is no receipt (a root-owned note
    # or editor leftover): no reader counts it, so none may trip on it.
    stray = day / "notes.txt"
    stray.write_text("not a receipt")
    stray.chmod(0)
    return usage


def env_for(root):
    return {**os.environ, "XDG_STATE_HOME": str(root),
            "HOME": str(root / "home")}


def run(cmd, root, stdin=None):
    done = subprocess.run(cmd, input=stdin, env=env_for(root),
                          capture_output=True, text=True, timeout=HANG_TIMEOUT)
    output = done.stdout + done.stderr
    assert "Traceback" not in output, output
    assert "panic:" not in output, output
    return done


def quota(root):
    done = run([str(CORE), "quota", "--json"], root, stdin="ledger\tgateway\t\t\n")
    payload = json.loads(done.stdout or "{}")
    entry = next(e for e in payload["profiles"] if e["profile"] == "ledger")
    return done, entry


def export(tmp_path, root):
    usage = root / "ccmorph" / "usage"
    return run([str(EXPORTER), "--source", str(usage),
                "--output", str(tmp_path / "out")], root)


def compact(root):
    return run([str(CORE), "usage-compact"], root)


def add_fifo_archive_index(usage):
    """A closed day named only by a FIFO at `<day>.jsonl.idx`: the folder is
    there and empty, with no archive beside it. The day is closed and outside
    quota's local-month window. Export reads the empty folder without opening
    its index; compaction must refuse the FIFO without waiting (#804)."""
    day = min(store_month_first(NOW) - dt.timedelta(days=1), NOW.date() - dt.timedelta(days=2))
    (usage / day.isoformat()).mkdir()
    os.mkfifo(usage / (day.isoformat() + ".jsonl.idx"), 0o600)
    return day.isoformat()


def test_quota_and_export_agree_on_a_damaged_store(tmp_path):
    """Zero-byte and truncated rows are skipped, the NaN overlay is the one turn
    its archived twin names (unpriced, not two turns), the orphan index answers
    from its folder, and the lock no reader can open is cleared or bypassed:
    $9.00 priced and one unpriced turn everywhere."""
    roots = {name: tmp_path / name for name in ("quota", "export")}
    for root in roots.values():
        usage = build_store(root)
        if os.geteuid() != 0:
            assert not os.access(usage / ".move.lock", os.R_OK)
            assert not os.access(usage / TODAY / "notes.txt", os.R_OK)

    done, entry = quota(roots["quota"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert (entry["spend"]["month_usd"], entry["spend"]["month_turns"],
            entry["spend"]["unpriced_turns"]) == (9, 3, 1), entry

    done = export(tmp_path, roots["export"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert "Exported 2 turns" in done.stdout, done.stdout
    assert "the gateway billed, $9.00" in done.stdout, done.stdout
    assert "1 turn unpriced" in done.stdout, done.stdout


@pytest.mark.parametrize("damage", ["mode-0", "fifo"])
def test_quota_and_export_agree_on_an_unreadable_receipt(tmp_path, damage):
    """The same damaged store plus one receipt this run cannot read: quota and
    the export each skip it, name it, and give the same total of
    every other receipt — $9.00 and one unpriced turn — as plain words, never a
    traceback, never a hang."""
    if damage == "mode-0" and os.geteuid() == 0:
        pytest.skip("root reads mode-0 receipts")
    roots = {name: tmp_path / name for name in ("quota", "export")}
    for root in roots.values():
        usage = build_store(root)
        unreadable = usage / TODAY / "unreadable.json"
        if damage == "fifo":
            os.mkfifo(unreadable, 0o600)
        else:
            write(unreadable, receipt("unreadable", "t-unreadable", 7))
            unreadable.chmod(0)

    done, entry = quota(roots["quota"])
    assert done.returncode == 1, done.stdout + done.stderr
    assert (entry["spend"]["month_usd"], entry["spend"]["month_turns"],
            entry["spend"]["unpriced_turns"], entry["spend"]["unreadable_receipts"]) == (9, 3, 1, 1), entry
    assert re.search("not readable", entry["error"]) and "unreadable.json" in entry["error"], entry

    done = export(tmp_path, roots["export"])
    assert done.returncode == 1, done.stdout + done.stderr
    assert "the gateway billed, $9.00" in done.stdout, done.stdout
    assert "1 turn unpriced" in done.stdout, done.stdout
    assert "Nothing written" in done.stdout, done.stdout
    assert "unreadable.json: " in done.stderr, done.stderr
    assert "[Errno" not in done.stderr, done.stderr


@pytest.mark.parametrize("damage", ["none", "mode-0"])
def test_a_response_under_two_names_counts_by_its_day_copy_in_every_reader(tmp_path, damage):
    """A response the store holds under two names — a flat copy a move left and
    its day folder's — counts once, by the day folder's copy, in quota and
    the export alike. Skipping an unrelated receipt this run cannot
    read must not change which copy counts: the readable total stays $9.00 and
    one unpriced turn, the same as without it (#654). The flat name sorts
    before any day name, so a reader that counts in name order is caught."""
    if damage == "mode-0" and os.geteuid() == 0:
        pytest.skip("root reads mode-0 receipts")
    roots = {name: tmp_path / name for name in ("quota", "export")}
    for root in roots.values():
        usage = build_store(root)
        # The same response and turn as the day folder's good1.json ($5), at $1.
        write(usage / "0flat.json", receipt("good1", "t-good1", 1))
        if damage == "mode-0":
            unreadable = usage / TODAY / "unreadable.json"
            write(unreadable, receipt("unreadable", "t-unreadable", 7))
            unreadable.chmod(0)
    failed = 1 if damage == "mode-0" else 0

    done, entry = quota(roots["quota"])
    assert done.returncode == failed, done.stdout + done.stderr
    assert (entry["spend"]["month_usd"], entry["spend"]["month_turns"],
            entry["spend"]["unpriced_turns"]) == (9, 3, 1), entry

    done = export(tmp_path, roots["export"])
    assert done.returncode == failed, done.stdout + done.stderr
    assert "the gateway billed, $9.00" in done.stdout, done.stdout
    assert "1 turn unpriced" in done.stdout, done.stdout


def test_fifo_archive_index_does_not_lose_usage(tmp_path):
    """The same damaged store plus a damage under the archive names: a FIFO at a
    closed day's `<day>.jsonl.idx`, no archive, an empty folder. The day is
    outside quota's window; quota and export answer
    the fixture's $9.00 and one unpriced turn exactly as without it; the
    compactor — the store reader this fixture has never run — reaches it on its
    every-closed-day walk, and must name it as damage and leave it whole rather
    than block in the recovery read while it holds the store's exclusive lock
    (#804). The compacted store still answers $9.00: the compaction lost no row.
    """
    roots = {name: tmp_path / name for name in ("quota", "export", "compact")}
    for name, root in roots.items():
        usage = build_store(root)
        day = add_fifo_archive_index(usage)  # same instant for every copy: same day
        if name == "compact":
            # usage-compact is the store's exclusive writer: a lock it cannot
            # open ends its run before its walk starts (the no-lock reading
            # that lets quota and export go on is not a compaction), so the
            # compactor's copy is the one whose lock it can open. Every other
            # byte of the fixture stands.
            (usage / ".move.lock").chmod(0o600)

    done, entry = quota(roots["quota"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert (entry["spend"]["month_usd"], entry["spend"]["month_turns"],
            entry["spend"]["unpriced_turns"]) == (9, 3, 1), entry

    done = export(tmp_path, roots["export"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert "the gateway billed, $9.00" in done.stdout, done.stdout
    assert "1 turn unpriced" in done.stdout, done.stdout

    usage = roots["compact"] / "ccmorph" / "usage"
    done = compact(roots["compact"])
    assert done.returncode == 1, (done.stdout, done.stderr)
    assert f"day {day}" in done.stderr, done.stderr  # the damage is named as every other day's is
    assert "not a regular file" in done.stderr, done.stderr
    assert "compacted 0 usage day(s)" in done.stdout, done.stdout
    assert (usage / str(day)).is_dir() and (usage / f"{day}.jsonl.idx").exists(), "the day was not left whole"
    assert not (usage / f"{day}.jsonl").exists(), "a damaged day was published over"
    done = export(tmp_path, roots["compact"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert "the gateway billed, $9.00" in done.stdout, done.stdout
    assert "1 turn unpriced" in done.stdout, done.stdout


def test_scalar_overlay_does_not_hide_the_archived_receipt(tmp_path):
    """A closed archived day whose folder still holds `scalar.json` as a bare
    JSON `true` while its archive names it: the Go readers answer the pair "not
    one turn — keep both", count the archived row, and file the unreadable one
    under usage-dropped/; the export mirrored the merge by hand and called
    `.get()` on the scalar (#804). Export shows the one archived turn ($4.00)
    before and after compaction; quota answers its own
    month, which covers the day or not by the same local-midnight step its
    reader takes (support.store_month_first), so both sides of the boundary
    are asserted rather than skipped."""
    day = (NOW - dt.timedelta(days=3)).strftime("%Y-%m-%d")
    roots = {name: tmp_path / name for name in ("quota", "export", "compact")}
    for root in roots.values():
        usage = root / "ccmorph" / "usage"
        folder = usage / day
        folder.mkdir(parents=True)
        write(folder / "scalar.json", "true")
        archive(usage, day, [("scalar.json", receipt("good2", "t-good2", 4))])

    done, entry = quota(roots["quota"])
    assert done.returncode == 0, done.stdout + done.stderr
    # The day is in quota's window iff the reader's month — stepped from a
    # local midnight as an instant, not the UTC calendar — starts at or
    # before it: near a month boundary under an offset zone the same fixture
    # legitimately answers $0.00, not $4.00 (#804).
    in_month = store_month_first(NOW) <= (NOW - dt.timedelta(days=3)).date() <= NOW.date()
    assert (entry["spend"]["month_usd"], entry["spend"]["month_turns"],
            entry["spend"]["unpriced_turns"]) == ((4, 1, 0) if in_month else (0, 0, 0)), (entry, in_month)

    done = export(tmp_path, roots["export"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert "the gateway billed, $4.00" in done.stdout, done.stdout
    assert "0 turns unpriced" in done.stdout, done.stdout

    usage = roots["compact"] / "ccmorph" / "usage"
    done = compact(roots["compact"])
    assert done.returncode == 0, (done.stdout, done.stderr)
    assert "compacted 1 usage day(s)" in done.stdout, done.stdout
    kept = list((roots["compact"] / "ccmorph" / "usage-dropped" / day).glob("*-scalar.json"))
    assert kept and kept[0].read_text().strip() == "true", "the unreadable row's bytes were not kept"
    done = export(tmp_path, roots["compact"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert "the gateway billed, $4.00" in done.stdout, done.stdout
    assert "0 turns unpriced" in done.stdout, done.stdout
