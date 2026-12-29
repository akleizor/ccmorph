#!/bin/sh
# ccmorph one-click installer: a thin POSIX sh bootstrapper. It names Windows,
# fetches/unpacks a remote copy when run outside a tree, then delegates local
# install and --uninstall to ccmorph-core's `install` entrypoint. ccmorph-core
# owns copies, layout, dependencies, uninstall discovery and report; nothing here
# edits your shell or writes a profile or token. Installing never needs zsh.

# Windows shells (Git Bash, MSYS, Cygwin) are not supported: say so before the
# download and before anything is written.
case "$(uname -s 2>/dev/null)" in
  MINGW*|MSYS*|CYGWIN*)
    echo "ccmorph runs on macOS and Linux, including WSL. On Windows, open a WSL shell and run this again there." >&2
    exit 1 ;;
esac

# Remote one-liners have no tree beside them: fetch and unpack the archive, then
# hand over to its own install.sh. `--remote` forces this from inside a tree.
# No `set -eu` yet: this block runs under the shell the one-liner used.
_ccm_local=0
case "$0" in
  */install.sh|install.sh)
    [ -r "$0" ] && [ -d "$(dirname "$0")/libexec" ] && _ccm_local=1 ;;
esac
if [ "$_ccm_local" = 0 ] || [ "${1:-}" = "--remote" ]; then
  [ "${1:-}" = "--remote" ] && shift
  # Default is the latest release tarball; CCMORPH_REF opts into a ref archive
  # (CCMORPH_REF=main for unreleased code); CCMORPH_INSTALL_URL replaces either.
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
  # Validate the core before handing over: a tag archive is coreless, and an
  # older installer could copy lib/ before failing (#721). Uninstall places
  # nothing, so it still delegates a coreless archive to its own installer.
  if [ "${1:-}" != "--uninstall" ]; then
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
  sh "${_ccm_src}install.sh" "$@"
  _ccm_rc=$?
  rm -rf "$_ccm_tmp"
  exit $_ccm_rc
fi

set -eu
_ccm_uninstall=0
if [ "${1:-}" = "--uninstall" ]; then
  _ccm_uninstall=1
fi

# Find the physical source tree, following a symlinked install.sh and symlinked dirs.
_ccm_script=$0
_ccm_hops=0
while [ -L "$_ccm_script" ] && [ "$_ccm_hops" -lt 40 ]; do
  _ccm_hops=$((_ccm_hops + 1))
  _ccm_link=$(readlink -- "$_ccm_script" 2>/dev/null) || break
  case "$_ccm_link" in
    /*) _ccm_script=$_ccm_link ;;
    *) _ccm_script=$(dirname -- "$_ccm_script")/$_ccm_link ;;
  esac
done
_ccm_src=$(CDPATH= cd -P -- "$(dirname -- "$_ccm_script")" 2>/dev/null && pwd) \
  || _ccm_src=$(dirname -- "$_ccm_script")

_ccm_os=$(uname -s | tr '[:upper:]' '[:lower:]')
_ccm_arch=$(uname -m)
case "$_ccm_arch" in
  x86_64) _ccm_arch=amd64 ;;
  aarch64) _ccm_arch=arm64 ;;
esac

_ccm_core=""
for _ccm_f in "$_ccm_src/libexec/ccmorph-core-${_ccm_os}-${_ccm_arch}" "$_ccm_src/libexec/ccmorph-core"; do
  if [ -f "$_ccm_f" ] && [ -x "$_ccm_f" ]; then _ccm_core=$_ccm_f; break; fi
done
if [ -n "$_ccm_core" ]; then
  if [ "$_ccm_uninstall" = 1 ]; then
    exec "$_ccm_core" install --uninstall --source-root "$_ccm_src" --os "$_ccm_os" --arch "$_ccm_arch"
  fi
  exec "$_ccm_core" install --source-root "$_ccm_src" --os "$_ccm_os" --arch "$_ccm_arch"
fi

# Installing needs the source core beside the installer (a tag archive carries
# only libexec/.gitkeep; a checkout needs `make shim`). Refuse untouched.
if [ "$_ccm_uninstall" = 0 ]; then
  printf '%s\n' \
    "No ccmorph-core binary for ${_ccm_os}-${_ccm_arch} beside this installer." \
    "  From a checkout: run 'make shim' (needs Go), then re-run ./install.sh." \
    "  Otherwise install a release: it ships the binary for your platform." \
    "  Nothing was changed."
  exit 1
fi

# Uninstall with no source core uses a compatible installed core, probed
# non-mutatingly first (there is no standalone shell uninstaller). Discovery
# order matches Go: configured root, command symlink, legacy .ccmorph-libdir.
_ccm_home=${HOME:-}
_ccm_trim() {
  _t=$1
  while :; do case "$_t" in [[:space:]]*) _t=${_t#?} ;; *) break ;; esac; done
  while :; do case "$_t" in *[[:space:]]) _t=${_t%?} ;; *) break ;; esac; done
  printf '%s' "$_t"
}
_ccm_ch=$(_ccm_trim "${CCMORPH_HOME:-}")
_ccm_xdg=$(_ccm_trim "${XDG_CONFIG_HOME:-}")
if [ -n "$_ccm_ch" ]; then
  _ccm_cfg=$_ccm_ch/config
else
  _ccm_cfg=${_ccm_xdg:-${_ccm_home}/.config}/ccmorph
fi
_ccm_try() { [ -x "$1" ] && "$1" install --supports-install >/dev/null 2>&1; }
_ccm_take() {
  _ccm_try "$1/libexec/ccmorph-core" || return 1
  _ccm_core=$1/libexec/ccmorph-core
}
_ccm_root=""
if _ccm_take "$_ccm_cfg"; then :; else
  if [ -L "$_ccm_home/.local/bin/ccmorph" ]; then
    _ccm_t=$(readlink -- "$_ccm_home/.local/bin/ccmorph" 2>/dev/null) || _ccm_t=""
    case "$_ccm_t" in
      /*/libexec/ccmorph-core|/*/bin/ccmorph) _ccm_root=$(dirname -- "$(dirname -- "$_ccm_t")") ;;
    esac
  fi
  if [ -z "$_ccm_root" ] && [ -r "$_ccm_home/.local/bin/.ccmorph-libdir" ]; then
    _ccm_rec=""
    { IFS= read -r _ccm_rec < "$_ccm_home/.local/bin/.ccmorph-libdir"; } 2>/dev/null || :
    _ccm_rec=$(printf '%s\n' "$_ccm_rec" | sed 's/^[[:blank:]]*//; s/[[:blank:]]*$//')
    case "$_ccm_rec" in
      /*) _ccm_root=$(dirname -- "$_ccm_rec") ;;
    esac
  fi
  if [ -n "$_ccm_root" ]; then _ccm_take "$_ccm_root" || true; fi
fi
if [ -n "$_ccm_core" ]; then
  exec "$_ccm_core" install --uninstall --source-root "$_ccm_src" --os "$_ccm_os" --arch "$_ccm_arch"
fi

printf '%s\n' \
  "ccmorph: no compatible ccmorph-core is beside this installer or installed." \
  "  Reinstall ccmorph from a release, then run --uninstall again." \
  "  Nothing was changed." >&2
exit 1
