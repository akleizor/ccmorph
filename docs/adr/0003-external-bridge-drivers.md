# ADR 0003: External bridge drivers run out-of-process behind a versioned manifest contract

Status: accepted (2026-12-29; documents shipped design)

## Context

`provider` profiles bridge Claude Code's Anthropic Messages API onto external
harnesses or OAuth runtimes (such as `cliproxyapi` or the Antigravity CLI).
Linking vendor-specific adapters directly into `ccmorph-core` would:

1. Couple the generic core binary to third-party CLIs, OAuth flows, and rapidly
   changing wire quirks.
2. Require rebuilding and re-releasing `ccmorph-core` for every new harness or
   vendor protocol change.
3. Expand the core binary's attack surface and dependency graph.

## Decision

External bridge drivers run out-of-process as standalone executables discovered
via JSON manifests (schema version 1, specified in
[docs/BRIDGE_CONTRACT.md](../BRIDGE_CONTRACT.md)):

- Bundled manifests live in `share/drivers/` (e.g., `share/drivers/agy.json`
  selecting `libexec/ccmorph-driver-agy`) and take precedence over user
  manifests under `<state>/drivers/`.
- The core owns shared lifecycle, locking, loopback port allocation, scratch
  directory isolation, environment filtering, version-stamp comparison, and
  graceful drain (`SIGTERM` → 5 s grace → `SIGKILL`).
- Each driver binds strictly to `127.0.0.1`, requires the core-supplied
  instance key passed via environment (never argv), and exposes `/health`,
  `/v1/models`, and `/v1/messages`.
- Reusable ACP-to-Messages translation lives in `acpbridge/`, while
  Antigravity-specific wiring stays isolated in `agyadapter/` and
  `cmd/ccmorph-driver-agy`. `ccmorph-core` never imports `acpbridge` or
  `agyadapter`.

## Enforcement

- `.go-arch-lint.yml` enforces that `cmd/ccmorph-core`, `cli`, `shim`, and
  gateway packages cannot import `acpbridge` or `agyadapter`.
- `docs/BRIDGE_CONTRACT.md` defines schema version 1, validated by bridge driver
  unit tests and `cmd/ccmorph-driver-agy/main_test.go`.

## Consequences

- Adding a new harness requires only an executable and a JSON manifest, with no
  core rebuild.
- Core upgrades and driver upgrades evolve independently while version-stamped
  drivers still drain cleanly when rebuilt.
