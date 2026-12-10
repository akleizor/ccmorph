#!/usr/bin/env zsh
# install.sh tests — hermetic: fake HOME + ZDOTDIR under a mktemp dir.
# The installer checks for `claude` on PATH; a stub satisfies it.

set -u
emulate -L zsh

REPO="${0:A:h:h}"
# ccmorph-core is compiled, so a checkout has none until
# `make shim` builds them; the installer copies those binaries and refuses to run
# without them. Before the shard fan-out below, so it runs once, not per shard.
[[ -x "$REPO/libexec/ccmorph-core" ]] || make -C "$REPO" shim >/dev/null 2>&1
[[ -x "$REPO/libexec/ccmorph-core" ]] || { print -r -- "FAIL: no libexec/ccmorph-core and 'make shim' did not build it (needs Go)"; exit 1 }

# --- shards -------------------------------------------------------------------
# Every case builds its own scratch home, so the suite runs as N shards at once
# (CCMORPH_INSTALL_JOBS=1 runs it serially). It is wait-bound — a hundred real
# installer runs, 62 s serial — so concurrent shards overlap the
# waits, the same shape the launch suite shards (#134). Sections that share a
# case dir (1b+2) form one unit; each unit is dealt longest-first onto the
# least-loaded shard from the measured seconds in _unit_cost, so a new section
# needs only its `if _own <name>` wrapper and a cost here. _own refuses a name
# missing from the table, and the parent fails unless every unit ran exactly
# once, so a typo costs a loud failure, not a silently lost section.
readonly _jobs_default=8
typeset -gA _unit_cost=(
  basics     3   # 1 + 1b + 2: the legacy check reuses 1b's case dir
  options    4   # 1c: hostile .zshenv options, clean and flipped runs
  inplace    1   # 2b
  migrate    1   # 2c
  symlink    1   # 3
  uninstall  1   # 4
  residue    4   # 5
  statedir   3   # 5b + 5c: the CCMORPH_STATE_DIR redirect report
  xdg        4   # 5f: XDG_CONFIG_HOME cannot hide the runtime from the command (#834)
  linkspell  9   # 5d + 5e: equivalent spellings, links and the rm line
  histlink   2   # 5f: shared-history store links and the rm line (#810)
  rmguard    5   # 5g: no printed rm reaches native claude, its chain, plugins or the home (#810)
  rerun      1   # 6
  updatemode 2   # 6d: an update keeps the placed file's mode
  priorversion 1 # 6b: a core that cannot answer --version falls back to lib/
  spaces      2  # 6c: a $HOME path with a space does not split _secure's argv
  optdeps    2   # 7
  remote    24   # 8, incl. the make-dist release build
  windows    1   # 9
  hint       1   # 10
  pkgmgr     5   # 11
  path       9   # 12
  footer     4   # 13
  selfupdate_a 9 # 14.1..14.2c
  selfupdate_b 8 # 14.3..14.7
  args       4   # 15: --help/-h and unknown flags/arguments
)
_own() {  # true when this process runs the unit; records it for the parent's check
  (( ${+_unit_cost[$1]} )) || { print -u2 -- "FAIL: unit '$1' is not in _unit_cost"; exit 1 }
  [[ -n "${CCMORPH_INSTALL_RUN_DIR:-}" ]] || return 0        # serial run: every unit
  (( ${_mine[(Ie)$1]} )) || return 1
  print -r -- "$1" >> "$CCMORPH_INSTALL_RUN_DIR/units.$CCMORPH_INSTALL_SHARD"
}
if [[ -z "${CCMORPH_INSTALL_SHARD:-}" ]] && (( ${CCMORPH_INSTALL_JOBS:-$_jobs_default} > 1 )); then
  typeset -gi _jobs=${CCMORPH_INSTALL_JOBS:-$_jobs_default}
  typeset -a _pids=() _ordered=() _active=()
  typeset -A _load=() _deal=()
  typeset _u; typeset -gi _s _best _rc=0 _p=0 _f=0
  # Sort units by descending measured cost (longest-first greedy bin packing).
  _ordered=(${(f)"$(for _u in ${(k)_unit_cost}; do printf '%04d %s\n' "${_unit_cost[$_u]}" "$_u"; done | LC_ALL=C sort -r | awk '{print $2}')"})
  if [[ -n "${CCMORPH_INSTALL_GROUP:-}" ]]; then
    typeset -gi _g_idx=$(( ${CCMORPH_INSTALL_GROUP%/*} - 1 )) _g_total=${CCMORPH_INSTALL_GROUP#*/}
    typeset -A _g_load=() _g_deal=()
    for _u in $_ordered; do
      _best=0
      for (( _s = 1; _s < _g_total; _s++ )); do
        (( ${_g_load[$_s]:-0} < ${_g_load[$_best]:-0} )) && _best=$_s
      done
      _g_load[$_best]=$(( ${_g_load[$_best]:-0} + _unit_cost[$_u] ))
      _g_deal[$_best]="${_g_deal[$_best]:-}$_u "
    done
    _active=(${=_g_deal[$_g_idx]:-})
  else
    _active=($_ordered)
  fi
  (( _jobs > ${#_active} )) && _jobs=${#_active}
  for _u in $_active; do
    _best=0
    for (( _s = 1; _s < _jobs; _s++ )); do
      (( ${_load[$_s]:-0} < ${_load[$_best]:-0} )) && _best=$_s
    done
    _load[$_best]=$(( ${_load[$_best]:-0} + _unit_cost[$_u] ))
    _deal[$_best]="${_deal[$_best]:-}$_u "
  done
  _run=$(mktemp -d "${TMPDIR:-/tmp}/ccmorph-install-shard.XXXXXX")
  trap 'rm -rf "$_run"' EXIT
  for (( _s = 0; _s < _jobs; _s++ )); do
    CCMORPH_INSTALL_SHARD="$_s" CCMORPH_INSTALL_RUN_DIR="$_run" \
      CCMORPH_INSTALL_UNITS="${_deal[$_s]:-}" zsh "$0" &
    _pids+=($!)
  done
  for _pid in $_pids; do wait $_pid || _rc=1; done
  for (( _s = 0; _s < _jobs; _s++ )); do
    if [[ ! -s "$_run/count.$_s" ]]; then
      print -u2 -- "FAIL: shard $_s never finished"
      _rc=1; continue
    fi
    read -r _pp _ff < "$_run/count.$_s"; _p+=$_pp; _f+=$_ff
  done
  typeset -a _ran _want
  _ran=(${(o)$(cat "$_run"/units.*(N) 2>/dev/null)})
  _want=(${(o)_active})
  if [[ "${(j:,:)_ran}" != "${(j:,:)_want}" ]]; then
    print -u2 -- "FAIL: the shard deal changed the section set: ran [${_ran[*]:-none}], want [${_want[*]}]"
    _rc=1
  fi
  print ""
  print "install tests: $_p passed, $_f failed"
  exit $_rc
fi
typeset -ga _mine=(${=CCMORPH_INSTALL_UNITS:-})

# TMPDIR honors the scratch area the host provides; the fallback keeps /tmp
# where there is none. /tmp itself is not always writable.
TMP=$(mktemp -d "${TMPDIR:-/tmp}/ccmorph-install-test.XXXXXX")
trap 'rm -rf "$TMP"' EXIT

passed=0; failed=0
ok()   { print -r -- "ok: $1"; (( ++passed )) }
fail() { print -r -- "FAIL: $1"; (( ++failed )) }

fresh_env() {  # $1 = case dir; prints nothing, sets HOME/ZDOTDIR/PATH stubs
  local d="$TMP/$1"
  mkdir -p "$d/home" "$d/bin"
  for t in zsh claude fzf; do
    printf '#!/bin/sh\nexit 0\n' > "$d/bin/$t"; chmod +x "$d/bin/$t"
  done
  # No zsh stub: the installer is POSIX sh and must not need one — the suite
  # runs it via `sh $REPO/install.sh`, and this dir is the front of PATH.
  rm -f "$d/bin/zsh"
  print -r -- "$d"
}

run_installer() {  # $1 = case dir
  # </dev/null: the installer OFFERS missing optional deps
  # interactively. A test must neither block on that prompt nor let a suite
  # `brew install` anything on the machine running it.
  # SHELL is pinned: bash (what /bin/sh is on macOS) assigns and exports it
  # from the passwd entry when unset, which would otherwise hand the installer
  # the CI runner's own login shell instead of the one this suite models.
  env -i HOME="$1/home" ZDOTDIR="$1/home" PATH="$1/bin:/usr/bin:/bin:/opt/homebrew/bin" \
    SHELL=/bin/zsh sh "$REPO/install.sh" >"$1/out" 2>&1 </dev/null
}

# The download the remote-mode cases (§8, §9) and the self-update cases (§14)
# serve through a stub curl: shaped like the release asset the default URL
# serves — one top dir, `ccmorph-<tag>/`, exactly what `git archive --prefix`
# writes — so the remote block must accept it whatever the tag names. Built
# here, before the units, because those sections land on different shards.
mkdir -p "$TMP/stage/ccmorph-v1.2.3"
(cd "$REPO" && cp -R bin libexec share install.sh "$TMP/stage/ccmorph-v1.2.3/")
# The staged core binary is a stub: these cases assert the installer's
# orchestration (URL picked, tree unpacked, its installer run, state kept) and
# never run the downloaded code, while the 13 MB real one would put a
# signature-validation stall and a full untar into every one of the ~15 unpacks.
# Section 14 runs the downloaded code, so it stages the real binary itself.
printf '#!/bin/sh\nexit 0\n' > "$TMP/stage/ccmorph-v1.2.3/libexec/ccmorph-core"
tar -czf "$TMP/src.tar.gz" -C "$TMP/stage" ccmorph-v1.2.3
# Not a ccmorph tree: one top dir with no libexec/ in it.
mkdir -p "$TMP/stage-empty/not-ccmorph"; print x > "$TMP/stage-empty/not-ccmorph/README"
tar -czf "$TMP/empty.tar.gz" -C "$TMP/stage-empty" not-ccmorph

url_release='https://github.com/akleizor/ccmorph/releases/latest/download/ccmorph.tar.gz'

# One sentence, one link, wherever a missing claude is reported (#282): the
# installer prints it, and the same bytes sit in the core binary, which is what
# `ccmorph run` and `ccmorph doctor` print — checked here so the three cannot
# drift apart.
claude_missing='Claude Code is not installed or not on the PATH — install it: https://docs.anthropic.com/en/docs/claude-code/setup'

remote_env() {  # $1 = case name, $2 = tarball; stub curl bakes in its log and tarball
  local d; d=$(fresh_env "$1")
  mkdir -p "$d/tmp"
  printf '#!/bin/sh\nprintf "%%s\\n" "$@" >> "%s/curl.argv"\nwhile [ $# -gt 0 ]; do\n  if [ "$1" = -o ]; then cp "%s" "$2"; exit 0; fi\n  shift\ndone\nexit 1\n' "$d" "$2" > "$d/bin/curl"
  chmod +x "$d/bin/curl"
  print -r -- "$d"
}

remote_run() {  # $1 = case dir, $2 = cmd|pipe, rest = extra env assignments
  local d="$1" mode="$2"; shift 2
  rm -f "$d/curl.argv"
  if [[ "$mode" == pipe ]]; then
    cat "$REPO/install.sh" | env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" TMPDIR="$d/tmp" "$@" \
      sh >"$d/out" 2>"$d/err"
  else
    env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" TMPDIR="$d/tmp" "$@" \
      sh -c "$(cat "$REPO/install.sh")" >"$d/out" 2>"$d/err" </dev/null
  fi
}

# --- 1. fresh install lands every runtime component and wires the rc --------
if _own basics; then
d=$(fresh_env fresh)
run_installer "$d"; rc=$?
[[ $rc -eq 0 ]] && ok "fresh install exits 0" || { fail "fresh install rc=$rc"; cat "$d/out" }
# The installed surface is EXACTLY the manifest — nothing extra ever rides
# along (this is what keeps any other product from shipping inside ccmorph),
# and nothing missing either, which subsumes a per-component presence loop.
# The plugin subtree is pinned one level deeper than the rest of share/:
# its hooks file is what carries a session's end to the launcher (#285), so
# an installer that drops it must fail here, not in a user's terminal.
want=(bin/ccmorph libexec/ccmorph-core share/model-catalogue.json share/window-sources.json share/provider-presets.tsv share/usage-export share/claude-plugin/.claude-plugin/plugin.json share/claude-plugin/commands/hop.md share/claude-plugin/commands/profile.md share/claude-plugin/hooks/hooks.json share/claude-plugin-router/.mcp.json share/claude-plugin-router/.claude-plugin/plugin.json share/claude-plugin-router/hooks/hooks.json share/claude-plugin-router/skills/router/SKILL.md local.sh.example profile.conf.example install.sh profiles)
got=(${(f)"$(cd "$d/home/.config/ccmorph" && print -l *(N) {bin,lib,libexec,share}/*(N-.) share/claude-plugin/*/*(ND.) share/claude-plugin-router/*(ND.) share/claude-plugin-router/*/*(ND.) share/claude-plugin-router/skills/*/*(ND.) | grep -vxE 'bin|lib|libexec|share')"})
extra=(${got:|want}); missing=(${want:|got})
(( ${#extra} == 0 && ${#missing} == 0 )) \
  && ok "install places exactly its own manifest" \
  || fail "manifest drift — extra: ${extra[*]:-none}, missing: ${missing[*]:-none}"
# The placed binary runs: it must start, not just exist.
"$d/home/.config/ccmorph/libexec/ccmorph-core" adapter --help >/dev/null 2>&1 \
  && ok "the installed ccmorph-core starts" || fail "the installed ccmorph-core does not start"
bin_got=("$d/home/.local/bin/"*(N:t))
[[ "${(j:,:)bin_got}" == "ccmorph" ]] \
  && ok "bin dir holds exactly the ccmorph command" || fail "bin dir: ${bin_got[*]}"
# The opt-in reference ships; the opt-in itself does not. An installed local.sh
# would silently turn features on that the installing host never asked for.
[[ -f "$d/home/.config/ccmorph/local.sh.example" ]] \
  && ok "opt-in reference installed" || fail "local.sh.example missing"
[[ -f "$d/home/.config/ccmorph/profile.conf.example" ]] \
  && ok "profile template installed" || fail "profile.conf.example missing"
[[ ! -e "$d/home/.config/ccmorph/local.sh" ]] \
  && ok "no local.sh activated on a fresh install" || fail "install activated local.sh"
# Tab completion is data, like the plugin: installed beside the library and
# never wired into a startup file. Stock zsh searches no such directory and
# starts no completion system by itself (#363), so on this fresh home the hint
# prints both lines a new Mac needs — the same checked-and-reported shape as
# the PATH hint above.
comp="$d/home/.config/ccmorph/share/zsh/site-functions/_ccmorph"
[[ -f "$comp" ]] && grep -qxF '#compdef ccmorph' "$comp" \
  && ok "completion function installed for zsh" \
  || fail "completion function missing or does not start with #compdef ccmorph"
grep -qF "fpath=($d/home/.config/ccmorph/share/zsh/site-functions \$fpath)" "$d/out" \
  && ok "completion hint prints the fpath line" \
  || { fail "completion hint missing the fpath line"; cat "$d/out"; }
grep -qxF "  autoload -Uz compinit && compinit" "$d/out" \
  && ok "completion hint prints the compinit line a new Mac needs" \
  || { fail "completion hint missing the compinit line"; cat "$d/out"; }
grep -qF "Add these two lines to $d/home/.zshrc" "$d/out" \
  && ok "completion hint names ~/.zshrc" || fail "completion hint does not name .zshrc"
[[ ! -e "$d/home/.zshrc" ]] \
  && ok "completion hint writes no rc" || fail "completion hint wrote a startup file"
# The rc must be left ALONE. ccmorph is one executable, so there is nothing to
# wire; an installer that edits a startup file makes every session's behaviour
# depend on whether one file was sourced.
grep -qF '# >>> ccmorph >>>' "$d/home/.zshrc" \
  && fail "installer wired the rc — ccmorph needs no shell integration" \
  || ok "rc left untouched"

# --- 1b. no ccmorph-core binary for this platform: install fails, says why -----
# The binary is the one component a checkout does not track. An installer that
# carried on without it would leave a launch that dies at its first request.
d=$(fresh_env nobinary)
mkdir -p "$d/src"
(cd "$REPO" && tar --exclude=./.git --exclude=./.claude --exclude=./dist --exclude='./libexec/ccmorph-core*' -cf - .) | tar -xf - -C "$d/src"
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin:/opt/homebrew/bin" \
  sh "$d/src/install.sh" >"$d/out" 2>&1 </dev/null; rc=$?
(( rc != 0 )) && ok "install without a ccmorph-core binary exits non-zero" || fail "install without a binary exited 0"
grep -qF 'No ccmorph-core binary for' "$d/out" && grep -qF "make shim" "$d/out" \
  && ok "the missing binary is named, with the fix" || { fail "no clear message for a missing binary"; cat "$d/out" }
[[ ! -e "$d/home/.config/ccmorph/libexec/ccmorph-core" ]] \
  && ok "nothing half-installed as the shim" || fail "a shim was placed despite no binary"

# --- 2. legacy startup wiring is reported but never edited --------------------
print 'export BEFORE=1' > "$d/home/.zshrc"
print '# >>> ccmorph >>>' >> "$d/home/.zshrc"
print 'source "/old/path/lib/ccmorph.sh"' >> "$d/home/.zshrc"
print '# missing end marker' >> "$d/home/.zshrc"
print 'export AFTER=1' >> "$d/home/.zshrc"
original=$(<"$d/home/.zshrc")
run_installer "$d"; rc=$?
(( rc == 0 )) && ok "legacy startup block does not fail install" || fail "legacy block install rc=$rc"
[[ "$(<"$d/home/.zshrc")" == "$original" ]] && ok "installer leaves partial rc byte-identical" || fail "installer edited partial rc"
grep -qiF 'legacy ccmorph block' "$d/out" && ok "legacy rc ownership is reported" || fail "legacy rc was not reported"
fi

# --- 1c. the user's .zshenv options cannot reshape the install (#778) --------
if _own options; then
# zsh reads ~/.zshenv before the first line of any script, this installer's
# included, so the options set there reach its own globs and braces: `unsetopt
# bareglobqual` made the (N:t) module glob fatal before anything was copied,
# and `setopt ignorebraces` broke `{ ...; break }` and the layout's brace list.
# Each hostile .zshenv drives the same three runs as a clean home — a fresh
# install, an update over a profile and a legacy helper, and --uninstall — and
# every run must exit 0, leave the clean run's tree and print the clean run's
# report, so a glob or brace install.sh gains later is swept by these same runs.
opt_stage() {  # $1 = case dir, $2 = stage name, rest = installer args
  local d="$1" st="$2"; shift 2
  env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin:/opt/homebrew/bin" \
    sh "$REPO/install.sh" "$@" >"$d/out.$st" 2>&1 </dev/null
  print -r -- $? > "$d/rc.$st"
  (cd "$d/home" && find . -mindepth 1 ! -path ./.zshenv | LC_ALL=C sort) > "$d/tree.$st"
}
opt_cycle() {  # $1 = case dir: the three runs, in order
  opt_stage "$1" fresh
  mkdir -p "$1/home/.config/ccmorph/libexec"
  print -r -- 'type=apikey' > "$1/home/.config/ccmorph/work.conf"
  print -r -- '#!/bin/sh' > "$1/home/.config/ccmorph/libexec/model-window"
  opt_stage "$1" update
  opt_stage "$1" uninstall --uninstall
}
opt_layout=(bin lib libexec share/claude-plugin/.claude-plugin share/claude-plugin/commands
  share/claude-plugin/hooks share/claude-plugin-router/.claude-plugin share/claude-plugin-router/hooks
  share/claude-plugin-router/skills/router share/zsh/site-functions)
# The reference must be whole itself, or two equally broken runs would agree.
clean=$(fresh_env opt_clean)
opt_cycle "$clean"
for st in fresh update uninstall; do
  [[ "$(<"$clean/rc.$st")" == 0 ]] || { fail "options: the clean $st run rc=$(<"$clean/rc.$st")"; cat "$clean/out.$st" }
done
for layout in $opt_layout; do
  grep -qxF "./.config/ccmorph/$layout" "$clean/tree.fresh" || fail "options: the clean install has no $layout"
done
grep -qxF 'Preserved: 1 profile(s)' "$clean/out.update" && ! grep -qxF './.config/ccmorph/libexec/model-window' "$clean/tree.update" \
  && grep -qF '(1 profiles,' "$clean/out.uninstall" \
  && ok "options: the clean runs count the profile and sweep the legacy helper" \
  || { fail "options: the clean runs did not reach the profile and helper globs"; cat "$clean/out.update" "$clean/out.uninstall" }
for opt_case opt_line in \
  ignorebraces 'setopt ignorebraces' \
  bareglobqual 'unsetopt bareglobqual' \
  every 'setopt ignorebraces extendedglob ksharrays noglob shwordsplit globdots nullglob; unsetopt bareglobqual'; do
  d=$(fresh_env "opt_$opt_case")
  print -r -- "$opt_line" > "$d/home/.zshenv"
  opt_cycle "$d"
  for st in fresh update uninstall; do
    [[ "$(<"$d/rc.$st")" == 0 ]] \
      && ok "options $opt_case: the $st run exits 0" \
      || { fail "options $opt_case: the $st run rc=$(<"$d/rc.$st")"; cat "$d/out.$st" }
    [[ "$(<"$d/tree.$st")" == "$(<"$clean/tree.$st")" ]] \
      && ok "options $opt_case: the $st run leaves the clean run's tree" \
      || { fail "options $opt_case: the $st run's tree differs from the clean run's"; diff "$clean/tree.$st" "$d/tree.$st" }
    opt_got="$(<"$d/out.$st")"; opt_want="$(<"$clean/out.$st")"
    [[ "${opt_got//"$d"/@}" == "${opt_want//"$clean"/@}" ]] \
      && ok "options $opt_case: the $st run prints the clean run's report" \
      || { fail "options $opt_case: the $st run's output differs from the clean run's"; cat "$d/out.$st" }
    grep -q '[{}]' "$d/tree.$st" \
      && fail "options $opt_case: the $st run left a literal brace path: $(grep '[{}]' "$d/tree.$st")" \
      || ok "options $opt_case: the $st run leaves no literal brace path"
  done
  opt_missing=()
  for layout in $opt_layout; do
    grep -qxF "./.config/ccmorph/$layout" "$d/tree.fresh" || opt_missing+=("$layout")
  done
  (( ${#opt_missing} == 0 )) && ok "options $opt_case: every layout directory is installed" \
    || fail "options $opt_case: missing installed directories: ${opt_missing[*]}"
  [[ "$(<"$d/home/.zshenv")" == "$opt_line" ]] \
    && ok "options $opt_case: .zshenv is left as it was" || fail "options $opt_case: the installer edited .zshenv"
done
# Remote mode hands over to the DOWNLOADED installer through `sh`, which
# re-execs zsh, and that zsh reads the same .zshenv.
for opt_case opt_line in ignorebraces 'setopt ignorebraces' bareglobqual 'unsetopt bareglobqual'; do
  d=$(remote_env "opt_remote_$opt_case" "$TMP/src.tar.gz")
  print -r -- "$opt_line" > "$d/home/.zshenv"
  remote_run "$d" cmd; rc=$?
  (cd "$d/home" && find . -mindepth 1 | LC_ALL=C sort) > "$d/tree"
  opt_missing=()
  for layout in $opt_layout; do
    [[ -d "$d/home/.config/ccmorph/$layout" ]] || opt_missing+=("$layout")
  done
  (( rc == 0 )) && [[ -x "$d/home/.config/ccmorph/libexec/ccmorph-core" && -x "$d/home/.local/bin/ccmorph" ]] \
    && (( ${#opt_missing} == 0 )) && ! grep -q '[{}]' "$d/tree" \
    && ok "options remote $opt_case: the downloaded installer installs the whole layout" \
    || { fail "options remote $opt_case: rc=$rc, missing: ${opt_missing[*]:-none}"; cat "$d/out" "$d/err" }
done
fi

# --- 2b. an IN-PLACE install (clone already at the target) succeeds -----------
if _own inplace; then
# The normal update path on a machine whose repo lives at ~/.config/ccmorph:
# SRC == CONFIG_DIR, so every copy is a copy onto itself. cp refuses that, and
# under `set -e` the run aborted before the rc was ever wired — an update that
# reported failure and left the install half-applied. Exercised by installing
# from a COPY of the repo placed at the target path.
d=$(fresh_env inplace)
target="$d/home/.config/ccmorph"
mkdir -p "$target"
mkdir -p "$target"/{bin,libexec,share}
for f in bin/ccmorph libexec/ccmorph-core share/model-catalogue.json share/window-sources.json share/usage-export share/local.sh.example share/profile.conf.example install.sh; do
  cp "$REPO/$f" "$target/$f"
done
env -i HOME="$d/home" ZDOTDIR="$d/home" \
  PATH="$d/bin:/usr/bin:/bin:/opt/homebrew/bin" \
  sh "$target/install.sh" >"$d/out2" 2>&1
rc=$?
[[ $rc -eq 0 ]] && ok "in-place install exits 0" \
  || { fail "in-place install rc=$rc"; cat "$d/out2" }
grep -qF '# >>> ccmorph >>>' "$d/home/.zshrc" \
  && fail "in-place install wired the rc" || ok "in-place install leaves the rc alone"
[[ -x "$d/home/.local/bin/ccmorph" ]] \
  && ok "in-place install still places the command" || fail "in-place install skipped the command"
fi

# --- 2c. upgrading migrates legacy registry data INTO the owning profile's conf --
if _own migrate; then
# An upgrade must never hand the user a chore. Installing over a pre-consolidation
# layout has to carry the probed/scoped registry data across on its own, before the
# first command runs — install.sh calls `ccmorph-core model-window --migrate`, which attributes
# each `<profile>:<model>=<value>` row to that profile's OWN conf (as
# context_discovered) and archives the legacy file with a .migrated suffix. There
# is no cross-profile fallback and no rename-in-place: a bare (unscoped) row with no
# owning profile is left unattributed rather than guessed at.
d=$(fresh_env upgrade)
mkdir -p "$d/home/.config/ccmorph"
print -r -- 'type=apikey
base_url=http://gw.invalid
api_key=sk_test' > "$d/home/.config/ccmorph/work.conf"
print -r -- 'work:claude-opus-5=1000000' > "$d/home/.config/ccmorph/model-registry.conf"
run_installer "$d"; rc=$?
(( rc == 0 )) || { fail "upgrade install rc=$rc"; cat "$d/out" }
[[ ! -e "$d/home/.config/ccmorph/model-registry.conf" ]] \
  && ok "migration archives the legacy registry rather than leaving it live" \
  || fail "the legacy registry survived under its live name, and will be parsed as a profile"
[[ -f "$d/home/.config/ccmorph/model-registry.conf.migrated" ]] \
  && ok "the legacy registry is kept as a .migrated backup" \
  || fail "migration destroyed the legacy registry instead of archiving it"
grep -qF '"models"' "$d/home/.config/ccmorph/profiles/work/models.json" \
  && ok "migration writes the probed window into the owning profile's models.json" \
  || fail "migration did not carry the scoped row into work's models.json"
grep -qF '1000000' "$d/home/.config/ccmorph/profiles/work/models.json" \
  && ok "migration preserves the probed value" \
  || fail "migration lost the probed window's value"

# Re-running install again (nothing left to migrate) must not error or re-migrate.
run_installer "$d"; rc=$?
(( rc == 0 )) || { fail "second install after migration rc=$rc"; cat "$d/out" }
[[ ! -e "$d/home/.config/ccmorph/model-registry" && ! -e "$d/home/.config/ccmorph/model-registry.conf" ]] \
  && ok "a second install does not resurrect the legacy registry" \
  || fail "a second install re-created the legacy registry"
fi

# --- 3. symlinked and partial startup files remain untouched ------------------
if _own symlink; then
d=$(fresh_env symlink)
mkdir -p "$d/dotfiles"
print 'export KEEP=1' > "$d/dotfiles/zshrc"
print '# >>> ccmorph >>>' >> "$d/dotfiles/zshrc"
ln -s "$d/dotfiles/zshrc" "$d/home/.zshrc"
original=$(<"$d/dotfiles/zshrc")
run_installer "$d"; rc=$?
(( rc == 0 )) || { fail "symlink-case install rc=$rc"; cat "$d/out" }
[[ -L "$d/home/.zshrc" && "$(<"$d/dotfiles/zshrc")" == "$original" ]] && ok "symlinked rc stays byte-identical" || fail "installer edited symlinked rc"
fi

# --- 4. uninstall also leaves startup files untouched ------------------------
if _own uninstall; then
d=$(fresh_env uninstall)
run_installer "$d"; rc=$?
(( rc == 0 )) || { fail "uninstall-case install rc=$rc"; cat "$d/out" }
print '# >>> ccmorph >>>' >> "$d/home/.zshrc"
print 'export TAIL=1' >> "$d/home/.zshrc"
original=$(<"$d/home/.zshrc")
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" \
  sh "$REPO/install.sh" --uninstall >/dev/null 2>&1
[[ "$(<"$d/home/.zshrc")" == "$original" ]] && ok "uninstall leaves rc byte-identical" || fail "uninstall edited rc"
[[ ! -e "$d/home/.local/bin/ccmorph" ]] && ok "uninstall removes the command" || fail "uninstall left the command on PATH"
# The shared history as a symlinked store: `~/.claude/projects` spelling a real
# directory elsewhere on the machine. rm on a link removes only the link, so the
# printed cleanup must carry the target the transcripts live in, never the link
# (#187/#207 rule, applied to the shared history, #810).
mkdir -p "$d/moved-store/projects" "$d/home/.claude"
ln -s "$d/moved-store/projects" "$d/home/.claude/projects"
printf '{"type":"user"}\n' > "$d/moved-store/projects/session.jsonl"
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" \
  sh "$REPO/install.sh" --uninstall >"$d/out.hist" 2>&1
grep -qF "${d:A}/moved-store/projects" "$d/out.hist" \
  && ok "uninstall: a symlinked shared store is named by its target" \
  || { fail "uninstall: symlinked shared store not named by target"; cat "$d/out.hist"; }
grep -F '  rm -rf ' "$d/out.hist" | grep -qF "${d:A}/moved-store/projects" \
  && ! grep -F '  rm -rf ' "$d/out.hist" | grep -q 'home/.claude/projects' \
  && ok "uninstall: the rm names the target, never the link" \
  || { fail "uninstall: rm line names the link, the transcripts would survive it"; cat "$d/out.hist"; }
# A store link that dangles is residue too: it is named beside the cleanup and
# the rm carries the LINK — its own removal — while still removing nothing.
rm "$d/home/.claude/projects"
ln -s "$d/moved-store/projects" "$d/home/.claude/projects"
rm -rf "$d/moved-store/projects"
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" \
  sh "$REPO/install.sh" --uninstall >"$d/out.dang" 2>&1
grep -qF "$d/home/.claude/projects is a symlink to" "$d/out.dang" \
  && grep -qF "$d/home/.claude/projects" "$d/out.dang" \
  && ok "uninstall: a dangling shared store is named and its link is on the rm" \
  || { fail "uninstall: dangling shared store not named"; cat "$d/out.dang"; }
# A store link that resolves INTO ~/.claude (here: `.`): following it would
# label the whole harness layer as history and hand rm native claude's
# settings and the plugin store this report promises keeps working. The rm
# must carry the link only, and the layer must survive (#810 gate).
rm "$d/home/.claude/projects"
ln -s . "$d/home/.claude/projects"
touch "$d/home/.claude/settings.json"
mkdir -p "$d/home/.claude/plugins"
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" \
  sh "$REPO/install.sh" --uninstall >"$d/out.selflink" 2>&1
! grep -F '  rm -rf ' "$d/out.selflink" | grep -Eq 'home/[.]claude/?([[:space:]]|$)' \
  && [[ -f "$d/home/.claude/settings.json" && -d "$d/home/.claude/plugins" ]] \
  && grep -qF "$d/home/.claude/projects is a symlink to ${d:A}/home/.claude, which this report cannot vouch for as session history" "$d/out.selflink" \
  && ok "uninstall: a store link resolving into ~/.claude is named as the link, never the layer" \
  || { fail "uninstall: the rm would delete the ~/.claude layer through a self-referential store link"; cat "$d/out.selflink"; }
# ~/.claude spelled as a symlink to a native directory elsewhere: the guard must
# compare the RESOLVED layer, and the rm must name only the link under its own
# spelled path — naming anything under the linked directory (its `projects` or
# anything else) hands rm files inside the native layer (#810 gate).
rm -rf "$d/home/.claude"
mkdir -p "$d/home/native-claude/plugins"
touch "$d/home/native-claude/settings.json"
ln -s "$d/home/native-claude" "$d/home/.claude"
ln -s . "$d/home/.claude/projects"
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" \
  sh "$REPO/install.sh" --uninstall >"$d/out.clink" 2>&1
! grep -F '  rm -rf ' "$d/out.clink" | grep -qF "$d/home/native-claude" \
  && [[ -f "$d/home/native-claude/settings.json" && -d "$d/home/native-claude/plugins" ]] \
  && grep -qF "$d/home/.claude/projects is a symlink to ${d:A}/home/native-claude, which this report cannot vouch for as session history" "$d/out.clink" \
  && ok "uninstall: with ~/.claude itself a symlink, the rm names only the spelled link, never the linked directory" \
  || { fail "uninstall: the rm names the linked native ~/.claude"; cat "$d/out.clink"; }
# A state root (and so the code dir) that resolves to ~/.claude itself, to a
# directory that contains it, or to a position inside it: naming that target
# would hand the native layer to the rm, deleting settings and the plugin store
# the report promises keep working (#810 gate). The rm must carry only the link.
for layer_case in layer home inside root; do
  rm -rf "$d/home/.claude" "$d/home/.config/ccmorph"
  mkdir -p "$d/home/.claude/plugins"
  touch "$d/home/.claude/settings.json"
  link="$d/home/.config/ccmorph"
  case "$layer_case" in
    layer) ln -s ../.claude "$link"; resolved="${d:A}/home/.claude" ;;
    home) ln -s .. "$link"; resolved="${d:A}/home" ;;
    inside) mkdir -p "$d/home/.claude/state"; ln -s ../.claude/state "$link"; resolved="${d:A}/home/.claude/state" ;;
    root) ln -s / "$link"; resolved=/ ;;
  esac
  env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" \
    sh "$REPO/install.sh" --uninstall >"$d/out.rootlink" 2>&1
  [[ "$(grep -F '  rm -rf ' "$d/out.rootlink")" == "  rm -rf $link" ]] \
    && grep -qF "$link is a symlink to $resolved, which sits inside ~/.claude or contains it" "$d/out.rootlink" \
    && [[ -f "$d/home/.claude/settings.json" && -d "$d/home/.claude/plugins" ]] \
    && ok "uninstall: a state root resolving to $layer_case names only the link, never the native layer" \
    || { fail "uninstall: the rm reaches the native layer through a $layer_case state-root link"; cat "$d/out.rootlink"; }
done
# The same through a link whose target cannot be read: its lexical path
# resolves to ~/.claude, and the rm must still carry only the link.
if (( EUID != 0 )); then
  rm -rf "$d/home/.claude" "$d/home/.config/ccmorph"
  mkdir -p "$d/home/.claude/locked" "$d/home/.claude/plugins"
  touch "$d/home/.claude/settings.json"
  link="$d/home/.config/ccmorph"
  ln -s ../.claude/locked/.. "$link"
  chmod 000 "$d/home/.claude/locked"
  env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" \
    sh "$REPO/install.sh" --uninstall >"$d/out.rootunread" 2>&1
  chmod 755 "$d/home/.claude/locked"
  [[ "$(grep -F '  rm -rf ' "$d/out.rootunread")" == "  rm -rf $link" ]] \
    && grep -qF "$link is a symlink to" "$d/out.rootunread" \
    && grep -qF "may be or contain ~/.claude" "$d/out.rootunread" \
    && ok "uninstall: an unreadable state-root link never names ~/.claude on the rm" \
    || { fail "uninstall: the unread state-root link names the native layer"; cat "$d/out.rootunread"; }
fi
fi

# --- 5. uninstall removes ONLY the command, repairs the plugin index, and names
# what it leaves with the command that removes it. The uname stub is placed
if _own residue; then
# after the install so only the uninstall sees "Darwin" (the keychain branch).
d=$(fresh_env uninstall_residue)
mkdir -p "$d/home/.local/bin"
printf '#!/bin/sh\necho mine\n' > "$d/home/.local/bin/ccrelay"   # a neighbour, not ours
run_installer "$d"; rc=$?
(( rc == 0 )) || { fail "residue-case install rc=$rc"; cat "$d/out" }
cfg="$d/home/.config/ccmorph"
[[ "$(<"$d/home/.local/bin/ccrelay")" == *mine* ]] && ok "install: a neighbour ccrelay in ~/.local/bin survives" || fail "install: deleted ~/.local/bin/ccrelay"
printf 'type=apikey\napi_key=keychain:work.api_key\nbase_url=https://example.invalid\n' > "$cfg/work.conf"
printf 'type=sub\n' > "$cfg/home.conf"
mkdir -p "$d/home/.local/state/ccmorph/usage" "$d/home/.claude/plugins/marketplaces/example"
# How Claude Code records a plugin installed from a profile session: the profile's
# spelling of the shared store, which dangles once the state root is deleted.
print -r -- '{"example": {"source": {"source": "github", "repo": "owner/repo"}, "installLocation": "'"$cfg"'/profiles/work/plugins/marketplaces/example"}}' \
  > "$d/home/.claude/plugins/known_marketplaces.json"
# The shared session history (#177): claude's transcripts, prompt history and
# paste cache live here for every profile — residue the report must name with a
# removal command, or cleanup as told leaves conversations behind (#810).
mkdir -p "$d/home/.claude/projects/-tmp-demo" "$d/home/.claude/paste-cache"
printf '{"type":"user","message":"seeded"}\n' > "$d/home/.claude/projects/-tmp-demo/session.jsonl"
printf '{"display":"seeded prompt"}\n' > "$d/home/.claude/history.jsonl"
printf 'seeded paste' > "$d/home/.claude/paste-cache/abcd1234"
printf '#!/bin/sh\necho Darwin\n' > "$d/bin/uname"; chmod +x "$d/bin/uname"
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" \
  sh "$REPO/install.sh" --uninstall >"$d/out" 2>&1; rc=$?
(( rc == 0 )) && ok "uninstall: exits 0 with residue to report" || { fail "uninstall rc=$rc"; cat "$d/out" }
[[ ! -e "$d/home/.local/bin/ccmorph" && -e "$d/home/.local/bin/ccrelay" ]] \
  && ok "uninstall: removes the command and nothing else in ~/.local/bin" || fail "uninstall: touched more than ccmorph in ~/.local/bin"
grep -qF "\"$d/home/.claude/plugins/marketplaces/example\"" "$d/home/.claude/plugins/known_marketplaces.json" \
  && ok "uninstall: the plugin index points at ~/.claude/plugins again" || { fail "uninstall: plugin index still spelled through the profile"; cat "$d/home/.claude/plugins/known_marketplaces.json" }
[[ -f "$cfg/work.conf" && -f "$cfg/home.conf" && -d "$d/home/.local/state/ccmorph" ]] \
  && ok "uninstall: state root and usage receipts are left in place" || fail "uninstall: deleted user state"
[[ -f "$d/home/.claude/history.jsonl" && -f "$d/home/.claude/projects/-tmp-demo/session.jsonl" \
   && -f "$d/home/.claude/paste-cache/abcd1234" ]] \
  && ok "uninstall: names the shared history but removes none of it" || fail "uninstall: deleted shared session history"
grep -qF "$cfg  (2 profiles," "$d/out" && ok "uninstall: names the state root and counts its profiles" || { fail "uninstall: state root not named"; cat "$d/out" }
# The default state root is the install directory: its line names the runnable
# program copy beside the profiles, and the copy is still there (#810).
grep -qxF "  $cfg  (2 profiles, their credentials and session history, and ccmorph's own program files: bin, libexec, share, install.sh)" "$d/out" \
  && [[ -x "$cfg/bin/ccmorph" && -x "$cfg/libexec/ccmorph-core" ]] \
  && ok "uninstall: the state root's line names the installed code it holds" || { fail "uninstall: the state root's line hides the installed code"; cat "$d/out" }
grep -qF "$d/home/.claude/history.jsonl, $d/home/.claude/projects, $d/home/.claude/paste-cache  (shared session history" "$d/out" \
  && ok "uninstall: names the shared session history under ~/.claude" || { fail "uninstall: shared session history not named"; cat "$d/out" }
grep -qF "$d/home/.local/state/ccmorph  (usage receipts)" "$d/out" && ok "uninstall: names the usage receipts" || { fail "uninstall: usage dir not named"; cat "$d/out" }
grep -qxF "  rm -rf $cfg $d/home/.local/state/ccmorph $d/home/.claude/history.jsonl $d/home/.claude/projects $d/home/.claude/paste-cache" "$d/out" \
  && ok "uninstall: prints the rm covering state, receipts and shared history" || { fail "uninstall: rm line wrong"; cat "$d/out" }
grep -qxF "  security delete-generic-password -s ccmorph -a work.api_key" "$d/out" \
  && ok "uninstall: prints the keychain delete for each ref in the confs" || { fail "uninstall: keychain line missing"; cat "$d/out" }
(( $(grep -c 'security delete-generic-password' "$d/out") == 1 )) && ok "uninstall: one keychain line per ref, none for a plain conf" || fail "uninstall: keychain line count"
# No usage dir and a Linux uname: neither line appears, and the rm names one path.
# The uname is stubbed, not assumed: on a macOS runner the real one says Darwin.
d=$(fresh_env uninstall_bare)
run_installer "$d"; rc=$?
(( rc == 0 )) || { fail "bare-uninstall install rc=$rc"; cat "$d/out" }
printf 'type=apikey\napi_key=keychain:work.api_key\n' > "$d/home/.config/ccmorph/work.conf"
printf '#!/bin/sh\necho Linux\n' > "$d/bin/uname"; chmod +x "$d/bin/uname"
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" \
  sh "$REPO/install.sh" --uninstall >"$d/out" 2>&1
grep -qxF "  $d/home/.config/ccmorph  (1 profiles, their credentials and session history, and ccmorph's own program files: bin, libexec, share, install.sh)" "$d/out" \
  && ok "uninstall: a bare home's state root line names the installed code too" || { fail "uninstall: bare state root line wrong"; cat "$d/out" }
grep -qxF "  rm -rf $d/home/.config/ccmorph" "$d/out" && ! grep -q 'usage receipts\|keychain\|shared session history' "$d/out" \
  && ok "uninstall: lists only what exists (no usage dir, no shared history, no keychain off macOS)" || { fail "uninstall: listed residue that is not there"; cat "$d/out" }
# macOS with no keychain reference in any conf: the grep finds nothing, and that
# must not end the uninstall mid-report (it did, under set -e).
d=$(fresh_env uninstall_darwin_plain)
run_installer "$d"; rc=$?
(( rc == 0 )) || { fail "darwin-plain install rc=$rc"; cat "$d/out" }
printf 'type=token\ntoken=canary\n' > "$d/home/.config/ccmorph/work.conf"
printf '#!/bin/sh\necho Darwin\n' > "$d/bin/uname"; chmod +x "$d/bin/uname"
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" \
  sh "$REPO/install.sh" --uninstall >"$d/out" 2>&1; rc=$?
(( rc == 0 )) && grep -qF 'profiles' "$d/out" && grep -qxF "  rm -rf $d/home/.config/ccmorph" "$d/out" && ! grep -q keychain "$d/out" \
  && ok "uninstall: macOS with no keychain refs still reports in full and exits 0" || { fail "uninstall: macOS without keychain refs rc=$rc"; cat "$d/out" }
fi

# --- 5b. CCMORPH_STATE_DIR moves the profiles: the report names the redirected root
if _own statedir; then
# The runtime derives the state root from CCMORPH_STATE_DIR, so
# on a host that sets it the confs, credentials and profile homes live under the
# redirected root, while ~/.config/ccmorph holds only the installed code. The
# uninstall names what it leaves: the redirected root as the state root (its
# profiles counted there, its keychain refs read from there, the rm spelled for
# it), the code dir as code — never as the profiles' home — and the plugin
# repair walks the redirected profile homes (#143).
d=$(fresh_env uninstall_state_dir)
run_installer "$d"; rc=$?
(( rc == 0 )) || { fail "state-dir install rc=$rc"; cat "$d/out" }
cfg="$d/home/.config/ccmorph"          # what the install wrote: the code
state="$d/moved-state"                 # where the runtime keeps the profiles
mkdir -p "$state"
printf 'type=apikey\napi_key=keychain:team.api_key\n' > "$state/team.conf"
printf 'type=sub\n' > "$state/home.conf"
mkdir -p "$d/home/.claude/plugins/marketplaces/example"
# A plugin recorded under the profile's spelling of the shared store, through
# the REDIRECTED profile home — the path that dangles once the state root goes.
print -r -- '{"example": {"source": {"source": "github", "repo": "owner/repo"}, "installLocation": "'"$state"'/profiles/team/plugins/marketplaces/example"}}' \
  > "$d/home/.claude/plugins/known_marketplaces.json"
printf '#!/bin/sh\necho Darwin\n' > "$d/bin/uname"; chmod +x "$d/bin/uname"
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" CCMORPH_STATE_DIR="$state" \
  sh "$REPO/install.sh" --uninstall >"$d/out" 2>&1; rc=$?
(( rc == 0 )) && ok "state-dir uninstall: exits 0" || { fail "state-dir uninstall rc=$rc"; cat "$d/out" }
[[ -f "$state/team.conf" && -f "$state/home.conf" ]] \
  && ok "state-dir uninstall: leaves the redirected state in place" || fail "state-dir uninstall: deleted redirected state"
grep -qF "$state  (2 profiles," "$d/out" \
  && ok "state-dir uninstall: names the redirected root and counts its profiles" || { fail "state-dir uninstall: redirected root not named"; cat "$d/out" }
grep -qxF "  $cfg  (the installed code)" "$d/out" \
  && ok "state-dir uninstall: names the code dir as code, not as the profiles' home" || { fail "state-dir uninstall: code dir line wrong"; cat "$d/out" }
grep -qxF "  $state  (2 profiles, their credentials and session history)" "$d/out" \
  && ok "state-dir uninstall: the redirected root holds no code and its line says none" || { fail "state-dir uninstall: redirected root line wrong"; cat "$d/out" }
grep -qxF "  rm -rf $state $cfg" "$d/out" \
  && ok "state-dir uninstall: the rm names both roots" || { fail "state-dir uninstall: rm line wrong"; cat "$d/out" }
# Every printed entry is promised: the guide's uninstall sentence must cover the
# separate installed-code line this redirect report just printed (#810).
if sed -n '/^## Updating/,/^## /p' "$REPO/docs/guide.md" | grep -qF 'installed code'; then
  ok "the guide promises the installed-code entry the redirect report prints"
else
  fail "the guide omits the installed-code entry printed above"
fi
grep -qxF "  security delete-generic-password -s ccmorph -a team.api_key" "$d/out" \
  && ok "state-dir uninstall: keychain refs are read off the redirected confs" || { fail "state-dir uninstall: keychain line missing"; cat "$d/out" }
# A login-scoped item needs an explicit keychain even if it is not in the
# search list. The legacy command above still uses that list.
printf 'type=apikey\napi_key=%s\n' 'keychain:login.fixture.team.api_key' > "$state/team.conf"
command tee "$d/bin/security" >/dev/null <<'SECURITY_STUB'
#!/bin/sh
[ "$1" = login-keychain ] || exit 1
printf '    "/fixture/login with spaces.keychain-db"\n'
SECURITY_STUB
chmod +x "$d/bin/security"
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" CCMORPH_STATE_DIR="$state" \
  sh "$REPO/install.sh" --uninstall >"$d/login-out" 2>&1
login_delete="  security delete-generic-password -s ccmorph -a login.fixture.team.api_key '/fixture/login with spaces.keychain-db'"
grep -qxF "$login_delete" "$d/login-out" \
  && ok "state-dir uninstall: explicitly targets the login keychain" \
  || { fail "state-dir uninstall: login keychain target missing"; cat "$d/login-out"; }
grep -qF "\"$d/home/.claude/plugins/marketplaces/example\"" "$d/home/.claude/plugins/known_marketplaces.json" \
  && ok "state-dir uninstall: the plugin repair walks the redirected profile homes" \
  || { fail "state-dir uninstall: plugin index still spelled through the profile"; cat "$d/home/.claude/plugins/known_marketplaces.json" }

# --- 5c. the redirect came AFTER the profiles: the code dir holds them too (#165)
# A later CCMORPH_STATE_DIR moves nothing (docs: Where state lives), so at
# uninstall team.conf, its keychain ref and its profile home are still under
# ~/.config/ccmorph, beside the code the install wrote. The report must count
# and name them as kept user data — never as code alone — read their keychain
# refs, and offer the directory under that honest name: following the printed
# cleanup must never delete a profile the report did not name — and the plugin
# repair must walk those pre-override profile homes too, or the index still
# names plugin files the printed rm deletes (#187).
d=$(fresh_env uninstall_prior_profiles)
run_installer "$d"; rc=$?
(( rc == 0 )) || { fail "prior-profiles install rc=$rc"; cat "$d/out" }
cfg="$d/home/.config/ccmorph"          # the code, and the pre-override profiles
state="$d/moved-state"                 # where the runtime looks now
printf 'type=apikey\napi_key=keychain:team.api_key\n' > "$cfg/team.conf"
mkdir -p "$cfg/profiles/team" "$state"
# A plugin installed from that pre-override profile session, recorded under the
# profile's spelling of the shared store — through the CODE DIR's profiles
# root, the path the rm line below deletes.
mkdir -p "$d/home/.claude/plugins/marketplaces/example"
print -r -- '{"example": {"source": {"source": "github", "repo": "owner/repo"}, "installLocation": "'"$cfg"'/profiles/team/plugins/marketplaces/example"}}' \
  > "$d/home/.claude/plugins/known_marketplaces.json"
printf '#!/bin/sh\necho Darwin\n' > "$d/bin/uname"; chmod +x "$d/bin/uname"
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" CCMORPH_STATE_DIR="$state" \
  sh "$REPO/install.sh" --uninstall >"$d/out" 2>&1; rc=$?
(( rc == 0 )) && ok "prior-profiles uninstall: exits 0" || { fail "prior-profiles uninstall rc=$rc"; cat "$d/out" }
[[ -f "$cfg/team.conf" && -d "$cfg/profiles/team" ]] \
  && ok "prior-profiles uninstall: leaves the pre-override profile in place" || fail "prior-profiles uninstall: deleted the pre-override profile"
grep -qF "$state  (0 profiles," "$d/out" \
  && ok "prior-profiles uninstall: names the redirected root with its own count" || { fail "prior-profiles uninstall: redirected root not named"; cat "$d/out" }
grep -qF "$cfg  (the installed code, and 1 profile(s), their credentials and session history" "$d/out" \
  && ok "prior-profiles uninstall: counts and names the pre-override profiles as user data, never as code alone" \
  || { fail "prior-profiles uninstall: code dir named as code alone"; cat "$d/out" }
grep -qxF "  security delete-generic-password -s ccmorph -a team.api_key" "$d/out" \
  && ok "prior-profiles uninstall: names the pre-override profile's keychain item" || { fail "prior-profiles uninstall: keychain line missing"; cat "$d/out" }
grep -qxF "  rm -rf $state $cfg" "$d/out" \
  && ok "prior-profiles uninstall: the rm names both roots under the honest naming above" \
  || { fail "prior-profiles uninstall: rm line wrong"; cat "$d/out" }
grep -qF "\"$d/home/.claude/plugins/marketplaces/example\"" "$d/home/.claude/plugins/known_marketplaces.json" \
  && ok "prior-profiles uninstall: the plugin repair walks the pre-override profile homes too" \
  || { fail "prior-profiles uninstall: plugin index still spelled through the pre-override profile"; cat "$d/home/.claude/plugins/known_marketplaces.json" }

fi

# --- 5f. XDG_CONFIG_HOME cannot hide the runtime from the command (#834)
if _own xdg; then
# The README names $XDG_CONFIG_HOME/ccmorph as the state root, and the runtime
# honours it for STATE — but the launcher also followed it for CODE discovery:
# the installer wrote the runtime under the config dir as it saw it AT INSTALL
# TIME, so a later run that exports the variable elsewhere searched a root
# holding nothing and never the one holding everything, and every command —
# even `ccmorph --version` — died with "cannot find the library". The install
# records where it put the runtime, beside the command that must find it, and
# the documented default root stays searched, so the variable moves state
# (5b–5e) and never breaks discovery.

run_version() {  # $1 = case dir; remaining args: extra env assignments
  env -i HOME="$1/home" ZDOTDIR="$1/home" PATH="$1/home/.local/bin:$1/bin:/usr/bin:/bin" \
    "${@:2}" ccmorph --version >"$1/out" 2>"$1/err"
}

# (a) the issue's case: install with the variable unset, run under an exported root.
d=$(fresh_env xdg_run_moved)
run_installer "$d"; rc=$?
(( rc == 0 )) || { fail "xdg-run: install rc=$rc"; cat "$d/out"; }
[[ -x "$d/home/.config/ccmorph/libexec/ccmorph-core" ]] \
  && ok "xdg-run: install placed the runtime under ~/.config" || fail "xdg-run: no runtime under ~/.config"
run_version "$d" XDG_CONFIG_HOME="$d/home/otherxdg"; rc=$?
(( rc == 0 )) && grep -qE '^ccmorph [0-9]' "$d/out" \
  && ok "xdg-run: --version answers under an exported XDG_CONFIG_HOME" \
  || { fail "xdg-run: --version died under an exported XDG_CONFIG_HOME (rc=$rc)"; cat "$d/err"; }
# A pre-record install — or any install whose record is gone — must still
# answer: the documented default root stays searched without any record.
rm -f "$d/home/.local/bin/.ccmorph-libdir"
run_version "$d" XDG_CONFIG_HOME="$d/home/otherxdg"; rc=$?
(( rc == 0 )) && grep -qE '^ccmorph [0-9]' "$d/out" \
  && ok "xdg-run: --version answers with no record file" \
  || { fail "xdg-run: --version died with no record file (rc=$rc)"; cat "$d/err"; }
# A record that is not an absolute path is a mistake or a tamper, not a path
# to chase: skipped, never fatal, never sourced.
print -r -- 'not a directory' > "$d/home/.local/bin/.ccmorph-libdir"
run_version "$d" XDG_CONFIG_HOME="$d/home/otherxdg"; rc=$?
(( rc == 0 )) && grep -qE '^ccmorph [0-9]' "$d/out" \
  && ok "xdg-run: a garbage record is skipped, not followed" \
  || { fail "xdg-run: --version died on a garbage record (rc=$rc)"; cat "$d/err"; }

# (b) the mirrored case: install under an exported root, run without the variable.
d=$(fresh_env xdg_install_moved)
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin:/opt/homebrew/bin" \
  XDG_CONFIG_HOME="$d/home/otherxdg" sh "$REPO/install.sh" >"$d/out" 2>&1 </dev/null; rc=$?
(( rc == 0 )) || { fail "xdg-install: install rc=$rc"; cat "$d/out"; }
[[ -x "$d/home/otherxdg/ccmorph/libexec/ccmorph-core" && ! -e "$d/home/.config/ccmorph/libexec" ]] \
  && ok "xdg-install: the runtime lives only under the exported root" \
  || fail "xdg-install: runtime not where the exported XDG_CONFIG_HOME put it"
[[ "$(readlink "$d/home/.local/bin/ccmorph")" == "$d/home/otherxdg/ccmorph/libexec/ccmorph-core" ]] \
  && ok "xdg-install: the command links to the core where the install put it" \
  || fail "xdg-install: the command does not link to the installed core"
run_version "$d"; rc=$?
(( rc == 0 )) && grep -qE '^ccmorph [0-9]' "$d/out" \
  && ok "xdg-install: --version answers with the variable gone" \
  || { fail "xdg-install: --version died with the variable gone (rc=$rc)"; cat "$d/err"; }

# (c) the runtime removed from under the command: the link dangles and the
# command fails rather than running some other install.
rm -rf "$d/home/otherxdg"
run_version "$d"; rc=$?
(( rc != 0 )) \
  && ok "xdg-missing: a runtime nowhere fails" || fail "xdg-missing: no failure with no runtime (rc=$rc)"

# (d) uninstall with the variable gone: the report resolves the install root
# through the record BEFORE the record leaves with the command, so the profile
# count, the plugin repair and the printed cleanup name the root where they
# actually live, not the empty root the environment spells now (the #834
# review finding: the launcher honoured the record and uninstall forgot it).
d=$(fresh_env xdg_uninstall)
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin:/opt/homebrew/bin" \
  XDG_CONFIG_HOME="$d/home/otherxdg" sh "$REPO/install.sh" >"$d/out" 2>&1 </dev/null; rc=$?
(( rc == 0 )) || { fail "xdg-uninstall: install rc=$rc"; cat "$d/out"; }
state="$d/home/otherxdg/ccmorph"
printf 'type=apikey\napi_key=keychain:team.api_key\n' > "$state/team.conf"
mkdir -p "$state/profiles/team" "$d/home/.claude/plugins/marketplaces/example"
print -r -- '{"example": {"source": {"source": "github", "repo": "owner/repo"}, "installLocation": "'"$state"'/profiles/team/plugins/marketplaces/example"}}' \
  > "$d/home/.claude/plugins/known_marketplaces.json"
# The command, not the installer file: `ccmorph uninstall` is what the user
# runs, and the launcher that finds the runtime is what hands it to the
# install.sh beside the found lib (the gate's repro shape).
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/home/.local/bin:$d/bin:/usr/bin:/bin" \
  ccmorph uninstall >"$d/out" 2>&1; rc=$?
(( rc == 0 )) && grep -qF "Removed $d/home/.local/bin/ccmorph." "$d/out" \
  && ok "xdg-uninstall: exits 0 with the variable gone" || { fail "xdg-uninstall rc=$rc"; cat "$d/out"; }
grep -qF "$state  (the installed code, and 1 profile(s), their credentials and session history" "$d/out" \
  && ok "xdg-uninstall: names the recorded root and counts the profile kept there" \
  || { fail "xdg-uninstall: recorded root not named/counted"; cat "$d/out"; }
grep -qxF "  rm -rf $d/home/.config/ccmorph $state" "$d/out" \
  && ok "xdg-uninstall: the printed cleanup names both roots" \
  || { fail "xdg-uninstall: cleanup line wrong"; cat "$d/out"; }
grep -qF "\"$d/home/.claude/plugins/marketplaces/example\"" "$d/home/.claude/plugins/known_marketplaces.json" \
  && ok "xdg-uninstall: the plugin repair walked the recorded profile home" \
  || { fail "xdg-uninstall: plugin index still spelled through the profile"; cat "$d/home/.claude/plugins/known_marketplaces.json"; }
[[ ! -e "$d/home/.local/bin/.ccmorph-libdir" ]] \
  && ok "xdg-uninstall: the record leaves with the command" || fail "xdg-uninstall: the record survived"
fi

# --- 5d. an EQUIVALENT spelling of the code dir is not a redirect (#187)
if _own linkspell; then

# "Is the state root elsewhere?" is a question about directories, not strings
# (the rule the copy step applies to CONFIG_REAL): a CCMORPH_STATE_DIR that
# spells the config dir with a trailing slash, through a symlinked parent, or
# as a symlink itself names ONE directory. A string compare counted it as a
# redirect, so the same profiles, keychain refs and rm targets were printed
# twice. The report then names and rms the config dir's own spelling: rm on a
# symlink removes only the link, so a state root that IS one must never be the
# spelling the printed cleanup carries.
for spell in slash link leaf; do
  d=$(fresh_env "uninstall_equiv_$spell")
  run_installer "$d"; rc=$?
  (( rc == 0 )) || { fail "equiv-$spell install rc=$rc"; cat "$d/out" }
  cfg="$d/home/.config/ccmorph"
  state="$cfg/"                        # slash: the same directory, trailing /
  if [[ "$spell" == link ]]; then      # link: the same directory via a symlinked parent
    ln -s "$d/home" "$d/home-link"
    state="$d/home-link/.config/ccmorph"
  fi
  if [[ "$spell" == leaf ]]; then      # leaf: the state root itself is a symlink
    ln -s "$cfg" "$d/state-link"
    state="$d/state-link"
  fi
  printf 'type=apikey\napi_key=keychain:team.api_key\n' > "$cfg/team.conf"
  mkdir -p "$cfg/profiles/team"
  # A plugin recorded under the PLAIN spelling of the same directory, from a
  # session that ran before the override took the other spelling: the repair
  # must walk that spelling too, or the entry dangles once the rm runs (#187).
  mkdir -p "$d/home/.claude/plugins/marketplaces/example"
  print -r -- '{"example": {"source": {"source": "github", "repo": "owner/repo"}, "installLocation": "'"$cfg"'/profiles/team/plugins/marketplaces/example"}}' \
    > "$d/home/.claude/plugins/known_marketplaces.json"
  printf '#!/bin/sh\necho Darwin\n' > "$d/bin/uname"; chmod +x "$d/bin/uname"
  env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" CCMORPH_STATE_DIR="$state" \
    sh "$REPO/install.sh" --uninstall >"$d/out" 2>&1; rc=$?
  (( rc == 0 )) && ok "equiv-$spell uninstall: exits 0" || { fail "equiv-$spell uninstall rc=$rc"; cat "$d/out" }
  [[ -f "$cfg/team.conf" ]] \
    && ok "equiv-$spell uninstall: leaves the profile in place" || fail "equiv-$spell uninstall: deleted the profile"
  grep -qF "$cfg  (1 profiles," "$d/out" \
    && ok "equiv-$spell uninstall: names the one directory once, by its own spelling" \
    || { fail "equiv-$spell uninstall: state root line wrong"; cat "$d/out" }
  grep -qF 'the installed code' "$d/out" \
    && { fail "equiv-$spell uninstall: the same directory counted as a redirect"; cat "$d/out" } \
    || ok "equiv-$spell uninstall: an equivalent spelling is not a redirect"
  grep -qxF "  rm -rf $cfg" "$d/out" \
    && ok "equiv-$spell uninstall: the rm names the directory, never a link to it" \
    || { fail "equiv-$spell uninstall: rm line wrong"; cat "$d/out" }
  (( $(grep -c 'security delete-generic-password' "$d/out") == 1 )) \
    && ok "equiv-$spell uninstall: one keychain line for the one profile" \
    || { fail "equiv-$spell uninstall: keychain line count"; cat "$d/out" }
  grep -qF "\"$d/home/.claude/plugins/marketplaces/example\"" "$d/home/.claude/plugins/known_marketplaces.json" \
    && ok "equiv-$spell uninstall: the plugin repair walks the plain spelling too" \
    || { fail "equiv-$spell uninstall: plugin index still spelled through the plain spelling"; cat "$d/home/.claude/plugins/known_marketplaces.json" }
  # The printed cleanup, run as printed: on a spelling that is itself a link,
  # rm removes the link and leaves the directory behind — the report must hand
  # rm a path whose removal removes the data it names.
  rm_target="$(grep -F '  rm -rf ' "$d/out" | head -1)"
  rm_target="${rm_target#  rm -rf }"
  [[ -n "$rm_target" ]] && rm -rf "$rm_target"
  [[ ! -e "$cfg" ]] \
    && ok "equiv-$spell uninstall: the printed rm removes the directory" \
    || fail "equiv-$spell uninstall: the printed rm left the directory behind"
done

# --- 5e. a link's spelling never reaches the rm line (#207)
# rm on a symlink removes only the link, so the printed cleanup must carry the
# directory a link names, whichever root is the link: a redirected state root,
# the same with a trailing slash or through a second link, the config dir itself,
# a state root that links at a symlinked config dir, and the usage receipts.
for spell in state slash chain config equiv usage; do
  d=$(fresh_env "uninstall_rm_$spell")
  run_installer "$d"; rc=$?
  (( rc == 0 )) || { fail "rm-$spell install rc=$rc"; cat "$d/out" }
  cfg="$d/home/.config/ccmorph"
  target="$d/elsewhere/data"           # where the link leads: the data under test
  mkdir -p "$target"
  link="$d/state-link"
  state_env=()
  case "$spell" in
    state|slash) ln -s "$target" "$link"; state_env=(CCMORPH_STATE_DIR="$link") ;;
    chain) ln -s "$target" "$d/hop"; ln -s "$d/hop" "$link"; state_env=(CCMORPH_STATE_DIR="$link") ;;
    config|equiv) rmdir "$target"; mv "$cfg" "$target"; ln -s "$target" "$cfg"; link="$cfg" ;;
    usage) link="$d/home/.local/state/ccmorph"; mkdir -p "${link:h}"; ln -s "$target" "$link" ;;
  esac
  [[ "$spell" == slash ]] && state_env=(CCMORPH_STATE_DIR="$link/")
  if [[ "$spell" == equiv ]]; then
    ln -s "$cfg" "$d/state-link"; state_env=(CCMORPH_STATE_DIR="$d/state-link")
  fi
  real="${target:A}"
  if [[ "$spell" == usage ]]; then
    mkdir -p "$real/usage"; label='(usage receipts)'
  else
    printf 'type=apikey\napi_key=keychain:team.api_key\n' > "$real/team.conf"
    mkdir -p "$real/profiles/team"; label='(1 profiles,'
    # A plugin recorded under the TARGET's spelling, from a session that ran on the
    # directory itself: it dangles once the printed rm deletes that directory.
    mkdir -p "$d/home/.claude/plugins/marketplaces/example"
    print -r -- '{"example": {"source": {"source": "github", "repo": "owner/repo"}, "installLocation": "'"$real"'/profiles/team/plugins/marketplaces/example"}}' \
      > "$d/home/.claude/plugins/known_marketplaces.json"
  fi
  env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" "${state_env[@]}" \
    sh "$REPO/install.sh" --uninstall >"$d/out" 2>&1; rc=$?
  (( rc == 0 )) && ok "rm-$spell uninstall: exits 0" || { fail "rm-$spell uninstall rc=$rc"; cat "$d/out" }
  grep -qF "  $real  $label" "$d/out" \
    && ok "rm-$spell uninstall: the report names the directory the link leads to" \
    || { fail "rm-$spell uninstall: report line wrong"; cat "$d/out" }
  grep -qxF "$link is a symlink to $real and stays: it is yours to remove." "$d/out" \
    && ok "rm-$spell uninstall: the link is named beside the cleanup" \
    || { fail "rm-$spell uninstall: the link is named nowhere"; cat "$d/out" }
  if [[ "$spell" != usage ]]; then
    grep -qF "\"$d/home/.claude/plugins/marketplaces/example\"" "$d/home/.claude/plugins/known_marketplaces.json" \
      && ok "rm-$spell uninstall: the plugin repair walks the target's spelling" \
      || { fail "rm-$spell uninstall: plugin index still spelled through the target"; cat "$d/home/.claude/plugins/known_marketplaces.json" }
  fi
  rm_line="$(grep -F '  rm -rf ' "$d/out")"
  [[ "$rm_line" != *"$link"* ]] \
    && ok "rm-$spell uninstall: the rm line never carries the link" \
    || { fail "rm-$spell uninstall: the rm line carries the link: $rm_line" }
  # The printed cleanup, run exactly as printed.
  eval "$rm_line"
  [[ ! -e "$target" ]] \
    && ok "rm-$spell uninstall: the printed rm removes the data" \
    || fail "rm-$spell uninstall: the printed rm left $target behind"
done

# A link whose target cannot be reached (the volume is unmounted) has only itself
# to remove: the report says where it led, so nothing there is left named nowhere.
# The caller's spelling never reaches the rm line — `rm -rf` on a dangling link
# spelled with a trailing slash exits 0 and leaves the link — and a readlink
# that fails must not end the uninstall before the report (#219).
for dspell in plain slash broken; do
  d=$(fresh_env "uninstall_rm_dangling_$dspell")
  run_installer "$d"; rc=$?
  (( rc == 0 )) || { fail "dangling-$dspell install rc=$rc"; cat "$d/out" }
  ln -s "$d/unmounted/state" "$d/state-link"
  dstate="$d/state-link"
  [[ "$dspell" == slash ]] && dstate="$dstate/"
  if [[ "$dspell" == broken ]]; then
    # A readlink that fails: the link is still one the rm must remove, and the
    # report must still reach the end.
    printf '#!/bin/sh\nexit 1\n' > "$d/bin/readlink"; chmod +x "$d/bin/readlink"
  fi
  want="$d/unmounted/state"
  [[ "$dspell" == broken ]] && want="an unreadable target"
  env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" CCMORPH_STATE_DIR="$dstate" \
    sh "$REPO/install.sh" --uninstall >"$d/out" 2>&1; rc=$?
  (( rc == 0 )) && grep -qF "$d/state-link is a symlink to $want, which does not exist now" "$d/out" \
    && ok "dangling-$dspell uninstall: names where the link led and exits 0" \
    || { fail "dangling-$dspell uninstall rc=$rc"; cat "$d/out" }
  grep -qF "To remove those too:" "$d/out" \
    && ok "dangling-$dspell uninstall: prints the report in full" \
    || { fail "dangling-$dspell uninstall: report cut short"; cat "$d/out" }
  rm_line="$(grep -F '  rm -rf ' "$d/out")"
  eval "$rm_line"
  [[ ! -L "$d/state-link" ]] \
    && ok "dangling-$dspell uninstall: the printed rm removes the link" \
    || { fail "dangling-$dspell uninstall: the printed rm left the link behind"; cat "$d/out" }
done

# A dangling usage-receipts link is named on the report and removed by the
# printed cleanup like a dangling state root: a path that tests as a symlink and
# not as a directory is still one the uninstall must name (#219).
d=$(fresh_env uninstall_usage_dangling)
run_installer "$d"; rc=$?
(( rc == 0 )) || { fail "dangling-usage install rc=$rc"; cat "$d/out" }
link="$d/home/.local/state/ccmorph"
mkdir -p "${link:h}"
ln -s "$d/unmounted/usage" "$link"
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" \
  sh "$REPO/install.sh" --uninstall >"$d/out" 2>&1; rc=$?
(( rc == 0 )) && grep -qxF "  $link  (usage receipts)" "$d/out" \
  && ok "dangling-usage uninstall: names the usage link on the report" \
  || { fail "dangling-usage uninstall rc=$rc"; cat "$d/out" }
grep -qF "$link is a symlink to $d/unmounted/usage, which does not exist now" "$d/out" \
  && ok "dangling-usage uninstall: says where the link led" \
  || { fail "dangling-usage uninstall: link named nowhere"; cat "$d/out" }
rm_line="$(grep -F '  rm -rf ' "$d/out")"
eval "$rm_line"
[[ ! -L "$link" ]] \
  && ok "dangling-usage uninstall: the printed rm removes the link" \
  || { fail "dangling-usage uninstall: the printed rm left the link behind"; cat "$d/out" }

# A link whose target cannot be asked is not a dangling link (the #204 rule):
# a mount answering EACCES here, a stalled volume in the field, means nothing in
# it could be read. The report must say so, count no profiles as fact, name the
# target unread on the rm line, and leave the link (#219).
d=$(fresh_env uninstall_rm_unreached)
run_installer "$d"; rc=$?
(( rc == 0 )) || { fail "unreached-link install rc=$rc"; cat "$d/out" }
data="$d/locked/state"
mkdir -p "$data/profiles/team"
print -r -- 'type=apikey' > "$data/team.conf"
ln -s "$data" "$d/state-link"
chmod 000 "$d/locked"
if [[ -r "$d/locked" ]]; then
  # Running as root reads through mode 000 and the stat cannot be made to fail.
  chmod 755 "$d/locked"
  ok "unreached-link uninstall: not run, this user reads through mode 000"
else
  env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" CCMORPH_STATE_DIR="$d/state-link" \
    sh "$REPO/install.sh" --uninstall >"$d/out" 2>&1; rc=$?
  chmod 755 "$d/locked"   # before any assert: the case dir must stay deletable
  (( rc == 0 )) && ok "unreached-link uninstall: exits 0" || { fail "unreached-link uninstall rc=$rc"; cat "$d/out" }
  grep -qxF "$d/state-link is a symlink to $data, which could not be reached (EACCES): nothing in it could be read or counted above, and the rm names it unread; the link stays: it is yours to remove." "$d/out" \
    && ok "unreached-link uninstall: says the target could not be reached" \
    || { fail "unreached-link uninstall: report line wrong"; cat "$d/out" }
  grep -qF "does not exist now" "$d/out" \
    && { fail "unreached-link uninstall: reported as dangling"; cat "$d/out" } \
    || ok "unreached-link uninstall: not reported as dangling"
  grep -qF "0 profiles" "$d/out" \
    && { fail "unreached-link uninstall: counted profiles it could not read"; cat "$d/out" } \
    || ok "unreached-link uninstall: counts no profiles it could not read"
  grep -qxF "  $data  (not read, so its profiles, credentials and session history are not counted)" "$d/out" \
    && ok "unreached-link uninstall: names the target as unread" \
    || { fail "unreached-link uninstall: root line wrong"; cat "$d/out" }
  rm_line="$(grep -F '  rm -rf ' "$d/out")"
  [[ "$rm_line" == *" $data"* && "$rm_line" != *"$d/state-link"* ]] \
    && ok "unreached-link uninstall: the rm names the target, never the link" \
    || { fail "unreached-link uninstall: rm line wrong: $rm_line"; cat "$d/out" }
  eval "$rm_line"
  [[ ! -e "$data" ]] \
    && ok "unreached-link uninstall: once the target answers, the printed rm removes it" \
    || fail "unreached-link uninstall: the printed rm left $data behind"
fi

fi

# --- 5f. a shared-history store link hands rm nothing but history (#810) -----
# ~/.claude/history.jsonl, projects and paste-cache may each be a symlink. The
# rm names where one leads only when that target is the store moved elsewhere:
# the store's own name and kind, outside ~/.claude, and not /, the home,
# ~/.claude or the plugin store, nor above any of them. Every other target —
# and a link that cannot be followed — leaves only the link on the rm, the
# target named on its own line and left intact. No install needed: the
# uninstall report runs on a bare home.
if _own histlink; then
hl_case() {  # $1 = case name; prints a fresh case dir holding home/.claude
  local c="$TMP/histlink/$1"; mkdir -p "$c/home/.claude"; print -r -- "$c"
}
hl_run() {  # $1 = case dir: uninstall on its home; report in $1/out, rm line in $1/rm
  local rc
  env -i HOME="$1/home" ZDOTDIR="$1/home" PATH=/usr/bin:/bin \
    sh "$REPO/install.sh" --uninstall >"$1/out" 2>&1; rc=$?
  (( rc == 0 )) || { fail "histlink: ${1:t}: uninstall rc=$rc"; cat "$1/out" }
  grep -F '  rm -rf ' "$1/out" >"$1/rm" || :
}
hl_link_only() {  # $1 = case dir, $2 = store, $3 = the resolved target
  local rm=" $(<"$1/rm") "
  [[ "$rm" == *" $1/home/.claude/$2 "* && "$rm" != *" $3 "* ]] \
    && grep -qF "$1/home/.claude/$2 is a symlink to $3, which this report cannot vouch for as session history" "$1/out" \
    && [[ -e "$3" ]] \
    && ok "histlink: ${1:t}: the rm names only the link; the target is named beside it and kept" \
    || { fail "histlink: ${1:t}: the rm reaches a target that is not provably history"; cat "$1/out" }
}
hl_follow() {  # $1 = case dir: runs the printed rm, only when every operand lies inside the case dir
  local -a ops; local o
  ops=(${(z)"$(<"$1/rm")"}); ops=(${(Q)ops[3,-1]})
  for o in "${ops[@]}"; do [[ "$o" == "$1"/* || "$o" == "${1:A}"/* ]] || return 1; done
  rm -rf -- "${ops[@]}"
}

# Targets that are not the store moved elsewhere: the layer itself, /, the
# home, the plugin store, a same-name dir inside ~/.claude, a renamed dir, a
# native file, the wrong kind, and a directory above a relocated plugin store.
c=$(hl_case dot); mkdir -p "$c/home/.claude/plugins"; touch "$c/home/.claude/settings.json"
ln -s . "$c/home/.claude/projects"; hl_run "$c"; hl_link_only "$c" projects "${c:A}/home/.claude"
hl_follow "$c" && [[ -f "$c/home/.claude/settings.json" && -d "$c/home/.claude/plugins" && ! -L "$c/home/.claude/projects" ]] \
  && ok "histlink: dot: following the printed rm keeps native settings and plugins" \
  || { fail "histlink: dot: following the printed rm deleted native claude files"; cat "$c/out" }
c=$(hl_case root); ln -s / "$c/home/.claude/projects"; hl_run "$c"; hl_link_only "$c" projects /
c=$(hl_case home); ln -s .. "$c/home/.claude/projects"; hl_run "$c"; hl_link_only "$c" projects "${c:A}/home"
c=$(hl_case plugins); mkdir -p "$c/home/.claude/plugins"; ln -s plugins "$c/home/.claude/projects"
hl_run "$c"; hl_link_only "$c" projects "${c:A}/home/.claude/plugins"
c=$(hl_case inside); mkdir -p "$c/home/.claude/sub/projects"; ln -s sub/projects "$c/home/.claude/projects"
hl_run "$c"; hl_link_only "$c" projects "${c:A}/home/.claude/sub/projects"
c=$(hl_case config); mkdir -p "$c/home/.config/other"; ln -s "$c/home/.config" "$c/home/.claude/projects"
hl_run "$c"; hl_link_only "$c" projects "${c:A}/home/.config"
c=$(hl_case renamed); mkdir -p "$c/claude-projects-target/-tmp-demo"; ln -s "$c/claude-projects-target" "$c/home/.claude/projects"
hl_run "$c"; hl_link_only "$c" projects "${c:A}/claude-projects-target"
c=$(hl_case claudejson); print -r -- '{}' >"$c/home/.claude.json"; ln -s ../.claude.json "$c/home/.claude/history.jsonl"
hl_run "$c"; hl_link_only "$c" history.jsonl "${c:A}/home/.claude.json"
c=$(hl_case kind); mkdir -p "$c/ext/history.jsonl"; ln -s "$c/ext/history.jsonl" "$c/home/.claude/history.jsonl"
hl_run "$c"; hl_link_only "$c" history.jsonl "${c:A}/ext/history.jsonl"
c=$(hl_case above); mkdir -p "$c/x/projects/plugins"
ln -s "$c/x/projects/plugins" "$c/home/.claude/plugins"; ln -s "$c/x/projects" "$c/home/.claude/projects"
hl_run "$c"; hl_link_only "$c" projects "${c:A}/x/projects"

# A link that cannot be followed: the rm carries only the link, never the
# lexical spelling of where it leads (here `locked/..`, which is ~/.claude).
if (( EUID != 0 )); then
  c=$(hl_case unread); mkdir -p "$c/home/.claude/locked" "$c/home/.claude/plugins"
  ln -s locked/.. "$c/home/.claude/projects"; chmod 000 "$c/home/.claude/locked"
  hl_run "$c"; chmod 755 "$c/home/.claude/locked"
  rm_line=" $(<"$c/rm") "
  [[ "$rm_line" == *" $c/home/.claude/projects "* && "$rm_line" != *"/.claude "* ]] \
    && grep -qF "$c/home/.claude/projects is a symlink to locked/.., which could not be followed" "$c/out" \
    && ok "histlink: unread: the rm names only the link, never where it would lead" \
    || { fail "histlink: unread: the rm names an unread target"; cat "$c/out" }
fi

# The store moved elsewhere, under its own name: the rm names the target, the
# link is named beside it — on another disk, inside the home, and as a file.
c=$(hl_case moved); mkdir -p "$c/ext/projects/-tmp-demo"; print x >"$c/ext/projects/-tmp-demo/session.jsonl"
ln -s "$c/ext/projects" "$c/home/.claude/projects"; hl_run "$c"
rm_line=" $(<"$c/rm") "
[[ "$rm_line" == *" ${c:A}/ext/projects "* && "$rm_line" != *" $c/home/.claude/projects "* ]] \
  && grep -qF "  ${c:A}/ext/projects  (shared session history" "$c/out" \
  && grep -qxF "$c/home/.claude/projects is a symlink to ${c:A}/ext/projects and stays: it is yours to remove." "$c/out" \
  && ok "histlink: moved: a store moved elsewhere is named and removed by its target" \
  || { fail "histlink: moved: the moved store is not on the rm"; cat "$c/out" }
hl_follow "$c" && [[ ! -e "$c/ext/projects" ]] \
  && ok "histlink: moved: following the printed rm removes the moved transcripts" \
  || { fail "histlink: moved: following the printed rm left the transcripts"; cat "$c/out" }
c=$(hl_case movedhome); mkdir -p "$c/home/claude-store/projects/-x"; ln -s ../claude-store/projects "$c/home/.claude/projects"
hl_run "$c"; rm_line=" $(<"$c/rm") "
[[ "$rm_line" == *" ${c:A}/home/claude-store/projects "* ]] \
  && ok "histlink: movedhome: a store moved elsewhere inside the home is named by its target" \
  || { fail "histlink: movedhome: a store moved inside the home is not on the rm"; cat "$c/out" }
c=$(hl_case movedfile); mkdir -p "$c/ext"; print x >"$c/ext/history.jsonl"; ln -s "$c/ext/history.jsonl" "$c/home/.claude/history.jsonl"
hl_run "$c"; rm_line=" $(<"$c/rm") "
[[ "$rm_line" == *" ${c:A}/ext/history.jsonl "* ]] \
  && ok "histlink: movedfile: a prompt history moved elsewhere is named by its target" \
  || { fail "histlink: movedfile: the moved prompt history is not on the rm"; cat "$c/out" }

# ~/.claude itself a symlink, with real stores in it: they are named as
# spelled — rm reaches through the parent link to the stores alone.
c=$(hl_case layerlink); rmdir "$c/home/.claude"; mkdir -p "$c/native/projects/-x" "$c/native/plugins"
print x >"$c/native/history.jsonl"; touch "$c/native/settings.json"; ln -s "$c/native" "$c/home/.claude"
hl_run "$c"; rm_line=" $(<"$c/rm") "
[[ "$rm_line" == *" $c/home/.claude/history.jsonl $c/home/.claude/projects "* && "$rm_line" != *"$c/native"* ]] \
  && ok "histlink: layerlink: stores in a linked ~/.claude are named as spelled" \
  || { fail "histlink: layerlink: rm line wrong"; cat "$c/out" }
hl_follow "$c" && [[ ! -e "$c/native/projects" && ! -e "$c/native/history.jsonl" && -f "$c/native/settings.json" && -d "$c/native/plugins" ]] \
  && ok "histlink: layerlink: following the printed rm removes the history and keeps the rest" \
  || { fail "histlink: layerlink: following the printed rm removed the wrong files"; cat "$c/out" }
fi

# --- 5g. no printed rm reaches native claude, its plugins or the home (#810) ---
# Whatever spelled an operand — a trailing `/`, `//` or `/.`, a `..` past a
# link, a state root that IS ~/.claude, the home or a directory inside
# ~/.claude, or a plugin store or ~/.claude linked into the state root —
# following the printed `rm -rf` leaves the home, ~/.claude, its settings and
# its plugins in place. A state-root link is cut to the link itself; any other
# operand that would reach them stays on the kept list, is left off the rm and
# is named on its own line. No install needed: the report runs on a bare home.
if _own rmguard; then
rg_case() {  # $1 = case name; prints a fresh case dir: home/.claude with settings and a plugin
  local c="$TMP/rmguard/$1"
  mkdir -p "$c/home/.claude/plugins/marketplaces/example" "$c/home/.config"
  print -r -- '{}' >"$c/home/.claude/settings.json"
  print -r -- "$c"
}
rg_run() {  # $1 = case dir, rest = env assignments: uninstall; report in $1/out, rm line in $1/rm
  local c="$1" rc; shift
  env -i HOME="$c/home" ZDOTDIR="$c/home" PATH=/usr/bin:/bin "$@" \
    sh "$REPO/install.sh" --uninstall >"$c/out" 2>&1; rc=$?
  (( rc == 0 )) || { fail "rmguard: ${c:t}: uninstall rc=$rc"; cat "$c/out" }
  grep -F '  rm -rf ' "$c/out" >"$c/rm" || :
}
rg_follow() {  # $1 = case dir: runs the printed rm, only when every operand lies inside the case dir
  local -a ops; local o
  [[ -s "$1/rm" ]] || return 0
  ops=(${(z)"$(<"$1/rm")"}); ops=(${(Q)ops[3,-1]})
  for o in "${ops[@]}"; do
    # The spelling lies inside, and so does the directory the kernel resolves
    # its `..` against: a spelling can start with the case dir and still leave
    # it once a `..` sits after a symlink.
    [[ "$o" == "$1"/* || "$o" == "${1:A}"/* ]] || return 1
    [[ "${o:h:P}" == "$1" || "${o:h:P}" == "$1"/* || "${o:h:P}" == "${1:A}" || "${o:h:P}" == "${1:A}"/* ]] || return 1
  done
  rm -rf -- "${ops[@]}"
}
rg_native_kept() {  # $1 = case dir: follows the printed rm, then checks the home and native claude through their spelled paths
  if rg_follow "$1" && [[ -d "$1/home" && -f "$1/home/.claude/settings.json" \
       && -d "$1/home/.claude/plugins/marketplaces/example" ]]; then
    ok "rmguard: ${1:t}: following the printed rm keeps the home, native settings and plugins"
  else
    fail "rmguard: ${1:t}: following the printed rm deleted the home or native claude files"; cat "$1/out"
  fi
}
rg_left_off() {  # $1 = case dir, $2 = the operand as the report spells it
  if [[ ! -s "$1/rm" ]] && grep -qF "  $2  (" "$1/out" && grep -qF "$2 is left off the rm" "$1/out" \
     && ! grep -qxF 'To remove those too:' "$1/out" && ! grep -qF "$2 is a symlink to" "$1/out"; then
    ok "rmguard: ${1:t}: the root stays on the kept list, off the rm, and is named on its own line"
  else
    fail "rmguard: ${1:t}: the rm still names a root that reaches native claude or the home"; cat "$1/out"
  fi
}

# A state-root link to ~/.claude spelled with `/`, `//` or `/.`: the rm names
# the link alone, without the slash, and following it removes only the link.
for rg_sp in slash:/ dslash:// dot:/.; do
  c=$(rg_case "${rg_sp%%:*}"); ln -s "$c/home/.claude" "$c/state"
  rg_run "$c" CCMORPH_STATE_DIR="$c/state${rg_sp#*:}"
  if [[ "$(<"$c/rm")" == "  rm -rf $c/state" ]] \
     && grep -qF "$c/state is a symlink to ${c:A}/home/.claude, which sits inside ~/.claude or contains it" "$c/out"; then
    ok "rmguard: ${c:t}: the rm names the state-root link alone, without the slash"
  else
    fail "rmguard: ${c:t}: the rm follows the state-root link into ~/.claude"; cat "$c/out"
  fi
  rg_native_kept "$c"
  [[ ! -L "$c/state" ]] && ok "rmguard: ${c:t}: following the printed rm removes the link" \
    || { fail "rmguard: ${c:t}: the printed rm left the link"; cat "$c/out" }
done

# A state root that is ~/.claude itself, with and without a trailing slash.
c=$(rg_case claude); rg_run "$c" CCMORPH_STATE_DIR="$c/home/.claude"
rg_left_off "$c" "$c/home/.claude"; rg_native_kept "$c"
c=$(rg_case claudeslash); rg_run "$c" CCMORPH_STATE_DIR="$c/home/.claude/"
rg_left_off "$c" "$c/home/.claude/"; rg_native_kept "$c"
# A state root that is the home.
c=$(rg_case home); rg_run "$c" CCMORPH_STATE_DIR="$c/home"
rg_left_off "$c" "$c/home"; rg_native_kept "$c"
# A native directory inside ~/.claude: spelled plainly, through a link to
# ~/.claude, and as `..` past a link into it (lexically the case dir, so only a
# physical resolution sees ~/.claude).
c=$(rg_case agents); mkdir -p "$c/home/.claude/agents"; rg_run "$c" CCMORPH_STATE_DIR="$c/home/.claude/agents"
rg_left_off "$c" "$c/home/.claude/agents"; rg_native_kept "$c"
[[ -d "$c/home/.claude/agents" ]] && ok "rmguard: agents: native agents survive" || fail "rmguard: agents: native agents deleted"
c=$(rg_case parent); mkdir -p "$c/home/.claude/agents"; ln -s "$c/home/.claude" "$c/lnk"
rg_run "$c" CCMORPH_STATE_DIR="$c/lnk/agents"; rg_left_off "$c" "$c/lnk/agents"; rg_native_kept "$c"
c=$(rg_case dotdot); mkdir -p "$c/home/.claude/x"; ln -s "$c/home/.claude/x" "$c/lnk"
rg_run "$c" CCMORPH_STATE_DIR="$c/lnk/.."; rg_left_off "$c" "$c/lnk/.."; rg_native_kept "$c"
# ~/.claude itself a symlink, named as the state root: the link is native
# claude's way in, so it stays off the rm too.
c=$(rg_case claudelink); mv "$c/home/.claude" "$c/native"; ln -s "$c/native" "$c/home/.claude"
rg_run "$c" CCMORPH_STATE_DIR="$c/home/.claude"; rg_left_off "$c" "$c/home/.claude"; rg_native_kept "$c"
# The default root holding the plugin store, or ~/.claude itself, through a link.
c=$(rg_case pluginsinroot); mkdir -p "$c/home/.config/ccmorph"
mv "$c/home/.claude/plugins" "$c/home/.config/ccmorph/plugins"; ln -s ../.config/ccmorph/plugins "$c/home/.claude/plugins"
rg_run "$c"; rg_left_off "$c" "$c/home/.config/ccmorph"; rg_native_kept "$c"
c=$(rg_case claudeinroot); mkdir -p "$c/home/.config/ccmorph"
mv "$c/home/.claude" "$c/home/.config/ccmorph/native"; ln -s .config/ccmorph/native "$c/home/.claude"
rg_run "$c"; rg_left_off "$c" "$c/home/.config/ccmorph"; rg_native_kept "$c"

# The same directory under another spelling, judged by identity, not by
# string. Each case runs only where the host has that spelling: a
# case-folding filesystem (macOS APFS by default) and a macOS firmlink
# (/System/Volumes/Data). Elsewhere neither exists and the case is skipped.
c=$(rg_case casefold)
if [[ -d "$c/home/.CLAUDE" ]]; then
  rg_run "$c" CCMORPH_STATE_DIR="$c/home/.CLAUDE"; rg_left_off "$c" "$c/home/.CLAUDE"; rg_native_kept "$c"
fi
c=$(rg_case firmlink); rg_fl="/System/Volumes/Data${c:A}"
if [[ -d "$rg_fl/home/.claude" && "$rg_fl/home/.claude" -ef "$c/home/.claude" ]]; then
  rg_run "$c" CCMORPH_STATE_DIR="$rg_fl/home/.claude"; rg_left_off "$c" "$rg_fl/home/.claude"; rg_native_kept "$c"
fi

# An XDG base spelled with a trailing slash, its ccmorph dir a link to
# ~/.claude: the rm names the link alone, in one spelling.
c=$(rg_case xdgslash); mkdir -p "$c/xdg"; ln -s "$c/home/.claude" "$c/xdg/ccmorph"
rg_run "$c" XDG_CONFIG_HOME="$c/xdg/"
[[ "$(<"$c/rm")" == "  rm -rf $c/xdg/ccmorph" ]] && ok "rmguard: xdgslash: the rm names the config link alone" \
  || { fail "rmguard: xdgslash: rm line wrong"; cat "$c/out" }
rg_native_kept "$c"
c=$(rg_case stateslash); mkdir -p "$c/st"; ln -s "$c/home/.claude" "$c/st/ccmorph"
rg_run "$c" XDG_STATE_HOME="$c/st/"; rg_native_kept "$c"
[[ ! -L "$c/st/ccmorph" ]] && ok "rmguard: stateslash: following the printed rm removes the receipts link" \
  || { fail "rmguard: stateslash: the printed rm left the receipts link"; cat "$c/out" }

# A spelling whose `..` sits after a symlink: the kernel resolves it against
# the link's target (`alias/../state` is `actual/state`), while `${1:a}`
# collapses it lexically and names an unrelated entry — here the `state` link
# that ~/.claude itself is reached through. The report must name the root the
# override selects, never that link, and following it must leave native claude
# reachable (#810 gate: an override one reader honours and another forgets).
rg_phys() {  # $1 = case name; prints a case dir: ~/.claude -> state -> native, alias -> actual/child
  local c; c=$(rg_case "$1")
  mkdir -p "$c/actual/child" "$c/actual/state"
  mv "$c/home/.claude" "$c/native"
  ln -s "$c/native" "$c/state"
  ln -s "$c/state" "$c/home/.claude"
  ln -s "$c/actual/child" "$c/alias"
  print -r -- "$c"
}
rg_names() {  # $1 = case dir, $2 = the physical root the rm must name
  local -a ops; local o x named=0
  ops=(${(z)"$(<"$1/rm")"}); ops=(${(Q)ops[3,-1]})
  for o in "${ops[@]}"; do
    x="${o:P}"; x="${x%%/}"
    [[ "$x" == "$2" ]] && named=1
  done
  (( named ))
}
for rg_ps in phys:alias/../state/ physplain:alias/../state physdot:alias/../state/.; do
  rg_n="${rg_ps%%:*}"; c=$(rg_phys "$rg_n")
  rg_run "$c" CCMORPH_STATE_DIR="$c/${rg_ps#*:}"
  rm_line="$(<"$c/rm")"
  if [[ -n "$rm_line" ]] && ! print -r -- " $rm_line " | grep -Eq " $c/state/?([[:space:]]|$)" \
     && rg_names "$c" "${c:A}/actual/state"; then
    ok "rmguard: $rg_n: the rm names the selected root, never the link claude depends on"
  else
    fail "rmguard: $rg_n: the rm names the hop or misses the selected root"; cat "$c/out"
  fi
  rg_native_kept "$c"
  [[ ! -e "$c/actual/state" && -L "$c/state" && -f "$c/home/.claude/settings.json" ]] \
    && ok "rmguard: $rg_n: following the rm removes the selected root and keeps native claude reachable" \
    || { fail "rmguard: $rg_n: following the rm damaged native claude or left the root"; cat "$c/out"; }
done

# The override IS a link ~/.claude is reached through — the immediate hop and
# a two-hop chain: naming it would cut native claude off, so it stays on the
# kept list and off the rm, with a line that says so.
c=$(rg_phys hop); rg_run "$c" CCMORPH_STATE_DIR="$c/state"
rg_left_off "$c" "$c/state"; rg_native_kept "$c"
[[ -L "$c/state" && -f "$c/home/.claude/settings.json" ]] \
  && ok "rmguard: hop: the link ~/.claude is reached through survives" \
  || { fail "rmguard: hop: the printed rm cut ~/.claude off"; cat "$c/out"; }
c=$(rg_phys twohop); ln -s "$c/state" "$c/hop"; rm "$c/home/.claude"; ln -s "$c/hop" "$c/home/.claude"
rg_run "$c" CCMORPH_STATE_DIR="$c/hop"
rg_left_off "$c" "$c/hop"; rg_native_kept "$c"
[[ -L "$c/hop" && -f "$c/home/.claude/settings.json" ]] \
  && ok "rmguard: twohop: a mid-chain link survives" \
  || { fail "rmguard: twohop: the printed rm cut ~/.claude off"; cat "$c/out"; }

# A link ~/.claude is reached through that sits INSIDE a target path, not at
# its end: ~/.claude -> actual/state/native with actual/state itself a link to
# data (#810 gate). Whether the override names that link through `..` past
# another link, plainly, or names a relative target's middle hop — or a real
# root holds such a link — the rm must leave it alone: removing it cuts native
# claude off. Each case dir is resolved (`:P`) so the expected spellings match
# a host whose temp dir sits behind a symlink (macOS /tmp).
rg_hop() {  # $1 = case name; prints a resolved case dir: ~/.claude -> actual/state/native, actual/state -> data, alias -> actual/child
  local c; c=$(rg_case "$1"); c="${c:P}"
  mkdir -p "$c/actual/child" "$c/data"
  mv "$c/home/.claude" "$c/data/native"
  ln -s "$c/data" "$c/actual/state"
  ln -s "$c/actual/state/native" "$c/home/.claude"
  ln -s "$c/actual/child" "$c/alias"
  print -r -- "$c"
}
for rg_ps in midhop:alias/../state/ midhopplain:alias/../state midhopdirect:actual/state; do
  rg_n="${rg_ps%%:*}"; c=$(rg_hop "$rg_n")
  rg_run "$c" CCMORPH_STATE_DIR="$c/${rg_ps#*:}"
  rg_left_off "$c" "$c/actual/state"; rg_native_kept "$c"
  [[ -L "$c/actual/state" && -f "$c/home/.claude/settings.json" ]] \
    && ok "rmguard: $rg_n: the mid-path link ~/.claude is reached through survives" \
    || { fail "rmguard: $rg_n: the printed rm cut ~/.claude off"; cat "$c/out"; }
done
# A relative target whose middle hop is a link: ~/.claude -> ../mid/native.
c=$(rg_case relhop); c="${c:P}"; mkdir -p "$c/data"
mv "$c/home/.claude" "$c/data/native"; ln -s "$c/data" "$c/mid"; ln -s ../mid/native "$c/home/.claude"
rg_run "$c" CCMORPH_STATE_DIR="$c/mid"; rg_left_off "$c" "$c/mid"; rg_native_kept "$c"
# A real root that HOLDS a link ~/.claude is reached through.
c=$(rg_case holdslink); c="${c:P}"; mkdir -p "$c/root" "$c/data"
mv "$c/home/.claude" "$c/data/native"; ln -s "$c/data" "$c/root/lnk"; ln -s "$c/root/lnk/native" "$c/home/.claude"
rg_run "$c" CCMORPH_STATE_DIR="$c/root"; rg_left_off "$c" "$c/root"; rg_native_kept "$c"
[[ -L "$c/root/lnk" ]] && ok "rmguard: holdslink: the link inside the root survives" \
  || { fail "rmguard: holdslink: the printed rm deleted the link inside the root"; cat "$c/out"; }

# A symlink in ~/.claude or its plugin store leads out: settings kept in a
# dotfiles directory, an agents dir linked in, a plugin store moved with a link
# inside it, and ~/.claude.json linked the same way or named as the root. A root
# that holds what one leads to, or lies inside it, stays off the rm.
c=$(rg_case dotfiles); mkdir -p "$c/dots/claude"
mv "$c/home/.claude/settings.json" "$c/dots/claude/settings.json"; ln -s "$c/dots/claude/settings.json" "$c/home/.claude/settings.json"
rg_run "$c" CCMORPH_STATE_DIR="$c/dots"; rg_left_off "$c" "$c/dots"; rg_native_kept "$c"
c=$(rg_case linkedagents); mkdir -p "$c/ext/agents/ccmorph"; print x >"$c/ext/agents/a.md"; ln -s "$c/ext/agents" "$c/home/.claude/agents"
rg_run "$c" CCMORPH_STATE_DIR="$c/ext/agents/ccmorph"; rg_left_off "$c" "$c/ext/agents/ccmorph"; rg_native_kept "$c"
[[ -f "$c/home/.claude/agents/a.md" && -d "$c/ext/agents/ccmorph" ]] && ok "rmguard: linkedagents: the linked agents dir survives" \
  || { fail "rmguard: linkedagents: the printed rm reached the linked agents dir"; cat "$c/out"; }
c=$(rg_case deeplink); mv "$c/home/.claude/plugins" "$c/pl"; ln -s "$c/pl" "$c/home/.claude/plugins"
mkdir -p "$c/vault/cache/x"; ln -s "$c/vault/cache" "$c/pl/cache"
rg_run "$c" CCMORPH_STATE_DIR="$c/vault"; rg_left_off "$c" "$c/vault"; rg_native_kept "$c"
[[ -d "$c/home/.claude/plugins/cache/x" ]] && ok "rmguard: deeplink: what a link in the moved plugin store leads to survives" \
  || { fail "rmguard: deeplink: the printed rm reached the plugin cache"; cat "$c/out"; }
c=$(rg_case chain2); mkdir -p "$c/ext/agents" "$c/vault/sub"; print x >"$c/vault/sub/x.md"
ln -s "$c/ext/agents" "$c/home/.claude/agents"; ln -s "$c/vault/sub" "$c/ext/agents/sub"
rg_run "$c" CCMORPH_STATE_DIR="$c/vault"; rg_left_off "$c" "$c/vault"; rg_native_kept "$c"
[[ -f "$c/home/.claude/agents/sub/x.md" ]] && ok "rmguard: chain2: what a link two links away from ~/.claude leads to survives" \
  || { fail "rmguard: chain2: the printed rm reached a file native claude reads through two links"; cat "$c/out"; }
c=$(rg_case claudejson); mkdir -p "$c/dots"; print -r -- '{}' >"$c/dots/claude.json"; ln -s "$c/dots/claude.json" "$c/home/.claude.json"
rg_run "$c" CCMORPH_STATE_DIR="$c/dots"; rg_left_off "$c" "$c/dots"; rg_native_kept "$c"
[[ -f "$c/home/.claude.json" ]] && ok "rmguard: claudejson: ~/.claude.json survives" \
  || { fail "rmguard: claudejson: the printed rm deleted ~/.claude.json"; cat "$c/out"; }
c=$(rg_case claudejsonroot); print -r -- '{}' >"$c/home/.claude.json"
rg_run "$c" CCMORPH_STATE_DIR="$c/home/.claude.json"; rg_left_off "$c" "$c/home/.claude.json"; rg_native_kept "$c"

# The plugin store linked into the projects store: the rm may name a history
# store, never one that holds the plugin store.
c=$(rg_case storeplugins); mkdir -p "$c/home/.claude/projects"
mv "$c/home/.claude/plugins" "$c/home/.claude/projects/plugins"; ln -s projects/plugins "$c/home/.claude/plugins"
rg_run "$c"
if [[ "$(<"$c/rm")" == "  rm -rf $c/home/.config/ccmorph" ]] && grep -qF "$c/home/.claude/projects is left off the rm" "$c/out"; then
  ok "rmguard: storeplugins: a projects store that holds the plugin store stays off the rm"
else
  fail "rmguard: storeplugins: the rm names a projects store that holds the plugin store"; cat "$c/out"
fi
rg_native_kept "$c"

# The plugin store linked to the home (`~/.claude/plugins -> ..`) or to / (#810
# gate): native claude reads its plugins through that link, and what it reads
# there cannot be listed, so no root reaches the rm — and the home or / is
# still never searched for links.
c=$(rg_case pluginshome); rm -rf "$c/home/.claude/plugins"; mkdir -p "$c/home/marketplaces/example"
print -r -- '{}' >"$c/home/marketplaces/example/plugin.json"; ln -s .. "$c/home/.claude/plugins"
rg_run "$c" CCMORPH_STATE_DIR="$c/home/marketplaces"; rg_left_off "$c" "$c/home/marketplaces"; rg_native_kept "$c"
[[ -f "$c/home/.claude/plugins/marketplaces/example/plugin.json" ]] \
  && ok "rmguard: pluginshome: the plugin files claude reads through the link survive" \
  || { fail "rmguard: pluginshome: the printed rm deleted the plugin files"; cat "$c/out"; }
c=$(rg_case pluginsroot); rm -rf "$c/home/.claude/plugins"; mkdir -p "$c/home/.config/ccmorph/profiles/work"
ln -s / "$c/home/.claude/plugins"
SECONDS=0; rg_run "$c"; rg_t=$SECONDS; rg_left_off "$c" "$c/home/.config/ccmorph"
if (( rg_t < 60 )) && [[ -f "$c/home/.claude/settings.json" && -L "$c/home/.claude/plugins" ]]; then
  ok "rmguard: pluginsroot: a plugin store linked to / reports at once and keeps native claude (${rg_t}s)"
else
  fail "rmguard: pluginsroot: a plugin store linked to / walked / or lost native claude (${rg_t}s)"; cat "$c/out"
fi

# A link that leads into a part of ~/.claude the search never lists — a
# session-history store — is listed as a tree of its own (#810 gate): an agents
# dir linked into the projects store or to the store itself, and a plugin store
# moved into it, each holding a link out to the root. And a narrower directory
# in the home that a link in ~/.claude leads to is listed too. The root stays
# off the rm, and what native claude reads through those links survives.
c=$(rg_case agentsinstore); mkdir -p "$c/home/.claude/projects/sub" "$c/state"; print x >"$c/state/agent.md"
ln -s projects/sub "$c/home/.claude/agents"; ln -s "$c/state/agent.md" "$c/home/.claude/projects/sub/x.md"
rg_run "$c" CCMORPH_STATE_DIR="$c/state"; rg_left_off "$c" "$c/state"; rg_native_kept "$c"
[[ -f "$c/home/.claude/agents/x.md" ]] && ok "rmguard: agentsinstore: the agent claude reads through a link into the projects store survives" \
  || { fail "rmguard: agentsinstore: the printed rm deleted an agent claude reads"; cat "$c/out"; }
c=$(rg_case agentsstore); mkdir -p "$c/home/.claude/projects" "$c/state"; print x >"$c/state/agent.md"
ln -s projects "$c/home/.claude/agents"; ln -s "$c/state/agent.md" "$c/home/.claude/projects/x.md"
rg_run "$c" CCMORPH_STATE_DIR="$c/state"; rg_left_off "$c" "$c/state"; rg_native_kept "$c"
[[ -f "$c/home/.claude/agents/x.md" ]] && ok "rmguard: agentsstore: the agent claude reads through a link to the projects store survives" \
  || { fail "rmguard: agentsstore: the printed rm deleted an agent claude reads"; cat "$c/out"; }
c=$(rg_case pluginsinstore); mkdir -p "$c/home/.claude/projects" "$c/vault/cache/x"
mv "$c/home/.claude/plugins" "$c/home/.claude/projects/plugins"; ln -s projects/plugins "$c/home/.claude/plugins"
ln -s "$c/vault/cache" "$c/home/.claude/projects/plugins/cache"
rg_run "$c" CCMORPH_STATE_DIR="$c/vault"; rg_left_off "$c" "$c/vault"; rg_native_kept "$c"
[[ -d "$c/home/.claude/plugins/cache/x" ]] && ok "rmguard: pluginsinstore: the plugin cache claude reads through a store moved into projects survives" \
  || { fail "rmguard: pluginsinstore: the printed rm deleted the plugin cache"; cat "$c/out"; }
c=$(rg_case agentshome); mkdir -p "$c/home/agents" "$c/state"; print x >"$c/state/agent.md"
ln -s ../agents "$c/home/.claude/agents"; ln -s "$c/state/agent.md" "$c/home/agents/example.md"
rg_run "$c" CCMORPH_STATE_DIR="$c/state"; rg_left_off "$c" "$c/state"; rg_native_kept "$c"
[[ -f "$c/home/.claude/agents/example.md" ]] && ok "rmguard: agentshome: the agent claude reads through ~/agents survives" \
  || { fail "rmguard: agentshome: the printed rm deleted an agent claude reads"; cat "$c/out"; }

# When ~/.claude, or a link found in it, leads to the home or a directory above
# it, nothing bounds what native claude reads there — the search would have to
# list the whole home or disk — so no operand reaches the rm at all, and each
# one's line names the link and the directory it leads to (#810 gate): the
# plugin store linked to the home beside an agents dir linked into the home
# (the gate's fixture), a ~/.claude that is the home, and an inner link to the
# home. A session-history store linked to the home is not such a link: section
# 5f's histlink cases keep its link on the rm.
rg_unbounded() {  # $1 = case dir, $2 = the operand as the report spells it, $3 = the physical directory the link leads to
  rg_left_off "$1" "$2"
  if grep -F "$2 is left off the rm: " "$1/out" | grep -qF " leads to $3, the home or a directory above it"; then
    ok "rmguard: ${1:t}: the line names the link that leads to the home or above and why nothing is on the rm"
  else
    fail "rmguard: ${1:t}: no line names the link that leads to the home or above"; cat "$1/out"
  fi
}
c=$(rg_case pluginsagents); rm -rf "$c/home/.claude/plugins"; mkdir -p "$c/home/marketplaces/example" "$c/home/agents" "$c/state"
print x >"$c/state/agent.md"; ln -s .. "$c/home/.claude/plugins"; ln -s ../agents "$c/home/.claude/agents"
ln -s "$c/state/agent.md" "$c/home/agents/example.md"
rg_run "$c" CCMORPH_STATE_DIR="$c/state"; rg_unbounded "$c" "$c/state" "${c:P}/home"; rg_native_kept "$c"
[[ -f "$c/home/.claude/agents/example.md" ]] && ok "rmguard: pluginsagents: the agent claude reads through ~/agents survives" \
  || { fail "rmguard: pluginsagents: the printed rm deleted an agent claude reads"; cat "$c/out"; }
c=$(rg_case claudehome); mv "$c/home/.claude/settings.json" "$c/home/.claude/plugins" "$c/home/"; rmdir "$c/home/.claude"
ln -s . "$c/home/.claude"; mkdir -p "$c/home/agents" "$c/state"; print x >"$c/state/agent.md"
ln -s "$c/state/agent.md" "$c/home/agents/example.md"
rg_run "$c" CCMORPH_STATE_DIR="$c/state"; rg_unbounded "$c" "$c/state" "${c:P}/home"; rg_native_kept "$c"
[[ -f "$c/home/.claude/agents/example.md" ]] && ok "rmguard: claudehome: the agent claude reads in a ~/.claude that is the home survives" \
  || { fail "rmguard: claudehome: the printed rm deleted an agent claude reads"; cat "$c/out"; }
c=$(rg_case uplink); mkdir -p "$c/home/.config/ccmorph/profiles/work"; ln -s .. "$c/home/.claude/up"
rg_run "$c"; rg_unbounded "$c" "$c/home/.config/ccmorph" "${c:P}/home"; rg_native_kept "$c"

# Controls: links native claude keeps that lead nowhere near ccmorph's files —
# a link inside ~/.claude to a file beside it, a loop, a dangling link, and a
# projects store moved into the state root — never take an ordinary operand
# off the rm.
c=$(rg_case innerlinks); mkdir -p "$c/home/.config/ccmorph/profiles/work" "$c/home/.claude/debug"
print x >"$c/home/.claude/debug/1.txt"; ln -s 1.txt "$c/home/.claude/debug/latest"
ln -s loop "$c/home/.claude/loop"; ln -s "$c/nowhere" "$c/home/.claude/dangling"
rg_run "$c"
if [[ "$(<"$c/rm")" == "  rm -rf $c/home/.config/ccmorph" ]] && ! grep -qF 'is left off the rm' "$c/out"; then
  ok "rmguard: innerlinks: links inside ~/.claude leave the state root on the rm"
else
  fail "rmguard: innerlinks: an inner link took the state root off the rm"; cat "$c/out"
fi
rg_native_kept "$c"
c=$(rg_case histinroot); mkdir -p "$c/home/.config/ccmorph/profiles/work/projects/-x"
ln -s "$c/home/.config/ccmorph/profiles/work/projects" "$c/home/.claude/projects"
rg_run "$c"; rm_line=" $(<"$c/rm") "
if [[ "$rm_line" == *" $c/home/.config/ccmorph "* ]] && ! grep -qF 'is left off the rm' "$c/out"; then
  ok "rmguard: histinroot: a projects store moved into the state root leaves the root on the rm"
else
  fail "rmguard: histinroot: the state root left the rm"; cat "$c/out"
fi
rg_native_kept "$c"

# The guard's tree search stays bounded: it never searches a tree that is the
# home or holds it (it prints no rm instead), and never the history stores.
# ~/.claude linked to /, a link to / inside ~/.claude, and a ~/.claude of a few
# thousand entries and a hundred links each report well inside a minute (one
# report takes about a second).
c=$(rg_case claudetoroot); mv "$c/home/.claude" "$c/native"; ln -s / "$c/home/.claude"
mkdir -p "$c/home/.config/ccmorph/profiles/work"
SECONDS=0; rg_run "$c"; rg_t=$SECONDS
if (( rg_t < 60 )) && [[ ! -s "$c/rm" ]] && grep -qF "$c/home/.config/ccmorph is left off the rm" "$c/out" \
   && [[ -f "$c/native/settings.json" && -L "$c/home/.claude" ]]; then
  ok "rmguard: claudetoroot: ~/.claude linked to / reports at once and the rm names nothing (${rg_t}s)"
else
  fail "rmguard: claudetoroot: ~/.claude linked to / walked / or reached the rm (${rg_t}s)"; cat "$c/out"
fi
c=$(rg_case rootinside); mkdir -p "$c/home/.config/ccmorph/profiles/work"; ln -s / "$c/home/.claude/sysroot"
SECONDS=0; rg_run "$c"; rg_t=$SECONDS
(( rg_t < 60 )) && ok "rmguard: rootinside: a link to / inside ~/.claude reports at once (${rg_t}s)" \
  || { fail "rmguard: rootinside: a link to / inside ~/.claude walked / (${rg_t}s)"; cat "$c/out"; }
rg_unbounded "$c" "$c/home/.config/ccmorph" /; rg_native_kept "$c"
c=$(rg_case bigclaude); mkdir -p "$c/home/.config/ccmorph/profiles/work" "$c/home/.claude/debug/d"{1..20} "$c/ext/t"{1..10}
touch "$c/home/.claude/debug/d"{1..20}"/f"{1..100} "$c/ext/t"{1..10}"/g"{1..20}
for rg_i in {1..90}; do ln -s f1 "$c/home/.claude/debug/d$(( rg_i % 20 + 1 ))/l$rg_i"; done
for rg_i in {1..10}; do ln -s "$c/ext/t$rg_i" "$c/home/.claude/debug/x$rg_i"; done
SECONDS=0; rg_run "$c"; rg_t=$SECONDS
if (( rg_t < 60 )) && [[ "$(<"$c/rm")" == "  rm -rf $c/home/.config/ccmorph" ]] && ! grep -qF 'is left off the rm' "$c/out"; then
  ok "rmguard: bigclaude: a ~/.claude of 2000 files and 100 links reports at once (${rg_t}s)"
else
  fail "rmguard: bigclaude: a large ~/.claude slowed the report or took the root off the rm (${rg_t}s)"; cat "$c/out"
fi
rg_native_kept "$c"

# Control: a plain home keeps every operand — state root, receipts and the
# real history stores — and following the rm removes exactly those.
c=$(rg_case plain); mkdir -p "$c/home/.config/ccmorph/profiles/work" "$c/home/.local/state/ccmorph/usage" "$c/home/.claude/projects/-x"
print x >"$c/home/.claude/history.jsonl"; print x >"$c/home/.claude/projects/-x/s.jsonl"
rg_run "$c"
if [[ "$(<"$c/rm")" == "  rm -rf $c/home/.config/ccmorph $c/home/.local/state/ccmorph $c/home/.claude/history.jsonl $c/home/.claude/projects" ]] \
   && ! grep -qF 'is left off the rm' "$c/out"; then
  ok "rmguard: plain: every ordinary operand stays on the rm"
else
  fail "rmguard: plain: the guard dropped an ordinary operand"; cat "$c/out"
fi
rg_native_kept "$c"
[[ ! -e "$c/home/.config/ccmorph" && ! -e "$c/home/.local/state/ccmorph" && ! -e "$c/home/.claude/history.jsonl" && ! -e "$c/home/.claude/projects" ]] \
  && ok "rmguard: plain: following the printed rm removes the root, receipts and history" \
  || { fail "rmguard: plain: the printed rm left residue"; cat "$c/out" }
fi

# --- 6. a RE-RUN is an update: user state survives, and it says so ----------
if _own rerun; then
# The guarantee people actually care about. Profiles (which now carry their own
# probed/manual context alongside credentials) and local.sh are never in
# COMPONENTS and are gitignored, so they were always safe — but "safe by
# construction" is exactly the kind of property that a later refactor breaks
# silently, and a re-run that looks destructive is one nobody runs twice.
d=$(fresh_env update)
run_installer "$d"; rc=$?
(( rc == 0 )) || { fail "rerun-case install rc=$rc"; cat "$d/out" }
cfg="$d/home/.config/ccmorph"

# User state, as a real install would hold it. Probed/manual context now lives
# INSIDE the owning profile's own conf (context_discovered / context_window.*),
# not in a separate registry file — a re-run must leave that line alone too.
print 'type=apikey\napi_key=sk_test\nbase_url=https://example.invalid\nadapter=true\ncontext_window.claude-opus-5=1000000' > "$cfg/work.conf"
print 'type=sub'                                   > "$cfg/personal.conf"
print 'export CCMORPH_TEST_LOCAL=1'               > "$cfg/local.sh"
print 'active-marker'                              > "$cfg/active"

# The pre-Go-port layout: v0.2's installer placed the four Python helpers in
# libexec/ beside the shim. A session it launched keeps naming
# libexec/ccmorph-adapter in its route spec for a mid-session /model (the shim
# execs it for --ensure-config), so an upgrade that deletes that file breaks
# the switch under the live session (#52).
for h in ccmorph-adapter model-window settings-compose refresh-model-registry gateway-shim; do
  print -r -- "#!/usr/bin/env python3\n# v2-marker-$h" > "$cfg/libexec/$h"
  chmod +x "$cfg/libexec/$h"
done

# An update must not write into the installed shim's file: overwriting a signed Mach-O
# in place leaves a stale code-signature cache and macOS kills it on launch (exit 137).
# A hardlink keeps the old file reachable: it still holds the marker only if the
# installer replaced the shim instead of rewriting it (inode numbers can be reused).
print -n MARK >> "$cfg/libexec/ccmorph-core"
ln "$cfg/libexec/ccmorph-core" "$cfg/old-shim"
run_installer "$d"; rc=$?
[[ "$(tail -c 4 "$cfg/old-shim")" == MARK && "$(tail -c 4 "$cfg/libexec/ccmorph-core")" != MARK ]] \
  && ok "re-run replaces ccmorph-core instead of overwriting it" || fail "re-run overwrote ccmorph-core in place"
rm -f "$cfg/old-shim"
[[ $rc -eq 0 ]] && ok "re-run exits 0" || { fail "re-run rc=$rc"; cat "$d/out" }

# The adapter a running session names survives the upgrade, still executable
# and still the old copy (the new code never writes it): deleting it is what
# turned a live session's /model into a refusal about gateway availability.
[[ -x "$cfg/libexec/ccmorph-adapter" ]] && grep -qF 'v2-marker-ccmorph-adapter' "$cfg/libexec/ccmorph-adapter" \
  && ok "upgrade keeps libexec/ccmorph-adapter for sessions that still run it" \
  || fail "upgrade deleted or replaced libexec/ccmorph-adapter under a live session (#52)"
# The other three retired helpers are dead weight no running process names:
# they are not in any route spec and nothing execs them mid-session.
retired_left=()
for h in model-window settings-compose refresh-model-registry gateway-shim; do
  [[ -e "$cfg/libexec/$h" ]] && retired_left+=("$h")
done
(( ${#retired_left} == 0 )) \
  && ok "upgrade still clears the helpers nothing running names" \
  || fail "upgrade left retired helpers behind: ${retired_left[*]}"

# Every piece of user state survives byte-for-byte.
for f in work.conf personal.conf local.sh active; do
  [[ -f "$cfg/$f" ]] || { fail "re-run destroyed $f"; continue }
done
grep -qF 'sk_test'  "$cfg/work.conf"     && ok "re-run preserved profile credentials" || fail "profile clobbered"
grep -qF 'context_window.claude-opus-5=1000000' "$cfg/work.conf" \
  && ok "re-run preserved the profile's own manual context" || fail "profile's context_window entry clobbered"
grep -qF 'CCMORPH_TEST_LOCAL' "$cfg/local.sh" && ok "re-run preserved local.sh"       || fail "local.sh clobbered"

# And it REPORTS an update rather than claiming a fresh install.
grep -qiF 'fresh install' "$d/out" && fail "re-run still claims 'fresh install'" || ok "re-run does not claim fresh install"
grep -qiE 'reinstalled in place|Updated ccmorph' "$d/out" && ok "re-run reports an update" || { fail "re-run did not report an update"; cat "$d/out" }
grep -qiF 'Preserved:' "$d/out" && ok "re-run names what it preserved" || fail "re-run did not name preserved state"

# And a re-run still leaves the rc alone.
grep -qF '# >>> ccmorph >>>' "$d/home/.zshrc" \
  && fail "re-run wired the rc" || ok "re-run leaves the rc alone"
fi

# --- 6b. a pre-0.5.45 install's version is read from lib/ccmorph.sh ----------
if _own priorversion; then
# An install made before the Go port kept the version in lib/ccmorph.sh, and
# its core predates `--version` — an unknown command: exit 2, nothing on
# stdout. The fallback must fire on the EMPTY ANSWER, not only on a missing
# core, or exactly the installs it exists for report a generic in-place run
# (or, worse, "fresh install") instead of naming both versions.
d=$(fresh_env priorversion)
cfg="$d/home/.config/ccmorph"
mkdir -p "$cfg/libexec" "$cfg/lib"
printf '#!/bin/sh\nexit 2\n' > "$cfg/libexec/ccmorph-core"
chmod +x "$cfg/libexec/ccmorph-core"
printf '_CCMORPH_VERSION="0.5.44"\n' > "$cfg/lib/ccmorph.sh"
new_version=$(sed -n 's/^const Version = "\(.*\)"$/\1/p' "$REPO/cli/version.go")
run_installer "$d"; rc=$?
(( rc == 0 )) && ok "prior version: an update whose core cannot answer --version exits 0" \
  || { fail "prior version: rc=$rc"; cat "$d/out"; }
grep -qxF "Updating ccmorph 0.5.44 -> $new_version" "$d/out" \
  && ok "prior version: the banner names both versions, read from lib/ccmorph.sh" \
  || { fail "prior version: no cross-version banner (want 'Updating ccmorph 0.5.44 -> $new_version')"; cat "$d/out"; }
grep -qxF "Done. Updated ccmorph 0.5.44 -> $new_version." "$d/out" \
  && ok "prior version: the closing report names both versions" \
  || { fail "prior version: closing report does not name the move"; cat "$d/out"; }
grep -qiF 'fresh install' "$d/out" && fail "prior version: an old install is reported as fresh" || ok "prior version: not reported as a fresh install"

# A core that DOES answer wins over the file: the stale line must not name the
# move when the installed core already says what it is.
d=$(fresh_env priorversion_answer)
cfg="$d/home/.config/ccmorph"
mkdir -p "$cfg/libexec" "$cfg/lib"
printf '#!/bin/sh\necho "ccmorph 0.5.44"\n' > "$cfg/libexec/ccmorph-core"
chmod +x "$cfg/libexec/ccmorph-core"
printf '_CCMORPH_VERSION="0.5.30"\n' > "$cfg/lib/ccmorph.sh"
run_installer "$d"; rc=$?
(( rc == 0 )) && ok "prior version: an answering core still installs" || { fail "prior version answer: rc=$rc"; cat "$d/out"; }
grep -qxF "Updating ccmorph 0.5.44 -> $new_version" "$d/out" \
  && ok "prior version: the core's answer outranks the file" \
  || { fail "prior version: the stale file overrode the core's answer"; cat "$d/out"; }

# A readable lib file without the version line must not end the install under
# `set -e` (a no-match grep in an assignment): it just leaves the version empty.
d=$(fresh_env priorversion_noline)
cfg="$d/home/.config/ccmorph"
mkdir -p "$cfg/libexec" "$cfg/lib"
printf '#!/bin/sh\nexit 2\n' > "$cfg/libexec/ccmorph-core"
chmod +x "$cfg/libexec/ccmorph-core"
printf '# a pre-version line library\n' > "$cfg/lib/ccmorph.sh"
run_installer "$d"; rc=$?
(( rc == 0 )) && ok "prior version: a version-less lib/ccmorph.sh does not abort the install" \
  || { fail "prior version no-line: rc=$rc"; cat "$d/out"; }
fi

# --- 6c. a $HOME path with a space does not split _secure's argv -------------
if _own spaces; then
# The release shape (a per-platform core, no plain libexec/ccmorph-core) is the
# one that runs `_secure` through the PLACED bin/ccmorph, so the command's path
# carries $HOME. The source tree sits outside the spaced home, so the only
# space under test is HOME's. A string-built command would split on it into a
# nonexistent program plus an argument and abort the install mid-run.
src="$TMP/space-src"
rm -rf "$src"; mkdir -p "$src"
(cd "$REPO" && tar --exclude=./.git --exclude=./.claude --exclude=./dist --exclude='./libexec/ccmorph-core*' -cf - .) | tar -xf - -C "$src"
_rel_os="${$(uname -s):l}"; _rel_arch="$(uname -m)"
case "$_rel_arch" in x86_64) _rel_arch=amd64 ;; aarch64) _rel_arch=arm64 ;; esac
cp "$REPO/libexec/ccmorph-core" "$src/libexec/ccmorph-core-$_rel_os-$_rel_arch"
new_version=$(sed -n 's/^const Version = "\(.*\)"$/\1/p' "$REPO/cli/version.go")
home="$TMP/space home"
rm -rf "$home"; mkdir -p "$home/home" "$home/bin" "$home/tmp"
printf '#!/bin/sh\nexit 0\n' > "$home/bin/claude"; chmod +x "$home/bin/claude"
env -i HOME="$home/home" ZDOTDIR="$home/home" PATH="$home/bin:/usr/bin:/bin" TMPDIR="$home/tmp" \
  sh "$src/install.sh" >"$home/out" 2>&1 </dev/null; rc=$?
(( rc == 0 )) && ok "space home: the install exits 0" || { fail "space home: rc=$rc"; cat "$home/out"; }
[[ -x "$home/home/.config/ccmorph/libexec/ccmorph-core" && -x "$home/home/.local/bin/ccmorph" ]] \
  && ok "space home: the core and the command are installed" || fail "space home: the install tree is incomplete"
# The installed command runs from the spaced path and speaks for itself.
"$home/home/.local/bin/ccmorph" --version >"$home/version" 2>&1; rc=$?
(( rc == 0 )) && grep -qx "ccmorph $new_version" "$home/version" \
  && ok "space home: the installed command runs from the spaced path" \
  || { fail "space home: installed command rc=$rc: $(<"$home/version")"; }
fi

# --- 6d. an update keeps the mode of the file it replaces --------------------
if _own updatemode; then
# Check data files: executables also get +x after placement, which would
# mix that rule into the mode-preservation assertion.
d=$(fresh_env updatemode)
run_installer "$d"; rc=$?
(( rc == 0 )) || { fail "updatemode install rc=$rc"; cat "$d/out" }
cfg="$d/home/.config/ccmorph"
chmod 640 "$cfg/share/model-catalogue.json"
# Use 0620 rather than 0600 so a plain copy under umask 077 cannot pass.
chmod 620 "$cfg/share/window-sources.json"
run_installer "$d"; rc=$?
(( rc == 0 )) && ok "updatemode: an update over distinctive modes exits 0" \
  || { fail "updatemode: update rc=$rc"; cat "$d/out" }
for fmode in "share/model-catalogue.json:rw-r-----" "share/window-sources.json:rw--w----"; do
  f="${fmode%%:*}"; want="${fmode#*:}"
  got="$(LC_ALL=C ls -ld -- "$cfg/$f" | cut -c2-10)"
  [[ "$got" == "$want" ]] \
    && ok "updatemode: the update kept $f's mode ($want)" \
    || { fail "updatemode: $f reads $got, want $want — the update replaced the mode"; cat "$d/out"; }
done
# A mode copy that fails still lands the file, but SAYS so. A PATH stub chmod
# refuses only the mode copy (its `chmod -- <mode>` form) and passes the
# install's own `chmod +x` calls to the real chmod, so only the promise under
# test degrades.
d=$(fresh_env updatemode_fail)
run_installer "$d"; rc=$?
(( rc == 0 )) || { fail "updatemode-fail install rc=$rc"; cat "$d/out" }
chmod 640 "$d/home/.config/ccmorph/share/model-catalogue.json"
command tee "$d/bin/chmod" >/dev/null <<'CHMOD_STUB'
#!/bin/sh
if [ "$1" = "--" ]; then
  printf '%s\n' "chmod: stub refuses the mode copy" >&2
  exit 1
fi
exec /bin/chmod "$@"
CHMOD_STUB
chmod +x "$d/bin/chmod"
run_installer "$d"; rc=$?
(( rc == 0 )) && ok "updatemode-fail: a refused mode copy does not fail the install" \
  || { fail "updatemode-fail: refused copy failed the install (rc=$rc)"; cat "$d/out" }
grep -qF "could not copy the mode of $d/home/.config/ccmorph/share/model-catalogue.json" "$d/out" \
  && ok "updatemode-fail: the refused mode copy is reported, not swallowed" \
  || { fail "updatemode-fail: the refused mode copy was silent"; cat "$d/out"; }
[[ -f "$d/home/.config/ccmorph/share/model-catalogue.json" ]] \
  && ok "updatemode-fail: the file still lands" || fail "updatemode-fail: the file did not land"
fi

# --- 7. missing optional deps warn, and never install unattended ------------
if _own optdeps; then
# The offer must degrade to a decline when there is no tty: a piped or CI run
# must not block, and must not `brew install` behind the operator's back.
d=$(fresh_env optdeps)
rm -f "$d/bin/fzf"
# A hermetic PATH: the default one carries /opt/homebrew/bin, where this very
# machine has a real cliproxyapi and fzf — so the case would silently test
# "deps present" instead of "deps absent". A `brew` stub IS provided, so the
# offer path is exercised rather than short-circuited by a brew-less host; it
# exits non-zero to prove a declined offer never runs it.
printf '#!/bin/sh\necho "STUB BREW CALLED" >&2\nexit 1\n' > "$d/bin/brew"
chmod +x "$d/bin/brew"
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" \
  sh "$REPO/install.sh" >"$d/out" 2>&1 </dev/null
rc=$?
[[ $rc -eq 0 ]] && ok "missing optional deps do not fail the install" || { fail "optional dep aborted install rc=$rc"; cat "$d/out" }
grep -qF 'cliproxyapi' "$d/out" && ok "absent translator is named" || fail "absent translator not mentioned"
# The note a person on a FIRST install reads: what the translator is FOR, in
# plain words, and that nothing else needs it — never `adapter=true`, a setting
# someone with no profile yet has never seen (#273).
grep -qxF 'note: cliproxyapi not found.' "$d/out" \
  && ok "the translator note headline carries no parenthetical label" || { fail "the translator note headline still has a label"; cat "$d/out" }
grep -qF 'needed only to use non-Anthropic models' "$d/out" && grep -qF 'from a gateway with Claude Code' "$d/out" \
  && ok "the translator note says what the tool is for" || { fail "the translator note does not say what the tool is for"; cat "$d/out" }
grep -qF 'Nothing else needs it' "$d/out" \
  && ok "the translator note says nothing else needs it" || { fail "the note does not say nothing else needs it"; cat "$d/out" }
grep -qF 'adapter=true' "$d/out" \
  && { fail "the translator note still names the adapter=true setting"; cat "$d/out" } \
  || ok "the translator note names no profile setting"
grep -qF 'fzf'         "$d/out" && ok "absent fzf is named"        || fail "absent fzf not mentioned"
grep -qiF 'non-interactive' "$d/out" && ok "non-interactive offer declines loudly" || { fail "offer did not declare itself skipped"; cat "$d/out" }
grep -qF 'STUB BREW CALLED' "$d/out" && fail "declined offer still ran brew" || ok "declined offer never ran brew"
fi

# --- 8. remote mode: run outside a source tree, install from a download -------
if _own remote; then
# `sh -c "$(curl -fsSL .../install.sh)"` and `curl ... | sh` start this script with
# $0 = sh and no repo beside it. The installer must fetch the tree and run ITS
# installer. No network here: a stub curl copies the tarball built in the
# preamble to the path after -o and records its argv.

# 8.1 sh -c "$(cat install.sh)": the documented one-liner shape.
d=$(remote_env remote_c "$TMP/src.tar.gz")
remote_run "$d" cmd; rc=$?
(( rc == 0 )) && ok "remote: sh -c \"\$(cat install.sh)\" exits 0" || { fail "remote sh -c rc=$rc"; cat "$d/out" "$d/err" }
[[ -x "$d/home/.config/ccmorph/libexec/ccmorph-core" ]] \
  && ok "remote: sh -c installs the core" || fail "remote sh -c did not install libexec/ccmorph-core"
[[ -x "$d/home/.local/bin/ccmorph" ]] \
  && ok "remote: sh -c installs the command" || fail "remote sh -c did not install ~/.local/bin/ccmorph"
# The one-liner runs the downloaded tree's installer, so it ships the completion
# through the same DATA_FILES list a clone does.
[[ -f "$d/home/.config/ccmorph/share/zsh/site-functions/_ccmorph" ]] \
  && ok "remote: sh -c installs the zsh completion" || fail "remote sh -c did not install the completion"
grep -qxF "$url_release" "$d/curl.argv" 2>/dev/null \
  && ok "remote: default URL is the latest release, not main" || { fail "remote: curl did not get $url_release"; cat "$d/curl.argv" 2>&1 }
[[ -z "$(print -rl -- "$d"/tmp/ccmorph-install.*(N))" ]] \
  && ok "remote: the temp dir is removed after a successful install" || fail "remote: temp dir left behind"

# 8.2 the same through a pipe (stdin is the script).
d=$(remote_env remote_pipe "$TMP/src.tar.gz")
remote_run "$d" pipe; rc=$?
(( rc == 0 )) && ok "remote: cat install.sh | sh exits 0" || { fail "remote pipe rc=$rc"; cat "$d/out" "$d/err" }
[[ -x "$d/home/.config/ccmorph/libexec/ccmorph-core" && -x "$d/home/.local/bin/ccmorph" ]] \
  && ok "remote: pipe installs library and command" || fail "remote pipe did not install"
# ...and into zsh, which the re-exec block alone would not have covered. Run from
# the case dir: with $0 = zsh the old code took the CWD for the source tree.
d=$(remote_env remote_zsh "$TMP/src.tar.gz")
(cd "$d" && cat "$REPO/install.sh" | env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" TMPDIR="$d/tmp" \
  zsh >"$d/out" 2>"$d/err"); rc=$?
(( rc == 0 )) && [[ -x "$d/home/.config/ccmorph/libexec/ccmorph-core" ]] && grep -qxF "$url_release" "$d/curl.argv" 2>/dev/null \
  && ok "remote: cat install.sh | zsh downloads and installs" || { fail "remote zsh pipe rc=$rc"; cat "$d/out" "$d/err" }

# 8.3 CCMORPH_REF picks the archive.
d=$(remote_env remote_ref "$TMP/src.tar.gz")
remote_run "$d" cmd CCMORPH_REF=v9.9.9; rc=$?
grep -qxF 'https://github.com/akleizor/ccmorph/archive/v9.9.9.tar.gz' "$d/curl.argv" 2>/dev/null \
  && ok "remote: CCMORPH_REF selects the archive" || { fail "remote: CCMORPH_REF=v9.9.9 not in curl argv (rc=$rc)"; cat "$d/curl.argv" 2>&1 }

# 8.4 CCMORPH_INSTALL_URL overrides the whole URL, verbatim — over the release
# default and over a CCMORPH_REF archive alike.
d=$(remote_env remote_url "$TMP/src.tar.gz")
remote_run "$d" cmd CCMORPH_INSTALL_URL=file:///x/y.tgz; rc=$?
grep -qxF 'file:///x/y.tgz' "$d/curl.argv" 2>/dev/null \
  && ok "remote: CCMORPH_INSTALL_URL reaches curl exactly" || { fail "remote: CCMORPH_INSTALL_URL not in curl argv (rc=$rc)"; cat "$d/curl.argv" 2>&1 }
grep -qF 'releases/latest' "$d/curl.argv" 2>/dev/null \
  && fail "remote: the default URL was used alongside the override" || ok "remote: override replaces the release URL"
d=$(remote_env remote_url_ref "$TMP/src.tar.gz")
remote_run "$d" cmd CCMORPH_REF=v9.9.9 CCMORPH_INSTALL_URL=file:///x/y.tgz; rc=$?
grep -qxF 'file:///x/y.tgz' "$d/curl.argv" 2>/dev/null && ! grep -qF 'archive/v9.9.9' "$d/curl.argv" 2>/dev/null \
  && ok "remote: the override also replaces a CCMORPH_REF archive URL" \
  || { fail "remote: the CCMORPH_REF archive was used beside the override (rc=$rc)"; cat "$d/curl.argv" 2>&1 }

# 8.5 neither curl nor wget: say so, fail, leave nothing behind. PATH holds only
# symlinks to the tools the bootstrap needs, so the real curl/wget cannot be found.
d=$(fresh_env remote_nodl)
mkdir -p "$d/pbin" "$d/tmp"
for t in sh tar mktemp dirname rm mkdir cat uname; do ln -s "$(command -v $t)" "$d/pbin/$t"; done
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/pbin" TMPDIR="$d/tmp" \
  sh -c "$(cat "$REPO/install.sh")" >"$d/out" 2>"$d/err" </dev/null; rc=$?
(( rc == 1 )) && ok "remote: no curl and no wget exits 1" || { fail "remote nodl rc=$rc (want 1)"; cat "$d/out" "$d/err" }
grep -qF 'curl' "$d/err" && grep -qF 'wget' "$d/err" \
  && ok "remote: the error names both curl and wget" || { fail "remote nodl error does not name curl and wget"; cat "$d/err" }
[[ -z "$(print -rl -- "$d"/tmp/ccmorph-install.*(N))" ]] \
  && ok "remote: no temp dir left after a missing downloader" || fail "remote nodl left a temp dir"
[[ -z "$(print -rl -- "$d"/home/*(N) "$d"/home/.[a-z]*(N))" ]] \
  && ok "remote: nothing written under HOME when the download cannot start" || fail "remote nodl wrote under HOME"

# 8.6 a download that is not a ccmorph tree is refused, and cleaned up.
d=$(remote_env remote_bad "$TMP/empty.tar.gz")
remote_run "$d" cmd; rc=$?
(( rc == 1 )) && ok "remote: a non-ccmorph tarball exits 1" || { fail "remote bad tarball rc=$rc (want 1)"; cat "$d/out" "$d/err" }
grep -qiF 'not a ccmorph source tree' "$d/err" \
  && ok "remote: the error says it is not a ccmorph tree" || { fail "remote: wrong-tree error missing"; cat "$d/err" }
[[ -z "$(print -rl -- "$d"/tmp/ccmorph-install.*(N))" ]] \
  && ok "remote: no temp dir left after a refused tarball" || fail "remote bad tarball left a temp dir"
[[ ! -e "$d/home/.config/ccmorph" ]] \
  && ok "remote: a refused tarball installs nothing" || fail "remote bad tarball wrote ~/.config/ccmorph"

# 8.7 local mode is untouched: an install from a source tree never downloads.
d=$(remote_env remote_local "$TMP/src.tar.gz")
rm -f "$d/curl.argv"
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" TMPDIR="$d/tmp" \
  sh "$REPO/install.sh" >"$d/out" 2>&1 </dev/null; rc=$?
(( rc == 0 )) && ok "remote: a local zsh install still exits 0" || { fail "local install rc=$rc"; cat "$d/out" }
[[ ! -e "$d/curl.argv" ]] && ok "remote: a local install never calls curl" || fail "local install called curl"
rm -f "$d/curl.argv"
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" TMPDIR="$d/tmp" \
  sh "$REPO/install.sh" >"$d/out" 2>&1 </dev/null; rc=$?
(( rc == 0 )) && [[ ! -e "$d/curl.argv" ]] \
  && ok "remote: a local sh install exits 0 and never calls curl" || { fail "local sh install rc=$rc or it called curl"; cat "$d/out" }

release_clone() {  # $1 = source repo, $2 = clone dir, $3 = tag
  # 8.8's scratch clone as one named setup step (GH-712, the #615 shape): a
  # failure must say which step died and with what stderr, here, instead of
  # surfacing downstream. `git clone` exits 0 on an EMPTY source — the
  # condition is only a stderr warning — so an exit status alone cannot tell a
  # good clone from an empty one; HEAD resolving is the clone's own proof of
  # life, and the tag is verified the same way before anything runs against it.
  local src="$1" dest="$2" tag="$3" err rc
  err=$(git clone -q "$src" "$dest" 2>&1); rc=$?
  (( rc == 0 )) || { print -r -- "git clone $src failed rc=$rc: $err"; return 1; }
  # -q makes rev-parse itself silent, so on failure its output is empty: it
  # must not be captured into $err, or the empty-clone message would say
  # "git clone said:" followed by nothing and drop the warning that names the
  # cause. $err stays the clone's own stderr.
  git -C "$dest" rev-parse --verify -q HEAD >/dev/null 2>&1; rc=$?
  (( rc == 0 )) || { print -r -- "empty clone of $src at $dest: HEAD does not resolve rc=$rc; git clone said: $err"; return 1; }
  err=$(cp "$src/Makefile" "$dest/Makefile" 2>&1) \
    || { print -r -- "copying $src/Makefile into $dest failed: $err"; return 1; }
  err=$(git -C "$dest" tag "$tag" 2>&1); rc=$?
  (( rc == 0 )) || { print -r -- "git tag $tag in $dest failed rc=$rc: $err"; return 1; }
  git -C "$dest" rev-parse --verify -q "refs/tags/$tag" >/dev/null 2>&1 \
    || { print -r -- "tag $tag absent in $dest after git tag rc=$rc"; return 1; }
  # make dist archives only a tag origin/main contains (#928); the throwaway
  # tag sits on the clone's HEAD, so the clone's origin/main is moved there.
  err=$(git -C "$dest" update-ref refs/remotes/origin/main HEAD 2>&1) \
    || { print -r -- "pointing $dest's origin/main at its HEAD failed: $err"; return 1; }
  return 0
}

# 8.8 the default URL names a release asset, so make must build one: dist/
# ccmorph.tar.gz, a stable-name copy of the tag tarball. A release that attaches
# only dist/ccmorph-<tag>.tar.gz leaves the one-liner's default download a 404.
# Built on a throwaway tag in a scratch CLONE — tags are repo-global and shared
# with every other worktree, so the shared namespace is never touched — with the
# working tree's Makefile copied in: the recipe under test is the one beside this
# suite, while the archive content still comes from the tagged commit alone.
# `make release` itself would recurse into this suite (its `test` prerequisite),
# so this exercises the `dist` step release runs after verifying.
reltag=v0.0.0-install-test
if relsetup=$(release_clone "$REPO" "$TMP/relrepo" "$reltag" 2>&1); then
  make -C "$TMP/relrepo" dist TAG="$reltag" DIST="$TMP/reldist" >"$TMP/relmake.out" 2>&1; rc=$?
  (( rc == 0 )) && ok "release: make dist exits 0 on a throwaway tag" \
    || { fail "release: make dist rc=$rc"; cat "$TMP/relmake.out" }
  [[ -s "$TMP/reldist/ccmorph-$reltag.tar.gz" ]] \
    && ok "release: the tag-named tarball is built" || fail "release: dist/ccmorph-$reltag.tar.gz was not built"
  cmp -s "$TMP/reldist/ccmorph-$reltag.tar.gz" "$TMP/reldist/ccmorph.tar.gz" \
    && ok "release: dist/ccmorph.tar.gz is byte-identical to the tag-named tarball" \
    || fail "release: dist/ccmorph.tar.gz is missing or differs from dist/ccmorph-$reltag.tar.gz"
else
  # One failure naming the setup step, not the three downstream assertions
  # an empty clone used to produce (GH-712: make dist rc=2 and two missing
  # tarball FAILs, cause one warning line in the log).
  fail "release: clone setup: $relsetup"
fi

# The empty-source case the HEAD verification exists for, pinned directly:
# a committed-empty repo clones "successfully" (git only warns), which is
# exactly the state that once reached `make dist` and failed there three
# times over. release_clone must refuse it, name the empty clone, and carry
# the clone's own warning line — the message that names the cause is the
# whole point of the helper. The call above, against $REPO, is its rc=0 proof.
git init -q "$TMP/relsrc-empty"
# LC_ALL=C (LANGUAGE emptied too) pins git to its untranslated messages for this
# one call: the match below reads git's own English warning, and a caller's
# translated locale must not turn a correct refusal into a false FAIL.
relsetup=$(export LC_ALL=C LANGUAGE=; release_clone "$TMP/relsrc-empty" "$TMP/relrepo-empty" v0.0.0-empty-clone-test 2>&1); rc=$?
(( rc != 0 )) && [[ "$relsetup" == *'empty clone'* ]] \
  && [[ "$relsetup" == *'cloned an empty repository'* ]] \
  && ok "release: an empty clone fails release_clone, naming the empty clone" \
  || { fail "release_clone accepted an empty source rc=$rc: $relsetup"; }

# 8.9 the release tarball must stay acceptable to a pre-0.5.45 installer.
# `ccmorph update` runs the INSTALLED installer with --remote, and a pre-0.5.45
# installer accepts a download only when lib/ccmorph.sh sits in it (v0.5.44
# install.sh:37,64). The tree has no lib/, so `make dist` stages the marker;
# without it every such update dies "not a ccmorph source tree". Run the real
# v0.5.44 installer from its tag against the tarball just built.
if [[ -s "$TMP/reldist/ccmorph.tar.gz" ]]; then
  if tar tzf "$TMP/reldist/ccmorph.tar.gz" | grep -qxF "ccmorph-$reltag/lib/ccmorph.sh"; then
    ok "mixed-version: make dist stages the lib/ccmorph.sh marker an older installer requires"
  else
    fail "mixed-version: the release tree has no lib/ccmorph.sh — every <=0.5.44 update will be refused"
  fi
  mkdir -p "$TMP/v0.5.44"
  if git -C "$REPO" show v0.5.44:install.sh > "$TMP/v0.5.44/install.sh" 2>/dev/null; then
    d=$(remote_env mixed_version "$TMP/reldist/ccmorph.tar.gz")
    # The home as a <=0.5.44 install left it: the version in lib/ccmorph.sh, and
    # a core that predates --version (unknown command: exit 2, empty stdout).
    mkdir -p "$d/home/.config/ccmorph/libexec" "$d/home/.config/ccmorph/lib"
    printf '#!/bin/sh\nexit 2\n' > "$d/home/.config/ccmorph/libexec/ccmorph-core"
    chmod +x "$d/home/.config/ccmorph/libexec/ccmorph-core"
    git -C "$REPO" show v0.5.44:lib/ccmorph.sh > "$d/home/.config/ccmorph/lib/ccmorph.sh"
    zsh_bin=$(command -v zsh)
    env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" TMPDIR="$d/tmp" \
      CCMORPH_INSTALL_URL="file://$TMP/reldist/ccmorph.tar.gz" \
      "$zsh_bin" "$TMP/v0.5.44/install.sh" --remote >"$d/out" 2>"$d/err" </dev/null; rc=$?
    (( rc == 0 )) && ok "mixed-version: v0.5.44's installer accepts the release and installs it" \
      || { fail "mixed-version: v0.5.44 --remote rc=$rc"; cat "$d/out" "$d/err"; }
    grep -qF 'not a ccmorph source tree' "$d/err" \
      && fail "mixed-version: the older installer refused the release tree" \
      || ok "mixed-version: the older installer does not refuse the release tree"
    [[ -x "$d/home/.local/bin/ccmorph" && -x "$d/home/.config/ccmorph/libexec/ccmorph-core" ]] \
      && ok "mixed-version: the update leaves a working command and core" \
      || fail "mixed-version: the update did not install the command and core"
  else
    fail "mixed-version: the v0.5.44 tag is not in this clone (git fetch --tags origin)"
  fi
else
  fail "mixed-version: no release tarball to hand the older installer"
fi
fi

# --- 9. Windows shells are named and sent to WSL before anything else ----------
if _own windows; then
# Git Bash / MSYS / Cygwin are not a supported platform, and the failure must
# name Windows, not a missing tool. A stub uname stands in for the platform; the message must
# come before remote mode (so no download happens) and before any write to HOME.
for plat in MINGW64_NT-10.0 MSYS_NT-10.0 CYGWIN_NT-10.0; do
  d=$(remote_env "windows_${plat%%_*}" "$TMP/src.tar.gz")
  printf '#!/bin/sh\necho %s\n' "$plat" > "$d/bin/uname"; chmod +x "$d/bin/uname"
  env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" TMPDIR="$d/tmp" \
    sh "$REPO/install.sh" >"$d/out" 2>"$d/err" </dev/null; rc=$?
  (( rc == 1 )) && ok "windows: $plat exits 1" || { fail "windows $plat rc=$rc (want 1)"; cat "$d/out" "$d/err" }
  grep -qF 'WSL' "$d/err" && ok "windows: $plat is pointed at WSL on stderr" || { fail "windows $plat: stderr does not mention WSL"; cat "$d/err" }
  [[ -z "$(print -rl -- "$d"/home/*(N) "$d"/home/.[a-z]*(N))" ]] \
    && ok "windows: $plat writes nothing under HOME" || fail "windows $plat wrote under HOME"
done
# Before remote mode: a piped/-c run on Windows must not reach for the network.
rm -f "$d/curl.argv"
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" TMPDIR="$d/tmp" \
  sh -c "$(cat "$REPO/install.sh")" >"$d/out" 2>"$d/err" </dev/null; rc=$?
(( rc == 1 )) && grep -qF 'WSL' "$d/err" && [[ ! -e "$d/curl.argv" ]] \
  && ok "windows: the check runs before remote mode (no download)" || { fail "windows: remote mode ran first (rc=$rc)"; cat "$d/err" "$d/curl.argv" 2>&1 }
# Without the stub the same invocation still installs.
d=$(fresh_env windows_not)
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" \
  sh "$REPO/install.sh" >"$d/out" 2>&1 </dev/null; rc=$?
(( rc == 0 )) && [[ -x "$d/home/.local/bin/ccmorph" ]] \
  && ok "windows: a Linux/macOS uname still installs" || { fail "non-windows install rc=$rc"; cat "$d/out" }
fi

# --- 10. one install command for the package manager that is there -----------
if _own hint; then
# The package hint sits in the POSIX preamble (the fzf offer and the footer use
# it), so its table is POSIX sh and is tested the same way: the function is cut
# out of install.sh (no process substitution: that is not POSIX and dash rejects it) and
# sourced by a bare sh. PATH holds ONLY the stubs, so the answer cannot depend on
# which package manager the machine running the suite happens to have.
d="$TMP/hint"; mkdir -p "$d"
sed -n '/^_ccm_pkg_hint()/,/^}/p' "$REPO/install.sh" > "$d/hint.sh"
[[ -s "$d/hint.sh" ]] && ok "hint: _ccm_pkg_hint is defined at column 0 in install.sh" || fail "hint: _ccm_pkg_hint not found in install.sh"
hint_for() {  # $1 = package, rest = package managers present (as stubs); prints the hint
  local pkg="$1"; shift
  rm -rf "$d/pbin"; mkdir -p "$d/pbin"
  for m in "$@"; do printf '#!/bin/sh\necho "STUB %s CALLED" >&2\nexit 1\n' "$m" > "$d/pbin/$m"; chmod +x "$d/pbin/$m"; done
  env -i PATH="$d/pbin" "$(command -v sh)" -c ". '$d/hint.sh'; _ccm_pkg_hint $pkg" 2>&1
}
[[ "$(hint_for zsh apt-get)" == 'sudo apt-get install -y zsh' ]] && ok "hint: apt-get -> sudo apt-get install -y zsh" || fail "hint: apt-get gave '$(hint_for zsh apt-get)'"
[[ "$(hint_for zsh dnf)"     == 'sudo dnf install -y zsh' ]]     && ok "hint: dnf -> sudo dnf install -y zsh"         || fail "hint: dnf gave '$(hint_for zsh dnf)'"
[[ "$(hint_for zsh apk)"     == 'sudo apk add zsh' ]]            && ok "hint: apk -> sudo apk add zsh"                || fail "hint: apk gave '$(hint_for zsh apk)'"
[[ "$(hint_for zsh pacman)"  == 'sudo pacman -S zsh' ]]          && ok "hint: pacman -> sudo pacman -S zsh"           || fail "hint: pacman gave '$(hint_for zsh pacman)'"
[[ "$(hint_for zsh zypper)"  == 'sudo zypper install -y zsh' ]]  && ok "hint: zypper -> sudo zypper install -y zsh"   || fail "hint: zypper gave '$(hint_for zsh zypper)'"
[[ "$(hint_for zsh brew)"    == 'brew install zsh' ]]            && ok "hint: brew -> brew install zsh (no sudo)"     || fail "hint: brew gave '$(hint_for zsh brew)'"
[[ "$(hint_for fzf apt-get)" == 'sudo apt-get install -y fzf' ]] && ok "hint: the package name is the argument"       || fail "hint: fzf gave '$(hint_for fzf apt-get)'"
[[ -z "$(hint_for zsh)" ]] && ok "hint: no package manager -> prints nothing" || fail "hint: invented a command with no manager: '$(hint_for zsh)'"
# First found wins, in the order brew, apt-get, dnf, apk, pacman, zypper.
[[ "$(hint_for zsh zypper pacman apk dnf apt-get brew)" == 'brew install zsh' ]] \
  && ok "hint: brew outranks every other manager" || fail "hint: order wrong with everything present"
[[ "$(hint_for zsh zypper pacman apk dnf apt-get)" == 'sudo apt-get install -y zsh' ]] \
  && ok "hint: apt-get outranks dnf, apk, pacman, zypper" || fail "hint: apt-get did not win"
[[ "$(hint_for zsh zypper pacman apk dnf)" == 'sudo dnf install -y zsh' ]] \
  && ok "hint: dnf outranks apk, pacman, zypper" || fail "hint: dnf did not win"
[[ "$(hint_for zsh zypper pacman)" == 'sudo pacman -S zsh' ]] \
  && ok "hint: pacman outranks zypper" || fail "hint: pacman did not win"
[[ "$(hint_for zsh apt-get)" != *'STUB'* ]] && ok "hint: a stub manager is only detected, never run" || fail "hint: ran a package manager"

# The same table, end to end, and zsh is OPTIONAL: a PATH holding every tool
# but zsh installs, and claims no zsh requirement anywhere.
nozsh_run() {  # $1 = case dir
  local d="$1" f t
  rm -rf "$d/sys" "$d/bin"; mkdir -p "$d/sys" "$d/bin" "$d/home"
  # The one required dependency, stubbed; nothing named zsh anywhere on PATH.
  printf '#!/bin/sh\nexit 0\n' >"$d/bin/claude"; chmod +x "$d/bin/claude"
  for f in /usr/bin/*(N) /bin/*(N); do
    t=${f:t}
    [[ "$t" == zsh ]] && continue
    [[ -e "$d/sys/$t" || -L "$d/sys/$t" ]] || ln -s "$f" "$d/sys/$t"
  done
  env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:$d/sys" sh "$REPO/install.sh" >"$d/out" 2>&1 </dev/null
}
d="$TMP/nozsh_install"; nozsh_run "$d"; rc=$?
(( rc == 0 )) && ok "no zsh: the install succeeds" || { fail "no zsh: rc=$rc (want 0)"; cat "$d/out"; }
[[ -x "$d/home/.local/bin/ccmorph" ]] && ok "no zsh: the command is placed" || fail "no zsh: no command placed"
grep -qiF 'requires zsh' "$d/out" && fail "no zsh: still claims zsh is required" || ok "no zsh: no zsh requirement stated"
fi

# --- 11. optional deps are offered through any package manager; required ones named
# These runs need a PATH WITHOUT the host's own package managers (a Linux box has
if _own pkgmgr; then
# apt-get in /usr/bin, which would outrank a dnf stub). $TMP/sys links every tool
# in /usr/bin and /bin except the ones a case must control, so the installer still
# finds cp, grep, chmod and the rest, and the result does not depend on the host.
mkdir -p "$TMP/sys"
zmodload -F zsh/files b:ln 2>/dev/null
sys_excluded=(brew apt-get dnf apk pacman zypper fzf cliproxyapi claude curl wget)
for f in /usr/bin/*(N) /bin/*(N); do
  t=${f:t}
  (( ${sys_excluded[(Ie)$t]} )) && continue
  [[ -e "$TMP/sys/$t" || -L "$TMP/sys/$t" ]] || ln -s "$f" "$TMP/sys/$t"
done
pm_env() {  # $1 = case, rest = package managers to stub; fzf, cliproxyapi absent
  local d; d=$(fresh_env "$1"); shift
  rm -f "$d/bin/fzf"
  for m in "$@"; do printf '#!/bin/sh\necho "STUB %s CALLED" >&2\nexit 1\n' "$m" > "$d/bin/$m"; chmod +x "$d/bin/$m"; done
  print -r -- "$d"
}
pm_run() {  # $1 = case dir
  env -i HOME="$1/home" ZDOTDIR="$1/home" PATH="$1/bin:$TMP/sys" \
    sh "$REPO/install.sh" >"$1/out" 2>&1 </dev/null
}

for pm_case in "apt-get|sudo apt-get install -y fzf" "dnf|sudo dnf install -y fzf" "apk|sudo apk add fzf" \
               "pacman|sudo pacman -S fzf" "zypper|sudo zypper install -y fzf" "brew|brew install fzf"; do
  pm=${pm_case%%|*}; want_cmd=${pm_case#*|}
  d=$(pm_env "pm_$pm" $pm); pm_run "$d"; rc=$?
  (( rc == 0 )) && ok "$pm: a missing fzf does not fail the install" || { fail "$pm: install rc=$rc"; cat "$d/out"; }
  grep -qF "Run yourself: $want_cmd" "$d/out" \
    && ok "$pm: fzf is offered as '$want_cmd'" || { fail "$pm: no offer for '$want_cmd'"; cat "$d/out"; }
  grep -qF "STUB $pm CALLED" "$d/out" && fail "$pm: a declined offer still ran $pm" || ok "$pm: a declined offer never ran $pm"
done
d=$TMP/pm_apt-get
grep -qF 'install -y cliproxyapi' "$d/out" \
  && fail "apt-get: cliproxyapi offered through a manager that does not ship it" || ok "apt-get: cliproxyapi is not offered through apt-get"
grep -qF 'github.com/router-for-me/CLIProxyAPI' "$d/out" \
  && ok "apt-get: cliproxyapi still points at upstream" || fail "apt-get: the upstream link for cliproxyapi is gone"
d=$TMP/pm_brew
grep -qF 'Run yourself: brew install cliproxyapi' "$d/out" \
  && ok "brew: cliproxyapi is still offered through brew" || fail "brew: cliproxyapi offer lost"
grep -qF 'sudo' "$d/out" && fail "brew: a sudo appeared in a brew offer" || ok "brew: no sudo in a brew offer"
# The step the installer offers is the one the core names too (#369): the
# binary embeds it, so `ccmorph add` and `ccmorph doctor` give a brew machine
# the same command the installer does.
if [[ "$(<"$REPO/libexec/ccmorph-core")" == *"brew install cliproxyapi"* ]]; then
  ok "brew: installer and core binary name the same step"
else
  fail "brew: the core binary does not embed the brew step"
fi

# No package manager at all: both notes appear, nothing is offered, install succeeds.
d=$(pm_env pm_none); pm_run "$d"; rc=$?
(( rc == 0 )) && grep -qF 'fzf not found' "$d/out" && ! grep -qF 'Run yourself' "$d/out" \
  && ok "no manager: fzf is named and no command is invented" || { fail "no manager: wrong output (rc=$rc)"; cat "$d/out"; }
# No manager means no brew, so cliproxyapi's step is the brew command beside the
# project page (GH-1041: a brew-first reader gets the command the README names) —
# and the core binary embeds the same answer (#369), so add and doctor answer a
# no-brew machine exactly as the installer does.
grep -qF 'github.com/router-for-me/CLIProxyAPI' "$d/out" \
  && ok "no manager: cliproxyapi is named with its project page" || { fail "no manager: the project page is missing"; cat "$d/out"; }
grep -qF 'brew install cliproxyapi' "$d/out" \
  && ok "no manager: the note names the brew command beside the page" || { fail "no manager: the note lost the brew command"; cat "$d/out"; }
if [[ "$(<"$REPO/libexec/ccmorph-core")" == *"https://github.com/router-for-me/CLIProxyAPI"* ]]; then
  ok "no manager: the core binary carries the same page"
else
  fail "no manager: the core binary does not embed the project page"
fi

# A missing claude is named with where to get it, never with a command; exit 1;
# nothing installed.
d=$(pm_env pm_noclaude apt-get); rm -f "$d/bin/claude"; pm_run "$d"; rc=$?
(( rc == 1 )) && ok "no claude: exits 1" || { fail "no claude: rc=$rc (want 1)"; cat "$d/out"; }
grep -qF -- "$claude_missing" "$d/out" \
  && ok "no claude: says the one sentence, with the setup link" || { fail "no claude: the sentence is missing"; cat "$d/out"; }
# The binary is searched with zsh itself, not grep: macOS grep -F silently
# fails to match a multibyte pattern inside a binary file when no UTF-8
# locale is in the environment, and the sentence carries an em dash.
if [[ "$(<"$REPO/libexec/ccmorph-core")" == *"$claude_missing"* ]]; then
  ok "no claude: installer and core binary carry the same sentence"
else
  fail "no claude: the core binary does not embed the installer's sentence"
fi
grep -qiE 'npm|curl|apt-get install -y claude|brew install claude' "$d/out" \
  && fail "no claude: embeds an install command for another vendor's product" || ok "no claude: no install command for it"
[[ ! -e "$d/home/.config/ccmorph" ]] && ok "no claude: nothing installed" || fail "no claude: wrote ~/.config/ccmorph"
grep -qF 'STUB' "$d/out" && fail "no claude: ran a package manager" || ok "no claude: nothing ran"

# python3 is not a dependency: a PATH without one installs, and the installer never names it.
d=$(pm_env pm_nopy dnf); pm_run "$d"; rc=$?
(( rc == 0 )) && ! grep -qiF 'python' "$d/out" && ! grep -qF 'STUB' "$d/out" \
  && ok "no python3: installs, and python3 is never named" || { fail "no python3: wrong result (rc=$rc)"; cat "$d/out"; }
fi

# --- 12. the PATH hint names the file and the syntax for the user's shell -----
if _own path; then
# ~/.local/bin is not on PATH in these runs (the fake PATH never carries it), so
# the hint fires. It must name the file and print a line the shell can use, and it
# must still never write to a startup file: three rc files are asserted absent.
path_run() {  # $1 = case, $2 = SHELL value ("" = unset), $3 = uname output ("" = real uname), $4 = ZDOTDIR override ("" = home)
  local d; d=$(fresh_env "$1")
  if [[ -n "$3" ]]; then printf '#!/bin/sh\necho %s\n' "$3" > "$d/bin/uname"; chmod +x "$d/bin/uname"; fi
  # Always an explicit assignment: under bash an unset SHELL is replaced from
  # the passwd entry, so "no login shell" must be spelled SHELL=.
  local -a sh_env; sh_env=(SHELL="${2:-}")
  env -i HOME="$d/home" ZDOTDIR="${4:-$d/home}" PATH="$d/bin:/usr/bin:/bin" "${sh_env[@]}" \
    sh "$REPO/install.sh" >"$d/out" 2>&1 </dev/null
  print -r -- "$d"
}
no_rc_written() {  # $1 = case dir
  [[ ! -e "$1/home/.zshrc" && ! -e "$1/home/.bashrc" && ! -e "$1/home/.bash_profile" && ! -e "$1/home/.config/fish/config.fish" && ! -e "$1/zd/.zshrc" ]]
}

d=$(path_run path_fish /usr/bin/fish Linux)
grep -qF "fish_add_path $d/home/.local/bin" "$d/out" \
  && ok "path: fish gets fish_add_path <bin dir>" || { fail "path: fish hint missing"; cat "$d/out"; }
grep -qF "$d/home/.config/fish/config.fish" "$d/out" \
  && ok "path: fish names ~/.config/fish/config.fish" || fail "path: fish config file not named"
grep -qF 'export PATH=' "$d/out" && fail "path: fish was handed a bash-style export" || ok "path: fish is not handed an export line"
grep -qF 'fpath=' "$d/out" && fail "path: fish was handed a zsh completion line" || ok "path: fish gets no completion hint"
no_rc_written "$d" && ok "path: fish run edits no startup file" || fail "path: fish run wrote a startup file"

d=$(path_run path_bash_linux /bin/bash Linux)
grep -qF "$d/home/.bashrc" "$d/out" \
  && ok "path: bash on Linux names ~/.bashrc" || { fail "path: bash/Linux does not name .bashrc"; cat "$d/out"; }
grep -qF "export PATH=\"$d/home/.local/bin:\$PATH\"" "$d/out" \
  && ok "path: bash gets the export line" || fail "path: bash export line missing"
grep -qF 'fpath=' "$d/out" && fail "path: bash was handed a zsh completion line" || ok "path: bash gets no completion hint"
no_rc_written "$d" && ok "path: bash run edits no startup file" || fail "path: bash run wrote a startup file"

d=$(path_run path_bash_mac /bin/bash Darwin)
grep -qF "$d/home/.bash_profile" "$d/out" && ! grep -qF '.bashrc' "$d/out" \
  && ok "path: bash on macOS names ~/.bash_profile" || { fail "path: bash/Darwin does not name .bash_profile"; cat "$d/out"; }
no_rc_written "$d" && ok "path: macOS bash run edits no startup file" || fail "path: macOS bash run wrote a startup file"

d=$(path_run path_zsh /bin/zsh Linux)
grep -qF "$d/home/.zshrc" "$d/out" \
  && ok "path: zsh names ~/.zshrc" || { fail "path: zsh does not name .zshrc"; cat "$d/out"; }
grep -qF "export PATH=\"$d/home/.local/bin:\$PATH\"" "$d/out" \
  && ok "path: zsh gets the export line" || fail "path: zsh export line missing"
grep -qxF "  fpath=($d/home/.config/ccmorph/share/zsh/site-functions \$fpath)" "$d/out" \
  && ok "path: zsh gets the completion fpath line" || { fail "path: zsh completion line missing"; cat "$d/out"; }
no_rc_written "$d" && ok "path: zsh run edits no startup file" || fail "path: zsh run wrote a startup file"

# A home with a space in it: the printed line must still be ONE array element,
# or zsh adds two wrong directories and Tab never finds _ccmorph. Run the line
# the installer printed in a clean zsh and read fpath back.
d=$(path_run "path comp space" /bin/zsh Linux)
want="$d/home/.config/ccmorph/share/zsh/site-functions"
comp_line=$(grep -F 'fpath=(' "$d/out" | sed 's/^ *//')
got=$(zsh -fc 'fpath=(/sentinel); eval "$1"; print -r -- "${#fpath}|${fpath[1]}|${fpath[2]}"' _ "$comp_line")
[[ "$got" == "2|$want|/sentinel" ]] \
  && ok "path: the completion line keeps a home with spaces as one fpath element" \
  || { fail "path: completion line splits a home with spaces: $got"; cat "$d/out"; }

# A .zshrc that already puts the installed directory on fpath AND runs
# compinit needs no hint: the lines would be noise, and reading the file must
# leave it byte-identical.
d=$(fresh_env path_comp_done)
print 'fpath=($HOME/.config/ccmorph/share/zsh/site-functions $fpath)' > "$d/home/.zshrc"
print 'autoload -Uz compinit; compinit' >> "$d/home/.zshrc"
comp_rc=$(<"$d/home/.zshrc")
d=$(path_run path_comp_done /bin/zsh Linux)
grep -qF 'fpath=' "$d/out" \
  && fail "path: completion hint repeats a line the rc already has" \
  || ok "path: no completion hint when .zshrc already names the directory"
[[ "$(<"$d/home/.zshrc")" == "$comp_rc" ]] \
  && ok "path: an already-configured .zshrc stays byte-identical" || fail "path: installer edited .zshrc"

# A commented-out compinit, and an oh-my-zsh directory named but not loaded,
# start nothing (#449): the installer must still say the missing compinit line.
d=$(fresh_env path_comp_commented)
print 'fpath=($HOME/.config/ccmorph/share/zsh/site-functions $fpath)' > "$d/home/.zshrc"
print '# autoload -Uz compinit; compinit' >> "$d/home/.zshrc"
print 'export ZSH="$HOME/.oh-my-zsh"' >> "$d/home/.zshrc"
d=$(path_run path_comp_commented /bin/zsh Linux)
grep -qxF "  autoload -Uz compinit && compinit" "$d/out" \
  && ok "path: a commented-out compinit is still told the compinit line" \
  || { fail "path: commented-out compinit got no compinit advice"; cat "$d/out"; }

# Oh My Zsh's loader runs compinit, so only the fpath half is missing.
d=$(fresh_env path_comp_omz)
print '. "$HOME/.oh-my-zsh/oh-my-zsh.sh"' > "$d/home/.zshrc"
d=$(path_run path_comp_omz /bin/zsh Linux)
grep -qxF "  fpath=($d/home/.config/ccmorph/share/zsh/site-functions \$fpath)" "$d/out" \
  && ok "path: the Oh My Zsh loader counts as compinit" \
  || { fail "path: the Oh My Zsh loader got no fpath advice"; cat "$d/out"; }
grep -qxF "  autoload -Uz compinit && compinit" "$d/out" \
  && fail "path: the Oh My Zsh loader is told the compinit line again" \
  || ok "path: the Oh My Zsh loader is not told the compinit line"

# A .zshrc with only the fpath line — the old advice, followed (#363): zsh
# runs no completion system by itself, so Tab still completes nothing. The
# installer must say the missing half, not fall silent, and never write it.
d=$(fresh_env path_comp_half)
print 'fpath=($HOME/.config/ccmorph/share/zsh/site-functions $fpath)' > "$d/home/.zshrc"
half_rc=$(<"$d/home/.zshrc")
d=$(path_run path_comp_half /bin/zsh Linux)
grep -qxF "  autoload -Uz compinit && compinit" "$d/out" \
  && ok "path: a half-followed rc is told the compinit line" \
  || { fail "path: half-followed rc got no compinit advice"; cat "$d/out"; }
grep -qF 'fpath=' "$d/out" \
  && fail "path: the fpath line the rc already has is repeated" \
  || ok "path: a half-followed rc is not told the fpath line again"
[[ "$(<"$d/home/.zshrc")" == "$half_rc" ]] \
  && ok "path: the half-followed .zshrc stays byte-identical" || fail "path: installer edited .zshrc"

# A .zshrc that runs compinit but does not name the directory: only the fpath
# line is missing, and that is all the installer says.
d=$(fresh_env path_comp_fpath)
print 'autoload -Uz compinit; compinit' > "$d/home/.zshrc"
d=$(path_run path_comp_fpath /bin/zsh Linux)
grep -qxF "  fpath=($d/home/.config/ccmorph/share/zsh/site-functions \$fpath)" "$d/out" \
  && ok "path: a rc with compinit alone is told the fpath line" \
  || { fail "path: rc with compinit only got no fpath advice"; cat "$d/out"; }
grep -qxF "  autoload -Uz compinit && compinit" "$d/out" \
  && fail "path: the compinit line is repeated" \
  || ok "path: a rc with compinit alone is not told the compinit line again"

# The rc-shape table (#555): the installer's verdict must be doctor's verdict,
# asked of the one parser that owns the rule — a zsh re-spelling of the scan
# here once disagreed with cli/doctor.go on these shapes. A last line with no
# trailing newline still runs: `read` answers nonzero there, so the old
# while-read loop never ran its body and a .zshrc ending in compinit was
# scanned as running nothing.
d=$(fresh_env path_comp_last_line)
print -rn -- 'autoload -Uz compinit && compinit' > "$d/home/.zshrc"
d=$(path_run path_comp_last_line /bin/zsh Linux)
grep -qxF "  fpath=($d/home/.config/ccmorph/share/zsh/site-functions \$fpath)" "$d/out" \
  && ok "path: an unterminated last compinit line still counts" \
  || { fail "path: unterminated last compinit line got no fpath advice"; cat "$d/out"; }
grep -qxF "  autoload -Uz compinit && compinit" "$d/out" \
  && fail "path: the unterminated last compinit line is told the compinit line again" \
  || ok "path: the unterminated last compinit line is not told the compinit line again"

d=$(fresh_env path_comp_omz_last_line)
print -rn -- 'source $ZSH/oh-my-zsh.sh' > "$d/home/.zshrc"
d=$(path_run path_comp_omz_last_line /bin/zsh Linux)
grep -qxF "  fpath=($d/home/.config/ccmorph/share/zsh/site-functions \$fpath)" "$d/out" \
  && ok "path: an unterminated last Oh My Zsh line still counts" \
  || { fail "path: unterminated last Oh My Zsh line got no fpath advice"; cat "$d/out"; }
grep -qxF "  autoload -Uz compinit && compinit" "$d/out" \
  && fail "path: the unterminated last Oh My Zsh line is told the compinit line again" \
  || ok "path: the unterminated last Oh My Zsh line is not told the compinit line again"

# The installer runs under zsh, so the user's .zshenv applies to it: with
# extendedglob set there, the old comment-cut's [[:space:]]# meant zero-or-more
# whitespace and emptied every line, whatever the rc ran. A home with both
# halves set up must hear nothing.
d=$(fresh_env path_comp_extendedglob)
print 'setopt extendedglob' > "$d/home/.zshenv"
print 'fpath=($HOME/.config/ccmorph/share/zsh/site-functions $fpath)' > "$d/home/.zshrc"
print 'autoload -Uz compinit && compinit' >> "$d/home/.zshrc"
d=$(path_run path_comp_extendedglob /bin/zsh Linux)
grep -qF 'fpath=' "$d/out" \
  && fail "path: extendedglob from .zshenv still printed a completion hint" \
  || ok "path: extendedglob from .zshenv prints no completion hint"
grep -qxF "  autoload -Uz compinit && compinit" "$d/out" \
  && fail "path: extendedglob from .zshenv is told the compinit line again" \
  || ok "path: extendedglob from .zshenv is not told the compinit line again"

# compinit inside a quoted string: doctor's parser keeps a quoted string as
# code, so the word still counts as what the rc runs — the installer must
# answer the same, not disagree through its own substring reading.
d=$(fresh_env path_comp_quoted)
print 'print -r -- "run compinit yourself"' > "$d/home/.zshrc"
d=$(path_run path_comp_quoted /bin/zsh Linux)
grep -qxF "  fpath=($d/home/.config/ccmorph/share/zsh/site-functions \$fpath)" "$d/out" \
  && ok "path: compinit inside a quoted string counts, as doctor reads it" \
  || { fail "path: compinit inside a quoted string got no fpath advice"; cat "$d/out"; }
grep -qxF "  autoload -Uz compinit && compinit" "$d/out" \
  && fail "path: the quoted compinit string is told the compinit line again" \
  || ok "path: the quoted compinit string is not told the compinit line again"

# A # inside quotes is not a comment: doctor's parser keeps the line whole, so
# the compinit the quoted string carries still runs — the old cut here stopped
# at the quoted # it could not see through and answered neither.
d=$(fresh_env path_comp_quoted_hash)
print 'print -r -- "run # compinit yourself"' > "$d/home/.zshrc"
d=$(path_run path_comp_quoted_hash /bin/zsh Linux)
grep -qxF "  fpath=($d/home/.config/ccmorph/share/zsh/site-functions \$fpath)" "$d/out" \
  && ok "path: a quoted # is not a comment, so the compinit behind it counts" \
  || { fail "path: a quoted # hid the compinit from the verdict"; cat "$d/out"; }
grep -qxF "  autoload -Uz compinit && compinit" "$d/out" \
  && fail "path: the compinit behind a quoted # is told the compinit line again" \
  || ok "path: the compinit behind a quoted # is not told the compinit line again"

# The fpath half is doctor's rule, asked of the core (#638): an FPATH naming
# the installed directory — what a zsh parent exports for a .zshenv that sets
# it — puts it on fpath without the .zshrc naming the literal. The installer is
# POSIX sh and never reads .zshenv itself (that file is zsh's); the value is
# inherited from the shell that starts it, which is what the env line models.
d=$(fresh_env path_comp_live_fpath)
print 'autoload -Uz compinit; compinit' > "$d/home/.zshrc"
print "export FPATH=$d/home/.config/ccmorph/share/zsh/site-functions" > "$d/home/.zshenv"
printf '#!/bin/sh\necho Linux\n' > "$d/bin/uname"; chmod +x "$d/bin/uname"
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" SHELL=/bin/zsh \
  FPATH="$d/home/.config/ccmorph/share/zsh/site-functions" \
  sh "$REPO/install.sh" >"$d/out" 2>&1 </dev/null
grep -qF 'fpath=(' "$d/out" \
  && fail "path: a live FPATH from .zshenv is told the fpath line again" \
  || ok "path: a live FPATH from .zshenv needs no fpath hint"
grep -qxF "  autoload -Uz compinit && compinit" "$d/out" \
  && fail "path: a live FPATH from .zshenv is told the compinit line again" \
  || ok "path: a live FPATH from .zshenv is not told the compinit line again"

# The verb's exit status is a verdict at 0 (runs) and 1 (does not); anything
# above 1 is a scan that could not run, not a third answer (#582). Read as
# "yes", it would suppress the line that makes Tab work; read as "no", it
# would at least print that line but claim a verdict the scan never reached.
# So a failed scan stays additive: the compinit advice prints, and the rc is
# accused of nothing.
d=$(fresh_env path_comp_scan_failed)
print 'fpath=($HOME/.config/ccmorph/share/zsh/site-functions $fpath)' > "$d/home/.zshrc"
failed_rc=$(<"$d/home/.zshrc")
mkdir -p "$d/src"
(cd "$REPO" && tar --exclude=./.git --exclude=./.claude --exclude=./dist --exclude='./libexec/ccmorph-core*' -cf - .) | tar -xf - -C "$d/src"
printf '#!/bin/sh\n[ "$1 $2" = "util compinit-runs" ] && exit 2\nexit 0\n' > "$d/src/libexec/ccmorph-core"
chmod +x "$d/src/libexec/ccmorph-core"
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin:/opt/homebrew/bin" \
  SHELL=/bin/zsh sh "$d/src/install.sh" > "$d/out" 2>&1 </dev/null; rc=$?
(( rc == 0 )) && ok "path: an install whose compinit scan could not run still succeeds" \
  || { fail "path: a failed compinit scan failed the install (rc=$rc)"; cat "$d/out"; }
grep -qxF "  autoload -Uz compinit && compinit" "$d/out" \
  && ok "path: a scan that could not run is still told the compinit line" \
  || { fail "path: a scan that could not run suppressed the compinit line"; cat "$d/out"; }
grep -qF "nothing in it starts zsh's completion system" "$d/out" \
  && fail "path: a scan that could not run was reported as a verdict" \
  || ok "path: a scan that could not run is not reported as a verdict"
grep -qF 'fpath=' "$d/out" \
  && fail "path: a scan that could not run is told the fpath line the rc already has" \
  || ok "path: a scan that could not run is not told the fpath line again"
[[ "$(<"$d/home/.zshrc")" == "$failed_rc" ]] \
  && ok "path: a scan that could not run leaves .zshrc byte-identical" || fail "path: installer edited .zshrc"

# ZDOTDIR moves the zsh file; an unknown or unset SHELL gets the zsh advice, which
# is what a bare `env -i` run (every test above this section) always printed.
d=$(path_run path_zdot /bin/zsh Linux "$TMP/path_zdot_zd")
grep -qF "$TMP/path_zdot_zd/.zshrc" "$d/out" \
  && ok "path: zsh honours ZDOTDIR in the file it names" || { fail "path: ZDOTDIR ignored"; cat "$d/out"; }
for sh_val in "" /usr/bin/tcsh; do
  key=${sh_val:t}; d=$(path_run "path_other_${key:-unset}" "$sh_val" Linux)
  grep -qF "$d/home/.zshrc" "$d/out" && grep -qF 'export PATH=' "$d/out" \
    && ok "path: SHELL='${sh_val:-unset}' falls back to the zsh advice" || { fail "path: SHELL='${sh_val:-unset}' got no zsh advice"; cat "$d/out"; }
done
fi

# --- 13. every run ends with the check and the next step ----------------------
if _own footer; then
# "Did it work, what now" has one answer at the end of every run: `ccmorph doctor`.
# A fresh install adds `ccmorph add <name>`; an update never does (it has profiles).
# When the bin dir is not on PATH the check is spelled with the absolute path, so
# it works before the shell is fixed, and the next step — still the bare command —
# is introduced by the line that says which terminal to run it in (#273). The old
# four-line "Start here" block is gone.
end_run() {  # $1 = case dir, $2 = "onpath" | "offpath"
  local extra=""; [[ "$2" == onpath ]] && extra="$1/home/.local/bin:"
  env -i HOME="$1/home" ZDOTDIR="$1/home" PATH="$extra$1/bin:/usr/bin:/bin" \
    sh "$REPO/install.sh" >"$1/out" 2>&1 </dev/null
}

d=$(fresh_env end_fresh_on); end_run "$d" onpath; rc=$?
(( rc == 0 )) && ok "end: fresh install on PATH exits 0" || { fail "end: fresh on-PATH rc=$rc"; cat "$d/out"; }
grep -qxF 'Check:  ccmorph doctor' "$d/out" && ok "end: fresh install ends with 'Check:  ccmorph doctor'" || { fail "end: fresh install has no check line"; cat "$d/out"; }
grep -qxF 'Next:   ccmorph add <name>' "$d/out" && ok "end: fresh install says 'Next:   ccmorph add <name>'" || fail "end: fresh install has no next-step line"
grep -qE 'ccmorph (use|list)|Start here' "$d/out" && fail "end: the old Start here block is still printed" || ok "end: the old use/list block is gone"
grep -qF 'not on your PATH' "$d/out" && fail "end: on-PATH run still warns about PATH" || ok "end: no PATH warning when the bin dir is on PATH"
# On PATH the bare Next line runs in the terminal the person is already in, so
# gating it on a new terminal there would be wrong advice (#273).
grep -qF 'new terminal' "$d/out" && fail "end: on-PATH run gates the next step on a new terminal" || ok "end: no new-terminal line when the bin dir is on PATH"

d=$(fresh_env end_fresh_off); end_run "$d" offpath
grep -qxF "Check:  $d/home/.local/bin/ccmorph doctor" "$d/out" \
  && ok "end: off PATH the check uses the absolute path" || { fail "end: off-PATH check is not absolute"; cat "$d/out"; }
grep -qxF 'Next:   ccmorph add <name>' "$d/out" && ok "end: off PATH a fresh install still names the next step" || fail "end: off-PATH next-step line missing"
# That bare Next line cannot run in THIS terminal, so it must not stand alone: the
# line printed just above it has to send the person to the new terminal the PATH
# warning asked for (#273).
instr=$(awk 'p && $0 == "Next:   ccmorph add <name>" { print p; exit } { p = $0 }' "$d/out")
[[ "$instr" == *'new terminal'* ]] \
  && ok "end: off PATH the next step is shown after the new-terminal instruction" || { fail "end: off-PATH next step is not introduced by the new-terminal line"; cat "$d/out"; }
grep -qxF 'Check:  ccmorph doctor' "$d/out" && fail "end: off PATH the bare check was printed too" || ok "end: off PATH only the absolute check is printed"

d=$(fresh_env end_update_on); end_run "$d" onpath; end_run "$d" onpath; rc=$?
(( rc == 0 )) && ok "end: update on PATH exits 0" || fail "end: update rc=$rc"
grep -qxF 'Check:  ccmorph doctor' "$d/out" && ok "end: an update ends with the check" || { fail "end: update has no check line"; cat "$d/out"; }
grep -qF 'ccmorph add' "$d/out" && fail "end: an update suggests adding a profile" || ok "end: an update does not say 'ccmorph add'"
grep -qE '^Next:' "$d/out" && fail "end: an update prints a Next line" || ok "end: an update prints no Next line"
grep -qE 'ccmorph (use|list)|Start here' "$d/out" && fail "end: an update prints the old block" || ok "end: an update prints no use/list block"

d=$(fresh_env end_update_off); end_run "$d" offpath; end_run "$d" offpath
grep -qxF "Check:  $d/home/.local/bin/ccmorph doctor" "$d/out" && ! grep -qF 'ccmorph add' "$d/out" \
  && ok "end: an update off PATH uses the absolute check and no 'add'" || { fail "end: update off-PATH footer wrong"; cat "$d/out"; }
# Last thing printed: the check or the next step, not a stray trailing line.
last=$(grep -v '^$' "$d/out" | tail -1)
[[ "$last" == "Check:  "* ]] && ok "end: the check is the last line of an update" || fail "end: last line of an update is '$last'"
fi

# --- 14. `ccmorph update` and `ccmorph uninstall` run the INSTALLED installer ------
# Shared stage/env helpers for 14a (`selfupdate_a`) and 14b (`selfupdate_b`).
_selfupdate_stage() {
  [[ -f "$TMP/src99.tar.gz" ]] && return 0
  mkdir -p "$TMP/stage99"
  cp -R "$TMP/stage/ccmorph-v1.2.3" "$TMP/stage99/ccmorph-main"
  cat > "$TMP/stage99/ccmorph-main/libexec/ccmorph-core" <<EOF
#!/bin/sh
[ "\$1" = --version ] && { echo "ccmorph 9.9.9"; exit 0; }
case "\${0##*/}" in
  ccmorph)
    _t=\$(readlink -- "\$0" 2>/dev/null) || _t=
    case "\$_t" in
      /*) ;;
      *) _t=\$(dirname -- "\$0")/\$_t ;;
    esac
    _root=\$(CDPATH= cd -- "\$(dirname -- "\$_t")/.." && pwd) || exit 1
    CCMORPH_LIB_DIR="\$_root/lib" exec '$REPO/libexec/ccmorph-core' ccmorph "\$@" ;;
esac
exec '$REPO/libexec/ccmorph-core' "\$@"
EOF
  chmod +x "$TMP/stage99/ccmorph-main/libexec/ccmorph-core"
  "$TMP/stage99/ccmorph-main/libexec/ccmorph-core" --version | grep -qx 'ccmorph 9.9.9' || fail "update: could not stage the 9.9.9 tree"
  tar -czf "$TMP/src99.tar.gz" -C "$TMP/stage99" ccmorph-main
}
upd_env() {  # $1 = case; $2 = tarball served by the stub curl (default: 9.9.9)
  local d; d=$(remote_env "$1" "${2:-$TMP/src99.tar.gz}")
  run_installer "$d"; local rc=$?
  (( rc == 0 )) || { print -u2 -- "FAIL: $1: setup install rc=$rc"; cat "$d/out" >&2; print -r -- "$d"; return 1 }
  print 'type=token\ntoken=canary' > "$d/home/.config/ccmorph/work.conf"
  print 'export CCMORPH_TEST_LOCAL=1' > "$d/home/.config/ccmorph/local.sh"
  cp "$d/home/.config/ccmorph/work.conf" "$d/work.conf.before"
  cp "$d/home/.config/ccmorph/local.sh" "$d/local.sh.before"
  print -r -- "$d"
}
cmd_run() {  # $1 = case dir, rest = ccmorph arguments; the installed command, hermetic
  local d="$1"; shift
  rm -f "$d/curl.argv"
  env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" TMPDIR="$d/tmp" \
    "$d/home/.local/bin/ccmorph" "$@" >"$d/out" 2>"$d/err" </dev/null
}

# The installer ships as a component, so the command can update itself with no clone
if _own selfupdate_a; then
# and no URL to remember: `update` hands the installed install.sh to remote mode
# (--remote), which downloads, unpacks and runs the downloaded installer. The same
# stub-curl harness as section 8; the tarball carries a different version, so the
# command's own --version proves the new code is the code that runs.
_selfupdate_stage
d=$(fresh_env shipped)
run_installer "$d"; rc=$?
(( rc == 0 )) || { fail "shipped install rc=$rc"; cat "$d/out" }
[[ -x "$d/home/.config/ccmorph/install.sh" ]] \
  && ok "update: a fresh install ships an executable install.sh" || fail "update: install.sh is not an executable component"

# The GitHub archive shape of a tag: a source tree whose libexec/ carries only
# .gitkeep, no binary at all. Its library says a different version, and its
# install.sh stands in for the older installer a tag like v0.5.26 carries —
# one that copied lib/ before looking for the core. If the updater hands off
# to it, the canary line lands in the installed lib and the case fails.
# Its --uninstall answers like a real one, with no core needed (14.2c).
mkdir -p "$TMP/stage-nocore"
cp -R "$TMP/stage/ccmorph-v1.2.3" "$TMP/stage-nocore/ccmorph-v9.8.7"
rm -f "$TMP/stage-nocore/ccmorph-v9.8.7/libexec/ccmorph-core"
cat > "$TMP/stage-nocore/ccmorph-v9.8.7/install.sh" <<'STUB'
#!/bin/sh
# An older release's installer. Its uninstall needs no core: it removes the command.
if [ "${1:-}" = "--uninstall" ]; then
  rm -f "$HOME/.local/bin/ccmorph"
  echo "Removed $HOME/.local/bin/ccmorph."
  exit 0
fi
# Its install writes before it checks, as v0.5.26 did.
printf 'ran\n' >> "$HOME/.config/ccmorph/canary"
echo "No ccmorph-core binary for test in the tree." >&2
exit 1
STUB
chmod +x "$TMP/stage-nocore/ccmorph-v9.8.7/install.sh"
tar -czf "$TMP/src-nocore.tar.gz" -C "$TMP/stage-nocore" ccmorph-v9.8.7

# A release tree names its binary per platform, so no plain libexec/ccmorph-core
# sits beside the source lib; the install must still finish (#180 broke this).
mkdir -p "$TMP/stage-rel"
cp -R "$TMP/stage/ccmorph-v1.2.3" "$TMP/stage-rel/ccmorph-main"
rm "$TMP/stage-rel/ccmorph-main/libexec/ccmorph-core"
_rel_os="${$(uname -s):l}"; _rel_arch="$(uname -m)"
case "$_rel_arch" in x86_64) _rel_arch=amd64 ;; aarch64) _rel_arch=arm64 ;; esac
cp "$REPO/libexec/ccmorph-core" "$TMP/stage-rel/ccmorph-main/libexec/ccmorph-core-$_rel_os-$_rel_arch"
tar -czf "$TMP/src-rel.tar.gz" -C "$TMP/stage-rel" ccmorph-main
d=$(remote_env release-asset "$TMP/src-rel.tar.gz")
if remote_run "$d" cmd && [[ -x "$d/home/.config/ccmorph/libexec/ccmorph-core" ]]; then
  ok "remote: a tree with only per-platform binaries installs"
else
  fail "remote: a tree with only per-platform binaries did not install"
fi

# 14.1 update: no ref is the latest release (the one-liner's default), new code
# live, user state byte-identical.
d=$(upd_env upd_main) || fail "upd_main setup install rc!=0 (output above)"
# A file held open across the update, as a running session holds the core:
# a replacement by rename leaves the open file its old bytes and gives the path
# the new ones; a write in place would show the new bytes through the open file.
exec {_held}<"$d/home/.config/ccmorph/libexec/ccmorph-core"
cmd_run "$d" update; rc=$?
(( rc == 0 )) && ok "update: exits 0" || { fail "update rc=$rc"; cat "$d/out" "$d/err" }
_held_bytes="$(cat <&$_held)"; exec {_held}<&-
[[ "$_held_bytes" != *'ccmorph 9.9.9'* ]] \
  && grep -qF 'ccmorph 9.9.9' "$d/home/.config/ccmorph/libexec/ccmorph-core" \
  && ok "update: an open core keeps its old bytes, the path gets the new" \
  || fail "update: the core was rewritten in place, under its open readers"
grep -qxF "$url_release" "$d/curl.argv" 2>/dev/null \
  && ok "update: no ref downloads the latest release" || { fail "update: curl argv lacks the latest release"; cat "$d/curl.argv" 2>&1 }
# An exported CCMORPH_REF does not redirect the bare command; only an argument does.
rm -f "$d/curl.argv"
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" TMPDIR="$d/tmp" CCMORPH_REF=v0.0.1 \
  "$d/home/.local/bin/ccmorph" update >/dev/null 2>&1 </dev/null
grep -qxF "$url_release" "$d/curl.argv" 2>/dev/null \
  && ok "update: an exported CCMORPH_REF does not change the bare update" || { fail "update: followed an exported CCMORPH_REF"; cat "$d/curl.argv" 2>&1 }
cmd_run "$d" update main
grep -qxF 'https://github.com/akleizor/ccmorph/archive/main.tar.gz' "$d/curl.argv" 2>/dev/null \
  && ok "update main: asks for the main archive" || { fail "update main: curl argv lacks archive/main.tar.gz"; cat "$d/curl.argv" 2>&1 }
cmd_run "$d" --version
[[ "$(<"$d/out")" == 'ccmorph 9.9.9' ]] \
  && ok "update: the command now reports the downloaded version" || { fail "update: --version prints '$(<"$d/out")'"; }
cmp -s "$d/work.conf.before" "$d/home/.config/ccmorph/work.conf" \
  && ok "update: a profile conf is byte-identical" || fail "update: work.conf changed"
cmp -s "$d/local.sh.before" "$d/home/.config/ccmorph/local.sh" \
  && ok "update: local.sh is byte-identical" || fail "update: local.sh changed"
[[ -x "$d/home/.config/ccmorph/install.sh" ]] \
  && ok "update: the installer is still installed afterwards" || fail "update: install.sh gone after an update"
[[ -z "$(print -rl -- "$d"/tmp/ccmorph-install.*(N))" ]] \
  && ok "update: no temp dir left behind" || fail "update: temp dir left behind"
# The report comes from the installer: it names the move and what survived.
cmd_run "$d" update
grep -qF 'Preserved:' "$d/out" && ok "update: says what it preserved" || { fail "update: no 'Preserved:' line"; cat "$d/out" "$d/err" }

# 14.2 update <ref>: a tag or a branch picks the archive.
d=$(upd_env upd_tag) || fail "upd_tag setup install rc!=0 (output above)"; cmd_run "$d" update v1.2.3; rc=$?
(( rc == 0 )) && ok "update v1.2.3: exits 0" || { fail "update v1.2.3 rc=$rc"; cat "$d/out" "$d/err" }
grep -qxF 'https://github.com/akleizor/ccmorph/archive/v1.2.3.tar.gz' "$d/curl.argv" 2>/dev/null \
  && ok "update v1.2.3: curl argv has archive/v1.2.3.tar.gz" || { fail "update v1.2.3: wrong archive"; cat "$d/curl.argv" 2>&1 }
cmd_run "$d" update feature/x-1.y_z
grep -qxF 'https://github.com/akleizor/ccmorph/archive/feature/x-1.y_z.tar.gz' "$d/curl.argv" 2>/dev/null \
  && ok "update: a branch name with a slash is accepted" || { fail "update: branch with slash refused"; cat "$d/out" "$d/err" }

# 14.2b update <tag> against the GitHub archive shape (no libexec/ccmorph-core):
# the updater validates the download BEFORE handing it to that tree's own
# installer, which may be an older release's; the failure leaves lib and core
# the old pair — not a new library beside the old core (#721).
d=$(upd_env upd_nocore "$TMP/src-nocore.tar.gz") || fail "upd_nocore setup install rc!=0 (output above)"
cp -R "$d/home/.config/ccmorph/lib" "$d/lib.before"
cp "$d/home/.config/ccmorph/libexec/ccmorph-core" "$d/core.before"
cmd_run "$d" update v9.8.7; rc=$?
(( rc != 0 )) && ok "update no-core: exits non-zero" || fail "update no-core: exited 0 without a binary to install"
diff -rq "$d/lib.before" "$d/home/.config/ccmorph/lib" >/dev/null 2>&1 \
  && ok "update no-core: the installed lib is byte-identical" \
  || { fail "update no-core: lib changed before the failure"; diff -r "$d/lib.before" "$d/home/.config/ccmorph/lib"; }
cmp -s "$d/core.before" "$d/home/.config/ccmorph/libexec/ccmorph-core" \
  && ok "update no-core: the core is the one that was there" || fail "update no-core: the core changed"
grep -qF 'No ccmorph-core binary for' "$d/err" "$d/out" \
  && ok "update no-core: names the missing binary" || { fail "update no-core: no missing-binary message"; cat "$d/out" "$d/err"; }

# 14.2c the core check is for installs only: a standalone `install.sh --uninstall`
# (remote mode, no library beside it) with CCMORPH_REF on a coreless tag archive
# still hands off to that archive's installer, which removes the command
# without a core, as main did before #721.
d=$(upd_env upd_nocore_rm "$TMP/src-nocore.tar.gz") || fail "upd_nocore_rm setup install rc!=0 (output above)"
rm -f "$d/curl.argv"
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" TMPDIR="$d/tmp" CCMORPH_REF=v9.8.7 \
  sh -c "$(cat "$REPO/install.sh")" sh --uninstall >"$d/out" 2>"$d/err" </dev/null; rc=$?
(( rc == 0 )) && ok "standalone uninstall no-core: exits 0" || { fail "standalone uninstall no-core: rc=$rc"; cat "$d/out" "$d/err"; }
grep -qxF 'https://github.com/akleizor/ccmorph/archive/v9.8.7.tar.gz' "$d/curl.argv" 2>/dev/null \
  && ok "standalone uninstall no-core: downloads the tag archive" || { fail "standalone uninstall no-core: wrong or no download"; cat "$d/curl.argv" 2>&1; }
[[ ! -e "$d/home/.local/bin/ccmorph" ]] \
  && ok "standalone uninstall no-core: the command is gone" || fail "standalone uninstall no-core: the command is still there"
cmp -s "$d/work.conf.before" "$d/home/.config/ccmorph/work.conf" \
  && ok "standalone uninstall no-core: the profile is byte-identical" || fail "standalone uninstall no-core: work.conf changed"
fi

if _own selfupdate_b; then
_selfupdate_stage
# 14.3 a ref that is not a plain name is refused before anything is downloaded.
d=$(upd_env upd_badref) || fail "upd_badref setup install rc!=0 (output above)"
for bad in 'x;rm' '../evil' 'a..b' '-rf' '/abs' 'a b' '$(id)' ''; do
  cmd_run "$d" update "$bad"; rc=$?
  (( rc != 0 )) && [[ ! -e "$d/curl.argv" ]] \
    && ok "update '$bad': refused, curl never called" || { fail "update '$bad': rc=$rc or curl ran"; cat "$d/curl.argv" 2>&1 }
done
grep -qi 'ref' "$d/err" && ok "update: a refused ref says what is wrong" || { fail "update: refusal does not mention the ref"; cat "$d/err" }
cmd_run "$d" update main extra; rc=$?
(( rc != 0 )) && [[ ! -e "$d/curl.argv" ]] \
  && ok "update: a second argument is refused, curl never called" || fail "update: accepted two arguments (rc=$rc)"
cmd_run "$d" uninstall now; rc=$?
(( rc != 0 )) && [[ -x "$d/home/.local/bin/ccmorph" ]] \
  && ok "uninstall: an argument is refused and nothing is removed" || fail "uninstall: accepted an argument (rc=$rc)"

# 14.4 a git checkout is updated with git: a download copied over it would dirty it.
d=$(upd_env upd_git) || fail "upd_git setup install rc!=0 (output above)"; mkdir -p "$d/home/.config/ccmorph/.git"
cmd_run "$d" update; rc=$?
(( rc != 0 )) && [[ ! -e "$d/curl.argv" ]] \
  && ok "update: a git checkout is refused, curl never called" || { fail "update: ran on a git checkout (rc=$rc)"; cat "$d/curl.argv" 2>&1 }
grep -qi 'git' "$d/err" && ok "update: the refusal says to use git" || { fail "update: refusal does not mention git"; cat "$d/err" }
cmd_run "$d" --version
[[ "$(<"$d/out")" != 'ccmorph 9.9.9' ]] && ok "update: a refused update left the code alone" || fail "update: replaced a git checkout"

# 14.5 no installer beside the library (a packaged or older install): name the one-liner.
d=$(upd_env upd_noinst) || fail "upd_noinst setup install rc!=0 (output above)"; rm -f "$d/home/.config/ccmorph/install.sh"
for verb in update uninstall; do
  cmd_run "$d" $verb; rc=$?
  (( rc == 1 )) && [[ ! -e "$d/curl.argv" ]] \
    && ok "$verb: no installer exits 1 and downloads nothing" || { fail "$verb: no-installer rc=$rc"; cat "$d/curl.argv" 2>&1 }
  grep -qF 'sh -c "$(curl -fsSL https://github.com/akleizor/ccmorph/releases/latest/download/install.sh)"' "$d/err" \
    && ok "$verb: no installer names the one-line install" || { fail "$verb: the one-line install is not named"; cat "$d/err" }
done
[[ -x "$d/home/.local/bin/ccmorph" ]] && ok "uninstall: a missing installer removes nothing" || fail "uninstall: removed the command without an installer"

# 14.6 uninstall: the command goes, the profiles stay, and it says so.
d=$(upd_env upd_rm) || fail "upd_rm setup install rc!=0 (output above)"; cmd_run "$d" uninstall; rc=$?
(( rc == 0 )) && ok "uninstall: exits 0" || { fail "uninstall rc=$rc"; cat "$d/out" "$d/err" }
[[ ! -e "$d/home/.local/bin/ccmorph" ]] && ok "uninstall: the command is gone from ~/.local/bin" || fail "uninstall: the command is still on PATH"
cmp -s "$d/work.conf.before" "$d/home/.config/ccmorph/work.conf" \
  && ok "uninstall: the profile is still there, byte-identical" || fail "uninstall: work.conf lost or changed"
grep -qF 'profiles' "$d/out" && ok "uninstall: says the profiles were kept" || { fail "uninstall: no word about profiles"; cat "$d/out" }
[[ ! -e "$d/curl.argv" ]] && ok "uninstall: never downloads" || fail "uninstall: called curl"

# 14.7 help: both verbs have their own entry, in the long list only.
d=$(upd_env upd_help) || fail "upd_help setup install rc!=0 (output above)"
cmd_run "$d" help all
grep -qE '^  ccmorph update \[ref\] +Update to the latest version, or to a branch or tag$' "$d/out" \
  && grep -qE '^  ccmorph uninstall +Remove the command; profiles stay$' "$d/out" \
  && ok "help all: lists update and uninstall under More commands" || { fail "help all: update/uninstall rows missing"; cat "$d/out" }
cmd_run "$d"
grep -qE 'ccmorph (update|uninstall)' "$d/out" \
  && fail "help: the short overview mentions update or uninstall" || ok "help: the short overview stays short"
for verb in update uninstall; do
  cmd_run "$d" help $verb; rc=$?
  (( rc == 0 )) && [[ "$(head -1 "$d/out")" == "Usage: ccmorph $verb"* ]] \
    && ok "help $verb: has its own usage" || { fail "help $verb: rc=$rc"; cat "$d/out" "$d/err" }
  cmd_run "$d" $verb --help; rc=$?
  (( rc == 0 )) && [[ "$(head -1 "$d/out")" == "Usage: ccmorph $verb"* ]] && [[ ! -e "$d/curl.argv" ]] \
    && ok "$verb --help: shows its help and runs nothing" || { fail "$verb --help: rc=$rc"; cat "$d/out" "$d/err" }
done
[[ -x "$d/home/.local/bin/ccmorph" ]] && ok "help: asking for help removed nothing" || fail "help: uninstall --help removed the command"
fi

# --- 15. argument parsing: --help/-h and unknown flags/arguments -------------
if _own args; then
# The installer once matched only --remote/--uninstall against $1 and had no
# default branch, so `install.sh --help` — like any other leftover word — fell
# through into a REAL install, or on a machine that already had ccmorph into an
# update-in-place that overwrote the live runtime. The parser must answer
# --help/-h from this file alone, before the remote block and before anything
# is written, and refuse any unknown option or positional with exit 2 once the
# whole argv has been read.
zsh_bin=$(command -v zsh)
args_run() {  # $1 = case dir, rest = installer argv; stdout/stderr apart, rc printed
  local d="$1"; shift
  rm -f "$d/curl.argv"
  env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" \
    SHELL=/bin/zsh sh "$REPO/install.sh" "$@" >"$d/out" 2>"$d/err" </dev/null
  print -r -- $?
}
args_home_empty() {  # true when nothing at all sits under the case's scratch home
  [[ -z "$(print -rl -- "$1"/home/*(N) "$1"/home/.[a-z]*(N))" ]]
}
args_seal() {  # $1 = case dir: a sentinel in a file an update rewrites, a profile, the command's link
  local d="$1"
  print -r -- 'SENTINEL-1330' > "$d/home/.config/ccmorph/share/model-catalogue.json"
  print -r -- 'type=apikey' > "$d/home/.config/ccmorph/work.conf"
  cp "$d/home/.config/ccmorph/share/model-catalogue.json" "$d/sentinel.before"
  cp "$d/home/.config/ccmorph/work.conf" "$d/work.before"
  readlink -- "$d/home/.local/bin/ccmorph" > "$d/link.before"
}
args_intact() {  # true while the sealed bytes and the command's link are exactly as sealed
  local d="$1"
  cmp -s "$d/sentinel.before" "$d/home/.config/ccmorph/share/model-catalogue.json" \
    && cmp -s "$d/work.before" "$d/home/.config/ccmorph/work.conf" \
    && [[ -x "$d/home/.local/bin/ccmorph" ]] \
    && [[ "$(readlink -- "$d/home/.local/bin/ccmorph" 2>/dev/null)" == "$(<"$d/link.before")" ]]
}

# 15.1 --help and -h on a fresh home: a usage screen naming the flags the
# installer really takes — and nothing it does not take, no CCMORPH_REF promise
# — exit 0, nothing created. With no claude anywhere on PATH: asking is not
# installing, so the dependency check must not gate the answer.
d=$(fresh_env args_fresh)
rm "$d/bin/claude"
for flag in --help -h; do
  rc=$(args_run "$d" "$flag")
  if grep -qF 'Usage: install.sh' "$d/out" && grep -qF -- '--uninstall' "$d/out" \
    && grep -qF -- '--remote' "$d/out" && grep -qF -- '--help' "$d/out" \
    && ! grep -qE -- '--version|--migrate|--ensure-config|CCMORPH_REF' "$d/out"; then usage_ok=1; else usage_ok=0; fi
  (( rc == 0 )) && (( usage_ok == 1 )) && [[ ! -s "$d/err" ]] && args_home_empty "$d" \
    && ok "args $flag: fresh home gets the usage screen, nothing installed, no claude needed" \
    || { fail "args $flag: rc=$rc usage_ok=$usage_ok"; cat "$d/out" "$d/err"; }
done
# A checkout with no ccmorph-core built beside the installer answers too:
# asking is not installing, so the binary the install would copy is none of
# the help path's business.
d=$(fresh_env args_nocore)
mkdir -p "$d/src"
(cd "$REPO" && tar --exclude=./.git --exclude=./.claude --exclude=./dist --exclude='./libexec/ccmorph-core*' -cf - .) | tar -xf - -C "$d/src"
env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" SHELL=/bin/zsh \
  sh "$d/src/install.sh" --help >"$d/out" 2>"$d/err" </dev/null; rc=$?
(( rc == 0 )) && grep -qF 'Usage: install.sh' "$d/out" && [[ ! -s "$d/err" ]] \
  && args_home_empty "$d" \
  && ok "args nocore --help: a checkout without a built core still prints usage and exits 0" \
  || { fail "args nocore --help: rc=$rc"; cat "$d/out" "$d/err"; }

# 15.2 on an installed home --help must not BE the update-in-place that
# overwrote a live runtime: no banner, and every sealed byte — a managed
# runtime file, a profile, the command's link — identical. --uninstall --help
# asks, it does not remove. The same sealed home answers 15.4's unknown words.
d_installed=$(fresh_env args_installed)
run_installer "$d_installed"; rc=$?
(( rc == 0 )) || { fail "args setup: the install for the args unit rc=$rc"; cat "$d_installed/out"; }
args_seal "$d_installed"
for words in '--help' '-h' '--uninstall --help'; do
  rc=$(args_run "$d_installed" ${(z)words})
  (( rc == 0 )) && grep -qF 'Usage: install.sh' "$d_installed/out" \
    && ! grep -qE 'Re-running|Installed infrastructure' "$d_installed/out" \
    && [[ ! -s "$d_installed/err" ]] && args_intact "$d_installed" \
    && ok "args installed '$words': usage, no install or uninstall ran, everything byte-identical" \
    || { fail "args installed '$words': rc=$rc"; cat "$d_installed/out" "$d_installed/err"; }
done

# 15.3 unknown words on a fresh home: exit 2 naming the word and pointing at
# --help, stdout empty, HOME empty. --version, --migrate and --ensure-config
# are ccmorph-core flags, not install.sh flags: here they are unknown options.
d=$(fresh_env args_unknown)
for word kind_want in \
  --foo           option \
  -x              option \
  --version       option \
  --migrate       option \
  --ensure-config option \
  --              option \
  -               option \
  foo             argument \
  ''              argument; do
  rc=$(args_run "$d" "$word")
  (( rc == 2 )) && grep -qF "install.sh: unknown $kind_want '$word'" "$d/err" \
    && grep -qF "Run 'install.sh --help' for usage." "$d/err" \
    && [[ ! -s "$d/out" ]] && args_home_empty "$d" \
    && ok "args unknown '$word': exit 2, named as an unknown $kind_want, nothing written" \
    || { fail "args unknown '$word': rc=$rc (want 2, unknown $kind_want)"; cat "$d/out" "$d/err"; }
done
# The whole argv is read before anything is acted on: a help word rides along
# with an unknown one does not buy it a pass.
for words in '--help --foo' '--foo --help'; do
  rc=$(args_run "$d" ${(z)words})
  (( rc == 2 )) && grep -qF "install.sh: unknown option '--foo'" "$d/err" \
    && [[ ! -s "$d/out" ]] && args_home_empty "$d" \
    && ok "args mixed '$words': exit 2, the unknown word is named, nothing written" \
    || { fail "args mixed '$words': rc=$rc"; cat "$d/out" "$d/err"; }
done

# 15.4 unknown words on an installed home: neither a reinstall nor an
# uninstall — the live install stays byte-identical, the command stays linked.
for words err_want in \
  '--foo'             "install.sh: unknown option '--foo'" \
  '--uninstall --foo' "install.sh: unknown option '--foo'" \
  '--uninstall extra' "install.sh: unknown argument 'extra'"; do
  rc=$(args_run "$d_installed" ${(z)words})
  (( rc == 2 )) && grep -qF "$err_want" "$d_installed/err" \
    && grep -qF "Run 'install.sh --help' for usage." "$d_installed/err" \
    && [[ ! -s "$d_installed/out" ]] && args_intact "$d_installed" \
    && ok "args installed '$words': exit 2, named, the live install untouched" \
    || { fail "args installed '$words': rc=$rc"; cat "$d_installed/out" "$d_installed/err"; }
done

# 15.5 the parser sits BEFORE the remote block: an unrecognised word must not
# download a tarball, and --help must not either. Three standalone shapes: the
# one-liner's `sh -c "$(...)"` form, a lone copy with no libexec beside it,
# and --remote from inside a tree.
d=$(remote_env args_standalone "$TMP/src.tar.gz")
mkdir -p "$d/standalone"; cp "$REPO/install.sh" "$d/standalone/install.sh"
args_remote_run() {  # $1 = case dir, $2 = shape (shc|copy|remote), rest = installer argv; rc printed
  local d="$1" kind="$2"; shift 2
  rm -f "$d/curl.argv"
  case "$kind" in
    shc) env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" TMPDIR="$d/tmp" \
      SHELL=/bin/zsh sh -c "$(cat "$REPO/install.sh")" sh "$@" >"$d/out" 2>"$d/err" </dev/null ;;
    copy) env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" TMPDIR="$d/tmp" \
      SHELL=/bin/zsh sh "$d/standalone/install.sh" "$@" >"$d/out" 2>"$d/err" </dev/null ;;
    remote) env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" TMPDIR="$d/tmp" \
      SHELL=/bin/zsh sh "$REPO/install.sh" --remote "$@" >"$d/out" 2>"$d/err" </dev/null ;;
  esac
  print -r -- $?
}
for kind in shc copy remote; do
  for flag in --help -h; do
    rc=$(args_remote_run "$d" "$kind" "$flag")
    (( rc == 0 )) && grep -qF 'Usage: install.sh' "$d/out" && [[ ! -e "$d/curl.argv" ]] \
      && [[ ! -s "$d/err" ]] && args_home_empty "$d" \
      && ok "args standalone $kind $flag: usage, curl never called, nothing written" \
      || { fail "args standalone $kind $flag: rc=$rc"; cat "$d/out" "$d/err"; }
  done
  rc=$(args_remote_run "$d" "$kind" --foo)
  (( rc == 2 )) && grep -qF "install.sh: unknown option '--foo'" "$d/err" && [[ ! -e "$d/curl.argv" ]] \
    && [[ ! -s "$d/out" ]] && args_home_empty "$d" \
    && ok "args standalone $kind --foo: exit 2 before any download, nothing written" \
    || { fail "args standalone $kind --foo: rc=$rc"; cat "$d/out" "$d/err"; }
done
# --remote does not license an unknown word after it either.
rc=$(args_remote_run "$d" remote foo)
(( rc == 2 )) && grep -qF "install.sh: unknown argument 'foo'" "$d/err" && [[ ! -e "$d/curl.argv" ]] \
  && [[ ! -s "$d/out" ]] && args_home_empty "$d" \
  && ok "args standalone remote foo: exit 2 before any download, nothing written" \
  || { fail "args standalone remote foo: rc=$rc"; cat "$d/out" "$d/err"; }

# The remote handoff still uninstalls: `--remote --uninstall` downloads and
# hands the DOWNLOADED installer either --uninstall or no argument at all — the
# only forms an older downloaded installer, one that read $1 alone, can act on.
d=$(remote_env args_remote_uninstall "$TMP/src.tar.gz")
run_installer "$d"; rc=$?
(( rc == 0 )) || { fail "args remote uninstall setup: the install rc=$rc"; cat "$d/out"; }
print -r -- 'type=apikey' > "$d/home/.config/ccmorph/work.conf"
cp "$d/home/.config/ccmorph/work.conf" "$d/work.before"
rc=$(args_remote_run "$d" remote --uninstall)
(( rc == 0 )) && grep -qxF "$url_release" "$d/curl.argv" \
  && [[ ! -e "$d/home/.local/bin/ccmorph" ]] \
  && cmp -s "$d/work.before" "$d/home/.config/ccmorph/work.conf" \
  && ok "args --remote --uninstall: downloaded, removed the command, kept the profile" \
  || { fail "args --remote --uninstall: rc=$rc"; cat "$d/out" "$d/err"; }

# 15.6 the parser also runs under the hostile .zshenv options the options unit
# guards: it sits in the same pre-`set -eu` region, and zsh — the one shell
# that reads .zshenv at all — must reach the same usage exit. Without this the
# parser could grow a bashism or a brace group unnoticed.
for opt_case opt_line in \
  ignorebraces 'setopt ignorebraces' \
  bareglobqual 'unsetopt bareglobqual' \
  nounset 'setopt nounset' \
  every 'setopt ignorebraces extendedglob ksharrays noglob shwordsplit globdots nullglob; unsetopt bareglobqual'; do
  d=$(fresh_env "args_opt_$opt_case")
  print -r -- "$opt_line" > "$d/home/.zshenv"
  rm "$d/bin/claude"
  rm -f "$d/curl.argv"
  env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" SHELL=/bin/zsh \
    "$zsh_bin" "$REPO/install.sh" --help >"$d/out" 2>"$d/err" </dev/null; rc=$?
  (( rc == 0 )) && grep -qF 'Usage: install.sh' "$d/out" && [[ ! -s "$d/err" ]] \
    && [[ -z "$(find "$d/home" -mindepth 1 ! -name .zshenv)" ]] \
    && ok "args options $opt_case: --help prints usage and writes nothing under a hostile .zshenv" \
    || { fail "args options $opt_case: rc=$rc"; cat "$d/out" "$d/err"; }
done

# 15.7 the platform guard must not swallow the argument answer: asking for
# flags or passing a typo is not an install or uninstall, so under a Git Bash /
# MSYS / Cygwin uname --help/-h still print usage (rc 0) and unknown words
# still exit 2 with the argument error, while a real install or --uninstall
# still exits 1 with the WSL note.
for plat in MINGW64_NT-10.0 MSYS_NT-10.0 CYGWIN_NT-10.0; do
  d=$(remote_env "args_win_${plat%%_*}" "$TMP/src.tar.gz")
  printf '#!/bin/sh\necho %s\n' "$plat" > "$d/bin/uname"
  chmod +x "$d/bin/uname"
  for flag in --help -h; do
    rm -f "$d/curl.argv"
    env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" TMPDIR="$d/tmp" \
      SHELL=/bin/zsh sh "$REPO/install.sh" "$flag" >"$d/out" 2>"$d/err" </dev/null; rc=$?
    (( rc == 0 )) && grep -qF 'Usage: install.sh' "$d/out" && [[ ! -s "$d/err" ]] \
      && [[ ! -e "$d/curl.argv" ]] && args_home_empty "$d" \
      && ok "args $plat $flag: usage on stdout, rc 0, no download or writes" \
      || { fail "args $plat $flag: rc=$rc (want 0)"; cat "$d/out" "$d/err"; }
  done
  for word kind_want in --foo option foo argument; do
    rm -f "$d/curl.argv"
    env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" TMPDIR="$d/tmp" \
      SHELL=/bin/zsh sh "$REPO/install.sh" "$word" >"$d/out" 2>"$d/err" </dev/null; rc=$?
    (( rc == 2 )) && grep -qF "install.sh: unknown $kind_want '$word'" "$d/err" \
      && grep -qF "Run 'install.sh --help' for usage." "$d/err" \
      && [[ ! -s "$d/out" ]] && [[ ! -e "$d/curl.argv" ]] && args_home_empty "$d" \
      && ok "args $plat '$word': exit 2 naming unknown $kind_want, no download or writes" \
      || { fail "args $plat '$word': rc=$rc (want 2)"; cat "$d/out" "$d/err"; }
  done
  for op in '' --uninstall; do
    rm -f "$d/curl.argv"
    if [[ -n "$op" ]]; then
      env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" TMPDIR="$d/tmp" \
        SHELL=/bin/zsh sh "$REPO/install.sh" "$op" >"$d/out" 2>"$d/err" </dev/null; rc=$?
    else
      env -i HOME="$d/home" ZDOTDIR="$d/home" PATH="$d/bin:/usr/bin:/bin" TMPDIR="$d/tmp" \
        SHELL=/bin/zsh sh "$REPO/install.sh" >"$d/out" 2>"$d/err" </dev/null; rc=$?
    fi
    (( rc == 1 )) && grep -qF 'WSL' "$d/err" && [[ ! -e "$d/curl.argv" ]] && args_home_empty "$d" \
      && ok "args $plat '${op:-no-arg}': platform guard still exits 1 with WSL note" \
      || { fail "args $plat '${op:-no-arg}': rc=$rc (want 1 with WSL)"; cat "$d/out" "$d/err"; }
  done
done
# Sourced form with a shell-function uname override (no PATH stub needed):
d=$(remote_env args_win_sourced "$TMP/src.tar.gz")
for flag in --help -h; do
  rm -f "$d/curl.argv"
  ( cd "$REPO" && env -i HOME="$d/home" PATH="$d/bin:/usr/bin:/bin" TMPDIR="$d/tmp" \
    /bin/sh -c 'uname() { printf "%s\n" MINGW64_NT-10.0; }; . ./install.sh' install.sh "$flag" \
    >"$d/out" 2>"$d/err" </dev/null ); rc=$?
  (( rc == 0 )) && grep -qF 'Usage: install.sh' "$d/out" && [[ ! -s "$d/err" ]] \
    && [[ ! -e "$d/curl.argv" ]] && args_home_empty "$d" \
    && ok "args sourced MINGW64 $flag: usage on stdout, rc 0, no download or writes" \
    || { fail "args sourced MINGW64 $flag: rc=$rc (want 0)"; cat "$d/out" "$d/err"; }
done
for word kind_want in --foo option foo argument; do
  rm -f "$d/curl.argv"
  ( cd "$REPO" && env -i HOME="$d/home" PATH="$d/bin:/usr/bin:/bin" TMPDIR="$d/tmp" \
    /bin/sh -c 'uname() { printf "%s\n" MINGW64_NT-10.0; }; . ./install.sh' install.sh "$word" \
    >"$d/out" 2>"$d/err" </dev/null ); rc=$?
  (( rc == 2 )) && grep -qF "install.sh: unknown $kind_want '$word'" "$d/err" \
    && grep -qF "Run 'install.sh --help' for usage." "$d/err" \
    && [[ ! -s "$d/out" ]] && [[ ! -e "$d/curl.argv" ]] && args_home_empty "$d" \
    && ok "args sourced MINGW64 '$word': exit 2 naming unknown $kind_want, no download or writes" \
    || { fail "args sourced MINGW64 '$word': rc=$rc (want 2)"; cat "$d/out" "$d/err"; }
done
fi

# A shard reports its counts to the parent, which prints the one summary; a
# serial run prints it here, exactly as before.
if [[ -n "${CCMORPH_INSTALL_RUN_DIR:-}" ]]; then
  print -r -- "$passed $failed" > "$CCMORPH_INSTALL_RUN_DIR/count.$CCMORPH_INSTALL_SHARD"
else
  print ""
  print "install tests: $passed passed, $failed failed"
fi
(( failed == 0 ))
