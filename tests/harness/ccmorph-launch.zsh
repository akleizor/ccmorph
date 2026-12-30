# The launch and its relaunch loop live in ccmorph-core (package cli). This
# shell hands it its paths and the run's state, and runs it as a child that
# TERM and HUP reach: `kill <launcher pid>` names this shell, not the core.
# Run <command...> as a child this shell waits on, and forward TERM and HUP to it.
# A foreground child defers the caller's own traps until it exits, so a signal sent
# to the launcher (agent-dispatch, a user's kill) never reached claude. Returns the
# child's exit status.
# The forwarding traps go in before the fork: a signal that lands before the pid is
# known is held in _ccm_sig, and the child exits on it unless the pid gets it below.
# Without job control zsh gives an async job /dev/null for stdin and ignored
# INT/QUIT, so the terminal comes in on a saved fd and the child restores default
# dispositions first. no_monitor keeps claude in this process group (job control
# would give it its own and stop it with SIGTTIN when the library is sourced in an
# interactive shell); it is scoped to this function. The caller's options leak in
# (noclobber breaks `{fd}` redirections), so emulate zsh resets them.
_ccm_fork_forward() {
  emulate -L zsh
  setopt no_monitor no_bg_nice   # bg_nice would run claude at nice +5
  _ccm_forwarded_sig=0
  local _ccm_pid=0 _ccm_sig=0 _ccm_in _ccm_err _ccm_errf
  trap '_ccm_forwarded_sig=15; _ccm_sig=15; (( _ccm_pid )) && kill -TERM $_ccm_pid 2>/dev/null && _ccm_sig=0' TERM
  trap '_ccm_forwarded_sig=1; _ccm_sig=1; (( _ccm_pid )) && kill -HUP $_ccm_pid 2>/dev/null && _ccm_sig=0' HUP
  { exec {_ccm_in}<&0 } 2>/dev/null || _ccm_in=   # stdin closed: nothing to hand on
  # No place for the wait loop's scratch file (unwritable $TMPDIR): run claude in
  # the foreground as before, without forwarding, rather than not at all.
  if ! _ccm_errf=$(command mktemp "${TMPDIR:-/tmp}/ccmorph-wait.XXXXXX" 2>/dev/null) ||
     ! { exec {_ccm_err}<>"$_ccm_errf" } 2>/dev/null; then   # a bare `exec ... 2>/dev/null` would silence this shell's stderr for good
    [[ -n $_ccm_errf ]] && command rm -f -- "$_ccm_errf"
    [[ -n $_ccm_in ]] && exec {_ccm_in}<&-
    ( "$@" )
    return $?
  fi
  command rm -f -- "$_ccm_errf"
  {
    trap - EXIT TERM HUP INT QUIT
    (( _ccm_sig )) && exit $(( 128 + _ccm_sig ))
    [[ -n $_ccm_in ]] && exec <&$_ccm_in {_ccm_in}<&-
    exec {_ccm_err}<&-
    "$@"
    exit $?
  } &
  _ccm_pid=$!
  [[ -n $_ccm_in ]] && exec {_ccm_in}<&-
  (( _ccm_sig )) && kill -$_ccm_sig $_ccm_pid 2>/dev/null
  # wait returns early when a trap runs, and zsh files each stop and continue
  # of the child as a status of its own ahead of the exit status. So read statuses
  # until wait reports the pid is no longer this shell's child (its only stderr
  # output): the last one is the child's exit status. stderr goes to a descriptor
  # opened (and its file unlinked) before the fork, so nothing on disk can break
  # the loop, and once the child is gone the loop is bounded whatever wait says.
  local _ccm_st=0 _ccm_r _ccm_n=0
  local -a _ccm_sz
  zmodload -F zsh/stat b:zstat 2>/dev/null
  while :; do
    wait $_ccm_pid 2>&$_ccm_err; _ccm_r=$?
    zstat -A _ccm_sz +size -f $_ccm_err 2>/dev/null && (( _ccm_sz[1] )) && break
    _ccm_st=$_ccm_r
    kill -0 $_ccm_pid 2>/dev/null || (( ++_ccm_n < 1000 )) || break
  done
  exec {_ccm_err}<&-
  return $_ccm_st
}

# The core's own view of this shell: its paths and the run's state,
# plus the host's prelaunch opt-in, which local.sh may set without `export`.
_ccm_core_env() {
  reply=(
    _CCMORPH_DIR="$_CCMORPH_DIR"
    _CCMORPH_LIB_DIR="$_CCMORPH_LIB_DIR"
    _CCMORPH_LIBEXEC_DIR="$_CCMORPH_LIBEXEC_DIR"
    _CCMORPH_PROFILE_DIRS="$_CCMORPH_PROFILE_DIRS"
    _CCMORPH_CONTEXT_POLICY="$_CCMORPH_CONTEXT_POLICY"
    _CCMORPH_LOG="${_CCMORPH_LOG:-}"
    _CCMORPH_LAUNCHER_PID=$$
    _CCMORPH_VERSION="${_CCMORPH_VERSION:-}"
    _CCMORPH_NOTICE="${_ccm_pending_cache_notice:-}"
    _CCMORPH_LAUNCH_PROFILE="${_CCMORPH_LAUNCH_PROFILE:-}"
    _CCMORPH_INTERACTIVE="${_CCMORPH_INTERACTIVE:-0}"
    _CCMORPH_NATIVE_ARGS="${_CCMORPH_NATIVE_ARGS:-}"
    CCMORPH_SUBCOMMAND_LAUNCH="${CCMORPH_SUBCOMMAND_LAUNCH:-0}"
    ${CCMORPH_PRELAUNCH:+"CCMORPH_PRELAUNCH=$CCMORPH_PRELAUNCH"}
  )
}

# The install's own `ccmorph` command: bin/ccmorph beside libexec, or the core
# with the `ccmorph` word a fixture's wrapper passes through — either way the
# front door that reads local.sh, never the core's bare first-word dispatch.
_ccm_cmd() {
  local c="${_CCMORPH_LIBEXEC_DIR:h}/bin/ccmorph"
  if [[ -x $c ]]; then
    reply=("$c")
  else
    reply=("$_CCMORPH_LIBEXEC_DIR/ccmorph-core" ccmorph)
  fi
}

# Run ccmorph with this shell's view of the run.
_ccm_core() {
  local -a reply
  _ccm_core_env
  export "${reply[@]}"
  _ccm_cmd
  "${reply[@]}" "$@"
}

_ccm_launch_prod() {
  local -a reply
  _ccm_core_env
  exec env "${reply[@]}" "$_CCMORPH_LIBEXEC_DIR/ccmorph-core" launch "$@"
}

_ccm_launch() { _ccm_fork_forward _ccm_launch_prod "$@"; }

# Stages always use the source checkout's harness, even when a fixture points
# production commands at a separate install. Refresh once before the suite
# fans out; stage calls and shards inherit the successful build for this root.
_ccm_ensure_test_core() {
  local root="${1:A}"
  if [[ -f "$root/Makefile" && -d "$root/cmd/ccmorph-core" ]]; then
    if [[ "${_CCM_TEST_CORE_BUILT_ROOT:-}" == "$root" && -x "$root/libexec/ccmorph-test-core" ]]; then
      return 0
    fi
    if [[ -x "$root/libexec/ccmorph-test-core" ]] &&
       [[ -z "$(command find "$root" \( -name .git -o -name dist -o -name libexec \) -prune -o \( -name '*.go' -o -name 'go.mod' -o -name 'go.sum' -o -name 'Makefile' -o -path '*/util/bridge/antigravity_catalog.json' \) -newer "$root/libexec/ccmorph-test-core" -print -quit 2>/dev/null)" ]]; then
      export _CCM_TEST_CORE_BUILT_ROOT="$root"
      return 0
    fi
    command make -C "$root" test-harness >/dev/null || return
    export _CCM_TEST_CORE_BUILT_ROOT="$root"
  else
    [[ -x "$root/libexec/ccmorph-test-core" ]]
  fi
}

_ccm_stage_core() {
  _ccm_ensure_test_core "$_CCMORPH_ROOT" || return
  local -a reply
  _ccm_core_env
  exec env "${reply[@]}" "$_CCMORPH_ROOT/libexec/ccmorph-test-core" launch "$@"
}

# Compatibility for the credential log-mode fixture's stage call.
_ccm_launch_core() { _ccm_stage_core "$@"; }

_ccm_main_exec() {
  local -a reply
  _ccm_core_env
  export "${reply[@]}"
  _ccm_cmd
  exec "${reply[@]}" "$@"
}

# One stage of the launch each, for callers that need only that stage: Claude Code
# through the session setup with TERM/HUP forwarded, and the gateway picker projection.
_ccm_run_claude() { _ccm_fork_forward _ccm_stage_core --run-claude "$@"; }
_ccm_project_picker() { ( _ccm_stage_core --project-picker "$@" ); }

# The `ccmorph` command, for callers that source this library.
ccmorph() {
  emulate -L zsh
  # Shell snapshots can retain this public function without its private library.
  # The executable already owns loading and path resolution; do not duplicate it.
  if (( ! $+functions[_ccm_core] )) || [[ -z "${_CCMORPH_DIR:-}" ]]; then
    command ccmorph "$@"
    return $?
  fi
  # Every verb runs in the core. A launch runs through the fork-and-forward, so
  # `kill <this shell>` still reaches the session.
  if [[ "${1:-}" == run ]]; then
    _ccm_fork_forward _ccm_main_exec "$@"
    return $?
  fi
  local before="" rc
  [[ "${1:-}" == rm && -f "$_CCMORPH_DIR/active" && ! -L "$_CCMORPH_DIR/active" ]] && before=$(<"$_CCMORPH_DIR/active")
  _ccm_core "$@"
  rc=$?
  # A new sign-in, or a removed default, must not keep this shell's old token.
  (( rc == 0 )) && [[ "${1:-}" == add || ( "${1:-}" == rm && -n "$before" && "$before" == "${2:-}" ) ]] &&
    unset CLAUDE_CODE_OAUTH_TOKEN
  return $rc
}

# Completion marker, and the last line of the shipped library. The sourcing
# tests clear it beforehand and assert it afterward, so its presence proves
# THIS source reached the end — the guarantee the one-line alias retired in
# #613 existed to feed. Nothing in the product reads it.
_CCMORPH_LAUNCH_SOURCED=1
