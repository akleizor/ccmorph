"""One turn on a sub, token or provider profile writes one usage row.

A launch changes no network path: sub and token sessions keep talking to
api.anthropic.com with their own credential, and a provider session reaches its
bridge as before. What the launch adds is a Stop hook, and this runs the real
`ccmorph run` against a stub `claude` that does what Claude Code does: reads the
hook out of the generated settings, appends a turn to the transcript, and runs
the hook with the hook JSON on stdin. The composition the Go tests cannot show
is the launcher writing the hook into the session's settings and the row it
writes carrying the profile, the model, the tokens and a cost estimate.

The Remote Control host with no route is the same composition one layer out: a
`ccmorph run <sub> -- remote-control` starts the host on the subscription with
nothing fronting it, so the session the phone drives has only that Stop hook to
write its row — no adapter holds one for it.
"""
import json
import os
import shutil
import stat
import subprocess
import time
from pathlib import Path

import pytest

from support import (FAKE_SERVER_NO_DNS, HANG_TIMEOUT, anthropic_accepts_the_key,
                     needs_loopback, needs_shim, wait_until)

pytestmark = needs_shim

ROOT = Path(__file__).resolve().parents[1]


# A provider launch starts a bridge on a loopback port; a sandbox may refuse
# the bind, and the suite's one probe answers that once per process: #611.
provider_only = needs_loopback

# The stub stands in for Claude Code: it records the environment and the Stop
# hooks the launch generated, then plays one turn — one API response, written
# the way the client writes it (one transcript line per content block, all with
# the same message id and requestId) — and the Stop the client itself runs at
# the end of a turn. Started as `claude remote-control` it stands in for the
# Remote Control host instead: the session the phone drives runs in the folder
# the host serves, keeps its transcript in the account config's projects/
# directory like every session of that config dir, and cannot start at all in a
# folder the account has not trusted — the stop a headless check hits in a new
# folder, which is why such a check needs one already trusted.
CLAUDE = r'''#!/usr/bin/env python3
import datetime, json, os, re, subprocess, sys
home = os.environ["HOME"]
log = os.path.join(home, "claude.log")
def note(line):
    with open(log, "a") as f:
        f.write(line + "\n")
if any(a == "--help" for a in sys.argv[1:]):
    sys.exit(0)
note("ARGS=" + " ".join(sys.argv[1:]))
for key in ("ANTHROPIC_BASE_URL", "ANTHROPIC_UNIX_SOCKET", "HTTPS_PROXY", "https_proxy",
            "NODE_EXTRA_CA_CERTS", "CLAUDE_CONFIG_DIR", "CCMORPH_TASK", "CCMORPH_ATTEMPT",
            "_CCMORPH_USAGE_TASK", "_CCMORPH_USAGE_ATTEMPT", "_CCMORPH_USAGE_SINCE"):
    note(key + "=" + os.environ.get(key, "<unset>"))
cfg = os.environ["CLAUDE_CONFIG_DIR"]
with open(os.path.join(cfg, "settings.json")) as f:
    settings = json.load(f)
commands = [h["command"]
            for entry in settings.get("hooks", {}).get("Stop", [])
            for h in entry.get("hooks", [])]
note("STOP=" + json.dumps(commands))
usage = {"input_tokens": 10, "output_tokens": 25, "cache_read_input_tokens": 0}
blocks = [("u1", "thinking"), ("u2", "text"), ("u3", "tool_use")]
fresh = os.environ.get("CCMORPH_TEST_FRESH_TURNS") == "1"
turn = 1
if fresh:
    counter = os.path.join(home, "turn-count")
    try:
        with open(counter) as f:
            turn = int(f.read() or "0") + 1
    except (OSError, ValueError):
        turn = 1
    with open(counter, "w") as f:
        f.write(str(turn))
request = "req_e2e_%d" % turn if fresh else "req_e2e"
message = "msg_e2e_%d" % turn if fresh else "msg_e2e"
# A fresh-turn transcript is stamped when this stub writes it: the hook only
# tags a response at or after the launch's read instant, never one of its own
# fixed-past fixtures (that line stands for an earlier launch's retry).
stamp = "2026-11-05T10:00:00.000Z"
if fresh:
    stamp = datetime.datetime.now(datetime.timezone.utc).isoformat()
if "remote-control" in sys.argv[1:]:
    state = {}
    try:
        with open(os.path.join(cfg, ".claude.json")) as f:
            state = json.load(f)
    except (OSError, ValueError):
        pass
    folder = os.getcwd()
    if not state.get("projects", {}).get(folder, {}).get("hasTrustDialogAccepted"):
        note("STOPPED=Workspace not trusted: " + folder)
        sys.exit(1)
    transcript = os.path.join(cfg, "projects",
                              re.sub(r"[^A-Za-z0-9]", "-", folder), "s1.jsonl")
else:
    transcript = os.path.join(home, "transcript.jsonl")
os.makedirs(os.path.dirname(transcript), exist_ok=True)
mode = "a" if fresh and turn > 1 else "w"
with open(transcript, mode) as f:
    if mode == "w":
        f.write(json.dumps({"type": "user", "uuid": "u0",
                            "message": {"role": "user", "content": "hi"}}) + "\n")
    if os.environ.get("CCMORPH_TEST_RETRY_LINE") == "1":
        # A response an earlier launch never got a row for: the hook still owes
        # it and retries it on this pass.
        f.write(json.dumps({
            "type": "assistant", "uuid": "u-retry", "requestId": "req_retry",
            "sessionId": "0b9e5a52-1c7d-4f1e-9a43-2f6d3c8e7a10",
            "timestamp": "2026-11-05T10:00:00.000Z",
            "message": {"id": "msg_retry", "model": "claude-opus-5-5", "usage": usage},
            "content": [{"type": "text"}]}) + "\n")
    for uuid, block in blocks:
        f.write(json.dumps({
            "type": "assistant", "uuid": uuid, "requestId": request,
            "sessionId": "0b9e5a52-1c7d-4f1e-9a43-2f6d3c8e7a10",
            "timestamp": stamp,
            "message": {"id": message, "model": "claude-opus-5-5", "usage": usage},
            "content": [{"type": block}]}) + "\n")
hook_input = json.dumps({"session_id": "s1", "transcript_path": transcript,
                         "hook_event_name": "Stop"})
for command in commands:
    done = subprocess.run(["sh", "-c", command], input=hook_input, text=True,
                          capture_output=True, timeout=60)
    note("HOOK=%d %s %s" % (done.returncode, command, done.stderr.strip()))
sys.exit(0)
'''

# The bridge stub runs as its own process, so it needs the no-reverse-DNS line
# itself: HTTPServer.server_bind resolves 127.0.0.1 with getfqdn, a lookup that
# stalls past the bridge's 30s readiness budget on a macOS runner with no DNS.
CLIPROXYAPI = r'''#!/usr/bin/env python3
import http.server, json, re, socketserver, sys
''' + FAKE_SERVER_NO_DNS + r'''
socketserver.TCPServer.request_queue_size = 128
port = int(re.search(r"port: (\d+)", open(sys.argv[2]).read()).group(1))
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        data = b'{"data":[{"id":"claude-opus-5-5"}]}'
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)
    def log_message(self, *a):
        pass
http.server.HTTPServer(("127.0.0.1", port), H).serve_forever()
'''


class Box:
    """An isolated HOME and state dir holding one ccmorph install's files.

    The install sits where install.sh puts it — $XDG_CONFIG_HOME/ccmorph, the
    core at libexec/ccmorph-core — while the launcher under test runs from the
    checkout in ROOT, a build outside the install (#987). Every hook the
    launcher writes names the install's core, and that core writes the rows.
    """

    def __init__(self, home, *, install=True):
        self.home = home
        self.state = home / ".config/ccmorph"
        self.core = None
        if install:
            self.core = self.state / "libexec/ccmorph-core"
            self.core.parent.mkdir(parents=True)
            # A copy, never a link: the launch must name the install's own
            # file, and a link back to the checkout would make the two one.
            shutil.copy2(ROOT / "libexec/ccmorph-core", self.core)
            self.core.chmod(0o755)
        (self.state / "profiles").mkdir(parents=True)
        (self.state / "auth/codex").mkdir(parents=True)
        (home / "bin").mkdir()
        (home / ".claude/projects").mkdir(parents=True)
        self.script(home / "bin/claude", CLAUDE)
        self.script(home / "bin/cliproxyapi", CLIPROXYAPI)
        anthropic_accepts_the_key(home / "bin")
        state_home = home / ".local/state/ccmorph"
        (state_home / "usage").mkdir(parents=True)
        self.usage = state_home / "usage"
        now = int(time.time())
        for label in ("anthropic", "any"):
            (state_home / ("prices-owned-%s.json" % label)).write_text(json.dumps({
                "host": "owned:" + label, "fetched": now,
                "models": {"claude-opus-5-5": {"input": 4, "output": 20,
                                               "cache_read": 0.2, "cache_write": 5}}}))

    @staticmethod
    def script(path, text):
        path.write_text(text)
        path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)

    def conf(self, name, text):
        (self.state / ("%s.conf" % name)).write_text(text)

    def env(self):
        # HOMEBREW_ too: a launch looks up brew's install through
        # $HOMEBREW_PREFIX, and an inherited prefix would let a brew keg on
        # the host machine answer for this isolated home (#987).
        env = {k: v for k, v in os.environ.items()
               if k != "CLAUDECODE"
               and not k.startswith(("CCMORPH", "_CCMORPH", "CLAUDE_", "ANTHROPIC_", "XDG_", "HOMEBREW_"))}
        for k in ("HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy", "NODE_EXTRA_CA_CERTS"):
            env.pop(k, None)
        env.update(HOME=str(self.home), ZDOTDIR=str(self.home),
                   XDG_CONFIG_HOME=str(self.home / ".config"),
                   CCMORPH_STATE_DIR=str(self.state), CCMORPH_LIB_DIR=str(ROOT / "lib"),
                   CCMORPH_CONTEXT_LOCKED="1",
                   PATH=f"{self.home}/bin:{os.environ['PATH']}",
                   LANG="C.UTF-8", LC_ALL="C.UTF-8", NO_COLOR="1")
        return env

    def run(self, profile, env_extra=None, args=("-p", "hi"), cwd=None):
        env = self.env()
        env.update(env_extra or {})
        return subprocess.run([str(ROOT / "bin/ccmorph"), "run", profile, "--", *args],
                              env=env, cwd=cwd, capture_output=True, text=True,
                              timeout=HANG_TIMEOUT)

    def trust(self, profile, folder):
        """Record folder as already trusted in the account's config — the record
        ccmorph-rc's seed_trust writes for a routed host. Without it a session in
        the folder stops at `Workspace not trusted` before any turn."""
        cfg = self.state / "profiles" / profile / ".claude.json"
        data = json.loads(cfg.read_text()) if cfg.exists() else {}
        data.setdefault("projects", {})[str(Path(folder).resolve())] = {
            "hasTrustDialogAccepted": True}
        cfg.write_text(json.dumps(data))

    def log(self):
        p = self.home / "claude.log"
        return p.read_text() if p.exists() else ""

    def hooks(self):
        line = [l for l in self.log().splitlines() if l.startswith("STOP=")]
        return json.loads(line[-1][len("STOP="):]) if line else []

    def rows(self):
        if not self.usage.exists():
            return []
        # The store is sharded by UTC day folder beside any flat rows (#227).
        return sorted(p for pattern in ("*.json", "*/*.json") for p in self.usage.glob(pattern))

    def wait_rows(self, count, timeout=HANG_TIMEOUT):
        wait_until(lambda: len(self.rows()) >= count, timeout)
        return self.rows()


def one_turn(tmp_path, profile, conf):
    box = Box(tmp_path / "home")
    box.conf(profile, conf)
    out = box.run(profile)
    assert out.returncode == 0, out.stderr
    return box


@pytest.mark.parametrize("profile,conf,pricing", [
    ("sub", "type=sub\nemail=me@example.invalid\n", "anthropic"),
    ("token", "type=token\ntoken=oauth-token-xyz\n", "anthropic"),
    pytest.param("codex", "type=provider\nprovider=codex\n", "any", marks=provider_only),
])
def test_one_turn_writes_one_row_with_profile_model_tokens_and_cost(tmp_path, profile, conf, pricing):
    box = one_turn(tmp_path, profile, conf)
    files = box.wait_rows(1)
    assert len(files) == 1, [f.read_text() for f in files]
    row = json.loads(files[0].read_text())
    assert row["profile"] == profile, row
    assert row["served_model"] == "claude-opus-5-5"
    assert row["usage"]["input_tokens"] == 10
    assert row["usage"]["output_tokens"] == 25
    assert row["usage"]["estimated_cost"] > 0
    assert "cost" not in row["usage"], "nothing billed this turn, so cost must stay absent"
    assert row["complete"] is True
    text = files[0].read_text()
    assert "oauth-token-xyz" not in text and "Bearer" not in text
    hooks = box.hooks()
    assert len(hooks) == 1 and hooks[0].startswith(str(box.core) + " usage-row "), hooks
    assert "--profile " + profile in hooks[0] and "--pricing " + pricing in hooks[0]


def test_a_split_response_is_counted_once(tmp_path):
    # Claude Code writes one transcript line per content block (thinking, text,
    # tool_use) with one message id: a reader summing rows must see that turn's
    # tokens once, not once per block.
    box = one_turn(tmp_path, "sub", "type=sub\nemail=me@example.invalid\n")
    files = box.wait_rows(1)
    assert len(files) == 1, [f.name for f in files]
    rows = [json.loads(f.read_text()) for f in files]
    assert sum(r["usage"]["input_tokens"] for r in rows) == 10
    assert sum(r["usage"]["output_tokens"] for r in rows) == 25
    assert sum(r["usage"].get("estimated_cost", 0) for r in rows) == rows[0]["usage"]["estimated_cost"]


def test_a_remote_control_host_on_a_sub_profile_with_no_route_writes_one_row(tmp_path):
    """The case no launch check covered: a Remote Control host started as
    `ccmorph run <sub> -- remote-control` runs on the subscription with no route,
    so no adapter relays the session it serves and no gateway row appears — the
    profile's own Stop hook must write the turn's row. The turn is checked
    headlessly, without the phone; the session cannot start in a folder the
    account has not trusted, so the check runs in one already trusted."""
    box = Box(tmp_path / "home")
    box.conf("sub", "type=sub\nemail=me@example.invalid\n")
    folder = tmp_path / "served"
    folder.mkdir()
    box.run("sub", args=("remote-control",), cwd=folder)
    assert "Workspace not trusted" in box.log(), box.log()
    assert box.rows() == [], box.rows()
    box.trust("sub", folder)
    out = box.run("sub", args=("remote-control",), cwd=folder)
    assert out.returncode == 0, out.stderr
    files = box.wait_rows(1)
    assert len(files) == 1, [f.read_text() for f in files]
    row = json.loads(files[0].read_text())
    assert row["profile"] == "sub", row
    assert row["served_model"] == "claude-opus-5-5"
    assert row["usage"]["input_tokens"] == 10
    assert row["usage"]["output_tokens"] == 25
    assert row["usage"]["estimated_cost"] > 0
    assert "cost" not in row["usage"], "the subscription bills nothing per token"
    assert row["complete"] is True
    proxies = [l for l in box.log().splitlines() if l.startswith("HTTPS_PROXY=")]
    assert proxies[-1] == "HTTPS_PROXY=<unset>", proxies   # no route: nothing fronts the session


def test_the_session_keeps_its_own_network_path(tmp_path):
    for profile, conf in (
        ("sub", "type=sub\nemail=me@example.invalid\n"),
        ("token", "type=token\ntoken=oauth-token-xyz\n"),
    ):
        box = one_turn(tmp_path / profile, profile, conf)
        log = box.log()
        assert "ANTHROPIC_BASE_URL=<unset>" in log, log
        assert "ANTHROPIC_UNIX_SOCKET=<unset>" in log, log
        assert "HTTPS_PROXY=<unset>" in log, log
        assert "https_proxy=<unset>" in log, log
        assert "NODE_EXTRA_CA_CERTS=<unset>" in log, log
        assert box.hooks(), log
        box.wait_rows(1)


@provider_only
def test_a_provider_session_still_reaches_its_bridge(tmp_path):
    box = one_turn(tmp_path, "codex", "type=provider\nprovider=codex\n")
    assert "ANTHROPIC_BASE_URL=http://127.0.0.1:" in box.log(), box.log()
    assert "HTTPS_PROXY=<unset>" in box.log(), box.log()
    assert len(box.wait_rows(1)) == 1


# The native session the stub writes into every transcript line: the row must
# carry this exact value, whatever the launching shell exported.
NATIVE_SESSION = "0b9e5a52-1c7d-4f1e-9a43-2f6d3c8e7a10"


def joined(rows, task, session):
    """The consumer's selector: a row joins only when both keys match."""
    return [r for r in rows if r.get("task") == task and r.get("session") == session]


@provider_only
def test_codex_task_receipt(tmp_path):
    """A tagged provider launch writes the transcript row the merge gate joins:
    the exact task, the parsed attempt and the native session, priced and
    complete. The launcher carries the tag to the owned hook through its
    launcher-only pair; the public variables stay out of the child. An untagged
    follow-up in the same profile writes defaults, never a promoted tag."""
    box = Box(tmp_path / "home")
    box.conf("codex", "type=provider\nprovider=codex\n")
    tmp = tmp_path / "tmp"
    tmp.mkdir()

    before = len(box.log().splitlines())
    out = box.run("codex", {
        "CCMORPH_TASK": "issue-1205", "CCMORPH_ATTEMPT": "2",
        "CCMORPH_TEST_FRESH_TURNS": "1",
        "CLAUDE_CODE_SESSION_ID": "inherited-session-9", "TMPDIR": str(tmp)})
    assert out.returncode == 0, out.stderr
    files = box.wait_rows(1)
    assert len(files) == 1, [f.read_text() for f in files]
    row = json.loads(files[0].read_text())
    assert row["task"] == "issue-1205", row
    assert row["attempt"] == 2, row
    assert row["session"] == NATIVE_SESSION, row
    assert row["complete"] is True, row
    assert row["usage"]["estimated_cost"] > 0, row
    assert joined([row], "issue-1205", NATIVE_SESSION) == [row]
    assert joined([row], "issue-1206", NATIVE_SESSION) == []
    assert joined([row], "issue-1205", "inherited-session-9") == []
    first_id = row["response_id"]
    child = box.log().splitlines()[before:]
    assert "_CCMORPH_USAGE_TASK=issue-1205" in child, child
    assert "_CCMORPH_USAGE_ATTEMPT=2" in child, child
    assert any(l.startswith("_CCMORPH_USAGE_SINCE=") and l != "_CCMORPH_USAGE_SINCE=<unset>"
               for l in child), child
    assert "CCMORPH_TASK=<unset>" in child and "CCMORPH_ATTEMPT=<unset>" in child, child

    before = len(box.log().splitlines())
    # A folded settings layer that names the internal triple must not hand the
    # untagged launch stale metadata: the projection strips all three keys.
    (box.state / "profiles/codex/settings.profile.json").write_text(json.dumps({"env": {
        "_CCMORPH_USAGE_TASK": "stale-layer-task", "_CCMORPH_USAGE_ATTEMPT": "9",
        "_CCMORPH_USAGE_SINCE": "2026-11-05T09:00:00Z"}}))
    out = box.run("codex", {
        "CCMORPH_TEST_FRESH_TURNS": "1",
        "_CCMORPH_USAGE_TASK": "stale-task", "_CCMORPH_USAGE_ATTEMPT": "9",
        "_CCMORPH_USAGE_SINCE": "2026-11-05T09:00:00Z",
        "TMPDIR": str(tmp)})
    assert out.returncode == 0, out.stderr
    generated = json.loads((box.state / "profiles/codex/settings.json").read_text())
    assert "_CCMORPH_USAGE_TASK" not in generated.get("env", {}), generated
    assert "_CCMORPH_USAGE_ATTEMPT" not in generated.get("env", {}), generated
    assert "_CCMORPH_USAGE_SINCE" not in generated.get("env", {}), generated
    files = box.wait_rows(2)
    assert len(files) == 2, [f.read_text() for f in files]
    rows = [json.loads(f.read_text()) for f in files]
    by_id = {r["response_id"]: r for r in rows}
    assert len(by_id) == 2 and set(by_id) - {first_id}, rows
    untagged = by_id[[oid for oid in by_id if oid != first_id][0]]
    assert untagged["task"] is None and untagged["attempt"] == 1, untagged
    assert untagged["session"] == NATIVE_SESSION, untagged
    assert untagged["complete"] is True and untagged["usage"]["estimated_cost"] > 0, untagged
    assert joined(rows, "issue-1205", NATIVE_SESSION) == [row], rows
    assert joined(rows, "stale-task", NATIVE_SESSION) == [], rows
    child = box.log().splitlines()[before:]
    assert "_CCMORPH_USAGE_TASK=" in child and "_CCMORPH_USAGE_ATTEMPT=" in child, child
    assert "CCMORPH_TASK=<unset>" in child and "CCMORPH_ATTEMPT=<unset>" in child, child

    # A later launch under its own task retries a response the first launch left
    # unwritten, beside a response of its own. The retry is stamped before this
    # launch began reading, so it keeps the schema defaults: another launch's
    # spend never joins this launch's task.
    before = len(box.log().splitlines())
    out = box.run("codex", {
        "CCMORPH_TASK": "issue-1206", "CCMORPH_ATTEMPT": "3",
        "CCMORPH_TEST_FRESH_TURNS": "1", "CCMORPH_TEST_RETRY_LINE": "1",
        "TMPDIR": str(tmp)})
    assert out.returncode == 0, out.stderr
    files = box.wait_rows(4)
    assert len(files) == 4, [f.read_text() for f in files]
    rows = [json.loads(f.read_text()) for f in files]
    by_id = {r["response_id"]: r for r in rows}
    retried = by_id["msg_retry"]
    assert retried["task"] is None and retried["attempt"] == 1, retried
    assert retried["session"] == NATIVE_SESSION, retried
    assert retried["complete"] is True and retried["usage"]["estimated_cost"] > 0, retried
    fresh = by_id["msg_e2e_3"]
    assert fresh["task"] == "issue-1206" and fresh["attempt"] == 3, fresh
    assert fresh["session"] == NATIVE_SESSION, fresh
    assert joined(rows, "issue-1206", NATIVE_SESSION) == [fresh], rows
    assert joined(rows, "issue-1205", NATIVE_SESSION) == [row], rows
    child = box.log().splitlines()[before:]
    assert "_CCMORPH_USAGE_TASK=issue-1206" in child, child
    assert "CCMORPH_TASK=<unset>" in child and "CCMORPH_ATTEMPT=<unset>" in child, child


def test_an_ambient_proxy_reaches_the_session_unchanged(tmp_path):
    # ccmorph ships no transport and never sets a proxy of its own, so a caller's
    # value, and a nested launch inside the session that inherits it, are untouched.
    box = Box(tmp_path / "home")
    box.conf("sub", "type=sub\nemail=me@example.invalid\n")
    out = box.run("sub", {"HTTPS_PROXY": "http://127.0.0.1:9", "NO_PROXY": "localhost"})
    assert out.returncode == 0, out.stderr
    log = box.log()
    assert "HTTPS_PROXY=http://127.0.0.1:9" in log, log
    assert "https_proxy=<unset>" in log, log
    assert "NODE_EXTRA_CA_CERTS=<unset>" in log, log
    assert box.hooks(), log


def test_no_hook_and_no_row_for_an_apikey_or_direct_launch(tmp_path):
    for name, conf in (
        ("api", "type=apikey\napi_key=sk-test\n"),
        ("direct", "type=sub\nemail=me@example.invalid\nusage_route=direct\n"),
    ):
        box = one_turn(tmp_path / name, name, conf)
        assert box.hooks() == [], box.log()
        assert box.rows() == [], box.rows()


def test_a_direct_launch_carries_no_usage_tags(tmp_path):
    """A no-hook launch installs no row and hands its child neither the public
    task variables nor the launcher-only pair, even when an outer environment
    exported both: a direct route opts out of usage accounting whole."""
    box = Box(tmp_path / "home")
    box.conf("direct", "type=sub\nemail=me@example.invalid\nusage_route=direct\n")
    (box.state / "profiles/direct").mkdir(parents=True, exist_ok=True)
    (box.state / "profiles/direct/settings.profile.json").write_text(json.dumps({"env": {
        "_CCMORPH_USAGE_TASK": "stale-layer-task", "_CCMORPH_USAGE_ATTEMPT": "9",
        "_CCMORPH_USAGE_SINCE": "2026-11-05T09:00:00Z"}}))
    out = box.run("direct", {
        "CCMORPH_TASK": "issue-1205", "CCMORPH_ATTEMPT": "2",
        "_CCMORPH_USAGE_TASK": "stale-task", "_CCMORPH_USAGE_ATTEMPT": "9",
        "_CCMORPH_USAGE_SINCE": "2026-11-05T09:00:00Z"})
    assert out.returncode == 0, out.stderr
    assert box.hooks() == [], box.log()
    assert box.rows() == [], box.rows()
    log = box.log()
    assert "CCMORPH_TASK=<unset>" in log and "CCMORPH_ATTEMPT=<unset>" in log, log
    assert "_CCMORPH_USAGE_TASK=<unset>" in log, log
    assert "_CCMORPH_USAGE_ATTEMPT=<unset>" in log, log
    assert "_CCMORPH_USAGE_SINCE=<unset>" in log, log
    generated = json.loads((box.state / "profiles/direct/settings.json").read_text())
    assert "_CCMORPH_USAGE_TASK" not in generated.get("env", {}), generated
    assert "_CCMORPH_USAGE_ATTEMPT" not in generated.get("env", {}), generated
    assert "_CCMORPH_USAGE_SINCE" not in generated.get("env", {}), generated


def test_a_later_direct_launch_removes_the_hook_it_found(tmp_path):
    box = one_turn(tmp_path, "sub", "type=sub\nemail=me@example.invalid\n")
    assert len(box.wait_rows(1)) == 1
    box.conf("sub", "type=sub\nemail=me@example.invalid\nusage_route=direct\n")
    out = box.run("sub")
    assert out.returncode == 0, out.stderr
    assert box.hooks() == [], box.log()
    assert len(box.rows()) == 1, "the earlier turn's row is kept; this launch adds none"


def test_a_launch_repoints_a_stale_cellar_hook_onto_the_stable_path(tmp_path):
    """#287: a Homebrew install runs from the versioned Cellar dir, which an
    upgrade moves and a cleanup deletes — the usage hook a launch wrote named
    it, so every session that lived across the upgrade lost its hook. A launch
    now writes brew's stable opt path, and one that finds a hook naming an
    older version's dead Cellar path re-points it, so the session that still
    runs keeps writing its rows."""
    box = Box(tmp_path / "home")
    box.conf("sub", "type=sub\nemail=me@example.invalid\n")
    brew = tmp_path / "brew"
    tree = brew / "Cellar/ccmorph/0.5.7/libexec"
    tree.mkdir(parents=True)
    (tree / "lib").symlink_to(ROOT / "lib")
    (tree / "libexec").symlink_to(ROOT / "libexec")
    opt = brew / "opt/ccmorph"
    opt.parent.mkdir(parents=True)
    opt.symlink_to(brew / "Cellar/ccmorph/0.5.7")
    # The settings an older ccmorph wrote: its hook names that version's Cellar
    # dir, deleted by the cleanup after the upgrade.
    stale = brew / "Cellar/ccmorph/0.5.5/libexec/libexec/ccmorph-core"
    profile = box.state / "profiles/sub"
    profile.mkdir(parents=True)
    (profile / "settings.json").write_text(json.dumps({"hooks": {"Stop": [
        {"hooks": [{"type": "command", "command": str(stale) +
                    " usage-row --profile sub --pricing anthropic"}]}]}}))
    out = box.run("sub", {"CCMORPH_LIB_DIR": str(tree / "lib")})
    assert out.returncode == 0, out.stderr
    stable = str(opt / "libexec/libexec/ccmorph-core") + \
        " usage-row --profile sub --pricing anthropic"
    assert box.hooks() == [stable], (box.hooks(), box.log())
    assert len(box.wait_rows(1)) == 1, "the re-pointed hook must run and write the turn's row"


def test_a_build_with_no_install_anywhere_never_names_its_own_core(tmp_path):
    """#987: a launch ran the core of whichever build started it, and froze that
    path into the profile's live hooks — so a session launched from a worktree
    left the real profile running a missing file once the worktree was removed.
    With no install on the machine there is no durable core to name, so a live
    profile never gets this build's path: a fresh profile gets no hook at all,
    and one that already carries a hook keeps that command verbatim."""
    box = Box(tmp_path / "home", install=False)
    box.conf("sub", "type=sub\nemail=me@example.invalid\n")
    out = box.run("sub")
    assert out.returncode == 0, out.stderr
    assert box.hooks() == [], (box.hooks(), box.log())
    settings = json.loads((box.state / "profiles/sub/settings.json").read_text())
    named = [h["command"]
             for event in ("SessionStart", "Stop", "SessionEnd")
             for entry in settings.get("hooks", {}).get(event, [])
             for h in entry.get("hooks", [])
             if "ccmorph-core" in h.get("command", "")]
    assert named == [], named

    keep = "/gone/build/libexec/ccmorph-core usage-row --profile sub --pricing anthropic"
    (box.state / "profiles/sub/settings.json").write_text(json.dumps({"hooks": {"Stop": [
        {"hooks": [{"type": "command", "command": keep}]}]}}))
    out = box.run("sub")
    assert out.returncode == 0, out.stderr
    assert box.hooks() == [keep], (box.hooks(), box.log())


HOOK_EVENTS = ("SessionStart", "Stop", "SessionEnd")


def usage_hooks(state):
    """Every usage-row command the profiles under state carry, by (profile,
    event) — the hooks the harness doctor's hook-live probe reads, and the
    first word of each is the ccmorph-core a session will run."""
    found = {}
    for profile in sorted((Path(state) / "profiles").iterdir()):
        if not profile.is_dir():
            continue
        try:
            settings = json.loads((profile / "settings.json").read_text())
        except (OSError, ValueError):
            continue
        for event in HOOK_EVENTS:
            for entry in settings.get("hooks", {}).get(event, []):
                for h in entry.get("hooks", []):
                    if " usage-row " in h.get("command", ""):
                        found[(profile.name, event)] = h["command"]
    return found


def test_every_profiles_hooks_outlive_the_build_that_wrote_them(tmp_path):
    """#987's acceptance, as the harness doctor measures it: hook-live passes
    for every profile after the worktree is removed. A worktree-shaped build —
    its own lib and libexec — launches each profile; the build is deleted like
    a removed worktree; every profile's SessionStart, Stop and SessionEnd
    usage hook must still name a file that exists. Before the fix each hook
    named the deleted build, exactly the doctor's report."""
    box = Box(tmp_path / "home")
    build = tmp_path / "worktree" / "libexec"
    build.mkdir(parents=True)
    (build.parent / "lib").symlink_to(ROOT / "lib")
    built = build / "ccmorph-core"
    shutil.copy2(ROOT / "libexec/ccmorph-core", built)
    built.chmod(0o755)
    for profile, conf in (
        ("sub", "type=sub\nemail=me@example.invalid\n"),
        ("token", "type=token\ntoken=oauth-token-xyz\n"),
    ):
        box.conf(profile, conf)
        out = box.run(profile, {"CCMORPH_LIB_DIR": str(build.parent / "lib")})
        assert out.returncode == 0, out.stderr
    assert set(usage_hooks(box.state)) == {(p, e) for p in ("sub", "token") for e in HOOK_EVENTS}
    shutil.rmtree(tmp_path / "worktree")

    hooks = usage_hooks(box.state)
    for (profile, event), command in hooks.items():
        core = command.split()[0]
        assert os.path.isfile(core), (profile, event, command)
        assert str(tmp_path / "worktree") not in command, (profile, event, command)
