# Architecture entropy: progress and task pool

This file records the refactor rounds: what changed, how it is enforced, what
is still open, and what needs a maintainer's decision. Decisions with lasting
effect are recorded as ADRs in `docs/adr/`.

## Map (2026-11-29 baseline)

- **Entry:** `bin/ccmorph`, then `lib/ccmorph.sh`, then `ccmorph-core`.
  `cmd/ccmorph-core/main.go` holds the one subcommand switch.
- **Package graph:** acyclic. The layers are in
  [ADR 0001](adr/0001-leaf-packages-own-shared-rules.md).
- **Main source of entropy:** `util/` has 50 non-test files. Most of their
  exports have only `cli` as a caller: doctor, launch argv and flags,
  pickers, store, fetch, reach, relay, compinit. `util` imports
  `settingscompose`, `ctxwindow` and `profile`, so packages below it copy
  its helpers.
- **Existing guards:** `tests/go_helper_dedup_test.py` (banned copies),
  `tests/duplicate_definitions_test.py`, `tests/repo_layout_test.py`, and
  the env-list rule in `profile/envkeys.go`.

## Rounds

| # | Change | Guard | Status |
|---|---|---|---|
| 1 | #544: `util/modelid` leaf package. 30 hand-written marker strips and first-`[` cuts now call `modelid.TrimWindowMarker`. Tier env keys are built from `TierEnvKey`. | `test_the_window_marker_is_spelled_once_issue_544`, tier guard without exemptions | done (#1059) |
| 2 | The profile live-lock protocol had two copies, in `util/setup.go` and `settingscompose/compose.go`: path, bounded wait, inode recheck, open loop and errors. It is now one `util/paths/livelock.go`, and `util` and `settingscompose` call it. Review fix to round 1: the launch window probe cuts the marker where the engine does (`CutWindowMarker`); the adapter and doctor keep `TrimWindowMarker`, as the adapter does. | `paths` `TakeLive` tests; the dedup guard bans `flockWithin`, `lockWithin`, `sameLockInode` and `lockNamesFile`; zsh `test_the_window_probe_cuts_the_marker_where_the_engine_does` | done |
| 3 | Claude Code's own directory was joined on a raw `$HOME` at ten sites (relative to the cwd when HOME was unset, #138) and on `os.UserHomeDir()` with its error dropped at two more. `paths.ClaudeHome()` builds it on `paths.Home`; every site calls it, and the router's rc fallback and the cache migration use `paths.Home`. | dedup guard `test_claude_home_is_built_once` (mutation-checked) | done |
| 4 | `util/stale_gc.go` ran its overlay scan as a bare `ps` with no deadline (REVIEW.md kind 16), so a stalled table read hung the launch. It now runs through `psCmd` under a one-second bound; a stalled scan keeps every candidate for the next launch, and a failed one still reaps. | `TestGCOverlays…` stalled-scan case; dedup guard `test_ps_runs_only_through_ps_cmd` (mutation-checked) | done |
| 5 | Pass-through layers: `util.GlobQuote`, `cli.globQuote` and a third copy in `agentproxy` (the same replacer, letter for letter) now call `paths.GlobQuote`; `HopTarget`, `SessionAdapter` and `ProcStartToken` are the implementations, not one-line forwarders; `ModelsAnswer` (one test caller) is gone; `ModelsListing`, `BridgeStop` and `ReadOwnedRegular` are unexported. `ProcessTable` stays: it is the boundary that hands out the named `ProcTable`. | dedup guard bans `globQuote`, `findHopTarget`, `findSessionAdapter`, `procStartToken` | done |
| 6 | cli verb lists: `realVerbs` was a third hand-kept list beside `verbArity` and `ownVerbs`. It is now built from `verbArity` plus `unboundedVerbs`; the retired aliases are one `retiredVerbs` list. The lists keep different facts (word count, never-forwarded, retired), so they stay apart rather than merge. | `TestDispatchAnswersExactlyTheListedVerbs` parses `dispatch` and pins its cases to the lists (mutation-checked) | done |
| 7 | `cmd/ccmorph-core`: the usage string named 7 of 13 commands. One `commands` table now holds them, and the usage line is built from its keys. | the usage line is derived, so it cannot drift | done |
| 8 | Settings file names: `settings.profile.json`, `cache/settings.base.json` and `settings.json` were literals in `cli` and `util`, and `cli` decided on its own which file is the profile's layer. `settingscompose` exports `GeneratedFile`, `LayerFile`, `BaseFile` and `ProfileLayer`; every site uses them. | `TestProfileLayerFollowsTheComposedState`; dedup guard `test_the_settings_file_names_are_spelled_once` | done |
| 9 | cli-only util files: `claudehelp.go`, `launchargv.go` and `launchflags.go` (and their tests) had no caller but `cli` and called nothing else in `util`; they now live in `cli`, unexported. `compinit.go` stays (zsh calls its verbs through `ccmorph-core util`), and so does `doctor.go` (`util/masking.go` calls `NativeBase`). | the moved tests run in `cli` | done |
| 10 | Process liveness in Go: 18 `kill(pid, 0)` checks read EPERM two ways, 11 as gone and 7 as alive, each by its own spelling. `util/proc.Probe` returns `Alive`, `Gone` or `Unknown`; every Go site now states which way it reads `Unknown` (maintainer decision 2026-11-29: option C). Follow-up: `Probe` answers `Gone` for a pid no process can hold (0, negative, past MaxInt32), and the private-view reaper in `util/stale_gc.go` keeps a view whose owner answers `Unknown`, as its own "never on a guess" rule (#189) says. The Remote Control add-on keeps no probes of its own; its Go core calls `util/proc.Probe` in-process, each site stating how it reads `Unknown` — the wait in `retire_sidecar` and `gone_within` keep waiting, the bridge-pointer read and the file sweep keep what they cannot disprove, and `host_state` calls it "unknown" as it already did. `lib/ccmorph-launch.zsh` keeps its `kill -0`: it is a bounded loop over this shell's own child, where a probe per iteration would buy one answer for one exec. | `TestProbeTellsTheThreeAnswersApart`; `TestGCReapsWhatAKilledLaunchLeaves`; dedup guards `test_liveness_is_probed_only_through_proc` and `test_the_liveness_guard_reads_every_spelling` | done |
| 11 | Profile conf syntax: `ctxwindow` read confs leniently (trimmed, skipped lines without `=`, last duplicate won, CR read as newline) while the launch refused all of these, so the router and picker could read half of a conf the launch would not run. `profile.ParseConf` is the one line syntax of the Go readers; `profile`'s read and `ctxwindow.ReadConf`/`Snapshot` both use it (maintainer decision 2026-11-29: strict; [ADR 0001](adr/0001-leaf-packages-own-shared-rules.md)). It is syntax only: an unknown key or a bad value is still refused by the launch alone. Follow-up: the context migration skips a refused conf, names it, and keeps that profile's legacy data, instead of failing every verb; a removed key may repeat, as it could before. The Remote Control add-on's `profile_field` took the first `key=` line and stripped the value, so it could count a profile the launch refuses as an account; its Go core reads profiles through `profile.Read` and `rc.ReadProfile`, which project only non-secret fields and never a secret. That read is `profile.Read`, the launch's whole read, not its line syntax alone, so a conf the launch would refuse for an unknown key or a missing type is no field either: the add-on reads that as "not a Claude account", which is what a profile the launch will not run is. | `TestReadConfUsesTheLaunchSyntax`; `TestSnapshotRefusesWhatTheLaunchRefuses`; `TestMigrationSkipsARefusedConfAndMigratesTheRest`; `TestARemovedKeyMayRepeatButALiveKeyMayNot`; dedup guards `test_the_addon_reads_a_conf_only_through_the_core` and `test_the_addon_conf_guard_reads_every_spelling` | done |
| 12 | Remote Control edge rules: the add-on kept a second copy of the edge rules in `addons/remote-control/rc_route.py` — edge naming, the process start, whether an edge serves and which one a `--switch` hands to — beside `agentproxy/edgeroute.go`, which the launcher, the supervisor and the proxy's fallback note already follow. The copies had drifted: the Python one refused a pid of 0 or less a start, the Go one read macOS's `kern.proc.pid` for pid 0 and answered with the kernel's own mark, so a record naming pid 0 passed for a live edge's identity (#595). `rc_route.py` is gone; the rules live in `agentproxy/edgeroute.go` and Go callers use them in-process. The only Remote Control helper still exposed as a `util` verb is `rc-proc-started`, registered through `util.Register` for the detached POSIX sh route watcher, since util cannot import agentproxy ([ADR 0001](adr/0001-leaf-packages-own-shared-rules.md)). | `TestEdgeNameMakesEveryRouteAUniqueFileNamePart`; `TestSafePartCleansEveryTokenToOneFileNamePart`; `TestStartTagNamesAnUnreadableStartUnknown`; `TestRouteEdgeAnswersOnlyForTheRouteThatWroteIt`; `TestSwitchEdgeCountsOnlyEdgesThatServe`; `TestRCProcStartedSaysWhetherItKnows`; the RC suites, which now make an edge really serve rather than stub the rule | done |

## Task pool (ranked by value and risk)

1. **Silent refusals:** the router (`readServed`, `profileTier`) and the quota
   warning turn a conf refusal into a default without a word; only a launch
   names it (INTENT 8).

## Pending a maintainer's decision

None open.
