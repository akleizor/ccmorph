"""The same receipt times support different orders only with independent sends."""
import json
import subprocess
import sys
from pathlib import Path

import pytest

from support import HANG_TIMEOUT

SCRIPT = Path(__file__).resolve().parents[1] / "scripts/check-ticket-request-timeline.py"


def stamp(s):
    return f"2026-01-01T00:00:{s}Z"


def receipt(attempt, amount, lo, hi):
    return dict(response_id="reused", attempt=attempt, amount_micro_usd=amount,
                observed_not_before=stamp(lo), observed_not_after=stamp(hi), mtime=7)


def send(attempt, lo, hi):
    return dict(response_id="reused", attempt=attempt, route="fixture",
                start_not_before=stamp(lo), start_not_after=stamp(hi))


@pytest.mark.parametrize("bounds,verdict", [
    (("02", "03.999999999"), "before"), (("05.000000001", "06"), "after"),
    (("03", "04"), "overlap"), (("04", "06"), "overlap"), (None, "unknown"),
    ("unmatched", "unknown"), ("duplicate", "unknown"), ("missing", "unknown"),
])
def test_ticket_timeline_correlates_intervals(tmp_path, bounds, verdict):
    doc = dict(prior_receipt=receipt("a", 4822000, "04", "05"),
               crossing_receipt=receipt("b", 317000, "07", "08"))
    failed = isinstance(bounds, str)
    if failed:
        doc["requests"] = [send("b", "02", "03"), send("a", "00", "01")]
        if bounds == "duplicate":
            doc["requests"].append(send("b", "05", "06"))
        elif bounds == "missing":
            del doc["requests"][0]["attempt"]
        else:
            doc["requests"][0]["attempt"] = "c"
    elif bounds:
        doc["requests"] = [send("b", *bounds), send("a", "00", "01")]
    path = tmp_path / "evidence.json"
    # Reverse record and input order while keeping each observation fixed.
    for reverse in (False, True):
        if reverse:
            doc = dict(reversed(list(doc.items())))
            doc.get("requests", []).reverse()
        path.write_text(json.dumps(doc))
        result = subprocess.run([sys.executable, str(SCRIPT), str(path)], capture_output=True,
                                text=True, timeout=HANG_TIMEOUT)
        assert result.returncode == int(failed), result.stderr
        assert json.loads(result.stdout)["verdict"] == verdict
