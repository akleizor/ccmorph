# ADR 0001: A rule many packages compare lives in a leaf package

Status: accepted (2026-11-29)

## Context

The Go packages form one acyclic, tier-checked graph whose live authoritative
specification is `.go-arch-lint.yml` (checked by `make boundaries`).
Historically, `util` sat high in that graph, so a helper defined there could
not be reached from `profile`, `ctxwindow`,
`settingscompose`, or `shim`. Each time a rule was needed below `util`, it was
written out again: #423 moved five predicates to `ordjson`; #422 moved the
file predicates to `util/paths`; #544 found the model-id window marker
stripped by hand at 30 sites (15 case-sensitive, 8 cutting at the first `[`),
next to the one helper in the historical tier helper file that only packages
above `util` could call.

## Decision

A rule that more than one package compares has its one definition in a leaf
package. Leaves import the standard library and other leaves. The only
external-module exception is `netroute` importing
`golang.org/x/net/http/httpproxy` from `golang.org/x/net`, the sole direct
external Go dependency in `go.mod`. Callers name the leaf; `util` does not
re-export it.

- `util/paths`: file system layout, root-env ownership (`AnchorRootEnv`,
  `AnchorPath`, `ResolveReal`, `ProfileRootFromEnv`, `LibDirFromEnv`,
  `ClaudeHomeSpelling`), path predicates, atomic writes, file locks
  (`FlockFile`, `FlockContext`, `OpenLockedFile`, `OpenLockedFileContext`), and
  POSIX shell quoting (`ShellQuote`).
- `util/modelid`: model-id spellings: the tier words, the `[1m]` window
  marker (`WindowMarker`, `TrimWindowMarker`, `HasWindowMarker`), and the
  tier env key (`TierEnvKey`). These are two marker rules with different
  meanings, so they have two names. `TrimWindowMarker` strips a trailing
  marker; every routing and lookup surface uses it.
  `CutWindowMarker` cuts at the first marker found anywhere in the id, the
  way Claude Code's engine reads it; only the engine mirrors use it: the
  reserve, the window-registry walk and the route ceiling.
- `util/proc`: whether a recorded pid is alive (`Probe`): `Alive`, `Gone`, or
  `Unknown` when kill(pid, 0) answers EPERM. Each caller writes how it reads
  `Unknown`: a process watching its parent, or a reaper of disposable files,
  as gone; a check that would delete or tear down state a live session may
  still use as alive. The same package defines shared termination signals
  (`TermSignals`), process-group teardown (`StopGroup`, `DrainGroup`,
  `WaitGroupGone`), and bounded, cancellation-isolated commands. `IsolateCmd`
  puts an already-built `exec.Cmd` in its own process group, kills that group
  on cancellation, and caps post-exit output pipe drains at 500 ms.
  `IsolateGracefulCmd` sends SIGTERM to the group on cancellation and gives
  the child a bounded grace period. Callers follow it with `proc.DrainGroup`
  after the command returns to clear surviving group members. `BoundedCmd`
  builds a context-bound command through `IsolateCmd`; `Run`, `RunOutput`, and
  `RunCombinedOutput` use `BoundedCmd` and drain surviving group members.
  Callers that manage teardown explicitly set `Setpgid` directly for both
  short-lived and long-lived supervised commands. Examples include
  `util/agymodel`, `adapter/adapter`, `quota/refresh`, `translator/bridge`, and
  `shim/catalogue`, which use `proc.StopGroup` or `proc.DrainGroup`.
- `profile.ParseConf` (not a leaf: `profile` imports only leaves, and every
  conf reader can reach it): the one line syntax of a profile conf. A line is
  empty, a `#` comment, or `key=value` with no CR, a key with no whitespace,
  and no live key twice. Every reader refuses what the launch refuses, rather
  than reading half of it (maintainer decision 2026-11-29: strict).
- `ordjson`: ordered JSON and the scalar predicates (#423).
- `netroute`: proxy and CA routing plus HTTP construction and lifecycle helpers (`Transport`, `LocalTransport`, `NewServer`, `Shutdown`).
- `util/wire`: wire keys, tag validators, environment parsing helpers, and
  placeholder/carrier signature constants shared across shim, proxies, and
  drivers.
- `util/budget`: guarded ticket budget parsing, environment projection, and
  the four control-key names. `profile.LaunchEnv` includes those keys for
  launch cleanup; consumers that need only the budget keys use
  `budget.TicketBudgetEnv` directly.

A new leaf needs a rule with callers in at least two packages that cannot
reach each other's copy. It must take those callers in the same change.

## Enforcement

- `.go-arch-lint.yml` (checked via `make boundaries` and
  `TestArchLintGrantsAreMinimal`) enforces the exact import-tier graph and
  fails if any component declares an unused dependency grant.
- Go AST single-owner guards in `cmd/ccmorph-core/arch_guards_test.go`
  (`TestLivenessProbeSingleOwner`, `TestFlockSingleOwner`,
  `TestShellQuoteSingleOwner`, `TestClaudeHomeSingleOwner`,
  `TestRootEnvVarsOwnedByPaths`,
  `TestSettingsFileNamesSingleOwner`, `TestWindowMarkerSingleOwner`) and
  `cmd/ccmorph-core/process_guards_test.go` (`TestTermSignalsSingleOwner`,
  `TestBoundedCmdSingleOwner`) prevent duplicate leaf rules outside their owning
  packages. `TestNoPureForwardingWrappers` in `arch_guards_test.go` prevents
  wrappers that merely forward to the owning function. Where a rule depends
  on what a name denotes, use `go/types` to resolve it rather than relying
  on its spelling. The separate `TestPsGraceIsDecidedOnlyInPsOutput` guard in
  `util/psgrace_guard_test.go` checks ownership of pipe grace.
- `tests/repo_layout_test.py` guards the top-level package layout.

## Consequences

- `profile/envkeys.go` and `ctxwindow/conf.go` build their tier env keys
  from `modelid.TierEnvKey`. The guard no longer exempts them.
- A bracket-bearing id (`vendor[beta]`) passes whole on every surface. A
  `[1M]` id sizes, maps and routes the same as its `[1m]` spelling.
- For `vendor[beta]` only, the shared adapter key now includes the brackets.
  The old adapter becomes idle and a new one starts. No stored data uses
  that key.
