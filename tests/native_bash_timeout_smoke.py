#!/usr/bin/env python3
"""Native Bash timeout canary — not auto-run by pytest.

Proves #1249's outcome in a real Claude Code turn: a profile whose layer
tombstones both Bash timeout keys still projects them from canonical (the
built core does the projection), and the native binary then caps a
foreground Bash call at 15 s — with and without an explicit `timeout` —
reading the cap only from the projected user settings. The timeouts are
never injected through the process environment or --settings.

Ground truth is the tool_result the CLI sends back to the fake Messages
server, correlated to the known Bash tool id, timed server-side from
serving the call to receiving its result — never a text-substring guess.

The offered call is a foreground Bash call: exactly one, never background.
Since Claude Code 2.1.337 the fixture's background-task disable also drops
`run_in_background` from the Bash schema ("the parameter is not offered
(background tasks disabled)"; an unset run_in_background counts as unset),
so the foreground call this fixture must run spells the parameter unset —
with background tasks enabled, a timed-out foreground command is handed to
the background instead of failing, which measures a hand-off, not the cap.
The checker takes a call only with run_in_background unset or false.

Binary resolution: --claude-bin, else $CLAUDE_BIN, else `which claude`.

Usage:
    make shim && python3 native_bash_timeout_smoke.py --claude-bin "$(command -v claude)"
    python3 native_bash_timeout_smoke.py --selfcheck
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
from decimal import Decimal
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
BASH_KEYS = ("BASH_DEFAULT_TIMEOUT_MS", "BASH_MAX_TIMEOUT_MS")
GENERATED_ENV = {"BASH_DEFAULT_TIMEOUT_MS": "15000", "BASH_MAX_TIMEOUT_MS": "15000"}
BASH_ID = "toolu_bash_cap_1"
START, DONE = "BASH_SMOKE_STARTED", "BASH_SMOKE_DONE"
COMMAND = f"printf '{START}\\n'; sleep 30; printf '{DONE}\\n'"
CAP_BOUND_S = 20.0  # 15 s cap plus slack for scheduling; under it is a cap, over it is none
CAP_S = int(GENERATED_ENV["BASH_MAX_TIMEOUT_MS"]) // 1000  # the cap the native message must name


def resolve_claude_bin(cli_arg):
    if cli_arg:
        return Path(cli_arg)
    if os.environ.get("CLAUDE_BIN"):
        return Path(os.environ["CLAUDE_BIN"])
    found = shutil.which("claude")
    return Path(found) if found else None


def resolve_core():
    core = Path(os.environ.get("CCMORPH_CORE", ROOT / "libexec" / "ccmorph-core"))
    return core if core.exists() else None


def make_sse(tool_call=None, text="ok"):
    """One fake streamed Messages response."""
    events = [("message_start", {
        "type": "message_start",
        "message": {"id": "msg", "type": "message", "role": "assistant",
                    "model": "unknown-test", "content": [],
                    "stop_reason": None, "stop_sequence": None,
                    "usage": {"input_tokens": 500, "output_tokens": 0}},
    })]
    if tool_call:
        events += [
            ("content_block_start", {"type": "content_block_start", "index": 0,
             "content_block": {"type": "tool_use", "id": tool_call["id"],
                                "name": tool_call["name"], "input": {}}}),
            ("content_block_delta", {"type": "content_block_delta", "index": 0,
             "delta": {"type": "input_json_delta",
                       "partial_json": json.dumps(tool_call["input"])}}),
            ("content_block_stop", {"type": "content_block_stop", "index": 0}),
        ]
        stop_reason = "tool_use"
    else:
        events += [
            ("content_block_start", {"type": "content_block_start", "index": 0,
             "content_block": {"type": "text", "text": ""}}),
            ("content_block_delta", {"type": "content_block_delta", "index": 0,
             "delta": {"type": "text_delta", "text": text}}),
            ("content_block_stop", {"type": "content_block_stop", "index": 0}),
        ]
        stop_reason = "end_turn"
    events += [
        ("message_delta", {"type": "message_delta",
         "delta": {"stop_reason": stop_reason, "stop_sequence": None},
         "usage": {"input_tokens": 500, "output_tokens": 20}}),
        ("message_stop", {"type": "message_stop"}),
    ]
    return "".join(f"event:{e}\ndata:{json.dumps(d)}\n\n" for e, d in events).encode()


class FakeMessages(BaseHTTPRequestHandler):
    """Offers exactly one Bash tool call, then ends the turn once its result
    arrives. Timestamps are taken server-side: serving the call, and
    receiving the request that carries its tool_result."""

    protocol_version = "HTTP/1.1"

    class state:
        tool_call = None
        turn_calls = 0
        bash_offers = 0
        served_at = None
        result_at = None
        result_body = None

    @classmethod
    def reset(cls, tool_call):
        cls.state = type("state", (), {"tool_call": tool_call,
                                       "turn_calls": 0, "bash_offers": 0,
                                       "served_at": None, "result_at": None,
                                       "result_body": None})
        return cls.state

    def log_message(self, *a):
        pass

    def do_POST(self):
        length = int(self.headers.get("content-length") or 0)
        raw = self.rfile.read(length)
        try:
            body = json.loads(raw)
        except Exception:
            body = {"_unparsed": raw.decode(errors="replace")}

        if self.path.split("?", 1)[0] != "/v1/messages":
            self.send_response(404)
            self.send_header("content-length", "0")
            self.end_headers()
            return

        st = FakeMessages.state
        blob = json.dumps(body)
        if "naming a coding session" in blob:
            payload = make_sse(text="a title")
        else:
            st.turn_calls += 1
            if st.served_at is None:
                st.bash_offers += 1
                payload = make_sse(tool_call=st.tool_call)
                st.served_at = time.monotonic()
            else:
                if "tool_use_id" in blob and BASH_ID in blob:
                    st.result_at = time.monotonic()
                    st.result_body = body
                payload = make_sse(text="done")

        self.send_response(200)
        self.send_header("content-type", "text/event-stream")
        self.send_header("content-length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)


def serve(handler):
    srv = ThreadingHTTPServer(("127.0.0.1", 0), handler)
    srv.daemon_threads = True
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    return srv


def materialized_profile(tmp, core):
    """The reported state — canonical carries both Bash keys, the profile's
    layer tombstones both — projected by the just-built core."""
    canonical = tmp / "home" / ".claude" / "settings.json"
    canonical.parent.mkdir(parents=True)
    canonical.write_text(json.dumps({"env": GENERATED_ENV}))
    profile = tmp / "profile"
    profile.mkdir()
    (profile / "settings.profile.json").write_text(json.dumps(
        {"$ccmorphUnset": [["env", k] for k in BASH_KEYS]}))
    proc = subprocess.run([str(core), "settings-compose", "materialize", str(profile),
                           "--canonical", str(canonical), "--saved", "{}"],
                          capture_output=True, text=True, timeout=60)
    assert proc.returncode == 0, f"materialize failed: {proc.stderr}"
    env = json.loads((profile / "settings.json").read_text()).get("env", {})
    for k in BASH_KEYS:
        assert env.get(k) == GENERATED_ENV[k], \
            f"the projection dropped {k} (#1249): env={sorted(env)}"
    return profile


def tool_result_of(body):
    """The tool_result the CLI sent for BASH_ID, with its text and error flag."""
    for msg in reversed(body.get("messages", [])):
        if msg.get("role") != "user":
            continue
        content = msg.get("content")
        blocks = content if isinstance(content, list) else [{"type": "tool_result", "content": content}]
        for block in blocks:
            if isinstance(block, dict) and block.get("type") == "tool_result" \
                    and block.get("tool_use_id") == BASH_ID:
                text = block.get("content")
                if isinstance(text, list):
                    text = "\n".join(b.get("text", "") for b in text if isinstance(b, dict))
                return str(text or ""), bool(block.get("is_error"))
    return None, False


def run_case(claude_bin, config_dir, tool_input, watchdog_s):
    """One native print-mode turn; returns what the checker judges."""
    if tool_input.get("run_in_background", False) is not False:
        raise AssertionError("the checker only offers a foreground Bash call")
    tmp = Path(tempfile.mkdtemp(prefix="ccmorph-bash-cap-"))
    srv = None
    try:
        (tmp / "cwd").mkdir()
        st = FakeMessages.reset({"id": BASH_ID, "name": "Bash", "input": tool_input})
        srv = serve(FakeMessages)
        port = srv.server_address[1]

        env = {k: v for k, v in os.environ.items()
               if not (k.startswith("CLAUDE") or k.startswith("ANTHROPIC")
                       or k.startswith("BASH_") or k.endswith("_PROXY")
                       or k in ("no_proxy", "NO_PROXY", "HTTP_PROXY", "HTTPS_PROXY"))}
        env.update({
            "HOME": str(tmp / "home"),
            "CLAUDE_CONFIG_DIR": str(config_dir),
            "ANTHROPIC_BASE_URL": f"http://127.0.0.1:{port}",
            "ANTHROPIC_API_KEY": "smoke-dummy-key",
            "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
            "no_proxy": "*", "NO_PROXY": "*",
            "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
            "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS": "1",  # fixture only: measure the timeout, not a hand-off
        })
        assert "BASH_DEFAULT_TIMEOUT_MS" not in env and "BASH_MAX_TIMEOUT_MS" not in env, \
            "the cap must reach the turn only through the projected settings"

        argv = [str(claude_bin), "-p",
                "--input-format", "stream-json",
                "--output-format", "stream-json", "--verbose",
                "--model", "unknown-test",
                "--setting-sources", "user",
                "--strict-mcp-config",
                "--dangerously-skip-permissions",
                "--tools", "Bash",
                "--no-session-persistence",
                "--replay-user-messages"]
        stream_in = json.dumps({"type": "user",
                                "message": {"role": "user", "content": "run the timing probe"}}) + "\n"

        proc = subprocess.Popen(argv, cwd=str(tmp / "cwd"), env=env,
                                stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                stderr=subprocess.PIPE, text=True, start_new_session=True)
        try:
            out, err = proc.communicate(stream_in, timeout=watchdog_s)
        except subprocess.TimeoutExpired:
            try:
                os.killpg(os.getpgid(proc.pid), signal.SIGKILL)
            except ProcessLookupError:
                pass
            proc.communicate()
            return {"watchdog": True}

        final = None
        for line in out.splitlines():
            try:
                d = json.loads(line)
            except Exception:
                continue
            if d.get("type") == "result":
                final = d
        text, is_error = (None, False)
        if st.result_body is not None:
            text, is_error = tool_result_of(st.result_body)
        return {"watchdog": False, "exit": proc.returncode,
                "result_ok": bool(final) and final.get("subtype") == "success"
                                  and not final.get("is_error"),
                "turn_calls": st.turn_calls, "bash_offers": st.bash_offers,
                "text": text, "is_error": is_error,
                "interval": (st.result_at - st.served_at)
                            if st.result_at and st.served_at else None,
                "stderr": err[-500:] if err else ""}
    finally:
        if srv is not None:
            srv.shutdown()
            srv.server_close()
        shutil.rmtree(tmp, ignore_errors=True)


def verdict(obs, label):
    """The check: a foreground Bash call capped at 15 s by the projected
    settings alone. Fails on missing call/result, a bare permission error,
    a watchdog kill, a completion marker, an uncapped interval, or a native
    timeout that names a duration other than the projected cap."""
    if obs.get("watchdog"):
        return False, f"{label}: watchdog kill — the turn never finished"
    if obs["bash_offers"] != 1:
        return False, f"{label}: the backend offered {obs['bash_offers']} Bash calls, exactly 1 is sound"
    if obs["turn_calls"] != 2:
        return False, f"{label}: {obs['turn_calls']} turn calls — the tool result never came back or the turn ran on"
    if obs["exit"] != 0:
        return False, f"{label}: claude exited {obs['exit']}: {obs['stderr']}"
    if obs["text"] is None:
        return False, f"{label}: no tool_result for {BASH_ID} ever reached the server"
    low = obs["text"].lower()
    if "permission" in low and "timed out" not in low:
        return False, f"{label}: bare permission error: {obs['text'][:120]}"
    if not obs["result_ok"]:
        return False, f"{label}: the final turn result was not a success"
    if "timed out" not in low:
        return False, f"{label}: the result is not a native timeout: {obs['text'][:120]}"
    # The message must name the projected cap, not merely any timeout: a
    # native 18 s timeout still lands under the 20 s wall-clock allowance,
    # yet it proves the settings chose a different timeout than 15 s.
    stated = re.search(r"timed out after (\d+(?:\.\d+)?)\s*(ms|milliseconds?|seconds?|s)\b", low)
    if stated is None:
        return False, f"{label}: the native timeout names no duration: {obs['text'][:120]}"
    scale = 1000 if stated[2].startswith("m") else 1
    amount = Decimal(stated[1])
    if amount != CAP_S * scale:
        secs = amount / scale
        return False, (f"{label}: the native timeout was {secs:g} s, not the projected {CAP_S} s "
                       f"— the settings chose something else")
    if START not in obs["text"]:
        return False, f"{label}: the command never reported it started"
    if DONE in obs["text"]:
        return False, f"{label}: the completion marker is present — the command was not capped"
    if obs["interval"] is None or obs["interval"] >= CAP_BOUND_S:
        return False, f"{label}: no capped interval under {CAP_BOUND_S:.0f} s (got {obs['interval']})"
    return True, (f"{label}: native timeout stated {CAP_S} s; tool result arrived after {obs['interval']:.1f} s "
                  f"and no completion marker")


def selfcheck():
    raw = make_sse(tool_call={"id": BASH_ID, "name": "Bash", "input": {"command": COMMAND}})
    events = [json.loads(l[5:]) for l in raw.decode().splitlines() if l.startswith("data:")]
    assert events[0]["type"] == "message_start"
    assert any(e.get("content_block", {}).get("type") == "tool_use" for e in events)
    body = {"messages": [{"role": "user", "content": "run the timing probe"},
                         {"role": "assistant", "content": [{"type": "tool_use", "id": BASH_ID,
                                                            "name": "Bash", "input": {}}]},
                         {"role": "user", "content": [{"type": "tool_result", "tool_use_id": BASH_ID,
                                                       "content": f"{START}\nCommand timed out after 15 seconds",
                                                       "is_error": True}]}]}
    text, is_error = tool_result_of(body)
    assert START in text and is_error and DONE not in text
    good = {"watchdog": False, "exit": 0, "result_ok": True, "turn_calls": 2,
            "bash_offers": 1, "text": f"{START}\nCommand timed out after 15 seconds",
            "is_error": True, "interval": 15.4, "stderr": ""}
    assert verdict(good, "self") [0]
    assert verdict(dict(good, text=f"{START}\nCommand timed out after 15000ms"), "self")[0]
    for broken, why in ((dict(good, text=f"{START}\n{DONE}"), "completion"),
                        (dict(good, text=f"{START}\nCommand timed out after 18 seconds", interval=18.2),
                         "wrong stated cap"),
                        (dict(good, text=f"{START}\nCommand timed out after 16 seconds", interval=16.2),
                         "one second above cap"),
                        (dict(good, text=f"{START}\nCommand timed out"), "unnamed duration"),
                        (dict(good, interval=31.0), "uncapped"),
                        (dict(good, text=None), "missing result"),
                        (dict(good, text="Claude requested permissions to use Bash",
                             is_error=True), "permission"),
                        ({"watchdog": True}, "watchdog")):
        ok, reason = verdict(broken, "self")
        assert not ok, f"the checker went soft on {why}"
    print("selfcheck OK")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--claude-bin")
    ap.add_argument("--watchdog", type=float, default=60.0)
    ap.add_argument("--selfcheck", action="store_true")
    args = ap.parse_args()

    if args.selfcheck:
        selfcheck()
        return 0

    claude_bin = resolve_claude_bin(args.claude_bin)
    if not claude_bin or not claude_bin.exists():
        print("LIMIT: no claude binary found (--claude-bin / $CLAUDE_BIN / PATH) — cannot run.")
        return 1
    core = resolve_core()
    if not core:
        print("LIMIT: built core not found (run `make shim`) — cannot project the profile.")
        return 1

    tmp = Path(tempfile.mkdtemp(prefix="ccmorph-bash-cap-run-"))
    failures = []
    try:
        profile = materialized_profile(tmp, core)
        print(f"canary against {claude_bin}: profile projected by {core.name}, "
              f"cap read only from {profile / 'settings.json'}")

        plain = {"command": COMMAND}  # foreground by default: run_in_background unset == false
        long_call = {"command": COMMAND, "timeout": 600000}

        for label, cfg, tool in (
                ("positive/implicit", profile, plain),
                ("positive/600000", profile, long_call)):
            ok, why = verdict(run_case(claude_bin, cfg, tool, args.watchdog), label)
            print(("PASS " if ok else "FAIL ") + why)
            if not ok:
                failures.append(why)

        stale = tmp / "throwaway"
        shutil.copytree(profile, stale)
        doc = json.loads((stale / "settings.json").read_text())
        del doc["env"]["BASH_MAX_TIMEOUT_MS"]
        (stale / "settings.json").write_text(json.dumps(doc))
        ok, why = verdict(run_case(claude_bin, stale, long_call, args.watchdog), "negative/one-cap-removed")
        if ok:
            why = "negative run PASSED the cap check — the checker is blind"
            failures.append(why)
            print("FAIL " + why)
        else:
            print(f"PASS as expected (checker fails a capless config): {why}")

        regen = subprocess.run([str(core), "settings-compose", "materialize", str(stale),
                                "--canonical", str(tmp / "home" / ".claude" / "settings.json"),
                                "--saved", "{}"],
                               capture_output=True, text=True, timeout=60)
        assert regen.returncode == 0, regen.stderr
        env = json.loads((stale / "settings.json").read_text())["env"]
        assert all(env.get(k) == GENERATED_ENV[k] for k in BASH_KEYS), \
            "regeneration did not restore the removed cap"
        ok, why = verdict(run_case(claude_bin, stale, long_call, args.watchdog), "positive/regenerated")
        print(("PASS " if ok else "FAIL ") + why)
        if not ok:
            failures.append(why)
    finally:
        shutil.rmtree(tmp, ignore_errors=True)

    print(f"ASSERTION {'PASS' if not failures else 'FAIL'}: "
          + ("every native turn was capped at 15 s" if not failures else f"{len(failures)} failed"))
    return 0 if not failures else 1


if __name__ == "__main__":
    sys.exit(main())
