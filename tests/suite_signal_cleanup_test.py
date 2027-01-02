"""The launch-suite worker must out-cancel its own stdio (GH-1186).

On macOS a cancellation that lands while a builtin print is blocked writing a
full output pipe deadlocked the suite: the interrupted print holds its stdio
lock, and the signal trap's cleanup re-entered stdio — the fork a discovery
`$(...)` performs prepares stdio under that lock, and a diagnostic line from
the handler writes through it — so both the worker and its children stayed
alive after the Nomad allocation disappeared. A standalone zsh with a full
pipe reproduces it; deferring the cleanup to EXIT alone deadlocks at top
level too, and redirecting the streams before exiting still hangs when the
blocked stream is stderr.

These tests run the real worker: a scratch copy of `ccmorph_test.zsh` cut at
its `assert_contains()` line — everything up to and including the traps it
installs, no handler copied — with a driver appended after the traps. The
driver registers a scratch home with the production registry, arms a child
that records TERM and exits and a TERM-ignoring grandchild, and parks on a
control fd. The fixture prefills the selected output pipes past EAGAIN,
leaves two write-chunks of headroom, and releases the worker into a builtin
print bigger than the pipe; the queue growing back to capacity (FIONREAD, not
a sleep, not a read) is what proves the worker sits inside that print. From
the signal to the exit the readers stay open and unread: a drained or closed
pipe would only wake the writer, never prove the cleanup escaped it. The
worker must exit within the shared hang bound with 128 plus the first signal,
its children and tracked descendants reaped, its registered home removed, and
a bystander that was started outside the worker still alive and unsignalled.

Two of these cancellation cases (full stderr, full both) fail on a pre-fix
tree on Linux too: the old handler's own diagnostic writes through the full
stderr pipe it was never meant to touch, which is the same blocked-stdio
class the issue names. The blocked-stdout cases fail on the macOS full-pipe
reproduction; the macos-latest job that runs this file in ci.yml is where
Darwin's libc answers for them.
"""
import fcntl
import os
import shutil
import signal
import subprocess
import sys
import termios
from pathlib import Path

import pytest

from support import CORE, HANG_TIMEOUT, wait_until

TESTS = Path(__file__).resolve().parent
ZSH = shutil.which("zsh")

# The worker source ends where the helpers begin: everything before
# `assert_contains() {` is the worker's own setup, including its trap
# installation. The delimiter is required — a worker copied without its traps
# would cancel with no handler at all and pass by default.
DELIMITER = "assert_contains() {"

# zsh writes a builtin print in chunks of a few KB (measured at 4096 on
# Linux), and a pipe write only becomes visible once a whole chunk fits, so
# two chunks of headroom guarantee the released print refills the queue to
# capacity and then blocks there.
HEADROOM = 8192
# Larger than every pipe capacity this suite runs on (64 KB Linux, 16 KB
# macOS), so the print is still mid-write when the queue saturates.
PAYLOAD_CHARS = 2 << 20

# Appended to the scratch worker copy, below the traps it installs. Every
# out-of-band word goes to $CCMORPH_TEST_REG_OOB: after the fixture prefills
# a pipe, driver output on stdout/stderr would corrupt the very queue the
# test measures.
DRIVER = """
# ===== tests/suite_signal_cleanup_test.py regression driver =====
_ccm_test_homes+=("$CCMORPH_TEST_REG_HOME")
if [[ $CCMORPH_TEST_REG_MODE != cancel ]]; then
  # The ordinary-exit cases: the same worker, the same real EXIT trap, and a
  # short-lived child that leaves on its own so the exit sweep has something
  # to watch. The driver's status must come out of the trap untouched.
  zsh -f -c 'sleep 0.2' >/dev/null 2>&1 &
  if [[ $CCMORPH_TEST_REG_MODE == exit0 ]]; then exit 0; fi
  exit 3
fi
# A child that records TERM and exits, and a TERM-ignoring grandchild that
# keeps the sweep in its kill ladder while the fixture lands a second signal.
# Both record their pids only after their traps are in place, and neither
# names the scratch home anywhere in its argv.
zsh -f "$CCMORPH_TEST_REG_OOB/child.zsh" &
IFS= read -r -u "$CCMORPH_TEST_REG_CONTROL_FD" _crd_release
payload=x
while (( ${#payload} < PAYLOADN )); do payload+=$payload; done
case $CCMORPH_TEST_REG_FULL in
  out) print -r -- $payload ;;
  err) print -u2 -r -- $payload ;;
  both)
    _crd_blocked() {
      print -r -- $payload
      print -u2 -r -- $payload
    }
    _crd_blocked
    ;;
esac
print -r -- reached > "$CCMORPH_TEST_REG_OOB/markerfile"
""".replace("PAYLOADN", str(PAYLOAD_CHARS))

CHILD_SCRIPT = """
[[ -p "$CCMORPH_TEST_REG_OOB/grand_fifo" ]] || mkfifo "$CCMORPH_TEST_REG_OOB/grand_fifo"
trap 'print -r -- term >> "$CCMORPH_TEST_REG_OOB/child_receipt"; exit 0' TERM
print -r -- $$ > "$CCMORPH_TEST_REG_OOB/child_pid"
zsh -f "$CCMORPH_TEST_REG_OOB/grand.zsh" &
sleep 0.3
# Bounded so an orphaned child (pytest SIGKILL'd mid-test) exits on its own
# well past the suite's hang bound instead of leaking forever. The 0.1 s sleep
# still wakes at once for the TERM trap during a normal cancellation.
i=0
while (( i++ < 3000 )); do sleep 0.1; done
"""

# The stubborn descendant: its TERM is ignored and it waits on a builtin with
# no child of its own an outside TERM could kill instead — coreutils sleep
# restores TERM's default action on purpose, so an `exec sleep` would die in
# the volley, not the ladder. zselect is a zsh builtin; the fifo is held
# read-write, so it never answers EOF and never needs a writer.
GRAND_SCRIPT = """
trap '' HUP INT TERM
print -r -- $$ > "$CCMORPH_TEST_REG_OOB/grand_pid"
zmodload zsh/zselect 2>/dev/null
exec 9<> "$CCMORPH_TEST_REG_OOB/grand_fifo"
zselect -r 9 -t 3000
"""

# The bystander: started from this process, outside the worker's tree, with
# the home in no argv. It records its readiness, and it records any TERM the
# sweep were ever to aim at it.
BYSTANDER_SCRIPT = (
    "import os, signal, sys, time\n"
    "def _term(*_a):\n"
    "    open(sys.argv[2], 'w').close()\n"
    "    os._exit(0)\n"
    "signal.signal(signal.SIGTERM, _term)\n"
    "open(sys.argv[1], 'w').close()\n"
    "time.sleep(300)\n"
)

# A worker that leaves a live child behind in its own process group, records
# the child's pid and exits before the child does.
ORPHANING_WORKER_SCRIPT = (
    "import os, subprocess, sys\n"
    "child = subprocess.Popen([sys.executable, '-I', '-c', "
    "'import time; time.sleep(300)'])\n"
    "with open(sys.argv[1], 'w') as f:\n"
    "    f.write(str(child.pid))\n"
    "os._exit(0)\n"
)


def _unread(fd):
    return int.from_bytes(fcntl.ioctl(fd, termios.FIONREAD, b"\0\0\0\0"), sys.byteorder)


def _fill_to_capacity(w, r):
    """Write `w` until a nonblocking write says EAGAIN, then hand `w` back the
    flags the worker must inherit (blocking: a nonblocking print would fail
    instead of parking). Returns the capacity the pipe accepted."""
    flags = fcntl.fcntl(w, fcntl.F_GETFL)
    fcntl.fcntl(w, fcntl.F_SETFL, flags | os.O_NONBLOCK)
    written = 0
    try:
        while True:
            written += os.write(w, b"x" * 65536)
    except BlockingIOError:
        pass
    finally:
        fcntl.fcntl(w, fcntl.F_SETFL, flags)
    assert written > HEADROOM + 4096, f"pipe capacity {written} leaves no measurable headroom"
    # Leave the headroom back: drain just enough that the released print must
    # refill the queue to saturation before it blocks. This read happens
    # while the worker is still parked on the control fd — nothing is waiting
    # on either end that this could wake.
    assert len(os.read(r, HEADROOM)) == HEADROOM
    return written


def _gone_or_zombie(pid):
    """True once `pid` is provably gone or a zombie (its parent died with the
    worker; whoever inherits it reaps it and holds nothing open)."""
    stat = Path(f"/proc/{pid}/stat")
    if stat.parent.is_dir():
        try:
            body = stat.read_text()
        except OSError:
            return True
        return body.split(") ", 1)[1].split()[0] == "Z"
    out = subprocess.run(["ps", "-o", "state=", "-p", str(pid)],
                         capture_output=True, text=True, timeout=HANG_TIMEOUT)
    state = out.stdout.strip()
    return not state or state.startswith("Z")


def _alive(pid):
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    return True


def _proc_detail(pid):
    stat = Path(f"/proc/{pid}/stat")
    if not stat.parent.is_dir():
        return "gone"
    try:
        body = stat.read_text()
        # Plain statements, not one f-string: the CI matrix still runs 3.8, where
        # a backslash inside an f-string expression is a syntax error, and the
        # words only ever print on a failure. cmd lines are NUL-separated.
        state = body.split(") ", 1)[1].split()[0]
        raw = Path("/proc/" + str(pid) + "/cmdline").read_bytes()
        cmd = raw.replace(b"\0", b" ").decode(errors="replace")[:120]
        return "state " + state + ", cmd " + cmd
    except OSError as exc:
        return f"unreadable: {exc}"


class Case:
    """One scratch checkout running one driver mode, with every fixture-owned
    process in a private session so teardown can only ever reach processes
    this test started."""

    def __init__(self, tmp_path, mode, full=None):
        self.mode = mode
        self.full = full
        self.tmp = tmp_path
        self.box = tmp_path / "suite"
        (self.box / "tests").mkdir(parents=True)
        # Point the scratch checkout's bin and libexec at the built ones: the worker
        # refuses to start without bin/ccmorph, and the env-key probe runs libexec/ccmorph-test.
        (self.box / "bin").symlink_to(CORE.parent)
        (self.box / "libexec").symlink_to(CORE.parent.parent / "libexec")
        self.oob = tmp_path / "oob"
        self.oob.mkdir()
        self.hometmp = tmp_path / "tmp dir"
        self.hometmp.mkdir()
        # A registered home whose path carries spaces: the cancellation argv
        # must keep every element as its own element.
        self.home = self.hometmp / "scratch home 42"
        self.home.mkdir()
        text = (TESTS / "ccmorph_test.zsh").read_text()
        assert DELIMITER in text, (
            f"worker source has no {DELIMITER!r} line: the scratch copy must "
            "still end at the trap installation, not run the whole suite")
        (self.box / "tests" / "ccmorph_test.zsh").write_text(
            text[:text.index(DELIMITER)] + DRIVER)
        cleanup = TESTS / "suite_cleanup.zsh"
        if cleanup.exists():
            shutil.copy(cleanup, self.box / "tests" / "suite_cleanup.zsh")
        (self.oob / "child.zsh").write_text(CHILD_SCRIPT)
        (self.oob / "grand.zsh").write_text(GRAND_SCRIPT)
        self.fds = []
        self.worker = None
        self.bystander = None
        self.child_pid = self.grand_pid = None

    def start(self):
        env = {
            "PATH": "/bin:/usr/bin",
            "HOME": str(self.tmp / "fakehome"),
            "ZDOTDIR": str(self.tmp / "fakehome"),
            "TMPDIR": str(self.hometmp),
            "CCMORPH_TEST_SHARD": "0/1",
            "CCMORPH_TEST_KILL_GRACE": "1",
            "CCMORPH_TEST_REG_MODE": self.mode,
            "CCMORPH_TEST_REG_FULL": self.full or "",
            "CCMORPH_TEST_REG_HOME": str(self.home),
            "CCMORPH_TEST_REG_OOB": str(self.oob),
        }
        (self.tmp / "fakehome").mkdir()
        if self.mode == "cancel":
            r_out, w_out = os.pipe()
            r_err, w_err = os.pipe()
            c_r, c_w = os.pipe()
            self.fds = [r_out, w_out, r_err, w_err, c_r, c_w]
            self.r_out, self.w_out, self.r_err, self.w_err, self.c_w = r_out, w_out, r_err, w_err, c_w
            env["CCMORPH_TEST_REG_CONTROL_FD"] = str(c_r)
            self.worker = subprocess.Popen(
                [ZSH, "-f", str(self.box / "tests" / "ccmorph_test.zsh")],
                stdout=w_out, stderr=w_err, env=env, start_new_session=True,
                pass_fds=(c_r,))
        else:
            self.worker = subprocess.Popen(
                [ZSH, "-f", str(self.box / "tests" / "ccmorph_test.zsh")],
                stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env,
                start_new_session=True)

    def read_pid(self, name, why):
        """Wait for the recorded pid to be *said*, not merely opened: the
        redirect creates the file a moment before zsh writes the number, and an
        empty read is that moment, not a missing registration."""
        found = []

        def _ready():
            try:
                found.append(int((self.oob / name).read_text().strip()))
            except (OSError, ValueError):
                return False
            return True

        assert wait_until(_ready, HANG_TIMEOUT), why
        return found[0]

    def arm_and_release(self):
        """Wait for the fixture children and the bystander separately,
        prefill the selected pipes, then release the worker into its print."""
        self.child_pid = self.read_pid("child_pid", "the armed child never recorded its pid")
        self.grand_pid = self.read_pid(
            "grand_pid", "the TERM-ignoring grandchild never armed")

        self.alive_file = self.oob / "bystander_alive"
        self.term_file = self.oob / "bystander_term"
        self.bystander = subprocess.Popen(
            [sys.executable, "-I", "-c", BYSTANDER_SCRIPT,
             str(self.alive_file), str(self.term_file)],
            start_new_session=True)
        assert wait_until(self.alive_file.exists, HANG_TIMEOUT), \
            "the bystander never reported ready"

        self.capacity = {}
        if self.full in ("out", "both"):
            self.capacity["out"] = _fill_to_capacity(self.w_out, self.r_out)
        if self.full in ("err", "both"):
            self.capacity["err"] = _fill_to_capacity(self.w_err, self.r_err)
        os.write(self.c_w, b"release\n")
        probe = self.r_out if self.full in ("out", "both") else self.r_err
        want = self.capacity.get("out", self.capacity.get("err"))
        assert wait_until(lambda: _unread(probe) >= want, HANG_TIMEOUT), (
            "the released print never refilled the queue to capacity: the "
            "worker is not sitting inside a builtin print on a saturated pipe")

    def teardown(self):
        if self.worker is not None:
            # The worker leads its own session, so its pid remains the group id
            # after it exits and its children keep living in that group.
            try:
                os.killpg(self.worker.pid, signal.SIGKILL)
            except (ProcessLookupError, PermissionError):
                pass
            try:
                self.worker.wait(timeout=HANG_TIMEOUT)
            except subprocess.TimeoutExpired:
                pass
        for pid in (self.child_pid, self.grand_pid):
            if pid is not None:
                try:
                    os.kill(pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
        if self.bystander is not None:
            if self.bystander.poll() is None:
                self.bystander.terminate()
            try:
                self.bystander.wait(timeout=HANG_TIMEOUT)
            except subprocess.TimeoutExpired:
                os.killpg(os.getpgid(self.bystander.pid), signal.SIGKILL)
                self.bystander.wait(timeout=HANG_TIMEOUT)
        for fd in self.fds:
            try:
                os.close(fd)
            except OSError:
                pass
        if self.worker is not None and self.worker.stdout is not None:
            self.worker.stdout.close()
            self.worker.stderr.close()


needs_worker = pytest.mark.skipif(
    ZSH is None or not CORE.exists(),
    reason="the worker is a zsh script and its probe needs bin/ccmorph (`make build`)")


def _cancel_case(tmp_path, full, first, second=None):
    case = Case(tmp_path, "cancel", full)
    try:
        case.start()
        case.arm_and_release()
        os.kill(case.worker.pid, first)
        if second is not None:
            assert wait_until(lambda: (case.oob / "child_receipt").exists(), HANG_TIMEOUT), \
                "the child never recorded TERM, so the second signal would not land mid-sweep"
            assert _gone_or_zombie(case.grand_pid) is False, (
                f"the stubborn descendant ({case.grand_pid}: "
                f"{_proc_detail(case.grand_pid)}) left before the second signal "
                "could land")
            os.kill(case.worker.pid, second)
        try:
            rc = case.worker.wait(timeout=HANG_TIMEOUT)
        except subprocess.TimeoutExpired:
            pytest.fail(
                f"worker did not exit within the hang bound after signal {first}: "
                "the cancellation cleanup deadlocked in the interrupted interpreter's stdio")
        assert rc == 128 + first, f"worker exited {rc}, not 128 + {first}"
        assert (case.oob / "markerfile").exists() is False, (
            "the driver reached its post-print marker: the cancelled print returned "
            "instead of the worker exiting through the cleanup")
        assert (case.oob / "child_receipt").exists(), \
            "the armed child never recorded TERM: the cancellation never signalled the worker's children"
        assert wait_until(
            lambda: _gone_or_zombie(case.child_pid) and _gone_or_zombie(case.grand_pid),
            HANG_TIMEOUT), "a child or tracked descendant outlived the cancelled worker"
        assert wait_until(lambda: not case.home.exists(), HANG_TIMEOUT), \
            "the registered scratch home survived the cancelled worker"
        assert case.bystander.poll() is None and not case.term_file.exists(), \
            "the cancellation touched the separately started bystander"
    finally:
        case.teardown()


@needs_worker
def test_term_on_a_full_stdout_pipe_exits_clean_and_sweeps(tmp_path):
    _cancel_case(tmp_path, "out", signal.SIGTERM)


@needs_worker
def test_term_on_a_full_stderr_pipe_exits_clean_and_sweeps(tmp_path):
    _cancel_case(tmp_path, "err", signal.SIGTERM)


@needs_worker
def test_term_on_two_full_pipes_inside_a_function_exits_clean_and_sweeps(tmp_path):
    _cancel_case(tmp_path, "both", signal.SIGTERM)


@needs_worker
def test_hup_on_a_full_output_pipe_exits_clean_and_sweeps(tmp_path):
    _cancel_case(tmp_path, "out", signal.SIGHUP)


@needs_worker
def test_int_on_a_full_output_pipe_exits_clean_and_sweeps(tmp_path):
    _cancel_case(tmp_path, "out", signal.SIGINT)


@needs_worker
def test_a_second_signal_during_cleanup_keeps_the_first_status(tmp_path):
    _cancel_case(tmp_path, "out", signal.SIGTERM, second=signal.SIGINT)


@needs_worker
@pytest.mark.parametrize("mode,expected", [("exit0", 0), ("exit3", 3)])
def test_an_ordinary_exit_keeps_its_status_and_removes_the_registered_home(
        tmp_path, mode, expected):
    case = Case(tmp_path, mode)
    try:
        case.start()
        out, err = case.worker.communicate(timeout=HANG_TIMEOUT)
        assert case.worker.returncode == expected, (
            f"worker exited {case.worker.returncode}, not {expected}: the EXIT sweep "
            f"rewrote the status (stderr: {err.decode(errors='replace')[:400]})")
        assert wait_until(lambda: not case.home.exists(), HANG_TIMEOUT), (
            "the ordinary EXIT trap left the registered scratch home behind "
            f"(stderr: {err.decode(errors='replace')[:400]})")
    finally:
        case.teardown()


def test_teardown_reaps_a_background_child_after_the_worker_has_exited(tmp_path):
    case = Case(tmp_path, "exit0")
    pid_file = tmp_path / "background_pid"
    child_pid = None
    try:
        case.worker = subprocess.Popen(
            [sys.executable, "-I", "-c", ORPHANING_WORKER_SCRIPT, str(pid_file)],
            start_new_session=True)
        assert wait_until(
            lambda: pid_file.exists() and pid_file.read_text().strip().isdigit(),
            HANG_TIMEOUT), "the worker never recorded its background child"
        child_pid = int(pid_file.read_text().strip())
        assert case.worker.wait(timeout=HANG_TIMEOUT) == 0
        assert case.worker.poll() is not None
        assert os.getpgid(child_pid) == case.worker.pid
        assert _gone_or_zombie(child_pid) is False, (
            f"the background child {child_pid} left before teardown: "
            f"{_proc_detail(child_pid)}")
        case.child_pid = None
        case.grand_pid = None
        case.teardown()
        assert wait_until(lambda: _gone_or_zombie(child_pid), HANG_TIMEOUT), (
            f"teardown left the background child {child_pid} alive after the "
            "worker exited: its process group was not signalled")
    finally:
        if child_pid is not None:
            try:
                os.kill(child_pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
        case.teardown()


@pytest.mark.parametrize(
    "refusal", [ProcessLookupError, PermissionError],
    ids=["group-gone", "group-not-permitted"])
def test_teardown_suppresses_a_process_group_that_cannot_be_signalled(
        tmp_path, monkeypatch, refusal):
    case = Case(tmp_path, "exit0")
    case.worker = subprocess.Popen(
        [sys.executable, "-I", "-c", "pass"], start_new_session=True)
    assert case.worker.wait(timeout=HANG_TIMEOUT) == 0
    calls = []

    def refuse(pgid, sig):
        calls.append((pgid, sig))
        raise refusal

    monkeypatch.setattr(os, "killpg", refuse)
    case.teardown()
    assert calls == [(case.worker.pid, signal.SIGKILL)]
