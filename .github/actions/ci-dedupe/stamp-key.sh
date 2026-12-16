#!/usr/bin/env bash
# One scoped green-tree key writer for ci-dedupe and ci-stamp: scope (full|selective), event, and
# host-side toolchain footprint. Prints key=value lines for GITHUB_OUTPUT.
set -euo pipefail
scope="${SCOPE:-full}"
case "$scope" in
  full|selective) ;;
  *) printf "::error::green-tree stamp scope must be 'full' or 'selective', got '%s'\n" "$scope" >&2; exit 1 ;;
esac
hash_stdin() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum | cut -d' ' -f1
  else
    shasum -a 256 | cut -d' ' -f1
  fi
}
env_digest="${ENV_DIGEST:-}"
if [ -z "$env_digest" ]; then
  env_digest=$({
    uname -srm 2>/dev/null || true
    for tool in python3 uv node npm go; do
      if command -v "$tool" >/dev/null 2>&1; then
        printf '%s=' "$tool"
        if [ "$tool" = "go" ]; then go version 2>&1 || true; else "$tool" --version 2>&1 || true; fi
      fi
    done
  } | hash_stdin | cut -c1-16)
fi
event_scope="${GITHUB_EVENT_NAME:-unknown}:${GITHUB_REF:-}"
scope_hash=$(printf 'scope=%s\nevent=%s\nenv=%s\n' "$scope" "$event_scope" "$env_digest" | hash_stdin | cut -c1-16)
tree_sha="${TREE_SHA:-}"
stamp_name=""
if [ -n "$tree_sha" ]; then
  stamp_name="ci-green-tree-${tree_sha}-${scope_hash}"
fi
printf 'env_digest=%s\n' "$env_digest"
printf 'scope_hash=%s\n' "$scope_hash"
printf 'stamp_name=%s\n' "$stamp_name"
printf 'name=%s\n' "$stamp_name"
