#!/bin/zsh

setopt nounset pipefail
zmodload zsh/datetime

# The suite often runs from inside a ccmorph-launched Claude session, whose
# exports (ANTHROPIC_*, CLAUDE*, CCMORPH_*) reach every fixture through the
# launcher's pre-launch `claude --help` probe and env: they flip assertions
# and dump live credentials into failure output (#200). Scrub them once, here,
# keeping only this suite's own knobs.
ccmorph_test_scrub_runner_env() {
  local v
  for v in ${(k)parameters}; do
    case $v in
      CCMORPH_SOURCE|CCMORPH_TEST*) continue ;;
      ANTHROPIC_*|CLAUDE*|CCMORPH_*) ;;
      *) continue ;;
    esac
    [[ "${parameters[$v]}" == *export* ]] || continue
    unset "$v"
  done
  # The state root honours XDG_CONFIG_HOME before $HOME/.config, and every fixture
  # builds its state under the scratch $HOME. A runner that exports it (GitHub's
  # Ubuntu image sets /home/runner/.config) sent the library to read profiles from
  # there, so 119 of 166 tests found no profile at all.
  unset XDG_CONFIG_HOME
}
ccmorph_test_scrub_runner_env

readonly SCRIPT_DIR="${0:A:h}"
readonly REPO_ROOT="${SCRIPT_DIR:h}"
readonly CCMORPH_SOURCE="$REPO_ROOT/tests/core_lib.zsh"
# The launch and cli paths run in the compiled core, so a checkout has no
# libexec/ccmorph-core until `make shim` builds it. Entered without it, every
# launch test fails through its 120 s backstop instead: a healthy 40 s suite
# becomes six minutes of failing waits. Refuse at the door, before the shard
# fan-out multiplies the confusion, with the one command that fixes it. It
# stands before the env-key read below, which would otherwise misreport a
# missing core as an empty list.
[[ -x "$REPO_ROOT/libexec/ccmorph-core" ]] || {
  print -u2 -- "no libexec/ccmorph-core: a checkout has none until 'make shim' builds it (needs Go)"
  exit 1
}
# The core's env-key lists, read once for every test (tests/core_helpers.zsh).
# An empty answer refuses the run here, at the door: every sweep test iterates
# these lists, so an empty one would run green checking nothing (#141).
() {
  local n v cache
  for n v in TUNING tuning PROFILE profile LAUNCH launch BACKEND backend MODEL_MAPPING mapping; do
    # One line, space-joined: a multi-line env value reads as extra variables to `env`.
    export _CCM_TEST_KEYS_$n="${(j: :)${(f)"$(env -u _CCMORPH_DIR "$REPO_ROOT/libexec/ccmorph-core" cli main _env_keys $v)"}}"
    cache=_CCM_TEST_KEYS_$n
    [[ -n "${(P)cache:-}" ]] || {
      print -u2 -- "env-key list '$v' is empty: the core answered nothing — every sweep test would iterate zero keys and pass"
      exit 1
    }
  done
}
# A plain (un-`-x`ed) `local` TMPDIR in this file never reaches exec'd children:
# zsh strips the shadowed, unexported value from the environment, so the adapter
# and the claude stub fall back to the machine's /tmp — the test's isolated-home
# promise silently false, and on any host with a read-only /tmp every launch
# test dies in mktemp, alone and at the base (#1102; it blocked #1082's landing
# evidence). Refuse at the door, like the empty env-key list above (#141): the
# fix is the same on every line, add `-x`. The anchor keeps comments and message
# text out of the match; only a statement line can start with `local`.
() {
  local bare
  bare="$(grep -nE '^[[:space:]]*local[[:space:]]+TMPDIR=' "$SCRIPT_DIR/ccmorph_test.zsh")"
  [[ -z "$bare" ]] || {
    print -u2 -- "unexported TMPDIR local in ccmorph_test.zsh — a plain local never reaches exec'd children; use 'local -x TMPDIR=' (#1102):"
    print -ru2 -- "$bare"
    exit 1
  }
}
# The zsh text the suites read: the test harness only. The product ships no
# zsh library.
typeset -a _ccmorph_library=("$REPO_ROOT/tests/harness/ccmorph.sh" "$REPO_ROOT"/tests/harness/ccmorph-*.zsh(N))
readonly -a CCMORPH_LIBRARY=(${_ccmorph_library:#*/lib/ccmorph-ui.zsh})
readonly ORIGINAL_PATH="$PATH"
# Where bridgeless_path's mirror dirs live. Captured at suite start because a
# test may point TMPDIR inside its own home before setup_home runs; a mirror
# made there would be rm -rf'd with that home while the shard still holds its
# path. At exit the sweep matches this same prefix, so it reaps the mirrors.
readonly ORIGINAL_TMPDIR="${TMPDIR:-/tmp}"
# Captured before any test redirects $HOME to a scratch dir. Only for locating
# things that genuinely live on this machine (see the differential parser test).
readonly REAL_HOME="$HOME"

typeset -gi tests_run=0
typeset -gi tests_failed=0
typeset -gi tests_seen=0
# Tests the filter passed, before the shard decides who runs them: the
# summary-time guard distinguishes 'matched no test anywhere' from 'this
# shard holds no copy of a test the filter matched elsewhere'.
typeset -gi _ccm_test_filter_hits=0

# A wait ends on an event, never on a deadline: a bound that competes with the
# other lanes' CPU fails a healthy run whatever number it picks (#398 saw 8.9 s
# of a 10 s budget, then 27-103 s launches). One wait cannot meet an event at all
# - the one a broken signal forwarding leaves hanging - so this is its backstop,
# a hang detector sized far above any healthy duration, never a deadline. Seconds;
# zselect counts hundredths.
readonly CCMORPH_TEST_HANG_TIMEOUT="${CCMORPH_TEST_HANG_TIMEOUT:-120}"

# Every test builds its own scratch home, so the suite runs as N shards at once;
# CCMORPH_TEST_JOBS=1 runs it serially. Default: every core. The shards mostly wait
# on macOS's first-exec scan of each fresh stub, and concurrent scans overlap: on the
# mini 10 shards ran 85 s and 18 ran 53 s, green at load 43; 36 flaked (2026-11-02).
# So the default stops at 18, the largest count measured green.
_ccm_test_jobs() {
  local n
  n=$(sysctl -n hw.ncpu 2>/dev/null || nproc)
  print -- $(( n > 18 ? 18 : n ))
}
if [[ -z "${CCMORPH_TEST_SHARD:-}" ]] && (( ${CCMORPH_TEST_JOBS:-$(_ccm_test_jobs)} > 1 )); then
  typeset -i jobs=${CCMORPH_TEST_JOBS:-$(_ccm_test_jobs)} shard rc=0
  typeset -i g_idx=0 g_total=1
  if [[ -n "${CCMORPH_TEST_GROUP:-}" ]]; then
    g_idx=${CCMORPH_TEST_GROUP%/*}
    g_total=${CCMORPH_TEST_GROUP#*/}
  fi
  typeset -i total_shards=$(( jobs * g_total ))
  typeset -a pids
  # CCMORPH_TEST_SHARD_AUTO marks this suite's own workers: an empty shard is
  # a product of the fan-out, not a selection the operator requested, so the
  # summary guard exempts these workers from the shard arm only. It is set
  # nowhere else; scrub_runner_env keeps CCMORPH_TEST* through to each worker.
  for (( shard = 0; shard < jobs; shard++ )); do
    CCMORPH_TEST_SHARD="$(( g_idx * jobs + shard ))/$total_shards" CCMORPH_TEST_SHARD_AUTO=1 zsh "$0" "$@" & pids+=($!)
  done
  for pid in $pids; do wait $pid || rc=1; done
  exit $rc
fi

# GH-434: a test's children must not outlive it. The registry, the process
# discovery and sweep, and the cancellation path live in tests/
# suite_cleanup.zsh, sourced here at the worker-only setup site -- after the
# shard fan-out, before any test runs, at the point this comment block always
# marked. The file is sourced for the worker and exec'd directly by the fresh
# interpreter a cancellation replaces this one with (GH-1186), so the traps
# below name its handlers and the zselect backstop below stays here: it is
# what the launch tests wait on, not part of the cleanup.
source "$SCRIPT_DIR/suite_cleanup.zsh"

# One mirror dir per bridge-carrying PATH entry, made once per shard: every
# home setup_home builds reuses them (#476). The shards are separate processes,
# so each builds its own.
typeset -gA _ccm_test_path_mirrors=()

# GH-434: a trapped signal runs its handler the moment it lands, even
# mid-builtin, but the exit the handler asks for is held until the interrupted
# builtin returns -- and inside a function, where every test's wait runs, one
# zselect holds it for its whole budget. The kill the landing batch sent could
# not wake these reads either (the suite's own RDWR handle is a fifo writer, so
# the launcher's death brings no EOF), so each backstop waits in one-second
# slices: a killed suite leaves its zselect within a second of the signal
# instead of after the whole backstop.
_ccm_test_wait_readable() {
  local fd=$1
  local -i left=$2
  while (( left > 0 )); do
    zselect -r $fd -t $(( left < 100 ? left : 100 )) && return 0
    (( left -= 100 ))
  done
  return 1
}
trap _ccm_test_sweep_on_exit EXIT
trap '_ccm_test_sweep_on_signal 1' HUP
trap '_ccm_test_sweep_on_signal 2' INT
trap '_ccm_test_sweep_on_signal 15' TERM

assert_contains() {
  local actual="$1"
  local expected="$2"
  local message="$3"

  if [[ "$actual" != *"$expected"* ]]; then
    print -u2 -- \
      "$message\n  expected to contain: ${(qqq)expected}\n  actual: ${(qqq)actual}"
    return 1
  fi
}

assert_not_contains() {
  local actual="$1"
  local unexpected="$2"
  local message="$3"

  if [[ "$actual" == *"$unexpected"* ]]; then
    print -u2 -- \
      "$message\n  expected not to contain: ${(qqq)unexpected}\n  actual: ${(qqq)actual}"
    return 1
  fi
}

# The machine's own provider bridge must not answer a test that seeded none:
# the add menu reads its provider rows from cliproxyapi on PATH, so a real
# copy's longer login names widen the menu's label column and fail the same
# pins only where the bridge is installed (#414). An entry carrying one is
# replaced by a mirror of its other executables, not dropped whole: dropping
# it also dropped jq — even zsh — on machines that keep them together (#476),
# the same rule tests/support.py's _mirror_without applies. A test that wants
# provider rows writes a stub in $HOME/bin. agy feeds the same menu a row of
# its own, so an entry carrying it is hidden the same way: the name skipped,
# the entry's other executables mirrored.
# Prints the cleaned list for the colon-separated $1 and leaves it in REPLY:
# a $(...) caller keeps the print, but the mirrors register with the sweep in
# the caller's shell, so setup_home must read REPLY instead.
bridgeless_path() {
  local entry name mirror
  local -a clean_path links
  for entry in "${(@s.:.)1}"; do
    [[ -x "$entry/cliproxyapi" || -x "$entry/agy" ]] || { clean_path+=("$entry"); continue }
    # A relative entry cannot be mirrored and still mean the same thing to a
    # child; hiding wins, as tests/support.py's path_without also decides.
    [[ "$entry" = /* ]] || continue
    if [[ -n "${_ccm_test_path_mirrors[$entry]:-}" ]]; then
      clean_path+=("${_ccm_test_path_mirrors[$entry]}")
      continue
    fi
    mirror=$(mktemp -d "${ORIGINAL_TMPDIR}/ccmorph-path.XXXXXX") || continue
    links=()
    # _mirror_without's rule: every executable, hidden name aside. -f and -x
    # follow symlinks, as is_file and X_OK do; (ND) reads dotfiles like
    # os.listdir, minus . and .. which the glob never yields.
    for name in "$entry"/*(ND); do
      [[ "${name:t}" == cliproxyapi || "${name:t}" == agy ]] && continue
      [[ -f "$name" && -x "$name" ]] && links+=("$name")
    done
    # One fork for the whole entry: a per-link ln costs a fork each, and an
    # entry can carry hundreds. The guard keeps an empty entry from linking
    # the mirror itself into the current directory.
    (( $#links )) && ln -s "${links[@]}" "$mirror"
    clean_path+=("$mirror")
    _ccm_test_path_mirrors[$entry]="$mirror"
    # Registered like a home: a process carrying the mirror in its argv after
    # the test returns has outlived it, and the exit sweep's rm -rf reaps a
    # suite killed before its own cleanup.
    _ccm_test_homes+=("$mirror")
  done
  REPLY="${(j.:.)clean_path}"
  print -r -- "$REPLY"
}

# Installs a fake ccmorph-adapter: the shared claim head (it must run before
# any ready line, GH-850), the given lines, then the shared serve loop, which
# exits once the launch that passed --parent-pid is gone (#373).
write_fake_adapter() {
  local adapter="$HOME/.config/ccmorph/libexec/ccmorph-adapter"
  printf '%s\n' '#!/bin/sh' "$(<"$SCRIPT_DIR/fake_adapter_claim.sh")" "$@" > "$adapter"
  print -r -- "$(<"$SCRIPT_DIR/fake_adapter_serve.sh")" >> "$adapter"
  chmod +x "$adapter"
}

setup_home() {
  # GH-434: remembered so the sweep after each test can fail a test whose
  # child outlives it.
  _ccm_test_homes+=("$1")
  export HOME="$1"
  # The runner may export tuning keys (or be a Claude Code session itself);
  # the launcher passes them through, so scrub them for a hermetic fixture.
  unset CLAUDE_CODE_SIMPLE MAX_THINKING_TOKENS CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC CCMORPH_SET_ENV CLAUDECODE CLAUDE_CODE_CHILD_SESSION CLAUDE_CODE_SESSION_ID
  export CCMORPH_TEST_LOG="$HOME/claude.log"
  # The machine's provider bridge is hidden from the PATH every home gets:
  # bridgeless_path replaces a bridge-carrying entry with a mirror of its
  # other executables (#476). Called without $(...) on purpose — the mirrors
  # it registers with the sweep must land in this shell, not a subshell's
  # copy of the registry.
  bridgeless_path "$ORIGINAL_PATH"
  export PATH="$HOME/bin:$REPLY"
  # A launch's sizing path reaches past the curl stubs: the models.dev catalogue
  # fetch and the validation probes go through net/http, so a fresh home paid a
  # 3 s catalogue timeout plus an endpoint DNS roundtrip per launch -- and the
  # suite touched the real network. The opener honours the ambient proxy seam
  # (ctxwindow/http.go reads HTTPS_PROXY), so point it at a port nothing owns:
  # every such call refuses at once, the bundled catalogue snapshot answers,
  # and the stubs on PATH never speak HTTP at all.
  export HTTPS_PROXY="http://127.0.0.1:1" https_proxy="http://127.0.0.1:1"
  export HTTP_PROXY="http://127.0.0.1:1" http_proxy="http://127.0.0.1:1"
  unset NO_PROXY no_proxy

  # Tests source ccmorph.sh from the REPO, so its derived library path is the repo
  # — but they stub helpers (ccmorph-adapter, model-window) inside the scratch
  # $HOME. Point the library seam at the scratch dir so a stub is found where the
  # tests put it. This is the seam a package manager uses for the same reason: the
  # library does not have to live beside the state.
  export CCMORPH_LIB_DIR="$HOME/.config/ccmorph/lib"

  mkdir -p \
    "$HOME/bin" \
    "$HOME/.config/ccmorph" \
    "$HOME/.config/ccmorph/profiles" \
    "$HOME/.config/ccmorph/lib" "$HOME/.config/ccmorph/libexec" "$HOME/.config/ccmorph/share" \
    "$HOME/.claude/projects" \
    "$HOME/.agents/runtime/policies"
  # A scratch HOME does not isolate macOS's login keychain: a fixture conf's
  # plain key would be migrated into the operator's keychain by the first-use
  # migration, and add's own store would follow it (GH-915, GH-1085). The
  # fixture's security fails every call, so "no login keychain" is its state;
  # a test that needs one writes its own stub first on this PATH.
  printf '%s\n' '#!/bin/sh' 'exit 1' > "$HOME/bin/security"
  chmod 700 "$HOME/bin/security"
  print -r -- '{"schemaVersion":1,"autoCompactAtPercent":80}' \
    > "$HOME/.agents/runtime/policies/context.json"
  # Context lookup now uses the shipped canonical resolver, never a shell copy
  # of its registry parser. The fixture must install that runtime dependency.
  install_model_window

  # The default fake claude is signed in: doctor's and hop's sign-in probes
  # (`claude auth status`) read the same JSON a live account prints, without
  # recording a launch line in CCMORPH_TEST_LOG.
  printf '%s\n' \
    '#!/bin/sh' \
    'case "$1 $2" in' \
    '  "auth status") printf '"'"'{"loggedIn": true, "authMethod": "claude.ai"}\n'"'"'; exit 0 ;;' \
    'esac' \
    '{' \
    '  printf "ARG"' \
    '  for arg do printf "\\t%s" "$arg"; done' \
    '  printf "\\n"' \
    '  printf "SUBAGENT=%s\\n" "${CLAUDE_CODE_SUBAGENT_MODEL-<unset>}"' \
    '  printf "ALWAYS_EFFORT=%s\\n" "${CLAUDE_CODE_ALWAYS_ENABLE_EFFORT-<unset>}"' \
    '  printf "DISABLE_ADVISOR=%s\\n" "${CLAUDE_CODE_DISABLE_ADVISOR_TOOL-<unset>}"' \
    '  printf "SIMPLE=%s\\n" "${CLAUDE_CODE_SIMPLE-<unset>}"' \
    '  printf "MAX_CONTEXT=%s\\n" "${CLAUDE_CODE_MAX_CONTEXT_TOKENS-<unset>}"' \
    '  printf "AUTO_COMPACT=%s\\n" "${CLAUDE_CODE_AUTO_COMPACT_WINDOW-<unset>}"' \
    '  printf "MAX_OUTPUT=%s\\n" "${CLAUDE_CODE_MAX_OUTPUT_TOKENS-<unset>}"' \
    '  printf "AUTOCOMPACT_PCT=%s\\n" "${CLAUDE_AUTOCOMPACT_PCT_OVERRIDE-<unset>}"' \
    '  printf "MODEL_CAPS=%s\\n" "${CLAUDE_CODE_MODEL_CAPABILITIES-<unset>}"' \
    '  printf "PICKER_ROW=%s\\n" "${ANTHROPIC_CUSTOM_MODEL_OPTION-<unset>}"' \
    '  printf "BASE_URL=%s\\n" "${ANTHROPIC_BASE_URL-<unset>}"' \
    '  printf "API_KEY=%s\\n" "${ANTHROPIC_API_KEY-<unset>}"' \
    '  printf "LAUNCH_MODEL=%s\\n" "${CCMORPH_LAUNCH_MODEL-<unset>}"' \
    '  printf "LAUNCH_EFFORT=%s\\n" "${CCMORPH_LAUNCH_EFFORT-<unset>}"' \
    '  printf "MODEL_ENV=%s\\n" "${ANTHROPIC_MODEL-<unset>}"' \
    '  printf "ADVISE=%s\\n" "${CCMORPH_ADVISE-<unset>}"' \
    '  if [ -n "$CLAUDE_CONFIG_DIR" ] && [ -f "$CLAUDE_CONFIG_DIR/settings.json" ]; then' \
    '    printf "SETTINGS=%s\\n" "$(python3 -c "import json,sys; print(json.dumps(json.load(open(sys.argv[1])), separators=(chr(44), chr(58))))" "$CLAUDE_CONFIG_DIR/settings.json")"' \
    '  fi' \
    '} >> "$CCMORPH_TEST_LOG"' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"

  # Default launcher probes are hermetically reachable. Tests for discovery,
  # published metadata, and transport failure replace this stub explicitly. The
  # The status probe (-w) reads a marker; the reachability probe (-D -)
  # reads a complete HTTP header block.
  printf '%s\n' \
    '#!/bin/sh' \
    'for arg do [ "$arg" = "-w" ] && { printf "__CCMORPH_STATUS__200"; exit 0; }; done' \
    'for arg do case "$arg" in *messages*) printf "200"; exit 0 ;; esac; done' \
    'for arg do [ "$arg" = -D ] && { printf "HTTP/1.1 200 OK\r\ncontent-type: application/json\r\n\r\n"; exit 0; }; done' \
    'exit 1' \
    > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  warm_curl_stub

  # Automatic adapters are part of the launch path for custom endpoints. Keep the
  # hermetic fixture native-compatible; tests that exercise adapter behavior replace it.
  write_fake_adapter \
    'echo "NATIVE=1"' \
    'trap "exit 0" TERM INT'

  printf '%s\n' \
    'type=proxy' \
    'base_url=http://proxy.invalid' \
    'api_key=test-key' \
    'model=bootstrap-model' \
    'env.CLAUDE_CODE_ALWAYS_ENABLE_EFFORT=1' \
    > "$HOME/.config/ccmorph/proxy.conf"
}

# Fake the gateway. ccmorph must ask the endpoint what it serves rather than
# carry any per-model knowledge, so the fixture is the only source of truth
# about which models exist.
# The route probe asks curl for -w %{http_code}; any fake that only cats a body
# must answer with the __CCMORPH_STATUS__ marker the probe reads, or a hop's
# pre-close check sees a route that never answered.
make_fake_curl_probe_aware() {
  local f="$HOME/bin/curl"
  { print -r -- '#!/bin/sh'
    print -r -- 'for a do case "$a" in *http_code*) printf "__CCMORPH_STATUS__200"; exit 0 ;; esac; done'
    tail -n +2 "$f"; } > "$f.new" && mv "$f.new" "$f"
  chmod +x "$f"
  warm_curl_stub
}

# Answers the keyed status probe (-w %{http_code}, the shape doctor and the
# launch's native key check send) with the given HTTP status, keeping whatever
# stub is installed for every other shape. ProbeListing reads the answer from
# the __CCMORPH_STATUS__ marker. The latest status wins: each call prepends its
# case, and the first match exits.
make_fake_curl_status() {
  local f="$HOME/bin/curl"
  { print -r -- '#!/bin/sh'
    print -r -- 'for a do case "$a" in *http_code*) printf "\n__CCMORPH_STATUS__'"$1"'"; exit 0 ;; esac; done'
    tail -n +2 "$f"; } > "$f.new" && mv "$f.new" "$f"
  chmod +x "$f"
  warm_curl_stub
}

# Answer -D - with complete HTTP headers; leave other curl requests alone.
# Match curl -f: write the headers even when an HTTP error returns exit 22.
make_fake_curl_reach() {
  local code="$1" reason=Rejected rc=22
  case "$code" in
    2*) reason=OK rc=0 ;;
  esac
  local f="$HOME/bin/curl"
  { head -n 1 "$f" # the interpreter the installed stub chose; the lines below speak both sh and zsh
    print -r -- 'for a do'
    print -r -- '  [ "$a" = -D ] || continue'
    print -r -- "  printf \"HTTP/1.1 $code $reason\\r\\ncontent-type: application/json\\r\\n\\r\\n\""
    print -r -- "  printf %s '{\"object\":\"list\",\"data\":[]}'"
    print -r -- "  exit $rc"
    print -r -- 'done'
    tail -n +2 "$f"; } > "$f.new" && mv "$f.new" "$f"
  chmod +x "$f"
  warm_curl_stub
}

# A launch's reach probe gives a gateway five seconds to answer, and curl's own
# start sits inside that bound (util/reach.go). macOS validates a freshly written
# executable on its first exec; under a loaded machine those scans queue past the
# bound, the probe kills the stub before it ever runs, and a healthy route is
# reported as "no answer" (exit 75) — the load-only failure of #875. Installing a
# stub pays that first exec here, outside any bound, so a launch measures the
# route and never the scan. The run is isolated in an empty HOME: a stub that
# records its calls (fake_gateway's curl.args) leaves the test's own record
# untouched, and a stub that blocks must not use this (see write_curl_mock).
warm_curl_stub() {
  local stub="$HOME/bin/curl" isolated
  isolated=$(mktemp -d) || return 0
  HOME="$isolated" "$stub" </dev/null >/dev/null 2>&1
  rm -rf "$isolated"
  return 0
}

# #997: the three launches below are not about the route, but their fixture
# profiles are gateways, and a gateway launch first asks its endpoint to answer
# (#260, cli/run.go). That question is this suite's fake curl: its answer is a
# child process, and a gate at its -j5 load can leave that child unscheduled
# past the probe's five-second bound, whose verdict ends the launch before the
# behaviour the test asserts. The probe never dials the URL — the fake curl
# answers (or not) on its own — so a loopback base_url cannot answer it. A
# native Anthropic endpoint starts no adapter and asks no gateway at all, so
# the launch has nothing to wait on; setup_home's own proxy.conf keeps its
# gateway URL for the tests that assert it.
use_native_endpoint() {
  local conf="$HOME/.config/ccmorph/$1.conf" line tmp="$HOME/.config/ccmorph/$1.conf.native" found=0
  while IFS= read -r line; do
    [[ "$line" == base_url=* ]] && { line='base_url=https://api.anthropic.com'; found=1 }
    print -r -- "$line"
  done < "$conf" > "$tmp"
  (( found )) || print -r -- 'base_url=https://api.anthropic.com' >> "$tmp"
  mv "$tmp" "$conf"
}

write_curl_mock() {
  printf '%s\n' '#!/bin/zsh' "$1" > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
}

fake_gateway() {
  printf '%s\n' \
    '#!/bin/sh' \
    '# record the invocation so tests can assert on url and auth' \
    'for a do printf "%s\n" "$a" >> "$HOME/curl.args"; done' \
    '[ "${1-}" = -K ] && cat >> "$HOME/curl.args"' \
    'for a do [ "$a" = -D ] && { printf "HTTP/1.1 200 OK\r\ncontent-type: application/json\r\n\r\n"; printf "{\"object\":\"list\",\"data\":[]}"; exit 0; }; done' \
    'cat <<JSON' \
    '{"object":"list","data":[' \
    '{"id":"zeta-chat","owned_by":"vendor-b","capabilities":{"chat_completion":true}},' \
    '{"id":"alpha-chat","owned_by":"vendor-a","capabilities":{"chat_completion":true}},' \
    '{"id":"embed-only","owned_by":"vendor-c","capabilities":{"chat_completion":false,"embeddings":true}}' \
    ']}' \
    'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  make_fake_curl_probe_aware
}

# Fake the picker: take the first offered line, like a user hitting enter.
fake_fzf() {
  printf '%s\n' \
    '#!/bin/sh' \
    'input=$(cat)' \
    'printf "%s\n" "$input" > "$HOME/fzf.input"' \
    'printf "%s\n" "$input" | head -n 1' \
    > "$HOME/bin/fzf"
  chmod +x "$HOME/bin/fzf"
}

# Some Anthropic-compatible proxies rewrite non-claude model ids into
# "claude-<junk>-<reversed-id>" when a request carries anthropic-version, so the
# listing becomes unreadable and non-claude models look absent. The same endpoint
# returns clean ids without that header, and dropping it is safe for the native
# Anthropic endpoint too (it authenticates before validating the version).
test_models_does_not_send_anthropic_version() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  write_apikey_conf gw 'api_key=sk_prod_test' 'base_url=https://gateway.invalid'
  source "$CCMORPH_SOURCE"

  ccmorph _models gw >/dev/null || {
    rm -rf "$test_home"
    return 1
  }

  local rc=0
  assert_not_contains \
    "$(<"$HOME/curl.args")" \
    'anthropic-version' \
    'model discovery must not send anthropic-version: it makes proxies mangle ids' || rc=1
  assert_contains \
    "$(<"$HOME/curl.args")" \
    'x-api-key: sk_prod_test' \
    'the key must still be sent' || rc=1
  rm -rf "$test_home"
  return $rc
}


test_models_lists_only_chat_capable_from_the_gateway() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  write_apikey_conf gw \
    'api_key=sk_prod_test' \
    'base_url=https://gateway.invalid'
  source "$CCMORPH_SOURCE"

  local actual rc=0
  actual=$(ccmorph _models gw) || {
    print -u2 -- 'ccmorph models must succeed against a reachable gateway'
    rm -rf "$test_home"
    return 1
  }

  assert_contains "$actual" 'alpha-chat' 'chat-capable models must be listed' || rc=1
  assert_contains "$actual" 'zeta-chat' 'chat-capable models must be listed' || rc=1
  assert_not_contains \
    "$actual" \
    'embed-only' \
    'a model the gateway does not mark chat_completion must be omitted' || rc=1
  assert_contains "$actual" 'vendor-a' 'the owning provider must be shown' || rc=1
  # Sorted, so selection order is stable rather than gateway-order dependent.
  [[ "${actual%%$'\n'*}" == alpha-chat* ]] || {
    print -u2 -- "models output must be sorted; got: ${(qqq)actual}"
    rc=1
  }

  local args="$(<"$HOME/curl.args")"
  assert_contains \
    "$args" \
    'https://gateway.invalid/v1/models' \
    "models must query the profile's own base_url" || rc=1
  assert_contains \
    "$args" \
    'x-api-key: sk_prod_test' \
    "models must authenticate with the profile's key" || rc=1
  rm -rf "$test_home"
  return $rc
}

# GH-279: the listing's second column must name the model — the owner when the
# listing carries one, else the display name Anthropic-shaped listings carry, and
# nothing at all when there is neither. A lone ? named nothing.
test_models_second_column_shows_display_name_or_owner() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    '#!/bin/sh' \
    'for a do case "$a" in *http_code*) echo 200; exit 0 ;; esac; done' \
    'cat <<JSON' \
    '{"object":"list","data":[' \
    '{"id":"claude-haiku-fake-1","display_name":"Fake Haiku 1"},' \
    '{"id":"glm-fake-9","object":"model","owned_by":"fakeco"},' \
    '{"id":"bare-fake-2"}' \
    ']}' \
    'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  write_apikey_conf gw \
    'api_key=sk_prod_test' \
    'base_url=https://gateway.invalid'
  source "$CCMORPH_SOURCE"

  local actual
  actual=$(ccmorph _models gw) || {
    print -u2 -- 'ccmorph models must succeed against a reachable gateway'
    rm -rf "$test_home"
    return 1
  }

  # Sorted, one row per chat model: the id, then the display name or the owner,
  # and an empty column when the listing has neither.
  local want=$'bare-fake-2\t\nclaude-haiku-fake-1\tFake Haiku 1\nglm-fake-9\tfakeco'
  [[ "$actual" == "$want" ]] || {
    print -u2 -- "the second column must name the model, never a bare ? (got: ${(qqq)actual})"
    rm -rf "$test_home"
    return 1
  }
  rm -rf "$test_home"
}

# A gateway records the HTTPS_PROXY it was invoked with, so a test can prove
# discovery went through the connect proxy.
fake_gateway_records_proxy() {
  printf '%s\n' \
    '#!/bin/sh' \
    'for arg do' \
    '  if [ "$arg" = "-w" ]; then printf "000"; exit 28; fi' \
    'done' \
    'printf "HTTPS_PROXY=%s\n" "${HTTPS_PROXY-<unset>}" >> "$HOME/curl.env"' \
    'cat <<JSON' \
    '{"object":"list","data":[{"id":"a-chat","owned_by":"v","capabilities":{"chat_completion":true}}]}' \
    'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
}

# Regression: every launch path used to hand its network consumers
# `HTTPS_PROXY="${_ccm_route_https_proxy:-}"`, which BLANKED an ambient proxy
# whenever no transport ran — the operator's own bridge was deleted by the tool
# that should have used it. Discovery must see the caller's value unchanged.
test_models_discovery_uses_the_ambient_proxy() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway_records_proxy
  write_apikey_conf gw \
    'api_key=sk_prod_test' 'base_url=https://alternate.invalid'
  source "$CCMORPH_SOURCE"

  local rc=0
  HTTPS_PROXY='http://127.0.0.1:47999' https_proxy='http://127.0.0.1:47999' \
    ccmorph _models gw >/dev/null 2>&1 || {
    print -u2 -- 'discovery must succeed through the ambient proxy'
    rc=1
  }
  assert_contains "$(<"$HOME/curl.env")" 'HTTPS_PROXY=http://127.0.0.1:47999' \
    'discovery curl must see the ambient proxy, never a blanked one' || rc=1
  rm -rf "$test_home"
  return $rc
}

# Endpoints that predate or omit a capabilities field (the native Anthropic
# model list, and Anthropic-shaped local translators) must not be filtered to
# nothing. Absence of a declaration is not a denial.
test_models_keeps_entries_that_declare_no_capabilities() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    '#!/bin/sh' \
    'cat <<JSON' \
    '{"data":[' \
    '{"id":"plain-a","object":"model","owned_by":"vendor-a"},' \
    '{"id":"plain-b","object":"model","owned_by":"vendor-b"}' \
    ']}' \
    'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  make_fake_curl_probe_aware
  write_apikey_conf native 'api_key=sk-test-native'
  source "$CCMORPH_SOURCE"

  local actual rc=0
  actual=$(ccmorph _models native) || {
    print -u2 -- 'an endpoint without a capabilities field must still list models'
    rm -rf "$test_home"
    return 1
  }

  assert_contains "$actual" 'plain-a' 'undeclared capability must not exclude a model' || rc=1
  assert_contains "$actual" 'plain-b' 'undeclared capability must not exclude a model' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_models_defaults_to_anthropic_when_profile_has_no_base_url() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  write_apikey_conf native 'api_key=sk-test-native'
  source "$CCMORPH_SOURCE"

  ccmorph _models native >/dev/null || {
    rm -rf "$test_home"
    return 1
  }

  local rc=0
  assert_contains \
    "$(<"$HOME/curl.args")" \
    'https://api.anthropic.com/v1/models' \
    'a profile with no base_url must query the native endpoint' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_models_rejects_a_profile_with_no_key() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  printf '%s\n' 'type=sub' 'email=a@b.c' > "$HOME/.config/ccmorph/subacct.conf"
  source "$CCMORPH_SOURCE"

  local rc=0
  if ccmorph _models subacct >/dev/null 2>&1; then
    print -u2 -- 'a subscription profile has no key to query a gateway with'
    rc=1
  fi
  rm -rf "$test_home"
  return $rc
}

# Defaults use Claude Code's native model and effortLevel settings. /model may
# save a new default without competing with an environment pin. Readers still
# honor explicit legacy environment overrides until the user sets a model again.
test_the_listing_shows_the_model_that_will_actually_launch() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  # The conf carries a bootstrap value; the profile's real default is elsewhere.
  write_apikey_conf gw 'api_key=k' 'base_url=https://gateway.invalid' \
    'model=conf-bootstrap'
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{"model":"chosen-model"}' > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0 shown
  shown=$(ccmorph list) || {
    print -u2 -- 'the listing must succeed'
    rm -rf "$test_home"; return 1
  }
  assert_contains "$shown" 'conf-bootstrap' \
    'the listing must show the configured conf default' || rc=1
  assert_not_contains "$shown" 'chosen-model' \
    'native inline state must not override a configured default' || rc=1

  rm -rf "$test_home"
  return $rc
}

# An profile that sets no default is a real state, and the listing must say so
# rather than printing a stale conf value or a bare `?`.
test_the_listing_names_an_account_with_no_default_model() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  write_apikey_conf gw 'api_key=k' 'base_url=https://gateway.invalid'
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0 shown
  shown=$(ccmorph list) || { rm -rf "$test_home"; return 1; }
  assert_not_contains "$shown" '→ ?' \
    'an unset default must not be shown as an unexplained question mark' || rc=1

  rm -rf "$test_home"
  return $rc
}

# `list` silently ignored anything after it (#268): `ccmorph list --json` printed
# the plain listing with exit 0, so a person believed a flag that never existed.
# The unknown word is named and refused.
test_the_listing_refuses_words_after_the_verb() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  write_apikey_conf gw 'api_key=k' 'base_url=https://gateway.invalid'
  source "$CCMORPH_SOURCE"

  local rc=0 err
  if err=$(ccmorph list --json 2>&1 >/dev/null); then
    print -u2 -- 'list --json must fail, not print the plain listing as if it worked'
    rc=1
  fi
  assert_contains "$err" '--json' 'the unknown option must be named' || rc=1
  if err=$(ccmorph list extra words here 2>&1 >/dev/null); then
    print -u2 -- 'a stray word after list must fail'
    rc=1
  fi
  assert_contains "$err" 'extra' 'the stray word must be named' || rc=1

  rm -rf "$test_home"
  return $rc
}

test_model_command_sets_the_profiles_default_model() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  fake_gateway
  write_apikey_conf gw 'api_key=sk_prod_test' 'base_url=https://gateway.invalid'
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{"effortLevel":"high"}' > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
  ccmorph set gw model alpha-chat >/dev/null || {
    print -u2 -- 'ccmorph model <name> <id> must succeed'
    rm -rf "$test_home"; return 1
  }
  local got
  got=$(python3 -c '
import json, sys
d = json.load(open(sys.argv[1]))
env = d.get("env") or {}
print(d.get("model"), d.get("effortLevel"), "ANTHROPIC_MODEL" in env)
' "$HOME/.config/ccmorph/profiles/gw/settings.json")
  [[ "$got" == "None high False" && "$(ccmorph get gw model)" == alpha-chat ]] || {
    print -u2 -- "the default model must save in conf without changing native settings (got: $got)"
    rc=1
  }

  # No argument reports, never guesses.
  local shown
  shown=$(ccmorph get gw model) || rc=1
  assert_contains "$shown" 'alpha-chat' \
    'ccmorph get <profile> model must report the current default' || rc=1
  rm -rf "$test_home"
  return $rc
}

# `-i` reuses the picker already here rather than growing a second one: it lists what
# the endpoint serves and emits a bare id. It is a FLAG, not a value, which is what
# both earlier spellings got wrong -- `@menu` had to be repeated per slot, and `?` was
# eaten by the caller's shell before ccmorph ever started.
#
# It now SAVES rather than erroring. `-i` meaning "ask" at launch and "invalid
# argument" at `set` made one flag behave two ways depending on the verb, and a
# gateway's model list cannot be enumerated in advance -- so refusing to ask was
# refusing the only reliable way to spell a model id. A missing value means the same
# request as an explicit `-i`.
test_set_model_interactively_saves_the_chosen_id() {
  local test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  fake_gateway_picker
  source "$CCMORPH_SOURCE"
  local rc=0 out saved

  # fake_fzf takes the first offered row. The listing is sorted, so that is
  # alpha-chat -- an id this test never types, which is the point.
  out=$(ccmorph set gw model -i 2>/dev/null) || {
    print -u2 -- '-i must save a chosen model, not fail'
    rm -rf "$test_home"; return 1
  }
  [[ "$out" == alpha-chat ]] || {
    print -u2 -- "-i must print the bare chosen id (got: $out)"; rc=1
  }
  saved=$(ccmorph get gw model 2>/dev/null)
  [[ "$saved" == alpha-chat ]] || {
    print -u2 -- "the chosen model must be saved (got: $saved)"; rc=1
  }
  # The non-chat model must never be offered.
  assert_not_contains "$(<"$HOME/fzf.input")" 'embed-only' \
    'the picker must not offer a model that cannot serve a session' || rc=1

  # A missing value is the same request as an explicit -i.
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  out=$(ccmorph set gw model 2>/dev/null) || {
    print -u2 -- 'an omitted value must open the picker, not error'; rc=1
  }
  [[ "$out" == alpha-chat ]] || {
    print -u2 -- "an omitted value must save the chosen id (got: $out)"; rc=1
  }
  rm -rf "$test_home"
  return $rc
}

# An fzf without a scrollbar (before 0.36) must not hide rows silently: the
# window is sized to the list when the terminal allows, and the header says so
# when it cannot (#278).
test_search_picker_on_an_old_fzf_never_hides_rows_silently_issue_278() {
  local test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  printf '%s\n' \
    '#!/bin/sh' \
    'if [ "$1" = --version ]; then echo 0.29.0; exit 0; fi' \
    'for a do printf "%s\n" "$a"; done > "$HOME/fzf.args"' \
    'head -n 1' > "$HOME/bin/fzf"
  chmod +x "$HOME/bin/fzf"
  source "$CCMORPH_SOURCE"
  local rc=0 picked i
  local -a short long
  for i in {1..10}; do short+=("r$i"$'\t'"Row $i"); done
  for i in {1..30}; do long+=("r$i"$'\t'"Row $i"); done

  picked=$(TERM=xterm-256color ccmorph _ui select search Pick "${(F)short}" 2>/dev/null)
  [[ "$picked" == r1 ]] || { print -u2 -- "the first offered row must be picked (got: $picked)"; rc=1 }
  assert_contains "$(<"$HOME/fzf.args")" $'--height\n15\n' \
    'a list that fits must get a window of rows plus the five lines fzf spends' || rc=1
  assert_contains "$(<"$HOME/fzf.args")" $'--header\n↑/↓ Move' \
    'a list that fits needs no cut warning' || rc=1
  assert_not_contains "$(<"$HOME/fzf.args")" 'More rows than fit here' \
    'a list that fits must not claim rows are cut' || rc=1
  assert_not_contains "$(<"$HOME/fzf.args")" '--scrollbar' \
    'an old fzf must not be given the scrollbar flag' || rc=1

  picked=$(TERM=xterm-256color ccmorph _ui select search Pick "${(F)long}" 2>/dev/null)
  assert_contains "$(<"$HOME/fzf.args")" $'--height\n23\n' \
    'a list the terminal cannot hold gets the whole terminal' || rc=1
  assert_contains "$(<"$HOME/fzf.args")" $'--header\nMore rows than fit here:' \
    'a cut list must say rows are cut' || rc=1
  rm -rf "$test_home"
  return $rc
}

# #725: a call with no terminal anywhere to answer must refuse by name, never
# wait and never take an answer it could not have shown anyone. The fzf here
# marks its own launch: were it started, the test fails even if it somehow
# answered. The verb is launched detached from any controlling terminal (a
# session of its own, exactly the state a script, pipe or CI job is in): the
# suite itself may run on a developer's terminal, and there a real picker may
# lawfully wait for that developer's keys -- what this guards is the state
# where no keys can ever arrive. `run -i`, `config`, `inspect` and `inspect -i`
# under a closed stdin must each exit at once, non-zero, with the missing
# terminal named -- not hang, not print the picker's Cancelled, and not launch
# the picker at all. (A TERM that allows fzf is forced: the refusal must be
# the picker's own condition, not a dumb-terminal detour around it.)
test_pickers_refuse_by_name_without_a_terminal_issue_725() {
  local test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  write_apikey_conf gw 'api_key=sk_prod_test' 'base_url=https://gateway.invalid'
  printf '%s\n' \
    '#!/bin/sh' \
    '[ "$1" = --version ] && { echo "0.75.0 (fake)"; exit 0; }' \
    'echo $$ > "$HOME/fzf.pid"' \
    'exec sleep 120' \
    > "$HOME/bin/fzf"
  chmod +x "$HOME/bin/fzf"
  source "$CCMORPH_SOURCE"

  # Detach launcher: fork, give the child a session (and so no controlling
  # terminal), exec the verb there, forward its exit code. The child's pid
  # goes to a file so a timeout can end the whole chain. python3 is already
  # the suite's fixture interpreter (write_profile_context).
  local detach='import os, sys
pid = os.fork()
if pid == 0:
    os.setsid()
    os.execvp(sys.argv[1], sys.argv[1:])
    os._exit(127)
open(os.environ["HOME"] + "/verb.pid", "w").write(str(pid))
_, status = os.waitpid(pid, 0)
sys.exit(status >> 8 if os.WIFEXITED(status) else 1)'

  local -a verbs=('run -i' 'config' 'inspect' 'inspect -i')
  local v feed out job i code rc=0
  # The issue's step A pipes a newline in; the rest close stdin. Neither is a
  # terminal, so each verb is run both ways.
  for feed in closed piped; do
  for v in $verbs; do
    out="$HOME/refusal.out"
    : > "$out"; : > "$HOME/verb.pid"; : > "$HOME/fzf.pid"
    # v stays one scalar here on purpose: ${=v} inside double quotes would
    # split the "-i" into a separate argument to python, and the picker's
    # flag would die silently before the detached shell ever saw it.
    if [[ $feed == closed ]]; then
      ( TERM=xterm-256color python3 -c "$detach" zsh -c \
          "source ${(q)CCMORPH_SOURCE} && ccmorph $v" </dev/null >"$out" 2>&1 ) &
    else
      ( print -r -- '' | TERM=xterm-256color python3 -c "$detach" zsh -c \
          "source ${(q)CCMORPH_SOURCE} && ccmorph $v" >"$out" 2>&1 ) &
    fi
    job=$!
    i=0
    while (( ++i <= 200 )); do kill -0 $job 2>/dev/null || break; command sleep 0.1; done
    if kill -0 $job 2>/dev/null; then
      # The picker's own wait is still running: end it, fail the verb, and
      # say nothing about its output -- there will be none to read.
      [[ ! -s "$HOME/fzf.pid" ]] || kill -KILL $(<$HOME/fzf.pid) 2>/dev/null
      [[ ! -s "$HOME/verb.pid" ]] || kill -KILL $(<$HOME/verb.pid) 2>/dev/null
      kill -KILL $job 2>/dev/null; wait $job 2>/dev/null
      print -u2 -- "ccmorph $v ($feed stdin) with no terminal waited forever instead of refusing"
      rc=1
      continue
    fi
    wait $job; code=$?
    (( code != 0 )) || { print -u2 -- "ccmorph $v ($feed stdin) with no terminal must exit non-zero (got 0)"; rc=1; }
    assert_contains "$(<"$out")" 'needs a terminal' \
      "ccmorph $v ($feed stdin) must name the missing terminal as the cause" || rc=1
    assert_not_contains "$(<"$out")" 'Cancelled' \
      "ccmorph $v ($feed stdin) with no picker run must not answer with Cancelled" || rc=1
    # The fzf here would have printed a choice had it run: the answer is not
    # taken without a terminal, so the picker must not be launched at all.
    [[ ! -s "$HOME/fzf.pid" ]] || {
      print -u2 -- "ccmorph $v ($feed stdin) launched a picker with no terminal to answer it"
      rc=1
    }
  done
  done
  rm -rf "$test_home"
  return $rc
}

# The five levels are Claude Code's own fixed enum, so this picker needs no
# endpoint call -- and must not make one.
test_set_effort_interactively_offers_the_engine_levels() {
  local test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  fake_fzf
  write_apikey_conf gw 'api_key=k' 'base_url=https://gateway.invalid'
  source "$CCMORPH_SOURCE"
  # The core's picker offers these rows; the PTY suite drives the real keys.
  local rc=0 out offered
  offered=$(ccmorph _ui rows effort gw 2>/dev/null) || {
    print -u2 -- '-i must offer effort levels'
    rm -rf "$test_home"; return 1
  }
  out="${${offered%%$'\n'*}%%$'\t'*}"
  ccmorph set gw effort "$out" >/dev/null 2>&1 || { print -u2 -- '-i must save a chosen effort level'; rc=1; }
  [[ ! -f "$HOME/fzf.input" ]] || { print -u2 -- "fixed effort choices must not invoke fzf"; rc=1; }
  local level
  for level in low medium high xhigh max; do
    assert_contains "$offered" "$level" "the picker must offer $level" || rc=1
  done
  # No endpoint call belongs in a closed-enum picker.
  [[ ! -f "$HOME/curl.args" ]] || {
    print -u2 -- 'the effort picker must not query the endpoint'; rc=1
  }
  rm -rf "$test_home"
  return $rc
}

# Without fzf the flag cannot open a list, but it must still leave the reader able
# to finish the job: the exact command for THIS slot, and the values to choose from.
test_the_picker_without_fzf_names_the_direct_command_and_the_choices() {
  local test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  write_apikey_conf gw 'api_key=k' 'base_url=https://gateway.invalid'
  source "$CCMORPH_SOURCE"
  local rc=0 err
  # `whence -p fzf` searches PATH, so hiding fzf means a PATH without it -- but the
  # library needs mkdir and friends, so the real PATH minus fzf's directory is what
  # this needs, not $HOME/bin alone.
  local nofzf real_fzf
  real_fzf=$(whence -p fzf 2>/dev/null)
  if [[ -n "$real_fzf" ]]; then
    nofzf="${PATH//${real_fzf:h}:/}"
  else
    nofzf="$PATH"   # already absent; the assertions below still apply
  fi
  err=$(PATH="$nofzf" ccmorph set gw effort -i 2>&1) && {
    print -u2 -- 'without fzf the picker must fail rather than guess'
    rc=1
  }
  assert_contains "$err" 'ccmorph set gw effort' \
    'the refusal must name the direct command with the profile filled in' || rc=1
  assert_contains "$err" 'xhigh' \
    'the refusal must still show what there was to choose from' || rc=1
  rm -rf "$test_home"
  return $rc
}

# A test home's PATH must not carry the machine's own provider bridge: the add
# menu reads its provider rows from cliproxyapi on PATH, so a real copy decides
# the rows and the label column a test sees — green on a gate without it and
# red only where the bridge is installed (#414).
test_a_test_home_hides_the_machines_bridge_issue_414() {
  local test_home=$(mktemp -d)
  local rc=0
  setup_home "$test_home"
  whence -p cliproxyapi >/dev/null 2>&1 && {
    print -u2 -- "the machine's cliproxyapi reached the test PATH: $(whence -p cliproxyapi)"
    rc=1
  }
  # A test's own stub is still found: that is how an add test seeds its rows.
  printf '%s\n' '#!/bin/sh' 'exit 0' > "$HOME/bin/cliproxyapi"
  chmod +x "$HOME/bin/cliproxyapi"
  [[ "$(whence -p cliproxyapi)" == "$HOME/bin/cliproxyapi" ]] || {
    print -u2 -- "a stub bridge in \$HOME/bin must be what the test's PATH finds"
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

# The hiding must take only the bridge, not its neighbours: a PATH entry that
# carries cliproxyapi was dropped whole, so a machine keeping the bridge next
# to its other tools starved the cleaned PATH of them — jq, even zsh (#476).
# A crafted entry with the bridge and a second stub stands in for such a
# machine; the cleaned PATH must resolve the second stub and not the bridge.
test_a_bridged_path_entry_keeps_its_coresident_tools_issue_476() {
  local test_home=$(mktemp -d)
  local rc=0
  local both="$test_home/bin"
  mkdir -p "$both"
  printf '%s\n' '#!/bin/sh' 'exit 0' > "$both/cliproxyapi"
  printf '%s\n' '#!/bin/sh' 'exit 0' > "$both/agy"
  printf '%s\n' '#!/bin/sh' 'exit 0' > "$both/jq"
  chmod +x "$both/cliproxyapi" "$both/agy" "$both/jq"
  # The printed list, not REPLY: the print is the one contract every form of
  # the helper keeps, so the pin reads the same on a tree that only drops. The
  # mirror the helper makes inside the substitution is this test's to remove —
  # the registration lands in the substitution's subshell and dies with it.
  local cleaned
  cleaned=$(bridgeless_path "$both")
  # Save and restore: the assertions need the cleaned PATH alone, and the
  # cleanup below needs rm back.
  local saved_path="$PATH" found
  PATH="$cleaned"
  found="$(whence -p jq)"
  [[ -n "$found" && "$found" -ef "$both/jq" ]] || {
    print -u2 -- "the cleaned PATH must resolve a tool sharing the bridge's entry, got: ${found:-nothing}"
    rc=1
  }
  found="$(whence -p cliproxyapi)"
  [[ -z "$found" ]] || {
    print -u2 -- "the cleaned PATH must not resolve the bridge: $found"
    rc=1
  }
  found="$(whence -p agy)"
  [[ -z "$found" ]] || {
    print -u2 -- "the cleaned PATH must not resolve agy: $found"
    rc=1
  }
  PATH="$saved_path"
  [[ -n "$cleaned" ]] && rm -rf -- "$cleaned"
  rm -rf "$test_home"
  return $rc
}

# `ccmorph model` writes settings.json's `model`, but a profile naming a backend
# model in its conf ALSO injects `--model <conf value>` at launch -- and a CLI
# argument outranks every settings layer in Claude Code. So on exactly the profiles
# this command exists for (proxy/apikey with `model=`), the value it saved was
# overridden on the very next launch and the command looked inert. The saved default
# is a later, more specific choice than the conf's bootstrap value, so it wins.
test_saved_default_model_beats_the_confs_bootstrap_model_at_launch() {
  local test_home
  test_home=$(mktemp -d)
  local -x TMPDIR="$test_home/tmp"
  mkdir -p "$TMPDIR"
  setup_home "$test_home"
  mkdir -p "$HOME/.config/ccmorph/profiles/proxy"
  # `ccmorph set proxy model chosen-model` writes exactly this.
  print -r -- '{"model":"chosen-model"}' \
    > "$HOME/.config/ccmorph/profiles/proxy/settings.json"
  source "$CCMORPH_SOURCE"

  _ccm_launch -a proxy prompt || {
    rm -rf "$test_home"
    return 1
  }

  local actual rc=0
  actual=$(grep -E '^(ARG|MODEL_ENV)' "$CCMORPH_TEST_LOG")
  assert_contains "$actual" 'MODEL_ENV=bootstrap-model' \
    'the configured default model must be what launch hands Claude Code' || rc=1
  assert_not_contains "$actual" 'chosen-model' \
    'native saved state must not override the configured default' || rc=1

  rm -rf "$test_home"
  return $rc
}

# An explicit `--model` on the command line still beats the saved default: it is
# the most specific choice of the three, and the fix above must not invert that.
test_explicit_model_flag_beats_the_saved_default() {
  local test_home
  test_home=$(mktemp -d)
  local -x TMPDIR="$test_home/tmp"
  mkdir -p "$TMPDIR"
  setup_home "$test_home"
  mkdir -p "$HOME/.config/ccmorph/profiles/proxy"
  print -r -- '{"model":"chosen-model"}' \
    > "$HOME/.config/ccmorph/profiles/proxy/settings.json"
  source "$CCMORPH_SOURCE"

  _ccm_launch -a proxy --model flag-model prompt || {
    rm -rf "$test_home"
    return 1
  }

  # Asserted on the argv line only: the saved `model` key still sits in the
  # settings overlay, which is correct -- Claude Code just ranks the flag above it.
  local actual rc=0
  actual=$(grep '^ARG' "$CCMORPH_TEST_LOG")
  assert_contains "$actual" $'--model\tflag-model' \
    'an explicit --model must reach Claude Code' || rc=1
  assert_not_contains "$actual" 'chosen-model' \
    'an explicit --model must outrank the saved default' || rc=1

  rm -rf "$test_home"
  return $rc
}

# settings.json is Claude Code's file. `ccmorph effort` edits ONE key in it and
# every other key survives untouched -- including `modelSettings`, which is Claude
# Code's own per-model state written by an in-session `/effort`.
#
# v1.15.1 deleted those entries so this command's value would always win. That
# inverted the tool's job: ccmorph is a convenient editor for a default, not an
# arbiter of Claude Code's precedence. Claude Code consults per-model effort before
# the top-level default; that hierarchy is its design to own.
test_effort_command_leaves_native_per_model_state_untouched() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  write_apikey_conf gw 'api_key=sk_prod_test' 'base_url=https://gateway.invalid'
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- \
    '{"modelSettings":{"kimi-k3":{"effortLevel":"low"},"other":{"effortLevel":"low","thinkingBudget":7}}}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
  ccmorph set gw effort xhigh >/dev/null || {
    print -u2 -- 'ccmorph effort <profile> <level> must succeed'
    rm -rf "$test_home"; return 1
  }
  local got
  got=$(python3 -c '
import json, sys
d = json.load(open(sys.argv[1]))
ms = d.get("modelSettings") or {}
print(d.get("effortLevel"),
      (ms.get("kimi-k3") or {}).get("effortLevel"),
      (ms.get("other") or {}).get("effortLevel"),
      (ms.get("other") or {}).get("thinkingBudget"))
' "$HOME/.config/ccmorph/profiles/gw/settings.json")
  # The default is written; every native per-model entry is exactly as it was.
  [[ "$got" == "None low low 7" && "$(ccmorph get gw effort)" == xhigh ]] || {
    print -u2 -- "native modelSettings must survive a new default (got: $got)"
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

test_effort_command_sets_the_profiles_default_effort() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  write_apikey_conf gw 'api_key=sk_prod_test' 'base_url=https://gateway.invalid'
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{"model":"kept-model"}' > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
  ccmorph set gw effort xhigh >/dev/null || {
    print -u2 -- 'ccmorph effort <name> <level> must succeed'
    rm -rf "$test_home"; return 1
  }
  local got
  got=$(python3 -c '
import json, sys
d = json.load(open(sys.argv[1]))
print(d.get("effortLevel"), d.get("model"))
' "$HOME/.config/ccmorph/profiles/gw/settings.json")
  [[ "$got" == "None kept-model" && "$(ccmorph get gw effort)" == xhigh ]] || {
    print -u2 -- "the default effort must land in conf, native settings kept (got: $got)"
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

# Claude Code's own enum is low|medium|high|xhigh|max. Accepting anything else
# would write a value the binary drops, so the profile would silently keep the old one.
test_effort_command_refuses_a_level_claude_code_would_drop() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  write_apikey_conf gw 'api_key=sk_prod_test' 'base_url=https://gateway.invalid'
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  source "$CCMORPH_SOURCE"

  local rc=0
  if ccmorph set gw effort turbo >/dev/null 2>&1; then
    print -u2 -- 'an effort level outside low|medium|high|xhigh|max must be refused'
    rc=1
  fi
  [[ ! -f "$HOME/.config/ccmorph/profiles/gw/settings.json" ]] ||
    assert_not_contains "$(<"$HOME/.config/ccmorph/profiles/gw/settings.json")" 'turbo' \
      'a refused level must not be written' || rc=1
  rm -rf "$test_home"
  return $rc
}

# GH-839: one hand-edited conf line must give every reader the same named
# refusal, and `set effort <valid>` is the repair for a saved level the conf
# refuses. Before this, list hid the profile and called the home empty, get
# answered confidently, and set/config died on an unnamed store error.
test_one_invalid_conf_line_names_the_same_fault_to_every_reader() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  mkdir -p "$HOME/.config/ccmorph/profiles/vp"
  write_apikey_conf vp 'bogus_key=1'
  print -r -- 'api_key=sk_prod_test' >> "$HOME/.config/ccmorph/vp.conf"
  source "$CCMORPH_SOURCE"

  local rc=0 out reader st
  for reader in 'list' 'get vp model' 'get vp base_url' 'inspect vp' 'config vp' 'set vp model x'; do
    out=$(ccmorph ${=reader} 2>&1 </dev/null)
    st=$?
    assert_contains "$out" "unknown key 'bogus_key' in 'vp'" \
      "$reader must name the same unknown key (got: $out)" || rc=1
    [[ $reader == list || $st -ne 0 ]] || {
      print -u2 -- "$reader must refuse an invalid profile (exit $st)"
      rc=1
    }
  done
  out=$(ccmorph list 2>&1)
  assert_contains "$out" "remove the unknown key 'bogus_key'" \
    'the skip line must name the edit that repairs the conf' || rc=1
  assert_contains "$out" 'ccmorph rm vp' \
    'the skip line must name the removal that always works' || rc=1
  assert_not_contains "$out" 'No profiles yet' \
    'a home with a skipped profile must not be called empty' || rc=1
  assert_not_contains "$(<"$HOME/.config/ccmorph/vp.conf")" 'model=x' \
    'the set that refused the conf must not have written' || rc=1

  # The same home, one line replaced: an effort the conf refuses.
  python3 - "$HOME/.config/ccmorph/vp.conf" <<'PY'
import sys
p = sys.argv[1]
lines = [l for l in open(p).read().splitlines() if not l.startswith('bogus_key=')]
open(p, 'w').write('\n'.join(lines) + '\n')
PY
  print -r -- 'effort=ultra' >> "$HOME/.config/ccmorph/vp.conf"
  for reader in 'list' 'get vp model' 'inspect vp' 'config vp' 'set vp model x'; do
    out=$(ccmorph ${=reader} 2>&1 </dev/null)
    assert_contains "$out" "invalid effort 'ultra' in 'vp': effort must be low, medium, high, xhigh or max" \
      "$reader must name the value and the legal set (got: $out)" || rc=1
  done
  ccmorph set vp effort high >/dev/null || {
    print -u2 -- 'set effort high must repair an invalid saved effort'
    rc=1
  }
  [[ "$(ccmorph get vp effort)" == high ]] || {
    print -u2 -- 'the repaired effort must be the one saved'
    rc=1
  }
  out=$(ccmorph list 2>&1)
  assert_contains "$out" 'vp (API key' \
    'the repaired profile must be listed again' || rc=1
  assert_not_contains "$out" 'skipping invalid profile' \
    'a repaired profile must not be skipped' || rc=1

  # GH-1138: router status must name the actual conf it read, not recommend
  # removing the healthy profile whose read was redirected to the override.
  local override="$test_home/router override.conf"
  printf 'type=apikey\napi_key=sk-test\r\n' > "$override"
  out=$(CCMORPH_STATE_DIR="$HOME/.config/ccmorph" XDG_STATE_HOME="$test_home/state" \
    MODEL_WINDOW_PROFILE_CONF="$override" ccmorph router status) || rc=1
  assert_contains "$out" "MODEL_WINDOW_PROFILE_CONF=\"$override\"" \
    'router status must identify the override file that was refused' || rc=1
  assert_contains "$out" "malformed config for 'router override'" \
    'router status must name the refusal' || rc=1
  assert_not_contains "$out" 'ccmorph rm vp' \
    'router status must not prescribe removal of a healthy profile' || rc=1

  rm -rf "$test_home"
  return $rc
}

# GH-915: a fixture with a plain credential reaches the keychain migration on
# macOS, and a scratch HOME does not isolate the login keychain: the
# security(1) on PATH would add-or-update the fixture's keys there. A
# home-local stub that fails every call makes "no login keychain" the
# fixture's own state, as tests/rm_legacy_name_test.py's stub does.
stub_security_in_home() {
  printf '%s\n' '#!/bin/sh' 'exit 1' > "$HOME/bin/security"
  chmod 700 "$HOME/bin/security"
  # The fixture owns the PATH it hands its children: whichever order setup_home
  # left, the stub comes first, so no child can reach the operator's security(1).
  export PATH="$HOME/bin:$PATH"
  # And the caller fails the witness when even that does not resolve to it.
  [[ $(whence -p security) == "$HOME/bin/security" ]]
}

# GH-915: a conf saved under a name the validator rejects — the shipped
# template copied to `my[proj].conf` — left every documented path out broken:
# list printed `or delete it: ccmorph rm my[proj]`, zsh ate the unquoted name,
# and quoted, rm and mv refused the exact name the scanner had just printed
# (while the refusal itself listed that name under `Profiles:`). Now the hint
# runs as printed, rm removes the conf and mv renames it, the bare
# "invalid profile name" line is folded into the one skip line, and a refusal
# stops listing the name it refuses to touch.
test_the_list_hint_removes_the_conf_it_skipped_gh_915() {
  local test_home rc=0 out st skip_line del
  test_home=$(mktemp -d)
  setup_home "$test_home"
  stub_security_in_home || { print -u2 -- 'the fixture security stub must be first on PATH'; rc=1 }
  write_apikey_conf work 'api_key=sk_prod_test' 'base_url=http://127.0.0.1:9/v1'
  install -m 600 "$REPO_ROOT/share/profile.conf.example" "$HOME/.config/ccmorph/my[proj].conf"
  source "$CCMORPH_SOURCE"

  out=$(ccmorph list 2>&1)
  assert_contains "$out" "skipping invalid profile 'my[proj]'" \
    'list must still say which conf it skipped (got: '"$out"')' || rc=1
  # The bare "invalid profile name" line carried nothing the skip line lacks;
  # it must be folded into that one line.
  (( ${${(f)out}[(I)ccmorph: invalid profile name]} == 0 )) || {
    print -u2 -- 'list must fold the bare invalid-name line into the skip line'
    rc=1
  }
  # The delete command extracted from list's own output must run as printed —
  # this is what the person pastes back, and in zsh an unquoted name there
  # dies at the glob before ccmorph is ever reached.
  skip_line=${${(M)${(f)out}:#*skipping invalid profile*}[-1]}
  del=${skip_line#*or delete it: }
  [[ $del == 'ccmorph rm '* ]] || {
    print -u2 -- "the skip line must end with the delete command (got: $skip_line)"
    rc=1
  }
  if (( rc == 0 )); then
    print -r -- y | eval "$del"; st=$?
    (( st == 0 )) || {
      print -u2 -- "the delete command list printed must exit 0: $del (exit $st)"
      rc=1
    }
    [[ ! -e "$HOME/.config/ccmorph/my[proj].conf" ]] || {
      print -u2 -- 'the conf list pointed at must be gone'
      rc=1
    }
    out=$(ccmorph list 2>&1)
    assert_not_contains "$out" 'my[proj]' \
      'the removed conf must not be skipped anymore' || rc=1
    assert_contains "$out" 'work (API key' \
      'the valid profile must still be listed' || rc=1
  fi

  # mv renames the skipped conf to a valid name — the README's non-hand-edit
  # way out — and the conf loads under the new name.
  install -m 600 "$REPO_ROOT/share/profile.conf.example" "$HOME/.config/ccmorph/my[proj].conf"
  out=$(ccmorph mv 'my[proj]' renamed 2>&1); st=$?
  (( st == 0 )) || {
    print -u2 -- "mv must rename the skipped conf to a valid name (exit $st: $out)"
    rc=1
  }
  [[ -f "$HOME/.config/ccmorph/renamed.conf" && ! -e "$HOME/.config/ccmorph/my[proj].conf" ]] || {
    print -u2 -- 'mv must leave only the renamed conf'
    rc=1
  }
  out=$(ccmorph list 2>&1)
  assert_contains "$out" 'renamed (API key' \
    'the renamed conf must load as a profile' || rc=1

  # The refusals keep their teeth and stop advertising what they refuse: a
  # word that names no conf is still refused, and the invalid name no longer
  # stands under Profiles:.
  install -m 600 "$REPO_ROOT/share/profile.conf.example" "$HOME/.config/ccmorph/my[proj].conf"
  rm -f "$HOME/.config/ccmorph/renamed.conf"
  out=$(ccmorph rm 'nope[' 2>&1); st=$?
  (( st == 1 )) || {
    print -u2 -- "rm must still refuse a word that names no conf (exit $st)"
    rc=1
  }
  assert_contains "$out" "invalid profile name 'nope['" \
    'the refusal must name the word' || rc=1
  assert_not_contains "$out" 'my[proj]' \
    'a refusal must not list the invalid name it refuses to touch' || rc=1
  out=$(ccmorph use 'my[proj]' 2>&1); st=$?
  (( st == 1 )) || {
    print -u2 -- 'use must still refuse a name the validator rejects (exit '"$st"')'
    rc=1
  }
  assert_contains "$out" "invalid profile name 'my[proj]'" \
    'the refusal must name the refused word' || rc=1
  assert_contains "$out" '. Profiles: proxy work' \
    'the refusal must still list the valid names, minus the invalid one' || rc=1
  assert_not_contains "$out" 'my[proj] proxy' \
    'the invalid name must not stand under Profiles:' || rc=1

  rm -rf "$test_home"
  return $rc
}

# GH-915: not every stem the scanner lists is a name a profile can have.
# `.conf` and `..conf` list as '' and '.', and `ccmorph rm` of either resolves
# <profiles>/'' or <profiles>/. to the profiles directory itself — the first
# attempt deleted every profile's private state. Two printed hints were not
# runnable either: zsh expands an unquoted `=ls` to /usr/bin/ls, and
# `ccmorph rm --help` opens help, leaving --help.conf in place. A stem with no
# private state of its own gets the one conf file removed by the shell, quoted;
# a name zsh expands is quoted; a flag-shaped name follows `--`.
test_the_skipped_conf_stems_stay_safe_gh_915() {
  local test_home rc=0 out st line cmd name
  test_home=$(mktemp -d)
  setup_home "$test_home"
  stub_security_in_home || { print -u2 -- 'the fixture security stub must be first on PATH'; rc=1 }
  write_apikey_conf work 'api_key=sk_prod_test' 'base_url=http://127.0.0.1:9/v1'
  mkdir -p "$HOME/.config/ccmorph/profiles/work"
  print -r -- '{"model":"kept"}' > "$HOME/.config/ccmorph/profiles/work/settings.json"
  install -m 600 "$REPO_ROOT/share/profile.conf.example" "$HOME/.config/ccmorph/.conf"
  install -m 600 "$REPO_ROOT/share/profile.conf.example" "$HOME/.config/ccmorph/..conf"
  # profiles/.rc-bridge is shared Remote Control state, not a profile home.
  mkdir -p "$HOME/.config/ccmorph/profiles/.rc-bridge"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/.rc-bridge/hosted.json"
  install -m 600 "$REPO_ROOT/share/profile.conf.example" "$HOME/.config/ccmorph/.rc-bridge.conf"
  source "$CCMORPH_SOURCE"

  # A missing or empty operand is a usage fault, never a removal: with .conf
  # present the empty stem must not reach the profiles directory.
  out=$(ccmorph rm </dev/null 2>&1); st=$?
  (( st != 0 )) || { print -u2 -- 'rm with no operand must not succeed'; rc=1 }
  out=$(printf 'y\n' | ccmorph rm '' 2>&1); st=$?
  (( st != 0 )) || { print -u2 -- 'rm of an empty operand must not succeed'; rc=1 }
  [[ -f "$HOME/.config/ccmorph/profiles/work/settings.json" && -f "$HOME/.config/ccmorph/.conf" ]] || {
    print -u2 -- 'a missing or empty operand must never remove profile state or the conf'
    rc=1
  }

  # A dot stem names no profile's private state: rm and mv refuse it, and the
  # shared state it would spell stays.
  out=$(printf 'y\n' | ccmorph rm .rc-bridge 2>&1); st=$?
  (( st != 0 )) || { print -u2 -- "rm .rc-bridge must be refused: $out"; rc=1 }
  out=$(ccmorph mv .rc-bridge fixed 2>&1); st=$?
  (( st != 0 )) || { print -u2 -- "mv .rc-bridge must be refused: $out"; rc=1 }
  [[ -f "$HOME/.config/ccmorph/profiles/.rc-bridge/hosted.json" && -f "$HOME/.config/ccmorph/.rc-bridge.conf" ]] || {
    print -u2 -- 'rm or mv of .rc-bridge must leave the shared state and the conf'
    rc=1
  }

  # Only a leading -- is the separator: a trailing one is an extra word.
  out=$(printf 'y\n' | ccmorph rm work -- 2>&1); st=$?
  (( st == 2 )) || { print -u2 -- "rm work -- must be refused with exit 2 (exit $st: $out)"; rc=1 }
  out=$(ccmorph mv work other -- 2>&1); st=$?
  (( st == 2 )) || { print -u2 -- "mv work other -- must be refused with exit 2 (exit $st: $out)"; rc=1 }
  [[ -f "$HOME/.config/ccmorph/work.conf" && ! -e "$HOME/.config/ccmorph/other.conf" ]] || {
    print -u2 -- 'a refused trailing -- must leave work.conf where it was'
    rc=1
  }

  # The skip line for a stem with no private state of its own names the one
  # file — never `ccmorph rm ''` or `ccmorph rm .` — and that command runs.
  out=$(ccmorph list 2>&1)
  for name in '' '.' '.rc-bridge'; do
    line=$(print -r -- "$out" | grep -F "skipping invalid profile '$name'") || {
      print -u2 -- "list must skip the conf whose stem is '$name' (got: $out)"
      rc=1
      continue
    }
    [[ $line != *"ccmorph rm ''"* && $line != *'ccmorph rm .'* ]] || {
      print -u2 -- "the skip line for '$name' must not name a ccmorph rm of that stem: $line"
      rc=1
    }
    cmd=${line#*or delete that file: }
    [[ $cmd == 'rm -- '* ]] || {
      print -u2 -- "the skip line for '$name' must name the file's removal (got: $line)"
      rc=1
      continue
    }
    eval "$cmd"
    (( $? == 0 )) || { print -u2 -- "the removal list printed must work: $cmd"; rc=1 }
  done
  [[ ! -e "$HOME/.config/ccmorph/.conf" && ! -e "$HOME/.config/ccmorph/..conf" && ! -e "$HOME/.config/ccmorph/.rc-bridge.conf" ]] || {
    print -u2 -- 'the printed removals must take the skipped confs'
    rc=1
  }
  [[ -f "$HOME/.config/ccmorph/profiles/work/settings.json" ]] || {
    print -u2 -- 'removing a dot conf must not touch any profile state'
    rc=1
  }
  [[ -f "$HOME/.config/ccmorph/profiles/.rc-bridge/hosted.json" ]] || {
    print -u2 -- 'removing .rc-bridge.conf must leave the shared Remote Control state'
    rc=1
  }

  # A name zsh expands is quoted; a flag-shaped name follows `--`. Both hints
  # run as printed, and ordinary help still answers on its own.
  install -m 600 "$REPO_ROOT/share/profile.conf.example" "$HOME/.config/ccmorph/=ls.conf"
  install -m 600 "$REPO_ROOT/share/profile.conf.example" "$HOME/.config/ccmorph/--help.conf"
  install -m 600 "$REPO_ROOT/share/profile.conf.example" "$HOME/.config/ccmorph/team,west[.conf"
  out=$(ccmorph list 2>&1)
  assert_contains "$out" "ccmorph rm '=ls'" \
    'a name zsh would expand must be quoted in the hint' || rc=1
  assert_contains "$out" 'ccmorph rm -- --help' \
    'a flag-shaped name must follow -- in the hint' || rc=1
  for name in '=ls' '--help' 'team,west['; do
    line=$(print -r -- "$out" | grep -F "skipping invalid profile '$name'") || {
      print -u2 -- "list must skip '$name' (got: $out)"
      rc=1
      continue
    }
    cmd=${line#*or delete it: }
    print -r -- y | eval "$cmd"; st=$?
    (( st == 0 )) || {
      print -u2 -- "the delete command list printed must exit 0 for '$name': $cmd (exit $st)"
      rc=1
    }
    [[ ! -e "$HOME/.config/ccmorph/$name.conf" ]] || {
      print -u2 -- "the conf for '$name' must be gone after its printed command"
      rc=1
    }
  done
  out=$(ccmorph rm --help 2>&1); st=$?
  (( st == 0 )) || { print -u2 -- 'ccmorph rm --help must still answer help'; rc=1 }
  assert_contains "$out" 'Usage:' 'ordinary help must still answer' || rc=1

  rm -rf "$test_home"
  return $rc
}

test_quota_task_spend() {
  local test_home=$(mktemp -d) rc=0
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  export XDG_STATE_HOME="$test_home/state"
  local store="$XDG_STATE_HOME/ccmorph/usage"
  [[ $(ccmorph quota spend --task build) == 0 ]] || rc=1
  mkdir -p "$store/2025-01-01"
  print -r -- '{"complete":true,"timestamp":"2025-01-01T00:00:00Z","task":"build","response_id":"a","usage":{"cost":0.1,"estimated_cost":9}}' > "$store/one.json"
  cp "$store/one.json" "$store/2025-01-01/one.json"
  print -r -- '{"complete":true,"timestamp":"2025-01-01T00:00:01Z","task":"build","usage":{"estimated_cost":0.2}}' > "$store/two.json"
  print -r -- '{"complete":true,"timestamp":"2025-01-01T00:00:02Z","task":"other","usage":{"cost":9}}' > "$store/other.json"
  print -r -- '{' > "$store/broken.json"
  ccmorph quota spend --task build --json | python3 -c 'import json,sys; assert json.load(sys.stdin)=={"task":"build","spend_usd":0.3}' || rc=1
  rm -rf "$test_home"
  return $rc
}

# GH-915: quota silently dropped a conf the reader refuses — the person's own
# profile vanished from a machine-readable report with exit 0 while inspect,
# use and rm's error lists advertised it. quota now says the same skip line a
# listing says, on stderr, so --json stdout stays valid JSON and the exit
# stays 0.
test_quota_warns_about_a_conf_it_cannot_read_gh_915() {
  local test_home rc=0 st
  test_home=$(mktemp -d)
  setup_home "$test_home"
  stub_security_in_home || { print -u2 -- 'the fixture security stub must be first on PATH'; rc=1 }
  write_apikey_conf work 'api_key=sk_prod_test' 'base_url=http://127.0.0.1:9/v1'
  install -m 600 "$REPO_ROOT/share/profile.conf.example" "$HOME/.config/ccmorph/my[proj].conf"
  source "$CCMORPH_SOURCE"

  ccmorph quota --json >"$test_home/out.json" 2>"$test_home/err"; st=$?
  (( st == 0 )) || {
    print -u2 -- "quota --json must still exit 0 (exit $st)"
    rc=1
  }
  assert_contains "$(<"$test_home/err")" "skipping invalid profile 'my[proj]'" \
    'quota --json must warn on stderr about the conf it cannot read' || rc=1
  assert_not_contains "$(<"$test_home/out.json")" 'my[proj]' \
    'the skipped conf must not enter the machine-readable report' || rc=1
  assert_contains "$(<"$test_home/out.json")" '"work"' \
    'the report must still carry the valid profile' || rc=1
  python3 -c 'import json,sys; json.load(open(sys.argv[1]))' "$test_home/out.json" || {
    print -u2 -- 'quota --json stdout must stay valid JSON'
    rc=1
  }

  ccmorph quota >"$test_home/human" 2>"$test_home/err2"; st=$?
  (( st == 0 )) || {
    print -u2 -- "quota must still exit 0 (exit $st)"
    rc=1
  }
  assert_contains "$(<"$test_home/err2")" "skipping invalid profile 'my[proj]'" \
    'human quota must give the same skip notice' || rc=1
  assert_not_contains "$(<"$test_home/human")" 'skipping invalid' \
    'the notice must not enter quota table output' || rc=1
  assert_contains "$(<"$test_home/human")" 'work' \
    'the human table must still carry the valid profile' || rc=1

  # A named profile whose conf cannot load is named too, not answered empty.
  write_apikey_conf broken 'api_key=k' 'bogus_key=1'
  ccmorph quota broken >/dev/null 2>"$test_home/err3"; st=$?
  (( st == 0 )) || {
    print -u2 -- "quota of an unloadable profile must still exit 0 (exit $st)"
    rc=1
  }
  assert_contains "$(<"$test_home/err3")" "skipping invalid profile 'broken'" \
    'a named quota must say why the profile answers nothing' || rc=1

  # A skipped conf named exactly as it is on disk takes the same path: the
  # notice on stderr, a valid empty report, exit 0. A word naming no conf is
  # still refused.
  ccmorph quota 'my[proj]' --json >"$test_home/named.json" 2>"$test_home/named.err"; st=$?
  (( st == 0 )) || {
    print -u2 -- "quota --json of a named skipped conf must exit 0 (exit $st: $(<"$test_home/named.err"))"
    rc=1
  }
  assert_contains "$(<"$test_home/named.err")" "skipping invalid profile 'my[proj]'" \
    'quota --json of a named skipped conf must warn on stderr' || rc=1
  python3 -c 'import json,sys; json.load(open(sys.argv[1]))' "$test_home/named.json" || {
    print -u2 -- 'quota --json of a named skipped conf must print valid JSON'
    rc=1
  }
  assert_not_contains "$(<"$test_home/named.json")" 'my[proj]' \
    'the skipped conf must not enter the named report' || rc=1
  ccmorph quota 'my[proj]' >/dev/null 2>"$test_home/named2.err"; st=$?
  (( st == 0 )) || { print -u2 -- "quota of a named skipped conf must exit 0 (exit $st)"; rc=1 }
  assert_contains "$(<"$test_home/named2.err")" "skipping invalid profile 'my[proj]'" \
    'human quota of a named skipped conf must warn on stderr' || rc=1
  ccmorph quota 'nope[' --json >"$test_home/nope.json" 2>"$test_home/nope.err"; st=$?
  (( st == 1 )) || { print -u2 -- "quota of a word naming no conf must be refused (exit $st)"; rc=1 }
  assert_contains "$(<"$test_home/nope.err")" "invalid profile name 'nope['" \
    'the refusal must name the word' || rc=1

  rm -rf "$test_home"
  return $rc
}

# GH-915/REVIEW: a fixture with a plain credential must never reach the
# operator's security(1). The three witnesses run again in their own suite with
# an ambient recording stub first on PATH: anything the fixture does not answer
# itself lands in that recorder. On macOS the keychain migration is live, so the
# recorder is exactly what a leaked call would hit; elsewhere the migration is
# off and the recorder cannot be reached, so the check is a guard either way.
# The name must not match the _gh_915 filter, or the child would run this test
# and recurse.
test_the_witnesses_never_reach_the_ambient_security() {
  local test_home rc=0 out
  test_home=$(mktemp -d)
  setup_home "$test_home"
  mkdir -p "$test_home/ambient"
  printf '%s\n' '#!/bin/sh' 'printf "%s\n" "$1" >> "$KEYCHAIN_CALLS"' 'exit 1' > "$test_home/ambient/security"
  chmod 700 "$test_home/ambient/security"
  : > "$test_home/calls"
  out=$(PATH="$test_home/ambient:$PATH" KEYCHAIN_CALLS="$test_home/calls" \
    CCMORPH_TEST_JOBS=1 CCMORPH_TEST_SHARD=0/1 CCMORPH_TEST_FILTER=_gh_915 \
    zsh "$SCRIPT_DIR/ccmorph_test.zsh" 2>&1)
  assert_contains "$out" 'All 3 tests passed' \
    'the GH-915 witnesses must pass under an ambient security' || rc=1
  [[ ! -s "$test_home/calls" ]] || {
    print -u2 -- "a witness reached the ambient security: $(sort -u "$test_home/calls" | tr '\n' ' ')"
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

# Effort has a closed enum to validate against; a model id has none, so the only
# guard was "no CR/LF" -- and a flag-shaped value sailed straight through. A user
# typing `ccmorph set gw model --menu` (the flag form the design REJECTED in favour
# of `?`) had the literal string `--menu` written as their default model, and the
# next launch tried to run it. A model id never begins with `-` or `@`: both are
# how a value would be misread as a flag or a sentinel downstream, so they are
# refused with the command that was actually meant.
test_set_model_refuses_a_flag_shaped_value() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  write_apikey_conf gw 'api_key=sk_prod_test' 'base_url=https://gateway.invalid'
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{"model":"kept-model"}' > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0 bad err
  # `-i` is deliberately NOT in this list: it is the picker flag, covered by
  # test_set_model_interactively_saves_the_chosen_id. These are the values that must
  # be refused: flag-shaped, and a multi-token string that can never resolve to a
  # model. The retired sentinels are here now -- they must read as garbage, not
  # quietly open a picker, which is what `-i` is for.
  for bad in --menu --pick -m @bogus @menu '?' "kimi k3"; do
    err=$(ccmorph set gw model "$bad" 2>&1) && {
      print -u2 -- "a flag-shaped model id '$bad' must be refused"
      rc=1
      continue
    }
    assert_contains "$err" 'model' \
      "the refusal must name what was being set (got: $err)" || rc=1
    # The existing value must survive every refusal.
    local still
    still=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1])).get("model"))' \
      "$HOME/.config/ccmorph/profiles/gw/settings.json")
    [[ "$still" == kept-model ]] || {
      print -u2 -- "a refused model id must not overwrite the default (now: $still)"
      rc=1
    }
  done
  rm -rf "$test_home"
  return $rc
}

# GH-267: a gateway that answers its listing knows what it serves, so `set model`
# must not save an unserved id silently -- the next session would fail at its
# first message. The refusal names the id, the closest listed ids and every
# served one, and the id is saved only when the person confirms it.
test_set_model_refuses_an_unserved_id_and_saves_only_on_confirm_issue_267() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  fake_gateway
  write_apikey_conf gw 'api_key=sk_prod_test' 'base_url=https://gateway.invalid'
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{"model":"kept-model"}' > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0 err still
  # zeta-chaat is one letter off zeta-chat: the closest-match list must name it.
  err=$(printf 'n\n' | ccmorph set gw model zeta-chaat 2>&1) && {
    print -u2 -- 'an unserved model id must be refused, not saved'
    rc=1
  }
  assert_contains "$err" "'zeta-chaat' is not served by gw" \
    'the refusal must name the id and the profile (got: $err)' || rc=1
  assert_contains "$err" 'closest: zeta-chat' \
    'the refusal must name the closest listed ids (got: $err)' || rc=1
  assert_contains "$err" 'served: alpha-chat, zeta-chat' \
    'the refusal must name every served id, chat-capable only (got: $err)' || rc=1
  assert_not_contains "$err" 'embed-only' \
    'a model the endpoint denies for chat is not offered as served' || rc=1
  still=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1])).get("model"))' \
    "$HOME/.config/ccmorph/profiles/gw/settings.json")
  [[ "$still" == kept-model ]] || {
    print -u2 -- "a refused model id must not overwrite the default (now: $still)"
    rc=1
  }
  assert_not_contains "$(<"$HOME/.config/ccmorph/gw.conf")" 'zeta-chaat' \
    'a refused model id must not be written to the conf' || rc=1

  # The person's yes is the one way an unserved id is saved.
  err=$(printf 'y\n' | ccmorph set gw model zeta-chaat 2>&1) || {
    print -u2 -- "a confirmed unserved id must be saved (got: $err)"
    rc=1
  }
  still=$(ccmorph get gw model 2>/dev/null)
  [[ "$still" == zeta-chaat ]] || {
    print -u2 -- "the confirmed id must be saved (got: $still)"
    rc=1
  }

  # Saying the saved id again changes nothing, so it is not asked about: this is
  # what the picker's "Keep <saved model>" row hands back (#279).
  err=$(ccmorph set gw model zeta-chaat </dev/null 2>&1) || {
    print -u2 -- "re-setting the saved id must not be refused (got: $err)"
    rc=1
  }
  assert_not_contains "$err" 'is not served by' \
    'the saved id is not judged again when it is kept' || rc=1
  rm -rf "$test_home"
  return $rc
}

# GH-728: `set gw effort bananas` was refused while `set gw model bogus-id-xyz-42`
# saved blindly, and the typo surfaced only at launch. When the endpoint answers
# its listing, #267 adjudicates; when it cannot, the save still stands (custom
# ids stay allowed) but must say so, the way the add says an unchecked key was
# not checked — and the note must tell the three states apart: nothing answered,
# answered in a shape that is no listing (an empty 204, a {} body), or answered
# with a refused status. stdout keeps carrying the value alone, for scripts.
test_set_model_says_saved_unchecked_when_the_endpoint_cannot_answer_issue_728() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  write_apikey_conf gw 'api_key=sk_prod_test' 'base_url=https://api.example.invalid'
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{"model":"kept-model"}' > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0 out err still
  # Nothing answers: the id saves, exit 0, stdout the value alone -- and the
  # save names what nobody could do.
  write_curl_mock 'exit 7'
  out=$(ccmorph set gw model bogus-id-xyz-42 </dev/null 2>/dev/null) || {
    print -u2 -- 'an unchecked save must still succeed'
    rc=1
  }
  [[ "$out" == bogus-id-xyz-42 ]] || {
    print -u2 -- "stdout must carry the saved value alone (got: $out)"
    rc=1
  }
  err=$(ccmorph set gw model another-typo </dev/null 2>&1 >/dev/null)
  assert_contains "$err" 'saved unchecked' \
    'a save no endpoint could check must be named as unchecked (got: '"$err"')' || rc=1
  assert_contains "$err" 'https://api.example.invalid did not answer, so the model was not checked' \
    'the note must blame the silent endpoint, like the add blames it for a key (got: '"$err"')' || rc=1
  still=$(ccmorph get gw model 2>/dev/null)
  [[ "$still" == another-typo ]] || {
    print -u2 -- "an unchecked save must still save (got: $still)"
    rc=1
  }
  # An endpoint that answered without a listing is not a silent one: the note
  # says what answered.
  write_curl_mock 'print -u2 -- "curl: (22) The requested URL returned error: 404"; exit 22'
  err=$(ccmorph set gw model third-try </dev/null 2>&1 >/dev/null)
  assert_contains "$err" 'answered HTTP 404, so the model was not checked' \
    'an answered refusal must be reported as answered, not as silence (got: '"$err"')' || rc=1
  # Keeping the saved id changes nothing, so nothing new goes unchecked: no
  # note on a save that is not a save (#279).
  err=$(ccmorph set gw model third-try </dev/null 2>&1 >/dev/null)
  assert_not_contains "$err" 'saved unchecked' \
    'keeping the saved model must not claim an unchecked save (got: '"$err"')' || rc=1
  # A 200 whose body is no listing judged nothing either: it answered, it did
  # not check. The save stands and says what could not be read.
  write_curl_mock '[ "${1-}" = -K ] && cat >/dev/null; print -r -- "{}"'
  err=$(ccmorph set gw model curly-brace </dev/null 2>&1 >/dev/null) || {
    print -u2 -- 'an unusable listing answer must not block the save'
    rc=1
  }
  assert_contains "$err" 'answered without a usable model listing, so the model was not checked' \
    'a body that is no listing must be named as uncheckable (got: '"$err"')' || rc=1
  assert_not_contains "$err" 'did not answer' \
    'an endpoint that answered must never be called silent (got: '"$err"')' || rc=1
  # An empty 204 exits curl -f 0 with no body and no word of its own: that
  # exit is the answer. This is the merge gate's fixture: the listing request
  # answers empty and any request after it finds nothing, so a note built from
  # a second request would blame silence on an endpoint that answered.
  rm -f "$HOME/curl.calls"
  write_curl_mock '[ "${1-}" = -K ] && cat >/dev/null
print -r -- call >> "$HOME/curl.calls"
[[ $(wc -l < "$HOME/curl.calls") -gt 1 ]] && exit 7
exit 0'
  err=$(ccmorph set gw model empty-answer </dev/null 2>&1 >/dev/null) || {
    print -u2 -- 'an empty 204 answer must not block the save'
    rc=1
  }
  assert_contains "$err" 'answered without a usable model listing, so the model was not checked' \
    'a 204 must be reported as an empty answer, not silence (got: '"$err"')' || rc=1
  assert_not_contains "$err" 'did not answer' \
    'a 204 is an answer: the note must not blame silence (got: '"$err"')' || rc=1
  local calls=$(wc -l < "$HOME/curl.calls")
  (( calls == 1 )) || {
    print -u2 -- "set must judge the save on its one listing request, never a second (curl ran $calls times)"
    rc=1
  }
  # A body cut short after the status line is still an answer: curl exits 18
  # when the transfer breaks, after writing out the status it met. Calling
  # that silence would blame the network for an endpoint that spoke, so the
  # note names the answer whose listing did not arrive.
  write_curl_mock '[ "${1-}" = -K ] && cat >/dev/null
print -r -- "{\"data\":["
print -r -- "__CCMORPH_STATUS__200"
print -u2 -- "curl: (18) transfer closed with 42 bytes remaining to read"
exit 18'
  err=$(ccmorph set gw model cut-short </dev/null 2>&1 >/dev/null) || {
    print -u2 -- 'a truncated answer must not block the save'
    rc=1
  }
  assert_contains "$err" 'answered without a usable model listing, so the model was not checked' \
    'a truncated 200 is an answer: the note must say so (got: '"$err"')' || rc=1
  assert_not_contains "$err" 'did not answer' \
    'a truncated transfer answered: the note must not blame silence (got: '"$err"')' || rc=1
  # And real silence is still called silence.
  write_curl_mock 'exit 7'
  err=$(ccmorph set gw model quiet-again </dev/null 2>&1 >/dev/null)
  assert_contains "$err" 'did not answer, so the model was not checked' \
    'silence must still be called silence (got: '"$err"')' || rc=1
  rm -rf "$test_home"
  return $rc
}

# GH-267: an unserved --model id must stop the launch before Claude Code opens.
# Claude Code's own answer to a model it cannot reach is the wrong explanation
# ("restricted by your organization's settings") plus a silent swap to another
# model, so the session must never get far enough to print it: ccmorph refuses
# with the same message `set` prints and the ids that are served.
test_run_model_flag_refuses_an_unserved_id_before_claude_opens_issue_267() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  write_apikey_conf gw 'api_key=sk_prod_test' 'base_url=https://gateway.invalid'
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  source "$CCMORPH_SOURCE"

  local rc=0 out
  : > "$CCMORPH_TEST_LOG"
  out=$(_ccm_launch -a gw --model zeta-chaat 2>&1) && {
    print -u2 -- 'an unserved --model id must stop the launch'
    rc=1
  }
  assert_contains "$out" "'zeta-chaat' is not served by gw" \
    'the refusal must name the id and the profile (got: $out)' || rc=1
  assert_contains "$out" 'served: alpha-chat, zeta-chat' \
    'the refusal must name the served ids (got: $out)' || rc=1
  [[ ! -s "$CCMORPH_TEST_LOG" ]] || {
    print -u2 -- 'claude must not open for an unserved model id, or it answers with its own wrong explanation'
    rc=1
  }
  # Resuming a session does not excuse a --model the person typed: only a model
  # carried over from the session is mapped to the default.
  : > "$CCMORPH_TEST_LOG"
  out=$(ccmorph run gw --resume existing-session --model zeta-chaat 2>&1) && {
    print -u2 -- 'an unserved --model id must stop a --resume launch too'
    rc=1
  }
  assert_contains "$out" "'zeta-chaat' is not served by gw" \
    'the resume refusal must name the id and the profile (got: $out)' || rc=1
  [[ "$(<"$CCMORPH_TEST_LOG")" != *existing-session* ]] || {
    print -u2 -- 'claude must not open on --resume with an unserved --model id'
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

# `-i` for effort needs no endpoint call: the four levels are Claude Code's own
# fixed enum, so the picker lists them directly.
test_set_adapter_is_rejected_as_automatic() {
  # Adapter selection is automatic and is not a user setting. The old write path
  # must reject it rather than creating a second compatibility control plane.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  write_apikey_conf gw 'api_key=k' 'base_url=https://gateway.invalid'
  source "$CCMORPH_SOURCE"

  local rc=0 out conf="$HOME/.config/ccmorph/gw.conf"
  out=$(ccmorph set gw adapter true 2>&1) && {
    print -u2 -- 'set adapter must be rejected'
    rc=1
  }
  assert_contains "$out" 'model|effort' 'retired adapter setting must name the supported settings' || rc=1
  rm -rf "$test_home"
  return $rc

}

# A nonexistent profile is still an error, `-i` or not: the flag offers a choice
# among things that exist, and must never be read as permission to invent one.
#
# The name it checks matters. This previously used `proxy`, which `setup_home`
# creates -- so the old "rejects -i" assertion passed for the wrong reason (the flag
# was refused as a literal value, never reaching the profile check) and would have
# gone on passing whatever the profile logic did. `nosuch` is genuinely absent.
test_effort_interactive_still_requires_a_real_profile() {
  local test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_fzf
  source "$CCMORPH_SOURCE"
  local rc=0 err
  err=$(ccmorph set nosuch effort -i 2>&1) && {
    print -u2 -- "-i must not conjure a profile (got: $err)"
    rc=1
  }
  assert_contains "$err" 'nosuch' 'the refusal must name the profile asked for' || rc=1
  [[ ! -f "$HOME/.config/ccmorph/profiles/nosuch/settings.json" ]] || {
    print -u2 -- 'nothing may be written for a profile that does not exist'
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

# `pick` was the name before 1.10. It stays as an undocumented alias, because a
# rename that breaks someone's script to tidy a vocabulary is not a tidy-up.
test_the_former_pick_name_still_works() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway_picker
  source "$CCMORPH_SOURCE"

  local rc=0 picked
  picked=$(ccmorph _menu gw) || {
    print -u2 -- 'the former `pick` name must keep working as an alias'
    rm -rf "$test_home"
    return 1
  }
  [[ "$picked" == alpha-chat ]] || {
    print -u2 -- "the alias must behave identically; got: ${(qqq)picked}"
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

# The migration is only complete if the OLD token is gone from the code and the
# docs teach exactly one word. A half-rename leaves two spellings and a user
# guessing which one this version wants.
# `ccmorph -i` chains — profile chooser, then that profile's models. `ccmorph _menu`
# with no profile errored instead of doing the same, which is the same concept
# behaving two ways depending on where it is typed.
test_menu_with_no_account_chains_from_the_account_chooser() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway_picker
  source "$CCMORPH_SOURCE"

  local rc=0 picked
  picked=$(ccmorph _menu) || {
    print -u2 -- 'the model picker with no profile must offer the profile chooser first'
    rm -rf "$test_home"
    return 1
  }
  # The stub picks the first row of each chooser: the only profile, then its
  # first model. So a chained run emits a MODEL id, not an profile name.
  [[ "$picked" == alpha-chat ]] || {
    print -u2 -- "chaining must end at a model id; got: ${(qqq)picked}"
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

# A provider catalogue is the person's own saved list, and one of its values may
# literally be spelled @keep. Only a picker that offers @keep as its own sentinel
# row may read it that way; `ccmorph _menu` must hand the catalogue value back
# unchanged instead of swallowing it as Keep-before-anything-was-saved.
test_menu_keeps_a_catalogue_value_spelled_at_keep() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_fzf
  mkdir -p "$HOME/.config/ccmorph/profiles/prov"
  print -r -- '{"additionalModelOptionsCache":[{"value":"@keep","label":"Keep"}]}' \
    > "$HOME/.config/ccmorph/profiles/prov/.claude.json"
  printf '%s\n' 'type=provider' 'provider=codex' > "$HOME/.config/ccmorph/prov.conf"
  source "$CCMORPH_SOURCE"

  local rc=0 picked
  picked=$(ccmorph _menu prov) || {
    print -u2 -- 'the model menu must succeed on a provider catalogue'
    rm -rf "$test_home"
    return 1
  }
  [[ "$picked" == '@keep' ]] || {
    print -u2 -- "the menu must answer the catalogue value unchanged; got: ${(qqq)picked}"
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

# Every other tool spells it -V. Accepting only -v/--version means a habit from
# any other CLI meets an "unknown command" error for no reason.
test_version_accepts_the_conventional_flags() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"

  local rc=0 flag out
  for flag in -v -V --version version; do
    out=$(ccmorph "$flag" 2>&1) || {
      print -u2 -- "ccmorph $flag must succeed"
      rc=1
      continue
    }
    assert_contains "$out" 'ccmorph ' "ccmorph $flag must print the version" || rc=1
  done
  rm -rf "$test_home"
  return $rc
}

# The help placeholder said <name> for both an ACCOUNT and, in the models
# section, appeared to promise a model name — the exact ambiguity a reader hit.
# An profile argument is spelled <profile> everywhere it means one.
test_help_names_an_account_argument_unambiguously() {
  local rc=0

  # No help line may spell an profile argument as the bare, overloaded <name>.
  local offenders
  offenders=$(grep -nE 'help\("ccmorph [a-z]+ <name>' "$REPO_ROOT"/cli/*.go || true)
  if [[ -n "$offenders" ]]; then
    print -u2 -- "help must spell an profile argument <profile>, not <name>:"
    print -u2 -- "$offenders"
    rc=1
  fi
  # …and it must actually teach the word, so the rename is not just a deletion.
  if ! grep -qE 'help\("ccmorph [a-z]+ <profile>' "$REPO_ROOT"/cli/*.go; then
    print -u2 -- 'help must use <profile> for profile arguments'
    rc=1
  fi
  return $rc
}

# One spelling per concept, in everything a user reads. The taught vocabulary is the
# verbs in `--help` plus `-i` as the single interactive flag; a retired verb surviving
# in help or docs is how two vocabularies start coexisting, which is what forced the
# retirement of both `@menu` and `?`.
# Backward compatibility was waived deliberately, so a retired verb must be REJECTED,
# not merely absent from help. v1.16.0 left `model`/`effort` reachable as the
# fallthrough target `set` jumps into, so `ccmorph model gateway` still answered --
# two vocabularies coexisting, which is the thing the rewrite existed to end. An
# undocumented command that works is worse than one that errors: it teaches a spelling
# the next release will remove.
# The subcommand lookup reads `claude --help`, so a test about subcommands must give
# the stub something to read. Wraps the EXISTING stub rather than replacing it: the
# argv/env logging every launch assertion depends on has to survive.
fake_claude_help() {
  local real="$HOME/bin/claude"
  local logged="$HOME/bin/claude-logging"
  mv "$real" "$logged"
  # One `echo` per line, no escapes. A printf carrying "\\n" into the GENERATED script
  # emits a literal backslash-n rather than a newline, so the Commands: block arrived
  # as a single unparsable line and every verb went unrecognised -- a fixture that
  # looked right and tested nothing.
  {
    print -r -- '#!/bin/sh'
    # A help probe is argv EXACTLY ["--help"] -- that is how the launcher probe
    # calls it. --help with any other word tacked on is a launch, not a probe,
    # so it falls through to the logging stub and the exact argv is recorded.
    # Answering usage for a mutated argv is how the probe would swallow words
    # the matrix exists to pin.
    print -r -- 'if [ "$1" = "--help" ] && [ "$#" = 1 ]; then'
    print -r -- '  echo "Usage: claude [options] [command]"'
    print -r -- '  echo ""'
    # The Options section is what the arity reader parses: one value-taking
    # option, one optional-value pair with a short alias, one flag. Those are
    # the three arities the launch scans distinguish.
    print -r -- '  echo "Options:"'
    print -r -- '  echo "  --system-prompt <prompt>   stub"'
    print -r -- '  echo "  --model <model>            stub"'
    print -r -- '  echo "  --effort <level>           stub"'
    print -r -- '  echo "  -r, --resume [value]       stub"'
    print -r -- '  echo "  --verbose                  stub"'
    print -r -- '  echo ""'
    print -r -- '  echo "Commands:"'
    local _v
    for _v in agents attach auth auto-mode doctor gateway import install logs \
              mcp plugin project respawn rm setup-token stop ultrareview update; do
      print -r -- "  echo \"  $_v   stub\""
    done
    print -r -- '  exit 0'
    print -r -- 'fi'
    # Claude Code answers a version request with its version and exits; without
    # this the pass-through answer is silent and the test proves only the status.
    # The logging stub still sees the argv, so a test can pin what reached claude.
    print -r -- 'if [ "$1" = "--version" ] || [ "$1" = "-v" ]; then'
    print -r -- "  \"$logged\" \"\$@\""
    print -r -- '  echo "2.1.329 (Claude Code)"'
    print -r -- '  exit 0'
    print -r -- 'fi'
    print -r -- "exec \"$logged\" \"\$@\""
  } > "$real"
  chmod +x "$real"
}

test_claude_subcommands_are_asked_for_never_hardcoded() {
  # ccmorph must not carry a copy of another tool's command surface. A baked-in verb
  # list is wrong the moment Claude Code ships a new subcommand, and ccmorph would
  # then read it as an profile name -- so the answer is taken from the installed
  # binary's own `--help`.
  #
  # Proven by giving the stub a verb that does NOT exist in any real Claude Code, and
  # withholding one that does: a hardcoded list cannot pass both halves. The same
  # proof covers option arity: a value option that does not exist in any real
  # release must be discovered as one, from the same Options section.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    '#!/bin/sh' \
    'cat <<EOF' \
    'Usage: claude [options] [command]' \
    '' \
    'Options:' \
    '  --invented-value <thing>      an option no real release has' \
    '  --invented-flag               likewise, taking no value' \
    '  -z, --invented-optional [x]   likewise, with an optional value' \
    '' \
    'Commands:' \
    '  invented-verb   a subcommand no real release has' \
    '  mcp             configure MCP servers' \
    '  stop|kill <id>  an aliased subcommand' \
    'EOF' \
    > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  source "$CCMORPH_SOURCE"

  local rc=0
  _ccm_is_claude_subcommand kill || {
    print -u2 -- 'FAIL: an alias the installed binary lists must be recognised'
    rc=1
  }

  _ccm_is_claude_subcommand invented-verb || {
    print -u2 -- 'FAIL: a verb the installed binary lists must be recognised'
    rc=1
  }
  # `doctor` is real in Claude Code but absent from THIS stub's help, so a hardcoded
  # list would still claim it.
  _CCMORPH_CLAUDE_VERBS=""
  if _ccm_is_claude_subcommand doctor; then
    print -u2 -- 'FAIL: a verb the installed binary does not list must not be assumed'
    rc=1
  fi

  # Option arity (#334) is TestOptionStep in util/launchflags_test.go.

  # ccmorph's own verbs win over anything the binary also names, so a future Claude
  # Code `list` or `use` cannot steal a ccmorph command.
  printf '%s\n' \
    '#!/bin/sh' \
    'cat <<EOF' \
    'Commands:' \
    '  list            claude also has a list now' \
    '  rm              and an rm' \
    'EOF' \
    > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  _CCMORPH_CLAUDE_VERBS=""
  local verb
  for verb in list rm; do
    if _ccm_is_claude_subcommand "$verb"; then
      print -u2 -- "FAIL: ccmorph's own '$verb' must win over Claude Code's"
      rc=1
    fi
  done

  # No claude reachable at all: answer NO rather than aborting. An unknown word then
  # falls through to the profile reading, which is what a bare `ccmorph <word>` has
  # always meant. Run in a SUBSHELL with an empty PATH -- deleting the stub would not
  # prove it (the real binary is still on PATH) and would break every later test that
  # relies on setup_home's stub.
  # An empty PATH would leave no zsh to run the subshell at all, so keep the system
  # dirs and point HOME's bin at nothing: what must be absent is `claude`, not the
  # shell. Verified by checking the probe itself ran.
  local degraded probe_dir
  probe_dir=$(mktemp -d)
  degraded=$(PATH="$probe_dir:/usr/bin:/bin" zsh -fc "
    CCMORPH_SOURCE=${(q)CCMORPH_SOURCE}
    source \"\$CCMORPH_SOURCE\" >/dev/null 2>&1
    command -v claude >/dev/null 2>&1 && print 'claude-present' && exit
    _ccm_is_claude_subcommand mcp && print yes || print no
  " 2>/dev/null)
  rm -rf "$probe_dir"
  [[ "$degraded" == no ]] || {
    print -u2 -- "FAIL: with no claude reachable the lookup must answer no, got: $degraded"
    rc=1
  }

  # And the source must not carry a verb list to fall back on.
  if grep -qE '^\s*(agents\|attach|attach\|auth)' "${CCMORPH_LIBRARY[@]}"; then
    print -u2 -- "FAIL: a hardcoded Claude Code verb list is back in the source"
    rc=1
  fi

  # The verb cache is a global: leaving this test's stub answers in it would give the
  # next test a Claude Code surface that does not exist. The arity table and the
  # shared help capture with it.
  _CCMORPH_CLAUDE_VERBS=""
  _CCMORPH_CLAUDE_OPT_ARITY=()
  _CCMORPH_CLAUDE_OPT_ARITY_PROBED=0
  _CCMORPH_CLAUDE_HELP=""
  _CCMORPH_CLAUDE_HELP_PROBED=0
  rm -rf "$test_home"
  return $rc
}

test_arguments_reach_claude_exactly_as_given() {
  # ccmorph adds nothing to the command line. Launch state -- the profile's model,
  # its settings, its credentials -- reaches Claude Code through CLAUDE_CONFIG_DIR
  # and the environment, which every entry point reads: a session, any subcommand,
  # the sessions Remote Control spawns. So no subcommand, hidden or new, can meet a
  # flag ccmorph invented, and ccmorph never needs Claude Code's grammar.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  # A ROUTED profile with a default model: the case that used to inject --model.
  write_apikey_conf gw 'api_key=k' 'base_url=https://gateway.invalid' 'model=gw-model'
  fake_claude_help
  source "$CCMORPH_SOURCE"

  local rc=0 argv
  # The last case is the #334 value-looks-like-a-flag spelling: `--effort`
  # there is the system prompt's VALUE, so no effort flag was given and the
  # arguments must pass through untouched either way.
  for argv in 'mcp list' 'remote-control --name x' 'prompt' '-p hello --output-format json' \
              '--system-prompt --effort -p x'; do
    : > "$CCMORPH_TEST_LOG"
    ccmorph run gw ${=argv} || {
      print -u2 -- "FAIL: ccmorph run gw $argv must succeed"
      rc=1; continue
    }
    local actual="$(<"$CCMORPH_TEST_LOG")"
    local tab=$'\t'
    assert_contains "$actual" "ARG${tab}${argv// /$tab}"$'\nSUBAGENT' \
      "'$argv' must reach Claude Code unchanged" || rc=1
    assert_contains "$actual" 'MODEL_ENV=gw-model' \
      "'$argv' must still carry the profile's model" || rc=1
    assert_contains "$actual" 'BASE_URL=https://gateway.invalid' \
      "'$argv' must still carry the profile's endpoint" || rc=1
  done

  # The run-recognized shapes belong to Claude Code once they sit behind run's
  # own `--`: #751 shipped when the #650 lone-word rewrite read `version` after
  # the separator had been stripped. Every such shape must reach Claude Code
  # untouched, so a future rewrite on this verb that crosses the separator --
  # or forwards the separator itself -- fails this matrix.
  local out2 words2 tab=$'\t'
  for argv in '-- version' '-- --help' '-- -v'; do
    : > "$CCMORPH_TEST_LOG"
    out2=$(ccmorph run gw ${=argv} 2>&1) || {
      print -u2 -- "FAIL: ccmorph run gw $argv must succeed"
      rc=1; continue
    }
    words2=${argv#-- }
    if [[ "$words2" == '--help' ]]; then
      # The fake answers a BARE --help probe (argv exactly ["--help"]) with
      # Claude's own usage and exits WITHOUT opening a session. So the exact
      # argv is pinned two ways: the usage must print, and the launch log must
      # stay empty. If run forwarded --help with a tacked-on word, the fake
      # would treat it as a launch -- no usage, a logged ARG row -- and both
      # halves below fail. This is the check that catches a rewrite or an
      # extra word slipping past the separator.
      assert_contains "$out2" 'Usage: claude [options] [command]' \
        "'$argv' must reach Claude Code as its own bare --help" || rc=1
      [[ ! -s "$CCMORPH_TEST_LOG" ]] || {
        print -u2 -- "FAIL: '$argv' did not reach Claude Code as a bare --help (a session opened on: $(<"$CCMORPH_TEST_LOG"))"
        rc=1
      }
    else
      assert_contains "$(<"$CCMORPH_TEST_LOG")" "ARG${tab}${words2}"$'\nSUBAGENT' \
        "'$argv' must reach Claude Code as '$words2', untouched" || rc=1
    fi
    if grep -qxF -- "ARG${tab}--version" "$CCMORPH_TEST_LOG" ||
       grep -qxF -- "ARG${tab}--" "$CCMORPH_TEST_LOG"; then
      print -u2 -- "FAIL: a word behind run's -- was rewritten: $(<"$CCMORPH_TEST_LOG")"
      rc=1
    fi
  done

  rm -rf "$test_home"
  return $rc
}

test_a_word_behind_runs_own_separator_is_never_rewritten_issue_751() {
  # #751: the #650 lone-word `version` rewrite ran AFTER run stripped its own
  # `--`, so `ccmorph run gw -- version` rewrote the user's word and printed
  # Claude Code's version instead of opening a session on the prompt
  # `version` (INTENT promise 6). What sits behind run's separator belongs to
  # Claude Code; the rewrite reads the BARE lone word, and only there.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  write_apikey_conf gw 'api_key=k' 'base_url=https://gateway.invalid' 'model=gw-model'
  fake_claude_help
  source "$CCMORPH_SOURCE"

  local rc=0 out st actual tab=$'\t'
  : > "$CCMORPH_TEST_LOG"; st=0
  out=$(ccmorph run gw -- version 2>&1) || st=$?
  [[ "$st" == 0 ]] || {
    print -u2 -- "FAIL: 'ccmorph run gw -- version' opens a session and must succeed, status $st: $out"
    rc=1
  }
  actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" "ARG${tab}version"$'\nSUBAGENT' \
    "'-- version' must reach Claude Code as the prompt 'version'" || rc=1
  if grep -qxF -- "ARG${tab}--version" "$CCMORPH_TEST_LOG"; then
    print -u2 -- "FAIL: the word behind run's -- was rewritten into --version: $actual"
    rc=1
  fi
  assert_contains "$actual" 'MODEL_ENV=gw-model' \
    "the session behind -- must still carry the profile's model" || rc=1

  # The control: the BARE lone word keeps its #650 answer — Claude Code's own
  # --version, printed and exited, not a prompt.
  : > "$CCMORPH_TEST_LOG"; st=0
  out=$(ccmorph run gw version 2>&1) || st=$?
  [[ "$st" == 0 ]] || {
    print -u2 -- "FAIL: bare 'ccmorph run gw version' must answer with the version, status $st: $out"
    rc=1
  }
  assert_contains "$out" '2.1.329 (Claude Code)' \
    "a bare version request must print Claude Code's version" || rc=1
  grep -qxF -- "ARG${tab}--version" "$CCMORPH_TEST_LOG" || {
    print -u2 -- "FAIL: the bare version request did not reach claude as --version: $(<"$CCMORPH_TEST_LOG")"
    rc=1
  }

  rm -rf "$test_home"
  return $rc
}

test_run_with_a_profile_keeps_claudes_native_help() {
  # `ccmorph run <profile> --help` is Claude Code's own help, passed through
  # untouched (INTENT.md promise 6). A bare `run --help` now prints ccmorph's
  # own page (#263); that interception must not swallow the flag once a profile
  # is named. The fake answers --help with Claude's usage, so the proof is the
  # session's output: Claude's usage, never ccmorph's run page.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  write_apikey_conf gw 'api_key=k' 'base_url=https://gateway.invalid' 'model=gw-model'
  fake_claude_help
  source "$CCMORPH_SOURCE"

  local rc=0 output actual_rc=0
  output=$(ccmorph run gw --help 2>&1) || actual_rc=$?
  [[ "$actual_rc" == 0 ]] || {
    print -u2 -- "FAIL: ccmorph run gw --help must succeed, status $actual_rc"
    rc=1
  }
  assert_contains "$output" 'Usage: claude [options] [command]' \
    "run <profile> --help must print Claude Code's own help" || rc=1
  assert_not_contains "$output" 'Usage: ccmorph run' \
    'run gw --help must not print ccmorph page instead of forwarding' || rc=1

  rm -rf "$test_home"
  return $rc
}

test_a_launch_that_opens_no_session_answers_while_the_endpoint_is_down_issue_650() {
  # See #650: a Claude subcommand or a print-and-exit printout opens no session,
  # so it must not start the adapter or wait for the route's readiness. With the
  # endpoint down and an adapter that dies at once, every such launch still
  # answers, passes its argv to claude untouched, and prints no session refusal.
  # The lone word `version` is the version request the issue names: ccmorph
  # answers it as Claude Code's own --version, which prints and exits, so it
  # needs no session and no route either.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf gw650 'api_key=k' 'base_url=http://127.0.0.1:9'
  write_fake_adapter ': > "$HOME/adapter.ran"' 'exit 1'
  fake_claude_help
  printf '%s\n' '#!/bin/sh' 'exit 7' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  source "$CCMORPH_SOURCE"

  local rc=0 out st c w want
  for c in 'mcp list' 'doctor' '--help' '-- --help' '--version' '-v'; do
    : > "$CCMORPH_TEST_LOG"; rm -f "$HOME/adapter.ran"; st=0
    out=$(ccmorph run gw650 ${=c} 2>&1) || st=$?
    [[ "$st" == 0 ]] || {
      print -u2 -- "FAIL: 'ccmorph run gw650 $c' opens no session and must answer with the endpoint down, status $st: $out"
      rc=1
    }
    [[ ! -e "$HOME/adapter.ran" ]] || {
      print -u2 -- "FAIL: 'ccmorph run gw650 $c' started the adapter, yet it opens no session"
      rc=1
    }
    assert_not_contains "$out" 'adapter exited before readiness' \
      "'ccmorph run gw650 $c' must not wait on the route's readiness" || rc=1
    assert_not_contains "$out" 'session not started' \
      "'ccmorph run gw650 $c' opens no session, so none can fail to start" || rc=1
    if [[ "$c" == *--help ]]; then
      assert_contains "$out" 'Usage: claude [options] [command]' \
        "'ccmorph run gw650 $c' must print Claude Code's own usage" || rc=1
    else
      want=ARG
      for w in ${=c}; do want+=$'\t'"$w"; done
      grep -qxF -- "$want" "$CCMORPH_TEST_LOG" || {
        print -u2 -- "FAIL: claude did not receive '$c' untouched: $(<"$CCMORPH_TEST_LOG")"
        rc=1
      }
    fi
  done

  : > "$CCMORPH_TEST_LOG"; rm -f "$HOME/adapter.ran"; st=0
  out=$(ccmorph run gw650 version 2>&1) || st=$?
  [[ "$st" == 0 ]] || {
    print -u2 -- "FAIL: 'ccmorph run gw650 version' must answer with the endpoint down, status $st: $out"
    rc=1
  }
  [[ ! -e "$HOME/adapter.ran" ]] || {
    print -u2 -- 'FAIL: a bare version request opens no session, so it must start no adapter'
    rc=1
  }
  assert_not_contains "$out" 'adapter exited before readiness' \
    'a bare version request must not wait on the route' || rc=1
  assert_not_contains "$out" 'session not started' \
    'a bare version request opens no session, so none can fail to start' || rc=1
  assert_contains "$out" '2.1.329 (Claude Code)' \
    "a bare version request must print Claude Code's version" || rc=1
  grep -qxF -- $'ARG\t--version' "$CCMORPH_TEST_LOG" || {
    print -u2 -- "FAIL: the version request did not reach claude: $(<"$CCMORPH_TEST_LOG")"
    rc=1
  }

  # Only the public `ccmorph run` verb reads the lone word as the version
  # request. Agent dispatch, `_ccm_launch -a <profile> <args>`, hands Claude
  # Code its arguments exactly as given (INTENT promise 6): there `version` is
  # a one-word prompt, so it opens a session, takes the route path, and keeps
  # the true refusal on a dead route.
  : > "$CCMORPH_TEST_LOG"; rm -f "$HOME/adapter.ran"; st=0
  out=$(_ccm_launch -a gw650 version 2>&1) || st=$?
  (( st != 0 )) || {
    print -u2 -- "FAIL: '_ccm_launch -a gw650 version' is a prompt; its session cannot start on a dead route: $out"
    rc=1
  }
  [[ -e "$HOME/adapter.ran" ]] || {
    print -u2 -- "FAIL: '_ccm_launch -a gw650 version' opens a session, so it must take the route path"
    rc=1
  }
  assert_contains "$out" 'adapter exited before readiness; session not started.' \
    'a session launch on a dead route keeps its refusal' || rc=1
  if grep -q -- '--version' "$CCMORPH_TEST_LOG"; then
    print -u2 -- "FAIL: agent dispatch rewrote the prompt 'version' into --version: $(<"$CCMORPH_TEST_LOG")"
    rc=1
  fi
  rm -rf "$test_home"
  return $rc
}

test_a_missing_argument_prints_usage_under_nounset() {
  # ccmorph is sourced into whatever options the caller runs, and `local.sh` or a
  # strict wrapper script can `setopt nounset`. A bare `$2` in a usage guard then
  # aborts with "2: parameter not set" -- from the very branch whose job is to
  # explain the missing argument. `ccmorph rm` did exactly that.
  #
  # Run in a hermetic `zsh -fc` with nounset set BEFORE the source, because the whole
  # point is what happens when the option is already live.
  local rc=0 verb out
  for verb in rm mv default show login secret set probe list; do
    out=$(zsh -fc "
      setopt nounset
      CCMORPH_SOURCE=${(q)CCMORPH_SOURCE}
      source \"\$CCMORPH_SOURCE\" >/dev/null 2>&1
      ccmorph $verb 2>&1
    " 2>&1)
    if [[ "$out" == *"parameter not set"* ]]; then
      print -u2 -- "FAIL: 'ccmorph $verb' with no argument aborts under nounset: $out"
      rc=1
    fi
  done

  # And the usage text must name the verb the user typed. `ccmorph mv` reported
  # "usage: ccmorph rename", a verb retired in v1.16.0 -- so the one line whose job
  # is to correct the user pointed at a command that no longer exists.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  out=$(ccmorph mv 2>&1)
  assert_contains "$out" 'ccmorph mv' \
    'the usage line must name the verb that was typed, not a retired one' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_claude_subcommands_reach_claude_through_the_launch_pipeline() {
  # `ccmorph mcp list` was read as an ACCOUNT name and answered "unknown command or
  # profile 'mcp'", which made every Claude Code subcommand unreachable through
  # ccmorph. That is the wrong answer twice over: MCP servers, auth and plugins are
  # per-profile state, so they are exactly what a switcher has to be able to address,
  # and routing them through the launch pipeline is what points them at the right
  # profile's config directory instead of whatever ~/.claude happens to be.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  write_apikey_conf gw 'api_key=k' 'base_url=https://gateway.invalid'
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  fake_claude_help
  source "$CCMORPH_SOURCE"
  ccmorph use gw >/dev/null || {
    print -u2 -- 'could not set a default profile'
    rm -rf "$test_home"; return 1
  }

  # The dispatcher marks a subcommand launch for the launcher, which is what suppresses
  # --model/--settings downstream, so record both argv and the mark.
  local calls="" flagged="" rc=0
  local _CCMORPH_LIBEXEC_DIR="$_CCMORPH_LIBEXEC_DIR" flagged=""
  fake_launch_recorder

  # A subcommand rides behind the explicit launch verb and every argument after it
  # survives untouched.
  local verb
  for verb in mcp auth doctor plugin agents update; do
    calls=""
    run_rec run "$verb" list
    assert_contains "$calls" "[gw:$verb list]" \
      "ccmorph run $verb must reach Claude Code" || rc=1
  done
  [[ "$flagged" == 111111 ]] || {
    print -u2 -- "FAIL: every subcommand launch must be marked for the launcher, got: $flagged"
    rc=1
  }

  # An explicit profile still wins, and the subcommand rides behind it.
  calls=""; run_rec run gw mcp list
  assert_contains "$calls" '[gw:mcp list]' \
    'an explicit profile must still be honoured before a subcommand' || rc=1

  # `rm` is NOT passed through: ccmorph's own rm matches earlier, and deleting an
  # profile is what it has always meant. Guard the precedence, because a
  # pass-through list that swallowed `rm` would silently stop removing profiles.
  local err
  # A VALID but absent name: _ccm_valid rejects hyphens, so a hyphenated name would
  # fail the shape check before reaching the existence check this asserts on.
  err=$(ccmorph rm no_such_account 2>&1)
  assert_contains "$err" "no profile 'no_such_account'" \
    "ccmorph rm must stay ccmorph's own verb" || rc=1
  assert_not_contains "$calls" 'rm' \
    'ccmorph rm must never reach Claude Code as a subcommand' || rc=1

  # A typo must still be told it is a typo, in ccmorph's vocabulary — the
  # pass-through is only behind `run`, never a catch-all that hands anything unknown
  # to Claude Code to reject.
  err=$(ccmorph mpc list 2>&1)
  assert_contains "$err" "unknown command 'mpc'" \
    'an unrecognised word must still be an error, not a pass-through' || rc=1

  # The binary accepts its own options before the command (`claude --verbose mcp
  # …`, `claude --model foo mcp …`), so the mark must survive them. Each option
  # steps over the value it owns: an option VALUE that looks like a verb is not
  # the command, and behind `-p` the positional is the prompt, never a command.
  # (#334)
  local scan argv want
  for scan in '--verbose mcp list:1' '--model pick mcp list:1' \
              '--system-prompt mcp list:0' '-p mcp list:0'; do
    argv="${scan%:*}"
    want="${scan##*:}"
    calls=""; flagged=""
    run_rec run gw ${=argv}
    [[ "$flagged" == "$want" ]] || {
      print -u2 -- "FAIL: 'ccmorph run gw ${scan%:*}' must mark subcommand=$want, got: $flagged"
      rc=1
    }
  done

  rm -rf "$test_home"
  return $rc
}

test_a_retired_verb_is_rejected_not_merely_undocumented() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  write_apikey_conf gw 'api_key=k' 'base_url=https://gateway.invalid'
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{"model":"kept"}' > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0 verb err
  for verb in model effort menu pick key token default show secret creds start rename; do
    err=$(ccmorph "$verb" gw 2>&1) && {
      print -u2 -- "the retired verb '$verb' must not still work"
      rc=1
      continue
    }
    assert_contains "$err" 'unknown command' \
      "a retired verb must report itself unknown (got: $err)" || rc=1
  done
  rm -rf "$test_home"
  return $rc
}

test_the_retired_window_verb_still_dispatches() {
  # The rename kept the pre-2.4.0 verb as a dispatch alias, for scripts and muscle
  # memory that already say it. A bulk rename then rewrote that alias into a second
  # copy of the NEW verb, so the case arm listed one word twice, the comment promising
  # back-compat was false, and the retired verb fell through to Claude Code. Nothing
  # failed, because no test named it.
  #
  # This asserts BEHAVIOUR, not spelling. A first version of this test grepped the
  # source for `probe|<retired>)` and would itself have broken the moment that arm was
  # rewritten to assemble the word at runtime -- a test of how the code is written is
  # not a test of what it does. The needle is still assembled from fragments so a
  # future rename cannot rewrite it here either.
  local test_home retired
  retired="mea""sure"
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"

  local rc=0
  # The verb must NOT be forwarded to Claude Code as a subcommand, and must not be
  # read as an profile name. Both spellings must reach the same internal handler,
  # which with no profile configured reports no routed profiles rather than "unknown
  # command" (the fall-through) or "no profile" (read as a profile).
  # `--help` reaches the same dispatch arm and returns without touching the network.
  # An earlier draft used `--declared-only`, which resolves routes and hung the suite
  # against a real gateway: a DISPATCH test must not depend on reachability.
  local out_old out_probe
  out_probe=$(ccmorph probe --help 2>&1)
  out_old=$(ccmorph "$retired" --help 2>&1)

  # Both retired spellings must stay reserved (never forwarded to Claude Code
  # and never read as a profile name) and point directly to `ccmorph models probe`.
  if [[ "$out_old" != *"Run: ccmorph models probe"* ]]; then
    print -u2 -- "'${retired}' must point to 'ccmorph models probe': $out_old"
    rc=1
  fi
  if [[ "$out_probe" != *"Run: ccmorph models probe"* ]]; then
    print -u2 -- "'probe' must point to 'ccmorph models probe': $out_probe"
    rc=1
  fi
  rm -rf "$test_home"
  return $rc
}

test_only_the_current_vocabulary_is_taught() {
  local rc=0

  # No retired verb may appear in the help text a user reads. `list` is NOT retired:
  # it is the discoverable spelling of the bare form, kept deliberately because a word
  # that appears in help and tab completion is findable where a bare invocation is not.
  local help_all
  help_all=$(command env -i HOME="$HOME" PATH="$PATH" NO_COLOR=1 "$REPO_ROOT/bin/ccmorph" help all 2>&1)
  if grep -qE '^  ccmorph (menu|pick|model|effort|key|token|rename|cred|creds|price|check|probe|context|start) ' <<< "$help_all"; then
    print -u2 -- 'help must not teach a retired verb'
    rc=1
  fi
  # Nor in the docs -- and that includes a retired ARGUMENT FORM, not just a retired
  # verb.
  local doc
  for doc in README.md docs/guide.md docs/ARCHITECTURE.md; do
    if grep -qE 'ccmorph (menu|pick|model|effort|key|token|rename|init|cred|price|check|probe|context) |@pick' \
         "$REPO_ROOT/$doc"; then
      print -u2 -- "$doc must not teach a retired verb or sentinel"
      rc=1
    fi
    # Matched as a COMMAND the reader could type (leading backtick or shell
    # prompt), not as a bare word: the closed-issues table has to be able to say
    # that `ccrelay` was removed, and a substring match would forbid recording
    # the very removal this guard exists to enforce.
    if grep -qE '(`|\$ )(ccrelay|claude --profile)' "$REPO_ROOT/$doc"; then
      print -u2 -- "$doc must not teach a retired argument form"
      rc=1
    fi
    if grep -qE 'ccmorph (models )?probe --profile' "$REPO_ROOT/$doc"; then
      print -u2 -- "$doc must not teach a retired argument form"
      rc=1
    fi
    local _retired_verb="mea""sure"
    if grep -qE "(\`|\$ )ccmorph ${_retired_verb}" "$REPO_ROOT/$doc"; then
      print -u2 -- "$doc teaches the retired verb 'ccmorph ${_retired_verb}'; docs teach 'ccmorph models probe'"
      rc=1
    fi
  done
  # `-i` is the ONE spelling of "ask me", and no reader may be shown either retired
  # sentinel. `@menu` was a value, so it had to be repeated per slot and produced the
  # ambiguous `ccmorph @menu --model @menu`; `?` is a zsh glob the caller's shell eats
  # before ccmorph runs. Both are gone from code and docs, not merely undocumented,
  # because a half-rename leaves two vocabularies and a user guessing which this
  # version wants.
  for doc in README.md docs/guide.md docs/ARCHITECTURE.md; do
    if grep -qE '(ccmorph [a-z@<-]* |--model |model |effort )\?( |$)' "$REPO_ROOT/$doc"; then
      print -u2 -- "$doc must teach -i, not a bare ? the caller's shell would glob"
      rc=1
    fi
    if grep -q '@menu' "$REPO_ROOT/$doc"; then
      print -u2 -- "$doc still teaches the retired @menu sentinel; -i is the one spelling"
      rc=1
    fi
  done
  # And the flag must actually be recognised, not merely documented.
  if ! grep -q -- 'a == "-i" || a == "--interactive"' "$REPO_ROOT/cli/config.go"; then
    print -u2 -- '-i/--interactive must be accepted wherever a choice is taken'
    rc=1
  fi
  # And help must teach the set verb. The help is rendered through `_ccm_help` rows,
  # not literal `print "  ccmorph …"` lines, so the check matches the call shape.
  local help_all
  help_all=$(command env -i HOME="$HOME" PATH="$PATH" NO_COLOR=1 "$REPO_ROOT/bin/ccmorph" help all 2>&1)
  if [[ "$help_all" != *'ccmorph set [profile] [model|effort|monthly_budget_usd] [value]'* ]]; then
    print -u2 -- 'help must teach the set verb'
    rc=1
  fi
  # Launching must be taught as a VERB. A bare `ccmorph` prints usage, so if help did
  # not name `run`, the tool would have no discoverable way to launch at all.
  if [[ "$help_all" != *'  ccmorph run '* ]]; then
    print -u2 -- 'help must teach ccmorph run as the way to launch'
    rc=1
  fi
  # `go` was considered and rejected as too vague (and it shadows the Go toolchain in
  # muscle memory). Guard it so it cannot drift back in beside `start`.
  if grep -qE '^\s*go\)' "${CCMORPH_LIBRARY[@]}"; then
    print -u2 -- 'the rejected `go` verb must not reappear alongside start'
    rc=1
  fi
  # The retired window verb's one spelling lives in the core's dispatch
  # (cli/main.go: retiredVerb). The zsh library once carried a variable for it,
  # with a comment claiming a test pinned the alias through that variable; no
  # line in the library ever read it, and the pin drove the core instead, so it
  # was a second vocabulary kept alive by prose alone (#421). The name is
  # assembled from fragments like the retired word above, so `git grep` for it
  # finds nothing while this guard still catches it coming back.
  local _dead_alias="_ccm_retired""_verb"
  if grep -q "$_dead_alias" "${CCMORPH_LIBRARY[@]}"; then
    print -u2 -- 'the zsh library must not define a variable for the retired window verb; the core owns that alias'
    rc=1
  fi
  return $rc
}

test_menu_returns_a_bare_model_id() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway_picker
  source "$CCMORPH_SOURCE"

  local picked rc=0
  picked=$(ccmorph _menu gw) || {
    print -u2 -- 'the model picker must succeed when fzf returns a choice'
    rm -rf "$test_home"
    return 1
  }

  [[ "$picked" == alpha-chat ]] || {
    print -u2 -- "pick must emit only the model id; got: ${(qqq)picked}"
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

test_launch_interactive_resolves_the_account() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  fake_fzf
  write_apikey_conf alpha 'api_key=sk-test-alpha' 'base_url=https://gateway.invalid'
  write_apikey_conf zeta 'api_key=sk-test-zeta' 'base_url=https://gateway.invalid'
  source "$CCMORPH_SOURCE"

  # No --model, so -i asks for the profile AND then the model. The fake picker
  # answers both from the same stub.
  _ccm_launch -i prompt || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")" rc=0
  assert_contains "$actual" 'API_KEY=sk-test-alpha' \
    '-i must launch the selected profile' || rc=1
  assert_not_contains "$actual" $'\t-i' \
    'the interactive flag must never reach Claude Code' || rc=1
  assert_not_contains "$(<"$HOME/fzf.input")" 'sk-test-' \
    'profile picker rows must not expose credentials' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_launch_sizes_without_waiting_on_the_network() {
  # The sizing half of a launch (the models.dev catalogue fetch, the validation
  # probes) speaks net/http, past every curl stub, so a fixture without a proxy
  # paid a 3 s catalogue timeout plus an endpoint DNS roundtrip per launch and
  # touched the real network. setup_home points the opener's ambient proxy seam
  # at a port nothing owns: those calls refuse at once and the bundled
  # catalogue snapshot answers. This pins the export by what the launched
  # Claude Code sees -- remove it and every launch test waits on the network
  # again.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  fake_fzf
  write_apikey_conf alpha 'api_key=sk-test-alpha' 'base_url=https://gateway.invalid'
  printf '%s\n' \
    '#!/bin/sh' \
    '{' \
    '  printf "PROXY=%s\\n" "${HTTPS_PROXY-<unset>}"' \
    '} >> "$CCMORPH_TEST_LOG"' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  source "$CCMORPH_SOURCE"

  _ccm_launch -a alpha prompt || {
    rm -rf "$test_home"
    return 1
  }

  local actual rc=0
  actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'PROXY=http://127.0.0.1:1' \
    'the refusing sizing proxy must reach the launched Claude Code' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_launch_interactive_with_an_account_asks_only_the_model() {
  # Position is the whole contract: with the profile already named, `-i` must not
  # ask for it again. Every spelling of "the profile is given" behaves the same.
  local form test_home actual rc=0
  for form in '-a alpha' '--profile alpha' '--profile=alpha' 'run alpha' 'run -i alpha'; do
    test_home=$(mktemp -d)
    setup_home "$test_home"
    fake_gateway
    fake_fzf
    write_apikey_conf alpha 'api_key=sk-test-alpha' 'base_url=https://gateway.invalid'
    source "$CCMORPH_SOURCE"

    case "$form" in
      '-a alpha')        _ccm_launch -a alpha -i prompt || rc=1 ;;
      '--profile alpha') _ccm_launch --profile alpha -i prompt || rc=1 ;;
      'run alpha')       ccmorph run alpha -i prompt || rc=1 ;;
      'run -i alpha')    ccmorph run -i alpha prompt || rc=1 ;;
      *)                 _ccm_launch --profile=alpha -i prompt || rc=1 ;;
    esac
    actual="$(<"$CCMORPH_TEST_LOG")"
    assert_contains "$actual" 'API_KEY=sk-test-alpha' \
      "$form -i must launch that profile without asking again" || rc=1
    assert_contains "$actual" 'MODEL_ENV=alpha-chat' \
      "$form -i must still ask for the model" || rc=1
    # The profile chooser must never have run: only the MODEL list was offered, and
    # the model rows carry no credential.
    if [[ -f "$HOME/fzf.input" ]] && grep -q 'sk-test-' "$HOME/fzf.input"; then
      print -u2 -- "$form -i ran the profile chooser it should have skipped"
      rc=1
    fi
    rm -rf "$test_home"
  done
  return $rc
}

# #377: the launch picker must open on the profile's saved model, marked the
# way `set model -i` marks it — the Keep row first — so Enter alone keeps it.
# fake_fzf takes the first offered row, which is Enter alone.
#
# The profile is a native key, not a gateway: a gateway launch runs the #260
# reach probe before the picker, and its five seconds include the fake curl's
# own process start. Under gate load that start outlasts the bound, the probe
# correctly names a silent gateway, and the launch ends before fzf (#901).
# CCMORPH_REACH_BOUND may only shorten by #260's contract, so a picker test
# must not race the probe it is not testing; a native key is still routed (the
# picker and its listing run) and starts no adapter. The probe's abort stays
# pinned by TestRunInteractiveOnAnUnreachableGatewayEndsOnTheRouteCheck.
test_launch_interactive_opens_on_the_saved_model_issue_377() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  fake_fzf
  write_apikey_conf alpha 'api_key=sk-test-alpha' 'base_url=https://api.anthropic.com' 'model=zeta-chat'
  source "$CCMORPH_SOURCE"

  local rc=0 run_rc=0 launch_err=""
  ccmorph run alpha -i prompt 2> "$HOME/launch.err" || run_rc=$?
  # Keep the run's own status and words before the scratch home takes them: a red
  # here must name why the launch never reached the picker, never an empty log
  # (#901). A nonzero status is a failure even when the log and the picker rows
  # still match, and the status stays for the print below. The print waits until
  # every assertion has run.
  (( run_rc == 0 )) || rc=1
  launch_err="$(<"$HOME/launch.err")"
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'MODEL_ENV=zeta-chat' \
    'Enter alone in the launch picker must keep the saved model' || rc=1
  # Keeping the default is not a pick to keep: the session-only note (#360)
  # would send a person to save what is already saved.
  assert_not_contains "$launch_err" 'for this session' \
    'keeping the saved model must not be announced as session-only' || rc=1
  local rows=""
  [[ -f "$HOME/fzf.input" ]] && rows="$(<"$HOME/fzf.input")"
  assert_contains "$rows" $'@keep\tKeep zeta-chat' \
    'the launch picker must mark the saved model as the Keep row' || rc=1
  [[ -f "$HOME/fzf.input" && "$(head -n 1 "$HOME/fzf.input")" == @keep$'\t'* ]] || {
    print -u2 -- 'the launch picker must offer the Keep row first, so the cursor opens on it'
    rc=1
  }
  if (( rc != 0 )); then
    print -u2 -- "the interactive launch failed (exit $run_rc); its stderr was:"
    print -u2 -- "${launch_err:-<empty>}"
  fi
  rm -rf "$test_home"
  return $rc
}

test_public_model_picker_flag_asks_only_for_model() {
  local form test_home actual rc=0
  for form in default explicit; do
    test_home=$(mktemp -d)
    setup_home "$test_home"
    fake_gateway
    fake_fzf
    write_apikey_conf alpha 'api_key=sk-test-alpha' 'base_url=https://gateway.invalid'
    write_apikey_conf zeta 'api_key=sk-test-zeta' 'base_url=https://gateway.invalid'
    print -r -- alpha > "$HOME/.config/ccmorph/active"
    source "$CCMORPH_SOURCE"

    if [[ "$form" == default ]]; then
      ccmorph run --model -i prompt || rc=1
    else
      ccmorph run alpha --model -i prompt || rc=1
    fi
    actual="$(<"$CCMORPH_TEST_LOG")"
    assert_contains "$actual" 'MODEL_ENV=alpha-chat' \
      "public $form --model -i must forward the picked model" || rc=1
    assert_not_contains "$actual" $'ARG\t-i' \
      "public $form --model -i must not pass -i as a model or native argument" || rc=1
    if [[ -f "$HOME/fzf.input" ]] && grep -q 'sk-test-' "$HOME/fzf.input"; then
      print -u2 -- "public $form --model -i ran the profile chooser"
      rc=1
    fi
    rm -rf "$test_home"
  done
  return $rc
}

test_interactive_asks_no_model_where_ccmorph_owns_no_list() {
  # `-i` must ask only questions ccmorph can answer. A routed profile has an
  # endpoint to enumerate; a native Anthropic profile does not, and Claude Code owns
  # the model choice there. Asking anyway sent a discovery request to
  # api.anthropic.com and failed the launch with "could not reach" -- the tool
  # inventing a question it has no way to answer, on the most common profile type.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_fzf
  printf '%s\n' 'type=sub' 'email=someone@example.com' \
    > "$HOME/.config/ccmorph/native.conf"
  mkdir -p "$HOME/.config/ccmorph/profiles/native"
  source "$CCMORPH_SOURCE"

  local rc=0
  _ccm_launch -i prompt || {
    print -u2 -- '-i on a native profile must launch, not fail reaching an endpoint'
    rm -rf "$test_home"; return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_not_contains "$actual" '--model' \
    'ccmorph must not choose a model for a native profile' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_cancelled_profile_picker_launches_nothing() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # The fixture records that it was reached: a test that only sees a non-zero
  # exit cannot tell Esc from a picker that was refused for want of a terminal
  # (#725), so the Esc here must be the picker's own.
  printf '%s\n' '#!/bin/sh' \
    '[ "$1" = --version ] && { echo "0.75.0 (fake)"; exit 0; }' \
    'printf "%s\\n" ran >> "$HOME/fzf.invoked"' 'exit 130' > "$HOME/bin/fzf"
  chmod +x "$HOME/bin/fzf"
  write_apikey_conf alpha 'api_key=sk-test-alpha'
  source "$CCMORPH_SOURCE"

  local rc=0
  if _ccm_launch -i prompt 2>/dev/null; then
    print -u2 -- 'a cancelled profile picker must abort the launch'
    rc=1
  fi
  [[ -s "$HOME/fzf.invoked" ]] || {
    print -u2 -- 'the cancel must come from the picker, not from a refused launch'
    rc=1
  }
  [[ ! -s "$CCMORPH_TEST_LOG" ]] || {
    print -u2 -- 'a cancelled profile picker must not launch Claude Code'
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

test_profile_picker_does_not_change_default() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  fake_fzf
  write_apikey_conf alpha 'api_key=sk-test-alpha' 'base_url=https://gateway.invalid'
  write_apikey_conf zeta 'api_key=sk-test-zeta' 'base_url=https://gateway.invalid'
  printf '%s' zeta > "$HOME/.config/ccmorph/active"
  source "$CCMORPH_SOURCE"

  _ccm_launch -i prompt >/dev/null || {
    rm -rf "$test_home"
    return 1
  }

  local rc=0
  [[ "$(<"$HOME/.config/ccmorph/active")" == zeta ]] || {
    print -u2 -- '-i must not change the saved default'
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

test_profile_pick_precedes_model_pick() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  fake_fzf
  write_apikey_conf alpha \
    'api_key=sk-test-alpha' 'base_url=https://gateway.invalid'
  source "$CCMORPH_SOURCE"

  _ccm_launch -i prompt || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")" rc=0
  assert_contains "$actual" 'MODEL_ENV=alpha-chat' \
    'the model list must come from the profile just chosen' || rc=1
  assert_contains "$actual" 'API_KEY=sk-test-alpha' \
    '-i must launch the selected profile' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_launch_interactive_resolves_a_real_model() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway_picker
  source "$CCMORPH_SOURCE"

  _ccm_launch -a gw -i prompt || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")"
  local rc=0
  assert_contains \
    "$actual" \
    'MODEL_ENV=alpha-chat' \
    '-i must reach Claude Code as the chosen model' || rc=1
  assert_not_contains \
    "$actual" \
    $'--model\t-i' \
    'the flag must never be passed through as a model value' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_launch_aborts_when_pick_is_cancelled() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  # Same receipt as above: the Esc must be answered by the picker itself, not
  # by a no-terminal refusal that aborts for another reason (#725).
  printf '%s\n' '#!/bin/sh' \
    '[ "$1" = --version ] && { echo "0.75.0 (fake)"; exit 0; }' \
    'printf "%s\\n" ran >> "$HOME/fzf.invoked"' 'exit 130' > "$HOME/bin/fzf"
  chmod +x "$HOME/bin/fzf"
  write_apikey_conf gw 'api_key=sk_prod_test' 'base_url=https://gateway.invalid'
  source "$CCMORPH_SOURCE"

  local rc=0
  if _ccm_launch -a gw -i prompt 2>/dev/null; then
    print -u2 -- 'a cancelled picker must abort the launch, not start a session'
    rc=1
  fi
  [[ -s "$HOME/fzf.invoked" ]] || {
    print -u2 -- 'the cancel must come from the picker, not from a refused launch'
    rc=1
  }
  [[ ! -s "$CCMORPH_TEST_LOG" ]] || {
    print -u2 -- 'a cancelled picker must not launch Claude Code at all'
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

test_proxy_model_is_bootstrap_fallback() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"

  _ccm_launch -a proxy prompt || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")"
  local rc=0
  assert_contains "$actual" $'ARG\tprompt\nSUBAGENT' \
    'a proxy profile model must remain the bootstrap fallback' || rc=1
  assert_contains "$actual" 'MODEL_ENV=bootstrap-model' \
    'a proxy profile model must remain the bootstrap fallback' || rc=1
  assert_contains \
    "$actual" \
    'ALWAYS_EFFORT=1' \
    'proxy profiles must retain CLAUDE_CODE_ALWAYS_ENABLE_EFFORT=1' || rc=1
  assert_contains \
    "$actual" \
    'LAUNCH_MODEL=<unset>' \
    'ccmorph must not expose wrapper-owned model relay state' || rc=1
  assert_contains \
    "$actual" \
    'LAUNCH_EFFORT=<unset>' \
    'ccmorph must not expose wrapper-owned effort relay state' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_proxy_context_limit_reaches_claude() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  print -- 'env.CLAUDE_CODE_MAX_CONTEXT_TOKENS=400000' \
    >> "$HOME/.config/ccmorph/proxy.conf"
  source "$CCMORPH_SOURCE"

  _ccm_launch -a proxy prompt || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")"
  local rc=0
  assert_contains \
    "$actual" \
    'MAX_CONTEXT=400000' \
    'proxy context limit must reach the Claude Code process' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_add_never_asks_how_to_reach_the_endpoint() {
  # Reaching a private endpoint is a MACHINE property -- this laptop needs a bridge
  # for these hosts -- not a profile one, and it applies to almost nobody. `add`
  # therefore asks nothing about it: the caller exports HTTPS_PROXY if they need one,
  # and the probe then classifies the endpoint through it like any other.
  local rc=0

  # grep reads the file itself, never `print $block | grep -q`: under pipefail a
  # quiet-exiting grep SIGPIPEs the writer whenever the payload outruns the pipe
  # buffer, which macOS shrinks under load -- a flaky red on a true match (#964).
  local add_go="$REPO_ROOT/cli/add.go"
  if grep -qiE 'read .*(tunnel|transport|proxy)|print.*"(transport|tunnel|proxy)\?' "$add_go"; then
    print -u2 -- 'FAIL: add must not prompt for how to reach the endpoint'
    rc=1
  fi
  grep -q 'l.probeNudge(' "$add_go" || rc=1
  if grep -q -- '-X POST' "$add_go"; then
    print -u2 -- 'add must not send inference probes'
    rc=1
  fi
  return $rc
}

# GH-1082: add takes one name, and a leading option or the `--` separator
# before it used to be swallowed as the name, so the refusal blamed the word
# after it (`apikey`, `fl16`) instead of the word that was misused. Both must
# exit 1 before provisioning state; other refusals keep their statuses.
test_add_refusals_name_the_misused_word_gh_1082() {
  local test_home rc=0 out st
  test_home=$(mktemp -d)
  setup_home "$test_home"
  local -x CCMORPH_STATE_DIR="$test_home/fresh-state"
  source "$CCMORPH_SOURCE"

  out=$(ccmorph add --type apikey fl10 2>&1); st=$?
  (( st == 1 )) || {
    print -u2 -- "add --type apikey fl10 must exit 1 (exit $st: $out)"
    rc=1
  }
  assert_contains "$out" "unknown option '--type'" \
    'the refusal must name the option that took the name slot' || rc=1
  assert_not_contains "$out" 'apikey' \
    'the refusal must not blame the option value for the eaten name slot' || rc=1
  assert_contains "$out" 'usage: ccmorph add <profile>' \
    'the refusal must keep the usage line' || rc=1

  out=$(ccmorph add -- fl16 2>&1); st=$?
  (( st == 1 )) || {
    print -u2 -- "add -- fl16 must exit 1 (exit $st: $out)"
    rc=1
  }
  assert_contains "$out" "unexpected argument '--'" \
    'the refusal must name the separator, not the name it pushed out' || rc=1
  assert_not_contains "$out" 'fl16' \
    'the refusal must not blame the name the separator pushed out' || rc=1
  assert_contains "$out" 'usage: ccmorph add <profile>' \
    'the separator refusal must keep the usage line' || rc=1

  out=$(ccmorph add --type apikey 2>&1); st=$?
  (( st == 1 )) || {
    print -u2 -- "add --type apikey must exit 1 (exit $st: $out)"
    rc=1
  }
  assert_contains "$out" "unknown option '--type'" \
    'the option is still the mistake when there is no name' || rc=1

  [[ ! -e "$CCMORPH_STATE_DIR" ]] || {
    print -u2 -- 'a misused add option or separator must not provision state'
    rc=1
  }

  # The other refusal paths keep their own status and words.
  local name
  for name in --type -x; do
    out=$(ccmorph add "$name" 2>&1); st=$?
    (( st == 1 )) || {
      print -u2 -- "add $name must keep its invalid-name exit 1 (exit $st: $out)"
      rc=1
    }
    assert_contains "$out" "invalid profile name '$name'" \
      'a lone option-shaped name is still the name slot' || rc=1
    [[ ! -e "$CCMORPH_STATE_DIR" ]] || {
      print -u2 -- "add $name must not provision state"
      rc=1
    }
  done
  out=$(ccmorph add a b 2>&1); st=$?
  (( st == 2 )) || {
    print -u2 -- "add a b must keep its extra-word exit 2 (exit $st: $out)"
    rc=1
  }
  assert_contains "$out" "unexpected argument 'b'" \
    'an ordinary extra word is still named' || rc=1

  local -a confs=("$CCMORPH_STATE_DIR"/*.conf(N))
  (( ! ${#confs} )) || {
    print -u2 -- 'a refused add must not create a profile'
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

test_add_apikey_preset_fills_endpoint_and_tiers() {
  # A preset is picked by id (or number) and fills the endpoint and the tier
  # models; only the key is asked. Every preset row names six fields.
  local test_home rc=0 out err actual line
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  command cp "$REPO_ROOT/share/provider-presets.tsv" "$HOME/.config/ccmorph/share/"
  out=$(ccmorph add dsk <<< $'3\ndeepseek\nsk-ds\n' 2>"$test_home/add.err") || rc=1
  err="$(<"$test_home/add.err")"
  actual="$(<"$HOME/.config/ccmorph/dsk.conf")"
  assert_contains "$actual" 'base_url=https://api.deepseek.com/anthropic' 'a preset must fill its endpoint' || rc=1
  assert_contains "$actual" 'env.ANTHROPIC_DEFAULT_OPUS_MODEL=deepseek-v4-pro' 'a preset must map the opus tier' || rc=1
  assert_contains "$actual" 'env.ANTHROPIC_DEFAULT_HAIKU_MODEL=deepseek-flash' 'a preset must map the haiku tier' || rc=1
  assert_contains "$out" 'Added dsk (API key → https://api.deepseek.com/anthropic)' 'the done line must name the kind and the endpoint' || rc=1
  assert_contains "$err" 'Paste the complete API key, hidden, for DeepSeek' 'add must name the provider' || rc=1
  assert_not_contains "$err" 'Added dsk' 'the done line belongs on stdout, not stderr' || rc=1
  ccmorph add bogus <<< $'3\nnope\nk\n' >/dev/null 2>&1 && { print -u2 -- 'an unknown preset must be refused'; rc=1 }
  [[ ! -e "$HOME/.config/ccmorph/bogus.conf" ]] || { print -u2 -- 'a refused preset must save nothing'; rc=1 }
  while IFS= read -r line; do
    [[ -z "$line" || "$line" == \#* ]] && continue
    (( ${#${(@ps:\t:)line}} == 6 )) || { print -u2 -- "preset row needs 6 fields: $line"; rc=1 }
    [[ "${${(@ps:\t:)line}[3]}" == https://* ]] || { print -u2 -- "preset URL must be https: $line"; rc=1 }
  done < "$REPO_ROOT/share/provider-presets.tsv"
  rm -rf "$test_home"
  return $rc
}

test_add_apikey_lists_anthropic_first() {
  # The sign-in menu promises "Anthropic or a gateway", so the provider list must
  # name Anthropic itself — first, not as the blank default of Custom endpoint's
  # last question (#278). Choosing it asks for the key only: no address, no tier
  # mapping, no base_url written (Claude Code's own default endpoint).
  local test_home rc=0 out actual
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  command cp "$REPO_ROOT/share/provider-presets.tsv" "$HOME/.config/ccmorph/share/"
  out=$(ccmorph add anth <<< $'3\nanthropic\nsk-an\n' 2>&1)
  actual="$(<"$HOME/.config/ccmorph/anth.conf")"
  assert_contains "$actual" 'type=apikey' 'the Anthropic row must make an apikey profile' || rc=1
  assert_contains "$actual" 'api_key=sk-an' 'the key must be saved' || rc=1
  assert_not_contains "$actual" 'base_url=' 'Anthropic needs no address' || rc=1
  assert_not_contains "$actual" 'env.ANTHROPIC_DEFAULT' 'Anthropic maps no tiers' || rc=1
  assert_contains "$out" 'Added anth (API key → api.anthropic.com)' 'add must name the kind and the endpoint' || rc=1
  # First row of the provider list, ahead of every gateway preset.
  [[ "${out%% 2) DeepSeek*}" == *" 1) Anthropic"* ]] || {
    print -u2 -- 'the provider list must open with Anthropic as row 1'
    rc=1
  }
  assert_contains "$out" 'Paste the complete API key, hidden, for Anthropic (profile anth): ' 'the key prompt must name Anthropic' || rc=1
  assert_not_contains "$out" 'Base URL' 'the Anthropic row asks for no address' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_add_apikey_native_endpoint_skips_adapter() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"

  # Default curl stub returns 200 for -w probes — the endpoint speaks
  # /v1/messages natively, so no adapter should be set. The address comes
  # before the key so the key prompt can name the service it is for (#278).
  local out
  out=$(ccmorph add nativegw <<< $'3\ncustom\nhttp://native.invalid\nnative-key\n' 2>&1) || {
    rm -rf "$test_home"
    return 1
  }
  assert_contains "$out" 'Paste the complete API key, hidden, for http://native.invalid (profile nativegw): ' \
    'the key prompt must name the service the key is for' || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$HOME/.config/ccmorph/nativegw.conf")" rc=0
  assert_contains "$actual" 'type=apikey' \
    'apikey type must be written' || rc=1
  assert_not_contains "$actual" 'adapter=true' \
    'adapter must NOT be set when the endpoint speaks /v1/messages' || rc=1
  rm -rf "$test_home"
  return $rc
}

# GH-1038: a password typed into the endpoint URL was hidden in the Added
# line and doctor but printed in full by the key prompt's header, `list` and
# `inspect` — the lines a person pastes into a bug report or a screenshot.
# One masking rule (the add's own shownEndpoint/RedactURL) answers every
# rendering; the scripted read (get base_url) keeps answering the stored
# value, like api_key.
test_endpoint_password_never_printed_gh_1038() {
  local test_home rc=0 out
  local pw='endpoint-fixture-canary-1038'
  local url="https://bob:${pw}@gw.example.invalid/y"
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  command cp "$REPO_ROOT/share/provider-presets.tsv" "$HOME/.config/ccmorph/share/"
  # A fixture with a plain credential reaches the keychain migration on
  # macOS, and a scratch HOME does not isolate the login keychain: the
  # fixture's own failing security stub keeps every call out of the real
  # one, as in the GH-915 test.
  stub_security_in_home || {
    print -u2 -- 'the test security stub must be first on PATH'
    rm -rf "$test_home"
    return 1
  }
  out=$(ccmorph add pw <<< "3
custom
${url}
sk-pw
" 2>&1) || rc=1
  assert_not_contains "$out" "$pw" 'the key prompt must not echo the endpoint password' || rc=1
  assert_contains "$out" 'Paste the complete API key, hidden, for https://gw.example.invalid/y (profile pw):' 'the key prompt must name the masked endpoint' || rc=1
  out=$(ccmorph list 2>&1) || rc=1
  assert_not_contains "$out" "$pw" 'list must hide the endpoint password' || rc=1
  assert_contains "$out" 'https://gw.example.invalid/y' 'list must still name the host and path' || rc=1
  out=$(ccmorph inspect pw 2>&1) || rc=1
  assert_not_contains "$out" "$pw" 'inspect must hide the endpoint password' || rc=1
  assert_contains "$out" 'gw.example.invalid/y' 'inspect must still name the host and path' || rc=1
  [[ "$(ccmorph get pw base_url)" == "$url" ]] || {
    print -u2 -- 'get base_url must keep answering the saved endpoint verbatim'
    rc=1
  }
  [[ "$(ccmorph get pw --json | jq -er .base_url)" == "$url" ]] || {
    print -u2 -- 'get --json must keep answering the saved endpoint verbatim'
    rc=1
  }
  # The masking keeps the path's own escapes: /team%2Fone names a route
  # /team/one does not, so the rendered line neither rewrites it nor leaks.
  local esc_url="https://bob:${pw}@gw.example.invalid/team%2Fone"
  write_apikey_conf esc1 'api_key=sk-esc1' "base_url=${esc_url}"
  out=$(ccmorph inspect esc1 2>&1) || rc=1
  assert_not_contains "$out" "$pw" 'inspect must hide the password on the escaped route' || rc=1
  assert_contains "$out" 'gw.example.invalid/team%2Fone' 'inspect must keep the escaped route intact' || rc=1

  # Stop at the key prompt. The stub records even an attempted probe;
  # no key was supplied, so nothing should reach it.
  printf '%s\n' '#!/bin/sh' 'touch "$HOME/endpoint-probed"' 'exit 1' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  local n=0 route add_rc
  for route in 'café' 'team%2Fone'; do
    n=$(( n + 1 ))
    add_rc=0
    out=$(printf '3\ncustom\n%s\n' "https://GW.Example.invalid/${route}" | ccmorph add "spelled$n" 2>&1) || add_rc=$?
    assert_contains "$out" "Paste the complete API key, hidden, for https://GW.Example.invalid/${route} (profile spelled$n):" \
      'the key prompt must name a userinfo-free endpoint exactly as typed' || rc=1
    [[ $add_rc -eq 1 ]] || { print -u2 -- 'add must stop at EOF without a key'; rc=1 }
  done
  add_rc=0
  out=$(printf '3\ncustom\n\n' | ccmorph add blank 2>&1) || add_rc=$?
  assert_contains "$out" 'Paste the complete API key, hidden, for api.anthropic.com (profile blank):' \
    'the key prompt must name the default for a blank endpoint' || rc=1
  [[ $add_rc -eq 1 ]] || { print -u2 -- 'add must stop at EOF without a key'; rc=1 }
  add_rc=0
  out=$(printf '3\nanthropic\n' | ccmorph add native 2>&1) || add_rc=$?
  assert_contains "$out" 'Paste the complete API key, hidden, for Anthropic (profile native):' \
    'the key prompt must keep the chosen provider label' || rc=1
  [[ $add_rc -eq 1 && ! -e "$HOME/endpoint-probed" ]] || {
    print -u2 -- 'add without a key must exit 1 without probing'
    rc=1
  }

  write_apikey_conf lit1 'api_key=sk-lit1' "base_url=https://bob:${pw}@gw.example.invalid/café"
  out=$(ccmorph inspect lit1 2>&1) || rc=1
  assert_not_contains "$out" "$pw" 'inspect must hide the password on a literal route' || rc=1
  assert_contains "$out" 'gw.example.invalid/café' 'inspect must keep a literal route as typed' || rc=1
  write_apikey_conf lit2 'api_key=sk-lit2' 'base_url=https://GW.Example.invalid/café'
  out=$(ccmorph inspect lit2 2>&1) || rc=1
  assert_contains "$out" 'GW.Example.invalid/café' 'inspect must show a userinfo-free endpoint as stored' || rc=1
  rm -rf "$test_home"
  return $rc
}


# The auto-detect probe decides on the RESPONSE BODY, not on the status alone,
# and these four cases are why. Each one shipped uncovered and each was wrong:
# the suite only ever stubbed a bodiless 404 and a 200.
#
# Helper: stub curl so the /v1/messages probe answers with a chosen status and
# body, in the `-o - -w '\n%{http_code}'` shape the probe actually requests.
_stub_probe_response() {  # $1 = status, $2 = body
  printf '%s\n' \
    '#!/bin/sh' \
    'for arg do' \
    "  case \"\$arg\" in *messages*) printf '%s\\n%s' '$2' '$1'; exit 0 ;; esac" \
    'done' \
    'for arg do' \
    '  if [ "$arg" = "-w" ]; then printf "200"; exit 0; fi' \
    'done' \
    'exit 1' \
    > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
}

test_add_apikey_model_level_404_is_native() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"

  # THE regression this guards: a native Anthropic endpoint returns 404 for an
  # unknown model id, and the probe deliberately sends a nonexistent one. Reading
  # that as "no /v1/messages route" put a translator in front of exactly the
  # native endpoints auto-detection exists to spare.
  _stub_probe_response 404 '{"type":"error","error":{"type":"not_found_error","message":"model: probe"}}'

  local out rc=0
  out=$(ccmorph add nativemodel404 <<< $'3\ncustom\nhttp://native404.invalid\nk\n') || {
    rm -rf "$test_home"
    return 1
  }
  local actual="$(<"$HOME/.config/ccmorph/nativemodel404.conf")"
  assert_not_contains "$actual" 'adapter=true' \
    'a 404 naming the MODEL proves the route exists — must not enable the adapter' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_help_teaches_credential_type_not_gateway_shape() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"

  local help="$(ccmorph help add)" rc=0
  assert_contains "$help" 'API key: sent to Anthropic or a gateway' \
    'help must teach the one API-key credential type' || rc=1
  assert_contains "$help" 'only if the endpoint answers with a verdict' 'help must condition the key check on the endpoint answering (GH-1085)' || rc=1
  assert_not_contains "$help" 'before the profile is saved' 'help must not promise an unconditional check (GH-1085)' || rc=1
  assert_not_contains "$help" 'OAuth token' \
    'help must name a Claude token, not an OAuth token' || rc=1
  assert_not_contains "$help" 'Subscription' \
    'help must name a Claude account, not a Subscription' || rc=1
  assert_contains "$help" 'for scripts/CI' \
    'help must say when to choose a token over a Claude account' || rc=1
  assert_contains "$help" 'Quota cannot read plan usage' \
    'help must say what a token profile cannot do' || rc=1
  assert_not_contains "$help" $'\n  proxy' \
    'help must not teach legacy proxy as a second profile type' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_direct_resume_recovers_last_main_thread_model_command() {
  local test_home
  local session_id='session-123'
  local transcript
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"

  transcript="$HOME/.claude/projects/project/$session_id.jsonl"
  mkdir -p "${transcript:h}"
  printf '%s\n' \
    '{"type":"user","isSidechain":false,"message":{"role":"user","content":"<command-message>model</command-message>\\n<command-name>/model</command-name>\\n<command-args>first-model</command-args>"}}' \
    '{"type":"user","isSidechain":false,"message":{"role":"user","content":"<command-message>model</command-message>\\n<command-name>/model</command-name>\\n<command-args>current-main-model[1m]</command-args>"}}' \
    '{"type":"user","isSidechain":true,"message":{"role":"user","content":"<command-message>model</command-message>\\n<command-name>/model</command-name>\\n<command-args>sidechain-model</command-args>"}}' \
    > "$transcript"

  _ccm_launch -a proxy --resume "$session_id" || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")"
  local rc=0
  assert_contains "$actual" $'ARG\t--resume\tsession-123\nSUBAGENT' \
    'direct resume must restore the last main-thread user /model argument' || rc=1
  assert_contains "$actual" 'MODEL_ENV=current-main-model[1m]' \
    'direct resume must restore the last main-thread user /model argument' || rc=1
  assert_not_contains \
    "$actual" \
    'sidechain-model' \
    'direct resume must ignore sidechain /model commands' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_direct_resume_derives_the_carried_claude_send_id() {
  local test_home session_id='resume-1m' transcript
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    '#!/bin/sh' \
    'for a do case "$a" in *http_code*) echo 200; exit 0 ;; esac; done' \
    'printf '\''{"data":[{"id":"claude-opus-5","max_input_tokens":1000000}]}\n'\''' \
    > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  printf '%s\n' 'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' \
    'model=fallback-model' > "$HOME/.config/ccmorph/resume1m.conf"
  write_profile_context resume1m claude-opus-5=1000000
  install_model_window
  source "$CCMORPH_SOURCE"

  transcript="$HOME/.claude/projects/project/$session_id.jsonl"
  mkdir -p "${transcript:h}"
  printf '%s\n' \
    '{"type":"user","isSidechain":false,"message":{"role":"user","content":"<command-name>/model</command-name>\\n<command-args>claude-opus-5</command-args>"}}' \
    > "$transcript"

  _ccm_launch -a resume1m --resume "$session_id" || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")" rc=0
  assert_contains "$actual" 'MODEL_ENV=claude-opus-5[1m]' \
    'a resumed probed Claude model must pass through the canonical send-id resolver' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_direct_resume_carries_a_model_without_a_profile_default() {
  local test_home session_id='resume-no-default' transcript
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  printf '%s\n' 'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' \
    > "$HOME/.config/ccmorph/nodefault.conf"
  source "$CCMORPH_SOURCE"

  transcript="$HOME/.claude/projects/project/$session_id.jsonl"
  mkdir -p "${transcript:h}"
  printf '%s\n' \
    '{"type":"user","isSidechain":false,"message":{"role":"user","content":"<command-name>/model</command-name>\\n<command-args>alpha-chat</command-args>"}}' \
    > "$transcript"

  _ccm_launch -a nodefault --resume "$session_id" || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")" rc=0
  assert_contains "$actual" 'MODEL_ENV=alpha-chat' \
    'a routed resume must carry its valid model even when the profile has no default' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_direct_resume_recovers_the_last_assistant_model_without_a_model_command() {
  local test_home session_id='resume-assistant-model' transcript
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  printf '%s\n' 'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' \
    > "$HOME/.config/ccmorph/nodefault.conf"
  source "$CCMORPH_SOURCE"

  transcript="$HOME/.claude/projects/project/$session_id.jsonl"
  mkdir -p "${transcript:h}"
  printf '%s\n' \
    '{"type":"assistant","isSidechain":false,"effort":"high","message":{"role":"assistant","model":"alpha-chat","content":[]}}' \
    '{"type":"assistant","isSidechain":true,"effort":"high","message":{"role":"assistant","model":"sidechain-model","content":[]}}' \
    > "$transcript"

  _ccm_launch -a nodefault --resume "$session_id" || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")" rc=0
  assert_contains "$actual" 'MODEL_ENV=alpha-chat' \
    'a routed resume with no /model command must recover the main assistant model' || rc=1
  assert_not_contains "$actual" 'sidechain-model' \
    'assistant sidechains must not decide the resumed model' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_an_option_value_that_looks_like_a_flag_is_not_that_flag() {
  # The model loop scanned argv one token at a time, so the VALUE of a native
  # option was read as a flag whenever it looked like one. `--system-prompt
  # --continue -p x` hands Claude Code the literal text `--continue` as the
  # prompt -- a fresh session -- but the scan saw a resume and suppressed the
  # profile's model; `--system-prompt --resume=<id> -p x` went further and
  # carried a model out of a session this launch never resumes. Which options
  # take a value now comes from the installed binary's own Options section,
  # the same source the subcommand verbs already use. (#334)
  local test_home transcript
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_claude_help
  # Routed, with a default: a phantom resume must not carry a transcript model
  # over the profile's own.
  write_apikey_conf gw 'api_key=k' 'base_url=https://gateway.invalid' 'model=gw-model'
  transcript="$HOME/.claude/projects/project/phantom-sid.jsonl"
  mkdir -p "${transcript:h}"
  printf '%s\n' \
    '{"type":"user","isSidechain":false,"message":{"role":"user","content":"<command-message>model</command-message>\\n<command-name>/model</command-name>\\n<command-args>phantom-carried</command-args>"}}' \
    > "$transcript"
  # Not routed, with a default: a phantom --continue must not suppress it.
  printf '%s\n' 'type=sub' 'email=test@example.invalid' 'model=sub-model' \
    > "$HOME/.config/ccmorph/subwith.conf"
  source "$CCMORPH_SOURCE"
  _ccm_setup_dir() { return 0; }
  _ccm_repair_projects_link() { return 0; }

  local rc=0 actual
  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a gw --system-prompt --resume=phantom-sid -p x || rc=1
  actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'MODEL_ENV=gw-model' \
    'a --resume= inside an option value must not carry a transcript model' || rc=1
  assert_not_contains "$actual" 'phantom-carried' \
    'a --resume= inside an option value must not carry a transcript model' || rc=1

  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a subwith --system-prompt --continue -p x || rc=1
  actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'MODEL_ENV=sub-model' \
    'a --continue inside an option value must not suppress the profile model' || rc=1

  rm -rf "$test_home"
  return $rc
}

test_a_direct_launch_forwards_a_native_value_that_looks_like_a_launcher_flag() {
  # The launcher's own argv scan -- the one a direct `_ccm_launch -a <profile>
  # <args>` call runs, the agent-dispatch entry point -- matched one token at a
  # time, so the VALUE of a native option was claimed as a launcher flag
  # whenever it looked like one. `--system-prompt --profile other` hands Claude
  # Code the literal text `--profile` as the prompt, but the scan saw a second
  # profile and refused the launch; `--system-prompt -i` lost its token to the
  # interactive flag and the picker aborted the launch, prompt and all. The scan
  # now steps over a native option and the value it owns with the same walker
  # the model loop uses (#334), so a launcher flag is claimed only where it is
  # not an owned value. (#405)
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_claude_help
  write_apikey_conf gw 'api_key=k' 'base_url=https://gateway.invalid' 'model=gw-model'
  source "$CCMORPH_SOURCE"
  _ccm_setup_dir() { return 0; }
  _ccm_repair_projects_link() { return 0; }

  # The three spellings the issue reports: a --profile and an -a value are read
  # as this launcher's own profile flag, an -i value as its interactive flag.
  local rc=0 argv actual
  local tab=$'\t'
  for argv in '--profile other' '-a other' '-i'; do
    : > "$CCMORPH_TEST_LOG"
    _ccm_launch -a gw --system-prompt ${=argv} -p x || rc=1
    actual="$(<"$CCMORPH_TEST_LOG")"
    assert_contains "$actual" "ARG${tab}--system-prompt${tab}${argv// /$tab}${tab}-p${tab}x"$'\nSUBAGENT' \
      "'$argv' is the system prompt's value and must reach claude as prompt text, not as a launcher flag" || rc=1
  done

  # The scan's `--` separator is not an option value: it must still end the
  # scan and forward the tokens after it verbatim, not be stepped over into
  # the very flags it separates (#405).
  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a gw --system-prompt -- --profile other -p x || rc=1
  actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" "ARG${tab}--system-prompt${tab}--${tab}--profile${tab}other${tab}-p${tab}x"$'\nSUBAGENT' \
    'a separator and the tokens after it must forward verbatim' || rc=1

  # The same launch under a caller's KSH_ARRAYS: _ccm_launch turns that option
  # off for its own scan -- the walker's token pair is a positional slice,
  # which KSH_ARRAYS would misread, and a misread pair claims the value again
  # -- so a flag-shaped value stays a value there too. The arity table is
  # cached from the launches above, so the subshell steps the same way.
  : > "$CCMORPH_TEST_LOG"
  ( setopt ksharrays
    _ccm_launch -a gw --system-prompt --profile other -p x >/dev/null 2>&1 ) || {
    print -u2 -- "the launch must start under a caller's KSH_ARRAYS"
    rc=1
  }
  actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" "ARG${tab}--system-prompt${tab}--profile${tab}other${tab}-p${tab}x"$'\nSUBAGENT' \
    'a flag-shaped value must remain the prompt text under KSH_ARRAYS' || rc=1

  rm -rf "$test_home"
  return $rc
}

test_direct_resume_reports_a_rejected_carried_model() {
  local test_home session_id='resume-rejected' transcript out
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  source "$CCMORPH_SOURCE"

  transcript="$HOME/.claude/projects/project/$session_id.jsonl"
  mkdir -p "${transcript:h}"
  printf '%s\n' \
    '{"type":"user","isSidechain":false,"message":{"role":"user","content":"<command-name>/model</command-name>\\n<command-args>absent-chat</command-args>"}}' \
    > "$transcript"

  out=$(_ccm_launch -a proxy --resume "$session_id" 2>&1) || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")" rc=0
  assert_contains "$out" 'absent-chat is not served by proxy' \
    'a direct resume must report when it changes the carried model' || rc=1
  assert_contains "$actual" 'MODEL_ENV=bootstrap-model' \
    'a rejected carried model must fall back to the profile default' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_mapped_model_resume_and_hop_keep_servable_identity() {
  local test_home session_id='mapped-resume' relay_id="$$.mapped" transcript
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' 'type=apikey' 'base_url=http://mapped.invalid' 'api_key=test-key' \
    'model=other-default' \
    'model_map={"claude-sonnet-5-5":"gpt-6.1-sol","plain-alias":"gpt-6.1-sol","bad-alias":"unavailable"}' \
    > "$HOME/.config/ccmorph/mapped.conf"
  write_curl_mock 'for a do case "$a" in *http_code*) print -r -- __CCMORPH_STATUS__200; exit 0 ;; esac; done
print -r -- '\''{"has_more":false,"data":[{"id":"gpt-6.1-sol"},{"id":"other-default"}]}'\'''
  # Keep the model listing fixture separate from the reachability headers.
  make_fake_curl_reach 200
  source "$CCMORPH_SOURCE"

  transcript="$HOME/.claude/projects/project/$session_id.jsonl"
  mkdir -p "${transcript:h}"
  export CLAUDE_CODE_SESSION_ID="$session_id" CCMORPH_RELAY_ID="$relay_id"
  local rc=0 requested out actual expected
  for requested in claude-sonnet-5-5 'plain-alias[1m]' bad-alias unmapped-alias; do
    printf '%s\n' \
      "{\"type\":\"assistant\",\"isSidechain\":false,\"effort\":\"high\",\"message\":{\"role\":\"assistant\",\"model\":\"$requested\",\"content\":[]}}" \
      > "$transcript"
    : > "$CCMORPH_TEST_LOG"
    out=$(_ccm_launch -a mapped --resume "$session_id" 2>&1) || rc=1
    actual="$(<"$CCMORPH_TEST_LOG")"
    case "$requested" in
      claude-sonnet-5-5|'plain-alias[1m]')
        assert_contains "$actual" "MODEL_ENV=$requested" \
          "resume must retain the mapped identity $requested, not the profile default" || rc=1
        assert_not_contains "$out" 'is not served by mapped' \
          "a served mapped target must not produce a false resume rejection for $requested" || rc=1
        expected=$'profile=mapped\nsession=mapped-resume\n'"model=$requested"$'\neffort=high'
        ;;
      *)
        assert_contains "$actual" 'MODEL_ENV=other-default' \
          "resume must retain the fallback for an unavailable target or unmapped id: $requested" || rc=1
        assert_contains "$out" "$requested is not served by mapped" \
          "resume must still diagnose an unavailable target or unmapped id: $requested" || rc=1
        expected=$'profile=mapped\nsession=mapped-resume\neffort=high'
        ;;
    esac
    out=$(hop_as_claude mapped 2>&1) || rc=1
    actual="$(<"$HOME/.config/ccmorph/.reswitch.$relay_id")"
    if [[ "$actual" != "$expected" ]]; then
      print -u2 -- "hop must validate the target but preserve requested identity $requested; actual: ${(qqq)actual}"
      rc=1
    fi
    case "$requested" in
      claude-sonnet-5-5|'plain-alias[1m]')
        assert_not_contains "$out" 'is not served by mapped' 'a healthy mapped hop must not be rejected' || rc=1 ;;
      *) assert_contains "$out" "$requested is not served by mapped" 'an unavailable mapped hop must retain its diagnosis' || rc=1 ;;
    esac
  done

  : > "$CCMORPH_TEST_LOG"
  out=$(_ccm_launch -a mapped --resume "$session_id" --model claude-sonnet-5-5 --effort low 2>&1) || rc=1
  actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" $'ARG\t--resume\tmapped-resume\t--model\tclaude-sonnet-5-5\t--effort\tlow' \
    'explicit model and effort flags must remain untouched during mapped resume' || rc=1
  assert_not_contains "$out" 'is not served by mapped' 'explicit model must bypass carried-model rejection' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_a_hop_reads_the_catalogue_afresh() {
  # One /v1/models answer per pass. The zsh driver re-sourced ccmorph.sh between
  # hops, which reset _ccm_models_memo; a launcher that keeps one memo across
  # passes serves the first pass's catalogue to every later picker.
  local test_home rc=0 projected
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # gw and next share the endpoint and key, so one memo entry covers both.
  printf '%s\n' 'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' 'model=alpha-chat' \
    > "$HOME/.config/ccmorph/gw.conf"
  printf '%s\n' 'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' 'model=alpha-chat' \
    > "$HOME/.config/ccmorph/next.conf"
  mkdir -p "$HOME/.config/ccmorph/profiles/gw" "$HOME/.config/ccmorph/profiles/next"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/.claude.json"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/next/.claude.json"
  # The picker asks the endpoint for what it serves; the catalogue changes between
  # the two passes, as a gateway's can.
  print -r -- '{"object":"list","data":[{"id":"alpha-chat","capabilities":{"chat_completion":true}}]}' \
    > "$HOME/catalogue.json"
  print -r -- '{"object":"list","data":[{"id":"beta-chat","capabilities":{"chat_completion":true}}]}' \
    > "$HOME/catalogue.next"
  printf '%s\n' '#!/bin/sh' \
    'for a do case "$a" in *http_code*) printf 200; exit 0 ;; esac; done' \
    'cat "$HOME/catalogue.json"' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  # Claude Code stands in as a script: it swaps the catalogue, queues the switch
  # to next, and exits so the launcher resumes the session.
  printf '%s\n' '#!/bin/sh' \
    'if [ ! -f "$HOME/hopped" ]; then' \
    '  : > "$HOME/hopped"' \
    '  cp "$HOME/catalogue.next" "$HOME/catalogue.json"' \
    '  printf "profile=next\nsession=catalogue-session\n" > "$HOME/.config/ccmorph/.reswitch.$CCMORPH_RELAY_ID"' \
    'fi' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  source "$CCMORPH_SOURCE"

  _ccm_launch -a gw >/dev/null 2>&1 || rc=1
  projected="$(jq -c .modelPicker "$HOME/.config/ccmorph/profiles/next/settings.json")"
  [[ "$projected" == *beta-chat* ]] || {
    print -u2 -- "the second pass must read the catalogue afresh, projected: ${(qqq)projected}"
    rc=1
  }
  [[ "$projected" != *alpha-chat* ]] || {
    print -u2 -- "the first pass's catalogue must not reach the next hop: ${(qqq)projected}"
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

# Runs `ccmorph hop ...` the way Claude Code does: a python process stands in for
# Claude Code (a child of this shell, the relay) and runs hop in a shell of its
# own. Prints hop's output; leaves "ended" in $HOME/claude-ended when hop ended it.
hop_as_claude() {
  python3 -c '
import signal, subprocess, sys
signal.signal(signal.SIGTERM, lambda *_: open(sys.argv[1], "w").write("ended"))
sys.exit(subprocess.call(["zsh", "-c", "source \"$1\"; shift; NO_COLOR=1 ccmorph hop \"$@\"", "zsh", *sys.argv[2:]]))
' "$HOME/claude-ended" "$CCMORPH_SOURCE" "$@"
}

# A stand-in Claude Code for a session the Go core launches: it records its argv
# and config dir, hops once (with $CCMORPH_TEST_HOP_ARGS) on its first run, and
# then dies the way a session ended by hop does -- on the TERM hop sends it. It
# must be python, not a shell: hop-target skips shells in the ancestry. A session
# that ends -- on hop's TERM, or on its own -- records its id the way ccmorph's
# SessionEnd hook does (#285); `--help` starts no session, so it records nothing.
install_hopping_claude() {
  export CCMORPH_TEST_SOURCE="$CCMORPH_SOURCE"
  export CCMORPH_TEST_HOP_ARGS="$*"
  export CCMORPH_TEST_TESTS_DIR="$REPO_ROOT/tests"
  printf '%s\n' \
    '#!/usr/bin/env python3' \
    'import os, signal, subprocess, sys, time' \
    'sys.path.insert(0, os.environ["CCMORPH_TEST_TESTS_DIR"])' \
    'from support import HANG_TIMEOUT' \
    'argv = sys.argv[1:]' \
    'def record_end():' \
    '    open(os.path.join(os.environ.get("TMPDIR", "/tmp"), "ccmorph-session-end.%d" % os.getpid()), "w").write("hop-session")' \
    'with open(os.environ["CCMORPH_TEST_LOG"], "a") as log:' \
    '    log.write("ARG\t" + "\t".join(argv) + "\n")' \
    '    log.write("CFG=" + os.path.basename(os.environ.get("CLAUDE_CONFIG_DIR", "")) + "\n")' \
    '    log.write("PROFILE=" + os.environ.get("CCMORPH_PROFILE", "<unset>") + "\n")' \
    'if "--help" in argv:' \
    '    sys.exit(0)' \
    'signal.pthread_sigmask(signal.SIG_BLOCK, {signal.SIGTERM})' \
    'hopped = os.path.join(os.environ["HOME"], "hopped")' \
    'if os.path.exists(hopped):' \
    '    record_end()' \
    '    sys.exit(0)' \
    'open(hopped, "w").close()' \
    'next_catalogue = os.path.join(os.environ["HOME"], "catalogue.next")' \
    'if os.path.exists(next_catalogue):' \
    '    os.replace(next_catalogue, os.path.join(os.environ["HOME"], "catalogue.json"))' \
    'env = dict(os.environ, CLAUDE_CODE_SESSION_ID="hop-session", NO_COLOR="1")' \
    'ran = subprocess.run(["zsh", "-c", "source \"$1\"; shift; ccmorph hop \"$@\"", "zsh",' \
    '                      os.environ["CCMORPH_TEST_SOURCE"],' \
    '                      *os.environ["CCMORPH_TEST_HOP_ARGS"].split()], env=env, timeout=HANG_TIMEOUT)' \
    'def ended(*_):' \
    '    record_end()' \
    '    with open(os.environ["CCMORPH_TEST_LOG"], "a") as log:' \
    '        log.write("TERM\n")' \
    '    os._exit(143)' \
    'signal.signal(signal.SIGTERM, ended)' \
    'signal.pthread_sigmask(signal.SIG_UNBLOCK, {signal.SIGTERM})' \
    'time.sleep(HANG_TIMEOUT)' \
    'with open(os.environ["CCMORPH_TEST_LOG"], "a") as log:' \
    '    log.write("NO-TERM\n")' \
    'sys.exit(ran.returncode or 0)' \
    > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
}

# The record Claude Code writes with a session's first message: the identity a
# --resume looks for. A relay only resumes a session that has one (#288), so a
# test that means "a session with history" seeds its transcript.
seed_session_transcript() {
  mkdir -p "$HOME/.claude/projects/p"
  printf '{"type":"user","sessionId":"%s","uuid":"seed-1","timestamp":"2026-01-01T00:00:00.000Z","isSidechain":false,"message":{"role":"user","content":"%s"}}\n' \
    "$1" "$2" > "$HOME/.claude/projects/p/$1.jsonl"
}

test_hop_inside_a_core_launch_resumes_on_the_target() {
  # The whole path a user runs: `ccmorph run`, a hop from inside the session, and
  # the relay resuming it on the target profile. It fails when hop-target picks the
  # core launcher: TERM then reads as a forwarded signal, the queued switch is
  # deleted and the session exits 143 without resuming.
  local test_home out st rc=0
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' 'type=proxy' 'base_url=http://target.invalid' 'api_key=target-key' 'model=target-model' \
    > "$HOME/.config/ccmorph/target.conf"
  # The resume this test asserts needs a conversation to resume.
  seed_session_transcript hop-session 'spoken before the hop'
  source "$CCMORPH_SOURCE"
  install_hopping_claude target

  out=$(_ccm_launch -a proxy 2>&1); st=$?

  [[ "$st" == 0 ]] || { print -u2 -- "the launch must end on the target's own exit, got $st"; rc=1 }
  [[ "$out" == *'resuming as target'* ]] || {
    print -u2 -- "hop must resume the session on the target profile: ${(qqq)out}"
    rc=1
  }
  local log="$(<"$CCMORPH_TEST_LOG")"
  [[ "$(print -r -- "$log" | grep -c '^TERM$')" == 1 ]] || {
    print -u2 -- "hop must end Claude Code, not the launcher: ${(qqq)log}"
    rc=1
  }
  local -a lines=("${(@f)log}")
  local resumes=0 line
  for line in "${lines[@]}"; do
    [[ "$line" == $'ARG\t--resume\thop-session' ]] && (( resumes += 1 ))
  done
  (( resumes == 1 )) || {
    print -u2 -- "the session must resume once, by id: ${(qqq)log}"
    rc=1
  }
  [[ "$(print -r -- "$log" | grep -c '^CFG=target$')" == 1 ]] || {
    print -u2 -- "the resumed session must run on the target profile: ${(qqq)log}"
    rc=1
  }
  # After the hop the session ended on the target, so the resume command the
  # launcher prints must name the target, not the profile it started on (#285).
  [[ "$out" == *'ccmorph run target --resume hop-session'* ]] || {
    print -u2 -- "an ended session must name the command that resumes it on the profile it ended on: ${(qqq)out}"
    rc=1
  }
  [[ "$(print -r -- "$log" | grep -c '^PROFILE=target$')" == 1 ]] || {
    print -u2 -- "the resumed session must name the target in CCMORPH_PROFILE: ${(qqq)log}"
    rc=1
  }
  [[ "$(print -r -- "$log" | grep -c '^PROFILE=<unset>$')" == 0 ]] || {
    print -u2 -- "a session must never run without a profile name: ${(qqq)log}"
    rc=1
  }
  local -a left=("$HOME"/.config/ccmorph/.reswitch.*(N))
  (( ${#left} == 0 )) || {
    print -u2 -- 'the switch request must be consumed, not left behind'
    rc=1
  }
  unset CCMORPH_TEST_SOURCE CCMORPH_TEST_HOP_ARGS CCMORPH_TEST_TESTS_DIR
  rm -rf "$test_home"
  return $rc
}

test_hop_failure_names_the_way_back_to_the_source_profile() {
  # A target that answers the pre-close check can still fail once the session it
  # replaced is gone: its adapter dies before readiness. The terminal must then
  # carry the exact command that resumes the conversation where it still lives.
  local test_home out st rc=0
  test_home=$(mktemp -d)
  setup_home "$test_home"
  seed_session_transcript hop-session 'spoken before the hop'
  printf '%s\n' 'type=proxy' 'base_url=http://dead.invalid' 'api_key=dead-key' 'model=dead-model' \
    > "$HOME/.config/ccmorph/dead.conf"
  # The route answers the pre-close probe (the default curl stub), but only the
  # target's adapter dies before readiness; the source's keeps working.
  write_fake_adapter \
    '[ "$1" = dead ] && exit 1' \
    'echo "NATIVE=1"' \
    'trap "exit 0" TERM INT'
  source "$CCMORPH_SOURCE"
  install_hopping_claude dead

  out=$(_ccm_launch -a proxy 2>&1); st=$?

  [[ "$st" != 0 ]] || { print -u2 -- "a switch whose target cannot start must fail: ${(qqq)out}"; rc=1 }
  [[ "$out" == *'resuming as dead'* ]] || {
    print -u2 -- "the relay must still run the target pass: ${(qqq)out}"
    rc=1
  }
  [[ "$out" == *'ccmorph run proxy --resume hop-session'* ]] || {
    print -u2 -- "the failure must name the way back to the source session: ${(qqq)out}"
    rc=1
  }
  local log="$(<"$CCMORPH_TEST_LOG")"
  [[ "$(print -r -- "$log" | grep -c '^TERM$')" == 1 ]] || {
    print -u2 -- "the hop itself must still end Claude Code once: ${(qqq)log}"
    rc=1
  }
  unset CCMORPH_TEST_SOURCE CCMORPH_TEST_HOP_ARGS CCMORPH_TEST_TESTS_DIR
  rm -rf "$test_home"
  return $rc
}

test_an_ended_session_prints_the_command_that_resumes_it() {
  # #285: Claude Code's exit line suggests a bare `claude --resume <id>`, which
  # reopens the default config folder instead of the profile the session ran
  # on. The launcher must answer it with the command that resumes the session
  # on that profile -- and a print run, whose output a script captures, must
  # stay clean.
  local test_home rc=0 out
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # The stand-in Claude Code ends an attended session the way ccmorph's
  # SessionEnd hook does: the session id in a pid-keyed TMPDIR file. A print
  # run records nothing, so captured output carries no resume line.
  printf '%s\n' \
    '#!/bin/sh' \
    '{' \
    '  printf "ARG"' \
    '  for arg do printf "\t%s" "$arg"; done' \
    '  printf "\n"' \
    '  attended=1' \
    '  for arg do case "$arg" in -p|--print) attended=0 ;; esac; done' \
    '  if [ "$attended" = 1 ]; then' \
    '    printf %s ended-session > "${TMPDIR:-/tmp}/ccmorph-session-end.$$"' \
    '  fi' \
    '} >> "$CCMORPH_TEST_LOG"' \
    'exit 0' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  source "$CCMORPH_SOURCE"

  out=$(_ccm_launch -a proxy 2>&1) || rc=1
  assert_contains "$out" 'ccmorph run proxy --resume ended-session' \
    'an ended session must name the command that resumes it on its profile' || rc=1
  out=$(_ccm_launch -a proxy -p x 2>&1) || rc=1
  assert_not_contains "$out" 'ccmorph run proxy --resume' \
    'a print run must not put a resume line in captured output' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_a_session_with_no_conversation_ends_without_a_resume_command_issue_359() {
  # A session closed before its first message wrote no conversation, so the
  # command that resumes it fails with Claude Code's own "No conversation found"
  # -- and the failed run used to print the same command again (#359). The
  # launcher knows the difference from the transcript Claude Code names to its
  # SessionEnd hook.
  local test_home rc=0 out st
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # The stand-in Claude Code ends an attended session the way ccmorph's
  # SessionEnd hook does -- the id in a pid-keyed TMPDIR file, Claude Code's
  # JSON input beside it -- and answers --resume the way Claude Code does: the
  # conversation comes back when a transcript holds it, its own error and exit
  # 1 when none does, and the hook still records that id.
  printf '%s\n' \
    '#!/bin/sh' \
    'attended=1 resume= prev=' \
    'for arg do' \
    '  case "$arg" in -p|--print) attended=0 ;; esac' \
    '  [ "$prev" = --resume ] && resume=$arg' \
    '  prev=$arg' \
    'done' \
    '{' \
    '  printf "ARG"' \
    '  for arg do printf "\t%s" "$arg"; done' \
    '  printf "\n"' \
    '} >> "$CCMORPH_TEST_LOG"' \
    'sid=${CCMORPH_TEST_SESSION_ID:-ended-session}' \
    'if [ -n "$resume" ]; then' \
    '  sid=$resume' \
    '  if [ ! -f "$HOME/.claude/projects/p/$resume.jsonl" ]; then' \
    '    echo "No conversation found with session ID: $resume" >&2' \
    '    st=1' \
    '  fi' \
    'fi' \
    'if [ "$attended" = 1 ]; then' \
    '  f="${TMPDIR:-/tmp}/ccmorph-session-end.$$"' \
    '  printf "{\"session_id\":\"%s\",\"transcript_path\":\"%s\",\"hook_event_name\":\"SessionEnd\"}" "$sid" "$HOME/.claude/projects/p/$sid.jsonl" > "$f.json"' \
    '  printf %s "$sid" > "$f"' \
    'fi' \
    'exit ${st:-0}' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  source "$CCMORPH_SOURCE"

  # A session that spoke keeps its line, and the command it names resumes it.
  # The reach probe's progress line is the loaded host's clock, not this
  # test's subject: the shared advisory filter drops exactly that line from
  # every captured launch output (#891).
  seed_session_transcript spoken-session 'a first message'
  out=$(CCMORPH_TEST_SESSION_ID=spoken-session _ccm_launch -a proxy 2>&1) || rc=1
  out="$(strip_readiness_advisories "$out")"
  assert_contains "$out" 'ccmorph run proxy --resume spoken-session' \
    'a session with a message must name the command that resumes it' || rc=1
  out=$(_ccm_launch -a proxy --resume spoken-session 2>&1) || rc=1
  out="$(strip_readiness_advisories "$out")"
  assert_contains "$out" 'ccmorph run proxy --resume spoken-session' \
    'the resumed session must again name the command that resumes it' || rc=1
  # A session closed before any message: nothing was saved, so no command.
  out=$(CCMORPH_TEST_SESSION_ID=quiet-session _ccm_launch -a proxy 2>&1) || rc=1
  out="$(strip_readiness_advisories "$out")"
  assert_not_contains "$out" 'ccmorph run proxy --resume' \
    'a session closed before its first message must not offer a resume command' || rc=1
  # A resume of an id that does not exist ends with Claude Code's error and
  # its status, and no new command.
  out=$(_ccm_launch -a proxy --resume ghost-session 2>&1); st=$?
  out="$(strip_readiness_advisories "$out")"
  [[ "$st" != 0 ]] || { print -u2 -- "Claude Code's own failure must keep its exit status: ${(qqq)out}"; rc=1 }
  assert_contains "$out" 'No conversation found with session ID: ghost-session' \
    'the failed resume must end with the error Claude Code printed' || rc=1
  assert_not_contains "$out" 'ccmorph run proxy --resume' \
    'a failed resume must not offer the same command again' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_hop_before_the_first_message_starts_a_new_conversation_issue_288() {
  # Before the first message Claude Code has written no transcript for the
  # session, so handing its id to --resume ended the hop at Claude Code's own
  # "No conversation found" and left the person at the shell (#288). The relay
  # must start the target profile on a new conversation instead, and say so in
  # one line -- with no resume and no cache notice, for nothing is carried.
  local test_home out st rc=0
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' 'type=proxy' 'base_url=http://target.invalid' 'api_key=target-key' 'model=target-model' \
    > "$HOME/.config/ccmorph/target.conf"
  source "$CCMORPH_SOURCE"
  install_hopping_claude target

  out=$(_ccm_launch -a proxy 2>&1); st=$?

  [[ "$st" == 0 ]] || { print -u2 -- "the launch must end on the target's own exit, got $st"; rc=1 }
  [[ "$out" == *'starting a new conversation as target'* ]] || {
    print -u2 -- "a hop with no conversation must start one on the target: ${(qqq)out}"
    rc=1
  }
  [[ "$out" != *'resuming as'* ]] || {
    print -u2 -- "nothing was resumed, so the resume line must not print: ${(qqq)out}"
    rc=1
  }
  [[ "$out" != *'Switching accounts or backends'* ]] || {
    print -u2 -- "with no conversation to carry the cache notice must not print: ${(qqq)out}"
    rc=1
  }
  local log="$(<"$CCMORPH_TEST_LOG")"
  [[ "$(print -r -- "$log" | grep -c '^TERM$')" == 1 ]] || {
    print -u2 -- "hop must end Claude Code, not the launcher: ${(qqq)log}"
    rc=1
  }
  [[ "$log" != *--resume* ]] || {
    print -u2 -- "a session with no conversation must not be passed to --resume: ${(qqq)log}"
    rc=1
  }
  [[ "$(print -r -- "$log" | grep -c '^CFG=target$')" == 1 ]] || {
    print -u2 -- "the new conversation must run on the target profile: ${(qqq)log}"
    rc=1
  }
  local -a left=("$HOME"/.config/ccmorph/.reswitch.*(N))
  (( ${#left} == 0 )) || {
    print -u2 -- 'the switch request must be consumed, not left behind'
    rc=1
  }
  unset CCMORPH_TEST_SOURCE CCMORPH_TEST_HOP_ARGS CCMORPH_TEST_TESTS_DIR
  rm -rf "$test_home"
  return $rc
}

test_failed_switch_with_no_conversation_does_not_offer_a_resume_issue_288() {
  # A hop before the first message starts the target on a new conversation. If that
  # target cannot start, the way back must not tell the person to --resume an id
  # with no conversation: that ends at Claude Code's own "No conversation found".
  local test_home out st rc=0
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' 'type=proxy' 'base_url=http://dead.invalid' 'api_key=dead-key' 'model=dead-model' \
    > "$HOME/.config/ccmorph/dead.conf"
  write_fake_adapter \
    '[ "$1" = dead ] && exit 1' \
    'echo "NATIVE=1"' \
    'trap "exit 0" TERM INT'
  source "$CCMORPH_SOURCE"
  install_hopping_claude dead

  out=$(_ccm_launch -a proxy 2>&1); st=$?

  [[ "$st" != 0 ]] || { print -u2 -- "a switch whose target cannot start must fail: ${(qqq)out}"; rc=1 }
  [[ "$out" == *'starting a new conversation as dead'* ]] || {
    print -u2 -- "the relay must start the target on a new conversation: ${(qqq)out}"
    rc=1
  }
  [[ "$out" == *'adapter exited before readiness'* ]] || {
    print -u2 -- "the failure must still name its cause: ${(qqq)out}"
    rc=1
  }
  [[ "$out" != *--resume* ]] || {
    print -u2 -- "no conversation exists to resume, so none may be offered: ${(qqq)out}"
    rc=1
  }
  unset CCMORPH_TEST_SOURCE CCMORPH_TEST_HOP_ARGS CCMORPH_TEST_TESTS_DIR
  rm -rf "$test_home"
  return $rc
}

test_hop_relays_model_and_effort() {
  local test_home
  local relay_id="$$.test"
  local relay_file
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"

  export CLAUDE_CODE_SESSION_ID='relay-session'
  export CCMORPH_RELAY_ID="$relay_id"
  mkdir -p "$HOME/.claude/projects/project"
  printf '%s\n' \
    '{"type":"assistant","isSidechain":false,"effort":"high","message":{"role":"assistant","model":"source-model-xhigh","content":[]}}' \
    > "$HOME/.claude/projects/project/relay-session.jsonl"

  local hop_output
  local NO_COLOR=1
  hop_output=$(hop_as_claude proxy) || {
    rm -rf "$test_home"
    return 1
  }

  relay_file="$HOME/.config/ccmorph/.reswitch.$relay_id"
  local actual="$(<"$relay_file")"
  local expected=$'profile=proxy\nsession=relay-session\nmodel=source-model-xhigh\neffort=high'
  local rc=0
  [[ "$hop_output" == 'Switching → proxy' && "$(<"$HOME/claude-ended")" == ended ]] || {
    print -u2 -- "hop must end the session it runs in: ${(qqq)hop_output}"
    rc=1
  }
  if [[ "$actual" != "$expected" ]]; then
    print -u2 -- \
      "relay must carry the current model and effort\n  expected: ${(qqq)expected}\n  actual: ${(qqq)actual}"
    rc=1
  fi
  rm -rf "$test_home"
  return $rc
}

test_hop_refuses_to_end_the_session_when_the_target_cannot_start() {
  # The promise a hop owes the session it is about to end: check first that the
  # target can start, and when it cannot, say so in the same session -- plain
  # words for the cause, doctor for the fix -- and end nothing. A native target
  # has no gateway listing to read; its launch now asks Anthropic about the key
  # before a session opens (#255), so the hop must ask before it ends one too.
  local test_home out st rc=0
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' 'type=proxy' 'base_url=http://dead.invalid' 'api_key=dead-key' \
    > "$HOME/.config/ccmorph/dead.conf"
  write_apikey_conf anth 'api_key=dead-key'
  source "$CCMORPH_SOURCE"

  local relay_id="$$.dead" cause target
  for cause in no-answer rejected-key native-rejected; do
    rm -f "$HOME/claude-ended"
    target=dead
    case "$cause" in
    no-answer)
      printf '%s\n' '#!/bin/sh' 'exit 1' > "$HOME/bin/curl"
      ;;
    *)
      if [[ "$cause" == native-rejected ]]; then target=anth; fi
      # The gateway arm reads the completed 401 header block. The native
      # arm reads the status marker.
      printf '%s\n' '#!/bin/sh' \
        'for arg do [ "$arg" = "-w" ] && { printf "__CCMORPH_STATUS__401"; exit 0; }; done' \
        'for a do [ "$a" = -D ] && { printf "HTTP/1.1 401 Unauthorized\r\n\r\n"; exit 22; }; done' \
        'exit 1' > "$HOME/bin/curl"
      ;;
    esac
    chmod +x "$HOME/bin/curl"
    export CLAUDE_CODE_SESSION_ID='dead-session' CCMORPH_RELAY_ID="$relay_id"

    out=$(hop_as_claude "$target" 2>&1); st=$?

    [[ "$st" != 0 ]] || { print -u2 -- "[$cause] hop must refuse, got 0: ${(qqq)out}"; rc=1 }
    [[ "$out" == *'This session keeps running.'* ]] || {
      print -u2 -- "[$cause] hop must say the session survives: ${(qqq)out}"
      rc=1
    }
    [[ "$out" == *"ccmorph doctor $target"* ]] || {
      print -u2 -- "[$cause] hop must point at doctor: ${(qqq)out}"
      rc=1
    }
    [[ ! -e "$HOME/claude-ended" ]] || { print -u2 -- "[$cause] hop must not end the session"; rc=1 }
    [[ ! -e "$HOME/.config/ccmorph/.reswitch.$relay_id" ]] || { print -u2 -- "[$cause] hop must queue nothing"; rc=1 }
    [[ "$out" != *'Switching'* ]] || { print -u2 -- "[$cause] hop must not announce a switch: ${(qqq)out}"; rc=1 }
    # #380: the refusal reads top to bottom -- the reason first, then the
    # session's survival, then the command that checks the route, each said
    # once -- and a target that was never launched is not told to watch for a
    # first-launch key question no new session will ask.
    local -a rlines
    local keeps=0 line=''
    rlines=("${(f)out}")
    for line in "${rlines[@]}"; do
      [[ "$line" == *'This session keeps running.' ]] && (( keeps++ ))
    done
    [[ "${rlines[1]}" == "ccmorph: not switching to '$target': "* ]] || {
      print -u2 -- "[$cause] the refusal's first line must be its reason: ${(qqq)out}"
      rc=1
    }
    (( keeps == 1 )) || {
      print -u2 -- "[$cause] the session's survival must be said once, said $keeps times: ${(qqq)out}"
      rc=1
    }
    [[ "$out" == *'This session keeps running.'$'\n''  Check the route: ccmorph doctor '* ]] || {
      print -u2 -- "[$cause] the survival must come before the route check: ${(qqq)out}"
      rc=1
    }
    [[ "$out" != *'Do you want to use this API key'* ]] || {
      print -u2 -- "[$cause] a refused hop must not mention the first-launch key question: ${(qqq)out}"
      rc=1
    }
    case "$cause" in
    no-answer)
      [[ "$out" == *'the endpoint http://dead.invalid did not answer'* ]] || {
        print -u2 -- "[no-answer] the cause must be plain words: ${(qqq)out}"
        rc=1
      }
      ;;
    rejected-key)
      [[ "$out" == *'the endpoint rejected the API key (HTTP 401)'* ]] || {
        print -u2 -- "[rejected-key] the cause must be plain words: ${(qqq)out}"
        rc=1
      }
      ;;
    native-rejected)
      [[ "$out" == *'Anthropic rejected the API key (HTTP 401)'* ]] || {
        print -u2 -- "[native-rejected] the cause must be plain words: ${(qqq)out}"
        rc=1
      }
      ;;
    esac
  done
  unset CLAUDE_CODE_SESSION_ID CCMORPH_RELAY_ID
  rm -rf "$test_home"
  return $rc
}

# The status probe succeeds for both arms. The reachability probe stays
# silent in the dead arm and waits for the release file in the slow arm.
write_hop_gate_curl() {
  cat > "$HOME/bin/curl" <<'CURL'
#!/bin/sh
url='' shape=body
[ "$1" = -K ] && cat >/dev/null
for a in "$@"; do
  case $a in
    *http_code*) shape=status ;;
    -D) shape=reach ;;
    http://*|https://*) url=$a ;;
  esac
done
reach_200() { printf 'HTTP/1.1 200 OK\r\ncontent-type: application/json\r\n\r\n'; exit 0; }
case $url in
  *silent.invalid*)
    case $shape in
      status) printf '__CCMORPH_STATUS__200'; exit 0 ;;
      reach)
        n=$(cat "$CCMORPH_TEST_GATE_DIR/reach" 2>/dev/null || echo 0)
        n=$((n + 1)); echo "$n" > "$CCMORPH_TEST_GATE_DIR/reach"
        [ "${CCMORPH_TEST_GATE}" = dead ] && exec sleep 30
        [ "$n" -gt 1 ] && reach_200
        i=0
        while [ ! -e "$CCMORPH_TEST_GATE_DIR/release" ] && [ "$i" -lt 600 ]; do
          i=$((i + 1)); sleep 0.01
        done
        printf 'HTTP/1.1 200 OK\r\n'
        awk 'BEGIN {for (i=0; i<90; i++) printf "X-Padding: %1000s\r\n", "x"}'
        printf '\r\n'; exit 0 ;;
    esac
    printf '%s' '{"object":"list","data":[{"id":"target-model"}]}'; exit 0 ;;
esac
case $shape in
  status) printf '__CCMORPH_STATUS__200'; exit 0 ;;
  reach) reach_200 ;;
esac
printf '%s' '{"object":"list","data":[{"id":"target-model"},{"id":"bootstrap-model"}]}'; exit 0
CURL
  chmod +x "$HOME/bin/curl"
  warm_curl_stub
}

# Seed a conversation and a model the destination lists so the successful
# hop can verify both are carried.
hop_gate_setup() { # $1: dead | slow
  printf '%s\n' 'type=apikey' 'base_url=http://silent.invalid' 'api_key=silent-key' 'model=target-model' \
    > "$HOME/.config/ccmorph/silent.conf"
  seed_session_transcript hop-session 'spoken before the hop'
  printf '%s\n' \
    '{"type":"assistant","isSidechain":false,"effort":"high","message":{"role":"assistant","model":"target-model","content":[]}}' \
    >> "$HOME/.claude/projects/p/hop-session.jsonl"
  export CCMORPH_TEST_GATE="$1" CCMORPH_TEST_GATE_DIR="$HOME/gate"
  mkdir -p "$CCMORPH_TEST_GATE_DIR"
  # The wait is the subject, so it is the short one: 3 s to answer, a progress
  # line after a fifth of a second. Never a longer wait than the product allows.
  export CCMORPH_REACH_BOUND=3 CCMORPH_REACH_PROGRESS=0.2
  write_hop_gate_curl
}

# The stand-in invokes /ccmorph:hop with
# TERM blocked while hop runs and only logged once it is unblocked, so a TERM
# cannot race what the test reads afterwards. Its own report is written before
# it ends anything: its pid, hop's exit status, and whether a switch request
# exists at the moment hop returns — then it waits for the TERM a cutover sends
# or the release file the slow arm writes. hop's output goes to $HOME/hop.out,
# apart from what the launcher prints later: a session that ends on its own is
# still owed its resume line, and that line is not a hop refusal.
install_hop_gate_claude() { # $@: the arguments for `ccmorph hop`
  export CCMORPH_TEST_SOURCE="$CCMORPH_SOURCE"
  export CCMORPH_TEST_HOP_ARGS="$*"
  export CCMORPH_TEST_TESTS_DIR="$REPO_ROOT/tests"
  cat > "$HOME/bin/claude" <<'PY'
#!/usr/bin/env python3
import os, signal, subprocess, sys, time
sys.path.insert(0, os.environ["CCMORPH_TEST_TESTS_DIR"])
from support import HANG_TIMEOUT
home, log = os.environ["HOME"], os.environ["CCMORPH_TEST_LOG"]
def line(text):
    with open(log, "a") as handle:
        handle.write(text + "\n")
argv = sys.argv[1:]
if "--help" in argv:
    sys.exit(0)
line("SELF %d" % os.getpid())
line("ARG\t" + "\t".join(argv))
line("CFG=" + os.path.basename(os.environ.get("CLAUDE_CONFIG_DIR", "")))
line("PROFILE=" + os.environ.get("CCMORPH_PROFILE", "<unset>"))
hopped = os.path.join(home, "hopped")
if os.path.exists(hopped):
    sys.exit(0)  # the pass that resumed the conversation: it only records its argv
open(hopped, "w").close()
signal.pthread_sigmask(signal.SIG_BLOCK, {signal.SIGTERM})
env = dict(os.environ, CLAUDE_CODE_SESSION_ID="hop-session", NO_COLOR="1")
with open(os.path.join(home, "hop.out"), "wb") as out:
    ran = subprocess.run(["zsh", "-c", 'source "$1"; shift; ccmorph hop "$@"', "zsh",
                          os.environ["CCMORPH_TEST_SOURCE"],
                          *os.environ["CCMORPH_TEST_HOP_ARGS"].split()],
                         env=env, stdout=out, stderr=subprocess.STDOUT, timeout=HANG_TIMEOUT)
state = os.path.join(home, ".config/ccmorph")
queued = any(f.startswith(".reswitch.") for f in os.listdir(state))
line("HOP %d" % ran.returncode)
line("RELAY " + ("yes" if queued else "no"))
line("CONT %d" % os.getpid())
def ended(*_):
    line("TERM")
    os._exit(143)
signal.signal(signal.SIGTERM, ended)
signal.pthread_sigmask(signal.SIG_UNBLOCK, {signal.SIGTERM})
release = os.path.join(home, "release")
for _ in range(int(HANG_TIMEOUT * 20)):
    if os.path.exists(release):
        sys.exit(0)  # the session ends on its own, the way /exit ends one
    time.sleep(0.05)
line("NO-TERM")
sys.exit(0)
PY
  chmod +x "$HOME/bin/claude"
}

# One pass at the stand-in's report, as one space-separated line the caller
# splits: the pid it started as and the pid still running when hop returned,
# hop's exit status, whether a switch request existed then, the TERMs and target
# invocations it counted, and how many times the destination's own request was
# made. $1 is the log.
hop_gate_read() {
  local -a lines=("${(@f)1}")
  local self='' cont='' hopst='' relay='' line
  local -i nterm=0 ntarget=0 gate=0
  for line in "${lines[@]}"; do
    case "$line" in
      'SELF '*) self="${line#SELF }" ;;
      'CONT '*) cont="${line#CONT }" ;;
      'HOP '*) hopst="${line#HOP }" ;;
      'RELAY '*) relay="${line#RELAY }" ;;
      TERM) (( ++nterm )) ;;
      CFG=silent) (( ++ntarget )) ;;
    esac
  done
  [[ -e "$CCMORPH_TEST_GATE_DIR/reach" ]] && gate="$(<"$CCMORPH_TEST_GATE_DIR/reach")"
  print -- "$self $cont $hopst $relay $nterm $ntarget $gate"
}

test_hop_gh1119_silent_gateway_keeps_source() {
  # Keep the same source process on silence; allow cutover only after a
  # complete response arrives.
  local rc=0 test_home out st line last_arg launcher hopout log
  local -i waited st_status
  local -a left target_arg gate_fields
  local -i nterm ntarget gate
  local self cont hopst relay

  # --- a destination that never answers: the session survives, untouched. ---
  test_home=$(mktemp -d)
  setup_home "$test_home"
  hop_gate_setup dead
  source "$CCMORPH_SOURCE"
  install_hop_gate_claude --slash silent
  : > "$HOME/release" # the stand-in may end itself as soon as it is done reporting
  _ccm_launch -a proxy >"$test_home/launch.out" 2>&1 &
  launcher=$!
  waited=0
  while ! grep -q '^HOP ' "$CCMORPH_TEST_LOG" 2>/dev/null; do
    kill -0 "$launcher" 2>/dev/null || {
      print -u2 -- '[dead] the launch ended before hop came back'; rc=1; break; }
    (( ++waited < CCMORPH_TEST_HANG_TIMEOUT * 10 )) || {
      print -u2 -- '[dead] hop never came back from the destination'; rc=1; break; }
    command sleep 0.1
  done
  wait "$launcher"; st_status=$?
  out="$(<"$test_home/launch.out")"
  hopout="$(<"$HOME/hop.out")"
  log="$(<"$CCMORPH_TEST_LOG")"
  gate_fields=( ${(s: :)$(hop_gate_read "$log")} )
  self="$gate_fields[1]"; cont="$gate_fields[2]"; hopst="$gate_fields[3]"
  relay="$gate_fields[4]"; nterm="$gate_fields[5]"; ntarget="$gate_fields[6]"; gate="$gate_fields[7]"

  # The hop is the one that said no, and it said no about the destination's own
  # request: the record of that request is the proof it was actually asked.
  assert_contains "$hopout" "not switching to 'silent':" \
    '[dead] hop must refuse by name' || rc=1
  assert_contains "$hopout" 'no answer from silent.invalid port 80 after' \
    '[dead] the refusal must name the cause of the destination silence' || rc=1
  assert_contains "$hopout" 'This session keeps running.' \
    '[dead] the refusal must say the session survives' || rc=1
  assert_contains "$hopout" 'ccmorph doctor silent' \
    '[dead] the refusal must point at the one command that checks that route' || rc=1
  assert_contains "$hopout" "connecting to 'silent' (up to 3s, Ctrl-C to cancel)" \
    '[dead] a slow destination must not leave the wait silent' || rc=1
  [[ "$hopout" == *'(up to 3s, Ctrl-C to cancel)'*"not switching to 'silent'"* ]] || {
    print -u2 -- "[dead] the progress line must come before the refusal: ${(qqq)hopout}"; rc=1; }
  [[ "$(grep -c '(up to 3s, Ctrl-C to cancel)' <<< "$hopout")" == 1 ]] || {
    print -u2 -- "[dead] the wait is announced once: ${(qqq)hopout}"; rc=1; }
  [[ "$(grep -c 'This session keeps running.' <<< "$hopout")" == 1 ]] || {
    print -u2 -- "[dead] the survival is said once: ${(qqq)hopout}"; rc=1; }
  [[ "$(grep -c 'Check the route' <<< "$hopout")" == 1 ]] || {
    print -u2 -- "[dead] the route check is named once: ${(qqq)hopout}"; rc=1; }
  [[ "$hopout" != *'Switching'* ]] || {
    print -u2 -- "[dead] a refused hop must not announce a switch: ${(qqq)hopout}"; rc=1; }
  # What the session looks like from the inside, read before the stand-in exited.
  [[ "$hopst" != 0 && -n "$hopst" ]] || {
    print -u2 -- "[dead] hop must answer nonzero, got '${hopst:-<none>}'"; rc=1; }
  [[ -n "$self" && "$self" == "$cont" ]] || {
    print -u2 -- "[dead] the session must still be the same process after the refusal (self='${self}' cont='${cont}')"; rc=1; }
  [[ "$relay" == no ]] || {
    print -u2 -- "[dead] a refused hop must queue no switch request, relay=$relay"; rc=1; }
  (( nterm == 0 )) || {
    print -u2 -- "[dead] a refused hop must end nothing, TERM seen $nterm time(s)"; rc=1; }
  (( ntarget == 0 )) || {
    print -u2 -- "[dead] a refused hop must start no target process, saw $ntarget"; rc=1; }
  (( gate == 1 )) || {
    print -u2 -- "[dead] the destination's own request must be asked exactly once, saw $gate"; rc=1; }
  left=("$HOME"/.config/ccmorph/.reswitch.*(N))
  (( ${#left} == 0 )) || { print -u2 -- '[dead] no switch request may be left behind'; rc=1; }
  # The wrapper never entered the switch, so it prints neither half of a failed
  # one: no resuming line, no undo line, no resume command for a session that
  # was never ended.
  assert_not_contains "$out" 'resuming as silent' \
    '[dead] the relay must never run for a refused hop' || rc=1
  assert_not_contains "$out" 'did not finish' \
    '[dead] a hop that refused has no failed switch to report' || rc=1
  assert_not_contains "$out" 'Resume it there' \
    '[dead] a session that was never ended is offered no way back' || rc=1
  (( st_status == 0 )) || {
    print -u2 -- "[dead] the session must end as one does, not as a failed switch: rc $st_status\n$out"; rc=1; }
  rm -rf "$test_home"

  # --- a destination that answers late: the wait holds, then it lands. ---
  test_home=$(mktemp -d)
  setup_home "$test_home"
  hop_gate_setup slow
  source "$CCMORPH_SOURCE"
  install_hop_gate_claude --slash silent
  _ccm_launch -a proxy >"$test_home/launch.out" 2>&1 &
  launcher=$!
  waited=0
  while ! grep -q '^1$' "$CCMORPH_TEST_GATE_DIR/reach" 2>/dev/null; do
    kill -0 "$launcher" 2>/dev/null || {
      print -u2 -- '[slow] the launch ended before the destination was asked'; rc=1; break; }
    (( ++waited < CCMORPH_TEST_HANG_TIMEOUT * 10 )) || {
      print -u2 -- '[slow] the hop never asked the destination its own question'; rc=1; break; }
    command sleep 0.05
  done
  # The answer is outstanding: the source is still running, nothing is queued,
  # and the session has not been ended. Check those before releasing the answer.
  log="$(<"$CCMORPH_TEST_LOG")"
  [[ "$log" != *$'\nTERM'* ]] || { print -u2 -- '[slow] the session was ended while the answer was outstanding'; rc=1; }
  [[ "$log" != *'HOP '* ]] || {
    print -u2 -- '[slow] hop returned before the destination answered: the wait did not hold'; rc=1; }
  left=("$HOME"/.config/ccmorph/.reswitch.*(N))
  (( ${#left} == 0 )) || { print -u2 -- '[slow] no switch request while the answer is outstanding'; rc=1; }
  kill -0 "$launcher" 2>/dev/null || { print -u2 -- '[slow] the launch ended while the answer was outstanding'; rc=1; }
  : > "$CCMORPH_TEST_GATE_DIR/release"
  : > "$HOME/release"
  wait "$launcher"; st_status=$?
  out="$(<"$test_home/launch.out")"
  hopout="$(<"$HOME/hop.out")"
  log="$(<"$CCMORPH_TEST_LOG")"
  gate_fields=( ${(s: :)$(hop_gate_read "$log")} )
  cont="$gate_fields[2]"; hopst="$gate_fields[3]"; relay="$gate_fields[4]"
  nterm="$gate_fields[5]"; ntarget="$gate_fields[6]"; gate="$gate_fields[7]"

  assert_contains "$hopout" 'Switching' \
    '[slow] a destination that answers must be switched to' || rc=1
  [[ "$hopst" == 0 ]] || { print -u2 -- "[slow] an answering hop must succeed, got '$hopst'"; rc=1; }
  [[ "$relay" == yes ]] || { print -u2 -- '[slow] an answering hop must queue the switch'; rc=1; }
  assert_contains "$out" 'resuming as silent' \
    '[slow] the answered switch must resume on the destination' || rc=1
  (( nterm == 1 )) || { print -u2 -- "[slow] an answered hop ends the session exactly once, saw $nterm"; rc=1; }
  (( ntarget == 1 )) || { print -u2 -- "[slow] the resumed session must start once, saw $ntarget"; rc=1; }
  (( gate == 2 )) || { print -u2 -- "[slow] expect preflight and the unchanged relay launch check, saw $gate request(s)"; rc=1; }
  target_arg=()
  for line in "${(@f)log}"; do
    [[ "$line" == ARG* ]] && target_arg+=("$line")
  done
  last_arg="${target_arg[-1]}"
  assert_contains "$last_arg" $'--resume\thop-session' \
    '[slow] the answered hop must resume the same conversation' || rc=1
  assert_contains "$last_arg" $'--model\ttarget-model' \
    '[slow] the answered hop must carry the model the destination serves' || rc=1
  assert_contains "$last_arg" $'--effort\thigh' \
    '[slow] the answered hop must carry the session effort' || rc=1
  (( st_status == 0 )) || { print -u2 -- "[slow] the resumed session ends its own run: rc $st_status\n$out"; rc=1; }
  unset CCMORPH_TEST_SOURCE CCMORPH_TEST_HOP_ARGS CCMORPH_TEST_TESTS_DIR
  unset CCMORPH_TEST_GATE CCMORPH_TEST_GATE_DIR CCMORPH_REACH_BOUND CCMORPH_REACH_PROGRESS
  rm -rf "$test_home"
  return $rc
}

test_hop_refuses_a_key_claude_code_was_told_to_refuse() {
  # A key Claude Code was told to refuse stops the target's own launch before
  # any request (#236), so the hop refuses too, before it ends anything: the
  # reason in the launch's own words first, the session's survival said once,
  # and the one command that records a new answer. The route is healthy, so
  # doctor is not named, and no hint about the first-launch question appears --
  # the stored No answer already settled it (#380).
  local test_home out st rc=0
  test_home=$(mktemp -d)
  setup_home "$test_home"
  local key='gh380-refused-key-fixture'
  local tail="${key[-20,-1]}"
  write_apikey_conf gw "api_key=$key" 'base_url=https://gateway.invalid'
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{"customApiKeyResponses":{"approved":[],"rejected":["'"$tail"'"]}}' \
    > "$HOME/.config/ccmorph/profiles/gw/.claude.json"
  source "$CCMORPH_SOURCE"

  local relay_id="$$.refused"
  export CLAUDE_CODE_SESSION_ID='refused-session' CCMORPH_RELAY_ID="$relay_id"
  out=$(hop_as_claude gw 2>&1); st=$?

  [[ "$st" != 0 ]] || { print -u2 -- "hop must refuse, got 0: ${(qqq)out}"; rc=1 }
  local -a rlines
  local keeps=0 line=''
  rlines=("${(f)out}")
  for line in "${rlines[@]}"; do
    [[ "$line" == *'This session keeps running.' ]] && (( keeps++ ))
  done
  [[ "${rlines[1]}" == "ccmorph: Claude Code was told not to use the API key of 'gw'"* ]] || {
    print -u2 -- "the refusal's first line must be its reason: ${(qqq)out}"
    rc=1
  }
  (( keeps == 1 )) || {
    print -u2 -- "the session's survival must be said once, said $keeps times: ${(qqq)out}"
    rc=1
  }
  assert_contains "$out" 'ccmorph login gw' \
    'the refusal must name the command that records a new answer' || rc=1
  assert_not_contains "$out" 'Check the route' \
    'a healthy route must not send the person to doctor' || rc=1
  assert_not_contains "$out" 'Claude Code will ask' \
    'a stored No answer must not be answered with the question it settled' || rc=1
  [[ ! -e "$HOME/claude-ended" ]] || { print -u2 -- "hop must not end the session"; rc=1 }
  [[ ! -e "$HOME/.config/ccmorph/.reswitch.$relay_id" ]] || { print -u2 -- "hop must queue nothing"; rc=1 }
  [[ "$out" != *'Switching'* ]] || { print -u2 -- "hop must not announce a switch: ${(qqq)out}"; rc=1 }
  unset CLAUDE_CODE_SESSION_ID CCMORPH_RELAY_ID
  rm -rf "$test_home"
  return $rc
}

test_hop_refuses_to_switch_away_from_a_private_profile() {
  # A private session's conversation is deleted when the session ends, so a hop
  # cannot carry it over: the switch is refused before anything closes, in plain
  # words that name the private option, and the session keeps running (#292).
  local test_home out st rc=0
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"

  # The view a private launch builds: a throwaway root named ccmorph-private.*
  # holding the profile's own directory.
  local relay_id="$$.private" view="$test_home/ccmorph-private.stand-in/priv"
  export CLAUDE_CODE_SESSION_ID='priv-session' CCMORPH_RELAY_ID="$relay_id" CLAUDE_CONFIG_DIR="$view"

  out=$(hop_as_claude proxy 2>&1); st=$?

  [[ "$st" != 0 ]] || { print -u2 -- "hop must refuse, got 0: ${(qqq)out}"; rc=1 }
  [[ "$out" == *'private=1'* ]] || { print -u2 -- "the refusal must name the private option: ${(qqq)out}"; rc=1 }
  [[ "$out" == *'deleted when the session ends'* ]] || { print -u2 -- "the refusal must say why in plain words: ${(qqq)out}"; rc=1 }
  [[ "$out" == *'This session keeps running.'* ]] || { print -u2 -- "hop must say the session survives: ${(qqq)out}"; rc=1 }
  [[ ! -e "$HOME/claude-ended" ]] || { print -u2 -- "hop must not end the session"; rc=1 }
  [[ ! -e "$HOME/.config/ccmorph/.reswitch.$relay_id" ]] || { print -u2 -- "hop must queue nothing"; rc=1 }
  [[ "$out" != *'Switching'* ]] || { print -u2 -- "hop must not announce a switch: ${(qqq)out}"; rc=1 }
  unset CLAUDE_CODE_SESSION_ID CCMORPH_RELAY_ID CLAUDE_CONFIG_DIR
  rm -rf "$test_home"
  return $rc
}

test_launch_failure_names_the_cause_and_the_doctor_command() {
  # The launch path's own failure must speak the same plain words as a refused
  # hop and point at doctor, never adapter jargon alone (#286) -- and a plain
  # launch, with no switch to undo, must not claim one.
  local test_home out st rc=0
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' 'type=proxy' 'base_url=http://dead.invalid' 'api_key=dead-key' 'model=dead-model' \
    > "$HOME/.config/ccmorph/dead.conf"
  write_fake_adapter \
    '[ "$1" = dead ] && exit 1' \
    'echo "NATIVE=1"' \
    'trap "exit 0" TERM INT'
  printf '%s\n' '#!/bin/sh' 'exit 1' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  source "$CCMORPH_SOURCE"

  out=$(_ccm_launch -a dead 2>&1); st=$?

  [[ "$st" != 0 ]] || { print -u2 -- "a launch whose route is dead must fail: ${(qqq)out}"; rc=1 }
  [[ "$out" == *'the endpoint http://dead.invalid did not answer.'* ]] || {
    print -u2 -- "the failure must name its cause in plain words: ${(qqq)out}"
    rc=1
  }
  [[ "$out" == *'ccmorph doctor dead'* ]] || {
    print -u2 -- "the failure must point at doctor: ${(qqq)out}"
    rc=1
  }
  [[ "$out" != *'Resume it there'* ]] || {
    print -u2 -- "a plain launch has no switch to undo: ${(qqq)out}"
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

test_hop_refuses_when_no_claude_process_runs_it() {
  # Outside a Claude Code process there is nothing to end; hop says so and queues nothing.
  local test_home rc=0 out
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  export CLAUDE_CODE_SESSION_ID='relay-session' CCMORPH_RELAY_ID="$$.none"
  out=$(NO_COLOR=1 ccmorph hop proxy 2>&1) && { print -u2 -- 'hop must fail with no Claude process'; rc=1 }
  [[ "$out" == *'cannot find the Claude Code process'* ]] || { print -u2 -- "hop must say why: ${(qqq)out}"; rc=1 }
  [[ ! -e "$HOME/.config/ccmorph/.reswitch.$CCMORPH_RELAY_ID" ]] || { print -u2 -- 'hop must queue nothing'; rc=1 }
  unset CLAUDE_CODE_SESSION_ID CCMORPH_RELAY_ID
  rm -rf "$test_home"
  return $rc
}

test_hop_falls_back_when_the_target_cannot_serve_the_model() {
  # A gateway model hopped into a Claude profile is a name Anthropic has never
  # heard of. The field is dropped so the target launches on its own default; the
  # claude- id in the second half proves the guard is a test, not a blanket.
  local test_home
  local relay_id="$$.unserved"
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"

  printf '%s\n' 'type=sub' 'email=a@b.c' > "$HOME/.config/ccmorph/subacct.conf"

  export CLAUDE_CODE_SESSION_ID='unserved-session'
  export CCMORPH_RELAY_ID="$relay_id"
  mkdir -p "$HOME/.claude/projects/project"

  local rc=0 actual
  printf '%s\n' \
    '{"type":"assistant","isSidechain":false,"effort":"high","message":{"role":"assistant","model":"gpt-5.6-sol","content":[]}}' \
    > "$HOME/.claude/projects/project/unserved-session.jsonl"
  hop_as_claude subacct >/dev/null || rc=1
  actual="$(<"$HOME/.config/ccmorph/.reswitch.$relay_id")"
  if [[ "$actual" != $'profile=subacct\nsession=unserved-session\neffort=high' ]]; then
    print -u2 -- \
      "a model the target cannot serve must be dropped\n  actual: ${(qqq)actual}"
    rc=1
  fi

  printf '%s\n' \
    '{"type":"assistant","isSidechain":false,"effort":"high","message":{"role":"assistant","model":"claude-opus-5","content":[]}}' \
    > "$HOME/.claude/projects/project/unserved-session.jsonl"
  hop_as_claude subacct >/dev/null || rc=1
  actual="$(<"$HOME/.config/ccmorph/.reswitch.$relay_id")"
  if [[ "$actual" != $'profile=subacct\nsession=unserved-session\nmodel=claude-opus-5\neffort=high' ]]; then
    print -u2 -- \
      "a claude- model must still be carried to a Claude profile\n  actual: ${(qqq)actual}"
    rc=1
  fi

  rm -rf "$test_home"
  return $rc
}

test_hop_refuses_when_the_claude_account_is_signed_out() {
  # A Claude account target whose sign-in is gone would relaunch into Claude
  # Code's login screen (GH-1554): hop asks doctor's own sign-in question first,
  # refuses in the same words, names login, and ends or queues nothing.
  local test_home relay_id="$$.subsignedout" rc=0 out st
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' 'type=sub' 'email=a@b.c' > "$HOME/.config/ccmorph/subacct.conf"
  printf '%s\n' \
    '#!/bin/sh' \
    'case "$1 $2" in' \
    '  "auth status") printf '"'"'{"loggedIn": false, "authMethod": "none"}\n'"'"'; exit 1 ;;' \
    'esac' \
    'exit 0' \
    > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  source "$CCMORPH_SOURCE"
  export CLAUDE_CODE_SESSION_ID='signedout-session' CCMORPH_RELAY_ID="$relay_id"

  out=$(hop_as_claude subacct 2>&1); st=$?
  [[ "$st" != 0 ]] || { print -u2 -- "hop must refuse a signed-out Claude account, got 0: ${(qqq)out}"; rc=1 }
  [[ "$out" == *"not switching to 'subacct': credentials: not signed in — sign in again: ccmorph login subacct"* ]] || {
    print -u2 -- "hop must give doctor's sign-in refusal: ${(qqq)out}"
    rc=1
  }
  [[ "$out" == *'This session keeps running.'* ]] || {
    print -u2 -- "hop must say the session survives: ${(qqq)out}"
    rc=1
  }
  [[ "$out" != *'doctor'* ]] || { print -u2 -- "the refusal must name login, not doctor: ${(qqq)out}"; rc=1 }
  [[ "$out" != *'Switching'* ]] || { print -u2 -- "hop must not announce a switch: ${(qqq)out}"; rc=1 }
  [[ ! -e "$HOME/claude-ended" ]] || { print -u2 -- 'hop must not end the session'; rc=1 }
  [[ ! -e "$HOME/.config/ccmorph/.reswitch.$relay_id" ]] || { print -u2 -- 'hop must queue nothing'; rc=1 }
  unset CLAUDE_CODE_SESSION_ID CCMORPH_RELAY_ID
  rm -rf "$test_home"
  return $rc
}

test_hop_asks_the_gateway_which_models_it_serves() {
  # The endpoint is the only authority for a routed profile: a model in its listing
  # is carried, one absent from it is not, and nothing here knows a model by name.
  local test_home
  local relay_id="$$.gateway"
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  fake_gateway

  export CLAUDE_CODE_SESSION_ID='gateway-session'
  export CCMORPH_RELAY_ID="$relay_id"
  mkdir -p "$HOME/.claude/projects/project"

  local rc=0 actual
  printf '%s\n' \
    '{"type":"assistant","isSidechain":false,"effort":"high","message":{"role":"assistant","model":"alpha-chat","content":[]}}' \
    > "$HOME/.claude/projects/project/gateway-session.jsonl"
  hop_as_claude proxy >/dev/null || rc=1
  actual="$(<"$HOME/.config/ccmorph/.reswitch.$relay_id")"
  if [[ "$actual" != $'profile=proxy\nsession=gateway-session\nmodel=alpha-chat\neffort=high' ]]; then
    print -u2 -- \
      "a model the gateway lists must be carried\n  actual: ${(qqq)actual}"
    rc=1
  fi

  printf '%s\n' \
    '{"type":"assistant","isSidechain":false,"effort":"high","message":{"role":"assistant","model":"absent-chat","content":[]}}' \
    > "$HOME/.claude/projects/project/gateway-session.jsonl"
  hop_as_claude proxy >/dev/null || rc=1
  actual="$(<"$HOME/.config/ccmorph/.reswitch.$relay_id")"
  if [[ "$actual" != $'profile=proxy\nsession=gateway-session\neffort=high' ]]; then
    print -u2 -- \
      "a model absent from the listing must be dropped\n  actual: ${(qqq)actual}"
    rc=1
  fi

  rm -rf "$test_home"
  return $rc
}

test_hop_without_a_profile_names_the_choices_instead_of_restarting() {
  # GH-257: an argument-free hop filled in the profile the session already ran
  # on and restarted it there. Asked nothing, hop must answer with the other
  # profiles — the current one marked — and leave the session alone: no queued
  # switch, no TERM.
  local test_home
  local relay_id="$$.choose"
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' 'type=sub' 'email=a@b.c' > "$HOME/.config/ccmorph/subacct.conf"
  source "$CCMORPH_SOURCE"

  export CLAUDE_CODE_SESSION_ID='choose-session'
  export CCMORPH_RELAY_ID="$relay_id"

  local out st rc=0
  out=$(CLAUDE_CONFIG_DIR="$HOME/.config/ccmorph/profiles/proxy" hop_as_claude 2>&1); st=$?
  [[ $st == 0 ]] || { print -u2 -- "a bare hop must not fail: exit $st, ${(qqq)out}"; rc=1 }
  [[ "$out" == 'Name a profile to hop to (now on proxy): subacct' ]] || {
    print -u2 -- "a bare hop must list the other profiles with the current one marked: ${(qqq)out}"
    rc=1
  }
  [[ ! -e "$HOME/.config/ccmorph/.reswitch.$relay_id" ]] || {
    print -u2 -- 'a bare hop must queue no switch'
    rc=1
  }
  [[ ! -e "$HOME/claude-ended" ]] || {
    print -u2 -- 'a bare hop must not end the session'
    rc=1
  }

  # The only profile left is the one the session runs on.
  rm "$HOME/.config/ccmorph/subacct.conf"
  out=$(CLAUDE_CONFIG_DIR="$HOME/.config/ccmorph/profiles/proxy" hop_as_claude 2>&1); st=$?
  [[ $st == 0 ]] || { print -u2 -- "a bare hop must not fail: exit $st, ${(qqq)out}"; rc=1 }
  [[ "$out" == 'proxy is the only profile — add another with: ccmorph add <name>' ]] || {
    print -u2 -- "a bare hop with nowhere to go must say so in one line: ${(qqq)out}"
    rc=1
  }
  [[ ! -e "$HOME/.config/ccmorph/.reswitch.$relay_id" && ! -e "$HOME/claude-ended" ]] || {
    print -u2 -- 'a bare hop must queue no switch and end nothing'
    rc=1
  }

  unset CLAUDE_CODE_SESSION_ID CCMORPH_RELAY_ID
  rm -rf "$test_home"
  return $rc
}

test_hop_to_the_running_profile_changes_nothing() {
  # GH-257: hopping to the profile the session already runs on must say so and
  # keep the session running: no queued switch, no TERM.
  local test_home
  local relay_id="$$.same"
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"

  export CLAUDE_CODE_SESSION_ID='same-profile-session'
  export CCMORPH_RELAY_ID="$relay_id"

  local out st rc=0
  out=$(CLAUDE_CONFIG_DIR="$HOME/.config/ccmorph/profiles/proxy" hop_as_claude proxy 2>&1); st=$?
  [[ $st == 0 ]] || { print -u2 -- "a same-profile hop must not fail: exit $st, ${(qqq)out}"; rc=1 }
  [[ "$out" == 'Already on proxy — nothing changed' ]] || {
    print -u2 -- "a same-profile hop must say nothing changed: ${(qqq)out}"
    rc=1
  }
  [[ ! -e "$HOME/.config/ccmorph/.reswitch.$relay_id" ]] || {
    print -u2 -- 'a same-profile hop must queue no switch'
    rc=1
  }
  [[ ! -e "$HOME/claude-ended" ]] || {
    print -u2 -- 'a same-profile hop must not end the session'
    rc=1
  }

  unset CLAUDE_CODE_SESSION_ID CCMORPH_RELAY_ID
  rm -rf "$test_home"
  return $rc
}

test_hop_to_a_wrong_name_inside_claude_answers_in_one_line() {
  # GH-257: Claude Code renders a non-zero exit of the slash command's line as
  # 'Shell command failed for pattern "!`ccmorph hop nosuch`": [stderr] ...'.
  # That line (ccmorph hop --slash) answers a wrong profile on stdout with a
  # zero exit; `! ccmorph hop` and a terminal keep the error and exit 1.
  local test_home
  local relay_id="$$.wrong"
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' 'type=sub' 'email=a@b.c' > "$HOME/.config/ccmorph/subacct.conf"
  source "$CCMORPH_SOURCE"

  export CLAUDE_CODE_SESSION_ID='wrong-name-session'
  export CCMORPH_RELAY_ID="$relay_id"

  # A name that is not even a valid profile name (a hyphen, a dot, a reserved
  # word) is the likelier typo, and answers in one line too (#373).
  local out st rc=0 bad want
  for bad in nosuch no-such work.2 active; do
    case $bad in
      (nosuch) want="ccmorph: no profile 'nosuch'. Profiles: proxy subacct" ;;
      (no-such|work.2) want="ccmorph: invalid profile name '$bad': a name may hold only A-Z, a-z, 0-9 and _ (no hyphen, dot, slash or space). Profiles: proxy subacct" ;;
      (active) want="ccmorph: invalid profile name 'active': that word is reserved; choose another. Profiles: proxy subacct" ;;
    esac
    out=$(CLAUDE_CONFIG_DIR="$HOME/.config/ccmorph/profiles/proxy" hop_as_claude --slash "$bad" 2>&1); st=$?
    [[ $st == 0 ]] || { print -u2 -- "a wrong name '$bad' must answer, not fail: exit $st, ${(qqq)out}"; rc=1 }
    [[ "$out" == "$want" ]] || {
      print -u2 -- "a wrong name '$bad' must answer in one line: ${(qqq)out}"
      rc=1
    }
    out=$(CLAUDE_CONFIG_DIR="$HOME/.config/ccmorph/profiles/proxy" hop_as_claude "$bad" 2>&1); st=$?
    [[ $st == 1 ]] || { print -u2 -- "the ! form must keep the error for '$bad': exit $st, ${(qqq)out}"; rc=1 }
    [[ "$out" == "$want" ]] || {
      print -u2 -- "the ! form must answer in one line for '$bad': ${(qqq)out}"
      rc=1
    }
  done
  [[ ! -e "$HOME/.config/ccmorph/.reswitch.$relay_id" ]] || {
    print -u2 -- 'a wrong name must queue no switch'
    rc=1
  }

  unset CLAUDE_CODE_SESSION_ID CCMORPH_RELAY_ID
  rm -rf "$test_home"
  return $rc
}

# A launch whose adapter readiness wait passes one second prints advisory
# lines to the same stream as its status: "ccmorph: Starting adapter for
# '<label>'…" at one second, then "ccmorph: Waiting for '<profile>' adapter
# (Ns); Ctrl-C to cancel." every five after (util/adapterstart.go). Its reach
# probe prints a third the same way once a gateway has gone unanswered past
# its progress bound: "ccmorph: Checking '<name>' gateway (up to Ns); Ctrl-C
# to cancel." (util/reach.go, cli/run.go). On a loaded host either wait
# crosses its line routinely — the reason #766 raised the readiness limit —
# so an exact comparison of launch output must not depend on either clock:
# drop exactly those whole advisory lines and hold every other byte exact
# (#856, #891).
strip_readiness_advisories() {
  setopt localoptions extended_glob
  local line
  local -a kept
  # The three emitted shapes exactly. A literal single quote cannot be spelled
  # inside a case pattern without the parser misreading the quotes around it,
  # so each pattern rides in a $'…' string (\x27 answers as the quote only
  # after parsing, when ${~} turns the text into the pattern) and \( \) keeps
  # the parentheses literal.
  local pat_start=$'ccmorph: Starting adapter for \x27*\x27…'
  local pat_wait=$'ccmorph: Waiting for \x27*\x27 adapter \\([0-9]#s\\); Ctrl-C to cancel.'
  # util.ReachBoundSeconds prints 1 through doctor's 5, never another count (#891).
  local pat_check=$'ccmorph: connecting to \x27*\x27 \\(up to [1-5]s, Ctrl-C to cancel\\)'
  for line in "${(@f)1}"; do
    if [[ $line == ${~pat_start} || $line == ${~pat_wait} || $line == ${~pat_check} ]]; then
      continue
    fi
    kept+=("$line")
  done
  print -r -- "${(F)kept}"
}

test_the_readiness_filter_drops_only_the_reach_durations_the_probe_emits_issue_891() {
  # The reach progress line is filtered, but only for the counts
  # util.ReachBoundSeconds can print: one through doctor's five. Every other
  # lookalike (no digit, 0, 6 and up, two digits, a leading zero, a space
  # before the unit, a truncated line) must reach the exact comparison intact
  # (#891).
  local rc=0 n v bad got
  local base="ccmorph: connecting to 'profile (with spaces)' (up to 5s, Ctrl-C to cancel)"
  for n in 1 2 3 4 5; do
    v=${base/up to 5s/up to ${n}s}
    got=$(strip_readiness_advisories "$v")
    [[ -z "$got" ]] || {
      print -u2 -- "an emitted reach duration must be dropped: ${(qqq)v}"
      rc=1
    }
  done
  for bad in 'up to s' 'up to 0s' 'up to 6s' 'up to 9s' 'up to 10s' 'up to 05s' 'up to 5 s'; do
    v=${base/up to 5s/$bad}
    got=$(strip_readiness_advisories "$v")
    [[ "$got" == "$v" ]] || {
      print -u2 -- "a lookalike the probe cannot emit must stay: ${(qqq)v}"
      rc=1
    }
  done
  v=${base%, Ctrl-C to cancel)}
  got=$(strip_readiness_advisories "$v")
  [[ "$got" == "$v" ]] || {
    print -u2 -- "a reach line missing its tail must stay: ${(qqq)v}"
    rc=1
  }
  got=$(strip_readiness_advisories "before"$'\n'"$base"$'\n'"after")
  [[ "$got" == "before"$'\n'"after" ]] || {
    print -u2 -- "only the reach line goes, the other lines stay in order: ${(qqq)got}"
    rc=1
  }
  return $rc
}

test_relay_resume_preserves_dangerous_permission_mode() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    'type=proxy' \
    'base_url=http://target.invalid' \
    'api_key=target-key' \
    'model=target-model' \
    > "$HOME/.config/ccmorph/target.conf"
  printf '%s\n' \
    '#!/bin/sh' \
    'formatted=0; code=200' \
    'for arg do' \
    '  [ "$arg" = "-w" ] && formatted=1' \
    '  case "$arg" in *target.invalid/v1/models*) code=000 ;; esac' \
    'done' \
    '[ "$formatted" = 1 ] || exit 1' \
    'printf "%s" "$code"' \
    '[ "$code" != 000 ]' \
    > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  # The relay resumes relay-session: seed its conversation so the resume holds (#288).
  seed_session_transcript relay-session 'spoken before the switch'
  printf '%s\n' \
    '#!/bin/sh' \
    'printf "ARG" >> "$CCMORPH_TEST_LOG"' \
    'for arg do printf "\\t%s" "$arg" >> "$CCMORPH_TEST_LOG"; done' \
    'printf "\\n" >> "$CCMORPH_TEST_LOG"' \
    'if [ ! -f "$HOME/relay-triggered" ]; then' \
    '  : > "$HOME/relay-triggered"' \
    '  printf "profile=target\\nsession=relay-session\\nmodel=source-model\\neffort=high\\n" > "$HOME/.config/ccmorph/.reswitch.$CCMORPH_RELAY_ID"' \
    'fi' \
    > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  source "$CCMORPH_SOURCE"
  printf '%s\n' ': > "$HOME/startup-sourced"' 'exit 99' > "$HOME/.zshrc"
  cp "$HOME/.zshrc" "$HOME/startup-before"

  local relay_output
  relay_output=$(ZDOTDIR="$HOME" ccmorph run proxy --dangerously-skip-permissions) || {
    rm -rf "$test_home"
    return 1
  }
  relay_output="$(strip_readiness_advisories "$relay_output")"

  local actual="$(<"$CCMORPH_TEST_LOG")"
  local rc=0
  [[ -f "$HOME/startup-sourced" ]] && {
    print -u2 -- 'relay resume must not source the user startup file'
    rc=1
  }
  cmp -s "$HOME/.zshrc" "$HOME/startup-before" || {
    print -u2 -- 'relay resume must leave the user startup file untouched'
    rc=1
  }
  local expected_output=$'\nccmorph: resuming as target...\n\nccmorph: switched backend — first turn may rebuild prompt cache.'
  [[ "$relay_output" == "$expected_output" ]] || {
    print -u2 -- \
      "relay resume must print only its structured status\n  expected: ${(qqq)expected_output}\n  actual: ${(qqq)relay_output}"
    rc=1
  }
  assert_contains \
    "$actual" \
    $'ARG\t--dangerously-skip-permissions\t--model\tsource-model\t--effort\thigh\t--resume\trelay-session' \
    'relay resume must preserve permission mode, model, and effort' || rc=1
  rm -rf "$test_home"
  return $rc
}

check_relay_cache_notice_absent() {
  local NO_COLOR=1
  local target="$1" expected_output="$2" expected_rc="$3"
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # Every relay here means to resume relay-session: seed its conversation so the
  # resume holds and the notice this helper checks for stays the resume's own (#288).
  seed_session_transcript relay-session 'spoken before the switch'
  # Seeding atomically replaces the conf: finish it before creating the alias.
  source "$CCMORPH_SOURCE"
  _ccm_config_store seed-model-defaults proxy || { rm -rf "$test_home"; return 1; }
  # A same-file profile is a second directory entry for proxy.conf (a hard
  # link). Its name differs by more than letter case: on a volume that ignores
  # case PROXY.conf opens proxy.conf, yet it is no profile of its own (#259).
  if [[ "$target" == proxy_link ]]; then
    ln "$HOME/.config/ccmorph/proxy.conf" "$HOME/.config/ccmorph/proxy_link.conf"
  fi
  local preflight="${4:-}"
  case "$preflight" in
    settings)
      cp "$HOME/.config/ccmorph/proxy.conf" "$HOME/.config/ccmorph/$target.conf"
      mkdir -p "$HOME/.config/ccmorph/profiles/$target"
      print -r -- '{"env":[]}' > "$HOME/.config/ccmorph/profiles/$target/settings.profile.json"
      ;;
    provider)
      printf '%s\n' 'type=provider' 'provider=codex' > "$HOME/.config/ccmorph/$target.conf"
      printf '%s\n' '#!/bin/sh' 'exit 1' > "$HOME/bin/cliproxyapi"
      chmod +x "$HOME/bin/cliproxyapi"
      ;;
  esac
  export CCMORPH_TEST_RELAY_TARGET="$target"
  printf '%s\n' \
    '#!/bin/sh' \
    'printf "STARTED\n" >> "$CCMORPH_TEST_LOG"' \
    'if [ ! -f "$HOME/relay-triggered" ]; then' \
    '  : > "$HOME/relay-triggered"' \
    '  printf "profile=%s\nsession=relay-session\n" "$CCMORPH_TEST_RELAY_TARGET" > "$HOME/.config/ccmorph/.reswitch.$CCMORPH_RELAY_ID"' \
    'fi' \
    > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  source "$CCMORPH_SOURCE"

  local output actual_rc=0 rc=0
  output=$(ccmorph run proxy 2>&1) || actual_rc=$?
  output="$(strip_readiness_advisories "$output")"
  if [[ -n "$preflight" ]]; then
    assert_contains "$output" "$expected_output" 'the target must fail its preflight' || rc=1
    [[ "$actual_rc" == "$expected_rc" &&
       "$output" != *'first turn may rebuild prompt cache'* &&
       "$(<"$CCMORPH_TEST_LOG")" == STARTED ]] || {
      print -u2 -- "failed $preflight preflight must not start the target or print the cache notice (issue 226)\n  actual: ${(qqq)output}, status $actual_rc"
      rc=1
    }
  else
    [[ "$output" == "$expected_output" && "$actual_rc" == "$expected_rc" ]] || {
      print -u2 -- "relay $target must omit the cache notice (issue 226)\n  expected: ${(qqq)expected_output}, status $expected_rc\n  actual: ${(qqq)output}, status $actual_rc"
      rc=1
    }
  fi
  rm -rf "$test_home"
  return $rc
}

test_relay_same_profile_omits_cache_notice_issue_226() {
  check_relay_cache_notice_absent proxy $'\nccmorph: resuming as proxy...' 0
}

test_relay_same_file_profile_omits_cache_notice_issue_226() {
  check_relay_cache_notice_absent proxy_link $'\nccmorph: resuming as proxy_link...' 0
}

test_relay_failed_switch_omits_cache_notice_issue_226() {
  check_relay_cache_notice_absent missing 'ccmorph: invalid relay signal' 1
}

# GH-259: a relay naming the wrong letter case is no switch to the real
# profile, even where PROXY.conf opens proxy.conf: it is refused.
test_relay_to_a_wrong_case_name_is_refused_gh_259() {
  check_relay_cache_notice_absent PROXY 'ccmorph: invalid relay signal' 1
}

test_relay_settings_preflight_omits_cache_notice_issue_226() {
  check_relay_cache_notice_absent target 'settings.json and its env must be objects' 1 settings
}

test_relay_provider_preflight_omits_cache_notice_issue_226() {
  check_relay_cache_notice_absent target "no auth directory for 'target'" 1 provider
}


test_prelaunch_runs_configured_step_silently() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"

  mkdir -p "$HOME/bin" "$HOME/work"
  print -r -- '#!/bin/sh
printf "%s %s %s\n" "$1" "$2" "$CLAUDE_CONFIG_DIR" > "$HOME/ran"; echo noise' > "$HOME/bin/step"
  chmod +x "$HOME/bin/step"
  export CCMORPH_PRELAUNCH="$HOME/bin/step"

  local out
  out=$(cd "$HOME/work" && _ccm_prelaunch demo)
  [[ -z "$out" ]] || {
    print -u2 "prelaunch must stay stdout-silent inside _env, got: $out"
    unset CCMORPH_PRELAUNCH; rm -rf "$test_home"; return 1
  }
  assert_contains "$(<"$HOME/ran")" "prelaunch $HOME/work ${_CCMORPH_PROFILE_DIRS}/demo" \
    'prelaunch must receive the launch cwd and the profile config dir' || {
    unset CCMORPH_PRELAUNCH; rm -rf "$test_home"; return 1
  }
  export CCMORPH_PRELAUNCH="$HOME/bin/missing"
  _ccm_prelaunch demo
  local rc=$?
  (( rc == 0 )) || print -u2 'a missing prelaunch executable must never block a launch'
  unset CCMORPH_PRELAUNCH
  rm -rf "$test_home"
  return $rc
}

test_local_sh_belongs_to_the_command_not_the_source() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"

  # local.sh is the command's, read by bin/ccmorph for the process it starts:
  # sourcing the test harness must not read it, or a shell that sources the
  # harness once would carry one run's opt-in into the next. The command's own
  # read is covered in Go (cli/entry_test.go) and end to end by the picker's
  # unexported-prelaunch case.
  printf '%s\n' 'export CCMORPH_PRELAUNCH="/host/rendered/step"' \
    > "$HOME/.config/ccmorph/local.sh"

  unset CCMORPH_PRELAUNCH
  source "$CCMORPH_SOURCE"

  assert_contains "[${CCMORPH_PRELAUNCH:-<unset>}]" "[<unset>]" \
    'sourcing the harness must not read local.sh; each ccmorph process does'
  local rc=$?
  unset CCMORPH_PRELAUNCH
  rm -rf "$test_home"
  return $rc
}

test_absent_local_sh_is_a_clean_noop() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"

  # Vanilla install: no local.sh. Sourcing must succeed, run to completion, and
  # leave the opt-in unset. Clear the completion marker first so its presence
  # afterward proves THIS source reached the end (it is set on the last line of
  # the launcher library), not a stale assignment left by an earlier test in
  # this shell.
  rm -f "$HOME/.config/ccmorph/local.sh"
  unset CCMORPH_PRELAUNCH
  unset _CCMORPH_LAUNCH_SOURCED
  source "$CCMORPH_SOURCE" || {
    print -u2 -- 'sourcing must succeed with no local.sh present'
    rm -rf "$test_home"; return 1
  }

  assert_contains "[${CCMORPH_PRELAUNCH:-<unset>}]" "[<unset>]" \
    'a vanilla install leaves the prelaunch opt-in unset' || {
    rm -rf "$test_home"; return 1
  }
  assert_contains "[${_CCMORPH_LAUNCH_SOURCED:-<missing>}]" "[1]" \
    'a vanilla source must run to completion, setting the launcher marker'
  local rc=$?
  rm -rf "$test_home"
  return $rc
}

test_broken_local_sh_does_not_abort_the_source() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"

  # local.sh is trusted host config, but a parse error in it must not brick the
  # rest of ccmorph: the failed nested `source` (line ~16) must not abort the
  # outer source, so the completion marker on the LAST line of the launcher
  # library must still be set. Clear it first, and run in a subshell with
  # default zsh options (no inherited ERR_EXIT) — the documented guarantee
  # holds under ordinary interactive options, which is what a fresh user runs.
  printf '%s\n' 'this is (not valid zsh' \
    > "$HOME/.config/ccmorph/local.sh"

  unset CCMORPH_PRELAUNCH
  local result
  # -f: no startup files, so no inherited assignment or option (e.g. ERR_EXIT)
  # can taint the result — fully hermetic, the source under test is the only
  # thing that can set the marker.
  result=$(zsh -fc "
    CCMORPH_SOURCE=${(q)CCMORPH_SOURCE}
    unset _CCMORPH_LAUNCH_SOURCED
    source \"\$CCMORPH_SOURCE\" 2>/dev/null
    print -r -- \"src_rc=\$?\"
    print -r -- \"launcher=\${_CCMORPH_LAUNCH_SOURCED:-missing}\"
  ")

  assert_contains "$result" "src_rc=0" \
    'a parse error in local.sh must not fail the outer source of ccmorph' || {
    rm -rf "$test_home"; return 1
  }
  assert_contains "$result" "launcher=1" \
    'a broken local.sh must not prevent ccmorph from reaching the end of its launcher library'
  local rc=$?
  rm -rf "$test_home"
  return $rc
}

test_shipped_surface_never_names_the_transport_product() {
  # The transport is not merely decoupled — it is GONE, and UNNAMED: no tracked
  # file may carry its product name, its executables, or the seam variables that
  # used to call out to it. The product needle is assembled at runtime so this
  # test file honors its own rule.
  # Same guard as the other repo-wide git scans in this file: a deployed copy
  # without .git has nothing to validate, and a swallowed git failure would
  # read as a silent PASS in the one test whose job is catching reintroduction.
  git -C "$REPO_ROOT" rev-parse --is-inside-work-tree >/dev/null 2>&1 \
    || { print -- "  (skipped: not a git checkout)"; return 0 }
  # Every needle is spliced from fragments, so this file is never its own hit.
  # CHANGELOG.md is exempt: a changelog's job is to record what no longer exists,
  # and a reader who has the removed names in their own local.sh needs to read
  # them there. It is history, not shipped surface.
  local rc=0 needle hits
  local -a needles=(
    'net''bridge'
    'CCMORPH_''TRANSPORT_RUNNER'
    'CCMORPH_''TRANSPORT_PROXY'
    'ccmorph-''via-runner'
    'ccmorph-''connect-proxy'
  )
  for needle in "${needles[@]}"; do
    hits=$(git -C "$REPO_ROOT" grep -il -- "$needle" -- . ':!CHANGELOG.md' 2>/dev/null)
    [[ -z "$hits" ]] && continue
    print -u2 -- "FAIL: tracked files still name '$needle':\n$hits"
    rc=1
  done
  # And no tracked FILE may be one of the transport's own.
  hits=$(git -C "$REPO_ROOT" ls-files -- "${needles[1]}*" "${needles[4]}" "${needles[5]}" 2>/dev/null)
  [[ -z "$hits" ]] || {
    print -u2 -- "FAIL: the transport's files are still tracked:\n$hits"
    rc=1
  }
  return $rc
}


test_no_context_window_is_written_into_the_source() {
  local rc=0 f hits
  # Any 6+ digit run in executable code. Comments and blank lines are stripped
  # first.
  # One file at a time, never the concatenation: a hit is reported against the
  # file that holds it and carries that file's own line number. Joined, a hit in
  # a module would be reported at an offset that exists in no file — the same
  # reason the apostrophe scan above reads per file.
  for f in "${CCMORPH_LIBRARY[@]}"; do
    hits=$(sed -e 's/#.*$//' "$f" \
           | grep -nE '\b[0-9]{6,}\b' \
           || true)
    [[ -z "$hits" ]] && continue
    print -u2 -- "FAIL: a context window is written into ${f:t}; probe it into the registry instead:"
    print -u2 -- "$hits"
    rc=1
  done
  return $rc
}

test_no_reader_instruction_carries_an_authors_placeholder() {
  local rc=0 f hits
  for f in README.md install.sh; do
    [[ -f "$REPO_ROOT/$f" ]] || continue
    # The shapes a reader cannot act on. Needles are assembled so this test file
    # does not trip its own rule.
    hits=$(grep -nE "(OWN""ER|<[a-z-]*repo-url>|YOUR""-|REPLA""CE_WITH)" \
           "$REPO_ROOT/$f" || true)
    [[ -z "$hits" ]] && continue
    print -u2 -- "FAIL: $f asks the reader to fill in something only the author knows:"
    print -u2 -- "$hits"
    rc=1
  done
  return $rc
}

test_onboarding_documents_no_wiring_step_at_all() {
  # The first command a packaged install documents must be one that EXISTS at that
  # moment. This used to fail in the worst possible way: the tool shipped as zsh
  # FUNCTIONS, so the docs told a fresh user to run `ccmorph init` -- circular,
  # because it needs the thing it sets up. A director hit exactly that (brew
  # install, then "command not found: ccmorph") and read a working package as
  # broken. The fix was not better wording for the wiring step; it was removing the
  # wiring step, so this guard forbids the whole class.
  local rc=0 f hits
  for f in README.md; do
    [[ -f "$REPO_ROOT/$f" ]] || continue
    # Needles assembled from fragments so this test does not match its own source.
    hits=$(grep -nE "ccmorph"" init|ccmorph""-init|exec ""zsh|source .*ccmorph\\.sh" \
             "$REPO_ROOT/$f" || true)
    [[ -z "$hits" ]] && continue
    print -u2 -- "FAIL: $f documents a shell-wiring step; ccmorph is one executable and needs none:"
    print -u2 -- "$hits"
    rc=1
  done
  return $rc
}






test_a_failed_migration_is_loud() {
  local test_home rc=0 err
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  print 'legacy=100000' > "$HOME/.config/ccmorph/model-registry"
  printf '%s\n' '#!/bin/sh' 'exit 1' > "$HOME/.config/ccmorph/libexec/model-window"
  chmod +x "$HOME/.config/ccmorph/libexec/model-window"
  err=$(_ccm_migrate_state 2>&1) && rc=1
  assert_contains "$err" 'migration incomplete' 'failed migration must preserve legacy context' || rc=1
  [[ -f "$HOME/.config/ccmorph/model-registry" ]] || rc=1
  rm -rf "$test_home"
  return $rc
}


test_installers_are_portable_and_leak_nothing() {
  # 1. The installer is POSIX sh and must never need zsh: /bin/sh exists on
  # every supported machine, and a zsh shebang (or an exec into zsh) would make
  # a zsh-less install impossible — which is what the installer promises not to
  # be. zsh ships only for the completion file.
  local rc=0 f
  for f in "$REPO_ROOT/install.sh"; do
    [[ -r "$f" ]] || continue
    local shebang
    shebang=$(head -1 "$f")
    [[ "$shebang" == '#!/bin/sh' ]] || {
      print -u2 -- "FAIL: ${f:t} must run under /bin/sh, got: $shebang"
      rc=1
    }
    grep -qE '^[^#]*\bexec[^#]*\bzsh\b' "$f" && {
      print -u2 -- "FAIL: ${f:t} still execs into zsh"
      rc=1
    }
  done

  # 2. The rc rewrite must clean up its temp files on EVERY exit path. cp -p and
  # mv are unguarded under `set -e`, so a read-only rc directory aborted the
  # script between the mktemps and the final rm, littering temps beside the rc.
  local d
  d=$(mktemp -d)
  printf '%s\n' 'export KEEP_BEFORE=1' '# >>> ccmorph >>>' 'OLD' \
    '# <<< ccmorph <<<' 'export KEEP_AFTER=2' > "$d/.zshrc"
  chmod 500 "$d"
  env -i HOME="$d" ZDOTDIR="$d" PATH=/usr/bin:/bin \
    sh "$REPO_ROOT/install.sh" >/dev/null 2>&1
  chmod 700 "$d"
  local leaked
  leaked=$(ls -a "$d" | grep -c 'ccmorph-\(repl\|tmp\)')
  (( leaked == 0 )) || {
    print -u2 -- "FAIL: an aborted rc rewrite leaked $leaked temp file(s)"
    rc=1
  }
  grep -q KEEP_AFTER "$d/.zshrc" || {
    print -u2 -- 'FAIL: an aborted rewrite must leave the rc intact'
    rc=1
  }
  rm -rf "$d"
  return $rc
}

test_a_renamed_state_file_migrates_itself() {
  local test_home rc=0
  test_home=$(mktemp -d)
  setup_home "$test_home"
  print 'proxy:bootstrap-model=321000' > "$HOME/.config/ccmorph/model-registry.conf"
  source "$CCMORPH_SOURCE"
  ccmorph list >/dev/null 2>&1 || rc=1
  [[ ! -e "$HOME/.config/ccmorph/model-registry.conf" ]] || rc=1
  [[ -f "$HOME/.config/ccmorph/model-registry.conf.migrated" ]] || rc=1
  local out=$(_ccm_model_window proxy bootstrap-model)
  assert_contains "$out" '321000' 'legacy scoped context must move into its profile' || rc=1
  ccmorph list >/dev/null 2>&1 || rc=1
  rm -rf "$test_home"
  return $rc
}






test_every_state_file_is_gitignored() {
  # The 2026-08-24 data loss: v1.4.0 renamed model-registry.conf to
  # model-registry. The `*.conf` rule had been what kept it out of git, so the new
  # name was ignored by NOTHING — and canon-reconcile, which sweeps untracked
  # files out of the canonical worktree, correctly read it as a stray edit and
  # moved 52 probed windows to a quarantine branch. The .gitignore fix landed
  # nine minutes too late.
  #
  # The lesson is not "remember to update .gitignore": it is that a state file's
  # name and its ignore rule are one fact, and nothing checked they agreed. This
  # asserts the agreement directly — every path ccmorph WRITES into its own
  # directory must be ignored, so a future rename cannot orphan one silently.
  git -C "$REPO_ROOT" rev-parse --is-inside-work-tree >/dev/null 2>&1 || return 0

  local rc=0 f
  # Machine-local state ccmorph creates in $_CCMORPH_DIR. A new one added here
  # without an ignore rule fails this test rather than the user's data.
  local -a state=(
    model-registry            # probed windows (context-probe)
    active                    # the default-profile pointer
    local.sh                  # host opt-ins
    ccmorph.log              # runtime log
    example.conf              # any profile
    .reswitch.abc123          # relay handoff
    example.system.md         # per-profile system prompt
    profiles/demo/config.json # a per-profile Claude home, now inside the state dir
    .profile-home-migration.lock  # guards the one-time move of the profile root
    backups/anything.conf     # pre-edit snapshots
    orphaned-profiles/x/y     # profile dir left by a deleted conf
    run/ccmorph-session-env.abc   # launch env when TMPDIR is unwritable
    run/ccmorph-private.abc       # the private session's view, same fallback root (#140)
    version.go.bak-20260713  # hand-made copy of a source file, mode 0600
    version.go.orig          # a merge/patch leftover of the same
    dist/ccmorph-v1.0.0.tar.gz   # release artifact
    .verify/20260101T000000Z/launch.json  # verify-ccmorph evidence
    .pi/tasks/session/result.output  # local background-check evidence
    .DS_Store                 # OS dropping, in a dir one `git add -A` from a key
  )
  for f in "${state[@]}"; do
    git -C "$REPO_ROOT" check-ignore -q --no-index "$f" || {
      print -u2 -- "FAIL: '$f' is machine-local state but is not gitignored — canon-reconcile will sweep it"
      rc=1
    }
  done

  # And the inverse: a tracked component must NOT be ignored, or an installer
  # change could silently stop shipping it. The modules are derived from the same
  # glob install.sh enumerates — a name listed here by hand is a name a later
  # module can be forgotten from, which is the drift this whole split is about.
  local -a shipped=(bin/ccmorph install.sh tests/harness/ccmorph.sh cli/version.go)
  for f in "${shipped[@]}"; do
    if git -C "$REPO_ROOT" check-ignore -q --no-index "$f"; then
      print -u2 -- "FAIL: shipped component '$f' is gitignored"
      rc=1
    fi
  done
  return $rc
}

test_runtime_data_never_looks_like_a_profile() {
  # In the ccmorph directory, `*.conf` means exactly one thing: a profile,
  # holding a credential. It is what the profile glob enumerates and what
  # .gitignore excludes. The probed-window registry shipped with that suffix,
  # so every command tried to parse it as an profile and printed
  # "skipping invalid profile 'model-registry'". Guard the CLASS: no runtime data
  # file may claim that suffix, and a data file dropped beside the profiles must
  # not be mistaken for one.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"

  local rc=0
  # The behaviour itself: a registry beside the profiles is not one of them.
  printf '%s\n' 'type=sub' 'email=someone@example.com' \
    > "$HOME/.config/ccmorph/real.conf"
  printf '%s\n' 'claude-opus-5=1000000' \
    > "$HOME/.config/ccmorph/model-registry"
  local out
  out=$(ccmorph list 2>&1)
  assert_contains "$out" 'real' 'a genuine profile must still be listed' || rc=1
  assert_not_contains "$out" 'model-registry' \
    'the registry must never appear in, or warn from, the profile list' || rc=1
  # The exact warning this bug produced, not the bare word "invalid" — a seeded
  # test profile legitimately uses a .invalid hostname.
  assert_not_contains "$out" 'invalid profile' \
    'listing profiles must produce no invalid-name warning' || rc=1

  rm -rf "$test_home"
  return $rc
}

test_one_models_listing_per_launch_is_shared() {
  # The window probe and the picker projection each need the endpoint's model
  # listing, and each used to fetch it — same URL, same headers, twice per launch.
  # The listing is free, so this was never a token cost, only a wasted round trip
  # and a second chance for a slow gateway to stall a shell.
  #
  # Two things must hold, and the first attempt at this memo satisfied neither:
  # the second ask must not reach the network, and a different credential against
  # the same base URL must, because two profiles can be shown different catalogues.
  # (A `body=$(_ccm_models_listing ...)` caller runs the whole function in a
  # subshell and throws the memo away with it, which is why the answer is in REPLY.)
  local test_home tally rc=0
  test_home=$(mktemp -d)
  tally="$test_home/curl-calls"
  : > "$tally"

  setup_home "$test_home"
  mkdir -p "$HOME/bin"
  printf '%s\n' '#!/bin/sh' "printf x >> '$tally'" \
    'echo "{\"data\":[{\"id\":\"m1\",\"context_length\":123456}]}"' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"

  source "$CCMORPH_SOURCE"

  # One launcher answers all three asks, so its memo is what is under test.
  local -a bodies
  bodies=("${(@f)$( ( _ccm_launch_core --listing http://gw.invalid sk_a http://gw.invalid sk_a \
    http://gw.invalid sk_different ) )}")
  [[ -n "${bodies[1]:-}" && "${bodies[1]}" == "${bodies[2]:-}" ]] || {
    print -u2 -- "FAIL: a memoised listing must return the same body"
    rc=1
  }
  local n
  n=$(wc -c < "$tally" | tr -d ' ')
  [[ "$n" == 2 ]] || {
    print -u2 -- "FAIL: two asks for one endpoint fetch once and a different credential re-fetches, made $n request(s)"
    rc=1
  }

  rm -rf "$test_home"
  return $rc
}

test_code_and_state_are_separate_directories() {
  # One directory used to hold both the runtime (replaced wholesale by an upgrade)
  # and every profile (which an upgrade must never touch). That only worked because
  # a git clone was also the install. A packaged install separates them — the
  # library lands in a read-only, per-version prefix — so anything writing state
  # beside the script writes somewhere unwritable or somewhere the next upgrade
  # discards. This pins the split from three sides.
  local test_home rc=0
  test_home=${$(mktemp -d):A}   # :A — the runtime resolves symlinks too

  # 4. The resolver reads the registry from state, not from beside
  #    themselves — the bug that only worked while both were one directory.
  mkdir -p "$test_home/state"
  printf 'type=apikey\ncontext_window.pinned=424242\n' > "$test_home/state/someprofile.conf"
  # Scrubbed exactly as _ccm_model_window scrubs it: rung 1 of the resolver's
  # precedence is an author's env/conf pin, and every ccmorph-launched shell
  # exports one (the route ceiling), so an unscrubbed call here answers from the
  # ambient session instead of the registry under test.
  got=$(command env -u CLAUDE_CODE_MAX_CONTEXT_TOKENS \
        CCMORPH_STATE_DIR="$test_home/state" \
        "$REPO_ROOT/libexec/ccmorph-core" model-window someprofile pinned 2>/dev/null)
  [[ "$got" == *424242* ]] || {
    print -u2 -- "FAIL: model-window must read the registry from state, got '$got'"
    rc=1
  }

  rm -rf "$test_home"
  return $rc
}

test_source_carries_no_host_specific_defaults() {
  # B47 + the machine-neutrality law: vanilla-shippable source must not bake in
  # this host's layout. Host specifics arrive via local.sh (gitignored) as env
  # overrides; absent, the feature silently turns off. Guard the class, not the
  # instance: no host layer path, no private socket name, no private volume layout.
  local source_text="$(cat -- "${CCMORPH_LIBRARY[@]}")"
  local rc=0
  # Needles assembled from fragments, so this test file does not itself contain
  # the private strings it forbids — the same reason the scan below does it.
  assert_not_contains "$source_text" ".config/${:-hel}${:-m}" \
    'a host layer path is a host-specific default (B47)' || rc=1
  assert_not_contains "$source_text" "${:-mei}${:-li}/" \
    'a private volume path is a host-specific default' || rc=1

  # The guard above read ONE file for TWO strings, which is how a service name, a
  # local port, and a dated incident note all sat in comments for months — each
  # individually harmless, collectively a description of one machine's private
  # setup, and none of it visible to a test that only looked for two paths in one
  # file. Scan every tracked file for the class of thing that must never ship: an
  # organisation identifier, a private hostname, a specific host's port.
  # Assembled from fragments so this test is not itself the leak it prevents.
  # Concatenated, not printed as separate words: `print -r -- 'he' 'lix'` yields
  # "he lix" and would match nothing, which made an earlier version of this guard
  # pass against a deliberately planted leak.
  local -a needles
  needles=(
    "ok""g"          # organisation short name
    "ok""x-"         # organisation product prefix
    "DA""CS"         # private environment name
    "he""lix"        # private service codename
    "83""17"         # a specific host's local port
  )
  local f n hits
  for f in ${(f)"$(cd "$REPO_ROOT" && git ls-files)"}; do
    [[ "$f" == tests/ccmorph_test.zsh ]] && continue   # this file holds the needles
    [[ -L "$REPO_ROOT/$f" ]] && continue   # a link (bin/ccmorph) is not text; its target is scanned as itself
    for n in "${needles[@]}"; do
      hits=$(grep -Fil -- "$n" "$REPO_ROOT/$f" 2>/dev/null) || continue
      print -u2 -- "FAIL: tracked file '$f' names '$n' — shipped source and docs must carry no org, host, or private-port identifier"
      rc=1
    done
  done
  return $rc
}

test_native_effort_does_not_rewrite_explicit_model() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"

  _ccm_launch -a proxy --model 'legacy-model-xhigh' --effort low || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains \
    "$actual" \
    $'ARG\t--model\tlegacy-model-xhigh\t--effort\tlow' \
    'native --effort must pass through without rewriting an explicit model'
  local rc=$?
  rm -rf "$test_home"
  return $rc
}

test_native_effort_validation_belongs_to_claude() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"

  _ccm_launch -a proxy --effort || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")"
  local _argv_rc=0
  assert_contains "$actual" $'ARG\t--effort\nSUBAGENT' \
    'ccmorph must pass native effort arguments through for Claude Code to validate' || _argv_rc=1
  assert_contains "$actual" 'MODEL_ENV=bootstrap-model' \
    'ccmorph must pass native effort arguments through for Claude Code to validate' && (( ! _argv_rc ))
  local rc=$?
  rm -rf "$test_home"
  return $rc
}

# GH-356: a saved effort is the level the session starts at. The projected
# settings.json carries effortLevel, but Claude Code ignores that key for a
# model it knows and opens the session at its own default, so the launch puts
# the profile's saved level on claude's argv itself: --effort is the spelling
# it honors. Every level of the enum, because each is a choice the person made.
test_saved_effort_starts_new_sessions() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # The launch carries the saved level only when the installed Claude Code
  # documents --effort, so the claude on PATH must answer a real Options page.
  fake_claude_help
  source "$CCMORPH_SOURCE"

  local rc=0 level
  for level in low medium high xhigh max; do
    ccmorph set proxy effort "$level" >/dev/null || {
      print -u2 -- "ccmorph set proxy effort $level must succeed"
      rm -rf "$test_home"
      return 1
    }
    : > "$CCMORPH_TEST_LOG"
    _ccm_launch -a proxy || {
      rm -rf "$test_home"
      return 1
    }
    assert_contains "$(<"$CCMORPH_TEST_LOG")" $'ARG\t--effort\t'"$level" \
      "a new session must start at the saved effort ($level)" || rc=1
  done
  rm -rf "$test_home"
  return $rc
}

# GH-356: the effort the person typed decides over the saved one — and the
# saved level must not also reach the argv, or two spellings would fight over
# one session.
test_typed_effort_decides_over_the_saved_one() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_claude_help
  source "$CCMORPH_SOURCE"

  ccmorph set proxy effort xhigh >/dev/null || {
    rm -rf "$test_home"
    return 1
  }
  _ccm_launch -a proxy --effort low || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")"
  local rc=0
  assert_contains "$actual" $'ARG\t--effort\tlow' \
    'the typed effort must decide over the saved one' || rc=1
  assert_not_contains "$actual" $'--effort\txhigh' \
    'the saved effort must not also reach the argv' || rc=1
  rm -rf "$test_home"
  return $rc
}

# GH-356: Claude Code consults a per-model effort before the top-level default
# — an in-session /effort writes those modelSettings rows — so the level the
# launch carries must reproduce that hierarchy: the override for the model the
# session runs at wins over the profile's default. That model is the saved
# default, and just as much the one the person typed: a --model names the
# session's model too, so its row must decide there — the level a session runs
# at is a choice already made, not one for the default to silently override.
test_saved_effort_honors_a_per_model_override() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_claude_help
  mkdir -p "$HOME/.config/ccmorph/profiles/proxy"
  print -r -- \
    '{"modelSettings":{"bootstrap-model":{"effortLevel":"high"},"chosen-model":{"effortLevel":"xhigh"}}}' \
    > "$HOME/.config/ccmorph/profiles/proxy/settings.json"
  source "$CCMORPH_SOURCE"

  ccmorph set proxy effort low >/dev/null || {
    rm -rf "$test_home"
    return 1
  }
  local rc=0
  _ccm_launch -a proxy || {
    rm -rf "$test_home"
    return 1
  }
  assert_contains "$(<"$CCMORPH_TEST_LOG")" $'ARG\t--effort\thigh' \
    'the per-model override must win over the profile default' || rc=1
  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a proxy --model chosen-model || {
    rm -rf "$test_home"
    return 1
  }
  assert_contains "$(<"$CCMORPH_TEST_LOG")" $'--model\tchosen-model\t--effort\txhigh' \
    'the model the person typed has its own row, and that row must decide' || rc=1
  rm -rf "$test_home"
  return $rc
}

# GH-356: the saved effort is a default for new sessions, as `ccmorph set`
# says. A resume restores the conversation's own level, and a hop hands the
# relay its own --effort, so the launch must not add the saved level to a
# resumed argv.
test_resume_keeps_the_conversations_own_effort() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_claude_help
  source "$CCMORPH_SOURCE"

  ccmorph set proxy effort xhigh >/dev/null || {
    rm -rf "$test_home"
    return 1
  }
  _ccm_launch -a proxy --resume 8f1c2a34-5b6d-4e7f-8a9b-0c1d2e3f4a5b || {
    rm -rf "$test_home"
    return 1
  }

  assert_not_contains "$(<"$CCMORPH_TEST_LOG")" '--effort' \
    'a resume must keep the effort of the conversation it resumes, not the profile default'
  local rc=$?
  rm -rf "$test_home"
  return $rc
}

test_subscription_profile_does_not_inject_model() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' 'type=sub' 'email=test@example.invalid' \
    > "$HOME/.config/ccmorph/subscription.conf"
  source "$CCMORPH_SOURCE"
  _ccm_setup_dir() { return 0; }
  _ccm_repair_projects_link() { return 0; }

  _ccm_launch -a subscription prompt || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains \
    "$actual" \
    $'ARG\tprompt' \
    'subscription profile arguments must reach Claude Code' || {
    rm -rf "$test_home"
    return 1
  }
  assert_not_contains \
    "$actual" \
    $'\t--model\t' \
    'subscription profiles must leave model ownership to Claude Code'
  local rc=$?
  rm -rf "$test_home"
  return $rc
}

test_invalid_resume_model_falls_back_to_profile_model() {
  local test_home
  local session_id='session-invalid-model'
  local transcript
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"

  transcript="$HOME/.claude/projects/project/$session_id.jsonl"
  mkdir -p "${transcript:h}"
  printf '%s\n' \
    '{"type":"user","isSidechain":false,"message":{"role":"user","content":"<command-name>/model</command-name>\n<command-args>unsafe\nmodel</command-args>"}}' \
    > "$transcript"

  _ccm_launch -a proxy --resume "$session_id" || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")"
  local _argv_rc=0
  assert_contains "$actual" $'ARG\t--resume\tsession-invalid-model\nSUBAGENT' \
    'invalid transcript model values must fall back to the profile bootstrap model' || _argv_rc=1
  assert_contains "$actual" 'MODEL_ENV=bootstrap-model' \
    'invalid transcript model values must fall back to the profile bootstrap model' && (( ! _argv_rc ))
  local rc=$?
  rm -rf "$test_home"
  return $rc
}

test_resume_rejects_flag_picker_and_multitoken_model_values() {
  local test_home session_id='resume-bad-shape' transcript bad actual rc=0
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"

  transcript="$HOME/.claude/projects/project/$session_id.jsonl"
  mkdir -p "${transcript:h}"
  for bad in '--help' '@menu' '?' 'two words'; do
    printf '%s\n' \
      "{\"type\":\"user\",\"isSidechain\":false,\"message\":{\"role\":\"user\",\"content\":\"<command-name>/model</command-name>\\n<command-args>$bad</command-args>\"}}" \
      > "$transcript"
    : > "$CCMORPH_TEST_LOG"
    _ccm_launch -a proxy --resume "$session_id" || {
      rm -rf "$test_home"
      return 1
    }
    actual="$(<"$CCMORPH_TEST_LOG")"
    assert_contains "$actual" 'MODEL_ENV=bootstrap-model' \
      "a transcript model shaped as ${(qqq)bad} must fall back to the profile default" || rc=1
  done

  rm -rf "$test_home"
  return $rc
}

fake_empty_model_listing() {
  printf '%s\n' '#!/bin/sh' 'cat <<JSON' '{"data":[]}' 'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  make_fake_curl_probe_aware
}

fake_gateway_picker() {
  fake_gateway
  fake_fzf
  write_apikey_conf gw 'api_key=sk_prod_test' 'base_url=https://gateway.invalid'
}

fake_adapter_profile() {
  fake_gateway
  fake_adapter
  write_apikey_conf gw \
    'api_key=sk_prod_test' 'base_url=https://gateway.invalid' 'adapter=true'
}

write_proxy_model_conf() {
  printf '%s\n' 'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' \
    "model=$2" > "$HOME/.config/ccmorph/$1.conf"
}

write_apikey_conf() {
  local name="$1"
  shift
  printf '%s\n' 'type=apikey' "$@" > "$HOME/.config/ccmorph/$name.conf"
}

# Appends manual context_window.<model>=<value> lines to an EXISTING profile
# conf (the profile's own .conf is now the sole store -- no more global
# registry). Usage: write_profile_context <name> model=value [model=value ...]
write_profile_context() {
  local name="$1"
  shift
  python3 - "$HOME/.config/ccmorph/$name.conf" "$@" <<'PYCTX'
from pathlib import Path
import sys
p = Path(sys.argv[1])
updates = dict(pair.split("=", 1) for pair in sys.argv[2:])
lines = p.read_text().split("\n") if p.exists() else []
lines = [line for line in lines if line.partition("=")[0].removeprefix("context_window.") not in updates]
lines.extend(f"context_window.{key}={value}" for key, value in updates.items())
p.write_text("\n".join(lines) + "\n")
PYCTX
}

# Writes a context_discovered=<json> blob whose route fingerprint matches the
# profile's CURRENT conf contents, so resolve()'s discovery lookup (which
# includes glob-pattern matching, unlike manual context_window.* keys) accepts
# it. The route hash restates ctxwindow.RouteFingerprint; a drift fails the
# tests that read the record back.
write_profile_discovered() {
  local name="$1"
  shift
  local models_json="{"
  local pair model value sep=""
  for pair in "$@"; do
    model="${pair%%=*}"
    value="${pair#*=}"
    models_json+="${sep}\"${model}\":${value}"
    sep=","
  done
  models_json+="}"
  CCMORPH_STATE_DIR="$HOME/.config/ccmorph" python3 - "$name" "$models_json" <<'PY'
import hashlib, json, os, re, sys
name, models = sys.argv[1], json.loads(sys.argv[2])
path = os.path.join(os.environ["CCMORPH_STATE_DIR"], name + ".conf")
lines = [l for l in open(path).read().split("\n") if l and not l.startswith("context_discovered=")]
fields = dict(l.split("=", 1) for l in lines if "=" in l and not l.startswith("#"))
route = {k: fields.get(k, "") for k in ("type", "base_url", "provider", "adapter", "api_key", "token")}
choice = re.compile(r"env\.ANTHROPIC_(?:DEFAULT_[A-Z]+_MODEL(?:_NAME|_DESCRIPTION)?|SMALL_FAST_MODEL|MODEL)")
route.update({k: v for k, v in fields.items() if k.startswith("env.ANTHROPIC_") and not choice.fullmatch(k)})
fingerprint = hashlib.sha256(json.dumps(route, sort_keys=True).encode()).hexdigest()
lines.append("context_discovered=" + json.dumps({"route": fingerprint, "models": models}, separators=(",", ":")))
open(path, "w").write("\n".join(lines) + "\n")
PY
}

test_provider_profile_accepts_picker_exclusions() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' 'type=provider' 'provider=codex' 'excluded_models=gpt-5.5,gpt-image-2' > "$HOME/.config/ccmorph/cx.conf"
  source "$CCMORPH_SOURCE"
  local rc=0
  _ccm_read cx || { print -u2 -- "a provider profile must accept excluded_models"; rc=1; }
  rm -rf "$test_home"
  return $rc
}
test_quota_hands_every_profile_to_the_core_with_no_key_in_argv() {
  local test_home rc=0 out
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf apikey 'api_key=sk-test-apikey'
  write_apikey_conf gw 'api_key=sk-test-gw' 'base_url=https://g.invalid' 'monthly_budget_usd=500'
  printf '%s\n' 'type=sub' 'email=a@b.c' > "$HOME/.config/ccmorph/sub.conf"
  printf '%s\n' 'type=token' 'token=token-test' > "$HOME/.config/ccmorph/token.conf"
  printf '%s\n' 'type=provider' 'provider=codex' > "$HOME/.config/ccmorph/cx.conf"
  source "$CCMORPH_SOURCE"
  # ccmorph-core quota echoes its argv and stdin: credentials must arrive on stdin
  # only, and an api_key must never be handed over at all.
  mkdir -p "$test_home/libexec"
  # Everything but quota reaches the real core (profile-read parses each conf).
  printf '%s\n' '#!/bin/sh' '[ "$1" = quota ] || exec "'"$_CCMORPH_LIBEXEC_DIR"'/ccmorph-core" "$@"' 'echo "argv:$*"' 'cat' > "$test_home/libexec/ccmorph-core"
  chmod +x "$test_home/libexec/ccmorph-core"
  local _CCMORPH_LIBEXEC_DIR="$test_home/libexec"
  out=$(ccmorph quota)
  local want="argv:quota"$'\n'
  # An API-key row carries its base URL and key (fifth field) for the balance
  # read; like a token, the key travels on stdin only, never in argv.
  want+="apikey"$'\t'"gateway"$'\t'$'\t'$'\t'"sk-test-apikey"$'\n'
  want+="cx"$'\t'"codex"$'\t'"${_CCMORPH_DIR}/auth/cx"$'\t'$'\n'
  want+="gw"$'\t'"gateway"$'\t'"https://g.invalid"$'\t'"500"$'\t'"sk-test-gw"$'\n'
  want+="proxy"$'\t'"gateway"$'\t'"http://proxy.invalid"$'\t'$'\t'"test-key"$'\n'
  want+="sub"$'\t'"sub"$'\t'"${_CCMORPH_PROFILE_DIRS}/sub"$'\t'$'\n'
  want+="token"$'\t'"token"$'\t'"${_CCMORPH_PROFILE_DIRS}/token"$'\t'"token-test"
  [[ "$out" == "$want" ]] || { print -u2 -- "unexpected quota input: $out"; rc=1; }
  [[ "${${(f)out}[1]}" != *sk-test* ]] || { print -u2 -- 'an API key reached argv'; rc=1; }
  out=$(ccmorph quota --json apikey)
  [[ "$out" == "argv:quota --json"$'\n'"apikey"$'\t'"gateway"$'\t'$'\t'$'\t'"sk-test-apikey" ]] || {
    print -u2 -- "unexpected --json quota input: $out"; rc=1
  }
  out=$(ccmorph quota apikey --json)
  [[ "$out" == "argv:quota --json"$'\n'"apikey"$'\t'"gateway"$'\t'$'\t'$'\t'"sk-test-apikey" ]] || {
    print -u2 -- "a flag after the profile must work too: $out"; rc=1
  }
  ccmorph quota --bogus >/dev/null 2>&1 && { print -u2 -- 'an unknown flag must be refused'; rc=1 }
  ccmorph quota a b >/dev/null 2>&1 && { print -u2 -- 'a second profile must be refused'; rc=1 }
  rm -rf "$test_home"
  return $rc
}
test_every_profile_keeps_its_own_secure_storage() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf apikey 'api_key=sk-test-apikey' 'base_url=https://api.deepseek.com'
  write_apikey_conf native 'api_key=sk-test-native'
  printf '%s\n' 'type=sub' 'email=a@b.c' > "$HOME/.config/ccmorph/sub.conf"
  printf '%s\n' 'type=token' 'token=token-test' > "$HOME/.config/ccmorph/token.conf"
  source "$CCMORPH_SOURCE"

  # A shared secure-storage namespace hands one profile's claude.ai sign-in to
  # every other profile. Claude Code keys the store by CLAUDE_CONFIG_DIR instead.
  local profile actual rc=0
  for profile in apikey sub token proxy; do
    actual=$(ccmorph _env "$profile") || {
      print -u2 -- "profile '$profile' must produce an environment"
      rc=1
      continue
    }
    assert_not_contains "$actual" "CLAUDE_SECURESTORAGE_CONFIG_DIR=" \
      "profile '$profile' must not share a secure-storage namespace" || rc=1
    assert_contains "$actual" "CLAUDE_CONFIG_DIR=$HOME/.config/ccmorph/profiles/$profile" \
      "profile '$profile' must own its config dir" || rc=1
  done
  rm -rf "$test_home"
  return $rc
}

test_apikey_profile_exports_gateway_base_url() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf gw \
    'api_key=sk_prod_test' \
    'base_url=https://gateway.invalid' \
    'env.CLAUDE_CODE_MAX_CONTEXT_TOKENS=200000'
  source "$CCMORPH_SOURCE"

  local actual rc=0
  actual=$(ccmorph _env gw) || {
    print -u2 -- 'a gateway apikey profile must produce an environment'
    rm -rf "$test_home"
    return 1
  }

  assert_contains \
    "$actual" \
    'ANTHROPIC_BASE_URL=https://gateway.invalid' \
    'an apikey profile with base_url must point Claude Code at the gateway' || rc=1
  assert_contains \
    "$actual" \
    'ANTHROPIC_API_KEY=sk_prod_test' \
    'a gateway apikey profile must export its key' || rc=1
  assert_contains \
    "$actual" \
    'CLAUDE_CODE_MAX_CONTEXT_TOKENS=200000' \
    'apikey profiles must honour the env.* allowlist' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_profile_advisor_disable_reaches_launch_without_leaking() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf gw 'api_key=test-key' 'base_url=https://gateway.invalid' \
    'env.CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1'
  # A native endpoint, so the adapter-route default does not mask a leak.
  write_apikey_conf other 'api_key=test-key' 'base_url=https://api.anthropic.com'
  source "$CCMORPH_SOURCE"

  local actual rc=0
  actual=$(ccmorph _env gw) || rc=1
  assert_contains "$actual" 'CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1' \
    'a profile must be able to disable the native advisor' || rc=1
  ccmorph run gw >/dev/null 2>&1 || rc=1
  assert_contains "$(<"$CCMORPH_TEST_LOG")" 'DISABLE_ADVISOR=1' \
    'the native child must receive the declared advisor control' || rc=1
  : > "$CCMORPH_TEST_LOG"
  CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1 ccmorph run other >/dev/null 2>&1 || rc=1
  assert_contains "$(<"$CCMORPH_TEST_LOG")" 'DISABLE_ADVISOR=<unset>' \
    'an ambient advisor disable must not leak into another profile' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_profile_simple_mode_reaches_launch_without_leaking() {
  # A local-model profile opts into Claude Code's minimal mode through the env
  # channel, never argv (the launch contract passes arguments through untouched).
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf local 'api_key=test-key' 'base_url=http://127.0.0.1:9' \
    'env.CLAUDE_CODE_SIMPLE=1' 'env.MAX_THINKING_TOKENS=0' \
    'env.CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1'
  write_apikey_conf other 'api_key=test-key' 'base_url=https://gateway.invalid'
  source "$CCMORPH_SOURCE"

  local actual rc=0
  actual=$(ccmorph _env local) || rc=1
  assert_contains "$actual" 'CLAUDE_CODE_SIMPLE=1' \
    'a profile must be able to select minimal mode' || rc=1
  assert_contains "$actual" 'CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1' \
    'a profile must be able to stop non-essential model calls' || rc=1
  ccmorph run local >/dev/null 2>&1 || rc=1
  assert_contains "$(<"$CCMORPH_TEST_LOG")" 'SIMPLE=1' \
    'the child must receive the declared minimal mode' || rc=1
  : > "$CCMORPH_TEST_LOG"
  ccmorph run other >/dev/null 2>&1 || rc=1
  assert_contains "$(<"$CCMORPH_TEST_LOG")" 'SIMPLE=<unset>' \
    'minimal mode must not leak into another profile' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_apikey_profile_passes_unknown_model_window_flag() {
  # A profile may declare CLAUDE_CODE_DISABLE_UNKNOWN_MODEL_WINDOW_ENFORCEMENT so
  # non-Claude models run to their real limit instead of Claude Code's 200k guess.
  # It must survive the env.* allowlist (regression for the day it was dropped).
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf gw \
    'api_key=sk_prod_test' \
    'base_url=https://gateway.invalid' \
    'env.CLAUDE_CODE_DISABLE_UNKNOWN_MODEL_WINDOW_ENFORCEMENT=1'
  source "$CCMORPH_SOURCE"

  local actual rc=0
  actual=$(ccmorph _env gw) || {
    print -u2 -- 'a gateway apikey profile must produce an environment'
    rm -rf "$test_home"
    return 1
  }
  assert_contains \
    "$actual" \
    'CLAUDE_CODE_DISABLE_UNKNOWN_MODEL_WINDOW_ENFORCEMENT=1' \
    'the unknown-model-window flag must survive the env.* allowlist' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_profile_may_pin_one_model_picker_row() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf gw \
    'api_key=sk_prod_test' \
    'base_url=https://gateway.invalid' \
    'env.ANTHROPIC_CUSTOM_MODEL_OPTION=claude-opus-4-8[1m]' \
    'env.ANTHROPIC_CUSTOM_MODEL_OPTION_NAME=Opus 4.8 (1M)' \
    'env.ANTHROPIC_CUSTOM_MODEL_OPTION_DESCRIPTION=this endpoint, 1M window' \
    'env.ANTHROPIC_DEFAULT_OPUS_MODEL=claude-opus-4-8[1m]' \
    'env.ANTHROPIC_DEFAULT_OPUS_MODEL_NAME=Opus 4.8 (1M context)' \
    'env.ANTHROPIC_DEFAULT_OPUS_MODEL_DESCRIPTION=1M window through the gateway'
  source "$CCMORPH_SOURCE"

  local actual rc=0
  actual=$(ccmorph _env gw) || {
    print -u2 -- 'a profile pinning a picker row must still produce an environment'
    rm -rf "$test_home"
    return 1
  }

  assert_contains \
    "$actual" \
    'ANTHROPIC_CUSTOM_MODEL_OPTION=claude-opus-4-8[1m]' \
    'a profile must be able to pin the model id of one picker row' || rc=1
  assert_contains \
    "$actual" \
    'ANTHROPIC_CUSTOM_MODEL_OPTION_NAME=Opus 4.8 (1M)' \
    'a pinned row must be able to carry its own label' || rc=1
  assert_contains \
    "$actual" \
    'ANTHROPIC_CUSTOM_MODEL_OPTION_DESCRIPTION=this endpoint, 1M window' \
    'a pinned row must be able to carry its own description' || rc=1
  assert_contains \
    "$actual" \
    'ANTHROPIC_DEFAULT_OPUS_MODEL=claude-opus-4-8[1m]' \
    'a profile must be able to pin the native Opus family alias' || rc=1
  assert_contains \
    "$actual" \
    'ANTHROPIC_DEFAULT_OPUS_MODEL_NAME=Opus 4.8 (1M context)' \
    'the pinned Opus alias must carry its own label' || rc=1
  assert_contains \
    "$actual" \
    'ANTHROPIC_DEFAULT_OPUS_MODEL_DESCRIPTION=1M window through the gateway' \
    'the pinned Opus alias must carry its own description' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_apikey_profile_without_model_defers_to_claude_code() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf native 'api_key=sk-test-native'
  source "$CCMORPH_SOURCE"

  _ccm_launch -a native prompt || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")"
  local rc=0
  assert_not_contains \
    "$actual" \
    '--model' \
    'an apikey profile with no model must let Claude Code own model selection' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_launch_names_a_rejected_native_key_before_the_session_opens() {
  # GH-255: a native apikey profile gets no model picker, so a key Anthropic
  # rejected still opened a session whose first message then died on Claude
  # Code's own "Fix external API key" line. The launch must ask Anthropic
  # itself and stop with the wording a gateway profile already gets.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf anth 'api_key=k-issue-255-test-key'
  source "$CCMORPH_SOURCE"
  local rc=0 out st

  # Anthropic rejects the key: the launch stops before claude starts.
  make_fake_curl_status 401
  out=$(_ccm_launch -a anth prompt 2>&1)
  st=$?
  (( st != 0 )) || { print -u2 -- 'a rejected key must stop the launch'; rc=1; }
  assert_contains "$out" "'https://api.anthropic.com' rejected the API key for 'anth' (HTTP 401)" \
    'the rejection must use the wording a gateway profile gets' || rc=1
  assert_contains "$out" 'replace it with: ccmorph config anth' \
    'the rejection must name the command that fixes it' || rc=1
  [[ ! -s "$CCMORPH_TEST_LOG" ]] || { print -u2 -- 'claude started on a rejected key'; rc=1; }

  # A launch that opens no session asks nothing about the key: a Claude
  # subcommand, and Claude's version printout, pass their arguments through
  # untouched (INTENT promise 6) -- there is no first message for a rejected
  # key to kill, so the launch must not stop on one.
  : > "$CCMORPH_TEST_LOG"
  CCMORPH_SUBCOMMAND_LAUNCH=1 _ccm_launch -a anth mcp list >/dev/null 2>&1 || {
    print -u2 -- 'a subcommand launch on a rejected key must still reach claude'
    rc=1
  }
  [[ -s "$CCMORPH_TEST_LOG" ]] || { print -u2 -- 'claude did not start for a subcommand launch'; rc=1; }
  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a anth --version >/dev/null 2>&1 || {
    print -u2 -- 'a version launch on a rejected key must still reach claude'
    rc=1
  }
  [[ -s "$CCMORPH_TEST_LOG" ]] || { print -u2 -- 'claude did not start for a version launch'; rc=1; }

  # A flag-shaped option VALUE is not a version request (#334): in
  # `--system-prompt --version`, the version spelling is the prompt text the
  # option owns, and the launch opens a session -- so the rejection must stop
  # it exactly as it does for any other session-opening argv. The arity that
  # says --system-prompt owns a value comes from the installed claude's own
  # Options section.
  fake_claude_help
  : > "$CCMORPH_TEST_LOG"
  out=$(_ccm_launch -a anth --system-prompt --version -p hello 2>&1)
  st=$?
  (( st != 0 )) || { print -u2 -- 'a flag-shaped option value must not skip the key check'; rc=1; }
  assert_contains "$out" "'https://api.anthropic.com' rejected the API key for 'anth' (HTTP 401)" \
    'the rejection must use the wording a gateway profile gets' || rc=1
  [[ ! -s "$CCMORPH_TEST_LOG" ]] || { print -u2 -- 'claude started on a rejected key behind a flag-shaped value'; rc=1; }

  # A key Anthropic accepts still starts the session, with nothing in the way.
  make_fake_curl_status 200
  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a anth prompt >/dev/null 2>&1 || { print -u2 -- 'an accepted key must still start the session'; rc=1; }
  [[ -s "$CCMORPH_TEST_LOG" ]] || { print -u2 -- 'claude did not start on an accepted key'; rc=1; }

  rm -rf "$test_home"
  return $rc
}

test_apikey_profile_with_model_injects_it() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf gw \
    'api_key=sk_prod_test' \
    'base_url=https://gateway.invalid' \
    'model=gateway-claude'
  source "$CCMORPH_SOURCE"

  _ccm_launch -a gw prompt || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")"
  local rc=0
  assert_contains "$actual" $'ARG\tprompt\nSUBAGENT' \
    'a configured apikey model must be injected for the gateway backend' || rc=1
  assert_contains "$actual" 'MODEL_ENV=gateway-claude' \
    'a configured apikey model must be injected for the gateway backend' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_apikey_explicit_model_overrides_profile_model() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf gw \
    'api_key=sk_prod_test' \
    'base_url=https://gateway.invalid' \
    'model=profile-default'
  source "$CCMORPH_SOURCE"

  _ccm_launch -a gw --model other-backend-model prompt || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(grep '^ARG' "$CCMORPH_TEST_LOG")"
  local rc=0
  assert_contains \
    "$actual" \
    '--model' \
    'an explicit --model must reach Claude Code' || rc=1
  assert_not_contains \
    "$actual" \
    'profile-default' \
    'an explicit --model must suppress the profile model, not stack with it' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_apikey_without_model_passes_explicit_model_through() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf native 'api_key=sk-test-native'
  write_profile_discovered native claude-opus-5=1000000
  source "$CCMORPH_SOURCE"
  _ccm_probe_nudge() { print -r -- "$1" > "$HOME/probe-nudge"; }

  _ccm_launch -a native --model some-model prompt || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")"
  local rc=0
  assert_contains \
    "$actual" \
    $'--model\tsome-model' \
    'a modelless apikey profile must still forward an explicit --model' || rc=1

  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a native --model claude-opus-5 prompt || rc=1
  actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" $'--model\tclaude-opus-5' \
    'a native Claude model must reach Claude Code' || rc=1
  assert_not_contains "$actual" 'claude-opus-5[1m]' \
    'ccmorph must not rewrite a native Claude model from probe state' || rc=1
  assert_not_contains "$actual" '"autoCompactWindow":1000000' \
    'probe state must not override native Claude context sizing' || rc=1
  assert_not_contains "$actual" 'ccmorph probe' \
    'native Claude models must leave context discovery to Claude Code' || rc=1
  [[ ! -e "$HOME/probe-nudge" ]] || {
    print -u2 -- 'a native Claude model must not schedule ccmorph discovery'
    rc=1
  }

  print -r -- 'context_window.claude-opus-5=300000' >> "$HOME/.config/ccmorph/native.conf"
  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a native --model claude-opus-5 prompt || rc=1
  # An explicit --model is per-session: parallel sessions share one settings.json,
  # so its budget rides the environment rather than the file.
  assert_contains "$(<"$CCMORPH_TEST_LOG")" 'AUTO_COMPACT=300000' \
    'an explicit native context override must still be honored' || rc=1
  rm -rf "$test_home"
  return $rc
}

# --- adapter contract -------------------------------------------------------
# A profile may declare that its endpoint needs a dialect adapter in front of it.
# The profile keeps its REAL base_url; only the environment handed to Claude Code
# is redirected. That keeps `ccmorph _env` truthful for every other consumer.

test_a_legacy_transport_key_is_reported_and_ignored() {
  # `transport=`, `forward_ip=`, `subagent_model=`, `lean=` and `role=` were all
  # removed, not reserved. An unknown key is fatal here, so a conf written before
  # any of these removals would stop launching — the one outcome a removal must
  # not cause. Each loads, says once what was removed, and carries on with the key
  # absent. `role` lost its arm when roles were removed wholesale, so it fell to
  # the unknown-key error instead of warning like its siblings (GH-425).
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf gw 'api_key=sk-test' 'base_url=https://g.invalid' \
    'adapter=true' 'transport=runner-token@east' 'forward_ip=192.0.2.46' \
    'subagent_model=legacy-subagent-model' 'lean=true' 'role=worker'
  source "$CCMORPH_SOURCE"

  local rc=0 err
  err=$(_ccm_read gw 2>&1 >/dev/null) || {
    print -u2 -- 'a conf still declaring legacy keys must still load'
    rc=1
  }
  assert_contains "$err" 'transport= was removed' \
    'the removal must name itself on stderr' || rc=1
  assert_contains "$err" 'HTTPS_PROXY' \
    'the line must say what to do instead' || rc=1
  assert_contains "$err" 'forward_ip= was removed' \
    'the forward_ip removal must name itself on stderr' || rc=1
  assert_contains "$err" 'subagent_model= was removed' \
    'the subagent_model removal must name itself on stderr' || rc=1
  assert_contains "$err" 'lean= was removed' \
    'the lean removal must name itself on stderr' || rc=1
  assert_contains "$err" 'role= was removed' \
    'the role removal must name itself on stderr (GH-425)' || rc=1
  _ccm_read gw 2>/dev/null
  local _legacy_k
  for _legacy_k in transport forward_ip subagent_model lean role; do
    [[ -z "${_ccm[$_legacy_k]:-}" ]] || {
      print -u2 -- "the removed key '$_legacy_k' must not survive into the profile; got ${(qqq)_ccm[$_legacy_k]}"
      rc=1
    }
  done
  _ccm_validate_loaded gw || {
    print -u2 -- 'a profile carrying legacy keys must still validate'
    rc=1
  }
  unset _ccm

  # The earlier rename carries NO back-compat alias either: a profile still
  # writing `via=` is rejected as invalid rather than silently ignored.
  write_apikey_conf old 'api_key=sk-test' 'base_url=https://g.invalid' \
    'via=runner-token@east'
  if _ccm_read old 2>/dev/null && _ccm_validate_loaded old; then
    print -u2 -- 'the old `via=` key must no longer be recognised'
    rc=1
  fi
  unset _ccm
  rm -rf "$test_home"
  return $rc
}

test_key_prints_the_api_key_for_an_apikey_account() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf gw 'api_key=sk-test-value' 'base_url=https://g.invalid'
  source "$CCMORPH_SOURCE"

  local rc=0 out
  out=$(ccmorph get gw api_key) || rc=1
  if [[ "$out" != 'sk-test-value' ]]; then
    print -u2 -- "key must print the api key bare; got ${(qqq)out}"
    rc=1
  fi
  rm -rf "$test_home"
  return $rc
}

test_key_does_not_provision_claude_profile_state() {
  # `_env` reaches a key only by calling _ccm_setup_dir, which creates the
  # profile dir, 11 shared symlinks and .claude.json. A non-Claude consumer
  # (Pi reads gateway keys through this) must not trigger any of that.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf gw 'api_key=sk-test-value' 'base_url=https://g.invalid'
  source "$CCMORPH_SOURCE"

  local rc=0
  ccmorph get gw api_key >/dev/null || rc=1
  if [[ -e "$test_home/.config/ccmorph/profiles/gw" ]]; then
    print -u2 -- 'reading a key must not provision Claude profile state'
    rc=1
  fi
  rm -rf "$test_home"
  return $rc
}

# `get <profile> api_key` replaced `key`, `token`, and `cred`. What must hold:
# one command answers for whichever credential the profile actually holds, and
# the user never has to know which kind it is before choosing a command.
test_secret_prints_whichever_secret_the_account_holds() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  print -r -- $'type=token\ntoken=tok-secret' > "$test_home/.config/ccmorph/tok.conf"
  write_apikey_conf ak 'api_key=key-secret' 'base_url=https://g.invalid'
  source "$CCMORPH_SOURCE"

  local rc=0 got
  got=$(ccmorph get tok api_key) || {
    print -u2 -- 'secret must succeed on a token profile'
    rm -rf "$test_home"; return 1
  }
  [[ "$got" == tok-secret ]] || {
    print -u2 -- "secret must print a token profile's token (got: $got)"
    rc=1
  }
  got=$(ccmorph get ak api_key) || {
    print -u2 -- 'secret must succeed on an apikey profile'
    rm -rf "$test_home"; return 1
  }
  [[ "$got" == key-secret ]] || {
    print -u2 -- "secret must print an apikey profile's key (got: $got)"
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

# A sub profile authenticates by browser login and stores no credential in the conf,
# so there is nothing to print. That is a refusal with an explanation, not a success.
test_secret_refuses_an_account_that_stores_no_secret() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  print -r -- $'type=sub\nemail=a@b.invalid' > "$test_home/.config/ccmorph/s.conf"
  source "$CCMORPH_SOURCE"

  local rc=0 err
  err=$(ccmorph get s api_key 2>&1) && {
    print -u2 -- 'secret must fail on an profile that stores no credential'
    rc=1
  }
  assert_contains "$err" 'login' \
    'the refusal must say how a sub profile does authenticate' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_an_unreachable_endpoint_names_the_network_not_an_exception() {
  # ccmorph no longer probes reachability — there is nothing left to decide with
  # it — so this message now rides on the request that genuinely failed. It must
  # still lead with what the USER can act on: the endpoint, and the network that
  # is probably off, never a variable or a curl exit code.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  write_curl_mock 'return 7'

  printf '%s\n' 'type=proxy' 'base_url=http://unreachable.invalid' 'api_key=k' \
    'model=m' > "$HOME/.config/ccmorph/dead.conf"

  local err fail=0
  err=$(_ccm_gw_models_json dead 2>&1 >/dev/null) && {
    print -u2 -- 'an unreachable endpoint must fail model discovery'
    fail=1
  }
  assert_contains "$err" 'unreachable.invalid' \
    'the failure must name the endpoint that did not answer' || fail=1
  assert_contains "$err" 'private network' \
    'the failure must tell the user how to fix it' || fail=1
  rm -rf "$test_home"
  return $fail
}

test_models_names_each_cause_of_an_unreachable_gateway_issue_260() {
  # GH-260: models told every unreachable gateway to connect a private network.
  # Each cause is named with its host and port; only silence gets that advice;
  # curl's own words never reach the person.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  local row base code complaint want advice err fail=0
  for row in \
    'https://gw.example.internal|6|curl: (6) Could not resolve host: gw.example.internal|name not found: gw.example.internal port 443|no' \
    'http://127.0.0.1:9443|7|curl: (7) Failed to connect to 127.0.0.1 port 9443: Connection refused|connection refused: 127.0.0.1 port 9443|no' \
    'https://127.0.0.1:18080|35|curl: (35) OpenSSL/3.0.13: error:0A00010B:SSL routines::wrong version number|secure connection failed: 127.0.0.1 port 18080|no' \
    'https://gw.example|51|curl: (51) SSL: no alternative certificate subject name matches target hostname|secure connection failed: gw.example port 443|no' \
    'http://10.255.255.1:8080|28|curl: (28) Operation timed out after 20002 milliseconds with 0 bytes received|no answer from 10.255.255.1 port 8080 after 20 seconds|yes'
  do
    IFS='|' read -r base code complaint want advice <<< "$row"
    printf '%s\n' 'type=apikey' "base_url=$base" 'api_key=k' 'model=m' > "$HOME/.config/ccmorph/gw260.conf"
    write_curl_mock "print -u2 -r -- ${(q)complaint}; return $code"
    err=$(ccmorph models gw260 2>&1 >/dev/null) && { print -u2 -- "[$code] models must fail"; fail=1; }
    assert_contains "$err" "could not reach '$base' — $want" "[$code] the cause must be named with its host and port" || fail=1
    if [[ $advice == yes ]]; then
      assert_contains "$err" 'private network' "[$code] silence keeps the private-network advice" || fail=1
    else
      assert_not_contains "$err" 'network' "[$code] an answered failure is not a network problem" || fail=1
    fi
    assert_not_contains "$err" 'curl:' "[$code] curl's own words must not reach the person" || fail=1
  done
  rm -rf "$test_home"
  return $fail
}

test_env_reports_the_real_endpoint_not_the_adapter() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  write_apikey_conf gw \
    'api_key=sk_prod_test' \
    'base_url=https://gateway.invalid' \
    'adapter=true'
  source "$CCMORPH_SOURCE"

  local actual rc=0
  actual=$(ccmorph _env gw) || {
    rm -rf "$test_home"
    return 1
  }
  # _env is consumed by other tooling, including the adapter itself to learn its
  # own upstream. It must never report the local redirect.
  assert_contains "$actual" 'ANTHROPIC_BASE_URL=https://gateway.invalid' \
    '_env must report the profile'"'"'s real endpoint' || rc=1
  assert_not_contains "$actual" '127.0.0.1' \
    '_env must not report a local adapter address' || rc=1
  rm -rf "$test_home"
  return $rc
}

# A stand-in adapter at the path ccmorph resolves, so no PATH tricks are needed.
# Records its argv, announces a port, idles, and marks the fact it was stopped.
fake_adapter() {
  write_fake_adapter \
    'printf "%s\n" "$@" >> "$HOME/adapter.argv"' \
    'trap "echo stopped >> $HOME/adapter.stopped; exit 0" TERM INT' \
    'echo "PORT=45999"'
}

# An adapter that fails before announcing a port: the launch must abort.
fake_adapter_broken() {
  printf '%s\n' '#!/bin/sh' 'echo "boom" >&2' 'exit 1' \
    > "$HOME/.config/ccmorph/libexec/ccmorph-adapter"
  chmod +x "$HOME/.config/ccmorph/libexec/ccmorph-adapter"
}

# The port the picker test's launch reads, named like its siblings so
# test_adapter_doubles_die_with_a_killed_launcher installs it too.
fake_adapter_picker_port() {
  write_fake_adapter 'echo PORT=49123' 'trap "exit 0" TERM INT'
}

# A recording stub proves adapter launch does not invoke tmux for placement.
fake_recording_tmux() {
  printf '%s\n' \
    '#!/bin/sh' \
    'printf "%s\n" "$*" >> "$HOME/tmux.argv"' \
    'case "$1" in' \
    '  list-sessions) exit 0 ;;' \
    '  new-session)' \
    '    shift' \
    '    while [ "$1" != "--" ]; do shift; done' \
    '    shift' \
    '    ( eval "$1" ) &' \
    '    printf "%s\n" "$!" > "$HOME/tmux.pid"' \
    '    ;;' \
    '  kill-session)' \
    '    kill "$(cat "$HOME/tmux.pid")" 2>/dev/null || :' \
    '    ;;' \
    'esac' \
    > "$HOME/bin/tmux"
  chmod +x "$HOME/bin/tmux"
}

test_adapter_redirects_claude_to_the_local_port() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  fake_adapter
  # The Gate runs this suite from a terminal, and a terminal is the launcher's
  # condition for asking a model-less routed route to choose a model
  # (ccmorph.sh: `needs_adapter && ask_missing_model && -t 0 && -t 2`). Without
  # the fake picker this fixture fell through to the operator's real fzf and the
  # suite waited on it until someone killed it (#222). The choice is not what this
  # test is about; the fake answers from the fixture's own rows.
  fake_fzf
  write_apikey_conf gw \
    'api_key=sk_prod_test' 'base_url=https://gateway.invalid' 'adapter=true'
  source "$CCMORPH_SOURCE"

  _ccm_launch -a gw prompt || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")"
  local rc=0
  assert_contains "$actual" 'BASE_URL=http://127.0.0.1:45999' \
    'Claude Code must be pointed at the adapter, not the real endpoint' || rc=1
  assert_contains "$actual" 'API_KEY=sk_prod_test' \
    "the profile's own key must still be used" || rc=1
  # The adapter is told which profile to serve, never handed the credential.
  assert_contains "$(<"$HOME/adapter.argv")" 'gw' \
    'the adapter must receive the profile name' || rc=1
  assert_not_contains "$(<"$HOME/adapter.argv")" 'sk_prod_test' \
    'the credential must never appear in adapter argv' || rc=1
  rm -rf "$test_home"
  return $rc
}

# A picker sentinel: it stands where a real fzf would be found and fails at once,
# so a fixture that falls through to a picker fails the test instead of blocking
# it on terminal input. It records the attempt to a path of the caller's choosing,
# because the suite it guards installs a scratch HOME of its own.
fzf_sentinel() {
  local dir="$1" ran="$2"
  mkdir -p "$dir"
  printf '%s\n' \
    '#!/bin/sh' \
    "printf 'reached\n' >> '$ran'" \
    'exit 1' \
    > "$dir/fzf"
  chmod +x "$dir/fzf"
}

# Run a command with a pty as stdin, stdout and stderr, as a terminal does, and
# leave what the terminal saw in $1. A test cannot fake `-t`, so a terminal is the
# only way to reproduce the launcher's own condition for asking a model-less
# routed route to pick a model. The pty is drained (the launch can out-talk the
# terminal buffer) and the child is killed at the deadline -- 45 s of idle
# machine, longer while the load is high, so a busy fleet is not a suite failure
# (#365) -- so a fixture that waits on input cannot hang the suite again. The
# runner itself is tests/under_a_terminal.py, so its deadline is tested there.
run_under_a_terminal() {
  local out="$1"
  shift
  python3 "$SCRIPT_DIR/under_a_terminal.py" "$@" > "$out" 2>&1
}

# The adapter-redirect test again, but launched the way the remote Gate launches
# the suite: from a terminal. Both stdin and stderr are a pty there, which is the
# launcher's condition for opening the model picker on a model-less routed route
# (ccmorph.sh: `needs_adapter && ask_missing_model && -t 0 && -t 2`). Without a
# picker of its own the fixture reached the operator's real fzf, and the suite sat
# on that child until someone killed it (#222: 7m58s, exit 70).
#
# It runs the test itself, in its own suite process, so the assertions under the
# terminal are the endpoint, credential and adapter-argument ones already there --
# a copy could drift from them. The sentinel goes on PATH behind the fixture's own
# bin/: setup_home keeps $HOME/bin first, so a repaired launch answers from the
# fixture's fake picker, and anything else it reaches is the failure this test
# exists for.
test_adapter_redirect_under_a_terminal_never_reaches_the_operators_picker() {
  local test_home rc=0
  test_home=$(mktemp -d)
  local sentinel_dir="$test_home/sentinel" sentinel_ran="$test_home/sentinel.ran"
  fzf_sentinel "$sentinel_dir" "$sentinel_ran"
  local target=test_adapter_redirects_claude_to_the_local_port
  local suite="$SCRIPT_DIR/ccmorph_test.zsh" out="$test_home/terminal.log"
  # The wrapper can run on any parent shard. Its child selects one test, so
  # give it a single shard rather than inheriting one that skips the fixture.

  # The probe allocates a pty and gives both ends back; a runner that refuses one
  # says why, and that reason is printed rather than silenced -- the fallback is a
  # weaker trigger, not evidence of the terminal case.
  local probe
  if probe=$(python3 -c 'import os, pty; m, s = pty.openpty(); os.close(m); os.close(s)' 2>&1); then
    run_under_a_terminal "$out" env PATH="$sentinel_dir:$PATH" \
      CCMORPH_TEST_FILTER="$target" CCMORPH_TEST_SHARD=0/1 CCMORPH_TEST_JOBS=1 \
      zsh "$suite" || rc=1
  else
    # A sandboxed runner can refuse pty allocation. The launcher's own
    # _CCMORPH_INTERACTIVE seam enters the same picker branch, so the launch
    # under test is still the one that asks; only how the terminal is simulated
    # changes.
    print -u2 -- "$probe"
    print -u2 -- 'note: no pty here; driving the model picker through' \
      '_CCMORPH_INTERACTIVE (this run is not PTY evidence)'
    env PATH="$sentinel_dir:$PATH" _CCMORPH_INTERACTIVE=1 \
      CCMORPH_TEST_FILTER="$target" CCMORPH_TEST_SHARD=0/1 CCMORPH_TEST_JOBS=1 \
      zsh "$suite" > "$out" 2>&1 || rc=1
  fi
  [[ ! -e "$sentinel_ran" ]] || {
    print -u2 -- 'the launch reached a picker outside the fixture; it must use only fakes'
    rc=1
  }
  # The filter has to have matched that test: a rename would otherwise leave this
  # regression passing on an empty run.
  assert_contains "$(<"$out")" 'All 1 tests passed' \
    'the adapter-redirect test must complete under a terminal' || rc=1
  assert_contains "$(<"$out")" 'Gateway ready' \
    'a launch behind the adapter announces its gateway on a terminal' || rc=1
  rm -rf "$test_home"
  return $rc
}

# Task tags (#173): the launcher turns CCMORPH_TASK/ATTEMPT into request headers
# for the gateway shim, only through the adapter, only in shapes the shim accepts, and
# never lets the variables reach the session's own children.
task_stub_claude() {
  printf '%s\n' '#!/bin/sh' \
    '{ printf "HDRS=<%s>\n" "${ANTHROPIC_CUSTOM_HEADERS-unset}"' \
    '  printf "TASK=<%s> ATTEMPT=<%s>\n" "${CCMORPH_TASK-unset}" "${CCMORPH_ATTEMPT-unset}"' \
    '  printf "PARENT_ENV=<%s>\n" "${CLAUDE_CODE_SESSION_ID-unset}"' \
    '  printf "PCT=<%s>\n" "${CLAUDE_AUTOCOMPACT_PCT_OVERRIDE-unset}"' \
    '} >> "$CCMORPH_TEST_LOG"' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
}

test_task_env_becomes_request_headers_on_an_adapter_launch() {
  local test_home rc=0
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  fake_adapter
  task_stub_claude
  write_apikey_conf gw 'api_key=sk_prod_test' 'base_url=https://gateway.invalid' 'adapter=true'
  source "$CCMORPH_SOURCE"
  CLAUDE_CODE_SESSION_ID=test-parent-1 CCMORPH_TASK=issue-42 CCMORPH_ATTEMPT=2 _ccm_launch -a gw prompt || rc=1
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'x-ccmorph-task: issue-42' 'the task header' || rc=1
  assert_contains "$actual" 'x-ccmorph-attempt: 2' 'the attempt header' || rc=1
  assert_contains "$actual" 'x-ccmorph-parent: test-parent-1' 'the parent header' || rc=1
  assert_contains "$actual" 'PARENT_ENV=<unset>' 'the child must not inherit the parent session id' || rc=1
  assert_contains "$actual" 'TASK=<unset> ATTEMPT=<unset>' 'the session must not inherit the variables' || rc=1
  rm -rf "$test_home"
  return $rc
}

# The launch sets ANTHROPIC_CUSTOM_HEADERS for the task tags and the projection
# strips that key from the generated env block, so without a merge the user's own
# header lines (a tenant id, say, in the profile's settings layer) are dropped by
# exactly the launches that carry a tag (#208). The user's lines come first, then
# the tags.
test_task_tags_merge_with_the_users_own_custom_headers_issue_208() {
  local test_home rc=0
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  fake_adapter
  task_stub_claude
  write_apikey_conf gw 'api_key=sk_prod_test' 'base_url=https://gateway.invalid' 'adapter=true'
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{"env":{"ANTHROPIC_CUSTOM_HEADERS":"x-tenant: acme"}}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.profile.json"
  source "$CCMORPH_SOURCE"
  CCMORPH_TASK=issue-208 _ccm_launch -a gw prompt || rc=1
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" $'x-tenant: acme\nx-ccmorph-task: issue-208' \
    'the user header must be kept in front of the task tag' || rc=1
  rm -rf "$test_home"
  return $rc
}

# The record stream is NUL-framed, so a header value carrying an embedded NUL
# (JSON \u0000) would end its userset record early and the rest of the value
# would be parsed as records of their own -- a settings-layer header must not
# be able to forge a policy record and move the compaction trigger (#208
# review). The framer drops a NUL-bearing record whole; the tags stand alone.
test_a_nul_in_the_users_header_cannot_inject_a_record_issue_208() {
  local test_home rc=0
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  fake_adapter
  task_stub_claude
  write_apikey_conf gw 'api_key=sk_prod_test' 'base_url=https://gateway.invalid' 'adapter=true'
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{"env":{"ANTHROPIC_CUSTOM_HEADERS":"x-tenant: acme\u0000policy\t20"}}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.profile.json"
  source "$CCMORPH_SOURCE"
  CCMORPH_TASK=issue-208 _ccm_launch -a gw prompt || rc=1
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'PCT=<80>' \
    'the fixture policy must set the trigger' || rc=1
  assert_not_contains "$actual" 'PCT=<20>' \
    'text after an embedded NUL must not be parsed as a record' || rc=1
  assert_not_contains "$actual" 'x-tenant' \
    'a NUL-bearing header value is dropped whole, not emitted truncated' || rc=1
  assert_contains "$actual" 'x-ccmorph-task: issue-208' 'the task header' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_no_task_means_no_headers_and_bad_shapes_are_dropped() {
  local test_home rc=0
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  fake_adapter
  task_stub_claude
  write_apikey_conf gw 'api_key=sk_prod_test' 'base_url=https://gateway.invalid' 'adapter=true'
  source "$CCMORPH_SOURCE"
  _ccm_launch -a gw prompt || rc=1
  CLAUDE_CODE_SESSION_ID='bad/session' CCMORPH_TASK=/etc/passwd CCMORPH_ATTEMPT=x _ccm_launch -a gw prompt || rc=1
  [[ "$(grep -c '^HDRS=<unset>$' "$CCMORPH_TEST_LOG")" == 2 ]] || {
    print -u2 -- 'no task, or only malformed values, must leave the headers unset'; rc=1; }
  rm -rf "$test_home"
  return $rc
}

test_a_launch_without_the_adapter_never_carries_task_headers() {
  local test_home rc=0
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  task_stub_claude
  write_apikey_conf direct 'api_key=sk_prod_test' 'base_url=https://api.anthropic.com'
  source "$CCMORPH_SOURCE"
  CCMORPH_TASK=issue-42 _ccm_launch -a direct prompt || rc=1
  assert_contains "$(<"$CCMORPH_TEST_LOG")" 'HDRS=<unset>' 'a direct launch has no shim to read them' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_adapter_is_stopped_when_the_session_ends() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_adapter_profile
  source "$CCMORPH_SOURCE"

  _ccm_launch -a gw prompt >/dev/null 2>&1
  local rc=0
  [[ -s "$HOME/adapter.stopped" ]] || {
    print -u2 -- 'adapter must be stopped when the launch returns'
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

# Launch whatever double is installed as the adapter and say whether it keeps
# the real adapter's lifetime contract against a launcher that dies without
# running any trap: it must announce "$2" as its first stdout line (the line
# the launcher's handshake reads, _ccm_adapter_start), still be alive once it
# has, and be gone within seconds of the launcher it was handed with
# --parent-pid. "$1" picks the flag's spelling: "separate" is what
# _ccm_adapter_start passes, "equals" is what the real adapter's argparse
# accepts just as well.
_double_dies_with_a_killed_launcher() {
  local spelling="$1" announce="$2" out="$HOME/double.out"
  local -a parent
  local launcher double first rc=1
  # The retry count IS the shared bound (0.1 s a pass), named in each loop header
  # so the hang-bound guard reads it as that bound and not a private budget (#457).
  local -i i
  rm -f "$out"
  sleep 30 & launcher=$!
  if [ "$spelling" = equals ]; then
    parent=("--parent-pid=$launcher")
  else
    parent=(--parent-pid "$launcher")
  fi
  "$HOME/.config/ccmorph/libexec/ccmorph-core" adapter gw "${parent[@]}" >"$out" 2>&1 &
  double=$!
  for (( i = 0; i < CCMORPH_TEST_HANG_TIMEOUT * 10; i++ )); do [[ -s "$out" ]] && break; sleep 0.1; done
  first=$(head -n 1 "$out" 2>/dev/null)
  if [ "$first" != "$announce" ]; then
    print -ru2 -- "  expected the announce '$announce', got '${first:-nothing}'"
  elif ! kill -0 "$double" 2>/dev/null; then
    print -ru2 -- "  died before its launcher did"
  else
    kill -KILL "$launcher" 2>/dev/null
    wait "$launcher" 2>/dev/null  # reaped, not a zombie: the double's poll must tell the truth
    for (( i = 0; i < CCMORPH_TEST_HANG_TIMEOUT * 10; i++ )); do kill -0 "$double" 2>/dev/null || break; sleep 0.1; done
    if kill -0 "$double" 2>/dev/null; then
      print -ru2 -- "  outlived its killed launcher"
    else
      rc=0
    fi
  fi
  kill -KILL "$launcher" "$double" 2>/dev/null
  wait "$launcher" "$double" 2>/dev/null
  return $rc
}

test_adapter_doubles_die_with_a_killed_launcher() {
  # The real adapter polls the pid the launcher hands it with --parent-pid and
  # exits once that pid is gone (docs/ARCHITECTURE.md): the launcher's EXIT trap is
  # the only other stop path, and a launcher killed outright runs no trap --
  # the stranding #386 counted. Every double this suite installs must carry the
  # same watchdog, one case per construction point (#373, #395): the hermetic
  # fixture every test inherits, both fake_adapter writers, and the picker
  # test's own port announce. Each case also checks the handshake half -- the
  # announce is the first stdout line and the double is alive to have printed
  # it. The Python suite pins the same contract on fake_adapter.script()
  # (fake_adapter_contract_test.py); this is the zsh twin, and the only case
  # that runs the doubles write_fake_adapter and tests/fake_adapter_serve.sh
  # actually build.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  local rc=0 writer announce
  for writer in hermetic fake_adapter fake_adapter_records_proxy fake_adapter_picker_port; do
    case "$writer" in
      hermetic) announce='NATIVE=1' ;;  # setup_home already wrote it
      fake_adapter) fake_adapter; announce='PORT=45999' ;;
      fake_adapter_records_proxy) fake_adapter_records_proxy; announce='PORT=45999' ;;
      fake_adapter_picker_port) fake_adapter_picker_port; announce='PORT=49123' ;;
    esac
    _double_dies_with_a_killed_launcher separate "$announce" || {
      print -u2 -- "$writer: the adapter double broke the lifetime contract"
      rc=1
    }
  done
  # The equals spelling once, on a double written for it: every double shares
  # the same emitted parse, and the launcher only ever passes the separate
  # form, so a typo there would surface nowhere else.
  fake_adapter_picker_port
  _double_dies_with_a_killed_launcher equals 'PORT=49123' || {
    print -u2 -- 'the adapter doubles ignored the equals-spelled parent pid'
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

test_adapter_launch_survives_an_unwritable_optional_log() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_adapter_profile
  source "$CCMORPH_SOURCE"

  : > "$HOME/blocked.log"
  chmod 0444 "$HOME/blocked.log"
  _CCMORPH_LOG="$HOME/blocked.log"
  local rc=0
  _ccm_launch -a gw prompt >/dev/null 2>&1 || {
    print -u2 -- 'adapter launch must survive an unwritable optional log'
    rc=1
  }
  local -a _st
  zstat -A _st +mode "$HOME/blocked.log"
  (( (_st[1] & 8#777) == 8#400 )) || {
    print -u2 -- 'log init must drop group/other access without adding owner write'
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

test_adapter_launch_uses_current_process_tree() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_adapter
  fake_recording_tmux
  write_apikey_conf gw \
    'api_key=sk_prod_test' 'base_url=https://gateway.invalid' 'adapter=true'
  source "$CCMORPH_SOURCE"

  local rc=0 run_rc=0 launch_err="" launch_out=""
  mkdir -p "$HOME/not-shared-tmp"
  # Keep the launch's own status and words before the scratch home takes them:
  # a red here must name why the launch started no adapter, never an empty
  # trace (#935, the #901 pattern). The launch's output used to go to
  # /dev/null, which threw away the only evidence of the cause.
  TMPDIR="$HOME/not-shared-tmp" \
    _ccm_launch -a gw prompt >"$HOME/launch.out" 2>"$HOME/launch.err" || run_rc=$?
  (( run_rc == 0 )) || {
    print -u2 -- 'the adapter must launch locally in every process tree'
    rc=1
  }
  launch_err="$(<"$HOME/launch.err")"
  launch_out="$(<"$HOME/launch.out")"
  [[ ! -e "$HOME/tmux.argv" ]] || {
    print -u2 -- 'adapter launch must not cross the process-tree boundary'
    rc=1
  }
  local actual=""
  [[ -f "$HOME/adapter.argv" ]] && actual="$(<"$HOME/adapter.argv")"
  assert_contains "$actual" 'gw' \
    'the local adapter must receive the profile name' || rc=1
  actual=""
  [[ -f "$CCMORPH_TEST_LOG" ]] && actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'BASE_URL=http://127.0.0.1:45999' \
    'the launched Claude process must use the local adapter port' || rc=1
  if (( rc != 0 )); then
    print -u2 -- "the local adapter launch failed (exit $run_rc); its stderr was:"
    print -u2 -- "${launch_err:-<empty>}"
    print -u2 -- "its stdout was:"
    print -u2 -- "${launch_out:-<empty>}"
  fi
  rm -rf "$test_home"
  return $rc
}

# An adapter stub that records the HTTPS_PROXY it was launched with, so a test can
# prove the launcher pointed it through the connect proxy.
fake_adapter_records_proxy() {
  write_fake_adapter \
    'printf "%s\n" "$@" >> "$HOME/adapter.argv"' \
    'printf "HTTPS_PROXY=%s\n" "${HTTPS_PROXY-<unset>}" >> "$HOME/adapter.env"' \
    'trap "exit 0" TERM INT' \
    'echo "PORT=45999"'
}

test_no_ambient_proxy_means_the_adapter_gets_none() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  fake_adapter_records_proxy
  write_apikey_conf gw \
    'api_key=sk_prod_test' 'base_url=https://gateway.invalid' 'adapter=true'
  source "$CCMORPH_SOURCE"

  ( unset HTTPS_PROXY https_proxy; _ccm_launch -a gw prompt ) >/dev/null 2>&1
  local rc=0
  # ccmorph invents no proxy: with none in the environment the adapter gets none.
  assert_contains "$(<"$HOME/adapter.env")" 'HTTPS_PROXY=<unset>' \
    'ccmorph must not synthesize a proxy for the adapter' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_an_ambient_proxy_reaches_the_child_and_the_adapter() {
  # THE regression. Every network consumer used to be handed
  # `HTTPS_PROXY="${_ccm_route_https_proxy:-}"`, which with no transport running
  # expanded to the empty string — so a user who had already bridged correctly had
  # their proxy BLANKED by the tool that was supposed to use it. ccmorph now owns
  # no transport and must pass the caller's value through untouched.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway_records_proxy
  fake_adapter_records_proxy
  printf '%s\n' \
    '#!/bin/sh' \
    'printf "HTTPS_PROXY=%s\n" "${HTTPS_PROXY-<unset>}" >> "$HOME/claude.env"' \
    'printf "https_proxy=%s\n" "${https_proxy-<unset>}" >> "$HOME/claude.env"' \
    'printf "NO_PROXY=%s\n" "${NO_PROXY-<unset>}" >> "$HOME/claude.env"' \
    > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  write_apikey_conf gw \
    'api_key=sk_prod_test' 'base_url=https://gateway.invalid' 'adapter=true'
  source "$CCMORPH_SOURCE"

  local rc=0
  HTTPS_PROXY='http://127.0.0.1:48080' https_proxy='http://127.0.0.1:48080' \
    NO_PROXY='127.0.0.1,localhost' \
    _ccm_launch -a gw prompt >/dev/null 2>&1 || {
    print -u2 -- 'a launch under an ambient proxy must still start Claude'
    rc=1
  }

  local child="$(<"$HOME/claude.env")"
  assert_contains "$child" 'HTTPS_PROXY=http://127.0.0.1:48080' \
    'the Claude child must see the ambient HTTPS_PROXY unchanged' || rc=1
  assert_contains "$child" 'https_proxy=http://127.0.0.1:48080' \
    'the lowercase spelling must survive too' || rc=1
  assert_contains "$child" 'NO_PROXY=127.0.0.1,localhost' \
    'NO_PROXY must survive the launch sweep' || rc=1
  assert_contains "$(<"$HOME/adapter.env")" 'HTTPS_PROXY=http://127.0.0.1:48080' \
    'the adapter must dial the endpoint through the same ambient proxy' || rc=1
  assert_contains "$(<"$HOME/curl.env")" 'HTTPS_PROXY=http://127.0.0.1:48080' \
    'the model listing must go through the ambient proxy too' || rc=1
  rm -rf "$test_home"
  return $rc
}

# The built-in translator folds every mid-conversation system turn into a user
# turn (for vLLM upstreams that reject the role). Rewriting earlier system
# content defeats prompt caching for Claude models on the route, so told no
# model may carry the turn, Claude Code folds its reminders into user turns
# instead and the prefix stays append-only. One rule for every model id.
test_adapter_launch_withholds_mid_conversation_system_for_claude_models() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_adapter_profile
  source "$CCMORPH_SOURCE"

  _ccm_launch -a gw prompt >/dev/null 2>&1
  local rc=0
  assert_contains "$(<"$CCMORPH_TEST_LOG")" \
    'MODEL_CAPS=-mid_conv_system,-mid_conv_tool_change,-per_turn_effort' \
    'an adapter launch must stop Claude Code sending mid-conversation system turns' || rc=1
  assert_contains "$(<"$CCMORPH_TEST_LOG")" 'DISABLE_ADVISOR=1' \
    'an adapter route must not be offered the server-side advisor tool' || rc=1
  assert_contains "$(<"$CCMORPH_TEST_LOG")" 'ALWAYS_EFFORT=1' \
    'an adapter route must expose /effort without a per-profile line' || rc=1
  rm -rf "$test_home"
  return $rc
}

# A value the user or the conf already carries wins: ccmorph fills a gap in the
# launch env, it never overrules a choice made there.
test_declared_model_capabilities_is_never_overruled() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  fake_adapter
  write_apikey_conf gw 'api_key=sk_prod_test' \
    'base_url=https://gateway.invalid' 'adapter=true' \
    'env.CLAUDE_CODE_MODEL_CAPABILITIES=claude-*=-mid_conv_tool_change' \
    'env.CLAUDE_CODE_DISABLE_ADVISOR_TOOL=0'
  source "$CCMORPH_SOURCE"

  _ccm_launch -a gw prompt >/dev/null 2>&1
  local rc=0
  local log="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$log" \
    'MODEL_CAPS=claude-*=-mid_conv_tool_change' \
    'a conf-declared capability mask must reach the engine unchanged' || rc=1
  assert_not_contains "$log" '-mid_conv_system' \
    'the conf value must not be replaced by the ccmorph default' || rc=1
  assert_contains "$log" 'DISABLE_ADVISOR=0' \
    'a conf that keeps the advisor must not be overruled' || rc=1
  rm -rf "$test_home"
  return $rc
}

# Only an adapter route hoists, so only it gets the default.
test_native_endpoint_keeps_mid_conversation_system() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  write_apikey_conf plain 'api_key=sk_prod_test' \
    'base_url=https://api.anthropic.com'
  source "$CCMORPH_SOURCE"

  _ccm_launch -a plain prompt >/dev/null 2>&1
  local rc=0
  assert_contains "$(<"$CCMORPH_TEST_LOG")" 'MODEL_CAPS=<unset>' \
    'an endpoint that speaks Anthropic natively must keep the native turn' || rc=1
  assert_contains "$(<"$CCMORPH_TEST_LOG")" 'DISABLE_ADVISOR=<unset>' \
    'a native endpoint keeps the advisor tool' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_launch_aborts_when_the_adapter_cannot_serve() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  fake_adapter_broken
  write_apikey_conf gw \
    'api_key=sk_prod_test' 'base_url=https://gateway.invalid' 'adapter=true'
  source "$CCMORPH_SOURCE"

  local rc=0
  if _ccm_launch -a gw prompt >/dev/null 2>&1; then
    print -u2 -- 'a failed adapter must abort the launch'
    rc=1
  fi
  # Claude Code must never run against a dead port.
  [[ ! -s "$CCMORPH_TEST_LOG" ]] || {
    print -u2 -- 'Claude Code was started despite the adapter failing'
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

# A profile declares the model-behaviour env it wants. Anything the surrounding
# shell happens to export must not reach a profile that did not ask for it, or one
# terminal's experiment silently changes another profile's compaction behaviour.
test_shell_env_does_not_leak_into_a_profile() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway
  write_apikey_conf plain 'api_key=sk_prod_test' 'base_url=https://gateway.invalid'
  source "$CCMORPH_SOURCE"

  local rc=0
  CLAUDE_CODE_MAX_CONTEXT_TOKENS=999999 \
  CLAUDE_CODE_AUTO_COMPACT_WINDOW=888888 \
  CLAUDE_AUTOCOMPACT_PCT_OVERRIDE=77 \
  ANTHROPIC_CUSTOM_MODEL_OPTION=claude-leaked-from-the-shell \
    _ccm_launch -a plain prompt >/dev/null 2>&1 || rc=1

  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'MAX_CONTEXT=<unset>' \
    'a shell-exported context limit must not reach a profile that did not set it' || rc=1
  assert_contains "$actual" 'PICKER_ROW=<unset>' \
    'a shell-exported picker row must not reach a profile that pins none' || rc=1
  rm -rf "$test_home"
  return $rc
}

# A gateway that publishes context windows, which is how the compaction window is
# derived instead of typed. Records the invocation so a test can assert the header:
# max_input_tokens is only returned on the Anthropic-shaped route, and only when
# anthropic-version is sent -- without it the same endpoint answers four bare fields.
fake_gateway_with_windows() {
  printf '%s\n' \
    '#!/bin/sh' \
    'for a do printf "%s\n" "$a" >> "$HOME/curl.args"; done' \
    '[ "${1-}" = -K ] && cat >> "$HOME/curl.args"' \
    'cat <<JSON' \
    '{"object":"list","data":[' \
    '{"id":"claude-fable-5-dd-los-6.5-tpg","display_name":"GPT 5.6 Sol","max_input_tokens":372000},' \
    '{"id":"plain-model","display_name":"Plain","max_input_tokens":131072},' \
    '{"id":"claude-fable-5-dd-2-egami-tpg","display_name":"GPT Image 2","max_input_tokens":200000}' \
    ']}' \
    'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  make_fake_curl_probe_aware
}

test_a_route_scoped_probe_beats_the_endpoint_declaration() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway_with_windows
  write_proxy_model_conf derived gpt-5.6-sol
  write_profile_context derived gpt-5.6-sol=999999
  # A profile with no context data of its own: launch uses live metadata,
  # never another profile's stored window (no cross-profile borrowing).
  write_proxy_model_conf unscoped gpt-5.6-sol
  write_profile_context unscoped gpt-5.6-sol=888888
  source "$CCMORPH_SOURCE"

  local rc=0
  _ccm_launch -a derived prompt || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"

  # The endpoint disguises non-Claude ids as claude-fable-5-dd-<reversed>, so the
  # record for gpt-5.6-sol arrives under a name the profile never mentions. Matching
  # has to undo that or every routed profile silently finds nothing.
  # Canonical order (5dbef40, and the model-window resolver's rungs): a probed
  # ceiling stored on the profile beats the endpoint's declaration, which may be an
  # invented default (the codex route declared 272000 for a model probed at 543000).
  assert_contains "$actual" 'MAX_CONTEXT=999999' \
    'a stored ceiling must beat the endpoint declaration' || rc=1
  assert_not_contains "$actual" 'MAX_CONTEXT=372000' \
    'a declaration must not overrule the stored window' || rc=1

  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a unscoped prompt || { rm -rf "$test_home"; return 1; }
  actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'MAX_CONTEXT=888888' \
    'each profile must use its own stored window' || rc=1
  assert_not_contains "$actual" 'MAX_CONTEXT=372000' \
    'live metadata must not override known registry state during launch' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_conf_window_beats_the_published_one() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway_with_windows
  printf '%s\n' \
    'type=proxy' \
    'base_url=http://gw.invalid' \
    'api_key=test-key' \
    'model=gpt-5.6-sol' \
    'env.CLAUDE_CODE_MAX_CONTEXT_TOKENS=120000' \
    > "$HOME/.config/ccmorph/pinned.conf"
  source "$CCMORPH_SOURCE"

  local rc=0
  _ccm_launch -a pinned prompt || { rm -rf "$test_home"; return 1; }

  # An author who pins a ceiling has a reason the endpoint cannot know -- a smaller
  # budget on purpose, or an endpoint that over-declares. Derivation fills a gap; it
  # does not overrule.
  assert_contains "$(<"$CCMORPH_TEST_LOG")" 'MAX_CONTEXT=120000' \
    'an explicit conf ceiling must win over the published one' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_endpoint_publishing_no_window_changes_nothing() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway   # publishes ids and capabilities, no max_input_tokens
  write_proxy_model_conf silent alpha-chat
  source "$CCMORPH_SOURCE"

  local rc=0
  _ccm_launch -a silent prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }

  # A gateway may publish no window for any model it serves, so this is the
  # common case, not an edge one. It must leave the launch exactly as it found it.
  assert_contains "$(<"$CCMORPH_TEST_LOG")" 'MAX_CONTEXT=<unset>' \
    'an endpoint that publishes no window must not invent one' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_registry_supplies_window_when_endpoint_probe_has_none() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    '#!/bin/sh' \
    'for arg do' \
    '  if [ "$arg" = "-w" ]; then printf "200"; exit 0; fi' \
    'done' \
    'exit 22' \
    > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  warm_curl_stub
  write_proxy_model_conf routed context-model
  write_profile_context routed context-model=1048576
  source "$CCMORPH_SOURCE"

  local rc=0
  _ccm_launch -a routed prompt >/dev/null 2>&1 || {
    rm -rf "$test_home"
    return 1
  }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'MAX_CONTEXT=1048576' \
    'a stored context window must supply the missing endpoint window' || rc=1
  # 1048576 exceeds the setting's schema cap (1M); an over-cap value is dropped
  # by Claude Code entirely, so it must be clamped, not passed through.
  assert_contains "$actual" '"autoCompactWindow":1000000' \
    'the stored window must set the auto-compact budget, clamped to the schema cap' || rc=1
  assert_contains "$actual" 'AUTO_COMPACT=<unset>' \
    'no env auto-compact pin: it would shadow the settings layer and /autocompact' || rc=1

  # A profile with no context data of its own never borrows another profile's
  # stored window (no cross-profile borrowing) -- it falls through to the
  # endpoint probe / default like any other unprobed profile.
  write_proxy_model_conf other context-model
  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a other prompt >/dev/null 2>&1 || rc=1
  assert_not_contains "$(<"$CCMORPH_TEST_LOG")" 'MAX_CONTEXT=1048576' \
    'a profile with no stored data must never inherit another profile''s window' || rc=1
  rm -rf "$test_home"
  return $rc
}

# KSH_ARRAYS indexes arrays from 0, so `a[1]` is the SECOND element while the
# library's every subscript assumes zsh's own 1-based arrays. _ccm_launch's body
# walks args, penv, the window record and the route defaults that way, so a
# caller's KSH_ARRAYS used to skip the first argument and lose the published
# window. The option is a property of the sourcing shell, invisible to a default
# run, so the same launch runs twice here and both must agree.
test_launch_reads_its_arrays_under_a_callers_ksh_arrays() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    '#!/bin/sh' \
    'for arg do' \
    '  if [ "$arg" = "-w" ]; then printf "200"; exit 0; fi' \
    'done' \
    'exit 22' \
    > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  warm_curl_stub
  write_proxy_model_conf routed context-model
  write_profile_context routed context-model=1048576
  source "$CCMORPH_SOURCE"

  local rc=0
  # Both launches keep their own words in the test home, so a failure names the
  # real status and the launch's own output instead of deleting the evidence.
  local launch_out="$test_home/launch.out" launch_rc=0
  _ccm_launch -a routed --model context-model prompt >"$launch_out" 2>&1 || launch_rc=$?
  (( launch_rc == 0 )) || {
    print -u2 -- "the default-shell launch failed (exit $launch_rc):\n$(<"$launch_out")"
    rm -rf "$test_home"
    return 1
  }
  local want_arg="$(grep '^ARG' "$CCMORPH_TEST_LOG")"
  assert_contains "$want_arg" 'context-model' \
    'sanity: the default shell keeps the launch arguments' || rc=1

  : > "$CCMORPH_TEST_LOG"
  local ksh_rc=0 ksh_out="$test_home/ksh-launch.out"
  ( setopt ksharrays
    _ccm_launch -a routed --model context-model prompt >"$ksh_out" 2>&1
    local st=$?
    (( st == 0 )) || exit $st
    [[ -o ksharrays ]] || exit 13 ) || ksh_rc=$?
  (( ksh_rc == 0 )) || {
    print -u2 -- "the launch must not fail under a caller's KSH_ARRAYS (exit $ksh_rc):\n$(<"$ksh_out")"
    rc=1
  }
  local ksh_arg="$(grep '^ARG' "$CCMORPH_TEST_LOG")"
  [[ "$ksh_arg" == "$want_arg" ]] || {
    print -u2 -- "KSH_ARRAYS must not shift the launch's own arguments\n  default: ${(qqq)want_arg}\n  ksharrays: ${(qqq)ksh_arg}"
    rc=1
  }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'MAX_CONTEXT=1048576' \
    'the stored window must still supply the launch under KSH_ARRAYS' || rc=1
  assert_contains "${actual//\"autoCompactWindow\": /\"autoCompactWindow\":}" \
    '"context-model":{"autoCompactWindow":1048576}' \
    'the per-model auto-compact budget from the stored window must survive KSH_ARRAYS' || rc=1
  assert_contains "$actual" 'AUTO_COMPACT=<unset>' \
    'a model covered by modelSettings.autoCompactWindow must not pin the env var over /model switches' || rc=1
  rm -rf "$test_home"
  return $rc
}

# CLAUDE_CODE_MAX_CONTEXT_TOKENS is the shared ceiling for every non-claude
# model in the session, while modelSettings.<model>.autoCompactWindow tightens
# each model (>= 100,000 tokens) dynamically on mid-session /model switches.
# Keeping the env ceiling at the route's largest non-claude window lets a
# session launched on small-model switch up to big-model without staying capped,
# while small-model stays bounded by its own per-model autoCompactWindow.
test_the_window_env_is_the_launched_models_own_window() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_proxy_model_conf gw small-model
  write_profile_context gw small-model=200000 big-model=900000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  printf '%s\n' '{"availableModels":["big-model","small-model"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
  _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'MAX_CONTEXT=900000' \
    'the env ceiling must hold the route maximum so mid-session switches up are not capped' || rc=1
  assert_contains "${actual//\"autoCompactWindow\": /\"autoCompactWindow\":}" \
    '"small-model":{"autoCompactWindow":200000}' \
    'the launched small model must carry its own per-model autoCompactWindow' || rc=1
  assert_contains "${actual//\"autoCompactWindow\": /\"autoCompactWindow\":}" \
    '"big-model":{"autoCompactWindow":900000}' \
    'the larger sibling must carry its own per-model autoCompactWindow for switch-ups' || rc=1
  rm -rf "$test_home"
  return $rc
}

# The per-model budget travels as the NATIVE autoCompactWindow setting, not as
# CLAUDE_CODE_AUTO_COMPACT_WINDOW env: the binary checks the env var before the
# settings layer on every resolution, so an env pin silently disables the user's
# own /autocompact command for the whole session.
test_the_launched_model_budgets_through_the_native_setting() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_proxy_model_conf gw small-model
  write_profile_context gw big-model=900000 small-model=300000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  printf '%s\n' '{"availableModels":["big-model","small-model"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
  _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" '"autoCompactWindow":300000' \
    'the launched model must budget through the native autoCompactWindow setting' || rc=1
  assert_contains "$actual" 'AUTO_COMPACT=<unset>' \
    'the env auto-compact pin must go: it shadows the settings layer and /autocompact' || rc=1
  rm -rf "$test_home"
  return $rc
}

# A profile that maps a 1M id onto a smaller model must budget against the model
# the shim serves. The gateway rewrite is final: `_resolve` replaces the body's
# model with the map's target before the request leaves, so a session sized
# against the requested id runs to the source's 1,000,000 trigger behind the
# target's 128,000 wall -- past the wall, with nothing left to compact into. The
# client-facing identity stays the requested id (#285); only the window moves.
test_a_mapped_alias_budgets_against_its_target() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    'type=proxy' \
    'base_url=http://gw.invalid' \
    'api_key=test-key' \
    'model=claude-opus-5' \
    'model_map={"claude-opus-5":"small-target"}' \
    > "$HOME/.config/ccmorph/gw.conf"
  write_profile_discovered gw claude-opus-5=1000000 small-target=128000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  printf '%s\n' '{"availableModels":["claude-opus-5","small-target"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
  _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" '"autoCompactWindow":128000' \
    'a mapped session must budget against the model the shim serves, not the id it asked for' || rc=1
  assert_not_contains "$actual" '"autoCompactWindow":1000000' \
    'the source 1M budget must never sit behind the target wall' || rc=1
  assert_contains "$actual" 'MODEL_ENV=claude-opus-5' \
    'the client-facing identity stays the requested id' || rc=1
  assert_not_contains "$actual" 'MODEL_ENV=claude-opus-5[1m]' \
    'the [1m] marker belongs to a window this session does not have' || rc=1
  assert_not_contains "$actual" 'claude-opus-5[1m]' \
    'no marker for the source window may survive anywhere the launch writes' || rc=1
  rm -rf "$test_home"
  return $rc
}

# The models a launch actually offers, read from the overlay the stub recorded.
#
# The stub prints the overlay's CONTENT as `SETTINGS={...}` because the temp file
# is unlinked when the launcher returns -- so the log is the only surviving copy
# of what this session would have read.
_ccm_offered_models() {
  print -r -- "$1" | command python3 -c '
import json, sys

raw = sys.stdin.read()
marker = "SETTINGS="
i = raw.find(marker)
if i == -1:
    raise SystemExit(0)
decoder = json.JSONDecoder()
try:
    doc, _ = decoder.raw_decode(raw[i + len(marker):].lstrip())
except ValueError:
    raise SystemExit(0)
models = doc.get("availableModels") or []
print(",".join(m for m in models if isinstance(m, str)))
' 2>/dev/null
}

# THE failure this mechanism exists to prevent, stated end to end.
#
# The compaction trigger is fixed when the session starts: the engine re-reads no
# settings mid-session, and only the user's own /autocompact moves it in process.
# So a /model switch DOWN to a model whose wall sits under this session's trigger
# can never compact -- it runs into the gateway's over-limit error, and by then the
# transcript is too large for /compact to summarize either. The session is dead,
# not degraded.
#
# The fix keeps each model's own budget (a big model is NOT dragged down to the
# route's smallest wall). Removing the unusable models from the picker is the
# OPT-IN response (CCMORPH_WITHHOLD_FATAL=1): through a gateway there is exactly
# Models below Claude Code's 100,000-token per-model setting floor have no
# autoCompactWindow projection, so they inherit the session's larger trigger.
# Hiding a model the user chose deliberately takes away a reviewer they wanted,
# so by default they are told the exact token count instead and decide for
# themselves. Withholding, when asked for, edits the launch OVERLAY only.
test_a_session_never_offers_a_model_it_cannot_compact() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # A route spanning 15x: launching on the largest model puts the trigger far
  # above tiny/small, both of which sit below the per-model setting floor.
  write_proxy_model_conf gw huge
  write_profile_context gw tiny=64000 small=80000 huge=1000000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  printf '%s\n' '{"availableModels":["tiny","small","huge"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
  CCMORPH_WITHHOLD_FATAL=1 \
    _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"

  # The launched model keeps its OWN budget -- the whole point of per-model
  # windows.
  # The overlay is pretty-printed when it is rewritten (withholding rewrites it),
  # so match the value, not one spelling of the separator.
  assert_contains "${actual//\"autoCompactWindow\": /\"autoCompactWindow\":}" \
    '"autoCompactWindow":1000000' \
    'the launched model must keep its own budget, not the route floor' || rc=1

  # And the models that budget cannot protect are not offered. The stub records
  # the overlay's CONTENT as SETTINGS=..., which is what this session will read;
  # the temp file itself is gone by the time the launcher returns.
  local offered
  offered=$(_ccm_offered_models "$actual")

  assert_contains "$offered" 'huge' \
    'the running model must stay in the picker' || rc=1
  assert_not_contains "$offered" 'tiny' \
    'a model whose wall is under the trigger must be withheld' || rc=1
  assert_not_contains "$offered" 'small' \
    'every model under the trigger must be withheld, not just the smallest' || rc=1
  rm -rf "$test_home"
  return $rc
}

# The mirror case: launched on the SMALLEST model, the trigger is low enough that
# every sibling can compact -- so nothing is withheld. A guard that always fires
# would just be a smaller picker, not a safer session.
test_a_small_launch_still_offers_the_whole_route() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_proxy_model_conf gw tiny
  write_profile_context gw tiny=200000 small=272000 huge=1000000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  printf '%s\n' '{"availableModels":["tiny","small","huge"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" '"autoCompactWindow":200000' \
    'the small launch budgets from its own wall' || rc=1

  local offered
  offered=$(_ccm_offered_models "$actual")
  local _m
  for _m in tiny small huge; do
    assert_contains "$offered" "$_m" \
      "per-model projections keep every wall above its own trigger, so $_m must stay offered" || rc=1
  done
  assert_contains "$actual" 'ADVISE=<unset>' \
    'a route whose projected models are all covered must stay advisory-free' || rc=1
  rm -rf "$test_home"
  return $rc
}

# The profile is the profile's, not one session's: withholding lives in the
# overlay so tomorrow's launch on a smaller model still sees every model.
test_withholding_never_edits_the_profile() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_proxy_model_conf gw huge
  write_profile_context gw tiny=64000 huge=1000000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  printf '%s\n' '{"availableModels":["tiny","huge"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
  CCMORPH_WITHHOLD_FATAL=1 \
    _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local profile_models
  profile_models=$(command python3 -c '
import json, sys
print(",".join(json.load(open(sys.argv[1])).get("availableModels") or []))' \
    "$HOME/.config/ccmorph/profiles/gw/settings.profile.json" 2>/dev/null)
  assert_contains "$profile_models" 'tiny' \
    'the profile must keep every model the profile can reach' || rc=1
  rm -rf "$test_home"
  return $rc
}

# The DEFAULT, and the reason it is the default: hiding a model the user picked on
# purpose costs them a reviewer they wanted, and through a gateway the only
# alternative -- one budget small enough for the smallest model -- taxes every
# large model in the session. So by default every model stays selectable and the
# advisory names the exact token count past which each one cannot compact. The
# number is the protection: below the trigger every model is safe, and the user is
# the one who knows whether this session will grow past it.
test_by_default_every_model_stays_selectable_and_is_named() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_proxy_model_conf gw huge
  write_profile_context gw tiny=64000 small=80000 huge=1000000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  printf '%s\n' '{"availableModels":["tiny","small","huge"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"

  local offered
  offered=$(_ccm_offered_models "$actual")
  local _m
  for _m in tiny small huge; do
    assert_contains "$offered" "$_m" \
      "no model may be hidden unless the user asked: $_m must stay offered" || rc=1
  done

  # Default launches keep unsafe siblings offered and warn with the limit and a
  # recovery; opt-in withholding hides them and names only the hidden ones.
  assert_contains "$actual" 'tiny limit 64k' \
    'default advisory must name the small model limit' || rc=1
  assert_contains "$actual" 'small limit 80k' \
    'every unsafe sibling gets its own limit' || rc=1
  assert_contains "$actual" 'compacts at 784k' \
    'advisory must explain the trigger those limits cannot survive' || rc=1
  assert_contains "$actual" 'Start a new session on a lower-limit model' \
    'advisory must give a usable recovery' || rc=1
  assert_contains "$actual" 'CCMORPH_WITHHOLD_FATAL=1' \
    'advisory must name the opt-in hiding control' || rc=1

  : > "$CCMORPH_TEST_LOG"
  CCMORPH_WITHHOLD_FATAL=1 _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'tiny (64k)' \
    'withhold advisory must name the token limit of hidden models' || rc=1
  assert_contains "$actual" 'small (80k)' \
    'every hidden model gets its own limit' || rc=1
  rm -rf "$test_home"
  return $rc
}

# /autocompact persists the user's choice into the profile settings.json.
# Derivation fills a gap, it never overrules a person.
test_a_users_saved_autocompact_choice_survives_derivation() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_proxy_model_conf gw small-model
  write_profile_context gw small-model=300000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  printf '%s\n' '{"autoCompactWindow":123456}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" '"autoCompactWindow":123456' \
    'a /autocompact choice saved in the profile settings must beat the derived value' || rc=1
  assert_not_contains "$actual" '"autoCompactWindow":300000' \
    'the derived budget must not overrule the saved one' || rc=1
  rm -rf "$test_home"
  return $rc
}

# GH-307: a shared policy's tombstones belong to profile layers and are dropped
# when the settings are composed, so a reader that applied them would see a
# different document from the one Claude runs with -- here the user's canonical
# budget vanished from the launcher's view while the generated settings kept it,
# and the launch then overruled the user's choice with the derived budget.
test_a_policy_tombstone_does_not_hide_a_canonical_budget() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_proxy_model_conf gw roomy
  write_profile_context gw roomy=1000000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw" "$HOME/.claude"
  printf '%s\n' '{"autoCompactWindow":400000}' > "$HOME/.claude/settings.json"
  printf '%s\n' '{"$ccmorphUnset":[["autoCompactWindow"]]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.policy.json"
  source "$CCMORPH_SOURCE"

  local rc=0
  # --model roomy is the shape that carries a per-session budget: it is injected
  # into the environment, which the engine reads BEFORE the settings layer.
  _ccm_launch -a gw --model roomy prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "${actual//\"autoCompactWindow\": /\"autoCompactWindow\":}" \
    '"autoCompactWindow":400000' \
    'the generated settings must keep the canonical budget the policy only tombstones' || rc=1
  assert_contains "$actual" 'AUTO_COMPACT=<unset>' \
    'the saved budget must reach the launcher too, so no derived budget overrides it' || rc=1
  rm -rf "$test_home"
  return $rc
}

# A profile whose default is a claude id used to skip derivation entirely, so the
# very first /model switch to a routed model ran at Claude Code's 200,000. The
# route ceiling must be sized from what the route SERVES, not from what happened
# to be launched.
test_a_claude_default_still_sizes_the_route_for_switches() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # The claude id carries its own probed entry: its budget is the model's own
  # 1M, while the route ceiling stays at the largest routed model (500,000).
  write_proxy_model_conf gw claude-opus-4-6
  write_profile_context gw routed-a=500000 claude-opus-4-6=1000000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  printf '%s\n' '{"availableModels":["routed-a","claude-opus-4-6[1m]"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'MAX_CONTEXT=500000' \
    'a claude default must still size the route for mid-session switches' || rc=1
  # A claude-launched session must ALSO carry its own budget. Leaving it off is
  # what wedged a real session: with no autoCompactWindow the window resolves
  # source:"auto" against the ROUTE ceiling, so the trigger lands above the
  # launched model's own wall and auto-compact never fires -- the session runs to
  # the gateway's hard over-limit error, by which point /compact cannot fit
  # either. claude-opus-4-6 is probed at 1M, and the value is the model's, not
  # the route's 500,000.
  assert_contains "$actual" '"autoCompactWindow":1000000' \
    'a claude-launched session must budget from its own probed window' || rc=1
  rm -rf "$test_home"
  return $rc
}

# A tier alias is not a model and has no window of its own: Claude Code resolves
# it through the profile's ANTHROPIC_DEFAULT_<TIER>_MODEL. Sizing the budget from
# the bare alias finds nothing in the registry, which is the same silent
# no-budget launch as the claude case above.
test_a_tier_alias_budgets_from_the_model_behind_it() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_proxy_model_conf gw fable
  write_profile_context gw routed-big=700000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  printf '%s\n' \
    '{"availableModels":["routed-big"],"env":{"ANTHROPIC_DEFAULT_FABLE_MODEL":"routed-big"}}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" '"autoCompactWindow":700000' \
    'an alias launch must budget from the model the alias resolves to' || rc=1
  rm -rf "$test_home"
  return $rc
}

# The wedge, stated as an invariant: the budget must never exceed the launched
# model's own wall. When it does, the trigger sits above the wall, auto-compact
# never fires, and the session dies on the gateway's over-limit error with a
# transcript too large for /compact to summarize. A route whose ceiling is larger
# than the launched model is exactly the shape that produced it.
test_the_budget_never_exceeds_the_launched_models_wall() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_proxy_model_conf gw small-model
  write_profile_context gw small-model=200000 huge-model=1000000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  printf '%s\n' '{"availableModels":["small-model","huge-model"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  # The env ceiling keeps the route maximum for switch-ups, while BOTH the
  # top-level budget and small-model's per-model budget stay pinned to small-model's wall.
  assert_contains "$actual" 'MAX_CONTEXT=1000000' \
    'the env ceiling must keep the route maximum for mid-session switch-ups' || rc=1
  assert_contains "${actual//\"autoCompactWindow\": /\"autoCompactWindow\":}" \
    '"small-model":{"autoCompactWindow":200000}' \
    'the launched model must keep its own per-model autoCompactWindow' || rc=1
  assert_contains "${actual//\"autoCompactWindow\": /\"autoCompactWindow\":}" \
    '"model":"small-model","autoCompactWindow":200000' \
    'the top-level budget must track the launched model, never the route ceiling' || rc=1
  rm -rf "$test_home"
  return $rc
}

# When the conf names no model, Claude Code runs the /model choice saved in the
# profile settings -- so the window must be derived from that same model, or the
# session launches sized for a model it is not running.
test_the_window_follows_the_saved_default_model() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf gw 'api_key=sk_prod_test' 'base_url=https://gateway.invalid'
  write_profile_context gw saved-model=500000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  printf '%s\n' '{"model":"saved-model"}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'MAX_CONTEXT=500000' \
    'the saved /model default must drive the window when the conf names no model' || rc=1
  assert_contains "$actual" '"autoCompactWindow":500000' \
    'the saved default model must also set its own auto-compact budget' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_launch_model_flag_drives_the_window_not_the_conf_default() {
  # THE ten-times bug: `claude -a <profile> --model routed-xl` on a profile whose
  # conf default is a claude id (or any other model) sized the window from the
  # DEFAULT, not the model actually launched. When the default was a claude id it
  # was blanked and derivation was skipped entirely, so the launched non-claude
  # model got no window and stuck at Claude Code's 200000. The --model flag must
  # drive the window.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    '#!/bin/sh' \
    'for arg do if [ "$arg" = "-w" ]; then printf "200"; exit 0; fi; done' \
    'exit 22' \
    > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  warm_curl_stub
  # Conf default is a claude id, exactly like the real gateway profiles.
  printf '%s\n' \
    'type=apikey' \
    'base_url=http://gw.invalid' \
    'api_key=test-key' \
    'model=claude-opus-4-8[1m]' \
    > "$HOME/.config/ccmorph/gw.conf"
  write_profile_context gw routed-xl=1048576
  source "$CCMORPH_SOURCE"

  local rc=0
  # The launch's own words and status land in the test home: a failure says what
  # happened, never a silent `return 1` with the evidence deleted.
  local launch_out="$test_home/launch.out" launch_rc=0
  _ccm_launch -a gw --model routed-xl prompt >"$launch_out" 2>&1 || launch_rc=$?
  (( launch_rc == 0 )) || {
    print -u2 -- "the launch failed (exit $launch_rc):\n$(<"$launch_out")"
    rm -rf "$test_home"
    return 1
  }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  local read_max="$(grep -m1 '^MAX_CONTEXT=' "$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'MAX_CONTEXT=1048576' \
    "the --model flag, not the conf default, must size the launch window (read ${(qqq)read_max}; expected MAX_CONTEXT=1048576)" || rc=1
  assert_not_contains "$actual" 'MAX_CONTEXT=200000' \
    'a launched non-claude model must never be left to Claude Code'"'"'s 200000 default' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_a_flat_endpoint_declaration_yields_to_probe_at_launch() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # An adapter=true profile fronts the gateway with a local translator, and some
  # translators declare one flat value for every model they proxy -- an adapter
  # that reports 200000 for a large-window model and every sibling alike. Taking the
  # lower of that and a probe (the launch derivation's min()) hides the real
  # ceiling behind the invented default: a session that truly holds 1048576 was
  # capped and compacted at 200000. When a value repeats across every served model
  # it is a default, not a probe, so the endpoint probe must return nothing
  # and let the registry answer per model. Mirror of the picker's flat-default
  # handling, which lived only in _ccm_project_picker until this path grew it too.
  printf '%s\n' \
    '#!/bin/sh' 'cat <<JSON' \
    '{"data":[' \
    '{"id":"routed-xl","max_input_tokens":200000},' \
    '{"id":"qwen3.8-max","max_input_tokens":200000},' \
    '{"id":"glm-5.2","max_input_tokens":200000}' \
    ']}' 'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  make_fake_curl_probe_aware
  write_proxy_model_conf flatgw routed-xl
  write_profile_context flatgw routed-xl=1048576
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_launch -a flatgw prompt >/dev/null 2>&1 || {
    rm -rf "$test_home"
    return 1
  }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'MAX_CONTEXT=1048576' \
    'a flat endpoint declaration must yield to the probed registry ceiling at launch' || rc=1
  assert_not_contains "$actual" 'MAX_CONTEXT=200000' \
    'the invented flat default must never become the injected window' || rc=1
  rm -rf "$test_home"
  return $rc
}


test_a_genuine_shared_window_is_not_mistaken_for_flat() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # The inverse guard: two models legitimately sharing a window is not a flat
  # default, and a single-model endpoint has nothing to compare against. Flatness
  # requires more than one distinct id AND every declared value identical. Here the
  # target's value differs from its sibling, so the endpoint's own number stands.
  printf '%s\n' \
    '#!/bin/sh' 'cat <<JSON' \
    '{"data":[' \
    '{"id":"routed-xl","max_input_tokens":1048576},' \
    '{"id":"qwen3.8-max","max_input_tokens":983616}' \
    ']}' 'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  make_fake_curl_probe_aware
  write_proxy_model_conf realgw routed-xl
  write_profile_context realgw routed-xl=1048576
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_launch -a realgw prompt >/dev/null 2>&1 || {
    rm -rf "$test_home"
    return 1
  }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'MAX_CONTEXT=1048576' \
    'a non-flat endpoint declaration must still supply the window' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_a_claude_id_keeps_claude_codes_own_window() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # The gateway adapter really does declare 200000 for claude-opus-4-8, a model
  # probed at 935,511 through that same gateway. Claude Code reaches 1M for a
  # claude- id via the [1m] suffix, so honouring the declaration would have cut the
  # window by five times -- derivation must not overrule a path Claude Code owns.
  printf '%s\n' \
    '#!/bin/sh' \
    'cat <<JSON' \
    '{"data":[{"id":"claude-opus-4-8","display_name":"claude-opus-4-8","max_input_tokens":200000}]}' \
    'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  make_fake_curl_probe_aware
  printf '%s\n' \
    'type=apikey' \
    'base_url=https://gateway.invalid' \
    'api_key=sk_prod_test' \
    'model=claude-opus-4-8[1m]' \
    > "$HOME/.config/ccmorph/gwclaude.conf"
  source "$CCMORPH_SOURCE"

  local rc=0
  _ccm_launch -a gwclaude prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }

  assert_contains "$(<"$CCMORPH_TEST_LOG")" 'MAX_CONTEXT=<unset>' \
    'a claude- id must keep Claude Code own window, not an endpoint declaration' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_a_derived_window_survives_an_endpoint_blip() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway_with_windows
  write_proxy_model_conf blip gpt-5.6-sol
  source "$CCMORPH_SOURCE"

  local rc=0
  # A previous metadata refresh recorded the discovered window in the profile's
  # own conf. The launch must remember it locally, so even an unreachable
  # endpoint later cannot shrink it.
  write_profile_discovered blip gpt-5.6-sol=372000
  _ccm_launch -a blip prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  assert_contains "$(<"$CCMORPH_TEST_LOG")" 'MAX_CONTEXT=372000' \
    'the first launch must use the recorded discovered window' || rc=1

  # Now the endpoint is unreachable. Without the remembered value the window falls back
  # to Claude Code's 200,000, which moves the compaction trigger from 299,200 to
  # 153,000 -- a session that silently loses two fifths of its context because one
  # request timed out, with nothing said. A ceiling does not change between launches;
  # reachability does.
  printf '%s\n' '#!/bin/sh' 'exit 7' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a blip prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }

  assert_contains "$(<"$CCMORPH_TEST_LOG")" 'MAX_CONTEXT=372000' \
    'an unreachable endpoint must reuse the last known window, not shrink it' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_launch_warns_when_a_model_refuses_before_compacting() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # An endpoint with nothing projectable, so the hand-written allowlist below survives
  # to be checked. A profile the projection does own cannot reach this state: it filters
  # a sub-trigger model out before the check runs.
  fake_empty_model_listing
  mkdir -p "$HOME/.config/ccmorph/profiles/mixed"
  # A cloaked id gets Claude Code's 200,000 window, so its trigger is 153,000. The
  # first model here holds less than that and will refuse mid-session instead of
  # compacting; the second holds more and is fine. Nothing in Claude Code knows the
  # difference, because it cannot see a routed model's real ceiling.
  print -r -- '{"availableModels":["claude-fable-5-dd-llams","claude-fable-5-dd-gib"]}' \
    > "$HOME/.config/ccmorph/profiles/mixed/settings.json"
  write_proxy_model_conf mixed gpt-5.6-sol
  # The launched model is sized at 200,000 so its trigger (153,000) is the one under
  # test; an unsized launch would budget conservatively and endanger nothing.
  write_profile_context mixed small=131072 big=262144 gpt-5.6-sol=200000
  source "$CCMORPH_SOURCE"

  local rc=0 err
  err=$(        _ccm_launch -a mixed prompt 2>&1 >/dev/null) || {
    rm -rf "$test_home"
    return 1
  }

  assert_contains "$err" 'small' \
    'a model whose ceiling is under the compaction trigger must be named' || rc=1
  assert_contains "$err" '131k' \
    'the warning must state the ceiling that makes it unsafe' || rc=1
  assert_not_contains "$err" 'big' \
    'a model with headroom must not be reported' || rc=1
  rm -rf "$test_home"
  return $rc
}

# This session's compaction trigger is fixed at launch, so a mid-session switch
# DOWN to a model whose wall sits under that trigger runs past its limit instead
# of compacting. No hook fires on /model, so launch is the only place to say it.
test_launch_names_switch_targets_the_trigger_would_overrun() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_empty_model_listing
  # Launch on the 1M model: trigger = 784k. `narrow` (64k) and `tiny` (80k)
  # sit under it and below the per-model setting floor; `wide` does not.
  printf '%s\n' 'roomy=1000000' 'narrow=64000' 'tiny=80000' 'wide=1048576' \
    > "$HOME/registry.conf"
  mkdir -p "$HOME/.config/ccmorph/profiles/spread"
  print -r -- '{"availableModels":["roomy","narrow","tiny","wide"]}' \
    > "$HOME/.config/ccmorph/profiles/spread/settings.json"
  printf '%s\n' \
    'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' 'model=roomy' \
    > "$HOME/.config/ccmorph/spread.conf"
  write_profile_context spread roomy=1000000 narrow=64000 tiny=80000 wide=1048576
  source "$CCMORPH_SOURCE"

  local rc=0
  CCMORPH_WITHHOLD_FATAL=1 _ccm_launch -a spread prompt >/dev/null 2>&1 || {
    rm -rf "$test_home"
    return 1
  }

  # The warning travels in the launch overlay as a SessionStart hook, NOT as
  # pre-exec stderr: Claude Code takes 5+ seconds to start and then paints its
  # alternate screen over anything written before it, so a stderr line flashes
  # for a fraction of a second and warns nobody. A hook's `systemMessage`
  # renders INSIDE the TUI and stays on screen.
  local actual="$(<"$CCMORPH_TEST_LOG")"
  # 784k, not 800k: the trigger is Claude Code's own, which deducts a 20,000-token
  # output reserve BEFORE applying the percentage (and two further caps). A plain
  # budget*pct/100 overstates it by a constant 16,000 at every window size, which
  # made this warning name a number the engine never uses -- and falsely flag a
  # model the engine would in fact have compacted.
  assert_contains "$actual" '784k compact threshold' \
    'the warning must carry the trigger, the number that explains every failure' || rc=1
  assert_contains "$actual" 'narrow' \
    'a switch target under the trigger must be named' || rc=1
  assert_contains "$actual" 'tiny' \
    'every unsafe switch target must be named' || rc=1
  assert_not_contains "$actual" 'wide (' \
    'a switch target with headroom must not be named' || rc=1
  assert_contains "$actual" 'systemMessage' \
    'the warning must ride a hook systemMessage, which persists in the TUI' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_the_trigger_follows_a_non_default_percentage() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    'type=proxy' \
    'base_url=http://gw.invalid' \
    'api_key=test-key' \
    'model=roomy' \
    'env.CLAUDE_AUTOCOMPACT_PCT_OVERRIDE=90junk' \
    > "$HOME/.config/ccmorph/gw.conf"
  write_profile_context gw roomy=1000000 claude-eighthundred=800000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  printf '%s\n' '{"availableModels":["roomy","claude-eighthundred[1m]"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
  CCMORPH_WITHHOLD_FATAL=1 _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"

  assert_contains "$actual" '882k compact threshold' \
    'the trigger must be the percentage of the usable window, not a buffered form' || rc=1
  assert_contains "$actual" 'eighthundred (800k)' \
    'a model between the two formulas must be named fatal' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_the_output_reserve_override_reaches_the_hazard_path() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    'type=proxy' \
    'base_url=http://gw.invalid' \
    'api_key=test-key' \
    'model=small' \
    'env.CLAUDE_CODE_MAX_OUTPUT_TOKENS=8192' \
    'env.CLAUDE_CODE_AUTO_COMPACT_WINDOW=200000' \
    > "$HOME/.config/ccmorph/gw.conf"
  write_profile_context gw small=200000 onefifty=150000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  printf '%s\n' '{"availableModels":["small","onefifty"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
  CCMORPH_WITHHOLD_FATAL=1 _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"

  # It has to reach the launched process at all...
  assert_contains "$actual" 'MAX_OUTPUT=8192' \
    'the reserve override must be allowed through to the engine' || rc=1
  # ...and it has to move the trigger ccmorph reports.
  assert_contains "$actual" 'onefifty (150k)' \
    'a smaller reserve raises the trigger, making the sibling fatal' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_an_out_of_schema_saved_budget_does_not_block_derivation() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_proxy_model_conf gw roomy
  write_profile_context gw roomy=1000000 claude-fourhundred=400000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw" "$HOME/.claude"
  printf '%s\n' '{"availableModels":["roomy","claude-fourhundred[1m]"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  # Canon holds a VALID budget; the profile overrides it with one below the schema
  # floor. Ordering matters: the overlay merges canon-then-profile, so the engine sees
  # only the merged (invalid) key, discards it, and falls through to the derived
  # budget -- canon's 300,000 never reaches it. A resolver that kept the earlier valid
  # value would compute a 224,000 trigger and miss the fatal sibling entirely, which is
  # exactly the defect this ordering exercises.
  printf '%s\n' '{"autoCompactWindow":300000}' > "$HOME/.claude/settings.json"
  printf '%s\n' '{"availableModels":["roomy","claude-fourhundred[1m]"],"autoCompactWindow":50000}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0 launch_out="$test_home/launch.out" launch_rc=0
  CCMORPH_WITHHOLD_FATAL=1 _ccm_launch -a gw prompt >"$launch_out" 2>&1 || launch_rc=$?
  # The reach probe's progress line belongs to the loaded host's clock, not to
  # this test: the shared advisory filter drops exactly that line (#891). A
  # failure keeps the launch's own words, never a silent return.
  launch_out="$(strip_readiness_advisories "$(<"$launch_out")")"
  (( launch_rc == 0 )) || {
    print -u2 -- "the launch failed (exit $launch_rc):\n$launch_out"
    rm -rf "$test_home"
    return 1
  }
  local actual="$(<"$CCMORPH_TEST_LOG")"

  assert_contains "${actual//\"autoCompactWindow\": /\"autoCompactWindow\":}" \
    '"autoCompactWindow":1000000' \
    'a schema-invalid saved budget must not block the derived one' || rc=1
  assert_not_contains "$actual" '"autoCompactWindow":50000' \
    'a value the engine discards must never be shipped in the overlay' || rc=1
  # And the ADVISORY must use the same budget. Asserting only the overlay left this
  # test green when the resolver still honoured the discarded 50,000: the trigger
  # then computed to ~29,600 and the fatal sibling went unnamed.
  assert_contains "$actual" 'fourhundred (400k)' \
    'the advisory must resolve the same budget the overlay ships' || rc=1
  rm -rf "$test_home"
  return $rc
}

# A schema-VALID saved budget still wins: the derivation fills a gap, it never
# overrules a person. Paired with the test above so the fix cannot overshoot.
# The overlay gate and the resolver both decide whether a saved budget survives, in
# two separate embedded programs that cannot share a function. They must agree on every
# boundary, or the session ships one budget and the advisory reports another: an
# integer-valued float was accepted by one and rejected by the other, so the overlay
# kept the user's 300,000 while the advisory computed from the derived value.
#
# One launch per value, asserting both surfaces together. A saved budget that governs
# must appear in the overlay AND leave the sibling unnamed (its trigger clears the
# sibling wall); one that does not govern must let the derived budget through and name
# the sibling.
# 1e999 is valid JSON, and json.load returns it as inf. The engine tolerates such a
# file completely -- JSON.parse yields Infinity, then .int().catch(void 0) discards it
# -- and launches normally. int(inf) raises OverflowError, so a gate that converts
# before checking finiteness crashed the whole overlay program and aborted the launch
# with "could not render temporary launch settings": a settings file the engine
# ignores made ccmorph refuse to start.
#
# The resolver copy guarded in the right order and the overlay copy did not, which is
# the one-rule-two-copies drift behind five defects in this review. The five-value
# parity test never probed a non-finite number, so nothing caught it.
test_a_non_finite_saved_budget_does_not_abort_the_launch() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' 'model=small' \
    > "$HOME/.config/ccmorph/gw.conf"
  write_profile_context gw small=200000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw" "$HOME/.claude"
  printf '%s\n' '{"availableModels":["small"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  # Valid JSON; json.load gives inf.
  printf '%s\n' '{"autoCompactWindow": 1e999}' > "$HOME/.claude/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_launch -a gw prompt >/dev/null 2>&1 || {
      print -u2 -- "FAIL: a non-finite saved budget must not abort the launch"
      rm -rf "$test_home"
      return 1
    }
  # And the overlay actually reached Claude. Pre-fix the program died on int(inf) and
  # wrote nothing, so "the launch returned 0" is not enough on its own: the stub logs
  # the --settings file it was handed, so its presence is the real evidence.
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'SETTINGS=' \
    'the overlay must still be rendered and passed through --settings' || rc=1
  assert_contains "$actual" 'availableModels' \
    'the rendered overlay must carry the merged settings, not an empty file' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_the_overlay_and_the_advisory_agree_on_the_schema() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_proxy_model_conf gw roomy
  write_profile_context gw roomy=1000000 claude-fourhundred=400000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw" "$HOME/.claude"
  printf '%s\n' '{"availableModels":["roomy","claude-fourhundred[1m]"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0 saved="" want="" actual=""
  # value|governs — a governing 200,000 budget triggers at 144,000, clearing the
  # 400,000 sibling; a rejected one falls through to 1,000,000 and triggers at
  # 784,000, making the sibling fatal.
  for spec in '200000|yes' '200000.0|yes' '50000|no' '2000000|no' 'true|no'; do
    saved="${spec%%|*}"
    want="${spec##*|}"
    printf '%s\n' "{\"autoCompactWindow\":$saved}" > "$HOME/.claude/settings.json"
    : > "$CCMORPH_TEST_LOG"
    CCMORPH_WITHHOLD_FATAL=1 _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
    actual="$(<"$CCMORPH_TEST_LOG")"
    if [[ "$want" == yes ]]; then
      assert_contains "${actual//\"autoCompactWindow\": /\"autoCompactWindow\":}" \
        '"autoCompactWindow":200000' \
        "saved $saved must govern the overlay" || rc=1
      assert_not_contains "$actual" 'fourhundred (400k)' \
        "saved $saved must govern the advisory too" || rc=1
    else
      assert_contains "${actual//\"autoCompactWindow\": /\"autoCompactWindow\":}" \
        '"autoCompactWindow":1000000' \
        "saved $saved must be discarded by the overlay" || rc=1
      assert_contains "$actual" 'fourhundred (400k)' \
        "saved $saved must be discarded by the advisory too" || rc=1
    fi
  done
  rm -rf "$test_home"
  return $rc
}

test_a_valid_saved_budget_still_beats_the_derivation() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_proxy_model_conf gw fourhundred
  write_profile_context gw fourhundred=400000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw" "$HOME/.claude"
  printf '%s\n' '{"availableModels":["fourhundred"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  # Written with a trailing .0 deliberately: the engine's `.int()` accepts an
  # integer-valued float, and an isinstance(v, int) test rejects it -- so a plain
  # integer here would leave this test green if that support were reverted.
  printf '%s\n' '{"autoCompactWindow":300000.0}' > "$HOME/.claude/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "${actual//\"autoCompactWindow\": /\"autoCompactWindow\":}" \
    '"autoCompactWindow":300000' \
    'a schema-valid saved budget must survive the derivation' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_a_conf_pinned_ceiling_still_gets_hazard_analysis() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    'type=proxy' \
    'base_url=http://gw.invalid' \
    'api_key=test-key' \
    'model=big' \
    'env.CLAUDE_CODE_MAX_CONTEXT_TOKENS=1000000' \
    > "$HOME/.config/ccmorph/gw.conf"
  write_profile_context gw big=1000000 small=400000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw" "$HOME/.claude"
  printf '%s\n' '{"availableModels":["big","small"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  printf '%s\n' '{"autoCompactWindow":1000000}' > "$HOME/.claude/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
  CCMORPH_WITHHOLD_FATAL=1 _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"

  assert_contains "$actual" 'small (400k)' \
    'a fatal switch must be named even when the conf pins the ceiling' || rc=1
  rm -rf "$test_home"
  return $rc
}

# The regression for GH-1685: launching on a 900k model offers a 64k sibling
# that sits below Claude Code's 100,000-token per-model setting floor. It has no
# per-model autoCompactWindow projection, so the session's 704k trigger would
# overrun it after a switch. The default launch must keep the sibling selectable
# and warn with the actual limit and a usable recovery; opt-in withholding must
# remove it; a genuinely projected sibling must not be named.
test_a_large_launch_warns_or_guards_an_unprotected_small_sibling() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_proxy_model_conf gw big-model
  write_profile_context gw big-model=900000 small-model=64000 covered-model=300000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  printf '%s\n' '{"availableModels":["big-model","small-model","covered-model"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
  _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"

  assert_contains "$actual" 'MAX_CONTEXT=900000' \
    'the shared ceiling stays at the route maximum so switch-ups keep working' || rc=1
  local offered
  offered=$(_ccm_offered_models "$actual")
  local _m
  for _m in big-model small-model covered-model; do
    assert_contains "$offered" "$_m" \
      "the default warning must not hide a selectable model: $_m" || rc=1
  done
  assert_contains "${actual//\"autoCompactWindow\": /\"autoCompactWindow\":}" \
    '"big-model":{"autoCompactWindow":900000}' \
    'the launched 900k model keeps its own projected budget' || rc=1
  assert_contains "${actual//\"autoCompactWindow\": /\"autoCompactWindow\":}" \
    '"covered-model":{"autoCompactWindow":300000}' \
    'a genuinely covered sibling gets its own per-model projection' || rc=1
  assert_not_contains "$actual" '"small-model":{"autoCompactWindow"' \
    'a 64k sibling is below the per-model setting floor and cannot be projected' || rc=1

  local advise
  advise=$(grep -m1 '^ADVISE=' "$CCMORPH_TEST_LOG" || true)
  advise=${advise#ADVISE=}
  assert_not_contains "$advise" '<unset>' \
    'the default launch must warn about the unprotected 64k switch' || rc=1
  assert_contains "$advise" 'small-model limit 64k' \
    'the warning must name the unprotected model and its actual wall' || rc=1
  assert_contains "$advise" 'compacts at 704k' \
    'the warning must carry the session trigger the sibling cannot reach' || rc=1
  assert_contains "$advise" 'Start a new session' \
    'the warning must give a usable recovery' || rc=1
  assert_contains "$advise" 'CCMORPH_WITHHOLD_FATAL=1' \
    'the warning must name the opt-in guard' || rc=1
  assert_not_contains "$advise" 'covered-model' \
    'a projected sibling must not be falsely named as unprotected' || rc=1
  assert_not_contains "$advise" 'big-model' \
    'the launched model must not be named as a fatal switch target' || rc=1

  : > "$CCMORPH_TEST_LOG"
  CCMORPH_WITHHOLD_FATAL=1 \
    _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  actual="$(<"$CCMORPH_TEST_LOG")"
  offered=$(_ccm_offered_models "$actual")
  assert_contains "$offered" 'big-model' \
    'withholding keeps the running model' || rc=1
  assert_contains "$offered" 'covered-model' \
    'a protected sibling survives withholding' || rc=1
  assert_not_contains "$offered" 'small-model' \
    'withholding removes the unprotected sub-100k sibling' || rc=1
  assert_contains "$actual" 'hid small-model (64k)' \
    'withheld choices report the hidden wall' || rc=1

  # Control: a route whose only offered sibling is genuinely covered by its
  # per-model projection stays quiet on the default launch.
  write_proxy_model_conf safe big-model
  write_profile_context safe big-model=900000 covered-model=300000
  mkdir -p "$HOME/.config/ccmorph/profiles/safe"
  printf '%s\n' '{"availableModels":["big-model","covered-model"]}' \
    > "$HOME/.config/ccmorph/profiles/safe/settings.json"
  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a safe prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  actual="$(<"$CCMORPH_TEST_LOG")"
  offered=$(_ccm_offered_models "$actual")
  assert_contains "$offered" 'covered-model' \
    'control: the covered sibling stays offered' || rc=1
  assert_contains "${actual//\"autoCompactWindow\": /\"autoCompactWindow\":}" \
    '"covered-model":{"autoCompactWindow":300000}' \
    'control: the covered sibling is projected' || rc=1
  assert_contains "$actual" 'ADVISE=<unset>' \
    'control: genuinely covered switches must not warn' || rc=1

  rm -rf "$test_home"
  return $rc
}

# Pinned CLAUDE_CODE_MAX_CONTEXT_TOKENS skips derivation, so no per-model map is
# generated. The shared hazard decision must still warn for an uncovered sibling
# and must honour an explicit source modelSettings projection when it exists.
test_a_pinned_ceiling_warns_without_coverage_and_honours_explicit_coverage() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' 'model=big' \
    'env.CLAUDE_CODE_MAX_CONTEXT_TOKENS=1000000' \
    > "$HOME/.config/ccmorph/gw.conf"
  write_profile_context gw big=1000000 small=400000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw" "$HOME/.claude"
  printf '%s\n' '{"availableModels":["big","small"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  printf '%s\n' '{"autoCompactWindow":1000000}' > "$HOME/.claude/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
  _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'MAX_CONTEXT=1000000' \
    'the pinned ceiling reaches the launch' || rc=1
  assert_not_contains "$actual" '"small":{"autoCompactWindow"' \
    'a pinned ceiling skips derived per-model projection' || rc=1
  local advise
  advise=$(grep -m1 '^ADVISE=' "$CCMORPH_TEST_LOG" || true)
  advise=${advise#ADVISE=}
  assert_contains "$advise" 'small limit 400k' \
    'a pinned launch must warn for the unprotected sibling' || rc=1
  assert_contains "$advise" 'compacts at 784k' \
    'the pinned launch warns at its actual effective threshold' || rc=1
  assert_contains "$advise" 'Start a new session' \
    'the pinned warning includes a recovery' || rc=1
  assert_contains "$advise" 'CCMORPH_WITHHOLD_FATAL=1' \
    'the pinned warning names the opt-in guard' || rc=1

  # Explicit source coverage for the offered sibling protects it under the same
  # pinned ceiling; it must not be named as unprotected.
  printf '%s\n' \
    '{"availableModels":["big","small"],"modelSettings":{"small":{"autoCompactWindow":400000}}}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "${actual//\"autoCompactWindow\": /\"autoCompactWindow\":}" \
    '"small":{"autoCompactWindow":400000}' \
    'an explicit valid per-model setting survives the pinned launch' || rc=1
  assert_contains "$actual" 'ADVISE=<unset>' \
    'explicit coverage under a pinned ceiling must not warn' || rc=1

  # A pinned compaction window (CLAUDE_CODE_AUTO_COMPACT_WINDOW) shadows every
  # per-model setting in the engine, so a derived projection for a sibling is no
  # protection: the sibling is named even though a projection exists for it.
  write_proxy_model_conf pin big
  printf '%s\n' 'env.CLAUDE_CODE_AUTO_COMPACT_WINDOW=900000' >> "$HOME/.config/ccmorph/pin.conf"
  write_profile_context pin big=900000 mid=300000
  mkdir -p "$HOME/.config/ccmorph/profiles/pin"
  printf '%s\n' '{"availableModels":["big","mid"]}' \
    > "$HOME/.config/ccmorph/profiles/pin/settings.json"
  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a pin prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  actual="$(<"$CCMORPH_TEST_LOG")"
  advise=$(grep -m1 '^ADVISE=' "$CCMORPH_TEST_LOG" || true)
  advise=${advise#ADVISE=}
  assert_contains "$advise" 'mid limit 300k' \
    'an env-pinned compaction window shadows per-model coverage, so the sibling is warned' || rc=1

  rm -rf "$test_home"
  return $rc
}

# Unknown "auto" coverage is valid schema but has no numeric threshold, and a
# sibling's projection must never stand in for it. The launch must warn for the
# unknown model only, preserving the explicit auto entry and the sibling's
# projection.
test_unknown_per_model_coverage_never_protects_a_model() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_proxy_model_conf gw big-model
  write_profile_context gw big-model=900000 trusted-model=400000 unknown-model=400000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  printf '%s\n' '{"availableModels":["big-model","trusted-model","unknown-model"],"modelSettings":{"unknown-model":{"autoCompactWindow":"auto"}}}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
  _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  local offered
  offered=$(_ccm_offered_models "$actual")
  assert_contains "$offered" 'unknown-model' \
    'the default launch leaves the unknown model offered' || rc=1
  assert_contains "${actual//\"autoCompactWindow\": /\"autoCompactWindow\":}" \
    '"unknown-model":{"autoCompactWindow":"auto"}' \
    'a valid "auto" setting is preserved, not replaced by a derived number' || rc=1
  assert_contains "${actual//\"autoCompactWindow\": /\"autoCompactWindow\":}" \
    '"trusted-model":{"autoCompactWindow":400000}' \
    'the genuinely covered sibling keeps its numeric projection' || rc=1
  local advise
  advise=$(grep -m1 '^ADVISE=' "$CCMORPH_TEST_LOG" || true)
  advise=${advise#ADVISE=}
  assert_contains "$advise" 'unknown-model limit 400k' \
    'unknown "auto" coverage must be warned as an unprotected limit' || rc=1
  assert_not_contains "$advise" 'trusted-model' \
    'a sibling projection must not silence or falsely name another model' || rc=1

  : > "$CCMORPH_TEST_LOG"
  CCMORPH_WITHHOLD_FATAL=1 \
    _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  actual="$(<"$CCMORPH_TEST_LOG")"
  offered=$(_ccm_offered_models "$actual")
  assert_not_contains "$offered" 'unknown-model' \
    'withholding removes the unknown-coverage model' || rc=1
  assert_contains "$offered" 'trusted-model' \
    'the genuinely projected sibling survives withholding' || rc=1

  rm -rf "$test_home"
  return $rc
}

test_the_advisory_and_the_withhold_share_one_budget() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_proxy_model_conf gw roomy
  write_profile_context gw roomy=1000000 narrow=262144
  mkdir -p "$HOME/.config/ccmorph/profiles/gw" "$HOME/.claude"
  printf '%s\n' '{"availableModels":["roomy","narrow"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  # The user's own choice, which outranks the derivation.
  printf '%s\n' '{"autoCompactWindow":300000}' > "$HOME/.claude/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
  CCMORPH_WITHHOLD_FATAL=1 \
    _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"

  # Nothing is fatal at a ~224k trigger, so the model must survive in the picker
  # AND no advisory may name it. Either one alone would be the bug.
  local offered
  offered=$(_ccm_offered_models "$actual")
  assert_contains "$offered" 'narrow' \
    'a model above the effective trigger must not be withheld' || rc=1
  assert_not_contains "$actual" 'narrow limit' \
    'a model above the effective trigger must not be named either' || rc=1
  rm -rf "$test_home"
  return $rc
}

# The percentage may live in a settings layer and nowhere else -- the profile conf
# carries none, so the launch injects none (a penv value would reach the engine over
# the user's own choice; #428) and the layer value rides the overlay into the engine
# instead. The hazard set read the launch env alone, so it computed the
# no-percentage trigger `usable - 13000` -- a larger number than the engine's own --
# and named every model between the two. The set feeds the advisory AND
# _ccm_withhold_fatal_switches, so under CCMORPH_WITHHOLD_FATAL=1 a model the
# session can in fact switch to was silently dropped from the picker.
test_a_layer_percentage_sizes_the_hazard_set() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_proxy_model_conf gw roomy
  write_profile_context gw roomy=1000000 big-model=800000 small-model=64000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw" "$HOME/.claude"
  printf '%s\n' '{"availableModels":["roomy","big-model","small-model"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  # The user's trigger, set in the file /autocompact writes to. The profile conf
  # stays silent about it, which is what leaves penv empty.
  printf '%s\n' '{"env":{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":"70"}}' \
    > "$HOME/.claude/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
  # usable = 1000000 - 20000 = 980000, and the engine's trigger is 70% of that:
  # 686000. Reading the launch env alone yields 967000 instead -- above the
  # 800000 wall of a model the engine in fact compacts long before reaching.
  local -a penv
  local hazards
  hazards=$(_ccm_hazard_set gw "" 1000000 '' 2>/dev/null)
  assert_contains "$hazards" '686000' \
    'the trigger must come from the percentage the layers set, not from the launch env alone' || rc=1
  assert_not_contains "$hazards" 'big-model' \
    'a model wall above the layer trigger is safe and must not be named' || rc=1
  assert_contains "$hazards" 'small-model' \
    'a model wall below the layer trigger is still fatal' || rc=1

  # The same set feeds the picker, so the launch half must agree: the model above
  # the layer trigger survives the overlay's availableModels, and the one below it
  # still goes.
  CCMORPH_WITHHOLD_FATAL=1 \
    _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  # The premise, at the launch: the layers set the percentage, so nothing is injected
  # into the engine's environment and the layer value is all the engine has.
  assert_contains "$actual" 'AUTOCOMPACT_PCT=<unset>' \
    'the launch must not inject a percentage over the layer the user set' || rc=1
  assert_contains "$actual" '686k compact threshold' \
    'the launch must warn with the layer trigger too' || rc=1
  local offered
  offered=$(_ccm_offered_models "$actual")
  assert_contains "$offered" 'big-model' \
    'a model above the layer trigger must not be withheld from the picker' || rc=1
  assert_not_contains "$offered" 'small-model' \
    'a model below the layer trigger is still withheld' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_the_reported_trigger_is_the_engines_own_arithmetic() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_proxy_model_conf gw small
  write_profile_context gw small=200000 midsize=150000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  printf '%s\n' '{"availableModels":["small","midsize"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"

  assert_not_contains "$actual" 'midsize limit' \
    'a model above the engine trigger must not be called fatal' || rc=1
  assert_not_contains "$actual" 'compacts at 160k' \
    'the trigger must not be computed as a bare percentage of the budget' || rc=1
  assert_contains "$actual" 'ADVISE=<unset>' \
    'a covered sibling must not produce a warning' || rc=1
  rm -rf "$test_home"
  return $rc
}

# The defect this channel exists to fix: anything written before exec is painted
# over by Claude Code's alternate screen. No launch advisory may rely on stderr
# for a human to read — it flashes for 0.2s and is gone.
test_no_launch_advisory_relies_on_pre_exec_stderr() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_empty_model_listing
  mkdir -p "$HOME/.config/ccmorph/profiles/spread"
  print -r -- '{"availableModels":["roomy","tiny"]}' \
    > "$HOME/.config/ccmorph/profiles/spread/settings.json"
  printf '%s\n' \
    'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' 'model=roomy' \
    > "$HOME/.config/ccmorph/spread.conf"
  write_profile_context spread roomy=1000000 tiny=64000
  # A profile whose model nothing can size, so the other launch-time advisory is
  # held to the same rule.
  printf '%s\n' \
    'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' 'model=unprobed' \
    > "$HOME/.config/ccmorph/blank.conf"
  source "$CCMORPH_SOURCE"

  local rc=0 err
  err=$(        _ccm_launch -a spread prompt 2>&1 >/dev/null)
  assert_not_contains "$err" 'compacts at' \
    'the switch warning must not go where the TUI paints over it' || rc=1
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'compacts at 784k' \
    'the switch warning must travel in the launch advisory instead' || rc=1

  err=$(        _ccm_launch -a blank prompt 2>&1 >/dev/null)
  assert_not_contains "$err" 'Context limit unknown' \
    'the unprobed-model line must not go where the TUI paints over it' || rc=1
  rm -rf "$test_home"
  return $rc
}

# An unprobed routed model is the other launch-time advisory and had the same
# flaw. Same channel, so that it is seen at all.
test_the_window_probe_cuts_the_marker_where_the_engine_does() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_empty_model_listing
  : > "$HOME/registry.conf"
  printf '%s\n' \
    'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' 'model=unprobed[1m]-eu' \
    > "$HOME/.config/ccmorph/blank.conf"
  source "$CCMORPH_SOURCE"

  local _CCMORPH_LOG="$HOME/ccmorph.log"
  local rc=0
  _ccm_launch -a blank prompt >/dev/null 2>&1 || {
    rm -rf "$test_home"; return 1
  }
  assert_contains "$(<"$_CCMORPH_LOG")" 'window unknown profile=blank model=unprobed fallback' \
    'the launch probe sizes the id the engine sizes: cut at a mid-id marker (#544)' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_the_unprobed_model_advisory_persists_in_the_tui() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_empty_model_listing
  : > "$HOME/registry.conf"
  printf '%s\n' \
    'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' 'model=unprobed' \
    > "$HOME/.config/ccmorph/blank.conf"
  source "$CCMORPH_SOURCE"

  local _CCMORPH_LOG="$HOME/ccmorph.log"
  local rc=0
    _ccm_launch -a blank prompt >/dev/null 2>&1 || {
    rm -rf "$test_home"; return 1
  }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_not_contains "$actual" 'Context limit unknown' \
    'an unsized model is handled silently; there is nothing for the person to do' || rc=1
  assert_not_contains "$actual" 'ccmorph probe' \
    'no command is handed to the person' || rc=1
  assert_contains "$(<"$_CCMORPH_LOG")" 'window unknown profile=blank' \
    'the fallback is still recorded where it can be diagnosed' || rc=1
  rm -rf "$test_home"
  return $rc
}

# A wide route (OpenRouter serves 8k to 2M) would otherwise print a wall of
# names. Three plus a count conveys the same fact in one line.
test_the_switch_warning_caps_the_names_it_lists() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_empty_model_listing
  printf '%s\n' 'roomy=1000000' 'n1=60000' 'n2=61000' 'n3=62000' 'n4=63000' \
    'n5=64000' > "$HOME/registry.conf"
  mkdir -p "$HOME/.config/ccmorph/profiles/wide"
  print -r -- '{"availableModels":["roomy","n1","n2","n3","n4","n5"]}' \
    > "$HOME/.config/ccmorph/profiles/wide/settings.json"
  printf '%s\n' \
    'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' 'model=roomy' \
    > "$HOME/.config/ccmorph/wide.conf"
  write_profile_context wide roomy=1000000 n1=60000 n2=61000 n3=62000 n4=63000 n5=64000
  source "$CCMORPH_SOURCE"

  local rc=0
  CCMORPH_WITHHOLD_FATAL=1 _ccm_launch -a wide prompt >/dev/null 2>&1 || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" '+2 more' \
    'a wide route must summarise the tail rather than list every model' || rc=1
  # One advisory, not one per model: the systemMessage is a single line in the
  # TUI, so a route with fifty narrow models must still cost one line.
  local occurrences
  occurrences=$(print -r -- "$actual" | grep -o 'compact threshold' | grep -c . || true)
  if (( occurrences != 1 )); then
    print -u2 -- "the switch warning must appear exactly once (got $occurrences)"
    rc=1
  fi
  rm -rf "$test_home"
  return $rc
}

# One advisory, two paths. The launch reads the hazard warning out of the
# diagnostics interpreter as a `hazard` record beside the answers it already
# brings back (#433); `_ccm_switch_hazard_warn` is still there for a launch that
# gets no record, computing the same rows the way it always did. Neither path may
# change what the person sees, so this launches the same profile three times: the
# record it computed, the same launch with the record dropped out of the answers
# (so it falls back), and the withholding wording both must agree on.
test_the_launch_hazard_advisory_matches_switch_hazard_warn() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_empty_model_listing
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{"availableModels":["roomy","kimi-k3"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  printf '%s\n' \
    'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' 'model=roomy' \
    > "$HOME/.config/ccmorph/gw.conf"
  # The walls ride the conf, so the advisory's numbers do not depend on a probe.
  write_profile_context gw roomy=1000000 kimi-k3=40000
  source "$CCMORPH_SOURCE"

  local rc=0
  local advise_from_record advise_withheld

  rm -f "$CCMORPH_TEST_LOG"
    _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1 }
  advise_from_record=$(grep -m1 '^ADVISE=' "$CCMORPH_TEST_LOG" || true)
  advise_from_record=${advise_from_record#ADVISE=}
  assert_contains "$advise_from_record" 'compacts at 784k' \
    'a default launch must warn about the unprotected switch target' || rc=1
  assert_contains "$advise_from_record" 'kimi-k3 limit 40k' \
    'the folded record must name the uncovered lower model' || rc=1
  assert_contains "$advise_from_record" 'Start a new session on a lower-limit model' \
    'the warning must include the recovery' || rc=1
  assert_contains "$advise_from_record" 'CCMORPH_WITHHOLD_FATAL=1' \
    'the warning must name the opt-in hiding control' || rc=1

  rm -f "$CCMORPH_TEST_LOG"
  CCMORPH_WITHHOLD_FATAL=1 \
    _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1 }
  advise_withheld=$(grep -m1 '^ADVISE=' "$CCMORPH_TEST_LOG" || true)
  advise_withheld=${advise_withheld#ADVISE=}
  assert_contains "$advise_withheld" 'hid kimi-k3 (40k) from /model' \
    'withheld choices must be reported concisely' || rc=1

  rm -rf "$test_home"
  return $rc
}

# The order the fold rests on. The folded `hazard` record is computed BEFORE the
# launch injects CLAUDE_AUTOCOMPACT_PCT_OVERRIDE, and `_ccm_switch_hazard_warn`
# runs AFTER it. The parity test above pins their wording for one percentage; this
# pins the order for every source a launch can take one from: the fleet policy, the
# built-in default when no policy exists, a conf line, and the user's own layer --
# valid, and malformed so the launch injects the fleet policy over it. In each case
# the environment must carry the percentage the launch settled on, the folded record
# must name the trigger THAT percentage produces, and the fallback -- which sizes
# after the injection -- must say exactly the same thing.
test_the_hazard_record_sizes_from_the_percentage_the_launch_injects() {
  local case rc=0 test_home actual advise_from_record value
  local -a conf
  # usable = 1,000,000 - 20,000 = 980,000, so the trigger is the smaller of
  # 980,000*pct/100 and 980,000 - 13,000. A layer value the engine cannot parse
  # leaves the injected fleet policy of 80 in charge.
  local -A want_pct want_trigger
  want_pct=(policy73 73 absent 75 conf60 60 layer70 '<unset>' malformed 80)
  want_trigger=(policy73 715k absent 735k conf60 588k layer70 686k malformed 784k)

  for case in policy73 absent conf60 layer70 malformed; do
    test_home=$(mktemp -d)
    setup_home "$test_home"
    printf '%s\n' '#!/bin/sh' 'cat <<JSON' '{"data":[]}' 'JSON' > "$HOME/bin/curl"
    chmod +x "$HOME/bin/curl"
    make_fake_curl_probe_aware
    mkdir -p "$HOME/.config/ccmorph/profiles/gw"
    print -r -- '{"availableModels":["roomy","kimi-k3"]}' \
      > "$HOME/.config/ccmorph/profiles/gw/settings.json"
    conf=('type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' 'model=roomy')
    case "$case" in
      policy73)
        print -r -- '{"schemaVersion":1,"autoCompactAtPercent":73}' \
          > "$HOME/.agents/runtime/policies/context.json"
        ;;
      absent)
        rm -f "$HOME/.agents/runtime/policies/context.json"
        ;;
      conf60)
        conf+=('env.CLAUDE_AUTOCOMPACT_PCT_OVERRIDE=60')
        ;;
      layer70|malformed)
        value=70
        [[ "$case" == malformed ]] && value=broken
        mkdir -p "$HOME/.claude"
        printf '{"env":{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":"%s"}}\n' "$value" \
          > "$HOME/.claude/settings.json"
        ;;
    esac
    printf '%s\n' "${conf[@]}" > "$HOME/.config/ccmorph/gw.conf"
    write_profile_context gw roomy=1000000 kimi-k3=40000
    source "$CCMORPH_SOURCE"

    rm -f "$CCMORPH_TEST_LOG"
    CCMORPH_WITHHOLD_FATAL=1 _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
    actual=$(<"$CCMORPH_TEST_LOG")
    assert_contains "$actual" "AUTOCOMPACT_PCT=${want_pct[$case]}" \
      "the $case percentage must be the one the engine gets" || rc=1
    advise_from_record=$(grep -m1 '^ADVISE=' "$CCMORPH_TEST_LOG" || true)
    advise_from_record=${advise_from_record#ADVISE=}
    assert_contains "$advise_from_record" "${want_trigger[$case]} compact threshold" \
      "the folded record must size the $case trigger the launch injects" || rc=1
    assert_contains "$advise_from_record" 'kimi-k3 (40k)' \
      "the $case advisory must name the model under the trigger" || rc=1

    rm -rf "$test_home"
  done
  return $rc
}

# The malformed mirror of the layer test above: the engine drops a percentage it
# cannot parse, so the launch injects the fleet percentage over the gap. The folded
# hazard record is computed BEFORE that injection, and hazard_rows re-reads the
# layers when the percentage comes from them -- a presence-gated read would swap the
# malformed string back in and size the set with the no-percentage trigger
# `usable - 13000`, naming models the engine in fact compacts long before as fatal
# and withholding them under CCMORPH_WITHHOLD_FATAL=1. The record must size from
# the percentage the ENGINE will use: the one in the launch env, or the one this
# launch is about to inject.
test_a_malformed_layer_percentage_leaves_the_injected_one_in_charge() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_proxy_model_conf gw roomy
  write_profile_context gw roomy=1000000 big-model=800000 small-model=64000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw" "$HOME/.claude"
  printf '%s\n' '{"availableModels":["roomy","big-model","small-model"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  # The user's trigger, malformed where /autocompact and a hand edit both land. The
  # profile conf stays silent about it, which is what leaves penv empty.
  printf '%s\n' '{"env":{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":"broken"}}' \
    > "$HOME/.claude/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
  # usable = 1000000 - 20000 = 980000, and the fleet policy is 80, so the engine's
  # trigger is 784000. Reading the layer alone yields 967000 instead -- above the
  # 800000 wall of a model the engine in fact compacts long before reaching.
  CCMORPH_WITHHOLD_FATAL=1 \
    _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  # The premise, at the launch: the layer value does not parse, so the engine gets
  # the injected fleet percentage and nothing else.
  assert_contains "$actual" 'AUTOCOMPACT_PCT=80' \
    'the launch must inject the fleet percentage over a layer value the engine cannot parse' || rc=1
  assert_contains "$actual" '784k compact threshold' \
    'the launch must warn with the injected trigger, not the malformed layer it replaced' || rc=1
  local offered
  offered=$(_ccm_offered_models "$actual")
  assert_contains "$offered" 'big-model' \
    'a model wall above the injected trigger must not be withheld from the picker' || rc=1
  assert_not_contains "$offered" 'small-model' \
    'a model wall below the injected trigger is still withheld' || rc=1
  assert_not_contains "$actual" 'big-model limit' \
    'a model wall above the injected trigger is safe and must not be named' || rc=1
  rm -rf "$test_home"
  return $rc
}

# Nothing to warn about when every switch target clears the trigger. A line that
# appears when it is not true is a line people learn to ignore.
test_no_switch_warning_when_the_whole_route_clears_the_trigger() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_empty_model_listing
  mkdir -p "$HOME/.config/ccmorph/profiles/safe"
  print -r -- '{"availableModels":["roomy","wide"]}' \
    > "$HOME/.config/ccmorph/profiles/safe/settings.json"
  printf '%s\n' \
    'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' 'model=roomy' \
    > "$HOME/.config/ccmorph/safe.conf"
  write_profile_context safe roomy=1000000 wide=1048576
  source "$CCMORPH_SOURCE"

  local rc=0 err
  err=$(        _ccm_launch -a safe prompt 2>&1 >/dev/null) || {
    rm -rf "$test_home"
    return 1
  }

  assert_not_contains "$err" 'compacts at' \
    'a route whose every model clears the trigger must warn about nothing' || rc=1
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'ADVISE=<unset>' \
    'a covered route must not emit a SessionStart advisory' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_launch_is_silent_when_every_model_has_headroom() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway_with_windows
  mkdir -p "$HOME/.config/ccmorph/profiles/roomy"
  print -r -- '{"availableModels":["claude-fable-5-dd-gib"]}' \
    > "$HOME/.config/ccmorph/profiles/roomy/settings.json"
  printf '%s\n' \
    'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' 'model=gpt-5.6-sol' \
    > "$HOME/.config/ccmorph/roomy.conf"
  write_profile_context roomy big=262144
  source "$CCMORPH_SOURCE"

  local rc=0 err
  err=$(        _ccm_launch -a roomy prompt 2>&1 >/dev/null) || { rm -rf "$test_home"; return 1; }

  # A check that cries wolf gets ignored, which is worse than no check at all.
  assert_not_contains "$err" 'refuse' \
    'a profile whose models all have headroom must say nothing' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_launch_projects_picker_rows_with_our_own_tag() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # The endpoint answers with disguised ids, which is what discovery does to anything
  # not called claude-*. The projection has to undo that to find each model's ceiling.
  printf '%s\n' \
    '#!/bin/sh' \
    'cat <<JSON' \
    '{"data":[' \
    '{"id":"claude-fable-5-dd-2.5-mlg","display_name":"glm-5.2"},' \
    '{"id":"claude-fable-5-dd-o4-tpg","display_name":"gpt-4o"},' \
    '{"id":"claude-fable-5-dd-wen","display_name":"unprobed"},' \
    '{"id":"claude-opus-4-8","display_name":"claude-opus-4-8"}' \
    ']}' \
    'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/.claude.json"
  print -r -- '{"availableModels":["opus","fable","claude-opus-4-8","claude-sonnet-4-6","glm-5.2","glm-5.2"],"modelPicker":{"options":[{"model":"stale","label":"Stale","description":"x"}]}}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  printf '%s\n' 'type=apikey' 'base_url=http://gw.invalid' 'api_key=sk_t' 'model=claude-opus-4-8' \
    > "$HOME/.config/ccmorph/gw.conf"
  write_profile_context gw glm-5.2=700000 gpt-4o=128000
  source "$CCMORPH_SOURCE"

  local rc=0
  _ccm_project_picker gw http://gw.invalid sk_t

  local state="$(<"$HOME/.config/ccmorph/profiles/gw/settings.json")"
  # Claude Code reads modelPicker's model/label/description from user settings
  # verbatim, and never rewrites it, unlike its .claude.json bootstrap cache.
  assert_contains "$state" '"description": "Gateway"' \
    'a projected row must carry our concise tag, not the built-in one' || rc=1
  assert_contains "$state" '"label": "glm-5.2"' \
    'the label is the bare model name -- the statusline shows the window' || rc=1
  assert_not_contains "$state" '700k' \
    'no ceiling is shown in a row; it would only duplicate the statusline' || rc=1
  assert_not_contains "$state" 'Stale' \
    'projection is a full replacement, so a withdrawn model does not linger' || rc=1
  assert_contains "$state" 'gpt-4o' \
    'projection must leave session-safety decisions to the live advisory and opt-in withhold' || rc=1
  assert_contains "$state" '"label": "new"' \
    'a model with no probed ceiling must still be offered, labelled by its real id' || rc=1

  local settings="$(<"$HOME/.config/ccmorph/profiles/gw/settings.json")"
  assert_contains "$settings" '"opus"' \
    'a pinned native family alias must survive projection' || rc=1
  assert_contains "$settings" '"fable"' \
    'the fable tier alias must survive projection like every other native family' || rc=1
  assert_contains "$settings" 'claude-opus-4-8' \
    'a native family alias must not hide a gateway model' || rc=1
  assert_contains "$settings" 'claude-sonnet-4-6' \
    'an unaliased Claude family entry must survive projection' || rc=1
  assert_contains "$settings" '"glm-5.2"' \
    'the allowlist must admit what the projection offers, by its real name' || rc=1
  local projected_count=$(print -r -- "$settings" | jq \
    '[.availableModels[] | select(. == "glm-5.2")] | length')
  [[ "$projected_count" == 1 ]] || {
    print -u2 -- "a projected model must appear once, got $projected_count copies"
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

test_projected_row_carries_the_profiles_own_tag() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # Two profiles, two routes, two tags. The description on a projected row must name
  # where the model came from, not a single string stamped on every route's rows.
  printf '%s\n' \
    '#!/bin/sh' \
    'cat <<JSON' \
    '{"data":[{"id":"claude-fable-5-dd-2.5-mlg","display_name":"glm-5.2"}]}' \
    'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  write_profile_context gw glm-5.2=700000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/.claude.json"
  print -r -- '{"availableModels":[]}' > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_project_picker gw http://gw.invalid sk_t "" "Alt Gateway"

  local state="$(<"$HOME/.config/ccmorph/profiles/gw/settings.json")"
  assert_contains "$state" '"description": "Alt Gateway"' \
    'a projected row must carry the tag the caller supplied' || rc=1
  assert_not_contains "$state" '"description": "Gateway"' \
    'the supplied tag must replace the built-in default, not sit beside it' || rc=1

  # An absent tag falls back to the concise built-in, so old callers keep working.
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/.claude.json"
    _ccm_project_picker gw http://gw.invalid sk_t
  assert_contains "$(<"$HOME/.config/ccmorph/profiles/gw/settings.json")" '"description": "Gateway"' \
    'an omitted tag must fall back to the built-in default' || rc=1

  rm -rf "$test_home"
  return $rc
}

test_projection_leaves_everything_alone_when_the_endpoint_is_down() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' '#!/bin/sh' 'exit 7' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/.claude.json"
  print -r -- '{"availableModels":["keep"],"modelPicker":{"options":[{"model":"keep","label":"Keep","description":"Gateway"}]}}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  printf '%s\n' 'type=apikey' 'base_url=http://gw.invalid' 'api_key=sk_t' 'model=claude-opus-4-8' \
    > "$HOME/.config/ccmorph/gw.conf"
  write_profile_context gw glm-5.2=700000
  source "$CCMORPH_SOURCE"

  local rc=0
  _ccm_project_picker gw http://gw.invalid sk_t

  # An unreachable endpoint must not empty the picker. Yesterday's rows are still
  # true -- a model list changes far less often than a network does.
  assert_contains "$(<"$HOME/.config/ccmorph/profiles/gw/settings.json")" 'Keep' \
    'a failed projection must leave the previous rows in place' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_projection_undisguises_ids_and_labels_every_row_with_the_id() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # Every id here arrives DISGUISED (claude-fable-5-dd-<reversed>), which is what
  # discovery does to anything not called claude-*. Two things are proven: the disguise is
  # undone so a row carries the real id, and that real id is also the LABEL -- the
  # endpoint's display_name is ignored, because a family-alias row is labelled by Claude
  # Code with the literal id and a prettified neighbour reads as a different model. The
  # fixture keeps its mix of declared/undeclared/alias-only models because that mix is
  # what a real listing looks like -- it no longer decides whether a row exists, since
  # the picker offers every served model.
  printf '%s\n' \
    '#!/bin/sh' \
    'cat <<JSON' \
    '{"data":[' \
    '{"id":"claude-fable-5-dd-wol-los-6.5-tpg","display_name":"GPT 5.6 Sol (low)","max_input_tokens":372000},' \
    '{"id":"claude-fable-5-dd-5.5-tpg","display_name":"GPT 5.5","max_input_tokens":272000},' \
    '{"id":"claude-fable-5-dd-o4-tpg","display_name":"gpt-4o","max_input_tokens":200000},' \
    '{"id":"claude-fable-5-dd-2.5-mlg","display_name":"glm-5.2"}' \
    ']}' \
    'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/.claude.json"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  printf '%s\n' 'type=proxy' 'base_url=http://gw.invalid' 'api_key=sk_t' 'model=x' \
    > "$HOME/.config/ccmorph/gw.conf"
  write_profile_context gw gpt-5.5=922000 glm-5.2=700000 gpt-4o=128000
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_project_picker gw http://gw.invalid sk_t
  local state="$(<"$HOME/.config/ccmorph/profiles/gw/settings.json")"

  # The label is the bare name -- the statusline shows the live window -- so no ceiling
  # appears in a row at all. The launch advisory and opt-in withhold own live safety.
  assert_contains "$state" '"label": "gpt-5.6-sol-low"' \
    'an alias-only variant the endpoint publishes must survive, labelled by its id' || rc=1
  assert_not_contains "$state" 'GPT 5.6 Sol (low)' \
    'a display_name must not replace the id in a label' || rc=1
  assert_contains "$state" '"label": "gpt-5.5"' \
    'the reconstructed id is the label; the endpoint display_name is ignored' || rc=1
  assert_contains "$state" '"label": "glm-5.2"' \
    'a model the endpoint declares no size for is offered like any other' || rc=1
  assert_not_contains "$state" '272k' \
    'no ceiling is shown alongside the name; it would duplicate the statusline' || rc=1
  assert_not_contains "$state" 'claude-fable-5-dd' \
    'the disguise must be undone: a claude- value would cap the session at 200k' || rc=1
  # A translator may overstate a model that has a smaller probe. The row still
  # belongs in the picker; the live advisory uses the smaller ceiling and names the risk.
  assert_contains "$state" 'gpt-4o' \
    'a probed model must remain selectable even when its smaller ceiling needs a warning' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_projection_never_drops_the_profiles_own_model() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # codex's model is gpt-5.6-sol, an id the endpoint only ever lists in disguise. Writing
  # the allowlist from the projection alone removes it, and a model outside the allowlist
  # is not refused but remapped -- onto Claude Code's own catalogue, which this endpoint
  # has never heard of. The session then dies on "unknown provider".
  printf '%s\n' \
    '#!/bin/sh' \
    'cat <<JSON' \
    '{"data":[{"id":"claude-fable-5-dd-los-6.5-tpg","display_name":"GPT 5.6 Sol","max_input_tokens":372000}]}' \
    'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/.claude.json"
  print -r -- '{"availableModels":["claude-fable-5-dd","gpt-5.6-sol","claude-opus-4-8"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  printf '%s\n' 'type=proxy' 'base_url=http://gw.invalid' 'api_key=sk_t' 'model=gpt-5.6-sol' \
    > "$HOME/.config/ccmorph/gw.conf"
  write_profile_context gw x=1
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_project_picker gw http://gw.invalid sk_t gpt-5.6-sol
  local settings="$(<"$HOME/.config/ccmorph/profiles/gw/settings.json")"

  assert_contains "$settings" '"gpt-5.6-sol"' \
    "the profile's own model must stay allowed however the rows are written" || rc=1
  assert_contains "$settings" '"claude-opus-4-8"' \
    'a genuine Claude entry must survive' || rc=1
  assert_not_contains "$settings" '"claude-fable-5-dd"' \
    'the old disguise prefix must go: the projection lists each id exactly' || rc=1
  rm -rf "$test_home"
  return $rc
}

# A cross-profile hop does not relaunch on the target's default: the relay hands
# the next launch `--model <id>` (ccmorph.sh `_ccm_relay_next_args`). When that id
# is a `model_map` alias the endpoint never lists it -- the shim is what turns the
# alias into a model -- so no projected row carries it. An allowlist written from
# the projected rows alone therefore drops the model the relaunch is about to ask
# for, and a launch model outside availableModels is not refused but remapped onto
# Claude Code's own catalogue: the session silently runs something else, which is
# the promise a hop must not break.
test_relay_relaunch_keeps_a_mapped_alias_allowed() {
  local -a gw_conf=(
    'type=proxy'
    'base_url=http://gw.invalid'
    'api_key=sk_t'
    'model=plain-model'
    'model_map={"sol-alias":"gpt-5.6-sol","claude-sonnet-5-5":"plain-model"}'
  )
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway_with_windows
  printf '%s\n' "${gw_conf[@]}" > "$HOME/.config/ccmorph/gw.conf"
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/.claude.json"
  print -r -- '{"availableModels":["sonnet"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  # `sonnet` resolves to the route's own newest sonnet, the mapped alias to the model
  # the map names, so the family row must not subsume it: the session would then run
  # a model the hop never chose. The rule lives in the projection, so this pins it
  # there, on the layer the projection reads.
  local rc=0
  _ccm_project_picker gw http://gw.invalid sk_t '' '' claude-sonnet-5-5 || rc=1
  local seeded="$(<"$HOME/.config/ccmorph/profiles/gw/settings.json")"
  assert_contains "$seeded" '"sonnet"' \
    'a pinned family alias keeps its row beside the mapped alias' || rc=1
  assert_contains "$seeded" '"claude-sonnet-5-5"' \
    'a pinned family alias must not subsume the mapped alias this relaunch asks for' || rc=1

  # A launch replaces the profile layer with its generated settings, so the relaunch
  # cases below run against a home that no projection has written yet.
  rm -rf "$test_home"
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway_with_windows
  printf '%s\n' "${gw_conf[@]}" > "$HOME/.config/ccmorph/gw.conf"
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/.claude.json"
  source "$CCMORPH_SOURCE"

  # The window marker is stripped for the map lookup exactly as the shim strips
  # it, through modelid.TrimWindowMarker in either case (#544), so both
  # spellings are the mapped alias. An id that is neither a map key nor a served
  # row stays out.
  local spec model expect launched allowed
  for spec in 'sol-alias:allowed' 'claude-sonnet-5-5:allowed' \
              'claude-sonnet-5-5[1m]:allowed' 'claude-sonnet-5-5[1M]:allowed' \
              'ghost-model:absent'; do
    model="${spec%%:*}"
    expect="${spec##*:}"
    print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/settings.json"
    : > "$CCMORPH_TEST_LOG"

    # Exactly the arguments `_ccm_relay_next_args` builds for a hop, and the shape
    # a `--model <id> --resume <session>` launch carries.
    _ccm_launch -a gw --model "$model" --resume relay-session >/dev/null 2>&1 || {
      print -u2 -- "the relaunch on '$model' must start Claude Code"
      rc=1
      continue
    }

    # The id on Claude Code's argv is the one the session validates against
    # availableModels, and the list it reads is the one this launch generated.
    local actual="$(<"$CCMORPH_TEST_LOG")"
    local argv_line="$(grep -m1 '^ARG' "$CCMORPH_TEST_LOG")"
    local -a argv=("${(@ps:\t:)argv_line}")
    local -i _mi=${argv[(I)--model]}
    (( _mi )) || {
      print -u2 -- "the relaunch on '$model' must hand Claude Code that model"
      rc=1
      continue
    }
    launched="${argv[_mi + 1]}"
    allowed="$(_ccm_offered_models "$actual")"
    [[ -n "$launched" && -n "$allowed" ]] || {
      print -u2 -- "the relaunch on '$model' must reach Claude Code with a generated model list"
      rc=1
      continue
    }

    if [[ "$expect" == allowed ]]; then
      assert_contains ",$allowed," ",$launched," \
        "the relaunch on '$model' carries it as --model, so the projected list must keep it" || rc=1
    else
      assert_not_contains ",$allowed," ",$launched," \
        "'$model' is no mapped alias and no served id, so it stays out of the list as it does today" || rc=1
    fi
  done

  # The same relaunch while the endpoint's catalogue cannot be fetched. An
  # exclusion is local config, true without the endpoint, so the offline branch
  # still rewrites the allowlist from what it has -- and the alias must survive
  # that rewrite too: the relaunch is about to ask for it, and a missing id is
  # not refused but remapped. With no exclusion the offline contract leaves both
  # files alone (test_projection_leaves_everything_alone_when_the_endpoint_is_down),
  # which is why this leg sets one.
  rm -rf "$test_home"
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' "${gw_conf[@]}" 'excluded_models=embed-only' \
    > "$HOME/.config/ccmorph/gw.conf"
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{"availableModels":["sonnet","plain-model","embed-only"],"modelPicker":{"options":[{"model":"plain-model"}]}}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"
  : > "$CCMORPH_TEST_LOG"

  _ccm_launch -a gw --model sol-alias --resume relay-session >/dev/null 2>&1 || {
    print -u2 -- 'the offline relaunch on a mapped alias must still start Claude Code'
    rc=1
  }
  local offline_allowed
  offline_allowed="$(_ccm_offered_models "$(<"$CCMORPH_TEST_LOG")")"
  [[ "$offline_allowed" == "sonnet,plain-model,sol-alias" ]] || {
    print -u2 -- "the offline rewrite must keep yesterday's list in order, still apply the exclusion, and add the relaunch's alias: got '$offline_allowed'"
    rc=1
  }

  rm -rf "$test_home"
  return $rc
}

test_projected_rows_use_the_real_model_id() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # Cloaking exists only so gateway DISCOVERY accepts an id -- it filters on
  # ^(claude|anthropic) before listing. Projected rows never go through discovery, and a
  # cloaked value is actively harmful: it starts with claude-, which makes Claude Code
  # skip CLAUDE_CODE_MAX_CONTEXT_TOKENS and hand the session 200,000 however the profile
  # is configured. Selecting a row labelled 372k then gave 200k. Both endpoints route the
  # real name, so that is what the row carries.
  printf '%s\n' \
    '#!/bin/sh' 'cat <<JSON' \
    '{"data":[{"id":"claude-fable-5-dd-hgihx-los-6.5-tpg","display_name":"GPT 5.6 Sol (xhigh)","max_input_tokens":372000}]}' \
    'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/.claude.json"
  # A live session already picked something. Replacing the allowlist without keeping it
  # does not refuse that model, it remaps it onto Claude Code's catalogue -- which is how
  # a routed session ended up asking its local translator for a model the gateway
  # has never heard of, and getting a 502.
  print -r -- '{"model":"claude-fable-5-dd-hgihx-los-6.5-tpg"}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  printf '%s\n' 'type=proxy' 'base_url=http://gw.invalid' 'api_key=sk_t' 'model=gpt-5.6-sol' \
    > "$HOME/.config/ccmorph/gw.conf"
  write_profile_context gw x=1
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_project_picker gw http://gw.invalid sk_t gpt-5.6-sol
  local state="$(<"$HOME/.config/ccmorph/profiles/gw/settings.json")"
  local settings="$(<"$HOME/.config/ccmorph/profiles/gw/settings.json")"

  assert_contains "$state" '"model": "gpt-5.6-sol-xhigh"' \
    'a projected row must carry the real id, so the full window applies' || rc=1
  assert_not_contains "$state" '"model": "claude-fable-5-dd' \
    'a cloaked value would cap the session at 200,000' || rc=1
  # Superseded by rewriting the stored id outright: the session keeps the same model,
  # addressed by the name that gets the full window, and that name is allowed.
  assert_contains "$settings" '"model": "gpt-5.6-sol-xhigh"' \
    "a live session's chosen model must survive, remapping kills the session" || rc=1
  rm -rf "$test_home"
  return $rc
}

test_projection_undisguises_a_stored_model() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # A model chosen before the rows carried real ids stays in settings.json as the
  # disguised name, and a disguised name is what caps the session at 200,000. Leaving it
  # means the profile keeps the reduced window until the user happens to re-pick. The two
  # ids address the same model, so rewriting it changes nothing except the window.
  printf '%s\n' \
    '#!/bin/sh' 'cat <<JSON' \
    '{"data":[{"id":"claude-fable-5-dd-hgihx-los-6.5-tpg","display_name":"GPT 5.6 Sol (xhigh)","max_input_tokens":372000}]}' \
    'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/.claude.json"
  print -r -- '{"model":"claude-fable-5-dd-hgihx-los-6.5-tpg"}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  printf '%s\n' 'type=proxy' 'base_url=http://gw.invalid' 'api_key=sk_t' 'model=gpt-5.6-sol' \
    > "$HOME/.config/ccmorph/gw.conf"
  write_profile_context gw x=1
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_project_picker gw http://gw.invalid sk_t gpt-5.6-sol
  local settings="$(<"$HOME/.config/ccmorph/profiles/gw/settings.json")"

  assert_contains "$settings" '"model": "gpt-5.6-sol-xhigh"' \
    'a stored disguised model must be rewritten to the id that gets the full window' || rc=1
  rm -rf "$test_home"
  return $rc
}


test_the_picker_offers_a_model_whatever_its_siblings_declare() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # This used to assert flat-detection semantics IN THE PICKER: two models declaring
  # the same window plus one declaring nothing is not "flat", so the two survived and
  # the third was dropped for want of a probe. The picker no longer decides a
  # row's existence from a window at all, so the flat question moved entirely to
  # _ccm_endpoint_window -- where it still matters (a flat default must not become a
  # session's real budget) and where it stays covered by
  # test_a_flat_endpoint_declaration_yields_to_probe_at_launch and
  # test_a_genuine_shared_window_is_not_mistaken_for_flat.
  #
  # What the picker owes now is simpler and is what this asserts: every chat-capable
  # model the endpoint serves is offered, whatever it or its siblings declare.
  printf '%s\n' \
    '#!/bin/sh' 'cat <<JSON' \
    '{"data":[' \
    '{"id":"a","context_length":200000},' \
    '{"id":"b","context_length":200000},' \
    '{"id":"c"}' \
    ']}' 'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  write_profile_context gw unrelated=1
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/.claude.json"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0 state
    _ccm_project_picker gw http://gw.invalid sk_t
  state="$(<"$HOME/.config/ccmorph/profiles/gw/settings.json")"
  assert_contains "$state" '"model": "a"' \
    'a declared model must be offered' || rc=1
  assert_contains "$state" '"model": "b"' \
    'a model declaring the same window as a sibling must be offered' || rc=1
  assert_contains "$state" '"model": "c"' \
    'a model declaring no window at all must be offered too' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_picker_follows_gateway_chat_capabilities() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # Gateway capability declarations decide visibility, not model-name guesses.
  printf '%s\n' \
    '#!/bin/sh' 'cat <<JSON' \
    '{"data":[' \
    '{"id":"gpt-5.6-sol","capabilities":{"inference":true,"completion":false,"embeddings":true,"chat_completion":true,"image_generation":false}},' \
    '{"id":"text-embedding-3-large","capabilities":{"inference":true,"completion":false,"embeddings":true,"chat_completion":true,"image_generation":false}},' \
    '{"id":"text-embedding-3-small","capabilities":{"inference":true,"completion":false,"embeddings":true,"chat_completion":true,"image_generation":false}},' \
    '{"id":"bge-m3","capabilities":{"inference":true,"completion":false,"embeddings":true,"chat_completion":false,"image_generation":false}},' \
    '{"id":"gpt-image-2"}' \
    ']}' 'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  # No registry file on purpose: this test's models are all unprobed, and the picker
  # no longer requires a registry to exist. An absent registry costs rows nothing.
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/.claude.json"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0 state
    _ccm_project_picker gw http://gw.invalid sk_t
  state="$(<"$HOME/.config/ccmorph/profiles/gw/settings.json")"
  assert_contains "$state" '"model": "gpt-5.6-sol"' \
    'a real chat model with this exact capability block must still be offered' || rc=1
  assert_contains "$state" 'text-embedding-3-large' \
    'explicit chat capability must be honored even for an embedding-shaped name' || rc=1
  assert_contains "$state" 'text-embedding-3-small' \
    'catalogue visibility is independent of protocol classification' || rc=1
  assert_not_contains "$state" 'bge-m3' \
    'explicit chat_completion:false is excluded' || rc=1
  assert_contains "$state" 'gpt-image-2' \
    'missing capability metadata must not become a name-based exclusion' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_picker_skips_a_malformed_non_string_model_id() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    '#!/bin/sh' 'cat <<JSON' \
    '{"data":[' \
    '{"id":{"bad":true},"context_length":300000},' \
    '{"id":"valid","context_length":400000},' \
    '{"id":[],"context_length":500000}' \
    ']}' 'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  write_profile_context gw unrelated=1
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/.claude.json"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_project_picker gw http://gw.invalid sk_t
  assert_contains "$(<"$HOME/.config/ccmorph/profiles/gw/settings.json")" '"model": "valid"' \
    'one malformed id must not abort every valid picker row' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_picker_uses_a_route_scoped_registry_probe() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    '#!/bin/sh' 'cat <<JSON' \
    '{"data":[{"id":"route-only"}]}' 'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  printf '%s\n' 'gw:route-*=700000' > "$HOME/registry.conf"
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/.claude.json"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_project_picker gw http://gw.invalid sk_t
  assert_contains "$(<"$HOME/.config/ccmorph/profiles/gw/settings.json")" '"model": "route-only"' \
    'the picker must use the canonical route-scoped registry probe' || rc=1
  rm -rf "$test_home"
  return $rc
}

# The allowlist above is also the sweep: `_ccm_run_claude` unsets every key on it except the tuning keys (_CCMORPH_TUNING_ENV: the shell value passes through unless the profile declares one), so a
# profile that omits one gets Claude Code's default rather than whatever this shell
# happens to export. That is the invariant an earlier permitted-but-never-cleared split
# broke, so pin it BEHAVIOURALLY -- an earlier version asserted on the source text and
# was defeated twice: `grep -A6` stopped inside the comment block once it grew, and
# naming the array said nothing about the loop body, so replacing `unset` with `:` kept
# it green.
test_the_launch_sweep_clears_every_allowlisted_env_key() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  local rc=0 k

  # Every key the engine reads for a window or a compaction trigger must be on the
  # list, or an ambient export reaches the engine while ccmorph computes from a
  # different value.
  local -a must_sweep=(
    CLAUDE_CODE_MAX_CONTEXT_TOKENS
    CLAUDE_CODE_MAX_OUTPUT_TOKENS
    CLAUDE_CODE_AUTO_COMPACT_WINDOW
    CLAUDE_AUTOCOMPACT_PCT_OVERRIDE
    CLAUDE_CODE_DISABLE_1M_CONTEXT
    CLAUDE_CODE_DISABLE_UNKNOWN_MODEL_WINDOW_ENFORCEMENT
    CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY
  )
  for k in "${must_sweep[@]}"; do
    (( ${_CCMORPH_PROFILE_ENV[(Ie)$k]} )) || {
      print -u2 -- "FAIL: $k reaches the engine unswept; add it to _CCMORPH_PROFILE_ENV"
      rc=1
    }
  done

  # Export the whole list, enter the launch path with a stub `claude` that reports
  # what survived, and require the report to be empty.
  printf '%s\n' '#!/bin/sh' 'env | grep -E "^(CLAUDE_|ANTHROPIC_|CCMORPH_|MAX_THINKING)" | cut -d= -f1 | sort' \
    > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"

  local survived
  survived=$(
    unset CLAUDECODE CLAUDE_CODE_CHILD_SESSION  # a top-level shell; the runner may itself be Claude Code
    for k in "${_CCMORPH_PROFILE_ENV[@]}"; do
      export "$k=ambient-leak"
    done
    _ccm_run_claude --
  )

  for k in "${_CCMORPH_PROFILE_ENV[@]}"; do
    # The repair flag is re-exported deliberately by the launch path itself when
    # a profile asks for it; here no profile does, so nothing survives.
    # Client tuning keys are the one deliberate exception (#53): the shell's value
    # passes through when the profile does not declare the key.
    if (( ${_CCMORPH_TUNING_ENV[(Ie)$k]} )); then
      grep -qx -- "$k" <<< "$survived" || {
        print -u2 -- "FAIL: tuning key $k did not pass through from the shell"
        rc=1
      }
    elif grep -qx -- "$k" <<< "$survived"; then
      print -u2 -- "FAIL: $k survived the launch sweep; an ambient export reaches the engine"
      rc=1
    fi
  done

  rm -rf "$test_home"
  return $rc
}

test_launch_warns_about_a_hand_set_disguised_model() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  # /model accepts an id outside the catalogue, so a disguised name can still be typed in
  # by hand -- and it silently caps the session at 200,000 with nothing said.
  print -r -- '{"model":"claude-fable-5-dd-los-6.5-tpg","availableModels":["gpt-5.6-sol"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  printf '%s\n' 'type=proxy' 'base_url=http://gw.invalid' 'api_key=sk_t' 'model=gpt-5.6-sol' \
    > "$HOME/.config/ccmorph/gw.conf"
  write_profile_context gw x=1
  source "$CCMORPH_SOURCE"

  local rc=0 err
  err=$(_ccm_invariant_warn gw 2>&1)
  assert_contains "$err" '200k' \
    'a disguised session model must be reported with what it costs' || rc=1
  assert_contains "$err" 'gpt-5.6-sol' \
    'the warning must name the id that gets the full window' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_projection_omits_models_that_cannot_serve_a_session() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # Claude Code only ever calls /v1/messages. An image model answers that with
  # "only supported on /v1/images/generations", so selecting its row 503s on the first
  # turn. Nothing in its /v1/models record says so -- the shape is identical to a chat
  # model's -- which is why this is a name list and why it is worth a test.
  printf '%s\n' \
    '#!/bin/sh' 'cat <<JSON' \
    '{"data":[' \
    '{"id":"claude-fable-5-dd-2-egami-tpg","display_name":"GPT Image 2","max_input_tokens":200000},' \
    '{"id":"claude-fable-5-dd-los-6.5-tpg","display_name":"GPT 5.6 Sol","max_input_tokens":372000}' \
    ']}' 'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/.claude.json"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  printf '%s\n' 'type=proxy' 'base_url=http://gw.invalid' 'api_key=sk_t' 'model=gpt-5.6-sol' \
    > "$HOME/.config/ccmorph/gw.conf"
  write_profile_context gw x=1
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_project_picker gw http://gw.invalid sk_t gpt-5.6-sol
  local state="$(<"$HOME/.config/ccmorph/profiles/gw/settings.json")"

  assert_not_contains "$state" 'Image' \
    'a model that cannot answer /v1/messages must not be offered' || rc=1
  assert_contains "$state" 'gpt-5.6-sol' \
    'a chat model beside it must still be offered' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_setup_dir_shares_output_styles_with_canonical() {
  # Regression guard: every read-only content dir in `_ccm_setup_dir`'s shared[]
  # set must become a symlink into ~/.claude so behaviour does not fork per
  # profile. output-styles was omitted from that set, so the output style never
  # went global across profiles — this asserts it (and its siblings) are shared.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"

  # canonical content the shared[] set links to
  mkdir -p "$HOME/.claude/output-styles" "$HOME/.claude/commands" \
           "$HOME/.claude/skills" "$HOME/.claude/hooks" "$HOME/.claude/plugins"
  : > "$HOME/.claude/output-styles/i-have-adhd.md"
  printf '%s\n' 'type=sub' 'email=test@example.invalid' \
    > "$HOME/.config/ccmorph/gw.conf"

  source "$CCMORPH_SOURCE"
  typeset -gA _ccm=(type sub)
  _ccm_setup_dir_unlocked gw || {
    unset _ccm
    print -u2 -- 'setup_dir must provision the profile'
    rm -rf "$test_home"; return 1
  }
  unset _ccm

  local rc=0 item link src
  for item in output-styles commands skills hooks plugins agents projects paste-cache; do
    link="$HOME/.config/ccmorph/profiles/gw/$item"
    src="$HOME/.claude/$item"
    if [[ ! -L "$link" || "${link:A}" != "${src:A}" ]]; then
      print -u2 -- "'$item' must be a symlink into ~/.claude (was: ${link}=$(readlink $link 2>/dev/null || echo not-a-symlink))"
      rc=1
    fi
  done
  rm -rf "$test_home"
  return $rc
}

test_setup_dir_removes_a_stale_ccmorph_statusline() {
  # v1.7.x auto-wired a ccmorph statusline into every profile's settings.json.
  # The engine-level window mechanism replaced it, and the script no longer
  # ships -- a leftover entry would spawn a missing command on every render.
  # Provisioning is the chokepoint every profile passes through, so the same
  # place that wired it cleans it up.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  printf '%s\n' 'type=sub' 'email=test@example.invalid' \
    > "$HOME/.config/ccmorph/gw.conf"
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  printf '%s\n' \
    "{\"statusLine\":{\"type\":\"command\",\"command\":\"$HOME/.config/ccmorph/statusline\"},\"model\":\"kept\"}" \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"

  source "$CCMORPH_SOURCE"
  typeset -gA _ccm=(type sub)
  _ccm_setup_dir_unlocked gw || {
    unset _ccm
    print -u2 -- 'setup_dir must provision the profile'
    rm -rf "$test_home"; return 1
  }
  unset _ccm

  local rc=0 state
  state=$(python3 -c '
import json, sys
with open(sys.argv[1], encoding="utf-8") as fh:
    doc = json.load(fh)
print((doc.get("statusLine") or {}).get("command") or "none", doc.get("model"))
' "$HOME/.config/ccmorph/profiles/gw/settings.json")

  if [[ "$state" != "none kept" ]]; then
    print -u2 -- "a stale ccmorph statusline must be unwired, other keys kept (got: $state)"
    rc=1
  fi
  rm -rf "$test_home"
  return $rc
}

test_setup_dir_never_touches_a_users_own_statusline() {
  # Someone with their own bar (a themed one, a different tool's) must keep it.
  # The cleanup removes only what ccmorph itself wired -- never a deliberate
  # user choice.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  printf '%s\n' 'type=sub' 'email=test@example.invalid' \
    > "$HOME/.config/ccmorph/gw.conf"
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  printf '%s\n' '{"statusLine":{"type":"command","command":"/my/own/bar.sh"}}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"

  source "$CCMORPH_SOURCE"
  typeset -gA _ccm=(type sub)
  _ccm_setup_dir_unlocked gw || {
    unset _ccm
    print -u2 -- 'setup_dir must provision the profile'
    rm -rf "$test_home"; return 1
  }
  unset _ccm

  local rc=0 wired
  wired=$(python3 -c '
import json, sys
with open(sys.argv[1], encoding="utf-8") as fh:
    print((json.load(fh).get("statusLine") or {}).get("command") or "")
' "$HOME/.config/ccmorph/profiles/gw/settings.json")

  if [[ "$wired" != /my/own/bar.sh ]]; then
    print -u2 -- "a user's own statusLine must survive provisioning (got: $wired)"
    rc=1
  fi
  rm -rf "$test_home"
  return $rc
}

test_no_statusline_machinery_ships() {
  # The per-model context window is delivered engine-side (the route-ceiling env
  # plus the native autoCompactWindow setting), so ccmorph ships no display
  # machinery: no script, no subcommand, no wiring, no README mention. A display
  # can only repaint a number; it can never move the compaction trigger.
  local rc=0

  if [[ -e "$REPO_ROOT/statusline" ]]; then
    print -u2 -- 'ccmorph must not ship a statusline script'
    rc=1
  fi
  if grep -qE '^\s+statusline\)' "${CCMORPH_LIBRARY[@]}"; then
    print -u2 -- 'ccmorph must expose no `statusline` subcommand'
    rc=1
  fi
  if grep -q '_ccm_wire_statusline' "${CCMORPH_LIBRARY[@]}"; then
    print -u2 -- 'provisioning must not wire a statusline'
    rc=1
  fi
  if grep -qiE '(ccmorph|^\s*\$) statusline' "$REPO_ROOT/README.md"; then
    print -u2 -- 'the README must not teach a statusline command'
    rc=1
  fi
  return $rc
}

test_setup_dir_is_idempotent_on_settings() {
  # Provisioning runs on EVERY launch, so any pass that rewrote settings.json
  # each time would churn the file (and its mtime) forever.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  printf '%s\n' 'type=sub' 'email=test@example.invalid' \
    > "$HOME/.config/ccmorph/gw.conf"

  source "$CCMORPH_SOURCE"
  typeset -gA _ccm=(type sub)
  _ccm_setup_dir_unlocked gw >/dev/null 2>&1
  local first
  first=$(cat "$HOME/.config/ccmorph/profiles/gw/settings.json" 2>/dev/null)
  _ccm_setup_dir_unlocked gw >/dev/null 2>&1
  local second
  second=$(cat "$HOME/.config/ccmorph/profiles/gw/settings.json" 2>/dev/null)
  unset _ccm

  local rc=0
  if [[ "$first" != "$second" ]]; then
    print -u2 -- 'repeated provisioning must not rewrite settings.json'
    rc=1
  fi
  rm -rf "$test_home"
  return $rc
}

test_setup_dir_links_the_harness_even_before_content_exists() {
  # A colleague adds profiles FIRST and installs skills/plugins later. The
  # shared dirs must be created in ~/.claude and linked at provisioning even
  # when empty, so later content reaches every profile with no re-add.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  printf '%s\n' 'type=sub' 'email=test@example.invalid' \
    > "$HOME/.config/ccmorph/gw.conf"
  source "$CCMORPH_SOURCE"
  typeset -gA _ccm=(type sub)
  _ccm_setup_dir_unlocked gw || {
    unset _ccm; print -u2 -- 'setup_dir must provision the profile'
    rm -rf "$test_home"; return 1
  }
  unset _ccm

  local rc=0 item link src
  for item in skills hooks plugins commands output-styles session-env file-history; do
    link="$HOME/.config/ccmorph/profiles/gw/$item"
    src="$HOME/.claude/$item"
    [[ -d "$src" ]] || { print -u2 -- "canonical '$item' must be created"; rc=1 }
    if [[ ! -L "$link" || "${link:A}" != "${src:A}" ]]; then
      print -u2 -- "'$item' must be linked even with no content yet"
      rc=1
    fi
  done
  rm -rf "$test_home"
  return $rc
}

test_late_harness_files_heal_on_next_setup() {
  # A CLAUDE.md (or keybindings.json) written to ~/.claude AFTER the profile
  # existed must reach the profile on the next launch's setup pass — the
  # fast path must notice the missing link, not short-circuit past it.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  # apikey, not sub: an apikey profile writes config.json at provisioning, so
  # the fast path genuinely engages — the case that used to skip the heal.
  printf '%s\n' 'type=apikey' 'api_key=sk-test' 'base_url=https://gw.invalid' \
    > "$HOME/.config/ccmorph/gw.conf"
  source "$CCMORPH_SOURCE"
  typeset -gA _ccm=(type apikey)
  _ccm_setup_dir_unlocked gw || { unset _ccm; rm -rf "$test_home"; return 1 }
  unset _ccm

  local rc=0
  [[ -e "$HOME/.config/ccmorph/profiles/gw/CLAUDE.md" ]] && {
    print -u2 -- 'sanity: no CLAUDE.md link expected before the file exists'
    rc=1
  }
  print 'shared memory' > "$HOME/.claude/CLAUDE.md"
  typeset -gA _ccm=(type apikey)
  _ccm_setup_dir gw || { unset _ccm; rm -rf "$test_home"; return 1 }
  unset _ccm
  [[ -L "$HOME/.config/ccmorph/profiles/gw/CLAUDE.md" && \
     "$(<"$HOME/.config/ccmorph/profiles/gw/CLAUDE.md")" == 'shared memory' ]] \
    || { print -u2 -- 'late CLAUDE.md must be linked by the next setup pass'; rc=1 }
  rm -rf "$test_home"
  return $rc
}

test_profile_local_harness_content_survives_an_upgrade() {
  # A v1.0 profile may hold a REAL skills dir with content. Skills belong to
  # their owning tool, so provisioning refuses and moves nothing rather than
  # merging (see tests/shared_recovery_test.py) — and never loses a file. A real
  # profile-local FILE (CLAUDE.md) is a deliberate override: respected.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  printf '%s\n' 'type=sub' 'email=test@example.invalid' \
    > "$HOME/.config/ccmorph/gw.conf"
  mkdir -p "$HOME/.config/ccmorph/profiles/gw/skills/my-skill"
  print 'local skill' > "$HOME/.config/ccmorph/profiles/gw/skills/my-skill/SKILL.md"
  print 'local override' > "$HOME/.config/ccmorph/profiles/gw/CLAUDE.md"
  print 'canonical memory' > "$HOME/.claude/CLAUDE.md"
  source "$CCMORPH_SOURCE"
  typeset -gA _ccm=(type sub)
  local rc=0 err
  err=$(_ccm_setup_dir_unlocked gw 2>&1) \
    && { print -u2 -- 'a skills collision must refuse, not merge'; rc=1 }
  unset _ccm
  [[ $err == *'nothing moved'* ]] \
    || { print -u2 -- "refusal must say nothing moved: $err"; rc=1 }
  [[ "$(<"$HOME/.config/ccmorph/profiles/gw/skills/my-skill/SKILL.md")" == 'local skill' ]] \
    || { print -u2 -- 'profile-local skill content must stay in place'; rc=1 }
  [[ ! -e "$HOME/.claude/skills/my-skill" ]] \
    || { print -u2 -- 'nothing may move into the shared store'; rc=1 }
  [[ ! -L "$HOME/.config/ccmorph/profiles/gw/CLAUDE.md" && \
     "$(<"$HOME/.config/ccmorph/profiles/gw/CLAUDE.md")" == 'local override' ]] \
    || { print -u2 -- 'a real profile-local file is an override, never replaced'; rc=1 }
  rm -rf "$test_home"
  return $rc
}

# Record scheduling without starting work; any direct invocation is a regression.
fake_context_refresh() {
  printf '%s\n' '#!/bin/sh' \
    'printf "%s\\n" "$*" >> "$HOME/refresh.direct"' \
    'exit 1' > "$CCMORPH_LIB_DIR/../libexec/context-probe"
  chmod +x "$CCMORPH_LIB_DIR/../libexec/context-probe"
  # The launch spawns its background sizing through the core: this one records it.
  mkdir -p "$HOME/core"
  printf '%s\n' '#!/bin/sh' "real='$_CCMORPH_LIBEXEC_DIR/ccmorph-core'" \
    'if [ "$1 $2" = "context-probe --declared-only" ]; then printf "%s\n" "$*" >> "$HOME/background.args"; exit 0; fi' \
    'exec "$real" "$@"' > "$HOME/core/ccmorph-core"
  chmod +x "$HOME/core/ccmorph-core"
  _CCMORPH_LIBEXEC_DIR="$HOME/core"  # the caller's local
}

test_add_context_refresh_is_background_and_declared_only() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  local _CCMORPH_LIBEXEC_DIR="$_CCMORPH_LIBEXEC_DIR"
  fake_context_refresh
  local out rc=0
  out=$(print -l apikey custom 'http://gw.invalid' sk-test-not-real '' | ccmorph add gw 2>&1)
  assert_contains "$out" 'Added' 'adding a gateway must still succeed' || rc=1
  local scheduled=""
  local -i i
  # The refresh is detached by design; wait on the shared bound for its record.
  for (( i = 0; i < CCMORPH_TEST_HANG_TIMEOUT * 10; i++ )); do [[ -s "$HOME/background.args" ]] && break; sleep 0.1; done
  [[ -f "$HOME/background.args" ]] && scheduled="$(<"$HOME/background.args")"
  assert_contains "$scheduled" 'context-probe --declared-only --profile gw --deadline 30' \
    'add must schedule only a bounded, free metadata refresh' || rc=1
  [[ ! -f "$HOME/refresh.direct" ]] || { print -u2 'add synchronously ran the refresh'; rc=1; }
  rm -rf "$test_home"
  return $rc
}

test_launch_resolves_scoped_registry_globs() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  install_model_window
  write_apikey_conf gw 'api_key=test-key' 'base_url=https://gateway.invalid' 'model=gpt-example'
  print -r -- 'gw:gpt-*=333333' > "$HOME/.config/ccmorph/model-registry"
  source "$CCMORPH_SOURCE"
  local _CCMORPH_LIBEXEC_DIR="$_CCMORPH_LIBEXEC_DIR"
  fake_context_refresh
  local rc=0
  _ccm_launch -a gw prompt >/dev/null 2>&1 || rc=1
  assert_contains "$(<"$CCMORPH_TEST_LOG")" 'MAX_CONTEXT=333333' \
    'launch must use canonical scoped wildcard registry matching' || rc=1
  assert_not_contains "$(<"$HOME/background.args")" 'context-probe' \
    'a wildcard-known window needs no refresh' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_context_refresh_does_not_wait_for_metadata() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  # Exercise the actual background helper with a bounded slow executable, not
  # network traffic. Its completion belongs to the log, never to the caller.
  printf '%s\n' '#!/usr/bin/env python3' 'import time' \
    'time.sleep(2)' 'print("metadata complete", flush=True)' \
    > "$CCMORPH_LIB_DIR/../libexec/context-probe"
  chmod +x "$CCMORPH_LIB_DIR/../libexec/context-probe"
  local _CCMORPH_LOG="$HOME/refresh.log"
  local rc=0
  _ccm_probe_nudge gw
  # The helper sleeps 2 s before it says anything, so a completion line in the
  # log at this instant would mean the caller waited for it. Read the event, not
  # the clock: how long the return took is the scheduler's business, and a
  # loaded host can spend a second on a spawn the test has no claim about.
  assert_not_contains "$(<"$HOME/refresh.log")" 'metadata complete' \
    'the nudge must return before the background helper completes' || rc=1
  PYTHONPATH="${REPO_ROOT}/tests" python3 - "$HOME/refresh.log" <<'PY' || rc=1
from pathlib import Path
import sys, time
from support import HANG_TIMEOUT
path = Path(sys.argv[1])
deadline = time.monotonic() + HANG_TIMEOUT
while time.monotonic() < deadline:
    if path.exists() and "metadata complete" in path.read_text():
        break
    time.sleep(0.05)
else:
    raise SystemExit("background metadata never completed in the log")
PY
  rm -rf "$test_home"
  return $rc
}

test_launch_context_lookup_is_local_before_background_refresh() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  install_model_window
  write_apikey_conf gw 'api_key=test-key' 'base_url=https://gateway.invalid' 'model=opaque-model'
  source "$CCMORPH_SOURCE"
  local _CCMORPH_LIBEXEC_DIR="$_CCMORPH_LIBEXEC_DIR"
  fake_context_refresh
  local rc=0 actual scheduled
  _ccm_launch -a gw prompt >/dev/null 2>&1 || rc=1
  actual="$(<"$CCMORPH_TEST_LOG")"
  scheduled="$(<"$HOME/background.args")"
  assert_not_contains "$actual" 'Context limit unknown for opaque-model' \
    'unknown context is a silent safe default, not a warning' || rc=1
  assert_contains "$scheduled" 'context-probe --declared-only --profile gw --deadline 30' \
    'an unknown launch must schedule free metadata work off its critical path' || rc=1
  [[ ! -f "$HOME/context.endpoint" ]] || { print -u2 'launch fetched context synchronously'; rc=1; }
  [[ ! -f "$HOME/refresh.direct" ]] || { print -u2 'launch ran the refresh synchronously'; rc=1; }

  # A remembered window is useful even if the registry has no entry. Launching it
  # again must neither fetch context nor schedule another context refresh.
  mkdir -p "$HOME/.config/ccmorph/profiles/gw/cache"
  print -r -- $'other-model\t123456\nopaque-model\t372000' \
    > "$HOME/.config/ccmorph/profiles/gw/cache/context-window"
  : > "$HOME/background.args"
  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a gw prompt >/dev/null 2>&1 || rc=1
  actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'MAX_CONTEXT=372000' 'a cached model keeps its known ceiling' || rc=1
  assert_contains "$actual" '"autoCompactWindow":372000' 'the cache supplies the native budget' || rc=1
  assert_not_contains "$(<"$HOME/background.args")" 'context-probe' \
    'a known cached window must not schedule redundant work' || rc=1

  # A route-specific registry update outranks the older per-model cache.
  write_profile_context gw opaque-model=512000
  : > "$HOME/background.args"
  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a gw prompt >/dev/null 2>&1 || rc=1
  assert_contains "$(<"$CCMORPH_TEST_LOG")" 'MAX_CONTEXT=512000' \
    'registry state must precede the remembered launch cache' || rc=1
  assert_not_contains "$(<"$HOME/background.args")" 'context-probe' \
    'a known registry window must not schedule redundant work' || rc=1
  [[ ! -f "$HOME/context.endpoint" && ! -f "$HOME/refresh.direct" ]] || rc=1
  rm -rf "$test_home"
  return $rc
}

test_probe_dispatch_preserves_explicit_inference_arguments() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  print -r -- 'type=apikey' > "$HOME/.config/ccmorph/gw.conf"
  printf '%s\n' '#!/bin/sh' 'printf "%s\\n" "$@" > "$HOME/probe.args"' \
    > "$CCMORPH_LIB_DIR/../libexec/context-probe"
  chmod +x "$CCMORPH_LIB_DIR/../libexec/context-probe"
  local out rc=0
  out=$(ccmorph models probe --profile gw --model opaque-model --allow-inference --deadline 30)
  [[ "$(<"$HOME/probe.args")" == $'--profile\ngw\n--model\nopaque-model\n--allow-inference\n--deadline\n30' ]] || {
    print -u2 'probe must preserve option values rather than turn them into profile flags'; rc=1
  }
  out=$(ccmorph models probe gw --declared-only 2>&1)
  [[ "$(<"$HOME/probe.args")" == $'--profile\ngw\n--declared-only' ]] || rc=1
  # Metadata-only is the default and needs no banner; only paid mode warns.
  assert_not_contains "$out" 'may incur charges' 'the default run must not print the paid-mode warning' || rc=1
  assert_not_contains "$out" 'one probe per model' 'the default must not promise an inference sweep' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_add_gateway_profile_offers_probe() {
  # A colleague connecting a gateway does not know `ccmorph probe` exists.
  # Adding a routed profile harvests the free listing-stated sizes on the spot
  # and — when the route states none — says what to run, right there.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  source "$CCMORPH_SOURCE"
  local out rc=0
  out=$(print -l apikey custom 'http://gw.invalid' sk-test-not-real '' | ccmorph add gw 2>&1)
  # The nudge runs against an unreachable fake gateway, so it may produce no
  # window-related output — that is correct: a down endpoint is not an error.
  # Verify the profile was created and the nudge did not abort the add.
  [[ "$out" == *"Added"* ]] \
    || { print -u2 -- 'adding a routed profile must succeed even when the endpoint is unreachable'; rc=1 }
  rm -rf "$test_home"
  return $rc
}

test_add_native_profile_stays_quiet_about_probe() {
  # Native Anthropic needs no probing — the nudge there would be noise.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  source "$CCMORPH_SOURCE"
  local out rc=0
  out=$(print -l apikey custom '' sk-test-not-real '' | ccmorph add nat 2>&1)
  [[ "$out" == *"ccmorph probe"* ]] \
    && { print -u2 -- 'a native profile must not be nudged to probe'; rc=1 }
  rm -rf "$test_home"
  return $rc
}

test_add_apikey_profile_approves_its_key() {
  # Claude Code asks "Do you want to use this API key?" on a profile's first
  # launch and highlights No, which stores the key as refused for good. `add`
  # records the answer it would have stored, so the question never appears.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  source "$CCMORPH_SOURCE"
  local key='sk-issue-236-test-key' out rc=0
  out=$(print -l apikey custom '' "$key" '' | ccmorph add nat 2>&1)
  python3 - "$HOME/.config/ccmorph/profiles/nat/.claude.json" "${key[-20,-1]}" <<'PYKEY' || rc=1
import json, sys
doc = json.load(open(sys.argv[1]))
responses = doc.get("customApiKeyResponses") or {}
assert responses.get("approved") == [sys.argv[2]], responses
assert sys.argv[2] not in (responses.get("rejected") or []), responses
PYKEY
  [[ "$out" == *"Added"* ]] || { print -u2 -- 'adding an api-key profile must succeed'; rc=1; }
  assert_not_contains "$out" 'may ask you to approve' \
    'add must not leave the person to guess which answer to give' || rc=1
  assert_not_contains "$out" "$key" 'add must never print the key' || rc=1
  # A file ccmorph cannot safely rewrite keeps the question, so add says which
  # answer to give instead of leaving No highlighted as the only guidance.
  printf '%s\n' '{"customApiKeyResponses":"not-an-object"}' > "$HOME/.claude.json"
  out=$(print -l apikey custom '' "$key" '' | ccmorph add asked 2>&1)
  [[ "$out" == *"Added"* ]] || { print -u2 -- 'add must still succeed when the answer cannot be recorded'; rc=1; }
  assert_contains "$out" 'choose Yes' \
    'add must name the answer when it cannot record it' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_add_cleans_a_pasted_credential_issue_254() {
  # A credential pasted from a password manager or a chat arrives wrapped in
  # quotes or trailing whitespace; the terminal adds nothing a typed secret has.
  # Both are removed at the prompt, and only INTERNAL whitespace is refused —
  # there, at the key prompt, not after later questions in config-file words.
  local test_home rc=0 out
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  source "$CCMORPH_SOURCE"
  # Quotes and surrounding spaces come off an API key, and the profile saves.
  out=$(print -l apikey custom http://gw.invalid '  "sk-quoted-not-real"  ' | ccmorph add trim 2>&1)
  [[ "$(<"$HOME/.config/ccmorph/trim.conf")" == *$'api_key=sk-quoted-not-real\n'* ]] \
    || { print -u2 -- 'a quoted, space-padded key must be stored clean'; rc=1 }
  # The token prompt cleans the same way. ($(<file) drops the file's final
  # newline, so the token is pinned to its own line and the end of the string.)
  out=$(print -l token '  "sk-ant-oat01-example-token-0123456789abcdef"  ' | ccmorph add tok 2>&1)
  [[ "$(<"$HOME/.config/ccmorph/tok.conf")" == *$'\ntoken=sk-ant-oat01-example-token-0123456789abcdef' ]] \
    || { print -u2 -- 'a quoted, space-padded token must be stored clean'; rc=1 }
  # Internal whitespace is refused at the key prompt itself: the re-prompted
  # key is the next line, and the endpoint question is asked once, before the
  # key — not again between a bad key and its refusal.
  out=$(print -l apikey custom http://gw.invalid 'sk bad' 'sk-good' | ccmorph add ws 2>&1)
  assert_contains "$out" 'api key contains whitespace' \
    'internal whitespace must be named at the key prompt' || rc=1
  [[ "$(<"$HOME/.config/ccmorph/ws.conf")" == *$'api_key=sk-good\n'* ]] \
    || { print -u2 -- 'a key refused at the prompt must accept the re-entered one'; rc=1 }
  rm -rf "$test_home"
  return $rc
}

test_add_reports_a_rejected_key_in_the_same_step_issue_254() {
  # The issue's first leg: a made-up key was saved as Added, and the refusal
  # surfaced only at launch (401) or a later doctor. The add now asks the
  # endpoint the same listing question doctor asks, in its own step: 2xx accepts,
  # 401 is refused and the key is asked for again, and anything else — a 403
  # that restricts the listing rather than refusing the key included (#835) — is
  # not a verdict on the key, so the profile saves and says it was not checked.
  local test_home rc=0 out rc_die code url n=0 canary=canary835 host=gateway.invalid
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  source "$CCMORPH_SOURCE"
  # A gateway that answers the listing: 401 for a key it refuses, 200 plus a
  # listing for one it takes. It records each argv line and the -K stdin config,
  # so the test can prove the key reached curl only through that config.
  write_curl_mock 'conf=$(cat)
for a do printf "%s\n" "$a" >> "$HOME/curl.argv"; done
printf "%s\n" "$conf" >> "$HOME/curl.stdin"
case "$conf" in
  *rejected*) print -- "__CCMORPH_STATUS__401" ;;
  *) print -- "{\"object\":\"list\",\"data\":[]}"; print -- "__CCMORPH_STATUS__200" ;;
esac'
  # A refused key is named in the same step, and the re-entered one is checked
  # and saved — the endpoint is not asked twice.
  out=$(print -l apikey custom http://gw.invalid sk-rejected-not-real sk-live-not-real \
    | ccmorph add gw 2>&1)
  assert_contains "$out" 'http://gw.invalid rejected the API key (HTTP 401)' \
    'a refused key must be reported in the add step, not at launch' || rc=1
  assert_contains "$out" 'http://gw.invalid accepted the API key (HTTP 200)' \
    'a re-entered key must be checked and its acceptance said' || rc=1
  assert_contains "$out" 'Added gw' 'an accepted key must still save the profile' || rc=1
  [[ "$(<"$HOME/.config/ccmorph/gw.conf")" == *'api_key=sk-live-not-real'* ]] \
    || { print -u2 -- 'the saved key must be the re-entered one'; rc=1 }
  assert_contains "$(cat "$HOME/curl.argv")" 'http://gw.invalid/v1/models?limit=1000' \
    'the check must ask the endpoint for its model listing' || rc=1
  if [[ -e "$HOME/curl.argv" ]] && grep -q 'anthropic-version' "$HOME/curl.argv"; then
    print -u2 -- 'a gateway check must not send anthropic-version'
    rc=1
  fi
  if [[ -e "$HOME/curl.argv" ]] && grep -q 'sk-' "$HOME/curl.argv"; then
    print -u2 -- 'the key must never appear on a curl command line'
    rc=1
  fi
  assert_contains "$(cat "$HOME/curl.stdin")" 'x-api-key: sk-live-not-real' \
    'the key must travel through the curl stdin config' || rc=1
  # A native add checks api.anthropic.com with the version header doctor sends.
  out=$(print -l apikey custom '' sk-native-not-real | ccmorph add nat 2>&1)
  assert_contains "$out" 'api.anthropic.com accepted the API key (HTTP 200)' \
    'a native key must be checked against api.anthropic.com' || rc=1
  assert_contains "$(cat "$HOME/curl.argv")" 'https://api.anthropic.com/v1/models?limit=1000' \
    'the native check must ask Anthropic for its listing' || rc=1
  assert_contains "$(cat "$HOME/curl.argv")" 'anthropic-version: 2023-06-01' \
    'the native check must send the version header, like doctor' || rc=1
  # Cancelling at the re-prompt (EOF) saves nothing — no half-profile.
  out=$(print -l apikey custom http://gw.invalid sk-rejected-not-real | ccmorph add die 2>&1)
  rc_die=$?
  [[ $rc_die -ne 0 ]] || { print -u2 -- 'a cancelled re-entry must fail the add'; rc=1 }
  [[ ! -e "$HOME/.config/ccmorph/die.conf" ]] \
    || { print -u2 -- 'a cancelled re-entry must save nothing'; rc=1 }
  # An endpoint that does not answer is not a verdict on the key: said so, saved.
  write_curl_mock 'exit 1'
  out=$(print -l apikey custom http://private.invalid sk-quiet-not-real | ccmorph add quiet 2>&1)
  assert_contains "$out" 'http://private.invalid did not answer, so the API key was not checked' \
    'a silent endpoint must be reported as not-checked' || rc=1
  assert_contains "$out" 'Added quiet' 'an unanswered check must not block the add' || rc=1
  # A gateway that answers the listing question with 403 restricts the listing,
  # and one without a listing answers 404/405 — neither refuses the key, since
  # each still serves chat. None is a verdict on the key: the line names the
  # refused listing, and the profile saves unchecked (#835).
  for code in 403 404 405; do
    write_curl_mock "for a do
  case \"\$a\" in */v1/models*) print -- \"__CCMORPH_STATUS__$code\"; exit 0 ;; esac
done
print -- '{\"object\":\"list\",\"data\":[]}'; print -- \"__CCMORPH_STATUS__200\""
    out=$(print -l apikey custom "http://gw$code.invalid" sk-list-leg-not-real | ccmorph add "forbid$code" 2>&1)
    assert_contains "$out" "http://gw$code.invalid: listing not allowed (HTTP $code) — the key was not checked" \
      "a $code on the listing must say the listing is not allowed, not name the key" || rc=1
    assert_contains "$out" "Added forbid$code" "a listing $code must not block the add" || rc=1
    [[ "$(<"$HOME/.config/ccmorph/forbid$code.conf")" == *'api_key=sk-list-leg-not-real'* ]] \
      || { print -u2 -- "a listing $code must still save the entered key"; rc=1 }
  done
  # A gateway URL can carry the login password it is served with. The check's
  # note and the save line both name the endpoint, and both name it redacted:
  # the password stays in the request and the profile, never in the output.
  write_curl_mock 'for a do
  case "$a" in */v1/models*) print -- "__CCMORPH_STATUS__403"; exit 0 ;; esac
done
exit 1'
  out=$(print -l apikey custom 'http://user:pw-canary835@gateway.invalid' sk-urlleg-not-real | ccmorph add pwurl 2>/dev/null)
  assert_contains "$out" 'http://gateway.invalid: listing not allowed (HTTP 403) — the key was not checked' \
    'the listing note must name the endpoint host, not its login part' || rc=1
  assert_contains "$out" 'Added pwurl' 'a login URL must still save the profile' || rc=1
  [[ "$out" != *pw-canary835@gateway.invalid* ]] \
    || { print -u2 -- 'a URL password must never reach stdout'; rc=1 }
  [[ "$(<"$HOME/.config/ccmorph/pwurl.conf")" == *'base_url=http://user:pw-canary835@gateway.invalid'* ]] \
    || { print -u2 -- 'the saved endpoint must keep the password the endpoint needs'; rc=1 }
  # A credential in the endpoint is judged on its own text, so a leak that drops
  # the host is still caught. A URL with a scheme is checked before its output
  # is judged; a scheme-less answer is refused at its own question, so no
  # key is asked for, nothing is sent, and nothing is saved.
  for url in "http://user:$canary@$host" "http://$host/v1?key=$canary"; do
    (( ++n ))
    out=$(print -l apikey custom "$url" sk-urlleg-not-real | ccmorph add "canary$n" 2>/dev/null)
    assert_contains "$out" 'listing not allowed (HTTP 403) — the key was not checked' \
      'the check must have run before its output is judged' || rc=1
    assert_not_contains "$out" "$canary" 'no part of a URL credential may reach stdout' || rc=1
  done
  for url in "user:$canary@$host" "$host/v1?key=$canary"; do
    (( ++n ))
    local add_rc=0
    out=$(print -l apikey custom "$url" sk-urlleg-not-real | ccmorph add "badurl$n" 2>&1) || add_rc=$?
    (( add_rc != 0 )) || { print -u2 -- 'a scheme-less endpoint must cancel at its own question'; rc=1 }
    assert_contains "$out" 'endpoint must be an http:// or https:// URL with a host' \
      'a scheme-less endpoint must be refused at its own question' || rc=1
    assert_not_contains "$out" 'Paste the complete API key' \
      'a refused endpoint must not ask for a key' || rc=1
    assert_not_contains "$out" 'listing not allowed' \
      'a refused endpoint must not be probed' || rc=1
    [[ ! -e "$HOME/.config/ccmorph/badurl$n.conf" ]] \
      || { print -u2 -- 'a refused endpoint must save no profile'; rc=1 }
    assert_not_contains "$out" "$canary" 'no part of a URL credential may reach output' || rc=1
  done
  # A numeric port curl cannot connect to is refused at the same question,
  # before a key is asked for, probed or saved.
  for url in "http://$host:99999" "http://$host:0"; do
    (( ++n ))
    local add_rc=0
    out=$(print -l apikey custom "$url" sk-urlleg-not-real | ccmorph add "badport$n" 2>&1) || add_rc=$?
    (( add_rc != 0 )) || { print -u2 -- 'an out-of-range port must cancel at its own question'; rc=1 }
    assert_contains "$out" 'endpoint must be an http:// or https:// URL with a host' \
      'an out-of-range port must be refused at its own question' || rc=1
    assert_not_contains "$out" 'Paste the complete API key' \
      'a refused endpoint must not ask for a key' || rc=1
    assert_not_contains "$out" 'listing not allowed' \
      'a refused endpoint must not be probed' || rc=1
    [[ ! -e "$HOME/.config/ccmorph/badport$n.conf" ]] \
      || { print -u2 -- 'a refused endpoint must save no profile'; rc=1 }
  done
  # The blank endpoint is Anthropic's own; a 403 on its listing is the same answer.
  out=$(print -l apikey custom '' sk-native-not-real | ccmorph add natforbid 2>&1)
  assert_contains "$out" 'api.anthropic.com: listing not allowed (HTTP 403) — the key was not checked' \
    'a 403 on the native listing must be named the same way' || rc=1
  assert_contains "$out" 'Added natforbid (API key → api.anthropic.com)' 'a native listing 403 must not block the add' || rc=1
  # Any other status is still no verdict on the key, in its own words.
  write_curl_mock 'print -- "__CCMORPH_STATUS__500"'
  out=$(print -l apikey custom http://gw500.invalid sk-urlleg-not-real | ccmorph add err500 2>&1)
  assert_contains "$out" 'http://gw500.invalid answered HTTP 500, so the API key was not checked' \
    'a status that refuses nothing keeps its own line' || rc=1
  assert_contains "$out" 'Added err500' 'a listing 500 must not block the add' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_add_flags_a_malformed_token_and_checks_a_shaped_one_issue_254() {
  # The issue's second leg: 'abc' was accepted by add and later called ready by
  # doctor. A Claude token has one shape, so a paste without it is refused at
  # the prompt; a shaped one is offered to Anthropic right there — Bearer-only,
  # like the launch that will spend it — and a refusal is asked for again.
  local test_home rc=0 out
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  source "$CCMORPH_SOURCE"
  # Answers the listing a token is checked with: 401 for a token containing
  # 'wrong', 200 plus a listing otherwise. Records argv and the -K stdin config
  # so the test can prove the token never touched a command line.
  write_curl_mock 'conf=$(cat)
for a do printf "%s\n" "$a" >> "$HOME/curl.argv"; done
printf "%s\n" "$conf" >> "$HOME/curl.stdin"
case "$conf" in
  *Bearer*wrong*) print -- "__CCMORPH_STATUS__401" ;;
  *) print -- "{\"object\":\"list\",\"data\":[]}"; print -- "__CCMORPH_STATUS__200" ;;
esac'
  out=$(print -l token abc sk-ant-oat01-wrong-not-real-not-real sk-ant-oat01-live-not-real-not-real \
    | ccmorph add tok 2>&1)
  assert_contains "$out" 'not a Claude token' \
    'a plainly malformed token must be flagged before it is saved' || rc=1
  assert_contains "$out" 'Anthropic rejected the token (HTTP 401)' \
    'a refused token must be reported in the add step' || rc=1
  assert_contains "$out" 'Anthropic accepted the token (HTTP 200)' \
    'a re-entered token must be checked and its acceptance said' || rc=1
  assert_contains "$out" 'Added tok' 'an accepted token must still save the profile' || rc=1
  [[ "$(<"$HOME/.config/ccmorph/tok.conf")" == *'token=sk-ant-oat01-live-not-real-not-real'* ]] \
    || { print -u2 -- 'the saved token must be the re-entered one'; rc=1 }
  assert_contains "$(cat "$HOME/curl.argv")" 'https://api.anthropic.com/v1/models?limit=1000' \
    'the check must ask Anthropic for its model listing' || rc=1
  assert_contains "$(cat "$HOME/curl.argv")" 'anthropic-version: 2023-06-01' \
    'the check must send the version header, like doctor' || rc=1
  if [[ -e "$HOME/curl.argv" ]] && grep -q 'sk-ant-oat01' "$HOME/curl.argv"; then
    print -u2 -- 'the token must never appear on a curl command line'
    rc=1
  fi
  assert_contains "$(cat "$HOME/curl.stdin")" 'Authorization: Bearer sk-ant-oat01-live-not-real-not-real' \
    'the token must travel as a Bearer through the curl stdin config' || rc=1
  if [[ -e "$HOME/curl.stdin" ]] && grep -q 'x-api-key' "$HOME/curl.stdin"; then
    print -u2 -- 'a token check must not send an x-api-key header'
    rc=1
  fi
  rm -rf "$test_home"
  return $rc
}

test_add_wrong_menu_answer_reasks_instead_of_exiting_issue_727() {
  # Issue #727: typing the gateway URL at the Provider menu printed
  # "unknown provider" and exited, losing every answer already given; the same
  # class — free text at the sign-in-method menu — printed "cancelled". A
  # wrong menu answer now re-asks with a stated try limit, a URL-shaped
  # provider answer additionally points at Custom endpoint, and the wizard
  # carries on with the answers it has. The deliberate cancels (EOF, q) still
  # cancel, and a stream of wrong answers still ends at the stated limit.
  local test_home rc=0 out st
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  source "$CCMORPH_SOURCE"
  command cp "$REPO_ROOT/share/provider-presets.tsv" "$HOME/.config/ccmorph/share/"
  # The issue's gateway answers nothing: the key is said not-checked and the
  # add saves.
  write_curl_mock 'exit 1'
  # The issue's exact opening — '3' then the URL typed where a menu number
  # goes — then the answer its hint teaches: the wizard must re-ask with the
  # pointer, keep the earlier answers, and complete.
  out=$(print -l 3 'https://api.example.invalid' custom https://api.example.invalid sk-gw-not-real \
    | ccmorph add t1 2>&1) \
    || { print -u2 -- 'a URL at the provider menu must re-ask, not exit: '"$out"; rc=1; }
  assert_contains "$out" "unknown provider 'https://api.example.invalid'" \
    'the answer that matched no row must still be named back' || rc=1
  assert_contains "$out" 'for your own URL pick' \
    'a URL-shaped provider answer must point at the row that takes a URL' || rc=1
  assert_contains "$out" ') Custom endpoint' \
    'the pointer must name the Custom endpoint row' || rc=1
  assert_contains "$out" 'try 1 of 3' \
    'the re-ask must state its try limit' || rc=1
  assert_contains "$out" 'Added t1' \
    'the wizard must finish after the re-ask — a wrong menu answer loses no progress' || rc=1
  [[ -e "$HOME/.config/ccmorph/t1.conf" ]] \
    || { print -u2 -- 'the re-asked wizard must save the profile'; rc=1; }
  # The same class at the sign-in-method menu: free text re-asks, and the
  # answer that follows completes the wizard.
  out=$(print -l gateway 3 anthropic sk-m-not-real | ccmorph add m1 2>&1) \
    || { print -u2 -- 'free text at the method menu must re-ask, not exit: '"$out"; rc=1; }
  assert_contains "$out" 'not a sign-in method' \
    'a wrong method answer must name what the menu takes' || rc=1
  assert_contains "$out" 'try 1 of 3' \
    'the method re-ask must state its try limit' || rc=1
  assert_contains "$out" 'Added m1' 'the method menu must carry on after a wrong answer' || rc=1
  # A stream of wrong answers still ends — at the stated limit, not before:
  # the second miss is still a re-ask, and nothing saves.
  out=$(print -l nope nope nope nope | ccmorph add exhaust 2>&1)
  st=$?
  (( st != 0 )) || { print -u2 -- 'wrong answers past the try limit must end the add'; rc=1; }
  assert_contains "$out" 'try 2 of 3' \
    'every answer up to the limit must be re-asked, not the first exit' || rc=1
  [[ ! -e "$HOME/.config/ccmorph/exhaust.conf" ]] \
    || { print -u2 -- 'an exhausted menu must save nothing'; rc=1; }
  # The deliberate cancel paths still cancel: q — the word the numbered menu
  # names — leaves with nothing saved, as EOF always did.
  out=$(print -l apikey q | ccmorph add quit 2>&1)
  st=$?
  (( st != 0 )) || { print -u2 -- 'q at the provider menu must cancel'; rc=1; }
  assert_contains "$out" 'cancelled' 'the deliberate cancel still says cancelled' || rc=1
  assert_not_contains "$out" 'input ended' \
    'a typed cancel is not an ended stdin and must not claim to be' || rc=1
  assert_not_contains "$out" 'config needs a terminal' \
    'a typed cancel must not name a missing terminal' || rc=1
  [[ ! -e "$HOME/.config/ccmorph/quit.conf" ]] \
    || { print -u2 -- 'a cancelled provider menu must save nothing'; rc=1; }
  # A piped EOF at every prompt of the add wizard names the config sentence
  # once, exits nonzero and saves nothing.
  local eof_msg='config needs a terminal, or one answer per prompt on stdin; input ended, nothing saved'
  out=$(ccmorph add </dev/null 2>&1)
  st=$?
  (( st != 0 )) || { print -u2 -- 'add with no name on a pipe must fail'; rc=1; }
  assert_contains "$out" 'usage: ccmorph add <profile>' \
    'add with no name must keep its usage line' || rc=1
  assert_not_contains "$out" "$eof_msg" \
    'the no-name usage refusal must not name an ended input' || rc=1
  out=$(print -l apikey custom | ccmorph add eof 2>&1)
  st=$?
  (( st != 0 )) || { print -u2 -- 'EOF at the endpoint question must cancel'; rc=1; }
  assert_contains "$out" "$eof_msg" \
    'EOF at the endpoint question must name its cause with the config sentence' || rc=1
  (( $(print -r -- "$out" | command grep -c -F -- "$eof_msg") == 1 )) \
    || { print -u2 -- "the endpoint EOF sentence must print once: $out"; rc=1 }
  [[ ! -e "$HOME/.config/ccmorph/eof.conf" ]] \
    || { print -u2 -- 'a cancelled add must save nothing'; rc=1; }
  out=$(print -l apikey | ccmorph add eofp 2>&1)
  st=$?
  (( st != 0 )) || { print -u2 -- 'EOF at the provider menu must cancel'; rc=1; }
  assert_contains "$out" "$eof_msg" \
    'EOF at the provider menu must name its cause too' || rc=1
  (( $(print -r -- "$out" | command grep -c -F -- "$eof_msg") == 1 )) \
    || { print -u2 -- "the provider-menu EOF sentence must print once: $out"; rc=1 }
  [[ ! -e "$HOME/.config/ccmorph/eofp.conf" ]] \
    || { print -u2 -- 'an ended provider menu must save nothing'; rc=1; }
  out=$(print -l apikey custom http://gw.invalid | ccmorph add eofkey 2>&1)
  st=$?
  (( st != 0 )) || { print -u2 -- 'EOF at the key question must cancel'; rc=1; }
  assert_contains "$out" "$eof_msg" \
    'EOF at the hidden key question must name its cause too' || rc=1
  (( $(print -r -- "$out" | command grep -c -F -- "$eof_msg") == 1 )) \
    || { print -u2 -- "the key EOF sentence must print once: $out"; rc=1 }
  [[ ! -e "$HOME/.config/ccmorph/eofkey.conf" ]] \
    || { print -u2 -- 'an ended key question must save nothing'; rc=1; }
  out=$(ccmorph add eofm </dev/null 2>&1)
  st=$?
  (( st != 0 )) || { print -u2 -- 'EOF at the sign-in menu must cancel'; rc=1; }
  assert_contains "$out" "$eof_msg" \
    'EOF at the very first question must name its cause too' || rc=1
  (( $(print -r -- "$out" | command grep -c -F -- "$eof_msg") == 1 )) \
    || { print -u2 -- "the sign-in-menu EOF sentence must print once: $out"; rc=1 }
  assert_contains "${${(f)out}[-1]}" 'selection needs a terminal; pass the value directly' \
    'the sign-in menu fallback must stay the last line' || rc=1
  [[ ! -e "$HOME/.config/ccmorph/eofm.conf" ]] \
    || { print -u2 -- 'an ended sign-in menu must save nothing'; rc=1; }
  out=$(print -l token | ccmorph add eoftok 2>&1)
  st=$?
  (( st != 0 )) || { print -u2 -- 'EOF at the token question must cancel'; rc=1; }
  assert_contains "$out" "$eof_msg" \
    'EOF at the hidden token question must name its cause' || rc=1
  (( $(print -r -- "$out" | command grep -c -F -- "$eof_msg") == 1 )) \
    || { print -u2 -- "the token EOF sentence must print once: $out"; rc=1 }
  [[ ! -e "$HOME/.config/ccmorph/eoftok.conf" ]] \
    || { print -u2 -- 'an ended token question must save nothing'; rc=1; }
  # The same cause after a re-ask the wizard already gave: a refused Endpoint
  # answer, and a key the endpoint rejected.
  out=$(print -l apikey custom 'not a url' | ccmorph add eofref 2>&1)
  st=$?
  (( st != 0 )) || { print -u2 -- 'EOF after a refused endpoint must cancel'; rc=1; }
  assert_contains "$out" 'endpoint must be an http:// or https:// URL with a host' \
    'the refusal must still come before the ended input' || rc=1
  assert_contains "$out" "$eof_msg" \
    'EOF at the endpoint re-ask must name its cause' || rc=1
  (( $(print -r -- "$out" | command grep -c -F -- "$eof_msg") == 1 )) \
    || { print -u2 -- "the endpoint re-ask EOF sentence must print once: $out"; rc=1 }
  [[ ! -e "$HOME/.config/ccmorph/eofref.conf" ]] \
    || { print -u2 -- 'an ended endpoint re-ask must save nothing'; rc=1; }
  write_curl_mock 'print -- "__CCMORPH_STATUS__401"'
  out=$(print -l apikey custom http://gw.invalid sk-rejected-not-real \
    | ccmorph add eof401 2>&1)
  st=$?
  (( st != 0 )) || { print -u2 -- 'EOF after a rejected key must cancel'; rc=1; }
  assert_contains "$out" 'rejected the API key (HTTP 401)' \
    'the 401 must still be named before the ended input' || rc=1
  assert_contains "$out" "$eof_msg" \
    'EOF at the key re-ask must name its cause' || rc=1
  (( $(print -r -- "$out" | command grep -c -F -- "$eof_msg") == 1 )) \
    || { print -u2 -- "the key re-ask EOF sentence must print once: $out"; rc=1 }
  [[ ! -e "$HOME/.config/ccmorph/eof401.conf" ]] \
    || { print -u2 -- 'an ended key re-ask must save nothing'; rc=1; }
  # A last answer without a trailing newline is still an answer: the stdin
  # ending right after it is not an unanswered prompt.
  write_curl_mock 'print -- "__CCMORPH_STATUS__200"'
  out=$(printf 'apikey\ncustom\nhttp://gw.invalid\nsk-eof-last-not-real' \
    | ccmorph add eoflast 2>&1)
  st=$?
  (( st == 0 )) || { print -u2 -- "a final answer without its newline must complete the add: $out"; rc=1; }
  assert_contains "$out" 'Added eoflast' \
    'a final line without a newline must still save the profile' || rc=1
  assert_not_contains "$out" "$eof_msg" \
    'a complete piped add must not claim its input ended' || rc=1
  [[ "$(<"$HOME/.config/ccmorph/eoflast.conf")" == *'api_key=sk-eof-last-not-real'* ]] \
    || { print -u2 -- 'the final line must be saved as the key'; rc=1 }
  write_curl_mock 'exit 1'
  # Without the bridge the fourth row is More sign-ins, and choosing it still
  # names the install step and saves nothing — the gate follows the printed
  # row, not the word.
  out=$(print -l 4 | ccmorph add more 2>&1)
  st=$?
  (( st != 0 )) || { print -u2 -- 'the printed More row must stop before any login'; rc=1; }
  assert_contains "$out" 'needs cliproxyapi' \
    'choosing the printed More row must still name the bridge' || rc=1
  [[ ! -e "$HOME/.config/ccmorph/more.conf" ]] \
    || { print -u2 -- 'the More row must save nothing'; rc=1; }
  # With the bridge on PATH the More sign-ins row is not printed — every
  # browser login is a row of its own — so `more` is not a menu answer there:
  # it must re-ask like any other unlisted word, not exit with the install step
  # that would throw away the answers already given.
  printf '%s\n' '#!/bin/sh' \
    'if [ "$1" = --help ]; then print -- "  -codex-login"; exit 0; fi' \
    'exit 1' > "$HOME/bin/cliproxyapi"
  chmod +x "$HOME/bin/cliproxyapi"
  out=$(print -l more 3 anthropic sk-bridge-not-real | ccmorph add bridged 2>&1) \
    || { print -u2 -- 'with the bridge present, "more" must re-ask, not exit: '"$out"; rc=1; }
  assert_contains "$out" 'try 1 of 3' \
    'an answer whose row the menu does not print must re-ask' || rc=1
  assert_not_contains "$out" 'needs cliproxyapi' \
    'the unprinted More row must not send a bridged machine to an install step' || rc=1
  assert_contains "$out" 'Added bridged' \
    'the method menu must carry on after the unprinted answer' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_add_an_idle_terminal_keeps_waiting_issue_1042() {
  # keys.next must tell an idle raw terminal's zero-length read (io.EOF) from a
  # closed terminal: reading an idle tick as the input ending cancelled a
  # person who paused. A pause longer than several raw read windows must leave
  # the prompt waiting: a partly typed endpoint keeps its prefix, and an arrow
  # sequence typed after one still selects the row it points at.
  local test_home rc=0 out st
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  source "$CCMORPH_SOURCE"
  write_curl_mock 'print -- "{\"object\":\"list\",\"data\":[]}"; print -- "__CCMORPH_STATUS__200"'
  run_under_a_terminal "$HOME/idle-line.log" \
    --answer 'Sign-in method' '3\n' \
    --answer 'Provider —' 'custom\n' \
    --answer 'Endpoint (http://' 'https://api.example.invalid' \
    --pause 0.5 --write '\n' \
    --answer 'Paste the complete API key' 'sk-idle-not-real\n' \
    env TERM=dumb zsh -c 'source "$1"; ccmorph add "$2"' _ "$CCMORPH_SOURCE" idle
  st=$?
  (( st == 0 )) || { print -u2 -- "an idle pause must not end the add (status $st)"; rc=1; }
  out=$(<"$HOME/idle-line.log")
  assert_contains "$out" 'Added idle (API key → https://api.example.invalid)' \
    'the endpoint typed around a pause must keep its prefix and submit' || rc=1
  assert_not_contains "$out" 'Cancelled' 'an idle pause must not cancel the prompt' || rc=1
  assert_not_contains "$out" 'input ended' 'an idle pause must not claim the input ended' || rc=1
  # The provider search picker must not reach a host fzf here: the stub answers
  # its first offered row (Anthropic), leaving the native menu's arrow run as
  # what this leg measures.
  fake_fzf
  run_under_a_terminal "$HOME/idle-arrows.log" \
    --wait-for 'Sign-in method' --pause 0.5 --write '\x1b[B\x1b[B\r' \
    --answer 'Paste the complete API key' 'sk-idle2-not-real\n' \
    env TERM=xterm zsh -c 'source "$1"; ccmorph add "$2"' _ "$CCMORPH_SOURCE" idle2
  st=$?
  (( st == 0 )) || { print -u2 -- "arrow keys after an idle pause must still answer (status $st)"; rc=1; }
  out=$(<"$HOME/idle-arrows.log")
  # The ANSI reset sits between "Added" and the name on a colour terminal, so
  # the receipt is matched from the name on.
  assert_contains "$out" 'idle2 (API key → api.anthropic.com)' \
    'a Down-arrow sequence after an idle pause must select the row it points at' || rc=1
  assert_not_contains "$out" 'Cancelled' 'an arrow sequence after a pause must not cancel' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_add_names_eof_at_a_terminal_prompt_issue_1030() {
  # A terminal that closed while add waited must answer with config's sentence
  # beside the picker's own "Cancelled" line, so the person can tell input
  # ended and nothing was saved. A closed terminal answers with that sentence at
  # the menu, the name prompt and the endpoint/credential question; a
  # deliberate Esc and q still get only their own line, and the pipe-only
  # handling does not change.
  local test_home rc=0 out st
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  source "$CCMORPH_SOURCE"
  write_curl_mock 'print -- "{\"object\":\"list\",\"data\":[]}"; print -- "__CCMORPH_STATUS__200"'
  # A terminal on both streams, as a person has. The shared pty runner gives
  # stdin its own pty and stdout/stderr theirs, answers the menus and ends the
  # input where this test says, so the close is a real terminal close while the
  # output is still read. TERM=dumb keeps the numbered picker (keys, not
  # arrows) and keeps fzf out of it.
  local -a add_terminal=(env TERM=dumb zsh -c 'source "$1"; ccmorph add "$2"' _ "$CCMORPH_SOURCE")
  # The provider menu: closing the terminal's input is not Esc, and the cause
  # is named with the sentence add shares with config.
  run_under_a_terminal "$HOME/eof-menu.log" \
    --answer 'Sign-in method' '3\n' --end-input-at 'Provider —' \
    $add_terminal termm
  st=$?
  (( st == 1 )) || { print -u2 -- "a closed terminal at the provider menu must end the add (status $st)"; rc=1; }
  out=$(<"$HOME/eof-menu.log")
  assert_contains "$out" 'config needs a terminal, or one answer per prompt on stdin; input ended, nothing saved' \
    'a closed terminal at the provider menu must name the cause' || rc=1
  assert_contains "$out" 'Cancelled' \
    'the picker keeps its own line beside the named cause' || rc=1
  [[ ! -e "$HOME/.config/ccmorph/termm.conf" ]] \
    || { print -u2 -- 'a closed terminal must save nothing'; rc=1; }
  # The endpoint question: same cause, same sentence.
  run_under_a_terminal "$HOME/eof-endpoint.log" \
    --answer 'Sign-in method' '3\n' --answer 'Provider —' 'custom\n' \
    --end-input-at 'Endpoint (http://' \
    $add_terminal terme
  st=$?
  (( st == 1 )) || { print -u2 -- "a closed terminal at the endpoint question must end the add (status $st)"; rc=1; }
  out=$(<"$HOME/eof-endpoint.log")
  assert_contains "$out" 'input ended, nothing saved' \
    'a closed terminal at the endpoint question must name the cause' || rc=1
  [[ ! -e "$HOME/.config/ccmorph/terme.conf" ]] \
    || { print -u2 -- 'a closed terminal at the endpoint must save nothing'; rc=1; }
  # A deliberate Esc is not an ended input: its own line and nothing more.
  run_under_a_terminal "$HOME/esc.log" \
    --answer 'Sign-in method' '3\n' --answer 'Provider —' '\x1b' \
    $add_terminal termq
  st=$?
  (( st == 1 )) || { print -u2 -- "Esc at the provider menu must still leave (status $st)"; rc=1; }
  out=$(<"$HOME/esc.log")
  assert_contains "$out" 'Cancelled' 'a deliberate leave keeps its line' || rc=1
  assert_not_contains "$out" 'input ended' \
    'a deliberate Esc must not claim the input ended' || rc=1
  [[ ! -e "$HOME/.config/ccmorph/termq.conf" ]] \
    || { print -u2 -- 'a deliberate leave must save nothing'; rc=1; }
  # The optional name prompt, asked only when no name was given.
  run_under_a_terminal "$HOME/eof-name.log" \
    --end-input-at 'New profile name' \
    env TERM=dumb zsh -c 'source "$1"; ccmorph add' _ "$CCMORPH_SOURCE"
  st=$?
  (( st == 1 )) || { print -u2 -- "a closed terminal at the name prompt must end the add (status $st)"; rc=1; }
  out=$(<"$HOME/eof-name.log")
  assert_contains "$out" 'input ended, nothing saved' \
    'a closed terminal at the name prompt must name the cause' || rc=1
  # The native sign-in menu (a real arrow menu, not the numbered fallback): a
  # closed terminal inside it is the input ending, while a bare Esc in that
  # same menu stays the deliberate leave it was.
  run_under_a_terminal "$HOME/eof-native.log" \
    --end-input-at 'Sign-in method' \
    env TERM=xterm zsh -c 'source "$1"; ccmorph add "$2"' _ "$CCMORPH_SOURCE" termn
  st=$?
  (( st == 1 )) || { print -u2 -- "a closed terminal at the native menu must end the add (status $st)"; rc=1; }
  out=$(<"$HOME/eof-native.log")
  assert_contains "$out" 'input ended, nothing saved' \
    'a closed terminal at the native menu must name the cause' || rc=1
  run_under_a_terminal "$HOME/esc-native.log" \
    --answer 'Sign-in method' '\x1b' \
    env TERM=xterm zsh -c 'source "$1"; ccmorph add "$2"' _ "$CCMORPH_SOURCE" termne
  st=$?
  (( st == 1 )) || { print -u2 -- "Esc at the native menu must still leave (status $st)"; rc=1; }
  out=$(<"$HOME/esc-native.log")
  assert_contains "$out" 'Cancelled' 'a native-menu Esc keeps its own line' || rc=1
  assert_not_contains "$out" 'input ended' 'a native-menu Esc must not claim the input ended' || rc=1
  # A terminal closing inside an arrow sequence is the input ending, not the
  # bare Esc an unfinished sequence otherwise looks like.
  run_under_a_terminal "$HOME/eof-arrow.log" \
    --answer 'Sign-in method' '\x1b[' --end-input-at 'Sign-in method' \
    env TERM=xterm zsh -c 'source "$1"; ccmorph add "$2"' _ "$CCMORPH_SOURCE" termna
  st=$?
  (( st == 1 )) || { print -u2 -- "a terminal closing mid-arrow must end the add (status $st)"; rc=1; }
  out=$(<"$HOME/eof-arrow.log")
  assert_contains "$out" 'input ended, nothing saved' \
    'a terminal closing inside an arrow sequence must name the cause' || rc=1
  # Part of a hidden credential typed, then the terminal closes: those bytes
  # are never probed, printed or saved. The recording mock is what proves no
  # probe happened, so a real curl on PATH cannot stand in for one.
  write_curl_mock 'printf "called\n" >> "$HOME/curl.calls"
exit 1'
  run_under_a_terminal "$HOME/eof-partial.log" \
    --answer 'Sign-in method' '3\n' --answer 'Provider —' 'custom\n' \
    --answer 'Endpoint (http://' '\n' --answer 'Paste the complete API key' 'sk-partial-not-real' \
    --pause 0.3 --end-input-at 'Paste the complete API key' \
    env TERM=dumb zsh -c 'source "$1"; ccmorph add "$2"' _ "$CCMORPH_SOURCE" termp
  st=$?
  (( st == 1 )) || { print -u2 -- "a closed terminal at the hidden prompt must end the add (status $st)"; rc=1; }
  out=$(<"$HOME/eof-partial.log")
  assert_contains "$out" 'input ended, nothing saved' \
    'a closed terminal with a partial credential must name the cause' || rc=1
  assert_not_contains "$out" 'sk-partial-not-real' \
    'a partial credential must never be printed' || rc=1
  [[ ! -e "$HOME/curl.calls" ]] \
    || { print -u2 -- 'a partial credential must never be probed'; rc=1; }
  [[ ! -e "$HOME/.config/ccmorph/termp.conf" ]] \
    || { print -u2 -- 'a partial credential must save nothing'; rc=1; }
  # With fzf selected for the provider menu, a closed terminal under it names
  # the cause; fzf's own Esc is a cancellation only.
  printf '%s\n' '#!/bin/sh' 'printf "FAKE_FZF_READY" >&2' 'sleep 0.3' \
    '[ "$FAKE_FZF" = esc ] && exit 130' 'exit 0' > "$HOME/bin/fzf"
  chmod +x "$HOME/bin/fzf"
  run_under_a_terminal "$HOME/eof-fzf.log" \
    --answer 'Sign-in method' '\x1b[B\x1b[B\r' --end-input-at 'FAKE_FZF_READY' \
    env TERM=xterm FAKE_FZF=close zsh -c 'source "$1"; ccmorph add "$2"' _ "$CCMORPH_SOURCE" termf
  st=$?
  (( st == 1 )) || { print -u2 -- "a closed terminal under fzf must end the add (status $st)"; rc=1; }
  out=$(<"$HOME/eof-fzf.log")
  assert_contains "$out" 'Cancelled' 'the fzf path keeps its own line' || rc=1
  assert_contains "$out" 'input ended, nothing saved' \
    'a closed terminal under fzf must name the cause' || rc=1
  run_under_a_terminal "$HOME/esc-fzf.log" \
    --answer 'Sign-in method' '\x1b[B\x1b[B\r' \
    env TERM=xterm FAKE_FZF=esc zsh -c 'source "$1"; ccmorph add "$2"' _ "$CCMORPH_SOURCE" termfe
  st=$?
  (( st == 1 )) || { print -u2 -- "fzf's own Esc must still leave (status $st)"; rc=1; }
  out=$(<"$HOME/esc-fzf.log")
  assert_contains "$out" 'Cancelled' 'fzf Esc keeps its cancellation' || rc=1
  assert_not_contains "$out" 'input ended' 'fzf Esc must not claim the input ended' || rc=1
  rm -f "$HOME/bin/fzf"
  # A typed q at the numbered provider menu is still the deliberate leave.
  run_under_a_terminal "$HOME/q-numbered.log" \
    --answer 'Sign-in method' '3\n' --answer 'Provider —' 'q' \
    $add_terminal termqq
  st=$?
  (( st == 1 )) || { print -u2 -- "q at the numbered provider menu must still leave (status $st)"; rc=1; }
  out=$(<"$HOME/q-numbered.log")
  assert_contains "$out" 'Cancelled' 'a typed q keeps its cancellation' || rc=1
  assert_not_contains "$out" 'input ended' 'a typed q must not claim the input ended' || rc=1
  # A hangup carrying SIGHUP while the output is still readable names the cause
  # too. The core runs directly, so the signal reaches it alone. This runs at
  # the numbered provider menu and, as a separate control, at Endpoint.
  run_under_a_terminal "$HOME/hup-provider.log" \
    --answer 'Sign-in method' '3\n' --wait-for 'Provider —' --signal HUP \
    env TERM=dumb "$REPO_ROOT/libexec/ccmorph-core" cli main add termhp
  st=$?
  (( st == 1 )) || { print -u2 -- "a SIGHUP at the provider menu must end the add (status $st)"; rc=1; }
  out=$(<"$HOME/hup-provider.log")
  assert_contains "$out" 'input ended, nothing saved' \
    'a SIGHUP at the provider menu must name the cause while output is readable' || rc=1
  [[ ! -e "$HOME/.config/ccmorph/termhp.conf" ]] \
    || { print -u2 -- 'a provider-menu SIGHUP must save nothing'; rc=1; }
  run_under_a_terminal "$HOME/hup.log" \
    --answer 'Sign-in method' '3\n' --answer 'Provider —' 'custom\n' \
    --wait-for 'Endpoint (http://' --signal HUP \
    env TERM=dumb "$REPO_ROOT/libexec/ccmorph-core" cli main add termh
  st=$?
  (( st == 1 )) || { print -u2 -- "a SIGHUP hangup must end the add (status $st)"; rc=1; }
  out=$(<"$HOME/hup.log")
  assert_contains "$out" 'input ended, nothing saved' \
    'a SIGHUP hangup at Endpoint must name the cause while output is readable' || rc=1
  [[ ! -e "$HOME/.config/ccmorph/termh.conf" ]] \
    || { print -u2 -- 'a SIGHUP hangup must save nothing'; rc=1; }
  # config keeps its own answers: a deliberate terminal Esc cancels without the
  # shared sentence (its piped EOF sentence is pinned by cli_configure_test).
  write_apikey_conf cfg1030 'api_key=sk-config-not-real' 'base_url=https://gw.invalid'
  run_under_a_terminal "$HOME/config-esc.log" \
    --answer 'Settings —' '\x1b' \
    env TERM=dumb "$REPO_ROOT/libexec/ccmorph-core" cli main config cfg1030
  st=$?
  (( st == 1 )) || { print -u2 -- "Esc at config's menu must still leave (status $st)"; rc=1; }
  out=$(<"$HOME/config-esc.log")
  assert_contains "$out" 'Cancelled' 'config keeps its own cancellation line' || rc=1
  assert_not_contains "$out" 'input ended' 'config Esc must not gain the shared sentence' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_add_terminal_receipt_redacts_endpoint_issue_1612() {
  # GH-1612: addAsk keeps its shown callback, so an endpoint answered at a
  # terminal leaves a receipt naming the masked endpoint, never the login the
  # person typed (INTENT promise 5); the saved endpoint still keeps it.
  local test_home rc=0 out st clean
  test_home=$(mktemp -d)
  setup_home "$test_home"
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  source "$CCMORPH_SOURCE"
  write_curl_mock 'print -- "{\"object\":\"list\",\"data\":[]}"; print -- "__CCMORPH_STATUS__200"'
  # The provider menu is a search picker; fake fzf answers it so the receipt
  # assertion is about the endpoint question, whatever fzf the host carries.
  printf '%s\n' '#!/bin/sh' 'cat >/dev/null' \
    'printf "custom\tCustom endpoint\tAnthropic or any gateway URL\n"' > "$HOME/bin/fzf"
  chmod +x "$HOME/bin/fzf"
  run_under_a_terminal "$HOME/receipt.log" \
    --answer 'Sign-in method' '\x1b[B\x1b[B\r' \
    --answer 'Endpoint (http://' 'http://user:secret1612@gw.example.invalid\n' \
    --answer 'Paste the complete API key' 'sk-receipt-not-real\n' \
    env TERM=xterm zsh -c 'source "$1"; ccmorph add "$2"' _ "$CCMORPH_SOURCE" receipt
  st=$?
  (( st == 0 )) || { print -u2 -- "the terminal add must complete (status $st)"; rc=1; }
  out=$(<"$HOME/receipt.log")
  clean=$(python3 -c 'import re, sys; sys.stdout.write(re.sub(r"\x1b\[[0-9;?]*[A-Za-z]", "", sys.stdin.read()))' <<< "$out")
  assert_contains "$clean" '› http://gw.example.invalid' \
    'the answered endpoint receipt must name the masked endpoint' || rc=1
  assert_not_contains "$clean" '› http://user:' \
    'the answered endpoint receipt must never carry the login' || rc=1
  [[ "$(<"$HOME/.config/ccmorph/receipt.conf")" == *'base_url=http://user:secret1612@gw.example.invalid'* ]] \
    || { print -u2 -- 'the saved endpoint must keep the login it was given'; rc=1 }
  rm -rf "$test_home"
  return $rc
}

test_pickers_keep_ended_input_status_through_numbered_and_fzf_issue_1612() {
  # A picked answer whose input ended must come back with the ended-input
  # status, not ordinary cancellation, on the two paths that still lost it:
  # the numbered line fallback when stderr is not a terminal, and fzf while
  # the child is still waiting. The caller (add's menu) names the ended input
  # only when that status survives.
  local test_home rc=0 out st
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  # Terminal stdin, stderr piped through tee so it is not a terminal while the
  # prompt still reaches the pty the runner reads. The pipeline exits with
  # ccmorph's own status.
  run_under_a_terminal "$HOME/num-eof.log" \
    --end-input-at 'Select [' \
    env TERM=dumb zsh -c 'source "$1"; ccmorph _ui numbered Pick "$2" 2>&1 | tee "$3"; exit ${pipestatus[1]}' _ \
      "$CCMORPH_SOURCE" $'1\tone' "$HOME/num-eof.err"
  st=$?
  (( st == 3 )) || { print -u2 -- "a closed terminal at the numbered fallback must return uiInputEnded (status $st)"; rc=1; }
  out=$(<"$HOME/num-eof.log")
  assert_contains "$out" 'Cancelled' 'the numbered fallback keeps its own line' || rc=1
  # The same fallback with SIGHUP keeps the hangup status.
  run_under_a_terminal "$HOME/num-hup.log" \
    --pause 0.5 --signal HUP \
    sh -c 'exec "$1" cli main _ui numbered Pick "$2" 2>"$3"' _ \
      "$REPO_ROOT/libexec/ccmorph-core" $'1\tone' "$HOME/num-hup.err"
  st=$?
  (( st == 129 )) || { print -u2 -- "a SIGHUP at the numbered fallback must return the hangup status (status $st)"; rc=1; }
  assert_contains "$(<"$HOME/num-hup.err")" 'Cancelled' 'the numbered fallback keeps its own line on SIGHUP' || rc=1
  # With fzf selected and still waiting, a hangup ends add as an ended input.
  printf '%s\n' '#!/bin/sh' 'printf "FZF_WAITING" >&2' 'exec sleep 30' > "$HOME/bin/fzf"
  chmod +x "$HOME/bin/fzf"
  run_under_a_terminal "$HOME/fzf-hup.log" \
    --answer 'Sign-in method' '\x1b[B\x1b[B\r' --wait-for 'FZF_WAITING' --signal HUP \
    env TERM=xterm "$REPO_ROOT/libexec/ccmorph-core" cli main add fzfhup
  st=$?
  (( st == 1 )) || { print -u2 -- "a SIGHUP while fzf waits must end the add (status $st)"; rc=1; }
  out=$(<"$HOME/fzf-hup.log")
  assert_contains "$out" 'Cancelled' 'the fzf path keeps its own line on SIGHUP' || rc=1
  assert_contains "$out" 'input ended, nothing saved' \
    'a SIGHUP while fzf waits must name the ended input' || rc=1
  [[ ! -e "$HOME/.config/ccmorph/fzfhup.conf" ]] \
    || { print -u2 -- 'a fzf SIGHUP must save nothing'; rc=1; }
  # A closed terminal ends the same wait even when fzf is still running.
  run_under_a_terminal "$HOME/fzf-close.log" \
    --answer 'Sign-in method' '\x1b[B\x1b[B\r' --end-input-at 'FZF_WAITING' \
    env TERM=xterm "$REPO_ROOT/libexec/ccmorph-core" cli main add fzfclose
  st=$?
  (( st == 1 )) || { print -u2 -- "a closed terminal while fzf waits must end the add (status $st)"; rc=1; }
  out=$(<"$HOME/fzf-close.log")
  assert_contains "$out" 'Cancelled' 'the fzf path keeps its own line on a closed terminal' || rc=1
  assert_contains "$out" 'input ended, nothing saved' \
    'a closed terminal while fzf waits must name the ended input' || rc=1
  [[ ! -e "$HOME/.config/ccmorph/fzfclose.conf" ]] \
    || { print -u2 -- 'a closed terminal under fzf must save nothing'; rc=1; }
  rm -rf "$test_home"
  return $rc
}

test_launch_refuses_a_key_claude_code_was_told_to_refuse() {
  # A profile made before #236 (or one whose question was answered No) has its
  # key stored as refused; Claude Code would open its login menu and never use
  # the key. The launch records the answer when it can, and stops with the one
  # command that fixes it when it must not.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  install_model_window
  write_apikey_conf gw 'api_key=sk-issue-236-test-key' 'base_url=https://gateway.invalid' 'model=gpt-example'
  export _CCMORPH_PROFILE_DIRS="$HOME/.config/ccmorph/profiles"
  source "$CCMORPH_SOURCE"
  local _CCMORPH_LIBEXEC_DIR="$_CCMORPH_LIBEXEC_DIR"
  fake_context_refresh
  local tail='k-issue-236-test-key' rc=0
  local doc="$HOME/.config/ccmorph/profiles/gw/.claude.json" out st
  # The launch's own words are kept until the test's verdict is known: a red
  # under gate load must name the message the launch said, never an empty
  # record (#935, the #901 pattern). Each launch writes its own files, so the
  # later ones cannot bury the earlier cause.
  local first_out="$HOME/launch-first.out" first_err="$HOME/launch-first.err"
  local after_out="$HOME/launch-after.out" after_err="$HOME/launch-after.err"
  local run_rc=0 launch_out="" launch_err=""
  # First launch of a profile with no stored answer: the launch records it.
  _ccm_launch -a gw prompt >"$first_out" 2>"$first_err" || run_rc=$?
  if (( run_rc != 0 )); then
    launch_out=""; launch_err=""
    [[ -f "$first_out" ]] && launch_out="$(<"$first_out")"
    [[ -f "$first_err" ]] && launch_err="$(<"$first_err")"
    print -u2 -- "the first launch must succeed (exit $run_rc); its stderr was:"
    print -u2 -- "${launch_err:-<empty>}"
    print -u2 -- "its stdout was:"
    print -u2 -- "${launch_out:-<empty>}"
    rc=1
  fi
  python3 - "$doc" "$tail" <<'PYKEY' || rc=1
import json, sys
responses = json.load(open(sys.argv[1])).get("customApiKeyResponses") or {}
assert responses.get("approved") == [sys.argv[2]], responses
PYKEY
  # Claude Code was told No earlier: claude must not start through it.
  print -r -- '{"customApiKeyResponses":{"approved":[],"rejected":["'"$tail"'"]}}' > "$doc"
  : > "$CCMORPH_TEST_LOG"
  out=$(_ccm_launch -a gw prompt 2>&1)
  st=$?
  (( st != 0 )) || { print -u2 -- 'a refused key must stop the launch'; rc=1; }
  assert_contains "$out" 'ccmorph login gw' 'the refusal must name the command that fixes it' || rc=1
  [[ ! -s "$CCMORPH_TEST_LOG" ]] || { print -u2 -- 'claude started through a refused key'; rc=1; }
  # `ccmorph login` is that command, and it records a new answer.
  out=$(ccmorph login gw 2>&1)
  st=$?
  (( st == 0 )) || { print -u2 -- "ccmorph login gw failed: $out"; rc=1; }
  python3 - "$doc" "$tail" <<'PYKEY' || rc=1
import json, sys
responses = json.load(open(sys.argv[1])).get("customApiKeyResponses") or {}
assert responses.get("approved") == [sys.argv[2]], responses
assert sys.argv[2] not in (responses.get("rejected") or []), responses
PYKEY
  # And the next launch runs claude. Its words are kept the same way: a red
  # here must say which message the launch chose, not prove it by its silence.
  : > "$CCMORPH_TEST_LOG"
  run_rc=0
  _ccm_launch -a gw prompt >"$after_out" 2>"$after_err" || run_rc=$?
  if (( run_rc != 0 )); then
    launch_out=""; launch_err=""
    [[ -f "$after_out" ]] && launch_out="$(<"$after_out")"
    [[ -f "$after_err" ]] && launch_err="$(<"$after_err")"
    print -u2 -- "the launch after login must succeed (exit $run_rc); its stderr was:"
    print -u2 -- "${launch_err:-<empty>}"
    print -u2 -- "its stdout was:"
    print -u2 -- "${launch_out:-<empty>}"
    rc=1
  fi
  [[ -s "$CCMORPH_TEST_LOG" ]] || { print -u2 -- 'claude did not start after login'; rc=1; }
  # A file ccmorph cannot safely rewrite keeps the question; the launch must
  # name the answer rather than start claude into a highlighted No.
  print -r -- '{"customApiKeyResponses":"not-an-object"}' > "$doc"
  : > "$CCMORPH_TEST_LOG"
  out=$(_ccm_launch -a gw prompt 2>&1)
  st=$?
  (( st == 0 )) || { print -u2 -- "the launch must proceed when only the answer cannot be recorded: $out"; rc=1; }
  assert_contains "$out" 'choose Yes' 'the launch must name the answer when it cannot record it' || rc=1
  [[ -s "$CCMORPH_TEST_LOG" ]] || { print -u2 -- 'claude did not start after the unrecordable answer'; rc=1; }
  [[ "$(<"$doc")" == '{"customApiKeyResponses":"not-an-object"}' ]] \
    || { print -u2 -- 'the launch rewrote a file it could not safely change'; rc=1; }
  rm -rf "$test_home"
  return $rc
}

# Writes the answers a person gave Claude Code on one profile -- the onboarding
# acknowledgment, the theme, and the folder's trust -- into that profile's
# .claude.json, the way answering the questions once does.
write_person_answers() {
  local doc="$1" folder="$2"
  python3 - "$doc" "$folder" <<'PYANS'
import json, sys
doc = {"hasCompletedOnboarding": True, "theme": "dark",
       "projects": {sys.argv[2]: {"hasTrustDialogAccepted": True,
                                   "hasCompletedProjectOnboarding": True}}}
open(sys.argv[1], "w").write(json.dumps(doc))
PYANS
}

# Asserts doc holds the person's answers for folder: the acknowledgment, the
# theme, and the trust Claude Code records once they are given.
check_person_answers() {
  local doc="$1" folder="$2"
  python3 - "$doc" "$folder" <<'PYANS'
import json, sys
doc = json.load(open(sys.argv[1]))
assert doc.get("hasCompletedOnboarding") is True, doc
assert doc.get("theme") == "dark", doc
entry = doc.get("projects", {}).get(sys.argv[2])
assert isinstance(entry, dict), doc
assert entry.get("hasTrustDialogAccepted") is True, doc
assert entry.get("hasCompletedProjectOnboarding") is True, doc
PYANS
}

test_launch_carries_the_persons_answers_to_the_next_profile() {
  # Claude Code asks its theme, security and folder-trust questions once per
  # config dir, and every profile is its own config dir: the answers the person
  # gave on one profile were asked again on the next that opened in the folder
  # (#258). A launch now carries them over, filling gaps, so the next profile
  # opens straight to the prompt -- and the profile that holds the answers is
  # never rewritten to get there.
  local test_home rc=0
  test_home=$(mktemp -d)
  setup_home "$test_home"
  local profiles="$HOME/.config/ccmorph/profiles"
  printf '%s\n' 'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' 'model=alpha-chat' \
    > "$HOME/.config/ccmorph/gw.conf"
  printf '%s\n' 'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' 'model=alpha-chat' \
    > "$HOME/.config/ccmorph/anth.conf"
  mkdir -p "$profiles/gw" "$profiles/anth" "$HOME/work"
  # The person answered on gw, in this folder, and never anywhere else.
  local folder
  folder=$(python3 -c 'import os, sys; print(os.path.realpath(sys.argv[1]))' "$HOME/work")
  write_person_answers "$profiles/gw/.claude.json" "$folder"
  local before
  before="$(<"$profiles/gw/.claude.json")"
  print -r -- '{}' > "$profiles/anth/.claude.json"
  export _CCMORPH_PROFILE_DIRS="$profiles"
  source "$CCMORPH_SOURCE"
  local out
  out=$(cd "$HOME/work" && _ccm_launch -a anth prompt 2>&1)
  [[ -s "$CCMORPH_TEST_LOG" ]] || { print -u2 -- 'claude must start on the next profile'; rc=1 }
  check_person_answers "$profiles/anth/.claude.json" "$folder" \
    || { print -u2 -- 'the next profile must open with the answers already given'; rc=1; }
  assert_not_contains "$out" 'ask to trust this folder' \
    'a profile that received the answers must not warn about the trust question' || rc=1
  assert_not_contains "$out" 'first-run setup prompts' \
    'a profile that received the answers must not warn about the first-run screens' || rc=1
  [[ "$(<"$profiles/gw/.claude.json")" == "$before" ]] \
    || { print -u2 -- 'the profile holding the answers must stay untouched'; rc=1; }
  rm -rf "$test_home"
  return $rc
}

test_hop_lands_on_the_resumed_conversation_not_the_questions() {
  # The hop case of #258: /ccmorph:hop to a profile that never ran put the theme
  # list, the security notes and the folder-trust question between the person and
  # the resumed conversation. The relay pass now carries the person's answers to
  # the target before claude resumes, so the next thing on screen is the
  # conversation it resumed.
  local test_home out st rc=0
  test_home=$(mktemp -d)
  setup_home "$test_home"
  local profiles="$HOME/.config/ccmorph/profiles"
  printf '%s\n' 'type=proxy' 'base_url=http://target.invalid' 'api_key=target-key' 'model=target-model' \
    > "$HOME/.config/ccmorph/target.conf"
  mkdir -p "$profiles/proxy" "$HOME/work"
  # The hop resumes a conversation, so give the id a transcript Claude Code can
  # resume: without one the relay rightly starts a new conversation instead (#288).
  seed_session_transcript hop-session 'spoken before the hop'
  # The person answered the questions on the profile the session runs on.
  local folder
  folder=$(python3 -c 'import os, sys; print(os.path.realpath(sys.argv[1]))' "$HOME/work")
  write_person_answers "$profiles/proxy/.claude.json" "$folder"
  source "$CCMORPH_SOURCE"
  install_hopping_claude target

  out=$(cd "$HOME/work" && _ccm_launch -a proxy 2>&1); st=$?

  [[ "$st" == 0 ]] || { print -u2 -- "the launch must end on the target's own exit, got $st"; rc=1 }
  [[ "$out" == *'resuming as target'* ]] || {
    print -u2 -- "hop must resume the session on the target profile: ${(qqq)out}"
    rc=1
  }
  assert_not_contains "$out" 'ask to trust this folder' \
    'a hop whose answers carried over must not warn about the trust question' || rc=1
  assert_not_contains "$out" 'first-run setup prompts' \
    'a hop whose answers carried over must not warn about the first-run screens' || rc=1
  check_person_answers "$profiles/target/.claude.json" "$folder" \
    || { print -u2 -- 'the hopped-to profile must resume with the answers already given'; rc=1; }
  local log
  log="$(<"$CCMORPH_TEST_LOG")"
  [[ "$(print -r -- "$log" | grep -c '^CFG=target$')" == 1 ]] || {
    print -u2 -- "the resumed session must run on the target profile: ${(qqq)log}"
    rc=1
  }
  local -a lines=("${(@f)log}")
  local resumes=0 line
  for line in "${lines[@]}"; do
    [[ "$line" == $'ARG\t--resume\thop-session' ]] && (( resumes += 1 ))
  done
  (( resumes == 1 )) || {
    print -u2 -- "the session must resume once, by id: ${(qqq)log}"
    rc=1
  }
  unset CCMORPH_TEST_SOURCE CCMORPH_TEST_HOP_ARGS CCMORPH_TEST_TESTS_DIR
  rm -rf "$test_home"
  return $rc
}

test_launch_names_the_safe_answer_when_a_question_remains() {
  # The end of the #258 chain: a hop onto a profile nobody answered on, in a
  # folder nobody trusted, still meets the resumed session with the trust
  # question -- whose highlighted answer ends it. The relaunch says so first,
  # in one line naming the safe answer, so pressing Enter out of habit is an
  # informed choice. A file whose answers cannot be recorded keeps the warning,
  # the relaunch, and its shape.
  local test_home out st rc=0
  test_home=$(mktemp -d)
  setup_home "$test_home"
  local profiles="$HOME/.config/ccmorph/profiles"
  printf '%s\n' 'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' 'model=alpha-chat' \
    > "$HOME/.config/ccmorph/gw.conf"
  mkdir -p "$HOME/work"
  # The hop resumes a conversation, so give the id a transcript Claude Code can
  # resume: without one the relay rightly starts a new conversation instead (#288).
  seed_session_transcript relay-session 'spoken before the switch'
  # Claude Code relays once, onto a profile with no answers anywhere to draw
  # from, and records nothing a person would have.
  export CCMORPH_TEST_RELAY_TARGET=to
  printf '%s\n' 'type=proxy' 'base_url=http://to.invalid' 'api_key=to-key' 'model=alpha-chat' \
    > "$HOME/.config/ccmorph/to.conf"
  printf '%s\n' \
    '#!/bin/sh' \
    'printf "STARTED\n" >> "$CCMORPH_TEST_LOG"' \
    'printf "CFG=%s\n" "${CLAUDE_CONFIG_DIR##*/}" >> "$CCMORPH_TEST_LOG"' \
    'if [ ! -f "$HOME/relay-triggered" ]; then' \
    '  : > "$HOME/relay-triggered"' \
    '  printf "profile=%s\nsession=relay-session\n" "$CCMORPH_TEST_RELAY_TARGET" > "$HOME/.config/ccmorph/.reswitch.$CCMORPH_RELAY_ID"' \
    'fi' \
    > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  export _CCMORPH_PROFILE_DIRS="$profiles"
  source "$CCMORPH_SOURCE"
  out=$(cd "$HOME/work" && _ccm_launch -a gw prompt 2>&1); st=$?
  [[ "$st" == 0 ]] || { print -u2 -- "the launch must end on the target's own exit, got $st"; rc=1 }
  [[ "$out" == *'resuming as to'* ]] || { print -u2 -- "the hop must resume on the target: ${(qqq)out}"; rc=1 }
  assert_contains "$out" 'choose "Yes"' \
    'the relaunch must name the safe answer to the trust question' || rc=1
  assert_contains "$out" 'default "No" exits' \
    'the warning must say what the highlighted answer does' || rc=1
  local log
  log="$(<"$CCMORPH_TEST_LOG")"
  [[ "$(print -r -- "$log" | grep -c '^STARTED$')" == 2 ]] || {
    print -u2 -- "claude must run on both sides of the hop: ${(qqq)log}"
    rc=1
  }
  [[ "$(print -r -- "$log" | grep -c '^CFG=to$')" == 1 ]] || {
    print -u2 -- "the resumed session must run on the target profile: ${(qqq)log}"
    rc=1
  }
  # A file ccmorph cannot safely rewrite keeps the question and the warning;
  # claude still starts, and the person's file keeps its shape.
  rm -f "$HOME/relay-triggered"
  print -r -- '{"projects":"not-an-object"}' > "$profiles/to/.claude.json"
  : > "$CCMORPH_TEST_LOG"
  out=$(cd "$HOME/work" && _ccm_launch -a gw prompt 2>&1); st=$?
  [[ "$st" == 0 ]] || { print -u2 -- "the launch must proceed when only the answers cannot be recorded, got $st"; rc=1 }
  [[ "$(print -r -- "$(<"$CCMORPH_TEST_LOG")" | grep -c '^STARTED$')" == 2 ]] || {
    print -u2 -- 'claude must start when only the answers cannot be recorded'
    rc=1
  }
  assert_contains "$out" 'choose "Yes"' \
    'the relaunch must name the answer when it cannot record it' || rc=1
  [[ "$(<"$profiles/to/.claude.json")" == *'"projects":"not-an-object"'* ]] \
    || { print -u2 -- 'the relaunch rewrote the projects key it could not safely change'; rc=1 }
  unset CCMORPH_TEST_RELAY_TARGET
  rm -rf "$test_home"
  return $rc
}

test_an_unprobed_launch_is_not_given_a_siblings_ceiling() {
  # The route ceiling is the LARGEST probed window among the models a route serves, so
  # on a mixed route an unprobed model would inherit a sibling's number -- and the
  # branch that narrows it back via autoCompactWindow only runs for a PROBED model.
  # Probed 2026-09-08 on a real route: an unprobed model launched at
  # CLAUDE_CODE_MAX_CONTEXT_TOKENS=1048576 inherited from kimi-k3, a 5x over-promise,
  # with nothing to compact it before the endpoint refused. The advisory says the session
  # runs at Claude Code's default; this asserts it actually does.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    '#!/bin/sh' \
    'cat <<JSON' \
    '{"object":"list","data":[{"id":"unprobed-model"},{"id":"big-sibling"}]}' \
    'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  make_fake_curl_probe_aware
  # The clamp asks model-window for the unprobed default rather than hardcoding one,
  # so the resolver has to be present for it to fire at all.
  install_model_window
  # The sibling is probed far above the default; the launched model is not probed.
  printf '%s\n' \
    'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' \
    'model=unprobed-model' > "$HOME/.config/ccmorph/mix.conf"
  write_profile_context mix big-sibling=1048576
  mkdir -p "$HOME/.config/ccmorph/profiles/mix"
  print -r -- '{"availableModels":["unprobed-model","big-sibling"]}' \
    > "$HOME/.config/ccmorph/profiles/mix/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
  # The suite's own shell may export CLAUDE_CODE_MAX_CONTEXT_TOKENS, which is rung 1 of
  # model-window's precedence and would answer "probed" for every model. _ccm_launch
  # already keeps the ambient value out of the CHILD's env, but the clamp consults the
  # resolver in THIS shell, so it is unset here too.
    command env -u CLAUDE_CODE_MAX_CONTEXT_TOKENS zsh -c \
      "source '$CCMORPH_SOURCE' >/dev/null 2>&1; _ccm_launch -a mix prompt" \
      >/dev/null 2>&1 || rc=1
  # The fake claude records the env it was handed as MAX_CONTEXT=<value>.
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'MAX_CONTEXT=1048576' \
    'later model switches must retain the route-wide ceiling' || rc=1
  assert_contains "$actual" '"autoCompactWindow":128000' \
    'the unknown launch model must receive conservative compaction, not a process-wide clamp' || rc=1

  rm -rf "$test_home"
  return $rc
}

test_the_launch_window_reports_every_window_fact() {
  # One interpreter start answers every window question a launch asks: the
  # launched model's own record (the --fields contract: window, source, unprobed
  # fallback budget, send id), the route ceiling's sibling maximum, and the saved
  # auto-compact budget the engine's schema keeps. These were three interpreter
  # runs, each failing on its own; the one run keeps that -- a broken resolver
  # must not blank the saved budget the clamp still needs. The expected values
  # are the ones the three helpers this replaced produced in this same fixture.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' \
    'model=manual-model' > "$HOME/.config/ccmorph/mix.conf"
  write_profile_context mix manual-model=400000 big-sibling=1048576
  mkdir -p "$HOME/.config/ccmorph/profiles/mix" "$HOME/.claude"
  print -r -- '{"availableModels":["manual-model","big-sibling","unprobed-model"]}' \
    > "$HOME/.claude/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0 v want
  local -a f
  # A probed model: its own window and source, no fallback budget, the sibling
  # maximum as the ceiling, nothing saved.
  f=("${(@ps:\t:)$(_ccm_launch_window mix manual-model)}")
  [[ ${#f} == 6 && "${(j:|:)f}" == '400000|conf-manual||manual-model|1048576|' ]] ||
    { print -u2 "probed model: ${(j:|:)f}"; rc=1 }
  # The caller's own ceiling export must not come back as the model's window:
  # resolve() pins to CLAUDE_CODE_MAX_CONTEXT_TOKENS, so the run strips it.
  f=("${(@ps:\t:)$(CLAUDE_CODE_MAX_CONTEXT_TOKENS=999999 _ccm_launch_window mix manual-model)}")
  [[ ${#f} == 6 && "${(j:|:)f}" == '400000|conf-manual||manual-model|1048576|' ]] ||
    { print -u2 "env-pinned: ${(j:|:)f}"; rc=1 }
  # An unprobed model: no window of its own, the resolver's conservative budget.
  f=("${(@ps:\t:)$(_ccm_launch_window mix unprobed-model)}")
  [[ ${#f} == 6 && "${(j:|:)f}" == '|default|128000|unprobed-model|1048576|' ]] ||
    { print -u2 "unprobed model: ${(j:|:)f}"; rc=1 }
  # No model at all -- a routed launch still needs its ceiling, so the run
  # happens anyway and only the record is empty.
  f=("${(@ps:\t:)$(_ccm_launch_window mix "")}")
  [[ ${#f} == 6 && "${(j:|:)f}" == '||||1048576|' ]] ||
    { print -u2 "no model: ${(j:|:)f}"; rc=1 }
  # The profile layer narrows the route: its own availableModels is the last
  # writer (a single list element cannot be tombstoned), so the ceiling drops
  # from the removed sibling to the next model the route serves.
  print -r -- '{"availableModels":["manual-model","unprobed-model"]}' \
    > "$HOME/.config/ccmorph/profiles/mix/settings.json"
  f=("${(@ps:\t:)$(_ccm_launch_window mix manual-model)}")
  [[ ${#f} == 6 && "${(j:|:)f}" == '400000|conf-manual||manual-model|400000|' ]] ||
    { print -u2 "narrowed route: ${(j:|:)f}"; rc=1 }
  # The saved budget: only a value the engine's schema keeps counts -- an
  # integer-valued float is fine, out-of-range and wrong-typed are dropped.
  for v in 300000 300000.0 50000 true; do
    case $v in
      300000|300000.0) want=300000 ;;
      *) want='' ;;
    esac
    print -r -- "{\"autoCompactWindow\":$v}" \
      > "$HOME/.config/ccmorph/profiles/mix/settings.json"
    f=("${(@ps:\t:)$(_ccm_launch_window mix manual-model)}")
    [[ ${#f} == 6 && "${f[6]}" == "$want" ]] ||
      { print -u2 "saved $v: budget '${f[6]:-}', expected '${want:-}'"; rc=1 }
  done
  # Nothing saved: the sixth field is empty and every other fact survives.
  rm -f "$HOME/.config/ccmorph/profiles/mix/settings.json"
  f=("${(@ps:\t:)$(_ccm_launch_window mix manual-model)}")
  [[ ${#f} == 6 && "${(j:|:)f}" == '400000|conf-manual||manual-model|1048576|' ]] ||
    { print -u2 "no saved budget: ${(j:|:)f}"; rc=1 }

  rm -rf "$test_home"
  return $rc
}

test_a_broken_settings_compose_does_not_take_the_window_facts_with_it() {
  # The settings loader and the model-window resolver answer independent
  # questions, and on the separate interpreter runs this fold replaced they
  # failed independently: a settings-compose that could not be read cost only
  # the route ceiling and the saved budget, never the model's own record or
  # send id. The one run must keep that line -- the loader fails in its own
  # try, the diagnostics run's rule (#332).
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' \
    'model=manual-model' > "$HOME/.config/ccmorph/mix.conf"
  write_profile_context mix manual-model=400000 big-sibling=1048576
  mkdir -p "$HOME/.config/ccmorph/profiles/mix" "$HOME/.claude"
  print -r -- '{"availableModels":["manual-model","big-sibling","unprobed-model"]}' \
    > "$HOME/.claude/settings.json"
  # The settings layers cannot be read at all: the record keeps its own facts.
  print -r -- '{"availableModels"' > "$HOME/.claude/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
  local -a f
  # The resolver's record survives -- window, source, send id -- while the two
  # facts that read settings pay for the broken loader with empty strings.
  f=("${(@ps:\t:)$(_ccm_launch_window mix manual-model)}")
  [[ ${#f} == 6 && "${(j:|:)f}" == '400000|conf-manual||manual-model||' ]] ||
    { print -u2 "probed model: ${(j:|:)f}"; rc=1 }
  # The unprobed fallback budget rides the same resolver record and must
  # survive the same failure.
  f=("${(@ps:\t:)$(_ccm_launch_window mix unprobed-model)}")
  [[ ${#f} == 6 && "${(j:|:)f}" == '|default|128000|unprobed-model||' ]] ||
    { print -u2 "unprobed model: ${(j:|:)f}"; rc=1 }

  rm -rf "$test_home"
  return $rc
}

# The seed already carries the /model choice from the profile's settings.json
# into default_model, so the launch needs no second store read to size the
# budget from it (#333): a conf with no model= and a settings.json model must
# still derive the window from that model.
test_a_settings_model_still_sizes_the_budget() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway_with_windows
  printf '%s\n' \
    'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' \
    > "$HOME/.config/ccmorph/seeded.conf"
  write_profile_context seeded plain-model=131072
  mkdir -p "$HOME/.config/ccmorph/profiles/seeded"
  print -r -- '{"model":"plain-model"}' \
    > "$HOME/.config/ccmorph/profiles/seeded/settings.profile.json"
  source "$CCMORPH_SOURCE"

  local _CCMORPH_LOG="$HOME/ccmorph.log"
  local rc=0
  _ccm_launch -a seeded prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1 }
  assert_contains "$(<"$_CCMORPH_LOG")" 'window derived profile=seeded model=plain-model' \
    'the settings.json model must still size the budget' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_launch_hints_when_a_routed_window_is_unprobed() {
  # A routed model nothing could size launches silently on the safe fallback;
  # the person is never asked to probe, before or after it is sized.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # Endpoint lists the model but states no sizes (and none in any registry).
  printf '%s\n' \
    '#!/bin/sh' \
    'cat <<JSON' \
    '{"object":"list","data":[{"id":"opaque-model"},{"id":"other-model"}]}' \
    'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  make_fake_curl_probe_aware
  printf '%s\n' \
    'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' \
    'model=opaque-model' > "$HOME/.config/ccmorph/opq.conf"
  source "$CCMORPH_SOURCE"

  # The hint rides the launch overlay's SessionStart systemMessage, not stderr:
  # Claude Code paints its alternate screen over anything written before exec,
  # so a hint printed there is visible for a fraction of a second.
  local rc=0
  _ccm_launch -a opq prompt >/dev/null 2>&1 || rc=1
  [[ "$(<"$CCMORPH_TEST_LOG")" == *"ccmorph probe"* ]] \
    && { print -u2 -- 'an unsized routed launch must not hand the person a command'; rc=1 }

  # Probed: the light goes off.
  write_profile_context opq opaque-model=500000
  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a opq prompt >/dev/null 2>&1 || rc=1
  [[ "$(<"$CCMORPH_TEST_LOG")" == *"ccmorph probe"* ]] \
    && { print -u2 -- 'a probed launch must not nag'; rc=1 }
  rm -rf "$test_home"
  return $rc
}

test_an_unwritable_window_cache_is_silent_and_nonfatal() {
  # The per-model window cache is an optimisation. In a sandboxed shell its path
  # can be read-only while the registry and the launched Claude remain usable.
  # A trailing `|| :` kept the launch alive, but zsh reports a redirection failure
  # BEFORE the command's own `2>/dev/null` is installed, so every launch still
  # printed `_ccm_launch:… operation not permitted: …/cache/context-window`.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway_with_windows
  printf '%s\n' 'type=apikey' 'base_url=http://gw.invalid' 'api_key=test-key' \
    'model=opaque-model' > "$HOME/.config/ccmorph/readonly.conf"
  write_profile_context readonly opaque-model=500000
  mkdir -p "$HOME/.config/ccmorph/profiles/readonly/cache"
  : > "$HOME/.config/ccmorph/profiles/readonly/cache/context-window"
  chmod 400 "$HOME/.config/ccmorph/profiles/readonly/cache/context-window"
  source "$CCMORPH_SOURCE"

  local err rc=0
  err=$(    _ccm_launch -a readonly prompt 2>&1 >/dev/null) || rc=1
  assert_not_contains "$err" 'operation not permitted' \
    'a refused best-effort cache write must not leak a shell error into launch UX' || rc=1
  assert_not_contains "$err" 'permission denied' \
    'a refused best-effort cache write must stay silent' || rc=1
  chmod 600 "$HOME/.config/ccmorph/profiles/readonly/cache/context-window"
  rm -rf "$test_home"
  return $rc
}

test_flag_errors_name_the_spelling_the_user_typed() {
  # -a, --profile and --profile=<name> are one flag; the diagnostics used to
  # say "-a" whatever the user typed, sending them to look for an argument
  # they never wrote.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  local rc=0 err

  err=$(_ccm_launch --profile 2>&1); assert_contains "$err" '--profile requires' \
    'a bare --profile must name --profile' || rc=1
  err=$(_ccm_launch -a 2>&1); assert_contains "$err" '-a requires' \
    'a bare -a must name -a' || rc=1
  assert_not_contains "$err" '--profile requires' \
    '-a must not be reported as --profile' || rc=1
  err=$(_ccm_launch --profile= x 2>&1); assert_contains "$err" '--profile= requires' \
    'an empty --profile= must name that form' || rc=1
  err=$(_ccm_launch --profile a --profile b 2>&1)
  assert_contains "$err" '--profile may be specified only once' \
    'a repeated --profile must name --profile' || rc=1
  err=$(_ccm_launch -a a -a b 2>&1)
  assert_contains "$err" '-a may be specified only once' \
    'a repeated -a must name -a' || rc=1
  err=$(_ccm_launch -a a --profile=b 2>&1)
  assert_contains "$err" '--profile= may be specified only once' \
    'the duplicate report must name the second, offending form' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_source_names_no_machine_local_files() {
  # The author's machine keeps private files (RTK.md) beside the canonical
  # store; shipped code must never reach for them by name.
  local source_text="$(cat -- "${CCMORPH_LIBRARY[@]}")"
  assert_not_contains "$source_text" 'RTK' \
    'a machine-local file name must not appear in shipped source'
}

test_subscription_profile_settings_override_global_launch_settings() {
  local test_home
  test_home=$(mktemp -d)
  local -x TMPDIR="$test_home/tmp"
  mkdir -p "$TMPDIR"
  setup_home "$test_home"
  printf '%s\n' 'type=sub' 'email=test@example.invalid' \
    > "$HOME/.config/ccmorph/sub.conf"
  printf '%s\n' \
    '{"env":{"GLOBAL_SETTING":"kept"},"effortLevel":"high"}' \
    > "$HOME/.claude/settings.json"
  mkdir -p "$HOME/.config/ccmorph/profiles/sub"
  printf '%s\n' \
    '{"env":{"PROFILE_SETTING":"kept"},"effortLevel":"medium"}' \
    > "$HOME/.config/ccmorph/profiles/sub/settings.json"
  printf '%s\n' '{}' > "$HOME/.config/ccmorph/profiles/sub/config.json"
  printf '%s\n' '{}' > "$HOME/.config/ccmorph/profiles/sub/.claude.json"
  ln -s "$HOME/.claude/projects" "$HOME/.config/ccmorph/profiles/sub/projects"
  source "$CCMORPH_SOURCE"

  _ccm_launch -a sub prompt || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")"
  local rc=0
  assert_contains "$actual" '"effortLevel":"medium"' \
    'subscription profile effort must override global effort' || rc=1
  assert_not_contains "$actual" '"effortLevel":"high"' \
    'subscription launch must not pass the unmerged global settings' || rc=1
  assert_contains "$actual" '"GLOBAL_SETTING":"kept"' \
    'subscription profile must inherit absent global env values' || rc=1
  assert_contains "$actual" '"PROFILE_SETTING":"kept"' \
    'subscription profile must retain profile env values' || rc=1
  assert_not_contains "$actual" 'CLAUDE_CODE_OAUTH_TOKEN' \
    'subscription credentials must remain process-only' || rc=1

  rm -rf "$test_home"
  return $rc
}


test_profile_settings_override_global_launch_settings() {
  local test_home
  test_home=$(mktemp -d)
  local -x TMPDIR="$test_home/tmp"
  mkdir -p "$TMPDIR"
  setup_home "$test_home"
  printf '%s\n' \
    '{"env":{"GLOBAL_SETTING":"kept","SHARED_SETTING":"global"},"effortLevel":"high","permissions":{"defaultMode":"ask"}}' \
    > "$HOME/.claude/settings.json"
  mkdir -p "$HOME/.config/ccmorph/profiles/proxy"
  printf '%s\n' \
    '{"env":{"PROFILE_SETTING":"kept","SHARED_SETTING":"profile"},"effortLevel":"medium"}' \
    > "$HOME/.config/ccmorph/profiles/proxy/settings.json"
  source "$CCMORPH_SOURCE"

  _ccm_launch -a proxy prompt || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")"
  local rc=0
  assert_contains "$actual" '"effortLevel":"medium"' \
    'profile effort must override the global effort in launch settings' || rc=1
  assert_not_contains "$actual" '"effortLevel":"high"' \
    'global effort must not override profile effort' || rc=1
  assert_contains "$actual" '"GLOBAL_SETTING":"kept"' \
    'profile launch settings must inherit absent global env values' || rc=1
  assert_contains "$actual" '"PROFILE_SETTING":"kept"' \
    'profile launch settings must retain profile env values' || rc=1
  assert_contains "$actual" '"SHARED_SETTING":"profile"' \
    'profile env values must override matching global env values' || rc=1
  assert_contains "$actual" '"permissions":{"defaultMode":"ask"}' \
    'profile launch settings must inherit absent global objects' || rc=1

  rm -rf "$test_home"
  return $rc
}


test_proxy_gateway_credentials_reach_claude_only_through_the_environment() {
  local test_home
  test_home=$(mktemp -d)
  local -x TMPDIR="$test_home/tmp"
  mkdir -p "$TMPDIR"
  setup_home "$test_home"
  printf '%s\n' '{"env":{"CANONICAL_SETTING":"kept"},"permissions":{"allow":["Read"]}}' \
    > "$HOME/.claude/settings.json"
  source "$CCMORPH_SOURCE"

  _ccm_launch -a proxy prompt || {
    rm -rf "$test_home"
    return 1
  }

  local actual="$(<"$CCMORPH_TEST_LOG")"
  local rc=0
  assert_contains "$actual" '"CANONICAL_SETTING":"kept"' \
    'the generated settings must preserve canonical settings env' || rc=1
  assert_contains "$actual" 'BASE_URL=http://proxy.invalid' \
    'gateway base URL must reach Claude through the environment' || rc=1
  assert_contains "$actual" 'API_KEY=test-key' \
    'gateway key must reach Claude through the environment' || rc=1
  assert_not_contains "$(<"$HOME/.config/ccmorph/profiles/proxy/settings.json")" 'test-key' \
    'a credential must never be written into the generated settings' || rc=1
  assert_contains "$actual" '"permissions":{"allow":["Read"]}' \
    'the generated settings must preserve non-env canonical settings' || rc=1
  if [[ -n "$(print -r -- $HOME/.config/ccmorph/profiles/proxy/cache/launch-settings.*(N))" ]]; then
    print -u2 -- 'a launch must leave no temporary settings file'
    rc=1
  fi

  rm -rf "$test_home"
  return $rc
}




test_the_installer_wires_no_shell_and_installs_managed_commands() {
  # ccmorph installs only its own command. Anthropic's native `claude` command
  # remains entirely user-owned and is never copied, renamed, or shadowed.
  local installer="$(<"$REPO_ROOT/install.sh")"
  local rc=0

  assert_contains "$installer" '_link "$CONFIG_DIR/bin/ccmorph" "$BIN_DIR/ccmorph"' \
    'installer must place ccmorph on PATH' || rc=1
  assert_not_contains "$installer" 'cp "$SRC/claude" "$BIN_DIR/claude"' \
    'installer must not install a claude wrapper' || rc=1
  assert_not_contains "$installer" 'source \"$CONFIG_DIR/lib/ccmorph.sh\"' \
    'installer must not wire a shell startup file' || rc=1
  assert_not_contains "$installer" 'claude() { _ccm_launch' \
    'installer must not define a shell function for claude' || rc=1
  assert_not_contains "$installer" 'claudex' \
    'installer must not resurrect the retired per-operator launcher' || rc=1
  assert_not_contains "$installer" 'source "$RC"' \
    'installer must not source or edit startup files' || rc=1
  return $rc
}


test_the_command_resolves_its_library_and_forwards_every_argument() {
  # bin/ccmorph is the core under the name `ccmorph`: argv reaches the verb
  # untouched, and the library directory it resolved is exported so a child
  # session's `hop` reaches the same install.
  local test_home rc=0 out
  test_home=$(mktemp -d)
  out=$(HOME="$test_home" CCMORPH_STATE_DIR="$test_home/state" \
    CCMORPH_LIB_DIR="$REPO_ROOT/lib" "$REPO_ROOT/bin/ccmorph" --version 2>&1) || rc=1
  assert_contains "$out" "$(sed -n 's/^const Version = "\(.*\)"$/\1/p' "$REPO_ROOT/cli/version.go")" \
    'the command must run the core and answer --version' || rc=1
  out=$(HOME="$test_home" CCMORPH_STATE_DIR="$test_home/state" \
    CCMORPH_LIB_DIR="$REPO_ROOT/lib" "$REPO_ROOT/bin/ccmorph" help config 2>&1) || rc=1
  assert_contains "$out" "config" \
    'the command must hand the verb its argv untouched' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_the_command_reports_a_library_it_cannot_load() {
  # An explicit CCMORPH_LIB_DIR is AUTHORITATIVE: pointing it at a directory with
  # no library must fail loudly rather than quietly running a different install
  # than the caller named.
  local test_home rc=0 output
  test_home=$(mktemp -d)
  output=$(HOME="$test_home" CCMORPH_LIB_DIR="$test_home/nowhere" \
    "$REPO_ROOT/bin/ccmorph" list 2>&1) && {
    print -u2 -- 'an explicit but wrong CCMORPH_LIB_DIR must not fall back silently'
    rc=1
  }
  assert_contains "$output" "CCMORPH_LIB_DIR is set but is not an install's lib/" \
    'a wrong CCMORPH_LIB_DIR must say so by name' || rc=1
  rm -rf "$test_home"
  return $rc
}


# The launch is `exec ccmorph-core launch`: this core records each launch's
# profile, argv and subcommand mark in $HOME/launch.rec instead, and runs every
# other verb for real. run_rec runs ccmorph and appends the record to $calls/$flagged.
fake_launch_recorder() {
  mkdir -p "$HOME/core"
  printf '%s\n' '#!/bin/zsh' "real='$_CCMORPH_LIBEXEC_DIR/ccmorph-core'" \
    'if [[ "$1" == launch ]]; then shift' \
    '  print -rn -- "[${_CCMORPH_LAUNCH_PROFILE:-}:${(j: :)${(q)@}}]" >> "$HOME/launch.rec"' \
    '  print -rn -- "${CCMORPH_SUBCOMMAND_LAUNCH:-0}" >> "$HOME/launch.flag"; exit 0; fi' \
    'exec "$real" "$@"' > "$HOME/core/ccmorph-core"
  chmod +x "$HOME/core/ccmorph-core"
  _CCMORPH_LIBEXEC_DIR="$HOME/core"  # the caller's local
}
run_rec() {
  rm -f "$HOME/launch.rec" "$HOME/launch.flag"
  ccmorph "$@"
  [[ -f "$HOME/launch.rec" ]] && calls+="$(<"$HOME/launch.rec")"
  [[ -f "$HOME/launch.flag" ]] && flagged+="$(<"$HOME/launch.flag")"
  return 0
}

test_a_bare_invocation_prints_usage_and_launches_nothing() {
  # A tool with a verb vocabulary prints usage when invoked bare -- git, docker, npm,
  # gh, kubectl and brew all do, and only single-purpose tools (fzf, vim, top) act.
  # ccmorph has twelve verbs, so it belongs to the first group.
  #
  # v2.0.0 briefly made a bare invocation LAUNCH the default profile, which was wrong
  # in the worst available direction: bare `git` cannot cost anything, while a bare
  # launch starts a billable session against whichever profile happens to be default.
  # It also displaced the harmless thing (the listing) with the consequential one.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf gw 'api_key=k' 'base_url=https://gateway.invalid'
  source "$CCMORPH_SOURCE"
  ccmorph use gw >/dev/null || {
    print -u2 -- 'could not set a default profile'
    rm -rf "$test_home"; return 1
  }

  local calls="" rc=0
  local _CCMORPH_LIBEXEC_DIR="$_CCMORPH_LIBEXEC_DIR" flagged=""
  fake_launch_recorder

  # Bare, WITH a default profile configured: the dangerous case, because this is
  # exactly when a bare launch would have had something to launch.
  local bare_out
  bare_out=$(ccmorph 2>&1)
  assert_contains "$bare_out" 'Launch:' \
    'a bare ccmorph must print usage' || rc=1
  [[ -z "$calls" ]] || {
    print -u2 -- "FAIL: a bare ccmorph launched something: $calls"
    rc=1
  }

  # GH-1208: `run` resolves the saved default before exec and passes the
  # selected profile to the launch core instead of making it reread active.
  calls=""; run_rec run
  assert_contains "$calls" '[gw:]' \
    'ccmorph run must hand the resolved default to the launch core' || rc=1

  # Flags after `run` are Claude Code's.
  calls=""; run_rec run -p hello
  assert_contains "$calls" '[gw:-p hello]' \
    'arguments after run must pass through untouched' || rc=1

  # `--` is run's separator, consumed rather than forwarded: passed on, it made
  # Claude Code read `-p` and the prompt as prompt text.
  calls=""; run_rec run gw -- -p hello
  assert_contains "$calls" '[gw:-p hello]' \
    'run must consume its own -- separator after a profile' || rc=1
  calls=""; run_rec run -- -p hello
  assert_contains "$calls" '[gw:-p hello]' \
    'run must consume its own -- separator without a profile' || rc=1
  calls=""; run_rec run gw -- -- -p
  assert_contains "$calls" '[gw:-- -p]' \
    'only the first -- is run'"'"'s; a second one is Claude Code'"'"'s' || rc=1

  # A named profile belongs after `run`.
  calls=""; run_rec run gw --resume plain-prompt
  assert_contains "$calls" '[gw:--resume plain-prompt]' \
    'ccmorph run <profile> must select that profile and pass the rest through' || rc=1

  # Old top-level launch shortcuts are rejected with replacements.
  calls=""
  local old_account old_flag
  old_account=$(ccmorph gw --resume plain-prompt 2>&1)
  [[ -z "$calls" ]] || { print -u2 -- "FAIL: positional profile launched: $calls"; rc=1; }
  assert_contains "$old_account" 'ccmorph run gw' \
    'a positional profile must name the explicit replacement' || rc=1
  old_flag=$(ccmorph -p hello 2>&1)
  [[ -z "$calls" ]] || { print -u2 -- "FAIL: leading flag launched: $calls"; rc=1; }
  assert_contains "$old_flag" 'ccmorph run -p' \
    'a leading flag must name the explicit replacement' || rc=1

  local old_start
  old_start=$(ccmorph start gw 2>&1)
  assert_contains "$old_start" 'ccmorph run gw' \
    'the old start verb must name the run replacement' || rc=1

  # `run` with no default configured must say so rather than launching blind.
  rm -f "$HOME/.config/ccmorph/active"
  calls=""
  local no_default
  no_default=$(ccmorph run 2>&1)
  [[ -z "$calls" ]] || {
    print -u2 -- 'FAIL: run with no default must not launch'
    rc=1
  }
  assert_contains "$no_default" 'no default profile set' \
    'run with no default must name the fix' || rc=1

  rm -rf "$test_home"
  return $rc
}

test_the_launcher_adds_nothing_unrequested() {
  # A launch must pass argv through untouched. There is no silent permission
  # bypass: `--dangerously-skip-permissions` reaches the launcher only when the
  # caller types it themselves, never from an ambient env-var opt-in.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf gw 'api_key=k' 'base_url=https://gateway.invalid'
  source "$CCMORPH_SOURCE"

  local calls="" flagged=""
  local _CCMORPH_LIBEXEC_DIR="$_CCMORPH_LIBEXEC_DIR"
  fake_launch_recorder

  local rc=0
  calls=""; run_rec run gw plain-prompt
  assert_not_contains "$calls" 'skip-permissions' \
    'a vanilla install must not bypass permissions on the caller behalf' || rc=1

  calls=""; run_rec run gw --dangerously-skip-permissions explicit
  assert_contains "$calls" '[gw:--dangerously-skip-permissions explicit]' \
    'an explicit flag must always reach the launcher' || rc=1

  # Argument fidelity: an arg containing spaces, an empty arg, and a glob-looking
  # arg must each arrive as ONE argument, unsplit and unexpanded. Counted rather
  # than string-matched -- the count is what proves nothing was split or dropped.
  local seen=0
  # The recorder writes argv quoted: count it back by unquoting.
  calls=""; run_rec run gw -p 'two words' '' '*.md'
  calls="${${calls#\[gw:}%\]}"
  seen=${#${(z)calls}}
  (( seen == 4 )) || {
    print -u2 -- "FAIL: caller args must arrive as 4, got $seen"
    rc=1
  }

  rm -rf "$test_home"
  return $rc
}

test_run_keeps_native_command_delimiters() {
  # `--` is run's separator in the OUTER position only (usage: run [profile]
  # [-i] [-- <claude arguments>]). Removing the first exact `--`
  # anywhere in the array removed ones Claude Code owns as well: the MCP command
  # delimiter and a literal separator prompt, so `mcp add demo -- npx -y server`
  # reached Claude Code one argument short (#229). Claude Code's command grammar
  # is its own (docs/ARCHITECTURE.md, Scope and ownership), so the outer separator is
  # recognisable only as the first argument that follows nothing but ccmorph's
  # own leading options; the first native argument ends that prefix.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_claude_help
  source "$CCMORPH_SOURCE"

  local rc=0 actual tab=$'\t'

  # A native command's argument array must arrive whole and in order, its own
  # delimiter included.
  : > "$CCMORPH_TEST_LOG"
  ccmorph run proxy mcp add demo -- npx -y server || rc=1
  actual=$(<"$CCMORPH_TEST_LOG")
  assert_contains "$actual" "ARG${tab}mcp${tab}add${tab}demo${tab}--${tab}npx${tab}-y${tab}server" \
    'a native MCP command must keep its own -- delimiter' || rc=1

  # A `--` behind a native flag is that flag's VALUE, never run's separator.
  : > "$CCMORPH_TEST_LOG"
  ccmorph run proxy -p -- || rc=1
  actual=$(<"$CCMORPH_TEST_LOG")
  assert_contains "$actual" "ARG${tab}-p${tab}--" \
    'a literal separator prompt must survive as the flag value' || rc=1

  # And run's own separator is still consumed -- including after the leading
  # model/effort options the dispatcher recognises as its own prefix.
  : > "$CCMORPH_TEST_LOG"
  ccmorph run proxy --model mine -- -p 'reply ok' || rc=1
  actual=$(<"$CCMORPH_TEST_LOG")
  assert_contains "$actual" "ARG${tab}--model${tab}mine" \
    'an explicit model still reaches Claude Code untouched' || rc=1
  assert_contains "$actual" "${tab}-p${tab}reply ok" \
    'the prompt after the outer separator still arrives' || rc=1
  assert_not_contains "$actual" "${tab}--${tab}" \
    'the outer separator must not be forwarded' || rc=1

  rm -rf "$test_home"
  return $rc
}

test_source_names_no_operator_profile() {
  # Shipped source must not name any particular profile: `claudex` hardcoded
  # --profile codex, so a fresh install carried a launcher that referenced a
  # profile the installing machine did not have. Guard the class — a profile
  # name in shipped source is host contamination, the same as a host path.
  local source_text="$(cat -- "${CCMORPH_LIBRARY[@]}")"
  local rc=0
  assert_not_contains "$source_text" '--profile codex' \
    'a hardcoded profile name in a launcher is host contamination' || rc=1
  assert_not_contains "$source_text" 'claudex' \
    'a per-operator launcher must not ship' || rc=1
  return $rc
}

# The REAL shipped resolver, placed where the product looks for it
# ($_CCMORPH_DIR/libexec/model-window under the scratch $HOME) — these tests pin the
# true integration, not a stand-in's reading of the contract.
install_model_window() {
  # ccmorph-core is a dispatcher here: a stub placed beside it under the helper's
  # old name (libexec/model-window, libexec/ccmorph-adapter ...) overrides that
  # subcommand; anything unstubbed runs in the real compiled core.
  printf '%s\n' '#!/bin/sh' \
    'sub=$1; shift; here=$(dirname "$0"); stub=$sub' \
    '[ "$sub" = adapter ] && stub=ccmorph-adapter' \
    '[ -x "$here/$stub" ] && exec "$here/$stub" "$@"' \
    "exec '$REPO_ROOT/libexec/ccmorph-core' \"\$sub\" \"\$@\"" \
    > "$HOME/.config/ccmorph/libexec/ccmorph-core"
  # A test stub named libexec/model-window shadows the dispatch, so tests that stub it do so after.
  chmod +x "$HOME/.config/ccmorph/libexec/ccmorph-core"
}

test_picker_without_a_registry_offers_rows_and_spawns_nothing() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # A machine that has never run `ccmorph probe` has no registry at all. Two things
  # must hold together, and they used to be in tension:
  #   * every non-claude model is still OFFERED (the launcher's `[[ -f $registry ]] ||
  #     return 0` guard used to return before writing a single row, so such a machine
  #     got an empty picker on a working gateway);
  #   * and no `model-window` process is spawned for the claude- ids, because with no
  #     registry it can only answer `unprobed`, which derived_send_id discards --
  #     ~50ms of interpreter startup each, for nothing.
  # The resolver is replaced by a counting stub, so the spawn count is observable.
  printf '%s\n' \
    '#!/bin/sh' 'cat <<JSON' \
    '{"data":[{"id":"glm-5.3"},{"id":"claude-opus-5"},{"id":"claude-sonnet-5"}]}' \
    'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  install_model_window
  # Count every invocation, then behave as the real resolver would with no registry.
  printf '%s\n' '#!/bin/sh' 'echo x >> "$HOME/mw-calls"' \
    'echo "{\"window\":200000,\"send_id\":\"$2\",\"source\":\"default\",\"unprobed\":true}"' \
    > "$HOME/.config/ccmorph/libexec/model-window"
  chmod +x "$HOME/.config/ccmorph/libexec/model-window"
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/.claude.json"
  print -r -- '{"availableModels":[]}' > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  printf '%s\n' 'type=apikey' 'base_url=http://gw.invalid' 'api_key=sk_t' \
    > "$HOME/.config/ccmorph/gw.conf"
  source "$CCMORPH_SOURCE"

  local rc=0
  # No registry file exists under this isolated state root.
  _ccm_project_picker gw http://gw.invalid sk_t
  local state="$(<"$HOME/.config/ccmorph/profiles/gw/settings.json")"

  assert_contains "$state" '"model": "glm-5.3"' \
    'with no registry a served model must still be offered -- an absent registry costs
     the [1m] suffix on claude rows, never the rows themselves' || rc=1
  local calls=0
  [[ -f "$HOME/mw-calls" ]] && calls=$(command wc -l < "$HOME/mw-calls" | tr -d ' ')
  [[ "$calls" == 0 ]] || {
    print -u2 -- "no registry must mean no model-window spawns, got $calls"
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

test_picker_projects_a_derived_1m_row_for_a_probed_claude() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # Genuine claude ids served by the gateway. Claude Code's own row for a bare
  # claude- id budgets 200,000 behind a foreign base URL, so a probed 1M model
  # must be offered as its [1m] id -- the suffix is what lifts the window, and
  # only a projected row can carry it (discovery never produces one).
  printf '%s\n' \
    '#!/bin/sh' 'cat <<JSON' \
    '{"data":[{"id":"claude-opus-5"},{"id":"claude-haiku-4-5"},{"id":"claude-new-9"}]}' \
    'JSON' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  install_model_window
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/.claude.json"
  print -r -- '{"availableModels":[]}' > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  printf '%s\n' 'type=apikey' 'base_url=http://gw.invalid' 'api_key=sk_t' \
    > "$HOME/.config/ccmorph/gw.conf"
  write_profile_context gw claude-opus-5=1000000 claude-haiku-4-5=200000
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_project_picker gw http://gw.invalid sk_t
  local state="$(<"$HOME/.config/ccmorph/profiles/gw/settings.json")"

  assert_contains "$state" '"model": "claude-opus-5[1m]"' \
    'a claude model probed at 1M must be offered with its [1m] id' || rc=1
  assert_not_contains "$state" '"model": "claude-opus-5"' \
    'the bare id would budget 200k against a 1M route' || rc=1
  assert_not_contains "$state" 'claude-haiku-4-5[1m]' \
    'haiku-4-5 is probed at 200k: [1m] would report 1M against a 200k wall' || rc=1
  assert_contains "$state" 'claude-new-9' \
    'an unprobed Claude model stays visible under its exact ID' || rc=1

  # With no recorded window, catalogue rows retain their exact IDs; only the
  # derived context suffix is unavailable.
  print -r -- '{}' > "$HOME/.config/ccmorph/profiles/gw/.claude.json"
  printf '%s\n' 'type=apikey' 'base_url=http://gw.invalid' 'api_key=sk_t' > "$HOME/.config/ccmorph/gw.conf"
  _ccm_project_picker gw http://gw.invalid sk_t
  state="$(<"$HOME/.config/ccmorph/profiles/gw/settings.json")"
  assert_contains "$state" 'claude-opus-5' \
    'no recorded window must preserve catalogue visibility without adding a derived suffix' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_launch_substitutes_the_derived_send_id_for_a_claude_model() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_gateway_with_windows
  printf '%s\n' \
    'type=apikey' \
    'base_url=http://gw.invalid' \
    'api_key=test-key' \
    'model=claude-opus-5' \
    > "$HOME/.config/ccmorph/sendid.conf"
  write_profile_context sendid claude-opus-5=1000000
  install_model_window
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_launch -a sendid prompt || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'MODEL_ENV=claude-opus-5[1m]' \
    'a conf default probed at 1M must launch with the [1m] id' || rc=1
  rm -rf "$test_home"
  return $rc
}

test_inspect_uses_the_fleet_or_default_compaction_percent() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  print -r -- '{"schemaVersion":1,"autoCompactAtPercent":73}' \
    > "$HOME/.agents/runtime/policies/context.json"
  write_profile_context proxy bootstrap-model=200000
  install_model_window
  source "$CCMORPH_SOURCE"

  local actual rc=0
  actual=$(ccmorph inspect proxy) || { rm -rf "$test_home"; return 1; }
  assert_contains "$actual" 'compaction target 73%' \
    'show must describe the fleet percentage instead of a hardcoded 80 percent' || rc=1

  mkdir -p "$HOME/.config/ccmorph/profiles/proxy"
  print -r -- '{"env":{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":"90"}}' \
    > "$HOME/.config/ccmorph/profiles/proxy/settings.json"
  actual=$(ccmorph inspect proxy) || { rm -rf "$test_home"; return 1; }
  assert_contains "$actual" 'compaction target 90%' \
    'show must use the profile settings override instead of the fleet value' || rc=1

  print -r -- '{"schemaVersion":1,"autoCompactAtPercent":"broken"}' \
    > "$HOME/.agents/runtime/policies/context.json"
  actual=$(ccmorph inspect proxy) || { rm -rf "$test_home"; return 1; }
  assert_contains "$actual" 'compaction target 90%' \
    'a valid settings override must make a malformed unused fleet policy irrelevant' || rc=1

  print -r -- 'env.CLAUDE_AUTOCOMPACT_PCT_OVERRIDE=75' \
    >> "$HOME/.config/ccmorph/proxy.conf"
  actual=$(ccmorph inspect proxy) || { rm -rf "$test_home"; return 1; }
  assert_contains "$actual" 'compaction target 75%' \
    'show must use the conf override before settings and fleet' || rc=1

  command sed -i.bak '/^env.CLAUDE_AUTOCOMPACT_PCT_OVERRIDE=/d' \
    "$HOME/.config/ccmorph/proxy.conf"
  rm -f "$HOME/.config/ccmorph/proxy.conf.bak" \
    "$HOME/.config/ccmorph/profiles/proxy/settings.json" \
    "$HOME/.agents/runtime/policies/context.json"
  actual=$(ccmorph inspect proxy) || { rm -rf "$test_home"; return 1; }
  assert_contains "$actual" 'compaction target 75%' \
    'show must use the built-in 75 percent fallback when the policy is absent' || rc=1
  rm -rf "$test_home"
  return $rc
}

# GH-293: masking is a promise about what leaves the machine, yet no view said
# whether it held. inspect must name it for every profile -- on, off, or not
# available on the route -- and say plainly when the setting masks nothing.
test_inspect_names_masking_for_every_profile() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf gw 'base_url=http://gw.invalid' 'api_key=gw-key' 'env.CCMORPH_MASK=1'
  write_apikey_conf anth 'api_key=anth-key' 'env.CCMORPH_MASK=1'
  write_apikey_conf anthquiet 'api_key=anth-key'
  printf '%s\n' 'type=sub' 'email=a@b.c' > "$HOME/.config/ccmorph/subacct.conf"
  source "$CCMORPH_SOURCE"

  local rc=0 actual
  # setup_home's proxy is a gateway profile without the setting.
  actual=$(ccmorph inspect proxy) || { rm -rf "$test_home"; return 1; }
  assert_contains "$actual" 'masking    off' \
    'a gateway profile without the setting must say masking is off' || rc=1
  # GH-384: the off state carried no words, so the row could only be read
  # once the setting was already known. It must say what the state means and
  # name the switch that changes it.
  assert_contains "$actual" 'secrets reach the endpoint as they are' \
    'the off line must say what off means for secrets' || rc=1
  assert_contains "$actual" 'env.CCMORPH_MASK=1 sends them as placeholders' \
    'the off line must say what masking is and how to turn it on' || rc=1
  actual=$(ccmorph inspect gw) || { rm -rf "$test_home"; return 1; }
  assert_contains "$actual" 'masking    on' \
    'a gateway profile with env.CCMORPH_MASK=1 must say masking is on' || rc=1
  assert_contains "$actual" 'secrets reach the endpoint as placeholders' \
    'the on line must say what masking does' || rc=1
  actual=$(ccmorph inspect anth) || { rm -rf "$test_home"; return 1; }
  assert_contains "$actual" 'env.CCMORPH_MASK=1' \
    'a direct Anthropic profile with the setting on must show the setting' || rc=1
  assert_contains "$actual" 'not available on this route, nothing is masked' \
    'the setting on a route the shim does not front must say nothing is masked' || rc=1
  actual=$(ccmorph inspect anthquiet) || { rm -rf "$test_home"; return 1; }
  assert_contains "$actual" 'masking    not available on this route' \
    'a direct Anthropic profile without the setting must say masking is not available' || rc=1
  assert_not_contains "$actual" 'nothing is masked' \
    'without the setting the row must not claim a refused promise' || rc=1
  actual=$(ccmorph inspect subacct) || { rm -rf "$test_home"; return 1; }
  assert_contains "$actual" 'masking    not available on this route' \
    'a subscription profile must say masking is not available on its route' || rc=1
  rm -rf "$test_home"
  return $rc
}

# GH-360: a gateway profile with no saved model opens the model picker at every
# launch -- a plain run, not only -i -- so inspect must say ccmorph asks, not
# claim Claude Code chooses. Native profiles say Claude Code picks the model
# (#381): nothing asks there without -i, and a saved model answers the question
# before it is asked.
test_inspect_names_the_model_question_for_a_gateway() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf gw 'base_url=http://gw.invalid' 'api_key=gw-key'
  write_apikey_conf anth 'api_key=anth-key'
  source "$CCMORPH_SOURCE"

  local rc=0 actual
  actual=$(ccmorph inspect gw) || { rm -rf "$test_home"; return 1; }
  assert_contains "$actual" 'ccmorph asks which model at each launch' \
    'a gateway profile without a saved model must say ccmorph asks at each launch' || rc=1
  assert_contains "$actual" '(ccmorph asks which model at each launch)' \
    'the launches-as line must say ccmorph asks which model at each launch' || rc=1
  assert_not_contains "$actual" 'Claude Code chooses' \
    'a gateway launch does not leave the model to Claude Code' || rc=1
  assert_not_contains "$actual" 'Claude Code picks the model' \
    'the launches-as line must not claim Claude Code picks the model' || rc=1
  actual=$(ccmorph inspect anth) || { rm -rf "$test_home"; return 1; }
  assert_contains "$actual" '— Claude Code picks the model' \
    'a native profile without a saved model says Claude Code picks the model' || rc=1
  # setup_home's proxy is a gateway profile with model=bootstrap-model saved.
  actual=$(ccmorph inspect proxy) || { rm -rf "$test_home"; return 1; }
  assert_contains "$actual" 'bootstrap-model' \
    'a gateway profile with a saved model shows the model' || rc=1
  assert_not_contains "$actual" 'asks which model' \
    'a saved model means no question at launch' || rc=1
  rm -rf "$test_home"
  return $rc
}

# GH-293: a launch with masking on must say so in one line, and say plainly when
# the route cannot be masked -- the setting alone is not a promise, and the
# session is already running by the time its first secret leaves.
test_launch_says_whether_secrets_are_masked() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf gw 'base_url=http://gw.invalid' 'api_key=gw-key' 'env.CCMORPH_MASK=1'
  write_apikey_conf anth 'api_key=anth-key' 'env.CCMORPH_MASK=1'
  write_apikey_conf badmask 'base_url=http://gw.invalid' 'api_key=gw-key' 'env.CCMORPH_MASK=yes'
  write_apikey_conf anthbad 'api_key=anth-key' 'env.CCMORPH_MASK=yes'
  source "$CCMORPH_SOURCE"

  local rc=0 out st
  out=$(_ccm_launch -a gw 2>&1); st=$?
  [[ "$st" == 0 ]] || { print -u2 -- "the gateway launch must succeed, got $st: ${(qqq)out}"; rc=1 }
  [[ "$out" != *'masking'* && "$out" != *'CCMORPH_MASK'* ]] || {
    print -u2 -- "a healthy masked gateway launch must stay quiet on stderr: ${(qqq)out}"
    rc=1
  }
  out=$(_ccm_launch -a anth 2>&1); st=$?
  [[ "$st" == 0 ]] || { print -u2 -- "the native launch must succeed, got $st: ${(qqq)out}"; rc=1 }
  [[ "$out" == *'env.CCMORPH_MASK=1 is inactive on this route'* ]] || {
    print -u2 -- "the setting on a route the shim does not front must say nothing is masked: ${(qqq)out}"
    rc=1
  }
  # GH-411: a value the shim refuses is not masking off; the notice must name
  # it instead of staying silent until the shim stops the session.
  out=$(_ccm_launch -a badmask 2>&1); st=$?
  [[ "$st" == 0 ]] || { print -u2 -- "the refused-value launch must still start, got $st: ${(qqq)out}"; rc=1 }
  [[ "$out" == *'invalid env.CCMORPH_MASK=yes'*'shim will refuse'* ]] || {
    print -u2 -- "a mask value the shim refuses must be named in the launch notice: ${(qqq)out}"
    rc=1
  }
  # The same refused value where no shim starts still names it, and says why
  # nothing is masked.
  out=$(_ccm_launch -a anthbad 2>&1); st=$?
  [[ "$st" == 0 ]] || { print -u2 -- "the refused-value native launch must still start, got $st: ${(qqq)out}"; rc=1 }
  [[ "$out" == *'invalid env.CCMORPH_MASK=yes'*'masking inactive'* ]] || {
    print -u2 -- "a refused mask value on a route with no shim must still be named: ${(qqq)out}"
    rc=1
  }
  # Without the setting the launch says nothing about masking at all.
  out=$(_ccm_launch -a proxy 2>&1); st=$?
  [[ "$st" == 0 ]] || { print -u2 -- "the plain gateway launch must succeed, got $st: ${(qqq)out}"; rc=1 }
  [[ "$out" != *'masking'* ]] || {
    print -u2 -- "masking off must not print a line: ${(qqq)out}"
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}

test_launch_compacts_at_fleet_percent_unless_the_conf_overrules() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  print -r -- '{"schemaVersion":1,"autoCompactAtPercent":73}' \
    > "$HOME/.agents/runtime/policies/context.json"
  source "$CCMORPH_SOURCE"

  local rc=0
  _ccm_launch -a proxy prompt || { rm -rf "$test_home"; return 1; }
  assert_contains "$(<"$CCMORPH_TEST_LOG")" 'AUTOCOMPACT_PCT=73' \
    'every profile reads the fleet compaction policy instead of a local constant' || rc=1

  printf '%s\n' \
    'type=proxy' \
    'base_url=http://proxy.invalid' \
    'api_key=test-key' \
    'model=bootstrap-model' \
    'env.CLAUDE_AUTOCOMPACT_PCT_OVERRIDE=90' \
    > "$HOME/.config/ccmorph/pct90.conf"
  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a pct90 prompt || { rm -rf "$test_home"; return 1; }
  assert_contains "$(<"$CCMORPH_TEST_LOG")" 'AUTOCOMPACT_PCT=90' \
    'a conf declaring its own trigger must overrule the default' || rc=1

  rm -f "$HOME/.config/ccmorph/pct90.conf" "$HOME/.agents/runtime/policies/context.json"
  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a proxy prompt || { rm -rf "$test_home"; return 1; }
  assert_contains "$(<"$CCMORPH_TEST_LOG")" 'AUTOCOMPACT_PCT=75' \
    'an absent fleet policy must fall back to the built-in 75 percent default' || rc=1

  print -r -- '{"schemaVersion":1,"autoCompactAtPercent":"broken"}' \
    > "$HOME/.agents/runtime/policies/context.json"
  local err
  err=$(_ccm_launch -a proxy prompt 2>&1) && {
    print -u2 -- 'a present malformed fleet policy must stop the launch'
    rc=1
  }
  assert_contains "$err" 'invalid fleet context policy' \
    'a malformed present policy must fail instead of falling back' || rc=1
  rm -rf "$test_home"
  return $rc
}

# The 80% default was injected after checking only the CONF (`penv`), so a value the
# user had set in their own settings.json was silently replaced: the overlay merges
# canon+profile first, then writes every penv entry over the result unconditionally.
# settings.json is Claude Code's file and a value in it is the user's -- a ccmorph
# default may fill a gap, never overrule a choice.
#
# Both layers are checked, because both are the user's: canon
# (~/.claude/settings.json) and the profile's own.
test_a_settings_file_compaction_trigger_is_not_overruled() {
  local test_home
  test_home=$(mktemp -d)
  local -x TMPDIR="$test_home/tmp"
  mkdir -p "$TMPDIR"
  setup_home "$test_home"
  # The user's own trigger, set where /autocompact and a hand edit both land.
  mkdir -p "$HOME/.config/ccmorph/profiles/proxy"
  print -r -- '{"env":{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":"70"}}' \
    > "$HOME/.config/ccmorph/profiles/proxy/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
  _ccm_launch -a proxy prompt || { rm -rf "$test_home"; return 1; }
  # The launch overlay is what Claude Code actually reads for a settings-file value
  # (it reaches the process through --settings, not through the environment), so the
  # overlay's env block is the signal. The stub records it as SETTINGS=.
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" '"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":"70"' \
    "a trigger set in the profile's settings.json must survive the launch" || rc=1
  assert_not_contains "$actual" '"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":"80"' \
    'the ccmorph default must not overrule a value the user already set' || rc=1

  # Same rule for the canonical settings file.
  print -r -- '{"env":{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":"65"}}' \
    > "$HOME/.claude/settings.json"
  rm -f "$HOME/.config/ccmorph/profiles/proxy/settings.profile.json"
  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a proxy prompt || { rm -rf "$test_home"; return 1; }
  actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" '"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":"65"' \
    'a trigger set in canonical settings.json must survive the launch' || rc=1
  assert_not_contains "$actual" '"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":"80"' \
    'the ccmorph default must not overrule a canonical value either' || rc=1

  # Presence is not validity: Claude Code drops an engine-invalid value, so it must
  # not suppress the fleet/default injection. A parseFloat prefix remains valid.
  print -r -- '{"env":{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":"broken"}}' \
    > "$HOME/.claude/settings.json"
  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a proxy prompt || { rm -rf "$test_home"; return 1; }
  actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'AUTOCOMPACT_PCT=80' \
    'an engine-invalid saved trigger must leave a gap for fleet/default injection' || rc=1

  print -r -- '{"env":{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":"90junk"}}' \
    > "$HOME/.claude/settings.json"
  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a proxy prompt || { rm -rf "$test_home"; return 1; }
  actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" '"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":"90junk"' \
    'settings validation must use the engine parseFloat prefix semantics' || rc=1
  assert_not_contains "$actual" '"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":"80"' \
    'an engine-valid prefixed trigger must continue to suppress the default' || rc=1

  # Last writer wins even when the last value is invalid: the profile key replaces
  # canonical settings before schema validation, so the canonical 65 is no longer
  # effective and the fleet/default must fill the resulting gap.
  print -r -- '{"env":{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":"65"}}' \
    > "$HOME/.claude/settings.json"
  mkdir -p "$HOME/.config/ccmorph/profiles/proxy"
  print -r -- '{"env":{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":"broken"}}' \
    > "$HOME/.config/ccmorph/profiles/proxy/settings.json"
  : > "$CCMORPH_TEST_LOG"
  _ccm_launch -a proxy prompt || { rm -rf "$test_home"; return 1; }
  actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'AUTOCOMPACT_PCT=80' \
    'an invalid profile override must leave a gap for fleet/default injection' || rc=1
  assert_not_contains "$actual" '"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":"65"' \
    'an overridden canonical trigger must not reappear through validation order' || rc=1

  rm -rf "$test_home"
  return $rc
}

test_launch_skips_the_sizer_when_nothing_is_new() {
  # The sizer is an interpreter start (~2s under endpoint scanning); a launch
  # where every listed model is sized, excluded, disguised-but-known or non-chat
  # must not pay it. A genuinely new id must still reach it.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  write_apikey_conf gw 'api_key=test-key' 'base_url=https://gateway.invalid' \
    'excluded_models=hidden-model'
  write_profile_context gw known-model=300000 gpt-5.6-sol=372000
  source "$CCMORPH_SOURCE"

  local rc=0 listing
  listing='{"data":[{"id": "known-model"},{"id": "claude-fable-5-dd-los-6.5-tpg"},{"id": "hidden-model"},{"id": "bge-m3", "capabilities": {"chat_completion": false}}]}'
  _ccm_listing_has_unsized gw "$listing" &&
    { print -u2 -- 'an all-known listing must skip the sizer'; rc=1; }
  _ccm_listing_has_unsized gw '{"data":[{"id": "known-model"},{"id": "brand-new"}]}' ||
    { print -u2 -- 'a new model must reach the sizer'; rc=1; }
  rm -rf "$test_home"
  return $rc
}

test_add_sub_completes_the_browser_login() {
  # `add` wrote a placeholder `type=sub` conf and then re-read it through the
  # validator, which rejects a sub profile without an email -- so every sub add
  # died before the browser opened, telling the user to re-create the profile.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    '#!/bin/sh' \
    'case "$1 $2" in' \
    '  "auth login") : > "$HOME/login.ran"; exit 0 ;;' \
    '  "auth logout") exit 0 ;;' \
    '  "auth status") printf '"'"'{"loggedIn": true, "authMethod": "claude.ai", "email": "a@example.com"}\n'"'"'; exit 0 ;;' \
    'esac' \
    'exit 0' \
    > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  source "$CCMORPH_SOURCE"

  local rc=0 out
  out=$(print 1 | ccmorph add demo 2>&1) || { print -u2 -- "$out"; rc=1; }
  assert_not_contains "$out" 'has no email' \
    'the placeholder must not be validated as a finished profile' || rc=1
  [[ -f "$HOME/login.ran" ]] || { print -u2 -- 'the browser login never ran'; rc=1; }
  command grep -qx 'email=a@example.com' "$HOME/.config/ccmorph/demo.conf" ||
    { print -u2 -- 'the profile must be saved with the signed-in email'; rc=1; }
  rm -rf "$test_home"
  return $rc
}

# GH-256: `cred` on a signed-out account profile names `ccmorph login` as the
# way out, and login used to refuse the very profile it was pointed at — a
# circle with no working command. login must run the browser sign-in `add`
# runs, on the profile's existing home, and record the account it lands on.
test_login_signs_a_signed_out_account_profile_in_again() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # Status flips only once login ran, so the readback proves the fresh sign-in
  # was seen, not a stale one. Signed-out status is what real claude prints.
  printf '%s\n' \
    '#!/bin/sh' \
    'case "$1 $2" in' \
    '  "auth login") : > "$HOME/login.ran"; exit 0 ;;' \
    '  "auth status")' \
    '    if [ -f "$HOME/login.ran" ]; then' \
    '      printf '"'"'{"loggedIn": true, "authMethod": "claude.ai", "email": "new@example.com"}\n'"'"'' \
    '    else' \
    '      printf '"'"'{"loggedIn": false, "authMethod": "none"}\n'"'"'' \
    '      exit 1' \
    '    fi' \
    '    exit 0 ;;' \
    'esac' \
    'exit 0' \
    > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  printf '%s\n' 'type=sub' 'email=old@example.com' > "$HOME/.config/ccmorph/s.conf"
  mkdir -p "$HOME/.config/ccmorph/profiles/s"
  source "$CCMORPH_SOURCE"

  local rc=0 out
  # The circle's first half: get api_key refuses the profile but names the way out.
  out=$(ccmorph get s api_key 2>&1) && {
    print -u2 -- 'get api_key must refuse a profile that stores no credential'
    rc=1
  }
  assert_contains "$out" 'ccmorph login s' \
    'the refusal must name the command that signs the profile in again' || rc=1
  # The second half: that command must not refuse the profile it names.
  out=$(ccmorph login s 2>&1) || { print -u2 -- "$out"; rc=1; }
  assert_contains "$out" 'Signed in to Claude as new@example.com' \
    'login must complete the browser sign-in it was pointed at' || rc=1
  [[ -f "$HOME/login.ran" ]] || { print -u2 -- 'the browser login never ran'; rc=1; }
  command grep -qx 'email=new@example.com' "$HOME/.config/ccmorph/s.conf" ||
    { print -u2 -- 'the profile must record the account the sign-in landed on'; rc=1; }
  command grep -qx 'type=sub' "$HOME/.config/ccmorph/s.conf" ||
    { print -u2 -- 'the sign-in must not rewrite the profile type'; rc=1; }
  rm -rf "$test_home"
  return $rc
}

test_add_sub_auth_calls_scrub_securestorage_dir() {
  # A private session exports CLAUDE_SECURESTORAGE_CONFIG_DIR; status, logout and
  # login must not inherit it (they would read/write the wrong credential store).
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    '#!/bin/sh' \
    'echo "$1 $2 [${CLAUDE_SECURESTORAGE_CONFIG_DIR-unset}]" >> "$HOME/auth_calls"' \
    'case "$1 $2" in' \
    '  "auth status") printf '"'"'{"loggedIn": true, "authMethod": "claude.ai", "email": "a@example.com"}\n'"'"' ;;' \
    'esac' \
    'exit 0' \
    > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  source "$CCMORPH_SOURCE"

  local rc=0 out
  # The runner calls tests in-process: the export must not outlive the subshell.
  out=$( export CLAUDE_SECURESTORAGE_CONFIG_DIR=/leak
    print 1 | ccmorph add demo 2>&1 ) || { print -u2 -- "$out"; rc=1; }
  local n
  for n in status logout login; do
    command grep -qx "auth $n \[unset\]" "$HOME/auth_calls" ||
      { print -u2 -- "auth $n did not run scrubbed"; rc=1; }
  done
  # The runner calls tests in-process: the export must not outlive the test.
  [[ ${CLAUDE_SECURESTORAGE_CONFIG_DIR-unset} == unset ]] ||
    { print -u2 -- 'FAIL: CLAUDE_SECURESTORAGE_CONFIG_DIR leaked into the runner shell'; rc=1; }
  rm -rf "$test_home"
  return $rc
}

# GH-649: closing the terminal mid Claude-account sign-in left a `type=sub`
# stub behind -- the conf `add` wrote the moment the method was chosen, before
# the browser ever opened. A killed parent never reaches the rollback, so the
# next `list` answered with a wall of three contradictory lines and `add`
# refused the name with a different repair than `list` had given. The stub was
# never needed: add now saves the conf only once the sign-in has completed, so
# even a parent that gets no cleanup at all cannot leave a half-made profile.
test_add_sub_sigkilled_mid_login_leaves_no_profile() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # The fake signs in only once $HOME/go exists, so the test controls when the
  # wait ends; it records its own pid and the core's so both can be reaped.
  printf '%s\n' \
    '#!/bin/sh' \
    'case "$1 $2" in' \
    '  "auth logout") exit 0 ;;' \
    '  "auth login")' \
    '    echo $$ > "$HOME/claude.pid"; echo $PPID > "$HOME/core.pid"' \
    '    : > "$HOME/login.ran"' \
    '    i=0' \
    '    while [ ! -e "$HOME/go" ] && [ $i -lt 100 ]; do sleep 0.1; i=$((i+1)); done' \
    '    [ -e "$HOME/go" ] || exit 1' \
    '    exit 0 ;;' \
    '  "auth status") printf '"'"'{"loggedIn": true, "authMethod": "claude.ai", "email": "a@example.com"}\n'"'"' ;;' \
    'esac' \
    'exit 0' \
    > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  source "$CCMORPH_SOURCE"

  local rc=0 i=0 corepid claudpid out
  ( print 1 | ccmorph add demo >"$HOME/add.out" 2>&1 ) &
  local job=$!
  while (( ++i <= CCMORPH_TEST_HANG_TIMEOUT * 10 )); do [[ -s "$HOME/core.pid" ]] && break; command sleep 0.1; done
  if [[ ! -s "$HOME/core.pid" ]]; then
    kill -TERM $job 2>/dev/null; touch "$HOME/go"; wait $job 2>/dev/null
    print -u2 -- 'the browser sign-in never started'
    rm -rf "$test_home"
    return 1
  fi
  corepid=$(<"$HOME/core.pid")
  kill -9 "$corepid"
  touch "$HOME/go"
  wait $job 2>/dev/null
  claudpid=$(<"$HOME/claude.pid")
  i=0
  while (( ++i <= 30 )); do kill -0 $claudpid 2>/dev/null || break; command sleep 0.1; done

  [[ ! -e "$HOME/.config/ccmorph/demo.conf" ]] || {
    print -u2 -- 'a killed sign-in must not leave a profile conf'
    rc=1
  }
  out=$(ccmorph list 2>&1)
  assert_not_contains "$out" 'has no email' \
    'list must not mourn a profile that was never saved' || rc=1
  assert_not_contains "$out" 'demo' \
    'a killed sign-in leaves no profile for list to show' || rc=1
  # The one repair the messages name must close the loop: review the private
  # state away, and the same name adds cleanly.
  out=$(print y | ccmorph rm demo 2>&1) || { print -u2 -- "$out"; rc=1; }
  out=$(print 1 | ccmorph add demo 2>&1) || { print -u2 -- "$out"; rc=1; }
  assert_not_contains "$out" 'already exists' \
    'a killed sign-in must not hold the name' || rc=1
  command grep -qx 'email=a@example.com' "$HOME/.config/ccmorph/demo.conf" ||
    { print -u2 -- 'the retried add must save the signed-in account'; rc=1; }
  rm -rf "$test_home"
  return $rc
}

# GH-649, second half: even without a conf to strand, SIGHUP/SIGTERM used to
# kill `add` mid sign-in before its rollback — the failure path that Ctrl-C
# reaches only survives because a raw-mode terminal hands Ctrl-C to Claude
# Code, not to us. Closing a window sends real signals instead, so add hands
# HUP and TERM to the sign-in child and stays alive to clean up: the child
# dies, the failure path runs, and the outcome matches a cancelled login.
test_add_sub_terminal_signal_mid_login_cleans_up() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    '#!/bin/sh' \
    'case "$1 $2" in' \
    '  "auth logout") exit 0 ;;' \
    '  "auth login")' \
    '    echo $$ > "$HOME/claude.pid"; echo $PPID > "$HOME/core.pid"' \
    '    : > "$HOME/login.ran"' \
    '    i=0' \
    '    while [ ! -e "$HOME/go" ] && [ $i -lt 100 ]; do sleep 0.1; i=$((i+1)); done' \
    '    exit 0 ;;' \
    'esac' \
    'exit 0' \
    > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  source "$CCMORPH_SOURCE"

  local rc=0 i=0 corepid claudpid out
  ( print 1 | ccmorph add demo >"$HOME/add.out" 2>&1 ) &
  local job=$!
  while (( ++i <= CCMORPH_TEST_HANG_TIMEOUT * 10 )); do [[ -s "$HOME/core.pid" ]] && break; command sleep 0.1; done
  if [[ ! -s "$HOME/core.pid" ]]; then
    kill -TERM $job 2>/dev/null; touch "$HOME/go"; wait $job 2>/dev/null
    print -u2 -- 'the browser sign-in never started'
    rm -rf "$test_home"
    return 1
  fi
  corepid=$(<"$HOME/core.pid")
  kill -TERM "$corepid"
  i=0
  while (( ++i <= CCMORPH_TEST_HANG_TIMEOUT * 10 )); do kill -0 $job 2>/dev/null || break; command sleep 0.1; done
  wait $job 2>/dev/null
  touch "$HOME/go"
  claudpid=$(<"$HOME/claude.pid")
  i=0
  while (( ++i <= 30 )); do kill -0 $claudpid 2>/dev/null || break; command sleep 0.1; done
  kill -TERM $claudpid 2>/dev/null

  out=$(<"$HOME/add.out")
  assert_contains "$out" 'login failed' \
    'a SIGTERM mid sign-in must end as a failed login, not as a dead process' || rc=1
  [[ ! -e "$HOME/.config/ccmorph/demo.conf" ]] || {
    print -u2 -- 'the rollback must still run after SIGTERM'
    rc=1
  }
  [[ ! -e "$HOME/.config/ccmorph/profiles/demo" ]] || {
    print -u2 -- 'the profile home must not survive the rolled-back sign-in'
    rc=1
  }
  # The next command must be the healthy one, not the wall of contradictions
  # the stranded stub used to produce: list succeeds, shows the profile the
  # home already had, and never mourns a sign-in that was rolled back.
  out=$(ccmorph list 2>&1) || {
    print -u2 -- "list must succeed after the rollback: $out"
    rc=1
  }
  assert_not_contains "$out" 'has no email' \
    'list must not mourn a profile the SIGTERM rollback removed' || rc=1
  assert_not_contains "$out" 'skipping invalid profile' \
    'list must not skip a profile the SIGTERM rollback removed' || rc=1
  assert_not_contains "$out" 'demo' \
    'a rolled-back sign-in leaves no profile for list to show' || rc=1
  assert_contains "$out" 'proxy (API key: http://proxy.invalid' \
    'list must still show the profiles the home already had' || rc=1
  rm -rf "$test_home"
  return $rc
}

# GH-837: Ctrl-C is the cancel the sign-in prompt promises ("Ctrl-C to cancel"),
# but SIGINT's default disposition killed add before the rollback that frees the
# name. The profile home and its live lock stayed; the next add refused the name
# as leftover private state and rm did not take the lock. add now hands SIGINT
# to the sign-in child like HUP and TERM, so the wait ends as a failed login,
# the rollback takes back the home and the lock, and the name adds again with no
# rm between.
test_add_sub_interrupt_mid_login_frees_the_name() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    '#!/bin/sh' \
    'case "$1 $2" in' \
    '  "auth logout") exit 0 ;;' \
    '  "auth login")' \
    '    trap "exit 1" INT' \
    '    echo $$ > "$HOME/claude.pid"; echo $PPID > "$HOME/core.pid"' \
    '    : > "$HOME/login.ran"' \
    '    i=0' \
    '    while [ ! -e "$HOME/go" ] && [ $i -lt 100 ]; do sleep 0.1; i=$((i+1)); done' \
    '    exit 0 ;;' \
    '  "auth status") printf '"'"'{"loggedIn": true, "authMethod": "claude.ai", "email": "a@example.com"}\n'"'"' ;;' \
    'esac' \
    'exit 0' \
    > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  source "$CCMORPH_SOURCE"

  local rc=0 i=0 corepid claudpid out
  # A shell gives an asynchronous job SIGINT ignored, so a bare `kill -INT`
  # would be dropped and prove nothing; this launcher restores the default
  # disposition Ctrl-C arrives under at a terminal before the add starts.
  (
    python3 -c 'import os, signal, sys
signal.signal(signal.SIGINT, signal.SIG_DFL)
os.execv(sys.argv[1], [sys.argv[1], "-fc", "source \"$1\"; print 1 | ccmorph add demo", "_", sys.argv[2]])' "$(command -v zsh)" "$CCMORPH_SOURCE"
  ) >"$HOME/add.out" 2>&1 &
  local job=$!
  while (( ++i <= CCMORPH_TEST_HANG_TIMEOUT * 10 )); do [[ -s "$HOME/core.pid" ]] && break; command sleep 0.1; done
  if [[ ! -s "$HOME/core.pid" ]]; then
    kill -TERM $job 2>/dev/null; touch "$HOME/go"; wait $job 2>/dev/null
    print -u2 -- 'the browser sign-in never started'
    rm -rf "$test_home"
    return 1
  fi
  corepid=$(<"$HOME/core.pid")
  kill -INT "$corepid"
  i=0
  while (( ++i <= CCMORPH_TEST_HANG_TIMEOUT * 10 )); do kill -0 $job 2>/dev/null || break; command sleep 0.1; done
  wait $job 2>/dev/null
  touch "$HOME/go"
  claudpid=$(<"$HOME/claude.pid")
  i=0
  while (( ++i <= 30 )); do kill -0 $claudpid 2>/dev/null || break; command sleep 0.1; done
  kill -TERM $claudpid 2>/dev/null

  out=$(<"$HOME/add.out")
  assert_contains "$out" 'login failed' \
    'a SIGINT at the sign-in must end as a failed login, not as a dead process' || rc=1
  [[ ! -e "$HOME/.config/ccmorph/demo.conf" ]] || {
    print -u2 -- 'a cancelled sign-in must not save a profile'
    rc=1
  }
  [[ ! -e "$HOME/.config/ccmorph/profiles/demo" ]] || {
    print -u2 -- 'the cancelled sign-in must take back the profile home it made'
    rc=1
  }
  [[ ! -e "$HOME/.config/ccmorph/.locks/demo.live" ]] || {
    print -u2 -- 'the cancelled sign-in must take back the live lock it made'
    rc=1
  }
  # The cancel's promise: the same name is free, with no rm in between, and
  # list has no profile to show for it.
  out=$(ccmorph list 2>&1) || {
    print -u2 -- "list must succeed after the cancel: $out"
    rc=1
  }
  assert_not_contains "$out" 'demo' \
    'a cancelled sign-in leaves no profile for list to show' || rc=1
  out=$(print 1 | ccmorph add demo 2>&1) || { print -u2 -- "$out"; rc=1; }
  assert_not_contains "$out" 'leftover private state' \
    'a cancelled sign-in must not leave the name blocked' || rc=1
  command grep -qx 'email=a@example.com' "$HOME/.config/ccmorph/demo.conf" ||
    { print -u2 -- 'the retried add must save the signed-in account'; rc=1; }
  rm -rf "$test_home"
  return $rc
}

# GH-649's wall pointed at two repairs for one conf: list said "re-create it:
# ccmorph rm && ccmorph add", add said "sign in to it again: ccmorph login" —
# and login was the lie, because setEmail could only replace an email line the
# stub conf never had, so it rewrote nothing and still claimed success. The
# repair that keeps the profile must be both the only one named and a real
# one: login now appends the missing line, and the validator names login too
# (the same verdict `doctor` already gives a signed-out account profile).
test_login_repairs_a_sub_profile_that_never_got_an_email() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    '#!/bin/sh' \
    'case "$1 $2" in' \
    '  "auth login") : > "$HOME/login.ran"; exit 0 ;;' \
    '  "auth status") printf '"'"'{"loggedIn": true, "authMethod": "claude.ai", "email": "new@example.com"}\n'"'"'; exit 0 ;;' \
    'esac' \
    'exit 0' \
    > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  printf '%s\n' 'type=sub' > "$HOME/.config/ccmorph/s.conf"
  mkdir -p "$HOME/.config/ccmorph/profiles/s"
  source "$CCMORPH_SOURCE"

  local rc=0 out
  # One conf, one repair: the refusal names login, not a re-create.
  out=$(ccmorph run s 2>&1) && {
    print -u2 -- 'a sub profile with no email must not launch'
    rc=1
  }
  assert_contains "$out" 'has no email' 'the refusal must say what is missing' || rc=1
  assert_contains "$out" 'Claude account profile' \
    'the refusal must name what is half-made in plain words' || rc=1
  assert_not_contains "$out" 'sub profile' \
    'the refusal must not use internal jargon a first-timer cannot read' || rc=1
  assert_contains "$out" 'ccmorph login s' \
    'the refusal must name the same repair add names' || rc=1
  assert_not_contains "$out" 'ccmorph rm s' \
    'one conf must not be pointed at two different repairs' || rc=1
  # doctor is the third voice about this conf (#649): the invalid-schema row
  # it shares with broken confs must still name login, not a re-create.
  out=$(ccmorph doctor s 2>&1) && {
    print -u2 -- 'a sub profile with no email must not pass doctor'
    rc=1
  }
  assert_contains "$out" 'sign in again: ccmorph login s' \
    'doctor must name the repair every other verb names' || rc=1
  assert_not_contains "$out" 'ccmorph rm s' \
    'doctor must not point a half-made sign-in at a re-create' || rc=1
  # list and add are the two voices the issue caught disagreeing (#649): on
  # the same half-made conf both must name login, in plain words.
  out=$(ccmorph list 2>&1)
  assert_contains "$out" "Claude account profile 's' has no email" \
    'list must say what is half-made in plain words' || rc=1
  assert_contains "$out" 'ccmorph login s' \
    'list must name the one repair' || rc=1
  assert_not_contains "$out" 'sub profile' \
    'list must not use internal jargon' || rc=1
  assert_not_contains "$out" 'ccmorph rm s' \
    'list must not point a half-made sign-in at a re-create' || rc=1
  out=$(ccmorph add s </dev/null 2>&1) && {
    print -u2 -- 'add must refuse a name a half-made profile holds'
    rc=1
  }
  assert_contains "$out" 'Sign in to it again: ccmorph login s' \
    'add must name the same repair list names' || rc=1
  assert_not_contains "$out" 'ccmorph rm s' \
    'add must not point a half-made sign-in at a re-create' || rc=1
  # And that repair must close the loop on a conf that never had the line.
  out=$(ccmorph login s 2>&1) || { print -u2 -- "$out"; rc=1; }
  assert_contains "$out" 'Signed in to Claude as new@example.com' \
    'login must complete the sign-in it was pointed at' || rc=1
  [[ -e "$HOME/login.ran" ]] || { print -u2 -- 'the browser login never ran'; rc=1; }
  command grep -qx 'email=new@example.com' "$HOME/.config/ccmorph/s.conf" ||
    { print -u2 -- 'login must add the email line a stub profile never had'; rc=1; }
  command grep -qx 'type=sub' "$HOME/.config/ccmorph/s.conf" ||
    { print -u2 -- 'the repair must not rewrite the profile type'; rc=1; }
  rm -rf "$test_home"
  return $rc
}

# One spelling of "ask me", everywhere, with the retired ones deleted rather than
# left accepted-but-undocumented -- two vocabularies for one idea is how a user ends
# up guessing which one this version wants.
#
# `-i` / `--interactive` is a FLAG, so it appears once per line and position says what
# it applies to. Both predecessors failed on shape, not taste. `@menu` was a VALUE, so
# it had to be repeated per slot and the documented launch line read
# `ccmorph @menu --model @menu` -- one token twice for two different questions. `?`
# was an alias for it and is a zsh glob: the caller's shell expands it before ccmorph
# starts. Probed both failure modes -- in a clean directory zsh aborts with "no
# matches found: ?" and ccmorph never runs; with any one-character name in the cwd
# the glob MATCHES, so `ccmorph set <acct> model ?` silently recorded that FILENAME
# as the default and reported success. A `noglob` alias papered over that, and only
# ever worked in a shell that had sourced the library -- absent on exactly the fresh
# machines reading the docs that advertised it. As an executable, no alias is possible
# at all, so the sentinel had to go rather than be defended.
test_one_interactive_flag_is_the_only_way_to_ask() {
  local rc=0

  # The flag must be accepted at the launch parser.
  grep -q -- 'a == "-i" || a == "--interactive"' "$REPO_ROOT/cli/config.go" || {
    print -u2 -- 'FAIL: -i/--interactive is not accepted at launch'
    rc=1
  }

  # Neither retired sentinel may still be MATCHED anywhere: not as a launch value,
  # not in `set`. A leftover branch is a second vocabulary that outlives its docs.
  grep -qE '\(@menu\|\\\?\)|@menu\|\\\?' "${CCMORPH_LIBRARY[@]}" && {
    print -u2 -- 'FAIL: a retired @menu/? sentinel branch is still live in the source'
    rc=1
  }

  # No alias may come back: it cannot work for an executable, and its presence
  # would signal a protection that does not exist.
  grep -qE "^alias (claude|ccmorph)=" "${CCMORPH_LIBRARY[@]}" && {
    print -u2 -- 'FAIL: a noglob alias is back; it cannot protect an executable command'
    rc=1
  }

  # Help must teach the flag, at the launch line and at both `set` verbs, and must
  # never advertise a bare `?` as an argument.
  # Taught on the LAUNCH line, whatever that line's verb is: `-i` has to be
  # discoverable where a reader is looking for how to launch.
  local help_text
  help_text=$(command env -i HOME="$HOME" PATH="$PATH" NO_COLOR=1 "$REPO_ROOT/bin/ccmorph" help 2>&1)
  [[ "$help_text" == *'  ccmorph run -i '* ]] || {
    print -u2 -- 'FAIL: help must teach -i on the launch line'
    rc=1
  }
  [[ "$help_text" == *'  ccmorph config [profile] '* ]] || {
    print -u2 -- 'FAIL: help must teach configure for interactive editing'
    rc=1
  }
  grep -qE '\|\?\]' <<< "$help_text" && {
    print -u2 -- 'FAIL: help advertises a bare ? the caller shell would glob; teach -i'
    rc=1
  }

  return $rc
}

test_every_credential_type_states_how_it_authenticates() {
  # A sub profile deliberately injects no credential (it authenticates from its
  # own config dir). An unknown type must fail loudly rather than fall through
  # to a credential-less launch, which surfaces as Claude Code's login picker
  # with nothing explaining why.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"

  local rc=0

  printf '%s\n' 'type=sub' 'email=someone@example.com' \
    > "$HOME/.config/ccmorph/subacct.conf"
  local sub_env
  sub_env=$(ccmorph _env subacct 2>&1) || {
    print -u2 -- 'a sub profile must produce an environment'
    rm -rf "$test_home"; return 1
  }
  assert_contains "$sub_env" "CLAUDE_CONFIG_DIR=" \
    'a sub profile must still be pointed at its own config dir' || rc=1
  if grep -qE 'ANTHROPIC_API_KEY=|CLAUDE_CODE_OAUTH_TOKEN=' <<< "$sub_env"; then
    print -u2 -- 'a sub profile must inject no credential of its own'
    rc=1
  fi

  # An unsupported type is rejected. Written directly: the conf parser only
  # accepts known keys, but `type` itself is a free value.
  printf '%s\n' 'type=quantum' > "$HOME/.config/ccmorph/weird.conf"
  if ccmorph _env weird >/dev/null 2>&1; then
    print -u2 -- 'an unsupported credential type must not produce an environment'
    rc=1
  fi

  rm -rf "$test_home"
  return $rc
}

# Tests whose picker a person answers. Since GH-725 a picker is opened only
# where a terminal can carry it; without one the command refuses by name. This
# suite runs headless in CI, so each of these tests re-enters the suite in a
# pty child -- stdin a terminal, exactly the state they describe -- and the
# child's own assertions are the test, not a copy. A test that also passes
# headless stays in the list harmlessly: with a terminal on stdin it runs in
# place. The list is data, not a second copy of any test.
_ccm_terminal_tests=(
  test_cancelled_profile_picker_launches_nothing
  test_interactive_asks_no_model_where_ccmorph_owns_no_list
  test_launch_aborts_when_pick_is_cancelled
  test_launch_interactive_opens_on_the_saved_model_issue_377
  test_launch_interactive_resolves_a_real_model
  test_launch_interactive_resolves_the_account
  test_launch_interactive_with_an_account_asks_only_the_model
  test_menu_keeps_a_catalogue_value_spelled_at_keep
  test_menu_returns_a_bare_model_id
  test_menu_with_no_account_chains_from_the_account_chooser
  test_profile_pick_precedes_model_pick
  test_profile_picker_does_not_change_default
  test_public_model_picker_flag_asks_only_for_model
  test_search_picker_on_an_old_fzf_never_hides_rows_silently_issue_278
  test_set_model_interactively_saves_the_chosen_id
  test_the_former_pick_name_still_works
)

# _ccm_run_test_under_a_terminal NAME: run one test in its own suite process
# with a pty on stdin. The child is the same suite, filtered to the one name
# and pinned to one shard, so its PASS/FAIL is the test's own verdict; a child
# that dies, hangs (the pty helper's deadline) or passes zero tests fails here
# instead of passing on an empty run.
_ccm_run_test_under_a_terminal() {
  local name="$1" log rc=0
  log=$(mktemp)
  run_under_a_terminal "$log" env CCMORPH_TEST_FILTER="$name" \
    CCMORPH_TEST_SHARD=0/1 CCMORPH_TEST_JOBS=1 zsh "$SCRIPT_DIR/ccmorph_test.zsh" || rc=1
  grep -q "All 1 tests passed" "$log" || rc=1
  if (( rc != 0 )); then
    print -u2 -- "$name did not pass under a terminal; its output was:"
    print -u2 -- "$(<"$log")"
  fi
  rm -f "$log"
  return $rc
}

run_test() {
  local name="$1" rc=0
  [[ -z "${CCMORPH_TEST_FILTER:-}" || "$name" == *"$CCMORPH_TEST_FILTER"* ]] || return 0
  (( ++_ccm_test_filter_hits ))
  [[ -z "${CCMORPH_TEST_SHARD:-}" ]] ||
    (( tests_seen++ % ${CCMORPH_TEST_SHARD#*/} == ${CCMORPH_TEST_SHARD%/*} )) || return 0
  (( ++tests_run ))
  if (( ${_ccm_terminal_tests[(I)$name]} )) && [[ ! -t 0 ]]; then
    _ccm_run_test_under_a_terminal "$name" || rc=1
  else
    "$name" || rc=1
  fi
  # GH-434: fail a test whose child outlives it -- the leak that stranded the
  # landing batch -- and reap the child so nothing escapes the suite.
  _ccm_test_sweep_homes $(( _ccm_test_homes_mark + 1 )) || rc=1
  _ccm_test_homes_mark=$#_ccm_test_homes
  if (( rc == 0 )); then
    print -- "PASS: $name"
  else
    print -u2 -- "FAIL: $name"
    (( ++tests_failed ))
  fi
}

test_a_conf_env_budget_pin_reaches_the_launch() {
  # The engine arithmetic is unit-tested in Go; this pins the one hop it cannot see:
  # a conf env.CLAUDE_CODE_AUTO_COMPACT_WINDOW reaching the launched budget.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' \
    'type=proxy' \
    'base_url=http://gw.invalid' \
    'api_key=test-key' \
    'model=big' \
    'env.CLAUDE_CODE_AUTO_COMPACT_WINDOW=1e5' \
    > "$HOME/.config/ccmorph/gw.conf"
  use_native_endpoint gw
  write_profile_context gw big=400000 mid=300000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  printf '%s\n' '{"availableModels":["big","mid"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0
    _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  local actual="$(<"$CCMORPH_TEST_LOG")"

  assert_not_contains "$actual" 'mid limit' \
    'an engine-valid exponent pin must govern, leaving the sibling safe' || rc=1
  assert_contains "$actual" 'ADVISE=<unset>' \
    'a safe env-pinned route must not emit a warning' || rc=1
  rm -rf "$test_home"
  return $rc
}

run_test test_subscription_profile_settings_override_global_launch_settings
run_test test_profile_settings_override_global_launch_settings
run_test test_a_conf_env_budget_pin_reaches_the_launch
run_test test_proxy_gateway_credentials_reach_claude_only_through_the_environment

test_a_launch_survives_a_settings_projection_it_cannot_write() {
  # Some restricted process trees deny creating new files under the home tree.
  # Generating the profile's settings must then cost a warning, never the launch:
  # every per-launch value still reaches Claude Code through the environment.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  # A real write failure: the projection's lock directory is a plain file.
  mkdir -p "$HOME/.config/ccmorph/profiles/proxy"
  print -r -- x > "$HOME/.config/ccmorph/profiles/proxy/cache"
  source "$CCMORPH_SOURCE"

  local err rc=0
  err=$(_ccm_launch -a proxy prompt 2>&1 >/dev/null) || {
    print -u2 -- 'launch must succeed when the settings cannot be generated'
    rm -rf "$test_home"; return 1
  }
  local actual="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$actual" 'BASE_URL=http://proxy.invalid' \
    'gateway base URL must still reach Claude' || rc=1
  assert_contains "$actual" 'MODEL_ENV=bootstrap-model' \
    'the launch model must still reach Claude' || rc=1
  assert_contains "$err" 'previously generated settings' \
    'the degraded launch must say so' || rc=1

  rm -rf "$test_home"
  return $rc
}
run_test test_a_launch_survives_a_settings_projection_it_cannot_write

test_a_launch_refuses_when_its_settings_policy_cannot_be_read() {
  local kind="$1" test_home err rc=0
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  local dir="$_CCMORPH_PROFILE_DIRS/proxy"
  mkdir -p "$dir"
  ln -s "$HOME/policy.json" "$dir/settings.policy.json"
  [[ "$kind" == invalid ]] && print -r -- '{' > "$HOME/policy.json"

  err=$(_ccm_launch -a proxy -p verify 2>&1 >/dev/null) && {
    print -u2 -- "launch must refuse an unreadable settings policy ($kind, issue 308)"
    rc=1
  }
  assert_contains "$err" 'settings.policy.json' \
    'the refusal must name the policy file' || rc=1
  [[ ! -s "$CCMORPH_TEST_LOG" ]] || {
    print -u2 -- 'Claude must not start without its policy'
    rc=1
  }
  [[ ! -e "$dir/settings.json" ]] || {
    print -u2 -- 'a failed policy projection must not write settings'
    rc=1
  }

  rm -rf "$test_home"
  return $rc
}
test_a_launch_refuses_a_dangling_policy_issue_308() {
  test_a_launch_refuses_when_its_settings_policy_cannot_be_read dangling
}
test_a_launch_refuses_an_invalid_policy_issue_308() {
  test_a_launch_refuses_when_its_settings_policy_cannot_be_read invalid
}
run_test test_a_launch_refuses_a_dangling_policy_issue_308
run_test test_a_launch_refuses_an_invalid_policy_issue_308

test_a_launch_with_stale_settings_and_a_new_policy() {
  # A projection can fail for a reason that has nothing to do with the policy --
  # an unopenable lock, an invalid canonical file -- and the launch then falls back
  # to the settings generated last time. When a policy was linked since, those
  # settings predate it, so starting with them would run without its sandbox.
  local kind="$1" test_home err launch_rc=0 rc=0
  test_home=$(mktemp -d)
  setup_home "$test_home"
  use_native_endpoint proxy
  source "$CCMORPH_SOURCE"
  local dir="$_CCMORPH_PROFILE_DIRS/proxy"
  mkdir -p "$dir"
  # An invalid canonical stops a profile ccmorph has not configured even earlier,
  # in the config store that derives its defaults from it. Seeding them first is
  # the profile in daily use, and the one whose launch reaches the projection.
  [[ "$kind" == canonical ]] && _ccm_config_store seed-model-defaults proxy >/dev/null
  print -r -- '{}' > "$dir/settings.json"
  print -r -- '{"sandbox":{"enabled":true,"filesystem":{"denyRead":["~/Documents"]}}}' \
    > "$HOME/policy.json"
  ln -s "$HOME/policy.json" "$dir/settings.policy.json"
  if [[ "$kind" == canonical ]]; then
    print -r -- '{' > "$HOME/.claude/settings.json"
  else
    # `carried` generates its settings with the policy in place first: the one
    # fallback that is still safe.
    [[ "$kind" == carried ]] && ( _ccm_launch_core --project one proxy -- ) >/dev/null 2>&1
    rm -f "$dir/cache/.settings.lock"
    mkdir -p "$dir/cache/.settings.lock"
  fi

  err=$(_ccm_launch -a proxy -p verify 2>&1 >/dev/null) || launch_rc=$?
  if [[ "$kind" == carried ]]; then
    (( launch_rc == 0 )) || {
      print -u2 -- 'a launch may keep stale settings that carry the policy (issue 319)'
      rm -rf "$test_home"; return 1
    }
    assert_not_contains "$err" 'settings.policy.json' \
      'carried settings must not read as a refusal' || rc=1
    assert_contains "$err" 'previously generated settings' \
      'the degraded launch must say which settings it starts with' || rc=1
    [[ -s "$CCMORPH_TEST_LOG" ]] || {
      print -u2 -- 'Claude must start when the stale settings carry the policy'
      rc=1
    }
  else
    (( launch_rc != 0 )) || {
      print -u2 -- "launch must refuse stale settings without the policy ($kind, issue 319)"
      rc=1
    }
    assert_contains "$err" 'settings.policy.json' \
      'the refusal must name the policy file' || rc=1
    [[ ! -s "$CCMORPH_TEST_LOG" ]] || {
      print -u2 -- 'Claude must not start without its policy'
      rc=1
    }
    [[ "$(<"$dir/settings.json")" == '{}' ]] || {
      print -u2 -- 'a refused launch must leave the stale settings alone'
      rc=1
    }
  fi

  rm -rf "$test_home"
  return $rc
}
test_a_launch_refuses_stale_settings_when_the_lock_cannot_open_issue_319() {
  test_a_launch_with_stale_settings_and_a_new_policy lock
}
test_a_launch_refuses_stale_settings_when_canonical_is_invalid_issue_319() {
  test_a_launch_with_stale_settings_and_a_new_policy canonical
}
test_a_launch_keeps_stale_settings_that_carry_the_policy_issue_319() {
  test_a_launch_with_stale_settings_and_a_new_policy carried
}
run_test test_a_launch_refuses_stale_settings_when_the_lock_cannot_open_issue_319
run_test test_a_launch_refuses_stale_settings_when_canonical_is_invalid_issue_319
run_test test_a_launch_keeps_stale_settings_that_carry_the_policy_issue_319

test_the_fold_runs_exactly_when_settings_json_changed() {
  # The launch skips the fold by comparing settings.json with the bytes the last
  # projection saved. Content, not timestamps: a restored or copied file keeps an
  # old mtime and must still be folded, and a missing saved copy must fail open.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  local dir="$_CCMORPH_PROFILE_DIRS/gw" rc=0
  mkdir -p "$dir/cache"

  print -r -- '{"a": 1}' > "$dir/settings.json"
  cp "$dir/settings.json" "$dir/cache/settings.base.json"
  _ccm_fold_settings gw >> "$HOME/fold.log"
  [[ ! -s "$HOME/fold.log" ]] || { print -u2 -- 'FAIL: an unedited settings.json must not spawn a fold'; rc=1; }

  print -r -- '{"a": 2}' > "$dir/settings.json"
  touch -t 200001010000 "$dir/settings.json"
  _ccm_fold_settings gw >> "$HOME/fold.log"
  assert_contains "$(<"$HOME/fold.log" 2>/dev/null)" fold \
    'an edit with an old timestamp must still be folded' || rc=1

  : > "$HOME/fold.log"
  rm -f "$dir/cache/settings.base.json"
  _ccm_fold_settings gw >> "$HOME/fold.log"
  assert_contains "$(<"$HOME/fold.log")" fold \
    'a missing saved copy must run the fold, never skip it' || rc=1

  rm -rf "$test_home"
  return $rc
}
run_test test_the_fold_runs_exactly_when_settings_json_changed

test_a_nested_launch_never_inherits_an_outer_advisory() {
  # CCMORPH_ADVISE belongs to the session it was computed for. A launch started
  # from inside that session must show its own advisory or none.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  use_native_endpoint proxy
  source "$CCMORPH_SOURCE"
  local rc=0
  CCMORPH_ADVISE='{"systemMessage": "ccmorph: stale outer advisory"}' _ccm_launch -a proxy prompt ||
    { rm -rf "$test_home"; return 1; }
  assert_contains "$(<"$CCMORPH_TEST_LOG")" 'ADVISE=<unset>' \
    'an inherited advisory must not reach the nested session' || rc=1
  rm -rf "$test_home"
  return $rc
}
run_test test_a_nested_launch_never_inherits_an_outer_advisory

test_the_advisory_is_valid_json() {
  # The hook prints CCMORPH_ADVISE verbatim as a SessionStart systemMessage, so it
  # must be JSON a real encoder produced: a hand-escaped string broke on the first
  # quote or control character a gateway model id carried.
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  printf '%s\n' 'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' 'model=small' \
    'env.CLAUDE_CODE_MAX_OUTPUT_TOKENS=8192' \
    'env.CLAUDE_CODE_AUTO_COMPACT_WINDOW=200000' > "$HOME/.config/ccmorph/gw.conf"
  write_profile_context gw small=200000 'one"fifty'=150000
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  printf '%s\n' '{"availableModels":["small","one\"fifty"]}' \
    > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  source "$CCMORPH_SOURCE"

  local rc=0 advise
  CCMORPH_WITHHOLD_FATAL=1 _ccm_launch -a gw prompt >/dev/null 2>&1 || { rm -rf "$test_home"; return 1; }
  advise=$(grep '^ADVISE=' "$CCMORPH_TEST_LOG")
  advise=${advise#ADVISE=}
  [[ "$advise" != '<unset>' ]] || { print -u2 -- 'FAIL: the fixture must produce an advisory'; rc=1; }
  print -r -- "$advise" | python3 -c 'import json, sys; json.load(sys.stdin)' ||
    { print -u2 -- "FAIL: the advisory must be valid JSON: $advise"; rc=1; }
  rm -rf "$test_home"
  return $rc
}
run_test test_the_advisory_is_valid_json
run_test test_the_installer_wires_no_shell_and_installs_managed_commands
run_test test_the_command_resolves_its_library_and_forwards_every_argument
run_test test_the_command_reports_a_library_it_cannot_load
run_test test_a_bare_invocation_prints_usage_and_launches_nothing
run_test test_run_keeps_native_command_delimiters
run_test test_the_launcher_adds_nothing_unrequested
run_test test_source_names_no_operator_profile
run_test test_setup_dir_shares_output_styles_with_canonical
run_test test_setup_dir_removes_a_stale_ccmorph_statusline
run_test test_setup_dir_never_touches_a_users_own_statusline
run_test test_setup_dir_is_idempotent_on_settings
run_test test_no_statusline_machinery_ships
run_test test_setup_dir_links_the_harness_even_before_content_exists
run_test test_add_context_refresh_is_background_and_declared_only
run_test test_launch_resolves_scoped_registry_globs
run_test test_context_refresh_does_not_wait_for_metadata
run_test test_launch_context_lookup_is_local_before_background_refresh
run_test test_probe_dispatch_preserves_explicit_inference_arguments
run_test test_add_gateway_profile_offers_probe
run_test test_add_native_profile_stays_quiet_about_probe
run_test test_add_apikey_profile_approves_its_key
run_test test_add_cleans_a_pasted_credential_issue_254
run_test test_add_reports_a_rejected_key_in_the_same_step_issue_254
run_test test_add_flags_a_malformed_token_and_checks_a_shaped_one_issue_254
run_test test_add_wrong_menu_answer_reasks_instead_of_exiting_issue_727
run_test test_add_an_idle_terminal_keeps_waiting_issue_1042
run_test test_add_names_eof_at_a_terminal_prompt_issue_1030
run_test test_add_terminal_receipt_redacts_endpoint_issue_1612
run_test test_pickers_keep_ended_input_status_through_numbered_and_fzf_issue_1612
run_test test_launch_refuses_a_key_claude_code_was_told_to_refuse
run_test test_launch_carries_the_persons_answers_to_the_next_profile
run_test test_hop_lands_on_the_resumed_conversation_not_the_questions
run_test test_launch_names_the_safe_answer_when_a_question_remains
run_test test_an_unprobed_launch_is_not_given_a_siblings_ceiling
run_test test_the_launch_window_reports_every_window_fact
run_test test_a_broken_settings_compose_does_not_take_the_window_facts_with_it
run_test test_a_settings_model_still_sizes_the_budget
run_test test_launch_hints_when_a_routed_window_is_unprobed
run_test test_late_harness_files_heal_on_next_setup
run_test test_profile_local_harness_content_survives_an_upgrade

# GH-938: provisioning rewrites the profile's config.json and .claude.json
# whole-file, and a launch ran it even while a session of the profile was live,
# so a save the session made between provisioning's read and its rename could be
# dropped. A session holds the profile's live lock shared for its life; a launch
# that cannot take it exclusively must leave both files alone, say which file it
# skipped, and still start.
test_a_busy_launch_leaves_the_auth_files_alone_and_starts() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  local prof="$HOME/.config/ccmorph/profiles/proxy" rc=0
  local claude_auth='{"oauthAccount":{"emailAddress":"someone@example"}}'
  local config_auth='{"oauth:tokenCache":{"accessToken":"t"}}'
  mkdir -p "$prof"
  print -r -- "$claude_auth" > "$prof/.claude.json"
  print -r -- "$config_auth" > "$prof/config.json"
  source "$CCMORPH_SOURCE"
  local _CCMORPH_LIBEXEC_DIR="$_CCMORPH_LIBEXEC_DIR"
  # The launch's background context refresh runs `ccmorph _route_env`, which
  # provisions too. Left running it would outlive this launch and, once the
  # fake session ends, do the very write on test; the suite's shared seam
  # records and ends that probe instead (see fake_context_refresh).
  fake_context_refresh
  local _CCMORPH_LOG="$HOME/ccmorph.log"
  # A first, uncontended launch completes the profile's shared setup, so the
  # next launch's ProfileOK cannot answer "nothing to do" from a layer that
  # still needs repairing.
  _ccm_launch -a proxy prompt >/dev/null 2>&1 || {
    print -u2 -- 'the first launch must start'
    rc=1
  }
  # A session's own save (or a credential copied in) leaves the auth fields
  # behind: the files need provisioning again.
  print -r -- "$claude_auth" > "$prof/.claude.json"
  print -r -- "$config_auth" > "$prof/config.json"
  # One shared link is missing, so this launched setup runs (and repairs it)
  # rather than being skipped whole by ProfileOK.
  rm -f "$prof/skills"
  local before_claude="$(<"$prof/.claude.json")" before_config="$(<"$prof/config.json")"
  local live="$HOME/.config/ccmorph/.locks/proxy.live"
  mkdir -p "${live:h}"; : > "$live"
  # The lock as a live session holds it: shared, by a process that is no
  # ancestor of the launch, so the launch inherits no descriptor of it and
  # reads it as another holder — a second launch beside a running session.
  perl -e 'open(my $fh, ">>", $ARGV[0]) or die $!; flock($fh, 1) or die $!; $| = 1; print "HELD\n"; $SIG{TERM} = sub { exit 0 }; sleep 300' "$live" > "$test_home/held" 2>&1 &
  local holder=$!
  local -i i
  for (( i = 0; i < CCMORPH_TEST_HANG_TIMEOUT * 10; i++ )); do
    [[ -s "$test_home/held" ]] && break
    sleep 0.1
  done
  if [[ ! -s "$test_home/held" || "$(<"$test_home/held")" != 'HELD' ]]; then
    print -u2 -- "the fake session could not take the live lock: $(<"$test_home/held")"
    kill -KILL $holder 2>/dev/null; wait $holder 2>/dev/null
    rm -rf "$test_home"; return 1
  fi
  : > "$_CCMORPH_LOG"
  _ccm_launch -a proxy prompt >/dev/null 2>&1 || {
    print -u2 -- 'a launch whose profile is in use must still start'
    rc=1
  }
  [[ "$(<"$prof/.claude.json")" == "$before_claude" ]] || {
    print -u2 -- "provisioning rewrote .claude.json under the live session: $(<"$prof/.claude.json")"
    rc=1
  }
  [[ "$(<"$prof/config.json")" == "$before_config" ]] || {
    print -u2 -- "provisioning rewrote config.json under the live session: $(<"$prof/config.json")"
    rc=1
  }
  assert_contains "$(<"$CCMORPH_TEST_LOG")" 'ARG' \
    'the busy launch must start Claude Code' || rc=1
  assert_contains "$(<"$_CCMORPH_LOG")" "provisioning of 'proxy' skipped" \
    'the launch must log the provisioning it skipped' || rc=1
  assert_contains "$(<"$_CCMORPH_LOG")" 'config.json' \
    'the skip must name the file it left alone' || rc=1
  kill -TERM $holder 2>/dev/null
  wait $holder 2>/dev/null
  # Convergence is the next launch, not a marker: the shared layer is complete
  # now, so only the auth files' actual state can send it through setup again.
  _ccm_launch -a proxy prompt >/dev/null 2>&1 || {
    print -u2 -- 'the next uncontended launch must start'
    rc=1
  }
  assert_not_contains "$(<"$prof/.claude.json")" 'oauthAccount' \
    'the next uncontended launch must retry the provisioning the busy launch skipped' || rc=1
  assert_not_contains "$(<"$prof/config.json")" 'oauth:tokenCache' \
    'the next uncontended launch must retry the provisioning the busy launch skipped' || rc=1
  rm -rf "$test_home"
  return $rc
}
run_test test_a_busy_launch_leaves_the_auth_files_alone_and_starts
run_test test_an_unwritable_window_cache_is_silent_and_nonfatal
run_test test_flag_errors_name_the_spelling_the_user_typed
run_test test_source_names_no_machine_local_files
run_test test_provider_profile_accepts_picker_exclusions
run_test test_every_profile_keeps_its_own_secure_storage
run_test test_quota_hands_every_profile_to_the_core_with_no_key_in_argv
run_test test_native_effort_does_not_rewrite_explicit_model
run_test test_native_effort_validation_belongs_to_claude
run_test test_saved_effort_starts_new_sessions
run_test test_typed_effort_decides_over_the_saved_one
run_test test_saved_effort_honors_a_per_model_override
run_test test_resume_keeps_the_conversations_own_effort
run_test test_proxy_model_is_bootstrap_fallback
run_test test_proxy_context_limit_reaches_claude
# Adapter choice is automatic at launch; add only persists profile credentials.
run_test test_add_never_asks_how_to_reach_the_endpoint
run_test test_add_refusals_name_the_misused_word_gh_1082
run_test test_add_apikey_preset_fills_endpoint_and_tiers
run_test test_add_apikey_lists_anthropic_first
run_test test_add_apikey_native_endpoint_skips_adapter
run_test test_endpoint_password_never_printed_gh_1038
run_test test_add_apikey_model_level_404_is_native
# add does not persist adapter decisions; launch performs automatic compatibility handling.
run_test test_help_teaches_credential_type_not_gateway_shape
run_test test_apikey_profile_exports_gateway_base_url
run_test test_profile_advisor_disable_reaches_launch_without_leaking
run_test test_profile_simple_mode_reaches_launch_without_leaking
run_test test_apikey_profile_passes_unknown_model_window_flag
run_test test_apikey_profile_without_model_defers_to_claude_code
run_test test_launch_names_a_rejected_native_key_before_the_session_opens
run_test test_apikey_profile_with_model_injects_it
run_test test_shell_env_does_not_leak_into_a_profile
run_test test_adapter_redirects_claude_to_the_local_port
run_test test_adapter_redirect_under_a_terminal_never_reaches_the_operators_picker
run_test test_task_env_becomes_request_headers_on_an_adapter_launch
run_test test_task_tags_merge_with_the_users_own_custom_headers_issue_208
run_test test_a_nul_in_the_users_header_cannot_inject_a_record_issue_208
run_test test_no_task_means_no_headers_and_bad_shapes_are_dropped
run_test test_a_launch_without_the_adapter_never_carries_task_headers
run_test test_adapter_is_stopped_when_the_session_ends
run_test test_adapter_doubles_die_with_a_killed_launcher
run_test test_adapter_launch_survives_an_unwritable_optional_log


run_test test_adapter_launch_uses_current_process_tree
run_test test_no_ambient_proxy_means_the_adapter_gets_none
run_test test_an_ambient_proxy_reaches_the_child_and_the_adapter
# Custom endpoints use the automatic adapter path, even without a legacy adapter key.
run_test test_adapter_launch_withholds_mid_conversation_system_for_claude_models
run_test test_declared_model_capabilities_is_never_overruled
run_test test_native_endpoint_keeps_mid_conversation_system
run_test test_launch_aborts_when_the_adapter_cannot_serve
run_test test_a_legacy_transport_key_is_reported_and_ignored
run_test test_key_prints_the_api_key_for_an_apikey_account
run_test test_key_does_not_provision_claude_profile_state
run_test test_secret_prints_whichever_secret_the_account_holds
run_test test_secret_refuses_an_account_that_stores_no_secret
run_test test_env_reports_the_real_endpoint_not_the_adapter
run_test test_models_does_not_send_anthropic_version
run_test test_models_lists_only_chat_capable_from_the_gateway
run_test test_models_second_column_shows_display_name_or_owner
run_test test_models_discovery_uses_the_ambient_proxy
run_test test_models_keeps_entries_that_declare_no_capabilities
run_test test_models_defaults_to_anthropic_when_profile_has_no_base_url
run_test test_models_rejects_a_profile_with_no_key
run_test test_menu_returns_a_bare_model_id
run_test test_the_former_pick_name_still_works
run_test test_claude_subcommands_are_asked_for_never_hardcoded
run_test test_arguments_reach_claude_exactly_as_given
run_test test_a_word_behind_runs_own_separator_is_never_rewritten_issue_751
run_test test_run_with_a_profile_keeps_claudes_native_help
run_test test_a_launch_that_opens_no_session_answers_while_the_endpoint_is_down_issue_650
run_test test_a_missing_argument_prints_usage_under_nounset
run_test test_claude_subcommands_reach_claude_through_the_launch_pipeline
run_test test_a_retired_verb_is_rejected_not_merely_undocumented
run_test test_only_the_current_vocabulary_is_taught
run_test test_the_retired_window_verb_still_dispatches
run_test test_menu_with_no_account_chains_from_the_account_chooser
run_test test_menu_keeps_a_catalogue_value_spelled_at_keep
run_test test_version_accepts_the_conventional_flags
run_test test_help_names_an_account_argument_unambiguously
run_test test_the_listing_shows_the_model_that_will_actually_launch
run_test test_the_listing_names_an_account_with_no_default_model
run_test test_the_listing_refuses_words_after_the_verb
run_test test_model_command_sets_the_profiles_default_model
run_test test_set_model_interactively_saves_the_chosen_id
run_test test_set_effort_interactively_offers_the_engine_levels
run_test test_search_picker_on_an_old_fzf_never_hides_rows_silently_issue_278
run_test test_pickers_refuse_by_name_without_a_terminal_issue_725
run_test test_the_picker_without_fzf_names_the_direct_command_and_the_choices
run_test test_a_test_home_hides_the_machines_bridge_issue_414
run_test test_a_bridged_path_entry_keeps_its_coresident_tools_issue_476
run_test test_saved_default_model_beats_the_confs_bootstrap_model_at_launch
run_test test_explicit_model_flag_beats_the_saved_default
run_test test_effort_command_leaves_native_per_model_state_untouched
run_test test_effort_command_sets_the_profiles_default_effort
run_test test_effort_command_refuses_a_level_claude_code_would_drop
run_test test_one_invalid_conf_line_names_the_same_fault_to_every_reader
run_test test_the_list_hint_removes_the_conf_it_skipped_gh_915
run_test test_the_skipped_conf_stems_stay_safe_gh_915
run_test test_quota_task_spend
run_test test_quota_warns_about_a_conf_it_cannot_read_gh_915
run_test test_the_witnesses_never_reach_the_ambient_security
run_test test_set_model_refuses_a_flag_shaped_value
run_test test_set_model_refuses_an_unserved_id_and_saves_only_on_confirm_issue_267
run_test test_set_model_says_saved_unchecked_when_the_endpoint_cannot_answer_issue_728
run_test test_run_model_flag_refuses_an_unserved_id_before_claude_opens_issue_267
run_test test_set_adapter_is_rejected_as_automatic
run_test test_effort_interactive_still_requires_a_real_profile
run_test test_launch_sizes_without_waiting_on_the_network
run_test test_launch_interactive_resolves_the_account
run_test test_launch_interactive_with_an_account_asks_only_the_model
run_test test_launch_interactive_opens_on_the_saved_model_issue_377
run_test test_public_model_picker_flag_asks_only_for_model
run_test test_interactive_asks_no_model_where_ccmorph_owns_no_list
run_test test_cancelled_profile_picker_launches_nothing
run_test test_profile_picker_does_not_change_default
run_test test_profile_pick_precedes_model_pick
run_test test_launch_interactive_resolves_a_real_model
run_test test_launch_aborts_when_pick_is_cancelled
run_test test_apikey_explicit_model_overrides_profile_model
run_test test_apikey_without_model_passes_explicit_model_through
run_test test_subscription_profile_does_not_inject_model
run_test test_direct_resume_recovers_last_main_thread_model_command
run_test test_direct_resume_derives_the_carried_claude_send_id
run_test test_direct_resume_carries_a_model_without_a_profile_default
run_test test_direct_resume_recovers_the_last_assistant_model_without_a_model_command
run_test test_an_option_value_that_looks_like_a_flag_is_not_that_flag
run_test test_a_direct_launch_forwards_a_native_value_that_looks_like_a_launcher_flag
run_test test_direct_resume_reports_a_rejected_carried_model
run_test test_mapped_model_resume_and_hop_keep_servable_identity
run_test test_invalid_resume_model_falls_back_to_profile_model
run_test test_resume_rejects_flag_picker_and_multitoken_model_values
run_test test_hop_relays_model_and_effort
run_test test_hop_inside_a_core_launch_resumes_on_the_target
run_test test_hop_failure_names_the_way_back_to_the_source_profile
run_test test_an_ended_session_prints_the_command_that_resumes_it
run_test test_a_session_with_no_conversation_ends_without_a_resume_command_issue_359
run_test test_hop_before_the_first_message_starts_a_new_conversation_issue_288
run_test test_failed_switch_with_no_conversation_does_not_offer_a_resume_issue_288
run_test test_a_hop_reads_the_catalogue_afresh
run_test test_hop_refuses_to_end_the_session_when_the_target_cannot_start
run_test test_hop_gh1119_silent_gateway_keeps_source
run_test test_hop_refuses_a_key_claude_code_was_told_to_refuse
run_test test_hop_refuses_to_switch_away_from_a_private_profile
run_test test_launch_failure_names_the_cause_and_the_doctor_command
run_test test_hop_refuses_when_no_claude_process_runs_it
run_test test_hop_without_a_profile_names_the_choices_instead_of_restarting
run_test test_hop_to_the_running_profile_changes_nothing
run_test test_hop_to_a_wrong_name_inside_claude_answers_in_one_line
run_test test_hop_falls_back_when_the_target_cannot_serve_the_model
run_test test_hop_refuses_when_the_claude_account_is_signed_out
run_test test_hop_asks_the_gateway_which_models_it_serves
run_test test_relay_resume_preserves_dangerous_permission_mode
run_test test_the_readiness_filter_drops_only_the_reach_durations_the_probe_emits_issue_891
run_test test_relay_same_profile_omits_cache_notice_issue_226
run_test test_relay_same_file_profile_omits_cache_notice_issue_226
run_test test_relay_failed_switch_omits_cache_notice_issue_226
run_test test_relay_to_a_wrong_case_name_is_refused_gh_259
run_test test_relay_settings_preflight_omits_cache_notice_issue_226
run_test test_relay_provider_preflight_omits_cache_notice_issue_226
run_test test_prelaunch_runs_configured_step_silently
run_test test_local_sh_belongs_to_the_command_not_the_source
run_test test_absent_local_sh_is_a_clean_noop
run_test test_broken_local_sh_does_not_abort_the_source
run_test test_shipped_surface_never_names_the_transport_product
run_test test_no_context_window_is_written_into_the_source
run_test test_no_reader_instruction_carries_an_authors_placeholder
run_test test_onboarding_documents_no_wiring_step_at_all
run_test test_a_failed_migration_is_loud
run_test test_installers_are_portable_and_leak_nothing
run_test test_a_renamed_state_file_migrates_itself
run_test test_every_state_file_is_gitignored
run_test test_runtime_data_never_looks_like_a_profile
run_test test_one_models_listing_per_launch_is_shared
run_test test_code_and_state_are_separate_directories
run_test test_source_carries_no_host_specific_defaults
run_test test_an_unreachable_endpoint_names_the_network_not_an_exception
run_test test_models_names_each_cause_of_an_unreachable_gateway_issue_260
run_test test_profile_may_pin_one_model_picker_row
run_test test_a_route_scoped_probe_beats_the_endpoint_declaration
run_test test_conf_window_beats_the_published_one
run_test test_endpoint_publishing_no_window_changes_nothing
run_test test_registry_supplies_window_when_endpoint_probe_has_none
run_test test_launch_reads_its_arrays_under_a_callers_ksh_arrays
run_test test_the_window_env_is_the_launched_models_own_window
run_test test_the_launched_model_budgets_through_the_native_setting
run_test test_a_mapped_alias_budgets_against_its_target
run_test test_a_session_never_offers_a_model_it_cannot_compact
run_test test_a_small_launch_still_offers_the_whole_route
run_test test_withholding_never_edits_the_profile
run_test test_by_default_every_model_stays_selectable_and_is_named
run_test test_a_users_saved_autocompact_choice_survives_derivation
run_test test_a_policy_tombstone_does_not_hide_a_canonical_budget
run_test test_a_claude_default_still_sizes_the_route_for_switches
run_test test_a_tier_alias_budgets_from_the_model_behind_it
run_test test_the_budget_never_exceeds_the_launched_models_wall
run_test test_the_window_follows_the_saved_default_model
run_test test_launch_model_flag_drives_the_window_not_the_conf_default
run_test test_a_flat_endpoint_declaration_yields_to_probe_at_launch
run_test test_a_genuine_shared_window_is_not_mistaken_for_flat
run_test test_a_claude_id_keeps_claude_codes_own_window
run_test test_a_derived_window_survives_an_endpoint_blip
run_test test_launch_warns_when_a_model_refuses_before_compacting
run_test test_launch_names_switch_targets_the_trigger_would_overrun
run_test test_the_reported_trigger_is_the_engines_own_arithmetic
run_test test_the_advisory_and_the_withhold_share_one_budget
run_test test_a_layer_percentage_sizes_the_hazard_set
run_test test_the_output_reserve_override_reaches_the_hazard_path
run_test test_an_out_of_schema_saved_budget_does_not_block_derivation
run_test test_a_non_finite_saved_budget_does_not_abort_the_launch
run_test test_the_overlay_and_the_advisory_agree_on_the_schema
run_test test_a_valid_saved_budget_still_beats_the_derivation
run_test test_a_conf_pinned_ceiling_still_gets_hazard_analysis
run_test test_a_large_launch_warns_or_guards_an_unprotected_small_sibling
run_test test_a_pinned_ceiling_warns_without_coverage_and_honours_explicit_coverage
run_test test_unknown_per_model_coverage_never_protects_a_model
run_test test_the_trigger_follows_a_non_default_percentage
run_test test_no_launch_advisory_relies_on_pre_exec_stderr
run_test test_the_window_probe_cuts_the_marker_where_the_engine_does
run_test test_the_unprobed_model_advisory_persists_in_the_tui
run_test test_the_switch_warning_caps_the_names_it_lists
run_test test_the_launch_hazard_advisory_matches_switch_hazard_warn
run_test test_the_hazard_record_sizes_from_the_percentage_the_launch_injects
run_test test_a_malformed_layer_percentage_leaves_the_injected_one_in_charge
run_test test_no_switch_warning_when_the_whole_route_clears_the_trigger
run_test test_launch_is_silent_when_every_model_has_headroom
run_test test_launch_projects_picker_rows_with_our_own_tag
run_test test_projected_row_carries_the_profiles_own_tag
run_test test_projection_leaves_everything_alone_when_the_endpoint_is_down
run_test test_projection_undisguises_ids_and_labels_every_row_with_the_id
run_test test_projection_never_drops_the_profiles_own_model
run_test test_relay_relaunch_keeps_a_mapped_alias_allowed
run_test test_projected_rows_use_the_real_model_id
run_test test_projection_undisguises_a_stored_model
run_test test_the_picker_offers_a_model_whatever_its_siblings_declare
run_test test_picker_follows_gateway_chat_capabilities
run_test test_picker_skips_a_malformed_non_string_model_id
run_test test_picker_uses_a_route_scoped_registry_probe
run_test test_the_launch_sweep_clears_every_allowlisted_env_key
run_test test_launch_warns_about_a_hand_set_disguised_model
run_test test_projection_omits_models_that_cannot_serve_a_session
run_test test_picker_without_a_registry_offers_rows_and_spawns_nothing
run_test test_picker_projects_a_derived_1m_row_for_a_probed_claude
run_test test_launch_substitutes_the_derived_send_id_for_a_claude_model
run_test test_inspect_uses_the_fleet_or_default_compaction_percent
run_test test_inspect_names_masking_for_every_profile
run_test test_inspect_names_the_model_question_for_a_gateway
run_test test_launch_says_whether_secrets_are_masked
run_test test_launch_compacts_at_fleet_percent_unless_the_conf_overrules
run_test test_a_settings_file_compaction_trigger_is_not_overruled
run_test test_add_sub_completes_the_browser_login
run_test test_login_signs_a_signed_out_account_profile_in_again
run_test test_launch_skips_the_sizer_when_nothing_is_new
run_test test_add_sub_auth_calls_scrub_securestorage_dir
run_test test_add_sub_sigkilled_mid_login_leaves_no_profile
run_test test_add_sub_terminal_signal_mid_login_cleans_up
run_test test_add_sub_interrupt_mid_login_frees_the_name
run_test test_login_repairs_a_sub_profile_that_never_got_an_email
run_test test_one_interactive_flag_is_the_only_way_to_ask
run_test test_every_credential_type_states_how_it_authenticates

# Bootstrap must observe the projected rows, not race a background refresh.
# The launch asks the gateway more than once: the reach probe first
# (util/reach.go, a five-second bound), the key probe next (util/fetch.go
# probeListing), and the picker's own listing fetch later (LaunchListing).
# Under load any request's stub exec can fail. A reach-probe failure does NOT
# produce this test's failure: an unclassified failure is no cause and not
# down, so the launch continues and a healthy listing fetch still projects; a
# reach timeout ends the launch at exit 75 before claude runs. It is the
# separate listing fetch failing that leaves ProjectPicker with no listing — it
# returns done without projecting — so claude opens on the stale cache and only
# its assertion fails, which is the load-only run this test once hid behind a
# bare status (verified by injecting each request alone: #895). The stub warms
# its first exec outside every bound (#875) and traces each request; the failure
# print below shows the launch's own words, the fake claude's check and which
# requests ran, so the mechanism is named from any future run instead of
# guessed. The stub keeps each request's own exit status and logs "request
# answered" only when the command succeeded, so the trace never calls a failed
# listing a success.
# The gateway's served listing is the picker's only source of truth;
# additionalModelOptionsCache is Claude Code's own field, which a signed-in
# bootstrap replaces wholesale. Rows must therefore reach Claude through the
# settings layer's modelPicker, so the fake claude performs that replacement
# at entry and the row comparison runs again after it: rows that live only in
# the cache, and rows a stale layer left behind, cannot pass. The catalogue
# is three chat models and the comparison is sorted-list, not set: a missing,
# extra or duplicated row fails as hard as an unprojected one.
test_picker_projection_is_complete_before_claude_entry() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  # Pin the state root to the scratch home and drop an inherited
  # CLAUDE_CONFIG_DIR: the fake claude asserts the directory the launch
  # exports, so neither side of the comparison may ride an ambient value.
  local -x CCMORPH_STATE_DIR="$HOME/.config/ccmorph"
  unset CLAUDE_CONFIG_DIR
  # The fake gateway's configured catalogue: three chat models, none with a
  # context window, and no exclusions in the conf. The stub's listing branch
  # serves this exact file, so the checker's expectations and the launch's
  # answer come from one list. A distinct display_name checks that the picker
  # label uses the model ID even when the gateway provides a display name.
  printf '%s\n' \
    '{"object":"list","data":[' \
    '{"id":"qwen3-coder","display_name":"Cosmetic","capabilities":{"chat_completion":true}},' \
    '{"id":"kimi-k2","capabilities":{"chat_completion":true}},' \
    '{"id":"glm-5","capabilities":{"chat_completion":true}}]}' \
    > "$HOME/gateway-models.json"
  printf '%s\n' 'type=proxy' 'base_url=http://gw.invalid' 'api_key=test-key' 'model=qwen3-coder' > "$HOME/.config/ccmorph/gw.conf"
  mkdir -p "$HOME/.config/ccmorph/profiles/gw"
  # A stale projected row in the layer and an account-only row in the cache:
  # neither the old catalogue's row nor either cache row may stand at entry.
  printf '%s\n' '{"modelPicker":{"options":[{"model":"stale-model","label":"Cosmetic","description":"stale"}]}}' > "$HOME/.config/ccmorph/profiles/gw/settings.json"
  printf '%s\n' '{"additionalModelOptionsCache":[{"value":"account-before"}]}' > "$HOME/.config/ccmorph/profiles/gw/.claude.json"
  printf '%s\n' \
    '#!/bin/sh' \
    '{ printf "curl" ; for a do printf " %s" "$a"; done ; printf "\n"; } >> "$HOME/curl.calls"' \
    'for a do case "$a" in *http_code*) printf 200; rc=$?; if [ "$rc" -eq 0 ]; then printf "  request answered\n"; else printf "  request failed (exit %s)\n" "$rc"; fi >> "$HOME/curl.calls"; exit "$rc" ;; esac; done' \
    'sleep 1' \
    'cat "$HOME/gateway-models.json"' \
    'listing_rc=$?' \
    'if [ "$listing_rc" -eq 0 ]; then printf "  request answered\n"; else printf "  request failed (exit %s)\n" "$listing_rc"; fi >> "$HOME/curl.calls"' \
    'exit "$listing_rc"' \
    > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  warm_curl_stub
  cat > "$HOME/picker-check.py" <<'PY'
import json, os, sys

home = os.environ["HOME"]
want_cfg = os.path.join(home, ".config", "ccmorph", "profiles", "gw")
cfg = os.environ.get("CLAUDE_CONFIG_DIR", "")
if cfg != want_cfg:
    sys.exit("claude entered with CLAUDE_CONFIG_DIR=%s, want %s" % (cfg, want_cfg))
with open(os.path.join(home, "gateway-models.json")) as handle:
    expected = sorted(m["id"] for m in json.load(handle)["data"])
settings_path = os.path.join(cfg, "settings.json")
cache_path = os.path.join(cfg, ".claude.json")

def check_rows(when):
    with open(settings_path) as handle:
        settings = json.load(handle)
    options = (settings.get("modelPicker") or {}).get("options") or []
    unprojected = [r for r in options if r.get("label") != r.get("model")]
    if unprojected:
        sys.exit("unprojected picker rows at claude entry (%s): %s" % (when, json.dumps(unprojected)))
    actual = sorted(r.get("model") for r in options)
    if actual != expected:
        sys.exit("picker rows at claude entry (%s): expected %s, got %s"
                 % (when, json.dumps(expected), json.dumps(actual)))
    print("picker rows at claude entry (%s): %s" % (when, json.dumps(options)))

def cache_values():
    with open(cache_path) as handle:
        doc = json.load(handle)
    return doc, [c.get("value") for c in doc.get("additionalModelOptionsCache") or []]

check_rows("entry")
doc, held = cache_values()
if held != ["account-before"]:
    sys.exit("account cache at claude entry: expected [\"account-before\"], got %s" % json.dumps(held))
# Claude Code's signed-in bootstrap owns the cache and replaces it wholesale.
# The fake does that here; the gateway rows must not live in the cache, so
# this rewrite must leave them exactly as they were.
doc["additionalModelOptionsCache"] = [{"value": "account-after"}]
with open(cache_path, "w") as handle:
    json.dump(doc, handle)
_, held = cache_values()
if held != ["account-after"]:
    sys.exit("account cache after the bootstrap rewrite: expected [\"account-after\"], got %s" % json.dumps(held))
check_rows("after the account cache rewrite")
PY
  printf '%s\n' '#!/bin/sh' \
    'python3 "$HOME/picker-check.py" > "$HOME/fake-claude.check" 2>&1' \
    > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  source "$CCMORPH_SOURCE"
  local out rc=0
  out=$(_ccm_launch -a gw prompt 2>&1) || rc=$?
  if (( rc != 0 )); then
    local said="" calls=""
    [[ -f "$HOME/fake-claude.check" ]] && said=$(<"$HOME/fake-claude.check")
    [[ -f "$HOME/curl.calls" ]] && calls=$(<"$HOME/curl.calls")
    print -u2 -- "the picker launch failed (exit $rc); its output:"
    print -u2 -- "${out:-<none>}"
    print -u2 -- "the fake claude's check said: ${said:-<not run>}"
    print -u2 -- "the launch's curl requests (the reach probe carries -N; the picker's listing fetch does not):"
    print -u2 -- "${calls:-<none>}"
  fi
  rm -rf "$test_home"
  return $rc
}
run_test test_picker_projection_is_complete_before_claude_entry

test_claude_inherits_callers_tmux_environment() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  printf '%s\n' '#!/bin/sh' 'printf "%s\n" "${TMUX-<unset>}"' > "$HOME/bin/claude"
  source "$CCMORPH_SOURCE"
  local rc=0 actual
  actual=$(TMUX='/tmp/test-tmux/default,123,0' _ccm_run_claude --)
  [[ "$actual" == '/tmp/test-tmux/default,123,0' ]] || rc=1
  actual=$(TMUX= _ccm_run_claude --)
  [[ "$actual" == '' ]] || rc=1
  actual=$(unset TMUX; _ccm_run_claude --)
  [[ "$actual" == '<unset>' ]] || rc=1
  rm -rf "$test_home"
  return $rc
}
run_test test_claude_inherits_callers_tmux_environment

test_context_verb_reads_sets_and_clears_one_models_window() {
  # `probe` tells a reader to run this when a model is too new for the gateway and
  # every catalogue to publish a size. It has to exist, and it has to be the whole
  # loop -- read, set, clear -- or the advice sends them back to hand-editing a
  # .conf the CLI otherwise owns.
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  local rc=0 actual

  printf '%s\n' 'type=apikey' 'api_key=canary' \
    'base_url=https://gw.example.com' > "$HOME/.config/ccmorph/gw.conf"

  actual=$(ccmorph models context gw brand-new-model 2>&1)
  assert_contains "$actual" '200,000' 'an unset window answers the default it runs at' || rc=1
  assert_contains "$actual" "left at Claude Code's default" 'the default is named as that' || rc=1

  actual=$(ccmorph models context gw brand-new-model 128000 2>&1)
  assert_contains "$actual" '128000' 'setting a window confirms the number' || rc=1
  actual=$(ccmorph models context gw brand-new-model 2>&1)
  [[ "$actual" == 'gw: brand-new-model context 128,000 tokens · set by hand' ]] || {
    print -u2 -- "a set window must read back: ${(qqq)actual}"; rc=1
  }
  assert_contains "$(<"$HOME/.config/ccmorph/gw.conf")" \
    'context_window.brand-new-model=128000' \
    'the window belongs in the profile it was set on' || rc=1

  ccmorph models context gw brand-new-model auto >/dev/null 2>&1 || rc=1
  actual=$(ccmorph models context gw brand-new-model 2>&1)
  [[ "$actual" == "gw: brand-new-model context 200,000 tokens · left at Claude Code's default" ]] || {
    print -u2 -- "auto must return the model to the default discovery leaves: ${(qqq)actual}"; rc=1
  }

  # An unknown profile and a missing model are usage errors, not silent writes.
  ccmorph models context nosuch some-model 2>/dev/null && rc=1
  ccmorph models context gw 2>/dev/null && rc=1

  rm -rf "$test_home"
  return $rc
}
run_test test_context_verb_reads_sets_and_clears_one_models_window

# A model the profile does not list has nothing to discover, so the default it
# would run at is all it can ever answer (#268): the read names the model
# instead of answering, while a served unpinned model still answers and a pin
# still reads back. A reply that is not a listing cannot rule a model out
# either (#558): an error object or a 3xx body keeps the read answering.
test_context_names_a_model_the_profile_does_not_list() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  fake_gateway
  write_apikey_conf gw 'api_key=k' 'base_url=https://gateway.invalid'
  source "$CCMORPH_SOURCE"

  local rc=0 out err
  out=$(ccmorph models context gw nosuch-model 2>/dev/null)
  [[ "$out" == '' ]] || {
    print -u2 -- "a model the profile does not list must not be answered: ${(qqq)out}"
    rc=1
  }
  if err=$(ccmorph models context gw nosuch-model 2>&1 >/dev/null); then
    print -u2 -- 'reading a model the profile does not list must fail'
    rc=1
  fi
  assert_contains "$err" 'nosuch-model is not served by gw' \
    'the refusal must name the model and the profile' || rc=1

  out=$(ccmorph models context gw zeta-chat 2>/dev/null)
  [[ "$out" == "gw: zeta-chat context 200,000 tokens · left at Claude Code's default" ]] || {
    print -u2 -- "a served model with no pin must answer the default it runs at: ${(qqq)out}"; rc=1
  }

  # A reply that parses but lists nothing — a proxy's error object on a 200, or
  # a 3xx body, which curl -f passes through because it fails only an HTTP
  # error — says nothing about what the route serves (#558): the read keeps
  # answering the default instead of refusing the model.
  for body in '{"error":{"message":"rate limited","type":"upstream_error"}}' \
              '{"message":"Moved Permanently","location":"https://other.invalid/v1/models"}'; do
    printf '%s\n' '#!/bin/sh' "cat <<'JSON'" "$body" 'JSON' > "$HOME/bin/curl"
    chmod +x "$HOME/bin/curl"
    make_fake_curl_probe_aware
    out=$(ccmorph models context gw nosuch-model 2>/dev/null)
    [[ "$out" == "gw: nosuch-model context 200,000 tokens · left at Claude Code's default" ]] || {
      print -u2 -- "a reply without a data list must not refuse the model: ${(qqq)out}"
      rc=1
    }
  done
  fake_gateway

  write_profile_context gw nosuch-model=128000
  out=$(ccmorph models context gw nosuch-model 2>/dev/null)
  [[ "$out" == 'gw: nosuch-model context 128,000 tokens · set by hand' ]] || {
    print -u2 -- "a pinned unlisted model must still read back: ${(qqq)out}"; rc=1
  }

  # A key with no Base URL talks to api.anthropic.com, whose listing `models`
  # reads: the launch check calls any claude-* id served there, but a read that
  # promises discovery must ask the listing too.
  write_apikey_conf nat 'api_key=k'
  out=$(ccmorph models context nat claude-nosuch-model 2>/dev/null)
  [[ "$out" == '' ]] || {
    print -u2 -- "an unlisted claude-* model on a default-base key must not be answered: ${(qqq)out}"
    rc=1
  }
  if err=$(ccmorph models context nat claude-nosuch-model 2>&1 >/dev/null); then
    print -u2 -- 'reading an unlisted claude-* model on a default-base key must fail'
    rc=1
  fi
  assert_contains "$err" 'claude-nosuch-model is not served by nat' \
    'the refusal must name the model and the profile' || rc=1
  out=$(ccmorph models context nat zeta-chat 2>/dev/null)
  [[ "$out" == "nat: zeta-chat context 200,000 tokens · left at Claude Code's default" ]] || {
    print -u2 -- "a listed model on a default-base key must still answer: ${(qqq)out}"; rc=1
  }

  rm -rf "$test_home"
  return $rc
}
run_test test_context_names_a_model_the_profile_does_not_list

# GH-370: the set form's warning trusted the discovered table, which stays empty
# whenever no model could be sized, so a model the gateway lists — one `ccmorph
# models` shows — was warned about exactly like a made-up name. The save now
# asks the route's own listing, the one `models` reads, with the id as spelled
# (a model the map rewrites is still one the listing spells): a listed model
# saves in silence, a model the listing does not carry still saves, with a
# warning that says the route does not list it — on every save, not just the
# first — and a listing that cannot be read keeps the save silent rather than
# guess. A provider's catalogue is not readable with the profile's own
# credentials, so its probe's record is asked instead.
test_context_save_warns_only_for_models_the_listing_leaves_out_issue_370() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  fake_gateway
  write_apikey_conf gw 'api_key=k' 'base_url=https://gateway.invalid'
  source "$CCMORPH_SOURCE"

  local rc=0 err out
  if err=$(ccmorph models context gw zeta-chat 100000 2>&1 >/dev/null); then
    [[ "$err" == '' ]] || {
      print -u2 -- "a model the gateway lists must save without a warning: ${(qqq)err}"
      rc=1
    }
  else
    print -u2 -- 'saving a listed model must succeed'
    rc=1
  fi
  assert_contains "$(<"$HOME/.config/ccmorph/gw.conf")" \
    'context_window.zeta-chat=100000' \
    'a listed model still saves its pin' || rc=1

  if err=$(ccmorph models context gw nosuch-model 100000 2>&1 >/dev/null); then
    assert_contains "$err" "'nosuch-model' is not listed by gw" \
      'the warning must say the route does not list the model' || rc=1
    assert_contains "$err" 'the limit is saved for when it appears' \
      'the warning must say the pin is kept' || rc=1
    assert_contains "$err" 'ccmorph models gw' \
      'the warning must name the command that lists the route' || rc=1
  else
    print -u2 -- 'saving an unlisted model must still succeed'
    rc=1
  fi
  assert_contains "$(<"$HOME/.config/ccmorph/gw.conf")" \
    'context_window.nosuch-model=100000' \
    'an unlisted model still saves its pin' || rc=1

  # The pin just saved is not evidence the route lists the model: saving again
  # warns again, exactly like the first save.
  if err=$(ccmorph models context gw nosuch-model 150000 2>&1 >/dev/null); then
    assert_contains "$err" "'nosuch-model' is not listed by gw" \
      'a second unlisted save must warn again' || rc=1
  else
    print -u2 -- 'a second unlisted save must still succeed'
    rc=1
  fi
  assert_contains "$(<"$HOME/.config/ccmorph/gw.conf")" \
    'context_window.nosuch-model=150000' \
    'the second save still writes its pin' || rc=1

  # Out of range: the clamp advisory and the listing warning both print (GH-370).
  if err=$(ccmorph models context gw nosuch-model 64000 2>&1 >/dev/null); then
    assert_contains "$err" 'Limit saved' \
      'an out-of-range save must still print the clamp advisory' || rc=1
    assert_contains "$err" "'nosuch-model' is not listed by gw" \
      'an out-of-range unlisted save must still warn' || rc=1
    assert_contains "$err" 'ccmorph models gw' \
      'the out-of-range warning must name the listing command' || rc=1
  else
    print -u2 -- 'an out-of-range unlisted save must still succeed'
    rc=1
  fi
  assert_contains "$(<"$HOME/.config/ccmorph/gw.conf")" \
    'context_window.nosuch-model=64000' \
    'the out-of-range save still writes its pin' || rc=1

  # A model the map rewrites is still one the listing spells — `ccmorph models`
  # prints the id as stored — so saving it must not warn even when the target it
  # maps to is absent. Launch keeps judging the target (that is what a session
  # runs); the save asks the listing the person reads.
  write_apikey_conf gw 'api_key=k' 'base_url=https://gateway.invalid' \
    'model_map={"zeta-chat":"absent-target"}'
  out=$(ccmorph models gw) || { print -u2 -- 'models must still read the listing'; rc=1 }
  assert_contains "$out" 'zeta-chat' \
    'the mapped id is still one the listing spells' || rc=1
  if err=$(ccmorph models context gw zeta-chat 100000 2>&1 >/dev/null); then
    [[ "$err" == '' ]] || {
      print -u2 -- "a model the listing spells must save without a warning even when mapped away: ${(qqq)err}"
      rc=1
    }
  else
    print -u2 -- 'saving a mapped listed model must succeed'
    rc=1
  fi

  # A provider's catalogue is not readable with the profile's own credentials:
  # the record its probe fills is the evidence. An unprobed model warns with the
  # probe that would list it; one the probe recorded saves in silence.
  printf '%s\n' 'type=provider' 'provider=codex' > "$HOME/.config/ccmorph/b.conf"
  if err=$(ccmorph models context b nosuch-model 100000 2>&1 >/dev/null); then
    assert_contains "$err" "'nosuch-model' is not listed by b" \
      'the provider warning must say the route does not list the model' || rc=1
    assert_contains "$err" 'ccmorph models probe b' \
      'the provider warning must name the probe that lists the route' || rc=1
  else
    print -u2 -- 'saving an unprobed provider model must still succeed'
    rc=1
  fi
  if err=$(ccmorph models context b nosuch-model 64000 2>&1 >/dev/null); then
    assert_contains "$err" 'Limit saved' \
      'an out-of-range provider save must still print the clamp advisory' || rc=1
    assert_contains "$err" "'nosuch-model' is not listed by b" \
      'an out-of-range provider save must still warn' || rc=1
    assert_contains "$err" 'ccmorph models probe b' \
      'the out-of-range provider warning must name the probe' || rc=1
  else
    print -u2 -- 'an out-of-range unprobed provider save must still succeed'
    rc=1
  fi
  write_profile_discovered b gpt-5=200000
  if err=$(ccmorph models context b gpt-5 100000 2>&1 >/dev/null); then
    [[ "$err" == '' ]] || {
      print -u2 -- "a provider model its probe recorded must save without a warning: ${(qqq)err}"
      rc=1
    }
  else
    print -u2 -- 'saving a probed provider model must succeed'
    rc=1
  fi

  # A listing that cannot be read is not a refusal: the save stays silent.
  printf '%s\n' '#!/bin/sh' 'exit 1' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  if err=$(ccmorph models context gw zeta-chat 100000 2>&1 >/dev/null); then
    [[ "$err" == '' ]] || {
      print -u2 -- "an unreadable listing must not guess a warning: ${(qqq)err}"
      rc=1
    }
  else
    print -u2 -- 'the save itself must not depend on the listing'
    rc=1
  fi

  # A reply that parses but lists nothing is the same ignorance (#558): a
  # proxy's error object on a 200, or a 3xx body curl -f passes through — the
  # save stays silent, and the models verb still refuses to print it as a list.
  for body in '{"error":{"message":"rate limited","type":"upstream_error"}}' \
              '{"message":"Moved Permanently","location":"https://other.invalid/v1/models"}'; do
    printf '%s\n' '#!/bin/sh' "cat <<'JSON'" "$body" 'JSON' > "$HOME/bin/curl"
    chmod +x "$HOME/bin/curl"
    make_fake_curl_probe_aware
    if err=$(ccmorph models context gw nosuch-model 100000 2>&1 >/dev/null); then
      [[ "$err" == '' ]] || {
        print -u2 -- "a reply without a data list must not guess a warning: ${(qqq)err}"
        rc=1
      }
    else
      print -u2 -- 'the save itself must not depend on the listing'
      rc=1
    fi
    assert_contains "$(<"$HOME/.config/ccmorph/gw.conf")" \
      'context_window.nosuch-model=100000' \
      'the pin still saves under a reply that lists nothing' || rc=1
    ccmorph models gw >/dev/null 2>&1 && {
      print -u2 -- 'the models verb must refuse a reply with no data list'
      rc=1
    }
  done

  rm -rf "$test_home"
  return $rc
}
run_test test_context_save_warns_only_for_models_the_listing_leaves_out_issue_370

test_picker_uses_gateway_before_adapter_and_settings_overlay() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  write_apikey_conf gw 'api_key=canary' 'base_url=http://gateway.invalid' 'model=first' 'adapter=true'
  printf '%s\n' '#!/bin/sh' \
    'case "$*" in *127.0.0.1*) printf '\''{"data":[{"id":"first"}]}'\'' ;; *http_code*) printf 200 ;; *) printf '\''{"data":[{"id":"first"},{"id":"new-chat","capabilities":{"chat_completion":true}},{"id":"claude-new-9","capabilities":{"chat_completion":true}},{"id":"embedding","capabilities":{"chat_completion":false}}]}'\'' ;; esac' > "$HOME/bin/curl"
  fake_adapter_picker_port
  source "$CCMORPH_SOURCE"
  _ccm_launch -a gw prompt >/dev/null 2>&1
  local rc=$? state="$(<"$HOME/.config/ccmorph/profiles/gw/settings.json")" logged="$(<"$CCMORPH_TEST_LOG")"
  assert_contains "$state" 'new-chat' 'picker must use upstream not one-model adapter' || rc=1
  assert_contains "$state" 'claude-new-9' 'unknown Claude models stay visible' || rc=1
  assert_not_contains "$state" '"model": "embedding"' 'explicit non-chat models excluded' || rc=1
  assert_contains "$logged" 'new-chat' 'launch settings must include newly discovered rows on first launch' || rc=1
  assert_contains "$logged" 'BASE_URL=http://127.0.0.1:49123' 'inference must still use the adapter' || rc=1
  rm -rf "$test_home"
  return $rc
}
run_test test_picker_uses_gateway_before_adapter_and_settings_overlay

test_model_mappings_work_for_every_credential_type() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  local rc=0 kind name output
  for kind in sub token apikey proxy provider; do
    name="mapping_$kind"
    case "$kind" in
      sub) print -r -- $'type=sub\nemail=test@example.invalid' > "$_CCMORPH_DIR/$name.conf" ;;
      token) print -r -- $'type=token\ntoken=test-token' > "$_CCMORPH_DIR/$name.conf" ;;
      apikey|proxy) print -r -- "type=$kind"$'\napi_key=test-key\nbase_url=https://gateway.invalid' > "$_CCMORPH_DIR/$name.conf" ;;
      provider) print -r -- $'type=provider\nprovider=codex' > "$_CCMORPH_DIR/$name.conf" ;;
    esac
    print -r -- $'env.ANTHROPIC_DEFAULT_OPUS_MODEL=custom-opus\nenv.ANTHROPIC_SMALL_FAST_MODEL=custom-fast' >> "$_CCMORPH_DIR/$name.conf"
    output=$(ccmorph _env "$name") || rc=1
    assert_contains "$output" 'ANTHROPIC_DEFAULT_OPUS_MODEL=custom-opus' "$kind exports its tier mapping" || rc=1
    assert_contains "$output" 'ANTHROPIC_SMALL_FAST_MODEL=custom-fast' "$kind exports its helper mapping" || rc=1
    if [[ "$kind" == sub || "$kind" == token ]]; then
      print -r -- 'env.CLAUDE_CODE_MAX_CONTEXT_TOKENS=999999' >> "$_CCMORPH_DIR/$name.conf"
      _ccm_read "$name" 1 >/dev/null 2>&1 && rc=1
    fi
  done
  rm -rf "$test_home"
  return $rc
}
run_test test_model_mappings_work_for_every_credential_type

test_launch_refuses_a_model_map_key_no_request_can_carry() {
  # A map is keyed by the model id the gateway sees, and the [1m] window marker is
  # stripped before any lookup, so a key carrying it can never name a model: the
  # map would sit unreachable and decide nothing. Refuse it before the session
  # starts, naming the rule, rather than launching an inert map -- in either
  # spelling ccmorph reads the marker (the picker takes it case-insensitively).
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  source "$CCMORPH_SOURCE"

  local rc=0 i=0 key
  for key in 'claude-sonnet-5-5[1m]' 'claude-sonnet-5-5[1M]'; do
    (( ++i ))
    write_apikey_conf "mapsuffixed$i" 'api_key=sk_prod_test' 'base_url=https://gateway.invalid' \
      "model_map={\"$key\":\"gpt-6.1-sol\"}"
    _ccm_launch -a "mapsuffixed$i" prompt >/dev/null 2>"$test_home/launch.err" && {
      print -u2 -- "a map key carrying the window marker must be refused at launch, not run as an inert map: $key"
      rc=1
    }
    assert_contains "$(<"$test_home/launch.err")" 'model_map' \
      "the refusal must name the map rule: $key" || rc=1
    [[ ! -s "$CCMORPH_TEST_LOG" ]] || {
      print -u2 -- "a refused map must not start Claude Code at all: $key"
      rc=1
    }
  done

  # The same profile with the wire spelling of the key still launches: the rule
  # rejects an unreachable key, not the map itself.
  write_apikey_conf mapbare 'api_key=sk_prod_test' 'base_url=https://gateway.invalid' \
    'model_map={"claude-sonnet-5-5":"gpt-6.1-sol"}'
  _ccm_launch -a mapbare prompt >/dev/null 2>&1 || {
    print -u2 -- 'a map keyed by the wire model id must still launch'
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}
run_test test_launch_refuses_a_model_map_key_no_request_can_carry

test_adapter_controls_do_not_reach_claude_or_overlay() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  printf '%s\n' '#!/bin/sh' 'printf "%s|%s|%s|%s|%s|%s|%s|%s" "${CCMORPH_USER_AGENT-unset}" "${CCMORPH_STALL_TIMEOUT-unset}" "${CCMORPH_UPSTREAM_PROXY-unset}" "${CCMORPH_RANDOM_DEVICE_ID-unset}" "${CCMORPH_AFFINITY_HEADER-unset}" "${CCMORPH_SHIM_HOOKS-unset}" "${CCMORPH_MASK-unset}" "${CCMORPH_MASK_COMMANDS-unset}"' > "$HOME/bin/claude"
  local actual rc=0
  actual=$(CCMORPH_USER_AGENT=ua/{version} CCMORPH_STALL_TIMEOUT=1 CCMORPH_UPSTREAM_PROXY=http://127.0.0.1:1 CCMORPH_RANDOM_DEVICE_ID=1 CCMORPH_AFFINITY_HEADER=X-A CCMORPH_SHIM_HOOKS=/tmp/hooks.py CCMORPH_MASK=1 CCMORPH_MASK_COMMANDS=x _ccm_run_claude CCMORPH_USER_AGENT=ua/{version} CCMORPH_STALL_TIMEOUT=1 CCMORPH_UPSTREAM_PROXY=http://127.0.0.1:1 CCMORPH_RANDOM_DEVICE_ID=1 CCMORPH_AFFINITY_HEADER=X-A CCMORPH_SHIM_HOOKS=/tmp/hooks.py CCMORPH_MASK=1 CCMORPH_MASK_COMMANDS=x --)
  [[ "$actual" == 'unset|unset|unset|unset|unset|unset|unset|unset' ]] || rc=1
  rm -rf "$test_home"
  return $rc
}
run_test test_adapter_controls_do_not_reach_claude_or_overlay

test_private_session_leaves_no_transcript_behind() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  local prof="$test_home/prof" rc=0 seen end
  mkdir -p "$prof/projects" && print '{}' > "$prof/.claude.json"
  # The fake claude writes a transcript and reports where its config dir was.
  printf '%s\n' '#!/bin/sh' 'mkdir -p "$CLAUDE_CONFIG_DIR/projects/p" && echo t > "$CLAUDE_CONFIG_DIR/projects/p/s.jsonl"; test -L "$CLAUDE_CONFIG_DIR/.claude.json" && echo "$CLAUDE_CONFIG_DIR"' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  seen=$(_ccm_run_claude "CLAUDE_CONFIG_DIR=$prof" CCMORPH_PRIVATE=1 -- 2>"$test_home/private-end")
  [[ -n "$seen" && "$seen" != "$prof" && "${seen:t}" == "${prof:t}" ]] || rc=1
  [[ ! -e "${seen:h}" ]] || rc=1
  [[ ! -e "$prof/projects/p" ]] || rc=1
  # The session's end must say what became of the conversation, and offer no
  # way back: it was deleted because the profile runs private (#292).
  end="$(<$test_home/private-end)"
  [[ "$end" == *'conversation was deleted'* ]] || { print -u2 -- "the end must say the conversation was deleted: ${(qqq)end}"; rc=1 }
  [[ "$end" == *'private=1'* ]] || { print -u2 -- "the end must name the private option: ${(qqq)end}"; rc=1 }
  [[ "$end" != *--resume* ]] || { print -u2 -- "the end must print no resume command: ${(qqq)end}"; rc=1 }
  # The same private session starts when TMPDIR cannot be written: the view
  # falls back to the state dir's run/, where the launch env file already lands
  # (#140), and it is removed when claude exits.
  local rotmp="$test_home/readonly-tmp"
  mkdir -p "$rotmp" && chmod 500 "$rotmp"
  seen=$(
    export TMPDIR="$rotmp"
    _ccm_run_claude "CLAUDE_CONFIG_DIR=$prof" CCMORPH_PRIVATE=1 -- 2>/dev/null
  )
  [[ -n "$seen" && "${seen:h:h}" == "$_CCMORPH_DIR/run" ]] || rc=1
  [[ ! -e "${seen:h}" ]] || rc=1
  chmod 700 "$rotmp"
  seen=$(_ccm_run_claude "CLAUDE_CONFIG_DIR=$prof" -- 2>"$test_home/normal-end")
  [[ -e "$prof/projects/p/s.jsonl" ]] || rc=1
  # A session that keeps its history must not be told it was deleted.
  [[ "$(<$test_home/normal-end)" != *'conversation was deleted'* ]] || {
    print -u2 -- 'a session that keeps its history must not be told it was deleted'
    rc=1
  }
  rm -rf "$test_home"
  return $rc
}
run_test test_private_session_leaves_no_transcript_behind

test_private_session_key_stays_the_profiles_own() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  local prof="$test_home/prof" rc=0 seen
  local -a f
  mkdir -p "$prof" && print '{}' > "$prof/.claude.json"
  # Fields: storage key, config dir, state dir, the helper's run-dir key. The last
  # two are the launcher's own: claude and its children must never inherit them (#140).
  printf '%s\n' '#!/bin/sh' 'echo "${CLAUDE_SECURESTORAGE_CONFIG_DIR-unset}|$CLAUDE_CONFIG_DIR|${CCMORPH_STATE_DIR-unset}|${_CCMORPH_RUN_DIR-unset}"' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  seen=$(_ccm_run_claude "CLAUDE_CONFIG_DIR=$prof" CCMORPH_PRIVATE=1 --)
  f=("${(@s:|:)seen}")
  [[ "$f[1]" == "$prof" && "$f[2]" != "$prof" && "$f[3]" == unset && "$f[4]" == unset ]] || { print -u2 -- "private: $seen"; rc=1; }
  seen=$(_ccm_run_claude "CLAUDE_CONFIG_DIR=$prof" --)
  [[ "$seen" == "unset|$prof|unset|unset" ]] || { print -u2 -- "normal: $seen"; rc=1; }
  rm -rf "$test_home"
  return $rc
}
run_test test_private_session_key_stays_the_profiles_own

test_private_session_is_removed_when_terminated() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  local prof="$test_home/prof" rc=0 sig pid st info cpid fifo fd crutch
  mkdir -p "$prof" && print '{}' > "$prof/.claude.json"
  # The fake claude records the launcher's pid and config dir, writes a transcript, waits.
  printf '%s\n' '#!/bin/sh' 'mkdir -p "$CLAUDE_CONFIG_DIR/projects/p" && echo t > "$CLAUDE_CONFIG_DIR/projects/p/s.jsonl"' 'printf "%s\n" "$PPID $$ $CLAUDE_CONFIG_DIR" >&3 || exit 9' 'exec sleep 30' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  zmodload zsh/zselect || { rm -rf "$test_home"; return 1; }
  local -i hang=$(( CCMORPH_TEST_HANG_TIMEOUT * 100 ))
  for sig in TERM HUP; do
    fifo="$test_home/started.$sig"
    mkfifo "$fifo"
    # Opened RDWR before the fork (GH-434): neither open can block on a launcher
    # that never starts, and holding the handle across the readiness read keeps
    # a writer on the fifo, so a ready fd below can only mean claude's report,
    # never a premature EOF. Dropped before the termination wait, whose EOF means
    # every holder of the write end is gone: the zsh -c, its claude subshell, the
    # stub that inherited fd 3.
    exec {crutch}<>"$fifo"
    exec {fd}<"$fifo"
    zsh -c 'source "$1"; _ccm_run_claude "CLAUDE_CONFIG_DIR=$2" CCMORPH_PRIVATE=1 --' _ "$CCMORPH_SOURCE" "$prof" 3>"$fifo" &
    pid=$!
    # No budget, a backstop: claude's report, or a launcher that never produced
    # one - dead or wedged, killed and reported either way.
    if ! _ccm_test_wait_readable $fd $hang; then
      if kill -0 $pid 2>/dev/null; then
        print -u2 -- "$sig: no report and no exit within ${CCMORPH_TEST_HANG_TIMEOUT}s"
        kill -KILL $pid 2>/dev/null
        wait $pid 2>/dev/null
      else
        wait $pid; st=$?
        print -u2 -- "$sig: claude did not start (the launcher exited $st first)"
      fi
      rc=1
      exec {fd}<&-; exec {crutch}>&-
      continue
    fi
    read -r info <&$fd
    cpid=${${info#* }%% *}
    kill -$sig ${info%% *}
    exec {crutch}>&-
    # Only the launcher was signalled: it must stop claude itself. EOF arrives when
    # every holder of the write end is gone (zsh -c, its claude subshell, the stub);
    # the shared bound ends a run whose forwarding is broken.
    if ! _ccm_test_wait_readable $fd $hang; then
      print -u2 -- "$sig: neither the launcher nor claude exited in ${CCMORPH_TEST_HANG_TIMEOUT}s"; rc=1
      kill -KILL $pid ${info%% *} $cpid 2>/dev/null   # exact pids: zsh -c, its subshell, the stub
    fi
    exec {fd}<&-
    wait $pid; st=$?
    kill -0 $cpid 2>/dev/null && { print -u2 -- "$sig: claude still running"; rc=1; kill -KILL $cpid 2>/dev/null; }
    [[ ! -e "${${info#* * }:h}" ]] || { print -u2 -- "$sig: private dir left behind"; rc=1; }
    (( st == 128 + ${signals[(i)$sig]} - 1 )) || { print -u2 -- "$sig: status $st"; rc=1; }
  done
  rm -rf "$test_home"
  return $rc
}
run_test test_private_session_is_removed_when_terminated

test_private_session_is_removed_when_hop_notice_hits_closed_stdout() {
  # The hop cache notice is written after the private view exists; a stdout with
  # no reader (SIGPIPE) must neither leave the view behind nor stop the launch (issue 226).
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  local prof="$test_home/prof" rc=0 st=0 r w
  local -x TMPDIR="$test_home/tmp"
  mkdir -p "$prof" "$TMPDIR" && print '{}' > "$prof/.claude.json"
  printf '%s\n' '#!/bin/sh' ': > "$HOME/claude-started"' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  # A pipe whose only reader is already closed: the first write raises SIGPIPE.
  mkfifo "$test_home/out"
  exec {r}<>"$test_home/out" {w}>"$test_home/out"
  exec {r}<&-
  TMPDIR="$TMPDIR" zsh -c 'source "$1"; _ccm_pending_cache_notice=notice; _ccm_run_claude "CLAUDE_CONFIG_DIR=$2" CCMORPH_PRIVATE=1 --' \
    _ "$CCMORPH_SOURCE" "$prof" >&$w || st=$?
  exec {w}>&-
  local -a left=("$TMPDIR"/ccmorph-private.*(DN))
  (( ${#left} == 0 )) || { print -u2 -- "private dir left behind: $left"; rc=1; }
  (( st == 0 )) || { print -u2 -- "status $st, expected claude's 0"; rc=1; }
  [[ -e "$HOME/claude-started" ]] || { print -u2 -- 'claude did not start after the notice write failed'; rc=1; }
  rm -rf "$test_home"
  return $rc
}
run_test test_private_session_is_removed_when_hop_notice_hits_closed_stdout

test_private_session_is_removed_when_the_end_notice_hits_closed_stderr() {
  # The deleted-conversation notice (#292) is the private launch's one stderr
  # write, and it comes at the session's end, after claude has already exited:
  # a stderr with no reader (SIGPIPE) must cost only the notice, not claude's
  # status or the view's removal. No pending hop notice here -- say()'s own
  # SIGPIPE catch would mask the end notice's, and this test is its only guard.
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  local prof="$test_home/prof" rc=0 st=0 r w
  local -x TMPDIR="$test_home/tmp"
  mkdir -p "$prof" "$TMPDIR" && print '{}' > "$prof/.claude.json"
  printf '%s\n' '#!/bin/sh' ': > "$HOME/claude-started"' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  # A pipe whose only reader is already closed: the first write raises SIGPIPE.
  mkfifo "$test_home/err"
  exec {r}<>"$test_home/err" {w}>"$test_home/err"
  exec {r}<&-
  TMPDIR="$TMPDIR" zsh -c 'source "$1"; _ccm_run_claude "CLAUDE_CONFIG_DIR=$2" CCMORPH_PRIVATE=1 --' \
    _ "$CCMORPH_SOURCE" "$prof" >"$test_home/out" 2>&$w || st=$?
  exec {w}>&-
  local -a left=("$TMPDIR"/ccmorph-private.*(DN))
  (( ${#left} == 0 )) || { print -u2 -- "private dir left behind: $left"; rc=1 }
  (( st == 0 )) || { print -u2 -- "status $st, expected claude's 0"; rc=1 }
  [[ -e "$HOME/claude-started" ]] || { print -u2 -- 'claude did not start'; rc=1 }
  rm -rf "$test_home"
  return $rc
}
run_test test_private_session_is_removed_when_the_end_notice_hits_closed_stderr

test_private_session_is_removed_on_group_quit() {
  # Ctrl-\ sends SIGQUIT to the whole foreground group: the launcher must outlive
  # claude (which dies of it) and still remove the private dir.
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  local prof="$test_home/prof" rc=0 pid st info fifo fd crutch
  mkdir -p "$prof" && print '{}' > "$prof/.claude.json"
  printf '%s\n' '#!/bin/sh' 'printf "%s\n" "$PPID $$ $CLAUDE_CONFIG_DIR" >&3 || exit 9' 'exec sleep 30' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  zmodload zsh/zselect || { rm -rf "$test_home"; return 1; }
  local -i hang=$(( CCMORPH_TEST_HANG_TIMEOUT * 100 ))
  fifo="$test_home/started.QUIT"
  mkfifo "$fifo"
  # Opened RDWR before the fork (GH-434): neither open can block on a launcher
  # that never starts, and holding the handle across the readiness read keeps
  # a writer on the fifo, so a ready fd below can only mean claude's report,
  # never a premature EOF. Dropped before the termination wait, whose EOF means
  # every holder of the write end is gone.
  exec {crutch}<>"$fifo"
  exec {fd}<"$fifo"
  perl -e 'setpgrp(0,0); exec @ARGV' zsh -c 'source "$1"; _ccm_run_claude "CLAUDE_CONFIG_DIR=$2" CCMORPH_PRIVATE=1 --' _ "$CCMORPH_SOURCE" "$prof" 3>"$fifo" &
  pid=$!
  # No budget, a backstop: claude's report, or a launcher that never produced
  # one - dead or wedged, killed and reported either way.
  if ! _ccm_test_wait_readable $fd $hang; then
    if kill -0 $pid 2>/dev/null; then
      print -u2 -- "QUIT: no report and no exit within ${CCMORPH_TEST_HANG_TIMEOUT}s"
      kill -KILL -- -$pid 2>/dev/null
      wait $pid 2>/dev/null
    else
      wait $pid; st=$?
      print -u2 -- "QUIT: claude did not start (the launcher exited $st first)"
    fi
    rc=1
    exec {fd}<&-; exec {crutch}>&-
    rm -rf "$test_home"; return $rc
  fi
  read -r info <&$fd
  kill -QUIT -- -$pid 2>/dev/null
  exec {crutch}>&-
  # EOF means every holder of the write end is gone; the launcher's EXIT trap
  # (which removes the private dir) runs before it can exit. The shared bound
  # ends a run whose teardown hangs.
  if ! _ccm_test_wait_readable $fd $hang; then
    print -u2 -- "QUIT: the launcher still running ${CCMORPH_TEST_HANG_TIMEOUT}s after the group quit"; rc=1
    kill -KILL -- -$pid 2>/dev/null
  fi
  exec {fd}<&-
  wait $pid
  [[ ! -e "${${info#* * }:h}" ]] || { print -u2 -- "QUIT: private dir left behind"; rc=1; }
  rm -rf "$test_home"
  return $rc
}
run_test test_private_session_is_removed_on_group_quit

test_private_session_forwards_term_and_keeps_claudes_status() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  local prof="$test_home/prof" rc=0 sig pid st info cpid fifo fd crutch
  mkdir -p "$prof" && print '{}' > "$prof/.claude.json"
  # The fake claude shuts down cleanly on TERM/HUP, noting whether its config was
  # still there at that moment (the launcher must not remove it under claude).
  printf '%s\n' '#!/bin/sh' 'trap '\''test -e "$CLAUDE_CONFIG_DIR/.claude.json" && echo kept > "$SEEN"; exit 0'\'' TERM HUP' 'printf "%s\n" "$PPID $$ $CLAUDE_CONFIG_DIR" >&3 || exit 9' 'while :; do sleep 0.1; done' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  zmodload zsh/zselect || { rm -rf "$test_home"; return 1; }
  local -i hang=$(( CCMORPH_TEST_HANG_TIMEOUT * 100 ))
  for sig in TERM HUP; do
    export SEEN="$test_home/seen.$sig"
    fifo="$test_home/started.$sig"
    mkfifo "$fifo"
    # Opened RDWR before the fork (GH-434): neither open can block on a launcher
    # that never starts, and holding the handle across the readiness read keeps
    # a writer on the fifo, so a ready fd below can only mean claude's report,
    # never a premature EOF. Dropped before the termination wait, whose EOF means
    # every holder of the write end is gone: the zsh -c, its claude subshell,
    # the stub that inherited fd 3.
    exec {crutch}<>"$fifo"
    exec {fd}<"$fifo"
    zsh -c 'source "$1"; _ccm_run_claude "CLAUDE_CONFIG_DIR=$2" CCMORPH_PRIVATE=1 --' _ "$CCMORPH_SOURCE" "$prof" 3>"$fifo" &
    pid=$!
    # No budget, a backstop: claude's report, or a launcher that never produced
    # one - dead or wedged, killed and reported either way.
    if ! _ccm_test_wait_readable $fd $hang; then
      if kill -0 $pid 2>/dev/null; then
        print -u2 -- "$sig: no report and no exit within ${CCMORPH_TEST_HANG_TIMEOUT}s"
        kill -KILL $pid 2>/dev/null
        wait $pid 2>/dev/null
      else
        wait $pid; st=$?
        print -u2 -- "$sig: claude did not start (the launcher exited $st first)"
      fi
      rc=1
      exec {fd}<&-; exec {crutch}>&-
      continue
    fi
    read -r info <&$fd
    cpid=${${info#* }%% *}
    kill -$sig ${info%% *}
    exec {crutch}>&-
    # EOF arrives when every holder of the write end is gone (zsh -c, its claude
    # subshell, the stub); the shared bound ends a run whose forwarding is broken.
    if ! _ccm_test_wait_readable $fd $hang; then
      print -u2 -- "$sig: neither the launcher nor claude exited in ${CCMORPH_TEST_HANG_TIMEOUT}s"; rc=1
      kill -KILL $pid ${info%% *} $cpid 2>/dev/null   # exact pids: zsh -c, its subshell, the stub
    fi
    exec {fd}<&-
    wait $pid; st=$?
    kill -0 $cpid 2>/dev/null && { print -u2 -- "$sig: claude still running"; rc=1; kill -KILL $cpid 2>/dev/null; }
    (( st == 0 )) || { print -u2 -- "$sig: status $st, want claude's 0"; rc=1; }
    [[ -s "$SEEN" && "$(<"$SEEN")" == kept ]] || { print -u2 -- "$sig: config gone before claude exited"; rc=1; }
    [[ ! -e "${${info#* * }:h}" ]] || { print -u2 -- "$sig: private dir left behind"; rc=1; }
  done
  rm -rf "$test_home"
  return $rc
}
run_test test_private_session_forwards_term_and_keeps_claudes_status

test_private_session_keeps_exit_status_after_stop_and_continue() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  local prof="$test_home/prof" rc=0 pid st info cpid fifo fd crutch
  mkdir -p "$prof" && print '{}' > "$prof/.claude.json"
  printf '%s\n' '#!/bin/sh' 'printf "%s\n" "$PPID $$ $CLAUDE_CONFIG_DIR" >&3 || exit 9' 'sleep 1' 'exit 7' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  zmodload zsh/zselect || { rm -rf "$test_home"; return 1; }
  local -i hang=$(( CCMORPH_TEST_HANG_TIMEOUT * 100 ))
  fifo="$test_home/started.STOP"
  mkfifo "$fifo"
  # Opened RDWR before the fork (GH-434): neither open can block on a launcher
  # that never starts, and holding the handle across the readiness read keeps
  # a writer on the fifo, so a ready fd below can only mean claude's report,
  # never a premature EOF.
  exec {crutch}<>"$fifo"
  exec {fd}<"$fifo"
  zsh -c 'source "$1"; _ccm_run_claude "CLAUDE_CONFIG_DIR=$2" CCMORPH_PRIVATE=1 --' _ "$CCMORPH_SOURCE" "$prof" 3>"$fifo" &
  pid=$!
  # No budget, a backstop: claude's report, or a launcher that never produced
  # one - dead or wedged, killed and reported either way.
  if ! _ccm_test_wait_readable $fd $hang; then
    if kill -0 $pid 2>/dev/null; then
      print -u2 -- "STOP/CONT: no report and no exit within ${CCMORPH_TEST_HANG_TIMEOUT}s"
      kill -KILL $pid 2>/dev/null
      wait $pid 2>/dev/null
    else
      wait $pid; st=$?
      print -u2 -- "STOP/CONT: claude did not start (the launcher exited $st first)"
    fi
    rc=1
    exec {fd}<&-; exec {crutch}>&-
    rm -rf "$test_home"; return $rc
  fi
  read -r info <&$fd
  exec {fd}<&-
  exec {crutch}>&-
  cpid=${${info#* }%% *}
  kill -STOP $cpid; sleep 0.3; kill -CONT $cpid
  wait $pid; st=$?
  (( st == 7 )) || { print -u2 -- "STOP/CONT: status $st, want claude's 7"; rc=1; }
  [[ ! -e "${${info#* * }:h}" ]] || { print -u2 -- "STOP/CONT: private dir left behind"; rc=1; }
  rm -rf "$test_home"
  return $rc
}
run_test test_private_session_keeps_exit_status_after_stop_and_continue

test_private_session_launcher_ends_with_claude() {
  # Neither the caller's noclobber nor a private dir deleted mid-session may keep
  # the launcher from starting claude or from exiting promptly with its status.
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  local prof="$test_home/prof" rc=0 mode pid st info cpid fifo fd crutch
  mkdir -p "$prof" && print '{}' > "$prof/.claude.json"
  # The fake claude waits for $GO, then exits 6.
  printf '%s\n' '#!/bin/sh' 'printf "%s\n" "$PPID $$ $CLAUDE_CONFIG_DIR" >&3 || exit 9' 'while [ ! -e "$GO" ]; do sleep 0.1; done' 'exit 6' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  zmodload zsh/zselect || { rm -rf "$test_home"; return 1; }
  local -i hang=$(( CCMORPH_TEST_HANG_TIMEOUT * 100 ))
  for mode in noclobber deleted; do
    export GO="$test_home/go.$mode"
    fifo="$test_home/started.$mode"
    mkfifo "$fifo"
    # Opened RDWR before the fork (GH-434): neither open can block on a launcher
    # that never starts, and holding the handle across the readiness read keeps
    # a writer on the fifo, so a ready fd below can only mean claude's report,
    # never a premature EOF. Dropped before the termination wait, whose EOF means
    # every holder of the write end is gone: the zsh -c, its claude subshell,
    # the stub that inherited fd 3.
    exec {crutch}<>"$fifo"
    exec {fd}<"$fifo"
    zsh -c '[[ $3 == noclobber ]] && setopt noclobber; source "$1"; _ccm_run_claude "CLAUDE_CONFIG_DIR=$2" CCMORPH_PRIVATE=1 --' _ "$CCMORPH_SOURCE" "$prof" "$mode" 3>"$fifo" &
    pid=$!
    # No budget, a backstop: claude's report, or a launcher that never produced
    # one - dead or wedged, killed and reported either way.
    if ! _ccm_test_wait_readable $fd $hang; then
      if kill -0 $pid 2>/dev/null; then
        print -u2 -- "$mode: no report and no exit within ${CCMORPH_TEST_HANG_TIMEOUT}s"
        kill -KILL $pid 2>/dev/null
        wait $pid 2>/dev/null
      else
        wait $pid; st=$?
        print -u2 -- "$mode: claude did not start (the launcher exited $st first)"
      fi
      rc=1
      exec {fd}<&-; exec {crutch}>&-
      continue
    fi
    read -r info <&$fd
    cpid=${${info#* }%% *}
    [[ $mode == deleted ]] && rm -rf -- "${${info#* * }:h}"
    : > "$GO"
    exec {crutch}>&-
    # EOF arrives when every holder of the write end is gone - the launcher must
    # end with claude; the shared bound ends a run whose teardown hangs.
    if ! _ccm_test_wait_readable $fd $hang; then
      print -u2 -- "$mode: the launcher did not end with claude within ${CCMORPH_TEST_HANG_TIMEOUT}s"; rc=1
      kill -KILL $pid ${info%% *} $cpid 2>/dev/null   # exact pids: zsh -c, its subshell, the stub
    fi
    exec {fd}<&-
    wait $pid; st=$?
    (( st == 6 )) || { print -u2 -- "$mode: status $st, want claude's 6"; rc=1; }
    [[ ! -e "${${info#* * }:h}" ]] || { print -u2 -- "$mode: private dir left behind"; rc=1; }
  done
  rm -rf "$test_home"
  return $rc
}
run_test test_private_session_launcher_ends_with_claude

test_private_session_keeps_the_terminal_as_stdin() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  local prof="$test_home/prof" rc=0 mode
  mkdir -p "$prof" && print '{}' > "$prof/.claude.json"
  printf '%s\n' '#!/bin/sh' 'if [ -t 0 ]; then echo tty; else echo notty; fi > "$OUT"' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  # Run the launcher with a pty as stdin/stdout/stderr, as a terminal does,
  # through run_under_a_terminal, so its load-aware deadline, drain and group
  # kill apply (#421).
  for mode in private normal; do
    export OUT="$test_home/out.$mode"
    run_under_a_terminal "$test_home/pty.$mode" zsh -c 'source "$1"; _ccm_run_claude "CLAUDE_CONFIG_DIR=$2" ${3:+CCMORPH_PRIVATE=1} --' _ "$CCMORPH_SOURCE" "$prof" "${mode:#normal}"
    [[ -s "$OUT" && "$(<"$OUT")" == tty ]] || { print -u2 -- "$mode: claude's stdin is not the terminal"; rc=1; }
  done
  # A launch with stdin closed still starts claude.
  export OUT="$test_home/out.closed"
  zsh -c 'source "$1"; _ccm_run_claude "CLAUDE_CONFIG_DIR=$2" CCMORPH_PRIVATE=1 --' _ "$CCMORPH_SOURCE" "$prof" <&- 2>/dev/null
  [[ -s "$OUT" ]] || { print -u2 -- "closed stdin: claude did not start"; rc=1; }
  rm -rf "$test_home"
  return $rc
}
run_test test_private_session_keeps_the_terminal_as_stdin

test_private_session_claude_does_not_inherit_ignored_int_quit() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  local prof="$test_home/prof" rc=0 mask
  mkdir -p "$prof" && print '{}' > "$prof/.claude.json"
  # Linux-only probe: SigIgn bit 1 = INT, bit 2 = QUIT.
  printf '%s\n' '#!/bin/sh' 'sed -n "s/^SigIgn:[[:space:]]*//p" /proc/self/status' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  if [[ -r /proc/self/status ]]; then
    mask=$(_ccm_run_claude "CLAUDE_CONFIG_DIR=$prof" CCMORPH_PRIVATE=1 --)
    (( (16#${mask:-0} & 6) == 0 )) || { print -u2 -- "SigIgn=$mask: INT/QUIT ignored"; rc=1; }
  fi
  rm -rf "$test_home"
  return $rc
}
run_test test_private_session_claude_does_not_inherit_ignored_int_quit

test_private_session_forwarding_traps_precede_the_fork() {
  # A TERM between the fork and the trap swap would run the dir-removing trap
  # while claude runs, so the forwarding traps must be installed before the fork.
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  local -a body; body=("${(@f)$(functions _ccm_fork_forward)}")
  rm -rf "$test_home"
  local p_fwd='*trap*kill -TERM $_ccm_pid*' p_fork='*} *&'
  local fwd=${body[(i)$~p_fwd]} fork=${body[(i)$~p_fork]}
  (( fork <= $#body )) || { print -u2 -- "no background fork of claude"; return 1; }
  (( fwd < fork )) || { print -u2 -- "TERM forwarding trap at line $fwd, after the fork at $fork"; return 1; }
}
run_test test_private_session_forwarding_traps_precede_the_fork

test_private_session_keeps_exit_status_after_interrupt() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  local prof="$test_home/prof" rc=0 pid st info fifo fd crutch
  mkdir -p "$prof" && print '{}' > "$prof/.claude.json"
  # The fake claude survives SIGINT (as Claude Code does), then exits 0 on its own.
  printf '%s\n' '#!/bin/sh' 'trap "" INT' 'printf "%s\n" "$PPID $$ $CLAUDE_CONFIG_DIR" >&3 || exit 9' 'sleep 1' 'exit 0' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  zmodload zsh/zselect || { rm -rf "$test_home"; return 1; }
  local -i hang=$(( CCMORPH_TEST_HANG_TIMEOUT * 100 ))
  fifo="$test_home/started.INT"
  mkfifo "$fifo"
  # Opened RDWR before the fork (GH-434): neither open can block on a launcher
  # that never starts, and holding the handle across the readiness read keeps
  # a writer on the fifo, so a ready fd below can only mean claude's report,
  # never a premature EOF.
  exec {crutch}<>"$fifo"
  exec {fd}<"$fifo"
  zsh -c 'source "$1"; _ccm_run_claude "CLAUDE_CONFIG_DIR=$2" CCMORPH_PRIVATE=1 --' _ "$CCMORPH_SOURCE" "$prof" 3>"$fifo" &
  pid=$!
  # No budget, a backstop: claude's report, or a launcher that never produced
  # one - dead or wedged, killed and reported either way.
  if ! _ccm_test_wait_readable $fd $hang; then
    if kill -0 $pid 2>/dev/null; then
      print -u2 -- "INT: no report and no exit within ${CCMORPH_TEST_HANG_TIMEOUT}s"
      kill -KILL $pid 2>/dev/null
      wait $pid 2>/dev/null
    else
      wait $pid; st=$?
      print -u2 -- "INT: claude did not start (the launcher exited $st first)"
    fi
    rc=1
    exec {fd}<&-; exec {crutch}>&-
    rm -rf "$test_home"; return $rc
  fi
  read -r info <&$fd
  exec {fd}<&-
  exec {crutch}>&-
  kill -INT ${info%% *}
  wait $pid; st=$?
  (( st == 0 )) || { print -u2 -- "INT: status $st, want 0"; rc=1; }
  [[ ! -e "${${info#* * }:h}" ]] || { print -u2 -- "INT: private dir left behind"; rc=1; }
  rm -rf "$test_home"
  return $rc
}
run_test test_private_session_keeps_exit_status_after_interrupt

# GH-779: the counter and the counted code must share a process. zsh passes no
# plain functions to a `zsh -c` child (only `functions -x` exports ride the
# environment), so a `sleep` override defined in the test's shell never reaches
# the launcher and a parent-side count is structurally pinned at 0. This stub
# runs in the same child shape the launch tests use -- source, define the
# override, call it -- and writes the marker once, proving the witness can fire.
_ccm_test_sleep_witness() {
  local marker="$1"
  zsh -c 'source "$1"; marker="$2"; sleep() { print -r -- stub >> "$marker"; }; sleep 0.1' \
    _ "$CCMORPH_SOURCE" "$marker"
  [[ -s "$marker" ]] && (( $(wc -l < "$marker") == 1 ))
}

test_launcher_forwards_term_and_hup_to_claude() {
  # A foreground child defers the launcher's traps until it exits, so a TERM/HUP
  # sent to the top-level launcher pid (agent-dispatch, a user's kill) never
  # reached claude. The launcher must forward it and exit with claude's status.
  #
  # GH-398: neither wait is a deadline. A fresh zsh sourcing ccmorph.sh and
  # reaching claude is unbounded work on a loaded machine - 8.9 s of the old 10 s
  # budget at load 460, and 27-103 s launches were measured on this box - so no
  # number put here can be right as a budget. GH-434 still puts a bound on both
  # waits as a backstop: the fake adapter the launcher auto-starts inherits the
  # fifo's write end, and an adapter outliving its launcher held the pipe open
  # forever - the readiness read met no event at all and the landing batch hung
  # at zero CPU. The readiness read is bounded by CCMORPH_TEST_HANG_TIMEOUT
  # with an RDWR handle held across it, so a ready fd can only mean claude's pid
  # line, never a premature EOF; the bound fires only when the pid never came
  # (the launcher dead or wedged, killed either way). The termination wait keeps
  # waiting out the launcher's own teardown (0.5 s measured, against the whole
  # launch the readiness read above waits out).
  # GH-431 re-reported the same failure from 7ef40c5, a head that predates the
  # fix: reproduced at load 153-283, that shape lost both signals to "claude
  # did not start"; this shape passed TERM and HUP twice at load 339-353.
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  local rc=0 sig pid st cpid fifo fd crutch marker
  zmodload zsh/zselect || { rm -rf "$test_home"; return 1; }
  local -i hang=$(( CCMORPH_TEST_HANG_TIMEOUT * 100 ))
  # GH-398: the waits are events, never deadlines. The witness is written by a
  # `sleep` function inside the launcher's own `zsh -c` child, the only process
  # whose sleeps are the launcher's: a real-clock poll there must leave a line
  # and fail this test on an idle machine too, where before it could only fail
  # under load - how #398 hid. The stub proves the marker mechanism fires before
  # an empty marker is allowed to mean "no polling".
  _ccm_test_sleep_witness "$test_home/sleep-witness" || {
    print -u2 -- "GH-779: the sleep witness did not fire in a zsh -c child, so the GH-398 guard cannot fail"
    rc=1
  }
  printf '%s\n' '#!/bin/sh' 'trap '\''echo got > "$SEEN"; exit 7'\'' TERM HUP' 'printf "%s\n" "$$" >&3' 'while :; do sleep 0.1; done' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  for sig in TERM HUP; do
    export SEEN="$test_home/seen.$sig"
    fifo="$test_home/started.$sig"
    marker="$test_home/launcher-sleeps.$sig"
    mkfifo "$fifo"
    # Opened RDWR before the fork (GH-434): neither open can block on a peer
    # that never comes, and holding the handle across the readiness read keeps
    # a writer on the fifo, so a ready fd below can only mean claude's pid
    # line, never a premature EOF. Dropped before the termination wait, whose
    # EOF means every holder of the write end is gone: launcher, claude, and
    # the auto-started adapter that inherited fd 3.
    exec {crutch}<>"$fifo"
    exec {fd}<"$fifo"
    zsh -c 'source "$1"; marker="$2"; sleep() { print -r -- . >> "$marker"; }; _ccm_launch -a proxy prompt' _ "$CCMORPH_SOURCE" "$marker" 3>"$fifo" &
    pid=$!
    # No budget, a backstop: claude's pid line, or a launcher that never
    # produced one - dead or wedged, killed and reported either way.
    if ! _ccm_test_wait_readable $fd $hang; then
      if kill -0 $pid 2>/dev/null; then
        print -u2 -- "$sig: no pid line and no exit within ${CCMORPH_TEST_HANG_TIMEOUT}s"
        kill -KILL $pid 2>/dev/null
        wait $pid 2>/dev/null
      else
        wait $pid; st=$?
        print -u2 -- "$sig: claude did not start (the launcher exited $st first)"
      fi
      rc=1
      exec {fd}<&-; exec {crutch}>&-
      continue
    fi
    read -r cpid <&$fd
    kill -$sig $pid
    exec {crutch}>&-
    if ! _ccm_test_wait_readable $fd $hang; then
      print -u2 -- "$sig: neither the launcher nor claude exited in ${CCMORPH_TEST_HANG_TIMEOUT}s"; rc=1
      kill -KILL $pid 2>/dev/null
      kill -KILL $cpid 2>/dev/null
    fi
    exec {fd}<&-
    wait $pid; st=$?
    kill -0 $cpid 2>/dev/null && { print -u2 -- "$sig: claude still running after the launcher exited"; rc=1; kill -KILL $cpid 2>/dev/null; }
    [[ -s "$SEEN" ]] || { print -u2 -- "$sig: claude never got the signal"; rc=1; }
    (( st == 7 )) || { print -u2 -- "$sig: status $st, want claude's 7"; rc=1; }
    [[ ! -s "$marker" ]] || { print -u2 -- "$sig: GH-398: the launcher's wait used real-clock polling"; rc=1; }
  done
  rm -rf "$test_home"
  return $rc
}
run_test test_launcher_forwards_term_and_hup_to_claude

test_launcher_keeps_stdin_and_exit_status() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  local rc=0 st
  printf '%s\n' '#!/bin/sh' 'read -r line; echo "$line" > "$OUT"; exit 5' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  export OUT="$test_home/out"
  print hello | zsh -c 'source "$1"; _ccm_launch -a proxy prompt' _ "$CCMORPH_SOURCE"; st=$?
  [[ -s "$OUT" && "$(<"$OUT")" == hello ]] || { print -u2 -- "claude did not get the caller's stdin"; rc=1; }
  (( st == 5 )) || { print -u2 -- "status $st, want claude's 5"; rc=1; }
  rm -rf "$test_home"
  return $rc
}
run_test test_launcher_keeps_stdin_and_exit_status

test_launch_runs_claude_when_tmpdir_is_unwritable() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  local rc=0 st
  mkdir -p "$test_home/ro" && chmod 555 "$test_home/ro"
  printf '%s\n' '#!/bin/sh' 'echo ran > "$OUT"' 'exit 5' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  export OUT="$test_home/out"
  TMPDIR="$test_home/ro" zsh -c 'source "$1"; _ccm_run_claude --' _ "$CCMORPH_SOURCE" 2>/dev/null; st=$?
  [[ -s "$OUT" ]] || { print -u2 -- "claude did not start with an unwritable TMPDIR"; rc=1; }
  (( st == 5 )) || { print -u2 -- "status $st, want claude's 5"; rc=1; }
  chmod 755 "$test_home/ro"; rm -rf "$test_home"
  return $rc
}
run_test test_launch_runs_claude_when_tmpdir_is_unwritable

test_launch_keeps_claudes_niceness() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  local rc=0 mine
  printf '%s\n' '#!/bin/sh' 'ps -o ni= -p $$ | tr -d " " > "$OUT"' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  export OUT="$test_home/out"
  zsh -c 'source "$1"; ps -o ni= -p $$ | tr -d " " > "$OUT.me"; _ccm_launch -a proxy prompt' _ "$CCMORPH_SOURCE"
  mine=$(<"$OUT.me")
  [[ -s "$OUT" && "$(<"$OUT")" == "$mine" ]] || { print -u2 -- "claude nice $(<"$OUT"), launcher $mine"; rc=1; }
  rm -rf "$test_home"
  return $rc
}
run_test test_launch_keeps_claudes_niceness

test_signal_with_a_queued_hop_ends_the_launch() {
  # A TERM/HUP is the user ending the session: a hop queued before it must not
  # relaunch claude, and its relay file must not be left behind.
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  local rc=0 st pid cpid relay started crutch marker="$test_home/launcher-sleeps"
  local -i hang=$(( CCMORPH_TEST_HANG_TIMEOUT * 100 ))
  zmodload zsh/zselect || { rm -rf "$test_home"; return 1; }
  # GH-303: scheduling must not decide whether the signal contract passes.
  # GH-779: the counter and the counted code share a process - the override is
  # defined inside the launcher's `zsh -c` child below, and this stub proves it
  # writes the marker before an empty marker is allowed to mean "no polling".
  _ccm_test_sleep_witness "$test_home/sleep-witness" || {
    print -u2 -- "GH-779: the sleep witness did not fire in a zsh -c child, so the GH-303 guard cannot fail"
    rc=1
  }
  export READY="$test_home/ready"
  mkfifo "$test_home/started" "$READY.hold"
  printf '%s\n' '#!/bin/sh' 'trap "exit 9" TERM' \
    'exec 4<> "$READY.hold"' \
    'printf "profile=proxy\nsession=sess-1\n" > "$HOME/.config/ccmorph/.reswitch.$CCMORPH_RELAY_ID"' \
    'if [ -s "$READY" ]; then echo "$CCMORPH_RELAY_ID" >> "$READY"; exit 6; fi' \
    'echo "$CCMORPH_RELAY_ID" >> "$READY"' \
    'printf "%s %s\n" "$CCMORPH_RELAY_ID" "$$" >&3 || exit 6' \
    'read -r line <&4' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  # Claude publishes readiness only after its trap and queued relay exist.
  # Opened RDWR before the fork (GH-434): neither open can block on a peer
  # that never comes, and holding the handle across the readiness read keeps
  # a writer on the fifo, so a ready fd below can only mean claude's pid
  # line, never a premature EOF. Dropped before the termination wait, whose
  # EOF still means everyone holding the write end is gone.
  exec {crutch}<>"$test_home/started"
  exec {started}< "$test_home/started"
  zsh -c 'source "$1"; marker="$2"; sleep() { print -r -- . >> "$marker"; }; _ccm_launch -a proxy prompt' _ "$CCMORPH_SOURCE" "$marker" 3>"$test_home/started" 2>/dev/null &
  pid=$!
  # The hang bound as a backstop (GH-434), not a readiness deadline: the pid
  # line, or a launcher that never produced one, killed either way.
  if ! _ccm_test_wait_readable $started $hang; then
    print -u2 -- "claude's pid line never arrived within ${CCMORPH_TEST_HANG_TIMEOUT}s"
    kill -KILL $pid 2>/dev/null
    wait $pid 2>/dev/null
    exec {started}<&-; exec {crutch}>&-
    rm -rf "$test_home"
    return 1
  fi
  read -r relay cpid <&$started || { print -u2 -- "claude did not start"; rc=1; }
  kill -TERM $pid 2>/dev/null
  exec {crutch}>&-
  # Keep the original five-second termination backstop, not a readiness deadline.
  # EOF wakes immediately when launcher and child close their inherited writers.
  if ! _ccm_test_wait_readable $started 500; then
    kill -0 $pid 2>/dev/null && { print -u2 -- "launcher still running"; rc=1; kill -KILL $pid 2>/dev/null; }
    [[ -n $cpid ]] && kill -KILL $cpid 2>/dev/null
  fi
  exec {started}<&-
  wait $pid; st=$?
  (( st == 9 )) || { print -u2 -- "status $st, want claude's 9"; rc=1; }
  [[ -s "$READY" ]] && (( $(wc -l < "$READY") == 1 )) || { print -u2 -- "claude was relaunched or did not start"; rc=1; }
  [[ -n $relay && ! -e "$HOME/.config/ccmorph/.reswitch.$relay" ]] || { print -u2 -- "relay file left behind"; rc=1; }
  [[ ! -s "$marker" ]] || { print -u2 -- "GH-303: signal synchronization used real-clock polling"; rc=1; }
  rm -rf "$test_home"
  return $rc
}
run_test test_signal_with_a_queued_hop_ends_the_launch

test_private_session_runs_the_binary_not_a_shell_function() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  local prof="$test_home/prof" rc=0
  mkdir -p "$prof" && print '{}' > "$prof/.claude.json"
  printf '%s\n' '#!/bin/sh' 'echo BINARY-RAN > "$OUT"' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  export OUT="$test_home/out"
  zsh -c 'claude() { print FUNCTION-RAN > "$OUT"; }; source "$1"; _ccm_run_claude "CLAUDE_CONFIG_DIR=$2" CCMORPH_PRIVATE=1 --' _ "$CCMORPH_SOURCE" "$prof"
  [[ -s "$OUT" && "$(<"$OUT")" == BINARY-RAN ]] || { print -u2 -- "ran: $(<"$OUT")"; rc=1; }
  rm -rf "$test_home"
  return $rc
}
run_test test_private_session_runs_the_binary_not_a_shell_function

test_model_prompt_survives_run_separators() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  write_profile_context proxy claude-opus-5=1000000
  source "$CCMORPH_SOURCE"
  local rc=0 actual tab=$'\t' separator
  for separator in yes no; do
    : > "$CCMORPH_TEST_LOG"
    local -a flags=(--model mine)
    [[ "$separator" == yes ]] && flags+=(--)
    ccmorph run proxy "${flags[@]}" -p 'reply ok' || rc=1
    actual=$(<"$CCMORPH_TEST_LOG")
    assert_contains "$actual" "${tab}-p${tab}reply ok" "$separator preserves the prompt" || rc=1
    assert_not_contains "$actual" "${tab}--${tab}" "$separator consumes run's separator" || rc=1
    assert_contains "$actual" "${tab}--model${tab}mine" 'explicit model stays untouched' || rc=1
  done
  : > "$CCMORPH_TEST_LOG"
  ccmorph run proxy --model mine -- -- -p 'literal prompt' || rc=1
  actual=$(<"$CCMORPH_TEST_LOG")
  assert_contains "$actual" "${tab}--${tab}-p${tab}literal prompt" 'a second separator belongs to Claude' || rc=1
  rm -rf "$test_home"
  return $rc
}
run_test test_model_prompt_survives_run_separators



# Sourcing the library and launching must leave this shell's stderr alone: it once
# went to /dev/null for good, hiding every FAIL line and the summary (#191).
test_fork_forward_leaves_the_callers_stderr_intact() {
  local scratch out
  scratch=$(mktemp -d)
  # The child gets the real library and a clean HOME: inheriting this shell's
  # CCMORPH_LIB_DIR (a deleted scratch home of an earlier test) once made the
  # source fail, so _ccm_fork_forward never ran and the checks below passed
  # vacuously (#207). The whence line proves the function really loaded.
  out=$(zsh -c '
    export HOME="$2" CCMORPH_LIB_DIR="$3" CCMORPH_STATE_DIR="$2/.config/ccmorph"
    source "$1" || exit $?
    whence -w _ccm_fork_forward
    _ccm_fork_forward true
    print -u2 -- STDERR_SURVIVES
  ' _ "$CCMORPH_SOURCE" "$scratch" "$REPO_ROOT/lib" 2>&1)
  rm -rf "$scratch"
  assert_contains "$out" '_ccm_fork_forward: function' \
    'the library must load, or the stderr check below is vacuous' || return 1
  assert_contains "$out" 'STDERR_SURVIVES' 'stderr must survive a launch through _ccm_fork_forward'
}
run_test test_fork_forward_leaves_the_callers_stderr_intact

# #200: a runner that is itself a ccmorph-launched Claude session exports its
# credentials and tuning knobs, and they used to reach the fake claude -- the
# `claude --help` probe alone logged the live API key into failure dumps, and
# the runner's CLAUDE_CONFIG_DIR aimed that same probe at the session's real
# settings file. The canary greps its log rather than asserting on the text, so
# a failure can never echo a real credential back into the suite output.
test_env_scrub_canary() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  local rc=0
  source "$CCMORPH_SOURCE"
  ccmorph run proxy prompt || rc=1
  if command grep -qE 'leak-sentinel|leak-model|leak-advise|leak-settings' "$CCMORPH_TEST_LOG"; then
    print -u2 -- 'the runner session env reached the fake claude'
    rc=1
  fi
  rm -rf "$test_home"
  return $rc
}

test_the_runners_session_env_never_reaches_a_fixture() {
  # Re-run this suite in a child with a sentinel export for each scrubbed
  # family (ANTHROPIC_*, CLAUDE*, CCMORPH_*), filtered down to the canary
  # above: the suite-start scrub is the only thing between the runner's env
  # and that launch, so this fails if the scrub is lost or narrowed.
  #
  # CLAUDE_CONFIG_DIR carries a sentinel too, in a synthetic settings file: it
  # is the one export whose damage is not its own value but the settings.json
  # the fake claude's `--help` probe then reads and logs, so a runner file
  # whose model text collides with an assertion elsewhere in the suite dumps
  # its content into the failure output (see #200). Synthetic content only,
  # never the runner's own config.
  local out st rc=0
  local cfg; cfg=$(mktemp -d)
  print -r -- '{"model":"leak-settings-model"}' > "$cfg/settings.json"
  # The wrapper can run on any parent shard. Its child selects one test, so
  # give it a single shard rather than inheriting a shard that skips the canary.
  out=$(ANTHROPIC_API_KEY=leak-sentinel CLAUDE_CODE_SUBAGENT_MODEL=leak-model \
    CCMORPH_ADVISE=leak-advise CLAUDE_CONFIG_DIR="$cfg" \
    CCMORPH_TEST_FILTER=test_env_scrub_canary \
    CCMORPH_TEST_SHARD=0/1 CCMORPH_TEST_JOBS=1 \
    zsh "$REPO_ROOT/tests/ccmorph_test.zsh" 2>&1)
  st=$?
  rm -rf "$cfg"
  (( st == 0 )) || { print -u2 -- "the scrubbed child suite failed with status $st"; rc=1; }
  assert_contains "$out" 'PASS: test_env_scrub_canary' \
    'the canary must run and pass with sentinels in the runner env' || rc=1
  assert_not_contains "$out" 'leak-' 'no sentinel may reach the suite output' || rc=1
  return $rc
}
run_test test_env_scrub_canary
run_test test_the_runners_session_env_never_reaches_a_fixture

# GH-850: orphaning by the launcher's starter is the launch's handoff, not a
# death. `util adapter-start` exits once the adapter announces its port
# (util/hop.go: "util adapter-start exits once it is ready, so the adapter is
# reparented"), and the --parent-pid it hands on names the launcher, one of
# the double's own ancestors. The serve tail's GH-434 orphan exit read that
# handoff as a stray and ended launched doubles on their tenth pass, before
# the launcher's stop TERM arrived, so the stop record never appeared and
# test_adapter_is_stopped_when_the_session_ends failed under the gate's load.
# This starts a write_fake_adapter double the way adapter-start does: the
# parent named is this shell ($$, an ancestor), stdout on a ready file, and
# the starter leaves once the ready line is in it. The witness is the tail's
# own serve passes: a PATH sleep counts them, so clearing the tenth pass is an
# event, and every retry cap is the shared hang bound (#457).
test_the_serve_tail_serves_on_after_the_launch_handoff() {
  local test_home; test_home=$(mktemp -d)
  setup_home "$test_home"
  write_fake_adapter 'trap "exit 0" TERM INT' 'echo "PORT=45999"'
  local rc=0 serve_pid passes started=0
  mkdir -p "$test_home/servebin"
  printf '%s\n' '#!/bin/sh' 'echo x >> "$SERVE_PASS_FILE"' 'exec /bin/sleep "$@"' \
    > "$test_home/servebin/sleep"
  chmod +x "$test_home/servebin/sleep"
  passes="$test_home/passes"; : > "$passes"
  PATH="$test_home/servebin:$PATH" SERVE_PASS_FILE="$passes" \
    /bin/sh -c '"$1" gw --parent-pid "$2" >"$3" 2>/dev/null &
echo $! > "$4"
n=0
until grep -q "^PORT=" "$3" 2>/dev/null; do
  n=$((n + 1)); [ "$n" -le "$5" ] || exit 1; /bin/sleep 0.05
done' _ "$HOME/.config/ccmorph/libexec/ccmorph-adapter" "$$" "$test_home/ready.out" \
    "$test_home/serve.pid" $(( CCMORPH_TEST_HANG_TIMEOUT * 20 )) || started=1
  serve_pid=$(<"$test_home/serve.pid")
  if (( started )); then
    print -u2 -- "the double never printed its ready line"
    rc=1
  fi
  # End on either event -- eleven counted passes (past the tenth the old
  # exit fired on), or the tail leaving on its own. The retry cap is the
  # shared hang bound, 0.05s a pass; command sleep, as every wait here (#457,
  # and tests shadow sleep).
  local -i i=0
  while kill -0 "$serve_pid" 2>/dev/null && (( $(wc -l < "$passes") < 11 )); do
    (( ++i < CCMORPH_TEST_HANG_TIMEOUT * 20 )) || break
    command sleep 0.05
  done
  if ! kill -0 "$serve_pid" 2>/dev/null; then
    print -u2 -- "the serve tail left while the pid it watches was alive: GH-850 again"
    rc=1
  elif (( $(wc -l < "$passes") < 11 )); then
    print -u2 -- "the serve tail stopped counting serve passes"
    rc=1
  fi
  # And it leaves when the launcher stops it, which is the half the launch's
  # stopped-when-the-session-ends test reads from its trap.
  kill -TERM "$serve_pid" 2>/dev/null
  local -i j=0
  while kill -0 "$serve_pid" 2>/dev/null; do
    (( ++j < CCMORPH_TEST_HANG_TIMEOUT * 10 )) || {
      print -u2 -- "the serve tail ignored the launcher TERM"; rc=1; break
    }
    command sleep 0.1
  done
  kill -KILL "$serve_pid" 2>/dev/null
  rm -rf "$test_home"
  return $rc
}
run_test test_the_serve_tail_serves_on_after_the_launch_handoff

# GH-434, the shape GH-850 keeps: a double whose --parent-pid names a live
# stranger, not one of its ancestors, is claimed by no launcher, and no
# launcher holds its stop. With that pid never dying, only the serve tail's
# tenth-pass orphan exit ends it -- and it must, before anything waits on the
# output it inherited: GH-434's readiness read sat at zero CPU waiting for an
# EOF such an orphan never let go of, and the suite hung. The old pin of this
# let the double inherit the suite's stdout, so its shape varied with how the
# suite was invoked; here the inherited output is an explicit pipe read by a
# `cat` whose exit is the EOF the real reader waited for. Both witnesses are
# capped by the shared hang bound (#457): a wait that cannot reach teardown
# is the very bug, so it must not outlive the bound either.
test_the_serve_tail_leaves_a_double_no_launcher_claimed() {
  local test_home; test_home=$(mktemp -d)
  local rc=0 serve_pid bystander reader
  mkfifo "$test_home/hold"
  command cat "$test_home/hold" > "$test_home/held.out" & reader=$!
  /bin/sleep 300 & bystander=$!
  /bin/sh -c 'sh "$1" gw --parent-pid "$2" >"$4" 2>/dev/null &
echo $! > "$3"' _ "$SCRIPT_DIR/fake_adapter_serve.sh" "$bystander" \
    "$test_home/serve.pid" "$test_home/hold" 2>/dev/null
  serve_pid=$(<"$test_home/serve.pid")
  # The starter is gone the moment the record lands, so the orphan is the
  # pipe's last writer: cat's exit is the EOF, and the tail's own death is
  # the cleanup-without-TERM GH-434 needed. The cap is the shared hang bound,
  # 0.1s a pass (#457).
  local -i i=0
  while kill -0 "$reader" 2>/dev/null || kill -0 "$serve_pid" 2>/dev/null; do
    (( ++i < CCMORPH_TEST_HANG_TIMEOUT * 10 )) || break
    command sleep 0.1
  done
  if kill -0 "$reader" 2>/dev/null || kill -0 "$serve_pid" 2>/dev/null; then
    print -u2 -- "the orphan no launcher claimed held the inherited output past the bound: GH-434 again"
    rc=1
  fi
  kill -KILL "$serve_pid" "$reader" "$bystander" 2>/dev/null
  wait "$reader" "$bystander" 2>/dev/null
  rm -rf "$test_home"
  return $rc
}
run_test test_the_serve_tail_leaves_a_double_no_launcher_claimed

# GH-434 with the other output shape: the orphan of a starter that sent its
# stdout to a regular file -- the shape the launcher uses too -- named a live
# bystander, not an ancestor, so no launcher holds its stop and it must leave
# on its own. The cap is the shared hang bound, 0.1s a pass (#457).
test_the_serve_tail_leaves_an_unclaimed_double_writing_to_a_file() {
  local test_home; test_home=$(mktemp -d)
  local rc=0 serve_pid bystander
  /bin/sleep 300 & bystander=$!
  /bin/sh -c 'sh "$1" gw --parent-pid "$2" >"$4" 2>/dev/null &
echo $! > "$3"' _ "$SCRIPT_DIR/fake_adapter_serve.sh" "$bystander" \
    "$test_home/serve.pid" "$test_home/out" 2>/dev/null
  serve_pid=$(<"$test_home/serve.pid")
  local -i i=0
  while kill -0 "$serve_pid" 2>/dev/null; do
    (( ++i < CCMORPH_TEST_HANG_TIMEOUT * 10 )) || break
    command sleep 0.1
  done
  if kill -0 "$serve_pid" 2>/dev/null; then
    print -u2 -- "the unclaimed orphan writing to a file served past the bound: GH-434 again"
    rc=1
  fi
  kill -KILL "$serve_pid" "$bystander" 2>/dev/null
  wait "$bystander" 2>/dev/null
  rm -rf "$test_home"
  return $rc
}
run_test test_the_serve_tail_leaves_an_unclaimed_double_writing_to_a_file

# GH-434, the other half: the readiness read itself. The launcher's fd 3 is
# the fifo claude publishes its pid on, and the adapter the launcher
# auto-starts inherits that write end, so a read with no bound can meet no
# event at all -- an adapter outliving its launcher held the pipe open and
# the shard sat at zero CPU in the landing batch. Every test that opens the
# launcher's fifo must open it through an RDWR handle (so the open cannot
# block on a launcher that never starts) and put a bounded wait -- a zselect
# or the _ccm_test_wait_readable slices -- before the read (so waiting for
# the pid line is hang-bounded, not eventless).
test_the_launcher_fifo_reads_are_bounded() {
  local self="$REPO_ROOT/tests/ccmorph_test.zsh" rc=0
  # Counted, not merely found: a third launcher fifo must extend this list,
  # not slip past it.
  local -a sites=(test_private_session_is_removed_when_terminated \
                  test_private_session_is_removed_on_group_quit \
                  test_private_session_forwards_term_and_keeps_claudes_status \
                  test_private_session_keeps_exit_status_after_stop_and_continue \
                  test_private_session_launcher_ends_with_claude \
                  test_private_session_keeps_exit_status_after_interrupt \
                  test_launcher_forwards_term_and_hup_to_claude \
                  test_signal_with_a_queued_hop_ends_the_launch)
  local launchers=$(( $(grep -c -- '3>''"' "$self") ))
  (( launchers == $#sites )) || {
    print -u2 -- "FAIL: $launchers launcher fifo opens for $#sites bounded sites"
    rc=1
  }
  local site body first_read first_guard
  for site in "${sites[@]}"; do
    body=$(sed -n "/^${site}()/,/^run_test ${site}/p" "$self")
    [[ -n "$body" ]] || { print -u2 -- "FAIL: $site not found in the suite"; rc=1; continue }
    grep -q -- 'exec {crutch}<>"' <<<"$body" || {
      print -u2 -- "FAIL: $site opens the launcher fifo without an RDWR handle"
      rc=1
    }
    grep -q -- 'exec {crutch}>&-' <<<"$body" || {
      print -u2 -- "FAIL: $site never drops its RDWR handle, so no EOF could reach the termination wait"
      rc=1
    }
    first_read=$(grep -nE -- 'read -r (cpid|relay cpid|info) <&' <<<"$body" | head -1 | cut -d: -f1)
    first_guard=$(grep -nE -- '(zselect -r|_ccm_test_wait_readable)' <<<"$body" | head -1 | cut -d: -f1)
    [[ -n "$first_read" && -n "$first_guard" && "$first_guard" -lt "$first_read" ]] || {
      print -u2 -- "FAIL: $site reads the launcher fifo before any zselect bound"
      rc=1
    }
  done
  return $rc
}
run_test test_the_launcher_fifo_reads_are_bounded

# GH-434: nothing failed a test that leaked a child -- the leak only showed up
# as copies of this suite stuck at zero CPU long after the landing batch that
# started them was killed. The canary is a test that deliberately leaks one;
# the wrapper asserts the suite failed that test and that no child outlived it.
test_leak_canary() {
  # CCMORPH_TEST_LEAK_CANARY names the pidfile a leaked child writes; without
  # it this is an ordinary passing test, so the suite's own run costs nothing.
  [[ -n "${CCMORPH_TEST_LEAK_CANARY:-}" ]] || return 0
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  # The leaker ignores every catchable signal: a stray TERM landing on it once
  # emptied the sweep's nets mid-canary and this test passed vacuously, with
  # nothing in the output to say why. With the traps set only the sweep's KILL
  # escalation can end it, so the child the sweep is judged on is one nothing
  # else can take away.
  local armed="$test_home/armed"
  printf '%s\n' '#!/bin/sh' \
    "trap '' TERM HUP INT" \
    ": > '$armed'" \
    'while :; do /bin/sleep 0.2; done' > "$HOME/bin/leaker"
  chmod +x "$HOME/bin/leaker"
  # Disowned with its output thrown away, the way the adapter is started: a
  # child the suite will not clean up on exit, which is the leak class that
  # stranded the landing batch.  The redirect matters twice: a leaked child
  # must not hold this suite's stdout pipe, or the run that wraps us in a
  # command substitution would hang on our open descriptor.
  "$HOME/bin/leaker" >/dev/null 2>&1 &!
  local pid=$!
  print -r -- $pid > "${CCMORPH_TEST_LEAK_CANARY:?}"
  # Wait until the traps are provably armed rather than sleeping a fixed
  # interval and hoping: under fleet load a fresh sh can take arbitrarily
  # long to reach its second line, and the self-test TERM below would then
  # kill an unarmed leaker and fail the suite for nothing. The marker also
  # proves the script itself is open, so the home can go away while the child
  # runs, the way a real leaked adapter outlives the test home that started it.
  local -i i=0
  while [[ ! -e $armed ]]; do
    (( ++i < 200 )) || {
      print -u2 -- "the leaked child $pid never armed its traps; the canary is broken, not the sweep"
      kill -KILL "$pid" 2>/dev/null
      rm -rf "$test_home"
      return 1
    }
    command sleep 0.05
  done
  rm -rf "$test_home"
  # Prove the leaker is beyond any stray signal's reach before judging the
  # sweep on catching it: TERM it ourselves and demand it survive. With the
  # traps armed only the sweep's KILL escalation can end it -- a stray TERM
  # once killed an unarmed leaker mid-canary, both sweep nets saw nothing,
  # and this test passed vacuously, failing a landing batch for nothing. A
  # child that dies here breaks the canary's premise, not the sweep, so say
  # which one gave out. The sweep skips dead children and zombies by design;
  # a zombie is a dead child that has not been waited for yet.
  kill -TERM "$pid" 2>/dev/null
  command sleep 0.2
  if ! kill -0 "$pid" 2>/dev/null ||
     [[ "$(ps -o stat= -p "$pid" 2>/dev/null)" == Z* ]]; then
    print -u2 -- "the leaked child $pid did not survive a TERM the canary sent it; the canary is broken, not the sweep"
    return 1
  fi
  return 0
}

# GH-949: the old sweep convicted a leftover that was still on its way out --
# 3 x 0.2 s of fixed grace lost to a saturated scheduler, and whichever test
# happened to be sweeping went red with no assertion of its own. This canary
# leaves a child that walks away only after that window; the wrapper asserts
# the suite kept the test green and said nothing about a leak. Without
# CCMORPH_TEST_SLOW_CANARY it is an ordinary passing test, so the suite's own
# run costs nothing.
test_slow_leak_canary() {
  # CCMORPH_TEST_SLOW_CANARY names the pidfile the canary's child writes. The
  # wrapper checks it: a fork that never happened would leave both the old and
  # the new sweep quiet, and this regression would pass vacuously.
  [[ -n "${CCMORPH_TEST_SLOW_CANARY:-}" ]] || return 0
  command sleep 0.8 >/dev/null 2>&1 &!
  local pid=$!
  kill -0 $pid 2>/dev/null || {
    print -u2 -- "the slow canary's child $pid did not start; the canary is broken, not the sweep"
    return 1
  }
  print -r -- $pid > "${CCMORPH_TEST_SLOW_CANARY:?}"
}

test_a_leftover_that_leaves_after_the_old_grace_does_not_fail_its_test() {
  local out st rc=0
  local marker; marker=$(mktemp -d)
  out=$(CCMORPH_TEST_SLOW_CANARY="$marker/child.pid" \
    CCMORPH_TEST_FILTER=test_slow_leak_canary \
    CCMORPH_TEST_SHARD=0/1 CCMORPH_TEST_JOBS=1 \
    zsh "$REPO_ROOT/tests/ccmorph_test.zsh" 2>&1)
  st=$?
  [[ -s "$marker/child.pid" ]] || {
    print -u2 -- 'the slow canary never proved its child started'
    rc=1
  }
  (( st == 0 )) || {
    print -u2 -- "a leftover that left on its own failed its test (status $st)"
    rc=1
  }
  assert_contains "$out" 'PASS: test_slow_leak_canary' \
    'the slow canary must run and pass' || rc=1
  assert_not_contains "$out" 'outlived its test' \
    'a child that leaves on its own must not be called a leak' || rc=1
  rm -rf "$marker"
  return $rc
}

test_a_test_that_leaks_a_child_is_failed_and_reaped() {
  local out st rc=0 pid
  local marker; marker=$(mktemp -d)
  # The leaker never leaves, so the sweep's patience is spent in full before
  # its verdict: hand this nested suite a short hang bound (the only budget
  # the patience reads) instead of the 120 s a healthy process gets (#949).
  # env, not a VAR=value prefix: the suite makes this variable readonly, and
  # zsh refuses a prefix assignment to a readonly parameter.
  out=$(env CCMORPH_TEST_LEAK_CANARY="$marker/leaker.pid" \
    CCMORPH_TEST_HANG_TIMEOUT=2 \
    CCMORPH_TEST_FILTER=test_leak_canary \
    CCMORPH_TEST_SHARD=0/1 CCMORPH_TEST_JOBS=1 \
    zsh "$REPO_ROOT/tests/ccmorph_test.zsh" 2>&1)
  st=$?
  (( st != 0 )) || { print -u2 -- 'the canary passed: a leaked child did not fail its test'; rc=1 }
  assert_contains "$out" 'FAIL: test_leak_canary' \
    'the canary must run and fail' || rc=1
  assert_contains "$out" 'outlived its test' \
    'the sweep itself must catch the leaked child' || rc=1
  pid=$(<"$marker/leaker.pid" 2>/dev/null)
  if [[ -n "$pid" ]] && kill -0 "$pid" 2>/dev/null; then
    print -u2 -- "the leaked child $pid outlived the suite"
    kill -KILL "$pid" 2>/dev/null
    rc=1
  fi
  rm -rf "$marker"
  return $rc
}
# GH-949: the sweep's verdict must be the children's own exit, not a count of
# fixed sleeps. The collector is the seam between "is it still alive?" and
# "convict?": the canaries above exercise real process listing, while these
# two drift the event itself deterministically, so the old window and the new
# patience are judged without waiting on a busy host's clock.
test_the_sweep_waits_for_a_leftover_past_the_old_grace() {
  # The leftover is alive on every collect through the sixth poll -- past the
  # old 3 x 0.2 s window, whose fourth look still saw it and convicted -- and
  # gone on the seventh. The sweep must let it leave and print no leak line.
  # The reported pid is this test's own child, so a regression that convicts
  # can only ever signal a process the test started.
  local out rc=0 victim
  command sleep 30 & victim=$!
  out=$(
    typeset -i calls=0
    _ccm_test_collect_leaks() {
      (( ++calls ))
      if (( calls <= 6 )); then
        _ccm_test_leaked=($victim)
        _ccm_test_kids=()
      else
        # The child leaves on its own at the seventh look: kill it there so
        # the sweep's own liveness check sees the same exit the fake reports.
        kill -KILL $victim 2>/dev/null
        _ccm_test_leaked=()
        _ccm_test_kids=()
      fi
    }
    _ccm_test_sweep_homes 1 2>&1
  )
  (( $? == 0 )) || {
    print -u2 -- "the sweep convicted a leftover that left on its own: ${(qqq)out}"
    rc=1
  }
  assert_not_contains "$out" 'outlived its test' \
    'a leftover still on its way out must not be called a leak' || rc=1
  kill -KILL $victim 2>/dev/null
  wait $victim 2>/dev/null
  return $rc
}

test_the_sweep_convicts_a_leftover_past_its_patience() {
  # A child that genuinely ignores cleanup is still caught: the leftover is
  # alive past a shortened patience -- the verdict path is the one a loaded
  # host runs, only the bound is smaller -- and dies on the sweep's TERM.
  # `victim`, not `pid`: the sweep locates its own `pid` and zsh's dynamic
  # scope would hand that empty local to the fake collector.
  local out rc=0 victim
  command sleep 30 & victim=$!
  out=$(
    typeset -i calls=0
    _ccm_test_sweep_patience=2
    _ccm_test_collect_leaks() {
      (( ++calls ))
      if (( calls <= 3 )); then
        _ccm_test_leaked=($victim)
        _ccm_test_kids=()
      else
        _ccm_test_leaked=()
        _ccm_test_kids=()
      fi
    }
    _ccm_test_sweep_homes 1 2>&1
  )
  (( $? != 0 )) || {
    print -u2 -- 'a leftover that outlived the patience was not convicted'
    rc=1
  }
  assert_contains "$out" 'outlived its test' \
    'a leftover that survives the patience must still be called a leak' || rc=1
  kill -KILL $victim 2>/dev/null
  wait $victim 2>/dev/null
  return $rc
}

# GH-949 landing refusal: a launcher that returns can orphan a child whose
# argv carries no home. The old short window caught it while the launcher was
# still visible; the longer wait must remember the tree and keep the child
# until it leaves or takes the cleanup path, not read the launcher's exit as
# success.
test_the_sweep_tracks_a_descendant_after_its_launcher_exits() {
  local work log rc=0 leaf launcher
  work=$(mktemp -d)
  log="$work/verdict"
  mkfifo "$work/hold" || { rm -rf "$work"; return 1; }
  # The launcher ignores TERM, writes its child's pid, and leaves after two
  # seconds -- after the sweep has seen and walked it, well inside the
  # patience. The child is a plain sleep with no home in its argv, so only
  # the remembered tree can convict it once it is reparented. The sweep runs
  # first: waiting for the leaf file is another process, and on a sandboxed
  # host a spawn costs it more of the launcher's life than the launcher has.
  zsh -f -c '
    trap "" TERM
    exec 3<> "$1/hold"
    command sleep 30 &
    print -r -- $! > "$1/leaf"
    read -t 2 -u 3 unused
  ' child "$work" >/dev/null 2>&1 &
  launcher=$!
  local -i saved=$_ccm_test_sweep_patience
  _ccm_test_sweep_patience=40
  if _ccm_test_sweep_homes $(( _ccm_test_homes_mark + 1 )) 2>"$log"; then
    print -u2 -- 'a descendant left behind by its launcher was not convicted'
    rc=1
  fi
  _ccm_test_sweep_patience=$saved
  local -i i=0
  while [[ ! -s "$work/leaf" ]]; do
    (( ++i < 200 )) || {
      print -u2 -- 'the launcher never wrote its child pid; the canary is broken, not the sweep'
      kill -KILL $launcher 2>/dev/null
      rm -rf "$work"
      return 1
    }
    command sleep 0.01
  done
  leaf=$(<"$work/leaf")
  assert_contains "$(<"$log")" 'outlived its test' \
    'a remembered descendant must still print the leak line' || rc=1
  if kill -0 $leaf 2>/dev/null &&
     [[ "$(ps -o stat= -p $leaf 2>/dev/null)" != Z* ]]; then
    print -u2 -- "the orphaned descendant $leaf outlived the sweep"
    rc=1
  fi
  kill -KILL $leaf $launcher 2>/dev/null
  wait $launcher 2>/dev/null
  rm -rf "$work"
  return $rc
}

# GH-949 landing refusal, the other half: a remembered descendant that leaves
# on its own after its launcher does is still on its way out, not a leak.
test_the_sweep_forgives_a_tracked_descendant_that_leaves_on_its_own() {
  local work log rc=0 leaf launcher
  work=$(mktemp -d)
  log="$work/verdict"
  mkfifo "$work/hold" || { rm -rf "$work"; return 1; }
  # The launcher leaves after two seconds; its child outlives it by a second
  # and then goes on its own -- both inside the patience, so the sweep must
  # end green and print nothing about a leak. The sweep runs first, as above.
  zsh -f -c '
    trap "" TERM
    exec 3<> "$1/hold"
    command sleep 3 &
    print -r -- $! > "$1/leaf"
    read -t 2 -u 3 unused
  ' child "$work" >/dev/null 2>&1 &
  launcher=$!
  local -i saved=$_ccm_test_sweep_patience
  _ccm_test_sweep_patience=40
  if ! _ccm_test_sweep_homes $(( _ccm_test_homes_mark + 1 )) 2>"$log"; then
    print -u2 -- 'a tracked descendant that left on its own was convicted'
    rc=1
  fi
  _ccm_test_sweep_patience=$saved
  local -i i=0
  while [[ ! -s "$work/leaf" ]]; do
    (( ++i < 200 )) || {
      print -u2 -- 'the launcher never wrote its child pid; the canary is broken, not the sweep'
      kill -KILL $launcher 2>/dev/null
      rm -rf "$work"
      return 1
    }
    command sleep 0.01
  done
  leaf=$(<"$work/leaf")
  assert_not_contains "$(<"$log")" 'outlived its test' \
    'a remembered descendant still on its way out must not be called a leak' || rc=1
  if kill -0 $leaf 2>/dev/null &&
     [[ "$(ps -o stat= -p $leaf 2>/dev/null)" != Z* ]]; then
    print -u2 -- "the tracked descendant $leaf was still alive when the sweep gave up on it"
    rc=1
  fi
  kill -KILL $leaf $launcher 2>/dev/null
  wait $launcher 2>/dev/null
  rm -rf "$work"
  return $rc
}

run_test test_slow_leak_canary
run_test test_the_sweep_waits_for_a_leftover_past_the_old_grace
run_test test_the_sweep_convicts_a_leftover_past_its_patience
run_test test_the_sweep_tracks_a_descendant_after_its_launcher_exits
run_test test_the_sweep_forgives_a_tracked_descendant_that_leaves_on_its_own
run_test test_a_leftover_that_leaves_after_the_old_grace_does_not_fail_its_test
run_test test_leak_canary
run_test test_a_test_that_leaks_a_child_is_failed_and_reaped

test_profile_history_is_shared_and_a_real_dir_merges() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  local rc=0 dir="$HOME/.config/ccmorph/profiles/proxy"
  mkdir -p "$HOME/.claude/projects/p" "$dir/projects/p"
  print -r -- old > "$HOME/.claude/projects/p/native.jsonl"
  print -r -- mine > "$dir/projects/p/own.jsonl"
  _ccm_read proxy && _ccm_setup_dir proxy || rc=1
  unset _ccm
  # The profile's own history merges into the shared store; nothing is lost.
  [[ -L "$dir/projects" ]] || { print -u2 'profile history must link to the shared store'; rc=1; }
  [[ "$(<"$HOME/.claude/projects/p/native.jsonl")" == old ]] || { print -u2 'native history must survive'; rc=1; }
  [[ "$(<"$HOME/.claude/projects/p/own.jsonl")" == mine ]] || { print -u2 'profile history must merge into the store'; rc=1; }
  _ccm_dir_ok proxy || { print -u2 'a merged profile must pass the fast path'; rc=1; }
  rm -rf "$test_home"
  return $rc
}

test_removing_a_profile_keeps_its_history_resumable() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  local rc=0 dir="$HOME/.config/ccmorph/profiles/gone"
  mkdir -p "$dir/projects/p/s-1/subagents"
  print -r -- kept > "$dir/projects/p/s-1.jsonl"
  print -r -- sub > "$dir/projects/p/s-1/subagents/a.jsonl"
  _ccm_remove_profile_dir gone || rc=1
  [[ ! -e "$dir" ]] || { print -u2 'the profile dir must be removed'; rc=1; }
  [[ "$(<"$HOME/.claude/projects/p/s-1.jsonl")" == kept && -f "$HOME/.claude/projects/p/s-1/subagents/a.jsonl" ]] ||
    { print -u2 'its history must move to native history, not be deleted'; rc=1; }
  rm -rf "$test_home"
  return $rc
}

test_removing_profiles_never_loses_a_carried_transcript() {
  # Review of #464: A owns S, B carried it; rm B then rm A must leave S whole.
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  local rc=0 P="$HOME/.config/ccmorph/profiles"
  mkdir -p "$P/a/projects/p" "$P/b/projects"
  print -r -- story > "$P/a/projects/p/S.jsonl"
  _ccm_carry_session S "$P/b/projects" || rc=1
  _ccm_remove_profile_dir b || rc=1
  _ccm_remove_profile_dir a || rc=1
  [[ -f "$HOME/.claude/projects/p/S.jsonl" && ! -L "$HOME/.claude/projects/p/S.jsonl" &&
     "$(<"$HOME/.claude/projects/p/S.jsonl")" == story ]] ||
    { print -u2 'the transcript must end up as a real file in native history'; rc=1; }
  # GH-466: a no-profile resume carries a session into NATIVE history, so the
  # sidecar dir arrives as a link on the parent of its files' destinations. rm
  # must not mistake that for a collision and keep the profile forever.
  mkdir -p "$P/d/projects/p/T/subagents"
  print -r -- tail > "$P/d/projects/p/T.jsonl"
  print -r -- sub > "$P/d/projects/p/T/subagents/x.jsonl"
  _ccm_carry_session T "$HOME/.claude/projects" || rc=1
  _ccm_remove_profile_dir d || rc=1
  [[ -f "$HOME/.claude/projects/p/T.jsonl" && ! -L "$HOME/.claude/projects/p/T.jsonl" &&
     "$(<"$HOME/.claude/projects/p/T.jsonl")" == tail &&
     -f "$HOME/.claude/projects/p/T/subagents/x.jsonl" && ! -L "$HOME/.claude/projects/p/T" &&
     "$(<"$HOME/.claude/projects/p/T/subagents/x.jsonl")" == sub ]] ||
    { print -u2 'a session carried into native history must not block rm or lose its sidecar'; rc=1; }
  # A real collision keeps the profile instead of deleting its copy.
  mkdir -p "$P/c/projects/p" && print -r -- other > "$P/c/projects/p/S.jsonl"
  _ccm_remove_profile_dir c 2>/dev/null && { print -u2 'a colliding history must keep the profile'; rc=1; }
  [[ "$(<"$P/c/projects/p/S.jsonl")" == other ]] || rc=1
  # #177: transcripts parked beside projects — the merge kept them because the
  # store already held a divergent same-name file — exist nowhere else, so rm
  # must move them to native history like any other, and a colliding park
  # keeps the profile the same way.
  mkdir -p "$P/e/projects.premigration.1.1/p"
  print -r -- park-free > "$P/e/projects.premigration.1.1/p/S2.jsonl"
  _ccm_remove_profile_dir e || rc=1
  [[ "$(<"$HOME/.claude/projects/p/S2.jsonl")" == park-free ]] ||
    { print -u2 'a parked transcript must move to native history, not be deleted'; rc=1; }
  mkdir -p "$P/f/projects.premigration.1.1/p"
  print -r -- park-collide > "$P/f/projects.premigration.1.1/p/S.jsonl"
  _ccm_remove_profile_dir f 2>/dev/null && { print -u2 'a colliding park must keep the profile'; rc=1; }
  [[ "$(<"$P/f/projects.premigration.1.1/p/S.jsonl")" == park-collide ]] ||
    { print -u2 'the colliding park must survive the refused rm'; rc=1; }
  rm -rf "$test_home"
  return $rc
}

test_removing_a_profile_under_a_glob_named_home_keeps_parked_transcripts() {
  # #185: the park rescue globbed the unquoted profile path. A state or home
  # path holding `[` made the pattern malformed, the error was dropped, and
  # os.RemoveAll then deleted the parked transcripts that exist nowhere else.
  local base; base=$(mktemp -d)
  local test_home="$base/h[x"; mkdir -p "$test_home"; setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  local rc=0 P="$HOME/.config/ccmorph/profiles"
  mkdir -p "$P/e/projects.premigration.1.1/p"
  print -r -- park-free > "$P/e/projects.premigration.1.1/p/S2.jsonl"
  _ccm_remove_profile_dir e || rc=1
  [[ "$(<"$HOME/.claude/projects/p/S2.jsonl")" == park-free ]] ||
    { print -u2 'a parked transcript under a glob-named home must move to native history, not vanish'; rc=1; }
  [[ ! -e "$P/e" ]] ||
    { print -u2 'a rescued profile must still be removed'; rc=1; }
  rm -rf "$base"
  return $rc
}

test_native_resume_carries_into_native_history_even_inside_a_profile() {
  # Review of #464: a no-profile launch runs claude on ~/.claude whatever
  # CLAUDE_CONFIG_DIR the calling shell has.
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  local rc=0 P="$HOME/.config/ccmorph/profiles"
  mkdir -p "$P/c/projects/p"
  print -r -- t > "$P/c/projects/p/T.jsonl"
  printf '%s\n' '#!/bin/sh' 'test -f "$HOME/.claude/projects/p/T.jsonl" && echo FOUND >> "$CCMORPH_TEST_LOG"' > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  CLAUDE_CONFIG_DIR="$P/c" _ccm_launch --resume T >/dev/null 2>&1
  [[ -f "$CCMORPH_TEST_LOG" && "$(<"$CCMORPH_TEST_LOG")" == *FOUND* ]] ||
    { print -u2 'a native resume must find the session in native history'; rc=1; }
  rm -rf "$test_home"
  return $rc
}

test_hop_carries_the_one_session_into_the_target_history() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  printf '%s\n' 'type=proxy' 'base_url=http://target.invalid' 'api_key=target-key' 'model=target-model' \
    > "$HOME/.config/ccmorph/target.conf"
  printf '%s\n' '#!/bin/sh' 'printf 200' > "$HOME/bin/curl"
  chmod +x "$HOME/bin/curl"
  # The record a session's first message writes: the identity a resume needs
  # (#288). A bare line would start a new conversation instead of carrying this
  # one. Handed to the stub through the environment, so the assertion below
  # checks the very literal that was seeded.
  local record='{"type":"user","sessionId":"hop-session","uuid":"seed-1","timestamp":"2026-01-01T00:00:00.000Z","isSidechain":false,"message":{"role":"user","content":"first"}}'
  export CCMORPH_TEST_RECORD="$record"
  # First run (proxy) writes the session and asks for a hop; the second (target)
  # appends to whatever its own history holds under that id.
  printf '%s\n' \
    '#!/bin/sh' \
    'h="$CLAUDE_CONFIG_DIR/projects/p"' \
    'if [ ! -f "$HOME/relay-triggered" ]; then' \
    '  : > "$HOME/relay-triggered"' \
    '  mkdir -p "$h/hop-session/subagents"' \
    '  printf "%s\n" "$CCMORPH_TEST_RECORD" > "$h/hop-session.jsonl"' \
    '  printf "profile=target\nsession=hop-session\n" > "$HOME/.config/ccmorph/.reswitch.$CCMORPH_RELAY_ID"' \
    'elif [ -f "$h/hop-session.jsonl" ]; then echo second >> "$h/hop-session.jsonl"' \
    'else echo MISSING >> "$CCMORPH_TEST_LOG"; fi' \
    > "$HOME/bin/claude"
  chmod +x "$HOME/bin/claude"
  source "$CCMORPH_SOURCE"
  local rc=0 store="$HOME/.claude/projects/p"
  ccmorph run proxy >/dev/null 2>&1 || { print -u2 'the hop must succeed'; rc=1; }
  unset CCMORPH_TEST_RECORD
  # History is shared, so both profiles write the one transcript in the store:
  # the seeded record, then the line the target appended -- the whole file,
  # exactly, so no extra or repeated line slips through.
  [[ -f "$store/hop-session.jsonl" && ! -L "$store/hop-session.jsonl" ]] || { print -u2 'the transcript must live in the shared store'; rc=1; }
  local expected="$record"$'\n'second
  local actual="$(<"$store/hop-session.jsonl")"
  [[ "$actual" == "$expected" ]] || {
    print -u2 -- "the target must resume the one transcript and append its line\n  expected: ${(qqq)expected}\n  actual: ${(qqq)actual}"
    rc=1
  }
  [[ -d "$store/hop-session/subagents" ]] || { print -u2 'the sidecar dir must stay with the transcript'; rc=1; }
  [[ ! -f "$CCMORPH_TEST_LOG" || "$(<"$CCMORPH_TEST_LOG")" != *MISSING* ]] || rc=1
  rm -rf "$test_home"
  return $rc
}

test_resume_by_id_reaches_another_profiles_session() {
  local test_home; test_home=$(mktemp -d); setup_home "$test_home"
  source "$CCMORPH_SOURCE"
  local rc=0 other="$HOME/.config/ccmorph/profiles/other/projects/p"
  mkdir -p "$other"
  printf '%s\n' '{"type":"assistant","isSidechain":false,"message":{"role":"assistant","model":"m1","content":[]}}' > "$other/sid-1.jsonl"
  _ccm_resume_model sid-1 && [[ "$REPLY" == m1 ]] || { print -u2 'a session in any profile history must be found'; rc=1; }
  _ccm_carry_session sid-1 "$HOME/.claude/projects" || rc=1
  [[ "$HOME/.claude/projects/p/sid-1.jsonl" -ef "$other/sid-1.jsonl" ]] || { print -u2 'resume must link the session in'; rc=1; }
  _ccm_carry_session '../x' "$HOME/.claude/projects" && { print -u2 'a non-id must be refused'; rc=1; }
  _ccm_carry_session nowhere "$HOME/.claude/projects" && rc=1
  rm -rf "$test_home"
  return $rc
}
run_test test_profile_history_is_shared_and_a_real_dir_merges
run_test test_removing_a_profile_keeps_its_history_resumable
run_test test_removing_profiles_never_loses_a_carried_transcript
run_test test_removing_a_profile_under_a_glob_named_home_keeps_parked_transcripts
run_test test_native_resume_carries_into_native_history_even_inside_a_profile
run_test test_hop_carries_the_one_session_into_the_target_history
run_test test_resume_by_id_reaches_another_profiles_session

# Launched only from the terminal test below: a native subscription profile.
test_a_sub_profile_launch_for_the_terminal_check() {
  local test_home
  test_home=$(mktemp -d)
  setup_home "$test_home"
  fake_claude_help
  printf '%s\n' 'type=sub' 'email=test@example.invalid' 'model=sub-model' \
    > "$HOME/.config/ccmorph/subwith.conf"
  source "$CCMORPH_SOURCE"
  _ccm_setup_dir() { return 0; }
  _ccm_repair_projects_link() { return 0; }
  local rc=0
  _ccm_launch -a subwith -p x || rc=1
  rm -rf "$test_home"
  return $rc
}

# A subscription profile has no gateway, so a terminal launch must not claim one
# is ready (it did for every profile).
test_a_sub_profile_never_announces_a_gateway_on_a_terminal() {
  local test_home rc=0
  test_home=$(mktemp -d)
  local out="$test_home/terminal.log"
  python3 -c 'import os, pty; m, s = pty.openpty(); os.close(m); os.close(s)' 2>/dev/null || {
    print -u2 -- 'note: no pty here; skipping the terminal-only check'
    rm -rf "$test_home"; return 0
  }
  run_under_a_terminal "$out" env \
    CCMORPH_TEST_FILTER=test_a_sub_profile_launch_for_the_terminal_check \
    CCMORPH_TEST_SHARD=0/1 CCMORPH_TEST_JOBS=1 zsh "$SCRIPT_DIR/ccmorph_test.zsh" || rc=1
  assert_contains "$(<"$out")" 'All 1 tests passed' \
    'the sub-profile launch must complete under a terminal' || rc=1
  assert_not_contains "$(<"$out")" 'Gateway ready' \
    'a subscription profile must not announce a gateway' || rc=1
  rm -rf "$test_home"
  return $rc
}
run_test test_a_sub_profile_launch_for_the_terminal_check
run_test test_a_sub_profile_never_announces_a_gateway_on_a_terminal

# libexec/ccmorph-core is build output, so a fresh worktree or checkout has
# none, and the suite entered there used to fail through every launch test's
# 120 s backstop: a healthy 40 s suite became six minutes of failing waits with
# nothing naming the missing piece. The door check must refuse the run instead.
# The fixture is a copy of the tree with the core removed -- a bare checkout --
# so sibling shards keep theirs. The filter matches no test: with the door check
# broken, the child would run zero tests and exit 0, failing this regression
# rather than crawling through the six minutes it exists to prevent.
test_the_suite_refuses_a_checkout_without_the_compiled_core() {
  local rc=0 out st bare
  bare="$(mktemp -d)/repo"
  # A worktree's .git is a file, so this copies the sources only.
  cp -R "$REPO_ROOT" "$bare"
  rm -f "$bare/libexec/ccmorph-core"
  out=$(CCMORPH_TEST_FILTER=no_such_test CCMORPH_TEST_SHARD=0/1 \
    zsh "$bare/tests/ccmorph_test.zsh" 2>&1)
  st=$?
  rm -rf "$bare:h"
  (( st != 0 )) || { print -u2 -- 'the bare-checkout run exited 0'; rc=1 }
  assert_contains "$out" \
    "no libexec/ccmorph-core: a checkout has none until 'make shim' builds it" \
    'a checkout without the compiled core must be refused at the door' || rc=1
  assert_not_contains "$out" 'PASS: ' \
    'no test may run once the core is missing' || rc=1
  return $rc
}
run_test test_the_suite_refuses_a_checkout_without_the_compiled_core

# The env-key lists moved into the Go core with #130, and a guard was added so
# an empty answer fails the suite before any test iterates zero keys. It ran
# inside an anonymous function, so its `return 1` only left that function:
# sourcing continued, the arrays stayed empty, and a core that answered nothing
# left the suite green (#141). The run must refuse at the door. The fixture is a
# copy of the tree whose core answers `_env_keys` with nothing -- the simulated
# empty list -- so sibling shards keep the real core. The filter matches no
# test: with the door broken, the child would run zero tests and exit 0, which
# is the green this regression exists to catch.
test_the_suite_refuses_an_empty_env_key_list() {
  local rc=0 out st repo src_out src_st
  repo="$(mktemp -d)/repo"
  # A worktree's .git is a file, so this copies the sources only.
  cp -R "$REPO_ROOT" "$repo"
  printf '%s\n' '#!/bin/sh' 'exit 0' > "$repo/libexec/ccmorph-core"
  chmod +x "$repo/libexec/ccmorph-core"
  out=$(CCMORPH_TEST_FILTER=no_such_test CCMORPH_TEST_SHARD=0/1 \
    zsh "$repo/tests/ccmorph_test.zsh" 2>&1)
  st=$?
  # The same refusal one layer in: a shell that sources the test vocabulary
  # against that core (no cached keys -- the direct-sourcing case) fails the
  # source, rather than defining an empty one and continuing.
  src_out=$(env -u CCMORPH_LIB_DIR HOME="$repo" zsh -fc \
    'unset -m "_CCM_TEST_KEYS_*"; source "$0/tests/core_lib.zsh" && print CONTINUED' "$repo" 2>&1)
  src_st=$?
  rm -rf "$repo:h"
  (( st != 0 )) || { print -u2 -- 'the empty-list run exited 0'; rc=1 }
  assert_contains "$out" "env-key list 'tuning' is empty" \
    'an empty env-key list must be refused at the door' || rc=1
  assert_not_contains "$out" 'PASS: ' \
    'no test may run once the env-key list is empty' || rc=1
  (( src_st != 0 )) || { print -u2 -- 'the vocabulary source continued on an empty list'; rc=1 }
  assert_contains "$src_out" "env-key list 'tuning' is empty" \
    'the guard must name the empty list it refuses' || rc=1
  assert_not_contains "$src_out" 'CONTINUED' \
    'the source must stop at the guard, not define an empty vocabulary' || rc=1
  return $rc
}
run_test test_the_suite_refuses_an_empty_env_key_list

# A TMPDIR scoped with a plain local is invisible to exec'd children: zsh
# exports only -x'd locals, so the launch's adapter and stub fell back to the
# machine /tmp — and on a host with a read-only /tmp every launch test died in
# mktemp, alone and at the base, for any change (#1102; it blocked #1082's
# landing evidence across several rounds). The door check above refuses such a
# line. Use an automatic worker that owns no copy of a matched test (#614):
# it runs zero tests and exits 0 unless a door guard refuses the run. A typo'd
# filter would exit 1 on its own and mask the guard's exit status.
test_the_suite_refuses_an_unexported_tmpdir_local() {
  local rc=0 out st repo
  local -x CCMORPH_TEST_FILTER=test_the_launcher_fifo_reads_are_bounded
  local -x CCMORPH_TEST_SHARD=1/2 CCMORPH_TEST_SHARD_AUTO=1 CCMORPH_TEST_JOBS=1
  repo="$(mktemp -d)/repo"
  # A worktree's .git is a file, so this copies the sources only.
  cp -R "$REPO_ROOT" "$repo"
  out=$(zsh "$repo/tests/ccmorph_test.zsh" 2>&1) || {
    print -ru2 -- "the unmodified fixture must exit 0: $out"
    rm -rf "$repo:h"
    return 1
  }
  assert_not_contains "$out" 'PASS: ' \
    'the automatic worker must own no copy of the matched test' || rc=1
  sed 's/^[[:space:]]*local -x TMPDIR=/  local TMPDIR=/' \
    "$repo/tests/ccmorph_test.zsh" > "$repo/.t2" && mv "$repo/.t2" "$repo/tests/ccmorph_test.zsh"
  grep -cEq '^[[:space:]]*local[[:space:]]+TMPDIR=' "$repo/tests/ccmorph_test.zsh" || {
    print -u2 -- 'the fixture holds no bare local statement to refuse: the mutation did not land'
    rm -rf "$repo:h"
    return 1
  }
  out=$(zsh "$repo/tests/ccmorph_test.zsh" 2>&1)
  st=$?
  rm -rf "$repo:h"
  (( st == 1 )) || { print -u2 -- "the TMPDIR guard must exit 1, got $st"; rc=1 }
  assert_contains "$out" "use 'local -x TMPDIR='" \
    'an unexported TMPDIR local must be refused at the door, naming the fix' || rc=1
  assert_not_contains "$out" 'PASS: ' \
    'no test may run once a local TMPDIR is unexported' || rc=1
  return $rc
}
run_test test_the_suite_refuses_an_unexported_tmpdir_local

# GH-614: a filter or shard that matched no test ended the run exactly like a
# green one -- nothing printed, exit 0 -- so the documented per-iteration unit
# (.github/CONTRIBUTING.md) read as a pass for a typo'd, renamed or deleted
# test name. The refusal must name the offending value, and it must cover
# every zero-test selection an operator asked for: a filter matching nothing
# anywhere, and any explicitly-requested shard that selects no test -- not
# just a degenerate numerator, since 999999/1000000 also runs nothing. The
# dispatcher's own workers are exempt from the shard arm only: INTENT.md
# promise 4 runs CCMORPH_TEST_FILTER=hop across every shard, and most workers
# legitimately own no hop test -- refused, that Check turns red. The children
# select one test at most, so this stays a few source passes, not a second
# suite; each clears CCMORPH_TEST_SHARD_AUTO so its result does not depend on
# whether the pin itself runs inside a dispatcher worker.
test_the_suite_refuses_a_selection_that_matched_no_test() {
  local rc=0 out st
  out=$(CCMORPH_TEST_FILTER=gh614_no_such_test CCMORPH_TEST_SHARD=0/1 \
    CCMORPH_TEST_SHARD_AUTO= zsh "$SCRIPT_DIR/ccmorph_test.zsh" 2>&1)
  st=$?
  (( st != 0 )) || { print -u2 -- 'the zero-test filtered run exited 0'; rc=1 }
  assert_contains "$out" 'gh614_no_such_test' \
    'the refusal must name the filter value that matched no test' || rc=1
  # The shard arm: an explicit shard selecting no test in this file, yet
  # used to exit 0. 999999/1000000 is a well-formed expression whose class
  # this file cannot fill -- exactly the miss a typed shard number is.
  out=$(CCMORPH_TEST_SHARD=999999/1000000 CCMORPH_TEST_SHARD_AUTO= \
    zsh "$SCRIPT_DIR/ccmorph_test.zsh" 2>&1)
  st=$?
  (( st != 0 )) || { print -u2 -- 'the never-selecting shard exited 0'; rc=1 }
  assert_contains "$out" "CCMORPH_TEST_SHARD='999999/1000000'" \
    'the refusal must name the shard value that selects no test' || rc=1
  # The green arm: a dispatcher worker that holds no copy of a matched test.
  # AUTO=1 says the fan-out, not an operator, asked for this shard.
  out=$(CCMORPH_TEST_FILTER=test_the_launcher_fifo_reads_are_bounded \
    CCMORPH_TEST_SHARD=1/2 CCMORPH_TEST_SHARD_AUTO=1 \
    zsh "$SCRIPT_DIR/ccmorph_test.zsh" 2>&1)
  st=$?
  (( st == 0 )) || { print -u2 -- 'a dispatcher worker holding no copy of a matched test failed'; rc=1 }
  assert_not_contains "$out" 'not a green run' \
    'an empty auto worker for a matched filter must stay green' || rc=1
  return $rc
}
run_test test_the_suite_refuses_a_selection_that_matched_no_test

if (( tests_failed > 0 )); then
  print -u2 -- "$tests_failed of $tests_run tests failed"
  exit 1
fi

# GH-614: a selection that matched nothing used to end exactly like a green
# run -- nothing printed, exit 0 -- so the documented per-iteration unit
# (.github/CONTRIBUTING.md) laundered a typo'd, renamed or deleted test name
# into a pass. Refuse, naming the value. The two arms share tests_run == 0 but
# not a cause: the filter matched no name in the file -- a typo'd name is a
# typo in every process, dispatcher workers included -- or the operator asked
# for a shard that selects no test here, whatever the expression (999999/1000000
# runs nothing just as 1/1 does). Only the shard arm spares the dispatcher's
# own workers (CCMORPH_TEST_SHARD_AUTO, set at the fan-out above): an empty
# shard is a product of the fan-out, and every filtered parallel run --
# INTENT.md promise 4's CCMORPH_TEST_FILTER=hop -- has workers with nothing of
# theirs to run. The unfiltered zero-test exit 0 is left alone: that is the
# door checks' own regression signal, not a missed test.
if (( tests_run == 0 )); then
  if [[ -n "${CCMORPH_TEST_FILTER:-}" ]] && (( _ccm_test_filter_hits == 0 )); then
    print -u2 -- "no test matched CCMORPH_TEST_FILTER='$CCMORPH_TEST_FILTER' — a typo'd, renamed or deleted test name is not a green run"
    exit 1
  elif [[ -n "${CCMORPH_TEST_SHARD:-}" ]] && [[ -z "${CCMORPH_TEST_SHARD_AUTO:-}" ]]; then
    print -u2 -- "CCMORPH_TEST_SHARD='$CCMORPH_TEST_SHARD' selected no test to run — this is not a green run"
    exit 1
  fi
fi

(( tests_run == 0 )) || print -- "All $tests_run tests passed"

