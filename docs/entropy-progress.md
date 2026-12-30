# Architecture entropy: progress and task pool

This file records the architecture refactor rounds, the automated guards that
keep them from regressing, and any open items. Lasting design decisions live
in [docs/adr/README.md](adr/README.md).

## Current map

- **Entry:** `bin/ccmorph` (symlink to `libexec/ccmorph-core`).
  The `commands` map in `cmd/ccmorph-core/main.go` holds the core subcommand
  handlers. The entry point wires runtime dependencies explicitly at startup
  (zero package `init()` registrations).
- **Distribution:** Homebrew owns installation, upgrade and removal. `make shim`
  builds the source checkout; the CLI only prints package instructions.
- **Package graph:** acyclic, tier-checked by `.go-arch-lint.yml`
  (`make boundaries`), with `TestArchLintGrantsAreMinimal` failing on any
  unused dependency grant. See [ADR 0001](adr/0001-leaf-packages-own-shared-rules.md).
- **Ticket budgets:** `util/budget` owns parsing, environment projection,
  and the control keys; there is no second budget API in `profile`.
- **Runtime and single-owner source guards:**
  - `cmd/ccmorph-core/runtime_guards_test.go`:
    `TestHTTPServersSetReadHeaderTimeout`, `TestNoLibraryOsExit`,
    `TestNoBlockingStateFileOpens`, `TestNoUnboundedLaunchLocks`
  - `cmd/ccmorph-core/arch_guards_test.go`:
    `TestLivenessProbeSingleOwner`, `TestFlockSingleOwner`,
    `TestConfParsingSingleOwner`, `TestClaudeHomeSingleOwner`,
    `TestProtocolLiteralsSingleOwner`, `TestRootEnvVarsOwnedByPaths`,
    `TestBridgeLayoutSingleOwner`, `TestRuntimeLayoutSingleOwner`,
    `TestShellQuoteSingleOwner`, `TestSettingsFileNamesSingleOwner`,
    `TestWindowMarkerSingleOwner`, `TestHTTPTransportsUseExtraCAs`,
    `TestHTTPServersHandleServeErrors`, `TestHTTPServersUseBoundedShutdown`,
    `TestNoNonTestInit`, `TestNoTestOnly`, `TestNoPureForwardingWrappers`,
    `TestNoExportedMutableHooks`, `TestArchLintPolicyIsLocked`,
    `TestArchLintGrantsAreMinimal`
  - `cmd/ccmorph-core/process_guards_test.go`:
    `TestTermSignalsSingleOwner`, `TestBoundedCmdSingleOwner`,
    `TestHardExitSingleOwner`, `TestIsolatedCommandsDrainGroup`,
    `TestLeaseRoleUsesNamedConstants`
  - `cmd/ccmorph-core/doc_guards_test.go`:
    `TestDocCommentsMatchDeclaration`, `TestEntropyProgressListsAllCoreGuards`
  - `cmd/ccmorph-core/feature_map_guard_test.go`:
    `TestFeatureMapPathsAndCoverage`, `TestVerifyFeatureRoutingPathsExist`
  - `cmd/ccmorph-core/complexity_guard_test.go`:
    `TestNoFunctionExceedsComplexityOrLength`, `TestNoStructExceedsFieldLimit`,
    `TestNoTypeExceedsMethodLimit`, `TestUtilPackageScopeBudget`,
    `TestCLIStructAndMethodLimits`
  - `adapter/client_factory_test.go`: `TestOnlyTheProbeClientFactoryBuildsAnHTTPClient`
  - `cli/verb_lists_test.go`: `TestDispatchAnswersExactlyTheListedVerbs`
  - `cli/verbs_msg_test.go`: `TestVerbsMsgPlacement`
  - `ctxwindow/listing_shape_guard_test.go`: `TestOnlyListingShapeReadsTheDataKey`
  - `rc/records_test.go`: `TestProtocolDispatchOnlyInCore`, `TestProtocolRCImportBoundary`
  - `rc/runtime_test.go`: `TestRuntimeNoPackageInit`
  - `router/surface_guard_test.go`: `TestRouterExportedSurfaceIsFrozen`,
    `TestRouterArchitectureLimits`, `TestRouterAuthorizeIsSingleChokepoint`
  - `settingscompose/tombstone_key_test.go`: `TestTombstoneKeyIsOnlySpelledWithTheConstant`
  - `util/psgrace_guard_test.go`: `TestPsGraceIsDecidedOnlyInPsOutput`
  - `util/shared_identity_guard_test.go`: `TestNoTestDerivesAnIdentityFromTheTempDirBase`,
    `TestNoTestDerivesAnIdentityFromAFixedPort`, `TestNoTestDerivesAnIdentityFromAFixedPath`,
    `TestEveryKeychainTestStubsSecurityOnPath`
- **Other verification:**
  - Pre-launch cleanup: `TestSignalStopsPrelaunchAndPrepareHooks`
    and `TestSignalStopsUnrecordedProviderBridge` in
    `cli/launch_signals_test.go` exercise `SIGINT`, `SIGTERM`, `SIGHUP`,
    and `SIGQUIT` before the child starts.
  - Bounded HTTP shutdown: `TestDaemonCloseGracefulShutdownAndTimeoutFallback`
    in `cli/gatewayd/daemon_test.go` and `TestInstanceCloseGracefulShutdownAndBoundedFallback`
    in `adapter/instance_test.go` exercise graceful completion and timeout fallback.
  - `scripts/ci/check-coverage`: enforces ≥ 80% pure Go unit coverage per package.
  - `tests/repo_layout_test.py`, `tests/auth_glob_parity_test.py`,
    `tests/docs_anchor_test.py`, `tests/docs_claims_test.py`,
    `tests/docs_refs_test.py`

## Completed rounds (Historical)

| # | Summary | Current Guard | Status |
|---|---|---|---|
| 1 | `util/modelid` leaf package owns `[1m]` window marker (`WindowMarker`, `TrimWindowMarker`, `CutWindowMarker`) and `TierEnvKey`. | `TestWindowMarkerSingleOwner` | done |
| 2 | Single profile live-lock implementation in `util/paths/livelock.go` (`TakeLive`, `FlockWithin`, `TryUpgradeLive`). | `util/paths` live-lock tests | done |
| 3 | Single `~/.claude` home construction in `util/paths` (`ClaudeHome`, `ClaudeHomeFor`). | `TestClaudeHomeSingleOwner` | done |
| 4 | Bounded `ps` reads and pipe-grace handling owned solely by `psOutput` in `util/hop.go`. | `TestPsGraceIsDecidedOnlyInPsOutput` (`make check-psgrace`) | done |
| 5 | Pass-through layers consolidated into leaf/domain packages (`paths.GlobQuote`, `ProcessTable`). | `make deadcode`, `make boundaries` | done |
| 6 | Single source of truth for CLI verb arity and retired verbs in `cli/main.go` (`verbArity`, `unboundedVerbs`, `retiredVerbs`). | `TestDispatchAnswersExactlyTheListedVerbs` | done |
| 7 | `cmd/ccmorph-core` usage line derived directly from the `commands` map. | Derived by construction | done |
| 8 | Single spelling of Claude settings filenames (`GeneratedFile`, `LocalFile`, `LayerFile`, `BaseFile`, `PolicyFile`) in `settingscompose`. | `TestSettingsFileNamesSingleOwner`, `TestProfileLayerFollowsTheComposedState` | done |
| 9 | Helpers moved out of the root `util` package into dedicated packages (`util/wire`, `util/budget`, `util/agymodel`, `util/daemonclient`, `util/bridge`, `cli/gatewayd`, `cli/store`, `cli/ops`); `util/` shrunk from 10,041 to < 2,000 prod LOC with ≤ 5 CLI-only exports. | `.go-arch-lint.yml`, `TestArchLintGrantsAreMinimal`, `TestUtilPackageScopeBudget`, `TestNoFunctionExceedsComplexityOrLength` | done |
| 10 | Single process liveness probe (`util/proc.Probe` returning `Alive`, `Gone`, or `Unknown`). | `TestLivenessProbeSingleOwner`, `TestProbeTellsTheThreeAnswersApart` | done |
| 11 | Strict profile conf syntax owned by `profile.ParseConf` and shared by `profile`, `ctxwindow`, and `rc`. | `TestReadConfUsesTheLaunchSyntax`, `TestSnapshotRefusesWhatTheLaunchRefuses`, `TestARemovedKeyMayRepeatButALiveKeyMayNot` | done |
| 12 | Remote Control launcher and edge routing consolidated into native Go (`rc/`, `agentproxy/edgeroute.go`); Python launcher retired ([ADR 0004](adr/0004-native-go-rc-boundary.md)). | `TestEdgeNameMakesEveryRouteAUniqueFileNamePart`, `TestSafePartCleansEveryTokenToOneFileNamePart`, `TestStartTagNamesAnUnreadableStartUnknown`, `TestRouteEdgeAnswersOnlyForTheRouteThatWroteIt`, `TestSwitchEdgeCountsOnlyEdgesThatServe`, `TestRCProcStartedSaysWhetherItKnows`, `TestRuntimeBoundariesConfig` | done |
| 13 | Single gateway daemon lifecycle hardened (zero-lease auto-daemon exit, atomic drain handover, bind-before-drain `serve`, lock-FD inheritance, `ReadHeaderTimeout`, bounded `Shutdown`, no library `os.Exit`) ([ADR 0002](adr/0002-single-daemon-leases-and-handover.md)). | `TestHTTPServersSetReadHeaderTimeout`, `TestNoLibraryOsExit`, dedicated `make test-go-race` check | done |

## Open task pool

None open. (The former "silent refusals" item named router helpers that no
longer exist; the router now surfaces profile-conf errors through
`router/config.go` / `router/cli.go`, and the quota verb prints the conf
error it hit.)

## Pending a maintainer's decision

None open.
