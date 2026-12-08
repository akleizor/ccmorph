"""Read a supervisor log and check its latest run against the hand-back cap."""
import argparse
import re
from pathlib import Path


def check(log, sid, tries):
    marker = re.compile(r"^(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}) watching .*/rc-hosts$")
    event = re.compile(r": " + re.escape(sid) + r" (?P<message>.*)$")
    reason = f"still had no process after {tries} hand-backs; parked until it gets input"
    restart, count, parks, after_park = None, 0, [], None
    for line in log:
        line = line.rstrip("\r\n")
        start = marker.fullmatch(line)
        if start:
            restart, count, parks, after_park = start[1], 0, [], None
            continue
        found = event.search(line)
        if not restart or not found:
            continue
        message = found["message"]
        if "handed back to its host" in message:
            count += 1
            if parks and after_park is None:
                after_park = line
        if message.startswith("still had no process after"):
            parks.append((message, line))
    if not restart:
        raise ValueError("no supervisor restart marker")
    if count > tries:
        raise ValueError(f"{count} hand-backs after {restart}; expected at most {tries}")
    if len(parks) != 1:
        raise ValueError(f"{len(parks)} retry park lines after {restart}; expected exactly one")
    if parks[0][0] != reason:
        raise ValueError(f"wrong park reason: {parks[0][1]}")
    if after_park:
        raise ValueError(f"hand-back after park: {after_park}")
    return f"Restart: {restart}; hand-backs: {count}\n{parks[0][1]}"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("log", type=Path)
    parser.add_argument("session_id")
    parser.add_argument("--tries", type=int, default=3)
    args = parser.parse_args()
    if args.tries < 1:
        parser.error("--tries must be positive")
    try:
        with args.log.open(encoding="utf-8", errors="replace") as log:
            print(check(log, args.session_id, args.tries))
    except (OSError, ValueError) as exc:
        parser.exit(1, f"{exc}\n")


if __name__ == "__main__":
    main()
