#!/usr/bin/env python3
"""One damaged store, four readers, one answer (#654, #804).

The store's rules — which rows merge, which rows are skipped, which damage is
a refusal — were hand-spelled per reader, and the #642 landing let them
disagree: one store answered three month totals, or died on a day another
reader reported. This fixture carries every kind of damage the writers create
(a zero-byte row, a truncated row, a NaN-cost overlay pair, an orphan index
beside its folder, and unreadable files: the root-owned store lock one sudo'd
compaction leaves, which every reader opens, and a stray file in a day folder
that is no receipt), runs each reader on its own copy,
and requires the same priced total and the same unpriced count from all
three. It is the kind-catch for the next store-format change: a reader that
gains a private rule fails here instead of in a person's month.

A receipt that is still there but cannot be read — mode 0, or a FIFO left
under a receipt's name — is the damage no reader can price, so the second test
adds one to the same store and asks all three for the same answer: each skips
it, names it, and totals every other receipt — $9.00 and one unpriced turn,
the same as without it — never a wait on the FIFO's open. Each keeps its own
exit: the report is a reading and goes on (exit 0, the pre-#537 reading); quota
(#545) and the export (#583) still fail the run, quota carrying the total of
the rest beside its reason and the export writing nothing over the export
already there. A receipt gone between listing and read is the store's own
relocation, which all three skip.

The compactor is the fourth reader of the same fixture (#804): it reaches the
store through its own paths — a recovery read wrapped around the archive
reader — so it gains damage under the archive names, a FIFO at a closed day's
`<day>.jsonl.idx` that no windowed reader's window holds, and a closed archived
day whose folder holds a receipt as a bare JSON scalar. It must not hang, must
not lose a row, and every reader must still answer the fixture's one answer.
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

# One instant for every fixture row, so every reader's window (quota's month,
# report's seven days, the export's whole history) holds the same rows on any
# calendar day the test runs.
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
    return {**os.environ, "CCMORPH_STATE_DIR": "", "XDG_STATE_HOME": str(root),
            "XDG_CONFIG_HOME": str(root / "config"), "HOME": str(root / "home")}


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


def report(root):
    return run([str(CORE), "shim", "report", "--days", "7"], root)


def export(tmp_path, root, name="out"):
    usage = root / "ccmorph" / "usage"
    return run([str(EXPORTER), "--source", str(usage),
                "--output", str(tmp_path / name)], root)


def published(out):
    """Every record the export published under out/projects/, as read back, and
    the day files that carry them."""
    files = sorted((out / "projects").glob("*/*.jsonl"))
    rows = [json.loads(line) for f in files for line in f.read_text().splitlines()]
    return rows, files


def without(row, *fields):
    """A receipt with these members removed, as a hand edit or an older writer
    leaves it."""
    return {name: value for name, value in row.items() if name not in fields}


def compact(root):
    return run([str(CORE), "usage-compact"], root)


def add_fifo_archive_index(usage):
    """A closed day named only by a FIFO at `<day>.jsonl.idx`: the folder is
    there and empty, no `<day>.jsonl` beside it. The day is the day before
    min(quota's own month first, the report window's first): quota names its
    window from a local midnight stepped as an instant, so the bound comes
    from support.store_month_first — a UTC-calendar month is a different
    window east or west of UTC — and the report opens its window's first day
    too, so the day stands one clear day below each; the compactor still
    folds it, as it folds every closed day, and the export — which owns
    every day — answers rows={} from its empty folder without opening the
    index. Every guarded store read answers `not a regular file` for it; the
    recovery read 8b74a030 kept raw opens the name directly, which is the
    hang (#804). Returns the day's name."""
    day = min(store_month_first(NOW), (NOW - dt.timedelta(days=7)).date()) - dt.timedelta(days=1)
    (usage / day.isoformat()).mkdir()
    os.mkfifo(usage / (day.isoformat() + ".jsonl.idx"), 0o600)
    return day.isoformat()


def test_all_three_readers_agree_on_a_damaged_store(tmp_path):
    """Zero-byte and truncated rows are skipped, the NaN overlay is the one turn
    its archived twin names (unpriced, not two turns), the orphan index answers
    from its folder, and the lock no reader can open is cleared or bypassed:
    $9.00 priced and one unpriced turn everywhere."""
    roots = {name: tmp_path / name for name in ("quota", "report", "export")}
    for root in roots.values():
        usage = build_store(root)
        if os.geteuid() != 0:
            assert not os.access(usage / ".move.lock", os.R_OK)
            assert not os.access(usage / TODAY / "notes.txt", os.R_OK)

    done, entry = quota(roots["quota"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert (entry["spend"]["month_usd"], entry["spend"]["month_turns"],
            entry["spend"]["unpriced_turns"]) == (9, 3, 1), entry

    done = report(roots["report"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert "total spend $9.00" in done.stdout, done.stdout
    assert "unknown spend 1 rows" in done.stdout, done.stdout

    done = export(tmp_path, roots["export"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert "Exported 2 turns" in done.stdout, done.stdout
    assert "the gateway billed, $9.00" in done.stdout, done.stdout
    assert "1 turn unpriced" in done.stdout, done.stdout
    # Every skip this store forces is named, never swallowed: the zero-byte
    # and truncated rows are malformed receipts — counted apart from every
    # other skip — and the damaged cost names its file beside its reason.
    assert "2 receipts malformed, skipped" in done.stdout, done.stdout
    assert "zero.json: skipped, malformed receipt: not one JSON object" in done.stderr, done.stderr
    assert "trunc.json: skipped, malformed receipt: not one JSON object" in done.stderr, done.stderr
    assert "nan.json: skipped, damaged cost: cost is not a number" in done.stderr, done.stderr


@pytest.mark.parametrize("damage", ["mode-0", "fifo"])
def test_all_three_readers_agree_on_an_unreadable_receipt(tmp_path, damage):
    """The same damaged store plus one receipt this run cannot read: quota,
    report and the export each skip it, name it, and give the same total of
    every other receipt — $9.00 and one unpriced turn — as plain words, never a
    traceback, never a hang."""
    if damage == "mode-0" and os.geteuid() == 0:
        pytest.skip("root reads mode-0 receipts")
    roots = {name: tmp_path / name for name in ("quota", "report", "export")}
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

    done = report(roots["report"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert "total spend $9.00" in done.stdout, done.stdout
    assert "unknown spend 1 rows" in done.stdout, done.stdout
    assert "not readable 1 receipt(s), skipped" in done.stdout, done.stdout
    assert "unreadable.json: " in done.stderr, done.stderr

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
    its day folder's — counts once, by the day folder's copy, in quota, the
    report and the export alike. Skipping an unrelated receipt this run cannot
    read must not change which copy counts: the readable total stays $9.00 and
    one unpriced turn, the same as without it (#654). The flat name sorts
    before any day name, so a reader that counts in name order is caught."""
    if damage == "mode-0" and os.geteuid() == 0:
        pytest.skip("root reads mode-0 receipts")
    roots = {name: tmp_path / name for name in ("quota", "report", "export")}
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

    done = report(roots["report"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert "total spend $9.00" in done.stdout, done.stdout
    assert "unknown spend 1 rows" in done.stdout, done.stdout

    done = export(tmp_path, roots["export"])
    assert done.returncode == failed, done.stdout + done.stderr
    assert "the gateway billed, $9.00" in done.stdout, done.stdout
    assert "1 turn unpriced" in done.stdout, done.stdout


def test_all_four_readers_agree_on_a_fifo_archive_index(tmp_path):
    """The same damaged store plus a damage under the archive names: a FIFO at a
    closed day's `<day>.jsonl.idx`, no archive, an empty folder. The day is
    outside every reader's window, so quota, the report and the export answer
    the fixture's $9.00 and one unpriced turn exactly as without it; the
    compactor — the store reader this fixture has never run — reaches it on its
    every-closed-day walk, and must name it as damage and leave it whole rather
    than block in the recovery read while it holds the store's exclusive lock
    (#804). The compacted store still answers $9.00: the compaction lost no row.
    """
    roots = {name: tmp_path / name for name in ("quota", "report", "export", "compact")}
    for name, root in roots.items():
        usage = build_store(root)
        day = add_fifo_archive_index(usage)  # same instant for every copy: same day
        if name == "compact":
            # usage-compact is the store's exclusive writer: a lock it cannot
            # open ends its run before its walk starts (the no-lock reading
            # that lets the three readers go on is not a compaction), so the
            # compactor's copy is the one whose lock it can open. Every other
            # byte of the fixture stands.
            (usage / ".move.lock").chmod(0o600)

    done, entry = quota(roots["quota"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert (entry["spend"]["month_usd"], entry["spend"]["month_turns"],
            entry["spend"]["unpriced_turns"]) == (9, 3, 1), entry

    done = report(roots["report"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert "total spend $9.00" in done.stdout, done.stdout
    assert "unknown spend 1 rows" in done.stdout, done.stdout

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
    done = report(roots["compact"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert "total spend $9.00" in done.stdout, done.stdout  # no priced row lost to the walk...
    assert "unknown spend 1 rows" in done.stdout, done.stdout  # ...and no unpriced row either


def test_all_four_readers_agree_on_a_scalar_archived_row(tmp_path):
    """A closed archived day whose folder still holds `scalar.json` as a bare
    JSON `true` while its archive names it: the Go readers answer the pair "not
    one turn — keep both", count the archived row, and file the unreadable one
    under usage-dropped/; the export mirrored the merge by hand and called
    `.get()` on the scalar (#804). The report, the export and the compactor
    all own the closed day and answer its one archived turn — $4.00 — with no
    traceback, whether or not a compaction ran first; quota answers its own
    month, which covers the day or not by the same local-midnight step its
    reader takes (support.store_month_first), so both sides of the boundary
    are asserted rather than skipped."""
    day = (NOW - dt.timedelta(days=3)).strftime("%Y-%m-%d")
    roots = {name: tmp_path / name for name in ("quota", "report", "export", "compact")}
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

    done = report(roots["report"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert "total spend $4.00" in done.stdout, done.stdout
    assert "unknown spend 0 rows" in done.stdout, done.stdout  # the scalar is no unknown-spend row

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
    done = report(roots["compact"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert "total spend $4.00" in done.stdout, done.stdout  # the archived row survived its day
    assert "unknown spend 0 rows" in done.stdout, done.stdout  # the filed scalar stayed out of every count


def test_a_receipt_without_its_schema_counts_in_one_reader_only_issue_1214(tmp_path, monkeypatch):
    """A day folder of two good turns ($2 and $3) beside a third row of $7 whose
    `schema` member is gone — a receipt an older writer or a hand left. quota
    read the row whatever its shape and answered 3 turns and $12; the shipped
    export refused the whole store on `invalid complete receipt`, naming one
    file and exporting none of the month. Both readers now answer the row the
    same way: it is not a receipt, so neither counts it, and the export names it
    on stderr, says so in its own summary, and publishes the two turns it can."""
    monkeypatch.setenv("TZ", "UTC")
    roots = {name: tmp_path / name for name in ("quota", "export")}
    for root in roots.values():
        day = (root / "ccmorph" / "usage" / TODAY)
        day.mkdir(parents=True)
        write(day / "good1.json", receipt("good1", "t-good1", 2))
        write(day / "good2.json", receipt("good2", "t-good2", 3))
        write(day / "no_schema.json", without(receipt("no-schema", "t-no-schema", 7), "schema"))

    done, entry = quota(roots["quota"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert (entry["spend"]["month_usd"], entry["spend"]["month_turns"],
            entry["spend"]["unpriced_turns"]) == (5, 2, 0), entry

    done = export(tmp_path, roots["export"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert "Exported 2 turns" in done.stdout, done.stdout
    assert "the gateway billed, $5.00" in done.stdout, done.stdout
    assert "1 receipt malformed, skipped" in done.stdout, done.stdout
    assert "no_schema.json: skipped, malformed receipt: schema is missing" in done.stderr, done.stderr
    rows, files = published(tmp_path / "out")
    assert len(files) == 1, files
    assert sorted(row["costUSD"] for row in rows) == [2.0, 3.0], rows


def test_a_receipt_with_no_complete_flag_is_named_and_never_publishes_alone_issue_1214(tmp_path, monkeypatch):
    """The second shape of the same damage: a row with both `complete` and
    `schema` removed, and a hand-built row that carries everything but
    `complete`. Neither is a receipt; neither was counted. But the export said
    "Exported 0 turns" and exit 0 with no word about either file, so a store
    that had lost its turns looked like a store that never had any. With a good
    sibling beside them the run publishes that one turn, names both damaged
    files and their reasons, and exits 0. With the good row gone the same store
    holds nothing exportable: the run exits 1, says Nothing written, and leaves
    the export it made a moment ago exactly as it was."""
    monkeypatch.setenv("TZ", "UTC")
    roots = {name: tmp_path / name for name in ("quota", "export")}
    for root in roots.values():
        day = (root / "ccmorph" / "usage" / TODAY)
        day.mkdir(parents=True)
        write(day / "no_members.json",
              without(receipt("no-members", "t-no-members", 7), "schema", "complete"))
        write(day / "hand_built.json", {
            "schema": 1, "response_id": "hand", "turn_id": "t-hand", "profile": "ledger",
            "timestamp": STAMP, "usage": {"cost": 6},
        })
        write(day / "good.json", receipt("good", "t-good", 2))

    done, entry = quota(roots["quota"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert (entry["spend"]["month_usd"], entry["spend"]["month_turns"],
            entry["spend"]["unpriced_turns"]) == (2, 1, 0), entry

    out = tmp_path / "out"
    done = export(tmp_path, roots["export"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert "Exported 1 turn" in done.stdout, done.stdout
    assert "2 receipts malformed, skipped" in done.stdout, done.stdout
    assert "no_members.json: skipped, malformed receipt: schema is missing" in done.stderr, done.stderr
    assert ("hand_built.json: skipped, malformed receipt: complete is missing or not a flag"
            in done.stderr), done.stderr
    rows, files = published(out)
    assert len(files) == 1 and len(rows) == 1 and rows[0]["costUSD"] == 2.0, (files, rows)
    before = files[0].read_text()

    # The store's only exportable turn is gone: what is left is damage alone,
    # and a run over it may not rewrite the day file the earlier run published.
    (roots["export"] / "ccmorph" / "usage" / TODAY / "good.json").unlink()
    done = export(tmp_path, roots["export"])
    assert done.returncode == 1, done.stdout + done.stderr
    assert "Nothing written" in done.stdout, done.stdout
    assert "damage left no turn to export (2 malformed receipts)" in done.stdout, done.stdout
    assert "2 receipts malformed, skipped" in done.stdout, done.stdout
    assert "no_members.json: skipped, malformed receipt" in done.stderr, done.stderr
    assert "hand_built.json: skipped, malformed receipt" in done.stderr, done.stderr
    assert published(out) == ([json.loads(before)], files), "the prior export was replaced"


@pytest.mark.parametrize("with_good", [False, True])
def test_issue_1214_first_damaged_copy_is_not_displaced(tmp_path, monkeypatch, with_good):
    monkeypatch.setenv("TZ", "UTC")
    roots = {name: tmp_path / name for name in ("quota", "export")}
    for root in roots.values():
        usage = root / "ccmorph" / "usage"
        write(usage / TODAY / "a.json", receipt("same", "t-same", "12.50"))
        write(usage / "b.json", receipt("same", "t-same", 4))
        if with_good:
            write(usage / TODAY / "good.json", receipt("good", "t-good", 3))
            estimated = receipt("estimate", "t-estimate", "12.50")
            estimated["usage"]["estimated_cost"] = 0.5
            write(usage / TODAY / "estimate.json", estimated)

    done, entry = quota(roots["quota"])
    assert done.returncode == 0, done.stdout + done.stderr
    expect = (3.5, 3, 1) if with_good else (0, 1, 1)
    assert (entry["spend"]["month_usd"], entry["spend"]["month_turns"],
            entry["spend"]["unpriced_turns"]) == expect, entry

    out = tmp_path / "out"
    if not with_good:
        # Seed a prior snapshot from a healthy store, then try both destinations.
        healthy = tmp_path / "healthy"
        write(healthy / "ccmorph" / "usage" / TODAY / "old.json", receipt("old", "t-old", 8))
        done = export(tmp_path, healthy)
        assert done.returncode == 0, done.stdout + done.stderr
        before = {p: p.read_bytes() for p in out.rglob("*") if p.is_file()}
        assert published(out)[0][0]["costUSD"] == 8
        for target in ("fresh", "out"):
            done = export(tmp_path, roots["export"], target)
            assert done.returncode == 1, done.stdout + done.stderr
            assert done.stdout.startswith("Nothing written from "), done.stdout
            assert "damage left no turn to export (1 damaged cost)" in done.stdout, done.stdout
            assert "1 turn unpriced" in done.stdout
            assert done.stderr.count(f"{TODAY}/a.json: skipped, damaged cost: cost is not a number") == 1
        assert not (tmp_path / "fresh").exists()
        assert {p: p.read_bytes() for p in out.rglob("*") if p.is_file()} == before
    else:
        done = export(tmp_path, roots["export"])
        assert done.returncode == 0, done.stdout + done.stderr
        assert "Exported 2 turns" in done.stdout
        assert "the gateway billed, $3.00" in done.stdout
        assert "ccmorph estimated, $0.50" in done.stdout
        assert "1 turn unpriced" in done.stdout
        assert done.stderr.count(f"{TODAY}/a.json: skipped, damaged cost: cost is not a number") == 1
        rows, files = published(out)
        assert len(files) == 1 and sorted(row["costUSD"] for row in rows) == [0.5, 3.0], (files, rows)


@pytest.mark.parametrize("prefix", ['"bad":NaN,"bad":1,', '"usage":{"input_tokens":-Infinity},'])
def test_issue_1214_overwritten_nonfinite_receipt_is_named_not_counted(tmp_path, monkeypatch, prefix):
    monkeypatch.setenv("TZ", "UTC")
    roots = {name: tmp_path / name for name in ("quota", "export")}
    for root in roots.values():
        day = root / "ccmorph" / "usage" / TODAY
        write(day / "good.json", receipt("good", "t-good", 3))
        write(day / "overwritten.json", "{" + prefix + json.dumps(receipt("bad", "t-bad", 7))[1:])

    done, entry = quota(roots["quota"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert (entry["spend"]["month_usd"], entry["spend"]["month_turns"],
            entry["spend"]["unpriced_turns"]) == (3, 1, 0), entry

    done = export(tmp_path, roots["export"])
    assert done.returncode == 0, done.stdout + done.stderr
    assert "1 receipt malformed, skipped" in done.stdout, done.stdout
    assert done.stderr.count(
        f"{TODAY}/overwritten.json: skipped, malformed receipt: a value no JSON writer stores"
    ) == 1, done.stderr
    rows, files = published(tmp_path / "out")
    assert len(files) == 1 and [row["costUSD"] for row in rows] == [3.0], (files, rows)


def test_a_malformed_archived_row_beside_a_live_twin_is_named_by_the_archive(tmp_path, monkeypatch):
    """The merge keys an archived row whose name a live overlay of another
    identity has taken under the store's distinguishing suffix — a key no writer
    makes and no person can open. #1214: the export names such a row by the
    archive it came out of, the line it sits on there and the name the receipt
    was written under — never the invented key, and never the live file that
    shares its name. The live twin is a turn and exports; the archived row is
    damage, is named, and is skipped."""
    monkeypatch.setenv("TZ", "UTC")
    root = tmp_path / "store"
    usage = root / "ccmorph" / "usage"
    day = usage / TODAY
    day.mkdir(parents=True)
    write(day / "a.json", receipt("live-a", "t-live", 2))
    archive(usage, TODAY, [("a.json", without(receipt("archived-a", "t-archived", 9), "schema"))])

    done = export(tmp_path, root)
    assert done.returncode == 0, done.stdout + done.stderr
    assert "Exported 1 turn" in done.stdout, done.stdout
    assert "1 receipt malformed, skipped" in done.stdout, done.stdout
    assert (f"{TODAY}.jsonl:1:a.json: skipped, malformed receipt: schema is missing"
            in done.stderr), done.stderr
    assert f"{TODAY}/a.json: skipped" not in done.stderr, done.stderr  # the live twin is no damage
    rows, files = published(tmp_path / "out")
    assert len(files) == 1 and len(rows) == 1 and rows[0]["costUSD"] == 2.0, (files, rows)


def test_a_turn_with_no_id_counts_once_by_its_own_accounting(tmp_path, monkeypatch):
    """#536 kept a receipt with no usable response id countable; #1214 gave both
    readers the same fallback identity, so one hand-made turn the store holds
    under two names — flat and day — is one turn for quota and one record for
    the export, made one by its own accounting rather than an id it does not
    carry. The turn the fallback could not confuse (another token split) stays
    its own turn in both."""
    monkeypatch.setenv("TZ", "UTC")
    root = tmp_path / "store"
    usage = root / "ccmorph" / "usage"
    (usage / TODAY).mkdir(parents=True)
    row = without(receipt("noid", "t-noid", 2), "response_id", "turn_id")
    write(usage / "0flat.json", row)
    write(usage / TODAY / "a.json", row)
    other = without(receipt("noid", "t-other", 3), "response_id", "turn_id")
    other["usage"] = {**other["usage"], "input_tokens": 11}  # a different split, a different turn
    write(usage / TODAY / "b.json", other)

    done, entry = quota(root)
    assert done.returncode == 0, done.stdout + done.stderr
    assert (entry["spend"]["month_usd"], entry["spend"]["month_turns"],
            entry["spend"]["unpriced_turns"]) == (5, 2, 0), entry

    done = export(tmp_path, root)
    assert done.returncode == 0, done.stdout + done.stderr
    assert "Exported 2 turns" in done.stdout, done.stdout
    assert "the gateway billed, $5.00" in done.stdout, done.stdout
    rows, _ = published(tmp_path / "out")
    assert sorted(row["costUSD"] for row in rows) == [2.0, 3.0], rows
