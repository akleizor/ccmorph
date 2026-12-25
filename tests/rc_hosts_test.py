"""ccmorph-rc-hosts: config parsing and the relaunch policy."""
import io
import json
import os
import re
import subprocess
import threading
import time
import types
import urllib.error
import urllib.parse
from pathlib import Path
from types import SimpleNamespace

import pytest

from support import (HANG_TIMEOUT, ScriptedPopen, _ScriptedTime, load_script, needs_loopback,
                     port_outside_the_ephemeral_pool, proxy_took)

SCRIPT = Path(__file__).resolve().parent.parent / "addons" / "remote-control" / "ccmorph-rc-hosts"


def load():
    return load_script(SCRIPT, "rc_hosts")


def rc_start_mark(pid):
    """The core's own `util rc-proc-started`, run as a command: the stamp's owner,
    so this test can name the mark it expects on the tree before #926, where
    rc-hosts does not re-export it -- the regression must fail on the published
    record, never on an AttributeError in its own fixture. The script's own
    proc_started() asks this same command; running it here keeps the fixture
    independent of the script under test."""
    core = Path(__file__).resolve().parents[1] / "libexec" / "ccmorph-core"
    if not core.exists():
        pytest.skip(f"{core} is not built: run `make shim` first")
    done = subprocess.run([str(core), "util", "rc-proc-started", str(pid)],
                          capture_output=True, text=True, timeout=HANG_TIMEOUT)
    return done.stdout.rstrip("\n") if done.returncode == 0 else None


@pytest.fixture(autouse=True)
def state_dir(tmp_path, monkeypatch):
    """A loaded module computes LOGS/EDGES/BUSY from CCMORPH_STATE_DIR at import;
    without this, every test reaching Host.start() wrote into ~/.config/ccmorph
    (issue #179: 505 pytest logs in the live .rc-bridge directory)."""
    monkeypatch.setenv("CCMORPH_STATE_DIR", str(tmp_path / "state"))


def test_one_route_line_serves_every_folder_and_a_folder_may_override(tmp_path):
    m = load()
    a, b = tmp_path / "a", tmp_path / "b"
    got = m.parse(f"# comment\nroute=profile\n{a}\n{b} route=ds   # own provider\n\n")
    assert got == {str(a): ("profile", ()), str(b): ("ds", ())}
    got = m.parse(f"route=profile\n{a} -- --session-id session_01X\n{b} route=ds -- -c\n")
    assert got == {str(a): ("profile", ("--session-id", "session_01X")), str(b): ("ds", ("-c",))}
    assert m.parse(f"{a}\n") == {}                      # no route anywhere: nothing to run


@pytest.mark.parametrize("line, kept", [
    pytest.param("{a}", True, id="bare-folder"),
    pytest.param("{a} -- --session-id session_01X", True, id="valued-pin"),
    pytest.param("{a} -- --continue", True, id="known-passthrough"),
    pytest.param("{a} -- --no-create-session-in-dir", True, id="unknown-passthrough"),
    pytest.param("{a} -- --session-id", False, id="valueless-pin-issue-342"),
    pytest.param("{a} -- --session-id  ", False, id="valueless-pin-trailing-space-issue-342"),
    pytest.param("{a} -- --session-id # note", False, id="valueless-pin-with-comment-issue-342"),
])
def test_only_a_pin_that_names_a_conversation_is_hosted(tmp_path, line, kept):
    """A valueless `--session-id` crashed Host construction with IndexError, out of
    main() at every config reload (issue #342). It may not be hosted unpinned
    either: the bridge treats any `--session-id` as a pin (`ccmorph-rc` skips
    keep_host for one), so an unpinned host would take worktree mode and git-init
    the folder. Args the line does carry still pass through unchanged."""
    m = load()
    a = tmp_path / "a"
    got = m.parse(f"route=gateway\n{line.format(a=a)}\n")
    assert bool(got) is kept
    if kept:                       # whatever was typed after `--` reaches the child as typed
        assert got[str(a)] == ("gateway", tuple(line.format(a=a).partition(" -- ")[2].split()))


@pytest.mark.parametrize("line, want", [
    pytest.param("{a} -- --session-id s1", [("{a}", "s1")], id="valued-pin"),
    pytest.param("{a} --session-id s1", [], id="pin-without-separator"),
    pytest.param("{a} -- --session-id", [], id="valueless-pin"),
    pytest.param("{a} -- --continue", [], id="not-a-pin"),
    pytest.param("{a}/.claude/worktrees/bridge-s1 -- --session-id s1", [], id="worktree-pin"),
])
def test_session_entries_lists_only_pins_that_name_a_conversation(tmp_path, line, want):
    """A pin line with no ` -- ` separator raised ValueError out of main()'s idle
    cleanup, and launchd restarted the supervisor into the same crash with every
    host (issue #388, same class as #342). The line names a conversation nowhere,
    so idle cleanup simply skips it, as parse() already did. A worktree pin
    parse() refuses (issue #416) is skipped the same way: no host ever ran it,
    so idle cleanup may not retire it."""
    m = load()
    a = tmp_path / "a"
    assert list(m.session_entries(line.format(a=a) + "\n")) == [(m.resolve(f.format(a=a)), s) for f, s in want]


def test_a_valueless_pin_does_not_take_the_supervisor_down(tmp_path, monkeypatch):
    """One malformed line must not stop the others (issue #342). Host construction
    raised IndexError out of main() at every config reload, so launchd restarted
    the supervisor into the same crash and every host -- the unrelated folder's
    included -- was stopped and restarted with it."""
    m = load()
    repo, bad = tmp_path / "repo", tmp_path / "bad"
    for d in (repo, bad):
        d.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gateway\n{repo}\n{bad} -- --session-id\n")
    started = []
    def start(self):
        if not self.session_id and not self.edge:   # as the real start() does
            self.ensure_repo()
        self.proc, self.started = FakeProc(), m.time.time()
        started.append(self.folder)
    run_main(m, monkeypatch, tmp_path, cfg, start)
    assert [f for f in started if f != str(m.EDGES.parent)] == [str(repo)]
    assert not (bad / ".git").exists()   # refused, never git-init'd a folder it was not asked to host


def test_a_pin_without_a_separator_does_not_take_the_supervisor_down(tmp_path, monkeypatch):
    """A pin line that carries no ` -- ` separator (`~/x --session-id abc`) raised
    ValueError out of main()'s idle cleanup, and launchd restarted the supervisor
    into the same crash with every host (issue #388, the #342 class). The idle
    cycle now runs on and the other folder still starts; `cleaned` proves the
    cleanup seam was reached, not skipped."""
    m = load()
    repo, bad = tmp_path / "repo", tmp_path / "bad"
    for d in (repo, bad):
        d.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gateway\n{repo}\n{bad} --session-id abc\n")
    clock = [1_000_000.0]
    started, cleaned = [], []

    def start(self):
        self.proc, self.started = FakeProc(), clock[0]
        started.append(self.folder)
    monkeypatch.setattr(m, "clean_archived",
                        lambda folders, now, lim, p, pinned: cleaned.append(folders))

    def sleep(_):
        clock[0] += m.IDLE_CHECK            # every sleep puts the idle check due again
        if len(cleaned) >= 2:
            raise SystemExit                # the supervisor outlived the idle seam
    run_main(m, monkeypatch, tmp_path, cfg, start, sleep, clock=clock)
    assert len(cleaned) >= 2
    assert cleaned[-1] == [str(repo), str(bad)]     # the bad line is an unpinned folder, no more
    assert [f for f in started if f != str(m.EDGES.parent)] == [str(repo), str(bad)]


READ_FAILURES = [   # the #340 window: a read that fails after a successful stat
    pytest.param(lambda: PermissionError(13, "injected read error after successful stat"),
                 id="permissions-pulled"),
    pytest.param(lambda: UnicodeDecodeError("utf-8", b"\xff", 0, 1, "invalid start byte"),
                 id="undecodable-bytes"),
]


def _unreadable_between(cfg, ticks, lo, hi, boom):
    """A read_text standing in for the window: cfg alone raises a fresh `boom()`
    while ticks[0] is in [lo, hi) -- the stat still succeeds, only the read
    fails. A factory, not a shared instance: an exception re-raised across ticks
    keeps every earlier frame in its __traceback__."""
    real = type(cfg).read_text

    def read_text(self, *a, **k):
        if lo <= ticks[0] < hi and self == cfg:
            raise boom()
        return real(self, *a, **k)

    return read_text


def _unwritable_between(cfg, ticks, lo, hi, boom):
    """The other half of the same window (issue #355): cfg alone refuses the
    rewrite with a fresh `boom()` while ticks[0] is in [lo, hi) -- a config that
    turned read-only at the moment of the retire, which reads back fine. The
    rewrite lands in one os.replace of a temp written beside cfg (#412), so
    that is where the refusal lands: the temp is taken out, cfg untouched."""
    real, target = os.replace, cfg.resolve()

    def replace(src, dst):
        if lo <= ticks[0] < hi and Path(dst) == target:
            raise boom()
        return real(src, dst)

    return replace


# The retire edit's two halves can each fail: the read it starts with, or the
# rewrite it ends with. Same factories as READ_FAILURES, so a fix that holds for
# one selection of the window's halves holds for the other. The rewrite lands
# in one os.replace (#412), so that half is injected at the replace.
EDIT_FAILURES = [pytest.param("read_text", p.values[0], id=p.id) for p in READ_FAILURES] + [
    pytest.param("replace", lambda: PermissionError(13, "injected write error"), id="write-refused"),
]


@pytest.mark.parametrize("boom", READ_FAILURES)
def test_an_unreadable_config_does_not_take_the_supervisor_down(tmp_path, monkeypatch, capsys, boom):
    """config.read_text() ran unguarded after a successful stat (issue #340): a
    config that had just changed but turned unreadable -- permissions pulled, or
    a write cut mid-byte -- raised out of main(), and launchd restarted the
    supervisor into the same crash, stopping and restarting every host. A failed
    read keeps the loaded folders running, and the mtime is committed only once
    the load succeeded, so the file restored readable is picked up even though
    its mtime never moved again (chmod restores no mtime)."""
    m = load()
    repo, added = tmp_path / "repo", tmp_path / "added"
    for d in (repo, added):
        d.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gateway\n{repo}\n")
    os.utime(cfg, (1_000_000, 1_000_000))   # fixed mtimes: no filesystem granularity decides this test
    started = []

    def start(self):
        self.proc, self.started = FakeProc(), m.time.time()
        started.append(self.folder)

    ticks, clock = [0], [1000.0]
    # ticks 2-4: the changed config is unreadable (stat still succeeds, only the
    # read fails); tick 5 on: readable again, the mtime where the change left it
    monkeypatch.setattr(type(cfg), "read_text", _unreadable_between(cfg, ticks, 2, 5, boom))

    def sleep(_):
        ticks[0] += 1
        clock[0] = 1000.0 + ticks[0] * m.TICK
        if ticks[0] == 2:      # the config changed, and turned unreadable at once
            cfg.write_text(f"route=gateway\n{repo}\n{added}\n")
            os.utime(cfg, (2_000_000, 2_000_000))
        if ticks[0] > 8:
            raise SystemExit

    run_main(m, monkeypatch, tmp_path, cfg, start, sleep=sleep, clock=clock)
    assert [f for f in started if f != str(m.EDGES.parent)] == [str(repo), str(added)]
    assert "config not read" in capsys.readouterr().out


@pytest.mark.parametrize("blackout", [False, True],
                         ids=["readable", "unreadable-after-our-write"])
def test_our_own_retire_edit_is_not_read_as_a_config_change(tmp_path, monkeypatch, capsys, blackout):
    """The retire paths rewrite the config themselves; that rewrite must not act
    as an operator's change (found by review of #340). A folder with a bare line
    shadowed by a pinned line used to stay unhosted once the pin's line was
    retired; reloading our own edit launched an unpinned host for the shadowed
    line -- and stopped the edge for a tick -- with no external change at all.
    A successful edit commits the observed mtime, so the next tick does not
    reload it -- and the acknowledgement must not depend on reading the file
    back: a config that turns unreadable right after our own write (review
    round on the merge-gate head) left the edit unacknowledged, and recovery
    read it as an operator's change."""
    m = load()
    f = tmp_path / "repo"
    f.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gateway\n{f}\n{f} -- --session-id session_01X\n")  # the pin shadows the bare line
    os.utime(cfg, (1_000_000, 1_000_000))   # a fixed mtime: no filesystem granularity decides this test
    monkeypatch.setattr(m.Path, "home", staticmethod(lambda: tmp_path))  # project_dir stays in tmp
    monkeypatch.setattr(m, "account_token", lambda: "tok")   # the idle check's purge pass
    monkeypatch.setattr(m, "sessions", lambda token, status: [])
    monkeypatch.setattr(m.os, "killpg", lambda pid, sig: None)  # a retire may stop hosts; no real signal
    started = []
    pinned = {}               # the pinned Host, once start() has run for it

    def start(self):
        self.proc, self.started = DyingProc(), m.time.time()
        started.append(self.folder)
        if self.session_id:
            pinned["h"] = self

    clock, ticks = [1000.0], [0]
    if blackout:
        wrote = []         # the ticks our own retire edits landed on
        real_read, real_replace = type(cfg).read_text, os.replace
        target = cfg.resolve()

        def replace(src, dst):
            r = real_replace(src, dst)
            if Path(dst) == target:
                wrote.append(ticks[0])
            return r

        def read_text(self, *a, **k):
            # the #340 window turned on our own write: the rest of that tick and
            # the next cannot read the config back (the stat still succeeds)
            if self == cfg and wrote and ticks[0] <= wrote[-1] + 1:
                raise PermissionError(13, "injected read error after successful stat")
            return real_read(self, *a, **k)

        monkeypatch.setattr(m.os, "replace", replace)
        monkeypatch.setattr(type(cfg), "read_text", read_text)

    def sleep(_):
        ticks[0] += 1
        clock[0] += m.TICK
        if ticks[0] == 2:      # the pinned bridge exits; its session log names the archive
            pinned["h"].proc.rc = 0
            d = pinned["h"].debugfile
            d.with_name(d.stem + "-cse_01X.log").write_text(
                "session_not_active (409): the conversation was archived")
        if ticks[0] == 4:      # past IDLE_CHECK and idle_days: the line is retired
            clock[0] += 100_000
        if ticks[0] > 12:
            raise SystemExit

    run_main(m, monkeypatch, tmp_path, cfg, start, sleep=sleep, clock=clock)
    assert started == [str(m.EDGES.parent), str(f)]   # the pin once; never an unpinned host
    out = capsys.readouterr().out
    assert out.count("config:") == 1                  # only the first load: our edits reload nothing
    assert "# idle-retired" in cfg.read_text()        # the retire did happen (not vacuously green)


@pytest.mark.parametrize("method, boom", EDIT_FAILURES)
def test_a_failed_retire_edit_neither_stops_the_supervisor_nor_unarchives(
        tmp_path, monkeypatch, capsys, method, boom):
    """The retire paths edit the config from inside main()'s loop, and that edit
    read and rewrote the config unguarded too: the #340 window at the edit_config
    call also exited main() (found by the merge gate). The edit is logged and
    skipped, and the supervisor keeps running the other hosts through their
    restarts -- but the skipped edit leaves the pinned line active-looking in the
    file, so the next reload hosts that folder again and restarts the
    conversation that was archived, un-archiving it: an operator touch inside the
    window is enough (#355). The retire now stands until its marker is in the
    file: the folder is not re-hosted on a reload the window let through, and the
    marker write is retried on later ticks until it lands."""
    m = load()
    repo, a, b = tmp_path / "repo", tmp_path / "a", tmp_path / "b"
    for d in (repo, a, b):
        d.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=profile\n{repo}\n{a} -- --session-id session_01AAA\n"
                   f"{b} -- --session-id session_01BBB\n")
    os.utime(cfg, (1_000_000, 1_000_000))
    monkeypatch.setattr(m.os, "killpg", lambda pid, sig: None)  # a retire may stop hosts
    started = []
    procs = {}

    def start(self):
        self.proc, self.started = DyingProc(), m.time.time()
        procs[self.folder] = self
        started.append(self.folder)

    ticks, clock = [0], [1000.0]
    # ticks 4-8: every host is up, the bridges exit, the config fails exactly
    # when the retire path edits it, and an operator touch lands mid-window
    if method == "read_text":   # the read half of the window
        monkeypatch.setattr(type(cfg), method, _unreadable_between(cfg, ticks, 4, 9, boom))
    else:                       # the rewrite half: one os.replace now (#412)
        monkeypatch.setattr(m.os, method, _unwritable_between(cfg, ticks, 4, 9, boom))

    def sleep(_):
        ticks[0] += 1
        clock[0] = 1000.0 + ticks[0] * m.TICK
        if ticks[0] == 4:      # every bridge exits rc=0; a's session log names the archive
            for f in (repo, a, b):
                procs[str(f)].proc.rc = 0
            d = procs[str(a)].debugfile
            d.with_name(d.stem + "-cse_01AAA.log").write_text(
                "session_not_active (409): the conversation was archived")
        if ticks[0] == 7:      # the operator touches the file: the load still fails, or
            os.utime(cfg, (3_000_000, 3_000_000))   # a's marker never landed, so a reload
        if ticks[0] > 14:                          # lists a again and restarts it
            raise SystemExit

    run_main(m, monkeypatch, tmp_path, cfg, start, sleep=sleep, clock=clock)
    assert started.count(str(a)) == 1            # retired: never restarted, marker or no
    assert started.count(str(repo)) == 2         # the others ride out the window
    assert started.count(str(b)) == 2
    out = capsys.readouterr().out
    assert "archived or expired; bridge retired" in out   # the retire did happen
    assert "config not edited" in out                     # the failed edit, logged not fatal
    assert f"archived={a}" in cfg.read_text()             # and retried until it landed


def test_a_config_rewrite_that_fails_mid_replace_leaves_the_file_it_had(
        tmp_path, monkeypatch, capsys):
    """GH-412: edit_config() rewrote the config with Path.write_text(), which
    truncates the file on open and then writes -- a write that failed after the
    truncate (disk full, an I/O error) left the config empty or cut short, and
    the next reload stopped every host it listed. The rewrite now lands in one
    os.replace of a temp file written beside the config: the moment the replace
    fails, the config still holds exactly what it held, and the half-done temp
    is taken out with the failure."""
    m = load()
    folder = tmp_path / "repo"
    folder.mkdir()
    f = m.resolve(str(folder))
    cfg = tmp_path / "rc-hosts"
    before = f"route=profile\n{f} -- --session-id session_01X\n"
    cfg.write_text(before)
    cfg_here, real_replace, faults = cfg.resolve(), m.os.replace, [1]

    def replace(src, dst):   # the rewrite's one landing step, refused once
        if Path(dst) == cfg_here and faults:
            faults.pop()
            raise OSError(28, "injected replace error: no space left on device")
        return real_replace(src, dst)

    monkeypatch.setattr(m.os, "replace", replace)

    assert m.edit_config(cfg, f, "session_01X", loaded=before) is None   # did not land
    assert cfg.read_text() == before      # the previous content, byte for byte
    assert sorted(p.name for p in cfg.parent.iterdir()) == ["rc-hosts", "repo"]  # no temp left
    assert "config not edited" in capsys.readouterr().out

    assert m.edit_config(cfg, f, "session_01X", loaded=before) is not None  # not vacuous:
    assert "# idle-retired" in cfg.read_text()   # the same edit lands once the replace can


def test_the_rewrite_keeps_a_symlinked_config_its_link_and_its_mode(tmp_path):
    """GH-412: the one-step rewrite os.replace()s a temp file over the config
    path -- which, for a config the operator symlinked into place, would replace
    the link itself and leave the real file stale, silently unmoved by every
    later edit. The temp is written and replaced beside the *resolved* config,
    with the mode the config had; the link keeps pointing at the file the
    supervisor edits."""
    m = load()
    folder = tmp_path / "repo"
    folder.mkdir()
    f = m.resolve(str(folder))
    real = tmp_path / "real-hosts"
    real.write_text(f"route=profile\n{f} -- --session-id session_01X\n")
    cfg = tmp_path / "rc-hosts"
    cfg.symlink_to(real)
    os.chmod(real, 0o640)   # the mode the operator set survives the rewrite

    assert m.edit_config(cfg, f, "session_01X", loaded=real.read_text()) is not None
    assert cfg.is_symlink()                        # the link itself was not replaced
    assert "# idle-retired" in real.read_text()    # the edit landed in the linked file
    assert real.stat().st_mode & 0o777 == 0o640


def _unreadable_once(cfg, window, boom):
    """A read_text standing in for the shortest #340 window: cfg alone raises a
    fresh `boom()` for the single read while `window[0]` is armed, then the
    operator restores readability -- a later read in the same tick succeeds."""
    real = type(cfg).read_text

    def read_text(self, *a, **k):
        if self == cfg and window[0]:
            window[0] = False
            raise boom()
        return real(self, *a, **k)

    return read_text


def test_a_retire_edit_does_not_acknowledge_a_config_it_never_loaded(tmp_path, monkeypatch, capsys):
    """The retire acknowledgement commits the edit's (text, mtime) as already
    loaded (review round 3 of #340's rebase): valid only while what edit_config
    read is the configuration the hosts are running. An operator change that
    landed during an unreadable window left the reload pending; the retire edit
    of that same tick then read -- and rewrote -- the changed file. Carrying that
    edit's text (it was never acked) handed the second retire in the same tick a
    file equal to what the loop carried, so *its* edit acknowledged: the
    operator's change was committed as loaded, the pending reload was swallowed,
    and the added folder never started (review of the #355 landing). Two pinned
    bridges is the smallest shape of it: the first edit only has to leave the
    caller holding the changed file."""
    m = load()
    repo, a, c, b = (tmp_path / n for n in ("repo", "a", "c", "b"))
    for d in (repo, a, c, b):
        d.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gateway\n{repo}\n{a} -- --session-id session_01AAA\n"
                   f"{c} -- --session-id session_01CCC\n")
    os.utime(cfg, (1_000_000, 1_000_000))   # a fixed mtime: no filesystem granularity decides this test
    monkeypatch.setattr(m.os, "killpg", lambda pid, sig: None)  # a retire may stop hosts
    started = []
    pinned = {}               # the pinned Hosts, keyed by folder, once start() has run

    def start(self):
        self.proc, self.started = DyingProc(), m.time.time()
        started.append(self.folder)
        if self.session_id:
            pinned[self.folder] = self

    ticks, clock, window = [0], [1000.0], [False]

    def sleep(_):
        ticks[0] += 1
        clock[0] = 1000.0 + ticks[0] * m.TICK
        if ticks[0] == 4:      # the operator adds a folder; both pinned bridges exit archived
            cfg.write_text(f"route=gateway\n{repo}\n{a} -- --session-id session_01AAA\n"
                           f"{c} -- --session-id session_01CCC\n{b}\n")
            os.utime(cfg, (2_000_000, 2_000_000))
            window[0] = True   # and pulls readability until the next read has failed once
            for folder, sid in ((a, "01AAA"), (c, "01CCC")):
                pinned[str(folder)].proc.rc = 0
                d = pinned[str(folder)].debugfile
                d.with_name(f"{d.stem}-cse_{sid}.log").write_text(
                    "session_not_active (409): the conversation was archived")
        if ticks[0] > 8:
            raise SystemExit

    # tick 5: the reload's read fails (the window), then both retire edits read --
    # and rewrite -- the changed file; neither may count as already loaded
    monkeypatch.setattr(type(cfg), "read_text",
                        _unreadable_once(cfg, window, lambda: PermissionError(
                            13, "injected read error after successful stat")))

    run_main(m, monkeypatch, tmp_path, cfg, start, sleep=sleep, clock=clock)
    assert [f for f in started if f != str(m.EDGES.parent)] == \
        [str(repo), str(a), str(c), str(b)]     # b last: the reload happened after the retires
    out = capsys.readouterr().out
    assert "config not read" in out             # the reload really failed first
    assert out.count("config:") == 2            # ...and was retried, not swallowed
    text = cfg.read_text()
    assert f"archived={a}" in text and f"archived={c}" in text  # both retires did happen


def test_the_idle_purge_does_not_run_under_a_config_it_never_loaded(tmp_path, monkeypatch, capsys):
    """The destructive idle pass must wait for the config it will apply (review
    round 2 on the rebase): a reload that failed, or a retire edit that landed
    on changed content, leaves `text` at the last loaded config while the file
    holds the operator's new one -- purging then deleted a ten-day-old session
    under the stale seven-day default although `purge_days=30` sat on disk, and
    a delete cannot be undone. The pass is deferred until a reload has landed;
    then it runs with the operator's settings, and the session survives."""
    import json
    m = load()
    repo, a = tmp_path / "repo", tmp_path / "a"
    for d in (repo, a):
        d.mkdir()
    (repo / ".claude").mkdir()
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gateway\n{repo}\n{a} -- --session-id session_01AAA\n")
    os.utime(cfg, (1_000_000, 1_000_000))   # a fixed mtime: no filesystem granularity decides this test
    monkeypatch.setattr(m.Path, "home", staticmethod(lambda: tmp_path))  # project_dir stays in tmp
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    monkeypatch.setattr(m.os, "killpg", lambda pid, sig: None)  # a retire may stop hosts
    base = m.stamp("2026-10-20T12:00:00Z")   # a fake now: the session below is ten days archived
    archived = [{"id": "cse_01OLD", "environment_id": "env_01R", "updated_at": "2026-10-10T12:00:00Z",
                 "environment_kind": "bridge"}]
    monkeypatch.setattr(m, "sessions", lambda token, status: archived if status == "archived" else [])
    deleted = []
    monkeypatch.setattr(m, "api", lambda method, path, token, body=None:
                        deleted.append(path) or {})   # the purge's DELETE, recorded not sent
    started = []
    pinned = {}               # the pinned Host, once start() has run for it

    def start(self):
        self.proc, self.started = DyingProc(), m.time.time()
        started.append(self.folder)
        if self.session_id:
            pinned["h"] = self

    ticks, clock, window = [0], [base], [False]

    def sleep(_):
        ticks[0] += 1
        clock[0] += m.TICK
        if ticks[0] == 4:      # the operator demands 30-day retention, pulls readability for
            clock[0] += 100_000   # one read, and the pinned bridge exits archived
            cfg.write_text(f"route=gateway\n{repo}\n{a} -- --session-id session_01AAA\npurge_days=30\n")
            os.utime(cfg, (2_000_000, 2_000_000))
            window[0] = True
            pinned["h"].proc.rc = 0
            d = pinned["h"].debugfile
            d.with_name(d.stem + "-cse_01AAA.log").write_text(
                "session_not_active (409): the conversation was archived")
        if ticks[0] == 6:      # past IDLE_CHECK again: the deferred pass must run, on the loaded config
            clock[0] += 1_200
        if ticks[0] > 9:
            raise SystemExit

    # tick 5: the reload's read fails (the window); the retire edit reads the
    # changed, restored file -- unacknowledged, so `text` stays stale all tick
    monkeypatch.setattr(type(cfg), "read_text",
                        _unreadable_once(cfg, window, lambda: PermissionError(
                            13, "injected read error after successful stat")))

    run_main(m, monkeypatch, tmp_path, cfg, start, sleep=sleep, clock=clock)
    out = capsys.readouterr().out
    assert deleted == []                       # ten days old: kept, the loaded 30 days say
    assert "# idle-retired" in cfg.read_text() # the deferred pass did run after the reload
    assert "config not read" in out            # the premise held: the reload failed first
    assert "config edited but changed" in out  # ...and the retire edit was left unacknowledged


@pytest.mark.parametrize("where", ["archived-bridge", "idle-retired"])
def test_an_operator_edit_saved_with_a_self_edit_is_still_loaded(tmp_path, monkeypatch, capsys, where):
    """GH-357: no read fails here -- the operator saved the config in the tick
    that the supervisor also edited it, so the window test above is a different
    path. The edit reads their changed text and rewrites it: an edit on content
    the hosts never loaded. Acknowledging it commits their mtime as applied and
    swallows the reload that was already due, so the folder they added never
    starts. Neither self-edit site -- a bridge that exited archived, the idle
    pass -- may acknowledge it."""
    m = load()
    repo, a, b = tmp_path / "repo", tmp_path / "a", tmp_path / "b"
    for d in (repo, a, b):
        d.mkdir()
    marker = f"archived={a}\n" if where == "idle-retired" else ""
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gateway\n{repo}\n{a} -- --session-id session_01AAA\n{marker}")
    os.utime(cfg, (1_000_000, 1_000_000))   # a fixed mtime: no filesystem granularity decides this test
    monkeypatch.setattr(m.Path, "home", staticmethod(lambda: tmp_path))  # project_dir stays in tmp
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    monkeypatch.setattr(m, "sessions", lambda token, status: [])
    monkeypatch.setattr(m.os, "killpg", lambda pid, sig: None)  # a retire may stop hosts
    monkeypatch.setattr(m, "IDLE_CHECK", 0)                     # the idle pass is due every tick
    started = []
    pinned = {}               # the pinned Host, once start() has run for it

    def start(self):
        self.proc, self.started = DyingProc(), m.time.time()
        started.append(self.folder)
        if self.session_id:
            pinned["h"] = self

    ticks, clock, saved = [0], [200_000.0], [False]
    real_edit = m.edit_config

    def edit(config, folder, sid=None, **kw):
        if config == cfg and not saved[0]:   # the operator saves, with the supervisor's edit
            saved[0] = True
            config.write_text(config.read_text() + f"{b}\n")
        return real_edit(config, folder, sid, **kw)

    monkeypatch.setattr(m, "edit_config", edit)

    def sleep(_):
        ticks[0] += 1
        clock[0] += m.TICK
        if ticks[0] == 4 and where == "archived-bridge":   # the pinned bridge exits archived
            pinned["h"].proc.rc = 0
            d = pinned["h"].debugfile
            d.with_name(d.stem + "-cse_01AAA.log").write_text(
                "session_not_active (409): the conversation was archived")
        if ticks[0] > 8:
            raise SystemExit

    run_main(m, monkeypatch, tmp_path, cfg, start, sleep=sleep, clock=clock)
    assert saved[0]        # the premise held: a self-edit ran, so the operator's save landed with it
    # the idle pass retires `a`'s line in the tick it first runs, before that
    # host's turn to start: `b` -- the folder the operator added -- is what must host
    expected = [str(repo), str(b)] if where == "idle-retired" else [str(repo), str(a), str(b)]
    assert [f for f in started if f != str(m.EDGES.parent)] == expected
    out = capsys.readouterr().out
    assert out.count("config:") == 2            # the operator's change was reloaded, not swallowed
    assert str(b) in cfg.read_text()            # and their line survived the edit (not vacuous)


def test_a_worktree_session_is_never_pinned(tmp_path):
    """Pinning a worktree session hijacked its repo's host row in the app (2026-10-10)."""
    m = load()
    wt = tmp_path / "repo" / ".claude" / "worktrees" / "bridge-cse_01X"
    got = m.parse(f"route=profile\n{tmp_path / 'repo'}\n{wt} -- --session-id session_01X\n")
    assert got == {str(tmp_path / "repo"): ("profile", ())}


@pytest.mark.parametrize("line", [
    "a\x00b -- --session-id session_01X",
    "archived=a\x00b",
], ids=["nul-pin-issue-414", "nul-archived-issue-414"])
def test_a_line_whose_path_cannot_be_resolved_is_skipped_not_fatal(tmp_path, line):
    """GH-414: resolve() raises for a path it cannot canonicalise (an embedded
    NUL byte, the one form every python rejects), and parse() called it bare on
    every folder and archived= line -- one such line crashed the supervisor at
    every config reload. The line is skipped; the other folders keep their
    hosts."""
    m = load()
    a = tmp_path / "a"
    got = m.parse(f"route=gateway\n{a}\n{line}\n")
    assert got == {str(a): ("gateway", ())}


@pytest.mark.parametrize("boom", [
    RuntimeError("Symlink loop from /private/tmp/self"),   # pythons <= 3.12, the system 3.9 included
    OSError("Too many levels of symbolic links"),
], ids=["symlink-loop-issue-414", "oserror-issue-414"])
def test_resolve_answers_none_for_what_path_resolve_raises(monkeypatch, boom):
    """GH-414: on the system python 3.9 that runs the supervisor, and up to
    3.12, resolving a symlink loop raises RuntimeError -- the form the issue
    verified; newer pythons return the loop path instead, so the exception is
    injected by replacing the module's own Path. Whatever Path.resolve raises
    for a path it cannot canonicalise, resolve() answers None and the config
    readers skip the line, instead of taking the supervisor down."""
    m = load()

    class UnresolvablePath:
        def __init__(self, path):
            self.path = path

        def resolve(self):
            raise boom
    monkeypatch.setattr(m, "Path", UnresolvablePath)
    assert m.resolve("/tmp/self/x") is None


def test_an_archived_worktree_pin_is_not_retired_by_idle_cleanup(tmp_path, monkeypatch):
    """parse() refuses a worktree pin (it would take over its repo's host), but
    session_entries() still yielded the pair, so main()'s idle cleanup deleted a
    host row and commented the line out for a session no host ever ran (issue
    #416). The pin rule now lives in one place and both readers apply it, so a
    refused pin is never listed and never retired, while a hosted archived pin
    in the same cycle still is: that is what the list is for."""
    m = load()
    repo = tmp_path / "repo"
    repo.mkdir()
    wt = repo / ".claude" / "worktrees" / "bridge-cse_01X"
    bridge = tmp_path / "bridge"   # a hosted pin, archived and idle: retired as before
    bridge.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=profile\n{repo}\n{wt} -- --session-id cse_01X\n"
                   f"archived={wt}\n{bridge} -- --session-id ses_01X\narchived={bridge}\n")
    clock = [1_000_000.0]
    cleaned, deleted = [], []

    def start(self):
        self.proc, self.started = FakeProc(), clock[0]

    monkeypatch.setattr(m, "clean_archived",
                        lambda folders, now, lim, p, pinned: cleaned.append(folders))
    monkeypatch.setattr(m, "last_activity", lambda folder: 0.0)      # idle past any limit

    def delete(h):                   # settled, as the server's record answering would be
        deleted.append(h.folder)
        return True
    monkeypatch.setattr(m, "delete_host", delete)

    def sleep(_):
        clock[0] += m.IDLE_CHECK            # every sleep puts the idle check due again
        if len(cleaned) >= 2:
            raise SystemExit                # the idle seam ran twice and stayed clean
    run_main(m, monkeypatch, tmp_path, cfg, start, sleep, clock=clock)
    assert len(cleaned) >= 2                # the cleanup cycle ran, was not skipped
    assert deleted == [str(bridge)]         # only the hosted pin's row is deleted
    text = cfg.read_text()
    active = [l.split("#", 1)[0].strip() for l in text.splitlines()]
    assert f"{wt} -- --session-id cse_01X" in active   # never hosted: line left alone
    assert f"archived={wt}" in active       # its marker is left for the app-side retire path
    assert f"{bridge} -- --session-id ses_01X" not in active and f"archived={bridge}" not in active
    assert f": {bridge} -- --session-id ses_01X" in text and text.count("idle-retired") == 1


class FakeProc:
    def __init__(self, rc=None):
        self.rc, self.pid = rc, 1

    def poll(self):
        return self.rc


def run_main(m, monkeypatch, tmp_path, cfg, start, sleep=None,
             edge_ready=lambda route: True, clock=None, args=None, logs=True,
             profile_tiers=lambda route: {}, exits=True):
    """Drive m.main() over cfg until the scripted sleep raises SystemExit: logs
    under tmp_path, Host.start faked by `start`, the clock read from `clock`
    when given. `args` replaces the `--config` argument list main() gets.
    Without a `sleep`, main() stops on its fifth sleep. `logs=False` leaves
    tmp_path/logs absent: a fresh state dir whose first reload reaches the
    switch bring-up before any Host.start created LOGS (issue #596).
    `profile_tiers` answers for `ccmorph get <route> --json`'s tier map.
    `exits=False` lets main() return its own exit code instead: a tick that
    asks for a clean stop (the SIGTERM handler) ends the loop and returns.

    `switch_edge` and the launcher's `live_edge` are stubbed over the same
    records `edge_ready` answers for. Both rules live in the Go core now
    (`ccmorph-core util rc-switch-edge` and `rc-route-edge`, agentproxy
    switchEdge and routeEdge), and each reads a real pid, a real listening port
    and a real CA file; a scripted main() writes none of those, so the answers
    they would give come from the same place its `edge_ready` does -- the edge
    records `_live_edge` left on disk, each with the start a test pinned."""
    monkeypatch.setattr(m, "LOGS", tmp_path / "logs")
    monkeypatch.setattr(m, "read_profile_tiers", profile_tiers, raising=False)
    if logs:
        (tmp_path / "logs").mkdir(exist_ok=True)
    monkeypatch.setattr(m, "edge_ready", edge_ready)

    def records():
        """(file name, record) for every readable edge on disk, each record with a
        start: a test that pinned one keeps it, and the rest get one per pid, as
        the core would read for a process that is up. The file name is the edge's
        route, as edge_name spelled it."""
        found = []
        for f in sorted(Path(m.EDGES).glob("*.json")) if Path(m.EDGES).is_dir() else ():
            try:
                rec = json.loads(f.read_text())
                int(rec["pid"])
            except (OSError, ValueError, KeyError, TypeError):
                continue
            found.append((f.stem, dict(rec, started=rec.get("started", "start-{}".format(rec["pid"])))))
        return found

    def switch_edge(edges):
        live = [r for r in records() if edge_ready(r[0])]
        return (1, live[0][1]) if len(live) == 1 else (len(live), None)
    monkeypatch.setattr(m, "switch_edge", switch_edge)

    def live_edge(route):
        """The route's OWN edge, by the name the core files it under -- the rule
        the supervisor reaches through rc.inference_word, which asks whether an
        edge really answers for that profile before it names "route" (#595). A
        profile with no edge of its own gets None, however many others serve.

        It does not consult this run's `edge_ready`: the supervisor's edge_ready
        is built ON this rule (it is the launcher's live_edge), so a test that
        keeps the real one would send the two round each other forever."""
        name = m.edge_name(route)
        return next((rec for stem, rec in records() if stem == name), None)

    # Patched on the launcher the supervisor itself loads, when it loads one:
    # rc_module() reads HERE, and a test of a partial install moves HERE to a
    # directory with no launcher in it (#845). Loading one here to patch would
    # raise that test's own FileNotFoundError before main() could handle it, and
    # fill the cache with the module the later, repaired tick must load fresh.
    real_rc_module = m.rc_module
    def rc_module():
        module = real_rc_module()
        if getattr(module, "live_edge", None) is not live_edge:
            module.live_edge = live_edge
        return module
    monkeypatch.setattr(m, "rc_module", rc_module)
    monkeypatch.setattr(m.Host, "start", start)
    if sleep is None:
        ticks = [0]
        def sleep(_):
            ticks[0] += 1
            if ticks[0] > 4:
                raise SystemExit
    monkeypatch.setattr(m, "time", _ScriptedTime(m.time, clock, sleep))
    argv = args if args is not None else ["--config", str(cfg)]
    if not exits:
        return m.main(argv)
    with pytest.raises(SystemExit):
        m.main(argv)


def test_a_foreign_sleeper_cannot_advance_a_clock_patched_main(tmp_path, monkeypatch):
    """GH-1002: another file's daemon thread can wake from the process's own
    `time.sleep` while this test drives main(). Under a shared-module patch that
    wake ran the test's sleep script -- one tick per foreign wake, a spin -- and
    the fake clock answered every other thread. _ScriptedTime is patched onto
    the loaded module's own `time`, so the foreign wake sleeps for real and
    reads the real clock, and only main()'s own sleeps advance the script."""
    m = load()
    repo = tmp_path / "repo"
    repo.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=profile\n{repo}\n")
    real_sleep, seen, ticks = time.sleep, [], []

    def start(self):
        if not seen:                 # awake inside main()'s first tick, as a leak would be
            def foreign():
                seen.append((time.sleep, time.time()))
                time.sleep(0)        # a real sleep, never the script's tick
            thread = threading.Thread(target=foreign)
            thread.start()
            thread.join()
            assert len(ticks) == 0   # the foreign wake did not advance main()
        self.proc, self.started = FakeProc(), 0.0

    def tick(seconds):
        ticks.append(seconds)
        if len(ticks) > 2:
            raise SystemExit
    run_main(m, monkeypatch, tmp_path, cfg, start, tick, clock=[1000.0])
    assert seen[0][0] is real_sleep          # the shared module kept the real sleep
    assert seen[0][1] > 1_000_000_000        # ... and the real epoch, not the script's 1000.0
    assert len(ticks) == 3                   # only main()'s own sleeps ran the script
    assert m.time.time() == 1000.0           # the driven module still read the fixture's clock


def test_the_attached_config_spelling_names_the_file_watched(tmp_path, monkeypatch):
    """`--config=PATH` named nothing: main() read only the exact string
    `--config`, so the equals spelling used across ccmorph's other CLIs
    (`--profile=`, `--model=`, `--effort=`) silently watched the default file
    instead (issue #417). The separate spelling is the argv every other
    run_main test drives."""
    m = load()
    repo = tmp_path / "repo"
    repo.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=profile\n{repo}\n")
    started = []
    def start(self):
        self.proc, self.started = FakeProc(), m.time.time()
        started.append(self.folder)
    run_main(m, monkeypatch, tmp_path, cfg, start, args=[f"--config={cfg}"])
    assert [f for f in started if f != str(m.EDGES.parent)] == [str(repo)]


@pytest.mark.parametrize("argv, says", [
    pytest.param(["--config"], "expected one argument", id="valueless-issue-417"),
    pytest.param(["--config", "--verbose"], "expected one argument", id="flag-valued-issue-417"),
    pytest.param(["--config="], "requires a path", id="empty-attached-issue-417"),
    pytest.param(["--config=--verbose"], "is a flag, not a path", id="flag-valued-attached-issue-417"),
])
def test_a_config_argument_without_a_path_is_a_usage_error(argv, says, monkeypatch, capsys):
    """Each spelling failed its own way before the fix: `--config` as the last
    argument raised IndexError, `--config --verbose` watched the file
    "--verbose" (zero hosts, no complaint), and the attached spellings watched
    the default file -- the silent half of issue #417. A missing or flag-like
    value is now a usage error on stderr, exit 2, before any watching starts."""
    m = load()
    monkeypatch.setattr(m, "time", _ScriptedTime(
        m.time, None, lambda _: pytest.fail("a usage error exits before the loop")))
    with pytest.raises(SystemExit) as done:
        m.main(argv)
    assert done.value.code == 2
    assert says in capsys.readouterr().err


def test_the_usage_line_survives_an_interpreter_without_docstrings(monkeypatch, capsys):
    """argparse's description read the module docstring, so under -OO
    (PYTHONOPTIMIZE=2, which strips __doc__) main() raised AttributeError at
    startup -- before it watched anything, and the LaunchAgent's KeepAlive
    would loop on that. --help still names the program and exits 0."""
    m = load()
    monkeypatch.setattr(m, "__doc__", None)
    with pytest.raises(SystemExit) as done:
        m.main(["--help"])
    assert done.value.code == 0
    assert "usage: ccmorph-rc-hosts" in capsys.readouterr().out


class DyingProc(FakeProc):
    """A proc whose bridge already exited: stop() may wait() on it."""

    def wait(self, *_a):
        return 0


def idle_sleep(m, clock, done, checks=2):
    """A sleep for run_main that puts the idle check due again every tick and
    ends the run once `done` (a list the idle path appends to) holds `checks`
    entries: a green run means main() outlived that many idle checks."""
    def sleep(_):
        clock[0] += m.IDLE_CHECK            # every sleep puts the idle check due again
        if len(done) >= checks:
            raise SystemExit                # the supervisor outlived the idle seam
    return sleep


def test_a_dead_host_is_relaunched_with_growing_backoff_reset_when_healthy(tmp_path, monkeypatch):
    m = load()
    h = m.Host(str(tmp_path), "profile")
    starts = []
    monkeypatch.setattr(h, "start", lambda: (starts.append(1), setattr(h, "proc", FakeProc()),
                                             setattr(h, "started", t[0])))
    t = [1000.0]
    h.tend(t[0]); assert len(starts) == 1
    h.proc.rc = 1; t[0] += 5; h.tend(t[0])             # died fast: back off
    assert h.proc is None and h.backoff == 2 * m.BACKOFF_MIN
    h.tend(t[0] + 1); assert len(starts) == 1           # still waiting
    t[0] += h.backoff; h.tend(t[0]); assert len(starts) == 2
    h.proc.rc = 1; t[0] += m.HEALTHY_AFTER; h.tend(t[0])  # ran long: back off resets
    assert h.backoff == m.BACKOFF_MIN


def test_a_bridge_that_quits_cleanly_after_an_outage_is_relaunched_at_once(tmp_path, monkeypatch):
    """GH-461: three hosts came out of the 5h12m DNS outage of 2026-10-22 with
    `Fatal bridge error: Poll: Access denied (403)` and exited rc=0 after 48154s
    up. A clean exit is still an exit, and the host must be relaunched at the
    ordinary minimum backoff: only the log file says why it went, and a bridge the
    supervisor is waiting on must never leave the folder unserved until someone
    notices."""
    m = load()
    h = m.Host(str(tmp_path), "profile")
    starts, t = [], [1000.0]
    monkeypatch.setattr(h, "start", lambda: (starts.append(1), setattr(h, "proc", FakeProc()),
                                             setattr(h, "started", t[0])))
    h.tend(t[0]); assert len(starts) == 1
    h.proc.rc = 0                       # quit by itself after a long, healthy run
    t[0] += 48154
    h.tend(t[0])
    assert h.proc is None and h.backoff == m.BACKOFF_MIN
    h.tend(t[0] + m.BACKOFF_MIN - 1); assert len(starts) == 1    # not before the backoff
    h.tend(t[0] + m.BACKOFF_MIN); assert len(starts) == 2        # back, at the outer bound


def test_host_stdin_stays_open(tmp_path, monkeypatch):
    """EOF on script(1)'s stdin becomes a ^D keystroke that quits remote-control."""
    m = load()
    seen = {}
    class P:
        pid = 1
        def poll(self): return None
    def popen(cmd, **kw):
        seen.update(kw); return P()
    monkeypatch.setattr(m.Host, "ensure_repo", lambda self: None)   # argv test: git is separate
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, popen))
    monkeypatch.setattr(m, "LOGS", tmp_path)
    m.Host(str(tmp_path), "profile").start()
    assert seen["stdin"] is m.subprocess.PIPE


def test_a_started_host_logs_nowhere_under_the_users_config(tmp_path, monkeypatch):
    """Every host log used to land in ~/.config/ccmorph (issue #179): 505 pytest
    logs sat in the live .rc-bridge directory. The user's config dir is simulated
    with HOME/XDG_CONFIG_HOME; CCMORPH_STATE_DIR stays whatever the test run
    provides, so the isolation itself is what this asserts."""
    home = tmp_path / "home"
    home.mkdir()
    monkeypatch.setenv("HOME", str(home))
    monkeypatch.setenv("XDG_CONFIG_HOME", str(home / ".config"))
    m = load()
    monkeypatch.setattr(m.Host, "ensure_repo", lambda self: None)   # argv test: git is separate
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: FakeProc()))
    (tmp_path / "repo").mkdir()
    m.Host(str(tmp_path / "repo"), "gw").start()
    # parents, not Path.is_relative_to: that is 3.9+, and CI runs this suite on 3.8.
    assert tmp_path in m.LOGS.parents and tmp_path in m.EDGES.parents
    assert not (home / ".config").exists()               # nothing reached the user's config


def test_session_args_reach_ccmorph_rc_after_a_separator(tmp_path, monkeypatch):
    m = load()
    seen = {}
    class P:
        pid = 1
        def poll(self): return None
    monkeypatch.setattr(m.Host, "ensure_repo", lambda self: None)   # argv test: git is separate
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: seen.setdefault("cmd", cmd) and P()))
    monkeypatch.setattr(m, "LOGS", tmp_path)
    m.Host(str(tmp_path), "profile", ("--session-id", "session_01X")).start()
    assert seen["cmd"][-5:-1] == ["profile", "--", "--session-id", "session_01X"]
    assert seen["cmd"][-1].startswith("--debug-file=")


def test_hosts_start_one_at_a_time(tmp_path, monkeypatch):
    m = load()
    hs = [m.Host(str(tmp_path / str(i)), "profile") for i in range(3)]
    for h in hs:
        monkeypatch.setattr(h, "start", (lambda h=h: setattr(h, "proc", FakeProc())))
    launched = False
    for h in hs:
        launched |= h.tend(1000.0, may_start=not launched)
    assert [h.proc is not None for h in hs] == [True, False, False]


def test_tend_on_a_running_host_returns_false_not_none(tmp_path):
    m = load()
    h = m.Host(str(tmp_path), "profile")
    h.proc, h.started = FakeProc(), 1000.0
    assert h.tend(1001.0) is False


def _git_repo(path):
    import subprocess
    path.mkdir(parents=True)
    run = lambda *a: subprocess.run(["git", "-C", str(path), *a], check=True, capture_output=True, timeout=HANG_TIMEOUT)
    run("init", "-q"); run("-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init")
    return path


def test_a_session_that_is_gone_server_side_retires_instead_of_retrying(tmp_path, monkeypatch):
    """An archived conversation 409s; a deleted or expired one 404s. Both are
    terminal: the bridge must stop, not retry every backoff interval forever."""
    m = load()
    expired = "Error: Session session_01GONE not found. It may have been archived or expired."
    assert m.ARCHIVED_SIGNAL.search(expired)
    assert m.ARCHIVED_SIGNAL.search("Session not active (409): the session was archived or deleted.")
    assert not m.ARCHIVED_SIGNAL.search("Could not reach the server to look up session session_01X")
    monkeypatch.setattr(m, "LOGS", tmp_path)
    h = m.Host("/x/bridge", "testprofile", ("--session-id", "session_01GONE"))
    h.logfile.write_text(expired)
    assert h.archived()                       # the plain host log carries the verdict


def test_a_dead_repo_host_reattaches_nothing_and_an_archived_conversation_stays_down(tmp_path, monkeypatch):
    """Archiving in the app ends the bridge with rc=0 like any failure; restarting it
    would un-archive the conversation. Only the debug log tells them apart."""
    m = load()
    repo, a, b = tmp_path / "project", tmp_path / "a", tmp_path / "b"
    for d in (repo, a, b):
        d.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=profile\n{repo}\n{a} -- --session-id session_01AAA\n"
                   f"{b} -- --session-id session_01BBB\n")
    clock = [1_000_000.0]
    procs, starts = {}, []
    def start(self):
        self.proc, self.started = FakeProc(), clock[0]
        procs[self.folder] = self
        starts.append(self.folder)
    script = []
    def sleep(_):
        clock[0] += 5
        if not script:
            raise SystemExit
        script.pop(0)()
    idle = lambda: None
    def exits():
        for f in (repo, a, b):
            procs[str(f)].proc.rc = 0
        archived = procs[str(a)].debugfile
        archived.with_name(archived.stem + "-cse_01AAA.log").write_text(
            "CCRClient: Epoch mismatch (409, reason=session_not_active), shutting down")
    script += [idle] * 4 + [exits] + [idle] * 30
    run_main(m, monkeypatch, tmp_path, cfg, start, sleep, clock=clock)
    assert {h.args for h in procs.values()} == {(), ("--session-id", "session_01AAA"),
                                                 ("--session-id", "session_01BBB")}
    assert starts.count(str(a)) == 1                 # archived: never restarted
    assert starts.count(str(b)) == 2                 # plain failure: restarted
    assert starts.count(str(repo)) == 2
    assert "archived=" in cfg.read_text() and f"{b} -- --session-id session_01BBB\n" in cfg.read_text()


def test_a_transcript_that_vanishes_mid_idle_check_keeps_the_supervisor_up(
        tmp_path, monkeypatch, capsys):
    """GH-380: last_activity() stat'ed every transcript of the folder with no
    guard, and Claude Code rotates and deletes transcripts while the supervisor
    runs. A transcript going between the glob and the stat raised
    FileNotFoundError out of main()'s idle check and stopped supervision -- the
    #340 class on the transcripts path. Unreadable activity is unknown, not
    idle, so the line waits for the next check instead of being retired."""
    m = load()
    monkeypatch.setattr(m.Path, "home", staticmethod(lambda: tmp_path))
    folder = tmp_path / "bridge"
    folder.mkdir()
    f = m.resolve(str(folder))
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=profile\nidle_days=1\n{f} -- --session-id session_01X\n")
    m.edit_config(cfg, f, loaded=cfg.read_text())   # archived in the app: dormant, no host starts
    proj = m.project_dirs(f)[0]
    proj.mkdir(parents=True)
    transcript = proj / "session_01X.jsonl"
    transcript.write_text("{}\n")
    m.os.utime(transcript, (1_000_000.0, 1_000_000.0))   # 3 days before `now`: past the limit
    clock = [1_000_000.0 + 3 * 86400]
    monkeypatch.setattr(m, "cycle", lambda hosts, repos, now, c: True)   # idle check due every tick
    monkeypatch.setattr(m, "clean_archived", lambda *a: None)
    retired = []
    def delete(h):
        retired.append(h.session_id)
        return True
    monkeypatch.setattr(m, "delete_host", delete)
    faults, real_stat = [1], m.Path.stat
    def stat(self, *a, **k):
        if self == transcript and faults:       # the file went between glob and stat
            faults.pop()
            raise FileNotFoundError(2, "transcript vanished between glob and stat")
        return real_stat(self, *a, **k)
    monkeypatch.setattr(m.Path, "stat", stat)
    snap = []
    def sleep(_):
        snap.append((list(retired), cfg.read_text()))
        if len(snap) > 2:                      # the supervisor outlived the idle seam
            raise SystemExit
    run_main(m, monkeypatch, tmp_path, cfg, lambda self: pytest.fail("the line is archived"),
             sleep, clock=clock)
    assert not faults                            # the idle check hit the fault, not something else
    assert "transcript vanished" in capsys.readouterr().out
    assert snap[0][0] == []                      # unknown activity: not retired on this check
    assert f"{f} -- --session-id session_01X" in snap[0][1]   # left for the next check
    assert snap[1][0] == ["session_01X"]         # readable again: retired on the next check
    assert retired == ["session_01X"] and "# idle-retired" in cfg.read_text()


def test_a_transient_listing_failure_defers_the_retire_instead_of_losing_the_row(
        tmp_path, monkeypatch, capsys):
    """GH-450: delete_host finds the row to delete by listing the account's
    archived sessions, and that listing can fail transiently (a 503, a cut-off
    reply). Retiring the pin anyway would leave its host row behind with no pin
    left to name it -- undeletable for good. The retire waits for the listing,
    like every other unknown here: this check leaves the pin, the next one,
    with the server answering, deletes the row and retires the line."""
    m = load()
    monkeypatch.setattr(m.Path, "home", staticmethod(lambda: tmp_path))
    folder = tmp_path / "bridge"
    folder.mkdir()
    f = m.resolve(str(folder))
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=profile\nidle_days=1\n{f} -- --session-id session_01X\n")
    m.edit_config(cfg, f, loaded=cfg.read_text())   # archived in the app: dormant, no host starts
    proj = m.project_dirs(f)[0]
    proj.mkdir(parents=True)
    transcript = proj / "session_01X.jsonl"
    transcript.write_text("{}\n")
    m.os.utime(transcript, (1_000_000.0, 1_000_000.0))   # 3 days before `now`: past the limit
    clock = [1_000_000.0 + 3 * 86400]
    monkeypatch.setattr(m, "cycle", lambda hosts, repos, now, c: True)   # idle check due every tick
    monkeypatch.setattr(m, "clean_archived", lambda *a: None)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    faults, calls = [1], []

    def api(method, path, token, body=None):
        if faults and path.startswith("/v1/code/sessions"):
            faults.pop()
            raise m.urllib.error.HTTPError(path, 503, "Service Unavailable", None, None)
        if method == "DELETE":
            calls.append((method, path))
            return {}
        return {"data": [{"id": "cse_01X", "environment_id": "env_01OLD"}]}

    monkeypatch.setattr(m, "api", api)
    snap = []

    def sleep(_):
        snap.append((list(calls), cfg.read_text()))
        if len(snap) > 2:                      # the supervisor outlived the idle seam
            raise SystemExit

    run_main(m, monkeypatch, tmp_path, cfg, lambda self: pytest.fail("the line is archived"),
             sleep, clock=clock)
    assert not faults                            # the fault was hit, not dodged
    assert "host not deleted" in capsys.readouterr().out
    assert snap[0][0] == []                      # nothing deleted under the failed listing
    assert "# idle-retired" not in snap[0][1]    # the pin waited for the listing, not retired
    assert snap[1][0] == [("DELETE", "/v1/environments/bridge/env_01OLD")]
    assert "# idle-retired" in cfg.read_text()


def test_the_idle_pass_retires_one_pin_of_a_folder_and_keeps_the_sibling_hosted(
        tmp_path, monkeypatch, capsys):
    """GH-449: the idle pass snapshotted the archived set once and walked every
    pin of a folder in it, but a retire drops the folder's archived marker, so
    from the folder's second pin on the gate read a set the file no longer held:
    both pins of a two-pin folder were retired in one tick and parse() hosted
    nothing for it -- the #415 harm, reached through the supervisor. The gate
    reads what the retire left, so the sibling line survives and parse() hosts
    it."""
    m = load()
    monkeypatch.setattr(m.Path, "home", staticmethod(lambda: tmp_path))
    folder = tmp_path / "bridge"
    folder.mkdir()
    f = m.resolve(str(folder))
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=profile\nidle_days=1\n{f} -- --session-id session_01X\n"
                   f"{f} -- --session-id session_01XB\n")
    m.edit_config(cfg, f, loaded=cfg.read_text())   # archived in the app: dormant, no host starts
    proj = m.project_dirs(f)[0]
    proj.mkdir(parents=True)
    transcript = proj / "session_01X.jsonl"
    transcript.write_text("{}\n")
    m.os.utime(transcript, (1_000_000.0, 1_000_000.0))   # 3 days before `now`: past the limit
    clock = [1_000_000.0 + 3 * 86400]
    monkeypatch.setattr(m, "cycle", lambda hosts, repos, now, c: True)   # idle check due every tick
    monkeypatch.setattr(m, "clean_archived", lambda *a: None)
    deleted = []
    def delete(h):
        deleted.append(h.session_id)
        return True
    monkeypatch.setattr(m, "delete_host", delete)
    ticks = [0]
    def sleep(_):
        ticks[0] += 1
        if ticks[0] > 2:                      # the supervisor outlived the idle seam
            raise SystemExit
    run_main(m, monkeypatch, tmp_path, cfg, lambda self: pytest.fail("the line is archived"),
             sleep, clock=clock)
    text = cfg.read_text()
    assert deleted == ["session_01X"]         # one host row deleted, not the sibling's too
    assert text.count("# idle-retired") == 1  # one line retired, not the sibling's too
    assert m.parse(text) == {f: ("profile", ("--session-id", "session_01XB"))}
    assert capsys.readouterr().out.count("archived and idle") == 1


def test_archived_line_is_dormant_and_cleaned_only_after_idle_limit(tmp_path):
    """An archived pin makes its whole folder dormant, and retiring it cleans only
    its own line. One folder's pin ids share prefixes, and a substring match over
    the raw line retired a sibling pin too, so parse() hosted nothing for the
    folder until the line was restored by hand (issue #415)."""
    m = load()
    cfg = tmp_path / "rc-hosts"
    folder = tmp_path / "bridge"
    folder.mkdir()
    cfg.write_text(f"route=profile\n{folder} -- --session-id session_01X\n"
                   f"{folder} -- --session-id session_01XB\n")
    m.edit_config(cfg, str(folder), loaded=cfg.read_text())
    again = m.edit_config(cfg, str(folder), loaded=cfg.read_text())   # idempotent
    # #355: a marker already in the file is a landed edit -- the text comes back,
    # with no mtime, so a caller deferring its retire can tell "recorded" from
    # "never reached the file" (which is a bare None).
    assert again is not None and again[1] is None and f"archived={folder}" in again[0]
    assert cfg.read_text().count("archived=") == 1
    assert str(folder) not in m.parse(cfg.read_text())  # dormant: never started
    m.edit_config(cfg, str(folder), "session_01X", loaded=cfg.read_text())
    text = cfg.read_text()
    assert "# idle-retired" in text and "archived=" not in text
    assert text.count("# idle-retired") == 1            # its own line, not the sibling's
    assert m.parse(text) == {str(folder): ("profile", ("--session-id", "session_01XB"))}


@pytest.mark.parametrize("marker", ["archived={folder}", "archived= {folder}  # note"],
                         ids=["plain", "space-and-comment"])
def test_the_retired_pin_takes_its_archived_marker_with_it(tmp_path, marker):
    """GH-847 review: archived_set() reads `archived= <folder> # note` as the
    folder under the one line rule, but edit_config() matched the marker with
    `line[9:]` -- the space included -- resolving " <folder>", so the marker
    stayed after the pin it retired was dropped. The folder and its sibling pin
    stayed dormant under a marker that should have gone. Reader and writer now
    extract the value the same way."""
    m = load()
    cfg = tmp_path / "rc-hosts"
    folder = tmp_path / "bridge"
    folder.mkdir()
    cfg.write_text(f"route=profile\n{marker.format(folder=folder)}\n"
                   f"{folder} -- --session-id session_01X\n"
                   f"{folder} -- --session-id session_01XB\n")
    assert m.parse(cfg.read_text()) == {}           # the marker makes the folder dormant
    m.edit_config(cfg, str(folder), "session_01X", loaded=cfg.read_text())
    text = cfg.read_text()
    assert "archived=" not in text                  # its marker went with its pin
    assert text.count("# idle-retired") == 1        # its own line, not the sibling's
    assert m.parse(text) == {str(folder): ("profile", ("--session-id", "session_01XB"))}


def test_an_edit_that_cannot_be_statd_back_comes_back_without_a_stamp(tmp_path, monkeypatch, capsys):
    """#355: the marker reached the file but nothing could be committed for it --
    the post-write stat failed. The caller reads that as landed-and-unacked (the
    text, no stamp), not as a failed edit, which is a bare None: called failed,
    the pinned line would be held active-looking and the retire retried against
    a file that already carries the marker."""
    m = load()
    cfg = tmp_path / "rc-hosts"
    folder = tmp_path / "bridge"
    cfg.write_text(f"route=profile\n{folder} -- --session-id session_01X\n")
    monkeypatch.setattr(m, "mtime_of", lambda path: None)   # written, not observable
    after = m.edit_config(cfg, str(folder), loaded=cfg.read_text())
    assert after is not None and after[1] is None
    assert f"archived={folder}" in after[0] and f"archived={folder}" in cfg.read_text()
    assert "edited but not stat'd afterwards" in capsys.readouterr().out


def test_edit_config_leaves_an_unresolvable_marker_alone_and_retires_the_rest(tmp_path):
    """GH-414: edit_config re-resolves config lines to find the one to retire,
    from main()'s idle cleanup; an unresolvable path raised there too. The bad
    marker is left alone (it matches no folder) and the good line is still
    retired."""
    m = load()
    folder = tmp_path / "bridge"
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"archived=a\x00b\n{folder} -- --session-id session_01X\n")
    m.edit_config(cfg, str(folder), "session_01X", loaded=cfg.read_text())
    text = cfg.read_text()
    assert "# idle-retired" in text and "archived=a\x00b" in text


def test_the_shared_edge_starts_first_and_bridges_wait_for_it(tmp_path, monkeypatch):
    m = load()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=profile\n{tmp_path}/a\n{tmp_path}/b -- --session-id session_01X\n")
    (tmp_path / "a").mkdir(); (tmp_path / "b").mkdir()
    order, ready = [], [False]
    def start(self):
        self.proc, self.started = FakeProc(), 0.0
        order.append("edge" if self.edge else self.folder)
        if self.edge:
            ready[0] = True
    run_main(m, monkeypatch, tmp_path, cfg, start, edge_ready=lambda route: ready[0])
    assert order[0] == "edge" and order.count("edge") == 1   # one edge for the one route
    assert len(order) == 3                                   # then both bridges


def test_a_down_edge_is_probed_once_per_tick_not_once_per_folder(tmp_path, monkeypatch):
    """#381: each probe can block a second; N folders on a down edge stalled every tick N s."""
    m = load()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text("route=profile\n" + "".join(f"{tmp_path}/{d}\n" for d in "abc"))
    for d in "abc":
        (tmp_path / d).mkdir()
    probes = []
    def start(self):
        self.proc, self.started = FakeProc(), 0.0
    ticks = [0]
    def sleep(_):
        ticks[0] += 1
        if ticks[0] > 4:
            raise SystemExit
    run_main(m, monkeypatch, tmp_path, cfg, start, sleep,
             edge_ready=lambda route: probes.append(route) or False)
    assert probes and len(probes) <= ticks[0]


@pytest.mark.parametrize("before, after, edge, folders", [
    ("permission=bypassPermissions", "permission=default", False, True),
    ("permission=bypassPermissions", "", False, True),
    ("", "permission=bypassPermissions", False, True),
    ("permission=bypassPermissions", "permission=bypassPermissions", False, False),
    ("tier.fable=old-model", "tier.fable=new-model", True, True),
    ("tier.fable=old-model", "", True, True),
    ("", "tier.fable=new-model", True, True),
    ("tier.fable=old-model", "tier.fable=old-model", False, False),
    ("tier.fabl=old-model", "tier.fabl=new-model", False, False),
], ids=["permission-changed-issue-339", "permission-removed-issue-339", "permission-added-issue-339",
        "permission-kept-issue-339", "tier-changed-issue-339", "tier-removed-issue-339",
        "tier-added-issue-339", "tier-kept-issue-339", "alias-no-launch-reads-issue-339"])
def test_permission_and_tier_changes_restart_the_hosts_that_carry_them(
        tmp_path, monkeypatch, before, after, edge, folders):
    """Both settings are fixed when the process starts, so a reload that only
    rewrites them in memory leaves a running host on the old ones -- a
    bypassPermissions downgrade would not apply until some later crash.
    A host carrying an unchanged setting stays up (issue #339)."""
    m = load()
    a, b = tmp_path / "a", tmp_path / "b"
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gateway\n{before}\n{a}\n{b}\n")
    monkeypatch.setattr(m, "cycle", lambda *args: False)
    starts, stops = [], []
    def start(self):
        starts.append((self.edge, self.folder, self.permission, dict(self.tiers)))
        self.proc, self.started = FakeProc(), m.time.time()
    monkeypatch.setattr(m.Host, "stop", lambda self: stops.append((self.edge, self.folder)))
    ticks = [0]
    def sleep(_):
        ticks[0] += 1
        if ticks[0] == 4:                          # past the first three launches
            cfg.write_text(f"# reloaded\nroute=gateway\n{after}\n{a}\n{b}\n")
            m.os.utime(cfg, (cfg.stat().st_mtime + 2,) * 2)
        if ticks[0] == 9:
            raise SystemExit
    run_main(m, monkeypatch, tmp_path, cfg, start, sleep)

    shared, one, two = (True, str(m.EDGES.parent)), (False, str(a)), (False, str(b))
    assert [s[1] for s in starts[:3]] == [shared[1], one[1], two[1]]   # the edge, then the folders
    assert stops == ([one, two] if folders else []) + ([shared] if edge else [])
    reloaded = f"# reloaded\nroute=gateway\n{after}\n{a}\n{b}\n"
    restarted = starts[3:]
    assert [s[1] for s in restarted] == ([shared[1]] if edge else []) + ([one[1], two[1]] if folders else [])
    for is_edge, _, permission, tiers in restarted:
        assert permission == (None if is_edge else m.permission_mode(reloaded))
        assert tiers == m.tier_map(reloaded)


def test_a_folder_with_a_live_host_is_not_duplicated(tmp_path, monkeypatch):
    """A second host for one folder registers a second environment; the first is
    orphaned and its row can never be removed from the Claude app."""
    m = load()
    h = m.Host(str(tmp_path), "gateway")
    # live_pointer_pid reads under Path.home(); point it at tmp_path so the fixture
    # does not touch the real ~/.claude/projects. (Subclassing Path breaks on 3.8.)
    monkeypatch.setattr(m.Path, "home", staticmethod(lambda: tmp_path))
    proj = tmp_path / ".claude" / "projects" / m.re.sub(r"[^A-Za-z0-9]", "-", str(tmp_path))
    proj.mkdir(parents=True)
    me = m.os.getppid()                          # alive, and not our own pid
    proj.joinpath("bridge-pointer.json").write_text(m.json.dumps({"pid": me}))
    assert h.live_pointer_pid() == me
    started = []
    monkeypatch.setattr(m.Host, "ensure_repo", lambda self: None)   # argv test: git is separate
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda *a, **k: started.append(1) or FakeProc()))
    h.start()
    assert not started and h.proc is None        # refused to duplicate
    proj.joinpath("bridge-pointer.json").write_text(m.json.dumps({"pid": 999999}))
    assert h.live_pointer_pid() is None          # dead pid: folder is free
    h.start()
    assert started                              # now it may start


def test_a_host_running_as_a_profile_is_found_in_that_profiles_history(tmp_path, monkeypatch):
    """History is per profile: a host started as an account profile writes its
    bridge pointer and transcripts under that profile's projects/, not native."""
    m = load()
    monkeypatch.setattr(m.Path, "home", staticmethod(lambda: tmp_path))
    monkeypatch.setattr(m, "STATE_ROOT", tmp_path / "state")
    h = m.Host(str(tmp_path), "gateway")
    proj = tmp_path / "state" / "profiles" / "acct" / "projects" / m.re.sub(r"[^A-Za-z0-9]", "-", str(tmp_path))
    proj.mkdir(parents=True)
    me = m.os.getppid()
    proj.joinpath("bridge-pointer.json").write_text(m.json.dumps({"pid": me}))
    assert h.live_pointer_pid() == me
    t = proj / "s.jsonl"
    t.write_text("{}\n")
    m.os.utime(t, (5.0, 5.0))
    assert m.last_activity(str(tmp_path)) == 5.0


def test_a_host_that_released_its_environment_is_reported(tmp_path, monkeypatch):
    m = load()
    h = m.Host(str(tmp_path), "gateway")
    h.logfile = tmp_path / "x.log"
    h.logfile.write_text("starting...\n")
    assert not h.deregistered(0)
    h.logfile.write_text("[bridge:shutdown] Environment deregistered, bridge offline\n")
    assert h.deregistered(0)
    h.logfile.write_text("[bridge:shutdown] Environment marked offline\n")
    assert h.deregistered(0)                      # resume handle, also a release


def test_tier_alias_points_one_alias_at_the_route_model(tmp_path, monkeypatch):
    """gateway serves no claude-fable model, so `fable` needs pointing at what it
    does serve -- from the config, and only that alias."""
    m = load()
    text = "route=gateway\ntier.fable=gpt-6-astra\n{a} -- --session-id session_01X\n"
    assert m.tier_map(text) == {"fable": "gpt-6-astra"}
    assert m.parse(text.format(a=tmp_path)) == {str(tmp_path): ("gateway", ("--session-id", "session_01X"))}
    assert m.tier_map("route=gateway\n") == {}          # untouched config: identity


# The live llmgate route profile and the rc-hosts tier lines on 2026-11-22.
LLMGATE_TIERS = {"fable": "gpt-6-astra", "opus": "claude-opus-5-5",
                 "sonnet": "claude-sonnet-5-5", "haiku": "deepseek-v4.1-flash"}
LIVE_TIER_LINES = ("route=llmgate\ntier.fable=gpt-6-astra\ntier.haiku=deepseek-v4.1-flash\n"
                   "permission=bypassPermissions\nidle_days=1\npurge_days=7\n")


def test_tiers_come_from_the_route_profile_and_lines_override():
    """The route profile is the one tier map: only an alias it maps outside its
    own Claude family is pinned (opus/sonnet stay native 1:1), and a `tier.` line
    overrides one alias. Today's config computes the map the hosts already run,
    with or without its now-duplicate lines, so landing this restarts no host."""
    m = load()
    want = {"fable": "gpt-6-astra", "haiku": "deepseek-v4.1-flash"}
    assert m.tier_map(LIVE_TIER_LINES, LLMGATE_TIERS) == want
    assert m.tier_map(LIVE_TIER_LINES) == want                    # the lines the hosts started on
    assert m.tier_map("route=llmgate\n", LLMGATE_TIERS) == want   # duplicate lines removed
    assert m.tier_map("tier.haiku=other\n", LLMGATE_TIERS)["haiku"] == "other"   # a line wins
    assert m.tier_map("", {"opus": "claude-opus-5-5[1m]"}) == {}  # same family, any spelling


def test_a_profile_tier_reaches_a_host_without_a_tier_line(tmp_path, monkeypatch):
    """2026-11-22: rc-hosts pinned only fable, so every phone session sent haiku as
    the native claude-haiku-5-5, which the gateway does not serve -- HTTP 400 on
    every Explore agent. The route profile's haiku must reach the host's env."""
    m = load()
    monkeypatch.delenv("ANTHROPIC_DEFAULT_HAIKU_MODEL", raising=False)
    monkeypatch.delenv("ANTHROPIC_DEFAULT_OPUS_MODEL", raising=False)
    a = tmp_path / "a"
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gateway\ntier.fable=gpt-6-astra\n{a}\n")
    monkeypatch.setattr(m, "cycle", lambda *args: False)
    envs = {}
    def start(self):
        envs[self.folder] = self.child_env()
        self.proc, self.started = FakeProc(), m.time.time()
    asked = []
    run_main(m, monkeypatch, tmp_path, cfg, start,
             profile_tiers=lambda route: asked.append(route) or dict(LLMGATE_TIERS))
    assert asked and set(asked) == {"gateway"}
    env = envs[str(a)]
    assert env["ANTHROPIC_DEFAULT_HAIKU_MODEL"] == "deepseek-v4.1-flash"
    assert env["ANTHROPIC_DEFAULT_FABLE_MODEL"] == "gpt-6-astra"
    assert "ANTHROPIC_DEFAULT_OPUS_MODEL" not in env              # same family: native 1:1
    assert envs[str(m.EDGES.parent)]["ANTHROPIC_DEFAULT_HAIKU_MODEL"] == "deepseek-v4.1-flash"


def test_provider_route_keeps_same_family_tiers_and_adopts_edge_under_ambient_env(tmp_path, monkeypatch):
    """A provider route (agy) serves claude-opus-5-5-high / claude-sonnet-5-5-high,
    not bare claude-opus-5-5: route_tiers must keep all four tiers (not drop
    same-family aliases), and Host.start must adopt a live agy edge pinning those
    four tiers even if the supervisor inherited another profile's tier env."""
    m = load()
    agy_tiers = {
        "fable": "claude-opus-5-5-high",
        "opus": "claude-opus-5-5-high",
        "sonnet": "claude-sonnet-5-5-high",
        "haiku": "gemini-4-hydrogen-xhigh",
    }
    doc = json.dumps({"profile": "agy", "type": "provider", "tiers": agy_tiers})
    real_run = m.subprocess.run
    def fake_run(cmd, **kw):
        if len(cmd) >= 4 and cmd[1:4] == ["cli", "get", "agy"]:
            return subprocess.CompletedProcess(cmd, 0, doc, "")
        return real_run(cmd, **kw)
    monkeypatch.setattr(m.subprocess, "run", fake_run)
    monkeypatch.setenv("ANTHROPIC_DEFAULT_FABLE_MODEL", "gpt-6.2-astra")
    monkeypatch.setenv("ANTHROPIC_DEFAULT_OPUS_MODEL", "gemini-4-neon")
    got = m.route_tiers("agy", "route=agy\n")
    assert got == agy_tiers

    killed = []
    monkeypatch.setattr(m.os, "kill", lambda pid, sig: killed.append((pid, sig)))
    monkeypatch.setattr(m, "probe", lambda pid: "gone" if any(p == pid for p, _ in killed) else "alive")
    monkeypatch.setattr(m, "is_our_edge", lambda pid, route: True)
    monkeypatch.setattr(m, "edge_ready", lambda route: {"pid": 777, "tiers": dict(agy_tiers)})
    edge_host = m.Host(str(tmp_path / "edge"), "agy", tiers=got)
    edge_host.edge = True
    edge_host.start()
    assert killed == []                                          # adopted cleanly, no restart loop


def test_provider_route_uses_tiers_route_and_honors_explicit_tier_overrides(tmp_path, monkeypatch):
    """Regression for #1294:
    1) A provider route's tiers come from `tiers_route` (conf-only env.*), not `tiers`
       (which can include ~/.claude/settings.json fallbacks absent from _route_env),
       preventing an infinite edge restart loop.
    2) Explicit `tier.<alias>=<model>` lines in rc-hosts still override the provider's
       conf map and travel to ccmorph-rc via repeatable `--tier=alias=model` flags."""
    m = load()
    rc = m.rc_module()
    conf_tiers = {"opus": "claude-alpha-high", "sonnet": "claude-beta-high"}
    merged_tiers = {**conf_tiers, "haiku": "settings-fallback-haiku"}
    doc = json.dumps({
        "profile": "agy",
        "type": "provider",
        "tiers": merged_tiers,
        "tiers_route": conf_tiers,
    })
    real_run = m.subprocess.run
    def fake_run(cmd, **kw):
        if len(cmd) >= 4 and cmd[1:4] == ["cli", "get", "agy"]:
            return subprocess.CompletedProcess(cmd, 0, doc, "")
        return real_run(cmd, **kw)
    monkeypatch.setattr(m.subprocess, "run", fake_run)

    # Without tier. lines, settings.json fallback must not enter route_tiers.
    got_plain = m.route_tiers("agy", "route=agy\n")
    assert got_plain == conf_tiers
    assert "haiku" not in got_plain

    # With an explicit tier. line, the override wins over conf_tiers.
    got_over = m.route_tiers("agy", "route=agy\ntier.haiku=gemini-gamma-xhigh\n")
    assert got_over == {**conf_tiers, "haiku": "gemini-gamma-xhigh"}

    # Verify ccmorph-rc's edge_tiers and session_env apply --tier overrides over route_env.
    parsed = rc.parse_tier_overrides(["haiku=gemini-gamma-xhigh[1m]"])
    route_env = {
        "ANTHROPIC_DEFAULT_OPUS_MODEL": "claude-alpha-high",
        "ANTHROPIC_DEFAULT_SONNET_MODEL": "claude-beta-high",
    }
    assert rc.edge_tiers({"ANTHROPIC_DEFAULT_OPUS_MODEL": "other"}, route_env, True, parsed) == {
        "opus": "claude-alpha-high",
        "sonnet": "claude-beta-high",
        "haiku": "gemini-gamma-xhigh",
    }
    senv = rc.session_env({"ANTHROPIC_DEFAULT_OPUS_MODEL": "other"}, route_env, True, parsed)
    assert senv["ANTHROPIC_DEFAULT_HAIKU_MODEL"] == "gemini-gamma-xhigh"
    assert senv["ANTHROPIC_DEFAULT_OPUS_MODEL"] == "claude-alpha-high"

    # Host.start passes --tier=alias=model when spawning a provider edge.
    spawned = []
    monkeypatch.setattr(m, "edge_ready", lambda route: None)
    monkeypatch.setattr(m, "LOGS", tmp_path / "logs")
    edge_host = m.Host(str(tmp_path / "edge"), "agy", tiers=got_over)
    edge_host.edge = True
    def fake_popen(cmd, **kw):
        spawned.append(cmd)
        return FakeProc()
    monkeypatch.setattr(m.subprocess, "Popen", fake_popen)
    edge_host.start()
    assert len(spawned) == 1
    assert "--tier=haiku=gemini-gamma-xhigh" in spawned[0]
    assert "--tier=opus=claude-alpha-high" in spawned[0]
    assert "--edge" in spawned[0]


def test_a_tier_set_on_the_route_profile_restarts_the_hosts_with_no_config_edit(tmp_path, monkeypatch):
    """2026-11-24: Stark's phone control sets a tier in the route profile's file, but
    the supervisor reloaded only when rc-hosts changed, so the phone's pick reached no
    host until an unrelated edit. The profile's file is watched too."""
    m = load()
    monkeypatch.setattr(m, "STATE_ROOT", tmp_path)
    monkeypatch.delenv("ANTHROPIC_DEFAULT_OPUS_MODEL", raising=False)
    a = tmp_path / "a"
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gateway\n{a}\n")
    conf = tmp_path / "gateway.conf"
    conf.write_text("")
    monkeypatch.setattr(m, "cycle", lambda *args: False)
    monkeypatch.setattr(m.Host, "stop", lambda self: None)
    tiers = dict(LLMGATE_TIERS)
    opus = []
    def start(self):
        if self.folder == str(a):
            opus.append(self.child_env().get("ANTHROPIC_DEFAULT_OPUS_MODEL"))
        self.proc, self.started = FakeProc(), m.time.time()
    ticks = [0]
    def sleep(_):
        ticks[0] += 1
        if ticks[0] == 2:
            tiers["opus"] = "gemini-3.5-pro"
            os.utime(conf, (1, 1))
        if ticks[0] > 4:
            raise SystemExit
    run_main(m, monkeypatch, tmp_path, cfg, start, sleep=sleep, profile_tiers=lambda route: dict(tiers))
    assert opus == [None, "gemini-3.5-pro"]


def test_a_failed_profile_read_keeps_the_last_map_and_logs_once(monkeypatch):
    """A read that fails must not change a host's tiers (that would restart it):
    the last map read stays, the `tier.` lines alone before any read worked, and
    the failure is one log line, not one per reload."""
    m = load()
    logged, answers = [], [None, dict(LLMGATE_TIERS), None, None]
    monkeypatch.setattr(m, "log", logged.append)
    monkeypatch.setattr(m, "read_profile_tiers", lambda route: answers.pop(0))
    lines = "tier.fable=gpt-6-astra\n"
    assert m.route_tiers("gw", lines) == {"fable": "gpt-6-astra"}  # never read: the lines alone
    full = {"fable": "gpt-6-astra", "haiku": "deepseek-v4.1-flash"}
    assert m.route_tiers("gw", lines) == full
    assert m.route_tiers("gw", lines) == full                      # failed: the last map read
    assert m.route_tiers("gw", lines) == full
    assert len(logged) == 2                                        # one per failure episode


def test_the_profile_tiers_are_read_from_ccmorph_get(monkeypatch):
    """The owner answers, never the .conf: `ccmorph-core cli get <route> --json`."""
    m = load()
    seen = []
    def run(cmd, **kw):
        seen.append(cmd)
        return SimpleNamespace(returncode=0, stdout='{"profile": "gw", "tiers": {"haiku": "x"}}')
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, run=run))
    assert m.read_profile_tiers("gw") == {"haiku": "x"}
    assert seen[0][1:] == ["cli", "get", "gw", "--json"]
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, run=lambda cmd, **kw: SimpleNamespace(returncode=1, stdout="")))
    assert m.read_profile_tiers("gw") is None


def test_model_map_is_read_from_ccmorph_get_and_restarts_only_the_edge(tmp_path, monkeypatch):
    m = load()
    doc = {"profile": "gw", "type": "apikey", "tiers": {"opus": "gemini-4-neon"},
           "model_map": {"claude-opus-4-8": "gpt-6-astra[1m]"}}
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(
        m.subprocess, run=lambda cmd, **kw: SimpleNamespace(returncode=0, stdout=json.dumps(doc))))
    assert m.read_profile_tiers("gw") == {"opus": "gemini-4-neon"}
    assert m.route_model_map("gw") == {"claude-opus-4-8": "gpt-6-astra"}

    # Adopting a live edge whose published model_map is stale kills it for restart.
    killed = []
    monkeypatch.setattr(m, "edge_ready", lambda route: {"pid": 4321, "tiers": {"opus": "gemini-4-neon"}, "model_map": {}})
    monkeypatch.setattr(m, "is_our_edge", lambda pid, route: True)
    monkeypatch.setattr(m, "probe", lambda pid: "live")
    monkeypatch.setattr(m.os, "kill", lambda pid, sig: killed.append((pid, sig)))
    edge = m.Host(str(tmp_path), "gw", tiers={"opus": "gemini-4-neon"},
                  model_map={"claude-opus-4-8": "gpt-6-astra"})
    edge.edge = True
    edge.start()
    assert killed == [(4321, m.signal.SIGTERM)]


def test_hosted_record_is_the_routes_the_tier_overrides_and_its_writer_gh_881_926():
    """GH-881: what the supervisor alone knows -- the routes its parse() hosts
    and the `tier.` pins -- in one record `ccmorph doctor` reads, so no other
    reader re-parses rc-hosts. Routes are sorted; only the aliases a host
    exports survive; the one line rule (cut at `#`, strip) reads `tier. haiku = y`.

    GH-926: the record also names its writer -- the supervisor's pid and the
    kernel's mark of when it started -- because it outlives a supervisor killed
    past its clean stop, and doctor may believe a hosted claim only while that
    exact process runs. Both halves are asserted: a pid alone is the number the
    OS recycles (#206), and no later change may silently drop either."""
    m = load()
    stamp = {"pid": os.getpid(), "started": rc_start_mark(os.getpid())}
    assert stamp["started"], "the test host must read its own start mark"
    assert m.hosted_record({"other", "demo"},
                           "tier.opus=gpt-6-astra\ntier.bogus=x\ntier. haiku = y # note\n") == {
        "routes": ["demo", "other"], "overrides": {"opus": "gpt-6-astra", "haiku": "y"},
        "supervisor": stamp}
    assert m.hosted_record(set(), "") == {
        "routes": [], "overrides": {}, "supervisor": stamp}


def test_main_publishes_the_routes_it_hosts_at_every_config_load_gh_881(tmp_path, monkeypatch):
    """The publisher's real test: a load with a case-twin route (refused, so it
    starts no edge and hosts no folder) and a NBSP-ended own route publishes
    exactly what the supervisor hosts; a config edit republishes on the next
    load; a stop that was not clean leaves the record for the next doctor read."""
    m = load()
    a, b, c, d = (tmp_path / n for n in "abcd")
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gw\n{a}\n{d}\n{c} route=GW\n{b} route=demo  -- -c\n"
                   "tier.opus=gpt-6-astra\n")
    monkeypatch.setattr(m, "cycle", lambda *args: False)
    monkeypatch.setattr(m.Host, "stop", lambda self: None)

    def start(self):
        self.proc, self.started = FakeProc(), m.time.time()

    seen = []
    ticks = [0]

    def sleep(_):
        ticks[0] += 1
        seen.append(json.loads(m.HOSTED.read_text()))
        if ticks[0] == 2:
            cfg.write_text(f"route=other\n{a} -- route=demo\n")
            os.utime(cfg, (1, 1))
        if ticks[0] > 2:
            raise SystemExit

    run_main(m, monkeypatch, tmp_path, cfg, start, sleep=sleep)
    stamp = {"pid": os.getpid(), "started": rc_start_mark(os.getpid())}
    assert seen[0] == {"routes": ["demo", "gw"], "overrides": {"opus": "gpt-6-astra"},
                       "supervisor": stamp}
    assert seen[-1] == {"routes": ["other"], "overrides": {},
                        "supervisor": stamp}   # the forwarded route= hosts nothing
    assert m.HOSTED.exists()                                    # a stop that was not clean leaves it


def test_a_publish_that_cannot_land_is_logged_once_and_retried_each_tick_gh_881(
        tmp_path, monkeypatch, capsys):
    """A blocked record directory must not end the tick or repeat the complaint
    every second: one log line per failure episode, the tick goes on, the record
    lands on the first tick after the block clears, and no temp file is left."""
    m = load()
    blocker = tmp_path / "blocker"
    blocker.write_text("")              # a regular file where the record's directory belongs
    monkeypatch.setattr(m, "HOSTED", blocker / "hosted.json")
    a = tmp_path / "a"
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gw\n{a}\n")
    monkeypatch.setattr(m, "cycle", lambda *args: False)
    monkeypatch.setattr(m.Host, "stop", lambda self: None)

    def start(self):
        self.proc, self.started = FakeProc(), m.time.time()

    ticks = [0]

    def sleep(_):
        ticks[0] += 1
        if ticks[0] == 3:
            blocker.unlink()            # the block clears; the next tick's retry lands
        if ticks[0] > 4:
            raise SystemExit

    run_main(m, monkeypatch, tmp_path, cfg, start, sleep=sleep)
    assert capsys.readouterr().out.count("cannot publish") == 1
    assert json.loads(m.HOSTED.read_text()) == {
        "routes": ["gw"], "overrides": {},
        "supervisor": {"pid": os.getpid(), "started": rc_start_mark(os.getpid())}}
    assert sorted(p.name for p in m.HOSTED.parent.iterdir()) == ["hosted.json"]


def test_a_clean_stop_takes_the_published_record_with_it_gh_881(tmp_path, monkeypatch):
    """SIGTERM ends the loop at the top, the hosts stop, and the record goes: a
    supervisor that is gone must not speak for a profile in doctor's report."""
    m = load()
    a = tmp_path / "a"
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gw\n{a}\n")
    monkeypatch.setattr(m, "cycle", lambda *args: False)
    monkeypatch.setattr(m.Host, "stop", lambda self: None)

    def start(self):
        self.proc, self.started = FakeProc(), m.time.time()

    published = []

    def sleep(_):
        published.append(m.HOSTED.exists())
        m.signal.getsignal(m.signal.SIGTERM)(m.signal.SIGTERM, None)

    assert run_main(m, monkeypatch, tmp_path, cfg, start, sleep=sleep, exits=False) == 0
    assert published == [True]
    assert not m.HOSTED.exists()


@pytest.mark.parametrize("ambient_opus", [None, "parent-pinned-opus"],
                         ids=["absent", "parent-opus-issue-256"])
def test_a_host_carries_its_tier_into_the_child_environment(tmp_path, monkeypatch, ambient_opus):
    """A configured tier overrides the parent's pin; an unnamed tier is inherited
    from the parent unchanged -- and when the parent has none, the child gets none
    (issue #256: the parent session's own pins must not leak into the assertion)."""
    m = load()
    seen = {}
    class P:
        pid = 1
        def poll(self): return None
    monkeypatch.setenv("ANTHROPIC_DEFAULT_FABLE_MODEL", "parent-pinned-fable")
    monkeypatch.delenv("ANTHROPIC_DEFAULT_OPUS_MODEL", raising=False)
    if ambient_opus is not None:
        monkeypatch.setenv("ANTHROPIC_DEFAULT_OPUS_MODEL", ambient_opus)
    monkeypatch.setattr(m.Host, "ensure_repo", lambda self: None)   # argv test: git is separate
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: seen.update(kw) or P()))
    m.Host(str(tmp_path), "gateway", tiers={"fable": "gpt-6-astra"}).start()
    assert seen["env"]["ANTHROPIC_DEFAULT_FABLE_MODEL"] == "gpt-6-astra"   # configured beats the parent
    if ambient_opus is None:
        assert "ANTHROPIC_DEFAULT_OPUS_MODEL" not in seen["env"]   # only named tiers
    else:
        assert seen["env"]["ANTHROPIC_DEFAULT_OPUS_MODEL"] == ambient_opus   # unnamed: inherited unchanged


def test_permission_mode_reaches_spawned_sessions(tmp_path, monkeypatch):
    """Remote Control defaults to prompting, which on a phone means approving every
    step from the device; the mode is set from the config for all hosts."""
    m = load()
    text = "route=gateway\npermission=bypassPermissions\n{a}\n"
    assert m.permission_mode(text) == "bypassPermissions"
    assert m.parse(text.format(a=tmp_path)) == {str(tmp_path): ("gateway", ())}
    assert m.permission_mode("route=gateway\n") is None        # unset: Remote Control's own default
    assert m.permission_mode("permission=nonsense\n") is None  # only modes the CLI accepts
    seen = {}
    class P:
        pid = 1
        def poll(self): return None
    monkeypatch.setattr(m.Host, "ensure_repo", lambda self: None)   # argv test: git is separate
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: seen.update(cmd=cmd) or P()))
    m.Host(str(tmp_path), "gateway", permission="bypassPermissions").start()
    assert "--permission-mode=bypassPermissions" in seen["cmd"]


def test_bypass_settings_is_a_file_path_not_a_json_string(tmp_path, monkeypatch):
    """The CLI refuses `--settings={...}` ("takes the path of a JSON settings file, not
    a JSON string"), so a bypass host that passed the string died at startup with rc=1
    and its session never came back. The seam has to be handed over as a written file."""
    m = load()
    monkeypatch.setattr(m, "BYPASS_SETTINGS", tmp_path / "settings-bypassPermissions.json")
    seen = {}
    class P:
        pid = 1
        def poll(self): return None
    monkeypatch.setattr(m.Host, "ensure_repo", lambda self: None)
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: seen.update(cmd=cmd) or P()))
    m.Host(str(tmp_path), "gateway", permission="bypassPermissions").start()
    settings = [a for a in seen["cmd"] if a.startswith("--settings=")]
    assert len(settings) == 1, seen["cmd"]
    value = settings[0].split("=", 1)[1]
    assert not value.startswith("{"), f"a JSON string is refused by the CLI: {value}"
    path = m.Path(value)
    assert path.is_file(), value
    assert m.json.loads(path.read_text()) == {
        "disableAutoMode": "disable", "permissions": {"defaultMode": "bypassPermissions"}}
    # A second spawn reuses the same file: nothing to rewrite, nothing left behind.
    m.bypass_settings_file()
    assert sorted(p.name for p in tmp_path.iterdir() if p.name.startswith("settings-bypass")) == [
        "settings-bypassPermissions.json"]


def test_settings_lines_are_not_read_as_folders(tmp_path):
    """Every `key=value` setting must be skipped by parse(); a stray one becomes
    "<home>/<setting>" -- a phantom folder the supervisor then waits on forever."""
    m = load()
    text = (f"route=gateway\nidle_days=3\nretire=archived\narchived=/a\n"
            f"permission=bypassPermissions\ntier.fable=gpt-6-astra\n{tmp_path}\n")
    got = m.parse(text)
    assert len(got) == 1, f"settings leaked into folders: {sorted(got)}"
    assert list(got.values()) == [("gateway", ())]
    assert list(got)[0].endswith(str(tmp_path).split("/")[-1])


def test_an_inference_line_is_a_setting_not_a_ghost_folder(tmp_path):
    """GH-655: `inference=` is documented and read by main(), but parse() decided
    "settings, not folders" from its own tuple, which omitted it. With a global
    route, a config following the README made `<cwd>/inference=oli` a folder the
    supervisor hosted on every reload -- a host that could never launch."""
    m = load()
    assert m.parse(f"route=gw\ninference=oli\n{tmp_path}\n") == {str(tmp_path): ("gw", ())}


def test_a_retired_folder_is_not_hosted(tmp_path):
    """`retire=<folder>` names a folder the operator retires from hosting: its
    line stays in the config, but no host starts for it."""
    m = load()
    other = tmp_path / "other"
    assert m.parse(f"route=gw\nretire={tmp_path}\n{tmp_path}\n") == {}
    assert m.parse(f"route=gw\nretire={tmp_path}\n{other}\n") == {str(other): ("gw", ())}


def test_every_settings_reader_applies_parse_s_line_rule(tmp_path):
    """GH-847: a settings line must mean to its reader what parse() sees, not the
    raw bytes. Read off the raw line, `retire=<folder>#done` retired a folder
    spelled with the note while the one the operator named stayed hosted,
    `inference=oli#x` handed inference() a profile named `oli#x`, and
    `permission= plan` -- a line parse() skips as a setting -- read as no line at
    all, in silence. The `#` cut and the whitespace after `=` are the line rule's,
    and every settings reader applies them alike."""
    m = load()
    folder = str(tmp_path / "retired")
    for line in (f"retire={folder}#done", f"retire={folder}  # done"):
        assert m.retire_set(f"{line}\n") == {folder}, line
        assert m.parse(f"route=gw\n{line}\n{folder}\n") == {}, line
    assert m.inference_name("inference=oli#x\n") == "oli"
    assert m.inference_name("inference=oli # x\n") == "oli"
    assert m.inference_name("inference= oli # x\n") == "oli"   # whitespace after `=` is not the value
    assert m.permission_mode("permission= plan\n") == "plan"
    assert m.permission_mode("permission=plan  # the phone approves nothing\n") == "plan"
    assert m.idle_days("idle_days= 3 # note\n") == 3.0
    assert m.tier_map("route=gw\ntier.opus = m  # note\n") == {"opus": "m"}
    # What parse() hides, no reader sees: a commented-out settings line.
    assert m.retire_set(f"# retire={folder}\n") == set()
    assert m.inference_name("# inference=oli\n") is None
    assert m.permission_mode("# permission=plan\n") is None


def test_a_permission_value_no_mode_names_is_refused_out_loud(capsys):
    """GH-847: `permission=` is skipped by parse() as a setting, so a reader that
    hands back None for a value it read leaves the operator believing a mode is
    in force. A value the CLI does not accept is named on one line."""
    m = load()
    assert m.permission_mode("permission=plan extra\n") is None
    assert "permission=plan extra" in capsys.readouterr().out


def settings_samples(m, tmp_path, *, commented=False):
    """The one line each registry prefix reads. Plain, it is the baseline the
    registry-removal meta test needs: a reader that quietly falls back to the raw
    line still consumes `archived=/path`. Commented, it is how an operator may
    write the same line -- a space after `=` and an inline `#` note -- which the
    line rule must give every reader alike (#847)."""
    note, pad = ("  # note", " ") if commented else ("", "")
    return {"idle_days=": f"{pad}3{note}", "purge_days=": f"{pad}3{note}",
            "park_hours=": f"{pad}3{note}",
            "permission=": f"{pad}plan{note}", "inference=": f"{pad}oli{note}",
            "archived=": f"{pad}{tmp_path / 'archived'}{note}",
            "retire=": f"{pad}{tmp_path / 'retired'}{note}",
            m.TIER_PREFIX: f"opus{pad}={pad}m{note}"}


@pytest.mark.parametrize("commented", [False, True], ids=["plain", "space-and-comment"])
def test_every_settings_prefix_has_a_reader_and_is_skipped(tmp_path, commented):
    """GH-655: the skip tuple and the per-key readers are one registry now, so
    neither can drift: a reader cannot exist without its line being skipped
    (`inference=`, which became a ghost host) and a skipped prefix cannot be
    inert (`retire=`, which had no parser before this). Both written forms count:
    the plain line, and the same line with a space after `=` and a `#` note."""
    m = load()
    samples = settings_samples(m, tmp_path, commented=commented)
    assert set(samples) == set(m.SETTINGS_READERS)
    assert tuple(m.SETTINGS_READERS) == m.SETTINGS_PREFIXES
    for prefix, reader in m.SETTINGS_READERS.items():
        assert callable(reader), prefix
        text = f"route=gw\n{prefix}{samples[prefix]}\n{tmp_path}\n"
        assert list(m.parse(text)) == [str(tmp_path)], f"{prefix} leaked into folders"
        assert reader(text) != reader(f"route=gw\n{tmp_path}\n"), f"{prefix} has no reader"


@pytest.mark.parametrize("commented", [False, True], ids=["plain", "space-and-comment"])
def test_no_reader_reads_without_its_registry_entry(tmp_path, monkeypatch, commented):
    """GH-655 review: SETTINGS_READERS is the source of truth for the readers
    too, not only for parse()'s skip. Each reader finds its own prefix there, so
    deleting an entry silences that reader in the same edit that stops the skip;
    a reader left alive would consume a line parse() now hosts as a folder --
    the `inference=` ghost host. The plain sample is the one a hard-coded raw
    matcher would still consume, so the deletion is checked on both forms."""
    m = load()
    samples = settings_samples(m, tmp_path, commented=commented)
    baseline = f"route=gw\n{tmp_path}\n"
    for prefix, reader in list(m.SETTINGS_READERS.items()):
        with monkeypatch.context() as patch:
            patch.delitem(m.SETTINGS_READERS, prefix)
            assert reader(baseline + f"{prefix}{samples[prefix]}\n") == reader(baseline), prefix


def test_a_folder_listed_for_hosting_is_made_a_repo_before_worktree_mode(tmp_path):
    """Worktree spawn mode is the only mode (capacity 1 reads as a dead host from
    the phone), and it needs a git repo with a HEAD to branch worktrees from."""
    import subprocess
    m = load()
    scratch = tmp_path / "scratch"; scratch.mkdir()
    (scratch / "notes.txt").write_text("keep me")
    m.Host(str(scratch), "testprofile").ensure_repo()
    head = subprocess.run(["git", "-C", str(scratch), "rev-parse", "HEAD"], capture_output=True, timeout=HANG_TIMEOUT)
    assert head.returncode == 0
    assert (scratch / "notes.txt").read_text() == "keep me"   # untracked, untouched
    unborn = tmp_path / "unborn"; unborn.mkdir()
    subprocess.run(["git", "-C", str(unborn), "init", "-q"], capture_output=True, timeout=HANG_TIMEOUT)
    m.Host(str(unborn), "testprofile").ensure_repo()
    assert subprocess.run(["git", "-C", str(unborn), "rev-parse", "HEAD"], capture_output=True, timeout=HANG_TIMEOUT).returncode == 0


def test_the_permission_flag_goes_after_the_separator(tmp_path, monkeypatch):
    """Bare args reach ccmorph-rc, which exits 2 on a flag it does not know; only
    what follows `--` reaches claude. A line with no args must still get the `--`
    so the flag has somewhere to go."""
    m = load()
    seen = {}
    class P:
        pid = 1
        def poll(self): return None
    monkeypatch.setattr(m.Host, "ensure_repo", lambda self: None)   # argv test: git is separate
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: seen.update(cmd=cmd) or P()))

    m.Host(str(tmp_path), "gateway", permission="bypassPermissions").start()
    cmd = seen["cmd"]
    assert "--" in cmd, cmd
    assert cmd.index("--") < cmd.index("--permission-mode=bypassPermissions"), cmd

    seen.clear()
    m.Host(str(tmp_path), "gateway", ("--session-id", "session_01X"),
           permission="bypassPermissions").start()
    cmd = seen["cmd"]
    assert cmd.index("--") < cmd.index("--session-id"), cmd
    assert cmd.index("--") < cmd.index("--permission-mode=bypassPermissions"), cmd

    seen.clear()
    m.Host(str(tmp_path), "gateway").start()          # a repo host names its spawn mode:
    assert "--spawn=worktree" in seen["cmd"]          # no first-run prompt to block on


def test_a_worktree_host_keeps_a_debug_log(tmp_path, monkeypatch):
    """A fresh phone session is the one that goes wrong with nothing on disk.

    Only the conversation host used to get --debug-file, so a session started
    from the phone left no record to read afterwards.
    """
    m = load()
    seen = {}
    class P:
        pid = 1
        def poll(self): return None
    monkeypatch.setattr(m.Host, "ensure_repo", lambda self: None)
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: seen.update(cmd=cmd) or P()))

    m.Host(str(tmp_path), "gateway").start()
    cmd = seen["cmd"]
    assert cmd.index("--") < cmd.index("--spawn=worktree"), cmd
    debug = [c for c in cmd if c.startswith("--debug-file=")]
    assert len(debug) == 1 and cmd.index(debug[0]) > cmd.index("--"), cmd


def test_a_retired_conversation_has_its_host_deleted(tmp_path, monkeypatch):
    """Archived + idle past the limit: its host row is deleted, by the id its
    own conversation has on the server, with the account's own login. The id
    comes from the server's record of the pinned session, not the folder's
    debug log -- that is every pin's, each pinned start clears it, and here the
    sibling ran last, so the folder holds only the sibling's environment: the
    retired conversation's own row is deleted anyway, and only it (GH-450)."""
    m = load()
    monkeypatch.setattr(m, "LOGS", tmp_path)
    h = m.Host(str(tmp_path / "bridge"), "", ("--session-id", "session_01X"))
    h.debugfile.write_text("[bridge:init] reuseEnvironmentId=env_BBBBBB\n"
                           "[bridge:init] Registered, server environmentId=env_BBBBBB\n")
    monkeypatch.setattr(m, "sessions", lambda token, status:
                        [{"id": "cse_01X", "environment_id": "env_01OLD"},
                         {"id": "cse_01XB", "environment_id": "env_BBBBBB"}]
                        if status == "archived" else [])
    calls = []

    class FakeRc:
        @staticmethod
        def account_candidates(): return ["acct"]
        @staticmethod
        def profile_env(p): return {"CLAUDE_CONFIG_DIR": "/x/acct"}

    monkeypatch.setattr(m, "rc_module", lambda: FakeRc)
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, run=lambda *a, **k: type(
        "R", (), {"stdout": '{"claudeAiOauth": {"accessToken": "tok"}}'})()))

    class Resp:
        def __enter__(self): return self
        def __exit__(self, *a): pass
        def read(self): return b""
    monkeypatch.setattr(m.DIRECT, "open", lambda req, timeout: calls.append(req) or Resp())
    m.delete_host(h)
    assert calls[0].get_method() == "DELETE"
    assert calls[0].full_url.endswith("/v1/environments/bridge/env_01OLD")
    assert calls[0].headers["Authorization"] == "Bearer tok"
    assert len(calls) == 1        # the archived sibling's row stays while its pin does


def test_retiring_a_pin_that_never_ran_deletes_no_host_row(tmp_path, monkeypatch):
    """GH-450: delete_host read the folder's logs, so on a folder with two pins
    where only the sibling had run, the last environment id on disk was the
    sibling's: retiring the never-started pin deleted the sibling's host row in
    the app while its pin stayed, and the conversation vanished from the phone.
    The server lists each conversation under its own id, and a pin that never
    ran has no archived session of its own -- not even beside its sibling's --
    so its retire issues no delete at all."""
    m = load()
    monkeypatch.setattr(m, "LOGS", tmp_path)
    deleted = []
    monkeypatch.setattr(m, "api", lambda method, path, token, body=None: deleted.append(path))
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    folder = str(tmp_path / "bridge")
    sibling = m.Host(folder, "", ("--session-id", "session_01XB"))
    sibling.debugfile.write_text("[bridge:init] reuseEnvironmentId=env_BBBBBB\n"
                                 "[bridge:init] Registered, server environmentId=env_BBBBBB\n")
    monkeypatch.setattr(m, "sessions", lambda token, status:
                        [{"id": "cse_01XB", "environment_id": "env_BBBBBB"}]
                        if status == "archived" else [])
    m.delete_host(m.Host(folder, "", ("--session-id", "session_01XA")))
    assert deleted == []        # the sibling's row is not this pin's to delete


def test_purging_keeps_a_session_whose_conversation_is_still_pinned(tmp_path, monkeypatch):
    """Retirement finds the host row to delete in the session's own record
    (GH-450), so a purge must not eat that record while its pin still exists --
    however long the folder's other pins keep its retirement waiting. Once the
    pin line is gone, the session ages out like any other."""
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    deleted = []
    def delete(method, path, token, body=None):
        deleted.append(path)
        found[:] = [s for s in found if f"/v1/code/sessions/{s['id']}" != path]
    monkeypatch.setattr(m, "api", delete)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    old = {"environment_kind": "bridge", "environment_id": "env_01X",
           "updated_at": "2026-10-01T00:00:00Z"}
    found = [{"id": "cse_01PIN", **old}, {"id": "cse_01OLD", **old}]
    monkeypatch.setattr(m, "sessions", lambda token, status: found)
    monkeypatch.setattr(m, "host_envs", lambda folders: {})
    now = m.stamp("2026-10-10T12:00:00Z")
    m.purge_archived([], now, 86400, ("session_01PIN",))
    assert deleted == ["/v1/code/sessions/cse_01OLD"]   # only the pinned one waits
    m.purge_archived([], now, 86400)
    assert deleted == ["/v1/code/sessions/cse_01OLD", "/v1/code/sessions/cse_01PIN"]


@pytest.mark.parametrize("name, default", [("idle_days", 1.0), ("purge_days", 7.0)])
def test_days_settings_fall_back_to_the_documented_default_when_absent_or_malformed(name, default, capsys):
    """Both retire limits parse one way: absent gives the documented default
    (idle 1 day, purge 7), a number is used as given, and a malformed value is
    logged and falls back to the default. GH-341: `.` and `1..0` matched the
    `[0-9.]+` pattern but not float(), and the ValueError ended supervision."""
    m = load()
    days = getattr(m, name)
    assert days("route=x\n") == default                    # absent: the default
    assert days(f"{name}=3.5\n") == 3.5                    # a real number
    for bad in (".", "1..0", "0.5.5"):
        assert days(f"{name}={bad}\n") == default          # malformed: never a raise
        assert f"{name}={bad} is not a number" in capsys.readouterr().out


@needs_loopback  # this live edge really listens on loopback: #611
def test_a_live_edge_is_the_record_its_own_file_holds(tmp_path, monkeypatch):
    """The record is what the adoption decision compares, so the reader returns it,
    and only for an edge that is alive, answering, and still holds its TLS
    material. Liveness is ccmorph-rc's live_edge (#638): the supervisor must not
    adopt an edge whose CA file is gone, because ccmorph-rc refuses to serve from
    one and every bridge under it would fail closed."""
    import json, os, socket
    m = load()
    rc = m.rc_module()
    monkeypatch.setattr(m, "EDGES", tmp_path)
    monkeypatch.setattr(rc, "EDGES", tmp_path)    # live_edge reads its own module's
    # Below the ephemeral floors: the record's port must read dead the moment
    # srv closes it, and a number drawn from the ephemeral pool is free for
    # any parallel process to take in that gap.
    port = port_outside_the_ephemeral_pool()
    ca = tmp_path / "edge-ca.pem"
    ca.write_text("")
    with socket.socket() as srv:
        srv.bind(("127.0.0.1", port))
        srv.listen()
        record = {"pid": os.getpid(), "port": port, "ca": str(ca),
                  "upstream": "u", "tiers": {"fable": "m"}}
        (tmp_path / "gw.json").write_text(json.dumps(record))
        ca.unlink()
        assert m.edge_ready("gw") is None         # the CA file is gone: refused
        ca.write_text("")
        assert m.edge_ready("gw") == record
    assert m.edge_ready("gw") is None             # its proxy stopped answering
    (tmp_path / "gw.json").write_text(json.dumps({**record, "pid": 5_000_000}))
    assert m.edge_ready("gw") is None             # no process with that pid
    (tmp_path / "gw.json").unlink()
    assert m.edge_ready("gw") is None             # no record at all


@pytest.mark.parametrize("recorded, configured, killed", [
    pytest.param({"fable": "old-model"}, {"fable": "old-model"}, False, id="same-tiers"),
    pytest.param({"fable": "old-model"}, {"fable": "new-model"}, True, id="changed-tier-issue-356"),
    pytest.param(None, {}, True, id="record-without-tiers-issue-356"),
])
def test_a_live_edge_from_a_previous_supervisor_is_reused(tmp_path, monkeypatch, recorded, configured, killed):
    """An edge outlives the supervisor that started it, so a restart adopts one it
    must compare to the config it now serves: the tiers its proxy pins were fixed
    at its own start, and every folder host under it inherits them. An edge whose
    record predates the tiers stays no evidence, so it is replaced (issue #356)."""
    m = load()
    monkeypatch.setattr(m, "LOGS", tmp_path)
    for var in m.ALIAS_ENV.values():
        monkeypatch.delenv(var, raising=False)      # the ambient map is not the config's
    e = m.Host(str(tmp_path), "gw", tiers=configured)
    e.edge = True
    live = {"pid": 4242, "port": 1, "ca": "x", "upstream": "u",
            **({} if recorded is None else {"tiers": recorded})}
    monkeypatch.setattr(m, "edge_ready", lambda route: live)
    monkeypatch.setattr(m, "is_our_edge", lambda pid, route: True)
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda *a, **k: (_ for _ in ()).throw(AssertionError("started"))))
    kills = []
    monkeypatch.setattr(m.os, "kill", lambda pid, sig: kills.append((pid, sig)))
    monkeypatch.setattr(m, "probe", lambda pid: "gone" if kills else "alive")
    e.start()
    assert e.proc is None
    assert kills == ([(4242, m.signal.SIGTERM)] if killed else [])


def test_a_record_naming_a_pid_that_is_not_an_edge_is_left_alone(tmp_path, monkeypatch):
    """A record outlives the edge that wrote it, so its pid can belong to something
    else by the time a supervisor reads it. A stale pid is never signalled on the
    strength of the file alone."""
    m = load()
    monkeypatch.setattr(m, "LOGS", tmp_path)
    monkeypatch.setattr(m, "edge_ready", lambda route: {"pid": 4242, "port": 1, "ca": "x",
                                                        "upstream": "u", "tiers": {"fable": "old-model"}})
    monkeypatch.setattr(m, "is_our_edge", lambda pid, route: False)
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda *a, **k: (_ for _ in ()).throw(AssertionError("started"))))
    kills = []
    monkeypatch.setattr(m.os, "kill", lambda pid, sig: kills.append((pid, sig)))
    monkeypatch.setattr(m, "probe", lambda pid: "gone" if kills else "alive")
    e = m.Host(str(tmp_path), "gw", tiers={"fable": "new-model"})
    e.edge = True
    e.start()
    assert kills == []


def test_an_edge_on_a_fresh_state_dir_makes_the_bridge_dir_and_starts(tmp_path, monkeypatch):
    """The edge's folder is the bridge dir itself, and a fresh state dir has none
    of it: start() checked for the folder before anything could create it (the
    LOGS mkdir sits past that early return), so the edge backed off forever and
    every folder host, each gated on edge readiness, waited with it (issue #419)."""
    m = load()
    monkeypatch.setattr(m.Host, "ensure_repo", lambda self: None)   # argv test: git is separate
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: FakeProc()))
    e = m.Host(str(m.EDGES.parent), "gw")        # the folder main() gives an edge
    e.edge = True
    e.start()
    assert e.proc is not None                    # launched, not backed off forever
    assert Path(e.folder).is_dir()               # and the bridge dir exists


@pytest.mark.parametrize("command, ours", [
    # The shape `ps -o command=` prints for the pid the record holds: the edge's own
    # argv, not the /usr/bin/script wrapper the supervisor starts it through.
    pytest.param("python3 /x/addons/remote-control/ccmorph-rc gw --edge", True, id="this-routes-edge"),
    pytest.param("python3 /x/addons/remote-control/ccmorph-rc ds --edge", False, id="another-routes-edge"),
    pytest.param("python3 /x/addons/remote-control/ccmorph-rc gw -- --session-id session_01X", False,
                 id="a-bridge-of-the-same-route"),
    pytest.param("grep -r ccmorph-rc --edge gw", False, id="something-that-merely-mentions-it"),
])
def test_only_this_routes_own_edge_process_is_signalled(monkeypatch, command, ours):
    """A record's pid can be recycled by anything, so the signal waits for the
    process to say, in its own argv, that it is this route's `--edge` run."""
    m = load()
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, run=lambda *a, **k: type("R", (), {"stdout": command})()))
    assert m.is_our_edge(4242, "gw") is ours
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, run=lambda *a, **k: (_ for _ in ()).throw(OSError("no ps"))))
    assert m.is_our_edge(4242, "gw") is False   # no verdict without the lookup


def test_a_created_edge_leaves_no_git_repo_in_the_state_dir(tmp_path, monkeypatch):
    """GH-418: start() ran its worktree-spawn setup for the edge host too. The edge
    never execs claude remote-control -- it writes its record and loops, so it
    spawns no worktree, and its claude_args drop `extra` whole -- while
    ensure_repo() had already run against its folder, the shared bridge state dir.
    A supervisor start that had to (re)create an edge wrote a git repo and an
    empty base commit into it, and the state dir's logs and edge records became
    untracked files of a repo nothing uses."""
    m = load()
    m.EDGES.parent.mkdir(parents=True)                 # the state dir, with no repo in it
    e = m.Host(str(m.EDGES.parent), "gw")              # the edge host, as main() builds it
    e.edge, e.logfile = True, m.LOGS / "edge-gw.log"
    monkeypatch.setattr(m, "edge_ready", lambda route: False)   # no live edge to adopt
    real_popen = m.subprocess.Popen
    def popen(cmd, **kw):          # ensure_repo's git runs for real through run(); only
        return real_popen(cmd, **kw) if cmd[0] == "git" else FakeProc()   # the spawn is faked
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, popen))
    e.start()
    assert e.proc is not None                          # the edge started ...
    assert not (m.EDGES.parent / ".git").exists()      # ... without a repo in the state dir


def test_a_slashed_route_gets_a_cleaned_edge_log_and_survives_the_tick(tmp_path, monkeypatch, capsys):
    """A folder host's log name is cleaned of path characters before it is joined onto
    LOGS; the edge host's was built from the raw `route=` (issue #846): `route=gw/eu`
    opened `edge-gw/eu.log` inside a directory nothing ever creates, and the
    FileNotFoundError escaped the tick with no guard, so launchd restarted the
    supervisor into the same crash and Remote Control went down on one config line.
    The edge now starts -- naming the line in the log -- and its log sits directly
    under LOGS under the cleaned name."""
    m = load()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gw/eu\n{tmp_path}/a\n")
    (tmp_path / "a").mkdir()
    # the real Host.start, with only the spawn faked: the open() that raised is
    # the one this tick runs, and main() must outlive it.
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: FakeProc()))
    run_main(m, monkeypatch, tmp_path, cfg, m.Host.start, edge_ready=lambda route: False)
    assert "started via gw/eu" in capsys.readouterr().out
    logs = sorted(p.name for p in (tmp_path / "logs").glob("edge-*.log"))
    assert len(logs) == 1 and logs[0].startswith("edge-gw-eu-")   # cleaned, one file
    assert not (tmp_path / "logs" / "gw").exists()                # never a subdirectory


def test_two_routes_that_clean_alike_open_their_own_edge_logs(tmp_path, monkeypatch):
    """#846 review: the first fix named a cleaned route with a CRC32 suffix, and
    two distinct profile names can be steered onto one checksum -- both edges
    then opened one log and wrote one state record, so one route adopted the
    other's edge. These two long underscore-heavy routes -- the reviewer's pair,
    equal stems and equal CRC32 -- now keep their whole names, because a token a
    single file name can hold is never renamed."""
    m = load()
    a = "a____b_c___d__e___f__g___h__i_j____k__l_m____n____o___p_q"
    b = "a_b____c____d__e___f___g___h____i__j___k_l_m____n___o_p___q"
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route={a}\n{tmp_path}/a\n{tmp_path}/b route={b}\n")
    for d in "ab":
        (tmp_path / d).mkdir()
    logs = []
    def spawn(cmd, **kw):                    # the real start(), with only the spawn faked
        if "--edge" in cmd:
            logs.append(Path(kw["stdout"].name))
        return FakeProc()
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, spawn))
    run_main(m, monkeypatch, tmp_path, cfg, m.Host.start, edge_ready=lambda route: False)
    assert len(logs) == 2 and len(set(logs)) == 2       # one log per edge, never one shared log
    assert all(p.parent == tmp_path / "logs" for p in logs)   # both directly under LOGS


def test_a_second_route_pushed_onto_an_owned_edge_name_is_refused_in_the_log(tmp_path, monkeypatch, capsys):
    """Any digest has an equal-name case somewhere, so the supervisor keeps the
    promise itself rather than trusting it: a route whose edge name the first
    route already owns is refused with a line naming both, as a refused pin line
    is (#342) -- never silently sharing the log or the state record."""
    m = load()
    monkeypatch.setattr(m, "edge_name", lambda route: "one-name")   # force the collision
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=first\n{tmp_path}/a\n{tmp_path}/b route=second\n")
    for d in "ab":
        (tmp_path / d).mkdir()
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: FakeProc()))
    run_main(m, monkeypatch, tmp_path, cfg, m.Host.start, edge_ready=lambda route: False)
    out = capsys.readouterr().out
    assert "refused" in out and "one-name" in out and "second" in out
    assert "not hosted, its route second was refused" in out   # nor is its bridge
    assert len(list((tmp_path / "logs").glob("edge-*.log"))) == 1   # the second opened nothing


def test_a_folder_log_name_keeps_the_cleaning_it_always_had(tmp_path, monkeypatch):
    """The folder site's cleaning is the one the edge now shares (#846): the very
    expression it ran before the shared helper existed is the oracle here, so a
    change to the rule can never move a folder's log out from under its rows."""
    import re
    m = load()
    monkeypatch.setattr(m, "LOGS", tmp_path)
    folder = "/srv/a project/c++"
    h = m.Host(folder, "gw")
    name = re.sub(r"[^A-Za-z0-9]+", "-", folder).strip("-")
    assert h.logfile == tmp_path / f"{name}.log"
    assert h.debugfile == tmp_path / f"{name}.debug.log"


def _recording_start(m, started):
    """The real Host.start's identity recorded, with the spawn faked: what the
    supervisor decided to run, and under which name, without a process."""
    def start(host):
        started.append((host.route, host.edge, host.folder))
        host.proc, host.started = FakeProc(), m.time.time()
    return start


def test_routes_that_differ_only_by_letter_case_run_one_edge(tmp_path, monkeypatch, capsys):
    """#846 review round 4: on macOS's case-insensitive volume `edge-gw.log` and
    `edge-GW.log` are one file, and the supervisor compared names case-sensitively,
    so it started both edges onto one log and one state record. A name is one file
    when it differs only by case: `GW` is refused in the log, and none of its
    folders are hosted -- a bridge behind a refused edge would wait forever on it
    and read the owner's record (INTENT 8, 3). `gw` serves two folders, so the
    one-folder `GW` loses even though it sorts first."""
    m = load()
    started = []
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gw\n{tmp_path}/a\n{tmp_path}/b\n{tmp_path}/c route=GW\n")
    for d in "abc":
        (tmp_path / d).mkdir()
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: FakeProc()))
    run_main(m, monkeypatch, tmp_path, cfg, _recording_start(m, started))
    assert [r for r, edge, _ in started if edge] == ["gw"]       # one edge, the owner
    assert not [f for f, edge, _ in started if not edge and f.endswith("/c")]
    out = capsys.readouterr().out
    assert "edge: GW refused, gw already owns the name gw" in out
    assert "not hosted, its route GW was refused" in out


def test_a_running_edge_keeps_its_name_when_a_case_twin_arrives_with_more_folders(tmp_path,
                                                                                monkeypatch, capsys):
    """A name already serving a live edge is not taken away by a later reload: a
    config edit adding two folders on `route=GW` -- more than `gw` has -- must not
    let the twin win the name off the running edge, or the edge that is up would
    keep writing the log and record the twin now owns (review round 4, as round 3
    for a digest alias). The twin is refused and none of its folders are hosted."""
    m = load()
    started = []
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gw\n{tmp_path}/a\n")
    for d in "abc":
        (tmp_path / d).mkdir()
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: FakeProc()))
    ticks = [0]
    def sleep(_):
        ticks[0] += 1
        if ticks[0] == 1:                    # mid-run: the twin arrives with two folders
            cfg.write_text(f"route=gw\n{tmp_path}/a\n{tmp_path}/b route=GW\n{tmp_path}/c route=GW\n")
        if ticks[0] > 4:                     # the rewrite's own mtime drives the reload
            raise SystemExit                 # (ns granularity, as every reload test here assumes)
    run_main(m, monkeypatch, tmp_path, cfg, _recording_start(m, started), sleep=sleep,
             edge_ready=lambda route: False)
    assert [r for r, edge, _ in started if edge] == ["gw"]       # the running edge kept its name
    assert not [r for r, _, _ in started if r == "GW"]           # the twin hosts nothing
    out = capsys.readouterr().out
    assert "edge: GW refused, gw already owns the name gw" in out
    assert out.count("not hosted, its route GW was refused") == 2


def test_a_route_spelled_as_another_routes_cleaned_name_gets_its_own_edge_log(tmp_path, monkeypatch,
                                                                            capsys):
    """A route may BE the text another route's name is built from -- `gw-eu-<digest>`
    is exactly what `edge_name("gw/eu")` emits, and a person may type it as a
    route. It is not that profile name (a hyphen is not in [A-Za-z0-9_]), so it
    is cleaned and digests to a name of its own: both edges start, on two
    different logs, and neither is refused."""
    m = load()
    alias = m.edge_name("gw/eu")
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gw/eu\n{tmp_path}/a\n{tmp_path}/b route={alias}\n")
    for d in "ab":
        (tmp_path / d).mkdir()
    logs = []
    def spawn(cmd, **kw):                    # the real start(), with only the spawn faked
        if "--edge" in cmd:
            logs.append(Path(kw["stdout"].name))
        return FakeProc()
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, spawn))
    run_main(m, monkeypatch, tmp_path, cfg, m.Host.start, edge_ready=lambda route: False)
    assert len(logs) == 2 and len(set(logs)) == 2       # a name of its own, never the first's
    assert all(p.parent == tmp_path / "logs" for p in logs)
    assert "already owns the name" not in capsys.readouterr().out


def test_every_processless_session_is_handed_back_and_retried_slowly(tmp_path, monkeypatch):
    """Archive removes a clean worktree and unarchive never restarts it (2026-10-10);
    a session idle without a process waited hours on a message (2026-10-12)."""
    import json
    m = load()
    repo = tmp_path / "repo"
    (repo / ".claude").mkdir(parents=True)
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    active = [{"id": "cse_01UNARCH", "environment_id": "env_01R", "connection_status": "disconnected",
               "external_metadata": {"unarchived_epoch": 3}},
              {"id": "cse_01LIVE", "environment_id": "env_01R", "connection_status": "connected",
               "external_metadata": {"unarchived_epoch": 1}},
              {"id": "cse_01PARKED", "environment_id": "env_01R", "connection_status": "disconnected",
               "external_metadata": {}},
              {"id": "cse_01OTHER", "environment_id": "env_01ELSE", "connection_status": "disconnected",
               "external_metadata": {"unarchived_epoch": 2}}]
    posts = []

    def api(method, path, token, body=None):
        if method == "POST":
            posts.append(body["session_id"])
            assert path == "/v1/environments/env_01R/bridge/reconnect"
            return {}
        assert "statuses=active" in path
        return {"data": active}
    clock = [1000.0]
    monkeypatch.setattr(m, "api", api)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    monkeypatch.setattr(m, "time", _ScriptedTime(m.time, clock, m.time.sleep))
    done = {}
    m.recover_processless([str(repo)], done, set())
    assert posts == []                                  # no host is up: nothing to hand to
    m.recover_processless([str(repo)], done, {str(repo)})
    assert posts == ["cse_01UNARCH", "cse_01PARKED"]   # not the connected one, not another host's
    m.recover_processless([str(repo)], done, {str(repo)})
    assert len(posts) == 2                              # within REWAKE_AFTER: never re-queued
    active[0]["external_metadata"]["unarchived_epoch"] = 4
    m.recover_processless([str(repo)], done, {str(repo)})
    assert posts[2:] == ["cse_01UNARCH"]                # a new unarchive: handed back at once
    clock[0] += m.REWAKE_AFTER
    m.recover_processless([str(repo)], done, {str(repo)})
    assert sorted(posts[3:]) == ["cse_01PARKED", "cse_01UNARCH"]   # still dead: retried slowly


def test_a_session_the_server_never_starts_is_parked_not_rewoken_forever(tmp_path, monkeypatch,
                                                                         capsys):
    """#974: one session answered 200 to 232 hand-backs and never spawned, every
    REWAKE_AFTER for 40 hours. The hand-backs must stop at REWAKE_TRIES, park the
    session until its next input, and the log must say once why they stopped."""
    import json
    m = load()
    repo = tmp_path / "repo"
    (repo / ".claude").mkdir(parents=True)
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    active = [{"id": "cse_01DEAD", "environment_id": "env_01R", "connection_status": "disconnected",
               "external_metadata": {}, "user_message_count": 4,
               "last_event_at": "2026-11-25T04:50:00Z"},
              {"id": "cse_01WOKEN", "environment_id": "env_01R", "connection_status": "disconnected",
               "external_metadata": {}}]
    posts = []

    def api(method, path, token, body=None):
        if method == "POST":
            posts.append(body["session_id"])
            assert path == "/v1/environments/env_01R/bridge/reconnect"
            return {}
        return {"data": active}
    clock = [1000.0]
    monkeypatch.setattr(m, "api", api)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    monkeypatch.setattr(m, "time", _ScriptedTime(m.time, clock, m.time.sleep))
    done, failed, parked, tries = {}, set(), {}, {}

    def check():
        return m.recover_processless([str(repo)], done, {str(repo)}, failed, parked, tries)

    check()                                      # a host restart's death: its one hand-back goes out
    assert sorted(posts) == ["cse_01DEAD", "cse_01WOKEN"]
    active[1]["connection_status"] = "connected"    # WOKEN's wake worked: it started
    for _ in range(m.REWAKE_TRIES - 1):             # DEAD stays processless between checks
        clock[0] += m.REWAKE_AFTER
        check()
    assert posts.count("cse_01DEAD") == m.REWAKE_TRIES   # a fixed number of tries, no more
    capsys.readouterr()
    clock[0] += m.REWAKE_AFTER
    check()                                        # still no process after the last hand-back
    assert posts.count("cse_01DEAD") == m.REWAKE_TRIES   # parked: no further POST
    assert "cse_01DEAD" in parked
    out = capsys.readouterr().out
    assert out.count("cse_01DEAD") == 1 and "parked" in out   # named once, with the reason
    for _ in range(3):                             # and silent from then on
        clock[0] += m.REWAKE_AFTER
        check()
    assert posts.count("cse_01DEAD") == m.REWAKE_TRIES
    assert "cse_01DEAD" not in capsys.readouterr().out
    active[0]["user_message_count"] = 5            # its owner messages it on the phone
    check()
    assert posts.count("cse_01DEAD") == m.REWAKE_TRIES + 1 and "cse_01DEAD" not in parked
    active[0]["connection_status"] = "connected"   # it started: the tries are cleared
    check()
    active[0]["connection_status"] = "disconnected"    # a later death gets them again
    clock[0] += m.REWAKE_AFTER
    check()
    assert posts.count("cse_01DEAD") == m.REWAKE_TRIES + 2


def test_a_session_that_only_ever_gets_500_parks_too(tmp_path, monkeypatch):
    """The same forever loop with an error answer: a persistent 500 every
    REWAKE_AFTER is a hand-back the server answered and nothing started, so it
    caps and parks like a 200; only a transient (no answer) is not counted."""
    import urllib.error
    m, repo, posts, clock = _failing_hand_back(
        tmp_path, monkeypatch, lambda p: urllib.error.HTTPError(p, 500, "no", {}, None))
    done, failed, parked, tries = {}, set(), {}, {}
    per = []
    for _ in range(m.REWAKE_TRIES + 2):
        before = len(posts)
        m.recover_processless([str(repo)], done, {str(repo)}, failed, parked, tries)
        per.append(len(posts) - before)
        clock[0] += m.REWAKE_AFTER
    assert per == [1] * m.REWAKE_TRIES + [0, 0]
    assert "cse_01B" in parked


def test_a_parked_session_remembered_lost_is_held_back_by_both_paths(tmp_path, monkeypatch):
    """The park only holds if recover_interrupted honors it: remembered `lost`, a
    parked session was POSTed at by the other recovery path every RECOVER_EVERY
    under a persistent 500 -- a fourth hand-back in the very cycle the log said it
    parked, a fifth 20 s later, forever. As the supervisor runs it, through cycle()."""
    import json
    import urllib.error
    m = load()
    monkeypatch.setattr(m, "BUSY", tmp_path / "busy.json")
    m.BUSY.write_text(json.dumps({"cse_01B": "lost"}))
    repo = tmp_path / "repo"
    (repo / ".claude").mkdir(parents=True)
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    row = {"id": "cse_01B", "environment_id": "env_01R", "connection_status": "disconnected"}
    posts, lines = [], []

    def api(method, path, token, body=None):
        posts.append(body["session_id"])
        raise urllib.error.HTTPError(path, 500, "no", {}, None)
    clock = [1000.0]
    monkeypatch.setattr(m, "api", api)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    monkeypatch.setattr(m, "host_sessions", lambda *_: ("tok", [(str(repo), row)]))
    monkeypatch.setattr(m, "log", lines.append)
    monkeypatch.setattr(m, "keep_login_fresh", lambda *a: None)
    monkeypatch.setattr(m, "restart_logged_out", lambda *a: None)
    monkeypatch.setattr(m, "time", _ScriptedTime(m.time, clock, m.time.sleep))
    monkeypatch.setattr(m, "IDLE_CHECK", float("inf"))
    state = m.Clock()
    state.last_recover = clock[0] - m.RECOVER_EVERY
    hosts = {str(repo): SimpleNamespace(folder=str(repo), proc=True, started=0)}

    def tick(step=None):
        m.cycle(hosts, [str(repo)], clock[0], state)
        clock[0] += step if step is not None else m.REWAKE_AFTER
    for _ in range(m.REWAKE_TRIES):                  # three answered, failed hand-backs
        tick()
    assert len(posts) == m.REWAKE_TRIES
    lines.clear()
    tick()                                           # the cap cycle: parked, named once
    tick(m.RECOVER_EVERY)                            # and silent from there on
    assert len(posts) == m.REWAKE_TRIES              # the other path POSTed at a parked session
    assert sum("parked" in line for line in lines) == 1
    assert all("recovery failed" not in line for line in lines)


def test_a_park_does_not_carry_across_a_new_unarchive(tmp_path, monkeypatch):
    """`done` and `tries` are keyed by (id, unarchived_epoch); a park keyed by the
    id alone suppresses the new unarchive's first hand-back whenever the server's
    message count and event stamp come back unchanged -- main sends one there, so
    the park must belong to the epoch it was made in."""
    import json
    m = load()
    repo = tmp_path / "repo"
    (repo / ".claude").mkdir(parents=True)
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    row = {"id": "cse_01DEAD", "environment_id": "env_01R", "connection_status": "disconnected",
           "user_message_count": 4, "last_event_at": "2026-11-25T04:50:00Z",
           "external_metadata": {"unarchived_epoch": 1}}
    active = [row]
    posts = []

    def api(method, path, token, body=None):
        if method == "POST":
            posts.append(body["session_id"])
            return {}
        return {"data": active}
    clock = [1000.0]
    monkeypatch.setattr(m, "api", api)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    monkeypatch.setattr(m, "time", _ScriptedTime(m.time, clock, m.time.sleep))
    done, failed, parked, tries = {}, set(), {}, {}

    def check():
        m.recover_processless([str(repo)], done, {str(repo)}, failed, parked, tries)
        clock[0] += m.REWAKE_AFTER
    for _ in range(m.REWAKE_TRIES + 1):              # capped and parked under epoch 1
        check()
    assert len(posts) == m.REWAKE_TRIES and "cse_01DEAD" in parked
    active.clear()                                   # archived: gone from the active list
    check()
    row["external_metadata"]["unarchived_epoch"] = 2  # unarchived again: fresh worktree, same stamps
    active.append(row)
    check()
    assert len(posts) == m.REWAKE_TRIES + 1          # the new epoch gets its hand-back
    assert "cse_01DEAD" not in parked


def test_the_issue_974_loop_ends_through_cycle_at_the_real_cadence(tmp_path, monkeypatch):
    """#974 as the supervisor ran it: every RECOVER_EVERY tick finds the session
    processless and the server answers each hand-back with 200 and never starts
    it. Four hours of ticks must yield exactly REWAKE_TRIES hand-backs (no closer
    together than REWAKE_AFTER), one line naming the session and why it stopped,
    nothing else about it -- and its owner's message wakes it at once, then the
    ordinary spacing returns."""
    import json
    m = load()
    monkeypatch.setattr(m, "BUSY", tmp_path / "busy.json")   # no turn was cut off
    repo = tmp_path / "repo"
    (repo / ".claude").mkdir(parents=True)
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    sid = "cse_01UYCe7TqcH2EuG69UtpJ5fm"
    row = {"id": sid, "environment_id": "env_01R", "connection_status": "disconnected",
           "external_metadata": {}, "user_message_count": 4,
           "last_event_at": "2026-11-25T04:50:00Z"}
    posts, lines = [], []
    clock = [1000.0]

    def api(method, path, token, body=None):
        assert method == "POST" and path == "/v1/environments/env_01R/bridge/reconnect"
        posts.append(clock[0])
        return {}                                    # HTTP 200, and the process never starts
    monkeypatch.setattr(m, "api", api)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    monkeypatch.setattr(m, "host_sessions", lambda *_: ("tok", [(str(repo), row)]))
    monkeypatch.setattr(m, "log", lines.append)
    monkeypatch.setattr(m, "keep_login_fresh", lambda *a: None)
    monkeypatch.setattr(m, "restart_logged_out", lambda *a: None)
    monkeypatch.setattr(m, "time", _ScriptedTime(m.time, clock, m.time.sleep))
    monkeypatch.setattr(m, "IDLE_CHECK", float("inf"))
    state = m.Clock()
    state.last_recover = clock[0] - m.RECOVER_EVERY
    hosts = {str(repo): SimpleNamespace(folder=str(repo), proc=True, started=0)}

    def tick():
        m.cycle(hosts, [str(repo)], clock[0], state)
        clock[0] += m.RECOVER_EVERY

    for _ in range(int(4 * 3600 / m.RECOVER_EVERY)):   # four hours of supervisor ticks
        tick()
    assert len(posts) == m.REWAKE_TRIES               # a fixed number, not one every 10 min...
    assert all(b - a >= m.REWAKE_AFTER for a, b in zip(posts, posts[1:]))
    named = [line for line in lines if sid in line]
    assert len(named) == m.REWAKE_TRIES + 1           # ...each hand-back, then one park line
    assert all("handed back" in line for line in named[:-1])
    assert "parked" in named[-1]                      # why it stopped, said once
    row["user_message_count"] = 5                     # its owner messages it on the phone
    woke_at = clock[0]
    tick()
    assert len(posts) == m.REWAKE_TRIES + 1 and posts[-1] == woke_at   # input goes out at once
    while clock[0] < woke_at + m.REWAKE_AFTER:
        tick()
    assert len(posts) == m.REWAKE_TRIES + 1           # then the ordinary 10-minute spacing
    tick()
    assert len(posts) == m.REWAKE_TRIES + 2


def test_an_idle_session_parks_and_wakes_only_on_input(tmp_path, monkeypatch):
    """21 idle phone sessions held 3.2 GB, some 2.5 days old (2026-11-19): an idle
    session's process ends after park_hours and comes back on its next message."""
    import json
    m = load()
    repo = tmp_path / "repo"
    (repo / ".claude").mkdir(parents=True)
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    now = 100_000.0
    old, fresh = "1970-01-01T00:00:00Z", "1970-01-02T03:46:30Z"   # 0 s and 99,990 s
    active = [{"id": "cse_01OLD", "environment_id": "env_01R", "connection_status": "connected",
               "worker_status": "idle", "last_event_at": old, "user_message_count": 4},
              {"id": "cse_01BUSY", "environment_id": "env_01R", "connection_status": "connected",
               "worker_status": "running", "last_event_at": old},
              {"id": "cse_01NEW", "environment_id": "env_01R", "connection_status": "connected",
               "worker_status": "idle", "last_event_at": fresh}]
    posts, killed = [], []

    def api(method, path, token, body=None):
        if method == "POST":
            posts.append(body["session_id"])
            return {}
        return {"data": active}
    monkeypatch.setattr(m, "api", api)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    monkeypatch.setattr(m, "time", _ScriptedTime(m.time, [now], m.time.sleep))
    monkeypatch.setattr(m, "session_pid", lambda sid: {"cse_01OLD": 41, "cse_01BUSY": 42, "cse_01NEW": 43}[sid])
    monkeypatch.setattr(m.os, "kill", lambda pid, sig: killed.append(pid))
    monkeypatch.setattr(m, "probe", lambda pid: "gone" if pid in killed else "alive")
    monkeypatch.setattr(m, "gone_within", lambda pid, s: True)
    parked = {}
    assert m.park_idle([str(repo)], now, parked, m.park_hours("") * 3600) == ["cse_01OLD"]
    assert killed == [41]                       # not the running one, not the recent one
    active[0]["connection_status"] = "disconnected"
    done = {}
    m.recover_processless([str(repo)], done, {str(repo)}, None, parked)
    assert posts == []                          # parked, no input: left processless
    active[0]["user_message_count"] = 5         # Alex sent a message
    m.recover_processless([str(repo)], done, {str(repo)}, None, parked)
    assert posts == ["cse_01OLD"] and parked == {}   # handed back: it wakes


def test_park_hours_zero_keeps_every_process(monkeypatch):
    m = load()
    assert m.park_hours("park_hours=0\n") == 0
    assert m.park_idle([], 0.0, {}, 0) == []
    assert m.parse("park_hours=6\n") == {}     # a setting, not a folder


def test_no_hand_back_before_the_host_that_serves_it_is_up(tmp_path, monkeypatch):
    """A supervisor restart handed every session back to a host still starting
    (2026-10-14).

    main() ran the pass with `last_recover = 0.0`, so it fired on tick 1, before
    the folder's host had started; the POST reached a host that was not polling
    yet and was dropped, and `done[key] = now` then suppressed the hand-back for
    REWAKE_AFTER -- exactly the window in which it was needed. The session stayed
    disconnected until someone unarchived it or the check came round again.
    """
    import json
    m = load()
    repo = tmp_path / "repo"
    (repo / ".claude").mkdir(parents=True)
    # A host that re-registered left this behind: the session is known even though
    # no host of this supervisor run is up yet.
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=profile\n{repo}\n")
    active = [{"id": "cse_01IDLE", "environment_id": "env_01R",
               "connection_status": "disconnected", "external_metadata": {}}]
    posts = []

    def api(method, path, token, body=None):
        if method == "POST":
            posts.append((ticks[0], body["session_id"]))
            return {}
        return {"data": active}
    monkeypatch.setattr(m, "api", api)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    clock, ticks, host_up = [1_000_000.0], [0], [False]
    HOST_UP_AT = 4                    # well inside the window before the first pass

    def start(self):
        if self.edge or host_up[0]:
            self.proc, self.started = FakeProc(), clock[0]
        else:
            self.next_try = clock[0] + m.BACKOFF_MIN     # a host that is not up yet

    def sleep(_):
        ticks[0] += 1
        clock[0] += m.TICK
        if ticks[0] == HOST_UP_AT:
            host_up[0] = True             # the folder's host starts here, started=now
        if ticks[0] > 70:
            raise SystemExit
    run_main(m, monkeypatch, tmp_path, cfg, start, sleep, clock=clock)
    # Nothing may be handed to a host that is not polling yet -- the POST is
    # dropped and the session is then suppressed for REWAKE_AFTER.
    assert [t for t, _ in posts if t < HOST_UP_AT] == [], posts
    # Once the host is up and has been for RECOVER_EVERY, the session is handed back.
    assert posts and posts[0][1] == "cse_01IDLE", posts
    assert posts[0][0] >= HOST_UP_AT + m.RECOVER_EVERY, posts
    assert len(posts) == 1, posts          # and then not again within REWAKE_AFTER


@pytest.mark.parametrize("line, limit, purge", [
    ("idle_days=.", 1, 7),
    ("idle_days=1..0", 1, 7),
    ("purge_days=.", 1, 7),
    ("purge_days=0.5.5", 1, 7),
    ("idle_days=2\npurge_days=30", 2, 30),
], ids=["idle-dot-issue-341", "idle-dots-issue-341", "purge-dot-issue-341",
        "purge-dots-issue-341", "valid-passes-through"])
def test_a_malformed_days_setting_falls_back_to_the_documented_default(
        tmp_path, monkeypatch, line, limit, purge):
    """GH-341: a malformed retire limit raised ValueError out of main()'s idle
    cleanup (float() on the `[0-9.]+` match), and launchd restarted the
    supervisor into the same crash at every idle check. The idle cycle now runs
    on with the documented limits; the valid case guards the harness -- green
    means the seam was reached and passed real values through, not skipped."""
    m = load()
    repo = tmp_path / "repo"
    repo.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=profile\n{line}\n{repo}\n")
    clock = [1_000_000.0]

    def start(self):
        self.proc, self.started = FakeProc(), clock[0]
    cleaned = []
    monkeypatch.setattr(m, "clean_archived",
                        lambda folders, now, lim, p, pinned: cleaned.append((lim, p)))
    day = 86400
    run_main(m, monkeypatch, tmp_path, cfg, start, idle_sleep(m, clock, cleaned), clock=clock)
    assert len(cleaned) >= 2
    assert cleaned == [(limit * day, purge * day)] * len(cleaned)


def test_an_unresolvable_folder_does_not_take_the_supervisor_down_past_the_idle_check(
        tmp_path, monkeypatch):
    """GH-414: a pinned line whose folder resolve() rejects raised out of
    main() -- from parse() at the config reload and from session_entries() at
    every idle check -- so launchd restarted the supervisor into the same
    crash, and every host restarted with it. The line here carries a NUL byte,
    the one form every python rejects (the symlink loop of the issue stops
    raising on newer pythons; its exception is pinned at resolve()'s own seam
    in the unit tests). The line is skipped at both seams and the good
    folder's host runs on through the idle checks."""
    m = load()
    repo = tmp_path / "repo"
    repo.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=profile\n{repo}\na\x00b -- --session-id session_01X\n")
    clock = [1_000_000.0]
    started = []

    def start(self):
        started.append(self.folder)
        self.proc, self.started = FakeProc(), clock[0]
    cleaned = []
    monkeypatch.setattr(m, "clean_archived",
                        lambda folders, now, lim, p, pinned: cleaned.append(folders))
    run_main(m, monkeypatch, tmp_path, cfg, start, idle_sleep(m, clock, cleaned), clock=clock)
    assert len(cleaned) == 2                # two idle checks ran, session_entries() and all
    assert [f for f in started if f != str(m.EDGES.parent)] == [str(repo)]


def test_a_config_flag_without_a_path_is_a_usage_error_not_a_crash(capsys):
    """GH-414: `main(["--config"])` raised IndexError building the config path
    (latent: the LaunchAgent passes no arguments). A supervisor asked for a
    specific config says how to name one and exits, rather than crash -- or
    silently watch the default config instead. #417 moved the parsing onto
    argparse, which exits with that code itself."""
    m = load()
    with pytest.raises(SystemExit) as done:
        m.main(["--config"])
    assert done.value.code == 2
    assert "usage" in capsys.readouterr().err


# #892: this case builds a real repository — init, commit, three locked worktrees,
# then the supervisor's own `git rev-list`/`branch` children — and on a loaded
# gate a single child start can occupy most of the one-minute ceiling (the
# 2026-11-25 night gate struck this test inside `Popen._execute_child`). The
# marker is its per-test headroom; the ceiling stays 60 s everywhere else.
@pytest.mark.timeout(300)
def test_an_archived_sessions_worktree_is_removed_after_the_limit_unless_it_holds_work(tmp_path, monkeypatch):
    import json
    import subprocess
    m = load()
    repo = tmp_path / "repo"
    git = ["git", "-C", str(repo)]
    subprocess.run(["git", "init", "-q", "-b", "main", str(repo)], check=True, timeout=HANG_TIMEOUT)
    subprocess.run(git + ["-c", "user.email=a@b", "-c", "user.name=a", "commit", "-q",
                          "--allow-empty", "-m", "init"], check=True, timeout=HANG_TIMEOUT)
    (repo / ".claude").mkdir()
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    for sid in ("cse_01OLD", "cse_01DIRTY", "cse_01FRESH"):
        subprocess.run(git + ["worktree", "add", "-q", "--lock", "-b", f"worktree-bridge-{sid}",
                              str(repo / ".claude" / "worktrees" / f"bridge-{sid}")], check=True, timeout=HANG_TIMEOUT)
    (repo / ".claude" / "worktrees" / "bridge-cse_01DIRTY" / "work.txt").write_text("unsaved")
    day = 86400
    now = m.stamp("2026-10-10T12:00:00Z")
    archived = [{"id": "cse_01OLD", "environment_id": "env_01R", "updated_at": "2026-10-09T11:00:00Z",
                 "environment_kind": "bridge"},
                {"id": "cse_01DIRTY", "environment_id": "env_01R", "updated_at": "2026-10-09T11:00:00Z",
                 "environment_kind": "bridge"},
                {"id": "cse_01FRESH", "environment_id": "env_01R", "updated_at": "2026-10-10T01:00:00Z",
                 "environment_kind": "bridge"},
                # an old host's environment: nothing lists it, it must still age out
                {"id": "cse_01GONEHOST", "environment_id": "env_01OLD", "updated_at": "2026-10-09T11:00:00Z",
                 "environment_kind": "bridge"},
                # a cloud session is not this supervisor's to delete
                {"id": "cse_01CLOUD", "environment_id": "env_01C", "updated_at": "2026-10-01T11:00:00Z",
                 "environment_kind": "cloud"}]
    deleted = []

    def api(method, path, token, body=None):
        if method == "DELETE":
            deleted.append(path)
            return {}
        return {"data": archived} if "statuses=archived" in path else {}
    monkeypatch.setattr(m, "api", api)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    m.clean_archived([str(repo)], now, day, 7 * day)
    wts = repo / ".claude" / "worktrees"
    assert not (wts / "bridge-cse_01OLD").exists()                     # archived > 1 day: gone
    assert "worktree-bridge-cse_01OLD" not in subprocess.run(git + ["branch"], capture_output=True,
                                                             text=True, timeout=HANG_TIMEOUT).stdout
    assert (wts / "bridge-cse_01DIRTY" / "work.txt").exists()          # uncommitted work: kept
    assert (wts / "bridge-cse_01FRESH").exists()                       # archived 11 h ago: kept
    assert deleted == []                                               # none archived 7 days yet

    # Seven days on: the clean ones leave the server too; the one holding work stays
    # so it can still be resumed.
    m.clean_archived([str(repo)], now + 7 * day, day, 7 * day)
    assert deleted == ["/v1/code/sessions/cse_01OLD", "/v1/code/sessions/cse_01FRESH",
                       "/v1/code/sessions/cse_01GONEHOST"]
    assert (wts / "bridge-cse_01DIRTY" / "work.txt").exists()


def _archived_worktree_setup(tmp_path, monkeypatch, sids):
    """A repo whose HEAD is one commit behind origin/main, one bridge worktree per sid
    based on origin/main (as the bridge makes them), and a server listing them archived."""
    import json
    import subprocess
    m = load()
    repo = tmp_path / "repo"
    git = ["git", "-C", str(repo)]
    c = ["-c", "user.email=a@b", "-c", "user.name=a", "commit", "-q", "--allow-empty", "-m"]
    subprocess.run(["git", "init", "-q", "-b", "main", str(repo)], check=True, timeout=HANG_TIMEOUT)
    subprocess.run(git + c + ["init"], check=True, timeout=HANG_TIMEOUT)
    subprocess.run(git + c + ["upstream"], check=True, timeout=HANG_TIMEOUT)
    subprocess.run(git + ["update-ref", "refs/remotes/origin/main", "HEAD"], check=True, timeout=HANG_TIMEOUT)
    subprocess.run(git + ["reset", "-q", "--hard", "HEAD~1"], check=True, timeout=HANG_TIMEOUT)   # host checkout lags origin
    (repo / ".claude").mkdir()
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    for sid in sids:
        subprocess.run(git + ["worktree", "add", "-q", "--lock", "-b", f"worktree-bridge-{sid}",
                              str(repo / ".claude" / "worktrees" / f"bridge-{sid}"), "origin/main"], check=True, timeout=HANG_TIMEOUT)
    day = 86400
    now = m.stamp("2026-10-10T12:00:00Z")
    archived = [{"id": sid, "environment_id": "env_01R", "updated_at": "2026-10-09T11:00:00Z",
                 "environment_kind": "bridge"} for sid in sids]
    deleted = []

    def api(method, path, token, body=None):
        if method == "DELETE":
            deleted.append(path)
            return {}
        return {"data": archived} if "statuses=archived" in path else {}
    monkeypatch.setattr(m, "api", api)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    return m, repo, git, now, day, deleted


def test_a_lagging_host_head_does_not_keep_an_empty_archived_worktree(tmp_path, monkeypatch):
    import subprocess
    m, repo, git, now, day, deleted = _archived_worktree_setup(tmp_path, monkeypatch, ["cse_01EMPTY"])
    m.clean_archived([str(repo)], now, day, 7 * day)
    assert not (repo / ".claude" / "worktrees" / "bridge-cse_01EMPTY").exists()
    out = subprocess.run(["git", "-C", str(repo), "branch", "--list", "worktree-bridge-*"],
                         capture_output=True, text=True, timeout=HANG_TIMEOUT).stdout
    assert "cse_01EMPTY" not in out          # `branch -d` refuses it: not merged into the lagging HEAD
    m.clean_archived([str(repo)], now + 7 * day, day, 7 * day)
    assert deleted == ["/v1/code/sessions/cse_01EMPTY"]


def test_a_file_named_head_does_not_make_the_work_check_ambiguous(tmp_path, monkeypatch, capsys):
    m, repo, git, now, day, deleted = _archived_worktree_setup(tmp_path, monkeypatch, ["cse_01HEADFILE"])
    (repo / ".claude" / "worktrees" / "bridge-cse_01HEADFILE" / "HEAD").write_text("x")
    m.clean_archived([str(repo)], now, day, 7 * day)
    assert "git could not tell" not in capsys.readouterr().out   # rev-list HEAD <branch> without `--`: ambiguous


def test_a_detached_head_commit_or_a_missing_branch_keeps_the_worktree(tmp_path, monkeypatch):
    import subprocess
    m, repo, git, now, day, deleted = _archived_worktree_setup(
        tmp_path, monkeypatch, ["cse_01DETACHED", "cse_01NOBRANCH"])
    wts = repo / ".claude" / "worktrees"
    det = wts / "bridge-cse_01DETACHED"
    subprocess.run(["git", "-C", str(det), "checkout", "-q", "--detach"], check=True, timeout=HANG_TIMEOUT)
    subprocess.run(["git", "-C", str(det), "-c", "user.email=a@b", "-c", "user.name=a", "commit", "-q",
                    "--allow-empty", "-m", "only copy"], check=True, timeout=HANG_TIMEOUT)
    nob = wts / "bridge-cse_01NOBRANCH"
    subprocess.run(["git", "-C", str(nob), "checkout", "-q", "--detach"], check=True, timeout=HANG_TIMEOUT)
    subprocess.run(git + ["branch", "-D", "worktree-bridge-cse_01NOBRANCH"], check=True, timeout=HANG_TIMEOUT)
    m.clean_archived([str(repo)], now, day, 7 * day)
    m.clean_archived([str(repo)], now + 30 * day, day, 7 * day)
    assert det.exists() and nob.exists()
    assert deleted == []


def test_work_a_worktree_holds_but_head_does_not_survives_clean_and_purge(tmp_path, monkeypatch):
    """A clean tree can still be the only copy of the work: a commit of its own.

    `git worktree remove` only refuses a dirty or locked worktree, and `git branch
    -d` says "not merged" long after the worktree holding it is gone -- so the
    commit was reported and lost. A session whose host re-registered is on an
    environment nothing lists any more, and its worktree is the only evidence left.
    """
    import json
    import subprocess
    m = load()
    repo = tmp_path / "repo"
    git = ["git", "-C", str(repo)]

    def commit(cwd, msg):
        subprocess.run(["git", "-C", str(cwd), "-c", "user.email=a@b", "-c", "user.name=a",
                        "commit", "-q", "--allow-empty", "-m", msg], check=True, timeout=HANG_TIMEOUT)

    subprocess.run(["git", "init", "-q", "-b", "main", str(repo)], check=True, timeout=HANG_TIMEOUT)
    commit(repo, "init")
    (repo / ".claude").mkdir()
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    wts = repo / ".claude" / "worktrees"
    for sid in ("cse_01UNMERGED", "cse_01CLEANER", "cse_01STALE"):
        subprocess.run(git + ["worktree", "add", "-q", "--lock", "-b", f"worktree-bridge-{sid}",
                              str(wts / f"bridge-{sid}")], check=True, timeout=HANG_TIMEOUT)
    # A clean tree whose branch carries a commit HEAD does not have.
    wt = wts / "bridge-cse_01UNMERGED"
    (wt / "answer.txt").write_text("42")
    subprocess.run(["git", "-C", str(wt), "add", "-A"], check=True, timeout=HANG_TIMEOUT)
    commit(wt, "the only copy of the work")
    assert subprocess.run(git + ["rev-list", "--count", "HEAD..worktree-bridge-cse_01UNMERGED"],
                          capture_output=True, text=True, timeout=HANG_TIMEOUT).stdout.strip() == "1"
    day = 86400
    now = m.stamp("2026-10-10T12:00:00Z")
    old = {"updated_at": "2026-10-09T11:00:00Z", "environment_kind": "bridge"}
    archived = [{"id": "cse_01UNMERGED", "environment_id": "env_01R", **old},
                {"id": "cse_01CLEANER", "environment_id": "env_01R", **old},
                # a host that re-registered: its environment is configured nowhere
                {"id": "cse_01STALE", "environment_id": "env_01STA", **old}]
    deleted = []

    def api(method, path, token, body=None):
        if method == "DELETE":
            deleted.append(path)
            return {}
        return {"data": archived} if "statuses=archived" in path else {}
    monkeypatch.setattr(m, "api", api)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    branches = lambda: subprocess.run(git + ["branch"], capture_output=True, text=True, timeout=HANG_TIMEOUT).stdout

    m.clean_archived([str(repo)], now, day, 7 * day)
    assert (wt / "answer.txt").exists()                          # its branch is unmerged: kept
    assert "worktree-bridge-cse_01UNMERGED" in branches()
    assert not (wts / "bridge-cse_01CLEANER").exists()            # a clean, fully merged worktree still goes
    assert "worktree-bridge-cse_01CLEANER" not in branches()
    assert (wts / "bridge-cse_01STALE").exists()                  # no host lists it; only the disk knows
    assert deleted == []                                          # none archived 7 days yet

    m.clean_archived([str(repo)], now + 30 * day, day, 7 * day)
    assert (wt / "answer.txt").exists()                           # still there a month on
    assert (wts / "bridge-cse_01STALE").exists()
    assert deleted == ["/v1/code/sessions/cse_01CLEANER"]         # only the empty one left the server


def test_a_record_with_no_usable_timestamp_is_skipped_not_fatal(tmp_path, monkeypatch):
    """One bad record must not take the supervisor down (2026-10-14).

    `stamp()` is `datetime.fromisoformat`, so a missing, empty or null `updated_at`
    raises out of clean_archived/purge_archived, both called bare from main():
    launchd restarts the supervisor into the same crash every idle check, stopping
    and restarting every host and interrupting phone sessions. A bad record is
    skipped with a log line; the pass keeps going for the others.
    """
    import json
    m = load()
    monkeypatch.setattr(m, "BUSY", tmp_path / "busy.json")
    repo = tmp_path / "repo"
    (repo / ".claude").mkdir(parents=True)
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    day = 86400
    now = m.stamp("2026-10-10T12:00:00Z")
    old = "2026-10-09T11:00:00Z"
    archived = [{"id": "cse_01MISSING", "environment_id": "env_01R", "environment_kind": "bridge"},
                {"id": "cse_01EMPTY", "environment_id": "env_01R", "environment_kind": "bridge",
                 "updated_at": ""},
                {"id": "cse_01NULL", "environment_id": "env_01R", "environment_kind": "bridge",
                 "updated_at": None},
                {"id": "cse_01JUNK", "environment_id": "env_01R", "environment_kind": "bridge",
                 "updated_at": "not-a-timestamp"},
                {"id": "cse_01GOOD", "environment_id": "env_01R", "environment_kind": "bridge",
                 "updated_at": old}]
    deleted = []

    def api(method, path, token, body=None):
        if method == "DELETE":
            deleted.append(path)
            return {}
        return {"data": archived} if "statuses=archived" in path else {}
    monkeypatch.setattr(m, "api", api)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    m.clean_archived([str(repo)], now, day, 7 * day)             # must not raise
    assert deleted == []                                         # none archived 7 days yet
    m.clean_archived([str(repo)], now + 30 * day, day, 7 * day)  # the bad four stay out of the way
    assert deleted == ["/v1/code/sessions/cse_01GOOD"]


def test_the_busy_state_write_survives_a_missing_state_dir(tmp_path, monkeypatch):
    """`BUSY.write_text` raised FileNotFoundError when .rc-bridge was absent."""
    import json
    m = load()
    monkeypatch.setattr(m, "BUSY", tmp_path / "profiles" / ".rc-bridge" / "busy.json")
    repo = tmp_path / "repo"
    (repo / ".claude").mkdir(parents=True)
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    s = {"id": "cse_01BUSY", "environment_id": "env_01R", "connection_status": "connected",
         "worker_status": "running"}
    seen = []

    def api(method, path, token, body=None):
        if method == "POST":
            seen.append(path)
            return {}
        page = {"data": [s]} if "statuses=active" in path else {}
        return page
    monkeypatch.setattr(m, "api", api)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    m.recover_interrupted([str(repo)], {str(repo)})             # must not raise
    assert json.loads(m.BUSY.read_text()) == {"cse_01BUSY": "busy"}


def test_a_session_cut_off_mid_turn_is_handed_back_once(tmp_path, monkeypatch):
    """A host restart kills its sessions; the restarted host adopts none (2026-10-10)."""
    import json
    m = load()
    monkeypatch.setattr(m, "BUSY", tmp_path / "busy.json")
    repo = tmp_path / "repo"
    (repo / ".claude").mkdir(parents=True)
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    s = {"id": "cse_01BUSY", "environment_id": "env_01R", "connection_status": "connected",
         "worker_status": "running"}
    idle = {"id": "cse_01IDLE", "environment_id": "env_01R", "connection_status": "connected",
            "worker_status": "idle"}
    posts = []

    def api(method, path, token, body=None):
        if method == "POST":
            posts.append((path, body))
            return {}
        return {"data": [s, idle]}
    monkeypatch.setattr(m, "api", api)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    up = {str(repo)}
    m.recover_interrupted([str(repo)], up)
    assert posts == []
    m = load()                              # a supervisor restart forgets nothing
    monkeypatch.setattr(m, "BUSY", tmp_path / "busy.json")
    monkeypatch.setattr(m, "api", api)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    s["connection_status"] = idle["connection_status"] = "disconnected"
    m.recover_interrupted([str(repo)], set())
    m.recover_interrupted([str(repo)], set())
    assert posts == []                      # its host is not back yet: nothing to hand it to
    m.recover_interrupted([str(repo)], up)
    assert posts == [("/v1/environments/env_01R/bridge/reconnect", {"session_id": "cse_01BUSY"})]
    m.recover_interrupted([str(repo)], up)
    s["connection_status"] = "connected"
    m.recover_interrupted([str(repo)], up)
    s["connection_status"] = "disconnected"
    m.recover_interrupted([str(repo)], up)
    assert len(posts) == 1                  # crashed again after its re-queue: left to the phone
    s["connection_status"], s["worker_status"] = "connected", "idle"
    m.recover_interrupted([str(repo)], up)
    s["worker_status"] = "running"
    m.recover_interrupted([str(repo)], up)
    s["connection_status"] = "disconnected"
    m.recover_interrupted([str(repo)], up)
    assert len(posts) == 1                  # one disconnected check is a network blip
    s["connection_status"] = "connected"
    m.recover_interrupted([str(repo)], up)
    s["connection_status"] = "disconnected"
    m.recover_interrupted([str(repo)], up)
    assert len(posts) == 1                  # ...and riding it out starts the count over
    m.recover_interrupted([str(repo)], up)
    assert len(posts) == 2                  # a new turn, cut off again: handed back again


def _repo_host_with_stub_process(tmp_path, monkeypatch):
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    monkeypatch.setattr(m.Host, "ensure_repo", lambda self: None)
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: FakeProc()))
    repo = tmp_path / "repo"
    repo.mkdir()
    h = m.Host(str(repo), "gw")
    return m, logs, h


def test_a_repo_host_restart_keeps_its_session_debug_logs(tmp_path, monkeypatch):
    """A repo host has one .debug-<id>.log per phone session; a relaunch deleted the
    logs of the sessions that had just failed (2026-10-14). Pinned hosts still sweep."""
    m, logs, h = _repo_host_with_stub_process(tmp_path, monkeypatch)
    crash = logs / f"{h.debugfile.stem}-cse_01CRASH.log"
    crash.write_text("x")
    h.start()
    assert crash.exists()

    pinned = m.Host(str(tmp_path / "repo"), "gw", ("--session-id", "session_01X"))
    stale = logs / f"{pinned.debugfile.stem}-cse_01OLD.log"
    stale.write_text("x")
    pinned.start()
    assert not stale.exists()


def test_a_repo_host_rotates_an_oversized_debug_log_at_start(tmp_path, monkeypatch):
    """`claude --debug-file` appends, so a repo host's <name>.debug.log grew without
    bound; the main log was already rotated at 5 MB (#64)."""
    m, logs, h = _repo_host_with_stub_process(tmp_path, monkeypatch)
    h.debugfile.write_bytes(b"x" * 5_000_001)
    h.start()
    assert not h.debugfile.exists()
    assert h.debugfile.with_suffix(".log.1").exists()


def test_a_running_repo_host_log_is_truncated_in_place_past_the_cap(tmp_path, monkeypatch):
    """The debug logs grew unbounded between starts (#128): past the cap the
    running host's logs are copied to .log.1 and truncated, keeping the inode."""
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    h = m.Host(str(tmp_path / "repo"), "gw")
    child = logs / f"{h.debugfile.stem}-cse_01A.log"
    for f in (h.logfile, h.debugfile, child):
        f.write_bytes(b"x" * (m.LOG_CAP + 1))
    ino = h.debugfile.stat().st_ino
    h.bound_logs()
    assert h.debugfile.stat().st_size == 0 and h.debugfile.stat().st_ino == ino
    assert child.stat().st_size == 0
    assert h.logfile.stat().st_size == 0     # the host's own log reached 300 MB uncapped
    assert h.debugfile.with_suffix(".log.1").stat().st_size == m.LOG_CAP + 1


def test_a_pinned_host_does_not_rotate_its_debug_log_into_a_leftover(tmp_path, monkeypatch):
    """A pinned host unlinks its debug log at start; rotating it first left a
    .log.1 behind that nothing ever removed."""
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: FakeProc()))
    repo = tmp_path / "repo"
    repo.mkdir()
    h = m.Host(str(repo), "gw", ("--session-id", "session_01X"))
    h.debugfile.write_bytes(b"x" * 5_000_001)
    h.start()
    assert not h.debugfile.exists()
    assert not h.debugfile.with_suffix(".log.1").exists()


def test_purging_a_session_removes_its_debug_log(tmp_path, monkeypatch):
    """A repo host keeps one .debug-<sid>.log per phone session and nothing removed
    them when the session was purged (#64)."""
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    gone = logs / "repo.debug-cse_01OLD.log"
    kept = logs / "repo.debug-cse_01NEW.log"
    gone.write_text("x")
    kept.write_text("x")
    old = {"environment_kind": "bridge", "environment_id": "env_01X",
           "updated_at": "2026-10-01T00:00:00Z"}
    found = [{"id": "cse_01OLD", **old}]
    monkeypatch.setattr(m, "api", lambda method, path, token, body=None: {})
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    monkeypatch.setattr(m, "sessions", lambda token, status: found)
    monkeypatch.setattr(m, "host_envs", lambda folders: {})
    m.purge_archived([], m.stamp("2026-10-10T12:00:00Z"), 86400)
    assert not gone.exists()
    assert kept.exists()


def test_purging_a_session_removes_its_rotated_debug_log(tmp_path, monkeypatch):
    """bound_logs() leaves <name>.debug-<sid>.log.1 behind; purge removed only the
    live log (#141)."""
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    h = m.Host(str(tmp_path / "repo"), "gw")
    live = logs / "repo.debug-cse_01OLD.log"
    live.write_bytes(b"x" * (m.LOG_CAP + 1))
    monkeypatch.setattr(h, "debug_logs", lambda: [live])
    h.bound_logs()
    assert live.with_suffix(".log.1").exists()
    found = [{"id": "cse_01OLD", "environment_kind": "bridge", "environment_id": "env_01X",
              "updated_at": "2026-10-01T00:00:00Z"}]
    monkeypatch.setattr(m, "api", lambda method, path, token, body=None: {})
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    monkeypatch.setattr(m, "sessions", lambda token, status: found)
    monkeypatch.setattr(m, "host_envs", lambda folders: {})
    m.purge_archived([], m.stamp("2026-10-10T12:00:00Z"), 86400)
    assert not list(logs.glob("*cse_01OLD*"))


def test_purging_a_session_removes_its_bridge_transcript(tmp_path, monkeypatch):
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    gone = logs / "bridge-transcript-cse_01OLD.jsonl"
    kept = logs / "bridge-transcript-cse_01NEW.jsonl"
    gone.write_text("x")
    kept.write_text("x")
    found = [{"id": "cse_01OLD", "environment_kind": "bridge", "environment_id": "env_01X",
              "updated_at": "2026-10-01T00:00:00Z"}]
    monkeypatch.setattr(m, "api", lambda method, path, token, body=None: {})
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    monkeypatch.setattr(m, "sessions", lambda token, status: found)
    monkeypatch.setattr(m, "host_envs", lambda folders: {})
    m.purge_archived([], m.stamp("2026-10-10T12:00:00Z"), 86400)
    assert not gone.exists()
    assert kept.exists()


def test_a_start_removes_session_records_past_retention(tmp_path, monkeypatch):
    """Unbounded session logs filled the internal disk (239 files, 2.8 GB on 2026-11-21)."""
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    old = logs / "bridge-transcript-cse_01OLD.jsonl"
    kept = logs / "bridge-transcript-cse_01NEW.jsonl"
    old.write_text("x")
    kept.write_text("x")
    stale = time.time() - (m.LOG_KEEP_DAYS + 1) * 86400
    os.utime(old, (stale, stale))
    m.sweep_logs()
    assert not old.exists()
    assert kept.exists()


def _ps_table(monkeypatch, m, table, code=0, argv=None):
    """ps answers `table` with exit `code`, for every subprocess.run in m. A
    `pid=,command=` read gives each line a pid, as ps does: its own leading one,
    else 1000 plus the line's index; a `-o command=` read gets the lines as
    written. proc_argv() answers from `argv` ({pid: [arguments]}) and None for
    any other pid, so no test reads a real process's argv by a made-up pid.

    Scripted onto this script's own `subprocess`: the edge rules are read by
    running `ccmorph-core util rc-*`, which ScriptedPopen passes to the core --
    a subprocess.run this `ps` stand-in has no answer for (#555, and the rules
    the add-on used to keep its own copy of)."""
    import subprocess
    numbered = "".join(
        (line if not line.strip() or line.split()[0].isdigit() else f"{1000 + i} {line}") + "\n"
        for i, line in enumerate(table.splitlines()))

    def run(cmd, **kw):
        out = numbered if any("pid=" in str(c) for c in cmd) else table
        return subprocess.CompletedProcess(cmd, code, stdout=out, stderr="")

    monkeypatch.setattr(m, "subprocess",
                        ScriptedPopen(m.subprocess, run=run))
    monkeypatch.setattr(m, "proc_argv", lambda pid: list((argv or {}).get(pid, [])) or None,
                        raising=False)


def _procs(monkeypatch, m, *argvs):
    """A process table of real argv lists: each listed by ps as its arguments
    joined with one space (as ps prints them), under _ps_table()'s pids 1000
    and up, and proc_argv() answering each pid with its own arguments, whole.
    Returns the pids, in order."""
    table = {1000 + i: list(a) for i, a in enumerate(argvs)}
    _ps_table(monkeypatch, m, "".join(f"{' '.join(a)}\n" for a in argvs), argv=table)
    return list(table)


def test_live_sessions_reads_session_children_and_pins(monkeypatch):
    m = load()
    claude = "/Users/a b/.local/bin/claude"          # the claude the hosts run, under a home with a space
    monkeypatch.setattr(m.shutil, "which", lambda name, *a, **kw: claude if name == "claude" else None)
    rc = m.HERE / "ccmorph-rc"
    table = ["/x/claude --print --session-id cse_01KID --sdk-url wss://x",
             "/Users/me/.local/bin/claude remote-control --session-id session_01PIN --debug-file=/x/p.debug.log",
             f"{claude} remote-control --session-id session_01SPACED --debug-file=/x/s.debug.log",
             f"/usr/bin/script -q /dev/null {rc} gw -- --session-id session_01WRAP --debug-file=/x/w.debug.log",
             f"/usr/bin/script -q /dev/null /bin/sh {rc} gw -- --session-id cse_01SPOOF",
             "/usr/bin/script -q /dev/null /bin/sh /x/ccmorph-rc --session-id cse_01SPOOF2",
             f"/bin/echo {claude} remote-control --session-id cse_01ECHO1",
             "/bin/printf %s --session-id cse_01OLD",
             "/bin/echo remote-control --session-id cse_01ECHO",
             "/usr/bin/vim notes.txt"]
    # a session child (--sdk-url, as session_pid reads it), a pinned host (as
    # host_at reads one, or by the exact claude the hosts run) and the pty
    # start() runs a host in (by the exact command start() builds) prove a
    # session; a bare --session-id in any other command does not, nor does a
    # script row running /bin/sh that merely carries the wrapper's path
    assert m.live_sessions(table) == {"01KID", "01PIN", "01SPACED", "01WRAP"}


def test_process_table_keeps_rows_whole_and_refuses_a_failed_ps(monkeypatch):
    import subprocess
    m = load()
    _ps_table(monkeypatch, m, "  /usr/bin/script -q /dev/null /a b/ccmorph-rc gw\n\n 77 /usr/bin/vim x\n")
    rows = m.process_table()
    assert rows == ["/usr/bin/script -q /dev/null /a b/ccmorph-rc gw", "/usr/bin/vim x"]
    assert [r.pid for r in rows] == [1000, 77]      # each row keeps the pid ps listed it under
    _ps_table(monkeypatch, m, "/x/claude --session-id cse_01KID --sdk-url wss://x\n", code=1)
    assert m.process_table() is None          # a nonzero exit is unread, partial rows or not
    _ps_table(monkeypatch, m, "")
    assert m.process_table() is None
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, run=lambda cmd, **kw: subprocess.CompletedProcess(
        cmd, 0, stdout="/usr/bin/vim x\n", stderr="")))
    assert m.process_table() is None          # a line with no pid in front is not the table asked for
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, run=lambda cmd, **kw: (_ for _ in ()).throw(OSError("no ps"))))
    assert m.process_table() is None


def test_record_session_names_the_session_a_log_file_records():
    m = load()
    assert m.record_session("bridge-transcript-cse_01A.jsonl") == "01A"
    assert m.record_session("bridge-transcript-session_01A.jsonl") == "01A"
    assert m.record_session("Users-me-repo.debug-cse_01A.log") == "01A"
    assert m.record_session("Users-me-repo.debug-cse_01A.log.1") == "01A"   # bound_logs()'s copy
    for name in ("Users-me-repo.log", "Users-me-repo.debug.log", "Users-me-repo.log.1",
                 "Users-me-repo.debug.log.1", "edge-gw.log", "adapter-gw.log", "switch.log"):
        assert m.record_session(name) is None


def _idle_check_due(m):
    """A Clock whose idle check is due now and whose recovery step is not."""
    state = m.Clock()
    now = state.last_idle_check + m.IDLE_CHECK + 1
    state.last_recover = now
    return state, now


def _age_past_retention(m, *files):
    stale = time.time() - (m.LOG_KEEP_DAYS + 1) * 86400
    for f in files:
        os.utime(f, (stale, stale))


def test_a_running_supervisor_removes_session_records_past_retention(tmp_path, monkeypatch):
    """#758: a sweep only at supervisor start let the log dir refill between
    restarts -- launchd KeepAlive never restarts a healthy supervisor. The age
    cap must ride the same idle-check path as the size cap (bound_logs), so the
    test drives cycle(), not sweep_logs()."""
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    old = logs / "bridge-transcript-cse_01OLD.jsonl"
    kept = logs / "bridge-transcript-cse_01NEW.jsonl"
    old.write_text("x")
    kept.write_text("x")
    _age_past_retention(m, old)
    _ps_table(monkeypatch, m, "/usr/bin/vim notes.txt\n")   # ps answers; no session runs
    state, now = _idle_check_due(m)
    assert m.cycle({}, [], now, state) is True
    assert not old.exists()
    assert kept.exists()


def test_on_a_running_host_the_periodic_sweep_removes_only_dead_sessions_records(tmp_path, monkeypatch):
    """#758: a running host's own stdout log and --debug-file, and the records of
    a session some process still serves, survive the sweep however quiet: the
    writer holds them open and bound_logs() must still cap them by path. A dead
    session's records go, its .log.1 copy too, even on a host that is still up
    -- a host outlives its sessions, and holding them by host let a healthy host
    refill the dir."""
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    _ps_table(monkeypatch, m, "/x/claude --print --session-id cse_01LIVE --sdk-url wss://x\n")
    hosts = _running_host(m, tmp_path / "repo", [time.time()])
    h = next(iter(hosts.values()))
    pin = m.Host(str(tmp_path / "pin"), "gw", ("--session-id", "session_01PIN"))
    pin.proc = FakeProc()
    hosts[pin.folder] = pin
    stem = h.debugfile.stem
    held = [h.logfile, h.debugfile, h.logfile.with_suffix(".log.1"),
            logs / f"{stem}-cse_01LIVE.log", logs / "bridge-transcript-cse_01LIVE.jsonl",
            pin.logfile, logs / "bridge-transcript-session_01PIN.jsonl",
            logs / f"{pin.debugfile.stem}-cse_01PIN.log"]
    dead = [logs / f"{stem}-cse_01DEAD.log", logs / f"{stem}-cse_01DEAD.log.1",
            logs / "bridge-transcript-cse_01DEAD.jsonl"]
    fresh = logs / f"{stem}-cse_01DONE.log"
    for f in (*held, *dead, fresh):
        f.write_text("x")
    _age_past_retention(m, *held, *dead)
    state, now = _idle_check_due(m)
    m.cycle(hosts, [], now, state)
    assert [f.name for f in held if not f.exists()] == []    # still written, or a host's: kept
    assert [f.name for f in dead if f.exists()] == []        # same host, session over: gone
    assert fresh.exists()                                    # inside the week: kept


@pytest.mark.parametrize("managed", [True, False], ids=["beside-a-managed-host", "alone"])
@pytest.mark.parametrize("row", [
    "",
    "/Users/me/.local/bin/claude remote-control --session-id session_01PIN --debug-file={debug}",
    "/usr/bin/script -q /dev/null {rc} gw -- --session-id session_01PIN --debug-file={debug}",
], ids=["no-row", "claude-row", "pty-row"])
def test_the_periodic_sweep_keeps_a_pin_an_earlier_supervisor_started(tmp_path, monkeypatch, row, managed):
    """#758: a pinned host outlives the supervisor that started it, and the one
    after holds no Popen for it -- start() only waits on its live pointer. Its
    records are a live session's all the same: the config names its session, so
    the sweep keeps them whatever ps shows of the pin (no-row: nothing), while a
    dead session's records still go."""
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    pin = m.Host(str(tmp_path / "pin"), "gw", ("--session-id", "session_01PIN"))   # proc None
    hosts = {pin.folder: pin}
    if managed:
        hosts.update(_running_host(m, tmp_path / "repo", [time.time()]))
    _ps_table(monkeypatch, m, row.format(debug=pin.debugfile, rc=m.HERE / "ccmorph-rc")
              + "\n/bin/printf %s --session-id cse_01DEAD\n")
    held = [logs / "bridge-transcript-session_01PIN.jsonl",
            logs / f"{pin.debugfile.stem}-cse_01PIN.log", pin.logfile, pin.debugfile]
    dead = logs / "bridge-transcript-cse_01DEAD.jsonl"
    for f in (*held, dead):
        f.write_text("x")
    _age_past_retention(m, *held, dead)
    state, now = _idle_check_due(m)
    assert m.cycle(hosts, [], now, state) is True
    assert [f.name for f in held if not f.exists()] == []
    assert not dead.exists()


def test_the_periodic_sweep_leaves_a_log_while_its_writer_names_it(tmp_path, monkeypatch):
    """#758: a host's own logs, an edge's and an adapter's are one per folder or
    route rather than one per session, and unlinking one a live process writes
    orphans its descriptor. They are held while a writer may run: a host the
    config still lists (running or adopted -- no Popen here), an edge Host, the
    adapter of a configured route or of a ps row that starts with the adapter
    ccmorph-rc launches (a --switch profile's). What no
    writer names any more -- an adapter no row runs and no route names, or one
    an unrelated command merely mentions -- ages out."""
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    adapter = m.rc_module().ADAPTER
    _ps_table(monkeypatch, m,
              f"{adapter} adapter ds --auto --parent-pid 1\n"
              f"/bin/echo {adapter} adapter old --auto --parent-pid 1\n")
    h = m.Host(str(tmp_path / "repo"), "gw")      # served by an earlier supervisor's host: proc None
    edge = m.Host(str(tmp_path / "edge"), "gw")
    edge.edge, edge.logfile = True, logs / "edge-gw.log"
    hosts = {h.folder: h, "edge:gw": edge}
    stem = h.debugfile.stem
    held = [h.logfile, h.debugfile, h.logfile.with_suffix(".log.1"), h.debugfile.with_suffix(".log.1"),
            logs / "edge-gw.log", logs / "adapter-gw.log", logs / "adapter-ds.log"]
    dead = [logs / f"{stem}-cse_01DEAD.log", logs / f"{stem}-cse_01DEAD.log.1",
            logs / "bridge-transcript-cse_01DEAD.jsonl", logs / "adapter-old.log",
            logs / "switch.log"]      # no --switch child runs: not held
    for f in (*held, *dead):
        f.write_text("x")
    _age_past_retention(m, *held, *dead)
    state, now = _idle_check_due(m)
    assert m.cycle(hosts, [], now, state) is True
    assert [f.name for f in held if not f.exists()] == []
    assert [f.name for f in dead if f.exists()] == []


@pytest.mark.parametrize("row", [
    "python3 {rc} ds --switch",
    "/usr/bin/python3 {rc} ds --switch",
    "{rc} ds --switch",
    "/Library/Frameworks/Python.framework/Versions/3.9/Resources/Python.app/Contents/MacOS/Python {rc} ds --switch",
    "/Applications/Xcode App/Python.app/Contents/MacOS/Python {rc} ds --switch",
    "/bin/sh /usr/bin/python3 {rc} ds --switch",
    "/bin/echo {rc} ds --switch",
    "",
], ids=["env-python", "abs-python", "direct", "apple-python", "spaced-apple-python",
        "shell-carrying-python", "echo-row", "no-child"])
def test_the_periodic_sweep_reads_no_switch_writer_from_ps(tmp_path, monkeypatch, row):
    """#758: ps flattens argv, so a `--switch` child's interpreter cannot be told
    from the same words in another command's arguments (`/bin/sh /usr/bin/python3
    <add-on>/ccmorph-rc ds --switch` kept an aged switch.log -- the gate's
    refusal). No row holds switch.log: an aged one goes whatever ps shows, and
    switch_log()'s stamp is what protects a live child's (the next test)."""
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    _ps_table(monkeypatch, m, row.format(rc=m.rc_module().HERE / "ccmorph-rc") + "\n/usr/bin/vim x\n")
    switch = logs / "switch.log"
    switch.write_text("x")
    _age_past_retention(m, switch)
    state, now = _idle_check_due(m)
    assert m.cycle({}, [], now, state) is True
    assert not switch.exists()


@pytest.mark.parametrize("launched", [True, False], ids=["launched", "launch-refused"])
def test_a_switch_log_handed_to_a_child_outlives_the_sweep_and_then_ages_out(tmp_path, monkeypatch, launched):
    """#758: start_switch() stamps switch.log once the `--switch` child runs: an
    old file handed to a new child is a week young, so the sweep leaves it while
    the short-lived child writes through its descriptor, and it ages out like any
    other once nothing hands it on. A launch that raises (the launcher missing,
    retried every tick) starts no writer and stamps nothing, so repeated
    refusals never keep an aged log (the gate's refusal)."""
    import subprocess
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    _ps_table(monkeypatch, m, "/usr/bin/vim x\n")
    switch = logs / "switch.log"
    switch.write_text("old\n")
    _age_past_retention(m, switch)
    children = []

    def popen(cmd, **kw):
        if not launched:
            raise FileNotFoundError(2, "No such file or directory", cmd[0])
        children.append(os.fdopen(os.dup(kw["stderr"].fileno()), "a"))   # the child's stderr
        return FakeProc()

    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, popen))
    for _ in range(2):
        if launched:
            m.start_switch("ds")
        else:
            with pytest.raises(OSError):
                m.start_switch("ds")
    state, now = _idle_check_due(m)
    assert m.cycle({}, [], now, state) is True
    if not launched:
        assert not switch.exists()                  # no writer was ever started
        return
    assert switch.exists()
    children[-1].write("new\n")
    for child in children:
        child.close()
    assert switch.read_text() == "old\nnew\n"      # appended, through the path the sweep left
    _age_past_retention(m, switch)
    state, now = _idle_check_due(m)
    assert m.cycle({}, [], now, state) is True
    assert not switch.exists()


def test_main_stamps_the_switch_log_it_hands_a_bring_up(tmp_path, monkeypatch):
    """#758: the stamp must happen where main() hands the log over -- an old
    switch.log opened for append keeps its old mtime, and the sweep then unlinks
    it under the child's open descriptor."""
    m = load()
    repo = tmp_path / "repo"
    repo.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gateway\n{repo}\ninference=oli\n")
    (tmp_path / "logs").mkdir()
    switch = tmp_path / "logs" / "switch.log"
    switch.write_text("old\n")
    before = os.stat(switch).st_mtime - 2 * 86400     # inside the week: the boot sweep keeps it
    os.utime(switch, (before, before))
    popens = []
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: popens.append((cmd, kw)) or FakeProc()))

    def start(self):
        self.proc, self.started = FakeProc(), m.time.time()
        if self.edge:
            _live_edge(m, self.route, 500)     # a bring-up waits for a live shared edge (#595)

    run_main(m, monkeypatch, tmp_path, cfg, start)
    assert [c for c, _ in popens] == [[str(m.HERE / "ccmorph-rc"), "oli", "--switch"]]
    assert Path(popens[0][1]["stderr"].name) == switch
    assert os.stat(switch).st_mtime > before + 86400
    assert switch.read_text() == "old\n"


def _claude_store(tmp_path, monkeypatch, m):
    """A native claude install under a home with a space: bin/claude links into
    a store of versions, as ~/.local/bin/claude does."""
    store = tmp_path / "home dir" / ".local" / "share" / "claude" / "versions"
    store.mkdir(parents=True)
    for v in ("2.1.329", "2.1.330"):
        (store / v).write_text("")
    link = tmp_path / "home dir" / ".local" / "bin" / "claude"
    link.parent.mkdir(parents=True)
    link.symlink_to(store / "2.1.330")
    monkeypatch.setattr(m.shutil, "which", lambda name, *a, **kw: str(link) if name == "claude" else None)
    return store, link


def test_a_session_child_is_read_only_from_the_claude_that_runs_it(tmp_path, monkeypatch):
    """#758: `--session-id` beside `--sdk-url` is a session child only when the
    command is claude: argv[0] named claude, the claude the hosts run by its PATH
    name or resolved file (whole-row prefix, so a home with a space still
    matches), or a file straight in that link's store of versions (a child an
    update left on the previous version). The same flags in another command's
    arguments prove nothing -- for the sweep, and for session_pid(), whose pid
    gets a SIGTERM."""
    m = load()
    store, link = _claude_store(tmp_path, monkeypatch, m)
    rows = [f"{store}/2.1.330 --print --session-id cse_01NEW --sdk-url wss://x",
            f"{store}/2.1.329 --print --session-id cse_01PREV --sdk-url wss://x",
            f"{link} --print --session-id cse_01LINK --sdk-url wss://x",
            "/x/claude --print --session-id cse_01NAMED --sdk-url wss://x",
            "/bin/sh -c sleep --session-id cse_01SH --sdk-url wss://x",
            f"/bin/sh {store}/2.1.330 --session-id cse_01ARG --sdk-url wss://x",
            f"/bin/echo /x/claude --session-id cse_01ECHO --sdk-url wss://x",
            f"{store}/sub/tool --session-id cse_01SUB --sdk-url wss://x"]
    assert m.live_sessions(rows) == {"01NEW", "01PREV", "01LINK", "01NAMED"}
    _ps_table(monkeypatch, m, "".join(f"{40 + i} {r}\n" for i, r in enumerate(rows)))
    assert m.session_pid("cse_01NEW") == 40
    assert m.session_pid("cse_01PREV") == 41
    for sid in ("cse_01SH", "cse_01ARG", "cse_01ECHO", "cse_01SUB"):
        assert m.session_pid(sid) is None


def _npm_claude(tmp_path, monkeypatch, m):
    """An npm install under a home with a space: bin/claude links to the
    package's cli.js (`#!/usr/bin/env node`), and node sits on PATH under a
    path with a space too."""
    home = tmp_path / "home dir"
    cli = home / "lib" / "node_modules" / "@anthropic-ai" / "claude-code" / "cli.js"
    cli.parent.mkdir(parents=True)
    cli.write_text("")
    link = home / "bin" / "claude"
    link.parent.mkdir(parents=True)
    link.symlink_to(cli)
    node = tmp_path / "node js" / "bin" / "node"
    paths = {"claude": str(link), "node": str(node)}
    monkeypatch.setattr(m.shutil, "which", lambda name, *a, **kw: paths.get(name))
    return cli, link, node


def test_an_npm_installed_claude_is_read_through_node(tmp_path, monkeypatch):
    """#758 (merge-gate finding): an npm install runs claude as node's script --
    `node <cli.js> --print --session-id ... --sdk-url ...` -- and reading claude
    only as argv[0] lost the live child: the sweep unlinked its records and
    session_pid() could not find it to park. node is the row's own first word
    named node, or the node on PATH (a path with a space); its script is the
    kernel's argv[1] for the row's pid, the same file as the claude the hosts
    run, by PATH name (the shebang's form), resolved cli.js or another path to
    it. The same words after another command prove nothing, for the sweep, for
    session_pid() and for host_at(), whose "host" lets stop_orphan() signal; and
    ps's text alone, with no argv to read, makes no node row claude's."""
    m = load()
    cli, link, node = _npm_claude(tmp_path, monkeypatch, m)
    alias = tmp_path / "alias dir"                 # another path to the same cli.js, as
    alias.symlink_to(cli.parents[3])               # macOS's /var -> /private/var gives
    aliased = alias / cli.relative_to(cli.parents[3])
    argvs = [["/usr/bin/node", str(cli), "--print", "--session-id", "cse_01CLI", "--sdk-url", "wss://x"],
             ["/usr/bin/node", str(aliased), "--print", "--session-id", "cse_01ALIAS", "--sdk-url", "wss://x"],
             ["node", str(link), "--print", "--session-id", "cse_01SHEBANG", "--sdk-url", "wss://x"],
             [str(node), str(cli), "--print", "--session-id", "cse_01SPACED", "--sdk-url", "wss://x"],
             ["/usr/bin/node", str(cli), "remote-control", "--session-id", "session_01PIN"],
             ["/bin/sh", "/usr/bin/node", str(cli), "--session-id", "cse_01SH", "--sdk-url", "wss://x"],
             ["/bin/echo", "node", str(cli), "--session-id", "cse_01ECHO", "--sdk-url", "wss://x"],
             ["/usr/bin/node", "/x/other.js", str(cli), "--session-id", "cse_01ARG", "--sdk-url", "wss://x"],
             ["/usr/bin/python3", str(cli), "--session-id", "cse_01PY", "--sdk-url", "wss://x"]]
    pids = _procs(monkeypatch, m, *argvs)
    assert m.live_sessions(m.process_table()) == {"01CLI", "01ALIAS", "01SHEBANG", "01SPACED", "01PIN"}
    assert [m.session_pid(s) for s in ("cse_01CLI", "cse_01ALIAS", "cse_01SHEBANG", "cse_01SPACED")] \
        == pids[:4]
    for sid in ("cse_01SH", "cse_01ECHO", "cse_01ARG", "cse_01PY"):
        assert m.session_pid(sid) is None
    assert m.live_sessions([" ".join(a) for a in argvs]) == set()    # rows with no pid to read
    _ps_table(monkeypatch, m, "".join(f"{' '.join(a)}\n" for a in argvs))
    assert m.live_sessions(m.process_table()) == set()               # pids whose argv reads None
    assert m.session_pid("cse_01CLI") is None
    for argv, held in ((["/usr/bin/node", str(cli), "remote-control", "--session-id", "session_01PIN"], "host"),
                       ([str(node), str(link), "remote-control"], "host"),
                       (["/bin/sh", "/usr/bin/node", str(cli), "remote-control"], "gone"),
                       (["/usr/bin/node", str(cli), "--print"], "gone"),
                       (["/usr/bin/node", "/x/other.js", str(cli), "remote-control"], "gone")):
        _ps_table(monkeypatch, m, " ".join(argv) + "\n", argv={4242: argv})
        assert m.host_at(4242) == held, argv
    _ps_table(monkeypatch, m, f"/usr/bin/node {cli} remote-control\n")
    assert m.host_at(4242) == "unknown"       # node runs there; with no argv, which script is unknown
    # host_at() decides on one argv read (merge-gate finding): a first read that
    # failed and a second that answered must never add up to "gone", which
    # stop_orphan() takes as a stop and restart_logged_out() records
    for later, held in ((["/usr/bin/node", str(cli), "remote-control"], "unknown"),
                        (["/usr/bin/node", "/x/other.js"], "unknown"),
                        (None, "unknown")):
        reads = iter([None] + [later] * 3)
        monkeypatch.setattr(m, "proc_argv", lambda pid: next(reads))
        assert m.host_at(4242) == held, later
    reads = iter([["/usr/bin/node", str(cli), "remote-control"], None, None])
    monkeypatch.setattr(m, "proc_argv", lambda pid: next(reads))
    assert m.host_at(4242) == "host"          # a read that answered decides, whatever a later one says


@pytest.mark.parametrize("dirs", [
    ["a b"],
    [" " * 32],
    [" " * 33],
    [" " * 40] * 5,
], ids=["one-space", "32-spaces", "33-spaces", "200-spaces"])
def test_an_npm_claude_under_a_path_with_any_number_of_spaces_is_read(tmp_path, monkeypatch, dirs):
    """#758 (merge-gate finding): node's script was found in ps's text, first
    only up to its 32nd space, so a cli.js under a path with more spaces was not
    claude: the sweep unlinked its live child's aged records and session_pid()
    could not find it. host_at() split ps's row into words and joined them
    again, so a run of spaces became one and a live pin read "gone". The script
    is the kernel's argv[1], whole however many spaces it holds, and host_at()
    reads the row whole; the same words after another command still prove
    nothing."""
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    cli = tmp_path.joinpath(*dirs) / "cli.js"
    cli.parent.mkdir(parents=True)
    cli.write_text("")
    link = tmp_path / "claude"
    link.symlink_to(cli)
    paths = {"claude": str(link), "node": "/usr/bin/node"}
    monkeypatch.setattr(m.shutil, "which", lambda name, *a, **kw: paths.get(name))
    child = ["/usr/bin/node", str(cli), "--print", "--session-id", "cse_01LIVE", "--sdk-url", "wss://x"]
    shell = ["/bin/sh", "/usr/bin/node", str(cli), "--print", "--session-id", "cse_01DEAD", "--sdk-url", "wss://x"]
    pids = _procs(monkeypatch, m, child, shell)
    assert m.session_pid("cse_01LIVE") == pids[0]
    assert m.session_pid("cse_01DEAD") is None
    claude, node = m.claude_paths(), m.node_paths()
    assert m.session_child_id(" ".join(child), claude, node, pids[0]) == "cse_01LIVE"
    assert m.session_child_id(" ".join(shell), claude, node, pids[1]) is None
    for argv, held in ((["/usr/bin/node", str(cli), "remote-control", "--session-id", "session_01PIN"], "host"),
                       (["/bin/sh", "/usr/bin/node", str(cli), "remote-control"], "gone")):
        _ps_table(monkeypatch, m, " ".join(argv) + "\n", argv={4242: argv})
        assert m.host_at(4242) == held, argv
    hosts = _running_host(m, tmp_path / "repo", [time.time()])
    h = next(iter(hosts.values()))
    _procs(monkeypatch, m, child, shell)
    live = [logs / f"{h.debugfile.stem}-cse_01LIVE.log", logs / "bridge-transcript-cse_01LIVE.jsonl"]
    dead = [logs / f"{h.debugfile.stem}-cse_01DEAD.log", logs / "bridge-transcript-cse_01DEAD.jsonl"]
    for f in (*live, *dead):
        f.write_text("x")
    _age_past_retention(m, *live, *dead)
    state, now = _idle_check_due(m)
    assert m.cycle(hosts, [], now, state) is True
    assert [f.name for f in live if not f.exists()] == []
    assert [f.name for f in dead if f.exists()] == []
    native = cli.parent / "claude"                 # a native claude under the same path
    native.write_text("")
    paths["claude"] = str(native)
    _ps_table(monkeypatch, m, f"{native} remote-control --session-id session_01PIN\n")
    assert m.host_at(4242) == "host"


def _counted_argv(monkeypatch, m, answer):
    """proc_argv() answers `answer` for any pid; returns the list of pids read."""
    reads = []
    monkeypatch.setattr(m, "proc_argv", lambda pid: reads.append(pid) or (list(answer) if answer else None))
    return reads


@pytest.mark.parametrize("folder", ["node" + " " * 33 + "tools", "node tools", "nodejs  tools", "claude code"],
                         ids=["node-33-spaces", "node-space", "nodejs-two-spaces", "claude-space"])
def test_host_at_reads_the_exact_native_claude_under_a_folder_named_like_node(tmp_path, monkeypatch, folder):
    """#758 (merge-gate finding): a native claude under `~/node<spaces>tools/`
    made the row's first word `.../node`, so host_at() took it for a node row
    and, with argv unread, answered "unknown" before it looked at the exact
    claude the hosts run: stop_orphan() refused to stop a live pin and login
    recovery could never restart it. Under `~/claude code/` the first word
    `~/claude` was read as claude and the pin read "gone". The exact native
    path needs no argv and is read before any first word; an npm row under the
    same folder with argv unread stays "unknown"; argv, when read, decides
    both, and is read once."""
    import signal
    m = load()
    install = tmp_path / folder
    install.mkdir()
    native, cli = install / "claude", install / "cli.js"
    native.write_text("")
    cli.write_text("")
    paths = {"claude": str(native), "node": "/usr/bin/node"}
    monkeypatch.setattr(m.shutil, "which", lambda name, *a, **kw: paths.get(name))
    pin = f"{native} remote-control --session-id session_01PIN"
    for argv, held in ((None, "host"), ([str(native), "remote-control", "--session-id", "session_01PIN"], "host")):
        _ps_table(monkeypatch, m, pin + "\n")
        reads = _counted_argv(monkeypatch, m, argv)
        assert (m.host_at(4242), len(reads)) == (held, 1), argv
    paths["claude"] = str(cli)                     # an npm install in the same folder
    npm = f"/usr/bin/node {cli} remote-control"
    for argv, held in ((None, "unknown"), (["/usr/bin/node", str(cli), "remote-control"], "host")):
        _ps_table(monkeypatch, m, npm + "\n")
        reads = _counted_argv(monkeypatch, m, argv)
        assert (m.host_at(4242), len(reads)) == (held, 1), argv
    _ps_table(monkeypatch, m, "/usr/bin/python3 -m http.server\n")
    _counted_argv(monkeypatch, m, None)
    assert m.host_at(4242) == "gone"               # no remote-control word: no host, argv or not
    # stop_orphan() stops the native pin with argv unread: SIGINT, then gone
    paths["claude"] = str(native)
    state, sent = ["host"], []
    monkeypatch.setattr(m, "ps_row", lambda pid: pin if state[0] == "host" else "")

    def kill(pid, sig):
        if state[0] == "gone":
            raise ProcessLookupError(pid)
        if sig:
            sent.append(signal.Signals(sig).name)
            state[0] = "gone"

    monkeypatch.setattr(m.os, "kill", kill)
    monkeypatch.setattr(m, "probe", lambda pid: "gone" if state[0] == "gone" else "alive")
    monkeypatch.setattr(m, "time", _ScriptedTime(m.time, None, lambda seconds: None))
    _counted_argv(monkeypatch, m, None)
    assert m.stop_orphan(4242) is True
    assert sent == ["SIGINT"]


def test_argv_decides_a_command_whose_path_reads_like_claude(tmp_path, monkeypatch):
    """#758: ps's text cannot say where a path with spaces ends, so a first word
    named claude, or a row starting with the claude the hosts run, proves
    nothing once argv can be read. A node under `~/claude tools/` running
    claude's cli.js is an npm pin and its child, not claude with the arguments
    `tools/node ...`; a shell under the same folder carrying a dead session's
    flags is no child; and `/a b/claude ...` run as the executable /a with the
    argument b/claude is not the claude at `/a b/claude`. host_at() reads the
    pin as "host" and the others as "gone"; session_pid() hands park_idle()'s
    SIGTERM only the real child; the sweep keeps only the live child's records.
    With argv unread, a remote-control row it cannot prove stays "unknown"."""
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    tools = tmp_path / "claude tools"
    tools.mkdir()
    node, sh = str(tools / "node"), str(tools / "sh")
    cli = tmp_path / "pkg" / "cli.js"
    cli.parent.mkdir()
    cli.write_text("")
    link = tmp_path / "bin" / "claude"
    link.parent.mkdir()
    link.symlink_to(cli)
    paths = {"claude": str(link)}                  # no node on PATH: the row's own node
    monkeypatch.setattr(m.shutil, "which", lambda name, *a, **kw: paths.get(name))
    pin = [node, str(cli), "remote-control", "--session-id", "session_01PIN"]
    _ps_table(monkeypatch, m, " ".join(pin) + "\n", argv={4242: pin})
    assert m.host_at(4242) == "host"
    _ps_table(monkeypatch, m, " ".join(pin) + "\n")
    assert m.host_at(4242) == "unknown"            # argv unread: never "gone" on a guess
    live = [node, str(cli), "--print", "--session-id", "cse_01LIVE", "--sdk-url", "wss://x"]
    dead = [sh, "-c", "sleep", "--session-id", "cse_01DEAD", "--sdk-url", "wss://x"]
    pids = _procs(monkeypatch, m, live, dead)
    assert m.session_pid("cse_01LIVE") == pids[0]
    assert m.session_pid("cse_01DEAD") is None     # never handed to park_idle()'s SIGTERM
    records = {sid: [logs / f"bridge-transcript-cse_{sid}.jsonl"] for sid in ("01LIVE", "01DEAD")}
    for f in (*records["01LIVE"], *records["01DEAD"]):
        f.write_text("x")
    _age_past_retention(m, *records["01LIVE"], *records["01DEAD"])
    state, now = _idle_check_due(m)
    assert m.cycle({}, [], now, state) is True
    assert [f.name for f in records["01LIVE"] if not f.exists()] == []
    assert [f.name for f in records["01DEAD"] if f.exists()] == []
    native = tmp_path / "a b" / "claude"           # the claude the hosts run, under a spaced path
    native.parent.mkdir()
    native.write_text("")
    (tmp_path / "a").write_text("")
    paths["claude"] = str(native)
    split = [str(tmp_path / "a"), "b/claude", "remote-control"]
    _ps_table(monkeypatch, m, " ".join(split) + "\n", argv={4242: split})
    assert m.host_at(4242) == "gone"               # /a with the argument b/claude: not claude
    whole = [str(native), "remote-control"]
    _ps_table(monkeypatch, m, " ".join(whole) + "\n", argv={4242: whole})
    assert m.host_at(4242) == "host"
    child = [str(tmp_path / "a"), "b/claude", "--print", "--session-id", "cse_01SPLIT", "--sdk-url", "wss://x"]
    _procs(monkeypatch, m, child)
    assert m.session_pid("cse_01SPLIT") is None


@pytest.mark.parametrize("case", ["relative-dotdot", "absolute-dotdot", "plain-path",
                                  "directory-script", "split-spaced-path"])
def test_claude_named_in_another_node_scripts_arguments_is_not_its_child(tmp_path, monkeypatch, case):
    """#758 (merge-gate findings): node's script was guessed from ps's text, so
    another node script's arguments read as claude -- realpath() collapsed `x/..`
    without asking whether x exists (`node other.js <32 args> sub/../cli.js`),
    and the first prefix that exists passed over a directory script (`node
    other dir/../cli.js`, node running other/index.js) -- keeping a dead
    session's aged transcript and handing session_pid() an unrelated pid that
    park_idle() sends SIGTERM. No rule on the text can be right: `node /a
    b/cli.js` is node running claude under a spaced path, or node running /a
    with the argument b/cli.js. The kernel's argv tells them apart, and its
    argv[1] alone is node's script; the real child beside each, its row the same
    words, stays live."""
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    monkeypatch.chdir(tmp_path)
    cli = tmp_path / "a b" / "cli.js"             # claude under a path with a space
    cli.parent.mkdir()
    cli.write_text("")
    link = tmp_path / "claude"
    link.symlink_to(cli)
    paths = {"claude": str(link), "node": "/usr/bin/node"}
    monkeypatch.setattr(m.shutil, "which", lambda name, *a, **kw: paths.get(name))
    other = tmp_path / "other.js"
    other.write_text("")
    if case == "directory-script":                # node runs other/index.js
        (tmp_path / "other").mkdir()
        (tmp_path / "other" / "index.js").write_text("")
        (tmp_path / "other dir").mkdir()
    if case == "split-spaced-path":               # node runs /a, with the argument b/cli.js
        (tmp_path / "a").write_text("")
    script = {"relative-dotdot": [str(other), *["x"] * 32, "sub/../a b/cli.js"],
              "absolute-dotdot": [str(other), *["x"] * 32, f"{tmp_path}/sub/../a b/cli.js"],
              "plain-path": [str(other), *["x"] * 32, str(cli)],
              "directory-script": [str(tmp_path / "other"), "dir/../a b/cli.js"],
              "split-spaced-path": [str(tmp_path / "a"), "b/cli.js"]}[case]
    dead = ["/usr/bin/node", *script, "--print", "--session-id", "cse_01DEAD", "--sdk-url", "fixture"]
    live = ["/usr/bin/node", str(cli), "--print", "--session-id", "cse_01LIVE", "--sdk-url", "fixture"]
    pids = _procs(monkeypatch, m, dead, live)
    assert m.session_pid("cse_01DEAD") is None    # never handed to park_idle()'s SIGTERM
    assert m.session_pid("cse_01LIVE") == pids[1]
    old = [logs / "bridge-transcript-cse_01DEAD.jsonl", logs / "bridge-transcript-cse_01LIVE.jsonl"]
    for f in old:
        f.write_text("x")
    _age_past_retention(m, *old)
    state, now = _idle_check_due(m)
    assert m.cycle({}, [], now, state) is True
    assert [f.name for f in old if f.exists()] == ["bridge-transcript-cse_01LIVE.jsonl"]
    claude, node = m.claude_paths(), m.node_paths()
    assert m.session_child_id(" ".join(dead), claude, node, pids[0]) is None
    assert m.session_child_id(" ".join(live), claude, node, pids[1]) == "cse_01LIVE"


def test_two_real_processes_with_one_ps_row_are_told_apart_by_their_argv(tmp_path, monkeypatch):
    """#758, the merge gate's attack with real processes and the real ps: two
    processes whose rows read the same words but for the session id -- `node
    <tmp>/a b/cli.js --print --session-id ...` -- one running the script
    `<tmp>/a b/cli.js` (claude's, under a spaced path), the other running
    `<tmp>/a` with the argument `b/cli.js`. Only the first is claude's child:
    session_pid() finds it and never the other, and the sweep keeps only its
    aged record. /bin/sh stands in for node, its argv[0] set to node's path."""
    import subprocess
    import sys
    m = load()
    if m.process_table() is None:
        pytest.skip("no readable ps here")
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    cli = tmp_path / "a b" / "cli.js"
    cli.parent.mkdir()
    for script in (cli, tmp_path / "a"):
        script.write_text("echo ready; read x\n")
    link = tmp_path / "claude"
    link.symlink_to(cli)
    monkeypatch.setattr(m.shutil, "which", lambda name, *a, **kw: str(link) if name == "claude" else None)
    procs = [subprocess.Popen(["/usr/bin/node", *script, "--print", "--session-id", sid, "--sdk-url", "wss://x"],
                              executable="/bin/sh", stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
             for script, sid in (([str(cli)], "cse_01LIVE"), ([str(tmp_path / "a"), "b/cli.js"], "cse_01DEAD"))]
    try:
        for p in procs:
            assert p.stdout.readline() == "ready\n"
        if sys.platform == "darwin" and m.proc_argv(procs[0].pid) is None:
            pytest.skip("this macOS sandbox shows no KERN_PROCARGS2, even a child's")
        assert m.session_pid("cse_01LIVE") == procs[0].pid
        assert m.session_pid("cse_01DEAD") is None    # never handed to park_idle()'s SIGTERM
        old = [logs / "bridge-transcript-cse_01LIVE.jsonl", logs / "bridge-transcript-cse_01DEAD.jsonl"]
        for f in old:
            f.write_text("x")
        _age_past_retention(m, *old)
        state, now = _idle_check_due(m)
        assert m.cycle({}, [], now, state) is True
        assert [f.name for f in old if f.exists()] == ["bridge-transcript-cse_01LIVE.jsonl"]
    finally:
        for p in procs:
            p.stdin.close()
            p.wait(timeout=HANG_TIMEOUT)
            p.stdout.close()


def test_proc_argv_reads_each_argument_whole_from_the_kernel():
    """#758: ps joins argv with spaces; proc_argv() reads the kernel's own copy,
    each argument whole -- spaces inside one, a run of them, an empty one -- so
    node's script is argv[1] whatever path it sits under. A real process, read
    as the supervisor reads it (/proc on Linux, KERN_PROCARGS2 on macOS); once
    reaped, its pid reads None."""
    import subprocess
    import sys
    m = load()
    if sys.platform != "darwin" and not os.path.exists("/proc/self/cmdline"):
        pytest.skip("neither /proc nor macOS: proc_argv() reads None here by design")
    args = ["/opt/node js/bin/node", "/a b/cli.js", "  two  spaces  ", "", "--session-id", "cse_01X"]
    p = subprocess.Popen(["/bin/sh", "-c", "echo ready; read x", *args],
                         stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
    try:
        assert p.stdout.readline() == "ready\n"   # sh runs its script: its argv is its own
        got = m.proc_argv(p.pid)
        if got is None and sys.platform == "darwin":
            pytest.skip("this macOS sandbox shows no KERN_PROCARGS2, even for a child")
        assert got is not None and got[1:] == ["-c", "echo ready; read x", *args]
    finally:
        p.stdin.close()
        p.wait(timeout=HANG_TIMEOUT)
        p.stdout.close()
    assert m.proc_argv(p.pid) is None


def test_procargs2_argv_reads_a_macos_kern_procargs2_buffer(monkeypatch):
    """#758: on macOS proc_argv() reads sysctl's KERN_PROCARGS2 buffer -- argc,
    the executable's path, NUL padding, the arguments, then the environment --
    and each argument comes back whole; a buffer short of argc whole arguments,
    an empty one and argc 0 are unread."""
    import sys
    m = load()
    argc = (3).to_bytes(4, sys.byteorder)
    body = b"/usr/local/bin/node\0\0\0\0" + b"node\0/a b/cli.js\0  two  spaces \0" + b"HOME=/Users/me\0"
    assert m.procargs2_argv(argc + body) == ["node", "/a b/cli.js", "  two  spaces "]
    assert m.procargs2_argv(argc + body[:-len(b"HOME=/Users/me\0")]) == ["node", "/a b/cli.js", "  two  spaces "]
    assert m.procargs2_argv(argc + b"/usr/local/bin/node\0\0node\0/a b/cli.js") is None
    assert m.procargs2_argv((5).to_bytes(4, sys.byteorder) + body[:-len(b"HOME=/Users/me\0")]) is None
    assert m.procargs2_argv((0).to_bytes(4, sys.byteorder) + body) is None
    assert m.procargs2_argv(b"") is None
    monkeypatch.setattr(m.sys, "platform", "darwin")
    monkeypatch.setattr(m, "darwin_procargs", lambda pid: argc + body if pid == 42 else None)
    assert m.proc_argv(42) == ["node", "/a b/cli.js", "  two  spaces "]
    assert m.proc_argv(43) is None


def test_darwin_procargs_asks_sysctl_for_argmax_then_the_pids_arguments(monkeypatch):
    """#758: the macOS read is sysctl(3) twice, as ps itself reads a process:
    {CTL_KERN, KERN_ARGMAX} for the buffer's size, then {CTL_KERN,
    KERN_PROCARGS2, pid} into it. A libc stand-in with sysctl's own C signature
    checks the call -- the mib, the lengths, NULL new values -- and a refused
    one reads None."""
    import ctypes
    import sys
    m = load()
    payload = (2).to_bytes(4, sys.byteorder) + b"/usr/bin/node\0\0\0node\0/a b/cli.js\0HOME=/x\0"
    proto = ctypes.CFUNCTYPE(ctypes.c_int, ctypes.POINTER(ctypes.c_int), ctypes.c_uint, ctypes.c_void_p,
                             ctypes.POINTER(ctypes.c_size_t), ctypes.c_void_p, ctypes.c_size_t)
    calls = []

    def sysctl(name, namelen, oldp, oldlenp, newp, newlen):
        mib = [name[i] for i in range(namelen)]
        calls.append((mib, oldlenp[0], newp, newlen))
        if mib == [1, 8]:
            ctypes.c_int.from_address(oldp).value = 4096
            oldlenp[0] = ctypes.sizeof(ctypes.c_int)
            return 0
        if mib == [1, 49, 4242]:
            ctypes.memmove(oldp, payload, len(payload))
            oldlenp[0] = len(payload)
            return 0
        return -1

    class Libc:
        def __init__(self, *args, **kwargs):
            self.sysctl = proto(sysctl)

    monkeypatch.setattr(ctypes, "CDLL", Libc)
    assert m.darwin_procargs(4242) == payload
    assert calls == [([1, 8], ctypes.sizeof(ctypes.c_int), None, 0), ([1, 49, 4242], 4096, None, 0)]
    assert m.procargs2_argv(m.darwin_procargs(4242)) == ["node", "/a b/cli.js"]
    assert m.darwin_procargs(7) is None


@pytest.mark.parametrize("install", ["native", "npm", "npm-aliased"])
def test_the_periodic_sweep_keeps_no_record_for_session_flags_in_another_command(tmp_path, monkeypatch, install):
    """#758: a shell carrying a dead session's `--session-id ... --sdk-url`
    as arguments kept its aged records; a real child under a home with a space
    still keeps its own, whether claude is a native binary or npm's cli.js run
    by node (the second gate finding: its live records were unlinked)."""
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    if install == "native":
        store, _ = _claude_store(tmp_path, monkeypatch, m)
        child = [f"{store}/2.1.330"]
    else:
        cli, _, _ = _npm_claude(tmp_path, monkeypatch, m)
        if install == "npm-aliased":               # ps names cli.js through a linked dir
            alias = tmp_path / "alias dir"
            alias.symlink_to(cli.parents[3])
            cli = alias / cli.relative_to(cli.parents[3])
        child = ["/usr/bin/node", str(cli)]
    hosts = _running_host(m, tmp_path / "repo", [time.time()])
    h = next(iter(hosts.values()))
    _procs(monkeypatch, m, ["/bin/sh", "-c", "sleep", "--session-id", "cse_01DEAD", "--sdk-url", "wss://x"],
           [*child, "--print", "--session-id", "cse_01LIVE", "--sdk-url", "wss://x"])
    live = [logs / f"{h.debugfile.stem}-cse_01LIVE.log", logs / "bridge-transcript-cse_01LIVE.jsonl"]
    dead = [logs / f"{h.debugfile.stem}-cse_01DEAD.log", logs / "bridge-transcript-cse_01DEAD.jsonl"]
    for f in (*live, *dead):
        f.write_text("x")
    _age_past_retention(m, *live, *dead)
    state, now = _idle_check_due(m)
    assert m.cycle(hosts, [], now, state) is True
    assert [f.name for f in live if not f.exists()] == []
    assert [f.name for f in dead if f.exists()] == []


def test_a_bare_session_id_in_an_unrelated_command_does_not_keep_a_dead_record(tmp_path, monkeypatch):
    """#758: a `--session-id` token alone proves nothing -- `printf %s
    --session-id cse_01OLD` is not a session child. Only the argv session_pid()
    reads as one (--session-id beside --sdk-url) keeps a record."""
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    table = "/bin/printf %s --session-id cse_01OLD\n"
    _ps_table(monkeypatch, m, table)
    hosts = _running_host(m, tmp_path / "repo", [time.time()])
    h = next(iter(hosts.values()))
    dead = [logs / f"{h.debugfile.stem}-cse_01OLD.log",
            logs / "bridge-transcript-cse_01OLD.jsonl"]
    for f in dead:
        f.write_text("x")
    _age_past_retention(m, *dead)
    state, now = _idle_check_due(m)
    m.cycle(hosts, [], now, state)
    assert [f.name for f in dead if f.exists()] == []


def test_a_failed_ps_leaves_the_records_for_the_next_check(tmp_path, monkeypatch):
    """#758: a nonzero ps exit is an unread table even when it printed rows, so
    that idle check unlinks nothing; the next check sweeps."""
    import subprocess
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    table = "/x/claude --session-id cse_01LIVE --sdk-url wss://x\n"
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, run=lambda cmd, **kw: subprocess.CompletedProcess(
        cmd, 1, stdout=table, stderr="ps: partial")))
    hosts = _running_host(m, tmp_path / "repo", [time.time()])
    old = logs / "bridge-transcript-cse_01OLD.jsonl"
    old.write_text("x")
    _age_past_retention(m, old)
    state, now = _idle_check_due(m)
    assert m.cycle(hosts, [], now, state) is True
    assert old.exists()


def test_the_periodic_sweep_waits_when_the_process_table_is_unread(tmp_path, monkeypatch):
    """#758: with no process table nothing proves a session dead, so that idle
    check unlinks nothing; the next one sweeps."""
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    _ps_table(monkeypatch, m, "/x/claude --print --session-id cse_01LIVE --sdk-url wss://x\n", code=1)
    hosts = _running_host(m, tmp_path / "repo", [time.time()])
    old = logs / "bridge-transcript-cse_01OLD.jsonl"
    old.write_text("x")
    _age_past_retention(m, old)
    state, now = _idle_check_due(m)
    assert m.cycle(hosts, [], now, state) is True
    assert old.exists()


def test_the_periodic_sweep_drops_a_retired_folders_logs(tmp_path, monkeypatch):
    """#758: a folder removed from rc-hosts keeps no claim on its host-level
    logs. They are one per folder, not one per session, and with no process
    naming them nothing writes them any more, so they must age out like any
    other record -- otherwise a supervisor that never restarts accumulates
    them as folders are retired (the evaluator's refusal)."""
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    _ps_table(monkeypatch, m, "/usr/bin/vim notes.txt\n")
    h = m.Host(str(tmp_path / "retired"), "gw")     # the folder is gone: hosts no longer holds it
    old = [h.logfile, h.debugfile, h.logfile.with_suffix(".log.1"), h.debugfile.with_suffix(".log.1"),
           logs / "bridge-transcript-session_01GONE.jsonl"]   # a retired pin's record: no config, no row
    kept = logs / "kept.log"
    for f in (*old, kept):
        f.write_text("x")
    _age_past_retention(m, *old)
    state, now = _idle_check_due(m)
    assert m.cycle({}, [], now, state) is True
    assert [f.name for f in old if f.exists()] == []
    assert kept.exists()                                    # inside the week: kept


def test_a_script_row_running_a_shell_keeps_no_dead_record(tmp_path, monkeypatch):
    """#758: a `script` row whose launched command is /bin/sh does not serve a
    session just because a later word is the wrapper's path and a --session-id
    (the evaluator's refusal). The launched command decides, so the dead
    session's records go while a configured host's own logs stay."""
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    _ps_table(monkeypatch, m,
              "/usr/bin/script -q /dev/null /bin/sh /x/ccmorph-rc --session-id cse_01DEAD\n")
    h = m.Host(str(tmp_path / "repo"), "gw")       # configured, not running
    dead = [logs / "repo.debug-cse_01DEAD.log", logs / "bridge-transcript-cse_01DEAD.jsonl"]
    own = [h.logfile, h.debugfile]
    for f in (*dead, *own):
        f.write_text("x")
    _age_past_retention(m, *dead, *own)
    state, now = _idle_check_due(m)
    assert m.cycle({h.folder: h}, [], now, state) is True
    assert [f.name for f in dead if f.exists()] == []
    assert all(f.exists() for f in own)


def _spaced_install(tmp_path, lib_dir=None):
    """The add-on loaded from a copy under a path with spaces, beside ccmorph-rc
    so HERE and rc_module() both read that path.

    `lib_dir` is the CCMORPH_LIB_DIR the test set: the real core is linked into
    its libexec, because the add-on asks that binary for the edge rules now and
    a path with spaces is exactly what this file is about -- a core the add-on
    cannot run would answer every rule "not up" and hide the thing under test."""
    import shutil
    here = tmp_path / "Application Support" / "cc morph" / "remote-control"
    here.mkdir(parents=True)
    for name in ("ccmorph-rc-hosts", "ccmorph-rc"):
        shutil.copy(SCRIPT.parent / name, here / name)
    if lib_dir is not None:
        libexec = Path(lib_dir).parent / "libexec"
        libexec.mkdir(parents=True, exist_ok=True)
        real = SCRIPT.parent.parent.parent / "libexec" / "ccmorph-core"
        if not real.exists():
            pytest.skip("the core is not built; run `make shim`")
        (libexec / "ccmorph-core").symlink_to(real)
    return load_script(here / "ccmorph-rc-hosts", "rc_hosts")


@pytest.mark.parametrize("managed", [True, False], ids=["beside-a-managed-host", "alone"])
@pytest.mark.parametrize("row", ["pty-row", "claude-row"])
def test_the_periodic_sweep_reads_a_live_pin_and_adapter_under_a_path_with_spaces(
        tmp_path, monkeypatch, row, managed):
    """#758: ps joins a command's argv with spaces, so an add-on, a lib dir or a
    claude under a path with spaces split into several words, and a reader that
    looked for the path at a word position missed the live pin and the adapter:
    their aged records and log were unlinked while the processes still wrote
    them. The rows the supervisor's own commands make are matched by their whole
    start. The pin here is in no config, so only its ps row can hold it."""
    lib = tmp_path / "lib dir" / "lib"
    monkeypatch.setenv("CCMORPH_LIB_DIR", str(lib))
    m = _spaced_install(tmp_path, lib)
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    claude = str(tmp_path / "home dir" / ".local" / "bin" / "claude")
    monkeypatch.setattr(m.shutil, "which", lambda name, *a, **kw: claude if name == "claude" else None)
    adapter = m.rc_module().ADAPTER
    assert " " in str(m.HERE) and " " in str(adapter)
    pin = m.Host(str(tmp_path / "pin"), "gw", ("--session-id", "session_01PIN"))   # not in hosts
    hosts = _running_host(m, tmp_path / "repo", [time.time()]) if managed else {}
    launched = (f"/usr/bin/script -q /dev/null {m.HERE / 'ccmorph-rc'} gw -- " if row == "pty-row"
                else f"{claude} remote-control ")
    _ps_table(monkeypatch, m,
              f"{launched}--session-id session_01PIN --debug-file={pin.debugfile}\n"
              f"{adapter} adapter ds --auto --parent-pid 1\n")
    held = [logs / "bridge-transcript-session_01PIN.jsonl",
            logs / f"{pin.debugfile.stem}-cse_01PIN.log", logs / "adapter-ds.log"]
    dead = [logs / "bridge-transcript-cse_01DEAD.jsonl", logs / "adapter-old.log"]
    for f in (*held, *dead):
        f.write_text("x")
    _age_past_retention(m, *held, *dead)
    state, now = _idle_check_due(m)
    assert m.cycle(hosts, [], now, state) is True
    assert [f.name for f in held if not f.exists()] == []
    assert [f.name for f in dead if f.exists()] == []


def test_a_pinned_host_start_removes_its_stale_bridge_transcript(tmp_path, monkeypatch):
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: FakeProc()))
    repo = tmp_path / "repo"
    repo.mkdir()
    mine = logs / "bridge-transcript-session_01X.jsonl"
    other = logs / "bridge-transcript-session_01Y.jsonl"
    mine.write_text("x")
    other.write_text("x")
    m.Host(str(repo), "gw", ("--session-id", "session_01X")).start()
    assert not mine.exists()
    assert other.exists()


def test_a_failing_hand_back_is_retried_at_most_once_per_rewake_after(tmp_path, monkeypatch):
    """A 409 or 503 left `done` unset, so the POST repeated every RECOVER_EVERY.
    A transient error (no answer from the server) is still retried at the next check."""
    import json
    import urllib.error
    m = load()
    repo = tmp_path / "repo"
    (repo / ".claude").mkdir(parents=True)
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    active = [{"id": "cse_01A", "environment_id": "env_01R", "connection_status": "disconnected"}]
    posts = []
    fail = [None]

    def api(method, path, token, body=None):
        if method == "POST":
            posts.append(body["session_id"])
            raise fail[0] or urllib.error.HTTPError(path, 409, "conflict", {}, None)
        return {"data": active}
    clock = [1000.0]
    monkeypatch.setattr(m, "api", api)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    monkeypatch.setattr(m, "time", _ScriptedTime(m.time, clock, m.time.sleep))
    done = {}
    for _ in range(int(m.REWAKE_AFTER // m.RECOVER_EVERY)):
        m.recover_processless([str(repo)], done, {str(repo)})
        clock[0] += m.RECOVER_EVERY
    assert posts == ["cse_01A"]                       # answered 409: once per REWAKE_AFTER

    posts.clear()
    done.clear()
    fail[0] = TimeoutError("timed out")
    for _ in range(3):
        m.recover_processless([str(repo)], done, {str(repo)})
        clock[0] += m.RECOVER_EVERY
    assert len(posts) == 3                            # no answer: the next check retries


@pytest.mark.parametrize("seed", ["busy", "lost"])
def test_one_session_gets_one_hand_back_per_cycle(tmp_path, monkeypatch, seed):
    """A disconnected session remembered in busy.json was handed back by both
    recovery functions in one cycle: two POSTs, two restarts of one turn. A
    `busy` one became `lost` and was handed back again the next cycle."""
    import json
    m = load()
    monkeypatch.setattr(m, "BUSY", tmp_path / "busy.json")
    m.BUSY.write_text(json.dumps({"cse_01B": seed}))
    repo = tmp_path / "repo"
    (repo / ".claude").mkdir(parents=True)
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    posts = []

    def api(method, path, token, body=None):
        if method == "POST":
            posts.append(body["session_id"])
            return {}
        return {"data": [{"id": "cse_01B", "environment_id": "env_01R",
                          "connection_status": "disconnected"}]}
    monkeypatch.setattr(m, "api", api)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    up = {str(repo)}
    done, failed = {}, set()
    for _ in range(2):                    # two disconnected cycles
        handed = m.recover_processless([str(repo)], done, up, failed)
        m.recover_interrupted([str(repo)], up, handed)
    assert posts == ["cse_01B"]
    assert json.loads(m.BUSY.read_text()) == {"cse_01B": "requeued"}


def _failing_hand_back(tmp_path, monkeypatch, error):
    """One disconnected session remembered `lost` whose hand-back POST raises
    error(path); returns (module, repo, posts, clock)."""
    import json
    m = load()
    monkeypatch.setattr(m, "BUSY", tmp_path / "busy.json")
    m.BUSY.write_text(json.dumps({"cse_01B": "lost"}))
    repo = tmp_path / "repo"
    (repo / ".claude").mkdir(parents=True)
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    posts = []

    def api(method, path, token, body=None):
        if method == "POST":
            posts.append(body["session_id"])
            raise error(path)
        return {"data": [{"id": "cse_01B", "environment_id": "env_01R",
                          "connection_status": "disconnected"}]}
    clock = [1000.0]
    monkeypatch.setattr(m, "api", api)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    monkeypatch.setattr(m, "time", _ScriptedTime(m.time, clock, m.time.sleep))
    return m, repo, posts, clock


def _posts_per_cycle(m, repo, posts, clock, n, done, failed):
    """POSTs per cycle over n cycles RECOVER_EVERY apart, both calls as main() runs them."""
    up, per = {str(repo)}, []
    for _ in range(n):
        before = len(posts)
        handed = m.recover_processless([str(repo)], done, up, failed)
        m.recover_interrupted([str(repo)], up, handed)
        per.append(len(posts) - before)
        clock[0] += m.RECOVER_EVERY
    return per


@pytest.mark.parametrize("code", [409, 503])
def test_a_failed_hand_back_is_not_retried_by_the_other_function(tmp_path, monkeypatch, code):
    """#75 let a 409/503 fall through to recover_interrupted, which POSTed again
    and recorded `lost`, so the next cycle POSTed again: [2,1,1,1], one hand-back
    every RECOVER_EVERY instead of one per REWAKE_AFTER."""
    import json
    import urllib.error
    m, repo, posts, clock = _failing_hand_back(
        tmp_path, monkeypatch, lambda p: urllib.error.HTTPError(p, code, "no", {}, None))
    done, failed = {}, set()
    assert _posts_per_cycle(m, repo, posts, clock, 4, done, failed) == [1, 0, 0, 0]
    assert json.loads(m.BUSY.read_text()) != {"cse_01B": "requeued"}
    clock[0] = 1000.0 + m.REWAKE_AFTER                 # the window has passed: once more
    assert _posts_per_cycle(m, repo, posts, clock, 2, done, failed) == [1, 0]


def test_a_new_turn_cut_off_soon_after_a_hand_back_is_requeued_once(tmp_path, monkeypatch):
    """A successful hand-back holds the session in `done` for REWAKE_AFTER; that
    hold must not stop recover_interrupted re-queueing a new turn cut off inside
    it (once, on the second disconnected check), as before #75."""
    import json
    m = load()
    monkeypatch.setattr(m, "BUSY", tmp_path / "busy.json")
    repo = tmp_path / "repo"
    (repo / ".claude").mkdir(parents=True)
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    session = {"id": "cse_01B", "environment_id": "env_01R", "connection_status": "disconnected"}
    posts = []

    def api(method, path, token, body=None):
        if method == "POST":
            posts.append(body["session_id"])
            return {}
        return {"data": [dict(session)]}
    clock = [1000.0]
    monkeypatch.setattr(m, "api", api)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    monkeypatch.setattr(m, "time", _ScriptedTime(m.time, clock, m.time.sleep))
    done, failed = {}, set()
    assert _posts_per_cycle(m, repo, posts, clock, 1, done, failed) == [1]   # handed back
    session.update(connection_status="connected", worker_status="running")
    assert _posts_per_cycle(m, repo, posts, clock, 1, done, failed) == [0]   # a new turn
    assert json.loads(m.BUSY.read_text()) == {"cse_01B": "busy"}
    session.update(connection_status="disconnected", worker_status="idle")  # cut off
    assert _posts_per_cycle(m, repo, posts, clock, 4, done, failed) == [0, 1, 0, 0]
    assert clock[0] - 1000.0 < m.REWAKE_AFTER        # all inside the first hold
    assert json.loads(m.BUSY.read_text()) == {"cse_01B": "requeued"}


def test_a_transient_hand_back_failure_gets_one_post_per_check(tmp_path, monkeypatch):
    """No answer from the server: recover_processless retries at the next check
    (its contract); recover_interrupted must not add a second POST to a cycle."""
    import json
    m, repo, posts, clock = _failing_hand_back(
        tmp_path, monkeypatch, lambda p: TimeoutError("timed out"))
    assert _posts_per_cycle(m, repo, posts, clock, 4, {}, set()) == [1, 1, 1, 1]
    assert json.loads(m.BUSY.read_text()) != {"cse_01B": "requeued"}


def test_a_failed_hand_back_is_not_recorded_as_requeued(tmp_path, monkeypatch):
    """recover_processless marked the session sent before its POST, so a failed
    POST still suppressed recover_interrupted and busy.json said `requeued`: a
    state that is never handed back again."""
    import json
    import urllib.error
    m, repo, posts, clock = _failing_hand_back(
        tmp_path, monkeypatch, lambda p: urllib.error.HTTPError(p, 500, "boom", {}, None))
    m.BUSY.write_text(json.dumps({"cse_01B": "busy"}))
    up = {str(repo)}
    handed = m.recover_processless([str(repo)], {}, up)
    m.recover_interrupted([str(repo)], up, handed)
    assert posts == ["cse_01B"]
    assert json.loads(m.BUSY.read_text()) == {"cse_01B": "lost"}


def test_a_dns_outage_leaves_hosts_running_and_hands_back_once_it_ends(tmp_path, monkeypatch):
    """GH-461: the Mac's DNS was down for 5h12m on 2026-10-22 and every session
    check on both recovery paths failed with `nodename nor servname provided`. A
    failed check is not a reason to touch a host: the running bridge is the thing
    that reconnects the poll, and stopping it would cut the very session that was
    only waiting for DNS. The hand-back happens once the lookups answer again."""
    import json
    import socket
    import urllib.error
    m = load()
    monkeypatch.setattr(m, "BUSY", tmp_path / "busy.json")
    repo = tmp_path / "repo"
    (repo / ".claude").mkdir(parents=True)
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    offline, posts = [True], []

    def api(method, path, token, body=None):
        if offline[0]:
            raise urllib.error.URLError(
                socket.gaierror(8, "nodename nor servname provided, or not known"))
        if method == "POST":
            posts.append(body["session_id"])
            return {}
        return {"data": [{"id": "cse_01B", "environment_id": "env_01R",
                          "connection_status": "disconnected"}]}
    clock = [1000.0]
    monkeypatch.setattr(m, "api", api)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    monkeypatch.setattr(m, "time", _ScriptedTime(m.time, clock, m.time.sleep))
    h = m.Host(str(repo), "profile")
    proc, starts, stopped = FakeProc(), [], []
    h.proc, h.started = proc, 0.0                      # running, up long enough to be asked
    monkeypatch.setattr(h, "start", lambda: starts.append(1))
    monkeypatch.setattr(h, "stop", lambda: stopped.append(1))
    hosts = {str(repo): h}
    state = m.Clock()
    state.last_recover = -m.RECOVER_EVERY             # every cycle's recovery is due
    state.last_idle_check = clock[0]
    for _ in range(3):                                 # three checks with no DNS answer
        m.cycle(hosts, [str(repo)], clock[0], state)
        clock[0] += m.RECOVER_EVERY
    assert (posts, starts, stopped) == ([], [], [])    # the host was never touched
    assert h.proc is proc
    offline[0] = False                                 # DNS answers again
    m.cycle(hosts, [str(repo)], clock[0], state)
    assert posts == ["cse_01B"]                        # handed back once, to the live host


@pytest.mark.parametrize("code", [400, 404])
def test_a_session_the_server_will_not_resume_is_not_asked_again(tmp_path, monkeypatch, code):
    """400/404: not resumable; neither function asks again, however long it waits."""
    import urllib.error
    m, repo, posts, clock = _failing_hand_back(
        tmp_path, monkeypatch, lambda p: urllib.error.HTTPError(p, code, "no", {}, None))
    done, failed = {}, set()
    assert _posts_per_cycle(m, repo, posts, clock, 3, done, failed) == [1, 0, 0]
    clock[0] += 10 * m.REWAKE_AFTER
    assert _posts_per_cycle(m, repo, posts, clock, 2, done, failed) == [0, 0]


@needs_loopback  # the half-written reply comes off a real listener: #611
def test_a_truncated_api_reply_does_not_stop_the_supervisor(tmp_path, monkeypatch):
    """A reply cut off mid-body raised http.client.IncompleteRead (not an OSError)
    out of api() and exited main(); launchd then restarted every host (2026-10-14)."""
    import json
    import socket
    import threading
    m = load()
    monkeypatch.setattr(m, "BUSY", tmp_path / "busy.json")
    repo = tmp_path / "repo"
    (repo / ".claude").mkdir(parents=True)
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    srv = socket.socket()
    srv.bind(("127.0.0.1", 0))
    srv.listen(8)

    seen = []        # every request the listener was asked for, as `posts` records hand-backs

    def serve():
        while True:
            try:
                c, _ = srv.accept()
            except OSError:
                return
            seen.append(c.recv(65536))       # before the reply: a call that returned saw this
            c.sendall(b"HTTP/1.1 200 OK\r\nContent-Length: 500\r\n\r\n" + b'{"data": []}')
            c.close()
    threading.Thread(target=serve, daemon=True).start()
    monkeypatch.setattr(m, "API", f"http://127.0.0.1:{srv.getsockname()[1]}")
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    try:
        m.recover_processless([str(repo)], {}, {str(repo)})
        m.recover_interrupted([str(repo)], {str(repo)})
        m.purge_archived([str(repo)], 10**10, 86400)
    finally:
        srv.close()
    assert len(seen) >= 3, (
        f"only {len(seen)} request(s) reached the listener: each of the three calls must "
        "read the truncated reply through api() for the 2026-10-14 exit to be guarded at all")


class ListAnswer:
    """A Code Sessions answer as the fake opener returns it: status, headers and
    body. The requests recorded beside it prove a refused answer was still one
    request, never a retry loop."""

    def __init__(self, status, body=b"", content_type=None):
        self.status = status
        self.headers = {} if content_type is None else {"Content-Type": content_type}
        self.body = body

    def __enter__(self):
        return self

    def __exit__(self, *a):
        pass

    def read(self):
        return self.body


def list_request(status="active", cursor=None):
    return (f"/v1/code/sessions?limit=100&statuses={status}"
            + (f"&cursor={cursor}" if cursor else ""))


def serve_lists(m, monkeypatch, answer):
    """`DIRECT.open` answers from `answer(request)`: a ListAnswer is returned, an
    exception is raised (standing in for urllib's HTTPError)."""
    requests = []

    def open_(req, timeout):
        requests.append(req)
        got = answer(req)
        if isinstance(got, Exception):
            raise got
        return got
    monkeypatch.setattr(m.DIRECT, "open", open_)
    return requests


def http_error(status, body=b"", content_type=None, fp=None):
    headers = {} if content_type is None else {"Content-Type": content_type}
    return urllib.error.HTTPError("https://api.anthropic.com/v1/code/sessions", status,
                                  "upstream said no", headers,
                                  fp if fp is not None else io.BytesIO(body))


def secret_spellings(token, cursor):
    """Every spelling a responder may reflect: the bearer as sent, and the
    cursor both as typed in the query and as a query parser decodes it."""
    out = [token] if token else []
    if cursor:
        out.append(cursor)
        for decoded in (urllib.parse.unquote(cursor), urllib.parse.unquote_plus(cursor)):
            if decoded and decoded not in out:
                out.append(decoded)
    return out


@pytest.mark.parametrize("status, body, content_type, via_error, token, cursor", [
    pytest.param(200, b"<!DOCTYPE html><title>Bad gateway</title>", "text/html; charset=UTF-8",
                 False, "tok", None, id="200-html"),
    pytest.param(503, b"<html><body>Service Unavailable</body></html>", "text/html; charset=UTF-8",
                 True, "tok", None, id="urllib-http-error-503-html"),
    pytest.param(200, b"<html>untyped</html>", None, False, "tok", None, id="missing-content-type"),
    pytest.param(200, b"", "application/json", False, "tok", None, id="blank-body"),
    pytest.param(200, b"\xff\xfe\r\n<html>" + b"A" * 300, "text/html", False, "tok", None,
                 id="long-control-non-utf8"),
    pytest.param(200, b"<html>" + b"B" * 300, "text/html\r\nX-Forged: yes", False, "tok", None,
                 id="escaped-media-type"),
    pytest.param(200, b"denied tok-secret-canary here", "text/html", False,
                 "tok-secret-canary", None, id="reflected-bearer"),
    pytest.param(200, b"denied cur-secret-canary here", "text/html", False,
                 "tok", "cur-secret-canary", id="reflected-cursor"),
    pytest.param(200, b"x" * 60 + b"tok-secret-canary" + b"-tail", "application/json", False,
                 "tok-secret-canary", None, id="bearer-crossing-the-cutoff"),
    pytest.param(200, b"y" * 58 + b"cur-secret-canary" + b"-tail", "application/json", False,
                 "tok", "cur-secret-canary", id="cursor-crossing-the-cutoff"),
    pytest.param(200, b"reflected cursor+canary here", "text/html", False,
                 "tok", "cursor%2Bcanary", id="percent-decoded-cursor"),
    pytest.param(200, b"reflected cursor canary here", "text/html", False,
                 "tok", "cursor+canary", id="plus-decoded-cursor"),
    pytest.param(200, b"NaN", "application/json", False, "tok", None, id="decoder-nan"),
    pytest.param(200, b"Infinity", "application/json", False, "tok", None, id="decoder-infinity"),
    pytest.param(200, b"null", "application/json", False, "tok", None, id="json-null"),
    pytest.param(200, b"[]", "application/json", False, "tok", None, id="json-array"),
    # GH-1132: a JSON object that decodes but cannot be read as rows is the
    # same malformed case -- the incident responder's mistyped pages.
    pytest.param(200, b'{"data": "upstream unavailable", "next_cursor": null}',
                 "application/json", False, "tok", None, id="data-a-string"),
    pytest.param(200, b'{"data": 42}', "application/json", False, "tok", None,
                 id="data-an-int"),
    pytest.param(200, b'{"data": ["cse_01A"]}', "application/json", False, "tok", None,
                 id="data-rows-not-objects"),
])
def test_malformed_session_list_diagnostic(tmp_path, monkeypatch, capsys,
                                           status, body, content_type, via_error, token, cursor):
    """The 2026-11-30 outage logged only `Expecting value: line 1 column 1`, 29
    times: no status, media type or body, so an upstream error page could not be
    told from a local decoding bug. One line must now name the responder --
    and only from a bounded, escaped sample with this request's bearer and
    cursor redacted before either field is cut."""
    m = load()
    answer = (http_error(status, body, content_type) if via_error
              else ListAnswer(status, body, content_type))
    requests = serve_lists(m, monkeypatch, lambda req: answer)
    with pytest.raises(m.MalformedSessionList) as raised:
        m.api("GET", list_request("active", cursor), token)
    assert isinstance(raised.value, ValueError)     # LOGIN_ERRORS catches it
    assert raised.value.status == status
    assert str(raised.value) == "malformed session list answer"   # the body is not interpolated
    assert len(requests) == 1

    out = capsys.readouterr().out
    lines = [line for line in out.splitlines() if "malformed session list answer" in line]
    assert len(lines) == 1, out
    line = lines[0]
    assert "GET /v1/code/sessions statuses=active:" in line
    assert f"HTTP {status}" in line
    assert "limit=100" not in line and "cursor=" not in line     # never the raw URL
    spellings = secret_spellings(token, cursor)
    for secret in spellings:
        assert secret not in out
    assert "charset" not in line                                 # media parameters dropped
    if content_type is None:
        assert "content-type <missing>" in line
    elif "X-Forged" in content_type:
        # escaped: the header's CRLF is two characters in the log, not a forged line
        assert "content-type text/html\\r\\nX-Forged: yes" in line
        assert "\r" not in line
    else:
        assert f"content-type {content_type.split(';', 1)[0].strip()}" in line
    sample = body
    for secret in sorted(set(spellings), key=len, reverse=True):
        sample = sample.replace(secret.encode(), b"[redacted]")
    assert f"body {sample[:m.LIST_SAMPLE]!r}" in line
    if b"[redacted]" in sample[:m.LIST_SAMPLE]:
        assert "[redacted]" in line


def test_session_list_keeps_http_error_and_empty_mutation_semantics(tmp_path, monkeypatch, capsys):
    """Diagnostics must not change what an answer means: a JSON list under a
    misleading media type is still a list, a JSON HTTP error is still an
    HTTPError (the login and mutation routes read its code), a malformed 401
    still asks for a login once, and an empty mutation answer is still `{}`."""
    row = {"id": "cse_01R", "environment_id": "env_01R"}

    m = load()      # a JSON body wins over the advertised type
    serve_lists(m, monkeypatch, lambda req: ListAnswer(
        200, json.dumps({"data": [row]}).encode(), "text/plain"))
    assert m.sessions("tok", "active") == [row]
    assert "malformed" not in capsys.readouterr().out

    # A page with no rows is legal in each spelling: the shape rule refuses
    # only rows that cannot be read, never an empty page (GH-1132).
    for empty in (b"{}", b'{"data": null}', b'{"data": []}'):
        m = load()      # a legitimate empty page is JSON, unlike the blank answer above
        serve_lists(m, monkeypatch,
                    lambda req, body=empty: ListAnswer(200, body, "application/json"))
        assert m.sessions("tok", "active") == []
        assert "malformed" not in capsys.readouterr().out

    # Reject non-JSON numeric constants, non-object pages and pages whose
    # `data` is present but not a list of objects (GH-1132: those raised a
    # TypeError/AttributeError no caller's catch names, and the poll took the
    # supervisor down with the hosted sessions) before session handling, so a
    # malformed response fails only the current poll.
    for bad in (b"NaN", b"Infinity", b"null", b"[]",
                b'{"data": "upstream unavailable", "next_cursor": null}',
                b'{"data": 42}', b'{"data": ["cse_01A"]}'):
        m = load()
        serve_lists(m, monkeypatch,
                    lambda req, body=bad: ListAnswer(200, body, "application/json"))
        with pytest.raises(m.MalformedSessionList):
            m.sessions("tok", "active")
        assert "malformed session list answer" in capsys.readouterr().out
    for bad in (b"NaN", b'{"data": "upstream unavailable", "next_cursor": null}',
                b'{"data": 42}', b'{"data": ["cse_01A"]}'):
        m = load()
        monkeypatch.setattr(m, "host_envs", lambda folders: {"env_01R": "repo"})
        monkeypatch.setattr(m, "account_token", lambda: "tok")
        serve_lists(m, monkeypatch,
                    lambda req, body=bad: ListAnswer(200, body, "application/json"))
        assert m.host_sessions(["repo"], "active") == ("", [])   # the poll survives it
        out = capsys.readouterr().out
        assert out.count("malformed session list answer") == 1   # one answer, one line
        assert "session check failed" not in out                 # the diagnostic is the answer

    m = load()      # a JSON HTTP error keeps its HTTPError
    serve_lists(m, monkeypatch, lambda req: http_error(
        500, b'{"error": {"type": "api_error"}}', "text/plain"))
    with pytest.raises(urllib.error.HTTPError) as failure:
        m.sessions("tok", "active")
    assert failure.value.code == 500
    assert "malformed" not in capsys.readouterr().out

    m = load()      # an unreadable error body keeps the HTTPError, never masks it
    class Broken(io.BytesIO):
        def read(self, *a):
            raise m.http.client.IncompleteRead(b"partial")
    serve_lists(m, monkeypatch, lambda req: http_error(503, content_type="text/html", fp=Broken()))
    with pytest.raises(urllib.error.HTTPError) as failure:
        m.sessions("tok", "active")
    assert failure.value.code == 503
    assert "malformed" not in capsys.readouterr().out

    m = load()      # a malformed 401 keeps the once-per-episode signed-out hint
    monkeypatch.setattr(m, "host_envs", lambda folders: {"env_01R": "repo"})
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    monkeypatch.setattr(m, "account_login", lambda: {})          # no refreshToken
    monkeypatch.setattr(m, "account_name", lambda: "acct")
    serve_lists(m, monkeypatch, lambda req: http_error(401, b"<html>denied</html>", "text/html"))
    for _ in range(2):
        assert m.host_sessions(["repo"], "active") == ("", [])
    out = capsys.readouterr().out
    assert out.count("active session check failed: HTTP 401; fix: ccmorph login acct") == 1
    assert out.count("malformed session list answer") >= 1     # one answer, one diagnostic
    assert m.signed_out_session_reported is True

    m = load()      # a JSON 401 keeps the HTTPError's own reason, and the hint is once only
    monkeypatch.setattr(m, "host_envs", lambda folders: {"env_01R": "repo"})
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    monkeypatch.setattr(m, "account_login", lambda: {})
    monkeypatch.setattr(m, "account_name", lambda: "acct")
    serve_lists(m, monkeypatch, lambda req: http_error(
        401, b'{"error": {"type": "authentication_error"}}', "text/plain"))
    for _ in range(2):
        assert m.host_sessions(["repo"], "active") == ("", [])
    out = capsys.readouterr().out
    assert out.count(
        "active session check failed: HTTP Error 401: upstream said no; "
        "fix: ccmorph login acct") == 1
    assert "malformed session list" not in out

    m = load()      # successful empty mutations are unchanged
    serve_lists(m, monkeypatch, lambda req: ListAnswer(200, b""))
    assert m.api("DELETE", "/v1/code/sessions/cse_01A", "tok") == {}
    assert m.api("POST", "/v1/environments/env_01R/bridge/reconnect", "tok",
                 {"session_id": "cse_01R"}) == {}
    assert "malformed" not in capsys.readouterr().out


def test_malformed_session_list_keeps_state_and_recovers(tmp_path, monkeypatch, capsys):
    """A non-JSON active list is this poll's failure, not an empty account: BUSY,
    the park/retry/failure state and every host stay exactly as they were and
    nothing is stopped or handed back. The next due recovery check uses its
    first complete list normally, with one hand-back and its usual state."""
    m = load()
    monkeypatch.setattr(m, "BUSY", tmp_path / "busy.json")
    repo = tmp_path / "repo"
    (repo / ".claude").mkdir(parents=True)
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    m.BUSY.write_text(json.dumps({"cse_01B": "busy"}))

    malformed, requests = [True], []

    def open_(req, timeout):
        requests.append(req)
        if req.get_method() == "POST":
            return ListAnswer(200, b"")
        if malformed[0]:
            return ListAnswer(200, b"<html>edge page, not JSON</html>", "text/html")
        return ListAnswer(200, json.dumps({"data": [{
            "id": "cse_01B", "environment_id": "env_01R",
            "connection_status": "disconnected"}]}).encode(), "application/json")
    monkeypatch.setattr(m.DIRECT, "open", open_)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    monkeypatch.setattr(m, "keep_login_fresh", lambda clock, now: None)
    monkeypatch.setattr(m, "restart_logged_out", lambda hosts, now: None)
    clock = [1000.0]
    monkeypatch.setattr(m, "time", _ScriptedTime(m.time, clock, m.time.sleep))
    h = m.Host(str(repo), "profile")
    proc, starts, stops = FakeProc(), [], []
    h.proc, h.started = proc, 0.0
    monkeypatch.setattr(h, "start", lambda: starts.append(1))
    monkeypatch.setattr(h, "stop", lambda: stops.append(1))
    hosts = {str(repo): h}
    state = m.Clock()
    state.last_recover, state.last_idle_check = -m.RECOVER_EVERY, clock[0]
    state.parked = {"cse_01P": (0, 0.0, 0)}
    state.recovered = {("cse_01Q", 0): 0.0}
    state.hand_back_failed = {("cse_01F", 0)}
    state.hand_back_tries = {("cse_01T", 0): 2}
    frozen = (dict(state.recovered), set(state.hand_back_failed),
              dict(state.parked), dict(state.hand_back_tries))

    for _ in range(3):                      # three recovery checks, two active readers each
        m.cycle(hosts, [str(repo)], clock[0], state)
        clock[0] += m.RECOVER_EVERY

    assert len(requests) == 6
    assert all(r.get_method() == "GET" for r in requests)
    assert (starts, stops) == ([], [])
    assert h.proc is proc
    assert m.BUSY.read_text() == json.dumps({"cse_01B": "busy"})
    assert (state.recovered, state.hand_back_failed,
            state.parked, state.hand_back_tries) == frozen
    assert capsys.readouterr().out.count("malformed session list answer") >= 1

    malformed[0] = False                    # the API answers JSON again
    m.cycle(hosts, [str(repo)], clock[0], state)
    posts = [r for r in requests if r.get_method() == "POST"]
    assert len(posts) == 1
    assert json.loads(posts[0].data) == {"session_id": "cse_01B"}
    assert state.recovered[("cse_01B", 0)] == clock[0]
    assert state.hand_back_tries[("cse_01B", 0)] == 1
    assert json.loads(m.BUSY.read_text()) == {"cse_01B": "requeued"}


def test_malformed_later_session_page_is_not_actionable(tmp_path, monkeypatch, capsys):
    """Pagination is all-or-nothing: page one holds a parkable idle session, a
    removable archived worktree, a purge-eligible bridge record and a pinned
    host row, but malformed page two means none of them is acted on. The first
    complete answer afterwards handles the same records normally, so the
    failure was never latched."""
    m = load()
    repo = tmp_path / "repo"
    (repo / ".claude").mkdir(parents=True)
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    (repo / ".claude" / "worktrees" / "bridge-cse_01A").mkdir(parents=True)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    old = "2020-01-01T00:00:00Z"
    now, limit, purge = m.stamp(old) + 400 * 86400, 86400, 7 * 86400
    active = [{"id": "cse_01P", "environment_id": "env_01R", "connection_status": "connected",
               "worker_status": "idle", "last_event_at": old, "user_message_count": 1}]
    archived = [
        {"id": "cse_01A", "environment_id": "env_01R", "updated_at": old},
        {"id": "cse_01G", "environment_id": "env_01G", "environment_kind": "bridge",
         "updated_at": old},
        {"id": "cse_01H", "environment_id": "env_01H", "environment_kind": "bridge",
         "updated_at": old},
    ]
    malformed, deletes, git_runs = [True], [], []

    def answer(req):
        path = req.full_url[len(m.API):]
        if req.get_method() != "GET":
            deletes.append(path)
            return ListAnswer(200, b"")
        if malformed[0] and "cursor=p2" in path:
            return ListAnswer(200, b"<html>second page is not JSON</html>", "text/html")
        rows = archived if "statuses=archived" in path else active
        if malformed[0]:
            return ListAnswer(200, json.dumps({"data": rows, "next_cursor": "p2"}).encode(),
                              "application/json")
        return ListAnswer(200, json.dumps({"data": [
            row for row in rows if row["id"] == "cse_01G"]}).encode(), "application/json")
    serve_lists(m, monkeypatch, answer)
    killed = []

    class NoKill:
        def __getattr__(self, name):
            return getattr(os, name)

        def kill(self, pid, sig):
            killed.append((pid, sig))
    monkeypatch.setattr(m, "os", NoKill())
    monkeypatch.setattr(m, "session_pid", lambda sid: os.getpid())
    monkeypatch.setattr(m, "gone_within", lambda pid, seconds: False)
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(
        m.subprocess, run=lambda cmd, *a, **kw: git_runs.append(cmd) or SimpleNamespace(
            returncode=1, stdout="", stderr="")))

    parked = {}
    m.park_idle([str(repo)], now, parked, 3600)
    m.clean_archived([str(repo)], now, limit, purge, pinned=("session_01H",))
    settled = m.delete_host(m.Host(str(tmp_path / "bridge"), "", ("--session-id", "session_01H")))

    assert killed == [] and git_runs == [] and deletes == []
    assert parked == {}
    assert settled is False                 # the pin waits for a complete list

    malformed[0] = False                    # a complete answer is not held back
    m.purge_archived([str(repo)], now, purge)
    assert deletes == ["/v1/code/sessions/cse_01G"]
    assert "archived > 7 days; session deleted" in capsys.readouterr().out


class FakeMonotonic:
    """The loaded module's own `time`, with monotonic under the test's control.
    Only that module's binding is replaced: the shared stdlib clock stays real
    for any leaked thread (#982, GH-1002)."""

    def __init__(self):
        self.mono, self.wall = 0.0, 1_700_000_000.0

    def monotonic(self):
        return self.mono

    def time(self):
        return self.wall

    def __getattr__(self, name):
        return getattr(time, name)


def test_malformed_session_list_diagnostics_share_a_cooldown(tmp_path, monkeypatch, capsys):
    """The 2026-11-30 run wrote 29 identical lines in 4.5 minutes. One
    diagnostic per status stream per 60 monotonic seconds is enough to name the
    responder: the changing page, the cursor and wall time cannot bring the
    per-poll flood back, no read is skipped, and a healthy answer inside the
    window is processed without resetting the cooldown."""
    m = load()
    repo = tmp_path / "repo"
    (repo / ".claude").mkdir(parents=True)
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    clock = FakeMonotonic()
    monkeypatch.setattr(m, "time", clock)
    requests, flip, healthy = [], [0], [False]
    row = {"id": "cse_01R", "environment_id": "env_01R"}

    def answer(req):
        requests.append(req)
        path = req.full_url[len(m.API):]
        if req.get_method() != "GET":
            return ListAnswer(200, b"")
        flip[0] += 1
        if "statuses=archived" in path:
            if "cursor=" not in path:
                return ListAnswer(200, json.dumps({
                    "data": [{"id": "cse_01A", "environment_id": "env_01R",
                              "updated_at": "2026-01-01T00:00:00Z"}],
                    "next_cursor": f"arch-{flip[0]}"}).encode(), "application/json")
            return ListAnswer(200, f"<html>archived page {flip[0]}</html>".encode(), "text/html")
        if "cursor=" not in path and healthy[0]:
            return ListAnswer(200, json.dumps({"data": [row]}).encode(), "application/json")
        if "cursor=" not in path:
            return ListAnswer(200, json.dumps({
                "data": [row], "next_cursor": f"cur-{flip[0]}"}).encode(), "application/json")
        return ListAnswer(200, f"<html>active page {flip[0]}</html>".encode(), "text/html")
    serve_lists(m, monkeypatch, answer)

    times = [0.0, 0.0, 30.0, 30.0, 45.0, 45.0, 59.0, 60.0,
             80.0, 80.0, 100.0, 100.0, 120.0, 120.0, 140.0, 140.0,
             160.0, 160.0, 180.0, 180.0, 200.0, 200.0, 220.0, 220.0,
             240.0, 240.0, 260.0, 260.0, 265.0]
    assert len(times) == 29 and times[-1] - times[0] == 265
    outputs = []
    for i, when in enumerate(times):
        clock.mono = when
        clock.wall += 3600.0                     # a wall jump must not gate the cooldown
        if i == 8:                               # t=80: a complete answer inside the window
            healthy[0] = True
            assert m.host_sessions([str(repo)], "active") == ("tok", [(str(repo), row)])
            healthy[0] = False
        else:
            assert m.host_sessions([str(repo)], "active") == ("", [])
        outputs.append(capsys.readouterr().out)

    active = "".join(outputs)
    assert active.count("GET /v1/code/sessions statuses=active: malformed") == 5
    assert "malformed session list answer" in outputs[0]        # first line is immediate
    assert "malformed session list answer" not in outputs[1]    # same timestamp: shared line
    assert "malformed session list answer" not in outputs[6]    # 59 s: suppressed
    assert "malformed session list answer" in outputs[7]        # 60 s: emitted
    assert len(requests) == 57          # 28 malformed reads x 2 pages + one healthy read
    cursors = {r.full_url for r in requests if "statuses=active" in r.full_url and "cursor=" in r.full_url}
    assert len(cursors) > 1             # the page, cursor and wall time all changed

    before = len(requests)
    m.clean_archived([str(repo)], m.stamp("2026-01-01T00:00:00Z") + 100 * 86400, 86400, 7 * 86400)
    out = capsys.readouterr().out
    assert out.count("GET /v1/code/sessions statuses=archived: malformed") == 1
    assert "statuses=active: malformed" not in out              # its own cooldown, still held
    assert len(requests) - before == 4                          # lookup + purge, each two pages


page_limit = 100    # the reader's page bound, kept test-local so this file also runs on a reader without it


@pytest.mark.parametrize("cursor, requests_made", [
    pytest.param("same-cursor-forever", 2, id="ordinary"),
    pytest.param("&same-cursor-forever", 2, id="leading-ampersand"),
    pytest.param("\ud800", 1, id="lone-surrogate"),
])
def test_a_repeating_next_cursor_is_malformed_not_a_forever_poll(tmp_path, monkeypatch, capsys,
                                                                 cursor, requests_made):
    """#1136 probe: a responder answering every page 200 with the same
    non-empty next_cursor paged the poll forever -- each request succeeded,
    each page was well-formed, nothing bounded the requests or the rows held
    for them, and launchd cannot restart a hang. The cursor is opaque: one
    beginning with `&` is data, not another query field, and it reaches the
    responder percent-encoded; one carrying a lone surrogate cannot be
    encoded at all, so it never forms a URL. A cursor the pass has already
    used, or cannot carry, is the malformed case #1129 established: one
    diagnostic, nothing acted on."""
    m = load()
    row = {"id": "cse_01A", "environment_id": "env_01R"}
    page = json.dumps({"data": [row], "next_cursor": cursor}).encode()
    n = [0]

    def answer(req):
        # The non-JSON page stops a reader that loops instead of raising at
        # the bound, so the test fails on its own count assertion.
        n[0] += 1
        if n[0] > page_limit:
            return ListAnswer(200, b"not JSON after the fixture page limit", "application/json")
        return ListAnswer(200, page, "application/json")
    requests = serve_lists(m, monkeypatch, answer)

    with pytest.raises(m.MalformedSessionList) as raised:
        m.sessions("tok", "active")
    assert raised.value.status == 200                # the looping page was an HTTP success
    assert len(requests) == requests_made            # the repeat, or an uncarryable cursor, ends it
    if requests_made > 1:                            # a cursor that can be carried reached a URL
        continuation = urllib.parse.parse_qs(urllib.parse.urlsplit(requests[1].full_url).query)
        assert continuation["cursor"] == [cursor]    # one value: the raw cursor, percent-encoded

    monkeypatch.setattr(m, "host_envs", lambda folders: {"env_01R": "repo"})
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    assert m.host_sessions(["repo"], "active") == ("", [])   # fails this poll only: no token, no rows
    out = capsys.readouterr().out
    assert out.count("malformed session list answer") == 1   # the whole episode is one line
    assert "session check failed" not in out                 # the diagnostic is the answer's own


@pytest.mark.parametrize("prefix", ["", "&"], ids=["ordinary", "leading-ampersand"])
def test_a_fresh_cursor_on_every_page_ends_the_pass_at_the_page_bound(tmp_path, monkeypatch, capsys,
                                                                      prefix):
    """Freshness alone cannot bound a responder that answers every page with a
    new cursor: the named whole-pass bound (LIST_PAGE_LIMIT, checked every
    round) ends that flood through the same malformed path. The continuation
    URL carries the cursor percent-encoded, never raw, so a leading `&` stays
    one cursor value and the reader sees the next page as a continuation."""
    m = load()
    row = {"id": "cse_01A", "environment_id": "env_01R"}
    n, raw = [0], []

    def answer(req):
        # The non-JSON page stops a reader that loops instead of raising at
        # the bound, so the test fails on its own count assertion.
        n[0] += 1
        if n[0] > page_limit:
            return ListAnswer(200, b"not JSON after the fixture page limit", "application/json")
        fresh = f"{prefix}cursor-{n[0]}"
        raw.append(fresh)
        body = json.dumps({"data": [row], "next_cursor": fresh}).encode()
        return ListAnswer(200, body, "application/json")
    requests = serve_lists(m, monkeypatch, answer)

    with pytest.raises(m.MalformedSessionList):
        m.sessions("tok", "active")
    assert len(requests) == page_limit               # the named bound ends the pass
    for preceding, request in zip(raw, requests[1:]):
        query = urllib.parse.parse_qs(urllib.parse.urlsplit(request.full_url).query)
        assert query["cursor"] == [preceding]        # one value: the preceding raw cursor

    monkeypatch.setattr(m, "host_envs", lambda folders: {"env_01R": "repo"})
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    n[0], raw[:] = 0, []
    assert m.host_sessions(["repo"], "active") == ("", [])   # the flood fails only this poll
    assert capsys.readouterr().out.count("malformed session list answer") == 1


@pytest.mark.parametrize("cursor, stops", [
    pytest.param(42, False, id="an-int"),
    pytest.param(True, False, id="a-boolean"),
    pytest.param({"next": "c"}, False, id="an-object"),
    pytest.param(["c"], False, id="an-array"),
    pytest.param("", False, id="an-empty-string"),
    pytest.param(None, True, id="null-stops-the-pass"),
])
def test_sessions_formats_only_a_string_next_cursor(tmp_path, monkeypatch, capsys, cursor, stops):
    """Only a fresh non-empty string may continue the pass: every other shape
    is one malformed answer and no second request, except null, the stop the
    real API sends on its last page."""
    m = load()
    row = {"id": "cse_01A", "environment_id": "env_01R"}
    body = json.dumps({"data": [row], "next_cursor": cursor}).encode()
    n = [0]

    def answer(req):
        # The non-JSON page stops a reader that loops instead of raising at
        # the bound, so the test fails on its own count assertion.
        n[0] += 1
        if n[0] > page_limit:
            return ListAnswer(200, b"not JSON after the fixture page limit", "application/json")
        return ListAnswer(200, body, "application/json")
    requests = serve_lists(m, monkeypatch, answer)
    if stops:
        assert m.sessions("tok", "active") == [row]
        assert "malformed" not in capsys.readouterr().out
    else:
        with pytest.raises(m.MalformedSessionList):
            m.sessions("tok", "active")
        assert capsys.readouterr().out.count("malformed session list answer") == 1
    assert len(requests) == 1                        # a bad cursor never forms a URL


def test_a_non_string_next_cursor_on_an_empty_page(tmp_path, monkeypatch, capsys):
    """A non-string cursor is the malformed case whether the page carries rows
    or is empty: cursor validation comes before the empty-page stop, so a
    responder cannot end a pass on `data: []` while handing back a value no
    URL can carry. host_sessions discards the token and the rows already
    read, exactly as it does for any malformed page."""
    m = load()
    row = {"id": "cse_01A", "environment_id": "env_01R"}

    def answer(req):
        query = urllib.parse.parse_qs(urllib.parse.urlsplit(req.full_url).query)
        body = (json.dumps({"data": [], "next_cursor": 42}).encode() if "cursor" in query
                else json.dumps({"data": [row], "next_cursor": "next"}).encode())
        return ListAnswer(200, body, "application/json")
    requests = serve_lists(m, monkeypatch, answer)

    with pytest.raises(m.MalformedSessionList):
        m.sessions("tok", "active")
    assert len(requests) == 2                        # page two is the malformed answer

    monkeypatch.setattr(m, "host_envs", lambda folders: {"env_01R": "repo"})
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    assert m.host_sessions(["repo"], "active") == ("", [])   # not the token and page-one rows
    assert capsys.readouterr().out.count("malformed session list answer") == 1


def test_purge_days_is_a_setting_not_a_folder():
    m = load()
    text = "route=gw\nidle_days=1\npurge_days=7\n~/proj\n"
    assert all("purge_days" not in folder for folder in m.parse(text))
    assert m.purge_days(text) == 7.0


PEP585_GENERICS = ("list", "dict", "set", "frozenset", "tuple", "type")


def is_python_helper(name, text):
    """A python shebang, a uv inline script (its shebang need not name python),
    or any module under addons/, which ships on the add-on's 3.8 floor without a
    shebang of its own."""
    if name.startswith("addons/") and name.endswith(".py"):
        return True
    shebang = text.splitlines()[0] if text.startswith("#!") else ""
    return "python" in shebang or ("uv run --script" in shebang and "# /// script" in text)


def annotation_nodes(tree):
    """Every annotation expression in the tree: parameters, returns, declared names."""
    import ast
    for node in ast.walk(tree):
        if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)):
            a = node.args
            for arg in [a.vararg, a.kwarg, *a.posonlyargs, *a.args, *a.kwonlyargs]:
                if arg is not None and arg.annotation is not None:
                    yield arg.annotation
            if node.returns is not None:
                yield node.returns
        elif isinstance(node, ast.AnnAssign) and node.annotation is not None:
            yield node.annotation


def test_every_shipped_python_helper_uses_nothing_newer_than_the_python_38_floor():
    """The add-on declares 3.8 (CI python-floor); str.removeprefix/removesuffix, functools.cache
    and dict | dict are 3.9+ and broke imports there (2026-10). Static, so it fails on any
    interpreter. One rule set over every shipped Python file: a python shebang,
    a uv inline script, or any .py under addons/. And on that floor the add-on's
    PEP 585 builtins and PEP 604 | in an annotation need "from __future__ import
    annotations" or the import itself evaluates them (a tuple | None
    raised TypeError on <= 3.9, 2026-11-16)."""
    import ast
    import subprocess
    root = SCRIPT.parent.parent.parent
    names = subprocess.run(["git", "ls-files"], cwd=root, capture_output=True, text=True,
                           check=True, timeout=HANG_TIMEOUT).stdout.split()
    bad = []
    seen = set()
    for name in names:
        path = root / name
        if not path.is_file() or path.is_symlink():
            continue
        text = path.read_text(errors="replace")
        if not is_python_helper(name, text):
            continue
        seen.add(name)
        tree = ast.parse(text)
        for node in ast.walk(tree):
            if isinstance(node, ast.Attribute) and node.attr in ("removesuffix", "removeprefix"):
                bad.append(f"{name} line {node.lineno}: str.{node.attr}")
            if isinstance(node, ast.Attribute) and node.attr == "cache" \
                    and getattr(node.value, "id", "") == "functools":
                bad.append(f"{name} line {node.lineno}: functools.cache")
            if isinstance(node, ast.BinOp) and isinstance(node.op, ast.BitOr) and (
                    getattr(node.left, "attr", "") == "environ"
                    or isinstance(node.right, (ast.Dict, ast.DictComp))):
                bad.append(f"{name} line {node.lineno}: dict | dict")
        if name.startswith("addons/"):
            defers = any(isinstance(n, ast.ImportFrom) and n.module == "__future__"
                         and any(a.name == "annotations" for a in n.names)
                         for n in ast.walk(tree))
            if not defers:
                for ann in annotation_nodes(tree):
                    for node in ast.walk(ann):
                        if isinstance(node, ast.Subscript) and isinstance(node.value, ast.Name) \
                                and node.value.id in PEP585_GENERICS:
                            bad.append(f"{name} line {node.lineno}: PEP 585 {node.value.id}[...] "
                                       f"without the annotations future import")
                        if isinstance(node, ast.BinOp) and isinstance(node.op, ast.BitOr):
                            bad.append(f"{name} line {node.lineno}: PEP 604 | annotation "
                                       f"without the annotations future import")
    assert len(seen) >= 8, seen
    assert not bad, (
        "cause: a shipped Python file uses an API newer than the add-on's Python 3.8 floor, so "
        "the Remote Control launcher or a hosts module raises at import on that floor: "
        + "; ".join(bad) +
        ". fix: use the 3.8-safe spelling — prefix/suffix checks plus slicing for "
        "str.removeprefix/removesuffix, functools.lru_cache(maxsize=None) for functools.cache, "
        "dict unpacking/update for dict | dict — and for a PEP 585/604 annotation put "
        "`from __future__ import annotations` at the top of the file")


def test_no_shipped_python_helper_loads_a_module_with_load_module():
    """Loader.load_module() is deprecated in 3.12 and gone in 3.15: a shipped script
    that loads through it starts raising AttributeError the day python3 bumps, and
    the rc-hosts supervisor would crash-loop every start with no edge maintained
    (GH-812). The floor test above catches APIs newer than 3.8; this is its ceiling
    twin over the same selection walk: newer APIs that are already removed.
    This file itself is not in the walk (no python shebang), so the message below
    cannot match its own rule."""
    import subprocess
    root = SCRIPT.parent.parent.parent
    names = subprocess.run(["git", "ls-files"], cwd=root, capture_output=True, text=True,
                           check=True, timeout=HANG_TIMEOUT).stdout.split()
    bad = []
    for name in names:
        path = root / name
        if not path.is_file() or path.is_symlink():
            continue
        text = path.read_text(errors="replace")
        if not is_python_helper(name, text):
            continue
        for lineno, line in enumerate(text.splitlines(), 1):
            if ".load_module(" in line:
                bad.append(f"{name} line {lineno}: {line.strip()}")
    assert not bad, (
        "load_module() was removed in Python 3.15 (deprecated in 3.12), so this "
        "launcher load breaks the day python3 bumps; use importlib.util."
        "spec_from_loader + module_from_spec + exec_module instead "
        "(see tests/support.py load_script): " + "; ".join(bad))


def _running_host(m, repo, clock):
    """A repo host with a live process, up long enough to be hand-back eligible."""
    h = m.Host(str(repo), "gw")
    h.proc, h.started = FakeProc(), clock[0] - 10 * m.RECOVER_EVERY
    return {str(repo): h}


def test_main_loop_cycle_hands_back_once_per_rewake_after_on_a_503(tmp_path, monkeypatch):
    """main() must pass its hand_back_failed set to recover_processless (#75):
    through the real per-cycle step, a 503 is one POST per REWAKE_AFTER, not one
    from recover_interrupted on the next cycle as well."""
    import urllib.error
    m, repo, posts, clock = _failing_hand_back(
        tmp_path, monkeypatch, lambda p: urllib.error.HTTPError(p, 503, "no", {}, None))
    hosts = _running_host(m, repo, clock)
    state = m.Clock()
    state.last_recover = clock[0] - m.RECOVER_EVERY
    per = []
    for _ in range(4):
        before = len(posts)
        m.cycle(hosts, [str(repo)], clock[0], state)
        per.append(len(posts) - before)
        clock[0] += m.RECOVER_EVERY
    assert per == [1, 0, 0, 0]
    clock[0] += m.REWAKE_AFTER
    m.cycle(hosts, [str(repo)], clock[0], state)
    assert len(posts) == 2


def test_main_loop_cycle_caps_an_oversized_running_log(tmp_path, monkeypatch):
    """main() must run bound_logs() on running repo hosts at each idle check (#128)."""
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    clock = [1000.0]
    hosts = _running_host(m, tmp_path / "repo", clock)
    h = next(iter(hosts.values()))
    h.debugfile.write_bytes(b"x" * (m.LOG_CAP + 1))
    state = m.Clock()
    state.last_idle_check = state.last_recover = clock[0]
    assert m.cycle(hosts, [h.folder], clock[0] + 1, state) is False       # not yet due
    assert h.debugfile.stat().st_size == m.LOG_CAP + 1
    assert m.cycle(hosts, [h.folder], clock[0] + m.IDLE_CHECK, state) is True
    assert h.debugfile.stat().st_size == 0


@pytest.mark.parametrize("where, line, signal", [
    pytest.param("log", "[bridge] No access token for session fetch",
                 "No access token for session fetch", id="host-log-no-access-token"),
    pytest.param("debug", "API error (attempt 1/11): Could not resolve authentication method",
                 "Could not resolve authentication method", id="host-debug-resolve-auth"),
    pytest.param("session", "[Bootstrap] Skipped: no usable OAuth, WIF, or API key",
                 "[Bootstrap] Skipped: no usable OAuth", id="session-bootstrap"),
])
def test_a_lost_login_counts_only_when_this_run_of_the_host_wrote_it(tmp_path, monkeypatch,
                                                                     where, line, signal):
    """GH-239: a host that can no longer log its sessions in is recognised from
    the lines the issue recorded. Only what this run printed counts: the same
    log files survive a restart, and every check re-reading an earlier run's
    failure would restart the host again and again."""
    m, logs, h = _repo_host_with_stub_process(tmp_path, monkeypatch)
    target = {"log": h.logfile, "debug": h.debugfile,
              "session": logs / f"{h.debugfile.stem}-cse_01A.log"}[where]
    target.write_text(line + "\n")
    h.start()
    assert h.lost_login() is None              # an earlier run's line is not this run's
    with target.open("a") as fh:
        fh.write(line + "\n")
    assert signal in h.lost_login()


@pytest.mark.parametrize("where", [
    pytest.param("log", id="host-log"),
    pytest.param("debug", id="host-debug"),
    pytest.param("session", id="session-log"),
])
def test_a_failure_line_is_detected_however_much_output_follows_it(tmp_path, monkeypatch, where):
    """GH-296: lost_login() read only the last TAIL bytes past the mark, so a
    verbose host buried its own failure line under tool output and was never
    restarted. The line counts wherever in this run's output it sits."""
    m, logs, h = _repo_host_with_stub_process(tmp_path, monkeypatch)
    target = {"log": h.logfile, "debug": h.debugfile,
              "session": logs / f"{h.debugfile.stem}-cse_01A.log"}[where]
    target.write_text("an earlier run's output\n")
    h.start()
    with target.open("a") as fh:
        fh.write("No access token for session fetch\n")
        fh.write("x" * (m.TAIL + 1) + "\n")     # the run talked on after it failed
    assert h.lost_login() is not None


def test_a_failure_line_the_writer_had_not_finished_is_still_detected(tmp_path, monkeypatch):
    """GH-296: the forward reader must not step past a line the writer had not
    finished. A check that read only `No access token for ` and the next one,
    after `session fetch` arrived, must together see the whole line -- the tail
    window re-read the region and did, so the scan may advance only past
    complete lines."""
    m, logs, h = _repo_host_with_stub_process(tmp_path, monkeypatch)
    h.start()
    with h.logfile.open("a") as fh:
        fh.write("No access token for ")
    assert h.lost_login() is None              # the line is not whole yet
    with h.logfile.open("a") as fh:
        fh.write("session fetch\n")
        fh.write("x" * 1000 + "\n")            # and the run talked on after it
    assert h.lost_login() is not None


@pytest.mark.parametrize("line", [
    pytest.param("StopFailure:authentication_failed", id="stop-failure"),
    pytest.param('API Error: 401 {"error":{"type":"authentication_error"}}', id="route-401"),
])
def test_a_rejected_route_key_is_not_a_lost_account_login(tmp_path, monkeypatch, line):
    """A 401 from the route and Claude Code's `authentication_failed` say the
    route refused, not that the account login is gone; restarting the host would
    not fix either. Only the login lines the issue recorded count."""
    m, logs, h = _repo_host_with_stub_process(tmp_path, monkeypatch)
    h.start()
    with h.logfile.open("a") as fh:
        fh.write(line + "\n")
    assert h.lost_login() is None


def test_a_debug_log_truncated_after_start_is_read_from_its_start(tmp_path, monkeypatch):
    """bound_logs() truncates a running host's debug log in place, so the byte
    offset remembered at start can sit past the new end. The whole file is then
    this run's, and a login failure written after the truncation counts."""
    m, logs, h = _repo_host_with_stub_process(tmp_path, monkeypatch)
    h.debugfile.write_text("x" * 10_000)
    h.start()
    os.truncate(h.debugfile, 0)
    h.debugfile.write_text("Could not resolve authentication method\n")
    assert h.lost_login() is not None


def test_a_capped_log_regrown_past_its_old_position_is_read_from_its_head_issue_417(
        tmp_path, monkeypatch):
    """GH-417: bound_logs() truncates a running host's debug log in place, then
    fresh output can regrow it past the position the login reader had already
    taken. Size alone proved nothing then -- mark and pos were both below the
    new size -- so the reader seeked past the new head and a login failure
    written at that head was never seen, leaving a logged-out host down. The
    truncation now tells the reader the whole file is this run's."""
    m = load()
    logs = tmp_path / "logs"
    logs.mkdir()
    monkeypatch.setattr(m, "LOGS", logs)
    monkeypatch.setattr(m, "LOG_CAP", 4_000)
    monkeypatch.setattr(m.Host, "ensure_repo", lambda self: None)
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: FakeProc()))
    repo = tmp_path / "repo"
    repo.mkdir()
    h = m.Host(str(repo), "gw")
    h.debugfile.write_text("x" * 100)
    h.start()                                  # the reader's mark sits at 100 bytes
    with h.debugfile.open("a") as fh:
        fh.write("y" * 3_900 + "\n")           # past the cap; the reader takes it
    assert h.lost_login() is None
    h.bound_logs()                             # the cap truncates the live log
    with h.debugfile.open("a") as fh:
        fh.write("No access token for session fetch\n")
        fh.write("z" * 5_000 + "\n")           # regrown past the old position
    why = h.lost_login()
    assert why is not None and "No access token for session fetch" in why


def _lost_login_host(tmp_path, monkeypatch):
    """A registered repo folder with its host up, and the account API faked.

    The host's stop()/start() are replaced on the instance: the real stop()
    signals its process group, and FakeProc reports pid 1, which is this
    machine's launchd. stop() drops the process as the real one does; start()
    is what the loop's next tick does after a restart.
    """
    import json
    m = load()
    monkeypatch.setattr(m, "LOGS", tmp_path / "logs")
    (tmp_path / "logs").mkdir(exist_ok=True)
    monkeypatch.setattr(m, "BUSY", tmp_path / "busy.json")
    repo = tmp_path / "repo"
    (repo / ".claude").mkdir(parents=True)
    (repo / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": "env_01R"}))
    clock = [1000.0]
    posts, stops, starts = [], [], []

    def api(method, path, token, body=None):
        if method == "POST":
            posts.append((path, body["session_id"]))
            return {}
        return {"data": [{"id": "cse_01B", "environment_id": "env_01R",
                          "connection_status": "disconnected"}]}

    def start():                               # the relaunch a stopped host gets next tick
        starts.append(clock[0])
        h.proc, h.started = FakeProc(), clock[0]
        h.mark_logs()

    def stop():
        stops.append(clock[0])
        h.proc = None

    monkeypatch.setattr(m, "api", api)
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    monkeypatch.setattr(m, "account_login", lambda: {
        "accessToken": "tok", "refreshToken": "refresh", "expiresAt": (clock[0] + 3600) * 1000})
    monkeypatch.setattr(m, "time", _ScriptedTime(m.time, clock, m.time.sleep))
    h = m.Host(str(repo), "profile")
    h.proc, h.started = FakeProc(), clock[0] - 10 * m.RECOVER_EVERY
    monkeypatch.setattr(h, "start", start)
    monkeypatch.setattr(h, "stop", stop)
    return m, h, str(repo), clock, posts, stops


def _recovery_due(m, clock):
    state = m.Clock()
    state.last_recover = clock[0] - m.RECOVER_EVERY
    state.last_idle_check = clock[0]
    return state


def _orphan_host(tmp_path, monkeypatch, dies_on, reused_by=""):
    """A host an earlier supervisor left running, with its pid faked.

    `dies_on` names the signals the fake host does not survive; once one lands
    the pid is empty, or -- when `reused_by` names a command -- it is held by
    that other process, as a recycled pid is. os.kill sends the signals (one is
    recorded and changes the state), probe is the process table the core's
    `rc-probe` reads, time.sleep is a no-op, and subprocess.run answers `ps`.
    Nothing here is a real process or a real wait.
    """
    import signal
    import subprocess
    m, h, repo, clock, posts, stops = _lost_login_host(tmp_path, monkeypatch)
    h.proc = None                              # not this supervisor's child
    state, sent = ["host"], []                 # host, gone, or reused

    def kill(pid, sig):
        if state[0] == "gone":
            raise ProcessLookupError(pid)
        if sig == 0:
            return
        if state[0] == "reused":
            pytest.fail("signalled a pid the host no longer holds")
        name = signal.Signals(sig).name
        sent.append(name)
        if name in dies_on:
            state[0] = "reused" if reused_by else "gone"

    def probe(pid):
        return "gone" if state[0] == "gone" else "alive"

    def run(*cmd, **opts):
        out = {"host": "/Users/me/.local/bin/claude remote-control --spawn=worktree\n",
               "reused": f"{reused_by}\n", "gone": ""}[state[0]]
        return subprocess.CompletedProcess(cmd, 0, stdout=out, stderr="")

    monkeypatch.setattr(m.os, "kill", kill)
    monkeypatch.setattr(m, "probe", probe)
    monkeypatch.setattr(m, "time", _ScriptedTime(m.time, None, lambda seconds: None))
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, run=run))
    monkeypatch.setattr(h, "live_pointer_pid", lambda: 4242 if state[0] != "gone" else None)
    monkeypatch.setattr(m, "proc_argv", lambda pid: None)   # the text decides: no real pid 4242's argv
    h.debugfile.write_text("[bridge:token] No OAuth token available for refresh (failure 1/3)\n")
    return m, h, repo, clock, sent


def test_a_host_that_lost_its_login_is_restarted_and_its_sessions_keep_their_ids(
        tmp_path, monkeypatch, capsys):
    """GH-239: three folders' hosts kept a stale account token for ten hours and
    every session they spawned answered with a login error while the account
    profile was logged in. Restarting a host fixed it, and its row and session
    ids survived. The supervisor now does that at its next recovery check: one
    line naming the folder, then the same host in the same folder, whose
    processless session is handed back under its own id."""
    m, h, repo, clock, posts, stops = _lost_login_host(tmp_path, monkeypatch)
    (tmp_path / "logs" / f"{h.debugfile.stem}-cse_01B.log").write_text(
        "API error (attempt 1/11): Could not resolve authentication method\n")
    kept = (tmp_path / "repo" / ".claude" / "rc-host.json").read_text()
    state = _recovery_due(m, clock)
    m.cycle({repo: h}, [repo], clock[0], state)
    assert stops == [clock[0]]
    assert f"{repo}: sessions lost their login" in capsys.readouterr().out
    assert h.proc is None                      # nothing else starts the host this tick
    assert h.tend(clock[0])                    # next tick: the same folder, reattached
    clock[0] += 2 * m.RECOVER_EVERY
    m.cycle({repo: h}, [repo], clock[0], state)
    assert posts == [("/v1/environments/env_01R/bridge/reconnect", "cse_01B")]
    assert (tmp_path / "repo" / ".claude" / "rc-host.json").read_text() == kept


def test_a_lost_login_does_not_restart_a_host_while_the_account_login_is_unreadable(
        tmp_path, monkeypatch, capsys):
    """A restart cannot fix an account that is itself logged out; it would only
    replace the host in a loop. The event is logged all the same, and the host
    is left to serve whatever it still can."""
    m, h, repo, clock, posts, stops = _lost_login_host(tmp_path, monkeypatch)

    def logged_out():
        raise KeyError("claudeAiOauth")

    monkeypatch.setattr(m, "account_login", logged_out)
    (tmp_path / "logs" / f"{h.debugfile.stem}-cse_01B.log").write_text(
        "[Bootstrap] Skipped: no usable OAuth, WIF, or API key\n")
    m.cycle({repo: h}, [repo], clock[0], _recovery_due(m, clock))
    assert stops == [] and h.proc is not None
    out = capsys.readouterr().out
    assert f"{repo}: sessions lost their login" in out
    assert "account login is unreadable" in out


@pytest.mark.parametrize("login", [
    pytest.param({"accessToken": "", "refreshToken": "", "expiresAt": 0},
                 id="empty-access-token-and-refresh-token"),
    pytest.param({"accessToken": "", "refreshToken": "refresh", "expiresAt": 9_999_999_999_000},
                 id="empty-access-token"),
    pytest.param({"accessToken": "   ", "refreshToken": "refresh", "expiresAt": 9_999_999_999_000},
                 id="whitespace-access-token"),
    pytest.param({"accessToken": "tok", "refreshToken": "refresh", "expiresAt": 0},
                 id="expired-expires-at"),
    pytest.param({"accessToken": "tok", "refreshToken": "", "expiresAt": 9_999_999_999_000},
                 id="empty-refresh-token"),
    pytest.param({"accessToken": "tok", "refreshToken": "refresh"},
                 id="missing-expires-at"),
    pytest.param({"accessToken": "tok", "refreshToken": "refresh", "expiresAt": "later"},
                 id="non-numeric-expires-at"),
    pytest.param({"accessToken": "tok", "refreshToken": "refresh", "expiresAt": True},
                 id="bool-expires-at"),
    pytest.param({"accessToken": "tok", "refreshToken": "refresh", "expiresAt": float("inf")},
                 id="inf-expires-at"),
])
def test_a_signed_out_or_expired_account_login_never_restarts_a_host(
        tmp_path, monkeypatch, capsys, login):
    """The keychain can hold a claudeAiOauth entry whose tokens are empty or
    whose access token has expired. Such a login is signed out: restarting a
    host cannot fix it, and the loop replaces every host every ten minutes
    while each relaunch exits rc=1. The signed-out line is logged once and no
    host is restarted."""
    m, h, repo, clock, posts, stops = _lost_login_host(tmp_path, monkeypatch)
    monkeypatch.setattr(m, "account_login", lambda: dict(login))
    monkeypatch.setattr(m, "account_name", lambda: "acct")
    h.debugfile.write_text("[bridge:token] No OAuth token available for refresh (failure 1/3)\n")
    for now in (clock[0], clock[0] + m.RECOVER_EVERY):
        assert m.restart_logged_out({repo: h}, now) == []
    assert stops == []
    assert h.proc is not None
    out = capsys.readouterr().out
    assert out.count("account acct is signed out; fix: ccmorph login acct") == 1
    assert "while the account login is valid; restarting its host" not in out


def test_a_valid_account_login_still_restarts_a_host_that_lost_its_login(
        tmp_path, monkeypatch, capsys):
    m, h, repo, clock, posts, stops = _lost_login_host(tmp_path, monkeypatch)
    monkeypatch.setattr(m, "account_login", lambda: {
        "accessToken": "tok", "refreshToken": "refresh",
        "expiresAt": (clock[0] + 3600) * 1000})
    h.debugfile.write_text("[bridge:token] No OAuth token available for refresh (failure 1/3)\n")
    assert m.restart_logged_out({repo: h}, clock[0]) == [repo]
    assert stops == [clock[0]]
    assert "while the account login is valid; restarting its host" in capsys.readouterr().out


_BAD_LOGINS = [
    pytest.param({"accessToken": "", "refreshToken": "", "expiresAt": 0},
                 id="empty-access-token-and-refresh-token"),
    pytest.param({"accessToken": "tok", "refreshToken": "refresh", "expiresAt": 0},
                 id="expired-expires-at"),
]


@pytest.mark.parametrize("bad_login", _BAD_LOGINS)
def test_a_signed_out_or_expired_account_login_never_relaunches_a_host(
        tmp_path, monkeypatch, capsys, bad_login):
    """A host that cannot sign in exits rc=1 after a second; the retry loop used
    to relaunch every folder host every backoff for the whole signed-out episode.
    While the stored login is signed out or expired no relaunch may happen, the
    signed-out line is logged once, and the host starts again once login returns."""
    m = load()
    repo = tmp_path / "repo"
    repo.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gw\n{repo}\n")
    clock = [1_000_000.0]

    def valid_login():
        return {"accessToken": "tok", "refreshToken": "refresh",
                "expiresAt": (clock[0] + 3600) * 1000}

    login = {"value": valid_login()}
    monkeypatch.setattr(m, "account_login", lambda: dict(login["value"]))
    monkeypatch.setattr(m, "account_name", lambda: "acct")
    starts, folder_procs = [], []

    def start(self):
        if self.edge:
            self.proc, self.started = FakeProc(), clock[0]
            return
        starts.append(clock[0])
        proc = FakeProc()
        if not m.login_valid(login["value"], clock[0]):
            proc.rc = 1                  # a host that cannot sign in exits rc=1 at once
        folder_procs.append(proc)
        self.proc, self.started = proc, clock[0]

    steps = {"n": 0, "restored": None}

    def sleep(_):
        steps["n"] += 1
        if steps["n"] == 1:              # the host was up, then its login expired and it exited
            login["value"] = dict(bad_login)
            folder_procs[-1].rc = 1
            clock[0] += 1
        elif steps["n"] <= 5:
            clock[0] += m.RECOVER_EVERY
        elif steps["n"] == 6:
            login["value"] = valid_login()
            steps["restored"] = clock[0]
            clock[0] += m.RECOVER_EVERY
        else:
            raise SystemExit

    run_main(m, monkeypatch, tmp_path, cfg, start, sleep=sleep, clock=clock)
    out = capsys.readouterr().out
    assert len(starts) == 2, starts        # the first start, then none until login returns
    assert starts[1] >= steps["restored"]
    assert out.count("account acct is signed out; fix: ccmorph login acct") == 1
    assert "while the account login is valid; restarting its host" not in out


@pytest.mark.parametrize("bad_login", _BAD_LOGINS)
def test_a_signed_out_or_expired_account_starts_no_host_until_login_is_valid(
        tmp_path, monkeypatch, capsys, bad_login):
    """A supervisor started while the account is signed out must not launch hosts
    that exit rc=1 in a loop: it logs the signed-out line once and starts every
    configured host normally once the login is valid again."""
    m = load()
    repo = tmp_path / "repo"
    repo.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gw\n{repo}\n")
    clock = [1_000_000.0]
    login = {"value": dict(bad_login)}
    monkeypatch.setattr(m, "account_login", lambda: dict(login["value"]))
    monkeypatch.setattr(m, "account_name", lambda: "acct")
    starts = []

    def start(self):
        if self.edge:
            self.proc, self.started = FakeProc(), clock[0]
            return
        starts.append(clock[0])
        self.proc, self.started = FakeProc(), clock[0]

    steps = {"n": 0, "restored": None}

    def sleep(_):
        steps["n"] += 1
        if steps["n"] <= 4:
            clock[0] += m.RECOVER_EVERY
        elif steps["n"] == 5:
            login["value"] = {"accessToken": "tok", "refreshToken": "refresh",
                              "expiresAt": (clock[0] + 3600) * 1000}
            steps["restored"] = clock[0]
            clock[0] += m.RECOVER_EVERY
        else:
            raise SystemExit

    run_main(m, monkeypatch, tmp_path, cfg, start, sleep=sleep, clock=clock)
    out = capsys.readouterr().out
    assert len(starts) == 1 and starts[0] >= steps["restored"]
    assert out.count("account acct is signed out; fix: ccmorph login acct") == 1


@pytest.mark.parametrize("line_after_the_window", [True, False],
                         ids=["a-new-line-arrives", "only-the-line-inside-the-window"])
def test_a_host_that_loses_its_login_again_is_restarted_at_most_once_per_window(
        tmp_path, monkeypatch, capsys, line_after_the_window):
    """A restart that did not fix the host must not become a restart loop: the
    same folder gets at most one login restart per LOGIN_RESTART_AFTER, and the
    suppressed one is logged with its own wording. The line the window defers on
    is the one the check after the window must still see (GH-296: it was marked
    read at the deferral, so only a brand-new failure could restart the host,
    and none arriving left it serving errors for good)."""
    m, h, repo, clock, posts, stops = _lost_login_host(tmp_path, monkeypatch)
    log = tmp_path / "logs" / f"{h.debugfile.stem}-cse_01B.log"
    log.write_text("Could not resolve authentication method\n")
    state = _recovery_due(m, clock)
    m.cycle({repo: h}, [repo], clock[0], state)
    assert len(stops) == 1
    h.tend(clock[0])
    with log.open("a") as fh:
        fh.write("No access token for session fetch\n")
    clock[0] += m.RECOVER_EVERY
    m.cycle({repo: h}, [repo], clock[0], state)
    assert len(stops) == 1                     # inside the window: waits
    assert "again" in capsys.readouterr().out
    clock[0] += m.LOGIN_RESTART_AFTER
    if line_after_the_window:
        with log.open("a") as fh:
            fh.write("No access token for session fetch\n")
    m.cycle({repo: h}, [repo], clock[0], state)
    assert len(stops) == 2                     # a new window: one more try


def test_a_host_that_loses_its_login_after_a_cap_truncation_is_restarted_issue_417(
        tmp_path, monkeypatch, capsys):
    """GH-417: a session log the cap truncated and fresh output regrew past the
    reader's old position still names the lost login at its head, and the next
    recovery check restarts the host instead of leaving it down."""
    m, h, repo, clock, posts, stops = _lost_login_host(tmp_path, monkeypatch)
    monkeypatch.setattr(m, "LOG_CAP", 4_000)
    log = tmp_path / "logs" / f"{h.debugfile.stem}-cse_01B.log"
    log.write_text("x" * 100)
    h.mark_logs()                              # this supervisor's run starts here
    with log.open("a") as fh:
        fh.write("y" * 3_900 + "\n")           # past the cap; the reader takes it
    assert h.lost_login() is None
    h.bound_logs()                             # the cap truncates the live log
    with log.open("a") as fh:
        fh.write("Could not resolve authentication method\n")
        fh.write("z" * 5_000 + "\n")           # regrown past the old position
    m.cycle({repo: h}, [repo], clock[0], _recovery_due(m, clock))
    assert stops == [clock[0]]
    assert f"{repo}: sessions lost their login" in capsys.readouterr().out


def _login_refresh(monkeypatch):
    """The supervisor with a fake keychain and a fake claude, for the account
    login refresh: `left` is the seconds of token left, `reads` counts keychain
    reads and `runs` holds one Proc per refresh turn started."""
    m = load()
    left = [3600.0]
    reads = []
    monkeypatch.setattr(m, "time", _ScriptedTime(m.time, [1000.0], m.time.sleep))

    def login():
        reads.append(1)
        return {"expiresAt": (1000.0 + left[0]) * 1000, "refreshToken": "refresh"}
    monkeypatch.setattr(m, "account_login", login)

    class RC:
        PROXY_ENV = ("HTTPS_PROXY",)

        @staticmethod
        def account_candidates():
            return ["acct"]

        @staticmethod
        def profile_env(name):
            return {"CLAUDE_CONFIG_DIR": f"/p/{name}"}

        @staticmethod
        def strip_env():
            return ("CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY", "CLAUDE_CODE_USE_BEDROCK",
                    "AWS_BEARER_TOKEN_BEDROCK", "HTTPS_PROXY")
    monkeypatch.setattr(m, "rc_module", lambda: RC)
    monkeypatch.setenv("ANTHROPIC_API_KEY", "route-key")
    monkeypatch.setenv("CLAUDE_CODE_USE_BEDROCK", "1")
    monkeypatch.setenv("AWS_BEARER_TOKEN_BEDROCK", "bedrock-key")
    monkeypatch.setenv("HTTPS_PROXY", "http://proxy:3128")
    runs = []

    class Proc:
        returncode = 0
        killed = False

        def __init__(self, argv, env, **_):
            self.argv, self.env = argv, env
            runs.append(self)

        def poll(self):
            return None

        def kill(self):
            self.killed = True
            self.returncode = -9

        def wait(self, timeout=None):
            return self.returncode
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, Proc))
    return m, left, reads, runs


def test_the_account_login_is_refreshed_before_it_expires(monkeypatch):
    """Route sessions never refresh the account login, so the supervisor asks
    Claude Code to, once it nears expiry, one run at a time, never with the
    route's credential in the environment."""
    m, left, reads, runs = _login_refresh(monkeypatch)
    clock = m.Clock()
    m.keep_login_fresh(clock, 0.0)
    assert runs == []                                   # an hour left: nothing to do
    assert len(reads) == 1
    for t in range(m.RECOVER_EVERY, 3000, m.RECOVER_EVERY):
        m.keep_login_fresh(clock, float(t))
    # a token with an hour left is not re-read from the keychain every 20 s cycle
    assert len(reads) == 1 and runs == []
    left[0] = 300.0
    m.keep_login_fresh(clock, 3000.0)
    m.keep_login_fresh(clock, 3001.0)                   # still running: no second run
    assert len(runs) == 1
    argv, env = runs[0].argv, runs[0].env
    assert argv[:2] == ["claude", "-p"]
    assert env["CLAUDE_CONFIG_DIR"] == "/p/acct" and "ANTHROPIC_API_KEY" not in env
    # a Bedrock-routed profile's own env must not send the refresh turn to Bedrock,
    # but the proxy stays: a host behind one needs it to reach the account endpoint
    assert "CLAUDE_CODE_USE_BEDROCK" not in env and "AWS_BEARER_TOKEN_BEDROCK" not in env
    assert env["HTTPS_PROXY"] == "http://proxy:3128"
    clock.refresher.poll = lambda: 0
    m.keep_login_fresh(clock, 3002.0)                   # done, but within the retry wait
    assert len(runs) == 1
    m.keep_login_fresh(clock, 3002.0 + m.LOGIN_REFRESH_RETRY)
    assert len(runs) == 2


def _setup_local_sh_proxy(tmp_path, monkeypatch, m, body):
    for k in (*m.rc_module().PROXY_ENV, "NO_PROXY", "no_proxy"):
        monkeypatch.delenv(k, raising=False)
    monkeypatch.setenv("CCMORPH_STATE_DIR", str(tmp_path))
    (tmp_path / "local.sh").write_text(body)


def test_api_proxy_and_opener_read_local_sh_and_ignore_loopback(tmp_path, monkeypatch):
    # A launchd-started supervisor has no shell HTTPS_PROXY; local-proxy reads
    # local.sh once via the core and skips loopback proxies (never via an edge).
    m = load()
    _setup_local_sh_proxy(tmp_path, monkeypatch, m, 'export HTTPS_PROXY="http://egress.test:3128"\n')
    m.configure_api_opener()
    assert m.API_PROXY == "http://egress.test:3128"
    proxies = next(h.proxies for h in m.DIRECT.handlers if isinstance(h, m.urllib.request.ProxyHandler))
    assert proxies == {"https": "http://egress.test:3128"}

    # Loopback proxies (like a local edge) are ignored so DIRECT stays off the edge.
    (tmp_path / "local.sh").write_text('export HTTPS_PROXY="http://127.0.0.1:47670"\n')
    m.configure_api_opener()
    assert m.API_PROXY == ""
    assert not any(h.proxies for h in m.DIRECT.handlers if isinstance(h, m.urllib.request.ProxyHandler))

    # NO_PROXY exemption returns direct too.
    (tmp_path / "local.sh").write_text(
        'export HTTPS_PROXY="http://egress.test:3128"\nexport NO_PROXY="api.anthropic.com"\n')
    m.configure_api_opener()
    assert m.API_PROXY == ""


def test_login_refresh_picks_up_local_sh_proxy_when_env_has_none(tmp_path, monkeypatch):
    m, left, _, runs = _login_refresh(monkeypatch)
    for k in ("HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy",
              "NO_PROXY", "no_proxy"):
        monkeypatch.delenv(k, raising=False)
    monkeypatch.setenv("CCMORPH_STATE_DIR", str(tmp_path))
    (tmp_path / "local.sh").write_text('export HTTPS_PROXY="http://egress.test:3128"\n')
    m.configure_api_opener()
    left[0] = 300.0
    m.keep_login_fresh(m.Clock(), 3000.0)
    assert len(runs) == 1
    assert runs[0].env["HTTPS_PROXY"] == "http://egress.test:3128"


def test_signed_out_login_does_not_refresh_and_reports_once_per_episode(monkeypatch, capsys):
    m, left, reads, runs = _login_refresh(monkeypatch)
    login = {"expiresAt": 0, "accessToken": "expired"}
    monkeypatch.setattr(m, "account_login", lambda: login)
    monkeypatch.setattr(m, "host_envs", lambda folders: {"env": "repo"})

    def unauthorized(token, status):
        raise m.urllib.error.HTTPError("url", 401, "Unauthorized", None, None)
    monkeypatch.setattr(m, "sessions", unauthorized)
    clock = m.Clock()
    for now in (0.0, 20.0):
        m.keep_login_fresh(clock, now)
        m.host_sessions(["repo"], "active")
    output = capsys.readouterr().out
    assert runs == []
    assert output.count("account acct is signed out; fix: ccmorph login acct") == 1
    assert output.count("active session check failed:") == 1
    assert "active session check failed: HTTP Error 401: Unauthorized; fix: ccmorph login acct" in output
    login.update(refreshToken="refresh", expiresAt=4_600_000)
    m.keep_login_fresh(clock, 40.0)
    del login["refreshToken"]
    m.keep_login_fresh(clock, clock.next_login_check)
    m.host_sessions(["repo"], "active")
    output = capsys.readouterr().out
    assert output.count("account acct is signed out; fix: ccmorph login acct") == 1
    assert output.count("active session check failed:") == 1
    assert runs == []


def test_a_refresh_turn_that_never_exits_is_killed_and_replaced(monkeypatch):
    """A refresh turn that hangs past the deadline is killed and a new one starts
    in the same cycle, so one stuck claude never blocks later refreshes."""
    m, left, reads, runs = _login_refresh(monkeypatch)
    left[0] = 300.0
    clock = m.Clock()
    m.keep_login_fresh(clock, 0.0)
    assert len(runs) == 1 and not runs[0].killed
    m.keep_login_fresh(clock, m.LOGIN_REFRESH_DEADLINE - 1.0)
    assert len(runs) == 1 and not runs[0].killed        # inside the deadline: waits
    m.keep_login_fresh(clock, float(m.LOGIN_REFRESH_DEADLINE))
    assert runs[0].killed                               # past it: killed, not waited on
    assert len(runs) == 2 and clock.refresher is runs[1]   # and replaced at once


def test_a_host_an_earlier_supervisor_left_running_is_restarted_when_it_lost_its_login(
        tmp_path, monkeypatch, capsys):
    """2026-11-08: the mindmur host outlived two supervisor restarts. The new
    supervisor only waited on it, so when it logged "No OAuth token available
    for refresh" nothing checked it and its sessions stayed dead. Such a host is
    now checked too and interrupted by its exact pid."""
    m, h, repo, clock, posts, stops = _lost_login_host(tmp_path, monkeypatch)
    h.proc = None                              # not this supervisor's child
    monkeypatch.setattr(h, "live_pointer_pid", lambda: 4242)
    stopped = []
    monkeypatch.setattr(m, "stop_orphan", lambda pid: stopped.append(pid) or True)
    h.debugfile.write_text("[bridge:token] No OAuth token available for refresh (failure 1/3)\n")
    m.cycle({repo: h}, [repo], clock[0], _recovery_due(m, clock))
    assert stopped == [4242]
    assert h.login_restarted == clock[0]       # recorded only with the stop confirmed
    assert f"{repo}: sessions lost their login" in capsys.readouterr().out


@pytest.mark.parametrize("dies_on, expected, restarted", [
    ({"SIGTERM"}, ["SIGINT", "SIGTERM"], True),
    (set(), ["SIGINT", "SIGTERM", "SIGKILL"] * 2, False),
], ids=["ignores-sigint-issue-297", "outlives-sigkill-issue-297"])
def test_an_orphan_that_ignores_sigint_is_escalated_and_only_a_confirmed_stop_is_a_restart(
        tmp_path, monkeypatch, dies_on, expected, restarted):
    """2026-11-09, #297: an orphan that ignored SIGINT stayed up while the
    supervisor recorded its restart, set the cooldown and never tried again.
    A stop now waits, escalates to SIGTERM and SIGKILL, and only a pid that is
    gone counts as a restart; one that survives is signalled again next check."""
    m, h, repo, clock, sent = _orphan_host(tmp_path, monkeypatch, dies_on)
    first = m.restart_logged_out({repo: h}, clock[0])
    second = m.restart_logged_out({repo: h}, clock[0] + m.RECOVER_EVERY)
    assert (first, second) == (([repo] if restarted else []), [])
    assert sent == expected
    assert (h.login_restarted == clock[0]) is restarted


@pytest.mark.parametrize("returncode", [1, 0], ids=["ps-failed-issue-297", "ps-blind-issue-297"])
def test_a_ps_that_cannot_show_the_live_orphan_does_not_record_a_stop(
        tmp_path, monkeypatch, returncode):
    """#297's refusal: ps's exit status was discarded, so a ps that failed or
    named no process read as the orphan gone. While something lives at the pid
    the stop is unconfirmed: it is not signalled blind, nothing records a
    restart, and the next check tries again."""
    import subprocess
    m, h, repo, clock, sent = _orphan_host(tmp_path, monkeypatch, dies_on=set())

    def silent(*cmd, **opts):
        return subprocess.CompletedProcess(cmd, returncode, stdout="", stderr="ps: unreadable")

    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, run=silent))
    first = m.restart_logged_out({repo: h}, clock[0])
    second = m.restart_logged_out({repo: h}, clock[0] + m.RECOVER_EVERY)
    assert (first, second) == ([], [])
    assert sent == []                          # no signal on an unread identity
    assert h.login_restarted == float("-inf")  # no cooldown suppressing the retry


def test_a_pid_reused_after_the_interrupt_is_never_signalled_issue_297(tmp_path, monkeypatch):
    """#297's second refusal: the host exits on SIGINT and another process takes
    the pid. The host is confirmed gone, so the restart is recorded, but the
    replacement is alive and must not receive SIGTERM or SIGKILL."""
    m, h, repo, clock, sent = _orphan_host(
        tmp_path, monkeypatch, dies_on={"SIGINT"}, reused_by="/usr/bin/python3 -m http.server")
    first = m.restart_logged_out({repo: h}, clock[0])
    second = m.restart_logged_out({repo: h}, clock[0] + m.RECOVER_EVERY)
    assert (first, second) == ([repo], [])
    assert sent == ["SIGINT"]                  # nothing reached the reused pid
    assert h.login_restarted == clock[0]


def test_a_folder_with_no_host_at_all_is_not_checked_for_its_login(tmp_path, monkeypatch):
    m, h, repo, clock, posts, stops = _lost_login_host(tmp_path, monkeypatch)
    h.proc = None
    monkeypatch.setattr(h, "live_pointer_pid", lambda: None)
    monkeypatch.setattr(m, "stop_orphan", lambda pid: pytest.fail("no host to stop"))
    h.debugfile.write_text("Remote Control is only available with claude.ai subscriptions\n")
    m.cycle({repo: h}, [repo], clock[0], _recovery_due(m, clock))
    assert stops == []


def test_a_kept_worktree_is_reported_once_per_run(capsys):
    m = load()
    for _ in range(3):
        m.kept_once("/r: cse_1 archived; worktree kept: its branch is missing")
    assert capsys.readouterr().out.count("worktree kept") == 1


def test_inference_reads_the_literal_value_and_no_line_is_empty():
    m = load()
    assert m.inference("route=llmgate\n~/x\n") == ""
    assert m.inference("inference=alex  # subscription first\n") == "alex"
    assert m.inference("inference=llmgate\n") == "llmgate"
    assert m.inference("# inference=alex\n") == ""


def _switcher(m, monkeypatch, tmp_path):
    """The supervisor's Switcher over fake edges and a fake `--switch`: `edge(route,
    pid)` starts an edge process (a new start each time, even for a reused pid) or
    stops it (pid None); a Popen'd child takes its ticket as the real --switch does
    (a --rehand child takes none), and `finish(child)` lands its word by that ticket
    (a re-hand lands none) and has the edge's proxy hold the handoff (held.<pid>.json
    and up-<word>.json, as --switch and rc_addon leave them). `proxy_restart(pid)` is
    that proxy starting again: it holds nothing."""
    rc = m.rc_module()
    live, alive, children = {}, set(), []
    started, gen = {}, [0]            # pid -> the start identity the fake edge process has
    m.EDGES.mkdir(parents=True, exist_ok=True)
    m.INFERENCE.parent.mkdir(parents=True, exist_ok=True)
    monkeypatch.setattr(m, "LOGS", tmp_path / "logs")
    monkeypatch.setattr(m, "account_name", lambda: "alex")
    monkeypatch.setattr(m, "edge_ready", lambda r: {"pid": live[r]} if r in live else None)
    monkeypatch.setattr(rc, "live_edge", lambda r: {"pid": live[r]} if r in live else None)
    monkeypatch.setattr(rc, "proc_started", lambda pid: started.get(pid))

    def switch_edge(edges):
        """The core's rule over this fixture's edges: how many serve, and the one
        --switch hands to with its start, when exactly one does and its start can
        be read. The rule itself lives in the Go core now (agentproxy switchEdge,
        `ccmorph-core util rc-switch-edge`), which reads real pids and real ports;
        these edges are numbers in a dict, so the fixture answers for them here
        exactly as it already answers for edge_ready and live_edge above."""
        if len(live) != 1:
            return len(live), None
        pid = next(iter(live.values()))
        start = started.get(pid)
        if start is None:
            return 1, None
        return 1, {"pid": pid, "port": 8080, "started": start}
    monkeypatch.setattr(m, "switch_edge", switch_edge)
    monkeypatch.setattr(rc, "switch_edge", switch_edge)
    monkeypatch.setattr(rc, "_listening", lambda upstream: True)
    monkeypatch.setattr(rc, "get_tiers", lambda p: {})
    took = proxy_took(rc)
    monkeypatch.setattr(rc, "handoff_taken", took)
    def edge(route, pid):
        if pid is None:
            live.pop(route, None)
            return
        live[route] = pid
        gen[0] += 1
        started[pid] = f"start-{gen[0]}"   # a new process, even when the OS reuses the number
        (m.EDGES / f"{route}.json").write_text(json.dumps({"pid": pid, "port": 8080}))
    def popen(cmd, **kw):
        child = FakeProc()
        child.rehand = "--rehand" in cmd
        child.ticket = None if child.rehand else rc.take_ticket(m.INFERENCE)   # as the real --switch does
        child.word, child.edge = cmd[1], next(iter(live.values()), None)
        child.started = started.get(child.edge)   # the edge --switch would hand to at this moment
        children.append(child)
        return child
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, popen))
    def finish(child, rc_=0):
        if rc_ == 0:
            word = "route" if child.word in live else child.word
            if not child.rehand and not rc.land_word(word, child.ticket, m.INFERENCE):
                child.rc = 1                         # a later switch landed first: it refuses
                return
            if word != "route" and child.edge is not None:
                for target in word.split(","):
                    hid = f"hand-{len(children)}-{target}"
                    took(m.INFERENCE.parent / f"switch-{target}.json", json.dumps(
                        {"edge": child.edge, "edge_started": child.started, "id": hid}).encode())
                    (m.INFERENCE.parent / f"up-{target}.json").write_text(json.dumps(
                        {"edge": child.edge, "edge_started": child.started, "upstream": "http://127.0.0.1:45111",
                         "tiers": {}, "hand": hid}))
        child.rc = rc_
    def proxy_restart(pid):
        (m.INFERENCE.parent / f"held.{pid}.json").write_text(json.dumps(
            {"edge": pid, "edge_started": started[pid], "profiles": {}}))
    return types.SimpleNamespace(live=live, alive=alive, edge=edge, children=children, finish=finish,
                                 started=started, proxy_restart=proxy_restart)


@pytest.mark.parametrize("removed", [
    pytest.param("route=llmgate\n~/x\n", id="line-removed-restores-the-route"),
    pytest.param("# inference=alex\n", id="line-commented-out-restores-the-route"),
])
def test_removing_an_applied_inference_line_restores_the_route(tmp_path, monkeypatch, removed):
    """The literal is "" with no line, and a config that drops an applied
    `inference=` still means the route: the account that line chose is not left
    serving every proxy."""
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    w.edge("gateway", 500)
    sw = m.Switcher()
    sw.reload(m.inference("inference=alex  # subscription first\n"))
    sw.tend(0)
    assert m.INFERENCE.read_text() == "account\n"
    sw.reload(m.inference(removed))
    sw.tend(1)
    assert m.INFERENCE.read_text() == "route\n"
    assert w.children == []


@pytest.mark.parametrize("edge_live, word", [
    pytest.param(True, "route", id="a-profile-with-its-own-live-edge-spells-route-issue-595"),
    pytest.param(False, "gateway", id="a-profile-without-one-stays-a-profile-issue-595"),
])
def test_one_rule_decides_the_route_word_at_both_entry_points(tmp_path, monkeypatch, edge_live, word):
    """issue #595: `--switch` wrote "route" for a profile with a live edge, while the
    supervisor wrote it for any route the config named, edge or no edge. Both entry
    points now ask ccmorph-rc's inference_word, and both spellings are driven
    through both."""
    m = load()
    rc = m.rc_module()
    w = _switcher(m, monkeypatch, tmp_path)
    w.edge("gateway" if edge_live else "other", 500)
    sw = m.Switcher()
    sw.reload("gateway")
    sw.tend(0)
    if edge_live:
        assert w.children == [] and m.INFERENCE.read_text() == "route\n"
    else:
        assert [c.word for c in w.children] == ["gateway"]
    monkeypatch.setattr(rc, "profile_type", lambda p: "apikey")
    monkeypatch.setattr(rc, "resolve_route", lambda p: {"ANTHROPIC_API_KEY": "sk-g"})
    monkeypatch.setattr(rc, "retire_route_with", lambda *a: None)
    monkeypatch.setattr(rc, "sidecar", lambda p, owner, started: ("http://127.0.0.1:45111", 4321))
    rc.switch("gateway", "alex")
    assert m.INFERENCE.read_text() == word + "\n"


def test_a_comment_reload_keeps_a_manual_switch_whatever_the_edge_says(tmp_path, monkeypatch):
    """issue #595 review: the supervisor compared a word DERIVED from the config
    (gateway before its edge answered, route after), so a comment-only reload read
    as a moved ask and wrote route over a manual oli. It compares the literal."""
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    sw = m.Switcher()
    sw.reload("gateway")
    sw.tend(0)
    assert w.children == []
    w.edge("gateway", 500)
    sw.tend(1)
    assert m.INFERENCE.read_text() == "route\n" and m.WANTED.read_text() == "gateway\n"
    m.INFERENCE.write_text("oli\n")                      # the person's manual --switch oli
    sw.reload("gateway")
    sw.tend(2)
    assert m.INFERENCE.read_text() == "oli\n"
    assert [c.word for c in w.children] in ([], ["oli"])  # at most a re-hand of oli itself


def test_boot_with_the_ask_already_applied_keeps_a_manual_choice(tmp_path, monkeypatch):
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    m.WANTED.write_text("oli\n")
    m.INFERENCE.write_text("account\n")
    w.edge("gateway", 500)
    sw = m.Switcher()
    sw.reload("oli")
    for t in range(3):
        sw.tend(t)
    assert w.children == [] and m.INFERENCE.read_text() == "account\n"


def test_a_reload_during_a_bring_up_waits_for_it_and_then_wins(tmp_path, monkeypatch, capsys):
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    w.edge("gateway", 500)
    sw = m.Switcher()
    sw.reload("oli")
    sw.tend(0)
    assert [c.word for c in w.children] == ["oli"]
    sw.reload("alex")
    sw.tend(1)
    assert not m.INFERENCE.exists()
    w.finish(w.children[0])
    sw.tend(2)
    out = capsys.readouterr().out
    assert "inference: oli live" in out
    assert m.INFERENCE.read_text() == "account\n" and m.WANTED.read_text() == "alex\n"
    assert len(w.children) == 1


def test_an_older_bring_up_never_overwrites_a_manual_switch_that_landed_meanwhile(tmp_path, monkeypatch, capsys):
    """issue #595 review: the supervisor's `--switch oli` child was still running when
    the person ran `--switch kimi`; the child wrote oli after kimi had landed and the
    supervisor took its success as the ask applied. The child is the older switch:
    its word is refused, and neither that tick nor a retry puts oli back."""
    m = load()
    rc = m.rc_module()
    w = _switcher(m, monkeypatch, tmp_path)
    w.edge("gateway", 500)
    sw = m.Switcher()
    sw.reload("oli")
    sw.tend(0)
    child = w.children[0]
    monkeypatch.setattr(rc, "profile_type", lambda p: "apikey")
    monkeypatch.setattr(rc, "resolve_route", lambda p: {"ANTHROPIC_API_KEY": "sk-test"})
    monkeypatch.setattr(rc, "retire_route_with", lambda *a: None)
    monkeypatch.setattr(rc, "sidecar", lambda p, owner, started: ("http://127.0.0.1:45111", 4321))
    rc.switch("kimi", "alex")
    w.finish(child)
    for t in range(1, 5):
        sw.tend(t * m.BACKOFF_MAX)
    assert m.INFERENCE.read_text() == "kimi\n"
    assert [c.word for c in w.children] == ["oli"]          # no retry put oli back over kimi
    assert "set to kimi by hand" in capsys.readouterr().out


def test_a_switch_log_stamp_that_fails_never_loses_the_running_child(tmp_path, monkeypatch):
    """#758's stamp beside #595's one child: the stamp follows a launch that
    succeeded, so a stamp that raises must not lose the child just started -- the
    next tick would start a second `--switch` for the same ask."""
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    w.edge("gateway", 500)

    def refuse(*a, **k):
        raise PermissionError(13, "stamp refused")
    monkeypatch.setattr(m.os, "utime", refuse)
    sw = m.Switcher()
    sw.reload("oli")
    for t in range(3):
        sw.tend(t)
    assert [c.word for c in w.children] == ["oli"]
    assert sw.proc is w.children[0]


def test_switching_away_and_back_brings_the_profile_up_again(tmp_path, monkeypatch):
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    w.edge("gateway", 500)
    sw = m.Switcher()
    sw.reload("oli")
    sw.tend(0)
    w.finish(w.children[0])
    sw.tend(1)
    assert m.INFERENCE.read_text() == "oli\n"
    sw.reload("alex")
    sw.tend(2)
    assert m.INFERENCE.read_text() == "account\n"
    sw.reload("oli")
    sw.tend(3)
    assert [c.word for c in w.children] == ["oli", "oli"]
    w.finish(w.children[1])
    sw.tend(4)
    assert m.INFERENCE.read_text() == "oli\n"


def test_a_manual_switch_while_the_ask_waits_is_not_overruled(tmp_path, monkeypatch, capsys):
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    sw = m.Switcher()
    sw.reload("oli")
    sw.tend(0)
    m.INFERENCE.write_text("account\n")
    w.edge("gateway", 500)
    sw.tend(1)
    assert w.children == [] and m.INFERENCE.read_text() == "account\n"
    assert m.WANTED.read_text() == "oli\n"
    assert "set to account by hand" in capsys.readouterr().out


def test_boot_waits_for_exactly_one_live_edge_and_says_so_once(tmp_path, monkeypatch, capsys):
    """issue #595: the reload branch Popen-fired `--switch` before any edge was up and
    the child died on "found 0". The Switcher dispatches nothing until exactly one
    shared edge serves, says why once, and brings the profile up on the first tick
    one does."""
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    sw = m.Switcher()
    sw.reload("oli")
    for t in range(3):
        sw.tend(t)
    assert w.children == []
    w.edge("gateway", 500)
    w.edge("other", 600)
    sw.tend(3)
    assert w.children == []
    w.edge("other", None)
    sw.tend(4)
    assert [c.word for c in w.children] == ["oli"]
    out = capsys.readouterr().out
    assert out.count("waits for exactly one live shared edge (0 live)") == 1
    assert out.count("waits for exactly one live shared edge (2 live)") == 1


def _live_edge(m, route, pid):
    """The trace of a live edge the switcher can see: its record file, naming its pid."""
    m.EDGES.mkdir(parents=True, exist_ok=True)
    (m.EDGES / f"{route}.json").write_text(f'{{"pid": {pid}, "port": 8080}}')


def _account(m, monkeypatch, name="alex"):
    """account_name() reads the state dir's profiles; a test names its account directly."""
    monkeypatch.setattr(m, "account_name", lambda: name)


def test_a_profile_is_brought_up_once_its_edge_is_live_and_the_outcome_is_logged(tmp_path, monkeypatch, capsys):
    """issue #595: the reload branch Popen-fired `--switch` before any edge was up.
    The child died on "needs exactly one live shared edge, found 0", nothing retried,
    and the intent was already recorded as done: the phone stayed on the route with
    one dead child's note as the only trace. Bring-up now waits for a live edge and
    the supervisor log names the one outcome of each attempt."""
    m = load()
    cfg = tmp_path / "rc-hosts"
    (tmp_path / "a").mkdir()
    cfg.write_text(f"route=gateway\ninference=oli\n{tmp_path}/a\n")
    _account(m, monkeypatch)
    monkeypatch.setattr(m.rc_module(), "proc_started", lambda pid: f"start-{pid}")
    order, fires = [], []
    def popen(cmd, **kw):
        fires.append(cmd[-2])
        return FakeProc(rc=0)
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, popen))
    def start(self):
        self.proc, self.started = FakeProc(), 0.0
        order.append("edge" if self.edge else self.folder)
        if self.edge:
            _live_edge(m, self.route, 500)
    run_main(m, monkeypatch, tmp_path, cfg, start,
             edge_ready=lambda route: (m.EDGES / f"{route}.json").exists())
    out = capsys.readouterr().out
    assert order[0] == "edge"
    assert fires[:1] == ["oli"]                              # only after the edge had its record
    assert out.count("inference: bringing up oli") == 1
    assert out.count("inference: oli live") == 1               # the one outcome, named once


def test_a_failed_bring_up_retries_until_it_lands(tmp_path, monkeypatch, capsys):
    """issue #595: a bring-up that died (edge flapping, profile unreadable) left the
    word pointing at a profile nothing serves, forever. Each failed attempt logs its
    own outcome and the target comes back within the module's backoff."""
    m = load()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text("route=gateway\ninference=oli\n")
    _account(m, monkeypatch)
    _live_edge(m, "gateway", 500)
    monkeypatch.setattr(m.rc_module(), "proc_started", lambda pid: f"start-{pid}")
    children = iter([FakeProc(rc=1), FakeProc(rc=0)])          # first attempt dies, the retry lands
    fires = []
    def popen(cmd, **kw):
        fires.append(cmd[-2])
        return next(children, FakeProc())
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, popen))
    def start(self):
        self.proc, self.started = FakeProc(), 0.0
    clock, ticks = [0.0], [0]
    def sleep(_):
        ticks[0] += 1
        clock[0] += m.BACKOFF_MIN
        if ticks[0] > 4:
            raise SystemExit
    run_main(m, monkeypatch, tmp_path, cfg, start, sleep, clock=clock)
    out = capsys.readouterr().out
    assert fires[:2] == ["oli", "oli"]
    assert out.count("inference: oli bring-up failed (rc=1); retrying") == 1
    assert out.count("inference: oli live") == 1


@pytest.mark.parametrize("manual, change, writes, word_after", [
    pytest.param("oli", "# reloaded\nroute=gateway\n", ["route"], "oli",
                 id="manual-switch-survives-an-unchanged-reload-issue-595"),
    pytest.param("route", "# reloaded\nroute=gateway\n", ["route"], "route",
                 id="unchanged-reload-writes-nothing-issue-595"),
    pytest.param("oli", "route=gateway\ninference=alex\n", ["route", "account"], "account",
                 id="manual-switch-yields-to-a-moved-target-issue-595"),
    pytest.param("route", "route=gateway\ninference=alex\n", ["route", "account"], "account",
                 id="moved-target-rewrites-the-word-issue-595"),
])
def test_a_reload_overrules_a_manual_switch_only_when_its_own_target_moved(
        tmp_path, monkeypatch, manual, change, writes, word_after):
    """issue #595: every reload wrote "route" over a live `--switch`, so switching
    to a provider held only until someone edited the config. The word is written
    when the config target moved from what this supervisor last recorded AND the
    word a proxy answers is not already it."""
    m = load()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text("route=gateway\n")
    _account(m, monkeypatch)
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: FakeProc()))   # a re-hand of oli waits
    words = []
    real_write = m.rc_module().write_inference
    def spy(word, path):
        words.append(word)
        real_write(word, path)
    monkeypatch.setattr(m.rc_module(), "write_inference", spy)
    def start(self):
        self.proc, self.started = FakeProc(), 0.0
    ticks = [0]
    def sleep(_):
        ticks[0] += 1
        if ticks[0] == 3:                    # the person switches by hand, then edits the config
            m.INFERENCE.write_text(manual + "\n")
            cfg.write_text(change)
            m.os.utime(cfg, (cfg.stat().st_mtime + 2,) * 2)
        if ticks[0] > 4:
            raise SystemExit
    run_main(m, monkeypatch, tmp_path, cfg, start, sleep)
    assert words == writes                                   # boot imposed the config once, then the gate held
    assert m.INFERENCE.read_text().strip() == word_after


@pytest.mark.parametrize("case", ["edge-restarted", "edge-pid-recycled", "proxy-restarted-behind-the-same-edge",
                                  "adapter-stopped-answering", "down-tick-with-completion", "manual-word"])
def test_a_restart_rehands_the_live_word_without_manual_repair(tmp_path, monkeypatch, case):
    """issue #595: a proxy keeps a handoff only in memory, so an edge or proxy restart
    lost the switched profile and the phone went back to the route, with a note
    naming a repair. The supervisor asks the live edge's proxy what it holds every
    tick and re-runs `--switch` for the live word -- the config's or a manual one --
    when it does not hold it; never while it does."""
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    rc = m.rc_module()
    if case == "manual-word":
        m.WANTED.write_text("\n")
        m.INFERENCE.write_text("kimi\n")                     # a manual --switch kimi, its edge since replaced
        w.edge("gateway", 600)
        sw = m.Switcher()
        sw.reload("")
        sw.tend(0)
        assert [c.word for c in w.children] == ["kimi"]
        assert m.INFERENCE.read_text() == "kimi\n"
        return
    sw = m.Switcher()
    w.edge("gateway", 500)
    sw.reload("oli")
    sw.tend(0)
    if case == "down-tick-with-completion":
        w.edge("gateway", None)
        w.finish(w.children[0])
        sw.tend(1)
        assert len(w.children) == 1
        w.edge("gateway", 500)                               # back, as a new process
        sw.tend(2)
        assert [c.word for c in w.children] == ["oli", "oli"]
        return
    w.finish(w.children[0])
    for t in range(1, 4):
        sw.tend(t)
    assert len(w.children) == 1                              # held: nothing re-handed
    if case == "edge-restarted":
        w.edge("gateway", 600)
    elif case == "edge-pid-recycled":
        w.edge("gateway", 500)                               # a replacement process, same number
    elif case == "proxy-restarted-behind-the-same-edge":
        w.proxy_restart(500)
    else:
        monkeypatch.setattr(rc, "_listening", lambda upstream: False)
    sw.tend(4)
    assert [c.word for c in w.children] == ["oli", "oli"]
    assert w.children[1].edge == w.live["gateway"]
    assert w.children[1].rehand and not w.children[0].rehand   # upkeep writes no word
    if case != "adapter-stopped-answering":
        w.finish(w.children[1])
        for t in range(5, 8):
            sw.tend(t)
        assert len(w.children) == 2 and m.INFERENCE.read_text() == "oli\n"


def test_a_restart_rehands_a_session_word_too(tmp_path, monkeypatch):
    """GH-977: `--switch --session` hands one phone session its own profile and
    leaves its word in <state>/sessions/<id>; the endpoint lives only in the edge's
    proxy, and the re-hand loop asked after only the SHARED word. An edge or proxy
    restart therefore kept the shared word served and dropped every session's pick:
    the session fell to the edge's route while Stark still showed the profile it
    chose — the #920 miss reborn through the door #595 left open. A session's word
    is now kept held the same way the live word is, writes no word, and never
    moves the shared switch."""
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    w.edge("gateway", 500)
    m.INFERENCE.write_text("route\n")                 # no inference= line: every host follows the route
    m.SESSION_WORDS.mkdir(parents=True, exist_ok=True)
    (m.SESSION_WORDS / "cse_one").write_text("kimi\n")
    sw = m.Switcher()
    sw.reload("")                                     # the config asks for nothing the switch must move
    sw.tend(0)                                        # records the (empty) ask
    assert w.children == []
    sw.tend(1)                                        # the pick has no endpoint yet: bring it up
    assert [c.word for c in w.children] == ["kimi"]
    w.finish(w.children[0])
    for t in range(2, 5):
        sw.tend(t)
    assert len(w.children) == 1                       # held: nothing re-handed
    w.proxy_restart(500)                              # the proxy forgets every endpoint it held
    sw.tend(5)
    assert [c.word for c in w.children] == ["kimi", "kimi"]
    assert w.children[1].rehand                       # upkeep writes no word
    assert m.INFERENCE.read_text() == "route\n"       # the shared word never moved
    w.finish(w.children[1])
    for t in range(6, 9):
        sw.tend(t)
    assert len(w.children) == 2 and m.INFERENCE.read_text() == "route\n"


@pytest.mark.parametrize("shared, files, expected", [
    pytest.param("route", {"cse_a": "account", "cse_b": "route", "cse_c": "not a word!"}, [],
                 id="words-that-need-no-endpoint-ask-for-nothing"),
    pytest.param("oli", {"cse_a": "kimi"}, ["oli", "kimi"],
                 id="the-shared-word-goes-first-and-the-session-follows"),
    pytest.param("kimi", {"cse_a": "kimi"}, ["kimi"],
                 id="a-session-on-the-live-word-asks-for-one-child-not-two"),
    pytest.param("route", {"cse_a": b"\xff\xfe", "cse_b": "kimi"}, ["kimi"],
                 id="a-word-file-that-is-not-text-is-skipped-like-an-unreadable-one"),
])
def test_rehand_orders_the_words_and_writes_none_of_them(tmp_path, monkeypatch, shared, files, expected):
    """GH-977 edges: words that name no endpoint (account, route, garbage) never
    ask for a child; the shared word is kept before any session's; one word wants
    one endpoint however many files name it. No re-hand ever moves the switch."""
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    w.edge("gateway", 500)
    m.INFERENCE.write_text(shared + "\n")
    m.WANTED.write_text(("" if shared == "route" else shared) + "\n")   # the ask already applied
    m.SESSION_WORDS.mkdir(parents=True, exist_ok=True)
    for sid, word in files.items():
        (m.SESSION_WORDS / sid).write_bytes(word if isinstance(word, bytes) else (word + "\n").encode())
    sw = m.Switcher()
    sw.reload("" if shared == "route" else shared)
    for i, word in enumerate(expected):
        sw.tend(i)
        assert w.children[i].word == word and w.children[i].rehand
        w.finish(w.children[i])
    sw.tend(len(expected))
    assert len(w.children) == len(expected)                             # held: nothing further asked
    assert m.INFERENCE.read_text() == shared + "\n"                     # upkeep wrote no word


def test_switcher_multi_fallback_applies_and_rehands_each_profile(tmp_path, monkeypatch):
    """Multi-level `inference=agy, codex` dispatches the canonical chain once,
    records the literal ask (no reload loop), and re-hands each profile after a
    proxy restart without rewriting the switch file."""
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    w.edge("llmgate", 500)
    sw = m.Switcher()
    sw.reload("agy, codex")
    sw.tend(0)
    assert len(w.children) == 1
    assert w.children[0].word == "agy,codex" and not w.children[0].rehand
    w.finish(w.children[0])
    sw.tend(1)
    assert sw.done == "agy, codex"
    assert m.WANTED.read_text().strip() == "agy, codex"
    assert m.INFERENCE.read_text() == "agy,codex\n"
    assert len(w.children) == 1                                         # settled: no extra child

    # After a proxy restart (all held endpoints lost), rehand brings each profile back individually.
    w.proxy_restart(500)
    sw.tend(2)
    assert w.children[1].word == "agy" and w.children[1].rehand
    w.finish(w.children[1])
    sw.tend(3)
    assert w.children[2].word == "codex" and w.children[2].rehand
    w.finish(w.children[2])
    sw.tend(4)
    assert len(w.children) == 3
    assert m.INFERENCE.read_text() == "agy,codex\n"


@pytest.mark.parametrize("shared, files, failing, expected_first", [
    pytest.param("route", {"cse_a": "gone", "cse_b": "kimi"}, {"gone"}, ["gone", "kimi"],
                 id="a-failing-first-session-word"),
    pytest.param("oli", {"cse_a": "kimi"}, {"oli"}, ["oli", "kimi"],
                 id="a-failing-shared-word"),
    pytest.param("route", {"cse_a": "gone", "cse_b": "kimi"}, {"gone", "kimi"}, ["gone", "kimi"],
                 id="every-word-failing-takes-turns"),
])
def test_a_word_whose_rehand_fails_never_starves_the_others(tmp_path, monkeypatch, shared, files,
                                                           failing, expected_first):
    """GH-977: rehand dispatched the first unheld word every tick and returned, so a
    word whose --switch kept failing (a deleted profile, a dead upstream) was retried
    for good and every word behind it was never handed -- a session's pick set in
    Stark, never served, by one bad neighbour. A word whose re-hand failed now goes
    behind the words that have not, and is tried again afterwards, never dropped."""
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    w.edge("gateway", 500)
    m.INFERENCE.write_text(shared + "\n")
    m.WANTED.write_text(("" if shared == "route" else shared) + "\n")   # the ask already applied
    m.SESSION_WORDS.mkdir(parents=True, exist_ok=True)
    for sid, word in files.items():
        (m.SESSION_WORDS / sid).write_text(word + "\n")
    sw = m.Switcher()
    sw.reload("" if shared == "route" else shared)
    for t in range(400):
        sw.tend(t)
        if w.children and w.children[-1].rc is None:
            w.finish(w.children[-1], rc_=1 if w.children[-1].word in failing else 0)
    words = [c.word for c in w.children]
    assert words[:2] == expected_first                   # the failed word does not hold the queue
    assert all(c.rehand for c in w.children)             # upkeep writes no word
    wanted = {word for word in [*files.values(), shared] if word not in ("route", "account")}
    assert wanted <= set(words), f"{wanted - set(words)} never handed"
    for word in failing:
        assert words.count(word) >= 2, f"{word} was dropped after its failure"
    for word in set(words) - failing:
        assert words.count(word) == 1, f"{word} was re-handed though the proxy holds it"
    if failing >= set(words):
        assert all(a != b for a, b in zip(words, words[1:]))   # takes turns, no word twice in a row
    assert m.INFERENCE.read_text() == shared + "\n"             # upkeep wrote no word


def test_a_word_whose_rehand_fails_then_succeeds_is_held_and_forgets_its_mark(tmp_path, monkeypatch):
    """GH-977 edge: a word that failed and then goes through is held like any
    other and stops being re-handed; its failure mark is forgotten, so its next
    failure is ordered among equals, not behind a history it no longer has."""
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    w.edge("gateway", 500)
    m.INFERENCE.write_text("route\n")
    m.WANTED.write_text("\n")
    m.SESSION_WORDS.mkdir(parents=True, exist_ok=True)
    (m.SESSION_WORDS / "cse_a").write_text("gone\n")
    (m.SESSION_WORDS / "cse_b").write_text("kimi\n")
    sw = m.Switcher()
    sw.reload("")
    sw.tend(0)
    assert [c.word for c in w.children] == ["gone"]
    w.finish(w.children[0], rc_=1)               # its first re-hand fails
    sw.tend(1)                                   # the failure is recorded, the next try waits
    assert sw.failed == {"gone": 1}
    sw.tend(3)                                   # the word that never failed goes first
    assert [c.word for c in w.children] == ["gone", "kimi"]
    w.finish(w.children[1])
    sw.tend(4)                                   # the failed word is tried again
    assert [c.word for c in w.children] == ["gone", "kimi", "gone"]
    w.finish(w.children[2])                      # this time it succeeds
    sw.tend(5)
    assert sw.failed == {}                       # its mark is forgotten
    for t in range(6, 10):
        sw.tend(t)
    assert len(w.children) == 3                  # held: nothing re-handed
    assert m.INFERENCE.read_text() == "route\n"


def test_a_rehand_of_a_word_with_its_own_edge_sets_no_backoff(tmp_path, monkeypatch):
    """A re-hand that exits REHAND_NOT_HELD (the word has its own live edge) is not
    a failed bring-up: it sets no backoff, so the next word is tried on the next tick."""
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    w.edge("gateway", 500)
    m.INFERENCE.write_text("route\n")
    m.WANTED.write_text("\n")
    m.SESSION_WORDS.mkdir(parents=True, exist_ok=True)
    (m.SESSION_WORDS / "cse_a").write_text("gone\n")
    (m.SESSION_WORDS / "cse_b").write_text("kimi\n")
    sw = m.Switcher()
    sw.reload("")
    sw.tend(0)
    assert [c.word for c in w.children] == ["gone"]
    w.finish(w.children[0], rc_=m.REHAND_NOT_HELD)
    sw.tend(1)
    assert sw.failed == {"gone": 1} and sw.backoff == m.BACKOFF_MIN
    assert [c.word for c in w.children] == ["gone", "kimi"]   # no wait behind a backoff
    assert m.REHAND_NOT_HELD == m.rc_module().REHAND_NOT_HELD   # one exit code on both sides


@pytest.mark.parametrize("change", ["new-pid", "reused-pid", "word-set"])
def test_a_rehand_waits_for_a_change_when_the_word_has_its_own_edge(tmp_path, monkeypatch, change):
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    w.edge("gateway", 500)
    m.INFERENCE.write_text("route\n")
    m.WANTED.write_text("\n")
    m.SESSION_WORDS.mkdir(parents=True, exist_ok=True)
    (m.SESSION_WORDS / "cse_a").write_text("gateway\n")
    sw = m.Switcher()
    sw.reload("")

    sw.tend(0)
    assert [c.word for c in w.children] == ["gateway"]
    w.finish(w.children[-1], rc_=m.REHAND_NOT_HELD)
    for t in range(1, 7):
        if t == 3:
            (m.SESSION_WORDS / "cse_b").write_text("gateway\n")  # same set, another session
        sw.tend(t)
        if w.children[-1].rc is None:
            w.finish(w.children[-1], rc_=m.REHAND_NOT_HELD)
    assert [c.word for c in w.children] == ["gateway"]

    expected = ["gateway"]
    t = 7
    if change == "word-set":
        (m.SESSION_WORDS / "cse_b").write_text("kimi\n")
        sw.tend(t)
        expected.append("kimi")  # the new word is not delayed
        assert [c.word for c in w.children] == expected
        w.finish(w.children[-1])
        t += 1
    else:
        w.edge("gateway", None)
        w.edge("gateway", 500 if change == "reused-pid" else 501)
    sw.tend(t)
    expected.append("gateway")
    assert [c.word for c in w.children] == expected
    w.finish(w.children[-1], rc_=m.REHAND_NOT_HELD)
    if change == "reused-pid":
        # The just-finished child answered for the old start, not the replacement.
        w.edge("gateway", 500)
        t += 1
        sw.tend(t)
        expected.append("gateway")
        assert [c.word for c in w.children] == expected
        w.finish(w.children[-1], rc_=m.REHAND_NOT_HELD)
    for tick in range(t + 1, t + 7):
        sw.tend(tick)
        if w.children[-1].rc is None:
            w.finish(w.children[-1], rc_=m.REHAND_NOT_HELD)
    assert [c.word for c in w.children] == expected
    assert all(c.rehand for c in w.children)


def test_a_word_whose_rehand_fails_and_is_named_no_more_forgets_its_mark(tmp_path, monkeypatch):
    """GH-977 edge: when a session's file is gone, no word names that profile any
    more; its failure mark must not outlive it and order a later word behind a
    ghost."""
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    w.edge("gateway", 500)
    m.INFERENCE.write_text("route\n")
    m.WANTED.write_text("\n")
    m.SESSION_WORDS.mkdir(parents=True, exist_ok=True)
    (m.SESSION_WORDS / "cse_a").write_text("gone\n")
    (m.SESSION_WORDS / "cse_b").write_text("kimi\n")
    sw = m.Switcher()
    sw.reload("")
    sw.tend(0)
    w.finish(w.children[0], rc_=1)
    sw.tend(1)                                   # the failure is recorded, the next try waits
    assert sw.failed == {"gone": 1}
    (m.SESSION_WORDS / "cse_a").unlink()         # its session is gone: no file names the word
    sw.tend(3)                                   # the next unheld word is handed, the mark dropped
    assert [c.word for c in w.children] == ["gone", "kimi"]
    assert sw.failed == {}
    w.finish(w.children[1])
    for t in range(4, 7):
        sw.tend(t)
    assert [c.word for c in w.children] == ["gone", "kimi"]   # the absent word is never retried
    assert m.INFERENCE.read_text() == "route\n"


def test_the_last_word_going_away_forgets_its_failure_mark(tmp_path, monkeypatch):
    """GH-977 edge: when the shared word is the route and the last session pick
    disappears, no word is named at all; the failure mark must go with it, so a
    later pick of that profile is ordered among equals, not behind a ghost."""
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    w.edge("gateway", 500)
    m.INFERENCE.write_text("route\n")
    m.WANTED.write_text("\n")
    m.SESSION_WORDS.mkdir(parents=True, exist_ok=True)
    (m.SESSION_WORDS / "cse_a").write_text("gone\n")
    sw = m.Switcher()
    sw.reload("")
    sw.tend(0)
    w.finish(w.children[0], rc_=1)
    sw.tend(1)                                   # the failure is recorded
    assert sw.failed == {"gone": 1}
    (m.SESSION_WORDS / "cse_a").unlink()         # the last pick is gone: no word is named
    sw.tend(3)
    assert sw.failed == {}


def test_bridge_refusal_parks_a_word_for_an_hour_and_says_it_once(tmp_path, monkeypatch, capsys):
    """GH-1813: a session word naming a profile whose bridge cannot start was
    re-handed on every tick, a --switch --rehand child every backoff forever.
    The supervisor now asks the core before dispatching it, parks it, and says
    why once instead of bringing the same doomed child up for an hour."""
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    w.edge("gateway", 500)
    m.INFERENCE.write_text("route\n")
    m.WANTED.write_text("\n")
    m.SESSION_WORDS.mkdir(parents=True, exist_ok=True)
    (m.SESSION_WORDS / "cse_a").write_text("agy\n")
    why = "no auth directory for 'agy' — run: ccmorph login agy"
    refusal = {"agy": why}
    monkeypatch.setattr(m, "provider_start_refusal", lambda word: refusal.get(word, ""), raising=False)
    sw = m.Switcher()
    sw.reload("")
    capsys.readouterr()                               # setup log is not the park line
    for t in range(0, 3601, 30):                      # one simulated hour, half-minute ticks
        sw.tend(t)
        if w.children and w.children[-1].rc is None:
            w.finish(w.children[-1], rc_=1)           # a real refused switch fails too
    out = capsys.readouterr().out
    assert w.children == []                           # not one doomed --rehand child
    assert sw.refused == {"agy": why}
    said = [line for line in out.splitlines() if "agy" in line]
    assert len(said) == 1 and "cannot start" in said[0] and why in said[0]


def test_bridge_refusal_does_not_starve_an_allowed_word(tmp_path, monkeypatch, capsys):
    """GH-1813: a refused word is parked, not in charge: another session's word
    is still dispatched, held, and re-handed after a proxy restart."""
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    w.edge("gateway", 500)
    m.INFERENCE.write_text("route\n")
    m.WANTED.write_text("\n")
    m.SESSION_WORDS.mkdir(parents=True, exist_ok=True)
    (m.SESSION_WORDS / "cse_a").write_text("agy\n")
    (m.SESSION_WORDS / "cse_b").write_text("kimi\n")
    why = "no auth directory for 'agy' — run: ccmorph login agy"
    refusal = {"agy": why}
    monkeypatch.setattr(m, "provider_start_refusal", lambda word: refusal.get(word, ""), raising=False)
    sw = m.Switcher()
    sw.reload("")
    capsys.readouterr()
    sw.tend(0)
    assert [c.word for c in w.children] == ["kimi"] and w.children[0].rehand
    w.finish(w.children[0])
    sw.tend(1)
    assert len(w.children) == 1 and sw.refused == {"agy": why}
    w.proxy_restart(500)                              # agy is still refused; kimi still needs its endpoint
    sw.tend(2)
    assert [c.word for c in w.children] == ["kimi", "kimi"]
    w.finish(w.children[1])
    for t in range(3, 8):
        sw.tend(t)
    out = capsys.readouterr().out
    assert [c.word for c in w.children] == ["kimi", "kimi"]
    assert out.count("agy cannot start") == 1         # consulted every tick, said once


def test_bridge_refusal_retries_only_after_the_refusal_clears(tmp_path, monkeypatch, capsys):
    """GH-1813: a parked word stays parked while the refusal stands and is tried
    again on the tick after it clears (a login)."""
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    w.edge("gateway", 500)
    m.INFERENCE.write_text("route\n")
    m.WANTED.write_text("\n")
    m.SESSION_WORDS.mkdir(parents=True, exist_ok=True)
    (m.SESSION_WORDS / "cse_a").write_text("agy\n")
    why = "no auth directory for 'agy' — run: ccmorph login agy"
    refusal = {"agy": why}
    monkeypatch.setattr(m, "provider_start_refusal", lambda word: refusal.get(word, ""), raising=False)
    sw = m.Switcher()
    sw.reload("")
    sw.tend(0)
    for t in range(1, 5):
        sw.tend(t)
    assert w.children == [] and sw.refused == {"agy": why}
    refusal.clear()                                   # ccmorph login agy made the bridge startable
    sw.tend(5)
    assert [c.word for c in w.children] == ["agy"]
    assert w.children[0].rehand and sw.refused == {}
    w.finish(w.children[0])
    for t in range(6, 10):
        sw.tend(t)
    assert [c.word for c in w.children] == ["agy"]    # held: not handed again


def test_bridge_refusal_re_evaluates_the_words_when_the_word_set_changes(tmp_path, monkeypatch, capsys):
    """GH-1813: a session word change re-evaluates every word against the current
    refusal; the refused word stays parked while a new word is served, and its
    mark is dropped when no session names it any more."""
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    w.edge("gateway", 500)
    m.INFERENCE.write_text("route\n")
    m.WANTED.write_text("\n")
    m.SESSION_WORDS.mkdir(parents=True, exist_ok=True)
    (m.SESSION_WORDS / "cse_a").write_text("agy\n")
    (m.SESSION_WORDS / "cse_b").write_text("kimi\n")
    why = "no auth directory for 'agy' — run: ccmorph login agy"
    refusal = {"agy": why}
    monkeypatch.setattr(m, "provider_start_refusal", lambda word: refusal.get(word, ""), raising=False)
    sw = m.Switcher()
    sw.reload("")
    sw.tend(0)
    assert [c.word for c in w.children] == ["kimi"]
    w.finish(w.children[0])
    sw.tend(1)
    (m.SESSION_WORDS / "cse_c").write_text("codex\n")  # new word: agy is still refused
    sw.tend(2)
    assert [c.word for c in w.children] == ["kimi", "codex"]
    w.finish(w.children[1])
    sw.tend(3)
    assert [c.word for c in w.children] == ["kimi", "codex"] and sw.refused == {"agy": why}
    (m.SESSION_WORDS / "cse_a").write_text("kimi\n")   # agy is named no more: its mark goes
    sw.tend(4)
    assert sw.refused == {} and [c.word for c in w.children] == ["kimi", "codex"]
    (m.SESSION_WORDS / "cse_a").write_text("agy\n")    # named again, still refused: parked again
    sw.tend(5)
    assert sw.refused == {"agy": why} and [c.word for c in w.children] == ["kimi", "codex"]
    for name in ("cse_a", "cse_b", "cse_c"):           # no word at all: no refusal kept
        (m.SESSION_WORDS / name).unlink()
    sw.tend(6)
    assert sw.refused == {} and [c.word for c in w.children] == ["kimi", "codex"]


def test_bridge_refusal_core_unavailable_is_not_a_refusal(tmp_path, monkeypatch, capsys):
    """GH-1813: a core that cannot be asked is unknown (None), not a successful
    empty answer; it must not be read as a refusal of every word, and the failed
    question is said once per word."""
    m = load()

    def unavailable(*args, **kw):
        raise m.CoreUnavailable("core is not there")

    real = m.core_line
    monkeypatch.setattr(m, "core_line", unavailable)
    assert m.provider_start_refusal("agy") is None
    assert m.provider_start_refusal("agy") is None
    assert capsys.readouterr().out.count("cannot ask whether agy can start") == 1
    monkeypatch.setattr(m, "core_line", lambda *a, **kw: "")   # the core answered again
    assert m.provider_start_refusal("agy") == ""
    monkeypatch.setattr(m, "core_line", unavailable)
    assert m.provider_start_refusal("agy") is None             # a later outage is said once more
    assert capsys.readouterr().out.count("cannot ask whether agy can start") == 1
    monkeypatch.setattr(m, "core_line", real)                  # any non-zero exit is unknown too
    fake = tmp_path / "ccmorph-core"
    fake.write_text("#!/bin/sh\nexit 1\n")
    fake.chmod(0o755)
    monkeypatch.setattr(m, "CORE", fake)
    assert m.provider_start_refusal("agy") is None


def test_bridge_refusal_failed_query_does_not_clear_a_known_refusal(tmp_path, monkeypatch, capsys):
    """GH-1813: a failed refusal query is not evidence that the refusal cleared.
    A word already parked stays parked while the core cannot be asked, is not
    said again, and is handed only once the core answers that it may start."""
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    w.edge("gateway", 500)
    m.INFERENCE.write_text("route\n")
    m.WANTED.write_text("\n")
    m.SESSION_WORDS.mkdir(parents=True, exist_ok=True)
    (m.SESSION_WORDS / "cse_a").write_text("agy\n")
    why = "no auth directory for 'agy' — run: ccmorph login agy"
    answer = [why]

    def ask(*args, **kw):
        if isinstance(answer[0], BaseException):
            raise answer[0]
        return answer[0]

    monkeypatch.setattr(m, "core_line", ask)
    sw = m.Switcher()
    sw.reload("")
    capsys.readouterr()
    sw.tend(0)
    assert w.children == [] and sw.refused == {"agy": why}
    capsys.readouterr()                               # the first park line is not this tick's
    answer[0] = m.CoreUnavailable("refusal query timed out")
    sw.tend(1)
    assert w.children == [] and sw.refused == {"agy": why}
    out = capsys.readouterr().out
    assert out.count("agy cannot start") == 0
    assert out.count("cannot ask whether agy can start") == 1
    answer[0] = ""                                    # login made the bridge startable
    sw.tend(2)
    assert [c.word for c in w.children] == ["agy"] and sw.refused == {}
    w.finish(w.children[0])
    sw.tend(3)
    assert [c.word for c in w.children] == ["agy"] and sw.refused == {}


def test_bridge_refusal_unavailable_core_does_not_park_every_word(tmp_path, monkeypatch, capsys):
    """GH-1813: when the core cannot be asked the ordinary bring-up still runs
    for every word; a real failure just gets its ordinary backoff, not a park."""
    m = load()
    w = _switcher(m, monkeypatch, tmp_path)
    w.edge("gateway", 500)
    m.INFERENCE.write_text("route\n")
    m.WANTED.write_text("\n")
    m.SESSION_WORDS.mkdir(parents=True, exist_ok=True)
    (m.SESSION_WORDS / "cse_a").write_text("agy\n")
    (m.SESSION_WORDS / "cse_b").write_text("kimi\n")

    def unavailable(*args, **kw):
        raise m.CoreUnavailable("core is not there")

    monkeypatch.setattr(m, "core_line", unavailable)
    sw = m.Switcher()
    sw.reload("")
    capsys.readouterr()
    sw.tend(0)
    assert [c.word for c in w.children] == ["agy"] and sw.refused == {}
    w.finish(w.children[0], rc_=1)
    sw.tend(1)
    sw.tend(3)
    assert [c.word for c in w.children] == ["agy", "kimi"]
    out = capsys.readouterr().out
    assert out.count("cannot ask whether agy can start") == 1
    assert out.count("cannot ask whether kimi can start") == 1


def test_bridge_refusal_asks_the_real_core_and_retries_after_login(tmp_path, monkeypatch, capsys):
    """GH-1813 end to end: the supervisor asks the built core's rc-bridge-refusal
    (the launch's own bridgeRefusal words), parks a provider profile without an
    auth directory, and hands it once the directory exists."""
    m = load()
    if not m.CORE.exists():
        pytest.skip(f"{m.CORE} is not built: run `make shim` first")
    state = m.STATE_ROOT
    state.mkdir(parents=True, exist_ok=True)
    (state / "agy.conf").write_text("type=provider\nprovider=antigravity\n")
    bin_dir = tmp_path / "bin"
    bin_dir.mkdir()
    cliproxy = bin_dir / "cliproxyapi"
    cliproxy.write_text("#!/bin/sh\nexit 0\n")
    cliproxy.chmod(0o755)
    monkeypatch.setenv("PATH", str(bin_dir))
    w = _switcher(m, monkeypatch, tmp_path)
    w.edge("gateway", 500)
    m.INFERENCE.write_text("route\n")
    m.WANTED.write_text("\n")
    m.SESSION_WORDS.mkdir(parents=True, exist_ok=True)
    (m.SESSION_WORDS / "cse_a").write_text("agy\n")
    sw = m.Switcher()
    sw.reload("")
    capsys.readouterr()
    sw.tend(0)
    why = "no auth directory for 'agy' — run: ccmorph login agy"
    assert w.children == [] and sw.refused == {"agy": why}
    sw.tend(1)
    out = capsys.readouterr().out
    assert w.children == [] and out.count("agy cannot start") == 1
    (state / "auth" / "agy").mkdir(parents=True)      # ccmorph login agy
    sw.tend(2)
    assert [c.word for c in w.children] == ["agy"]
    w.finish(w.children[0])
    for t in range(3, 6):
        sw.tend(t)
    assert [c.word for c in w.children] == ["agy"] and sw.refused == {}


def _two_account_profiles(state_dir: Path) -> None:
    """Two Claude account profiles on the machine: the state under which the
    one-shot `default_account()` refuses, and a refusal there is SystemExit."""
    state_dir.mkdir(parents=True, exist_ok=True)
    for name in ("acct1", "acct2"):
        (state_dir / f"{name}.conf").write_text(f"type=sub\nemail={name}@example.invalid\n")


@pytest.mark.parametrize("mapping, named, hosted", [
    pytest.param("inference=acct1", True, True, id="ambiguous-account-issue-596"),
    pytest.param("# inference=acct1", False, False, id="comment-mentions-inference-issue-596"),
])
def test_a_config_reload_never_dies_on_account_resolution(tmp_path, monkeypatch, capsys,
                                                          mapping, named, hosted):
    """Two Claude account profiles made every config reload kill the supervisor:
    the reload branch called `default_account()`, a one-shot CLI helper whose
    refusal prints for a human holding a terminal and exits the process, and
    launchd's next start only deferred the same crash to the next edit (GH-596,
    a5b5339's branch). The old trigger was the substring `inference=` anywhere
    in the text, so a comment merely mentioning it resolved accounts too. Now
    resolution happens only for a real mapping and never by dying: an ambiguous
    account is no account match, so the word is brought up as a profile -- where
    `ccmorph-rc --switch` refuses into switch.log, not into the supervisor --
    and the ambiguity itself is named once in the supervisor's log."""
    m = load()
    repo = tmp_path / "repo"
    repo.mkdir()
    _two_account_profiles(tmp_path / "state")
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gateway\n{repo}\n{mapping}\n")
    popens = []
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: popens.append(cmd) or FakeProc()))

    def start(self):
        self.proc, self.started = FakeProc(), m.time.time()
        if self.edge:
            _live_edge(m, self.route, 500)     # a bring-up waits for a live shared edge (#595)

    run_main(m, monkeypatch, tmp_path, cfg, start)
    out = capsys.readouterr().out
    assert ("no unique Claude account profile (acct1, acct2)" in out) is named
    assert (len(popens) == 1) is hosted
    if hosted:
        assert popens[0] == [str(m.HERE / "ccmorph-rc"), "acct1", "--switch"]
    else:     # a comment is no mapping: nothing resolved, the route word stands
        assert (tmp_path / "state" / "profiles" / ".rc-bridge" / "inference").read_text() == "route\n"


def test_a_signed_out_session_report_never_dies_on_account_resolution(tmp_path, monkeypatch, capsys):
    """Two Claude account profiles turned the signed-out 401 report into a crash
    loop: host_sessions() named the account in its fix line with default_account(),
    a one-shot CLI helper whose refusal exits the process, and the refusal is a
    SystemExit raised inside the very `except LOGIN_ERRORS` handler that caught the
    401, so it escaped the supervisor at every active check -- and since the flag
    landed after the log line, launchd's next start met the same crash (GH-805,
    the shape #596 recorded for the reload branch). The report must stand on its
    own: a fix line that names no account when none can be named, and the
    once-per-episode flag landing with it."""
    m = load()
    _two_account_profiles(tmp_path / "state")   # the real default_account() now refuses: SystemExit
    login = {"expiresAt": 0, "accessToken": "expired"}   # signed out: no refreshToken
    monkeypatch.setattr(m, "account_login", lambda: login)
    monkeypatch.setattr(m, "host_envs", lambda folders: {"env": "repo"})

    def unauthorized(token, status):
        raise m.urllib.error.HTTPError("url", 401, "Unauthorized", None, None)
    monkeypatch.setattr(m, "sessions", unauthorized)

    assert m.host_sessions(["repo"], "active") == ("", [])
    out = capsys.readouterr().out
    assert "active session check failed: HTTP Error 401: Unauthorized; fix: ccmorph login" in out
    assert m.host_sessions(["repo"], "active") == ("", [])   # once per episode
    assert "session check failed" not in capsys.readouterr().out


def test_account_name_resolves_one_profile_and_degrades_on_zero_or_several(monkeypatch, capsys):
    """GH-807: the supervisor's one account-name resolution, in inference_account's
    shape. One candidate names the account; zero is a silent no-op; several are no
    account at all, and the operator gets ONE line naming them per episode -- the
    hot paths that resolve this run every recovery cycle, so a line per call would
    bury the log it exists to reach."""
    m = load()
    candidates = [["acct"]]
    monkeypatch.setattr(m, "rc_module",
                        lambda: SimpleNamespace(account_candidates=lambda: candidates[0]))
    assert m.account_name() == "acct"
    assert capsys.readouterr().out == ""
    candidates[0] = []                     # nothing to pass --as yet: no line either
    assert m.account_name() == ""
    assert capsys.readouterr().out == ""
    candidates[0] = ["acct1", "acct2"]
    assert m.account_name() == ""
    out = capsys.readouterr().out
    assert out.count("no unique Claude account profile (acct1, acct2)") == 1
    assert m.account_name() == ""          # the same episode: one line, no more
    assert capsys.readouterr().out == ""
    candidates[0] = ["acct1", "acct2", "acct3"]   # a new set is a new episode
    assert m.account_name() == ""
    assert "no unique Claude account profile (acct1, acct2, acct3)" in capsys.readouterr().out


def test_inference_and_the_login_resolution_share_one_ambiguity_notice(tmp_path, capsys):
    """GH-807 merge-gate finding: inference_account() enumerated the candidates
    and logged its own ambiguity line, while account_name() did it again with a
    separate episode state -- so one episode that resolved an `inference=`
    mapping and then the login account produced two ambiguity notices. The
    reload's resolution now goes through account_name(), sharing both the
    resolution and the once-per-episode line, in either order."""
    _two_account_profiles(tmp_path / "state")
    m = load()
    assert m.inference_account("inference=acct1\n") == ""
    assert m.account_name() == ""
    notices = [line for line in capsys.readouterr().out.splitlines() if "acct1, acct2" in line]
    assert len(notices) == 1, notices
    m = load()                              # the other order shares the same episode too
    assert m.account_name() == ""
    assert m.inference_account("inference=acct1\n") == ""
    notices = [line for line in capsys.readouterr().out.splitlines() if "acct1, acct2" in line]
    assert len(notices) == 1, notices


def test_two_account_profiles_still_report_a_signed_out_login(tmp_path, monkeypatch, capsys):
    """GH-807, first #805 sibling: with two Claude account profiles the signed-out
    report called the one-shot account helper under `except LOGIN_ERRORS`, which
    swallowed its SystemExit -- no line, no flag, every retry silent forever. The
    fix must log the signed-out line (naming no account, since none can be named),
    set signed_out_reported, and still name the candidates once through the shared
    resolution."""
    m = load()
    _two_account_profiles(tmp_path / "state")
    login = {"expiresAt": 0, "accessToken": "expired"}   # signed out: no refreshToken
    monkeypatch.setattr(m, "account_login", lambda: login)
    clock = m.Clock()
    m.keep_login_fresh(clock, 0.0)
    out = capsys.readouterr().out
    assert out.count("no unique Claude account profile (acct1, acct2)") == 1
    assert "is signed out; fix: ccmorph login" in out
    assert m.signed_out_reported is True
    m.keep_login_fresh(clock, m.RECOVER_EVERY)     # the episode is reported once
    assert "signed out" not in capsys.readouterr().out


def test_two_account_profiles_still_retry_the_login_refresh(tmp_path, monkeypatch, capsys):
    """GH-807, second #805 sibling: with two Claude account profiles the refresh
    target's resolve raised the one-shot helper's SystemExit before Popen, and the
    guard swallowed it -- no line, no refresh, and nothing said why. Inside the
    refresh window the refusal must land once naming the candidates, no turn may
    start, and the next recovery cycle must read the login again rather than
    starve forever."""
    m = load()
    _two_account_profiles(tmp_path / "state")
    reads = []
    monkeypatch.setattr(m, "time", _ScriptedTime(m.time, [1000.0], m.time.sleep))

    def login():
        reads.append(1)
        return {"expiresAt": 1_300_000.0, "refreshToken": "refresh"}   # 300 s left
    monkeypatch.setattr(m, "account_login", login)
    runs = []
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda *a, **kw: runs.append(a) or pytest.fail(
        "no refresh turn can run without a nameable account")))
    clock = m.Clock()
    m.keep_login_fresh(clock, 0.0)
    out = capsys.readouterr().out
    assert out.count("no unique Claude account profile (acct1, acct2)") == 1
    assert runs == []
    assert clock.last_refresh == float("-inf")     # no refresh was marked as attempted
    m.keep_login_fresh(clock, m.RECOVER_EVERY)
    assert len(reads) == 2                         # retried on the next cycle
    assert capsys.readouterr().out == ""           # one refusal line per episode


def test_no_unique_account_profile_is_a_readable_cause_at_every_keychain_reader(
        tmp_path, monkeypatch, capsys):
    """GH-807: keychain_service() resolved through the one-shot helper, so with two
    account profiles its refusal surfaced at four sites as the bare `1` of
    SystemExit's str. The cause must name the candidates, and each site must print
    it instead of `failed: 1`."""
    m = load()
    _two_account_profiles(tmp_path / "state")
    with pytest.raises(ValueError) as raised:
        m.keychain_service()
    assert "no unique Claude account profile (acct1, acct2)" in str(raised.value)
    monkeypatch.setattr(m, "host_envs", lambda folders: {"env": "repo"})

    class Host:
        edge = False
        proc = object()                # running here, so restart_logged_out checks it
        folder = "repo"

        def lost_login(self):
            return "No access token for session fetch"

        def mark_logs(self):
            pass

    m.host_sessions(["repo"], "active")
    m.restart_logged_out({"repo": Host()}, 0.0)
    m.purge_archived(["repo"], 0.0, 1.0)
    assert m.delete_host(Host()) is False
    out = capsys.readouterr().out
    cause = "no unique Claude account profile (acct1, acct2)"
    for prefix in ("active session check failed: ", "archived session purge failed: ",
                   "host not deleted: ", "account login is unreadable too ("):
        assert any(prefix in line and cause in line for line in out.splitlines()), prefix
    assert "failed: 1" not in out and "unreadable too (1)" not in out


def test_the_supervisor_never_calls_the_one_shot_account_helper():
    """GH-807 kind-level guard (#596's shape): ccmorph-rc-hosts is a long-lived
    supervisor, and the one-shot account helper refuses by exiting the process.
    A guard around such a call prevents the crash only -- it swallows the refusal's
    message and whatever work the caller was about to do. Every site resolves
    through account_name(), fed by account_candidates()."""
    source = SCRIPT.read_text()
    assert "default_account(" not in source, (
        "ccmorph-rc-hosts must not call default_account(): its refusal is a SystemExit "
        "that a surrounding guard swallows (GH-807). Resolve through account_name(), "
        "fed by rc_module().account_candidates().")


def test_a_first_config_with_inference_creates_its_switch_log(tmp_path, monkeypatch):
    """A fresh state dir whose first config carries `inference=<profile>` died
    FileNotFoundError on its first reload: the bring-up Popen's stderr opened
    LOGS/switch.log, but LOGS is created only inside Host.start, which runs
    later in the same tick -- the #419 comment already warns the mkdir sits
    past the early returns, and the reload branch walked into the same hole
    (GH-596). The supervisor must live, and the log it wants must be created
    on demand, mkdir first."""
    m = load()
    repo = tmp_path / "repo"
    repo.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gateway\n{repo}\ninference=oli\n")
    popens = []
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: popens.append(cmd) or FakeProc()))

    def start(self):
        self.proc, self.started = FakeProc(), m.time.time()
        if self.edge:
            _live_edge(m, self.route, 500)     # a bring-up waits for a live shared edge (#595)

    run_main(m, monkeypatch, tmp_path, cfg, start, logs=False)   # no host ever started: no LOGS
    assert popens == [[str(m.HERE / "ccmorph-rc"), "oli", "--switch"]]
    assert (tmp_path / "logs" / "switch.log").exists()


def test_two_concurrent_write_inference_callers_each_land_a_whole_word(tmp_path):
    """write_inference used one shared `<target>.tmp`, and both the supervisor
    and a manual `--switch` write STATE/inference: one writer's replace() could
    rename the other's half-written temp away (FileNotFoundError, the same
    uncaught path as the reload-death), or the two O_TRUNC writes could
    interleave into a torn word that inference_target silently reads as "route"
    (GH-596). Two writers through the real seam must each land a whole word and
    leave no temp behind. The loop count manufactures contention, not a timing
    bound: with unique temps every interleave satisfies these assertions."""
    from concurrent.futures import ThreadPoolExecutor
    mod = load()
    rc = mod.rc_module()
    path = tmp_path / "inference"
    errors = []

    def writer(word):
        for _ in range(200):
            try:
                rc.write_inference(word, path)
            except OSError as e:
                errors.append(e)

    with ThreadPoolExecutor(max_workers=2) as pool:
        list(pool.map(writer, ("firstword", "secondword")))
    assert errors == []
    assert path.read_text() in ("firstword\n", "secondword\n")
    assert [p.name for p in tmp_path.iterdir() if p != path] == []


def test_a_failed_write_inference_raises_its_own_error_and_leaves_no_temp(tmp_path, monkeypatch):
    """write_inference cleans a failed write up under `suppress(OSError)`, and
    ccmorph-rc never imported suppress: when os.replace failed, the cleanup
    itself raised NameError, which masked the real write failure and left
    `inference.<unique>.tmp` beside the switch file (GH-596, merge-gate
    finding). A failed write must re-raise its own OSError, remove its temp,
    and leave the previous word in place, so every proxy keeps reading the
    last whole word."""
    rc = load().rc_module()
    path = tmp_path / "bridge" / "inference"
    path.parent.mkdir()
    path.write_text("route\n")
    injected = OSError("injected: the disk is full")

    def refuse(src, dst):
        raise injected

    with monkeypatch.context() as mp:
        mp.setattr(os, "replace", refuse)
        with pytest.raises(OSError) as raised:
            rc.write_inference("account", path)
    assert raised.value is injected
    assert path.read_text() == "route\n"
    assert sorted(p.name for p in path.parent.iterdir()) == ["inference"]


@pytest.mark.skipif(os.geteuid() == 0, reason="root writes into a mode-0500 directory")
def test_a_refused_inference_word_does_not_take_the_supervisor_down(tmp_path, monkeypatch, capsys):
    """GH-845: the reload branch called rc_module().write_inference() outside
    every guard, and write_inference re-raises the OSError its cleanup cannot
    swallow (pinned at #596). A full disk or a read-only `.rc-bridge/` therefore
    ended main(), and launchd restarted the supervisor into the same crash. The
    failure is one log line naming the cause, the tick continues, and the word
    is retried on a later tick until the bridge takes it."""
    m = load()
    repo = tmp_path / "repo"
    repo.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gateway\n{repo}\n")     # no inference= line: the word is route
    bridge = tmp_path / "bridge"
    bridge.mkdir()
    bridge.chmod(0o500)                            # the bridge dir refuses every write
    monkeypatch.setattr(m, "INFERENCE", bridge / "inference")

    def start(self):
        self.proc, self.started = FakeProc(), m.time.time()

    ticks = [0]
    def sleep(_):
        ticks[0] += 1
        if ticks[0] == 2:
            bridge.chmod(0o700)                    # the operator repairs the bridge dir
        if ticks[0] > 4:
            raise SystemExit

    run_main(m, monkeypatch, tmp_path, cfg, start, sleep=sleep)
    out = capsys.readouterr().out
    assert out.count("inference route: not applied") == 1   # retried without a line per tick
    assert "Permission denied" in out
    assert (bridge / "inference").read_text() == "route\n"  # the retry landed the word


def test_a_missing_switch_launcher_does_not_take_the_supervisor_down(tmp_path, monkeypatch, capsys):
    """GH-845, fresh-start shape (merge-gate finding): the reload resolves the
    inference word through account_candidates(), which imports HERE/ccmorph-rc.
    A launchd restart of a partial install therefore raised FileNotFoundError
    before the bring-up guard could run, and the first tick never finished. The
    resolution is retried every tick; once the launcher returns, the same tick
    resolves the word and brings the profile up."""
    m = load()
    repo = tmp_path / "repo"
    repo.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gateway\n{repo}\ninference=oli\n")
    real_here, real_edge_ready = m.HERE, m.edge_ready
    addons = tmp_path / "addons"                   # no ccmorph-rc beside the script
    monkeypatch.setattr(m, "HERE", addons)
    popens = []
    ticks = [0]
    def sleep(_):
        ticks[0] += 1
        if ticks[0] == 3:                          # the launcher returns after two more ticks
            monkeypatch.setattr(m, "HERE", real_here)
            monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: popens.append(cmd) or FakeProc()))
            monkeypatch.setattr(m, "edge_ready", lambda route: True)   # the fake edge, now readable
        if ticks[0] > 5:
            raise SystemExit

    def start(self):
        self.proc, self.started = FakeProc(), m.time.time()
        if self.edge:
            _live_edge(m, self.route, 500)     # a bring-up waits for a live shared edge (#595)

    # The real edge_ready() runs too: it loads the same launcher module from HERE.
    run_main(m, monkeypatch, tmp_path, cfg, start, sleep=sleep, edge_ready=real_edge_ready)
    out = capsys.readouterr().out
    assert out.count("inference: cannot resolve the word") == 1   # retried without a line per tick
    assert out.count("gateway: cannot read its edge") == 1        # the same missing module, once
    assert str(addons / "ccmorph-rc") in out and "No such file or directory" in out
    assert popens == [[str(real_here / "ccmorph-rc"), "oli", "--switch"]]   # the retry brought it up


def test_a_missing_switch_launcher_at_bring_up_is_logged_and_retried(tmp_path, monkeypatch, capsys):
    """GH-845, the running supervisor's shape (merge-gate finding): the launcher
    module is already loaded, so the word resolves and the --switch Popen is the
    site that meets the missing binary. It is guarded, logged once with the cause
    and retried; the test fails if the handler re-raises its FileNotFoundError,
    which the fresh-start test above cannot see because its Popen is only reached
    after HERE is restored."""
    m = load()
    repo = tmp_path / "repo"
    repo.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gateway\n{repo}\ninference=oli\n")
    (tmp_path / "logs").mkdir()
    switch = tmp_path / "logs" / "switch.log"
    switch.write_text("old\n")
    before = os.stat(switch).st_mtime - 2 * 86400  # inside the week: the boot sweep keeps it
    os.utime(switch, (before, before))
    real_here = m.HERE
    m.rc_module()                                  # loaded once per run; only the binary goes missing
    addons = tmp_path / "addons"                   # no ccmorph-rc beside the script
    monkeypatch.setattr(m, "HERE", addons)
    popens = []
    ticks = [0]
    refused_mtime = []
    def sleep(_):
        ticks[0] += 1
        if ticks[0] == 3:                          # the launcher returns after two more tries
            refused_mtime.append(os.stat(switch).st_mtime)
            monkeypatch.setattr(m, "HERE", real_here)
            monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: popens.append(cmd) or FakeProc()))
        if ticks[0] > 5:
            raise SystemExit

    def start(self):
        self.proc, self.started = FakeProc(), m.time.time()
        if self.edge:
            _live_edge(m, self.route, 500)     # a bring-up waits for a live shared edge (#595)

    run_main(m, monkeypatch, tmp_path, cfg, start, sleep=sleep)
    out = capsys.readouterr().out
    assert out.count("inference oli: not applied") == 1   # retried without a line per tick
    assert str(addons / "ccmorph-rc") in out and "No such file or directory" in out
    assert popens == [[str(real_here / "ccmorph-rc"), "oli", "--switch"]]   # the retry brought it up
    # #758: the refused launches started no writer, so they left switch.log's age
    # alone for the sweep; only the launch that ran stamped it
    assert refused_mtime == [before]
    assert os.stat(switch).st_mtime > before + 86400


@pytest.mark.skipif(os.geteuid() == 0, reason="root writes into a mode-0500 directory")
def test_a_read_only_bridge_does_not_end_the_tick_at_host_start(tmp_path, monkeypatch, capsys):
    """GH-845, merge-gate finding: guarding the inference write was not enough
    on a read-only `.rc-bridge/`. The same tick's Host.start() created
    `.rc-bridge/logs` and let PermissionError escape tend(), so no later tick
    retried and launchd restarted the supervisor into the same crash. The start
    is guarded where tend() calls it: one log line names the cause, the tick
    continues, and the retries land both the word and the edge start once the
    bridge is writable. The real Host.start() runs here: the refusal happens
    before any launcher is exec'd."""
    m = load()
    bridge = tmp_path / "state" / "profiles" / ".rc-bridge"   # the real LOGS/EDGES home
    bridge.mkdir(parents=True)
    repo = tmp_path / "repo"
    repo.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gateway\n{repo}\n")
    monkeypatch.setattr(m, "read_profile_tiers", lambda route: {}, raising=False)
    monkeypatch.setattr(m, "BACKOFF_MIN", 0)       # every tick may retry, no clock to wait on
    popens = []
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: popens.append(cmd) or FakeProc()))
    ticks = [0]
    def sleep(_):
        ticks[0] += 1
        if ticks[0] == 2:
            bridge.chmod(0o700)                    # the operator repairs the bridge
        if ticks[0] > 4:
            raise SystemExit
    monkeypatch.setattr(m, "time", _ScriptedTime(m.time, None, sleep))
    bridge.chmod(0o500)
    try:
        with pytest.raises(SystemExit):
            m.main(["--config", str(cfg)])
        out = capsys.readouterr().out
        assert out.count("inference route: not applied") == 1     # the reload's write refused
        assert out.count(f"{bridge}: cannot start") == 1          # the edge's LOGS mkdir refused
        assert "Permission denied" in out
        assert (bridge / "inference").read_text() == "route\n"    # both retried after the repair
        assert "started via gateway" in out                      # the edge's start got through
        assert popens and popens[-1][-1] == "--edge"
    finally:
        bridge.chmod(0o700)


@pytest.mark.parametrize("damage", [
    pytest.param("mode-000", id="mode-000-conf"),
    pytest.param("invalid-utf8", id="undecodable-conf"),
])
def test_an_unreadable_profile_conf_does_not_take_the_supervisor_down(tmp_path, monkeypatch,
                                                                     capsys, damage):
    """GH-845, the #596 class one level down: the conf reader read every
    `*.conf` in the state root with no guard, so one unreadable (mode 000) or
    invalid-UTF-8 conf made account_candidates() raise at every config reload
    and launchd restarted the supervisor into the same crash. An unreadable
    conf is no field: the readable account still resolves, the reload writes
    its word, and the cause is named on stderr (merged into rc-hosts.log).

    The cause is the core's wording now, not this script's: the read is
    `ccmorph-core util rc-conf`. What the supervisor must do with it -- carry
    on, name the profile, resolve the readable account -- is unchanged."""
    if damage == "mode-000" and os.geteuid() == 0:
        pytest.skip("root reads a mode-0 file")
    m = load()
    state = tmp_path / "state"                     # the autouse CCMORPH_STATE_DIR
    state.mkdir()
    (state / "acct.conf").write_text("type=sub\nemail=acct@example.invalid\n")
    bad = state / "bad.conf"
    if damage == "mode-000":
        bad.write_text("type=sub\n")
        bad.chmod(0)
    else:
        bad.write_bytes(b"type=sub\n\xff\n")
    repo = tmp_path / "repo"
    repo.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gateway\n{repo}\ninference=acct\n")
    popens = []
    monkeypatch.setattr(m, "subprocess", ScriptedPopen(m.subprocess, lambda cmd, **kw: popens.append(cmd) or FakeProc()))

    def start(self):
        self.proc, self.started = FakeProc(), m.time.time()

    run_main(m, monkeypatch, tmp_path, cfg, start)
    err = capsys.readouterr().err
    assert "bad" in err                            # the damaged profile is named
    assert popens == []                            # acct resolved: the word is account, no bring-up
    assert (state / "profiles" / ".rc-bridge" / "inference").read_text() == "account\n"


def test_profile_fields_reads_an_unreadable_conf_as_no_field(tmp_path, capsys):
    """GH-845: profile_fields is the one reader of a profile's .conf, so the
    guard belongs there rather than at each caller. A conf that cannot be read
    (mode 000) or decoded is no field; a missing conf is still no field with no
    complaint, and a readable one still answers.

    The reader is the core's now (`ccmorph-core util rc-conf`, profile.Read),
    which is the launch's whole read rather than this script's old first-`key=`
    line: a conf the launch would refuse -- a CR, a duplicate key, an unknown
    key, a missing type -- is no field either, so the supervisor can no longer
    count a profile the launch would not run as an account.
    """
    rc = load().rc_module()                        # STATE_ROOT is the autouse state dir
    state = tmp_path / "state"
    state.mkdir()
    (state / "ok.conf").write_text("type=sub\nemail=acct@example.invalid\nmodel=m-1\n")
    bad = state / "badutf.conf"
    bad.write_bytes(b"type=sub\n\xff\n")
    mode0 = state / "mode0.conf"
    mode0.write_text("type=sub\n")
    if os.geteuid() != 0:                          # root reads a mode-0 file
        mode0.chmod(0)
    # A conf whose syntax the launch refuses, which the old reader read anyway.
    (state / "dup.conf").write_text("type=sub\ntype=apikey\n")

    assert rc.profile_fields("ok", "type")["type"] == "sub"
    assert rc.profile_fields("ok", "model")["model"] == "m-1"
    assert rc.profile_fields("ok", "type", "model") == {"type": "sub", "model": "m-1"}
    assert rc.profile_fields("missing", "type")["type"] == ""
    assert rc.profile_fields("badutf", "type")["type"] == ""
    assert rc.profile_fields("dup", "type")["type"] == ""
    if os.geteuid() != 0:
        assert rc.profile_fields("mode0", "type")["type"] == ""
    err = capsys.readouterr().err
    assert "badutf.conf" in err or "badutf" in err  # the cause reaches rc-hosts.log
    assert "dup" in err
    if os.geteuid() != 0:
        assert "mode0" in err
    assert "missing.conf" not in err               # absent is not a failure

    # A secret is never asked for and never answered, whatever is asked.
    (state / "key.conf").write_text("type=apikey\napi_key={{SECRET_vwe8qjd7m7bd}}")
    assert rc.profile_fields("key", "api_key") == {"api_key": ""}
    assert "SHOULD-NOT-APPEAR" not in capsys.readouterr().err


def test_the_session_list_names_each_sessions_own_word_and_drops_stale_ones(monkeypatch):
    """A phone control picks a profile per session from `--list-sessions`. A word whose
    session is archived and not running is removed; a failed fetch removes nothing."""
    m = load()
    m.SESSION_WORDS.mkdir(parents=True)
    (m.SESSION_WORDS / "cse_live").write_text("gpro\n")
    (m.SESSION_WORDS / "cse_gone").write_text("ds\n")
    (m.SESSION_WORDS / "cse_running").write_text("ds\n")
    monkeypatch.setattr(m, "account_name", lambda: "me")
    monkeypatch.setattr(m, "session_pid", lambda sid: 7 if sid == "cse_running" else None)
    monkeypatch.setattr(m, "host_sessions", lambda folders, status, envs=None: ("", []))
    assert m.list_sessions(["repo"]) is None
    assert sorted(p.name for p in m.SESSION_WORDS.iterdir()) == ["cse_gone", "cse_live", "cse_running"]
    found = [("repo", {"id": "cse_live", "title": "Fix it", "worker_status": "running",
                       "connection_status": "connected"}), ("repo", {"id": "cse_new"})]
    monkeypatch.setattr(m, "host_sessions", lambda folders, status, envs=None: ("tok", found))
    assert m.list_sessions(["repo"]) == {"account": "me", "sessions": [
        {"id": "cse_live", "title": "Fix it", "folder": "repo", "word": "gpro", "working": True, "connected": True},
        {"id": "cse_new", "title": "", "folder": "repo", "word": None, "working": False, "connected": False}]}
    assert sorted(p.name for p in m.SESSION_WORDS.iterdir()) == ["cse_live", "cse_running"]


def test_list_sessions_prints_only_json_and_asks_only_about_repo_hosts(tmp_path, monkeypatch, capsys):
    """Stark parses stdout: log() writes there too, so a line the fetch logs goes to
    stderr. A pinned conversation line is not a repo host and is not asked about."""
    import json
    m = load()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gw\n{tmp_path / 'a'}\n{tmp_path / 'b'} -- --session-id cse_pin\n")
    asked = []

    def fetch(folders, status, envs=None):
        asked.append(folders)
        m.log("active session check failed: once")
        return "tok", []
    monkeypatch.setattr(m, "host_sessions", fetch)
    monkeypatch.setattr(m, "account_name", lambda: "me")
    # This test is about stdout vs stderr and the pinned line alone: the scope
    # resolution (which asks the account profile) is another test's subject.
    monkeypatch.setattr(m, "list_envs", lambda folders: {})
    assert m.main(["--config", str(cfg), "--list-sessions"]) == 0
    out = capsys.readouterr()
    assert json.loads(out.out) == {"account": "me", "sessions": []}
    assert "check failed" in out.err
    assert asked == [[str(tmp_path / "a")]]


def _gh1202_load(tmp_path, monkeypatch):
    """A loaded ccmorph-rc-hosts with a state root whose path carries spaces, and
    a selected account whose config dir does too. Only the network, the account's
    token and the account/profile resolution are stubbed: the CLI list path, the
    pagination and the filesystem mapping are the real code (#1202)."""
    state = tmp_path / "state root with spaces"
    state.mkdir()
    monkeypatch.setenv("CCMORPH_STATE_DIR", str(state))
    m = load()
    account = tmp_path / "account dir with spaces"
    account.mkdir()
    monkeypatch.setattr(m, "account_name", lambda: "me")
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    monkeypatch.setattr(m.rc_module(), "profile_env",
                        lambda profile: {"CLAUDE_CONFIG_DIR": str(account)})
    return m, account


def _gh1202_saved(folder, env_id):
    """The folder's saved host row: what the last `ccmorph-rc` start wrote."""
    (folder / ".claude").mkdir(parents=True, exist_ok=True)
    (folder / ".claude" / "rc-host.json").write_text(json.dumps({"environmentId": env_id}))


def _gh1202_pointer(account, folder):
    """Where Claude keeps `folder`'s bridge pointer in `account`'s config.

    Spelled here rather than asked of the script: this fixture must describe the
    native path `keep_host()` has always used, not the helper the fix introduces."""
    return (Path(account) / "projects"
            / re.sub(r"[^A-Za-z0-9]", "-", str(Path(folder).resolve()))
            / "bridge-pointer.json")


def _gh1202_config(tmp_path, lines):
    """A config path whose own parent carries spaces."""
    cfg = tmp_path / "config folder with spaces" / "rc-hosts"
    cfg.parent.mkdir(parents=True)
    cfg.write_text("route=gw\n" + "".join(line + "\n" for line in lines))
    return cfg


def _gh1202_cursor(request):
    """The pagination cursor a list request carries, or None on the first page."""
    query = urllib.parse.parse_qs(urllib.parse.urlparse(request.full_url).query)
    return (query.get("cursor") or [None])[0]


@pytest.mark.parametrize("saved", ["absent", "obsolete"])
def test_gh_1202_a_new_registry_session_is_listed_on_the_next_refresh(
        tmp_path, monkeypatch, capsys, saved):
    """Catching-first: a session created after its host last started is live in
    the registry under the environment in Claude's fresh bridge pointer, while
    the folder's saved rc-host.json is absent or still names the previous
    registration. The first list after the registry exposes the row must contain
    its exact id and title -- no host restart, no saved-row refresh -- and every
    refresh starts its pass at page one again. Unrelated and other scopes stay
    out, and the account, folder, flags and existing pick keep their contract."""
    m, account = _gh1202_load(tmp_path, monkeypatch)
    folders = []
    for n in (1, 2, 3):
        folder = tmp_path / f"repo-{n}"
        folder.mkdir()
        _gh1202_saved(folder, f"env_existing_{n}")
        folders.append(folder)
    new = tmp_path / "load-balancer"
    new.mkdir()
    if saved == "obsolete":
        _gh1202_saved(new, "env_old")
    pinned = tmp_path / "pinned-only"
    pinned.mkdir()
    _gh1202_saved(pinned, "env_pinned")
    # The same folder slug in another profile's config dir is not this account's.
    foreign = _gh1202_pointer(tmp_path / "other account", new)
    foreign.parent.mkdir(parents=True)
    foreign.write_text(json.dumps({"environmentId": "env_foreign"}))
    cfg = _gh1202_config(tmp_path, [str(f) for f in folders]
                         + [str(new), f"{pinned} -- --session-id cse_pinned"])

    first_page = [
        {"id": "cse_one", "title": "One", "environment_id": "env_existing_1",
         "worker_status": "running", "connection_status": "connected"},
        {"id": "cse_two", "title": "Two", "environment_id": "env_existing_2"},
        {"id": "cse_three", "title": "Three", "environment_id": "env_existing_3"},
    ]
    extra = [
        {"id": "cse_unrelated", "title": "Unrelated", "environment_id": "env_unrelated"},
        {"id": "cse_foreign", "title": "Foreign", "environment_id": "env_foreign"},
        {"id": "cse_pinned", "title": "Pinned", "environment_id": "env_pinned"},
    ]
    created = {"yes": False}

    def answer(request):
        cursor = _gh1202_cursor(request)
        if cursor is None:
            rows, nxt = first_page, "p2"
        else:
            rows = list(extra)
            if created["yes"]:
                rows.append({"id": "cse_load_balancer", "title": "Load balancer",
                             "environment_id": "env_new", "worker_status": "idle",
                             "connection_status": "connected"})
                if saved == "obsolete":
                    # The row the saved row still points at; the fresh pointer wins.
                    rows.append({"id": "cse_old_incarnation", "title": "Old",
                                 "environment_id": "env_old"})
            nxt = None
        return ListAnswer(200, json.dumps({"data": rows, "next_cursor": nxt}).encode(),
                          "application/json")

    requests = serve_lists(m, monkeypatch, answer)
    m.SESSION_WORDS.mkdir(parents=True)
    (m.SESSION_WORDS / "cse_two").write_text("ds\n")

    assert m.main(["--config", str(cfg), "--list-sessions"]) == 0
    before = json.loads(capsys.readouterr().out)
    assert before["account"] == "me"
    assert [s["id"] for s in before["sessions"]] == ["cse_one", "cse_two", "cse_three"]
    assert before["sessions"][0]["working"] is True
    assert before["sessions"][0]["connected"] is True
    assert before["sessions"][1] == {
        "id": "cse_two", "title": "Two", "folder": str(folders[1]), "word": "ds",
        "working": False, "connected": False}
    assert len(requests) == 2
    assert [_gh1202_cursor(r) for r in requests] == [None, "p2"]

    # The native create: Claude publishes its fresh pointer; the registry's next
    # page carries the new row. The saved rc-host.json is never touched.
    pointer = _gh1202_pointer(account, new)
    pointer.parent.mkdir(parents=True)
    pointer.write_text(json.dumps({"environmentId": "env_new"}))
    created["yes"] = True
    seen = len(requests)

    assert m.main(["--config", str(cfg), "--list-sessions"]) == 0
    after = json.loads(capsys.readouterr().out)
    ids = [s["id"] for s in after["sessions"]]
    assert len(after["sessions"]) == 4, ids
    assert ids.count("cse_load_balancer") == 1
    entry = next(s for s in after["sessions"] if s["id"] == "cse_load_balancer")
    assert entry == {"id": "cse_load_balancer", "title": "Load balancer",
                     "folder": str(new), "word": None, "working": False,
                     "connected": True}
    if saved == "obsolete":
        assert "cse_old_incarnation" not in ids
    # One more refresh, from page one, not a cached or resumed pass.
    assert [_gh1202_cursor(r) for r in requests[seen:]] == [None, "p2"]
    assert len(requests) == seen + 2


@pytest.mark.parametrize("pointer_state", [
    "missing", "expired", "unreadable", "not-json", "not-an-object", "blank-id", "fresh"])
def test_gh_1202_only_a_live_pointer_id_overrides_the_saved_environment(
        tmp_path, monkeypatch, pointer_state):
    """The saved rc-host.json is the fallback, not the authority: a missing,
    expired, unreadable or malformed pointer leaves the saved mapping in scope,
    and only a readable, young pointer naming a nonempty string id replaces it."""
    m, account = _gh1202_load(tmp_path, monkeypatch)
    folder = tmp_path / "repo"
    folder.mkdir()
    _gh1202_saved(folder, "env_saved")
    pointer = _gh1202_pointer(account, folder)
    if pointer_state != "missing":
        pointer.parent.mkdir(parents=True)
    if pointer_state == "expired":
        pointer.write_text(json.dumps({"environmentId": "env_live"}))
        old = time.time() - m.rc_module().POINTER_TTL - 1
        os.utime(pointer, (old, old))
    elif pointer_state == "unreadable" and os.geteuid() != 0:
        pointer.write_text(json.dumps({"environmentId": "env_live"}))
        pointer.chmod(0)
    elif pointer_state == "not-json":
        pointer.write_text("{not json")
    elif pointer_state == "not-an-object":
        pointer.write_text(json.dumps(["env_live"]))
    elif pointer_state == "blank-id":
        pointer.write_text(json.dumps({"environmentId": ""}))
    elif pointer_state == "fresh":
        pointer.write_text(json.dumps({"environmentId": "env_live"}))
    expected = "env_live" if pointer_state == "fresh" else "env_saved"
    assert m.list_envs([str(folder)]) == {expected: str(folder)}


@pytest.mark.parametrize("bad_id", [["not", "a", "key"], {"not": "a key"}])
def test_gh_1202_an_unhashable_saved_id_is_no_scope_not_a_crash(
        tmp_path, monkeypatch, capsys, bad_id):
    """An array or object in rc-host.json's environmentId cannot key the
    environment map. The base host_envs() skips that row on the TypeError at
    insertion; a scoped refresh must keep that contract, not crash the feed."""
    m, account = _gh1202_load(tmp_path, monkeypatch)
    bad = tmp_path / "bad"
    bad.mkdir()
    _gh1202_saved(bad, bad_id)
    good = tmp_path / "good"
    good.mkdir()
    _gh1202_saved(good, "env_good")
    cfg = _gh1202_config(tmp_path, [str(bad), str(good)])
    serve_lists(m, monkeypatch, lambda req: ListAnswer(200, json.dumps({
        "data": [{"id": "cse_live", "environment_id": "env_good"}]}).encode(),
        "application/json"))
    assert m.list_envs([str(bad), str(good)]) == {"env_good": str(good)}
    assert m.main(["--config", str(cfg), "--list-sessions"]) == 0
    assert [s["id"] for s in json.loads(capsys.readouterr().out)["sessions"]] == ["cse_live"]


@pytest.mark.parametrize("failure", ["no-account", "unreadable-profile"])
def test_gh_1202_a_listing_whose_account_scope_cannot_be_read_fails_cleanly(
        tmp_path, monkeypatch, capsys, failure):
    """Resolving the live pointers needs the one account's config dir. When that
    cannot be named or read, the listing follows the existing failure contract:
    one line on stderr, exit 1, no JSON, and no stale pick removed."""
    m, account = _gh1202_load(tmp_path, monkeypatch)
    folder = tmp_path / "repo"
    folder.mkdir()
    _gh1202_saved(folder, "env_saved")
    cfg = _gh1202_config(tmp_path, [str(folder)])
    m.SESSION_WORDS.mkdir(parents=True)
    word = m.SESSION_WORDS / "cse_abandoned"
    word.write_text("ds\n")
    if failure == "no-account":
        monkeypatch.setattr(m, "account_name", lambda: "")

        def broken(profile):
            raise AssertionError("profile_env must not run without an account")
        monkeypatch.setattr(m.rc_module(), "profile_env", broken)
    else:
        def broken(profile):
            raise OSError("account config dir unreadable")
        monkeypatch.setattr(m.rc_module(), "profile_env", broken)
    requests = serve_lists(m, monkeypatch, lambda req: ListAnswer(
        200, json.dumps({"data": [{"id": "cse_live", "environment_id": "env_saved"}]}).encode(),
        "application/json"))

    assert m.main(["--config", str(cfg), "--list-sessions"]) == 1
    out = capsys.readouterr()
    assert out.out == ""
    assert "the sessions could not be read" in out.err
    assert requests == []              # never an unscoped or saved-only fallback
    assert word.exists()


def test_gh_1202_a_failed_registry_page_lists_nothing_and_removes_no_pick(
        tmp_path, monkeypatch, capsys):
    """A later page that cannot be read is the whole listing's failure: exit 1,
    no partial JSON, and no stale pick removed on an incomplete fetch."""
    m, account = _gh1202_load(tmp_path, monkeypatch)
    folder = tmp_path / "repo"
    folder.mkdir()
    _gh1202_saved(folder, "env_saved")
    cfg = _gh1202_config(tmp_path, [str(folder)])
    m.SESSION_WORDS.mkdir(parents=True)
    word = m.SESSION_WORDS / "cse_abandoned"
    word.write_text("ds\n")

    def answer(request):
        if _gh1202_cursor(request) is None:
            return ListAnswer(200, json.dumps({
                "data": [{"id": "cse_live", "environment_id": "env_saved"}],
                "next_cursor": "p2"}).encode(), "application/json")
        return ListAnswer(200, b"<html>not json</html>", "text/html")
    requests = serve_lists(m, monkeypatch, answer)

    assert m.main(["--config", str(cfg), "--list-sessions"]) == 1
    out = capsys.readouterr()
    assert out.out == ""
    assert "the sessions could not be read" in out.err
    assert [_gh1202_cursor(r) for r in requests] == [None, "p2"]
    assert word.exists()


def test_gh_1202_a_live_scope_keeps_picks_only_the_saved_scope_would_abandon(
        tmp_path, monkeypatch, capsys):
    """A pick is removed only when the scope read is the saved one. With a fresh
    pointer the effective map differs from rc-host.json, so an id absent under
    that scope is no proof its pick is gone; once the scopes agree, cleanup resumes."""
    m, account = _gh1202_load(tmp_path, monkeypatch)
    folder = tmp_path / "repo"
    folder.mkdir()
    _gh1202_saved(folder, "env_saved")
    pointer = _gh1202_pointer(account, folder)
    pointer.parent.mkdir(parents=True)
    pointer.write_text(json.dumps({"environmentId": "env_live"}))
    cfg = _gh1202_config(tmp_path, [str(folder)])
    m.SESSION_WORDS.mkdir(parents=True)
    word = m.SESSION_WORDS / "cse_abandoned"
    word.write_text("ds\n")
    monkeypatch.setattr(m, "session_pid", lambda sid: None)
    serve_lists(m, monkeypatch, lambda req: ListAnswer(200, json.dumps({
        "data": [{"id": "cse_live", "environment_id": "env_live"}]}).encode(),
        "application/json"))

    assert m.main(["--config", str(cfg), "--list-sessions"]) == 0
    assert json.loads(capsys.readouterr().out)["sessions"][0]["id"] == "cse_live"
    assert word.exists(), "an id absent under the pointer's scope is not proof of abandonment"

    pointer.unlink()                   # the effective map is now the saved one
    assert m.main(["--config", str(cfg), "--list-sessions"]) == 0
    assert json.loads(capsys.readouterr().out)["sessions"] == []
    assert not word.exists()


def test_gh_1202_listing_never_touches_the_bypass_launch(tmp_path, monkeypatch, capsys):
    """The power list is a read: it must not write the bypass settings file or
    start a host, so a listing cannot change the permission mode an opted-in
    host's launch carries (#1200's half, kept separate from this feed)."""
    m, account = _gh1202_load(tmp_path, monkeypatch)
    folder = tmp_path / "repo"
    folder.mkdir()
    _gh1202_saved(folder, "env_saved")
    cfg = _gh1202_config(tmp_path, ["permission=bypassPermissions", str(folder)])
    serve_lists(m, monkeypatch, lambda req: ListAnswer(200, json.dumps({
        "data": [{"id": "cse_live", "environment_id": "env_saved"}]}).encode(),
        "application/json"))
    assert m.main(["--config", str(cfg), "--list-sessions"]) == 0
    assert json.loads(capsys.readouterr().out)["sessions"][0]["id"] == "cse_live"
    assert not m.BYPASS_SETTINGS.exists()


class _CheckClock:
    """`time` as the bypass check sees it: a window that advances only on sleep."""

    def __init__(self):
        self.now = 0.0

    def monotonic(self):
        return self.now

    def sleep(self, seconds):
        self.now += seconds


_CHECK_LOG = "ctx.mode=bypassPermissions\npermissionDecisionMs=12\n"


def _bypass_scene(m, pid, sid, text=_CHECK_LOG, env="pass", write=True):
    """One fake child: its debug file, ps row, kernel argv and own environment."""
    debug = m.LOGS / f"repo.debug-{sid}.log"
    m.LOGS.mkdir(parents=True, exist_ok=True)
    if write:
        debug.write_text(text)
    row = m.PsRow(f"claude remote-control --debug-file={debug}", pid)
    argv = {pid: ["claude", f"--debug-file={debug}", "--session-id", sid,
                  "--sdk-url", "https://example.invalid/session"]}
    if env == "pass":
        env = {"HTTPS_PROXY": "http://127.0.0.1:9"}
    envs = {pid: env}
    return debug, row, argv, envs


def _check_run(m, monkeypatch, table, argv, envs, *args):
    monkeypatch.setattr(m, "process_table", table)
    monkeypatch.setattr(m, "proc_argv", lambda pid: argv.get(pid))
    monkeypatch.setattr(m, "proc_env", lambda pid: envs.get(pid))
    monkeypatch.setattr(m, "time", _CheckClock())
    return m.main(["--check-bypass", "--observe-seconds", "1", *args])


def _new_child_table(row, debug=None, text=_CHECK_LOG):
    """process_table() for a child created after entry: empty once, then it,
    with its debug file appearing only in the window."""
    calls = {"n": 0}

    def table():
        calls["n"] += 1
        if calls["n"] == 1:
            return []
        if debug is not None and not debug.exists():
            debug.write_text(text)
        return [row]
    return table


def test_check_bypass_a_new_child_that_bypasses_passes(tmp_path, monkeypatch, capsys):
    m = load()
    debug, row, argv, envs = _bypass_scene(m, 4242, "cse_new", write=False)
    assert _check_run(m, monkeypatch, _new_child_table(row, debug), argv, envs,
                      "--expect-new") == 0
    out = capsys.readouterr()
    assert "cse_new pid 4242: PASS" in out.out
    assert out.err == ""


@pytest.mark.parametrize("identity", ["claude", "other-program", "different-session"])
def test_gh_1202_bypass_verdict_requires_the_new_registry_child(
        monkeypatch, capsys, identity):
    m = load()
    debug, row, argv, envs = _bypass_scene(m, 4242, "cse_new", write=False)
    if identity == "other-program":
        argv[4242][0] = "python3"
    elif identity == "different-session":
        argv[4242][-3] = "cse_other"
    args = ["--expect-new"]
    if identity == "claude":
        args += ["--expect-session", "cse_new"]
    assert _check_run(m, monkeypatch, _new_child_table(row, debug), argv, envs, *args) == (
        0 if identity == "claude" else 1)
    assert ("cse_new pid 4242: PASS" in capsys.readouterr().out) == (identity == "claude")


@pytest.mark.parametrize("env,text,reason", [
    ({"HTTPS_PROXY": "http://127.0.0.1:9", "CLAUDE_CODE_BRIDGE_CHILD_HELD_TO_AUTO": "1"},
     _CHECK_LOG, "held to auto"),
    ({"PATH": "/bin"}, _CHECK_LOG, "HTTPS_PROXY missing"),
    (None, _CHECK_LOG, "environment unreadable"),
    ("pass", _CHECK_LOG + "permission_prompt\n", "permission prompt"),
    ("pass", _CHECK_LOG + 'control_request "can_use_tool"\n', "permission prompt"),
    ("pass", "ctx.mode=default\npermissionDecisionMs=12\n", "non-bypass mode"),
    ("pass", "permissionDecisionMs=12\n", "no mode line"),
    ("pass", "ctx.mode=bypassPermissions\n", "no decision sample"),
    ("pass", "ctx.mode=bypassPermissions\npermissionDecisionMs=100\n", "slow decision"),
    ("pass", "ctx.mode=bypassPermissions\npermissionDecisionMs=-1\n", "slow decision"),
])
def test_check_bypass_each_failed_verdict_names_a_fixed_reason(
        tmp_path, monkeypatch, capsys, env, text, reason):
    m = load()
    debug, row, argv, envs = _bypass_scene(m, 7, "cse_bad", text, env, write=False)
    assert _check_run(m, monkeypatch, _new_child_table(row, debug, text), argv, envs) == 1
    out = capsys.readouterr()
    assert "cse_bad pid 7: FAIL" in out.out
    assert reason in out.out


def test_check_bypass_no_child_fails(tmp_path, monkeypatch, capsys):
    m = load()
    assert _check_run(m, monkeypatch, lambda: [], {}, {}) == 1
    assert "no RC child was observed" in capsys.readouterr().err


def test_check_bypass_a_child_present_at_entry_is_not_new(tmp_path, monkeypatch, capsys):
    m = load()
    debug, row, argv, envs = _bypass_scene(m, 8, "cse_old")

    def table():
        table.calls += 1
        if table.calls == 2:                    # first look after the entry scan
            with debug.open("a") as f:
                f.write(_CHECK_LOG)
        return [row]
    table.calls = 0
    assert _check_run(m, monkeypatch, table, argv, envs, "--expect-new") == 1
    out = capsys.readouterr()
    assert "cse_old pid 8: PASS" in out.out
    assert "no new child passed" in out.err


def test_check_bypass_an_entry_child_without_fresh_bytes_fails(tmp_path, monkeypatch, capsys):
    m = load()
    debug, row, argv, envs = _bypass_scene(m, 9, "cse_old")
    assert _check_run(m, monkeypatch, lambda: [row], argv, envs) == 1
    assert "no fresh evidence" in capsys.readouterr().out


@pytest.mark.parametrize("damage,reason", [
    ("replace", "replaced"),
    ("truncate", "truncated"),
])
def test_check_bypass_damaged_evidence_fails_closed(
        tmp_path, monkeypatch, capsys, damage, reason):
    m = load()
    debug, row, argv, envs = _bypass_scene(m, 10, "cse_old")

    def table():
        table.calls += 1
        if table.calls == 2:
            if damage == "replace":
                replacement = debug.with_suffix(".replacement")
                replacement.write_text(_CHECK_LOG)
                os.replace(replacement, debug)
            else:
                debug.write_text("")
        return [row]
    table.calls = 0
    assert _check_run(m, monkeypatch, table, argv, envs) == 1
    assert reason in capsys.readouterr().out


def test_check_bypass_a_backlog_of_fresh_bytes_fails_closed(tmp_path, monkeypatch, capsys):
    m = load()
    debug, row, argv, envs = _bypass_scene(m, 11, "cse_old")
    monkeypatch.setattr(m, "CHECK_READ_CAP", 5)

    def table():
        table.calls += 1
        if table.calls == 2:
            with debug.open("a") as f:
                f.write("more than five bytes\n")
        return [row]
    table.calls = 0
    assert _check_run(m, monkeypatch, table, argv, envs) == 1
    assert "backlog" in capsys.readouterr().out


def test_check_bypass_an_unreadable_process_table_fails_closed(
        tmp_path, monkeypatch, capsys):
    m = load()
    assert _check_run(m, monkeypatch, lambda: None, {}, {}) == 1
    assert "process table could not be read" in capsys.readouterr().err


def test_check_bypass_an_unreadable_child_shaped_row_fails_closed(
        tmp_path, monkeypatch, capsys):
    m = load()
    m.LOGS.mkdir(parents=True)
    row = m.PsRow(f"claude remote-control --debug-file={m.LOGS}/repo.debug-cse_x.log", 77)
    assert _check_run(m, monkeypatch, lambda: [row], {}, {}) == 1
    assert "child-shaped process could not be read" in capsys.readouterr().err


def test_check_bypass_an_unreadable_host_row_is_not_a_child(
        tmp_path, monkeypatch, capsys):
    m = load()
    m.LOGS.mkdir(parents=True)
    row = m.PsRow(f"claude remote-control --debug-file={m.LOGS}/repo.debug.log", 78)
    assert _check_run(m, monkeypatch, lambda: [row], {}, {}) == 1
    out = capsys.readouterr()
    assert "no RC child was observed" in out.err
    assert "child-shaped" not in out.err


def test_check_bypass_a_window_lost_midway_fails_closed(tmp_path, monkeypatch, capsys):
    m = load()
    debug, row, argv, envs = _bypass_scene(m, 12, "cse_new")

    def table():
        table.calls += 1
        return [] if table.calls == 1 else (None if table.calls == 3 else [row])
    table.calls = 0
    assert _check_run(m, monkeypatch, table, argv, envs) == 1
    assert "during the window" in capsys.readouterr().err


def test_check_bypass_expect_session_accepts_the_same_id_body(tmp_path, monkeypatch, capsys):
    m = load()
    debug, row, argv, envs = _bypass_scene(m, 13, "cse_known")

    def table():
        table.calls += 1
        if table.calls == 1:
            return []
        if table.calls == 2:
            with debug.open("a") as f:
                f.write(_CHECK_LOG)
        return [row]
    table.calls = 0
    assert _check_run(m, monkeypatch, table, argv, envs,
                      "--expect-session", "session_known") == 0


def test_check_bypass_expect_session_missing_fails(tmp_path, monkeypatch, capsys):
    m = load()
    debug, row, argv, envs = _bypass_scene(m, 14, "cse_new", write=False)
    assert _check_run(m, monkeypatch, _new_child_table(row, debug), argv, envs,
                      "--expect-session", "cse_other") == 1
    assert "expected session not observed: cse_other" in capsys.readouterr().err


def test_check_bypass_a_symlinked_evidence_file_fails_closed(
        tmp_path, monkeypatch, capsys):
    m = load()
    m.LOGS.mkdir(parents=True)
    target = m.LOGS / "target.log"
    target.write_text(_CHECK_LOG)
    debug = m.LOGS / "repo.debug-cse_link.log"
    debug.symlink_to(target)
    row = m.PsRow(f"claude remote-control --debug-file={debug}", 16)
    argv = {16: ["claude", f"--debug-file={debug}", "--session-id", "cse_link",
                 "--sdk-url", "https://example.invalid/session"]}
    monkeypatch.setattr(m, "process_table", lambda: [row])
    monkeypatch.setattr(m, "proc_argv", lambda pid: argv.get(pid))
    monkeypatch.setattr(m, "proc_env", lambda pid: {"HTTPS_PROXY": "http://127.0.0.1:9"})
    monkeypatch.setattr(m, "time", _CheckClock())
    assert m.main(["--check-bypass", "--observe-seconds", "1"]) == 1
    assert "not-regular" in capsys.readouterr().out


def test_check_bypass_a_debug_file_outside_the_child_logs_is_no_child(
        tmp_path, monkeypatch, capsys):
    m = load()
    outside = tmp_path / "outside.debug-cse_out.log"
    row = m.PsRow(f"claude remote-control --debug-file={outside}", 17)
    argv = {17: ["claude", f"--debug-file={outside}", "--session-id", "cse_out",
                 "--sdk-url", "https://example.invalid/session"]}
    envs = {17: {"HTTPS_PROXY": "http://127.0.0.1:9"}}

    def table():
        table.calls += 1
        if table.calls > 1 and not outside.exists():
            outside.write_text(_CHECK_LOG)
        return [] if table.calls == 1 else [row]
    table.calls = 0
    assert _check_run(m, monkeypatch, table, argv, envs) == 1
    assert "no RC child was observed" in capsys.readouterr().err


def test_check_bypass_never_echoes_environment_or_log_values(tmp_path, monkeypatch, capsys):
    m = load()
    text = "ctx.mode=bypassPermissions\npermissionDecisionMs=12\nSECRET-LOG-VALUE\n"
    debug, row, argv, envs = _bypass_scene(
        m, 15, "cse_secret", text,
        {"HTTPS_PROXY": "http://127.0.0.1:9", "SECRET-ENV": "SECRET-ENV-VALUE"},
        write=False)
    assert _check_run(m, monkeypatch, _new_child_table(row, debug, text), argv, envs) == 0
    out = capsys.readouterr()
    assert "SECRET-LOG-VALUE" not in out.out + out.err
    assert "SECRET-ENV-VALUE" not in out.out + out.err


@pytest.mark.parametrize("argv", [
    ["--expect-new"],
    ["--expect-session", "cse_x"],
    ["--observe-seconds", "5"],
])
def test_check_bypass_options_require_the_mode(tmp_path, argv, capsys):
    m = load()
    with pytest.raises(SystemExit) as done:
        m.main(argv)
    assert done.value.code == 2
    assert "go with --check-bypass" in capsys.readouterr().err


@pytest.mark.parametrize("value", ["0", "121", "nope"])
def test_check_bypass_observe_seconds_is_bounded(tmp_path, value):
    m = load()
    with pytest.raises(SystemExit) as done:
        m.main(["--check-bypass", "--observe-seconds", value])
    assert done.value.code == 2


class _LoginCheckClock(_CheckClock):
    """`time` as `--check-login` sees it: advances on sleep with a fixed wall epoch."""

    def __init__(self, epoch=1_700_000_000.0, on_sleep=None):
        super().__init__()
        self.epoch = epoch
        self.on_sleep = on_sleep
        self.sleeps = 0

    def time(self):
        return self.epoch + self.now

    def sleep(self, seconds):
        super().sleep(seconds)
        self.sleeps += 1
        if self.on_sleep is not None:
            self.on_sleep(self.sleeps)


def _login_check_scene(tmp_path, monkeypatch, login, *,
                       initial_log="2026-12-17 01:40:47 watching rc-hosts\n",
                       host_pid=4242, host_state="host", on_sleep=None,
                       cfg_text=None):
    m = load()
    repo = tmp_path / "repo"
    repo.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gw\n{repo}\n" if cfg_text is None else cfg_text)
    sup_log = tmp_path / "rc-hosts.log"
    sup_log.write_text(initial_log)
    clock = _LoginCheckClock(on_sleep=on_sleep)
    monkeypatch.setattr(m, "time", clock)
    if callable(login):
        monkeypatch.setattr(m, "account_login", login)
    else:
        monkeypatch.setattr(m, "account_login", lambda: dict(login))
    pid_box = {"pid": host_pid}
    monkeypatch.setattr(m.Host, "live_pointer_pid", lambda self: pid_box["pid"])
    monkeypatch.setattr(m, "host_at", lambda pid: host_state)
    return m, repo, cfg, sup_log, pid_box


@pytest.mark.parametrize("fresh_line", [
    pytest.param("", id="quiet-window"),
    pytest.param("2026-12-17 01:40:47 account alex is signed out; fix: ccmorph login alex\n",
                 id="single-signed-out-line"),
])
def test_check_login_signed_out_passes_without_restart_or_relaunch(
        tmp_path, monkeypatch, capsys, fresh_line):
    sup_log_ref = {}

    def on_sleep(n):
        if n == 1 and fresh_line:
            with sup_log_ref["path"].open("a") as f:
                f.write(fresh_line)

    m, _, cfg, sup_log, _ = _login_check_scene(
        tmp_path, monkeypatch,
        {"accessToken": "", "refreshToken": "", "expiresAt": 0},
        on_sleep=on_sleep)
    sup_log_ref["path"] = sup_log
    rc = m.main(["--check-login", "--expect-login", "signed-out",
                 "--config", str(cfg), "--log", str(sup_log), "--observe-seconds", "1"])
    out = capsys.readouterr()
    assert rc == 0
    assert "login: signed-out: PASS" in out.out
    assert out.err == ""


@pytest.mark.parametrize("fresh_line,new_pid,reason", [
    pytest.param(
        "2026-12-17 01:52:11 /repo: sessions lost their login (err) while the account login is valid; restarting its host\n",
        None, "valid-login restart logged", id="valid-login-restart"),
    pytest.param(
        "2026-12-17 01:52:14 /repo: started via gw (pid 9999)\n",
        None, "host relaunched", id="host-started-in-log"),
    pytest.param(
        "2026-12-17 01:52:15 /repo: exited rc=1 after 1s; retry in 4s (log: /tmp/x.log)\n",
        None, "host exited nonzero", id="host-exited-rc1"),
    pytest.param(
        "2026-12-17 01:40:47 account alex is signed out; fix: ccmorph login alex\n"
        "2026-12-17 01:41:07 account alex is signed out; fix: ccmorph login alex\n",
        None, "signed-out logged repeatedly", id="repeated-signed-out"),
    pytest.param(
        "", 9999, "host relaunched", id="pointer-pid-changed"),
])
def test_check_login_signed_out_fails_on_restart_relaunch_or_crash(
        tmp_path, monkeypatch, capsys, fresh_line, new_pid, reason):
    refs = {}

    def on_sleep(n):
        if n == 1:
            if fresh_line:
                with refs["log"].open("a") as f:
                    f.write(fresh_line)
            if new_pid is not None:
                refs["pid_box"]["pid"] = new_pid

    m, _, cfg, sup_log, pid_box = _login_check_scene(
        tmp_path, monkeypatch,
        {"accessToken": "", "refreshToken": "", "expiresAt": 0},
        on_sleep=on_sleep)
    refs["log"], refs["pid_box"] = sup_log, pid_box
    rc = m.main(["--check-login", "--expect-login", "signed-out",
                 "--config", str(cfg), "--log", str(sup_log), "--observe-seconds", "1"])
    out = capsys.readouterr()
    assert rc == 1
    assert "login: signed-out: FAIL" in out.out
    assert reason in out.out


def test_check_login_valid_passes_when_hosts_run_normally(tmp_path, monkeypatch, capsys):
    refs = {}

    def on_sleep(n):
        if n == 1:
            with refs["log"].open("a") as f:
                f.write("2026-12-17 03:00:01 /repo: started via gw (pid 4242)\n")

    m, repo, cfg, sup_log, _ = _login_check_scene(
        tmp_path, monkeypatch,
        {"accessToken": "SECRET-ACCESS-TOKEN", "refreshToken": "SECRET-REFRESH-TOKEN",
         "expiresAt": 1_700_003_600_000},
        on_sleep=on_sleep)
    refs["log"] = sup_log
    rc = m.main(["--check-login", "--expect-login", "valid",
                 "--config", str(cfg), "--log", str(sup_log), "--observe-seconds", "1"])
    out = capsys.readouterr()
    assert rc == 0
    assert f"host {repo}: PASS pid 4242" in out.out
    assert "login: valid: PASS 1 host(s) running" in out.out
    assert "SECRET-ACCESS-TOKEN" not in out.out + out.err
    assert "SECRET-REFRESH-TOKEN" not in out.out + out.err


@pytest.mark.parametrize("host_pid,host_state,fresh_line,cfg_text,reason", [
    pytest.param(None, "gone", "", None, "host not running", id="no-pointer-pid"),
    pytest.param(4242, "gone", "", None, "host not running", id="reused-non-host-pid"),
    pytest.param(4242, "unknown", "", None, "host not running", id="unverified-pid"),
    pytest.param(
        4242, "host",
        "2026-12-17 03:00:02 /repo: exited rc=1 after 1s; retry in 4s (log: /tmp/x.log)\n",
        None, "host exited nonzero", id="host-exited-nonzero"),
    pytest.param(
        4242, "host",
        "2026-12-17 03:00:02 account alex is signed out; fix: ccmorph login alex\n",
        None, "signed-out logged", id="signed-out-logged"),
    pytest.param(4242, "host", "", "route=gw\n", "no configured hosts", id="no-configured-hosts"),
])
def test_check_login_valid_fails_when_hosts_fail_or_exit(
        tmp_path, monkeypatch, capsys, host_pid, host_state, fresh_line, cfg_text, reason):
    refs = {}

    def on_sleep(n):
        if n == 1 and fresh_line:
            with refs["log"].open("a") as f:
                f.write(fresh_line)

    m, _, cfg, sup_log, _ = _login_check_scene(
        tmp_path, monkeypatch,
        {"accessToken": "tok", "refreshToken": "ref", "expiresAt": 1_700_003_600_000},
        host_pid=host_pid, host_state=host_state, on_sleep=on_sleep, cfg_text=cfg_text)
    refs["log"] = sup_log
    rc = m.main(["--check-login", "--expect-login", "valid",
                 "--config", str(cfg), "--log", str(sup_log), "--observe-seconds", "1"])
    out = capsys.readouterr()
    assert rc == 1
    assert reason in out.out + out.err


@pytest.mark.parametrize("case,expected_text", [
    pytest.param("expect-mismatch", "expected valid", id="expect-mismatch"),
    pytest.param("unreadable-login", "could not be read", id="unreadable-login"),
    pytest.param("login-changed", "login changed", id="login-changed"),
    pytest.param("missing-log", "missing or not a regular file", id="missing-log"),
    pytest.param("symlink-log", "missing or not a regular file", id="symlink-log"),
    pytest.param("truncated-log", "supervisor log truncated", id="truncated-log"),
    pytest.param("replaced-log", "supervisor log replaced", id="replaced-log"),
])
def test_check_login_fails_closed_on_unexpected_or_damaged_evidence(
        tmp_path, monkeypatch, capsys, case, expected_text):
    refs = {"calls": 0}
    signed_out = {"accessToken": "", "refreshToken": "", "expiresAt": 0}
    valid = {"accessToken": "tok", "refreshToken": "ref", "expiresAt": 1_700_003_600_000}

    def login_fn():
        refs["calls"] += 1
        if case == "unreadable-login":
            raise KeyError("claudeAiOauth")
        if case == "login-changed":
            return signed_out if refs["calls"] == 1 else valid
        return signed_out

    def on_sleep(n):
        if n != 1:
            return
        if case == "truncated-log":
            refs["log"].write_text("")
        elif case == "replaced-log":
            rep = refs["log"].with_suffix(".rep")
            rep.write_text("replaced\n")
            os.replace(rep, refs["log"])

    m, _, cfg, sup_log, _ = _login_check_scene(
        tmp_path, monkeypatch, login_fn, on_sleep=on_sleep)
    refs["log"] = sup_log
    if case == "missing-log":
        sup_log.unlink()
    elif case == "symlink-log":
        target = tmp_path / "real.log"
        target.write_text("initial\n")
        sup_log.unlink()
        sup_log.symlink_to(target)

    argv = ["--check-login", "--config", str(cfg), "--log", str(sup_log), "--observe-seconds", "1"]
    if case == "expect-mismatch":
        argv += ["--expect-login", "valid"]
    rc = m.main(argv)
    out = capsys.readouterr()
    assert rc == 1
    assert expected_text in out.out + out.err


@pytest.mark.parametrize("argv,expected_err", [
    (["--expect-login", "signed-out"], "go with --check-login"),
    (["--log", "/tmp/rc-hosts.log"], "go with --check-login"),
    (["--check-bypass", "--check-login"], "cannot be combined"),
    (["--check-login", "--expect-new"], "go with --check-bypass"),
    (["--check-bypass", "--expect-login", "valid"], "go with --check-login"),
    (["--check-login", "--list-sessions"], "cannot be combined"),
])
def test_check_login_option_guards(argv, expected_err, capsys):
    m = load()
    with pytest.raises(SystemExit) as done:
        m.main(argv)
    assert done.value.code == 2
    assert expected_err in capsys.readouterr().err


def test_procargs2_env_reads_the_environment_after_the_named_arguments():
    m = load()
    body = (b"/usr/bin/claude\0\0claude\0remote-control\0"
            b"HTTPS_PROXY=http://127.0.0.1:9\0HELD=1\0")
    buf = (2).to_bytes(4, m.sys.byteorder) + body
    assert m.procargs2_env(buf) == {"HTTPS_PROXY": "http://127.0.0.1:9", "HELD": "1"}
    assert m.procargs2_env(b"") is None


def test_session_titles_name_every_session_active_and_archived(monkeypatch, capsys):
    """A cost ledger keyed by transcript names each session by its title: `--session-titles`
    prints both lists as JSON on stdout alone; an active listing wins over an archived one."""
    import json
    m = load()
    monkeypatch.setattr(m, "account_token", lambda: "tok")
    lists = {"active": [{"id": "cse_a", "title": "Stark UI"}],
             "archived": [{"id": "cse_b", "title": "Old"}, {"id": "cse_a", "title": "stale"}, {"title": "no id"}]}

    def fetch(token, status):
        m.log("fetched " + status)
        return lists[status]
    monkeypatch.setattr(m, "sessions", fetch)
    assert m.main(["--session-titles"]) == 0
    out = capsys.readouterr()
    assert json.loads(out.out) == {"sessions": {"cse_a": {"title": "Stark UI", "archived": False},
                                                "cse_b": {"title": "Old", "archived": True}}}
    assert "fetched" in out.err

    def fail(token, status):
        raise OSError("offline")
    monkeypatch.setattr(m, "sessions", fail)
    assert m.main(["--session-titles"]) == 1
    assert capsys.readouterr().out == ""


@pytest.mark.parametrize("dies", ["reply", "login"])
def test_session_titles_degrades_when_the_login_or_reply_dies(monkeypatch, capsys, dies):
    """The two failures this module already owns at LOGIN_ERRORS — a cut-off reply
    (http.client.IncompleteRead) and a hung `security` lookup (subprocess.TimeoutExpired)
    — are neither an OSError, so a narrower except in session_titles() let them escape
    as a traceback where the contract says: exit 1, one line on stderr (#1001).
    One case per run: a stub left from the other would answer before the patched
    failure is reached (a live account_token stub answers before account_login)."""
    import http.client
    import subprocess
    m = load()
    if dies == "reply":
        monkeypatch.setattr(m, "account_token", lambda: "tok")

        def cut(token, status):
            raise http.client.IncompleteRead(b"")
        monkeypatch.setattr(m, "sessions", cut)
    else:
        def hung():
            raise subprocess.TimeoutExpired("security", 10)
        # only account_login is patched: the real account_token calls it, so the
        # TimeoutExpired travels the same chain a real hung `security` would.
        monkeypatch.setattr(m, "account_login", hung)
    assert m.main(["--session-titles"]) == 1
    out = capsys.readouterr()
    assert out.out == ""
    assert "ccmorph-rc-hosts: the sessions could not be read" in out.err


def _kill_stub_without_probe_offenders(source):
    """Test functions in `source` that stub `m.os.kill` without also stubbing
    `m.probe`, as `"name:line"` per miss (the kill stub's line).

    #1099 moved the add-on's liveness rule from `os.kill` to the core's probe:
    host_at() answers an empty ps row through probe(), and gone_within() polls
    it for every wait, so an `os.kill` stub no longer witnesses "gone" — the
    verdict goes to the real `ccmorph-core util rc-probe`, which reads the
    runner's own process table. Such a test is green only on a runner where
    its pid happens to be free. Walks only the source it is handed (this
    file's own text), never another file."""
    import ast
    offenders = []
    tree = ast.parse(source)
    for fn in [n for n in tree.body
               if isinstance(n, ast.FunctionDef) and n.name.startswith("test_")]:
        kill = probe = None
        for call in ast.walk(fn):
            if not (isinstance(call, ast.Call) and isinstance(call.func, ast.Attribute)
                    and call.func.attr == "setattr" and len(call.args) >= 2
                    and isinstance(call.args[1], ast.Constant)
                    and isinstance(call.args[1].value, str)):
                continue
            target, name = call.args[0], call.args[1].value
            if name == "probe" and isinstance(target, ast.Name) and target.id == "m":
                probe = probe or call.lineno
            elif name in ("os.kill", "m.os.kill"):
                kill = kill or call.lineno
            elif name == "kill" and (isinstance(target, ast.Name) and target.id == "os"
                                     or isinstance(target, ast.Attribute)
                                     and target.attr == "os"):
                # spelled on the module itself: bare `os` or any `x.os`.
                # Structurally, not with ast.unparse: this suite's floor is
                # python 3.8, which has no unparse (python-floor 3.8).
                kill = kill or call.lineno
        if kill and not probe:
            offenders.append(f"{fn.name}:{kill}")
    return offenders


@pytest.mark.parametrize("target, attribute, offenders", [
    pytest.param("m", "probe", [], id="core-probe"),
    pytest.param("other", "probe", ["test_stop:2"], id="other-module"),
    pytest.param("m.os", "probe", ["test_stop:2"], id="os-module"),
    pytest.param("other", "m.probe", ["test_stop:2"], id="dotted-attribute-on-object"),
])
def test_kill_stub_guard_requires_the_probe_on_the_module(target, attribute, offenders):
    source = ('def test_stop(monkeypatch):\n'
              '    monkeypatch.setattr(m.os, "kill", fake_kill)\n'
              f'    monkeypatch.setattr({target}, {attribute!r}, fake_probe, raising=False)\n')
    assert _kill_stub_without_probe_offenders(source) == offenders


def test_no_kill_stub_forgets_the_core_probe():
    """#1174: pid 4242 taken on the macOS runner turned all four params of
    test_host_at_reads_the_exact_native_claude_under_a_folder_named_like_node
    red at once — the test stubbed os.kill but not probe, so its "gone" verdict
    was the runner's own process table's answer, not the test's. Every
    kill-stubbing test in this file must stub the liveness rule it means to
    fake; this guard fails the miss's kind, naming each offender, so no later
    test repeats it."""
    source = Path(__file__).resolve().read_text()
    offenders = _kill_stub_without_probe_offenders(source)
    assert not offenders, (
        "kill stub with no probe stub: " + ", ".join(offenders)
        + " — #1099 moved the liveness rule from os.kill to the core's probe "
        "(host_at and gone_within ask probe(), which reads the runner's real "
        "process table), so an os.kill stub no longer witnesses \"gone\". "
        "Fix: stub m.probe too, as _orphan_host's probe stub does — a lambda "
        "over the test's own state.")


def test_homebrew_opt_symlink_preserved_by_rc_and_supervisor(tmp_path, monkeypatch):
    """Homebrew upgrades delete Cellar/<old-version> while keeping opt/ccmorph stable:
    both ccmorph-rc and ccmorph-rc-hosts keep the logical opt path even when invoked
    through a ~/.local/bin symlink and with no CCMORPH_LIB_DIR set."""
    import shutil
    monkeypatch.delenv("CCMORPH_LIB_DIR", raising=False)
    cellar = tmp_path / "Cellar" / "ccmorph" / "0.6.4"
    addons = cellar / "libexec" / "addons" / "remote-control"
    addons.mkdir(parents=True)
    for name in ("ccmorph-rc", "ccmorph-rc-hosts"):
        shutil.copy(SCRIPT.parent / name, addons / name)
    opt = tmp_path / "opt" / "ccmorph"
    opt.parent.mkdir(parents=True)
    opt.symlink_to(cellar)
    opt_addons = opt / "libexec" / "addons" / "remote-control"
    expected_core = opt / "libexec" / "libexec" / "ccmorph-core"

    # Direct launch via opt/ccmorph (LaunchAgent path)
    hosts_mod = load_script(opt_addons / "ccmorph-rc-hosts", "rc_hosts_opt")
    assert hosts_mod.HERE == opt_addons
    assert hosts_mod.CORE == expected_core

    # Direct CLI launch via a ~/.local/bin file symlink pointing into opt/ccmorph
    local_bin = tmp_path / "bin"
    local_bin.mkdir()
    link = local_bin / "ccmorph-rc"
    link.symlink_to(opt_addons / "ccmorph-rc")
    rc_mod = load_script(link, "rc_opt")
    assert rc_mod.HERE == opt_addons
    assert rc_mod.CORE == expected_core
    assert rc_mod.ADAPTER == expected_core

    # A symlink loop raises ELOOP instead of returning a bogus directory
    import errno
    loop_a, loop_b = tmp_path / "loop_a", tmp_path / "loop_b"
    loop_a.symlink_to(loop_b)
    loop_b.symlink_to(loop_a)
    for mod in (hosts_mod, rc_mod):
        with pytest.raises(OSError) as exc:
            mod._script_dir(str(loop_a))
        assert exc.value.errno == errno.ELOOP


def _installed_supervisor(tmp_path):
    """A copy of the add-on at a path we can replace while it is running."""
    import shutil
    installed = tmp_path / "installed" / "remote-control" / "ccmorph-rc-hosts"
    installed.parent.mkdir(parents=True)
    shutil.copy2(SCRIPT, installed)
    return installed


def _empty_config(tmp_path):
    cfg = tmp_path / "rc-hosts"
    cfg.write_text("# no folders\n")
    return cfg


def _atomic_rewrite(path, data):
    tmp = path.with_name(path.name + ".upgrade")
    tmp.write_bytes(data)
    os.replace(tmp, path)


def test_supervisor_hands_off_to_changed_script_atomic_replace(
        tmp_path, monkeypatch, capsys):
    """A running supervisor loaded from a replaced installed script exits 0 so
    launchd's KeepAlive relaunches it on the new code (GH-1911)."""
    installed = _installed_supervisor(tmp_path)
    m = load_script(installed, "rc_hosts_atomic_replace")
    cfg = _empty_config(tmp_path)
    ticks = [0]

    def sleep(_):
        ticks[0] += 1
        if ticks[0] == 1:
            _atomic_rewrite(installed, installed.read_bytes() + b"\n# upgraded\n")
        elif ticks[0] >= 2:
            raise SystemExit("supervisor outlived its replaced installed script")

    assert run_main(m, monkeypatch, tmp_path, cfg, lambda self: None,
                    sleep=sleep, exits=False) == 0
    assert ticks[0] == 1
    out = capsys.readouterr().out
    assert "installed script changed" in out
    assert "Traceback" not in out


def test_supervisor_learns_baseline_when_initial_digest_unavailable(
        tmp_path, monkeypatch, capsys):
    """If the import-time read could not hash the installed script, the first
    readable tick establishes the baseline instead of treating it as a change."""
    installed = _installed_supervisor(tmp_path)
    m = load_script(installed, "rc_hosts_missing_baseline")
    monkeypatch.setattr(m, "BOOT_SCRIPT_DIGEST", None)
    cfg = _empty_config(tmp_path)
    ticks = [0]

    def sleep(_):
        ticks[0] += 1
        if ticks[0] == 1:
            _atomic_rewrite(installed, installed.read_bytes() + b"\n# upgraded\n")
        elif ticks[0] >= 2:
            raise SystemExit("supervisor outlived the real script change")

    assert run_main(m, monkeypatch, tmp_path, cfg, lambda self: None,
                    sleep=sleep, exits=False) == 0
    assert ticks[0] == 1
    out = capsys.readouterr().out
    assert out.count("installed script changed") == 1


def test_supervisor_hands_off_when_script_edited_in_place_preserving_size_and_mtime(
        tmp_path, monkeypatch, capsys):
    """Content, not mtime or size, decides: an in-place edit that restores the
    old mtime and keeps the byte count is still a new installed script."""
    installed = _installed_supervisor(tmp_path)
    m = load_script(installed, "rc_hosts_in_place")
    cfg = _empty_config(tmp_path)
    original = installed.read_bytes()
    changed = original.replace(b"ccmorph", b"ccmorpH", 1)
    assert changed != original and len(changed) == len(original)
    before = installed.stat()
    ticks = [0]

    def sleep(_):
        ticks[0] += 1
        if ticks[0] == 1:
            installed.write_bytes(changed)
            os.utime(installed, ns=(before.st_atime_ns, before.st_mtime_ns))
            after = installed.stat()
            assert after.st_size == before.st_size
            assert after.st_mtime_ns == before.st_mtime_ns
        elif ticks[0] >= 2:
            raise SystemExit("supervisor outlived an in-place script edit")

    assert run_main(m, monkeypatch, tmp_path, cfg, lambda self: None,
                    sleep=sleep, exits=False) == 0
    assert ticks[0] == 1
    assert "installed script changed" in capsys.readouterr().out


def test_supervisor_hands_off_when_homebrew_opt_symlink_repoints(
        tmp_path, monkeypatch, capsys):
    """Homebrew upgrades repoint opt/ccmorph while a supervisor keeps running
    under that logical path; the new content must hand off to the new process."""
    import shutil
    old_root = tmp_path / "Cellar" / "ccmorph" / "0.6.4"
    old_script = old_root / "libexec" / "addons" / "remote-control" / "ccmorph-rc-hosts"
    old_script.parent.mkdir(parents=True)
    shutil.copy2(SCRIPT, old_script)
    new_root = tmp_path / "Cellar" / "ccmorph" / "0.6.5"
    new_script = new_root / "libexec" / "addons" / "remote-control" / "ccmorph-rc-hosts"
    new_script.parent.mkdir(parents=True)
    new_script.write_bytes(old_script.read_bytes() + b"\n# upgraded\n")
    opt = tmp_path / "opt" / "ccmorph"
    opt.parent.mkdir(parents=True)
    opt.symlink_to(old_root)
    installed = opt / "libexec" / "addons" / "remote-control" / "ccmorph-rc-hosts"
    m = load_script(installed, "rc_hosts_opt_repoint")
    cfg = _empty_config(tmp_path)
    ticks = [0]

    def sleep(_):
        ticks[0] += 1
        if ticks[0] == 1:
            staged = opt.parent / "ccmorph.next"
            staged.symlink_to(new_root)
            os.replace(staged, opt)
            assert opt.resolve() == new_root.resolve()
        elif ticks[0] >= 2:
            raise SystemExit("supervisor outlived its repointed Homebrew opt path")

    assert run_main(m, monkeypatch, tmp_path, cfg, lambda self: None,
                    sleep=sleep, exits=False) == 0
    assert ticks[0] == 1
    assert "installed script changed" in capsys.readouterr().out


def test_supervisor_hands_off_when_local_bin_symlink_repoints(
        tmp_path, monkeypatch, capsys):
    """An installed ~/.local/bin file symlink retargeted to a new add-on copy is
    also a change of the script this running process loaded."""
    import shutil
    old_target = tmp_path / "old" / "ccmorph-rc-hosts"
    old_target.parent.mkdir(parents=True)
    shutil.copy2(SCRIPT, old_target)
    new_target = tmp_path / "new" / "ccmorph-rc-hosts"
    new_target.parent.mkdir(parents=True)
    new_target.write_bytes(old_target.read_bytes() + b"\n# upgraded\n")
    installed = tmp_path / "home" / ".local" / "bin" / "ccmorph-rc-hosts"
    installed.parent.mkdir(parents=True)
    installed.symlink_to(old_target)
    m = load_script(installed, "rc_hosts_local_bin")
    cfg = _empty_config(tmp_path)
    ticks = [0]

    def sleep(_):
        ticks[0] += 1
        if ticks[0] == 1:
            staged = installed.with_name(installed.name + ".next")
            staged.symlink_to(new_target)
            os.replace(staged, installed)
            assert installed.resolve() == new_target.resolve()
        elif ticks[0] >= 2:
            raise SystemExit("supervisor outlived its retargeted local bin symlink")

    assert run_main(m, monkeypatch, tmp_path, cfg, lambda self: None,
                    sleep=sleep, exits=False) == 0
    assert ticks[0] == 1
    assert "installed script changed" in capsys.readouterr().out


def test_digest_skips_a_script_changing_under_the_read(tmp_path, monkeypatch):
    """An in-place write that lands while the hash is being read is a transient
    (None), not a digest to hand off to; the next stable read hashes the new file."""
    installed = _installed_supervisor(tmp_path)
    m = load_script(installed, "rc_hosts_digest_race")
    mutated = [False]

    class MidReadWrite:
        def __getattr__(self, name):
            return getattr(os, name)

        def read(self, fd, size):
            chunk = os.read(fd, size)
            if not mutated[0]:
                mutated[0] = True
                with installed.open("ab") as fh:
                    fh.write(b"\n# written during the hash read\n")
            return chunk

    monkeypatch.setattr(m, "os", MidReadWrite())
    assert m.installed_script_digest(installed) is None
    monkeypatch.setattr(m, "os", os)
    assert m.installed_script_digest(installed) is not None


def test_supervisor_skips_missing_and_nonregular_script_then_hands_off_when_readable(
        tmp_path, monkeypatch, capsys):
    """A mid-upgrade path that is gone, a directory, or a FIFO is skipped without
    hanging or exiting; once a readable changed script is back it hands off."""
    installed = _installed_supervisor(tmp_path)
    m = load_script(installed, "rc_hosts_transient")
    cfg = _empty_config(tmp_path)
    original = installed.read_bytes()
    ticks = [0]

    def sleep(_):
        ticks[0] += 1
        if ticks[0] == 1:
            installed.unlink()
        elif ticks[0] == 2:
            installed.mkdir()
        elif ticks[0] == 3:
            installed.rmdir()
            os.mkfifo(installed)
        elif ticks[0] == 4:
            installed.unlink()
            _atomic_rewrite(installed, original + b"\n# upgraded\n")
        else:
            raise SystemExit("supervisor outlived the restored upgraded script")

    assert run_main(m, monkeypatch, tmp_path, cfg, lambda self: None,
                    sleep=sleep, exits=False) == 0
    assert ticks[0] == 4
    out = capsys.readouterr().out
    assert out.count("installed script changed") == 1
    assert "Traceback" not in out


def test_supervisor_ignores_identical_reinstall_then_hands_off_to_real_change(
        tmp_path, monkeypatch, capsys):
    """Reinstalling the same bytes with a new inode and mtime is not a change;
    the next real content change is."""
    installed = _installed_supervisor(tmp_path)
    m = load_script(installed, "rc_hosts_identical")
    cfg = _empty_config(tmp_path)
    original = installed.read_bytes()
    before = installed.stat()
    ticks = [0]

    def sleep(_):
        ticks[0] += 1
        if ticks[0] == 1:
            tmp = installed.with_name(installed.name + ".same")
            tmp.write_bytes(original)
            os.utime(tmp, ns=(before.st_atime_ns, before.st_mtime_ns + 1_000_000_000))
            os.replace(tmp, installed)
            assert installed.stat().st_mtime_ns != before.st_mtime_ns
        elif ticks[0] == 2:
            _atomic_rewrite(installed, original + b"\n# upgraded\n")
        else:
            raise SystemExit("supervisor outlived the real script change")

    assert run_main(m, monkeypatch, tmp_path, cfg, lambda self: None,
                    sleep=sleep, exits=False) == 0
    assert ticks[0] == 2
    out = capsys.readouterr().out
    assert out.count("installed script changed") == 1


def test_supervisor_stops_hosts_and_unpublishes_before_handoff_exit(
        tmp_path, monkeypatch, capsys):
    """The handoff is the same clean stop as SIGTERM: every host is stopped and
    the hosted record is removed before main() returns 0 for launchd."""
    installed = _installed_supervisor(tmp_path)
    m = load_script(installed, "rc_hosts_handoff_cleanup")
    folder = tmp_path / "repo"
    folder.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gateway\n{folder}\n")
    started = []

    def start(self):
        self.proc, self.started = FakeProc(), m.time.time()
        started.append(self.folder)

    events = []
    monkeypatch.setattr(m, "stop_hosts",
                        lambda hosts: events.append(("stop", [h.folder for h in hosts])))
    real_unpublish = m.unpublish_hosted

    def unpublish():
        events.append(("unpublish", Path(m.HOSTED).exists()))
        real_unpublish()

    monkeypatch.setattr(m, "unpublish_hosted", unpublish)
    ticks = [0]

    def sleep(_):
        ticks[0] += 1
        if ticks[0] == 1:
            assert str(folder) in started
            assert Path(m.HOSTED).exists()
            _atomic_rewrite(installed, installed.read_bytes() + b"\n# upgraded\n")
        elif ticks[0] >= 2:
            raise SystemExit("supervisor outlived its replaced script with a host running")

    assert run_main(m, monkeypatch, tmp_path, cfg, start,
                    sleep=sleep, exits=False) == 0
    assert ticks[0] == 1
    assert [e[0] for e in events] == ["stop", "unpublish"]
    assert str(folder) in events[0][1]
    assert events[1][1] is True
    assert not Path(m.HOSTED).exists()
    assert "installed script changed" in capsys.readouterr().out


def test_hosts_behind_ready_edge_start_in_parallel_in_one_tick(tmp_path, monkeypatch):
    """Once the shared edge is ready, every folder host behind it launches in the
    same tick in parallel rather than staggering 1 per TICK."""
    m = load()
    folders = [tmp_path / f"f{i}" for i in range(4)]
    for d in folders:
        d.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text("route=gateway\n" + "\n".join(str(d) for d in folders) + "\n")
    monkeypatch.setattr(m, "cycle", lambda *args: False)
    started_on_tick = {}
    ticks = [0]

    def start(self):
        started_on_tick[self.folder] = ticks[0]
        self.proc, self.started = FakeProc(), m.time.time()

    def sleep(_):
        ticks[0] += 1
        if ticks[0] >= 2:
            raise SystemExit

    run_main(m, monkeypatch, tmp_path, cfg, start, sleep)
    folder_ticks = [started_on_tick[str(d)] for d in folders]
    assert len(set(folder_ticks)) == 1, f"expected all folder hosts in one tick, got {folder_ticks}"


def test_stop_hosts_signals_all_hosts_in_parallel(tmp_path, monkeypatch):
    """stop_hosts sends SIGINT to every live host together (recording per-child
    receipt timestamps rather than asserting a flaky wall-clock budget)."""
    import subprocess
    import sys

    m = load()
    monkeypatch.setattr(m, "LOGS", tmp_path)
    monkeypatch.setattr(m, "GRACE_INTERRUPT", 5)
    monkeypatch.setattr(m, "GRACE_TERM", 2)
    # Each child traps SIGINT, records the exact receipt timestamp to a file,
    # sleeps 0.3s (simulating deregistration), then exits 0.
    script = (
        "import pathlib, signal, sys, time\n"
        "out = pathlib.Path(sys.argv[1])\n"
        "def on_int(*_):\n"
        "    out.write_text(f'{time.monotonic():.6f}')\n"
        "    time.sleep(0.3)\n"
        "    sys.exit(0)\n"
        "signal.signal(signal.SIGINT, on_int)\n"
        "print('ready', flush=True)\n"
        "time.sleep(30)\n"
    )
    hs, stamps = [], []
    for i in range(4):
        stamp = tmp_path / f"sig-{i}.ts"
        stamps.append(stamp)
        h = m.Host(str(tmp_path / f"h{i}"), "profile")
        h.proc = subprocess.Popen(
            [sys.executable, "-c", script, str(stamp)],
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            start_new_session=True,
        )
        assert h.proc.stdout.readline() == b"ready\n"
        hs.append(h)

    m.stop_hosts(hs)
    assert all(h.proc is None for h in hs)
    ts = [float(p.read_text()) for p in stamps]
    # Sequential stop would separate SIGINT receipts by >= 3 * 0.3s = 0.9s.
    # Parallel stop delivers all SIGINTs before the first child finishes its 0.3s sleep.
    assert max(ts) - min(ts) < 0.25, f"SIGINT spread {max(ts) - min(ts):.3f}s; expected parallel delivery"


def test_stop_hosts_stops_folders_before_edges(tmp_path):
    """Folder hosts stop before shared edges so deregistration still has a live
    edge when needed."""
    m = load()
    order = []
    e = m.Host(str(tmp_path / "edge"), "gw")
    e.edge = True
    f1 = m.Host(str(tmp_path / "f1"), "gw")
    f2 = m.Host(str(tmp_path / "f2"), "gw")
    for label, h in (("edge", e), ("f1", f1), ("f2", f2)):
        h.stop = lambda lbl=label: order.append(lbl)
    m.stop_hosts([e, f1, f2])
    assert order == ["f1", "f2", "edge"]


def test_waiting_for_edge_fast_poll_reverts_to_tick_after_boot_window(tmp_path, monkeypatch):
    """An edge that stays unready must not spin the supervisor at 10 Hz forever:
    fast-poll runs only during the bounded boot window, then reverts to TICK."""
    m = load()
    folder = tmp_path / "f0"
    folder.mkdir()
    cfg = tmp_path / "rc-hosts"
    cfg.write_text(f"route=gateway\n{folder}\n")
    monkeypatch.setattr(m, "cycle", lambda *args: False)
    now = [1000.0]
    sleeps = []

    def start(self):
        self.proc, self.started = FakeProc(), now[0]

    def sleep(dt):
        sleeps.append(dt)
        if len(sleeps) == 1:
            now[0] += 20.0  # advance past the 15s edge boot window
        elif len(sleeps) >= 2:
            raise SystemExit

    run_main(m, monkeypatch, tmp_path, cfg, start, sleep,
             edge_ready=lambda route: False, clock=now)
    assert sleeps[0] == 0.1
    assert sleeps[1] == m.TICK


# --- GH-1911 merge-gate: loaded-code identity, shipped supervisor check, live parked check ---

def _changed_code(data: bytes) -> bytes:
    old = b'    _refusal_unread.discard(profile)\n    return why\n'
    assert old in data
    return data.replace(
        old,
        b'    _refusal_unread.discard(profile)\n    return why + " (upgraded)"\n',
        1)


class _WindowClock(_CheckClock):
    """A bounded check window that advances only on sleep and runs a hook each look."""

    def __init__(self, on_sleep=None):
        super().__init__()
        self.on_sleep = on_sleep
        self.sleeps = 0

    def sleep(self, seconds):
        super().sleep(seconds)
        self.sleeps += 1
        if self.on_sleep is not None:
            self.on_sleep(self.sleeps)


def test_compiled_code_signature_identifies_loaded_code_not_only_path_bytes():
    m = load()
    source = SCRIPT.read_bytes()
    signature = m.compiled_code_signature(source, SCRIPT)
    assert signature
    assert signature == m.LOADED_CODE_SIGNATURE
    assert m.compiled_code_signature(source + b"\n# a comment\n", SCRIPT) == signature
    changed = _changed_code(source)
    assert m.compiled_code_signature(changed, SCRIPT) != signature
    assert m.compiled_code_signature(b"def broken(:\n", SCRIPT) is None
    assert m.installed_script_digest(SCRIPT) == m.installed_script_snapshot(SCRIPT)[1]


def test_supervisor_hands_off_when_loaded_code_differs_despite_matching_boot_digest(
        tmp_path, monkeypatch, capsys):
    """A replacement landing after Python loaded the old code and before the
    import-time path read is still caught: the running code fingerprint is not
    the installed script's compiled fingerprint, even when the path digest the
    boot saw is the replacement's own."""
    installed = _installed_supervisor(tmp_path)
    m = load_script(installed, "rc_hosts_loaded_mismatch")
    _atomic_rewrite(installed, _changed_code(installed.read_bytes()))
    monkeypatch.setattr(m, "BOOT_SCRIPT_DIGEST", m.installed_script_digest(installed))
    cfg = _empty_config(tmp_path)
    ticks = [0]

    def sleep(_):
        ticks[0] += 1
        raise SystemExit("supervisor adopted a replacement it never loaded")

    assert run_main(m, monkeypatch, tmp_path, cfg, lambda self: None,
                    sleep=sleep, exits=False) == 0
    assert ticks[0] == 0
    out = capsys.readouterr().out
    assert "installed script changed" in out
    assert "running code" in out


def test_supervisor_does_not_adopt_replacement_on_first_readable_tick(
        tmp_path, monkeypatch, capsys):
    """With no import-time digest, the first readable tick may only establish a
    baseline when the compiled installed file is the code Python is running."""
    installed = _installed_supervisor(tmp_path)
    m = load_script(installed, "rc_hosts_first_readable_mismatch")
    _atomic_rewrite(installed, _changed_code(installed.read_bytes()))
    monkeypatch.setattr(m, "BOOT_SCRIPT_DIGEST", None)
    cfg = _empty_config(tmp_path)
    ticks = [0]

    def sleep(_):
        ticks[0] += 1
        raise SystemExit("supervisor adopted a replacement on its first readable tick")

    assert run_main(m, monkeypatch, tmp_path, cfg, lambda self: None,
                    sleep=sleep, exits=False) == 0
    assert ticks[0] == 0
    out = capsys.readouterr().out
    assert "installed script changed" in out
    assert "running code" in out


def test_supervisor_waits_for_compilable_script_then_hands_off(
        tmp_path, monkeypatch, capsys):
    """A partial install that does not compile yet is not a replacement to hand
    off to; the running code keeps serving and hands off once the new file is
    whole."""
    installed = _installed_supervisor(tmp_path)
    m = load_script(installed, "rc_hosts_uncompilable")
    original = installed.read_bytes()
    _atomic_rewrite(installed, original + b"\ndef broken(:\n")
    cfg = _empty_config(tmp_path)
    ticks = [0]

    def sleep(_):
        ticks[0] += 1
        if ticks[0] == 1:
            assert "installed script changed" not in capsys.readouterr().out
            _atomic_rewrite(installed, _changed_code(original))
        else:
            raise SystemExit("supervisor outlived the completed upgrade")

    assert run_main(m, monkeypatch, tmp_path, cfg, lambda self: None,
                    sleep=sleep, exits=False) == 0
    assert ticks[0] == 1
    assert "installed script changed" in capsys.readouterr().out


def test_supervisor_publishes_identity_record_and_removes_it_on_clean_stop(
        tmp_path, monkeypatch, capsys):
    installed = _installed_supervisor(tmp_path)
    m = load_script(installed, "rc_hosts_identity_record")
    record_path = tmp_path / "supervisor.json"
    monkeypatch.setattr(m, "SUPERVISOR_RECORD", record_path)
    monkeypatch.setattr(m, "proc_started", lambda pid: "start-self")
    cfg = _empty_config(tmp_path)
    seen = []

    def sleep(_):
        seen.append(json.loads(record_path.read_text()))
        m.signal.getsignal(m.signal.SIGTERM)(m.signal.SIGTERM, None)

    assert run_main(m, monkeypatch, tmp_path, cfg, lambda self: None,
                    sleep=sleep, exits=False) == 0
    assert len(seen) == 1
    record = seen[0]
    assert record["pid"] == os.getpid()
    assert record["started"] == "start-self"
    assert record["script"] == os.path.realpath(str(installed))
    assert record["script_digest"] == m.installed_script_digest(installed)
    assert record["code_signature"] == m.LOADED_CODE_SIGNATURE
    assert not record_path.exists()


def test_supervisor_identity_publish_failure_is_logged_once_and_retried(
        tmp_path, monkeypatch, capsys):
    """A blocked identity record directory cannot take the tick down; the record
    lands after the block clears without one log line per second."""
    installed = _installed_supervisor(tmp_path)
    m = load_script(installed, "rc_hosts_identity_publish_blocked")
    blocker = tmp_path / "blocker"
    blocker.write_text("")
    monkeypatch.setattr(m, "SUPERVISOR_RECORD", blocker / "supervisor.json")
    monkeypatch.setattr(m, "proc_started", lambda pid: "start-self")
    cfg = _empty_config(tmp_path)
    ticks = [0]

    def sleep(_):
        ticks[0] += 1
        if ticks[0] == 2:
            blocker.unlink()
        if ticks[0] > 3:
            raise SystemExit

    run_main(m, monkeypatch, tmp_path, cfg, lambda self: None, sleep=sleep)
    out = capsys.readouterr().out
    assert out.count("cannot publish") == 1
    assert "supervisor" in out
    assert json.loads((blocker / "supervisor.json").read_text())["pid"] == os.getpid()


def _stub_live_process(m, monkeypatch, live=True, started="s-4242", job=4242):
    """Process 4242 is the live supervisor and `job` is the pid launchd reports
    for the job (the supervisor itself unless a test says otherwise)."""
    monkeypatch.setattr(m, "proc_started", lambda pid: (
        started if pid == 4242 and live else None))
    monkeypatch.setattr(m, "probe", lambda pid: (
        "alive" if pid == 4242 and live else "gone"))
    monkeypatch.setattr(m, "launchd_job_pid", lambda target: (
        (None, "launchd job not running") if job is None else (job, None)))
    monkeypatch.setattr(m, "parent_pid", lambda pid: None)


def _supervisor_record(m, **overrides):
    digest, signature, problem = m.installed_code_identity()
    assert problem is None
    record = {
        "pid": 4242,
        "started": "s-4242",
        "script": os.path.realpath(str(m.SUPERVISOR_SCRIPT)),
        "script_digest": digest,
        "code_signature": signature,
        "log": None,
    }
    record.update(overrides)
    return record, digest, signature


def _supervisor_check_scene(tmp_path, monkeypatch, *, record=None, write=True,
                            record_path=None, on_sleep=None, live=True,
                            started="s-4242"):
    m = load()
    path = record_path or (tmp_path / "supervisor.json")
    monkeypatch.setattr(m, "SUPERVISOR_RECORD", path)
    _stub_live_process(m, monkeypatch, live=live, started=started)
    if record is None:
        record, _, _ = _supervisor_record(m)
    if write:
        if record == "malformed":
            path.write_text("{not json")
        else:
            path.write_text(json.dumps(record))
    monkeypatch.setattr(m, "time", _WindowClock(on_sleep=on_sleep))
    return m, path, record


def test_check_supervisor_passes_only_for_the_installed_running_supervisor(
        tmp_path, monkeypatch, capsys):
    m, _, _ = _supervisor_check_scene(tmp_path, monkeypatch)
    assert m.main(["--check-supervisor", "--observe-seconds", "1"]) == 0
    out = capsys.readouterr()
    assert "supervisor: PASS pid 4242" in out.out
    assert out.err == ""


@pytest.mark.parametrize("case,reason", [
    ("missing", "installed script unreadable"),
    ("uncompilable", "installed script does not compile"),
])
def test_check_supervisor_rejects_an_installed_script_it_cannot_verify(
        tmp_path, monkeypatch, capsys, case, reason):
    m = load()
    script = tmp_path / "ccmorph-rc-hosts"
    if case == "uncompilable":
        script.write_bytes(b"def broken(:\n")
    monkeypatch.setattr(m, "SUPERVISOR_SCRIPT", script)
    assert m.main(["--check-supervisor", "--observe-seconds", "1"]) == 1
    assert reason in capsys.readouterr().out


def test_check_supervisor_refuses_when_the_check_process_runs_other_code_than_installed(
        tmp_path, monkeypatch, capsys):
    m = load()
    script = tmp_path / "ccmorph-rc-hosts"
    script.write_bytes(_changed_code(SCRIPT.read_bytes()))
    monkeypatch.setattr(m, "SUPERVISOR_SCRIPT", script)
    assert m.main(["--check-supervisor", "--observe-seconds", "1"]) == 1
    assert "check process code differs from the installed script" in capsys.readouterr().out


def test_check_supervisor_waits_for_the_new_record_after_bootstrap(
        tmp_path, monkeypatch, capsys):
    m, path, record = _supervisor_check_scene(tmp_path, monkeypatch, write=False)
    clock_ref = {}

    def on_sleep(_):
        path.write_text(json.dumps(record))

    monkeypatch.setattr(m, "time", _WindowClock(on_sleep=on_sleep))
    assert m.main(["--check-supervisor", "--observe-seconds", "1"]) == 0
    assert "supervisor: PASS pid 4242" in capsys.readouterr().out


@pytest.mark.parametrize("case,reason", [
    pytest.param("missing", "supervisor record missing", id="missing-record"),
    pytest.param("malformed", "unreadable", id="malformed-record"),
    pytest.param("other-script", "another script", id="other-script"),
    pytest.param("old-digest", "script digest", id="old-installed-digest"),
    pytest.param("old-signature", "code signature", id="old-loaded-code"),
    pytest.param("dead", "not running", id="record-process-dead"),
    pytest.param("reused", "not running", id="record-process-start-changed"),
    pytest.param("symlink", "not a regular file", id="symlink-record"),
    pytest.param("checker-mismatch", "check process code", id="checker-loaded-old-code"),
    pytest.param("probe-gone", "not running", id="probe-gone"),
    pytest.param("probe-unknown", "liveness unknown", id="probe-unknown"),
])
def test_check_supervisor_fails_closed_for_a_different_supervisor(
        tmp_path, monkeypatch, capsys, case, reason):
    m = load()
    path = tmp_path / "supervisor.json"
    monkeypatch.setattr(m, "SUPERVISOR_RECORD", path)
    monkeypatch.setattr(m, "time", _WindowClock())
    if case == "malformed":
        path.write_text("{not json")
        _stub_live_process(m, monkeypatch)
    elif case == "symlink":
        target = tmp_path / "real.json"
        target.write_text(json.dumps(_supervisor_record(m)[0]))
        path.symlink_to(target)
        _stub_live_process(m, monkeypatch)
    elif case == "checker-mismatch":
        path.write_text(json.dumps(_supervisor_record(m)[0]))
        _stub_live_process(m, monkeypatch)
        monkeypatch.setattr(m, "LOADED_CODE_SIGNATURE", "0" * 64)
    elif case != "missing":
        overrides, live, started = {}, True, "s-4242"
        if case == "other-script":
            overrides = {"script": "/somewhere/else/ccmorph-rc-hosts"}
        elif case == "old-digest":
            overrides = {"script_digest": "0" * 64}
        elif case == "old-signature":
            overrides = {"code_signature": "0" * 64}
        elif case == "dead":
            live = False
        elif case == "reused":
            started = "a-newer-process"
        record, _, _ = _supervisor_record(m, **overrides)
        path.write_text(json.dumps(record))
        _stub_live_process(m, monkeypatch, live=live, started=started)
        if case == "probe-gone":
            monkeypatch.setattr(m, "probe", lambda pid: "gone")
        elif case == "probe-unknown":
            monkeypatch.setattr(m, "probe", lambda pid: "unknown")
    else:
        _stub_live_process(m, monkeypatch)
    assert m.main(["--check-supervisor", "--observe-seconds", "1"]) == 1
    out = capsys.readouterr()
    assert reason in out.out + out.err


_PARKED_WATCH = (
    "2026-12-26 05:00:00 watching /home/x/.config/ccmorph/rc-hosts\n"
    '2026-12-26 05:00:00 supervisor identity {"pid": 4242, "started": "s-4242"}\n')
_PARKED_NOTICE = (
    "2026-12-26 05:00:01 inference: agy cannot start: no auth directory for "
    "'agy' \u2014 run: ccmorph login agy; parked, not re-handed\n")
_PARKED_BRINGUP = (
    "2026-12-26 05:01:01 inference: agy bring-up failed (rc=1); retrying in 60s "
    "(see /home/x/.config/ccmorph/profiles/.rc-bridge/logs/switch.log)\n")


def _parked_scene(tmp_path, monkeypatch, *, initial_log=None, on_sleep=None,
                  refusal="no auth directory for 'agy' \u2014 run: ccmorph login agy",
                  record_case="valid", auth_present=False, log_missing=False,
                  log_symlink=False, read_cap=None, record_log="its-own"):
    m = load()
    log = tmp_path / "rc-hosts.log"
    if not log_missing and not log_symlink:
        log.write_text(_PARKED_WATCH + _PARKED_NOTICE if initial_log is None else initial_log)
    if log_symlink:
        target = tmp_path / "real.log"
        target.write_text(_PARKED_WATCH + _PARKED_NOTICE)
        log.symlink_to(target)
    auth = tmp_path / "auth"
    monkeypatch.setattr(m, "AUTH_ROOT", auth)
    if auth_present:
        (auth / "agy").mkdir(parents=True)
    monkeypatch.setattr(m, "provider_start_refusal", lambda profile: refusal)
    if read_cap is not None:
        monkeypatch.setattr(m, "CHECK_READ_CAP", read_cap)
    record_path = tmp_path / "supervisor.json"
    monkeypatch.setattr(m, "SUPERVISOR_RECORD", record_path)
    _stub_live_process(m, monkeypatch)
    # The log the supervisor's own stdout is: the file the check must observe.
    if record_log == "its-own":
        try:
            st = log.lstat()
            record_log = [st.st_dev, st.st_ino]
        except OSError:
            record_log = None
    if record_case == "valid":
        record_path.write_text(json.dumps(_supervisor_record(m, log=record_log)[0]))
    elif record_case == "missing":
        pass
    elif record_case == "old-signature":
        record_path.write_text(json.dumps(_supervisor_record(
            m, code_signature="0" * 64, log=record_log)[0]))
    clock = _WindowClock(on_sleep=on_sleep)
    monkeypatch.setattr(m, "time", clock)
    return m, log, auth, record_path, clock


def _run_parked(m, log, *extra):
    return m.main(["--check-parked", "agy", "--log", str(log),
                   "--observe-seconds", "1", *extra])


def test_check_parked_passes_when_live_window_stays_parked_and_auth_is_absent(
        tmp_path, monkeypatch, capsys):
    m, log, auth, _, clock = _parked_scene(tmp_path, monkeypatch)
    assert _run_parked(m, log) == 0
    out = capsys.readouterr()
    assert "parked: agy: PASS" in out.out
    assert clock.sleeps >= 1
    assert not (auth / "agy").exists()


def test_check_parked_fails_when_a_bring_up_failure_repeats_in_the_window(
        tmp_path, monkeypatch, capsys):
    refs = {}

    def on_sleep(n):
        if n == 1:
            with refs["log"].open("a") as fh:
                fh.write("2026-12-26 05:00:30 inference: agy still parked\n")
                fh.write(_PARKED_BRINGUP)

    m, log, _, _, _ = _parked_scene(tmp_path, monkeypatch, on_sleep=on_sleep)
    refs["log"] = log
    assert _run_parked(m, log) == 1
    out = capsys.readouterr()
    assert "bring-up failure repeated" in out.out + out.err


@pytest.mark.parametrize("case,reason", [
    pytest.param("no-watch", "no supervisor session", id="no-session-anchor"),
    pytest.param("no-notice", "no parking notice", id="no-parking-notice"),
    pytest.param("failure-after", "bring-up failure after parking",
                 id="failure-after-parking"),
    pytest.param("dispatch-after", "word dispatched while parked",
                 id="dispatch-after-parking"),
    pytest.param("auth-present", "auth directory present", id="auth-already-present"),
    pytest.param("auth-appears", "auth directory present", id="auth-appears"),
    pytest.param("refusal-none", "refusal unavailable", id="refusal-unavailable"),
    pytest.param("refusal-empty", "profile is not refused", id="profile-startable"),
    pytest.param("missing-log", "missing or not a regular file", id="missing-log"),
    pytest.param("symlink-log", "missing or not a regular file", id="symlink-log"),
    pytest.param("truncated", "supervisor log truncated", id="truncated-log"),
    pytest.param("replaced", "supervisor log replaced", id="replaced-log"),
    pytest.param("restart", "supervisor restarted during window",
                 id="supervisor-restart"),
    pytest.param("dispatch", "word dispatched while parked",
                 id="dispatch-during-park"),
    pytest.param("no-record", "supervisor record missing", id="old-supervisor-no-record"),
    pytest.param("old-signature", "code signature", id="supervisor-running-old-code"),
    pytest.param("checker-mismatch", "check process code", id="checker-loaded-old-code"),
    pytest.param("checker-installed-differs", "check process code",
                 id="checker-runs-other-code-than-installed"),
    pytest.param("refusal-clears", "profile is not refused", id="refusal-clears"),
    pytest.param("record-disappears", "supervisor record missing",
                 id="record-disappears"),
    pytest.param("backlog", "supervisor log backlog", id="log-backlog"),
])
def test_check_parked_fails_closed_on_live_evidence_that_is_not_parked(
        tmp_path, monkeypatch, capsys, case, reason):
    refs = {}

    def on_sleep(n):
        if case == "backlog":
            if n in (1, 2):
                with refs["log"].open("a") as fh:
                    fh.write(("x" * 249 + "\n") if n == 1 else ("y" * 299 + "\n"))
            return
        if n != 1:
            return
        if case == "auth-appears":
            (refs["auth"] / "agy").mkdir(parents=True)
        elif case == "truncated":
            refs["log"].write_text("")
        elif case == "replaced":
            rep = refs["log"].with_suffix(".rep")
            rep.write_text(_PARKED_WATCH + _PARKED_NOTICE)
            os.replace(rep, refs["log"])
        elif case == "restart":
            with refs["log"].open("a") as fh:
                fh.write("2026-12-26 05:00:30 inference: agy still parked\n")
                fh.write("2026-12-26 05:00:50 watching /home/x/.config/ccmorph/rc-hosts\n")
        elif case == "dispatch":
            with refs["log"].open("a") as fh:
                fh.write("2026-12-26 05:00:30 inference: agy still parked\n")
                fh.write("2026-12-26 05:00:50 inference: re-handing agy to the live edge\n")
        elif case == "refusal-clears":
            monkeypatch.setattr(refs["m"], "provider_start_refusal", lambda profile: "")
        elif case == "record-disappears":
            refs["record"].unlink()

    initial = _PARKED_WATCH + _PARKED_NOTICE
    refusal = "no auth directory for 'agy' \u2014 run: ccmorph login agy"
    record_case = "valid"
    auth_present = False
    log_missing = log_symlink = False
    read_cap = None
    if case == "no-watch":
        initial = _PARKED_NOTICE
    elif case == "no-notice":
        initial = _PARKED_WATCH
    elif case == "failure-after":
        initial = _PARKED_WATCH + _PARKED_NOTICE + _PARKED_BRINGUP
    elif case == "dispatch-after":
        initial = (_PARKED_WATCH + _PARKED_NOTICE
                   + "2026-12-26 05:01:01 inference: re-handing agy to the live edge\n")
    elif case == "auth-present":
        auth_present = True
    elif case == "refusal-none":
        refusal = None
    elif case == "refusal-empty":
        refusal = ""
    elif case == "missing-log":
        log_missing = True
    elif case == "symlink-log":
        log_symlink = True
    elif case == "no-record":
        record_case = "missing"
    elif case == "old-signature":
        record_case = "old-signature"
    elif case == "backlog":
        read_cap = 512
    m, log, auth, record, _ = _parked_scene(
        tmp_path, monkeypatch, initial_log=initial, on_sleep=on_sleep,
        refusal=refusal, record_case=record_case, auth_present=auth_present,
        log_missing=log_missing, log_symlink=log_symlink, read_cap=read_cap)
    refs.update(log=log, auth=auth, m=m, record=record)
    if case == "checker-mismatch":
        monkeypatch.setattr(m, "LOADED_CODE_SIGNATURE", "0" * 64)
    elif case == "checker-installed-differs":
        other = tmp_path / "other-ccmorph-rc-hosts"
        other.write_bytes(_changed_code(SCRIPT.read_bytes()))
        monkeypatch.setattr(m, "SUPERVISOR_SCRIPT", other)
    assert _run_parked(m, log) == 1
    out = capsys.readouterr()
    assert reason in out.out + out.err


def test_check_parked_fails_when_supervisor_identity_changed_in_window(
        tmp_path, monkeypatch, capsys):
    refs = {}

    def on_sleep(n):
        if n == 1:
            record = json.loads(refs["record"].read_text())
            record["started"] = "s-new"
            refs["record"].write_text(json.dumps(record))
            monkeypatch.setattr(refs["m"], "proc_started",
                                lambda pid: "s-new" if pid == 4242 else None)

    m, log, _, record, _ = _parked_scene(tmp_path, monkeypatch, on_sleep=on_sleep)
    refs.update(m=m, record=record)
    assert _run_parked(m, log) == 1
    assert "supervisor changed during window" in capsys.readouterr().out


@pytest.mark.parametrize("profile", ["", ".", "..", "a/b", "a\x00b"])
def test_check_parked_rejects_a_profile_that_is_not_one_path_component(
        tmp_path, monkeypatch, capsys, profile):
    m, _, _, _, _ = _parked_scene(tmp_path, monkeypatch)
    assert m.main(["--check-parked", profile, "--observe-seconds", "1"]) == 1
    out = capsys.readouterr()
    assert "profile name is not one path component" in out.out + out.err


@pytest.mark.parametrize("argv,expected_err", [
    (["--check-parked", "agy", "--check-login"], "cannot be combined"),
    (["--check-parked", "agy", "--check-supervisor"], "cannot be combined"),
    (["--check-parked", "agy", "--expect-new"], "go with --check-bypass"),
    (["--check-parked", "agy", "--expect-login", "valid"], "go with --check-login"),
    (["--check-supervisor", "--check-login"], "cannot be combined"),
    (["--check-supervisor", "--expect-login", "valid"], "go with --check-login"),
    (["--check-supervisor", "--expect-new"], "go with --check-bypass"),
])
def test_check_parked_and_supervisor_option_guards(argv, expected_err, capsys):
    m = load()
    with pytest.raises(SystemExit) as done:
        m.main(argv)
    assert done.value.code == 2
    assert expected_err in capsys.readouterr().err


# --- GH-1911 merge-gate round 3: whole-module identity, launchd's own pid, the log's writer ---

_RETRY_CEILING = b"BACKOFF_MIN, BACKOFF_MAX, HEALTHY_AFTER = 2, 60, 300"


def _retry_ceiling_changed(data: bytes) -> bytes:
    assert _RETRY_CEILING in data
    return data.replace(_RETRY_CEILING,
                        b"BACKOFF_MIN, BACKOFF_MAX, HEALTHY_AFTER = 2, 90, 300", 1)


def test_code_signature_covers_module_level_executable_state():
    """A replacement that differs only in a module-level assignment (a retry
    ceiling) runs different behaviour although every function body is the same;
    the loaded signature must differ from its compile, and must equal the compile
    of the very bytes that were executed."""
    source = SCRIPT.read_bytes()
    installed = _retry_ceiling_changed(source)

    def run(code_bytes):
        ns = {"__file__": str(SCRIPT), "__name__": "startup_race_check"}
        exec(compile(code_bytes, str(SCRIPT), "exec"), ns)
        return ns

    loaded = run(installed)
    m = load()
    assert loaded["BACKOFF_MAX"] == 90 and m.BACKOFF_MAX == 60
    assert loaded["LOADED_CODE_SIGNATURE"] == m.compiled_code_signature(installed, SCRIPT)
    assert loaded["LOADED_CODE_SIGNATURE"] != m.compiled_code_signature(source, SCRIPT)
    assert loaded["LOADED_CODE_SIGNATURE"] != m.LOADED_CODE_SIGNATURE
    assert run(source)["LOADED_CODE_SIGNATURE"] == m.compiled_code_signature(source, SCRIPT)


@pytest.mark.parametrize("boot_digest", ["replacement", None])
def test_supervisor_hands_off_when_only_a_module_level_constant_differs(
        tmp_path, monkeypatch, capsys, boot_digest):
    """Both startup races -- a replacement landing before the import-time digest,
    and one landing before the first readable tick -- on a file whose functions
    are all unchanged: the supervisor must not adopt and publish it."""
    installed = _installed_supervisor(tmp_path)
    m = load_script(installed, f"rc_hosts_module_constant_{boot_digest}")
    _atomic_rewrite(installed, _retry_ceiling_changed(installed.read_bytes()))
    monkeypatch.setattr(m, "BOOT_SCRIPT_DIGEST", (
        m.installed_script_digest(installed) if boot_digest else None))
    record_path = tmp_path / "supervisor.json"
    monkeypatch.setattr(m, "SUPERVISOR_RECORD", record_path)
    cfg = _empty_config(tmp_path)

    def sleep(_):
        raise SystemExit("supervisor adopted a replacement whose constants it never loaded")

    assert run_main(m, monkeypatch, tmp_path, cfg, lambda self: None,
                    sleep=sleep, exits=False) == 0
    out = capsys.readouterr().out
    assert "installed script changed" in out and "running code" in out
    assert "supervisor identity" not in out
    assert not record_path.exists()


def test_supervisor_logs_its_identity_where_the_record_lands(
        tmp_path, monkeypatch, capsys):
    installed = _installed_supervisor(tmp_path)
    m = load_script(installed, "rc_hosts_identity_marker")
    record_path = tmp_path / "supervisor.json"
    monkeypatch.setattr(m, "SUPERVISOR_RECORD", record_path)
    monkeypatch.setattr(m, "proc_started", lambda pid: "start-self")
    cfg = _empty_config(tmp_path)

    def sleep(_):
        m.signal.getsignal(m.signal.SIGTERM)(m.signal.SIGTERM, None)

    assert run_main(m, monkeypatch, tmp_path, cfg, lambda self: None,
                    sleep=sleep, exits=False) == 0
    lines = capsys.readouterr().out.splitlines()
    watching = [i for i, line in enumerate(lines) if " watching " in line]
    marker = [i for i, line in enumerate(lines) if " supervisor identity " in line]
    assert len(watching) == 1 and len(marker) == 1 and marker[0] > watching[0]
    said = json.loads(lines[marker[0]].split(" supervisor identity ", 1)[1])
    assert said == {"pid": os.getpid(), "started": "start-self"}


def test_stdout_identity_is_the_file_the_process_really_writes(tmp_path):
    """The record names the inode of the supervisor's own stdout, read by the
    process itself: a pipe or terminal names nothing."""
    import sys
    code = ("import json, sys; sys.path.insert(0, sys.argv[1]); "
            "from support import load_script; "
            "m = load_script(sys.argv[2], 'rc_hosts_stdout'); "
            "print(json.dumps(m.stdout_identity()), flush=True)")
    argv = [sys.executable, "-c", code, str(Path(__file__).resolve().parent), str(SCRIPT)]
    out = tmp_path / "out.log"
    with out.open("wb") as fh:
        done = subprocess.run(argv, stdout=fh, stderr=subprocess.PIPE, timeout=HANG_TIMEOUT)
    assert done.returncode == 0, done.stderr
    st = out.stat()
    assert json.loads(out.read_text()) == [st.st_dev, st.st_ino]
    piped = subprocess.run(argv, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                           timeout=HANG_TIMEOUT)
    assert piped.returncode == 0, piped.stderr
    assert json.loads(piped.stdout) is None


def _fake_launchctl(tmp_path, monkeypatch, body, code=0):
    stub = tmp_path / "fakebin"
    stub.mkdir(exist_ok=True)
    tool = stub / "launchctl"
    tool.write_text("#!/bin/sh\ncat <<'EOF'\n" + body + "EOF\nexit " + str(code) + "\n")
    tool.chmod(0o755)
    monkeypatch.setenv("PATH", f"{stub}:{os.environ['PATH']}")


def test_launchd_job_pid_reads_the_jobs_own_pid_line(tmp_path, monkeypatch):
    m = load()
    _fake_launchctl(tmp_path, monkeypatch,
                    "com.ccmorph.rc-hosts = {\n\tstate = running\n\tpid = 50958\n"
                    "\tsub = {\n\t\tpid = 7\n\t}\n}\n")
    assert m.launchd_job_pid("gui/501/com.ccmorph.rc-hosts") == (50958, None)
    _fake_launchctl(tmp_path, monkeypatch,
                    "com.ccmorph.rc-hosts = {\n\tstate = waiting\n}\n")
    assert m.launchd_job_pid("gui/501/com.ccmorph.rc-hosts") == (None, "launchd job not running")
    _fake_launchctl(tmp_path, monkeypatch, "Could not find service\n", code=113)
    assert m.launchd_job_pid("gui/501/com.ccmorph.rc-hosts") == (None, "launchd job unavailable")
    monkeypatch.setenv("PATH", str(tmp_path / "nowhere"))
    assert m.launchd_job_pid("gui/501/com.ccmorph.rc-hosts") == (None, "launchd job unavailable")


def test_launchd_problem_follows_real_parents_to_the_jobs_launcher(monkeypatch):
    """With the real `ps`: the supervisor is the job's pid or any descendant of it
    (a launcher runs it as a child); an unrelated live process, or pid 1, is not."""
    import sys
    m = load()
    launcher = subprocess.Popen(
        ["sh", "-c", f"{sys.executable} -c 'import time; time.sleep(60)' & wait"])
    stranger = subprocess.Popen(["sleep", "60"])
    child = None
    try:
        deadline = time.monotonic() + HANG_TIMEOUT
        while child is None and time.monotonic() < deadline:
            table = subprocess.run(["ps", "-A", "-o", "pid=,ppid="], capture_output=True,
                                   text=True, timeout=HANG_TIMEOUT).stdout.splitlines()
            kids = [int(a) for a, b in (row.split() for row in table if row.strip())
                    if int(b) == launcher.pid]
            child = kids[0] if kids else None
            time.sleep(0.05)
        assert child is not None

        def job(pid):
            monkeypatch.setattr(m, "launchd_job_pid", lambda target: (pid, None))

        job(launcher.pid)
        assert m.launchd_problem(child, "t") is None
        assert m.launchd_problem(launcher.pid, "t") is None
        assert "not the process launchd runs" in m.launchd_problem(stranger.pid, "t")
        job(stranger.pid)
        assert "not the process launchd runs" in m.launchd_problem(child, "t")
        job(1)
        assert m.launchd_problem(child, "t") == "launchd job not running"
    finally:
        if child is not None:
            os.kill(child, 9)
        for p in (launcher, stranger):
            p.kill()
            p.wait()


@pytest.mark.parametrize("case,reason", [
    ("other-process", "supervisor is not the process launchd runs for the job"),
    ("not-running", "launchd job not running"),
    ("unavailable", "launchd job unavailable"),
    ("too-deep", "supervisor is not the process launchd runs for the job"),
])
def test_check_supervisor_fails_unless_launchd_runs_the_recorded_process(
        tmp_path, monkeypatch, capsys, case, reason):
    """Record, start time and code signature all match a supervisor that launchd
    does not run for the job: only launchd's own answer fails it."""
    m, _, _ = _supervisor_check_scene(tmp_path, monkeypatch)
    if case == "other-process":
        monkeypatch.setattr(m, "launchd_job_pid", lambda target: (5150, None))
    elif case == "not-running":
        monkeypatch.setattr(m, "launchd_job_pid", lambda target: (None, "launchd job not running"))
    elif case == "unavailable":
        monkeypatch.setattr(m, "launchd_job_pid", lambda target: (None, "launchd job unavailable"))
    else:
        monkeypatch.setattr(m, "launchd_job_pid", lambda target: (3000, None))
        monkeypatch.setattr(m, "parent_pid", lambda pid: pid - 1)   # 4242 -> 3000 is 1242 deep
    assert m.main(["--check-supervisor", "--observe-seconds", "1"]) == 1
    out = capsys.readouterr()
    assert f"supervisor: FAIL {reason}" in out.out


def test_check_supervisor_accepts_a_supervisor_run_by_the_jobs_launcher(
        tmp_path, monkeypatch, capsys):
    m, _, _ = _supervisor_check_scene(tmp_path, monkeypatch)
    monkeypatch.setattr(m, "launchd_job_pid", lambda target: (4100, None))
    monkeypatch.setattr(m, "parent_pid", lambda pid: {4242: 4200, 4200: 4100}.get(pid))
    assert m.main(["--check-supervisor", "--observe-seconds", "1"]) == 0
    assert "supervisor: PASS pid 4242" in capsys.readouterr().out


def test_check_supervisor_asks_launchd_about_the_named_job(tmp_path, monkeypatch, capsys):
    m, _, _ = _supervisor_check_scene(tmp_path, monkeypatch)
    asked = []
    monkeypatch.setattr(m, "launchd_job_pid",
                        lambda target: asked.append(target) or (4242, None))
    assert m.main(["--check-supervisor", "--observe-seconds", "1",
                   "--launchd-target", "gui/501/com.ccmorph.rc-hosts"]) == 0
    assert m.main(["--check-supervisor", "--observe-seconds", "1"]) == 0
    assert asked[0] == "gui/501/com.ccmorph.rc-hosts"
    assert asked[1] == f"gui/{os.getuid()}/com.ccmorph.rc-hosts"
    with pytest.raises(SystemExit) as done:
        m.main(["--launchd-target", "x"])
    assert done.value.code == 2


def test_check_parked_fails_when_launchd_does_not_run_the_recorded_supervisor(
        tmp_path, monkeypatch, capsys):
    m, log, _, _, _ = _parked_scene(tmp_path, monkeypatch)
    monkeypatch.setattr(m, "launchd_job_pid", lambda target: (5150, None))
    assert _run_parked(m, log) == 1
    assert "not the process launchd runs" in capsys.readouterr().out


@pytest.mark.parametrize("case,reason", [
    pytest.param("other-file", "supervisor does not write to the observed log",
                 id="record-names-another-file"),
    pytest.param("unknown-file", "supervisor does not write to the observed log",
                 id="record-names-no-file"),
    pytest.param("other-pid", "current session is not the verified supervisor's",
                 id="session-written-by-another-pid"),
    pytest.param("other-start", "current session is not the verified supervisor's",
                 id="session-written-by-an-earlier-process-of-that-pid"),
    pytest.param("no-marker", "current session is not the verified supervisor's",
                 id="session-without-identity-line"),
    pytest.param("old-notice-new-session", "current session is not the verified supervisor's",
                 id="old-notice-then-an-unidentified-restart"),
    pytest.param("marker-before-last-watching", "current session is not the verified supervisor's",
                 id="identity-line-belongs-to-an-older-session"),
])
def test_check_parked_binds_the_verified_pid_to_the_log_it_observes(
        tmp_path, monkeypatch, capsys, case, reason):
    """An old parking notice plus silence in a file the verified process does not
    write must not read as parked."""
    watch = "2026-12-26 05:00:00 watching /home/x/.config/ccmorph/rc-hosts\n"
    marker = '2026-12-26 05:00:00 supervisor identity {"pid": 4242, "started": "s-4242"}\n'
    initial, record_log = watch + marker + _PARKED_NOTICE, "its-own"
    if case == "other-file":
        record_log = [1, 2]
    elif case == "unknown-file":
        record_log = None
    elif case == "other-pid":
        initial = watch + marker.replace("4242", "4343") + _PARKED_NOTICE
    elif case == "other-start":
        initial = watch + marker.replace("s-4242", "s-old") + _PARKED_NOTICE
    elif case == "no-marker":
        initial = watch + _PARKED_NOTICE
    elif case == "old-notice-new-session":
        initial = watch + marker + _PARKED_NOTICE + watch + _PARKED_NOTICE
    elif case == "marker-before-last-watching":
        initial = watch + marker + watch + _PARKED_NOTICE
    m, log, _, _, _ = _parked_scene(tmp_path, monkeypatch, initial_log=initial,
                                    record_log=record_log)
    assert _run_parked(m, log) == 1
    out = capsys.readouterr()
    assert reason in out.out + out.err
