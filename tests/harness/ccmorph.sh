# The zsh test harness: what the suites source to get `ccmorph()` and the
# launcher vocabulary, curried onto the Go core. The product ships no zsh
# library; `ccmorph` is the core, and only tests need this.
#
# ROOT is the checkout: this file lives at <root>/tests/harness/ccmorph.sh.
_CCMORPH_ROOT="${${(%):-%x}:A:h:h:h}"
_CCMORPH_DIR="${CCMORPH_STATE_DIR:-${CCMORPH_HOME:+$CCMORPH_HOME/config}}"
_CCMORPH_DIR="${_CCMORPH_DIR:-${XDG_CONFIG_HOME:-$HOME/.config}/ccmorph}"
_CCMORPH_LIB_DIR="${CCMORPH_LIB_DIR:-$_CCMORPH_ROOT/lib}"
# libexec sits beside lib/ in every install; a test's copied install names its
# own by CCMORPH_LIB_DIR.
_CCMORPH_LIBEXEC_DIR="${CCMORPH_LIBEXEC_DIR:-${CCMORPH_LIB_DIR:+${CCMORPH_LIB_DIR:A:h}/libexec}}"
_CCMORPH_LIBEXEC_DIR="${_CCMORPH_LIBEXEC_DIR:-$_CCMORPH_ROOT/libexec}"
_CCMORPH_PROFILE_DIRS="$_CCMORPH_DIR/profiles"
_CCMORPH_CONTEXT_POLICY="${CCMORPH_CONTEXT_POLICY:-$HOME/.agents/runtime/policies/context.json}"
_CCMORPH_LOG="${_CCMORPH_LOG:-${TMPDIR:-/tmp}/ccmorph-${UID}.log}"

zmodload -i zsh/datetime 2>/dev/null

source "${${(%):-%x}:A:h}/ccmorph-launch.zsh" || return 1
