# The worker's cleanup owner: the scratch-home registry, the process discovery
# and sweep, and the cancellation path. Two readers:
#
#   - tests/ccmorph_test.zsh sources this file at its worker-only setup site
#     (after the shard fan-out, before any test runs). That file keeps the
#     zselect backstop and installs the traps; every function name and
#     registry variable here is exactly the one it always used.
#   - the cancellation handler execs this file directly, on the worker's own
#     pid, from a fresh interpreter -- see the direct-execution entry at the
#     bottom of the file and GH-1186's note inside _ccm_test_sweep_on_signal.

# GH-434: a test's children must not outlive it. The landing batch found copies
# of this suite stranded at zero CPU long after the batch that started them was
# killed: a test had left a child behind (a fake adapter still holding its
# home's fifo open), and nothing failed the test for it. Every home setup_home
# builds is remembered here, and after each test the homes it built are swept:
# a process still carrying one in its argv after the test function returned has
# outlived the test, so the test fails and the child is reaped -- TERM first,
# the fakes exit on it, KILL for whatever ignores it. The shards are separate
# processes, so each keeps its own registry. The launcher in the launch tests
# carries no home in its argv, so the sweep also takes this shell's direct
# children, and when it reaps one it takes that child's whole pid tree: the
# launcher's own children can hide their argv from pgrep entirely.
typeset -ga _ccm_test_homes=()
typeset -gi _ccm_test_homes_mark=0
typeset -gi _ccm_test_homes_exiting=0
typeset -ga _ccm_test_leaked=()
typeset -ga _ccm_test_kids=()
typeset -g _ccm_test_stub_pid=""
typeset -g _ccm_test_stub_dir=""
# EPOCHREALTIME for the sweep's cap; the suite's header loads this too, and
# the sweep is also run on its own from a source slice.
zmodload zsh/datetime 2>/dev/null
# How long, in tenths of a second, the sweep lets a test's leftovers leave on
# their own before calling them leaks. A launch's background sizing pass is a
# cold zsh plus the core, and a scheduler under gate load can hold it far past
# the few tenths a quiet machine needed; a fixed 0.6 s window convicted it and
# failed whichever test happened to be sweeping. The suite's hang
# detector is the only budget a healthy run may use -- a backstop far above
# any healthy duration, never a deadline -- and a test proving the verdict
# path shortens this rather than spending it.
typeset -gi _ccm_test_sweep_patience=$(( ${CCMORPH_TEST_HANG_TIMEOUT:-120} * 10 ))
# The exit and signal sweeps only reap, never judge a test, so they keep a
# short grace: a landing batch's KILL must not land mid-sweep before the
# sweep has TERMed what the killed test left, or a killed run strands copies.
typeset -gi _ccm_test_sweep_exit_grace=6
# How long (seconds) TERM gets before KILL. A count of sleeps stretches with
# each look, exactly as the verdict's did, and a TERM-ignoring child under a
# slow look would hold the suite far past this budget.
typeset -gi _ccm_test_sweep_kill_grace="${CCMORPH_TEST_SWEEP_KILL_GRACE:-4}"
# The stat field ps reports, or the same field from /proc when a sandbox
# denies process tools: a zombie holds nothing open, and the sweep must be
# able to say so even where ps is not answerable.
_ccm_test_pid_state() {
  local pid=$1 state
  state=$(ps -o stat= -p $pid 2>/dev/null)
  if [[ -z $state && -r /proc/$pid/stat ]]; then
    state=$(</proc/$pid/stat 2>/dev/null) || return 0
    state=${state##*) }
    state=${state%% *}
  fi
  print -r -- $state
}

# The command behind a pid, for the leak line: ps when it answers, else the
# kernel's own cmdline.
_ccm_test_pid_command() {
  local pid=$1 out
  out=$(ps -o command= -p $pid 2>/dev/null)
  if [[ -z $out && -r /proc/$pid/cmdline ]]; then
    out=$(</proc/$pid/cmdline 2>/dev/null)
    out=${out//$'\0'/ }
  fi
  print -r -- ${out% }
}

# The pids still alive and not zombies: a remembered descendant keeps the
# sweep's wait alive the same way a visible child does, and a zombie a test
# forgot to wait for holds nothing open. A pid is dropped only when it is
# provably gone: a sandbox can refuse kill to a reparented child that /proc
# still names.
_ccm_test_pids_alive() {
  (( $# )) || return 0
  local pid st
  local -a cand=()
  for pid in "$@"; do
    if kill -0 $pid 2>/dev/null || [[ -e /proc/$pid ]]; then
      cand+=($pid)
    fi
  done
  (( $#cand )) || return 0
  local -A states=()
  local -a words=()
  local line
  for line in ${(f)"$(ps -o pid=,stat= -p ${(j:,:)cand} 2>/dev/null)"}; do
    words=(${=line})
    (( $#words >= 2 )) || continue
    states[${words[1]}]=${words[2]}
  done
  for pid in $cand; do
    st=${states[$pid]:-}
    if [[ -z $st && -r /proc/$pid/stat ]]; then
      st=$(</proc/$pid/stat 2>/dev/null) || st=""
      st=${st##*) }
      st=${st%% *}
    fi
    [[ $st != Z* ]] || continue
    print -r -- $pid
  done
}

# The children of pid: pgrep when it answers, else the kernel's own list.
_ccm_test_children_of() {
  local pid=$1 raw c
  local -i pgrep_rc=0
  local -a kids
  raw=$(pgrep -P $pid 2>/dev/null) || pgrep_rc=$?
  for c in ${(f)raw}; do
    [[ $c == <-> ]] && kids+=($c)
  done
  # pgrep exits 0 (matched) or 1 (zero children): either is an authoritative answer;
  # only >1 means pgrep failed or was blocked by a sandbox.
  if (( pgrep_rc <= 1 )); then
    (( $#kids )) && print -rl -- $kids
    return 0
  fi
  if (( ! $#kids )) && [[ -r /proc/$pid/task/$pid/children ]]; then
    raw=$(</proc/$pid/task/$pid/children 2>/dev/null)
    for c in ${=raw}; do
      [[ $c == <-> ]] && kids+=($c)
    done
  fi
  # Last resort: the ppid field of every /proc/<pid>/stat. A sandbox can hide
  # the task/children file while the plain stat stays readable.
  if (( ! $#kids )) && [[ -d /proc ]]; then
    local d rest
    for d in /proc/[0-9]*(N); do
      [[ -r $d/stat ]] || continue
      rest=$(<$d/stat 2>/dev/null) || continue
      rest=${rest##*) }
      [[ ${${rest#* }%% *} == $pid ]] && kids+=(${d:t})
    done
  fi
  # macOS: ps and pgrep are not answerable in a sandbox, but libproc's
  # per-process bsdinfo still answers, so the ppid scan runs there too.
  if (( ! $#kids )) && [[ ! -d /proc ]] && command -v python3 >/dev/null 2>&1; then
    raw=$(python3 -I -c 'import ctypes, sys
try:
    libproc = ctypes.CDLL("/usr/lib/libproc.dylib")
    buf = (ctypes.c_int * 8192)()
    n = libproc.proc_listpids(1, 0, ctypes.byref(buf), ctypes.sizeof(buf))
    want = int(sys.argv[1])
    out = []
    for i in range(max(0, n) // 4):
        pid = buf[i]
        info = ctypes.create_string_buffer(136)
        if libproc.proc_pidinfo(pid, 3, 0, info, 136) > 0 and ctypes.c_uint32.from_buffer(info, 16).value == want:
            out.append(pid)
    print("\n".join(str(x) for x in out))
except Exception:
    pass' $pid 2>/dev/null)
    for c in ${(f)raw}; do
      [[ $c == <-> ]] && kids+=($c)
    done
  fi
  (( $#kids )) && print -rl -- $kids
}

_ccm_test_descendants_of() {
  local p c depth raw
  local -i pgrep_rc=0
  local -a frontier=("$@") found next
  for (( depth = 0; depth < 8 && $#frontier; depth++ )); do
    next=()
    pgrep_rc=0
    raw=$(pgrep -P ${(j:,:)frontier} 2>/dev/null) || pgrep_rc=$?
    if (( pgrep_rc <= 1 )); then
      for c in ${(f)raw}; do
        [[ $c == <-> ]] || continue
        found+=($c)
        next+=($c)
      done
    else
      for p in $frontier; do
        for c in ${(f)"$(_ccm_test_children_of $p)"}; do
          [[ -n $c ]] || continue
          found+=($c)
          next+=($c)
        done
      done
    fi
    frontier=($next)
  done
  (( $#found )) && print -rl -- $found
}

# One libproc look that returns the whole tree below the given pids. On a
# host that denies pgrep and ps a launcher can leave before a second look
# walks its children, so the first look has to bring them back.
_ccm_test_closure_of() {
  python3 -I -c 'import ctypes, sys
try:
    libproc = ctypes.CDLL("/usr/lib/libproc.dylib")
    buf = (ctypes.c_int * 8192)()
    n = libproc.proc_listpids(1, 0, ctypes.byref(buf), ctypes.sizeof(buf))
    kids = {}
    for i in range(max(0, n) // 4):
        pid = buf[i]
        info = ctypes.create_string_buffer(136)
        if libproc.proc_pidinfo(pid, 3, 0, info, 136) > 0:
            kids.setdefault(ctypes.c_uint32.from_buffer(info, 16).value, []).append(pid)
    roots = [int(a) for a in sys.argv[1:]]
    seen, out, frontier = set(), [], list(roots)
    while frontier:
        nxt = []
        for root in frontier:
            for c in kids.get(root, []):
                if c not in seen and c not in roots:
                    seen.add(c)
                    out.append(c)
                    nxt.append(c)
        frontier = nxt
    print("\n".join(str(x) for x in out))
except Exception:
    pass' "$@" 2>/dev/null
}

# True where pgrep cannot answer (the macOS sandbox): ps and /proc are gone
# too, so only libproc's own listing can show a tree. Answered once per
# shell: the probe is a process, and a spawn here costs the sweep a tenth or
# more of the launcher's life.
typeset -gi _ccm_test_toolblind_cached=-1
_ccm_test_toolblind() {
  if (( _ccm_test_toolblind_cached < 0 )); then
    local rc=0
    pgrep -P $1 >/dev/null 2>&1 || rc=$?
    if [[ ! -d /proc ]] && (( rc > 1 )) && command -v python3 >/dev/null 2>&1; then
      typeset -gi _ccm_test_toolblind_cached=1
    else
      typeset -gi _ccm_test_toolblind_cached=0
    fi
  fi
  (( _ccm_test_toolblind_cached ))
}

# Set _ccm_test_leaked (processes carrying one of the homes from $1 on in
# their argv) and _ccm_test_kids (this shell's live direct children).
_ccm_test_collect_leaks() {
  local from=$1 i pid
  local -a raw
  _ccm_test_leaked=()
  _ccm_test_kids=()
  if (( from <= $#_ccm_test_homes )); then
    local -a pats=()
    local esc
    for (( i = from; i <= $#_ccm_test_homes; i++ )); do
      esc=${_ccm_test_homes[i]}
      esc=${esc//\\/\\\\}
      esc=${esc//./\\.}
      esc=${esc//\[/\\[}
      esc=${esc//\]/\\]}
      esc=${esc//\(/\\(}
      esc=${esc//\)/\\)}
      esc=${esc//\*/\\*}
      esc=${esc//+/\\+}
      esc=${esc//\?/\\?}
      esc=${esc//\{/\\{}
      esc=${esc//\}/\\}}
      esc=${esc//\^/\\^}
      esc=${esc//\$/\\$}
      esc=${esc//\|/\\|}
      pats+=("$esc")
    done
    local pat
    if (( $#pats == 1 )); then
      pat=${pats[1]}
    else
      pat="(${(j:|:)pats})"
    fi
    # A registered home can name a process the sweep runs inside: the
    # cancellation replacement (GH-1186) carries every home in its argv, so
    # its own command line answers to its own look. The sweep must never reap
    # itself -- the worker whose children it owns dies with it -- so this
    # shell's pid is not a leak, whoever's home its argv happens to spell.
    for pid in ${(f)"$(pgrep -f -- "$pat" 2>/dev/null)"}; do
      [[ $pid == $$ ]] || _ccm_test_leaked+=($pid)
    done
  fi
  # Without answerable tools the first look takes the whole tree, not only
  # the direct children: a launcher that leaves can orphan its child before
  # another look would walk it.
  if _ccm_test_toolblind $$; then
    raw=(${(f)"$(_ccm_test_closure_of $$)"})
  else
    raw=(${(f)"$(_ccm_test_children_of $$)"})
  fi
  if [[ -n ${_ccm_test_stub_pid:-} ]]; then
    raw=(${raw:#$_ccm_test_stub_pid})
  fi
  # The $(...) subshell that listed them is dead and reaped by the time this
  # loop sees it; a zombie a test forgot to wait for holds nothing open
  # either. Neither is a leak.
  _ccm_test_kids=(${(f)"$(_ccm_test_pids_alive $raw)"})
}

_ccm_test_sweep_homes() {
  local from=$1 patience=${2:-$_ccm_test_sweep_patience}
  local pid pass rc=0
  local -i polled=0
  local -F deadline=$(( EPOCHREALTIME + patience / 10.0 ))
  local -a tree volley_tree tracked
  _ccm_test_collect_leaks $from
  # A child can be seconds from its own exit when the test returns: the fake
  # adapter polls its parent every 0.2 s, and a launch's background sizing
  # pass is a cold zsh plus the core, which a scheduler under gate load can
  # hold far past a quiet machine's few tenths. So the per-test verdict
  # is the children's own exit, never a fixed window: poll until the set is
  # gone, bounded by the suite's hang detector -- a backstop far above any
  # healthy duration, never a deadline. That bound is measured on the clock,
  # not counted in sleeps: a look at a loaded host (or a sandbox that denies
  # pgrep and ps, where the /proc or libproc fallback costs a process) can
  # take longer than the sleep it follows, and a count would stretch the cap
  # with it until a long-lived child left before the verdict. The exit and
  # signal sweeps only reap, so they pass their own short grace. command
  # sleep: tests shadow sleep with a clock-counting function, and a failed one
  # never unfunctions it. Spelled while: the retry cap sits in the condition
  # next to the event it caps, the shape the hang-bound guard reads as a wait.
  #
  # A leftover's children can outlive it: once the parent exits the child is
  # reparented, so pgrep -P can no longer reach it, and its argv need not
  # carry a home (a launcher's children hide theirs). While a parent is still
  # visible its tree is remembered, and the remembered pids keep the wait
  # alive until they leave on their own or take the cleanup path below -- the
  # longer grace must not trade a short window's catch for an orphan.
  pass=0
  while (( ++pass <= patience && EPOCHREALTIME < deadline && ( $#_ccm_test_leaked || $#_ccm_test_kids || $#tracked ) )); do
    polled=1
    # What this look saw stays tracked: the next look may no longer reach a
    # child whose parent has gone, and the child itself must not be read as
    # gone with it.
    tracked+=($_ccm_test_leaked $_ccm_test_kids)
    if (( $#_ccm_test_leaked || $#_ccm_test_kids )); then
      if _ccm_test_toolblind $$; then
        tracked+=(${(f)"$(_ccm_test_closure_of $_ccm_test_leaked $_ccm_test_kids $tracked)"})
      else
        tracked+=(${(f)"$(_ccm_test_descendants_of $_ccm_test_leaked $_ccm_test_kids $tracked)"})
      fi
    fi
    tracked=(${(u)tracked})
    if (( ! $#_ccm_test_leaked && ! $#_ccm_test_kids && $#tracked )); then
      tracked=(${(f)"$(_ccm_test_pids_alive $tracked)"})
    fi
    (( $#_ccm_test_leaked || $#_ccm_test_kids || $#tracked )) || break
    if (( pass == 1 && patience > 10 )); then
      command sleep 0.02
    elif (( pass == 2 && patience > 10 )); then
      command sleep 0.15
    else
      command sleep 0.1
    fi
    _ccm_test_collect_leaks $from
  done
  # The last look may predate the deadline: take one more so a child that
  # left on the very edge is not convicted on a stale sighting.
  (( polled && ( $#_ccm_test_leaked || $#_ccm_test_kids || $#tracked ) )) && _ccm_test_collect_leaks $from
  # A remembered child still alive is a leftover too: merge it so the print,
  # the TERM and the ladder treat it like one.
  tracked=(${(f)"$(_ccm_test_pids_alive $tracked)"})
  _ccm_test_leaked+=($tracked)
  _ccm_test_leaked=(${(u)_ccm_test_leaked})
  (( $#_ccm_test_leaked || $#_ccm_test_kids )) || return 0
  rc=1
  for pid in $_ccm_test_leaked $_ccm_test_kids; do
    print -u2 -- "pid $pid outlived its test: $(_ccm_test_pid_command $pid)"
    kill -TERM $pid 2>/dev/null
  done
  # A reaped child's own children can outlive it -- the launcher's are the
  # point -- and their argv can be unreadable, so walk the pid trees.
  volley_tree=(${(f)"$(_ccm_test_descendants_of $_ccm_test_leaked $_ccm_test_kids)"})
  for pid in $volley_tree; do
    kill -TERM $pid 2>/dev/null
  done
  pass=0
  local -F kill_deadline=$(( EPOCHREALTIME + _ccm_test_sweep_kill_grace ))
  while (( ++pass <= 20 && EPOCHREALTIME < kill_deadline && ( $#_ccm_test_leaked || $#_ccm_test_kids || $#tracked ) )); do
    command sleep 0.2
    _ccm_test_collect_leaks $from
    tracked=(${(f)"$(_ccm_test_pids_alive $tracked)"})
  done
  for pid in $_ccm_test_leaked $_ccm_test_kids $tracked; do
    print -u2 -- "pid $pid ignored TERM; killing it"
    kill -KILL $pid 2>/dev/null
  done
  tree=(${(f)"$(_ccm_test_descendants_of $_ccm_test_leaked $_ccm_test_kids $tracked)"})
  for pid in $volley_tree $tree; do
    kill -KILL $pid 2>/dev/null
  done
  return $rc
}

# The exit sweep covers only what the per-test sweep never reached: a suite
# killed mid-test leaves that test's children behind, exactly how the stranded
# copies were left. It never changes the exit status, and it never runs twice:
# the signal path may have swept already.
_ccm_test_sweep_on_exit() {
  local rc=$?
  (( _ccm_test_homes_exiting )) && return $rc
  if [[ -n ${_ccm_test_stub_pid:-} ]]; then
    kill -TERM "$_ccm_test_stub_pid" 2>/dev/null || true
    _ccm_test_stub_pid=""
  fi
  if [[ -n ${_ccm_test_stub_dir:-} && ${_ccm_test_stub_dir} != ${CCMORPH_TEST_SHARED_STUB_DIR:-} ]]; then
    rm -rf -- "$_ccm_test_stub_dir" 2>/dev/null || true
    _ccm_test_stub_dir=""
  fi
  _ccm_test_sweep_homes $(( _ccm_test_homes_mark + 1 )) $_ccm_test_sweep_exit_grace
  _ccm_test_remove_homes
  return $rc
}

# The interpreter a cancellation execs, captured now at source time: tests
# rewrite PATH as they run, and the cancellation path must exec by absolute
# path with no command lookup and no fork inside the interrupted frame. A host
# that ran the worker by a zsh PATH cannot name falls back to the one every
# macOS and every merged-/usr Linux carries.
typeset -g _ccm_test_zsh_path="$(command -v zsh)"
[[ $_ccm_test_zsh_path == /* ]] || _ccm_test_zsh_path=/bin/zsh
# This file's own absolute path: the cancellation replacement runs it directly.
typeset -g _ccm_test_cleanup_script="${${(%):-%N}:a}"

# A signal ends the suite here and now, but not before the sweep: the landing
# batch's kill left the stranded copies behind, and this sweep is what keeps a
# killed run from leaking the same way. A second signal during the sweep must
# not cut it short, so only the first one owns the exit.
#
# GH-1186: this sweep cannot run inside the interrupted interpreter. The signal
# lands mid-builtin on a print blocked writing an output pipe that nobody
# reads, and that frame still holds its stdio lock: on macOS the fork a $(...)
# discovery call performs prepares stdio under that lock and deadlocks on it,
# and a handler that logs re-enters the same stdio and blocks the same way.
# Deferring is no better -- the full-pipe finding killed both the EXIT-only
# cleanup and a redirect-then-zsh-exit -- so the handler stops interpreting
# here. It ignores HUP, INT and TERM (an ignored disposition survives exec, so
# a second cancellation cannot cut the sweep short either) and execs fresh zsh
# in this very pid, running this file directly with its stdin, stdout and
# stderr on /dev/null on the exec itself. No $(), no log line, no builtin-only
# redirection and no shell exit sits on this path: every one of them is a
# stdio call inside the locked frame. The exec keeps the worker's pid, so the
# sweep's $$ child and descendant discovery still names its own children, and
# skips the old EXIT trap: the replacement owns the exit and takes
# 128 + signal from argv. If the exec itself fails the handler returns with
# the three signals ignored, and the next cancellation takes the default
# action -- a lost sweep, never a deadlocked leak.
_ccm_test_sweep_on_signal() {
  (( _ccm_test_homes_exiting )) && return 0
  typeset -gi _ccm_test_homes_exiting=1
  trap '' HUP INT TERM
  local -a _sweep_homes=("${_ccm_test_homes[@]}")
  [[ -n ${_ccm_test_stub_dir:-} && ${_ccm_test_stub_dir} != ${CCMORPH_TEST_SHARED_STUB_DIR:-} ]] && _sweep_homes+=("$_ccm_test_stub_dir")
  exec "$_ccm_test_zsh_path" -f "$_ccm_test_cleanup_script" \
    $(( 128 + $1 )) $(( _ccm_test_homes_mark + 1 )) \
    "$_ccm_test_sweep_exit_grace" "$_ccm_test_sweep_kill_grace" \
    "$_ccm_test_toolblind_cached" "${TMPDIR:-/tmp}" "${_sweep_homes[@]}" \
    </dev/null >/dev/null 2>/dev/null
}
_ccm_test_remove_homes() {
  local home
  for home in $_ccm_test_homes; do
    [[ $home == ${TMPDIR:-/tmp}* || $home == /tmp/* || $home == /private/* ]] && rm -rf -- "$home"
  done
}

# The direct-execution entry: nothing of this runs when the worker sources the
# file, and it is all that runs when _ccm_test_sweep_on_signal execs it. The
# replacement interpreter carries the worker's pid and arrives with everything
# the sweep needs in argv, each as its own quoted element: the exit status
# (128 + the first signal), the first home index the per-test sweep never
# reached, the sweep grace, the TERM-to-KILL grace, the cached process-tool
# mode, the worker's effective TMPDIR, then every registered home. No pidfile
# and no temp state: the locked frame could not have written either, and the
# replacement reads nothing it was not handed -- including the tool mode, so
# the source-time probe below stays skipped here. Sweep, then the homes, then
# exit with the carried status: a leak verdict from a cleanup sweep must not
# rewrite the status the signal owns. The signals stay as exec handed them
# over; no trap is re-armed and no EXIT sweep installed. Direct execution is
# the one context that reads argv: sourcing pushes `file` onto
# ZSH_EVAL_CONTEXT and points $0 at this file too, so only a bare toplevel run
# can be the exec'd replacement.
if [[ ${ZSH_EVAL_CONTEXT:-} == toplevel ]]; then
  typeset -gi _ccm_test_sweep_kill_grace="${4:-$_ccm_test_sweep_kill_grace}"
  typeset -gi _ccm_test_toolblind_cached="${5:--1}"
  TMPDIR="${6:-/tmp}"
  _ccm_test_homes=("${@:7}")
  _ccm_test_sweep_homes "${2:-1}" "${3:-$_ccm_test_sweep_exit_grace}"
  _ccm_test_remove_homes
  exit "${1:-1}"
fi

# Warm the answer at load: the probe is a process, and a spawn ahead of the
# sweep's first look costs it more of a short-lived launcher than it has. The
# cancellation replacement skips this -- its worker already asked, and passes
# the answer in argv above.
_ccm_test_toolblind $$ >/dev/null 2>&1
