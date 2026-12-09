#!/usr/bin/env python3
"""Compare explicit UTC interval observations, never response order or mtimes."""
import datetime as dt
import json
import re
import sys


def interval(row, prefix):
    bounds = []
    for suffix in ("not_before", "not_after"):
        value = row[f"{prefix}_{suffix}"]
        if not isinstance(value, str) or not re.fullmatch(
            r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]{1,9})?Z", value
        ):
            raise ValueError("expected a UTC timestamp with up to nine fractional digits")
        whole, _, fraction = value[:-1].partition(".")
        bounds.append((dt.datetime.fromisoformat(whole), fraction.ljust(9, "0")))
    if bounds[0] > bounds[1]:
        raise ValueError("inverted interval")
    return bounds


def key(row):
    pair = row["response_id"], row["attempt"]
    if not all(isinstance(v, str) and v.strip() for v in pair):
        raise ValueError("missing response or attempt ID")
    return pair


def compare(doc):
    prior, crossing = doc["prior_receipt"], doc["crossing_receipt"]
    for row in (prior, crossing):
        amount = row["amount_micro_usd"]
        if type(amount) is not int or amount < 0:
            raise ValueError("invalid receipt amount")
    prior_key, crossing_key = key(prior), key(crossing)
    if prior_key == crossing_key:
        raise ValueError("ambiguous receipt correlation")
    low, high = interval(prior, "observed")
    interval(crossing, "observed")  # validate only; never a start-time proxy
    requests = doc.get("requests", [])
    if not isinstance(requests, list):
        raise ValueError("requests must be a list")
    if not requests:
        return "unknown", "receipt observations alone do not establish request starts"
    starts = {}
    for row in requests:
        pair, route = key(row), row["route"]
        if pair in starts:
            raise ValueError("duplicate request correlation")
        if not isinstance(route, str) or not route.strip():
            raise ValueError("missing send-side route")
        starts[pair] = interval(row, "start")
    if prior_key not in starts or crossing_key not in starts:
        raise ValueError("unmatched request correlation")
    start_low, start_high = starts[crossing_key]
    if start_high < low:
        return "before", "crossing start ends before prior observation begins"
    if start_low > high:
        return "after", "crossing start begins after prior observation ends"
    return "overlap", "crossing start and prior observation intervals intersect"


def unique_object(pairs):
    obj = {}
    for key_, value in pairs:
        if key_ in obj:
            raise ValueError("duplicate JSON key")
        obj[key_] = value
    return obj


def main():
    if len(sys.argv) != 2:
        print(f"usage: {sys.argv[0]} <sanitized-input.json>", file=sys.stderr)
        return 2
    try:
        with open(sys.argv[1], encoding="utf-8") as f:
            verdict, reason = compare(json.load(f, object_pairs_hook=unique_object))
    except (OSError, KeyError, ValueError, TypeError, AttributeError) as exc:
        print(json.dumps({"verdict": "unknown", "reason": f"invalid timeline evidence: {exc}"}))
        return 1
    print(json.dumps({"verdict": verdict, "reason": reason}))
    return 0


if __name__ == "__main__":
    sys.exit(main())
