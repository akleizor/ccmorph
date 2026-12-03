#!/usr/bin/env python3
"""#1201 discrimination — does the merge-gate screener's isolated init omit
ccmorph's usage producer, or load it and fail to write a usable receipt?

The gate's spend check reads ccmorph usage receipts (schema 1 rows under the
state dir's usage store). Landing logs say Codex screeners answer with
structured output but no receipt. The screener's launch carries an explicit
per-run settings file and an empty --setting-sources value, while the profile's
generated settings carry ccmorph's owned Stop/SessionStart/SessionEnd hook.
Which side drops the producer decides the fix's owner, and a green answer or a
zero hook exit proves nothing either way — so this runs the REAL Claude Code
binary against a loopback stub (no network, no credentials, no paid turn) in
three cases:

  A  the screener's current initialization: explicit settings file (env and
     permissions, no hooks — the shape of the harness's per-run file),
     --setting-sources "", and a generated user settings file (CLAUDE_CONFIG_DIR
     /settings.json) carrying the owned command plus canaries in every source.
  B  the same run whose explicit file additionally carries only the owned
     accounting hook, wrapped by a diagnostic entry marker before exec of the
     real writer — the control's producer must be ccmorph's, unmodified.
  D  ccmorph's own writer run directly on a synthetic transcript in a separate
     isolated store, then again over the same file: the writer and its cursor
     alone, apart from any CLI.

Verdicts (this is a discriminator, not a wish):
  omission  — A: clean answer, no hook entry, no receipt — while B: entry and a
              complete, priceable receipt keyed to the run's exact session —
              and D writes too. The producer is omitted by the initialization;
              the fix belongs in the caller's own settings file, which an
              empty --setting-sources still loads for hooks (B proves it). exit 0
  loaded-failure — A entered but produced no receipt: the first failing seam is
              printed (event entered? cursor? transcript fields? D's result).
              exit 1
  inconclusive — any control that did not run, or A entered and wrote (not
              reproduced here). Stop before any product edit. exit 2

Ticket note: rows carry task=null/attempt=1 for these runs. Whether the gate's
selector joins by ticket or by exact session is the harness's; this test
records the row's task/attempt and never fabricates one.

Provenance: argv and explicit-file shape mirror the live launcher's per-run
invocation (a file passed via --settings, restricted --setting-sources, env and
permissions keys, no hooks); endpoint, credentials and paths are fixtures.
Frontend canary: proves what the CLI loads and fires, not what a backend
accepts. Binary: --claude-bin, else $CLAUDE_BIN, else `which claude`.

Usage:
    make shim
    python3 tests/native_isolated_usage_smoke.py [--claude-bin /path/to/claude]
"""
import argparse
import json
import os
import re
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
CORE = str(ROOT / "libexec" / "ccmorph-core")
MODEL = "gpt-6-luna"
PROFILE = "nativeiso"
# Every path the child could read shared state from; all stay private.
SANDBOX_DIRS = ("home", "config", "secure", "xdg", "xdgstate", "project", "tmp",
                "markers", "store")
UUID_RE = re.compile(r"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")


def _sse(events):
    return "".join(f"event:{e}\ndata:{json.dumps(d)}\n\n" for e, d in events).encode()


def make_sse(msg_id):
    """One fake streamed Messages response for MODEL with fixed nonzero usage."""
    head = ("message_start", {"type": "message_start", "message": {
        "id": msg_id, "type": "message", "role": "assistant", "model": MODEL,
        "content": [], "stop_reason": None, "stop_sequence": None,
        "usage": {"input_tokens": 11, "output_tokens": 0}}})
    mid = [("content_block_start", {"type": "content_block_start", "index": 0,
                                    "content_block": {"type": "text", "text": ""}}),
           ("content_block_delta", {"type": "content_block_delta", "index": 0,
                                    "delta": {"type": "text_delta", "text": "ok"}})]
    return _sse([head, *mid,
                 ("content_block_stop", {"type": "content_block_stop", "index": 0}),
                 ("message_delta", {"type": "message_delta",
                                    "delta": {"stop_reason": "end_turn",
                                              "stop_sequence": None},
                                    "usage": {"input_tokens": 11, "output_tokens": 7}}),
                 ("message_stop", {"type": "message_stop"})])


class Stub(BaseHTTPRequestHandler):
    """Records every request; answers locally. Every turn answers end_turn text."""

    protocol_version = "HTTP/1.1"
    records = []
    msg_prefix = "msg_iso"

    def log_message(self, format, *args):  # noqa: A002 - stdlib signature
        pass

    def do_POST(self):
        raw = self.rfile.read(int(self.headers.get("content-length") or 0))
        try:
            body = json.loads(raw)
        except ValueError:
            body = {}
        path = self.path.split("?", 1)[0]
        Stub.records.append({"path": path, "body": body})
        if path == "/v1/messages/count_tokens":
            payload, ctype = json.dumps({"input_tokens": 10}).encode(), "application/json"
        elif path == "/v1/messages":
            n = len([r for r in Stub.records if r["path"] == "/v1/messages"])
            payload = make_sse("%s_%d" % (Stub.msg_prefix, n))
            ctype = "text/event-stream"
        else:
            self.send_response(404)
            self.send_header("content-length", "0")
            self.end_headers()
            return
        self.send_response(200)
        self.send_header("content-type", ctype)
        self.send_header("content-length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)


def run_cli(argv, cwd, env, timeout):
    """Bounded subprocess: kills the whole process group, never leaks a child."""
    proc = subprocess.Popen(argv, cwd=str(cwd), env=env, stdin=subprocess.DEVNULL,
                            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
                            start_new_session=True)
    try:
        out, err = proc.communicate(timeout=timeout)
        return proc.returncode, out, err
    except subprocess.TimeoutExpired:
        try:
            os.killpg(os.getpgid(proc.pid), signal.SIGKILL)
        except (ProcessLookupError, PermissionError):
            proc.kill()
        out, err = proc.communicate()
        return "TIMEOUT", out, err


def hook_entry(command):
    return {"hooks": [{"type": "command", "command": command}]}


def sandbox(tmp):
    dirs = {name: tmp / name for name in SANDBOX_DIRS}
    for directory in dirs.values():
        directory.mkdir(parents=True)
    os.chmod(tmp, 0o700)
    # The state dir the writer prices and writes from: one pinned fake price,
    # in the store's own cache spelling (host owned:<pricing label>), fresh
    # enough that the cached-only hook accepts it.
    state = dirs["xdgstate"] / "ccmorph"
    state.mkdir(parents=True, exist_ok=True)
    (state / "prices-owned-any.json").write_text(json.dumps({
        "host": "owned:any", "fetched": int(time.time()),
        "models": {MODEL: {"input": 15.0, "output": 75.0}}}))
    return dirs


def wrapped_writer(tmp, dirs, marker, profile):
    """The owned command with an entry marker before exec — the diagnostic.

    The marker holds one fixed word: no prompt, no token, no hook payload.
    Everything else is ccmorph's own command, word for word: the core, the
    usage-row verb, this profile and the provider pricing the launch names.
    """
    script = tmp / ("%s.sh" % marker)
    script.write_text("#!/bin/sh\necho entered >> %s/%s\nexec %s \"$@\"\n"
                      % (dirs["markers"], marker, CORE))
    script.chmod(0o755)
    return "%s usage-row --profile %s --pricing any" % (script, profile)


def child_env(dirs, port):
    # Nothing inherited may reach the child: no Claude/Anthropic/ccmorph vars,
    # no proxy vars — it must find only this sandbox's settings and store.
    env = {k: v for k, v in os.environ.items()
           if not (k.startswith(("CLAUDE", "ANTHROPIC", "CCMORPH", "_CCMORPH"))
                   or k.endswith("_PROXY") or k in ("no_proxy", "NO_PROXY"))}
    env.update({"HOME": str(dirs["home"]), "CLAUDE_CONFIG_DIR": str(dirs["config"]),
                "CLAUDE_SECURESTORAGE_CONFIG_DIR": str(dirs["secure"]),
                "XDG_CONFIG_HOME": str(dirs["xdg"]), "XDG_STATE_HOME": str(dirs["xdgstate"]),
                "TMPDIR": str(dirs["tmp"]),
                "ANTHROPIC_BASE_URL": "http://127.0.0.1:%d" % port,
                "ANTHROPIC_API_KEY": "dummy-iso-key",
                "CCMORPH_STATE_DIR": str(dirs["store"]),
                "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
                "no_proxy": "*", "NO_PROXY": "*",
                "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1"})
    return env


def seed_settings(dirs, tmp, profile):
    """The generated Codex user settings, as a ccmorph launch lays them: the
    owned hook on SessionStart, Stop and SessionEnd — plus one canary command
    in every source the screener's empty --setting-sources excludes."""
    command = wrapped_writer(tmp, dirs, "seeded-entry", profile)
    gen = {"hooks": {event: [hook_entry(command)]
                     for event in ("SessionStart", "Stop", "SessionEnd")},
           "env": {}}
    gen["hooks"]["Stop"].append(
        hook_entry("echo ran >> %s/canary-user" % dirs["markers"]))
    (dirs["config"] / "settings.json").write_text(json.dumps(gen))
    (dirs["project"] / ".claude").mkdir(parents=True, exist_ok=True)
    (dirs["project"] / ".claude" / "settings.json").write_text(json.dumps(
        {"hooks": {"Stop": [hook_entry("echo ran >> %s/canary-project" % dirs["markers"])]}}))
    (dirs["project"] / ".claude" / "settings.local.json").write_text(json.dumps(
        {"hooks": {"Stop": [hook_entry("echo ran >> %s/canary-local" % dirs["markers"])]}}))


def explicit_file(tmp, dirs, profile, with_hook):
    """The caller's per-run settings file: the harness's shape — env and
    permissions keys, no hooks — and the control's second copy with only the
    owned accounting hook added."""
    settings = {"env": {"BASH_MAX_TIMEOUT_MS": "60000"},
                "permissions": {"defaultMode": "acceptEdits"}}
    if with_hook:
        command = wrapped_writer(tmp, dirs, "explicit-entry", profile)
        settings["hooks"] = {event: [hook_entry(command)]
                             for event in ("SessionStart", "Stop", "SessionEnd")}
    path = tmp / ("explicit-%s.json" % ("hook" if with_hook else "current"))
    path.write_text(json.dumps(settings))
    return path


def read_receipts(dirs, session):
    """Every receipt this run's store holds for this exact session. The store
    is paths.StateDir()/usage: XDG_STATE_HOME keeps it inside the sandbox."""
    base = dirs["xdgstate"] / "ccmorph" / "usage"
    rows = []
    if not base.exists():
        return rows
    for path in sorted(base.rglob("*.json")) + sorted(base.rglob("*.jsonl")):
        for line in path.read_text().splitlines():
            try:
                row = json.loads(line)
            except ValueError:
                continue
            if row.get("session") == session:
                rows.append(row)
    return rows


def canaries(dirs):
    return sorted(p.name for p in dirs["markers"].glob("canary-*"))


def run_case(claude_bin, label, with_hook, port, timeout):
    tmp = Path(tempfile.mkdtemp(prefix="ccmorph-iso-smoke-"))
    dirs = sandbox(tmp)
    Stub.records = []
    Stub.msg_prefix = "msg_iso_%s" % ("hook" if with_hook else "current")
    try:
        seed_settings(dirs, tmp, PROFILE)
        sfile = explicit_file(tmp, dirs, PROFILE, with_hook)
        # The screener's initialization: an explicit file and an empty
        # --setting-sources value; only --settings differs between the cases.
        argv = [str(claude_bin), "-p", "Reply with the single word: ok",
                "--output-format", "json", "--setting-sources", "",
                "--strict-mcp-config", "--mcp-config", '{"mcpServers":{}}',
                "--disable-slash-commands", "--permission-mode", "dontAsk",
                "--settings", str(sfile)]
        rc, out, err = run_cli(argv, dirs["project"], child_env(dirs, port), timeout)
        result = None
        try:
            result = json.loads(out)
        except ValueError:
            pass
        calls = [r for r in Stub.records if r["path"] == "/v1/messages"]
        session = result.get("session_id") if isinstance(result, dict) else None
        entered = (dirs["markers"] / ("explicit-entry" if with_hook else "seeded-entry")).exists()
        receipts = read_receipts(dirs, session) if session else []
        case = {"label": label, "exit": rc, "result": result, "session": session,
                "calls": len(calls), "entered": entered, "receipts": receipts,
                "canaries": canaries(dirs), "stderr_tail": (err or "").strip().splitlines()[-4:]}
        print(f"\n=== {label}: exit={rc} calls={case['calls']} "
              f"session={session} hook_entered={entered} receipts={len(receipts)} "
              f"canaries={case['canaries']}")
        if not isinstance(result, dict) or result.get("type") != "result":
            for line in case["stderr_tail"]:
                print(f"    stderr: {line[:200]}")
        return case
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


def direct_writer_case():
    """ccmorph's own writer, run directly on a synthetic transcript in its own
    isolated store — twice, so a repeated delivery of the same lines is covered."""
    tmp = Path(tempfile.mkdtemp(prefix="ccmorph-iso-direct-"))
    dirs = sandbox(tmp)
    try:
        session = str(uuid.uuid4())
        transcript = tmp / "synthetic.jsonl"
        usage = {"input_tokens": 11, "output_tokens": 7,
                 "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0}
        with open(transcript, "w") as f:
            f.write(json.dumps({"type": "user", "uuid": "u0", "sessionId": session,
                                "message": {"role": "user", "content": "hi"}}) + "\n")
            for uid, block in (("u1", "thinking"), ("u2", "text"), ("u3", "tool_use")):
                f.write(json.dumps({
                    "type": "assistant", "uuid": uid, "sessionId": session,
                    "requestId": "req_direct", "timestamp":
                        time.strftime("%Y-%m-%dT%H:%M:%S.000Z", time.gmtime()),
                    "message": {"id": "msg_iso_direct", "model": MODEL, "usage": usage},
                    "content": [{"type": block}]}) + "\n")
        hook_input = json.dumps({"session_id": session, "hook_event_name": "Stop",
                                 "transcript_path": str(transcript)})
        outs = []
        for _ in range(2):
            done = subprocess.run([CORE, "usage-row", "--profile", PROFILE, "--pricing", "any"],
                                  input=hook_input, text=True, capture_output=True,
                                  timeout=60, env=child_env(dirs, 1), cwd=str(tmp))
            outs.append(done.returncode)
        rows = read_receipts(dirs, session)
        print(f"\n=== D direct writer: exits={outs} rows={len(rows)}")
        return {"exits": outs, "rows": rows}
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


def complete_rows(case, tag):
    """Rows that are complete, priceable, and this run's own: schema 1,
    complete, exact session, this run's response, MODEL, exact tokens, priced
    with a positive estimate. A token row without a price is not spend known,
    and a row for another session never stands in for this one."""
    ok, bad = [], []
    for row in case["receipts"]:
        problems = []
        if row.get("schema") != 1 or row.get("complete") is not True:
            problems.append("schema/complete")
        if not str(row.get("response_id", "")).startswith("msg_iso_"):
            problems.append("response id")
        if row.get("profile") != PROFILE or row.get("served_model") != MODEL:
            problems.append("profile/model")
        usage = row.get("usage") or {}
        if usage.get("input_tokens") != 11 or usage.get("output_tokens") != 7:
            problems.append("token counts")
        # The writer's own price mark is usage.estimated_cost, kept truthfully
        # an estimate; a row with tokens and no estimate is not spend known.
        if not (usage.get("estimated_cost") or 0) > 0:
            problems.append("priceable")
        print(f"    {tag} row {row.get('response_id')}: task={row.get('task')} "
              f"attempt={row.get('attempt')} "
              f"estimated_cost={usage.get('estimated_cost')}"
              + ("" if not problems else " FAIL:" + ",".join(problems)))
        (ok if not problems else bad).append(row)
    return ok, bad


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--claude-bin")
    ap.add_argument("--timeout", type=int, default=180)
    args = ap.parse_args()

    found = args.claude_bin or os.environ.get("CLAUDE_BIN") or shutil.which("claude")
    if not found or not Path(found).exists():
        print("LIMIT: no claude binary found (--claude-bin / $CLAUDE_BIN / PATH) — cannot run.")
        return 2
    if not Path(CORE).exists():
        print(f"LIMIT: {CORE} missing — run `make shim` first.")
        return 2

    print(f"isolated-init discrimination against {found} and {CORE}; loopback stub only, "
          f"dummy key, pinned fake price, no spend")
    srv = ThreadingHTTPServer(("127.0.0.1", 0), Stub)
    srv.daemon_threads = True
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    port = srv.server_address[1]
    try:
        a = run_case(found, "A current screener init (explicit file, no hooks; "
                            "empty --setting-sources; generated settings carry the hook)",
                     False, port, args.timeout)
        b = run_case(found, "B control (same explicit file + only the owned hook)",
                     True, port, args.timeout)
    finally:
        srv.shutdown()
        srv.server_close()
    d = direct_writer_case()

    def ran(case):
        return (case["exit"] == 0 and isinstance(case["result"], dict)
                and case["result"].get("type") == "result"
                and not case["result"].get("is_error")
                and bool(case["session"]) and UUID_RE.match(str(case["session"]))
                and case["calls"] > 0)

    d_ok = (d["exits"] == [0, 0] and len(d["rows"]) == 1
            and d["rows"][0].get("complete") is True
            and (d["rows"][0]["usage"].get("estimated_cost") or 0) > 0)
    print(f"\n  A ran={ran(a)} entered={a['entered']} rows={len(a['receipts'])}")
    print(f"  B ran={ran(b)} entered={b['entered']} rows={len(b['receipts'])}")
    print(f"  D writer alone wrote one priced row once = {d_ok}")

    canaries_cold = not a["canaries"] and not b["canaries"]
    if not canaries_cold:
        print("VERDICT: isolation broken — canaries fired "
              f"(A:{a['canaries']} B:{b['canaries']}); the sandbox is wrong, not the product.")
        return 2
    if not (ran(a) and ran(b)) or not d_ok:
        print("VERDICT: inconclusive — a native run or the direct writer did not complete; "
              "no discriminator holds. Stop before product edits.")
        return 2

    if not a["entered"] and not a["receipts"] and b["entered"]:
        ok_b, bad_b = complete_rows(b, "B")
        if ok_b and not bad_b:
            print("VERDICT: omission — the screener's initialization (explicit file + "
                  "empty --setting-sources) loads NO settings file, so ccmorph's owned "
                  "hook never runs even though the generated user settings carry it, and "
                  "the clean structured answer above is exactly the no-receipt success "
                  "the gate sees; the same real writer, loaded from the caller's own "
                  "explicit file, published a complete priceable receipt for B's exact "
                  "session by the time that CLI exited. The producer fix belongs in the "
                  "caller's settings file and preserves isolation.")
            return 0
        print("VERDICT: the explicit-hook control ran but did not produce a complete "
              "priceable receipt — examine the B row lines above before any product edit.")
        return 1
    if a["entered"] and not a["receipts"]:
        print("VERDICT: loaded-but-failed — the hook entered under the current "
              "initialization. First failing seam follows from the observations above: "
              "the CLI answered (A ran), the hook entered, no receipt appeared, while D "
              "shows the writer and cursor healthy on the same store kind — so the seam "
              "is between this transcript's fields and the writer's inputs, not the "
              "writer itself.")
        return 1
    print("VERDICT: not reproduced — A both entered and wrote. This host does not "
          "reproduce the omission; stop before product edits.")
    return 2


if __name__ == "__main__":
    sys.exit(main())
