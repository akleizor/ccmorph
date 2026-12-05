"""A passthrough launch names the profile it selected (#1216).

`ccmorph run <profile> <claude args>` used to be silent on success: stdout was
Claude Code's, stderr carried nothing, and a scripted run left no trace of the
profile that served it. #1216 asks for one plain stderr receipt on every launch
that is not an interactive terminal session, while Claude Code's stdout bytes,
argv, config directory, own stderr and exit status stay exactly what they were.

Every test runs the shipped `bin/ccmorph` against a stub `claude` in an
isolated HOME, state root, workdir and TMPDIR, with the helper tools a machine
can carry hidden by name (`support.path_without`). The gateway the API-key
fixtures name is #650's dead loopback endpoint, and every fixture that opens no
session keeps its route probes out of the way exactly as #650 taught.
"""
import json
import os
import pty
import subprocess
from pathlib import Path

import pytest

from support import HANG_TIMEOUT, HERMETIC_TOOLS, needs_shim, path_without

pytestmark = needs_shim

ROOT = Path(__file__).resolve().parents[1]
CLI = str(ROOT / "bin/ccmorph")

KEY_CANARY = "sk-passthrough-canary-1216"
URL_USER = "user-passthrough-canary"
URL_PASSWORD = "password-passthrough-canary"
URL_QUERY = "query-passthrough-canary"
URL_FRAGMENT = "fragment-passthrough-canary"
EMAIL_CANARY = "passthrough-canary" + "@example.invalid"
TOKEN_CANARY = "token-passthrough-canary"

# The one line a qualifying launch owes. The spaces around the arrow are the
# issue's own spelling. Bytes, because every comparison here is raw bytes.
def note(name, detail):
    return f"ccmorph: {name} ({detail})\n".encode()

# Stub Claude Code. The single `--help` invocation is the launcher's internal
# arity/verb probe (and a forwarded bare --help): it answers the one page and
# records no launch. Every other invocation appends its argv and config dir to
# CLAUDE_MARKER first, then behaves like the fixed fixture the test compares
# raw bytes against.
CLAUDE = r'''#!/bin/sh
if [ "$#" -eq 1 ] && [ "$1" = "--help" ]; then
cat <<'EOF'
Usage: claude [options] [command]

Options:
  -p, --print [prompt]            Print a response and exit
  --bg                            Run in the background
  --background                    Run in the background
  --system-prompt <prompt>        Set the system prompt
  --model <model>                 Use a model
  --continue                      Continue the conversation
  --resume [session]              Resume a conversation
  --dangerously-skip-permissions  Skip permission prompts
  --version                       Print the version
  --help                          Print this help
Commands:
  mcp                             Manage MCP servers
  auth                            Manage authentication
  fail                            Write stderr and exit nonzero
EOF
  exit 0
fi
{
  printf 'LAUNCH\t%s\n' "${CLAUDE_CONFIG_DIR-}"
  for a in "$@"; do printf 'ARG\t%s\n' "$a"; done
} >> "${CLAUDE_MARKER:-/dev/null}"
case "$1" in
  mcp) printf 'No MCP servers configured. Run `claude mcp add` to add one.\n' ;;
  auth) printf '{"loggedIn":false}\n' ;;
  fail) printf 'child stdout\n'; printf 'child stderr\000\377\n' >&2; exit 7 ;;
  -p) printf '%s\n' "$2" ;;
  --version) printf '2.1.329 (Claude Code)\n' ;;
  *) printf 'session: %s\n' "$*" ;;
esac
'''


class Box:
    """One isolated command home: stub tools, a state root, profiles on demand."""

    def __init__(self, root):
        self.root = root
        self.home = root / "home"
        self.state = root / "state"
        self.work = root / "work"
        self.tmp = root / "tmp"
        self.bin = root / "bin"
        for d in (self.home / ".claude", self.state, self.work, self.tmp, self.bin):
            d.mkdir(parents=True)
        self.marker = root / "claude.marker"
        self.tool("claude", CLAUDE)
        # No keychain on this host: a fixture's plain key stays in its own conf.
        self.tool("security", "#!/bin/sh\nexit 1\n")
        # No test here reaches a network: a curl that answers nothing keeps a
        # route probe from leaving the machine.
        self.tool("curl", "#!/bin/sh\nexit 1\n")
        self.env = {
            "HOME": str(self.home),
            "TMPDIR": str(self.tmp),
            "XDG_CONFIG_HOME": str(self.home / ".config"),
            "CCMORPH_STATE_DIR": str(self.state),
            "CCMORPH_LIB_DIR": str(ROOT / "lib"),
            "PATH": str(self.bin) + os.pathsep + path_without(
                *HERMETIC_TOOLS, "claude", "security", "curl"),
            "LANG": "C.UTF-8",
            "LC_ALL": "C.UTF-8",
            "CLAUDE_MARKER": str(self.marker),
            # The host's proxy env is not this suite's: pin every spelling
            # offline so a route probe can never reach the operator's proxy.
            "HTTPS_PROXY": "http://127.0.0.1:1",
            "https_proxy": "http://127.0.0.1:1",
            "HTTP_PROXY": "http://127.0.0.1:1",
            "http_proxy": "http://127.0.0.1:1",
            "NO_PROXY": "",
            "no_proxy": "",
        }

    def tool(self, name, body):
        path = self.bin / name
        path.write_text(body)
        path.chmod(0o755)
        return path

    def conf(self, name, *lines):
        path = self.state / (name + ".conf")
        path.write_text("".join(line + "\n" for line in lines))
        path.chmod(0o600)
        return path

    def run(self, *args):
        return subprocess.run(
            [CLI, *args], cwd=str(self.work), env=self.env, stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=HANG_TIMEOUT)

    def claude(self, *args):
        path = str(self.bin / "claude")
        return subprocess.run(
            [path, *args], cwd=str(self.work), env=self.env, stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=HANG_TIMEOUT)

    def clear_marker(self):
        self.marker.unlink(missing_ok=True)

    def launches(self):
        """Every recorded claude invocation: its argv and selected config dir."""
        rows = self.marker.read_text().splitlines() if self.marker.exists() else []
        found = []
        for row in rows:
            kind, _, value = row.partition("\t")
            if kind == "LAUNCH":
                found.append({"config_dir": value, "argv": []})
            elif kind == "ARG" and found:
                found[-1]["argv"].append(value)
        return found


@pytest.fixture
def box(tmp_path):
    return Box(tmp_path)


def seed(box):
    """The two API-key profiles the byte comparisons run on: same shape, names apart."""
    for name, suffix in (("work", ""), ("personal", "personal")):
        box.conf(name, "type=apikey", "base_url=http://127.0.0.1:9/" + suffix,
                 "api_key=" + KEY_CANARY + "-" + name)


# --- a passthrough names the profile and changes nothing of Claude's ---------

def test_a_subcommand_passthrough_names_the_profile_and_leaves_claude_alone(box):
    seed(box)
    bare = box.claude("mcp", "list")
    box.clear_marker()
    work = box.run("run", "work", "mcp", "list")
    assert work.returncode == bare.returncode == 0, work.stderr
    assert work.stdout == bare.stdout
    assert work.stderr == note("work", "API key → http://127.0.0.1:9/")
    launched = box.launches()
    assert launched == [{"argv": ["mcp", "list"],
                         "config_dir": str(box.state / "profiles" / "work")}], launched

    # The same subcommand on another profile differs only in the note.
    box.clear_marker()
    personal = box.run("run", "personal", "mcp", "list")
    assert personal.returncode == 0, personal.stderr
    assert personal.stdout == work.stdout
    assert personal.stderr == note("personal", "API key → http://127.0.0.1:9/personal")
    assert personal.stderr != work.stderr


def test_a_version_passthrough_is_byte_identical_to_bare_claude(box):
    seed(box)
    bare = box.claude("--version")
    box.clear_marker()
    named = box.run("run", "work", "--version")
    assert named.returncode == bare.returncode == 0, named.stderr
    assert named.stdout == bare.stdout == b"2.1.329 (Claude Code)\n"
    assert named.stderr == note("work", "API key → http://127.0.0.1:9/")
    launched = box.launches()
    assert launched == [{"argv": ["--version"],
                         "config_dir": str(box.state / "profiles" / "work")}], launched


def test_a_redirected_session_and_an_implicit_default_name_the_profile(box):
    seed(box)
    (box.state / "active").write_text("work\n")
    out = box.run("run", "mcp", "list")
    assert out.returncode == 0, out.stderr
    assert out.stderr == note("work", "API key → http://127.0.0.1:9/")
    assert box.launches()[-1]["config_dir"] == str(box.state / "profiles" / "work")

    # A session-shaped launch whose stdout is a pipe is not an interactive
    # session either: it carries the note too. A subscription needs no route
    # process, so the fixture opens a session without a gateway or bridge.
    box.conf("sub", "type=sub", "email=" + EMAIL_CANARY, "usage_route=direct")
    box.clear_marker()
    session = box.run("run", "sub")
    assert session.returncode == 0, session.stderr
    assert session.stdout == b"session: \n"
    assert session.stderr == note("sub", "Claude account")


def test_a_failing_child_keeps_its_status_and_stderr_behind_the_note(box):
    seed(box)
    bare = box.claude("fail")
    box.clear_marker()
    named = box.run("run", "work", "fail")
    assert named.returncode == bare.returncode == 7
    assert named.stdout == bare.stdout == b"child stdout\n"
    assert bare.stderr == b"child stderr\x00\xff\n"
    assert named.stderr == note("work", "API key → http://127.0.0.1:9/") + bare.stderr


def test_print_output_is_unchanged_and_still_names_the_profile(box):
    # A subscription opens no route process, and -p still names the profile:
    # the print mode, not the route, is why the note appears on a terminal.
    box.conf("sub", "type=sub", "email=" + EMAIL_CANARY, "usage_route=direct")
    payload = '{"answer":42}'
    bare = box.claude("-p", payload)
    box.clear_marker()
    named = box.run("run", "sub", "-p", payload)
    assert named.returncode == bare.returncode == 0, named.stderr
    assert named.stdout == bare.stdout == payload.encode() + b"\n"
    assert named.stderr == note("sub", "Claude account")
    assert box.launches() == [{"argv": ["-p", payload],
                               "config_dir": str(box.state / "profiles" / "sub")}]


@pytest.mark.parametrize("args,status,stdout", [
    (["--version"], 0, b"2.1.329 (Claude Code)\n"),
    (["fail"], 141, b"child stdout\n"),
], ids=["quiet-child", "child-keeps-sigpipe"])
def test_a_closed_stderr_reader_costs_the_note_but_not_the_launch(box, args, status, stdout):
    seed(box)
    read_end, write_end = os.pipe()
    os.close(read_end)  # nobody will read the receipt
    try:
        proc = subprocess.run(
            [CLI, "run", "work", *args], cwd=str(box.work), env=box.env,
            stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=write_end,
            timeout=HANG_TIMEOUT)
    finally:
        os.close(write_end)
    assert proc.returncode == status
    assert proc.stdout == stdout


def test_a_preflight_refusal_prints_no_note_and_launches_nothing(box):
    seed(box)
    (box.state / "bad.conf").write_text("type=apikey\n")
    (box.state / "bad.conf").chmod(0o600)
    box.clear_marker()
    out = box.run("run", "bad", "mcp", "list")
    assert out.returncode == 1
    assert b"has no api_key" in out.stderr, out.stderr
    assert b"ccmorph: bad (" not in out.stderr, out.stderr
    assert box.launches() == []


def test_missing_claude_emits_no_profile_note(box):
    seed(box)
    (box.bin / "claude").unlink()  # The rest of PATH already hides host Claude.
    out = box.run("run", "work", "--version")
    assert out.returncode == 127
    assert b"Claude Code is not installed or not on the PATH" in out.stderr
    assert b"ccmorph: work (" not in out.stderr
    assert box.launches() == []


def test_an_unnamed_launch_does_not_print_a_profile_note(box):
    core = ROOT / "libexec/ccmorph-core"
    out = subprocess.run(
        [str(core), "launch", "--version"], cwd=box.work, env=box.env,
        stdin=subprocess.DEVNULL, capture_output=True, timeout=HANG_TIMEOUT)
    assert out.returncode == 0, out.stderr
    assert out.stdout == b"2.1.329 (Claude Code)\n"
    assert out.stderr == b""
    assert box.launches() == [{"argv": ["--version"], "config_dir": ""}]


# --- the note names the public kind, never a credential ----------------------

def labeled(box):
    # A native key: no base_url, so the detail names Anthropic's own endpoint.
    box.conf("native", "type=apikey", "api_key=" + KEY_CANARY)
    box.conf("sub", "type=sub", "email=" + EMAIL_CANARY, "usage_route=direct")
    box.conf("token", "type=token", "token=" + TOKEN_CANARY, "usage_route=direct")
    # A provider profile reaches its backend through a bridge this host does not
    # have; the label is the provider, and no bridge address may appear.
    box.conf("prov", "type=provider", "provider=xai", "usage_route=direct")
    box.conf("redact", "type=apikey",
             "base_url=https://" + URL_USER + ":" + URL_PASSWORD + "@gateway.invalid/v1"
             "?q=" + URL_QUERY + "#" + URL_FRAGMENT,
             "api_key=" + KEY_CANARY)
    # A control character in a displayed field must not reach a terminal, even
    # when the rest of the endpoint would otherwise be printable.
    box.conf("ctrl", "type=apikey", "base_url=http://127.0.0.1:9/\x1b[31m",
             "api_key=" + KEY_CANARY)


@pytest.mark.parametrize("name,expected", [
    ("native", note("native", "API key → api.anthropic.com")),
    ("sub", note("sub", "Claude account")),
    ("token", note("token", "Claude token")),
    ("prov", note("prov", "xAI")),
    ("redact", note("redact", "API key → https://gateway.invalid/v1")),
    ("ctrl", note("ctrl", "<redacted>")),
])
def test_the_note_names_the_kind_and_never_a_credential(box, name, expected):
    labeled(box)
    out = box.run("run", name, "--version")
    assert out.returncode == 0, out.stderr
    assert out.stderr == expected
    for canary in (KEY_CANARY, EMAIL_CANARY, TOKEN_CANARY, URL_USER, URL_PASSWORD,
                   URL_QUERY, URL_FRAGMENT):
        assert canary.encode() not in out.stderr, (name, out.stderr)
    assert b"\x1b" not in out.stderr
    assert all(byte >= 0x20 or byte in (0x0a, 0x09) for byte in out.stderr), out.stderr


# --- terminal stdout: a conversation is already named, a passthrough is not --

def run_on_terminal_stdout(args, box):
    """Run ccmorph with stdout on a pty slave and stderr captured separately."""
    master, slave = pty.openpty()
    try:
        proc = subprocess.run(
            [CLI, *args], cwd=str(box.work), env=box.env, stdin=subprocess.DEVNULL,
            stdout=slave, stderr=subprocess.PIPE, timeout=HANG_TIMEOUT)
    finally:
        os.close(slave)
    seen = b""
    try:
        while True:
            try:
                chunk = os.read(master, 4096)
            except OSError:  # EIO: every slave writer is gone
                break
            if not chunk:
                break
            seen += chunk
    finally:
        os.close(master)
    return proc, seen


def terminal_box(box):
    seed(box)
    # The session-shaped cases run on a subscription: no route process and no
    # gateway are needed for Claude Code's own stdout to stand in for a session.
    box.conf("sub", "type=sub", "email=" + EMAIL_CANARY, "usage_route=direct")
    return box


def test_a_plain_interactive_session_on_a_terminal_adds_no_note(box):
    terminal_box(box)
    box.conf("sessionwork", "type=sub", "email=" + EMAIL_CANARY, "usage_route=direct")
    proc, seen = run_on_terminal_stdout(["run", "sessionwork"], box)
    assert proc.returncode == 0, proc.stderr
    assert proc.stderr == b""
    assert b"session: " in seen


@pytest.mark.parametrize("args,stdout_marker,detail", [
    (["run", "sub", "mcp", "list"], b"No MCP servers configured", "Claude account"),
    (["run", "sub", "--help"], b"Usage: claude", "Claude account"),
    (["run", "sub", "-h"], b"session: -h", "Claude account"),
    (["run", "sub", "--version"], b"2.1.329 (Claude Code)", "Claude account"),
    (["run", "sub", "-v"], b"session: -v", "Claude account"),
    (["run", "sub", "-p", "hello"], b"hello", "Claude account"),
    (["run", "sub", "--print", "hello"], b"session: --print hello", "Claude account"),
    (["run", "sub", "--print=hello"], b"session: --print=hello", "Claude account"),
    (["run", "sub", "--bg"], b"session: --bg", "Claude account"),
    (["run", "sub", "--background"], b"session: --background", "Claude account"),
])
def test_a_noninteractive_launch_on_terminal_stdout_still_names_the_profile(
        box, args, stdout_marker, detail):
    terminal_box(box)
    proc, seen = run_on_terminal_stdout(args, box)
    assert proc.returncode == 0, proc.stderr
    assert proc.stderr == note("sub", detail)
    assert stdout_marker in seen, seen


@pytest.mark.parametrize("value", ["--version", "--print"])
def test_a_flag_shaped_option_value_does_not_change_output_mode_on_a_terminal(box, value):
    terminal_box(box)
    box.clear_marker()
    proc, seen = run_on_terminal_stdout(["run", "sub", "--system-prompt", value], box)
    assert proc.returncode == 0, proc.stderr
    assert proc.stderr == b""
    assert f"session: --system-prompt {value}".encode() in seen
    assert box.launches() == [{"argv": ["--system-prompt", value],
                               "config_dir": str(box.state / "profiles" / "sub")}]


# --- the no-session passthroughs need no route process ----------------------

def test_a_dead_gateway_and_a_bridgeless_provider_answer_without_a_route(box):
    seed(box)
    box.conf("prov", "type=provider", "provider=xai", "usage_route=direct")
    # Neither a dead endpoint nor a missing bridge may block a no-session launch.
    gateway = box.run("run", "work", "mcp", "list")
    assert gateway.returncode == 0, gateway.stderr
    assert gateway.stdout == b"No MCP servers configured. Run `claude mcp add` to add one.\n"
    assert gateway.stderr == note("work", "API key → http://127.0.0.1:9/")
    provider = box.run("run", "prov", "mcp", "list")
    assert provider.returncode == 0, provider.stderr
    assert provider.stderr == note("prov", "xAI")


@pytest.mark.parametrize("profile,answer,diagnostic,child_status,expected", [
    ("quota", "", "", 0, "empty"),
    ("quota", "internal server error", "diagnostic from Claude", 1, "error"),
    ("work", "internal server error", "ccmorph: work (401)", 1, "auth"),
    ("quota", "a usable answer", "", 0, None),
], ids=["empty", "ordinary-error", "real-auth-error", "success"])
def test_router_dispatch_classifies_worker_output_without_the_launcher_note(
        box, profile, answer, diagnostic, child_status, expected):
    box.conf(profile, "type=sub", "email=" + EMAIL_CANARY, "usage_route=direct")
    (box.state / "router.json").write_text('{"enabled":true}\n')
    box.env["PATH"] = str(ROOT / "bin") + os.pathsep + box.env["PATH"]
    box.env.update(WORKER_ANSWER=json.dumps({"type": "result", "result": answer}),
                   WORKER_DIAGNOSTIC=diagnostic, WORKER_STATUS=str(child_status))
    box.tool("claude", CLAUDE.split('case "$1" in', 1)[0] + '''
[ -z "$WORKER_DIAGNOSTIC" ] || printf '%s\\n' "$WORKER_DIAGNOSTIC" >&2
printf '%s\\n' "$WORKER_ANSWER"
exit "$WORKER_STATUS"
''')
    result = box.run("router", "dispatch", "--kind", "code", "--tier", "small", "brief")
    ledger = box.home / ".local/state/ccmorph/router/ledger.jsonl"
    rows = [json.loads(line) for line in ledger.read_text().splitlines()]
    assert rows[-1].get("failure") == expected, (rows, result.stderr)
    assert result.returncode == (0 if expected is None else 1), result.stderr
    assert result.stdout == answer.encode()
    if expected != "auth":
        assert len(box.launches()) == 1
    if diagnostic:
        assert diagnostic.encode() in result.stderr
    assert note(profile, "Claude account").rstrip(b"\n") not in result.stderr
