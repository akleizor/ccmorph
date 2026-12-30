# ADR 0004: Remote Control lives in an isolated Go `rc` extension imported only by `cmd`

Status: accepted (2026-12-29; documents shipped design from #2160)

## Context

The optional Remote Control add-on (`ccmorph-rc`, `ccmorph-rc-hosts`) originally
ran as Python scripts beside the Go core. Maintaining a parallel Python runtime
duplicated profile parsing, process-liveness probes, edge naming rules, and
daemon lease handling, and required a Python interpreter solely for Remote
Control.

However, Remote Control is strictly optional and carries its own supervisor
loop, host registry, and edge handoff protocol. Merging it into `cli/` or core
packages would tangle core launches with Remote Control state.

## Decision

Remote Control is compiled into `bin/ccmorph` as a dedicated top-level
extension package `rc/` (`cmd/ccmorph/main.go` dispatches `--internal rc` / `--internal rc-hosts`
and symlink argv0 `ccmorph-rc` / `ccmorph-rc-hosts`), while preserving strict
one-way isolation:

- `rc` may import only leaf packages, domain packages, `util`, `util/bridge`,
  `util/daemonclient`, and `agentproxy` (the `rc` row of `.go-arch-lint.yml`).
- `rc` never imports `cli`, `shim`, `quota`, `router`, `quirks`, `translator`,
  or `adapter`.
- **Only `cmd/ccmorph` may import `rc`.** Neither `cli` nor any lower tier
  may depend on `rc`.
- `addons/remote-control/ccmorph-rc` and `addons/remote-control/ccmorph-rc-hosts`
  are thin POSIX `#!/bin/sh` exec wrappers that preserve the existing `install.sh`
  and LaunchAgent paths. They follow file symlinks without dereferencing Homebrew
  `opt/` ancestors, then exec `ccmorph --internal rc` or `ccmorph --internal rc-hosts`,
  respectively.

## Enforcement

- `.go-arch-lint.yml` (`make boundaries`) enforces `rc`'s allowed imports and
  ensures only `cmd` lists `rc` in `mayDependOn`.
- `rc/runtime_test.go` (`TestRuntimeBoundariesConfig`,
  `TestRuntimeArchitectureDocsRecordRC`) and `rc/records_test.go`
  (`TestProtocolRCImportBoundary`, `TestProtocolDispatchOnlyInCore`) verify
  the boundary in Go tests.

## Consequences

- All Remote Control runtime logic runs in Go (`rc/`). Removing the parallel
  Python implementation eliminates cross-language drift in profile parsing,
  liveness probing, edge route rules, and daemon lease acquisition.
- Neither `bin/ccmorph` nor the optional Remote Control add-on has a Python
  runtime dependency, including when launched through the wrappers.
- Uninstalling the add-on stops the LaunchAgent and removes the wrapper links;
  it leaves the compiled Go commands intact. Removing Remote Control from the
  codebase touches `addons/remote-control/`, `rc/`, the RC subcommand and argv0
  dispatch entries in `cmd/ccmorph/main.go`, the edge proxy in
  `agentproxy/edge*.go`, and the diagnostics in `cli/doctor_rc.go`.
