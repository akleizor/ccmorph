#!/usr/bin/env python3
"""shim report over flat rows at the top of the store and its store lock."""

import fcntl
import os
import subprocess
import unittest

import usage_report_test as base
from support import needs_shim

pytestmark = needs_shim


class ShardReportTest(unittest.TestCase):
    # The fixture helpers of usage_report_test.ReportTest, borrowed rather than
    # inherited so its tests are not collected a second time here.
    setUp = base.ReportTest.setUp
    row = base.ReportTest.row
    outcomes = base.ReportTest.outcomes
    report = base.ReportTest.report

    def test_a_held_move_lock_leaves_the_store_to_its_holder(self):
        # Compaction can replace the store while holding this lock. A report
        # refuses that incomplete snapshot rather than hang or publish a zero;
        # once the lock is free the report reads the flat row as it stands.
        usage = self.state / "ccmorph" / "usage"
        path = self.row(None, "sonnet-x", 1.0, hours=2)
        with open(usage / ".move.lock", "w") as held:
            fcntl.flock(held, fcntl.LOCK_EX | fcntl.LOCK_NB)
            done = subprocess.run([*base.SHIM, "report"],
                                  env={"PATH": os.environ["PATH"], "XDG_STATE_HOME": str(self.state)},
                                  capture_output=True, text=True, timeout=base.HANG_TIMEOUT)
            self.assertEqual(done.returncode, 1)
            self.assertIn("usage store busy", done.stderr)
            self.assertEqual(done.stdout, "")
            self.assertTrue(path.exists(), "the report ran beside its lock's holder")
            fcntl.flock(held, fcntl.LOCK_UN)
        out = self.report()
        self.assertIn("total spend $1.00", out)
        self.assertTrue(path.exists(), "the report moved the flat row")
        self.assertEqual(len(list(usage.glob("*/*.json"))), 0)


if __name__ == "__main__":
    unittest.main()
