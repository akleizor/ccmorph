"""GH-1215: quota's own waits must not print nothing. A cold `ccmorph quota`
holds a multi-second reachability probe per gateway and a month of receipts
behind one buffered write, so the terminal sits frozen until every answer
lands. Text mode must name, on stderr and before any request, how many
gateways it is about to ask; JSON mode must gain no progress and keep stdout
one document; the wait must not change what the run answers or its exit."""
import datetime as dt
import fcntl
import json
import os
import signal
import subprocess
import threading
import http.server
from pathlib import Path

import pytest

from support import HANG_TIMEOUT, needs_loopback, wait_until

ROOT = Path(__file__).resolve().parents[1]

NOTICE_ONE = "ccmorph: checking 1 gateway…"
NOTICE_TWO = "ccmorph: checking 2 gateways…"
NOTICE_ALL = "ccmorph: checking quota…"
DEAD = "http://127.0.0.1:1"  # nothing listens there: the probe refuses fast
KEY = "{{SECRET_1215probekey1}}"


def quota_env(tmp_path):
    """An isolated quota home: confs under CCMORPH_STATE_DIR, the receipts
    store under XDG_STATE_HOME, and no route off the machine — proxy variables
    are dropped so the probe answers the address the profile spells, and
    NO_PROXY pins loopback the same way for any runner that kept them."""
    home = tmp_path / "home"
    state = tmp_path / "state"
    store = tmp_path / "state" / "ccmorph" / "usage"
    home.mkdir(parents=True)
    state.mkdir(parents=True)
    (tmp_path / "tmp").mkdir(parents=True, exist_ok=True)
    env = {k: v for k, v in os.environ.items()
           if k.lower() not in ("http_proxy", "https_proxy", "all_proxy",
                                "ftp_proxy", "no_proxy")}
    env.update(HOME=str(home), TMPDIR=str(tmp_path / "tmp"),
               CCMORPH_STATE_DIR=str(state), XDG_STATE_HOME=str(tmp_path / "state"),
               CCMORPH_LIB_DIR=str(ROOT / "lib"),
               NO_PROXY="127.0.0.1,localhost", NO_COLOR="1",
               LANG="C.UTF-8", LC_ALL="C.UTF-8")
    return env, state, store


def gateway(state, name, base, key=KEY):
    conf = f"type=apikey\nbase_url={base}\napi_key={key}\n" if key else \
        f"type=apikey\nbase_url={base}\n"
    (state / f"{name}.conf").write_text(conf)


def one_receipt(store, profile="gwa"):
    """A current-month receipt: the store exists, reads, and has a row for
    the profile, so an exit code here never stands in for an unread store."""
    store.mkdir(parents=True, exist_ok=True)
    (store / "1.json").write_text(json.dumps({
        "schema": 1, "response_id": "r-1215",
        "timestamp": dt.datetime.now(dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "profile": profile, "complete": True,
        "usage": {"input_tokens": 10, "cost": 0.5}}))


def run_quota(env, run_dir, *args):
    """`ccmorph quota …` with stdout and stderr redirected to files, the way
    a person pipes it: a pipe is exactly where the silence reads as a hang.
    Returns the CompletedProcess with .out_path/.err_path for stream reads
    taken while the child is still running."""
    run_dir.mkdir(parents=True, exist_ok=True)
    out_path = run_dir / "quota.stdout"
    err_path = run_dir / "quota.stderr"
    with open(out_path, "w") as out, open(err_path, "w") as err:
        result = subprocess.run([str(ROOT / "bin/ccmorph"), "quota", *args],
                                env=env, stdout=out, stderr=err,
                                stdin=subprocess.DEVNULL, timeout=HANG_TIMEOUT)
    result.out_path, result.err_path = out_path, err_path
    return result


def _stream_text(path):
    try:
        return path.read_text()
    except FileNotFoundError:
        return ""


def _wait_for(text_of, needle):
    assert wait_until(lambda: needle in text_of(), HANG_TIMEOUT), \
        f"never saw {needle!r} in the redirected stream"


class _RecordingGateway(http.server.BaseHTTPRequestHandler):
    """The stub endpoint, answering at once and recording each request's path
    and the key it arrived with — so a test can see a keychain reference came
    through as the secret it names. Capture stderr at request entry too."""

    def do_GET(self):
        self.server.notice_at_probe = self.server.stderr_path.read_text()
        with open(self.server.log, "a") as f:
            f.write(self.path + "|" + self.headers.get("x-api-key", "") + "\n")
        body = b'{"data":[]}'
        self.send_response(200)
        self.send_header("content-length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


class _HeldGateway(http.server.BaseHTTPRequestHandler):
    """The stub endpoint: it marks each arrival, holds the reply until the
    test releases it, and answers 200 then. Threading so several profiles'
    probes are in flight at once, as on a real cold run."""

    def do_GET(self):
        with open(self.server.entries, "a") as f:
            f.write(self.path + "\n")
        waited = 0.0
        while not os.path.exists(self.server.release) and waited < HANG_TIMEOUT:
            threading.Event().wait(0.05)
            waited += 0.05
        body = b'{"data":[]}'
        try:
            self.send_response(200)
            self.send_header("content-length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
        except OSError:
            pass  # the probe's own bound ended the request; the row it joins says so

    def log_message(self, *args):
        pass


@needs_loopback  # the stub gateway binds a real port
def test_quota_progress_issue_1215(tmp_path):
    """The count is on stderr while the first probes are still held, before
    any row exists; then the rows arrive in order and the run exits 0."""
    env, state, store = quota_env(tmp_path)
    one_receipt(store)
    server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _HeldGateway)
    server.entries = str(tmp_path / "entries")
    server.release = str(tmp_path / "release")
    threading.Thread(target=server.serve_forever, daemon=True).start()
    try:
        base = f"http://127.0.0.1:{server.server_address[1]}"
        gateway(state, "gwa", base)
        gateway(state, "gwb", base)
        out_path, err_path = tmp_path / "quota.stdout", tmp_path / "quota.stderr"
        proc = subprocess.Popen([str(ROOT / "bin/ccmorph"), "quota"], env=env,
                                stdout=open(out_path, "w"),
                                stderr=open(err_path, "w"),
                                stdin=subprocess.DEVNULL, start_new_session=True)
        try:
            entries = Path(server.entries)
            assert wait_until(lambda: entries.exists()
                              and len(entries.read_text().splitlines()) >= 2,
                              HANG_TIMEOUT), "both probes never arrived at the stub"
            err_now = _stream_text(err_path)
            assert err_now.startswith(NOTICE_TWO + "\n"), err_now
            # The report is still the one write at the end: nothing verdict-
            # shaped has printed while the probes are held.
            assert _stream_text(out_path) == "", _stream_text(out_path)
        finally:
            Path(server.release).touch()
            try:
                proc.wait(timeout=HANG_TIMEOUT)
            except subprocess.TimeoutExpired:
                os.killpg(proc.pid, signal.SIGKILL)
                proc.wait(timeout=HANG_TIMEOUT)
        assert proc.returncode == 0, _stream_text(err_path)
        out = _stream_text(out_path)
        assert "gwa" in out and "gwb" in out, out
        assert out.index("gwa") < out.index("gwb"), out
        assert _stream_text(err_path).count("ccmorph: checking") == 1
        # A progress line carries no credential and no URL: it names the work.
        for line in _stream_text(err_path).splitlines():
            if "checking" in line:
                assert KEY not in line and "127.0.0.1" not in line, line
    finally:
        Path(server.release).touch()
        server.shutdown()
        server.server_close()


def test_quota_progress_counts_named_mixed_and_stays_quiet_issue_1215(tmp_path):
    """Only rows that can send the reachability request count; JSON gains no
    progress on either stream; the existing skipped-conf notices and the
    empty run's report keep their shape."""
    env, state, store = quota_env(tmp_path)
    one_receipt(store, profile="gwa")

    # Named profile: one askable gateway.
    gateway(state, "gwa", DEAD)
    result = run_quota(env, tmp_path / "named", "gwa")
    assert result.returncode == 0, _stream_text(result.err_path)
    assert _stream_text(result.err_path).startswith(NOTICE_ONE + "\n"), \
        _stream_text(result.err_path)
    assert "gwa" in _stream_text(result.out_path)

    # Mixed selection: the keyless row cannot be asked, and the conf the
    # listing already skips (GH-915) still sends nothing: the count stays 1
    # and the skip notice keeps printing on stderr beside the notice.
    gateway(state, "gwnokey", DEAD, key=None)
    (state / "bad name.conf").write_text("type=apikey\napi_key=x\n")
    result = run_quota(env, tmp_path / "mixed")
    assert result.returncode == 0, _stream_text(result.err_path)
    # The skip notice is the launcher's, older than the core's notice; the
    # count itself must still be the run's only "checking" line.
    err = _stream_text(result.err_path)
    assert NOTICE_ONE in err, err
    assert err.count("ccmorph: checking") == 1, err
    assert "skipping invalid profile" in err, err
    out = _stream_text(result.out_path)
    assert "gwa" in out and "gwnokey" in out
    assert out.index("gwa") < out.index("gwnokey"), out
    for line in err.splitlines():
        if "checking" in line:
            assert KEY not in line and "127.0.0.1" not in line, line

    # JSON: no progress on either stream, stdout still one document, and the
    # skipped-conf notice still prints — on stderr, not inside the document.
    result = run_quota(env, tmp_path / "json", "--json")
    assert result.returncode == 0, _stream_text(result.err_path)
    err = _stream_text(result.err_path)
    assert "checking" not in err, err
    assert "skipping invalid profile" in err, err
    doc = json.loads(_stream_text(result.out_path))
    names = [p["profile"] for p in doc["profiles"]]
    assert names == ["gwa", "gwnokey"], names

    # Nothing askable but work to do still names the work: gateway rows with
    # no endpoint and no key read receipts only.
    (state / "gwa.conf").write_text("type=apikey\n")
    (state / "gwnokey.conf").write_text("type=apikey\n")
    (state / "bad name.conf").unlink()
    result = run_quota(env, tmp_path / "noask")
    assert result.returncode == 0, _stream_text(result.err_path)
    assert _stream_text(result.err_path).startswith(NOTICE_ALL + "\n"), \
        _stream_text(result.err_path)

    # The empty and only-skipped runs print the existing report, stay silent,
    # and exit 0.
    for f in state.glob("*.conf"):
        f.unlink()
    result = run_quota(env, tmp_path / "empty")
    assert result.returncode == 0, _stream_text(result.err_path)
    assert "No profiles" in _stream_text(result.out_path)
    assert "checking" not in _stream_text(result.err_path)
    (state / "bad name.conf").write_text("type=apikey\napi_key=x\n")
    result = run_quota(env, tmp_path / "only-skipped")
    assert result.returncode == 0, _stream_text(result.err_path)
    assert "No profiles" in _stream_text(result.out_path)
    assert "checking" not in _stream_text(result.err_path)


@pytest.mark.parametrize(("extra", "reason"), [
    ("bogus_key=1\n", "unknown key 'bogus_key'"),
    ("email=test\n", "remove the key 'email'"),
], ids=["unknown-key", "wrong-type-key"])
@pytest.mark.parametrize("mode", ["all", "named", "json", "mixed"])
def test_quota_schema_invalid_profiles_are_not_announced_issue_1215(tmp_path, extra, reason, mode):
    env, state, store = quota_env(tmp_path)
    one_receipt(store)
    gateway(state, "broken", DEAD)
    with (state / "broken.conf").open("a") as conf:
        conf.write(extra)
    if mode == "mixed":
        gateway(state, "gwa", DEAD)
    args = {"named": ("broken",), "json": ("--json",)}.get(mode, ())
    result = run_quota(env, tmp_path / mode, *args)
    err = _stream_text(result.err_path)
    out = _stream_text(result.out_path)
    assert result.returncode == 0, err
    assert "skipping invalid profile 'broken'" in err, err
    assert reason in err, err
    if mode == "json":
        assert json.loads(out)["profiles"] == []
    elif mode == "mixed":
        assert "gwa" in out and "broken" not in out, out
    else:
        assert out.strip() == "No profiles."
    checking = [line for line in err.splitlines() if line.startswith("ccmorph: checking")]
    assert checking == ([NOTICE_ONE] if mode == "mixed" else []), err


def test_quota_announces_legacy_proxy_as_a_gateway_issue_1215(tmp_path):
    env, state, store = quota_env(tmp_path)
    one_receipt(store)
    (state / "gwa.conf").write_text(f"type=proxy\nbase_url={DEAD}\napi_key={KEY}\n")
    result = run_quota(env, tmp_path / "legacy")
    err = _stream_text(result.err_path)
    assert result.returncode == 0, err
    assert "gwa" in _stream_text(result.out_path)
    assert err.splitlines() == [NOTICE_ONE], err


@needs_loopback  # the stub gateway binds a real port
def test_quota_notice_precedes_the_credential_read_issue_1215(tmp_path):
    """A keychain item is a read too: the launcher resolves every profile's
    credential before the core sees a line, and a keychain that takes its time
    holds the whole report the way a cold probe does. Name that wait before
    counting: the reference must still resolve before it can count as a
    gateway credential, and the resolved key must reach exactly one probe."""
    env, state, store = quota_env(tmp_path)
    one_receipt(store)
    bindir = tmp_path / "bin"
    bindir.mkdir()
    started, release, done = (tmp_path / "sec.started", tmp_path / "sec.release",
                              tmp_path / "sec.done")
    security = bindir / "security"
    security.write_text("#!/bin/sh\n"
                        f"touch '{started}'\n"
                        f"while [ ! -e '{release}' ]; do sleep 0.05; done\n"
                        "printf 'sk-held-1215\\n'\n"
                        f"touch '{done}'\n")
    security.chmod(0o755)
    env["PATH"] = f"{bindir}:{env['PATH']}"
    server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _RecordingGateway)
    server.log = str(tmp_path / "gateway.log")
    threading.Thread(target=server.serve_forever, daemon=True).start()
    try:
        base = f"http://127.0.0.1:{server.server_address[1]}"
        (state / "gwa.conf").write_text(
            f"type=apikey\nbase_url={base}\napi_key=keychain:acct-1215\n")
        out_path, err_path = tmp_path / "quota.stdout", tmp_path / "quota.stderr"
        server.stderr_path = err_path
        proc = subprocess.Popen([str(ROOT / "bin/ccmorph"), "quota"], env=env,
                                stdout=open(out_path, "w"),
                                stderr=open(err_path, "w"),
                                stdin=subprocess.DEVNULL, start_new_session=True)
        try:
            assert wait_until(started.exists, HANG_TIMEOUT), "the credential read never started"
            _wait_for(lambda: _stream_text(err_path), "ccmorph: reading stored credentials…\n")
            # The stub has not printed the secret yet — the notice is older
            # than the credential read that guards the whole report, and
            # nothing has left the machine.
            assert not done.exists(), "the credential read answered before the notice was checked"
            assert not Path(server.log).exists(), "a request left before the credential answered"
            err_now = _stream_text(err_path)
            assert "ccmorph: checking" not in err_now, err_now
            assert "sk-held" not in err_now and "acct-1215" not in err_now, err_now
        finally:
            release.touch()
            try:
                proc.wait(timeout=HANG_TIMEOUT)
            except subprocess.TimeoutExpired:
                os.killpg(proc.pid, signal.SIGKILL)
                proc.wait(timeout=HANG_TIMEOUT)
        assert proc.returncode == 0, _stream_text(err_path)
        err = _stream_text(err_path)
        assert err.count("ccmorph: checking") == 1, err
        assert NOTICE_ONE in err, err
        assert server.notice_at_probe.splitlines() == [
            "ccmorph: reading stored credentials…", NOTICE_ONE], server.notice_at_probe
        log = Path(server.log).read_text().splitlines()
        assert len(log) == 1 and log[0].startswith("/v1/models"), log
        assert log[0].split("|")[1] == "sk-held-1215", \
            f"the keychain reference never reached the probe: {log}"
        out = _stream_text(out_path)
        assert "gwa" in out, out
    finally:
        release.touch()
        server.shutdown()
        server.server_close()


@pytest.mark.parametrize("case", ["only-failed", "mixed-failed", "mixed-empty", "json"])
def test_quota_counts_only_resolved_credentials_issue_1215(tmp_path, case):
    env, state, store = quota_env(tmp_path)
    one_receipt(store)
    bindir = tmp_path / "bin"
    bindir.mkdir()
    security = bindir / "security"
    security.write_text("#!/bin/sh\nexit " + ("0" if case == "mixed-empty" else "1") + "\n")
    security.chmod(0o755)
    env["PATH"] = f"{bindir}:{env['PATH']}"
    gateway(state, "broken", DEAD, key="keychain:" + "unavailable-1215")
    if case.startswith("mixed"):
        gateway(state, "gwa", DEAD)
    result = run_quota(env, tmp_path / "run", *(("--json",) if case == "json" else ()))
    err, out = _stream_text(result.err_path), _stream_text(result.out_path)
    assert result.returncode == 0, err
    if case != "mixed-empty":
        assert "skipping invalid profile 'broken'" in err, err
    counts = [line for line in err.splitlines() if line.startswith("ccmorph: checking")]
    assert counts == ([NOTICE_ONE] if case.startswith("mixed") else []), err
    if case == "json":
        assert json.loads(out)["profiles"] == [], out
        assert "reading stored credentials" not in err, err
    else:
        assert err.splitlines()[0] == "ccmorph: reading stored credentials…", err
        assert "unavailable-1215" not in err and DEAD not in err, err
    if case == "only-failed":
        assert out.strip() == "No profiles.", out
    if case.startswith("mixed"):
        assert "gwa" in out, out
        assert ("broken" in out) == (case == "mixed-empty"), out


@pytest.mark.parametrize("base, checked", [
    ("ftp://127.0.0.1:1", False),
    ("ws://127.0.0.1:1", False),
    ("//127.0.0.1:1", None),
    (DEAD, False),
])
def test_quota_preserves_unsendable_endpoint_verdict_issue_1215(tmp_path, base, checked):
    env, state, store = quota_env(tmp_path)
    one_receipt(store)
    gateway(state, "gwa", base)
    result = run_quota(env, tmp_path / "text")
    err, out = _stream_text(result.err_path), _stream_text(result.out_path)
    assert result.returncode == 0, err
    assert err.splitlines() == [NOTICE_ONE if base == DEAD else NOTICE_ALL], err
    assert ("check it: ccmorph doctor gwa" in out) == (checked is False), out
    result = run_quota(env, tmp_path / "json", "--json")
    assert result.returncode == 0, _stream_text(result.err_path)
    assert _stream_text(result.err_path) == ""
    row, = json.loads(_stream_text(result.out_path))["profiles"]
    if checked is None:
        assert "checked" not in row, row
    else:
        assert row["checked"] is checked, row


def test_quota_exit_codes_issue_1215(tmp_path):
    """The progress work changes nothing about what the run answers: an
    unreachable gateway over readable receipts still exits 0, a store the run
    could not read whole still exits 1 in both modes, and argument refusals
    keep their codes."""
    env, state, store = quota_env(tmp_path)
    gateway(state, "gwa", DEAD)

    # Unreachable endpoint, readable receipts: exit 0 in text and JSON.
    one_receipt(store)
    result = run_quota(env, tmp_path / "dead", "gwa")
    assert result.returncode == 0, _stream_text(result.err_path)
    result = run_quota(env, tmp_path / "dead-json", "gwa", "--json")
    assert result.returncode == 0, _stream_text(result.err_path)
    doc = json.loads(_stream_text(result.out_path))
    assert doc["profiles"][0]["checked"] is False, doc
    assert doc["profiles"][0]["spend"]["month_usd"] == 0.5, doc

    # The store held by a compaction is not an empty month: the run refuses
    # in both modes (the held-lock pattern of hang_bound_test.py: the holder
    # inside this test so the bound is the test's own, and a cold store whose
    # day folder forces the rebuild that asks for the lock).
    env2, state2, store2 = quota_env(tmp_path / "held")
    gateway(state2, "gwa", DEAD)
    day = (dt.datetime.now(dt.timezone.utc) - dt.timedelta(days=3)).strftime("%Y-%m-%d")
    (store2 / day).mkdir(parents=True)
    (store2 / day / "row_0.json").write_text(json.dumps({
        "schema": 1, "response_id": "held-1215", "timestamp": f"{day}T09:00:00Z",
        "profile": "gwa", "complete": True,
        "usage": {"input_tokens": 10, "cost": 0.5}}))
    with open(store2 / ".move.lock", "w") as held:
        fcntl.flock(held, fcntl.LOCK_EX | fcntl.LOCK_NB)
        for mode, args in (("text", ()), ("json", ("--json",))):
            result = run_quota(env2, tmp_path / f"held-{mode}", "gwa", *args)
            assert result.returncode == 1, f"{mode}: exit {result.returncode}"
            said = _stream_text(result.out_path) + _stream_text(result.err_path)
            assert "usage store busy" in said, mode

    # Argument refusals unchanged: a second profile word is 2, a missing
    # profile 1.
    result = run_quota(env, tmp_path / "extra", "gwa", "another")
    assert result.returncode == 2, result.returncode
    result = run_quota(env, tmp_path / "gone", "nosuch")
    assert result.returncode == 1, result.returncode
