#!/usr/bin/env python3
"""Measure post-landing router settings failures over a window of Hive turns.

harness-doctor.log has no timestamps, so verify cannot reconstruct the
landing boundary from the log alone. snapshot records the bytes and inode
present when the fix landed; verify later requires the active baseline file to
be found again by inode or non-empty compressed prefix, refuses to verify an
empty baseline because a rotation that preserves its inode looks like a clean
empty file, refuses to pass when a numeric rotation slot is missing or the
active baseline cannot be accounted for, requires at least one Hive turn start
in the window from the runtime ledger, and fails if any new line contains the
router refusal marker.
"""
import argparse
import gzip
import hashlib
import json
import os
import sys
import tempfile
import time
from pathlib import Path

MARKER = b"unsupported worker argument"
DEFAULT_LOG = Path.home() / "Library/Logs/svc/harness-doctor.log"
DEFAULT_TURNS = Path.home() / ".agents/runtime/state/runs.jsonl"
STATE_VERSION = 2


class CheckFailed(Exception):
    pass


def state_path_for(log_path):
    return log_path.with_name(log_path.name + ".settings-baseline.json")


def log_candidates(log_path, state_path):
    if not log_path.parent.is_dir():
        return []
    state_real = state_path.resolve()
    found = []
    for path in sorted(log_path.parent.glob(log_path.name + "*")):
        if not path.is_file():
            continue
        try:
            if path.resolve() == state_real:
                continue
        except OSError:
            continue
        found.append(path)
    return found


def rotation_index(path, log_path):
    """Return the numeric rotation slot for harness-doctor.log.N[.gz]."""
    name, prefix = path.name, log_path.name
    if name == prefix or not name.startswith(prefix + "."):
        return None
    suffix = name[len(prefix) + 1:]
    if suffix.endswith(".gz"):
        suffix = suffix[:-3]
    if not suffix.isdigit() or int(suffix) < 1:
        return None
    return int(suffix)


def check_rotation_sequence(log_path, candidates):
    """Fail closed when a numeric rotation slot is missing."""
    indices = [idx for path in candidates if (idx := rotation_index(path, log_path)) is not None]
    if not indices:
        return
    missing = [idx for idx in range(1, max(indices) + 1) if idx not in indices]
    if missing:
        raise CheckFailed("rotation sequence has missing log files: "
                          + ", ".join(str(idx) for idx in missing))


def open_maybe_gzip(path):
    raw = path.open("rb")
    magic = raw.read(2)
    raw.seek(0)
    if magic == b"\x1f\x8b":
        return raw, gzip.GzipFile(fileobj=raw, mode="rb"), True
    return raw, raw, False


def inspect_log(path, sizes):
    """Return logical length, prefix sha256 by requested sizes, and gzip flag."""
    targets = sorted(set(sizes))
    results = {0: hashlib.sha256(b"").hexdigest()}
    raw, stream, compressed = open_maybe_gzip(path)
    try:
        digest = hashlib.sha256()
        total = 0
        index = 0
        while True:
            chunk = stream.read(1 << 20)
            if not chunk:
                break
            offset = 0
            while index < len(targets) and targets[index] <= total + len(chunk):
                size = targets[index]
                if size == 0:
                    index += 1
                    continue
                take = size - (total + offset)
                digest.update(chunk[offset:offset + take])
                offset += take
                results[size] = digest.hexdigest()
                index += 1
            digest.update(chunk[offset:])
            total += len(chunk)
    finally:
        if stream is not raw:
            stream.close()
        raw.close()
    return total, results, compressed


def hash_log(path):
    raw, stream, _ = open_maybe_gzip(path)
    digest = hashlib.sha256()
    total = 0
    try:
        while True:
            chunk = stream.read(1 << 20)
            if not chunk:
                break
            digest.update(chunk)
            total += len(chunk)
    finally:
        if stream is not raw:
            stream.close()
        raw.close()
    return total, digest.hexdigest()


def count_marker_lines(path, offset):
    raw, stream, _ = open_maybe_gzip(path)
    remaining = offset
    pending = b""
    count = 0
    try:
        while remaining:
            chunk = stream.read(min(1 << 20, remaining))
            if not chunk:
                raise CheckFailed(f"log {path} is shorter than its baseline")
            remaining -= len(chunk)
        while True:
            chunk = stream.read(1 << 20)
            if not chunk:
                break
            lines = (pending + chunk).split(b"\n")
            pending = lines.pop()
            for line in lines:
                if MARKER in line:
                    count += 1
        if MARKER in pending:
            count += 1
    finally:
        if stream is not raw:
            stream.close()
        raw.close()
    return count


def write_state(path, state):
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp = tempfile.mkstemp(prefix=path.name + ".", dir=path.parent)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            json.dump(state, f, indent=2, sort_keys=True)
            f.write("\n")
        os.replace(tmp, path)
    except BaseException:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


def snapshot(args):
    log_path = Path(args.log).expanduser()
    state_path = Path(args.state).expanduser() if args.state else state_path_for(log_path)
    if not log_path.is_file():
        raise CheckFailed(f"log not found: {log_path}")
    if state_path.exists() and not args.force:
        raise CheckFailed(f"baseline already exists: {state_path} (use --force to replace it)")
    now = time.time() if args.now is None else args.now
    active_real = log_path.resolve()
    files = []
    for path in log_candidates(log_path, state_path):
        st = path.stat()
        size, digest = hash_log(path)
        files.append({
            "name": path.name,
            "dev": st.st_dev,
            "ino": st.st_ino,
            "size": size,
            "sha256": digest,
            "active": path.resolve() == active_real,
        })
    if not any(record["active"] for record in files):
        raise CheckFailed(f"active log not found among candidates: {log_path}")
    write_state(state_path, {
        "version": STATE_VERSION,
        "recorded_at": now,
        "log_path": str(active_real),
        "files": files,
    })
    print(f"baseline recorded at {now}: {len(files)} log file(s), {state_path}")
    return 0


def count_hive_turns(ledger_path, start, end):
    if not ledger_path.is_file():
        raise CheckFailed(f"Hive turn ledger not found: {ledger_path}")
    turns = 0
    with ledger_path.open(encoding="utf-8", errors="replace") as f:
        for line in f:
            line = line.strip()
            if not line:
                continue
            try:
                row = json.loads(line)
            except json.JSONDecodeError:
                continue
            if not isinstance(row, dict) or row.get("event") != "started":
                continue
            stamp = row.get("ts")
            task = row.get("task")
            if isinstance(stamp, bool) or not isinstance(stamp, (int, float)):
                continue
            if start <= stamp <= end and isinstance(task, str) and task.strip():
                turns += 1
    return turns


def verify(args):
    log_path = Path(args.log).expanduser()
    state_path = Path(args.state).expanduser() if args.state else state_path_for(log_path)
    turns_path = Path(args.turns_ledger).expanduser()
    if not state_path.is_file():
        raise CheckFailed(f"baseline not found: {state_path} (run snapshot when the fix lands)")
    try:
        state = json.loads(state_path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        raise CheckFailed(f"unreadable baseline {state_path}: {exc}") from exc
    if state.get("version") != STATE_VERSION:
        raise CheckFailed(f"unsupported baseline version in {state_path}")
    if str(log_path.resolve()) != state.get("log_path"):
        raise CheckFailed(f"log path {log_path} does not match baseline {state.get('log_path')}")
    recorded_at = state.get("recorded_at")
    baseline = state.get("files")
    if isinstance(recorded_at, bool) or not isinstance(recorded_at, (int, float)):
        raise CheckFailed("baseline has no recorded_at")
    if not isinstance(baseline, list) or not baseline:
        raise CheckFailed("baseline has no log files")
    now = time.time() if args.now is None else args.now
    window_seconds = args.window_hours * 3600
    elapsed = now - recorded_at
    if elapsed < window_seconds:
        raise CheckFailed(f"window not elapsed: {elapsed:.0f}s of {window_seconds:.0f}s")
    candidates = log_candidates(log_path, state_path)
    if not candidates:
        raise CheckFailed("no harness-doctor log files found to verify")
    sizes = [record.get("size") for record in baseline]
    if any(isinstance(size, bool) or not isinstance(size, int) or size < 0 for size in sizes):
        raise CheckFailed("baseline has an invalid file size")
    inode_baseline = {}
    for record in baseline:
        key = (record.get("dev"), record.get("ino"))
        inode_baseline.setdefault(key, []).append(record)
    active_records = [record for record in baseline if record.get("active")]
    if len(active_records) != 1:
        raise CheckFailed("baseline must name exactly one active log file")
    active = active_records[0]
    active_real = log_path.resolve()
    active_empty = active.get("size") == 0
    check_rotation_sequence(log_path, candidates)
    active_matched = False
    new_lines = 0
    for path in candidates:
        st = path.stat()
        total, digests, compressed = inspect_log(path, sizes)
        offset = 0
        inode_matches = inode_baseline.get((st.st_dev, st.st_ino), [])
        if inode_matches:
            matched = min(inode_matches, key=lambda record: record["size"])
            if total < matched["size"] or digests.get(matched["size"]) != matched.get("sha256"):
                raise CheckFailed(f"baseline file changed or truncated: {path}")
            offset = matched["size"]
            if matched is active:
                active_matched = True
        elif compressed and path.resolve() != active_real:
            matching = [
                record for record in baseline
                if record["size"] > 0 and record["size"] <= total
                and digests.get(record["size"]) == record.get("sha256")
            ]
            if matching:
                matched = max(matching, key=lambda record: record["size"])
                offset = matched["size"]
                if matched is active:
                    active_matched = True
        new_lines += count_marker_lines(path, offset)
    if not active_matched:
        raise CheckFailed("active baseline log cannot be accounted for after rotation")
    if new_lines:
        raise CheckFailed(f"new unsupported worker argument lines after baseline: {new_lines}")
    if active_empty:
        raise CheckFailed("active baseline log is empty; a rotation that preserves its inode cannot be verified")
    turns = count_hive_turns(turns_path, recorded_at, recorded_at + window_seconds)
    if turns == 0:
        raise CheckFailed("no Hive turns started in the measured window")
    print(f"ok: 0 new unsupported worker argument lines across {len(candidates)} log file(s); "
          f"{turns} Hive turn(s) started in the {args.window_hours:g}h window")
    return 0


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    for name in ("snapshot", "verify"):
        cmd = sub.add_parser(name)
        cmd.add_argument("--log", default=str(DEFAULT_LOG), help="active harness-doctor log path")
        cmd.add_argument("--state", default="", help="baseline state path (default: beside the log)")
        cmd.add_argument("--now", type=float, default=None, help=argparse.SUPPRESS)
        if name == "snapshot":
            cmd.add_argument("--force", action="store_true", help="replace an existing baseline")
        else:
            cmd.add_argument("--turns-ledger", default=str(DEFAULT_TURNS), help="Hive runtime runs.jsonl path")
            cmd.add_argument("--window-hours", type=float, default=24.0, help="required observation window")
    args = parser.parse_args(argv)
    try:
        return snapshot(args) if args.command == "snapshot" else verify(args)
    except CheckFailed as exc:
        print(f"check failed: {exc}", file=sys.stderr)
        return 1
    except OSError as exc:
        print(f"check error: {exc}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    sys.exit(main())
