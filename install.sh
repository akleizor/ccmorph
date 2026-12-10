#!/bin/sh
# ccmorph one-click installer.
#
# Ships the INFRASTRUCTURE only — never any profile or token. Profiles
# (*.conf), runtime state, and credentials are gitignored and are created by
# the user after install via `ccmorph add`. A fresh install therefore starts
# empty, like a newly-installed app.
#
# Run:  ./install.sh          (from a clone/download of the ccmorph repo)
# Idempotent: re-running updates files in place.
# Uninstall: ./install.sh --uninstall
# Help:   ./install.sh --help
#
# This installer does NOT edit your shell. ccmorph is one executable; the only
# requirement is that its directory be on your PATH, which this script checks and
# reports rather than arranging behind your back. A managed block left by an
# older version is reported, never removed: the file is the user's.
#
# POSIX sh, and it stays that way: installing must never need zsh. The zsh
# completion file ships under share/zsh for the zsh a user may run; nothing
# below reads or runs it.

# Arguments are read here, once, before the platform guard and before anything
# is downloaded, written or removed: asking what the flags are is not an
# install, so a Git Bash user who types --help gets the usage screen rather
# than only the WSL note, and a typo is refused here too. --help/-h answer from
# this file alone, and a word the installer does not take is refused rather
# than falling through into a real install — or, on a machine that already has
# ccmorph, an update-in-place that overwrites the live runtime and
# ~/.local/bin/ccmorph behind the user's back. The whole argv is read before
# any of it acts, so `--uninstall --foo` uninstalls nothing.
# Strictly POSIX and before `set -eu`: this must survive the one-liner's shell,
# and the brace-less, glob-less shape is what keeps a hostile .zshenv from
# reshaping it. --version, --migrate and --ensure-config are NOT flags of this
# script — they belong to ccmorph-core — so here they are unknown options,
# which is the truth.
_ccm_help=0
_ccm_remote=0
_ccm_uninstall=0
while [ $# -gt 0 ]; do
  case "$1" in
    -h|--help)
      _ccm_help=1 ;;
    --remote)
      _ccm_remote=1 ;;
    --uninstall)
      _ccm_uninstall=1 ;;
    -*)
      printf "install.sh: unknown option '%s'\n" "$1" >&2
      printf "Run 'install.sh --help' for usage.\n" >&2
      exit 2 ;;
    *)
      printf "install.sh: unknown argument '%s'\n" "$1" >&2
      printf "Run 'install.sh --help' for usage.\n" >&2
      exit 2 ;;
  esac
  shift
done
if [ "$_ccm_help" = 1 ]; then
  # printf, not cat: a builtin answers even with an empty PATH, and only the
  # flags this script actually takes are listed — never a CCMORPH_REF promise,
  # because a ref archive carries no ccmorph-core binary.
  printf '%s\n' \
    'Usage: install.sh [OPTIONS]' \
    '' \
    'Install or update ccmorph in ~/.config/ccmorph and link ~/.local/bin/ccmorph.' \
    'Profiles, credentials, and shell startup files are never overwritten.' \
    '' \
    'Options:' \
    '  --uninstall   Remove ~/.local/bin/ccmorph and list kept user data' \
    '  --remote      Download and install the latest release tarball' \
    '  -h, --help    Show this help and exit' \
    '' \
    'Environment:' \
    '  XDG_CONFIG_HOME      Base config directory (default: ~/.config)' \
    '  CCMORPH_STATE_DIR    Override where profiles and state live (--uninstall)' \
    '  CCMORPH_INSTALL_URL  Override the tarball URL in remote mode'
  exit 0
fi

# Windows shells (Git Bash, MSYS, Cygwin) are not a supported platform: name
# the platform and the way forward, before the download and before anything
# is written.
case "$(uname -s 2>/dev/null)" in
  MINGW*|MSYS*|CYGWIN*)
    echo "ccmorph runs on macOS and Linux, including WSL. On Windows, open a WSL shell and run this again there." >&2
    exit 1 ;;
esac

# Remote mode. `sh -c "$(curl -fsSL .../install.sh)"` and `curl ... | sh` run this
# script with $0 = sh and no repo beside it, so everything below that reads the
# tree (the copies, the manifest) would fail on a path that does not exist. Fetch
# the tree and hand over to ITS installer instead: the downloaded copy carries
# libexec/ beside it, takes the local path below, and never comes back here.
# `--remote` forces this from inside a tree; `ccmorph update` runs the installed copy with it.
# No `set -eu` yet: this block runs under whatever shell the one-liner used.
_ccm_local=0
case "$0" in
  */install.sh|install.sh)
    [ -r "$0" ] && [ -d "$(dirname "$0")/libexec" ] && _ccm_local=1 ;;
esac
if [ "$_ccm_local" = 0 ] || [ "$_ccm_remote" = 1 ]; then
  # The default is the latest RELEASE tarball, not main: main moves with every
  # merge, and a one-liner pointed at it hands a brand-new user code no release
  # has vetted. GitHub resolves releases/latest itself, so nothing here has to
  # track a version. CCMORPH_REF opts into the GitHub archive of a branch or tag
  # instead (CCMORPH_REF=main for unreleased code), and CCMORPH_INSTALL_URL
  # replaces the whole URL either way.
  if [ -n "${CCMORPH_REF:-}" ]; then
    _ccm_url="${CCMORPH_INSTALL_URL:-https://github.com/akleizor/ccmorph/archive/${CCMORPH_REF}.tar.gz}"
  else
    _ccm_url="${CCMORPH_INSTALL_URL:-https://github.com/akleizor/ccmorph/releases/latest/download/ccmorph.tar.gz}"
  fi
  _ccm_tmp="$(mktemp -d "${TMPDIR:-/tmp}/ccmorph-install.XXXXXX")" || exit 1
  _ccm_fail() { echo "ccmorph: $1" >&2; rm -rf "$_ccm_tmp"; exit 1; }
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$_ccm_url" -o "$_ccm_tmp/src.tar.gz" || _ccm_fail "download failed: $_ccm_url"
  elif command -v wget >/dev/null 2>&1; then
    wget -qO "$_ccm_tmp/src.tar.gz" "$_ccm_url" || _ccm_fail "download failed: $_ccm_url"
  else
    _ccm_fail "neither curl nor wget is on PATH; install one, or clone the repo and run ./install.sh"
  fi
  tar -xzf "$_ccm_tmp/src.tar.gz" -C "$_ccm_tmp" || _ccm_fail "could not unpack $_ccm_url"
  _ccm_src=""
  for _ccm_d in "$_ccm_tmp"/*/; do
    [ -d "${_ccm_d}libexec" ] && [ -r "${_ccm_d}install.sh" ] && _ccm_src="$_ccm_d"
  done
  [ -n "$_ccm_src" ] || _ccm_fail "the download is not a ccmorph source tree: $_ccm_url"
  # The download must carry the core binary its own installer will place. A
  # GitHub tag archive carries only libexec/.gitkeep, and a tag's installer may
  # be an older release that copies lib/ before it looks for the binary — the
  # failure then leaves a new library beside the old core (#721). Validated
  # HERE, before that installer runs, so a failed update changes nothing. A
  # release tarball names the binary per platform (<name>-<os>-<arch>, from
  # `make dist`); a checkout's archive carries the plain one.
  # Only an install needs it: `--uninstall` places nothing, so a standalone
  # install.sh --uninstall still hands a coreless tag archive to its own
  # installer, which removes the command without a core.
  if [ "$_ccm_uninstall" != 1 ]; then
    _ccm_os="$(uname -s | tr '[:upper:]' '[:lower:]')"
    _ccm_arch="$(uname -m)"
    case "$_ccm_arch" in
      x86_64) _ccm_arch=amd64 ;;
      aarch64) _ccm_arch=arm64 ;;
    esac
    _ccm_core=0
    for _ccm_f in "${_ccm_src}libexec/ccmorph-core-${_ccm_os}-${_ccm_arch}" "${_ccm_src}libexec/ccmorph-core"; do
      if [ -f "$_ccm_f" ] && [ -x "$_ccm_f" ]; then _ccm_core=1; break; fi
    done
    [ "$_ccm_core" = 1 ] || _ccm_fail "No ccmorph-core binary for ${_ccm_os}-${_ccm_arch} in the download: $_ccm_url — nothing was changed; install a release, which ships the binary for your platform."
  fi
  echo "ccmorph: installing from $_ccm_url"
  # The parser consumed every argument above. All the downloaded installer
  # needs to know is whether this run is an uninstall, so forward exactly
  # that: --uninstall, or no argument at all. An older downloaded installer
  # (v0.5.44 read $1 alone) can act on either form; anything else it would
  # misread.
  if [ "$_ccm_uninstall" = 1 ]; then
    sh "${_ccm_src}install.sh" --uninstall
  else
    sh "${_ccm_src}install.sh"
  fi
  _ccm_rc=$?
  rm -rf "$_ccm_tmp"
  exit $_ccm_rc
fi

# The install command for package $1 on the first package manager found (brew,
# apt-get, dnf, apk, pacman, zypper, in that order; `command -v` only, never a
# guess from the OS), or nothing. It only PRINTS: a tool is named, never
# installed behind the user's back. POSIX sh, and self-contained: the optional
# dependency offers below call it from the same file.
_ccm_pkg_hint() {
  if command -v brew >/dev/null 2>&1; then echo "brew install $1"
  elif command -v apt-get >/dev/null 2>&1; then echo "sudo apt-get install -y $1"
  elif command -v dnf >/dev/null 2>&1; then echo "sudo dnf install -y $1"
  elif command -v apk >/dev/null 2>&1; then echo "sudo apk add $1"
  elif command -v pacman >/dev/null 2>&1; then echo "sudo pacman -S $1"
  elif command -v zypper >/dev/null 2>&1; then echo "sudo zypper install -y $1"
  fi
}

# From here on this file is POSIX sh, and it runs under `set -eu`.
set -eu

# ---- shell helpers ----------------------------------------------------------
# POSIX sh has no zsh modifiers, so this file carries its own :h, :t, :a and
# :P. Each takes its input in $1 and answers in REPLY — the convention the
# uninstall report already used — and every temporary is `local`, so a helper
# may call another.
_p_h() {           # zsh ${1:h}: the directory part, without a trailing /
  local p=$1
  while [ "${p%/}" != "$p" ]; do p=${p%/}; done
  case $p in
    '') REPLY=/ ;;
    */*) REPLY=${p%/*}; [ -n "$REPLY" ] || REPLY=/ ;;
    *) REPLY=. ;;
  esac
}
_p_t() {           # zsh ${1:t}: the last component
  local p=$1
  while [ "${p%/}" != "$p" ]; do p=${p%/}; done
  case $p in
    '') REPLY=/ ;;
    */*) REPLY=${p##*/} ;;
    *) REPLY=$p ;;
  esac
}
_p_a() {           # zsh ${1:a}: absolute, `.` and `..` resolved LEXICALLY
  local rest c out=""
  case $1 in /*) rest=$1 ;; *) rest=$PWD/$1 ;; esac
  while [ -n "$rest" ]; do
    c=${rest%%/*}
    case $rest in
      */*) rest=${rest#*/} ;;
      *) rest="" ;;
    esac
    case $c in
      ''|.) ;;
      ..) out=${out%/*} ;;
      *) out=$out/$c ;;
    esac
  done
  REPLY=${out:-/}
}
_p_P() {           # zsh ${1:P}: absolute with EVERY symlink followed, `..`
                   # resolved physically — the kernel's own reading
  local rest c n t cur hops=0
  case $1 in /*) cur=/ ;; *) cur=$PWD ;; esac
  rest=$1
  while [ -n "$rest" ]; do
    c=${rest%%/*}
    case $rest in
      */*) rest=${rest#*/} ;;
      *) rest="" ;;
    esac
    case $c in
      ''|.) continue ;;
      ..) _p_h "$cur"; cur=$REPLY; continue ;;
    esac
    case $cur in /) n=/$c ;; *) n=$cur/$c ;; esac
    if [ -L "$n" ]; then
      hops=$((hops + 1))
      if [ "$hops" -le 40 ]; then
        t=$(command readlink -- "$n" 2>/dev/null) || t=""
        if [ -n "$t" ]; then
          case $t in /*) cur=/ ;; *) _p_h "$n"; cur=$REPLY ;; esac
          case $rest in '') rest=$t ;; *) rest=$t/$rest ;; esac
          continue
        fi
      fi
      # unreadable or looping: the link itself is the honest answer
      cur=$n
      continue
    fi
    cur=$n
  done
  REPLY=$cur
}
_p_A() {           # zsh ${1:A}: absolute, symlinks followed (realpath)
  _p_a "$1"
  _p_P "$REPLY"
}
_p_lower() {       # zsh ${(L)1}
  REPLY=$(printf '%s' "$1" | tr '[:upper:]' '[:lower:]')
}
# Newline-separated strings stand in for the arrays this file used to hold:
# every value is a path or a one-line message, never text with a newline.
_l_add() {         # $1 = list, $2 = value → REPLY = list with value appended
  if [ -z "$1" ]; then REPLY=$2; else REPLY="$1
$2"; fi
}
_l_has() {         # $1 = list, $2 = exact value
  case "
$1
" in *"
$2
"*) return 0 ;; esac
  return 1
}
_l_count() {       # $1 = list → REPLY = its line count
  local rest=$1 n=0
  while [ -n "$rest" ]; do
    n=$((n + 1))
    case $rest in *'
'*) rest=${rest#*'
'} ;; *) rest="" ;; esac
  done
  REPLY=$n
}
_l_join() {        # $1 = list, $2 = separator → REPLY
  local rest=$1 out="" line
  while [ -n "$rest" ]; do
    line=${rest%%'
'*}
    case $rest in *'
'*) rest=${rest#*'
'} ;; *) rest="" ;; esac
    if [ -z "$out" ]; then out=$line; else out="$out$2$line"; fi
  done
  REPLY=$out
}
_l_drop_prefix() { # $1 = list, $2 = literal prefix → REPLY without those lines
  local rest=$1 out="" line
  while [ -n "$rest" ]; do
    line=${rest%%'
'*}
    case $rest in *'
'*) rest=${rest#*'
'} ;; *) rest="" ;; esac
    case $line in "$2"*) continue ;; esac
    if [ -z "$out" ]; then out=$line; else out="$out
$line"; fi
  done
  REPLY=$out
}
_l_foreach() {     # $1 = list, $2 = command, ... → command line ...
  local rest=$1 line fn=$2
  shift 2
  if [ -z "$fn" ]; then return 0; fi
  while [ -n "$rest" ]; do
    line=${rest%%'
'*}
    case $rest in *'
'*) rest=${rest#*'
'} ;; *) rest="" ;; esac
    "$fn" "$line" "$@" || :
  done
}
# zsh's (q-) quoting, minimally: a value made safe to paste, bare when it is.
_shq() {           # $1 → REPLY
  case $1 in
    *[!A-Za-z0-9_./:@%+=-]*|'') REPLY="'$(printf '%s' "$1" | sed "s/'/'\\\\''/g")'" ;;
    *) REPLY=$1 ;;
  esac
}

# This installer keeps code and state in ONE directory, which is right for a
# clone-install: an upgrade replaces the components and leaves everything else
# alone, and the command finds its helpers beside it either way. A package
# manager separates them instead — the code lands in a read-only prefix and only
# this path stays writable. Both work because the runtime never assumes they are
# the same place.
# XDG_CONFIG_HOME is honoured here exactly as the runtime honours it, or the two
# would disagree about where profiles live on a machine that sets it.
CONFIG_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/ccmorph"
BIN_DIR="$HOME/.local/bin"
_p_A "$0"
_p_h "$REPLY"                      # the dir this script really lives in (repo root)
SRC=$REPLY

# Every tracked runtime component the launcher depends on — one list; data
# files (no exec bit) are subtracted to derive EXECUTABLES, so a new component
# is added exactly once. Paths are relative to the repo root and installed with
# the same structure. No zsh library ships: the command is the Go core.
# install.sh ships too (an executable at the install root), so `ccmorph update` and
# `ccmorph uninstall` have the installer to run without a clone or a URL. The usage
# exporter ships in share/ — the README's export step runs it from there, so every
# install route places it, not only a checkout (#261).
# bin/ccmorph is not among them: it is a link to libexec/ccmorph-core, placed
# as a link below, never copied.
EXECUTABLES="install.sh
share/usage-export"
DATA_FILES="share/model-catalogue.json
share/window-sources.json
share/provider-presets.tsv
share/claude-plugin/.claude-plugin/plugin.json
share/claude-plugin/commands/hop.md
share/claude-plugin/commands/profile.md
share/claude-plugin/hooks/hooks.json
share/claude-plugin-router/.claude-plugin/plugin.json
share/claude-plugin-router/.mcp.json
share/claude-plugin-router/hooks/hooks.json
share/claude-plugin-router/skills/router/SKILL.md
share/zsh/site-functions/_ccmorph"
COMPONENTS="$EXECUTABLES
$DATA_FILES"
_nl='
'
_nl_case() {       # $1 = a string → true when it holds a newline
  case $1 in *"$_nl"*) return 0 ;; esac
  return 1
}

# ---- uninstall ------------------------------------------------------------
# A standalone install.sh (no library beside it) must still be able to remove the command.
#
# Only the command goes; nothing else in ~/.local/bin is ours to touch. Everything
# else ccmorph wrote is the user's — the state root (profiles, credentials and
# each profile's session history), the shared session history under ~/.claude,
# the usage receipts, and on macOS the keychain items the confs point at — so it
# is NAMED, with the command that removes it, rather than deleted here or left
# for them to discover later (#810).
if [ "$_ccm_uninstall" = 1 ]; then
  # The state root the RUNTIME uses, derived exactly as the core derives
  # it: CCMORPH_STATE_DIR, else XDG_CONFIG_HOME/ccmorph, else ~/.config/ccmorph.
  # On a host that sets the override, the profiles, credentials and session
  # history live under the redirected root while CONFIG_DIR holds only the
  # installed code — a report that named CONFIG_DIR as the profiles' home would
  # name a directory nothing lives in and never the real one (#143) — unless the
  # override came after they already lived there: a later redirect moves nothing
  # (docs: Where state lives), so CONFIG_DIR holds the code AND those profiles,
  # and they stay user data — counted and named beside the code, never folded
  # into it (#165).
  _un_root="${CCMORPH_STATE_DIR:-${XDG_CONFIG_HOME:-$HOME/.config}/ccmorph}"
  # The CODE root is wherever the install actually put it, and the launcher
  # finds it through the record the install left beside the command (#834) —
  # so the uninstall resolves the same record here, BEFORE that record leaves
  # with the command below: an install made under an exported XDG_CONFIG_HOME
  # that is unset now wrote its code — and any profiles that lived there
  # before a later state redirect — under the recorded root, and a report
  # derived only from the environment would count zero profiles beside the
  # real ones, skip the plugin repair there, and hand the user an rm for a
  # directory holding nothing while the real install root was named nowhere.
  # The environment's own root wins whenever it holds the runtime: moving the
  # config dir and re-exporting the variable is an environment fact, and a
  # record still pointing at the old root must not resurrect it. A record that
  # is unreadable, relative, or names no libexec/ is not an install and changes
  # nothing.
  # The command is a link to the install's core: its target names the root.
  if [ ! -d "$CONFIG_DIR/libexec" ] && [ -L "$BIN_DIR/ccmorph" ]; then
    _un_core="$(readlink -- "$BIN_DIR/ccmorph")"
    case $_un_core in
      /*/libexec/ccmorph-core)
        _p_h "$_un_core"; _p_h "$REPLY"
        [ -d "$REPLY/libexec" ] && CONFIG_DIR=$REPLY ;;
    esac
  fi
  # An older release recorded the root in a file beside the command (#834).
  if [ ! -d "$CONFIG_DIR/libexec" ] && [ -r "$BIN_DIR/.ccmorph-libdir" ]; then
    _un_rec=""
    { read -r _un_rec < "$BIN_DIR/.ccmorph-libdir"; } 2>/dev/null || :
    case $_un_rec in
      /*)
        _p_h "$_un_rec"
        [ -d "$REPLY/../libexec" ] && CONFIG_DIR=$REPLY ;;
    esac
  fi
  # Whether the state root was redirected is a question about DIRECTORIES, not
  # strings — the same rule the copy step's CONFIG_REAL comparison applies
  # below. A CCMORPH_STATE_DIR that spells the config dir with a trailing slash
  # or through a symlink names one directory; a string compare would count it
  # as a redirect and print the same profiles, keychain refs and rm targets
  # twice (#187).
  _un_redirected=0
  _p_A "$_un_root"; _un_rootA=$REPLY
  _p_A "$CONFIG_DIR"; _un_cfgA=$REPLY
  [ "$_un_rootA" != "$_un_cfgA" ] && _un_redirected=1
  # Claude Code records a plugin installed from a profile session under that
  # profile's spelling of the shared ~/.claude/plugins store. Every ccmorph run
  # repairs that, but there is no run after this one: repair now, so the plugin
  # still loads in native claude once the state root is gone. Best effort — a
  # missing or older core (no such subcommand) must not stop the uninstall.
  # Every profile home the report below can name for deletion gets the repair,
  # as its own two-operand call: the state root's and the code dir's, each as
  # spelled and as resolved, since the rm line names the resolved path when a
  # root is a link (#187, #207) — a redirect moves nothing, so the profiles
  # from before it still live there, and an index entry they spelled dangles
  # once the printed cleanup runs. Never one call with more operands:
  # the core run here is the INSTALLED one, which an older release may still
  # supply, and a verb whose operand count changed answers exit 2 and repairs
  # nothing.
  if [ -x "$CONFIG_DIR/libexec/ccmorph-core" ]; then
    _un_homes=""
    for _un_h in "$_un_root/profiles" "$CONFIG_DIR/profiles" "$_un_rootA/profiles" "$_un_cfgA/profiles"; do
      _l_has "$_un_homes" "$_un_h" || { _l_add "$_un_homes" "$_un_h"; _un_homes=$REPLY; }
    done
    _un_fix_home() {
      "$CONFIG_DIR/libexec/ccmorph-core" util normalize-plugin-index "$HOME" "$1" >/dev/null 2>&1 || :
    }
    _l_foreach "$_un_homes" _un_fix_home
  fi
  # The runtime-location record is the command's own wiring, not user data:
  # it leaves with the command it belongs to (#834).
  rm -f "$BIN_DIR/ccmorph" "$BIN_DIR/.ccmorph-libdir"
  printf '%s\n' "Removed $BIN_DIR/ccmorph."
  _un_state="${XDG_STATE_HOME:-$HOME/.local/state}/ccmorph"
  # The confs: counted, read for keychain refs and named on the report. A glob
  # is spelled into a count the Linux and macOS sh both read the same way.
  _un_profiles=0
  for _un_f in "$_un_root"/*.conf; do
    [ -e "$_un_f" ] && _un_profiles=$((_un_profiles + 1))
  done
  # The confs a redirect that came later left in CONFIG_DIR: still user data,
  # read for their count, their keychain refs and their line on the report
  # exactly like the redirected root's (#165).
  _un_prior=0
  if [ "$_un_redirected" = 1 ]; then
    for _un_f in "$CONFIG_DIR"/*.conf; do
      [ -e "$_un_f" ] && _un_prior=$((_un_prior + 1))
    done
  fi
  # The spellings the report names and hands to rm. rm on a symlink removes only
  # the link, so a path whose last component is one must never be what the
  # printed cleanup carries: the profiles, credentials and session history would
  # survive it, removed as a link and named nowhere (#187, #207). Only the last
  # component matters: rm reaches through a symlinked parent, and the user's own
  # spelling stays readable. A link is named beside the cleanup, because it
  # outlives what it points at. Only ENOENT, ENOTDIR and ELOOP prove a link
  # dangles and has only itself to remove — the #204 rule, `REVIEW.md`.
  # Any other failed stat means the target could not be asked (EACCES, a stalled
  # volume): nothing in it could be read or counted, the rm names where the link
  # leads unread, and the link stays, or following the cleanup detaches what the
  # mount still holds and names it nowhere (#219).
  _un_links=""
  _un_unread=""
  # The native claude layer, resolved: the one directory this report must never
  # hand to rm. A root, code dir or receipts link that resolves to it, contains
  # it (the home, /) or sits inside it would delete native settings and the
  # plugin store the report promises keep working (#810 gate).
  _p_A "$HOME"; _un_home=$REPLY
  _p_A "$_un_home/.claude"; _un_claude=$REPLY
  # $1 = a resolved or lexically normalized link target. True when naming it for
  # deletion would reach the native layer. Both the path as given and its
  # resolution are compared: the unreadable branch can only normalize
  # lexically, and `~/.claude` is compared resolved (`/tmp` and `/private/tmp`
  # are one directory).
  _un_in_layer() {
    local r ra
    _p_A "$1"; ra=$REPLY
    for r in "$1" "$ra"; do
      [ "$r" = / ] && return 0
      [ "$r" = "$_un_claude" ] && return 0
      [ "${r#"$_un_claude"/}" != "$r" ] && return 0
      [ "${_un_claude#"$r"/}" != "$_un_claude" ] && return 0
    done
    return 1
  }
  # The entry a spelling names, read the way the kernel reads it: the head
  # resolved PHYSICALLY, so a `..` after a symlink goes where the kernel goes,
  # and the last component kept unfollowed, so a link is still a link. A
  # trailing `/`, `//` or `/.` names that same entry. A purely lexical `..`
  # would name an unrelated entry instead of the root the override selects — an
  # override one reader honours and another forgets (`REVIEW.md`).
  # $1 = a spelling. REPLY = the entry it names; _un_spell = the same entry
  # without a trailing `/`, `//` or `/.` — what the report prints for it, since
  # `rm -rf path/.` is refused outright by BSD rm.
  _un_leaf() {
    local s="$1" head part hasdd=0
    # What the report prints when the entry is not a link: the caller's own
    # spelling, with any trailing `/.` removed (a trailing `/` alone is fine).
    _un_spell="$1"
    while [ "${_un_spell%/.}" != "$_un_spell" ]; do _un_spell=${_un_spell%/.}; done
    while :; do
      s=${s%/}
      if [ "${s%/.}" != "$s" ]; then s=${s%/.}; else break; fi
    done
    if [ -z "$s" ] || [ "$s" = / ]; then REPLY=/; return 0; fi
    _p_t "$s"
    if [ "$REPLY" = .. ]; then _p_P "$s"; return 0; fi
    # A `..` in the head is resolved PHYSICALLY, or the entry named is not the
    # one the kernel reaches (`alias/../state` with `alias` a link). Without
    # one the caller's own spelling names the same entry and reads better: a
    # `/tmp/...` path stays `/tmp/...` rather than `/private/tmp/...`.
    _p_h "$s"; head=$REPLY
    _un_rest=$head
    while [ -n "$_un_rest" ]; do
      case $_un_rest in */*) _un_rest=${_un_rest#*/} ;; *) _un_rest="" ;; esac
      part=${_un_rest%%/*}
      if [ "$part" = .. ]; then hasdd=1; break; fi
    done
    if [ "$hasdd" = 1 ]; then
      [ "$head" = / ] || { _p_P "$head"; head=$REPLY; }
    else
      _p_a "$head"; head=$REPLY
    fi
    _p_t "$s"
    if [ "$head" = / ]; then REPLY="/$REPLY"; else REPLY="$head/$REPLY"; fi
    return 0
  }
  # Why the target of symlink $1 cannot be reached, said the way POSIX sh can
  # say it: a stat failure carries no errno here, so the link is followed by
  # hand. ENOENT, ENOTDIR and ELOOP — the three that PROVE a link dangles —
  # are told apart from "could not be asked" by walking the target: every
  # parent that exists must be searchable, and the first entry missing under a
  # searchable parent is a target that does not exist. Anything else is
  # EACCES — a target we cannot read — and the report stays conservative
  # (#204). A link whose own text cannot be read has no target to walk; under a
  # directory we can search, the kernel's answer to the stat was that it is not
  # there, and a target that cannot even be named is reported as missing.
  # Sets _un_first (the first hop's target, for the message) and:
  # REPLY = ENOENT | ENOTDIR | ELOOP | EACCES | "" (could not be asked)
  _un_reach() {
    local p=$1 t n c cur rest hops=0
    t=$p
    while [ -L "$t" ]; do
      hops=$((hops + 1))
      if [ "$hops" -gt 40 ]; then REPLY=ELOOP; return 0; fi
      n=$(command readlink -- "$t" 2>/dev/null) || n=""
      if [ -z "$n" ]; then
        _p_h "$t"
        if [ -d "$REPLY" ] && [ -x "$REPLY" ]; then REPLY=ENOENT; else REPLY=""; fi
        return 0
      fi
      case $n in /*) ;; *) _p_h "$t"; n="$REPLY/$n" ;; esac
      [ -n "$_un_first" ] || _un_first=$n
      t=$n
    done
    if [ -e "$t" ]; then REPLY=ok; return 0; fi
    case $t in /*) cur=/ ;; *) cur=$PWD ;; esac
    rest=$t
    while [ -n "$rest" ]; do
      c=${rest%%/*}
      case $rest in
        */*) rest=${rest#*/} ;;
        *) rest="" ;;
      esac
      # The kernel must search the directory it reads a component from: an
      # unsearchable one is EACCES even when the `..` after it names a
      # directory we can see (the locked/.. case, #204).
      if [ -d "$cur" ] && [ ! -x "$cur" ]; then REPLY=EACCES; return 0; fi
      case $c in
        ''|.) continue ;;
        ..) _p_h "$cur"; cur=$REPLY; continue ;;
      esac
      case $cur in /) n=/$c ;; *) n=$cur/$c ;; esac
      if [ -z "$rest" ]; then
        if [ -e "$n" ]; then REPLY=ok
        elif [ -d "$cur" ] && [ -x "$cur" ]; then REPLY=ENOENT
        else REPLY=EACCES; fi
        return 0
      fi
      if [ -e "$n" ]; then
        if [ -d "$n" ]; then cur=$n; else REPLY=ENOTDIR; return 0; fi
      else
        if [ -d "$cur" ] && [ -x "$cur" ]; then REPLY=ENOENT; else REPLY=EACCES; fi
        return 0
      fi
    done
    # Every component was `.` or `..` over directories we could search: the
    # entry is there. (A link the kernel still would not follow is reported as
    # unread below, never as missing.)
    if [ -d "$cur" ] && [ -x "$cur" ]; then REPLY=ok; else REPLY=EACCES; fi
    return 0
  }
  _un_unlinked() {
    local p t e
    _un_leaf "$1"; p="$REPLY"; REPLY="$_un_spell"
    [ -L "$p" ] || return 0
    if [ -e "$p" ]; then
      _p_A "$p"; t=$REPLY
      if _un_in_layer "$t"; then
        # The link under its normalized spelling, not the resolved one: the rm
        # removes only the link, and the target is named beside it (#810 gate).
        # $p, never $1: a CCMORPH_STATE_DIR spelled `link/`, `link//` or `link/.`
        # hands rm a path it follows into the target, deleting ~/.claude's files.
        _l_add "$_un_links" "$p is a symlink to $t, which sits inside ~/.claude or contains it: naming it would remove native claude's own files, so the rm removes only the link; $t stays: it is yours to resolve."
        _un_links=$REPLY
        REPLY="$p"
        return 0
      fi
      _l_add "$_un_links" "$p is a symlink to $t and stays: it is yours to remove."
      _un_links=$REPLY
      REPLY="$t"
      return 0
    fi
    _un_first=""
    _un_reach "$p"; e=$REPLY
    [ "$e" = ok ] && e=""
    case $e in
      ENOENT|ENOTDIR|ELOOP)
        _l_add "$_un_links" "$p is a symlink to ${_un_first:-an unreadable target}, which does not exist now: nothing there is counted above, and the rm removes only the link."
        _un_links=$REPLY
        REPLY="$p"
        ;;
      *)
        # An unreadable target that would reach the native layer is never named:
        # the rm carries only the link, and the count stays unknown (#810 gate).
        _p_a "${_un_first:-$p}"; _un_tp=$REPLY
        if _un_in_layer "$_un_tp"; then
          _l_add "$_un_unread" "$p"; _un_unread=$REPLY
          _l_add "$_un_links" "$p is a symlink to ${_un_first:-an unreadable target}, which could not be reached (${e:-unknown error}) and may be or contain ~/.claude: nothing in it is named, and the rm removes only the link; it is yours to resolve."
          _un_links=$REPLY
          REPLY="$p"
          return 0
        fi
        _l_add "$_un_unread" "$_un_tp"; _un_unread=$REPLY
        _l_add "$_un_links" "$p is a symlink to ${_un_first:-an unreadable target}, which could not be reached (${e:-unknown error}): nothing in it could be read or counted above, and the rm names it unread; the link stays: it is yours to remove."
        _un_links=$REPLY
        REPLY="$_un_tp"
        ;;
    esac
  }
  _un_unlinked "$_un_root"; _un_named="$REPLY"
  _un_unlinked "$CONFIG_DIR"; _un_code_dir="$REPLY"
  # The config dir's own spelling whenever the two are one directory. The repair
  # above still ran under every other spelling too: a session's index entries
  # sit under whichever spelling it ran with.
  [ "$_un_redirected" = 1 ] || _un_named="$_un_code_dir"
  _un_rm="$_un_named"
  # With the state root redirected, the code the installer placed in CONFIG_DIR
  # is residue too: named as code — never as the profiles' home — and on the
  # same rm line, or ccmorph's own files would be left for the user to discover
  # later.
  if [ -d "$CONFIG_DIR" ] && [ "$_un_redirected" = 1 ]; then
    _l_add "$_un_rm" "$_un_code_dir"; _un_rm=$REPLY
  fi
  _un_state_named="$_un_state"
  # The usage-receipts root gets the state root's treatment whether it answers or
  # not: a dangling link has receipts nowhere, but it is on the report and the rm
  # line all the same, or the link is named nowhere and removed by nothing (#219).
  _un_has_state=0
  if [ -d "$_un_state" ] || [ -L "$_un_state" ]; then _un_has_state=1; fi
  if [ "$_un_has_state" = 1 ]; then
    _un_unlinked "$_un_state"; _un_state_named="$REPLY"
    _l_add "$_un_rm" "$_un_state_named"; _un_rm=$REPLY
  fi
  # The shared session history (#177): transcripts, prompt history and pasted
  # text — the three stores every profile links into ~/.claude, which native
  # claude reads and writes too. It outlives the rm above, so it is named with
  # it (#810); only what exists is named. A store that is a real file or
  # directory is named as spelled: rm reaches through a symlinked ~/.claude to
  # the real store. A store that is itself a symlink is named by where it leads
  # only when _un_hist_ok proves that target is the store moved elsewhere;
  # every other target, and a link that cannot be followed, never reaches the
  # rm: the rm removes only the link, and the target is named beside it.
  # _un_home and _un_claude were resolved above, before the root resolver.
  _p_A "$HOME/.claude/plugins"; _un_plugins=$REPLY
  # $1 = a fully resolved link target, $2 = the store's name. True only when
  # the target carries the store's own name and kind (history.jsonl a file,
  # projects and paste-cache directories), lies outside ~/.claude, and is
  # neither /, the home, ~/.claude nor the plugin store, nor a directory above
  # any of them — so following the printed rm never deletes native claude's
  # files, the plugins this report promises keep working, or the home.
  _un_hist_ok() {
    local t="$1" x
    [ "$t" != / ] || return 1
    _p_t "$t"; [ "$REPLY" = "$2" ] || return 1
    if [ "$2" = history.jsonl ]; then
      [ -f "$t" ] || return 1
    else
      [ -d "$t" ] || return 1
    fi
    [ "${t#"$_un_claude"/}" = "$t" ] || return 1
    for x in "$_un_home" "$_un_claude" "$_un_plugins"; do
      [ "$t" = "$x" ] && return 1
      [ "${x#"$t"/}" = "$x" ] || return 1
    done
    return 0
  }
  # $1 = the store's name under ~/.claude. REPLY = the path the kept line and
  # the rm name for it.
  _un_hist_named() {
    local s="$HOME/.claude/$1" t
    REPLY="$s"
    [ -L "$s" ] || return 0
    if [ -e "$s" ]; then
      _p_A "$s"; t=$REPLY
      if _un_hist_ok "$t" "$1"; then
        _l_add "$_un_links" "$s is a symlink to $t and stays: it is yours to remove."
        _un_links=$REPLY
        REPLY="$t"
      else
        _l_add "$_un_links" "$s is a symlink to $t, which this report cannot vouch for as session history: the rm removes only the link; $t stays: it is yours to check."
        _un_links=$REPLY
        REPLY="$s"
      fi
      return 0
    fi
    t="$(command readlink "$s" 2>/dev/null || :)"
    _l_add "$_un_links" "$s is a symlink to ${t:-an unreadable target}, which could not be followed (it does not exist now, or could not be read): nothing there is counted, and the rm removes only the link."
    _un_links=$REPLY
    REPLY="$s"
    return 0
  }
  _un_hist=""
  for _un_h in history.jsonl projects paste-cache; do
    if [ -e "$HOME/.claude/$_un_h" ] || [ -L "$HOME/.claude/$_un_h" ]; then :; else continue; fi
    _un_hist_named "$_un_h"
    _un_path=$REPLY
    _l_add "$_un_hist" "$_un_path"; _un_hist=$REPLY
    _l_add "$_un_rm" "$_un_path"; _un_rm=$REPLY
  done
  # The last word on the printed rm (#810 gate). Whatever produced an operand,
  # following the printed `rm -rf` must never delete or unlink what native
  # claude reads through ~/.claude. Two sets hold that, both built before any
  # operand is judged:
  #  - _un_trees: ~/.claude and the target of every symlink in it, link after
  #    link (a link in a target is followed too). An operand inside one deletes
  #    native claude's files — except the three history stores directly under
  #    ~/.claude, the rm's own operands, which are never searched for links (a
  #    link that leads into one makes what it leads to a tree of its own). A
  #    tree that is the home or holds it cannot be searched: when ~/.claude is
  #    one, or a link in a tree leads to one, nothing bounds what native claude
  #    reads, and no operand reaches the rm at all (_un_unbounded).
  #  - _un_dep: every directory entry the kernel visits resolving the home,
  #    ~/.claude, ~/.claude/plugins, ~/.claude.json and each of those symlinks
  #    — every component of the path and of every link target on the way, not
  #    only the last (#810 gate: a mid-path link is still a link claude is
  #    reached through). An operand that is one of them, or holds one, cuts
  #    native claude off from it.
  # Judged by file identity, never by spelling alone: a case-folded,
  # firmlinked or bind-mounted spelling of ~/.claude is still ~/.claude. An
  # operand that fails is left off the rm and named on its own line; its kept
  # line stays, and a line that said the rm removes it is withdrawn.
  _p_P "$HOME"; _un_p_home=$REPLY
  _p_P "$HOME/.claude"; _un_p_claude=$REPLY
  # $1 = a symlink. REPLY = its target as spelled; empty when it cannot be read.
  _un_readlink() {
    REPLY="$(command readlink -- "$1" 2>/dev/null)" || REPLY=""
    return 0
  }
  _un_trees="$_un_p_claude"
  # $1 = an entry. True when it lies inside a tree, outside the history stores:
  # an operand above it is inside that tree, or is it, and is refused for that
  # already, so the entry needs no record. A history-store entry is recorded:
  # the rm may name a store, never one native claude is reached through.
  _un_quiet() {
    local t rel rest="$_un_trees"
    while [ -n "$rest" ]; do
      t=${rest%%'
'*}
      case $rest in *'
'*) rest=${rest#*'
'} ;; *) rest="" ;; esac
      [ "${1#"$t"/}" != "$1" ] || continue
      if [ "$t" = "$_un_p_claude" ]; then
        rel=${1#"$t"/}; rel=${rel%%/*}
        _p_lower "$rel"; rel=$REPLY
        case $rel in history.jsonl|projects|paste-cache) continue ;; esac
      fi
      return 0
    done
    return 1
  }
  # _un_dep is a set (an exact-line list), so a home with many links stays linear.
  _un_dep=""
  # $1 = a physical directory, $2 = a path read from it (an absolute one from
  # /). Records in _un_dep every entry the kernel visits resolving $2, each as
  # its physical parent plus its own name — the form _un_rm_reach gives a link
  # operand. A `..` steps to the physical parent, as the kernel's does; a
  # relative target is read from the link's own directory. At most 40 links
  # (the kernel's own limit); a link that cannot be read ends the walk.
  _un_walk() {
    local cur="$1" c n hops=0 rest
    case $2 in /*) cur=/ ;; esac
    rest=$2
    while [ -n "$rest" ]; do
      c=${rest%%/*}
      case $rest in
        */*) rest=${rest#*/} ;;
        *) rest="" ;;
      esac
      case $c in
        ''|.) continue ;;
        ..) _p_h "$cur"; cur=$REPLY; continue ;;
      esac
      case $cur in /) n=/$c ;; *) n=$cur/$c ;; esac
      if ! _un_quiet "$n"; then
        _l_has "$_un_dep" "$n" || { _l_add "$_un_dep" "$n"; _un_dep=$REPLY; }
      fi
      if [ -L "$n" ]; then
        hops=$((hops + 1))
        [ "$hops" -le 40 ] || return 0
        _un_readlink "$n"
        [ -n "$REPLY" ] || return 0
        case $REPLY in /*) cur=/ ;; esac
        case $rest in '') rest=$REPLY ;; *) rest=$REPLY/$rest ;; esac
      else
        cur=$n
      fi
    done
    return 0
  }
  # $1 = a physical path. True when it is, or lies inside, a tree the search
  # below lists in full: by spelling first (cheap, and the common case), then
  # by identity. A history store directly under ~/.claude, and anything inside
  # one, does not count as inside ~/.claude: the search never lists them, so a
  # link that leads there is listed as a tree of its own (#810 gate).
  _un_in_tree() {
    local a="$1" b="" t rel rest
    rest=$_un_trees
    while [ -n "$rest" ]; do
      t=${rest%%'
'*}
      case $rest in *'
'*) rest=${rest#*'
'} ;; *) rest="" ;; esac
      [ "$a" = "$t" ] && return 0
      [ "${a#"$t"/}" = "$a" ] && continue
      if [ "$t" = "$_un_p_claude" ]; then
        rel=${a#"$t"/}; rel=${rel%%/*}
        _p_lower "$rel"; rel=$REPLY
        case $rel in history.jsonl|projects|paste-cache) continue ;; esac
      fi
      return 0
    done
    while :; do
      rest=$_un_trees
      while [ -n "$rest" ]; do
        t=${rest%%'
'*}
        case $rest in *'
'*) rest=${rest#*'
'} ;; *) rest="" ;; esac
        [ "$a" -ef "$t" ] || continue
        if [ "$t" = "$_un_p_claude" ] && [ -n "$b" ]; then
          _p_t "$b"; rel=$REPLY
          _p_lower "$rel"; rel=$REPLY
          case $rel in history.jsonl|projects|paste-cache) continue ;; esac
        fi
        return 0
      done
      [ "$a" = / ] && return 1
      b="$a"; _p_h "$a"; a=$REPLY
    done
  }
  # $1 = a physical path. True when it is the home or a directory above it.
  _un_holds_home() {
    local a="$_un_p_home"
    while :; do
      [ "$a" -ef "$1" ] && return 0
      [ "$a" = / ] && return 1
      _p_h "$a"; a=$REPLY
    done
  }
  # Every symlink below $1, hidden or not, never following one. zsh spelled
  # this `**/*(@DN)`; find is POSIX and reads the same tree.
  _un_find_links() {
    local l
    while IFS= read -r l; do
      [ -n "$l" ] || continue
      _l_add "$_un_ls" "$l"; _un_ls=$REPLY
    done <<EOF
$(find "$1" -type l 2>/dev/null)
EOF
  }
  for _un_x in "$HOME" "$HOME/.claude" "$HOME/.claude/plugins" "$HOME/.claude.json"; do
    _p_P "$PWD"; _un_walk "$REPLY" "$_un_x"
  done
  # Every tree is searched once for symlinks, and each one's target joins the
  # trees. A tree that is the home or holds it is never searched — that would
  # list every file in the home, or on the disk — so nothing bounds what native
  # claude reads through it: when ~/.claude is one, or a link found in a tree
  # leads to one (the plugin store linked to `..` included), the search stops
  # and no operand reaches the rm below (#810 gate). _un_unbounded is that
  # directory, _un_unbounded_via the path native claude reaches it by.
  _un_unbounded=""; _un_unbounded_via=""
  if _un_holds_home "$_un_p_claude"; then
    _un_unbounded="$_un_p_claude"; _un_unbounded_via="$HOME/.claude"
  fi
  _un_tree_i=0
  while [ -z "$_un_unbounded" ]; do
    _l_count "$_un_trees"; _un_tree_total=$REPLY
    [ "$_un_tree_i" -lt "$_un_tree_total" ] || break
    _un_tree_i=$((_un_tree_i + 1))
    _un_t=""
    _un_c=0
    _un_rest=$_un_trees
    while [ -n "$_un_rest" ]; do
      _un_c=$((_un_c + 1))
      _un_t=${_un_rest%%'
'*}
      case $_un_rest in *'
'*) _un_rest=${_un_rest#*'
'} ;; *) _un_rest="" ;; esac
      [ "$_un_c" -lt "$_un_tree_i" ] || break
    done
    _un_ls=""
    for _un_e in "$_un_t"/* "$_un_t"/.[!.]* "$_un_t"/..?*; do
      if [ -e "$_un_e" ] || [ -L "$_un_e" ]; then :; else continue; fi
      # The history stores are the rm's own operands: a store that is a link,
      # and the links inside one, are judged by _un_hist_named, not here.
      if [ "$_un_t" = "$_un_p_claude" ]; then
        _p_t "$_un_e"
        case $REPLY in history.jsonl|projects|paste-cache) continue ;; esac
      fi
      if [ -L "$_un_e" ]; then
        _l_add "$_un_ls" "$_un_e"; _un_ls=$REPLY
      elif [ -d "$_un_e" ]; then
        _un_find_links "$_un_e"
      fi
    done
    _un_ls_rest=$_un_ls
    while [ -n "$_un_ls_rest" ]; do
      _un_l=${_un_ls_rest%%'
'*}
      case $_un_ls_rest in *'
'*) _un_ls_rest=${_un_ls_rest#*'
'} ;; *) _un_ls_rest="" ;; esac
      # The glob never follows a link, so the link's directory is physical:
      # the walk starts there, at the link itself.
      _p_h "$_un_l"; _un_h=$REPLY
      _p_t "$_un_l"
      _un_walk "$_un_h" "$REPLY"
      _p_P "$_un_l"; _un_lt=$REPLY
      [ -e "$_un_lt" ] || continue
      if _un_holds_home "$_un_lt"; then
        _un_unbounded="$_un_lt"; _un_unbounded_via="$_un_l"
        break
      fi
      _un_in_tree "$_un_lt" && continue
      _l_add "$_un_trees" "$_un_lt"; _un_trees=$REPLY
    done
  done
  # Every recorded entry and every directory above one, once.
  _un_seen=""
  _un_anc=""
  _un_rest=$_un_dep
  while [ -n "$_un_rest" ]; do
    _un_x=${_un_rest%%'
'*}
    case $_un_rest in *'
'*) _un_rest=${_un_rest#*'
'} ;; *) _un_rest="" ;; esac
    while [ "$_un_x" != / ] && ! _l_has "$_un_seen" "$_un_x"; do
      _l_add "$_un_seen" "$_un_x"; _un_seen=$REPLY
      _l_add "$_un_anc" "$_un_x"; _un_anc=$REPLY
      _p_h "$_un_x"; _un_x=$REPLY
    done
  done
  # $1 = an rm operand. REPLY = the physical path `rm -rf` on it deletes: the
  # link entry alone for a symlink spelled without a trailing slash, else the
  # tree the spelling resolves to (:P, never :A, whose lexical `..` can name
  # another directory than the one rm reaches).
  _un_rm_reach() {
    local h
    if [ "${1%/}" = "$1" ] && [ -L "$1" ]; then
      _p_h "$1"; _p_P "$REPLY"; h=$REPLY
      _p_t "$1"
      if [ "$h" = / ]; then REPLY="/$REPLY"; else REPLY="$h/$REPLY"; fi
    else
      _p_P "$1"
    fi
    return 0
  }
  # $1, $2 = entries as _un_walk records them. True when they are one entry:
  # the same spelling; the same name, in any case, in one directory (a
  # case-folding volume reads them as one); or, when neither is a link, one
  # file by identity (a firmlink or a bind mount).
  _un_same() {
    local t1 t2 h1 h2
    [ "$1" = "$2" ] && return 0
    _p_t "$1"; t1=$REPLY
    _p_t "$2"; t2=$REPLY
    _p_lower "$t1"; t1=$REPLY
    _p_lower "$t2"; t2=$REPLY
    if [ "$t1" = "$t2" ]; then
      _p_h "$1"; h1=$REPLY
      _p_h "$2"; h2=$REPLY
      [ "$h1" -ef "$h2" ] && return 0
    fi
    if [ ! -L "$1" ] && [ ! -L "$2" ] && [ "$1" -ef "$2" ]; then return 0; fi
    return 1
  }
  # $1 = a path from _un_rm_reach. True when `rm -rf` on it deletes or unlinks
  # an entry in _un_dep, a directory above one, or anything inside _un_trees
  # but the three history stores directly under ~/.claude. Only ever called
  # inside `if`.
  _un_reaches_native() {
    local r="$1" a e t rel rest
    [ "$r" = / ] && return 0
    rest=$_un_anc
    while [ -n "$rest" ]; do
      a=${rest%%'
'*}
      case $rest in *'
'*) rest=${rest#*'
'} ;; *) rest="" ;; esac
      _un_same "$a" "$r" && return 0
    done
    a="$r"
    while [ "$a" != / ]; do
      _p_h "$a"; e=$REPLY
      rest=$_un_trees
      while [ -n "$rest" ]; do
        t=${rest%%'
'*}
        case $rest in *'
'*) rest=${rest#*'
'} ;; *) rest="" ;; esac
        [ "$e" -ef "$t" ] || continue
        if [ "$a" = "$r" ] && [ "$t" = "$_un_p_claude" ]; then
          _p_t "$a"; rel=$REPLY
          _p_lower "$rel"; rel=$REPLY
          case $rel in history.jsonl|projects|paste-cache) continue ;; esac
        fi
        return 0
      done
      a="$e"
    done
    return 1
  }
  _un_rm_ok=""
  _un_rest=$_un_rm
  while [ -n "$_un_rest" ]; do
    _un_o=${_un_rest%%'
'*}
    case $_un_rest in *'
'*) _un_rest=${_un_rest#*'
'} ;; *) _un_rest="" ;; esac
    if [ -n "$_un_unbounded" ]; then
      _l_drop_prefix "$_un_links" "$_un_o is a symlink to "; _un_links=$REPLY
      _l_add "$_un_links" "$_un_o is left off the rm: $_un_unbounded_via leads to $_un_unbounded, the home or a directory above it, and what native claude reads through it cannot be searched, so nothing is put on the rm; what ccmorph wrote there stays: remove it by hand."
      _un_links=$REPLY
      continue
    fi
    _un_rm_reach "$_un_o"
    if _un_reaches_native "$REPLY"; then
      # A line that said the rm removes this link no longer holds.
      _l_drop_prefix "$_un_links" "$_un_o is a symlink to "; _un_links=$REPLY
      _un_why="$REPLY"
      if [ "${_un_o%/}" = "$_un_o" ] && [ -L "$_un_o" ]; then
        _p_P "$_un_o"; _un_why="$_un_why (a symlink to $REPLY)"
      fi
      _l_add "$_un_links" "$_un_o is left off the rm: rm -rf on it would delete $_un_why, which native claude reads: it is the home, ~/.claude or ~/.claude.json, holds one of them, lies inside ~/.claude or what a link in it leads to, or is a link or directory on the way to one of them; what ccmorph wrote there stays: remove it by hand."
      _un_links=$REPLY
    else
      _l_add "$_un_rm_ok" "$_un_o"; _un_rm_ok=$REPLY
    fi
  done
  _un_rm="$_un_rm_ok"
  # The keychain items are read off the confs, never by scanning the keychain
  # (which prompts): a conf is the only thing that names them, so every conf
  # counted above is read — a redirect that came later must not hide the items
  # its pre-override confs point at (#165). `|| :` because a grep with no match
  # exits 1, an assignment takes its substitution's status, and `set -e` would
  # end the uninstall right there, mid-report.
  _un_kc_read() {    # REPLY = the refs, one per line, from every conf read
    local raw line ref out=""
    if [ "$_un_redirected" = 1 ]; then
      raw=$(command grep -hsE '^(api_key|token)=keychain:.' "$_un_root"/*.conf "$CONFIG_DIR"/*.conf /dev/null 2>/dev/null) || :
    else
      raw=$(command grep -hsE '^(api_key|token)=keychain:.' "$_un_root"/*.conf /dev/null 2>/dev/null) || :
    fi
    while [ -n "$raw" ]; do
      line=${raw%%'
'*}
      case $raw in *'
'*) raw=${raw#*'
'} ;; *) raw="" ;; esac
      ref=${line#*=keychain:}
      [ -n "$ref" ] || continue
      if [ -z "$out" ]; then out=$ref; else out="$out
$ref"; fi
    done
    REPLY=$out
  }
  _un_keychain=""
  if [ "$(uname -s 2>/dev/null)" = Darwin ]; then
    _un_kc_read; _un_keychain=$REPLY
  fi
  # The profile count is a fact only when the root could be read. A link whose
  # target could not be asked has an unknown count: printing 0 as fact is how the
  # profiles were detached and named nowhere before (#219).
  _un_root_label="${_un_profiles} profiles, their credentials and session history"
  # Unless CCMORPH_STATE_DIR moved it, the state root IS the install directory:
  # the runnable program copy sits beside the profiles. Its kept line says so,
  # or a person told "only your data stays" either deletes the profiles with
  # the code or keeps a runnable ccmorph they believe is gone (#810).
  if [ "$_un_redirected" = 0 ] && [ -d "$CONFIG_DIR/libexec" ]; then
    _un_root_label="$_un_root_label, and ccmorph's own program files: bin, libexec, share, install.sh"
  fi
  _l_has "$_un_unread" "$_un_named" && _un_root_label="not read, so its profiles, credentials and session history are not counted"
  printf '%s\n' "Kept, because they are yours:"
  printf '%s\n' "  $_un_named  ($_un_root_label)"
  # The code dir's label: code alone — unless the redirect came later and left
  # profiles in it, in which case they are named beside the code, or following
  # the rm below deletes a profile the report never counted (#165).
  _un_code="the installed code"
  [ "$_un_prior" -gt 0 ] && _un_code="the installed code, and ${_un_prior} profile(s), their credentials and session history, from before the state root was redirected"
  [ -d "$CONFIG_DIR" ] && [ "$_un_redirected" = 1 ] && printf '%s\n' "  $_un_code_dir  ($_un_code)"
  if [ -n "$_un_hist" ]; then
    _l_join "$_un_hist" ', '
    printf '%s\n' "  $REPLY  (shared session history, shared with claude)"
  fi
  [ "$_un_has_state" = 1 ] && printf '%s\n' "  $_un_state_named  (usage receipts)"
  if [ -n "$_un_keychain" ]; then
    _l_count "$_un_keychain"
    printf '%s\n' "  macOS keychains  ($REPLY ccmorph item(s))"
  fi
  if [ -n "$_un_rm" ] || [ -n "$_un_keychain" ]; then
    printf '%s\n' "To remove those too:"
  fi
  if [ -n "$_un_rm" ]; then
    _un_rm_q=""
    _un_rest=$_un_rm
    while [ -n "$_un_rest" ]; do
      _un_o=${_un_rest%%'
'*}
      case $_un_rest in *'
'*) _un_rest=${_un_rest#*'
'} ;; *) _un_rest="" ;; esac
      _shq "$_un_o"
      if [ -z "$_un_rm_q" ]; then _un_rm_q=$REPLY; else _un_rm_q="$_un_rm_q $REPLY"; fi
    done
    printf '%s\n' "  rm -rf $_un_rm_q"
  fi
  _un_login_keychain=""
  _un_has_login=0
  _un_rest=$_un_keychain
  while [ -n "$_un_rest" ]; do
    _un_ref=${_un_rest%%'
'*}
    case $_un_rest in *'
'*) _un_rest=${_un_rest#*'
'} ;; *) _un_rest="" ;; esac
    case $_un_ref in login.*) _un_has_login=1 ;; esac
  done
  if [ "$_un_has_login" = 1 ]; then
    if _un_login_keychain=$(command security login-keychain 2>/dev/null); then
      _un_login_keychain=${_un_login_keychain#*\"}
      _un_login_keychain=${_un_login_keychain%\"}
    fi
    case $_un_login_keychain in
      /*) _nl_case "$_un_login_keychain" && _un_login_keychain="" ;;
      *) _un_login_keychain="" ;;
    esac
  fi
  _un_rest=$_un_keychain
  while [ -n "$_un_rest" ]; do
    _un_ref=${_un_rest%%'
'*}
    case $_un_rest in *'
'*) _un_rest=${_un_rest#*'
'} ;; *) _un_rest="" ;; esac
    case $_un_ref in
      login.*)
        if [ -n "$_un_login_keychain" ]; then
          _shq "$_un_ref"; _un_refq=$REPLY
          _shq "$_un_login_keychain"; _un_kc_q=$REPLY
          printf '%s\n' "  security delete-generic-password -s ccmorph -a $_un_refq $_un_kc_q"
        else
          printf '%s\n' "  In Keychain Access, remove service ccmorph, account $_un_ref, from the login keychain."
        fi ;;
      *)
        _shq "$_un_ref"; _un_refq=$REPLY
        printf '%s\n' "  security delete-generic-password -s ccmorph -a $_un_refq" ;;
    esac
  done
  [ -n "$_un_links" ] && printf '%s\n' "$_un_links"
  printf '%s\n' "Plugins installed from a profile live in $HOME/.claude/plugins and keep working in claude."
  printf '%s\n' "Open a new shell to finish."
  exit 0
fi


c_ok() { printf '%s\n' "${_ccm_accent:-}$*${_ccm_reset:-}"; }
c_y()  { printf '%s\n' "${_ccm_yellow:-}$*${_ccm_reset:-}"; }
c_r()  { printf '%s\n' "${_ccm_red:-}$*${_ccm_reset:-}"; }
c_dim(){ printf '%s\n' "${_ccm_gray:-}$*${_ccm_reset:-}"; }

# ---- prior state, read BEFORE anything is written -------------------------
# An update must be able to SAY it is an update. Every fact below describes the
# machine as it was on arrival, so the closing report can name what was
# preserved — a re-run that prints "fresh install" over someone's eight live
# profiles reads as data loss and teaches them never to update again.
# The version is the core's own answer. An install older than this change kept
# it in lib/ccmorph.sh, so that line is read whenever the answer is empty — a
# missing core, or a core that predates `--version` and exits 2 with nothing on
# stdout. Testing the ANSWER, not which file exists, is what names a
# cross-version update instead of an in-place re-run.
PRIOR_VERSION=""
if [ -x "$CONFIG_DIR/libexec/ccmorph-core" ]; then
  PRIOR_VERSION="$("$CONFIG_DIR/libexec/ccmorph-core" --version 2>/dev/null)" || PRIOR_VERSION=""
  PRIOR_VERSION="${PRIOR_VERSION#ccmorph }"   # the command's own answer is "ccmorph <v>"
fi
if [ -z "$PRIOR_VERSION" ] && [ -r "$CONFIG_DIR/lib/ccmorph.sh" ]; then
  # `|| true`: the file may predate the line, and under `set -e` a no-match grep
  # in an assignment would end the install instead of leaving the version empty.
  PRIOR_VERSION="$(grep -m1 '^_CCMORPH_VERSION=' "$CONFIG_DIR/lib/ccmorph.sh" 2>/dev/null || true)"
  PRIOR_VERSION="${PRIOR_VERSION#*=}"
  PRIOR_VERSION=$(printf '%s' "$PRIOR_VERSION" | tr -d '"')
fi
NEW_VERSION=""
if [ -x "$SRC/libexec/ccmorph-core" ]; then
  NEW_VERSION="$("$SRC/libexec/ccmorph-core" --version 2>/dev/null)" || NEW_VERSION=""
  NEW_VERSION="${NEW_VERSION#ccmorph }"
fi
if [ -z "$NEW_VERSION" ] && [ -r "$SRC/cli/version.go" ]; then
  NEW_VERSION="$(sed -n 's/^const Version = "\(.*\)"$/\1/p' "$SRC/cli/version.go")"
fi

# Profiles are the thing a user fears losing, so they are counted, not guessed.
# An absent dir yields zero matches instead of a literal glob.
PRIOR_PROFILES=0
for _f in "$CONFIG_DIR"/*.conf; do
  if [ -e "$_f" ]; then PRIOR_PROFILES=$((PRIOR_PROFILES + 1)); fi
done
IS_UPDATE=0
if [ -n "$PRIOR_VERSION" ] || [ "$PRIOR_PROFILES" -gt 0 ]; then IS_UPDATE=1; fi

if [ "$IS_UPDATE" = 1 ]; then
  if [ -n "$PRIOR_VERSION" ] && [ "$PRIOR_VERSION" != "$NEW_VERSION" ]; then
    c_dim "Updating ccmorph ${PRIOR_VERSION} -> ${NEW_VERSION}"
  else
    c_dim "Re-running ccmorph ${NEW_VERSION} installer (update in place)"
  fi
fi

# ---- dependency checks ----------------------------------------------------
# zsh is not one: the command is the Go core, and the completion file is a
# convenience a zsh user may wire later. Claude Code is.
_miss_claude=0
command -v claude  >/dev/null 2>&1 || _miss_claude=1

if [ "$_miss_claude" = 1 ]; then
  c_r "Missing required dependencies:"
  printf '%s\n' "  - claude (Claude Code CLI)"
  # Required tools are named, never installed: they need root or belong to another
  # vendor. Claude Code gets the one sentence — with the setup link — that run
  # and doctor print for the same missing program (#282), and no command at all.
  printf '%s\n' "Claude Code is not installed or not on the PATH — install it: https://docs.anthropic.com/en/docs/claude-code/setup"
  printf '%s\n' "Install those first, then re-run."
  exit 1
fi

# Optional dependencies are OFFERED, never installed silently. Both are real
# capability gates that a first run otherwise discovers as a mysterious failure
# hours later: no translator means most of a multi-vendor gateway is
# unreachable, and no fzf means the choosers do not exist. Offering keeps the
# decision with the operator — an installer that pulls a compiled binary onto a
# managed laptop unannounced is the kind of surprise that gets a tool banned.
#
# Non-interactive (no tty) always declines and says so:
# a piped or CI run must never block on a prompt, and must never install either.
# NOTE for callers: this returns non-zero on a decline or a failed install, and
# install.sh runs `set -e` — so EVERY call site must append `|| true`. A declined
# optional dependency is a normal outcome; aborting the install over it would
# break precisely the first-run case this offer exists to improve.
_offer() {   # $1.. = command
  if [ ! -t 0 ] || [ ! -t 2 ]; then
    c_dim "  non-interactive — skipped. Run yourself: $*"
    return 1
  fi
  local answer
  printf '%s' "Install now? $* [y/N] "
  read -r answer
  _p_lower "$answer"
  case $REPLY in
    y|yes) ;;
    *) c_dim "  skipped. Run yourself when ready: $*"; return 1 ;;
  esac
  "$@" || { c_r "  '$*' failed — install it by hand, then re-run this installer."; return 1; }
  return 0
}

# The dialect translator: a gateway's non-Anthropic models (gpt-*, kimi, glm,
# qwen) speak OpenAI dialects Claude Code cannot, and the adapter shells out to
# this to translate; Claude-family models need none of it, which is why this is
# a note and not a hard requirement. The note itself stays plain and names no
# profile setting: a first install has no profile yet, so `adapter=true` is a
# word the reader has never seen — it says what the tool is FOR, and that
# nothing else needs it (#273).
# homebrew/core, upstream github.com/router-for-me/CLIProxyAPI, no runtime deps.
if ! command -v cliproxyapi >/dev/null 2>&1; then
  c_y "note: cliproxyapi not found."
  c_dim "  It is optional — needed only to use non-Anthropic models (gpt, kimi,"
  c_dim "  glm, qwen) from a gateway with Claude Code. Nothing else needs it."
  if command -v brew >/dev/null 2>&1; then
    _offer brew install cliproxyapi || true
  else
    c_dim "  No brew on PATH — brew install cliproxyapi (or see https://github.com/router-for-me/CLIProxyAPI)"
  fi
fi

if ! command -v fzf >/dev/null 2>&1; then
  c_y "note: fzf not found — interactive pickers will use numbered menus."
  c_dim "  Install fzf for searchable lists; explicit command-line values also work."
  # Offered through whichever package manager is there, not only brew.
  _hint=$(_ccm_pkg_hint fzf)
  if [ -n "$_hint" ]; then _offer $_hint || true; fi
fi

# ccmorph-core is compiled Go, so it is the component that is not a tracked
# file. A release tarball carries one prebuilt binary per
# platform (<name>-<os>-<arch>, from `make dist`); a checkout carries the ones
# `make shim` built. Nothing is compiled here: an installer that needs a Go
# toolchain on a user's machine is a second dependency for one helper.
#
# Resolved BEFORE the first copy. A tree without it (a GitHub tag archive
# carries only libexec/.gitkeep) is refused with the install it found still
# whole — lib and core the old pair — not after the copy loop swapped lib/ and
# then died on the missing binary (#721). The remote block above makes the same
# check on a download before handing it to its own installer, which may be an
# older release's.
_shim_os=$(uname -s | tr '[:upper:]' '[:lower:]')
_shim_arch="$(uname -m)"
case "$_shim_arch" in x86_64) _shim_arch=amd64 ;; aarch64) _shim_arch=arm64 ;; esac
_core_src=""   # the resolved ccmorph-core the copy below came from
for _f in "$SRC/libexec/ccmorph-core-$_shim_os-$_shim_arch" "$SRC/libexec/ccmorph-core"; do
  if [ -f "$_f" ] && [ -x "$_f" ]; then _core_src="$_f"; break; fi
done
if [ -z "$_core_src" ]; then
  c_r "No ccmorph-core binary for $_shim_os-$_shim_arch beside this installer."
  c_dim "  From a checkout: run 'make shim' (needs Go), then re-run ./install.sh."
  c_dim "  Otherwise install a release: it ships the binary for your platform."
  c_dim "  Nothing was changed."
  exit 1
fi

# ---- copy infrastructure --------------------------------------------------
mkdir -p "$CONFIG_DIR" "$BIN_DIR"

# "Already home" is a question about DIRECTORIES, not strings. SRC is resolved
# by :A, so CONFIG_DIR must be resolved too — otherwise /tmp vs /private/tmp (a
# symlink on macOS), or any symlinked $HOME, compares unequal while naming one
# directory. Every copy then becomes a copy onto itself, which cp refuses, and
# `set -e` turns that into an install that aborted before wiring the rc. Resolved
# after mkdir so the path exists, and only for this comparison: the literal
# CONFIG_DIR is what gets written into the rc, where a readable ~ path matters.
_p_A "$CONFIG_DIR"
CONFIG_REAL=$REPLY

# _replace SRC DST: put SRC at DST by a rename, never by writing over DST.
# `ccmorph update` runs from the installer it replaces, and a shell reads a
# running script as it goes, so bytes rewritten under it ended the update with
# a parse error at exit 1; the rename leaves the running shell its old file. A
# symlinked DST, dangling or not, keeps its link: the chain is followed and its
# last target replaced, staged beside it so the rename stays on one filesystem.
# Copy the existing DST mode, or report that it could not be kept. A new DST
# takes SRC's mode subject to umask. A failed placement leaves DST untouched
# and cleans up the staging file.
_replace() {
  local src="$1" dst="$2" tmp link hops=0 h mode
  while [ -L "$dst" ] && [ "$hops" -lt 40 ]; do
    hops=$((hops + 1))
    link="$(readlink -- "$dst")" || break
    case $link in /*) ;; *) _p_h "$dst"; link="$REPLY/$link" ;; esac
    dst="$link"
  done
  _p_h "$dst"; h=$REPLY
  _p_t "$dst"
  tmp="$h/.$REPLY.new.$$"
  if cp "$src" "$tmp"; then
    if [ -e "$dst" ]; then
      # Use octal on both GNU and BSD: it preserves special bits and avoids
      # chmod interpreting a permission listing as a symbolic mode.
      mode=$(stat -c '%a' -- "$dst" 2>/dev/null) \
        || mode=$(stat -f '%Lp' -- "$dst" 2>/dev/null) \
        || mode=""
      case $mode in ''|*[!0-7]*) mode="" ;; esac
      if [ -z "$mode" ] || ! chmod -- "$mode" "$tmp" 2>/dev/null; then
        c_dim "  could not copy the mode of $dst to the updated file"
      fi
    fi
    if mv -f "$tmp" "$dst"; then return 0; fi
  fi
  rm -f "$tmp"
  printf '%s\n' "ccmorph install: could not place $dst" >&2
  return 1
}

# If running from inside the target dir, files are already home; otherwise copy.
if [ "$SRC" != "$CONFIG_REAL" ]; then
  mkdir -p "$CONFIG_DIR/bin" "$CONFIG_DIR/lib" "$CONFIG_DIR/libexec" \
    "$CONFIG_DIR/share/claude-plugin/.claude-plugin" \
    "$CONFIG_DIR/share/claude-plugin/commands" \
    "$CONFIG_DIR/share/claude-plugin/hooks" \
    "$CONFIG_DIR/share/claude-plugin-router/.claude-plugin" \
    "$CONFIG_DIR/share/claude-plugin-router/hooks" \
    "$CONFIG_DIR/share/claude-plugin-router/skills/router" \
    "$CONFIG_DIR/share/zsh/site-functions"
  for _f in $COMPONENTS; do _replace "$SRC/$_f" "$CONFIG_DIR/$_f"; done
fi
# _link TARGET DST: make DST a symlink to TARGET by a rename, the way _replace
# places a file. DST itself is replaced, link or not: following a link to a file
# would, on a re-install, turn the core it already names into a link to itself.
_link() {
  local tmp h
  _p_h "$2"; h=$REPLY
  _p_t "$2"
  tmp="$h/.$REPLY.new.$$"
  if ln -s "$1" "$tmp" && mv -f "$tmp" "$2"; then return 0; fi
  rm -f "$tmp"
  printf '%s\n' "ccmorph install: could not place $2" >&2
  return 1
}
# The command is the core itself, run under the name ccmorph: links, so the core
# finds lib/, libexec/ and share/ from where it really lives. The install root's
# own bin/ccmorph is relative, so the tree still works when it is moved whole.
[ "$SRC" = "$CONFIG_REAL" ] || _link ../libexec/ccmorph-core "$CONFIG_DIR/bin/ccmorph"
_link "$CONFIG_DIR/libexec/ccmorph-core" "$BIN_DIR/ccmorph"
# The opt-in reference, so a host can see every seam without reading the source.
# Copied, never activated: local.sh itself stays absent until someone writes it.
# Same directory guard as above: in-place, this is a copy onto itself.
if [ "$SRC" != "$CONFIG_REAL" ]; then
  _replace "$SRC/share/local.sh.example" "$CONFIG_DIR/local.sh.example"
  _replace "$SRC/share/profile.conf.example" "$CONFIG_DIR/profile.conf.example"
fi
for _f in $EXECUTABLES; do chmod +x "$CONFIG_DIR/$_f"; done
# Place the core resolved above, once its directory exists.
# A rename, never a copy in place: writing over a running-signed Mach-O keeps the
# kernel's stale code-signature cache for the old bytes, and macOS then kills the
# new binary (exit 137). The rename gives a new file and never leaves the path empty.
_p_A "$_core_src"
if [ "$REPLY" != "$CONFIG_REAL/libexec/ccmorph-core" ]; then
  _replace "$_core_src" "$CONFIG_DIR/libexec/ccmorph-core"
fi
chmod +x "$CONFIG_DIR/libexec/ccmorph-core"
# The command now finds its install by following its own link, so the record
# an older release kept beside it (#834) is dead wiring.
rm -f "$BIN_DIR/.ccmorph-libdir"
# Move profile homes through the same guarded owner used by normal launches.
# The SOURCE tree's lib, for the reason the migrate below states: same bytes,
# but macOS validates a freshly copied binary's signature on its first exec,
# and the install defers that to the first launch.
# A release tarball names its binary per platform, so the source lib finds no
# ccmorph-core there; only then does this step run the placed copy.
_secure_lib="$SRC/lib"
[ -x "$SRC/libexec/ccmorph-core" ] || _secure_lib="$CONFIG_DIR/lib"
# The command's own front door, as every caller now uses it: bin/ccmorph beside
# lib/, or the core with the `ccmorph` word a wrapper forwards. Its words are
# passed as separate argv elements (a shell function's "$@"), never built into
# one string: an unquoted string splits on spaces, so a $HOME with a space
# would turn the command into a nonexistent path plus an argument and abort the
# install. POSIX sh has no arrays; "$@" is its argv array.
_p_h "$_secure_lib"
_secure_run() {
  CCMORPH_STATE_DIR="$CONFIG_DIR" CCMORPH_LIB_DIR="$_secure_lib" "$@" || exit 1
}
if [ -x "$REPLY/bin/ccmorph" ]; then
  _secure_run "$REPLY/bin/ccmorph" _secure
else
  _secure_run "$REPLY/libexec/ccmorph-core" ccmorph _secure
fi
# Consolidate legacy context state only after the owning tool is installed.
# The migration runs the SOURCE binary, not the copy just placed — same bytes,
# but macOS validates a freshly copied binary's signature on its first exec
# (a sub-second stall per file), so the install defers that to the first launch.
CCMORPH_STATE_DIR="$CONFIG_DIR" "$_core_src" model-window --migrate
# Three of the four Python helpers (v0.3.0) are now `ccmorph-core` subcommands
# and nothing running names them, so an upgrade clears that dead weight.
# ccmorph-adapter is the exception: a session launched before the Go port keeps
# naming it in its route spec for a mid-session /model (the shim execs it for
# --ensure-config), and deleting the file under that session breaks the switch
# with a message about gateway availability that names neither the update nor
# the restart (#52). The old copy costs only disk now that lib/ no longer calls
# it, and no installer ever writes the path again, so it can simply stay.
for _f in model-window settings-compose refresh-model-registry gateway-shim; do
  rm -f "$CONFIG_DIR/libexec/$_f"
done
c_ok "Installed infrastructure to $CONFIG_DIR and the ccmorph command to $BIN_DIR"

# Startup files are user-owned. Older releases may have left a managed block;
# report it without editing the file so installation is byte-for-byte safe.
if [ -f "${ZDOTDIR:-$HOME}/.zshrc" ] && grep -qF '# >>> ccmorph >>>' "${ZDOTDIR:-$HOME}/.zshrc"; then
  c_y "Found a legacy ccmorph block in ${ZDOTDIR:-$HOME}/.zshrc; remove it by hand if desired."
fi

# ---- PATH ------------------------------------------------------------------
# Checked and reported, never arranged: putting a directory on someone's PATH is
# an edit to their shell config, and this tool does not make those. ~/.local/bin is
# already on PATH on most machines, so for most people there is nothing to do.
# The hint names the file and the syntax for the shell this was started from
# ($SHELL is the login shell, which is the one whose startup file matters). Bash
# reads ~/.bash_profile for a login shell on macOS and ~/.bashrc elsewhere.
CCMORPH_CMD=ccmorph   # how the Check line spells the command: bare once it is on PATH
case ":$PATH:" in
  *":$BIN_DIR:"*) ;;
  *)
    CCMORPH_CMD="$BIN_DIR/ccmorph"   # absolute, so the check works before the shell is fixed
    _login_shell="${SHELL:-}"   # unset under cron or `env -i`; set -u must not kill the hint
    _p_t "$_login_shell"
    case $REPLY in
      fish) _rc_file="$HOME/.config/fish/config.fish"; _rc_line="fish_add_path $BIN_DIR" ;;
      bash) if [ "$(uname -s 2>/dev/null)" = Darwin ]; then _rc_file="$HOME/.bash_profile"; else _rc_file="$HOME/.bashrc"; fi
            _rc_line="export PATH=\"$BIN_DIR:\$PATH\"" ;;
      *)    _rc_file="${ZDOTDIR:-$HOME}/.zshrc"; _rc_line="export PATH=\"$BIN_DIR:\$PATH\"" ;;
    esac
    printf '\n'
    c_y "$BIN_DIR is not on your PATH, so 'ccmorph' will not be found yet."
    c_dim "  Add this line to $_rc_file yourself, then open a new terminal:"
    printf '%s\n' "  $_rc_line" ;;
esac

# ---- Tab completion ---------------------------------------------------------
# zsh finds a completion by scanning fpath for a file whose first line names a
# command — but only once something has started the completion system, and zsh
# runs no compinit by itself (#363): a Mac's /etc/zshrc never does, so an
# fpath line alone leaves Tab completing nothing. The file ships in
# $CONFIG_DIR/share/zsh/site-functions, a directory no stock zsh searches — so,
# like PATH, this is checked and reported, never arranged: the hint prints
# exactly the line or lines the rc still misses, the fpath line above compinit
# (or Oh My Zsh, which runs it), the compinit line under the fpath line. bash
# and fish are told nothing, and a .zshrc that already has both halves is
# read, never written. Homebrew links the same file into its own
# site-functions, which `brew shellenv` puts on fpath; `ccmorph doctor` asks a
# new zsh directly whether Tab completes and prints the missing lines
# (cli/doctor.go).
_comp_dir="$CONFIG_DIR/share/zsh/site-functions"
_zshrc="${ZDOTDIR:-$HOME}/.zshrc"
_comp_wanted=1
_login_shell="${SHELL:-}"
_p_t "$_login_shell"
case $REPLY in
  bash|fish) _comp_wanted=0 ;;
esac
_comp_dir_bound=0
_compinit_in_rc=0
# Doctor's one fpath rule, asked of the core that owns it (#638): the rc names
# the directory (or ccmorph's site-functions), or the live FPATH already holds
# it or a directory with a _ccmorph file. An absent rc reads as empty, as
# doctor reads it, so an FPATH exported from .zshenv still counts.
if "$_core_src" util fpath-bound "$_zshrc" "$_comp_dir"; then
  _comp_dir_bound=1
fi
_compinit_known=1
if [ -f "$_zshrc" ]; then
  # What the rc runs, not what it mentions (#449): a # that begins a word
  # starts a comment, so a commented-out compinit starts nothing, and only the
  # Oh My Zsh loader — not the directory's name — runs compinit for the rc.
  # Asked of the core that owns the rule, doctor's parser (#555): a shell
  # re-spelling of the scan here once disagreed with doctor on an rc whose
  # last line has no trailing newline, on extendedglob from the user's .zshenv,
  # and on a # inside quotes. The source core — the bytes just placed, so macOS
  # does not revalidate a fresh copy's signature — answers by exit status: 0
  # runs, 1 does not. Anything above 1 is not a verdict — the scan itself could
  # not run — and a failed scan is never read as "already started", which would
  # suppress the line that makes Tab work (#582).
  _compinit_status=0
  "$_core_src" util compinit-runs "$_zshrc" || _compinit_status=$?
  case $_compinit_status in
    0) _compinit_in_rc=1 ;;
    1) ;;
    *) _compinit_known=0 ;;
  esac
fi
[ "$_comp_dir_bound" = 1 ] && [ "$_compinit_in_rc" = 1 ] && _comp_wanted=0
if [ "$_comp_wanted" = 1 ]; then
  printf '\n'
  if [ "$_compinit_in_rc" = 1 ]; then
    c_y "Tab completion for ccmorph is in $_comp_dir, which zsh does not search yet."
    c_dim "  Add this line to $_zshrc yourself, above the line that runs compinit (or loads Oh My Zsh); Tab completes in the next zsh you start:"
    _shq "$_comp_dir"
    printf '%s\n' "  fpath=($REPLY \$fpath)"
  elif [ "$_comp_dir_bound" = 1 ]; then
    if [ "$_compinit_known" = 1 ]; then
      c_y "$_zshrc puts $_comp_dir on fpath, but nothing in it starts zsh's completion system."
    else
      c_y "$_zshrc puts $_comp_dir on fpath, but whether it starts zsh's completion system could not be checked."
    fi
    c_dim "  Add this line to $_zshrc yourself, under the fpath line; Tab completes in the next zsh you start:"
    printf '%s\n' "  autoload -Uz compinit && compinit"
  else
    if [ "$_compinit_known" = 1 ]; then
      c_y "Tab completion for ccmorph is in $_comp_dir, which zsh does not search — and nothing starts zsh's completion system."
    else
      c_y "Tab completion for ccmorph is in $_comp_dir, which zsh does not search — and whether zsh's completion system starts could not be checked."
    fi
    c_dim "  Add these two lines to $_zshrc yourself; Tab completes in the next zsh you start:"
    _shq "$_comp_dir"
    printf '%s\n' "  fpath=($REPLY \$fpath)"
    printf '%s\n' "  autoload -Uz compinit && compinit"
  fi
fi

printf '\n'
if [ "$IS_UPDATE" = 1 ]; then
  # Name what SURVIVED, explicitly. These files are never in COMPONENTS and are
  # gitignored, so they were always safe — but "always safe" is invisible, and an
  # update that looks destructive is an update nobody runs twice.
  if [ -n "$PRIOR_VERSION" ] && [ "$PRIOR_VERSION" != "$NEW_VERSION" ]; then
    c_ok "Done. Updated ccmorph ${PRIOR_VERSION} -> ${NEW_VERSION}."
  else
    c_ok "Done. ccmorph ${NEW_VERSION} reinstalled in place."
  fi
  kept=""
  [ "$PRIOR_PROFILES" -gt 0 ] && { _l_add "$kept" "${PRIOR_PROFILES} profile(s)"; kept=$REPLY; }
  [ -f "$CONFIG_DIR/local.sh" ] && { _l_add "$kept" "local.sh overrides"; kept=$REPLY; }
  if [ -n "$kept" ]; then
    _l_join "$kept" ', '
    c_dim "Preserved: $REPLY"
  fi
  c_dim "The new code is live immediately — ccmorph reads it on each run."
else
  c_ok "Done. ccmorph is installed (no profiles — fresh install)."
fi

# One closing block for every run, so the end of the output answers "did it work,
# what now". Only a fresh install has no profile to add yet; an update has its own.
# Off PATH the Check line carries the absolute path (it works right here), while
# the Next step stays the bare command the person will type once the shell is
# fixed — and never stands alone: the line above it says to run it in the new
# terminal, so nobody types it where 'ccmorph' is still not found (#273).
printf '%s\n' "Check:  $CCMORPH_CMD doctor"
if [ "$IS_UPDATE" = 0 ] && [ "$CCMORPH_CMD" != ccmorph ]; then
  c_dim "Run the next step in the new terminal above — this one cannot find 'ccmorph' yet:"
fi
[ "$IS_UPDATE" = 1 ] || printf '%s\n' "Next:   ccmorph add <name>"

# Context discovery is metadata-only and automatic on add/unknown launch.
# Installing must never start an inference sweep.
