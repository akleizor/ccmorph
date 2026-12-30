"""The pty deadline must not turn a busy machine into a suite failure (#365).

`run_under_a_terminal` (tests/ccmorph_test.zsh) runs a whole suite under a pty
and kills it at a deadline. On a loaded machine that child needs minutes, so a
fixed wall-clock deadline kills a healthy run and the parent test fails with
output that stops mid-line. These cases drive the deadline's `wait_for` through a
child on fake time, so nothing here sleeps or waits on a clock.
"""
import math
import os
import subprocess
import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parent))
import under_a_terminal  # noqa: E402


class Child:
    """A child process on fake time: it exits once it has waited `needs` seconds."""

    def __init__(self, needs):
        self.needs = needs
        self.waited = 0.0

    # The contract of subprocess.Popen.wait(timeout=...): the exit status when the
    # child finishes inside the timeout, and a TimeoutExpired when it does not.
    def wait(self, timeout=None):
        if self.waited + timeout >= self.needs:
            self.waited = self.needs
            return 0
        self.waited += timeout
        raise subprocess.TimeoutExpired("child", timeout)


@pytest.mark.parametrize("busy", [
    pytest.param(lambda child: 10.0, id="busy-throughout-issue-365"),
    pytest.param(lambda child: 1.0 if child.waited < 20 else 20.0, id="busy-after-20s-issue-365"),
])
def test_a_busy_machine_does_not_spend_the_deadline(monkeypatch, busy):
    # A child needing 120 s of waiting finishes while the machine is busy: the
    # deadline is idle-machine seconds, so heavy load slows the clock, not the
    # child. `raising=False` keeps this an assertion failure rather than an error
    # on a runner without the load check.
    child = Child(needs=120)
    monkeypatch.setattr(under_a_terminal, "machine_busy", lambda: busy(child), raising=False)
    assert under_a_terminal.wait_for(child) == 0


def test_a_hung_child_on_an_idle_machine_is_still_stopped(monkeypatch):
    # The #222 guard: a fixture waiting on terminal input must still be killed,
    # at about the budget, so a hang cannot hold the suite open.
    monkeypatch.setattr(under_a_terminal, "machine_busy", lambda: 1.0, raising=False)
    child = Child(needs=math.inf)
    assert under_a_terminal.wait_for(child) is None
    assert child.waited == pytest.approx(45, abs=1)


@pytest.mark.parametrize("loadavg, cores, busy", [
    pytest.param(0.5, 18, 1.0, id="idle-machine-issue-365"),
    pytest.param(4.0, 4, 1.0, id="one-runnable-per-core-issue-365"),
    pytest.param(137.0, 18, 137.0 / 18, id="a-loaded-fleet-issue-365"),
    pytest.param(2.0, None, 2.0, id="a-host-that-cannot-count-cores-issue-365"),
])
def test_the_load_reading_is_runnable_processes_per_core(monkeypatch, loadavg, cores, busy):
    # What the budget is charged against. The cases above hold this reading still;
    # this one is the reading itself, so a change to it cannot pass unnoticed:
    # the three windows differ, so reading the five- or fifteen-minute average
    # instead of the one-minute one is a failure here.
    monkeypatch.setattr(os, "getloadavg", lambda: (loadavg, loadavg * 10, loadavg * 100))
    monkeypatch.setattr(os, "cpu_count", lambda: cores)
    assert under_a_terminal.machine_busy() == pytest.approx(busy)


def test_an_unreadable_load_keeps_the_strict_deadline(monkeypatch):
    # A host with no load average must not break the runner: the clock stays at
    # 1, which is the fixed deadline this replaces.
    def unreadable():
        raise OSError("no load average here")

    monkeypatch.setattr(os, "getloadavg", unreadable)
    assert under_a_terminal.machine_busy() == 1.0


def test_the_launcher_suite_has_one_pty_runner():
    # A pty launch in the launcher suite goes through run_under_a_terminal, so
    # it gets this file's load-aware deadline, the drain and the process-group
    # kill. An inline runner keeps a fixed wall-clock kill and fails a healthy
    # launch on a busy machine (#421).
    suite = (Path(__file__).resolve().parent / "ccmorph_test.zsh").read_text()
    assert "subprocess.Popen" not in suite


def test_scripted_flags_parse_and_the_command_survives():
    # The scripted mode takes its flags before the command and hands the
    # command through whole. Actions keep their order: an answer waits for its
    # marker first, a pause is the idle person at the terminal, and ending the
    # input waits for the last marker.
    script, command = under_a_terminal.parse_script(
        ["--answer", "Ready", "3\\n",
         "--write", "partial",
         "--pause", "0.4",
         "--answer", "Pick", "custom\\n",
         "--end-input-at", "Name:",
         "env", "TERM=dumb", "zsh", "-c", "true"])
    assert command == ["env", "TERM=dumb", "zsh", "-c", "true"]
    assert script.actions == [
        ("wait", "Ready"), ("write", "3\\n"),
        ("write", "partial"), ("pause", 0.4),
        ("wait", "Pick"), ("write", "custom\\n"),
        ("wait", "Name:"), ("end", ""),
    ]


def test_a_command_without_flags_keeps_the_plain_runner():
    # Every existing caller passes only a command; none of it is read as a
    # runner flag, and the plain single-pty path answers as it always did.
    argv = ["env", "PATH=/bin", "zsh", "-c", "true"]
    assert under_a_terminal.parse_script(argv) == (None, argv)


def test_wait_for_output_wakes_immediately_when_drain_reads_marker():
    import threading
    import time

    class RunningProc:
        def poll(self):
            return None

    r_fd, w_fd = os.pipe()
    chunks = []
    cond = threading.Condition()
    reader = threading.Thread(target=under_a_terminal.drain, args=(r_fd, chunks, cond), daemon=True)
    reader.start()

    def write_later():
        time.sleep(0.02)
        os.write(w_fd, b"Prompt> ")
        os.close(w_fd)

    writer = threading.Thread(target=write_later, daemon=True)
    writer.start()
    t0 = time.monotonic()
    found = under_a_terminal.wait_for_output(
        RunningProc(), chunks, "Prompt> ", cond=cond, budget=20.0, tick=10.0
    )
    elapsed = time.monotonic() - t0
    reader.join(timeout=2)
    os.close(r_fd)
    assert found is True
    assert elapsed < 5.0


def test_wait_file_parses_and_waits_for_redirected_prompt(tmp_path):
    target = tmp_path / "err.log"
    script, cmd = under_a_terminal.parse_script(
        ["--wait-file", str(target), "Select [", "--signal", "TERM", "sh", "-c", "true"]
    )
    assert script.actions == [("wait_file", (str(target), "Select [")), ("signal", "TERM")]
    assert cmd == ["sh", "-c", "true"]

    rc = under_a_terminal.main([
        "--wait-file", str(target), "Select [",
        "--signal", "TERM",
        "sh", "-c", 'trap "exit 0" TERM; printf "Select [1-1]: " > "$1"; sleep 30', "_", str(target),
    ])
    assert rc == 0
