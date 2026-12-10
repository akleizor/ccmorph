"""The suite refuses to run green beside a fork storm, and never becomes one (GH-919).

A Hive turn's test script forked children that never exited until the account
held every slot kern.maxprocperuid (8000) allowed; the first signal was dead RC
sessions (2026-11-25, session 9035fd75). The per-launch containment landed in
the harness since — lib/scratch.py caps RLIMIT_NPROC per launch
(agents-harness#1349). What no check here owned was the live signal itself:
nobody read the account's process count against its cap while a turn ran, so
the storm grew to the table limit unseen. This file reads the real process
table and fails at a share of the cap with the cause named — the account's
process count (a storm from any source, .hive scratch included), and this run's
own descendants (a runaway fork loop in this repo's test code).

The shares: half the cap for the account, a tenth for one run's tree. A storm
that fills the table in minutes passes both long before it fills; a busy-but-
healthy machine sits far under them (the incident Mac idled near a tenth of
its cap with RC sessions open). Both reads are of the live system — the same
outcome-probe stance as temp_hygiene_test.py (the run leaves no temp state)
and loopback_guard_test.py (the run reports what the machine refuses), for the
process table instead of files and sockets.
"""
import ast
import inspect
import os
import resource
import shutil
import signal
import subprocess
import sys
import time
import types
import xml.etree.ElementTree as ET
from pathlib import Path

import pytest

from support import HANG_TIMEOUT, wait_until

# The shares of the per-user cap that name a storm; overridable the way the
# shared hang bound is, for a host that legitimately sits higher.
USER_SHARE = float(os.environ.get("CCMORPH_PROC_USER_SHARE", "0.5"))
RUN_SHARE = float(os.environ.get("CCMORPH_PROC_RUN_SHARE", "0.1"))
# How often each worker's run-tree watch reads the table, in seconds: a tree
# held past RUN_SHARE for two intervals is always seen by the test holding it.
WATCH_INTERVAL = float(os.environ.get("CCMORPH_PROC_WATCH_INTERVAL", "0.5"))


def _ps(rows, *selectors):
    """`rows` for every live process, trying the repo's two spellings: procps'
    `-A` first, BSD `-ax` if it printed nothing (the same pair the claude stub
    in launch_env_rules_test.py asks). One bounded read per attempt."""
    for flags in (["-A"], ["-ax"]):
        proc = subprocess.run(["ps", *flags, *selectors, "-o", rows],
                              capture_output=True, text=True, timeout=HANG_TIMEOUT)
        if proc.stdout.strip():
            return proc.stdout
    raise RuntimeError("ps printed no process table")


def _pid_rows(text):
    """The pids of `ps -o pid=` output; blank and unparsable lines count as no row."""
    return [int(line) for line in text.split() if line.strip().isdigit()]


def _pair_rows(text):
    """(pid, ppid) for each `ps -o pid=,ppid=` row whose two fields are numbers."""
    pairs = []
    for line in text.splitlines():
        fields = line.split()
        if len(fields) == 2 and all(f.isdigit() for f in fields):
            pairs.append((int(fields[0]), int(fields[1])))
    return pairs


def user_process_count():
    """How many processes this account holds right now, selected by REAL uid.
    The kernel charges the fork — RLIMIT_NPROC and kern.maxprocperuid's refusal
    alike — against the real uid, while `ps -u` selects by EFFECTIVE uid: a
    process whose ids differ would hide from the very limit it spends. `ps -U`
    selects by real uid on procps and BSD alike, asked ALONE: a scope flag
    added to it is a second selection, and ps ORs selections, so
    `ps -A -U <uid>` printed the whole table (measured: 238 rows for 93),
    which here would read every other account's processes as a storm of this
    one's."""
    proc = subprocess.run(["ps", "-U", str(os.getuid()), "-o", "pid="],
                          capture_output=True, text=True, timeout=HANG_TIMEOUT)
    if not proc.stdout.strip():
        raise RuntimeError(f"ps printed no process table: {proc.stderr.strip()}")
    return len(_pid_rows(proc.stdout))


def process_parent_pairs():
    """The live table as (pid, ppid) rows."""
    return _pair_rows(_ps("pid=,ppid="))


def choose_cap(caps):
    """The binding per-user bound: the lowest cap with its source, or None when
    nothing bounds the account. A fork stops at the lower of the kernel limit
    and the shell's RLIMIT_NPROC — which is where the harness cap bites."""
    return min(caps) if caps else None


def per_user_cap():
    """(limit, source) for this account's process count, or None when no finite
    bound applies. On macOS the kernel refuses the fork at kern.maxprocperuid
    and RLIMIT_NPROC mirrors it (or sits lower, when the harness caps it); on
    Linux RLIMIT_NPROC is the per-user bound. Unlimited everywhere means the
    signal has no cap to measure against here."""
    caps = []
    soft = resource.getrlimit(resource.RLIMIT_NPROC)[0]
    if soft != resource.RLIM_INFINITY:
        caps.append((soft, "RLIMIT_NPROC"))
    if sys.platform == "darwin":
        proc = subprocess.run(["sysctl", "-n", "kern.maxprocperuid"],
                              capture_output=True, text=True, timeout=HANG_TIMEOUT)
        value = proc.stdout.strip()
        if proc.returncode == 0 and value.isdigit():
            caps.append((int(value), "kern.maxprocperuid"))
    return choose_cap(caps)


def descendants(pairs, root):
    """Every pid under `root` in the (pid, ppid) rows, as a set. A pid whose
    parent is not in the table hangs off the table's edge, not off the walk,
    and the seen-set makes a cycle cost a skip, never a spin."""
    children = {}
    for pid, ppid in pairs:
        children.setdefault(ppid, []).append(pid)
    seen, stack = set(), [root]
    while stack:
        for kid in children.get(stack.pop(), ()):
            if kid not in seen:
                seen.add(kid)
                stack.append(kid)
    return seen


def over_share(count, limit, share):
    """The one verdict: red once the count passes the share of the cap.
    Exactly at the share is green — a storm is named by passing it, not by
    standing on it."""
    return count > limit * share


# Every GH-919 failure names the cause's fix, which is the harness's: a message
# written out by hand could drop it, as the watch's own three did
# (#hive-repro-10d1c14f), so each one is built by diagnostic() and
# test_every_gh919_message_goes_through_diagnostic refuses one that is not.
HARNESS_CAP = ("a Hive turn's own launches are capped since lib/scratch.py, "
               "agents-harness#1349")


def diagnostic(text):
    """A GH-919 failure message: `text`, then the cause and its fix."""
    return f"{text} (GH-919; {HARNESS_CAP})"


def account_pressure(count, limit, share, source):
    """The account storm verdict: None while the account's live count sits
    under `share` of the cap, else the message naming the runaway, the cap
    that bounds it, and the repair. The live probe and the burst witness both
    call THIS function, so a witness of the verdict proves the rule the live
    check runs — not a copy of it. `source` names the cap (the live cap's
    source, or an injected one)."""
    if not over_share(count, limit, share):
        return None
    return diagnostic(
        f"{count} processes held by real uid {os.getuid()} — past {share:.0%} "
        f"of {source} of {limit}: a fork storm once filled the table to 8000 "
        f"and killed the sessions beside it. Name the runaway: "
        f"ps -U {os.getuid()} -o comm= | sort | uniq -c | sort -rn | head "
        f"— then kill it")


def _cap_or_skip():
    cap = per_user_cap()
    if cap is None:
        pytest.skip("no finite per-user process cap here (RLIMIT_NPROC unlimited, "
                    "no kern.maxprocperuid): GH-919's signal needs a cap to pass")
    return cap


def test_the_account_stays_below_a_share_of_its_process_cap():
    """The storm probe proper: while this suite runs on the machine, the
    account's live process count must sit below USER_SHARE of its cap. The
    incident grew the count from idle to 8000/8000 in minutes while this very
    suite was the thing it competed with; sampled here, it goes red at the
    share with the runaway named, before the table fills and other sessions
    die. A forked ps that cannot even run proves the fullness itself: the
    OSError stands."""
    limit, source = _cap_or_skip()
    message = account_pressure(user_process_count(), limit, USER_SHARE,
                               f"the {source} cap")
    assert message is None, message


@pytest.mark.parametrize("count, limit, share, red", [
    pytest.param(999, 2000, 0.5, False, id="well-under"),
    pytest.param(1000, 2000, 0.5, False, id="exactly-at-the-share-is-green"),
    pytest.param(1001, 2000, 0.5, True, id="one-past-is-red"),
    pytest.param(0, 1, 0.5, False, id="an-empty-table-is-green"),
])
def test_the_account_verdict_crosses_at_the_share(count, limit, share, red):
    """The live probe's own verdict rule, pinned at its crossings: green under
    and exactly AT the share (a storm passes it, it does not stand on it), red
    one past it, and the red message carries the count, the share and GH-919 —
    the cause a reader acts on."""
    message = account_pressure(count, limit, share, "the test cap")
    assert (message is not None) is red
    if red:
        assert "GH-919" in message and HARNESS_CAP in message, message
        assert str(count) in message, message
        assert f"{share:.0%}" in message, message


def run_tree_pressure(limit, share, source):
    """The run-tree check's live read, at call time: the failure message when
    this process's OWN descendant tree is past the share of the cap, or None
    while it sits under. The walk is rooted at os.getpid(), so one xdist
    worker never weighs another's tree; a witness can ask this same function
    while its own burst is alive, which is the only moment descendants exist.
    `source` only names the cap in the message (the live cap's source, or an
    injected one)."""
    pairs = process_parent_pairs()
    tree = descendants(pairs, os.getpid())
    if not over_share(len(tree), limit, share):
        return None
    return run_tree_message(len(tree), limit, share, source, _widest_children(pairs))


def run_tree_message(count, limit, share, source, widest):
    """The run-tree verdict's red text, one wording for the in-test read and the
    watch: the count, the share, the cap, the cause and the widest children."""
    return diagnostic(
        f"this run holds {count} descendant processes — past {share:.0%} "
        f"of {source} of {limit}: a fork loop in the suite is not reaping "
        f"its children. Its widest children, with their subtree sizes: {widest}")


def test_the_run_holds_only_a_share_of_the_process_cap():
    """The attributable half: this run's own descendant tree stays below
    RUN_SHARE of the cap, so a runaway fork loop inside this repo's test code
    is named as itself — by its tree, whatever else the machine holds. Each
    xdist worker asks about its own tree; the others' processes are not this
    run's descendants and never weigh here. Both verdicts of this same live
    read are witnessed against a real live tree in
    test_a_burst_of_children_that_never_exit_is_seen_rising_and_clearing:
    an idle worker measuring itself proves only that an idle worker is idle."""
    limit, source = _cap_or_skip()
    message = run_tree_pressure(limit, RUN_SHARE, f"the {source} cap")
    assert message is None, message


def _widest_children(pairs, top=5, root=None):
    """The run's child pids with their subtree sizes, widest first — the pid a
    reader starts `ps -p <pid> -o pid,ppid,etime,args` from. `root` defaults to
    this process; the run-tree watch names the worker it reads."""
    root = os.getpid() if root is None else root
    children = {}
    for pid, ppid in pairs:
        children.setdefault(ppid, []).append(pid)
    widest = sorted(((pid, len(descendants(pairs, pid)) + 1)
                     for pid in children.get(root, ())), key=lambda t: -t[1])
    return ", ".join(f"pid {pid} ({size})" for pid, size in widest[:top]) or "none"


@pytest.mark.parametrize("count, limit, share, red", [
    pytest.param(999, 2000, 0.5, False, id="well-under"),
    pytest.param(1000, 2000, 0.5, False, id="exactly-at-the-share-is-green"),
    pytest.param(1001, 2000, 0.5, True, id="one-past-is-red"),
    pytest.param(8000, 8000, 0.5, True, id="the-incident-was-red"),
    pytest.param(0, 0, 0.5, False, id="no-cap-no-storm"),
])
def test_the_share_verdict_crosses_at_the_share(count, limit, share, red):
    assert over_share(count, limit, share) is red


@pytest.mark.parametrize("caps, expected", [
    pytest.param([], None, id="nothing-bounds-it"),
    pytest.param([(8000, "kern.maxprocperuid")], (8000, "kern.maxprocperuid"),
                 id="kernel-cap-alone"),
    pytest.param([(2000, "RLIMIT_NPROC"), (8000, "kern.maxprocperuid")],
                 (2000, "RLIMIT_NPROC"), id="the-launch-cap-bites-before-the-kernel"),
    pytest.param([(8000, "RLIMIT_NPROC"), (8000, "kern.maxprocperuid")],
                 (8000, "RLIMIT_NPROC"), id="mirrored-limits-agree"),
])
def test_the_cap_is_the_lowest_bound_that_applies(caps, expected):
    assert choose_cap(caps) == expected


@pytest.mark.parametrize("soft, kernel, expected", [
    pytest.param(2000, "8000\n", (2000, "RLIMIT_NPROC"),
                 id="the-launch-cap-still-bites-first"),
    pytest.param(resource.RLIM_INFINITY, "8000\n", (8000, "kern.maxprocperuid"),
                 id="an-unlimited-rlimit-reads-the-kernel-cap"),
    pytest.param(resource.RLIM_INFINITY, "not-a-number\n", None,
                 id="junk-from-sysctl-bounds-nothing"),
])
def test_the_cap_reads_the_kernel_bound_on_darwin(monkeypatch, soft, kernel, expected):
    """The darwin branch, proven without a Mac: the host that reviews this has
    the incident's own kernel limit (kern.maxprocperuid) and no /proc, so the
    branch that asks sysctl must be exercised somewhere it can run. sys.platform
    is the switch it reads; a fixed RLIMIT pair and a fake sysctl answer cover
    the three shapes — the launch cap lower than the kernel's (it bites first),
    an unlimited RLIMIT with a finite kernel cap (the kernel binds), and junk
    from sysctl (nothing there bounds the account). Deleting the darwin branch
    leaves the second case answering None and fails here."""
    seen = []

    def fake_run(argv, **_kwargs):
        seen.append(list(argv))
        return subprocess.CompletedProcess(argv, 0, stdout=kernel, stderr="")

    monkeypatch.setattr(sys, "platform", "darwin")
    monkeypatch.setattr(resource, "getrlimit", lambda _which: (soft, soft))
    monkeypatch.setattr(subprocess, "run", fake_run)
    assert per_user_cap() == expected
    assert seen == [["sysctl", "-n", "kern.maxprocperuid"]], (
        "the darwin branch never asked the kernel for kern.maxprocperuid: "
        f"sysctl calls seen: {seen}")


@pytest.mark.parametrize("pairs, root, expected", [
    pytest.param([(2, 1)], 1, {2}, id="one-child"),
    pytest.param([(2, 1), (3, 2), (4, 3)], 1, {2, 3, 4}, id="a-chain"),
    pytest.param([(2, 1), (3, 2), (4, 2), (5, 1)], 1, {2, 3, 4, 5}, id="a-branch"),
    pytest.param([(2, 1), (3, 9), (4, 3)], 1, {2},
                 id="a-parent-absent-from-the-table-detaches"),
    pytest.param([(2, 3), (3, 2)], 1, set(), id="a-cycle-away-from-the-root-walks-nothing"),
    pytest.param([(2, 1), (3, 4), (4, 3)], 1, {2},
                 id="a-cycle-below-but-not-under-the-root-walks-nothing"),
])
def test_the_walk_counts_the_tree_and_nothing_else(pairs, root, expected):
    assert descendants(pairs, root) == expected


@pytest.mark.parametrize("text, expected", [
    pytest.param("  12\n456\n\n", [12, 456], id="rows-and-blanks"),
    pytest.param("PID\nabc\n7\n", [7], id="a-header-or-garbage-is-no-row"),
])
def test_the_pid_parser_takes_only_rows(text, expected):
    assert _pid_rows(text) == expected


def _fake_ps(rows):
    """A `subprocess.run` standing in for `ps` over `rows`, the
    (pid, real uid, effective uid) triples of one captured table: the same
    rows answer every argv, so a reader cannot slip between two live reads.
    `-U <uid>` selects by the real-uid column and `-u <uid>` by the
    effective one, the semantics procps and BSD document; every other
    argument is another selection — a dash flag or the bare BSD spelling
    procps takes equally, where `ax` selects the whole table just as `-ax`
    does — and procps ORs the selections, so any of them widens the answer
    to every row: `ps -A -U <uid>`, with or without the dash, prints the
    whole table, the misread the account-count pins. A process several
    selections claim is still listed once; an argv that selects nothing is
    answered with the whole table, as this harness always did."""
    def fake_run(argv, **_kw):
        columns = argv[argv.index("-o") + 1].replace("=", "").split(",")
        field = {"pid": 0, "ruid": 1, "uid": 2, "euid": 2}
        # argv[0] names the program, and the argument after -o, -U or -u
        # carries that flag's value: neither one is a selection.
        value = {argv.index("-o") + 1}
        selected, scoped = [], False
        for position, arg in enumerate(argv):
            if position == 0 or arg == "-o" or position in value:
                continue
            scoped = True
            if arg in ("-U", "-u"):
                column = 1 if arg == "-U" else 2
                value.add(position + 1)
                selected += [r for r in rows if r[column] == int(argv[position + 1])]
            else:
                selected += rows
        chosen = list(dict.fromkeys(selected)) if scoped else list(rows)
        out = "".join(" ".join(str(r[field[c]]) for c in columns) + "\n"
                      for r in chosen)
        return types.SimpleNamespace(returncode=0, stdout=out, stderr="")
    return fake_run


def test_the_account_count_asks_only_for_the_account(monkeypatch):
    """The reader that scopes with `-U` must not add a scope flag: ps ORs
    different selections, and `ps -A -U <uid>` — the shape this file's table
    reader uses for everything — printed the whole table for the account
    (measured 200 rows for 50 processes), reading every other account's
    processes as this one's storm. The pin: ONE captured full-table read
    answers both numbers — the expected count is its real-uid column, and
    the account reader runs against that same capture through the fake
    table — so the agreement is exact. The band this test carried (a fifth
    of the account's rows) scaled with this account's count while the
    turnover between its two live reads scaled with the whole runner: six
    ordinary process exits in a 212-row CI table reddened it at 34 against
    28 (GH-1322). Two live reads are two clocks; the counter and the
    counted code must share one sample."""
    rows = _pair_rows(_ps("pid=,ruid="))
    total = len(rows)
    mine = sum(1 for _, ruid in rows if ruid == os.getuid())
    if mine >= total:
        pytest.skip("every process here belongs to this account: the union "
                    "misread and the true count answer the same number")
    # The capture holds no effective-uid column; this pin is the scope flag,
    # and test_the_account_count_selects_by_real_uid owns the effective-uid
    # misread on a table built to discriminate it.
    monkeypatch.setattr(subprocess, "run",
                        _fake_ps([(pid, ruid, ruid) for pid, ruid in rows]))
    count = user_process_count()
    assert count == mine, (
        f"user_process_count said {count}; the table's own real-uid column "
        f"says {mine} of {total} — the reader is counting rows it did not ask "
        f"for")


def test_the_account_count_selects_by_real_uid(monkeypatch):
    """The fork charge (RLIMIT_NPROC / kern.maxprocperuid) is spent against
    the REAL uid, while `ps -u` selects by EFFECTIVE uid — the two counts
    differed on the review host (98 real vs 94 effective in one snapshot), and
    a probe on `-u` passes while the kernel is already refusing the charge.
    The fake table answers `-U` by the real-uid column and `-u` by the
    effective one, the semantics procps and BSD document; ten rows are this
    account's by real uid and only three by effective. A reader on `-u`
    answers 3 and hides the pressure; the count must be 10."""
    real = os.getuid()
    other = real + 1
    rows = [(1000 + i, real, real if i < 3 else other) for i in range(10)]
    monkeypatch.setattr(subprocess, "run", _fake_ps(rows))
    assert user_process_count() == 10, (
        "a reader answering the effective-uid count hides the processes that "
        "spend the real-uid fork charge")


# The detection witness. GH-919's lesson as REVIEW.md reads a "test that cannot
# fail": a counter nobody watched rise proves nothing. These children are real
# processes that do NOT exit on their own — the storm's shape — bounded to
# BURST_CHILDREN and reaped by their own parent, which closes their blocking
# pipe on TERM and waits for each one (the fake_adapter contract: whatever
# makes a child is what puts it away, even over a kill). And the parent notices
# the TEST's death on its own: an xdist timeout's thread method ends a worker
# with os._exit, which runs no finally (tests/conftest.py, #892), so the parent
# blocks on a pipe the worker holds as the only writer — worker gone, EOF
# arrives wherever the test's own code was, and the parent releases and reaps
# its children without being told.
BURST_CHILDREN = 40

BURST = """
import os, signal, sys
n, watch = int(sys.argv[1]), int(sys.argv[2])
r, w = os.pipe()
def stop(*_):
    os.close(w)                       # EOF: every child leaves on its own
    while True:
        try:
            os.wait()
        except ChildProcessError:
            break                     # every child reaped before this parent exits
    os._exit(0)
signal.signal(signal.SIGTERM, stop)   # installed before the forks: no orphan window
kids = []
for _ in range(n):
    pid = os.fork()
    if pid == 0:
        os.close(w)
        os.close(watch)               # hygiene: a child has no use for the watch;
        os.read(r, 1)                 # EOF on it would need the worker's WRITE end
        os._exit(0)                   # gone, which no burst process ever holds
    kids.append(pid)
os.close(r)
print(' '.join([str(os.getpid())] + [str(k) for k in kids]), flush=True)
os.read(watch, 1)                     # the worker's end: EOF when it exits, however abruptly
stop()
"""


QUIET_READS = 4


def _count_reads(pick, reads=QUIET_READS):
    """The account count across consecutive reads, `pick`ed to an extreme.

    One read is a snapshot of a table the rest of the machine keeps churning.
    A full-suite gate run — five concurrent suites and every xdist worker
    spawning shells — showed the witness red once beside healthy churn: a
    lone baseline caught another job's transient spike (or a lone during-read
    a dip), and the burst's margin over the threshold is one process. The
    extreme of a few reads is the closest the live table has to a steady
    number, and on a quiet host it equals the single read. The reads need no
    sleep between them: each is a full-table `ps`, tens of ms on a loaded
    machine — the measuring itself is the gap, no spelled-out budget.
    """
    seen = [user_process_count()]
    for _ in range(reads - 1):
        seen.append(user_process_count())
    return pick(seen)


def test_a_burst_of_children_that_never_exit_is_seen_rising_and_clearing():
    base = descendants(process_parent_pairs(), os.getpid())
    # The bar the burst must clear is the LOWEST quiet read of the account: a
    # spike from a concurrent job must not raise it against us.
    base_user = _count_reads(min)
    # The parent holds the READ end of `watch`; only this worker holds a write
    # end, so its exit — normal, terminated, or an os._exit that skips every
    # cleanup in this file — is EOF, and the burst puts itself away.
    watch_r, watch_w = os.pipe()
    proc = subprocess.Popen([sys.executable, "-c", BURST, str(BURST_CHILDREN), str(watch_r)],
                            stdout=subprocess.PIPE, text=True, pass_fds=(watch_r,))
    os.close(watch_r)                 # only the burst parent may hold it now
    observed = [int(word) for word in proc.stdout.readline().split()]
    try:
        assert observed, (
            "the burst parent died before naming its processes: nothing can be "
            "verified gone")
        wanted = len(base) + len(observed)  # the burst parent plus its children

        def risen():
            return len(descendants(process_parent_pairs(), os.getpid())) >= wanted

        assert wait_until(risen, HANG_TIMEOUT), (
            f"the tree counter never reached {wanted} after forking a bounded "
            f"burst: descendants are not counted and the live probes could never "
            f"see a fork storm")
        during = len(descendants(process_parent_pairs(), os.getpid()))
        # The HIGH read while the burst is provably alive: a dip from the
        # surrounding churn must not hide our own 41 processes.
        during_user = _count_reads(max)

        # The ACCOUNT verdict, asked through the live probe's own rule while
        # the storm it reads is provably on the table: with the cap injected
        # at the count actually measured it must answer red, naming that
        # count; under a far cap the same rule must answer None beside the
        # same burst. A witness of the verdict, not a copy of its threshold.
        assert len(descendants(process_parent_pairs(), os.getpid())) >= wanted, (
            "the burst stopped rising before the account verdict was asked: the "
            "verdict below would judge a table without it")
        message = account_pressure(during_user, during_user, USER_SHARE,
                                   "the injected cap")
        assert message and "GH-919" in message and str(during_user) in message, (
            f"the account verdict, asked while {len(observed)} burst processes were "
            f"alive with the cap injected at their live count, answered {message!r}")
        assert account_pressure(during_user, during_user * 4, USER_SHARE,
                                "a far cap") is None, (
            "the same account verdict under its share beside the same burst must "
            "answer None")

        # The run-tree check's OWN live read, run while the descendants exist —
        # the only moment they ever do. Over an injected cap it must name this
        # tree red and blame the burst parent's own subtree (worker isolation:
        # its widest child is this worker's child, not a sibling worker's);
        # under a far cap the same live read answers None beside the same burst.
        injected = during + 1
        message = run_tree_pressure(injected, RUN_SHARE, "the injected cap")
        assert message and "GH-919" in message and f"pid {proc.pid}" in message, (
            f"the live run-tree read, asked while {during} descendants were "
            f"alive over a threshold of {injected * RUN_SHARE:.1f}, answered: {message!r}")
        assert run_tree_pressure(int(during / RUN_SHARE) + BURST_CHILDREN,
                                 RUN_SHARE, "a far cap") is None, (
            "the same live read, under its share beside the same burst, must "
            "answer None")
    finally:
        if proc.poll() is None:
            proc.terminate()
        proc.wait(timeout=HANG_TIMEOUT)
        os.close(watch_w)

    # Cleanup is verified against the OBSERVED burst pids, not a shrinking
    # tree: a process reparented out of this tree when its parent died leaves
    # the tree quiet while still holding a slot of the table.
    def gone(pid):
        try:
            os.kill(pid, 0)
        except ProcessLookupError:
            return True
        return False

    assert wait_until(lambda: all(gone(pid) for pid in observed), HANG_TIMEOUT), diagnostic(
        f"a burst process outlived the burst: {observed} — still alive: "
        f"{[pid for pid in observed if not gone(pid)]}, the orphan shape GH-330 "
        f"is made of too")

    # The account counter saw the storm, judged only now that both sides are
    # quiet: the burst's HIGH read must beat the LOWEST quiet read either side
    # of it (the table trends while a gate runs, so the after-burst reading
    # belongs in the bar too) by the burst's own size. A counter that misses
    # processes outside its own tree — the GH-919 blindness this probe exists
    # to catch — moves 0 and fails here.
    base_after = _count_reads(min)
    assert during_user >= min(base_user, base_after) + BURST_CHILDREN, diagnostic(
        f"the account counter moved {during_user - min(base_user, base_after)} "
        f"processes for {len(observed)} provably-alive new ones: it could "
        f"never see the storm either")
    message = run_tree_pressure(during + 1, RUN_SHARE, "the burst's own cap")
    assert message is None, message


# The abrupt-death witness, portable to every host that runs the suite. The
# review's repro forced this shape on Linux (a forked worker os._exit-ing over a
# live burst, the burst found through prctl(PR_SET_CHILD_SUBREAPER) and
# /proc/self/task/*/children — both Linux-only, so on the macOS host that
# reviews this the repro command itself dies at its line 3, `dlsym prctl: symbol
# not found`, before it can read this file). The property it pins is not
# Linux-shaped, so the repo pins it without those two Linux handles: a WORKER
# starts the burst, sees every burst process alive, and then os._exit-s holding
# the watch's only write end — the xdist timeout's own verdict (conftest.py,
# #892), skipping every teardown in this file — and the cleanup is verified
# against the observed pids with kill-polls, which see a process however far it
# has been reparented.
ABRUPT_CHILDREN = 4

WORKER = """
import os, subprocess, sys
n, burst_src = int(sys.argv[1]), sys.argv[2]
watch_r, watch_w = os.pipe()                     # watch_w stays only in this worker
burst = subprocess.Popen([sys.executable, "-c", burst_src, str(n), str(watch_r)],
                         stdout=subprocess.PIPE, text=True,
                         pass_fds=(watch_r,))    # Popen closes every fd it is not
                                                 # given: an inheritable flag alone
                                                 # is overridden, and the burst would
                                                 # read a closed fd instead of the watch
os.close(watch_r)                                # the burst is its sole holder now
line = burst.stdout.readline()                   # the burst's own report of its pids
print(line.strip(), flush=True)                  # flushed: os._exit below flushes nothing
pids = [int(word) for word in line.split()]
if not pids:
    os._exit(18)                                 # the burst died before reporting
for pid in pids:
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        os._exit(17)                             # a burst process died on its own
os._exit(19)                                     # every burst process alive, mid-burst,
"""                                              # and this worker now dies the timeout's death


def test_the_burst_is_put_away_when_its_worker_dies_abruptly():
    """An xdist timeout ends its worker with os._exit, which runs no finally;
    a burst that only cleaned up in the test's teardown would outlive the
    worker forever (and a shrinking descendant tree could not see it: the
    reparenting takes it out of the tree while it keeps its slot of the
    table). Here the worker dies that death on purpose, over a live burst,
    and every process the burst reported must still be gone."""
    proc = subprocess.Popen([sys.executable, "-c", WORKER, str(ABRUPT_CHILDREN), BURST],
                            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    observed = [int(word) for word in proc.stdout.readline().split()]
    code = proc.wait(timeout=HANG_TIMEOUT)
    assert code == 19, (
        f"the worker left with {code} instead of os._exit over a live burst "
        f"(17: a burst process died on its own — the burst is not the shape "
        f"under test; 18: the burst died before reporting its pids)")
    assert observed, "the burst reported no pids: nothing can be verified gone"

    def gone(pid):
        try:
            os.kill(pid, 0)
        except ProcessLookupError:
            return True
        return False

    assert wait_until(lambda: all(gone(pid) for pid in observed), HANG_TIMEOUT), diagnostic(
        f"a burst process outlived its abruptly-dead worker: of the observed "
        f"{observed}, still alive: {[pid for pid in observed if not gone(pid)]} "
        f"— the owner did not notice the worker's exit, or failed to release "
        f"and reap")
    stderr = proc.stderr.read()  # every writer is gone now, so this read is EOF
    assert not stderr.strip(), (
        f"the burst failed on its own instead of blocking on the watch pipe "
        f"until the worker died (a closed watch fd reads EBADF, not EOF):\n"
        f"{stderr}")


# The run-tree watch (GH-919's second refusal): the in-test read above sees a
# worker's tree only while that one test runs, and a worker runs one test at a
# time — so a fork loop in ANY other test went unseen. Each worker therefore
# starts one watcher (tests/conftest.py, at its first test's setup) that reads
# the worker's OWN descendant tree every WATCH_INTERVAL while every test runs,
# its window open from before the test's first fixture to after its last. The
# watcher is its own process, outside the worker's tree: a test that patches
# subprocess.Popen.wait or os.killpg (cli_picker_test.py does both) cannot
# reach its reads, and it never counts itself. The worker starts as the only
# reader of its report pipe, so the worker's exit — an os._exit too (the xdist
# timeout's death, #892) — fails the watcher's next write and it leaves. That
# alone is not the worker's lifetime: a fork-without-exec child of the worker
# inherits the pipe's read end and outlives it, and the pipe then keeps a reader
# for as long as that child lives. The watcher therefore also asks the table
# whether the worker itself is still there, and leaves when it is not.
def worker_state(pid):
    """What `ps` says of the worker `pid`: its start time while it lives, ""
    when it is gone or a zombie nobody has reaped, None when the table could
    not be read (which says nothing about the worker)."""
    try:
        proc = subprocess.run(["ps", "-p", str(pid), "-o", "stat=,lstart="],
                              capture_output=True, text=True, timeout=HANG_TIMEOUT)
    except (OSError, subprocess.SubprocessError):
        return None
    fields = proc.stdout.split(None, 1)
    if not fields:
        return "" if proc.returncode == 1 else None   # no such pid: ps selected nothing
    if fields[0].startswith("Z"):
        return ""
    return fields[1].strip() if len(fields) > 1 else None


def worker_left(born, state):
    """True once the worker that started at `born` is gone: not in the table, a
    zombie, or another process under its pid (a different start time)."""
    if state is None:
        return False
    return state == "" or bool(born) and state != born


def watch_main(root, out, interval, limit, share):
    """The watcher process: every `interval`, one `<monotonic> <count>` line on
    `out` for `root`'s descendant tree (the widest children appended once the
    count is past `share` of `limit`), until the worker `root` is gone or
    nobody reads `out`."""
    signal.signal(signal.SIGINT, signal.SIG_IGN)  # ^C ends the worker; its exit ends this
    if os.fork():
        os._exit(0)                               # leave the worker's tree
    os.write(out, f"{os.getpid()}\n".encode())    # start() reads this line first
    os.set_blocking(out, False)
    born = worker_state(root)
    while True:
        if worker_left(born, worker_state(root)):
            os._exit(0)                           # the worker is gone; a child of it may
        started = time.monotonic()                # still hold the pipe, which is not its life
        try:
            pairs = process_parent_pairs()
            count = len(descendants(pairs, root))
            line = f"{started!r} {count}"
            if over_share(count, limit, share):
                line += f" {_widest_children(pairs, root=root)}"
        except Exception as exc:                  # a table that cannot be read is
            line = f"{started!r} error {exc!r}"   # a finding, never a silence
        try:
            os.write(out, (line.replace("\n", " ") + "\n").encode())
        except BlockingIOError:
            pass                                  # a full pipe drops a sample, never stalls
        except BrokenPipeError:
            os._exit(0)                           # the worker is gone, however it ended
        time.sleep(interval)


class RunTreeWatch:
    """The worker's side of the run-tree watch: start the watcher, open a
    window per test, and answer the window's verdict at the test's teardown."""

    def __init__(self, limit, share, source):
        self.limit, self.share, self.source = limit, share, source
        self.pid = None
        self.samples = []      # (started, count or None, detail) inside the open window
        self.gone = False
        self._partial = b""
        self._window = None    # (nodeid, monotonic start)
        self._told_gone = False

    def start(self):
        out_r, out_w = os.pipe()
        src = ("import sys; sys.path.insert(0, sys.argv[1]); import proc_pressure_test as p; "
               "p.watch_main(int(sys.argv[2]), int(sys.argv[3]), float(sys.argv[4]), "
               "int(sys.argv[5]), float(sys.argv[6]))")
        first = subprocess.Popen(
            [sys.executable, "-c", src, str(Path(__file__).resolve().parent),
             str(os.getpid()), str(out_w), repr(WATCH_INTERVAL), str(self.limit),
             repr(self.share)],
            stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL, pass_fds=(out_w,))  # holds no caller's pipe
        os.close(out_w)                           # the watcher holds the only write end
        self._out = out_r
        first.wait(timeout=HANG_TIMEOUT)          # it forks the watcher and leaves at once
        head = b""
        while not head.endswith(b"\n"):
            chunk = os.read(out_r, 1)
            if not chunk:
                raise RuntimeError(diagnostic("the run-tree watcher died before it started"))
            head += chunk
        self.pid = int(head)
        os.set_blocking(out_r, False)
        return self

    def read(self):
        """Every sample the watcher has sent since the window opened."""
        while not self.gone:
            try:
                chunk = os.read(self._out, 65536)
            except BlockingIOError:
                break
            if not chunk:
                self.gone = True
                break
            *lines, self._partial = (self._partial + chunk).split(b"\n")
            for raw in lines:
                started, count, detail = (raw.decode("utf-8", "replace") + "  ").split(" ", 2)
                detail = detail.strip()
                if self._window and float(started) >= self._window[1]:
                    self.samples.append((float(started),
                                         None if count == "error" else int(count), detail))
        return list(self.samples)

    def begin(self, test):
        self.read()                               # drop what belongs to no window
        self.samples = []
        self._window = (test, time.monotonic())

    def end(self):
        """None while every sample of the window sat at or under the share,
        else the GH-919 text naming the test that held the tree."""
        if self._window is None:
            return None                           # no window was opened: nothing to judge
        samples = self.read()
        test = self._window[0]
        self._window, self.samples = None, []
        for _, count, detail in samples:
            if count is None:
                return diagnostic(f"the run-tree watch could not read the process "
                                  f"table while {test} ran: {detail}")
        counted = [s for s in samples if s[1] is not None]
        if counted:
            _, count, widest = max(counted, key=lambda s: s[1])
            if over_share(count, self.limit, self.share):
                return (run_tree_message(count, self.limit, self.share, self.source, widest)
                        + f" — seen by the run-tree watch while {test} ran")
        if self.gone and not self._told_gone:
            self._told_gone = True
            return diagnostic(f"the run-tree watch died: {test} and every test after "
                              f"it in this worker ran unwatched")
        return None

    def stop(self):
        os.close(self._out)                       # the watcher's next write fails; it leaves


def _fed_watch():
    """A RunTreeWatch read from a pipe this test writes, no watcher started."""
    watch = RunTreeWatch(10, 0.5, "the test cap")
    watch._out, feed = os.pipe()
    os.set_blocking(watch._out, False)
    return watch, feed


def test_the_watch_window_judges_only_samples_taken_inside_it():
    """A sample the watcher started before the window opened (a previous
    test's tree, arriving late) is not this test's; one taken inside it is,
    and red past the share names GH-919 and the test; at the share is green."""
    watch, feed = _fed_watch()
    try:
        watch.begin("t.py::a")
        t0 = watch._window[1]
        os.write(feed, f"{t0 - 1!r} 9 pid 1 (9)\n{t0 + 1!r} 5\n".encode())
        assert watch.end() is None
        watch.begin("t.py::b")
        t0 = watch._window[1]
        os.write(feed, f"{t0 + 1!r} 6 pid 7 (6)\n".encode())
        message = watch.end()
        assert message and "GH-919" in message and "t.py::b" in message, message
        assert HARNESS_CAP in message, message
        assert "6 descendant processes" in message and "pid 7 (6)" in message, message
        watch.begin("t.py::c")
        t0 = watch._window[1]
        os.write(feed, f"{t0 + 1!r} error OSError(11, 'EAGAIN')\n".encode())
        message = watch.end()
        assert message and "could not read the process table" in message, message
        assert "t.py::c" in message and HARNESS_CAP in message, message
    finally:
        os.close(feed)
        os.close(watch._out)


def test_the_watch_says_once_when_its_watcher_died():
    watch, feed = _fed_watch()
    os.close(feed)                                # EOF: the watcher is gone
    try:
        watch.begin("t.py::a")
        message = watch.end()
        assert message and "watch died" in message and "t.py::a" in message, message
        assert HARNESS_CAP in message, message
        watch.begin("t.py::b")
        assert watch.end() is None
    finally:
        os.close(watch._out)


def test_a_watcher_that_never_starts_says_so(monkeypatch):
    """The interpreter that should fork the watcher exits at once without a
    word: start() refuses with the GH-919 diagnostic, never a silent None."""
    monkeypatch.setattr(sys, "executable", shutil.which("false"))
    watch = RunTreeWatch(10, 0.5, "the test cap")
    try:
        with pytest.raises(RuntimeError) as refused:
            watch.start()
        assert "died before it started" in str(refused.value), refused.value
        assert "GH-919" in str(refused.value), refused.value
        assert HARNESS_CAP in str(refused.value), refused.value
    finally:
        os.close(watch._out)


def test_every_gh919_message_goes_through_diagnostic():
    """A GH-919 failure written out by hand dropped the harness cap three times
    (#hive-repro-10d1c14f). Every string naming GH-919 that a return, raise,
    assert message, pytest.fail or pytest.exit carries, in this file and the
    conftest, must sit inside a diagnostic() call."""
    bare = []
    for path in (Path(__file__), Path(__file__).with_name("conftest.py")):
        tree = ast.parse(path.read_text())
        built = set()
        for node in ast.walk(tree):
            if (isinstance(node, ast.Call) and getattr(node.func, "id", None) == "diagnostic"
                    or isinstance(node, ast.FunctionDef) and node.name == "diagnostic"):
                built.update(id(inner) for inner in ast.walk(node))
        for node in ast.walk(tree):
            if isinstance(node, ast.Return):
                carried = [node.value]
            elif isinstance(node, ast.Raise):
                carried = [node.exc]
            elif isinstance(node, ast.Assert):
                carried = [node.msg]
            elif isinstance(node, ast.Call) and getattr(node.func, "attr", None) in ("fail", "exit"):
                carried = node.args + [k.value for k in node.keywords]
            else:
                continue
            for root in carried:
                for inner in ast.walk(root) if root is not None else ():
                    if (isinstance(inner, ast.Constant) and isinstance(inner.value, str)
                            and "GH-919" in inner.value and id(inner) not in built):
                        bare.append(f"{path.name}:{inner.lineno}")
    assert not bare, f"messages naming the incident built outside diagnostic(): {bare}"


def test_no_rc_test_patches_the_shared_time_module():
    """GH-982/GH-1002: a test scripts one module's clock only on that module's own
    name for `time` (_ScriptedTime, tests/support.py). Patching the process's own
    `time` module reaches every thread in the pytest worker: #982 convicted a
    shared `time.sleep` patch (a leaked poller's wake ran main()'s tick and spun
    it), and rc_hosts_test.py patched shared `time.time` at twelve sites, so
    every other thread that read the clock during those tests read the fake one.
    A test that scripts a module's clock patches that module's `time` with a
    proxy; the proxy's __getattr__ keeps the real module for every other caller.

    Either setattr spelling (bare and monkeypatch's), a target or name passed as
    a keyword, and monkeypatch's dotted-string target ("time.sleep", value) are
    read alike. Operands are bound the way MonkeyPatch.setattr binds them,
    positional then keyword, so a keyword operand cannot land in the wrong slot
    and a dotted target is any string target whose value was left unset."""
    shared_attrs = ("sleep", "time", "monotonic")
    params = ("target", "name", "value", "raising")   # MonkeyPatch.setattr's order; bare setattr shares the first three
    bad = []
    for name in ("rc_hosts_test.py", "rc_bridge_test.py"):
        tree = ast.parse(Path(__file__).with_name(name).read_text())
        for node in ast.walk(tree):
            if not isinstance(node, ast.Call):
                continue
            func = node.func
            if not (isinstance(func, ast.Attribute) and func.attr == "setattr"
                    or isinstance(func, ast.Name) and func.id == "setattr"):
                continue
            got = dict(zip(params, node.args))
            got.update((k.arg, k.value) for k in node.keywords if k.arg)
            target, attr = got.get("target"), got.get("name")
            if (isinstance(target, ast.Constant) and isinstance(target.value, str)
                    and "value" not in got):
                # dotted overload: setattr("time.sleep", fn) -- the second operand is the value
                bits = target.value.split(".")
                if len(bits) > 1 and bits[-2] == "time" and bits[-1] in shared_attrs:
                    bad.append(f"{name}:{node.lineno} ({bits[-1]})")
                continue
            if (isinstance(attr, ast.Constant) and attr.value in shared_attrs
                    and (isinstance(target, ast.Name) and target.id == "time"
                         or isinstance(target, ast.Attribute) and target.attr == "time")):
                bad.append(f"{name}:{node.lineno} ({attr.value})")
    assert not bad, (
        "the suite sets attributes on the shared time module: "
        f"{bad}. A leaked thread's wake then runs the test's sleep script, and every "
        "other thread that reads the clock reads the test's fake, so a driven main() "
        "can spin or stall on another test's pacing (#982, GH-1002). Patch the loaded "
        "module's own name for `time` with _ScriptedTime (tests/support.py) instead; "
        "its __getattr__ keeps the real module for every other caller.")


# The guard's own witness: each red line is a setattr spelling pytest really
# accepts, installed after the safe proxy on line 1, so the guard must name
# line 2 (and the attr it patched). Each green line is a proxy on a module's
# own name, or a name outside the guarded list, and must pass untouched.
_GUARDED_FILES = ("rc_hosts_test.py", "rc_bridge_test.py")
_GUARDED_ATTRS = ("sleep", "time", "monotonic")
_SAFE_PROXY = 'monkeypatch.setattr(m, "time", _ScriptedTime(m.time, None, lambda _: None))\n'
_SHARED_TIME_RED = (
    'monkeypatch.setattr("time.{a}", fn)',
    'monkeypatch.setattr("time.{a}", name=fn)',
    'monkeypatch.setattr(target="time.{a}", name=fn)',
    'monkeypatch.setattr("time.{a}", fn, raising=False)',
    'monkeypatch.setattr(target="time.{a}", name=fn, raising=False)',
    'monkeypatch.setattr("rc.time.{a}", fn)',
    'monkeypatch.setattr(time, "{a}", fn)',
    'monkeypatch.setattr(rc.time, "{a}", fn)',
    'monkeypatch.setattr(target=rc.time, name="{a}", value=fn)',
    'monkeypatch.setattr(rc.time, name="{a}", value=fn)',
    'setattr(time, "{a}", fn)',
)
_SHARED_TIME_GREEN = (
    'monkeypatch.setattr(rc, "time", proxy)',
    'monkeypatch.setattr(target=m, name="time", value=proxy)',
    'monkeypatch.setattr(m.subprocess, "run", fn)',
    'monkeypatch.setattr("rc.helper", fn)',
    'monkeypatch.setattr("time.strftime", fn)',
)


def _guard_over(tmp_path):
    """The real guard, rerun against synthetic files in `tmp_path`."""
    return types.FunctionType(test_no_rc_test_patches_the_shared_time_module.__code__,
                              {**globals(), "__file__": str(tmp_path / "proc_pressure_test.py")})


@pytest.mark.parametrize("call", _SHARED_TIME_RED)
def test_the_shared_time_guard_rejects_every_setattr_spelling(call, tmp_path):
    """Every spelling pytest's MonkeyPatch.setattr accepts for a shared time
    attribute (and bare setattr's) fails the guard, naming file, line and attr."""
    for filename in _GUARDED_FILES:
        for attr in _GUARDED_ATTRS:
            for name in _GUARDED_FILES:
                (tmp_path / name).write_text(_SAFE_PROXY)
            (tmp_path / filename).write_text(_SAFE_PROXY + call.format(a=attr) + "\n")
            with pytest.raises(AssertionError, match=rf"{filename}:2 \({attr}\)"):
                _guard_over(tmp_path)()


@pytest.mark.parametrize("line", (_SAFE_PROXY,) + _SHARED_TIME_GREEN)
def test_the_shared_time_guard_accepts_a_proxy_on_the_modules_own_name(line, tmp_path):
    """A proxy installed on the loaded module's own `time` name -- including the
    attr spelling "time" -- and every name outside the guarded list pass."""
    for filename in _GUARDED_FILES:
        (tmp_path / filename).write_text(line if line.endswith("\n") else line + "\n")
    _guard_over(tmp_path)()


def test_the_shared_time_guard_binds_operands_in_monkeypatchs_order():
    """The guard's positional order is MonkeyPatch.setattr's own, so a keyword
    operand cannot land in the wrong slot."""
    assert list(inspect.signature(pytest.MonkeyPatch.setattr).parameters)[1:] == [
        "target", "name", "value", "raising"]


# The watch's own witness: a real pytest run of a few tests, each holding live
# children that never exit on their own, with the threshold injected at 2.5
# processes (CCMORPH_PROC_RUN_SHARE) — the evaluator's replay. Each holding
# test waits until the watch has read the table twice with its children alive.
WATCHED_HELPERS = '''
import os, subprocess, sys
from pathlib import Path
from support import HANG_TIMEOUT, wait_until

HERE = Path(__file__).resolve().parent


def mark(name):
    (HERE / name).write_text(os.environ.get("PYTEST_XDIST_WORKER", "main"))


def marked(name):
    assert wait_until(lambda: (HERE / name).exists(), HANG_TIMEOUT), f"{name} never came"


def sampled(watch):
    before = len(watch.read())
    assert wait_until(lambda: len(watch.read()) >= before + 2 or watch.gone,
                      HANG_TIMEOUT), "the run-tree watch never read the table"
    assert not watch.gone, "the run-tree watch died"


def hold(n, watch, meanwhile=lambda: None):
    kids = [subprocess.Popen([sys.executable, "-c", "import sys; sys.stdin.read()"],
                             stdin=subprocess.PIPE) for _ in range(n)]
    try:
        sampled(watch)
        meanwhile()
        assert all(k.poll() is None for k in kids), "a held child left on its own"
    finally:
        for k in kids:
            k.stdin.close()
            k.wait(timeout=HANG_TIMEOUT)
'''

WATCHED_SERIAL = '''
from watched_helpers import hold


def test_quiet_before(run_tree_watch):
    hold(0, run_tree_watch)


def test_holding_three(run_tree_watch):
    hold(3, run_tree_watch)


def test_holding_two(run_tree_watch):
    hold(2, run_tree_watch)


def test_quiet_after(run_tree_watch):
    hold(0, run_tree_watch)
'''

WATCHED_HOLDER = '''
from watched_helpers import hold, mark, marked


def test_holder(run_tree_watch):
    hold(3, run_tree_watch, meanwhile=lambda: (mark("held"), marked("seen")))
'''

WATCHED_SIBLING = '''
from watched_helpers import mark, marked, sampled


def test_sibling(run_tree_watch):
    marked("held")
    sampled(run_tree_watch)
    mark("seen")
'''

WATCHED_ABRUPT = '''
import os
from watched_helpers import HERE, sampled


def test_the_worker_dies(run_tree_watch):
    sampled(run_tree_watch)
    (HERE / "watcher").write_text(str(run_tree_watch.pid))
    os._exit(23)
'''


# A module-scoped fixture holds three live children from ITS setup: the window
# must already be open when pytest builds the test's higher-scoped fixtures, or
# the tree it holds is nobody's.
WATCHED_FIXTURE = '''
import subprocess, sys

import pytest
from support import HANG_TIMEOUT
from watched_helpers import sampled


@pytest.fixture(scope="module")
def held(run_tree_watch):
    kids = [subprocess.Popen([sys.executable, "-c", "import sys; sys.stdin.read()"],
                             stdin=subprocess.PIPE) for _ in range(3)]
    try:
        sampled(run_tree_watch)
        yield kids
    finally:
        for k in kids:
            k.stdin.close()
            k.wait(timeout=HANG_TIMEOUT)


def test_the_user_of_the_held_children(held):
    assert all(k.poll() is None for k in held), "a held child left on its own"
'''

# The worker os._exit-s while a fork-without-exec child of it lives on: that
# child inherited the watcher's report pipe, so the pipe still has a reader.
WATCHED_LEFT_BEHIND = '''
import os
from watched_helpers import HERE, sampled


def test_the_worker_dies_and_leaves_a_child(run_tree_watch):
    sampled(run_tree_watch)
    hold = int(os.environ["WATCHED_HOLD_FD"])
    child = os.fork()
    if child == 0:
        null = os.open(os.devnull, os.O_RDWR)
        for fd in (0, 1, 2):
            os.dup2(null, fd)                     # holds none of the caller's capture pipes
        os.read(hold, 1)                          # lives until the test closes the write end
        os._exit(0)
    (HERE / "watcher").write_text(str(run_tree_watch.pid))
    (HERE / "child").write_text(str(child))
    os._exit(23)
'''


def _run_watched(tmp_path, files, *argv, pass_fds=(), extra_env=None):
    """Run `files` under a real pytest with this suite's conftest and the
    threshold at 2.5 processes; answer the run and {test: [(tag, text)]}."""
    limit, _source = _cap_or_skip()
    here = Path(__file__).resolve().parent
    shutil.copy(here / "conftest.py", tmp_path / "conftest.py")
    (tmp_path / "pytest.ini").write_text("[pytest]\n")
    (tmp_path / "watched_helpers.py").write_text(WATCHED_HELPERS)
    for name, text in files.items():
        (tmp_path / name).write_text(text)
    env = dict(os.environ, PYTHONPATH=str(here),
               CCMORPH_PROC_RUN_SHARE=repr(2.5 / limit),
               CCMORPH_PROC_WATCH_INTERVAL="0.1",
               CCMORPH_TEST_HANG_TIMEOUT=repr(HANG_TIMEOUT / 2))  # the inner run fails first
    env.update(extra_env or {})
    env.pop("PYTEST_ADDOPTS", None)
    report = tmp_path / "report.xml"
    proc = subprocess.run([sys.executable, "-m", "pytest", "-q", "-p", "no:cacheprovider",
                           f"--junitxml={report}", *argv, *files],
                          cwd=tmp_path, env=env, capture_output=True, text=True,
                          pass_fds=pass_fds, timeout=HANG_TIMEOUT)
    cases = {}
    if report.exists():
        for case in ET.parse(report).getroot().iter("testcase"):
            cases[case.get("name")] = [(e.tag, (e.get("message") or "") + (e.text or ""))
                                       for e in case]
    return proc, cases


def test_the_watch_names_the_test_whose_tree_crosses_while_it_runs(tmp_path):
    """The evaluator's replay, kept: a test that holds three live children
    over a 2.5-process threshold fails, named, though no probe runs in it;
    two children (under it) and the quiet tests either side stay green."""
    proc, cases = _run_watched(tmp_path, {"watched_test.py": WATCHED_SERIAL}, "-p", "no:xdist")
    out = proc.stdout[-3000:] + proc.stderr[-2000:]
    assert set(cases) == {"test_quiet_before", "test_holding_three",
                          "test_holding_two", "test_quiet_after"}, out
    red = cases["test_holding_three"]
    assert [tag for tag, _ in red] == ["error"], out
    assert "GH-919" in red[0][1] and "test_holding_three" in red[0][1], red
    assert "3 descendant processes" in red[0][1], red
    for name in ("test_quiet_before", "test_holding_two", "test_quiet_after"):
        assert cases[name] == [], (name, cases[name], out)
    assert proc.returncode == 1, out


def test_the_watch_never_weighs_a_sibling_workers_tree(tmp_path):
    """Two xdist workers at once: one holds three children while the other is
    read twice; only the holder is named."""
    pytest.importorskip("xdist")
    proc, cases = _run_watched(tmp_path, {"a_holder_test.py": WATCHED_HOLDER,
                                          "b_sibling_test.py": WATCHED_SIBLING},
                               "-n", "2", "--dist", "loadfile")
    out = proc.stdout[-3000:] + proc.stderr[-2000:]
    assert (tmp_path / "held").read_text() != (tmp_path / "seen").read_text(), (
        "holder and sibling ran in one worker: isolation was not exercised\n" + out)
    assert [tag for tag, _ in cases["test_holder"]] == ["error"], out
    assert "GH-919" in cases["test_holder"][0][1], cases
    assert cases["test_sibling"] == [], (cases["test_sibling"], out)


def test_the_watcher_leaves_with_a_worker_that_dies_abruptly(tmp_path):
    """The worker os._exit-s mid-test (the xdist timeout's death, which runs
    no teardown): the watcher it started must be gone too."""
    proc, _cases = _run_watched(tmp_path, {"abrupt_test.py": WATCHED_ABRUPT}, "-p", "no:xdist")
    assert proc.returncode == 23, proc.stdout[-2000:] + proc.stderr[-2000:]
    watcher = int((tmp_path / "watcher").read_text())

    def gone():
        try:
            os.kill(watcher, 0)
        except ProcessLookupError:
            return True
        return False

    assert wait_until(gone, HANG_TIMEOUT), diagnostic(
        f"the run-tree watcher {watcher} outlived its worker")


def test_the_watch_covers_the_setup_of_a_higher_scoped_fixture(tmp_path):
    """A module fixture that holds three live children from its setup is
    charged to the test that asked for it: the window opens before pytest
    builds that test's fixtures, not after the higher-scoped ones are made."""
    proc, cases = _run_watched(tmp_path, {"fixture_test.py": WATCHED_FIXTURE}, "-p", "no:xdist")
    out = proc.stdout[-3000:] + proc.stderr[-2000:]
    red = cases.get("test_the_user_of_the_held_children")
    assert red is not None, out
    assert [tag for tag, _ in red] == ["error"], out
    assert "GH-919" in red[0][1] and "test_the_user_of_the_held_children" in red[0][1], red
    assert "3 descendant processes" in red[0][1], red
    assert proc.returncode == 1, out


def test_the_watcher_leaves_with_a_worker_that_leaves_a_child_behind(tmp_path):
    """The worker os._exit-s with a forked child of its own still alive. That
    child inherited the report pipe's read end, so the pipe keeps a reader and
    its EOF never comes: the watcher must still leave with the WORKER, while the
    child lives on. (No capture and no faulthandler in the inner run: both dup
    the caller's pipes, which the child would then hold open.)"""
    hold_r, hold_w = os.pipe()
    child = None

    def alive(pid):
        try:
            os.kill(pid, 0)
        except ProcessLookupError:
            return False
        return True

    try:
        proc, _cases = _run_watched(tmp_path, {"left_test.py": WATCHED_LEFT_BEHIND},
                                    "-p", "no:xdist", "-p", "no:faulthandler", "-s",
                                    pass_fds=(hold_r,),
                                    extra_env={"WATCHED_HOLD_FD": str(hold_r)})
        assert proc.returncode == 23, proc.stdout[-2000:] + proc.stderr[-2000:]
        watcher = int((tmp_path / "watcher").read_text())
        child = int((tmp_path / "child").read_text())
        assert alive(child), "the child left with its worker: the shape under test is gone"
        assert wait_until(lambda: not alive(watcher), HANG_TIMEOUT), diagnostic(
            f"the run-tree watcher {watcher} outlived its worker while the worker's "
            f"child held its report pipe")
        assert alive(child), "the watcher left only because the child did"
    finally:
        os.close(hold_w)                          # the child's read ends: it leaves
        os.close(hold_r)
        if child is not None:
            wait_until(lambda: not alive(child), HANG_TIMEOUT)


# A teardown that ends in a skip or an exception stops pytest's teardown hook
# chain where it is raised, so a verdict ordered after the fixtures' teardown
# never ran and the window's samples were thrown away (#hive-repro-38948e07).
# The verdict must close the window however the teardown ended and stand beside
# that ending; an ending that asks pytest to stop the session stays one.
WATCHED_TEARDOWN = '''
import pytest
from watched_helpers import hold


@pytest.fixture
def skips_in_teardown():
    yield
    pytest.skip("fixture could not complete cleanup")


@pytest.fixture
def raises_in_teardown():
    yield
    raise RuntimeError("cleanup broke")


def test_holding_three_then_skipping(run_tree_watch, skips_in_teardown):
    hold(3, run_tree_watch)


def test_holding_three_then_raising(run_tree_watch, raises_in_teardown):
    hold(3, run_tree_watch)


def test_holding_two_then_skipping(run_tree_watch, skips_in_teardown):
    hold(2, run_tree_watch)


def test_quiet_after(run_tree_watch):
    hold(0, run_tree_watch)
'''

# The watch fed by the test itself: the table-read failure no live table will
# produce on demand, and a session-ending teardown. Cap 10 at a quarter: 2.5.
FED_PLUGIN = '''
import os
import proc_pressure_test as p

p.per_user_cap = lambda: (10, "the injected cap")
p.RUN_SHARE = 0.25


class FedWatch(p.RunTreeWatch):
    def start(self):
        self._out, self.feed = os.pipe()
        os.set_blocking(self._out, False)
        return self

    def stop(self):
        os.close(self.feed)
        super().stop()


p.RunTreeWatch = FedWatch
'''

FED_TEARDOWN = '''
import os, time
import pytest


def feed(watch, sample):
    os.write(watch.feed, f"{time.monotonic()!r} {sample}\\n".encode())


@pytest.fixture
def skips_in_teardown():
    yield
    pytest.skip("fixture could not complete cleanup")


@pytest.fixture
def exits_in_teardown():
    yield
    pytest.exit("the session was asked to stop", returncode=7)


def test_table_unread_then_skipping(run_tree_watch, skips_in_teardown):
    feed(run_tree_watch, "error OSError(11, 'EAGAIN')")


def test_quiet_after(run_tree_watch):
    feed(run_tree_watch, "0")


def test_holding_three_then_exiting(run_tree_watch, exits_in_teardown):
    feed(run_tree_watch, "3 pid 1 (3)")
'''

FED_INTERRUPT = '''
import os, time
import pytest


@pytest.fixture
def interrupted_in_teardown():
    yield
    raise KeyboardInterrupt


def test_holding_three_then_interrupted(run_tree_watch, interrupted_in_teardown):
    os.write(run_tree_watch.feed, f"{time.monotonic()!r} 3 pid 1 (3)\\n".encode())


def test_never_reached():
    pass
'''


def test_the_verdict_stands_beside_a_teardown_that_skips_or_raises(tmp_path):
    """Real children, real watcher: a test past the share whose fixture skips
    or raises in its teardown errors with GH-919 AND that skip or exception;
    under the share the teardown skip stays a skip; the next test is judged on
    its own window."""
    proc, cases = _run_watched(tmp_path, {"teardown_test.py": WATCHED_TEARDOWN},
                               "-p", "no:xdist")
    out = proc.stdout[-4000:] + proc.stderr[-2000:]
    for name, ending in (("test_holding_three_then_skipping", "fixture could not complete cleanup"),
                         ("test_holding_three_then_raising", "cleanup broke")):
        red = cases.get(name)
        assert red is not None and [tag for tag, _ in red] == ["error"], (name, red, out)
        text = red[0][1]
        assert "GH-919" in text and name in text and "3 descendant processes" in text, (name, text)
        assert ending in text, (f"{name}: the teardown's own ending was discarded", text)
    assert [tag for tag, _ in cases["test_holding_two_then_skipping"]] == ["skipped"], out
    assert cases["test_quiet_after"] == [], (cases["test_quiet_after"], out)
    assert proc.returncode == 1, out


def test_a_table_the_watch_cannot_read_is_reported_beside_a_teardown_skip(tmp_path):
    """The fed watch: a table-read failure is named beside a teardown skip, the
    test after it is green, and a teardown that calls pytest.exit over a tree
    past the share still ends the session with its own code (inside a group
    pytest would not see the stop) and with the GH-919 text in its reason."""
    (tmp_path / "fed_plugin.py").write_text(FED_PLUGIN)
    proc, cases = _run_watched(tmp_path, {"fed_test.py": FED_TEARDOWN},
                               "-p", "no:xdist", "-p", "fed_plugin")
    out = proc.stdout[-4000:] + proc.stderr[-2000:]
    red = cases.get("test_table_unread_then_skipping")
    assert red is not None and [tag for tag, _ in red] == ["error"], (red, out)
    assert "could not read the process table" in red[0][1], red
    assert "test_table_unread_then_skipping" in red[0][1], red
    assert "fixture could not complete cleanup" in red[0][1], red
    assert cases["test_quiet_after"] == [], (cases["test_quiet_after"], out)
    assert proc.returncode == 7, ("pytest.exit in a teardown no longer ended the session", out)
    assert "the session was asked to stop" in out and "GH-919" in out, out
    assert "test_holding_three_then_exiting" in out and "3 descendant processes" in out, out


def test_a_teardown_interrupted_by_ctrl_c_still_stops_the_run(tmp_path):
    """^C in a teardown over a tree past the share: the run stops as
    interrupted (exit 2, never green) and no later test runs; grouped with the
    verdict, pytest would read it as a teardown error and carry on."""
    (tmp_path / "fed_plugin.py").write_text(FED_PLUGIN)
    proc, cases = _run_watched(tmp_path, {"interrupt_test.py": FED_INTERRUPT},
                               "-p", "no:xdist", "-p", "fed_plugin")
    out = proc.stdout[-4000:] + proc.stderr[-2000:]
    assert proc.returncode == 2, out
    assert "test_holding_three_then_interrupted" in cases, (cases, out)
    assert "test_never_reached" not in cases, (cases, out)
