# Changelog

> The window-recording verb became `probe` in v2.4.0. Entries below use that
> spelling throughout, including ones describing releases that shipped its
> predecessor — so a reader following an old entry types the command that exists
> today. The former spelling still dispatches, undocumented.

## Unreleased

- Make `PreToolUse:Agent` fail open on plain native Claude Code `Agent` calls (no `@ccmorph` directive): leave `model=`, frontmatter `model:`, and `fork` calls untouched, and pass through to native Claude Code on any routing/backoff/classifier/staging failure instead of inventing synthetic `PreToolUse:Agent` denials. Keep fail-closed enforcement strictly on explicit `@ccmorph <profile>[/<model>]` pins, let full pins bypass local backoff, and shorten `transient` backoff from `15m→24h` to `2m→60m`.
- Remove synthetic `small|mid|top` difficulty tiers (`--tier`, `Label.Tier`, `tier_cap`, `only`, `maxTier` downgrade loop) from `router` in favor of seven task-angle domains (`mechanical`, `code`, `architecture`, `design`, `writing`, `vision`, `search`) and joint `(model, effort)` selection using `(λ·C + TimeValue·(rework + wait)) / P(success)`.
- Replace `router` hard-floor cost sorting with Expected Cost-to-Solve `(λ·C + W_tier) / P(success)`: supersede older versions per model series before scoring (preserving parameter-size tokens like `8b`/`70b`/`35b-a3b`), calibrate Arena Elo and `%` benchmarks onto one log-odds probability scale with cross-domain imputation for newly released unmeasured models, allow explicit `small|mid|top` tiers across all six domains, bill historical cache reads at `0.1×` without Anthropic-specific cold-write surcharges, remove synchronous per-model LLM label calls, and refresh stale `quota.json` in native `Agent` hooks.
- Normalize benchmark `costPerTask` onto the per-task token scale in `router`, apply effort-variant `costPerTask` on flat domains (`writing`, `vision`, `design`, `search`), and fail loudly when a `@ccmorph <domain>` directive is used while automatic routing is disabled.
- Remove silent effort auto-clamping (`quirks/effort.go` 400 regex rewrite, `acpbridge` effort ladder/clamp, and translator `max`→`xhigh` / Gemini `XHIGH`→`HIGH` / `gemini-2.5` budget hardcodes) so unsupported effort levels fail loudly per `INTENT.md` promise 2; move `thought_level` into `agyadapter`'s `Backend.EffortConfigID`, and fall back to the target profile's default effort whenever `hop`, `reload`, or `--resume` replaces an unserved model with the target's default.
- Document that bridge teardown kills surviving members of the driver's process group as soon as the driver is confirmed to have exited.
- Document that `CCMORPH_PRELAUNCH` kills any surviving descendants in its process group when the script exits.

## v0.6.81 — 2027-01-02

- fix(quirks,acpbridge,translator,cli): remove silent effort auto-clamp and drop stale effort on model fallback (#2326)
- fix(translator): send budget-shaped thinking config to Gemini 2.5 (#2330)
- fix(ci): lint-go fails the boundaries-deadcode step on the children's wait statuses (#2327)
- fix(ci): release through protected main after required checks (#2328)
- fix(build): make shim build bin/ccmorph in a fresh checkout (#2342)
- fix(router): normalize benchmark costPerTask scale and fail loud on disabled domain directives (#2346)
- feat(router): replace hard-floor cost sorting with expected cost-to-solve (#2347)
- feat(router): replace difficulty tiers with task domains and joint (model, effort) selection (#2348)
- fix(release): preflight approved identity before protected-main cut (#2349)
- fix(router): fail closed on removed saved tier restrictions (#2351)
- fix(router): drop vision-ineligible routes before series dedup (#2350)
- fix(suite): kill the worker process group even after it exits (#2357)
- fix(tests): bound child.zsh lifetime and always killpg worker group on teardown (#2360)
- fix(router): soft-demote temporary backoff and let full pins bypass backoff (#2361)
- fix(router): never deny plain native Agent calls in PreToolUse (#2362)
- fix(tests,cli): speed up pytest suite and route launch probes through profile proxy (#2319)

## v0.6.80 — 2026-12-31

- **Complete exit resume hint & `--resume` effort inheritance**: include `--model`, `--dangerously-skip-permissions` (or `--permission-mode <mode>`), and `--effort` in `ccmorph: resume:` output to match Claude Code's native resume line, and restore the transcript's recorded effort level on bare `--resume` via tail-first `ops.ResumeEffort` (#2313).

## v0.6.79 — 2026-12-31

- **Prevent self-linked session transcripts**: resolve symlinked parent directories in `carryTranscript` and `carrySessionSidecar` before symlinking so carrying a transcript across a symlinked `~/.claude` store never creates an `ELOOP` self-link (#2291).
- **Actionable router denial hint**: include the `@ccmorph <profile>/<model>` line-1 pin hint when `PreToolUse` denies an explicit model or profile-only request on policy (`advisor only`, `tier ceiling`, `disabled`) (#2291).

## v0.6.78 — 2026-12-30

- **Zero-key public context-window discovery & 400 effort auto-clamp**: fall back across `models.dev`, OpenRouter, HuggingFace, and ModelScope (including `:tag` suffix stripping) for context-window discovery, and automatically step down and cache unsupported reasoning/output effort levels on HTTP 400 — including OpenAI `error.param` and translated `max`→`high` responses (#2265, #2266).
- **Single `bin/ccmorph` binary & `make build`**: rename `cmd/ccmorph-core` to `cmd/ccmorph` building `bin/ccmorph` directly with explicit `--internal` sub-command dispatch, rename `make shim` to `make build`, and keep `libexec/` solely for out-of-process helper binaries (#2287).
- **Expanded MIT PII masking & slimmer UI**: add MIT-licensed masking rules in `shim/mask_rules.go`, remove legacy v1 `shim report`/`outcome`, and slim `cli/ui/` (#2264).
- **Codebase slimming & legacy debt harvest (−7.6k prod Go LOC)**: de-fragment over-split Go helpers (#2260, #2261), remove the retired self-made installer and historical migration layers (#2263), drop the dead external-translator subprocess chain (#2270), flatten CLI launch/store glue and retired aliases (#2271), drop `type=proxy` fold / `NonFiniteToNull` / inline `context_discovered` compat (#2272), cut obsolete adapter external-child supervision and RC env self-forking (#2284), and add machine-checked `.features/*.yaml` capability maps (#2283).
- **Fixes & test stability**: persist wire usage receipts for non-shim targets (#2262), report `InputEnded` on SIGHUP search exit (#2269), and stabilize/speed up Go, Python, and Zsh suites (#2253, #2254, #2257, #2268).

## v0.6.77 — 2026-12-30

- **Self-contained root (`CCMORPH_HOME` / `--home <dir>`)**: redirect profile config (`<dir>/config`), derived state (`<dir>/state`), and shared Claude harness layer (`<dir>/claude`) into one writable directory so ccmorph works cleanly when `$HOME` is read-only or sandboxed, without writing to `$HOME` (#2250).
- **Daemon handover & edge leases**: preserve the replacement daemon socket on handover (#2236) and pass daemon lease capability independently of initial route (#2233).
- **Router refusal classification**: classify frontier safeguard errors as refused in router outcome tracking (#2245).
- **Release & test infrastructure**: publish GitHub Releases on `v*` tag push (#2241) and speed up/stabilize Go test suites (#2234, #2244, #2247).

## v0.6.76 — 2026-12-29

- **Unbiased `search` domain routing**: only enforce the `search` domain family allowlist in `router/policy.go:Authorize` when `domains.search` is non-empty, so omitting `domains` from `router.json` routes `search` tasks by `searchElo` and expected cost instead of rejecting all candidates (#2231).
- **Spill receipt lookup on collision**: locate pre-#633 spill receipts by content when filenames collide (#2228).
- **Test stability**: publish private view records atomically and wait for content in `util` session tests (#2222).

## v0.6.75 — 2026-12-28

- **Generic ACP-to-Messages bridge (`acpbridge/`)**: extract the provider-agnostic stdio ACP JSON-RPC transport, session prefix cache, multimodal prompt builder, XML client-tool streaming parser, unified `turnOutput` SSE/batch pipeline, and HTTP/supersession server out of `agyadapter/` into `acpbridge/`, parameterized by `acpbridge.Backend`; slim `agyadapter/` to ~274 prod LOC (`auth.go` + `agy.go`) (#2221).
- **Tool-footer spill & `count_tokens` calibration**: spill oversized `toolFooter` blocks into `systemPrompt.append` on fresh and history-seeded sessions (and omit redundant reminder footers on large continued-session deltas) instead of returning HTTP 400, and calibrate `/v1/messages/count_tokens` from each cached session's real upstream `usage_update.used` plus a CJK/JSON-weighted delta estimator (#2223).
- **Test stability**: publish the fake bridge argv before probing it in `util` bridge tests (#2218).

## v0.6.74 — 2026-12-28

- **Native Go HTTP probes & fetches**: replace all external `curl` subprocess calls in `util/{reach,fetch,token}.go` with in-process Go `net/http` (`util/nativehttp.go`) backed by `netroute.Resolve` and `netroute.ExtraCAs` (supporting corporate extra CAs for HTTPS proxies), and migrate Go, Python, and Zsh suites to loopback HTTP/TLS stubs (#2206).
- **Single daemon lease client for Remote Control**: extract shared `util/daemonclient.go` from `cli/daemon.go`, cut `rc/` over to single-daemon leases, and remove per-profile RC sidecar lifecycle code (`rc/sidecar*.go`) (#2204).
- **Layered `agyadapter` formalization & review fixes**: split monolithic `acp.go` and `agyadapter.go` into focused files (`auth.go`, `transport.go`, `session.go`, `prompt.go`, `tools.go`, `output.go`, `server.go`, `serve.go`), unify streaming SSE and batch output into one `turnOutput` state machine, formalize `sessionLease` with deferred cleanup, preserve JSON-RPC reply IDs and empty `data:[]` listings, fix cancellation/activity races, and keep `responseParser` UTF-8 and chunk-boundary safe (#2215, #2216).
- **Dead-code & adapter cleanup, daemon staleness & doctor fixes**: drop dead code, legacy migrations, old `~/.mitmproxy` CA import, layout-lock guards, and `CCMORPH_SHIM_HOOKS` subprocess shims (#2197, #2201); recognize interpreter-hosted adapters in `doctor` (#2202); and surface daemon binary staleness in `doctor` and `sessions` (#2209).

## v0.6.73 — 2026-12-28

- **Preserve 1h cache TTL for Claude models on gateways**: skip `portableCacheMarkers` rewriting when the resolved wire model is a Claude model (`claude-*` or bare Anthropic tier alias), restoring explicit `1h` prompt-cache writes on multi-model gateways while keeping portable markers for non-Claude models and Claude→non-Claude `model_map` targets (#2193, #2196).
- **Cleanup & test isolation**: retire legacy usage-receipt and cache migrations (#2189), replace pathlib emulation in `rc` with Go stdlib and `util/paths` (#2188), simplify uninstall discovery and completion hints (#2186, #2187), and keep CLI harness temp dirs, `HOME`, and Go probe telemetry isolated (#2138, #2191).

## v0.6.72 — 2026-12-28

- **Native Go Remote Control cutover**: replace ~4.8K LOC of Python in `addons/remote-control/{ccmorph-rc,ccmorph-rc-hosts}` with thin `exec` wrappers dispatching directly to `ccmorph-core rc` and `ccmorph-core rc-hosts`, preserving live `--switch`/`--rehand`, shared-edge adoption, multi-folder hot-reloading supervision, `.claude/rc-host.json` reattachment, and atomic locking while dropping Python parity-parser emulation and manifest bloat (#2130, #2150, #2158, #2160).
- **Whole-repo simplification & consolidation**: slim `agyadapter/` from first principles around a bounded in-memory ACP prefix cache and single multiplexed client while preserving the official `agy acp --stdio` driver (#2146); unify profile target resolution and route preparation across daemon, agentproxy, and adapter (#2147); consolidate `quota/spend.go` scans and caches (#2155), `settingscompose/` path rules and fold/materialize transactions (#2148), `ctxwindow/` window resolution and discovery (#2151), `cli/ui*.go` picker selection and layout (#2149), and `util/`/`cli/install*` helpers (#2127, #2129, #2141, #2157, #2166, #2173); cut `install.sh` to a thin POSIX bootstrapper delegating to `ccmorph-core install` (#2128).
- **Router, quota, and daemon fixes**: normalize benchmark model suffixes and undated aliases in router matching (#2145), accept readable `--settings` files in `router dispatch` child args (#2167), verify receipt readability via OS permissions in `quota` (#2136), and join the `originWatch` goroutine cleanly in `agentHop.stop` (#2178).

## v0.6.71 — 2026-12-27

- **Close remaining daemon-restart port-mismatch paths**: add a proactive `/lease` EOF watcher in `agentHop` to re-acquire the session lease and atomically refresh `bash-env.sh` immediately while idle; keep daemon-backed gateway sessions behind the lightweight session-local agent proxy even when routing is off and no monthly budget is configured; extend `originRetry` to routed loopback subagent targets (`Pick.RefreshHost`, up to 2 refresh retries) and wrap it independently of Edge fallback and `OriginFunc` presence; persist a `daemon.supervised` marker so `ensureDaemonRunning` waits briefly for supervisor restarts instead of spawning a competing unsupervised daemon, with bounded backoff on transient `/lease` reconnects (#2124).

## v0.6.70 — 2026-12-27

- **Zero-downtime daemon restart recovery**: track `/lease` NDJSON EOF (`daemonLease.Dead`), add `agentproxy.Options.OriginFunc` and a dial-only `originRetry` RoundTripper preserving unread POST bodies, refresh session origin and `bash-env.sh` atomically when `ccmorph serve` moves its loopback gateway port, and prefer Homebrew's stable `opt/ccmorph` core binary path (#2065, #2118).
- **Pre-stream transport retry & cause reporting**: separate `translator.Config.TransportRetry` (default 12, ~43 s bounded 250 ms..5 s backoff) from HTTP `RequestRetry`, evict stale pooled idle sockets (`CloseIdleConnections`) before transport retries while honoring immediate context cancellation (#2116), and log/return redacted upstream host, proxy, and transport cause instead of a generic `"gateway request failed"` 502 (#2109).
- **Internal Go migration progress**: port Remote Control adapter startup and route lifetime management (`RC-09`: #2113), port uninstall discovery/retained-data reporting and native-layer uninstall guards (`SLIM-10`: #2096, `SLIM-11`: #2102), and split `util/store.go` (`SLIM-14`: #2103).

## v0.6.69 — 2026-12-27

- **Session launch latency & lock contention**: skip the 2-second exclusive lock wait when upgrading an already-held shared live lock in `util/paths/livelock.go`, `util/profilejson.go`, and `settingscompose/compose.go` (preserving bounded wait for standalone callers and Linux shared-lock restoration) (#2093), and log millisecond timestamps in `cli/launch.go` for stage profiling (#2097).
- **Resume & transcript memory reduction**: scan transcripts sequentially in 64 KiB overlapping chunks for `"agy-thought"` markers instead of calling `os.ReadFile` on clean transcripts, deduplicate symlinked `projects` directories by realpath in `sessionFile` (#2094), and stream `ResumeModel` / `SessionState` recovery with a 64 KiB buffer (~104 MB → ~72–89 kB/op on multi-MiB transcripts) (#2091).
- **Quota, CLI & SSE streaming speedups**: skip redundant per-file `access(2)` checks for owner-readable regular receipts in `quota/spend.go` (-83% scan latency on 2,000 receipts) (#2089), parallelize profile reads with per-`HOME` `/usr/bin/security login-keychain` caching in `list` and `quota` (#2092), batch `shim` SSE flushes across ready buffered lines (30 → 1 flushes per 10-event chunk) (#2090), and wait for `ReadEntriesContext` workers on cancellation (#2081).

## v0.6.68 — 2026-12-27

- **Shared daemon fault isolation & concurrency**: return typed errors instead of calling `os.Exit(1)` from `adapter/classify.go`, track ambient proxy fingerprint and failed-model cache keying on the shared daemon (#2076), remove global `classifyMu` serialization, propagate context cancellation/deadlines to probes, and reuse `/v1/models` inventory listings in `ensureModel` (#2082).
- **Usage-store streaming & migration efficiency**: stream usage receipts day-by-day without populating `archiveMemos` in `TaskSpendUSD`, `export`, and `report` (#2075), and suppress repeated no-op archive scans in `moveFlatRows` via identity-only metadata stamps (#2072).
- **Hot-path transport, gateway & CLI speedups**: enable bounded upstream HTTP keep-alives on non-guarded `shim` routes with `CloseIdleConnections` cleanup (#2079), switch `/p/<profile>` gateway model rewriting to a top-level JSON span fast path preserving UTF-8 and lone surrogates (#2074, #2078), dispatch `ccmorph quota` in-process when `ccmorph-core` is the same binary (#2073), and align provider `listingAdvice` / `models` help text (#2066).
- **Internal Go migration progress**: continue installer Go porting (`SLIM-06`–`SLIM-09`: #2051, #2061, #2068, #2083) and Go Remote Control porting (`RC-07`, `RC-08`: #2063, #2067).

## v0.6.67 — 2026-12-27

- **Fix daemon usage-archive memory retention**: use `paths.ReadUsageArchiveUncached` for one-shot startup compaction and flat-row migration (`shim/report.go`, `shim/compact.go`), preventing historical day archives from being pinned permanently in `archiveMemos` (~450+ MiB heap reduction in `ccmorph serve`) (#2057).
- **Daemon and context-window simplifications**: unlock `ensureModel` I/O from `Instance.Alive()`, cache gateway conf metadata per stamp, extract lifecycle helpers (#2046), and size models in-process from route metadata (#2053).

## v0.6.66 — 2026-12-27

- **Single in-process daemon**: unify all gateway profile routes into one in-process `ccmorph` daemon per state directory (`run/daemon.sock`), removing per-profile child `adapter`/`translator`/`tether`/`route-hold` processes and `.adapter.*` flock files. `ccmorph serve` acts as the supervised daemon, while `ccmorph run` auto-starts a detached daemon when none is running (#2040).

## v0.6.65 — 2026-12-27

- **Fix Homebrew outdated-session detection**: `ccmorph sessions` now compares live session binaries against the resolved `libexec/ccmorph-core` binary (and treats hardlinked binaries as identical via `paths.SameFile`), preventing current Homebrew sessions from showing as `(outdated)` after codesigning `ccmorph-core`.

## v0.6.64 — 2026-12-27

### Added

- `cli`: add atomic `ccmorph sessions [--json]` query and `ccmorph reload <id> [--if-idle] [--json]` single-session reload with in-place `syscall.Exec` relay upgrade onto the installed binary (#2027).
- `rc`, `agentproxy`: establish Go Remote Control component scaffolding, argument/profile parsing, atomic state primitives, and exported edge rules (#1992, #1993, #1994, #2013, #2014).

### Fixed

- `util`: validate complete process argv/table reads (#1995), resolve bracketed `ps` placeholders from kernel argv (#2020), and retry interrupted `flock` calls on `EINTR` (#2017).
- `tests`, `router`, `cli`: guard narrow router exported surface (#2008), synchronize `prepare` timeout test startup (#1999), and drop `ast.unparse` for Python 3.8 compatibility (#2006).

## v0.6.63 — 2026-12-27

### Fixed

- `shim`: forward Anthropic-only `cache_control` marker fields (`ttl`, `scope`) only to first-party targets so post-Stop 5m forks do not evict 1h gateway message caches (#1961).
- `shim`: detect an upgraded `ccmorph-core` binary underneath a long-lived adapter session and surface `--ensure-config` stderr on mid-session `/model` switches (#1982).
- `router`: validate worker args, cwd, and budget on `dispatch --dry-run` (#1952), allow `--append-system-prompt-file` and `--agents` in dispatch child args (#1958), apply dispatch deadline to route resolution (#1968), and settle pending dispatches on `StopFailure` hooks (#1975).
- `cli`: bound `prepare_cmd` execution and kill its process group (#1967), detect Darwin PTY hangups with `poll` (#1987), and guard `Atoi` pids in `cli/launch_test.go` (#1955).

### Changed

- `rc`: simplify remote-control host management by removing embedded `--check-bypass`/`--check-login` witness modes, legacy pinned-session self-editing retirement, and dead test helpers, unifying recovery in `recover_processless` (#1962, #1963, #1964, #1966).
- `core`, `cli`: prune orphaned exports after router rewrite and `ParseDiscovered` (#1951), and consolidate idle-hold lifecycle handling in `agentHop` (#1627).

## v0.6.62 — 2026-12-26

### Fixed

- `router`, `quota`: skip redundant local usage-store scans when `quota.json` already provides `Spend` or `Error`, and batch fallback reads into a single `quota.MonthSpends()` pass while keeping `quota.MonthSpendUSD()` zero-copy on `agentproxy`'s per-request `BudgetGate` path (#1947).
- `agentproxy`, `cli`: release idle subagent `SharedAdapter` holds after 10 minutes of inactivity while keeping in-flight targets alive (#1939).

## v0.6.61 — 2026-12-26

### Changed

- `router`: first-principles rewrite (`9,053 -> ~1,850` LOC) with a single `Authorize()` spend-policy chokepoint, atomic `state.json` + append-only `outcomes.jsonl` persistence, and `task`/`dispatch`/`hook` CLI surface (#1941).
- `adapter`, `cli`: share one gateway adapter per `(profile, conf, core)` across all models and sessions while keeping per-pick strict model validation outside the cache (#1942).

### Fixed

- `router`: return `ExitBudgetExceeded` (20) without poisoning healthy models on mid-run local budget refusals, reset model and provider failure streaks on recovery, fail over on prelaunch empty-stdout gateway/adapter outages, classify only eligible above-floor routes in `Resolve` with batched state writes, and match `advisor_only` fragments strictly by model name rather than tier alias (#1940, #1943, #1944).

## v0.6.60 — 2026-12-26

### Added

- `profile`, `cli`: add generic `prepare_cmd` hook for profile activation and launch (#1936).

### Fixed

- `router`: do not self-retry pinned `(profile, model)` pairs on auth/quota refusals, fail over and back off the provider on prelaunch gateway/adapter timeouts (`exit 75` / `util.RCGatewayDown`), allow `router.json` label overrides to clear false `image_gen` flags, report ledger append/rewrite persistence errors to stderr, and add CLI SLO regression coverage for `router report` (#1910, #1913, #1915, #1916, #1928).
- `translator`: buffer multi-line SSE `data:` events in `scanSSE`, fail incomplete chat/Gemini streams ending with `[DONE]`, and translate Chat Completions and Responses API refusals as text (#1922, #1925, #1927, #1931, #1933).

## v0.6.59 — 2026-12-26

### Added

- `cli`, `docs`: add `docs/NATIVE_PARITY.md` parity matrix and native Claude Code `2.1.349` passthrough guards for `--restricted`, `--bare`/`--safe-mode`, `--autocompact`, `--bg`/`--background` lifecycle checks, `--fallback-model` served validation, Advisor opt-in (`CCMORPH_KEEP_ADVISOR`), `~/.claude/rules/` inheritance, and `POST /v1/messages/count_tokens` passthrough on Anthropic-dialect translator routes (#1799, #1803–#1806, #1828, #1898).
- `plugin`: register `PostToolUseFailure` settlement hook and invoke the sibling `libexec/ccmorph-core` binary across all router plugin hooks (#1835, #1900).

### Changed

- `arch`, `core`: enforce strict unidirectional component isolation (`shim` -> `quota` -> `agentproxy` -> `router`; `quirks` -> `shim`; `translator` -> `leaf`/`domain`/`shim`) in `.go-arch-lint.yml`, move `ctxwindow` and profile-lock queries in-process, and remove dead wrappers and duplicated helpers across `cli`, `ctxwindow`, `settingscompose`, `agentproxy`, `agyadapter`, and `router` (#1800, #1808, #1816, #1820–#1823, #1834, #1836–#1837, #1843–#1853, #1856, #1867, #1875–#1890, #1892–#1893, #1904).

### Fixed

- `router`, `agentproxy`, `quota`: harden failover and cooldown reliability across pre-launch errors, upstream 5xx/overload/402/429 balance exhaustion (`X-Should-Retry: false`), split-pool parent backoff and atomic half-open probe leases, fresh quota error filtering, `ErrUsageStoreBusy` retry on budgeted dispatch, `PreToolUse` classification reuse and hook-latency memos, and stale pick temp-file sweeping (#1802, #1807, #1809–#1815, #1819, #1822, #1825, #1829, #1831–#1832, #1838–#1842, #1850, #1864–#1868, #1877, #1894–#1895, #1901).
- `shim`, `translator`, `adapter`, `agyadapter`, `cli`, `rc`: fix cached prompt-token budget accounting, forward `CCMORPH_AFFINITY_HEADER` through the built-in translator, add bounded `Retry-After` backoff and non-blocking `Catalogue` `/v1/models` refresh, deduplicate repeated listing IDs in `classifyLocked`, escalate `prelaunch` hook timeouts past ignored `SIGALRM`, replace O(N^2) tool-tag scanning with an incremental scanner in `agyadapter`, and unify unique atomic temp writes and non-dict `keep_host` handling in `ccmorph-rc` (#1857–#1863, #1870–#1874, #1882, #1884–#1885, #1887, #1889, #1896–#1897, #1902–#1903, #1906).

## v0.6.58 — 2026-12-25

### Changed

- `router`, `quota`: separate permanent capability mismatches (`(profile, model)` and `(profile, model, effort)`, invalidated on `.conf` mtime change or after 7 days) from transient availability (`unavailable/` with timestamp-guarded clearing, single-probe cooldown leases, per-cause streaks, and locked maintenance), unify profile/route/pin eligibility with fresh `401`/"not signed in" auth gating and stale-cache pin safety, classify failures by typed cause/scope/execution phase (never failing over or poisoning models on caller/request `400` errors), support dynamic quota window durations (`duration_seconds` and `<N>(m|h|d|w)`), and group `ccmorph router report` by `dispatch_id` with `preflight_rejected` telemetry (#1792).

### Fixed

- `router`: bound non-spent subscription `429` lockouts to escalating backoff instead of locking until a multi-day weekly reset, and clear stale subscription quota lockouts via revision-checked compare-and-delete when a fresh live sweep proves every covering window is below 100% (#1786).

## v0.6.57 — 2026-12-25

### Fixed

- `router`: escalate consecutive backoff durations (`15m -> 1h -> 4h -> 24h`, cleared on completion and retained across maintenance for 24h), back off the whole provider on `429 insufficient balance` or a second sibling model hitting `429`, fail over before tool use on zero-token pre-inference HTTP `400`/`404`/`422` rejections (including cross-tier failover), and reject unserved explicit `--profile`/`--model` pins before ledgering or launching (#1748, #1783).
- `translator`: preserve images in tool results (#1667).

## v0.6.56 — 2026-12-23

### Added

- `cli`, `util`: automatically inherit a session's last recorded `permissionMode` from its transcript on `ccmorph run <profile> --resume <id>` (restoring `--dangerously-skip-permissions` for `bypassPermissions` or `--permission-mode <mode>` for other modes whenever the caller does not pass an explicit permission flag) and carry `--permission-mode` / `--allow-dangerously-skip-permissions` and live transcript mode switches across hops (#1681).

## v0.6.55 — 2026-12-23

### Changed

- `cli`, `settingscompose`, `util`: silence routine startup and `SessionStart` noise on healthy launches (drop default lower-limit `SessionStart` banner, drop `ccmorph profile: <name>` banner for custom `statusLine` setups, silence healthy `masking on` stderr line, and render gateway wait/retry lines transiently on TTYs); tighten remaining warnings and notices into concise, consistent CLI wording (#1676).

## v0.6.54 — 2026-12-23

### Changed

- `cli`, `settingscompose`, `util`: project per-model `modelSettings.<model>.autoCompactWindow` (>= 100,000 tokens, including >1M windows) for offered non-Claude models and keep `CLAUDE_CODE_MAX_CONTEXT_TOKENS` at the route's largest non-Claude window so mid-session `/model` switches unlock larger models and tighten smaller ones dynamically without overwriting user `/autocompact` or top-level `autoCompactWindow` caps (#1668).

## v0.6.53 — 2026-12-22

### Added

- `translator`, `adapter`: ship a built-in HTTP dialect translator inside `ccmorph-core` with zero external dependencies, removing the `cliproxyapi` requirement for API-key gateways and keeping provider replay metadata (`thought_signature`, `reasoning_details`, encrypted reasoning) in an in-process sidecar rather than synthetic `thinking` blocks (#1662).
- `translator`, `util`: add a native Google Gemini `GenerateContent` / `streamGenerateContent` codec and route built-in OAuth provider bridges single-hop through `ccmorph-core translator -bridge` to each provider's native endpoint (`/v1/responses`, `/v1beta/models/...`, `/v1/messages`, `/v1/chat/completions`) supervised by the parent-death tether (#1664).

### Changed

- `translator`: split wire codecs into per-format modules (`server.go`, `sidecar.go`, `codec.go`, `chat.go`, `responses.go`, `gemini.go`, `bridge.go`) behind a 4-method `codec` interface with opaque sidecar state (#1663, #1664).

## v0.6.52 — 2026-12-22

### Fixed

- `router`: preserve the caller's original brief across pre-tool transient retries (#1656).

### Changed

- `util`, `shim`, `agentproxy`, `adapter`: consolidate shared bridge/adapter daemon lifecycle into `util/shareddaemon.go`, unify shared redirect/transport/body-rewrite/budget-tap/listing-fetch helpers, retire legacy v0.4.6 shell dispatch shims, and simplify completion scanning (#1649, #1652).
- `tests`: consolidate redundant Zsh and Python test boilerplate and parametrize repeated cases without dropping coverage (#1651).

## v0.6.51 — 2026-12-21

### Added

- `router`: support `--output-format json` (with optional `--json-schema`) and a single caller-supplied `--session-id`, `--resume`, or `-r` alongside `--resume-on-transient` on `ccmorph router dispatch` (#1646).

## v0.6.50 — 2026-12-21

### Added

- `router`, `quota`: add `ccmorph quota spend --task ID [--json]`, `--budget USD` / `CCMORPH_BUDGET_USD` admission control on `ccmorph router dispatch` (exit 20 on cap), and opt-in `--resume-on-transient` / `--max-retries` turn-level retry with typed exit codes (#1643).

### Changed

- `bridge`, `cmd`: extract `agyadapter` out of `ccmorph-core` into a standalone bundled driver binary (`cmd/ccmorph-driver-agy`) configured via `share/drivers/agy.json` under the External Bridge Driver Contract (`requires_binary`, `quota_command`, `version_stamped`), enforce the core/driver import boundary in `.go-arch-lint.yml`, and remove hardcoded `agy` bridge driver plumbing from `ccmorph-core`, `util`, and `cli` (#1644).

## v0.6.49 — 2026-12-21

### Added

- `util`, `cli`: introduce the declarative External Bridge Driver Contract (`docs/BRIDGE_CONTRACT.md`) — load validated JSON manifests from `<state-dir>/drivers/<provider>.json`, promote child environment allowlisting to `util.ChildEnv`, and resolve external runtime drivers across `add`, `login`, `doctor`, `inspect`, `config`, `check`, `quota`, `run`, `serve`, and GC without modifying `ccmorph-core` (#1641).

## v0.6.48 — 2026-12-21

### Security

- `agyadapter`, `util`: isolate third-party `agy` and `agy-serve` child subprocess environments via explicit allowlists (`AgyChildEnv`, `AgyServeEnv`), dropping backend credentials, nested Claude Code markers, and unrelated caller environment variables (#1637).
- `agentproxy`: restrict `/p/<profile>/...` gateway routes to Anthropic `/v1/messages*` and `GET`/`HEAD` `/v1/models*` before profile resolution, reject percent-encoded path separators outside `/v1/models/<id>`, and preserve `RawPath` escaping on model lookups (#1637).
- `adapter`: bound probe and catalogue response reads (`1 MiB` / `16 MiB` caps) and redact `base_url` userinfo in probe errors, classification logs, and abort messages (#1637).

### Fixed

- `cli`, `agentproxy`: defer releasing evicted cached profile targets (`SharedAdapter` / `SharedBridge` holds) until in-flight HTTP/SSE streams finish via per-request `Target.Release` refcounting (#1637).

## v0.6.47 — 2026-12-21

### Changed

- `router`: restrict `DomainSpecs` to the 6 benchmark-backed domains (`code`, `mechanical`, `writing`, `vision`, `design`, `search`), dropping non-benchmark domains `x` and `image_gen` while preserving `Label.ImageGen` filtering to exclude image-generation-only models (#1635).

### Fixed

- `agentproxy`: canonicalize gateway paths before profile, budget, and upstream checks (#1625).

## v0.6.46 — 2026-12-21

### Added

- `router`: support `@ccmorph <domain>[/<tier>] [effort=<level>]` and `@ccmorph domain=... [tier=...] [effort=...]` auto-router hints on the first line of `Agent`/`Task` prompts — skipping the task classifier when domain and tier are known, rejecting tiers on flat domains, denying ambiguous bare positional tokens that collide with a configured profile name, and stripping the directive line on every exit so it never leaks into the subagent prompt (#1628).

## v0.6.45 — 2026-12-21

### Added

- `router`: bundle zero-key daily benchmark snapshots fetched automatically from the `benchmarks` branch (`DefaultBenchmarksURL`, 12h TTL cache + background refresh, offline fallback `share/benchmarks.json`, override or disable via `--benchmarks-url`) with daily GitHub Actions refresh workflow (`scripts/fetch-benchmarks.py`) (#1622).
- `router`: introduce `DomainSpec` separating tiered domains (`code`, `mechanical` → `small`/`mid`/`top`) from flat domains (`writing`, `vision`, `design`, `search`, `x`, `image_gen` → single floor, no tier); refuse explicit `--tier` or `domain:tier` rulers on flat domains, skip classification when a flat domain is explicitly given, and escalate flat rulers from newest `sonnet` to newest `opus` when a metric lacks a `sonnet` score (#1622).

### Changed

- `router`: rename `kind`/`kinds` to `domain`/`domains` across CLI (`--domain`), `router.json` (`domains`), ledger rows (`domain`), classifier prompts, plugin skill, zsh completions, and docs (#1622).

## v0.6.44 — 2026-12-20

### Added

- `router`: add deterministic benchmark-floor routing via optional `benchmarks_file` and `rulers` configuration (`ccmorph router set --benchmarks-file`, `--ruler`, and `dispatch --lang`), mapping each task domain to one authoritative benchmark metric with per-effort variant lookup, automatic Chinese writing detection, economic profile priority, and unified estimated/measured `$/request` ordering (#1620).

### Changed

- `router`: remove decider-driven quality scoring and 7-day decaying reliability penalties; scope hard model failures (`error`, `empty`, `timeout`) to temporary `(profile, model)` cooldown masks (#1620).

## v0.6.43 — 2026-12-20

### Added

- `cli`, `agentproxy`: add `ccmorph serve` multi-profile Anthropic Messages HTTP gateway (`/p/<profile>/...`) serving all locally configured profile types (`apikey`, `provider`, `proxy`, `sub`, `token`) behind a single bearer/`X-Api-Key` token with live `.conf` reload, SSE pass-through, and monthly budget enforcement (#1618).

### Fixed

- `add`: report ended input cleanly on piped or terminal EOF without saving partial profiles (#1069, #1612).
- `adapter`, `util`: move `cliproxyapi` banner and install guidance into `adapter` (#1108).

## v0.6.42 — 2026-12-20

### Added

- `Makefile`: add `make check` alias for `gate` (#1601).

### Fixed

- `agyadapter`: recover complete `<ccmorph_tool_call_...>` payloads with missing, stale, or mismatched closing tags (including multiple unclosed calls and trailing prose) at chunk boundaries and EOF while keeping quoted tag text inside JSON strings out of scanner fallback (#1596).

## v0.6.41 — 2026-12-18

### Fixed

- `quirks`: validate base64 `image` blocks in both `messages[*].content[*]` and `tool_result.content[*]` inside `repairRequest`, replacing truncated or undecodable PNG/JPEG/GIF/WebP payloads (such as an image read mid-write) with a concise text placeholder and repairing mismatched `source.media_type` values in place while caching verdicts by SHA-256 and leaving valid matching images untouched (#1585).

## v0.6.40 — 2026-12-18

### Fixed

- `budget`, `agentproxy`, `cli`: allow metered ticket launches (`CCMORPH_METERED_BUDGET_MICRO_USD`) when the global agent router is enabled (suppressing cross-profile router hops via `agentproxy.Options.DisableRouting`), validate `--settings` JSON fail-closed instead of rejecting all `--settings` arguments, and guard shared provider bridge launches (`agy`, `codex`) through a per-launch metered `agentproxy` (#1583).

## v0.6.39 — 2026-12-18

### Added

- `budget`, `shim`, `adapter`, `agentproxy`, `cli`: add metered per-launch ticket budget enforcement (`CCMORPH_METERED_BUDGET_MICRO_USD` / `CCMORPH_METERED_RESERVE_MICRO_USD`) with pre-request atomic reservation, local HTTP 402 denial when exhausted, and one-shot mid-turn SSE/JSON usage settlement across shim, translated adapter, and `agentproxy` routes (#1576).
- `cli`: display the active managed provider bridge (`via <driver.Binary>`) generically across `list`, interactive profile pickers, `inspect`, `add`, and `get --json` via `util.BridgeDriverFor`, showing `CLI login` when `!driver.UsesAuthDir` (#1575).

### Fixed

- `adapter`: expire legacy `chat` / `chat-noreason` fallback cache rows without `probed_at` (`ProbedAt <= 0`) so previously cached fallback models re-probe and upgrade back to native Anthropic `/v1/messages` (#1579, #1581).
- `shim`: unwrap gateway `detailMsg` envelopes and raw Vertex JSON error arrays (`[{"error":{"message":...}}]`) in `upstreamMessage` so missing `thought_signature` 400s emit the concise diagnostic (#1578).

## v0.6.38 — 2026-12-18

### Fixed

- `agentproxy`, `shim`: keep `model_map` single-hop across Remote Control `edge-proxy` and loopback sidecar `shim` via validated `X-CCMorph-Mapped-From` (preserved across mid-loop tool turns, never emitted to external gateways, and stripped before upstream forwarding) (#1573).
- `util`, `cli`: guard vanished-scratch `agy-serve` bridge replacement on `!held` so active sessions are never superseded under foot, handle `provider=` bridge driver switches in `AcquireBridge`, treat non-exit `ps` scan errors as unknown in `GCStale`, and clarify the explicit `--model` window notice (#1572).

### Changed

- `util`, `cli`, `rc`: converge managed provider bridges (`cliproxyapi` and `agy-serve`) onto the `util.BridgeDriver` registry with explicit `UsesAuthDir` and `BridgeScratchPrefix`, and document the client-surface / pure-core / backend-driver boundary in `docs/ARCHITECTURE.md` (#1569, #1572).

## v0.6.37 — 2026-12-18

### Fixed

- `cli`, `shim`: carry validated `CCMORPH_TASK` and `CCMORPH_ATTEMPT` usage attribution tags across `claude-session` and onto transcript usage rows (#1565, #1566).
- `hop`, `rc-hosts`: refuse `ccmorph hop` to a signed-out Claude account target and hold/refuse Remote Control host starts and restarts while the stored account login is signed out or expired (#1543, #1554).
- `agyadapter`, `util`: recover a complete tool call whose closing tag is missing, keep live agy bridge scratch directories, and recreate vanished `workDir` (#1550, #1552).
- `netroute`, `util`, `adapter`, `shim`, `agentproxy`: let an explicit profile bridge win over inherited `NO_PROXY` (#1545).
- `agentproxy`, `router`: normalize tier pins via `modelid.TierWord` in `TargetSpec` and the pin hook (#1540).

### Changed

- `agentproxy`, `router`, `cli`, `adapter`: generalize `TargetSpec`, shared proxy/edge stages, and adapter row provenance; inject Edge clock in fallback tests, guard macOS CI jobs, and keep stale-price test teardown out of cache writes (#1538, #1539, #1561).
- `router`: document `@ccmorph <profile>[/<model>] [effort=<level>]` native `Agent` pinning in the router plugin `SKILL.md` and scope `ccmorph router dispatch` to standalone headless callers (#1567).

## v0.6.36 — 2026-12-16

### Fixed

- `shim`, `adapter`, `agentproxy`: drop Anthropic server tools for non-first-party routes (#1534).

### Changed

- `agyadapter`, `shim`: generalize server-tool detection (fail-safe structural check with `clientTypedToolPrefixes`), unify `preferredToolTag`/`claim`/`claimForkLocked` on a single `bestMatchLocked` + `sessionCandidate.lease` selector with lazy `isLoaded`, pin per-model ACP usage conventions on `acpClient` from the first unambiguous turn, and merge SSE `heldStart` and `heldTrailing` into a single `heldThinking` queue (#1536).

## v0.6.35 — 2026-12-16

### Fixed

- `agyadapter`, `shim`, `agentproxy`, `cli`, `quota`, `util`: drop trailing empty `thinking` blocks after `text` when no `tool_use` follows (fixing empty `-p` stdout while preserving signed thinking before `tool_use`); preserve `cliproxy-reasoning-details:` carrier signatures on non-first-party gateway targets while stripping `agy-thought` everywhere and both on first-party targets; rewrite `thinking.display: "updates"` to `"summarized"` on non-first-party routes; tighten `isClaudeCodeHarnessBlock` to multi-signal matching and sanitize `AppendClientSystem=true` harness text; give `thinking.type == "disabled"` precedence over `output_config.effort` and step down unsupported `"none"` on continued sessions; disambiguate input-only `usage_update.used`; mark `max_tokens` unclosed-tag truncation unrecordable; skip `inUse` in `preferredToolTag` and `claimForkLocked`; reload external `.agy-acp-sessions.json` updates and prune aged tombstones; persist observed model context windows to `.agy-model-windows.json`; buffer multi-line leading `⚠` warning banners; sync strict OAuth symlinks before `loadModels`; harden `classifyAgyError`; sanitize `agy-thought` on resume onto any non-`agy` profile; avoid false bare-ID synthesis on standalone `-max` models; downgrade server-tool-only `tool_choice`, gate `afterTool` on actual stripped fences, and render URL media and empty text documents cleanly (#1531).

### Changed

- `agentproxy`, `router`, `cli`, `adapter`: consolidate pin routing, fork settlement, and fallback probe helpers (#1530).

## v0.6.34 — 2026-12-16

### Fixed

- `router`, `agentproxy`, `adapter`: validate Edge bare-tier pins against each target's real tier source (`account-tiers.json` for `account`, `edges/<route>.json` via `agentproxy.EdgeRouteTiers` for `route`, and profile conf for held profiles) and restrict `model_map` tier-key checks to the Edge path only; permanently zero `ForkPrefix` on disk once compacted non-empty history shrinks below it so regrown forks keep their own thinking signatures; gate stale `Cap` carry-over on `auto` in `classifyLocked` and clear stale `Cap` when `TranslatorVerdict` upgrades a `staleFallback` row via declared endpoints (#1527).

## v0.6.33 — 2026-12-16

### Fixed

- `bridge`, `quota`, `cli`: propagate global (`HTTPS_PROXY` / `https_proxy`, respecting `NO_PROXY='*'`) and per-profile (`env.CCMORPH_UPSTREAM_PROXY`, with `direct`/`none` opt-out) proxy settings into `cliproxyapi` `config.yaml` (`proxy-url:`) for provider bridges, OAuth logins, and quota refreshes, and replace an idle shared bridge when its rendered proxy changes (#1524).

## v0.6.32 — 2026-12-16

### Fixed

- `router`, `agentproxy`, `adapter`, `cli`, `plugin`: move the `PreToolUse` (`Agent|Task`) hook into the always-loaded base plugin so `@ccmorph` pins work even with auto-router disabled (short-circuiting non-pin calls before ledger I/O); gate bare-tier passthrough and family matching on first-party or configured tiers and deny unresolvable fork/remapped bare tiers or `@ccmorph` on resumed agents; protect `staleFallback` rows from metadata-only `/v1/chat/completions` downgrades, preserve `chat-noreason` and output `Cap`, upgrade via declared dialects in `TranslatorVerdict`, and skip `staleFallback` in `CachedRoute`; prevent `/v1/messages` `401`/`403` from masking Bearer transport failure `0` on OpenAI-only gateways; serialize per-agent `Bound -> Claim` with a ref-counted mutex; preserve fork thinking signatures across `pinTTL` expiry via `mixedHistory` on edge loop pins; hoist `es.agent` and marker scanning regardless of session header or prior target, fail closed with 502 on undecodable bound `/v1/messages`, check `Messages[0]` for resumed markers, resolve cold gateway profile-only defaults, trim `[1m]` in `aliasFor`, and skip whitespace-only leading lines in `parseAgentPin` (#1521).

## v0.6.31 — 2026-12-16

### Fixed

- `agyadapter`: respect `agy`'s native system prompt by omitting Claude Code's built-in identity and harness system prompt blocks when forwarding to `agy acp` (keeping tool definitions, user/project context in `messages`, custom `--system-prompt` / compaction prompts, and non-Claude-Code callers intact, with `CCMORPH_AGY_SYSTEM_PROMPT=append` opt-out) (#1519).
- `agyadapter`, `cli`, `agentproxy`, `util`, `quota`, `remote-control`: normalize ACP usage to Anthropic semantics (non-cached `input_tokens` and thinking included in `output_tokens`); protect shared multiplexed ACP workers from single-turn cancel/write failures and bound cold boot with `acpBootTimeout`; isolate per-turn `tool_choice` rules from static seeded `toolFooter`; harden tool-tag parsing (per-session 64-bit tags, markdown code-fence parity, JSON-string-aware tag scanning, `disable_parallel_tool_use`); add `flock` + merge-on-write and `forkOnly` retention on `.agy-acp-sessions.json`; gate thinking blocks on `req.Thinking` and strip foreign `agy-thought` signatures on local subagents and cross-profile session handoff; apply `routeDefaults` and `CLAUDE_CODE_ALWAYS_ENABLE_EFFORT` to `provider=agy` and Remote Control; include bare AGY model IDs in quota pools; probe `agy-serve` via `/health` and evict dead bridges; reap `agy` subcommands by process group (`Setpgid`); render `compaction` and typed tool history blocks, clamp effort against advertised `configOptions`, preserve `max_tokens` stop reasons, strip outer `json_schema` fences, emit `request-id`/`Retry-After`/JSON-404 headers, surface `usage_update.size` as `context_window`, and guard against missing ACP capabilities or silent upstream truncation (#1518).

## v0.6.30 — 2026-12-16

### Fixed

- `adapter`, `agentproxy`, `router`, `cli`: treat expired `staleFallback` re-probes as upgrade-only (keeping the working cached row on transient failures, provisional results, guarded launches, lock-wait timeouts, and no-model auto sweeps without declared endpoints); preserve live active rows in `mergeActiveRows` for every model except `required`; key every proxied strict `@ccmorph` pin under a disjoint `pin-<16-hex>.json` marker (24h TTL) and fail closed with 502 on missing/expired markers across both `Proxy` and `Edge`; atomically publish `ForkPrefix`, persist `forkCross` on `Edge`'s `loopPin`, and guard prefix stripping against post-compaction history shrinkage; keep explicit full model IDs verbatim on strict `Edge` picks, allow same-profile profile-only `fork` pins natively, deny unconfigured gateway tier aliases early, and trim leading blank lines before `@ccmorph` directives (#1516).

## v0.6.29 — 2026-12-16

### Fixed

- `adapter`, `agentproxy`, `router`, `cli`: keep TTL-expired `chat`/`chat-noreason` rows loaded (re-probing only on direct selection or live full sweep) and persist active `.rows` beside translator config so `ensureConfig` never evicts provisional or expired models; strip inherited parent reasoning blocks across turns on cross-producer `fork` subagents while keeping the fork's own signatures; always stage strict `@ccmorph` picks through RC `Edge`; disambiguate colliding parallel identical-prompt pins via `paths.AtomicWrite` (`Exclusive: true`); resolve tier aliases and profile defaults before acquiring subagent adapters and fail closed on unresolved bare tier words; fix indented `fork` boundary matching, `Messages[0]` cross-agent theft, and strict proxy error wording (#1512).
- `shim`: load disk price cache synchronously and strip reasoning effort suffix (#1511).

## v0.6.28 — 2026-12-15

### Fixed

- `cli`, `install`, `util`: keep `ccmorph` as the running process name in `tmux` (staying in-process in `runVerb` when `os.Executable()` matches `libexec/ccmorph-core`, and hard-linking `bin/ccmorph` to `libexec/ccmorph-core` in `install.sh`) while preserving `libexec/ccmorph-core` for existing services, hooks, and scripts (#1509).

## v0.6.27 — 2026-12-15

### Fixed

- `adapter`: treat lower-priority dialect fallbacks reached after a transport failure (`status == 0`) on a higher-priority probe (`/v1/messages`, `/v1/responses`, or chat-with-reasoning) as provisional (served for the current launch, not written to `.adapter-cache`), and stamp `probed_at` so degraded `chat` / `chat-noreason` cache entries expire after 7 days and auto-upgrade when gateways enable `/v1/messages` (#1507).
- `agentproxy`, `shim`, `quirks`, `agyadapter`: harden cross-model switching, loop pinning, and session handoff (#1505), and pin requested-vs-served context and token counts for oversized AGY turns (#1496).

## v0.6.26 — 2026-12-15

### Added

- `router`, `agentproxy`: support explicit `(profile, model, effort)` pinning on native Claude Code `Agent` calls — including non-alias gateway models and `subagent_type: "fork"` — via a leading `@ccmorph <profile>[/<model>] [effort=<level>]` (or `profile=/model=/effort=`) directive line in `prompt`. `PreToolUse` strips the directive line, bypasses auto-router restrictions, stages a `Strict: true` pick when routed through RC edge or launcher `agentproxy`, and fails closed (`deny` / 502 / direct 429) without silent fallback; `agentproxy.Claim` now matches forked subagents on `messages[len-1]` (both exact text blocks and boilerplate-wrapped directives) (#1503).

## v0.6.25 — 2026-12-15

### Changed

- `shim`, `adapter`: remove the default upstream read/stall timeout (`CCMORPH_STALL_TIMEOUT` defaults to `0`, unbounded, and stays available as an explicit opt-in). Upstream requests now bind directly to the client request's context so Claude Code's native SDK owns HTTP request deadlines and retries, client cancellations abort upstream immediately without tripping the provider breaker, and TCP dial, TLS handshake, and loopback request-header reads stay capped at `30 s` via `shim.ConnectTimeout` (#1501).

## v0.6.24 — 2026-12-15

### Fixed

- `shim`, `adapter`: raise default `CCMORPH_STALL_TIMEOUT` from `300` s to `1800` s via shared `shim.DefaultStallSeconds` so high-effort reasoning models thinking silently before streaming are not cut off mid-turn, while capping TCP dial and TLS handshake timeouts at `min(stall, 30 s)` so unreachable hosts still fail fast (#1499).

### Changed

- `router`: remove the `--timeout` CLI flag from `ccmorph router dispatch` (exits 2 as an unknown option) so agents cannot pass arbitrary wall-clock cutoffs on dispatches; dispatches stay unbounded by default and outer schedulers may supply `CCMORPH_DEADLINE` (unix epoch seconds) or `router.json`'s `timeout` (#1499).

## v0.6.23 — 2026-12-15

### Fixed

- `util`, `cli`, `agyadapter`: add per-bridge `<TmpDir>/.holders` locks (and `CCMORPH_BRIDGE_HOLDERS` in `route-hold`) so superseded `agy-serve` instances keep serving held-but-idle sessions and self-retire cleanly via `http.Server.Shutdown` only after observing their own record and seeing zero holders; reap lingering replacement bridges on last profile release, mark live bridges whose `argv[0]` path was deleted from disk stale, seed oversized MCP tool footers into `systemPrompt.append`, verify `sha256` `seed_digest` on `resume`/`fork`, and emit Anthropic-shaped compaction 400s vs distinct non-compaction 400s (#1494).
- `rc`: stop folder hosts before shared edges in `stop_hosts` with per-host error isolation and bounded post-`SIGKILL` waits, stagger edge launches across routes while launching folder hosts behind ready edges in parallel, bound fast edge-readiness polling to a 15 s boot window, and gate `core_stamp()` in `ccmorph-rc` to `agy` provider profiles (#1494).

## v0.6.22 — 2026-12-15

### Fixed

- `util`, `agyadapter`: harden `agy-serve` upgrade and seeding lifecycle — order `X-Ccmorph-Core` as `<semver>|<mtime_ns>|<sha256_16>` captured once at startup (preventing mixed-version ping-pong and same-mtime collisions), disable keep-alives/redirects in `/health` probes, treat transient `/health` errors as non-stale, start replacements before stopping unheld old bridges, self-retire superseded idle `agy-serve` processes via `--bridge-state`, guard seeded `resume`/`fork` on `systemPrompt.append` and rewind bounds, check substantive delta before appending `jsonSchema`, version the seed wrapper, and frame oversized active turns in `<latest_user_turn>` with tool attribution (#1489).
- `rc`: parallelize `ccmorph-rc-hosts` host shutdown (`_stop_live` / `stop_hosts` sharing one grace window) and folder host launches behind a ready shared edge (removing the 1-per-second stagger) to minimize Remote Control restart downtime (#1489).

## v0.6.21 — 2026-12-14

### Fixed

- `agyadapter`: automatically seed long conversation history (and oversized single-turn deltas above 160 KB) into ACP `systemPrompt.append` — recording only `seed_prefix_len` on disk for deterministic `session/resume` and `session/fork` — and return HTTP `400 invalid_request_error` (`"prompt is too long"`) when `systemPrompt.append` is unavailable, preventing `agy`'s silent ~191.5 KB single-prompt truncation and token under-reporting from disabling Claude Code auto-compact (#1487).
- `util`, `agyadapter`, `rc`: expose `X-Ccmorph-Core` binary identity on `agy-serve` and track `core_stamp()` in `ccmorph-rc` so upgraded launches and `--switch` automatically replace stale `agy-serve` processes across Homebrew upgrades without dropping in-flight held sessions (#1487).

## v0.6.20 — 2026-12-14

### Fixed

- `agentproxy`: scope 429 quota cooldowns per `(profile, resolved upstream model)` so a multi-pool provider profile (such as `agy` mixing Gemini and Claude tiers) only cools down and falls back the model that returned HTTP 429, keeping other models on the same profile serving uninterrupted (#1484).

## v0.6.19 — 2026-12-14

### Fixed

- `agyadapter`: isolate `agy acp` under `--gemini-dir ~/.gemini/ccmorph-acp` with symlinks to OAuth/account files only (including atomic-rename refresh write-back and logout cleanup), stopping `agy` from double-loading the user's personal MCP servers, hooks, and conversation DB on every adapter session (#1481).

## v0.6.18 — 2026-12-14

### Added

- `rc`: support multi-level 429 fallback chains in `inference=` (#1476).

### Fixed

- `agyadapter`: harden Remote Control and high-parallelism operation — decompress `Content-Encoding: gzip`/`x-gzip`/`deflate` request bodies on `/v1/messages` and `/v1/messages/count_tokens`, synchronize `context.AfterFunc` write-deadline reset and separate pre-write cancellation from `stdin.Write` errors so one disconnecting session never kills the shared `agy` process, mark `errACPCancelHung` dead immediately, raise stored session cap from 64 to 512 with off-lock snapshot encoding, dynamically clamp unsupported `thought_level` values along `profile.Efforts` with per-client caching, emit periodic SSE `ping` keepalives on open streams, validate fork tool compatibility against the fork turn's active tool set (`turnToolNames`), align post-tool closing-fence/stop-sequence parity between streaming and batch, and skip per-turn `session/close` RPCs once `SIGTERM` shutdown begins (#1479).

## v0.6.17 — 2026-12-14

### Fixed

- `agyadapter`: harden multiplexed ACP client lifecycle, session isolation, and streaming parser — strict `sessionId` sink routing, decoupled per-turn sink queue eliminating `ResponseWriter` races and head-of-line blocking, lock-ordered `retireAsyncLocked` + `idleGen` + `bootCancel`, non-deadlocking `close()` and context-aware `send()` with write-error eviction, deferred `markLoaded` until `setModel`/`setEffort` succeed, upstream `session/close` cleanup on error/cancel/LRU eviction, per-turn fork tool-set tracking, upstream `stopReason` propagation, `bufio.Reader` for >4 MiB stdout lines, and stricter `tool_choice`/empty-`messages`/fence/`stop_sequences` handling (#1474).

## v0.6.16 — 2026-12-14

### Changed

- `router`: remove hardcoded brand rankings (`defaultKinds`), the silent `{"writing": "mid"}` `TierCap` default, hardcoded vision family allowlists and image-name regexes, `knownFamilies`/`luna`/`terra`/`sol`/`gemini-flash`/codex fallback model lists, the hardcoded classifier default model ID, `Heuristic`/`writtenLang` keyword regex tables, and English failure keyword tables; judge `vision` and `image_gen` alongside `tier` concurrently in `labelerWith` and delegate unstructured failure classification to the configured decider or classifier (#1468).

## v0.6.15 — 2026-12-14

### Changed

- `router`: remove the hardcoded top-two family cutoff on `top`-tier tasks (and the matching `router report` invariant) so `kinds` acts purely as a soft Day-0 family-rank prior overridden by real ledger quality; drop the hardcoded `"grok"` fallback for kind `"x"` and let explicit `Label.ImageGen` admit image-generation models without requiring their family in `kinds.image_gen` (#1463).

### Added

- `agentproxy`: fall back to the base route when a switched profile returns HTTP 429 (#1462).

## v0.6.14 — 2026-12-14

### Fixed

- `router`: ignore single-model conf alias slots (`model_defaults=1`) when all populated tier slots map to the same model so the judge decides instead of assigning `Ceiling: "top"`, and drop image-generation-only models from non-`image_gen` tasks (#1458).

## v0.6.13 — 2026-12-14

### Changed

- `router`: replace hard model-tier filtering and keyword tier tables with a Day-0 capability ceiling prior (`router.json` `labels` with canonical base fallback → profile alias slots → judge cached only on success → neutral `""`) and monotone quality pooling across tiers; deduplicate per profile by product line (`lineOf`) and pick effort-suffixed variants matching `Efforts[task.Tier]`; add ceiling-fit and effort-match tie-breakers (#1456).
- `router`: default `dispatch` prompt cache TTL to 5m and finish retiring `router mcp` (#1453).
- `ci`: shard `agyadapter`/`adapter` Go packages, run 5 Python shards at `-n 8` (#1454), and restamp `ci-uv-venv` action (#1448).

## v0.6.12 — 2026-12-14

### Changed

- `agyadapter`: replace the multi-worker ACP pool with a single multiplexed `acpClient` running a background stdout reader goroutine, use JSON-RPC `session/cancel` for client cancellation and `stop_sequences` truncation (keeping the warm process alive and prior `messageId`s forkable), keep the client alive on clean JSON-RPC errors and 429 warning banners, wrap `errACPWorkerGone` on stderr-bearing EOF for transparent pre-stream retry, and retire dead processes off the HTTP response path (#1450).

## v0.6.11 — 2026-12-14

### Fixed

- `router`: replace fleet-pooled reliability shrinkage with an optimistic healthy-route `Beta(2, 0)` prior so untested routes start at parity without other providers' outages bleeding in; canonicalize `[1m]` and effort suffixes via `util.StripAgyEffortSuffix` in `qualityKey`; scale the tie band to `max($0.01, 5%)` and restrict runway tie-breaking to behind-pace plans (`R >= 1`); delete unreachable `router.Classify` and `router.registeredPools`, retire unused `router mcp`, and add a pinned `deadcode` gate (#1445).

### Added

- `rc`: honor exact-ID `model_map` overrides before family tier pinning (#1443).

### Changed

- `agyadapter`: unify on the single incremental XML parser, drop the CLI `-p=` fallback (#1444), and consolidate session ownership into `sessionLease` and `sessionConfig` (#1447).
- `ci`: shard Go tests 10-way within the 20-VM cap and fix concurrent store flake (#1442).

## v0.6.10 — 2026-12-14

### Added

- `router`: stream live structural worker progress (`started`, `turn N: <tools|thinking|text>`, `done`) to `stderr` during `ccmorph router dispatch` in a single `stream-json` pass while keeping `stdout` strictly the final answer, and clarify `--timeout` help text to leave it unset unless an outer budget requires one (#1439).

## v0.6.9 — 2026-12-14

### Fixed

- `agyadapter`: persist `tool_tag` and `effort` in ACP session records (reusing the persisted tag across bridge restarts and starting fresh when reverting from explicit effort to default), bound `session/close` with a 2s cancellation watch, accept `"arguments"` as a tool-input alias, fix pool `warming` waiter ownership, keep full `toolDigests` across forced `tool_choice`, skip persisting truncated streaming `tool_use` turns, and close dead idle workers synchronously (#1436).

## v0.6.8 — 2026-12-14

### Added

- `cli`: expose optional `cache_read`, `cache_write` (5m), and derived `cache_write_1h` rates in `ccmorph price --json` (#1433).

## v0.6.7 — 2026-12-13

### Fixed

- `shim`: split `cache_creation.ephemeral_1h_input_tokens` out of `cache_creation_input_tokens` and price 1h ephemeral cache writes at `max(2*input, cache_write)` instead of the 5m rate (#1428).
- `cli`: resolve an already-`opt/ccmorph` symlink path in `stableCore` when `HOMEBREW_PREFIX` is unset so profile usage hooks do not fall back to a stale `~/.config/ccmorph/libexec/ccmorph-core` (#1428).

## v0.6.6 — 2026-12-13

### Changed

- `router`: remove `.mcp.json` (`delegate` MCP server) from `share/claude-plugin-router` and update plugin docs/skill so Claude Code sessions route subagents natively through the `Agent` tool + `PreToolUse` hook + `agentproxy`/edge; pass `--strict-mcp-config` by default in `ccmorph router dispatch` so headless `-p` workers skip global MCP servers unless specific ones are attached via `-- --mcp-config FILE` (#1426).

### Fixed

- `rc-hosts`: document Homebrew add-on install, improve migration errors, and guard symlink loops (#1423).

## v0.6.5 — 2026-12-13

### Fixed

- `cli`: preserve Remote Control edge loopback proxy when `Entry` loads `local.sh`, re-apply host proxy vars after named launches leave the edge, and load host proxy vars for `ccmorph doctor` without applying host opt-ins (#1421).
- `settingscompose`: strip `NO_PROXY`/`no_proxy` alongside proxy URL variables when projecting profile `settings.json` (#1403, #1421).

## v0.6.4 — 2026-12-13

### Added

- `rc-hosts`: preserve logical Homebrew `opt` paths across `brew upgrade` in `addons/remote-control/{install.sh,ccmorph-rc,ccmorph-rc-hosts}` and ensure `$STATE` exists on fresh installs (#1416).

### Fixed

- `cli`: clear Remote Control edge markers on named launch even when `local.sh` replaces `HTTPS_PROXY` (#1417).
- `settingscompose`: strip all `HTTP_PROXY`/`HTTPS_PROXY`/`ALL_PROXY` spellings when projecting profile `settings.json` so canonical settings cannot override launch-owned proxies such as Remote Control's `edge-proxy` (#1401).
- `budget`: enforce remaining ticket budget at the provider boundary (#1413).

## v0.6.3 — 2026-12-12

### Added

- `usage`: run automatic background closed-day compaction from adapter/shim startup (`MoveFlatRowsAsync`) and detached `router _refresh` (guarded by a singleton `.compact.lock` + 5-minute cooldown, releasing `.move.lock` per day), and ignore/sweep macOS AppleDouble `._*.json` sidecar files across usage readers and compaction (#1398).

### Fixed

- `router`: skip synchronous usage-store month spend scans on `cachedOnly` reads (`router status`) and disabled profiles, eliminating multi-second stalls on high-volume usage stores (#1397).

## v0.6.2 — 2026-12-12

### Added

- `router`: durable split-pool registry (`pools.json`), non-blocking per-profile quota cache, pool-correct routing and Tab completion (#1376), plus unified scoring formula, continuous runway shadow price, and ledger maintenance (#1388).

### Fixed

- `agyadapter`: pass relative `--cli_dir_name ccmorph-strict` with atomic `settings.json` (`toolPermission=strict`), enforce single-owner ACP session claiming before `session/prompt` (closing detached sessions on 429 banners and `stop_sequence` truncation), forward `_meta` on `session/resume`, evict stored sessions only on definite not-found/invalid-fork errors (`-32602`), reply `-32601` to unknown server RPCs, strip per-turn `x-anthropic-billing-header:` from `req.System`, keep per-turn `tool_choice` `REQUIRED` out of `systemPrompt.append`, canonicalize `json.RawMessage` in `compactJSON`, label parallel delta `tool_result` blocks with tool names, preserve `tool_reference` blocks, prefer `usage_update.used` for `count_tokens` calibration, parallelize `acpPool.closeAll()`, and log content-free `agy-acp path=` telemetry (#1393).
- `agentproxy`: give the control plane its own egress hop off the route adapter (#1389).
- `rc-hosts`: honor `local.sh` `HTTPS_PROXY` for supervisor API calls and login refresh (#1390).

## v0.6.1 — 2026-12-12

### Added

- `agyadapter`: pass `_meta.disableBuiltInTools` and `_meta.antigravity.systemPrompt.append` on `session/new`, keep warm ACP workers alive across clean warning banners (e.g. 429 quota), extend idle timeout to 30m with async spare warm-worker replenishment, preserve sessions across monotonic `ToolSearch` tool additions and `/rewind` via `session/fork`, persist a hash-only LRU session index for cross-restart `session/resume`, calibrate `/v1/messages/count_tokens` with real usage + CJK/JSON estimation, map `thinking.budget_tokens` to `thought_level`, retain `json_schema` guidance alongside tools, and skip unsupported server-side tools (#1375).
- Enforce local `monthly_budget_usd` cap at `agentproxy` and router (#1372).

### Fixed

- Treat subagent names with no local definition as built-ins rather than profile-local overrides in router (#1365).

## v0.6.0 — 2026-12-11

### Changed

- Simplified `ccmorph router` from 10 subcommands to 6: `on`/`off` now take an optional profile name (replacing `enable`/`disable`), and `accept` moved under `report accept` (#1355).
- Consolidated 5 overlapping top-level commands (26 → 21) and removed the `Advanced troubleshooting` section from `help all`: `cred` → `get <profile> api_key`, `price` → `models price`, `context` → `models context`, `probe` (and legacy `measure`) → `models probe`, `check` → `doctor check`. Every retired command remains reserved and prints a copy-pasteable replacement hint (#1357).

## v0.5.59 — 2026-12-11

### Added

- Subagent router optimizes model selection by expected cost per passed task using empirical reliability, 7-day recency decay, capped route duration, warm-cache preference across all classes, behind-pace expiring subscription priority, verified one-tier cross-tier downshifting, and real subagent token/cost ingestion from transcripts and responses (#1328).
- Subagent router onboarding: interactive `ccmorph router setup [--yes]`, `ccmorph router set <profile>` (`--class`, `--reserved`, `--no-reserved`, `--classifier`), built-in profile-backed LLM task classifier and model labeler over the Anthropic Messages API with multilingual (EN + CJK) heuristic fallback, and full setup guide in `docs/guide.md` (#1329, closes #1211).
- Multi-pool provider profiles whose quota windows partition models into disjoint pools (such as `agy`'s `agy:claude` and `agy:gemini`) are exposed as separate router profiles with independent pace, per-pool backoff, and per-pool CLI controls (`enable`, `disable`, `set`, `setup`, `--profile`) while executing through the underlying ccmorph profile (#1348).

### Fixed

- Subagent router `poolSpent` now checks `drawsOn(w, m)` so spent profile-wide 5h/7d subscription windows properly disqualify exhausted subscriptions (#1328, closes #1254).
- `agyadapter` joins `net/http` connection goroutines before `Serve` returns (#1327).

## v0.5.58 — 2026-12-11

### Added

- `agyadapter` prewarms one `agy acp` worker (`initialize` + initial `session/new`) on `Serve` startup, extends the idle worker timeout from 2m to 15m, and reuses stateful ACP `sessionId`s across matching multi-turn / tool-loop continuations by sticky-matching the worker and sending only delta messages (preserving native signed thinking blocks and upstream prompt cache, while falling back cleanly to a fresh `session/new` on `/compact`, `/rewind`, model/tool changes, or stop-sequence truncation) (#1325).

### Fixed

- `agyadapter` classifies leading `⚠` warning banners as Anthropic errors whenever `OutputTokens == 0 && ThoughtTokens == 0`, catching retry-exhausted safety/executor errors that consumed input tokens (#1325).

## v0.5.57 — 2026-12-10

### Fixed

- `agyadapter` intercepts synthetic upstream warning banners (`⚠ ...`) that `agy acp` emits as a single `agent_message_chunk` followed by a zero-usage `end_turn` (such as Gemini quota exhaustion) before HTTP 200 SSE headers flush, returning the matching Anthropic error status (e.g. HTTP 429 `rate_limit_error`) instead of HTTP 200 while leaving real model replies starting with `⚠` unchanged (#1323).

## v0.5.56 — 2026-12-10

### Added

- `agyadapter` routes turns through a warm pooled `agy acp --stdio` worker (`--cli_dir_name` isolated with `{"toolPermission":"strict"}` and `--include-default-customizations=false`), eliminating per-turn cold boots while enforcing strict tool permission denial via ACP `reject_once`, streaming visible thinking (`agent_thought_chunk` → Anthropic `thinking_delta` + `signature_delta`) and `cache_creation_input_tokens`, streaming tool arguments incrementally via `input_json_delta`, and preserving `document.title` / `document.context` metadata (#1318).

## v0.5.55 — 2026-12-10

### Added

- `agyadapter` exposes one deduped bare base model ID per effort-suffixed family in `/v1/models` and `util.ProviderModelServed` recognizes bare IDs whenever any effort-suffixed variant of that family is cached, allowing Claude Code's `/effort` UI to control thinking effort directly (forwarded to `agy --effort` and ACP `thought_level`) while preserving explicit effort-suffixed profile pins (#1315).

## v0.5.54 — 2026-12-10

### Added

- `agyadapter` natively supports multimodal Anthropic requests containing base64 `image` and binary `document` (e.g. PDF) content blocks — including attachments returned inside `tool_result` blocks from Claude Code's `Read` tool — by routing multimodal turns through `agy acp --stdio` with native ACP `ImageContentBlock` and `EmbeddedResourceContentBlock` payloads, `session/set_model`, `thought_level` config forwarding, live `agent_message_chunk` streaming, usage/cache accounting, and automatic cancellation of server-initiated built-in tool permission prompts (#1312).

## v0.5.53 — 2026-12-10

### Added

- `agyadapter` supports the full Anthropic Messages API surface for Claude Code over `agy`: client tool calling (`tools`, `tool_choice` `auto`/`any`/`tool`/`none`, single & parallel `tool_use`, multi-turn `tool_result` with `tool_use_id` and `is_error`, streaming holdback so partial markup never leaks into `text_delta`, per-server stable delimiter tag preserving prompt-prefix caching), `/v1/messages/count_tokens`, `stop_sequences`, `--effort` forwarding for bare models, `output_config.format` `json_schema`, `cache_read_input_tokens` accounting, Anthropic HTTP error mapping (`429`/`401`/`400`/`529`/`502`), 32 MiB request limit, isolated `--tmp/work` working directory, and 5m singleflight TTL `/v1/models` caching (#1300).
- `ccmorph router enable <profile>` and `ccmorph router disable <profile>` toggle per-profile routing in `router.json` (#1295).
- Full `agy` CLI, probe, doctor, add/login, router, and Remote Control parity: `ccmorph add` and `ccmorph login` verify `agy` sign-in directly via `agy models`; `ccmorph doctor` reports `agy` bridge health; `ccmorph models` and `ccmorph inspect` support `provider` profiles; `ccmorph probe agy` skips the 5s remote list timeout cap for local bridges; `context`/`--resume`/`hop` recognize models served by `agy`; `ccmorph router` discovers provider models from probed misses and quota pools; `ccmorph get --json` emits conf-only `tiers_route`, and `ccmorph-rc` / `ccmorph-rc-hosts` accept `--tier ALIAS=MODEL` overrides (#1301).

### Fixed

- `agyadapter` runs `agy` with `--settings '{"toolPermission":"strict"}'` so a user's `always-proceed` setting cannot silently execute `agy`'s built-in tools behind Claude Code, and appends a compact client-tool bridge reminder footer after the conversation so long system prompts keep tools such as `Agent` and `StructuredOutput` active (#1307).
- Remote Control provider routes pin `route_env` tiers on the edge proxy and `ccmorph-rc-hosts` without leaking inherited shell `ANTHROPIC_DEFAULT_*_MODEL` variables (#1294).

## v0.5.52 — 2026-12-09

### Fixed

- Reachability probes (`ReachListing`, `ReachGatewayStatus`) now go through `util.curlCmd` and apply `netroute.Exempt` (`noproxy = "*"`) whether or not `via` names a proxy, preventing loopback bridge keys from leaking to ambient `all_proxy`/`http_proxy` and dropping `--proxytunnel` on direct strict dials (#1290).

## v0.5.51 — 2026-12-09

### Fixed

- `provider=agy` launches no longer stall on classification: the agy bridge's `/v1/models` rows declare `supported_endpoints: ["/v1/messages"]`, so launch classification answers `anthropic` from metadata without spending a real `agy -p` turn (#1233).
- `provider=agy` launches work on a fresh state home with no `<state>/auth/` directory: `util.AcquireBridge` creates the bridge directory (`0700`) before locking (#1238).
- Retiring an agy bridge mid-turn no longer orphans the running `agy` process group: `agyadapter.Serve` cancels handlers via `signal.NotifyContext`, waits for `handlers.Wait()`, and `runAgy` finishes bounded SIGTERM→SIGKILL process-group cleanup (`proc.ProbeGroup`) before returning (#1242).
- `ccmorph models` and every other curl reader bypass ambient proxies (`--noproxy *`) for loopback targets (`127/8`, `::1`, `localhost`), preventing local bridge requests and keys from crossing to `all_proxy`/`http_proxy` (#1243).
- `ccmorph quota` shows every measured `agy` pool (`gemini` and `claude`) without pacing unattributed usage against the wrong pool (#1286).
- `ccmorph get` warns before revealing a credential and keeps credentials out of `get --json` (#1281).
- Restored `test_adapter_keeps_the_ambient_proxy_but_no_inherited_credential` in `tests/rc_bridge_test.py` and added `scripts/ci/test-name-guard` to CI (#1275).

## v0.5.50 — 2026-12-08

### Added

- Remote Control can serve a folder with a provider profile whose bridge already speaks the Anthropic API (`agy`): the edge dials that bridge instead of starting an adapter in front of it, and the session is given the profile's own model ids, which are the only ones its endpoint answers. `ccmorph-rc <profile> --probe` and `--edge` both take such a profile.

### Fixed

- An agy turn streams as it is written: the adapter forwards agy's `agent_response` deltas as `content_block_delta` events when they arrive, so a Remote Control session shows the answer being produced instead of a spinner until the turn ends. A turn that emits no deltas still writes its answer once, and a cancelled turn still takes its process group with it.

## v0.5.49 — 2026-12-07

### Fixed

- An Antigravity turn no longer carries its conversation in argv: the prompt travels on stdin as one stream-json record (`--input-format stream-json --output-format stream-json`, empty `-p=`), so a long session no longer dies at 96 KiB and `ps` no longer shows the conversation for the whole turn. agy's terminal result still supplies the response, usage and its own failure words, and a cancelled turn still takes its process group with it.

## v0.5.48 — 2026-12-06

### Fixed

- An Antigravity profile's row shows the plan's weekly window, not only the five-hour one: `ccmorph quota` reads the plan's own quota summary (`retrieveUserQuotaSummary`), whose pools each carry a weekly and a five-hour bucket, and takes the ids each pool covers from the model list. A plan whose summary does not answer is reported as not read, never shown as a five-hour-only row that looks like a plan without a weekly limit. Stark's subscriptions view therefore shows a 7d bar for these profiles where it showed none.

## v0.5.47 — 2026-12-06

### Added

- A profile with `provider=agy` is served from the core: `bridge-start` runs the binary's own `agy-serve` endpoint — the Anthropic Messages API over `agy -p` turns — so a launch, the router and Remote Control route at the Antigravity CLI like any other provider. Readiness is the endpoint's own health answer, teardown is `bridge-stop`, and the profile needs neither cliproxyapi nor an auth directory. `ccmorph models <profile>` reads a provider profile's listing from its bridge; `ccmorph quota` reads the CLI's own plan windows (`agy usage`) so the router paces an agy route on its real pools; a request's tools run inside agy, so a client's tool calls are described to it as text.

### Fixed

- A tier or helper mapping that names a model the route no longer serves is named before the session starts: the launch prints the conf key, the id, the conf to repair and the command that lists what is served. A provider login that drops model levels (Antigravity serving only some `-high`/`-xhigh` levels, say) left `opus`, `sonnet` and their subagents answering `unknown provider for model` on first use; the session still starts, so the line is a warning rather than a refusal.
- An explicit `ccmorph run <profile> --model <id>` on a provider profile is judged against the bridge's own listing like a gateway route's, so an id the bridge does not carry is refused with the served models before Claude Code opens, instead of failing as a 400 on the first message.
- An Antigravity-only bridge starts on CLIProxyAPI's wider Antigravity catalogue. 8.0.76-akleizor.7 embeds 14 models, its translator routes 22, and its remote catalogue refresh had left ten of them registered and answered `unknown provider for model` for the rest; the bridge now lists and routes all 22 from its first second. A bridge whose auth dir holds any other provider's sign-in keeps the binary's own catalogue, because `models.catalog` replaces every section.

## v0.5.46 — 2026-12-01

### Fixed

- `ccmorph update` works from an install made by 0.5.44 or earlier. Those installers look for `lib/ccmorph.sh` in the download and hand off only when they find it; 0.5.45's tree no longer carries `lib/`, so they refused it. The release tarball now carries a marker at that path. Nothing installs it.

## v0.5.45 — 2026-12-01

### Changed

- `install.sh` runs under `/bin/sh`, so installing needs no zsh either. zsh stays only for Tab completion. A first install and an update over an existing one are unchanged in what they place.
- `ccmorph` is now the Go binary itself (`bin/ccmorph` links to `libexec/ccmorph-core`), so running it needs no zsh. The adapter, the context probe and the Remote Control add-on call it directly instead of through `zsh -c 'source ccmorph.sh'`.
- `local.sh` is read, not run: `NAME=value` lines (optionally behind `export`, quoted as in a shell) are applied; if any line needs a shell (`$(...)`, `if`, `${NAME:-x}`), it is named and the file is not applied. `CCMORPH_*` opt-ins and `export`ed names reach ccmorph; other plain names only feed later lines. The only documented opt-in, `CCMORPH_PRELAUNCH`, is an assignment, so it keeps working.
- `doctor` no longer reports a zsh version.

## v0.5.44 — 2026-11-30

### Fixed

- A launch writes the profile's `/model` rows even while other sessions of the profile are open. It used to wait for the profile's lock, which an open session never frees, so a busy gateway profile never got its rows. It now edits only the keys it owns and renames the file only if nothing wrote it in between (#1113).

## v0.5.43 — 2026-11-30

### Changed

- The usage export is Go: `share/usage-export` is a short sh script over `ccmorph-core usage-export`, so no Python runs in it and `python3` is no longer needed for the export. It counts a receipt through the code quota counts it with (`util.ResponseKey`, one pricing rule), so the two cannot drift. One behaviour follows quota: a turn whose billed cost is damaged but whose estimate is good now exports as an estimate, where it was counted unpriced. Same flags, files, messages and exit codes otherwise.

### Fixed

- A gateway profile that also holds a Claude sign-in shows its gateway models in `/model` again. Claude Code rewrites its `.claude.json` model cache from the account, which dropped every projected row; the rows now go to `modelPicker` in the profile's settings layer, which Claude Code reads and never rewrites.
- `ccmorph add --type apikey x` blames the option `--type`, and `ccmorph add -- x` blames the separator `--`. Both now exit with status 1 (#1082).
- `ccmorph quota --json` carries `plan`, `error`, `spend` and `balance` on every row, including a dead gateway's, as the guide says (#1082).
- The cliproxyapi-missing answer on a machine without brew names `brew install cliproxyapi` beside the project page, so a brew-first reader has the command (#1081).
- The usage exporter names where ccusage comes from when it is not installed (#1081).
- `ccmorph hop` in a session that joined a shared adapter names its profile again and answers `Already on … — nothing changed` (#1022), even when the profile sets `env.CLAUDE_CONFIG_DIR`, and a subagent pick's shared adapter never replaces the profile the session itself runs on.

## v0.5.42 — 2026-11-28

### Changed

- **`ccmorph` no longer keeps a zsh process beside every session and MCP server.** The `ccmorph` executable now becomes `ccmorph-core` instead of waiting on it, so each session and each `ccmorph router mcp` server is one process fewer. The PID is the same, and the core already forwards TERM and HUP to Claude Code, so `kill <ccmorph pid>` still ends the session.

- **One adapter per gateway model, not one per session.** Every `ccmorph run <gateway-profile>` used to start its own `ccmorph-core adapter` (and its own `cliproxyapi` in translator mode), so 100 sessions meant 100 adapters. Sessions with the same profile, model, conf and core binary now share one adapter through the lock-file mechanism the provider bridge already uses: the first launch starts it, the others join it at once, the last session out stops it, and an adapter whose sessions were all killed ends by itself within a poll. A rotated key or `base_url`, another model or a new core binary gets its own. The adapter's log moved beside its record in `auth/`; `rm` and `mv` take it. `ccmorph hop` names the current profile from the session's config dir for a shared adapter.

### Added

- **`ccmorph doctor` answers whether a hosted edge served what its sessions picked.** The edge's proxy now keeps the asked-vs-served outcome of its session turns (counted since that edge run, with the last miss) beside its held record, and doctor reads the live edge's answer — a pick set in the phone and answered elsewhere now warns on the check, without anyone starting the edge with `--debug` or reading a log.

### Fixed

- **A profile chosen for a phone session in Stark now survives an edge restart.** A proxy holds a picked profile's endpoint only in memory, and the supervisor re-handed only the shared switch, so after an edge or proxy restart every session silently followed the edge's route again while the phone still showed the profile it had chosen. The supervisor now re-hands every session's profile word the same way, writing no word itself, and a word whose re-hand keeps failing is tried behind the others instead of holding them back (GH-977).

## v0.5.41 — 2026-11-27

### Changed

- **The Remote Control edge runs on ccmorph's own proxy, and mitmproxy is no longer needed (#962).** `ccmorph-rc` starts `ccmorph-core edge-proxy`, the agent proxy in edge mode: switch words (whole session and per session), event slimming for the phone, fail-closed parking and the requested-vs-served check are ported to Go with tests, the Python add-on (`rc_addon.py`, `rc_flow.py`) is deleted,. The file contracts (`edges/`, `held.<pid>.json`, `sessions/`, `ccmorph-rc <profile> --switch`) are unchanged. The proxy adopts the CA mitmproxy kept, so a running session keeps trusting it; a kept CA it cannot adopt stops the edge with the reason and the fix, never a new root those sessions would reject. Restart the edge to move to the new proxy.

### Added

- **A subagent can run on a provider profile or on another Claude account in a plain `ccmorph run` session.** The launcher's agent proxy now serves a pick on a provider profile (Codex, Antigravity): it joins or starts that profile's bridge as its own launch does and lets go of it when the session ends. It also serves a pick on another Claude subscription account, with that account's own sign-in (renewed by Claude Code when it has expired). Before, such a pick fell back to the session's own models.

### Fixed

- **A launch from a worktree build no longer writes its own path into a live
  profile's hooks.** A session launched from anything outside the install — a
  git worktree, a scratch build — froze that build's `ccmorph-core` path into
  the profile's SessionStart, Stop and SessionEnd hooks; once the build was
  removed, every hook in the profile ran a missing file until an installed
  launch rewrote them. Such a launch now names the machine's installed core —
  brew's stable opt keg, found through `$HOMEBREW_PREFIX`, or the install's
  config-dir libexec — which repairs a profile whose hook already points at a
  removed build. A machine with no install at all has no durable core to name:
  the profile keeps whatever hook it already carries and a profile with none
  gets none, so no live profile ever names a build that can be removed
  (#987).

- **A launch beside a live session no longer rewrites the profile's auth
  files.** Provisioning read and replaced `config.json` and `.claude.json`
  whole-file without the profile's live lock, so a save the running session
  made between that read and the rename was silently dropped. Each file's
  read-to-rename window now holds the lock exclusively, as every whole-file
  writer does; a launch that cannot take it leaves both files untouched, says
  which file it skipped and why, and still starts. Nothing records the skip:
  the next launch provisions them (GH-938).

## v0.5.40 — 2026-11-27

### Added

- **In any ccmorph session, a subagent runs on another profile and stays native.** With the router on, an Agent call the router picks for a gateway, an API key or a Claude token profile is still Claude Code's own subagent, in a plain `ccmorph run` session as well as in Remote Control. The launcher runs a local proxy for the session: only that agent's requests go to the picked profile and model, and the rest of the session is unchanged. A Claude account session keeps talking to api.anthropic.com, through ccmorph's own local certificate that only that Claude Code trusts (no keychain change); other hosts pass through unread. A profile the proxy cannot carry falls back to the session's own models.

## v0.5.39 — 2026-11-26

### Added

- **In a Remote Control session, a subagent runs on any profile and stays native.** With the router on, an Agent call the router picks for another profile (a gateway, an API key, another account) is still Claude Code's own subagent: it streams in the session, shows its tools, and returns to its caller. The edge's proxy serves that one agent from the picked profile and model; the rest of the session keeps its own. A profile the edge cannot serve falls back to the session's own models.

### Fixed

- **A Remote Control live profile switch waits for the session's next turn instead of cutting a tool loop in two.** The next request used to follow the switch even in the middle of a tool loop, so it carried the old backend's reasoning blocks and the new backend refused them (`content[].thinking in the thinking mode must be passed back` on DeepSeek, a foreign signature on Anthropic). The edge now pins a loop to the route that began it; a request ending in `tool_result` blocks stays there, and the next prompt takes the held route.

- **A model alias from ~/.claude/settings.json no longer leaves a gateway profile
  unstartable behind a ready doctor.** `list` and `inspect` say where the shown
  model came from, `doctor` fails with run's own sentence and the command that
  picks a served model, a terminal launch offers the model picker instead of
  stopping, a gateway whose list names no chat model fails `doctor` in run's
  words, and `inspect` lists `excluded_models` (#862).

## v0.5.38 — 2026-11-26

### Added

- **The router runs a shadow picker beside its own.** On every route it samples each usable model's chance of passing, from the ledger's evidence (acceptance first, the decider's verdict at half weight) and your router.json labels and family order, and records in the ledger the model with the lowest expected cost of a passed task: money plus waiting time at US$0.05 a minute (`time_value` in router.json). It never runs; `ccmorph router report` shows how often it agreed with the real pick.

## v0.5.37 — 2026-11-26

### Added

- **The router records what a route's answer was, and whether it held.** The decider's read is now a verdict (`pass`, `wrong` or `format`) marked as weak evidence; only a wrong answer is escalated, since a format problem means the model did the work. Each settled route records when it finished. `ccmorph router dispatch --id ID` names a run, and `ccmorph router accept ID pass|fail [--by SIGNAL]` records its real effect later (a merged PR, a passing test run), the strongest evidence a route has.

### Fixed

- **Ctrl-C at the Claude-account sign-in cancels setup and frees the name.**
  `ccmorph add` promised the cancel, but SIGINT killed the process before the
  rollback, leaving a half-made profile home and its `.locks/<name>.live` that
  `list` never showed and the next `add` refused as leftover state. Now the
  signal reaches the sign-in child like HUP and TERM, the rollback takes the
  home and the lock, and the same name adds again with no `rm`. `rm` of a
  leftover lists only the paths that exist and removes the live lock too,
  keeping it only while a running launch still holds it, and a launch that
  opened the lock just as `rm` removed it takes the lock at the path again
  instead of holding a file nothing names. A symlink at `.locks/<name>.live`
  is never taken as the lock: a launch refuses it and says so, and `rm`
  removes it. Two `rm` runs of one name now take turns at the lock, so one
  can no longer remove a lock a launch made after the other cleared a link.
  A session that outlives its provider profile's `rm` now removes the bridge
  record only while it names that session's own bridge, so a fresh launch's
  bridge is never left running unrecorded for the next launch to double.
- **`ccmorph uninstall` names the shared session history it leaves.** The list
  of what stays now includes the transcripts, prompt history and pasted text
  under `~/.claude`, with the command that removes them, as the guide promised.
  A history store that is a symlink is followed only to a store of its own name
  outside `~/.claude`; any other target is named and left alone, and a state
  root, code dir or receipts link that resolves into `~/.claude` is named as
  the link too, without a trailing slash. A spelling is read the way the
  kernel reads it, so a `..` after a symlink names the root the override
  really selects, not an unrelated link. Any entry whose removal would still
  reach what native `claude` reads — the home, `~/.claude`, `~/.claude.json`,
  anything inside `~/.claude` but the session history, what a symlink in
  `~/.claude` leads to (link after link), or any link or directory on the way
  to one of them, a link in the middle of a target included — stays on the
  list but off the command, so following the printed `rm -rf` never reaches
  native `claude`'s settings or plugins. When `~/.claude`, its plugin store or
  another link in it leads to the home or above it, what native `claude` reads
  there cannot be searched, so no `rm -rf` line is printed at all. The state
  root's line also names ccmorph's own program files when the root is the
  install directory, so the list no longer says only your data stays while a
  runnable copy remains (#810).

## v0.5.36 — 2026-11-26

### Added

- **Chinese writing goes to DeepSeek first.** A writing brief mostly in Chinese, or one that names Chinese or Cantonese, ranks families by `writing_zh` (DeepSeek, Gemini, Claude, GPT); other writing keeps `writing`. Set `writing_zh` in `router.json` to change it.

### Fixed

- **Recording a key approval or the model picker's rows no longer drops what a
  running session saved.** `ccmorph add`, `login`, a launch and a hop record
  Claude Code's answer in the profile's `.claude.json`, and every gateway launch
  rewrites the picker rows there and the allowlist in the profile's settings
  layer. Each of these rewrites now holds the profile's live lock exclusively
  across its read and its rename — the mode the repo's other whole-file writers
  take — so a running session's own save, a second approval or another launch's
  rewrite can no longer be lost under it. While a session of the profile is
  open, `login` and `add` save the answer and the next launch records it before
  Claude Code starts; a launch that finds it still waiting says so and starts
  nothing. A second launch of a profile whose session is open keeps the picker
  rows the files already hold until a launch can write them. The first-run
  answers a hop or a second profile seeds into the profile's config run
  through the same locked rewrite, so an approval recorded while the answers
  are gathered keeps its place too (#299, #861).

## v0.5.35 — 2026-11-25

### Fixed

- **`ccmorph update` no longer ends with a parse error.** The installer rewrote the launcher while `update` was still running from it, so zsh read the new file at the old offsets and the update exited 1 after it had already finished. The launcher is now replaced by a rename, and the running update keeps its own file.
- **An install or update replaces every file by a rename and keeps what was there.** A symlinked file keeps its link, an existing file keeps its exact mode, and no installed path is ever empty or half written while a launch reads it.
- **A `router.json` with its own `kinds` no longer turns image generation on**, and a top-tier mechanical task on a profile without Qwen or DeepSeek still gets a model.

## v0.5.34 — 2026-11-25


## v0.5.33 — 2026-11-25

### Added

- **On a free profile the task's kind picks the model family before list price.** A writing task on a free gateway goes to Gemini rather than whichever model lists cheapest, and mechanical work prefers Qwen, then DeepSeek. A `kinds` entry in `router.json` now overrides only the kinds it names; the others keep their defaults.

### Fixed

- **One hand-edited conf line no longer splits the commands.** An unknown key or
  an effort level outside low…max used to hide the profile from `list` (which
  then said "No profiles yet"), let `get` answer confidently, and stop
  `set`/`config` on "invalid saved effort default". Every reader now prints the
  same refusal naming the key or value and the legal levels; `list`'s skip line
  and `ccmorph doctor` end with the same repair, and `ccmorph set <profile>
  effort <level>` overwrites a bad saved level (#839).

## v0.5.32 — 2026-11-24

Cut from main, so it carries every change merged after v0.5.31, among them the router now routing Agent calls inside Remote Control edge sessions (#869).

### Fixed

- **`ccmorph doctor <profile>` no longer calls a provider profile ready when
  its bridge cannot start.** Doctor now asks the launch's own check: with
  `cliproxyapi` missing it fails and names the install step, and a missing or
  symlinked auth directory fails with the launch's own words (#787).
- **`ccmorph inspect` names the saved model on the launches-as line for every
  profile kind.** A Claude account, Claude token or provider profile with a
  saved model read `launches as  claude (Claude Code picks the model)` under a
  model row naming that model, though a plain launch starts it; the line now
  reads `claude --model <id>`, as an API key profile's already did, and the
  unsaved words show only when no model is saved (#389).

## v0.5.31 — 2026-11-23

Cut from main, so it carries every change merged after v0.5.30.

### Fixed

- `ccmorph check` trusts a session's extra CA (`NODE_EXTRA_CA_CERTS`), as `quota` does, so a Claude account or token is checked from inside a Remote Control session too (#821).

## v0.5.30 — 2026-11-23

Cut from main, so it carries every change merged after v0.5.29.

### Added

- **`ccmorph check <profile> <model> [--json]` asks one model whether it answers now.** One real request with one output token and no tools, on the route a session of that profile takes; `--json` prints `{"ok","route","status","ms","note"}` with the upstream's own reason. Exit 0 answered, 1 refused, 2 usage (#818).
- **`ccmorph check <profile> <model> [--json]` asks one model whether it answers now.** One real request with one output token and no tools, on the route a session of that profile takes: an API key's cached dialect (else Anthropic, Responses and Chat, each at most once), a Claude account or token with its own sign-in, a provider through its bridge. `--json` prints `{"ok","route","status","ms","note"}` with the upstream's own reason; exit 0 answered, 1 refused, 2 usage. No key or token is printed.

## v0.5.29 — 2026-11-23

Cut from main, so it carries every change merged after v0.5.28.

### Changed

- **`ccmorph router dispatch --no-decider` skips the finished-answer score too.** A caller that judges the outcome itself no longer gets a small model's verdict appended to the worker's report (#816).

### Fixed

- Remote Control hosts pin the route profile's tiers, not a second hand-kept map (#815)
- The Remote Control supervisor and its signed-out 401 report name the account without dying (#805, #807)
- One damaged day no longer wedges, splits or hangs the usage store (#654)
- The installer sets its own zsh options before its globs and braces (#778)
- One owner turns env seconds into durations (#770)
- The credential picker offers only profiles with a stored key or token (#790)
- An all-unpriced month carries no share on `quota --json`; `AllUnpriced` owns that answer (#776, #795)
- The adapter shim reads the upstream knob from the profile conf alone (#773)
- `ccmorph price` reports an empty price cache (#786)
- The router refuses a word it does not take instead of acting on it (#784)
- One resolver routes a profile's calls, exemptions included (#580)
- The Antigravity rewrite is gated on cliproxyapi 8.0.70 (#631)
- The pre-start sizing save gives up at its deadline, and a model-scoped readiness wait waits like any other (#757, #766)
- **Remote Control hosts pin the route profile's tiers.** `ccmorph-rc-hosts` kept
  its own tier map in `tier.<alias>=` lines, which drifted from the profile: an alias
  the profile mapped to a gateway model went out as the native Claude id, which the
  gateway refused (HTTP 400 on every Explore agent). Hosts now pin each alias the
  route profile maps outside its own Claude family, read through
  `ccmorph get <route> --json`; a `tier.` line still overrides one alias.
- **The installer no longer breaks under options set in `~/.zshenv`.** zsh reads
  that file before any script, so `unsetopt bareglobqual` or `setopt
  ignorebraces` there stopped `./install.sh`, `ccmorph update` and the one-line
  install before anything was copied. The installer now resets zsh's options
  before its first zsh line, as `ccmorph` itself does (#778).
- **One damaged day no longer wedges, splits or hangs the usage store.**
  Compaction passes over a day it cannot rebuild instead of stopping, and
  moves a row no reader counts to `usage-dropped/` with its bytes kept.
  Quota, the report and the export now share one merge rule, so they give the
  same totals. A receipt that is there but cannot be read (wrong permissions,
  or a FIFO under its name) is skipped and named by all three, which still
  total every other receipt. The statusline's quota read waits at most a
  second for the store lock, and its own compaction is capped in time,
  entries and bytes (#654).

### Added

- **`ccmorph get <profile> <field|--json>` is the one public read of a profile.** `api_key` prints the key or token (the same as `cred`, which stays), and `--json` prints profile, type, base_url, api_key, model, effort and the tier map a launch resolves (`tiers`, `{alias: model}`) in one object.

## v0.5.28 — 2026-11-21

Cut from main, so it carries every change merged after v0.5.27.

### Changed

- **`ccmorph router dispatch` keeps the worker's output as its own.** stdout is the worker's, unchanged (its final answer, or the output format it was given); the router's notes and failure account go to stderr; the exit status is the worker's, 124 past the deadline. Routing runs under the dispatch deadline. A quota or auth refusal is retried only when the worker ran no tool, and a second `--` or a `-p` bundle after `--` is refused (#759).

### Fixed

- A canonical allow or ask list survives a tombstone (#750)
- The hook's ledger lock is bounded and its quota read stays cached (#691)
- A 16-digit run inside a decimal is a number, not a card (#756)
- The lone-word version rewrite stops at run's own -- (#751)

## v0.5.27 — 2026-11-21

Cut from main, so it carries every change merged after v0.5.26.

### Added

- **`ccmorph router dispatch` serves scripts and services.** `--timeout S` bounds the whole dispatch, a retry included, and the worker reads its end from `CCMORPH_DEADLINE`; flags after `--` reach the worker's claude (`--model`, `--effort` and `-p` are refused there); `--effort` sets the effort; a caller's `CCMORPH_TASK` tags the worker's spend.
- **`ccmorph router on` routes subagent work across your profiles.** Off by default. With it on, sessions get a `delegate` tool and Agent hooks: free gateways first, then the subscription furthest behind its pace, then paid keys, and inside a profile the cheapest model that fits the task's kind and tier. `ccmorph router status`, `dispatch` (`--dry-run` to see the pick only) and `report` show and check it. `dispatch` also serves scripts and services: `--timeout` bounds the whole run, flags after `--` reach the worker's claude, and the caller's `CCMORPH_TASK` tags its spend. The hooks never deny an Agent call: when no pick fits the session, the call runs as written.

### Fixed

- An explicit effort never unroutes a call; order beats newer inside a family (#693)
- Prune bridge session records older than a week (#755)
- An unreachable gateway says so — receipts-only zero is not a free month (#726)
- One shape verdict for a /v1/models reply (#747)
- Validate a downloaded ccmorph-core before running its installer (#721)
- A config reload resolves the account without dying (#596)
- A piped answer is read and honored; an unanswered prompt removes nothing (#724)
- Save a Claude account profile only once the sign-in completes (#649)
- Let launches that open no session pass a dead gateway through (#650)
- Keep canonical permission lists through layer tombstones (#740)
- Dispatch honors --family, --no-decider and --refresh (#694)
- A wrong menu answer re-asks; a typed URL points at Custom endpoint (#727)
- A gateway that answered nothing is not a picker to revise (#723)
- Print where the receipts live, and docs name both state roots (#731)
- Set model names what its one listing reply met (#728)
- Help router names the file the router reads, in plain text (#730)
- A spill a build before #633 named is still found (#634)
- **`ccmorph update <tag>` no longer leaves a new library beside the old
  core.** A GitHub tag archive carries no `ccmorph-core`. The updater now
  checks the download for the binary before it runs that tag's installer,
  and the installer resolves it before its first copy, so the update is
  refused and the install stays as it was. `ccmorph update` with no ref
  (the release tarball) is unchanged, and a standalone
  `install.sh --uninstall` still works from a tag archive (#721).
- **A Gemini 4 tool call keeps its thought signature when the shim retries
  it, and a refusal for a missing one says so in one line.** On a model the
  translator serves on its chat path, the retry after a 400 keeps the block
  that carries Gemini's signatures; a direct route and Anthropic models still
  get the full strip. Only Gemini's own missing-signature 400 is rewritten,
  into one line that names the translator upgrade (or, on a direct route, the
  gateway). Only that refusal is rewritten: one that merely quotes the sentence
  passes through. A retry refused with a non-retryable 4xx delivers the
  upstream's first 400; a 429 passes through and counts against the breaker
  (#646).
- **Closing the terminal mid Claude-account sign-in no longer strands a
  half-made profile.** `add` wrote the profile's conf the moment the sign-in
  method was chosen, so a closed window or dropped SSH — signals Ctrl-C never
  sends — left a profile with no email and no sign-in, and `list` and `add`
  disagreed about the repair. The conf is now written only once the sign-in
  has completed, and a closed terminal's SIGHUP/SIGTERM reach the sign-in
  child so the rollback runs: an interrupted sign-in leaves nothing, like a
  cancelled one. A half-made profile left by an older version hears one
  repair everywhere — `ccmorph login <profile>` — and that command now really
  completes such a conf.

### Changed

- A failed dispatch is retried on the next profile only when the account refused it (quota or auth); a model that answered is never run twice. A failed dispatch prints the worker's own words.

## v0.5.26 — 2026-11-21

Cut from main, so it carries every change merged after v0.5.25.

### Fixed

- **The adapter reuses its upstream connections.** Each adapter config now gives its API-key upstreams a `connection-pool` entry, so cliproxyapi keeps one transport per credential and a finished request no longer leaves an idle socket open for 90 s. Adapters started before this release keep their old config until they restart. (#720)
- **`ccmorph rm` asks before it destroys a profile** in a terminal, names the paths it removes, and says when the default left with the profile. Piped input keeps its unattended behaviour. (#652)
- **`ccmorph export` on a fresh install prints the zero report** instead of a raw `[Errno 2]`; a missing archive file is named. (#647)
- A shared provider bridge no longer exits with the job that launched it.

### Changed

- `ccmorph router route` is gone: `ccmorph router dispatch --dry-run` shows the pick without running a job.

## v0.5.25 — 2026-11-20

Cut from v0.5.24 plus these changes only.

### Fixed

- **A named profile and model run as named.** `delegate` with both set skips the routing filters (disabled profile, advisor-only model) instead of failing with "no next available profile"; an unknown profile fails loudly. (#710)

## v0.5.24 — 2026-11-20

Cut from v0.5.23 plus this change only.

### Fixed

- **The router never refuses a call.** The Agent hook no longer denies a call when no profile can take it, when its pick is on another profile, or when a delegated worker starts its own subagent; the call runs as written and is logged as unrouted. The `delegate` tool also runs inside a delegated worker.

## v0.5.23 — 2026-11-20

Cut from v0.5.22 plus these changes only.

### Fixed

- **The router no longer pauses a whole gateway over one model.** A 403 or 429 from one model on a gateway backs off that model for 15 minutes; only a subscription's refusal pauses the profile. (#709)
- **Remote Control sessions load the router** (`delegate` tool and Agent hooks) while it is on, and ccmorph's own plugin. (#707)
- A session started inside another no longer repeats ccmorph's plugin directories. (#708)

## v0.5.22 — 2026-11-20

### Added

- **`ccmorph router on` routes subagent work across your profiles.** Off by default. With it on, sessions get a `delegate` tool and Agent hooks: free gateways first, then the subscription furthest behind its pace, then paid keys, and inside a profile the cheapest model that fits the task's kind and tier. `ccmorph router status`, `route`, `dispatch` and `report` show and check it. (#687)

## v0.5.21 — 2026-11-19

Cut from v0.5.20 plus these changes only.

### Changed

- `ccmorph quota` refreshes any expired cliproxyapi sign-in (Codex as well as Antigravity) with `cliproxyapi -refresh` before reading it. Needs cliproxyapi 8.0.76-akleizor.7 or later. (#682)

## v0.5.20 — 2026-11-19

### Added

- **`ccmorph get <profile> <field|--json>` is the one public read of a profile.** `api_key` prints the key or token (the same as `cred`, which stays), and `--json` prints profile, type, base_url, api_key, model and effort in one object.

## v0.5.19 — 2026-11-19

### Added

- **`ccmorph get <profile> base_url`** prints a profile's endpoint; with `ccmorph cred`, scripts reach a gateway without reading profile files.
- **`ccmorph price <model>... [--json]`** reads cached list prices per million tokens, using the same model lookup as usage pricing.
- Adapter usage rows record the launching session as `parent` when available.

### Fixed

- **A `uv run` without memorized flags can no longer run the pytest suite
  serially.** The pytest packages ride in pyproject.toml's default `test`
  group, so the command a session types from memory — without
  `--with pytest-xdist` — still gets xdist and conftest.py's every-core
  default: about 35 s instead of the four-minute serial crawl of 1300+
  spawn-bound cases, which the 60 s ceiling pytest.ini states exists to
  prevent. CI's pip installs keep running the suite serially on purpose.
- **`make test` runs every suite at once.** One after another the suites take
  about three minutes, over the one-minute ceiling; they work in disjoint
  scratch homes and mostly wait on process spawns, so the parallel gate runs
  them in about a minute on a quiet host. The docs no longer send a
  contributor down the sequential path.
- **The pytest Checks in INTENT.md and the test command in the guide run as
  written again.** They still taught a pytest command outside `uv run`, which
  ends in "No module named pytest" now that the pytest packages come from
  pyproject.toml's default uv `test` group; they now say
  `CCMORPH_LIB_DIR="$PWD/lib" uv run python -m pytest`, the form the Makefile
  and CONTRIBUTING use. A docs test pins it.

## v0.5.18 — 2026-11-19

Cut from v0.5.17 plus these changes only.

### Added

- `ccmorph quota` refreshes an expired Antigravity (Google AI plan) sign-in with `cliproxyapi -antigravity-refresh` before reading it, so the reading stays live with no session running. Needs cliproxyapi 8.0.76-akleizor.5 or later. (#680)

## v0.5.17 — 2026-11-19

Cut from v0.5.16 plus these changes only.

### Added

- **`ccmorph quota` reads Google AI plans.** An `antigravity` profile shows each
  quota pool (Gemini, and the weekly pool the Claude and gpt-oss models share)
  with its reset; `--json` windows carry the `models` that draw on them.

## v0.5.16 — 2026-11-19

Cut from v0.5.15 plus these changes only.

### Added

- **`ccmorph price <model>... [--json]`** reads cached list prices per million
  tokens, using the same model lookup as usage pricing, so other tools ask
  ccmorph instead of copying its name rules.

### Fixed

- **A gateway model served under a precision name is priced.** A name such as
  `Qwen3.8-Flash-Next-FP8` (also -NVFP4, -BF16, -INT4, -AWQ, -GPTQ) now prices
  as its base model, the way a dated id already did; such usage rows were left
  unpriced on every gateway profile.

## v0.5.15 — 2026-11-18

Cut from v0.5.14 plus this fix only.

### Fixed

- **Sessions started from a terminal that a Claude Code shell opened save
  their transcript again.** Such a terminal hands `CLAUDE_CODE_CHILD_SESSION=1`
  to every tab, and Claude Code then saved nothing, so the session could not be
  resumed and a hop started a new conversation after ending the old one. The
  launch keeps the marker only when a Claude Code process is an ancestor.

## v0.5.14 — 2026-11-18

Cut from v0.5.13 plus this fix only.

### Fixed

- **A signed-out Claude account now names its fix.** `ccmorph doctor` reads the
  macOS keychain sign-in and fails with `ccmorph login <profile>` when it is
  empty. `ccmorph-rc-hosts` stops retrying a refresh that cannot work and logs
  the same command once.

## v0.5.13 — 2026-11-17

Cut from v0.5.12 plus this fix only; the Unreleased entries above are not in it.

### Fixed

- **Claude Code sessions on an Antigravity profile no longer get 429 on
  every turn.** Antigravity answers RESOURCE_EXHAUSTED to a request whose
  system prompt carries any of four Claude Code lines: the two identity
  lines, the security-testing line and the pasted-content line. The bridge
  now uses cliproxyapi's own `antigravity.sensitive-patterns-replace` to
  rewrite each of them to a neutral line wherever it sits, replacing the
  exact-match payload overrides, which missed lines inside a longer block.

## v0.5.12 — 2026-11-12

### Fixed

- **`ccmorph quota` reads every profile at once.** A call takes as long as its
  slowest read instead of the sum of all of them.
- A past day that changes (a hook re-reading an old transcript) is recounted
  through the per-file index, reading only its new or changed receipts. The
  spend scan went from 2.3 s to under 0.6 s on a store of ~330k receipts.

## v0.5.11 — 2026-11-12

### Fixed

- **`ccmorph quota` no longer re-reads every receipt of the month.** One scan
  serves every gateway profile; a past day keeps its tally until its folder
  changes, and today's folder reads only receipts that are new or changed.
  On a store of ~330k receipts a call went from 57 s to 2 s.
- The adapter finishes moving pre-shard usage rows into their day folders at
  every start, so a flat store left by an older build no longer grows.

## v0.5.10 — 2026-11-12

### Fixed

- Antigravity (provider) profiles no longer get 429 RESOURCE_EXHAUSTED from
  Claude Code; the bridge rewrites Claude Code's opening identity line for
  the antigravity protocol.

## v0.5.9 — 2026-11-12

### Added

- **Usage rows carry the Claude Code session.** A row written for a Claude
  request, by the shim or the usage hook, adds an optional `session` from the
  `x-claude-code-session-id` header (the transcript's `sessionId` for the
  hook), so spend can be grouped by session. It must look like a task tag
  (`[A-Za-z0-9._-]{1,64}`); anything else leaves the field out. See "The usage
  sidecar" in docs/ARCHITECTURE.md.

### Fixed

- **The README and `ccmorph help config` say where the profile template is**
  (#392): the README called `profile.conf.example` the template that lists
  every allowed key but gave no path, and no help page named it, so a Homebrew
  install, which keeps it in its prefix, left no route to the keys no picker
  offers. The README names the path for each install, and
  `ccmorph help config` prints the one this install holds.
- **`ccmorph set` confirms once in a terminal** (#358): the Saved line was
  followed by the bare value on a line of its own. stdout still carries the
  value for scripts; on the terminal that shows both, that line folds into the
  Saved line.
- **`ccmorph add` on a name already taken names `ccmorph config`** (#391):
  it no longer answers only with `ccmorph rm`, which deletes the profile and
  its saved credential for good. A Claude account or provider profile is told
  to sign in again with `ccmorph login`; an API key or token profile hears
  `rm` only as the way to start over, with what it deletes.
- **`ccmorph models` and `ccmorph probe` answer a Claude account or token
  profile alike** (#390): the same two lines say it has no model list from an
  endpoint and name `ccmorph set <name> model -i`, and both exit 1.
- **The state of no saved model reads the same words everywhere, and the words
  say what a launch does.** A profile with nothing saved was worded five ways
  across four screens: `config` offered "Keep Claude default" and summarised
  "Model: Claude default"; `inspect` said "Claude Code chooses";
  `get` said "Claude Code chooses"; `doctor` said "Claude Code default (no
  saved model)". None of them said what the session would really use, and for
  a gateway every one of them was wrong — a plain launch asks which model at
  each launch (#360). Every screen now shares one phrase per state, matching
  the launch: "ccmorph asks which model at each launch" for a gateway with no
  model, "Claude Code picks the model" everywhere else, and "Claude Code's own
  default" for no saved effort. `doctor` also names the effective effort — the
  level a plain launch passes, the saved model's own override first — and
  prints both rows before a profile's first launch too (#381).
- **Home and End jump in the arrow-key menus inside tmux, screen and
  rxvt.** The menus read only xterm's and application mode's spellings of
  the two keys (`ESC [ H`/`ESC [ F` and `ESC O H`/`ESC O F`), so inside
  tmux or screen — whose terminfo sends `ESC [ 1 ~` and `ESC [ 4 ~` — and
  in rxvt, which sends `ESC [ 7 ~` and `ESC [ 8 ~`, the keys did nothing
  while the hint line offered them; the searchable fzf picker answered the
  same keys in the same terminal, because it parses them itself. The menu
  now reads the whole tail of an escape sequence — a letter, or digits
  ended by `~` — and every spelling of Home and End jumps to the first or
  last row, so the hint line's keys work in any terminal; a termination
  signal that arrives mid-sequence ends the menu with its own exit status
  instead of being read as part of the key (#388).
- **`ccmorph inspect` explains masking while it is off, and help names
  masking.** The masking row read `off` with no words, no help page contained
  the word, and no config screen offered the setting, so a person who wanted
  secrets kept out of their prompts could not learn what masking is or how to
  turn it on without opening the guide — the on state explained itself and the
  off state did not. The off row now says what the state means and names the
  switch (`off — secrets reach the endpoint as they are; env.CCMORPH_MASK=1
  sends them as placeholders`); the command catalog's inspect row names
  masking; and the `inspect` and `config` help pages say what masking does,
  the conf line that turns it on, where that file is — the state root the
  machine resolves, so a `CCMORPH_STATE_DIR` or `XDG_CONFIG_HOME` redirect is
  the path the pages name — and the API-key gateway routes it covers (#384).
- **The usage export ends with a summary a person can act on.** `usage-export`
  printed one raw JSON line — long floating-point money, no output folder, no
  next command — and its counts did not add up for a reader, because the turns
  ccusage prices itself went unnamed; `--help` reflowed the description into
  one paragraph, gluing the follow-up ccusage command into the sentence after
  it, while `--output` and `--source` said nothing at all; and a `--since`
  date typed with dashes answered with Python's own parse error (`time data
  '2026-11-10' does not match format '%Y%m%d'`). The export now ends with
  where the files went, every count by a name that adds up (gateway, estimate,
  list, unpriced), money rounded to cents, and the exact ccusage command for
  that folder on its own line, both paths shell-quoted so a folder named with
  spaces does not break the command; the help page keeps its authored lines —
  the ccusage command ready to copy — describes every option, and a `--since`
  that is not exactly eight digits — dashes, an unpadded day, an empty value —
  is told to write it as YYYYMMDD, for example 20261110 (#382).
- **The ccusage report names each block with its profile, at any terminal
  width.** The export named every project folder `ccmorph-<profile>`, and
  ccusage's daily table cuts each label to its head when the terminal is
  narrow: at 110 columns every block read `ccmorph…`, so no profile could be
  told apart — the README's "each profile is one ccusage project" was exactly
  the part the cut ate. The folder, and so the label, is now the profile
  alone, so a cut label keeps the profile as its head. Ownership of a folder
  is no longer read from its name: each one carries a marker file, so a
  folder a live Claude Code or a hand placed in the config dir is still never
  touched — not even when its name is the one a profile would take: the
  export fails before anything is written, naming the folder, so it keeps
  its owner — and a full rerun clears the `ccmorph-<profile>` day files an
  export written before this change left behind (#383).
- **`ccmorph run -i` opens on the profile's saved model.** The launch picker
  offered a bare catalogue and put the cursor on the alphabetically first
  model, so pressing Enter straight away started a different model than the
  profile's default — Haiku on a profile saved as Sonnet — with nothing marking
  the saved one in the list. The picker now opens on the saved model, marked
  as the `Keep` row exactly as `set model -i` marks it, so Enter alone means
  the saved model; a profile with no model saved opens the plain catalogue
  under a title that says so, and keeping the saved model is no longer
  announced as a session-only pick (#377).
- **A word that can never be a profile name gets one reply, from every
  command.** `ccmorph add my-work` said "use alphanumeric/underscore"; `rm`,
  `use`, `inspect` and `login` printed a usage line; `run`, `config`, `get`,
  `set` and `context` exited 2 with "invalid profile name"; `models` said
  "model listing requires an profile"; `doctor` printed a FAIL row; and `probe`
  handed the word to the context probe. A 300-letter name instead reached the
  sign-in menu in `add` and a file path in `rm` and `mv`. Every command now
  answers one line naming the characters a profile name may hold (or that the
  name is too long), plus the profiles that do exist when any, exits 1, and
  stops before touching state. Names are capped
  at 200 characters, and a name left out still gets the usage line (#373).
- **`ccmorph context <profile> <model>` answers the window, not the pin.** The
  read form printed `auto` for a model with no manual override — and a bare
  number once one was set — so a person asking for the limit was told the
  setting's state instead, while `inspect` showed the window the session would
  actually run at. The read now answers that window in tokens and says where it
  came from — set by hand, found by ccmorph, estimated from the model
  catalogue, or left at Claude Code's default — the same count `inspect`
  shows; a `CLAUDE_CODE_MAX_CONTEXT_TOKENS` ceiling set by hand in the
  profile's env, which a launch keeps instead of deriving the window, is
  answered as the count every model runs at, and `inspect`'s window line shows
  that same cap (#372).
- **`ccmorph probe` says what it looked for, in one shape for every profile.**
  A gateway that publishes no size for its models made the command print
  "Nothing discovered." and exit 1, as though the lookup had broken; a model
  with no size runs at Claude Code's 200,000-token default, so the profile
  works. Each profile now gets one group that starts with its name — sizes
  found and saved, sizes already saved, no size published, or a lookup that
  failed — and an unsized model names the models, the free `ccmorph context`
  fix and the paid `--allow-inference` probe. A run that found no sizes at all
  exits 0, since nothing failed; a run that sized something keeps its old
  exit status while a model stays unsized. A failed lookup still exits 1,
  and `--check` still exits 2 on drift. `probe --help` now
  starts with `Usage:`, gives every option one line with its meaning, and no
  line of the report or the page is wider than 80 columns or breaks inside
  a word or a model id (#371).
- **The step that installs cliproxyapi is the machine's own.** The answer to
  More sign-ins in `ccmorph add` said `brew install cliproxyapi` on a machine
  with no Homebrew to run it — while the installer on the same machine points
  at the project page — and so did the refusal when a provider profile cannot
  start and the adapter's own error. Every surface now gives the step the
  installer gives: the brew command where brew is on PATH, the page
  https://github.com/router-for-me/CLIProxyAPI where it is not. A menu row
  that must cut — the More sign-ins row among them, at 80 columns — now ends
  on a whole word instead of inside one (#369).
- **`ccmorph context` no longer warns about a model the route lists.** The set
  form's warning read the discovered table, which stays empty whenever no model
  could be sized, so a model `ccmorph models` listed was warned about exactly
  like a made-up name. The save now asks the route's own listing — the one
  `models` reads, with the id as spelled so a model the map rewrites still
  counts — and only a model that listing does not carry is named, in a warning
  that says the route does not list it and wraps to the terminal's width, so an
  80-column terminal no longer breaks it inside a word. A provider's catalogue
  is not readable with the profile's own credentials, so its probe's record is
  asked instead, as before (#370).
- **The effort setting has one name, and the picker's Extra high names the
  value.** The short help, the config help page, the config menu and the
  setting chooser called the effort setting "reasoning", while `set`, `get`,
  `inspect` and the error messages say effort — a person who learned the word
  from the menu and typed `ccmorph set <profile> reasoning high` met a bare
  usage line that did not say which word was meant. Every surface now says
  effort, that word is answered with "the setting is called effort, not
  reasoning" before the usage line, and the effort picker labels its Extra
  high level "Extra high (xhigh)" so the level chosen in the menu is the word
  the commands accept (#367).
- **The two Kimi sign-ins carry the names the provider list already used.**
  `ccmorph add` offered the browser logins as *Kimi-ai* and *Kimi*, told apart
  only by the domain in their explanations, while the API-key provider list
  called the same two sites *Kimi For Coding (global)* and *Kimi For Coding
  (China)* — and the plain name stood for the less obvious site, kimi.com. The
  sign-in methods, `help add`, the README and the guide now name both services
  the way the provider list does, so the region tells a person with a Kimi
  account which entry is theirs; the row's explanation still names the domain
  (#366).
- **`ccmorph help all` is one list with one ending.** The page was the short
  help printed unchanged and then a second list below it, so the short page's
  footer sat in the middle: a reader who had asked for every command was told
  to run `ccmorph help all`, the where-to-start advice named a profile they
  already had, and the lines about command details and the version never came
  at the end. The full page now shows every command in its groups and ends on
  the details and version lines once, and the where-to-start line appears only
  while no profile exists, so it never points at one the reader has (#365).
- **A gateway with no saved model is asked which one at every launch, and
  every surface now says so.** inspect claimed "— Claude Code chooses" for the
  one profile kind that is false for; the launch picker answered and said
  nothing about the next launch; run's help tied the model question to -i
  alone; and add ended without a word about models. inspect now says ccmorph
  asks which model at each launch, the picker prints the command that keeps
  the choice (`ccmorph set <profile> model <id>`) right after a pick, run's
  help says a plain run asks too, and add names the question and the command
  that ends it (#360).
- **A session closed before its first message no longer ends with a resume
  command that fails.** The command named an id with no saved conversation, so
  it ended with Claude Code's "No conversation found" and printed itself again.
  The launcher now prints the line only when the session's transcript holds a
  conversation; a session with a message keeps it, and a resume of an id that
  does not exist ends with the error alone (#359).
- **A saved effort is the effort the session starts at.** `ccmorph set
  <profile> effort xhigh` saved the level and `ccmorph inspect` confirmed it,
  but Claude Code ignored the profile's `effortLevel` setting for models it
  knows — every claude-* model — and opened at its own default, so the level
  took effect only when it was typed: `ccmorph run <profile> --effort xhigh`.
  A launch that opens a new conversation now carries the saved level on
  claude's argv as `--effort`: the per-model override for the model the session
  runs at — the one you typed, or the saved default — ahead of the profile-wide
  default, the same precedence Claude Code itself applies. An effort typed on
  the command line still decides; a resume, and a hop, still runs at the effort
  of the conversation it continues (#356).

## v0.5.8 — 2026-11-10

### Added

- **A session that ends names the command that resumes it on its profile.**
  Claude Code's own exit line suggests a bare `claude --resume <id>`, which
  opens the default config folder — first-run screens, another account —
  instead of the profile the session ran on. A `SessionEnd` hook in ccmorph's
  plugin records the ended session's id, and the launcher prints
  `ccmorph run <profile> --resume <id>` right after Claude Code's line; after
  a hop the line names the profile the session ended on. A `--print` or
  background run records nothing, so captured output stays clean (#285).
- **A running session names its profile.** Every launch now gives the session a
  status line reading `profile: <name>`, which Claude Code renders on its own,
  and a hop changes it with the profile it resumes on. A `statusLine` of your
  own, wherever you set it, still wins and is never touched; the session then
  opens with a `ccmorph profile: <name>` message at every start and resume
  instead, and deleting the status line opts out of both for good.
  `ccmorph profile` — or `/ccmorph:profile` in the Claude Code prompt — prints
  the name from inside the session. The README demo is re-recorded to show
  these real surfaces instead of labels its stand-in invented (#275).
- **Tab completes ccmorph in zsh.** After `ccmorph`, Tab offers every command
  `ccmorph help all` lists; after `run`, `use`, `rm`, `mv`, `config`, `doctor`,
  `inspect`, `quota`, `set`, `get`, `models`, `login`, `cred`, `hop`, `probe`
  and `context`, it offers the profile names from the state directory. The
  completion is one zsh file, so a Tab starts no process. Clone and one-liner
  installs put it in `~/.config/ccmorph/share/zsh/site-functions`; stock zsh
  does not search that directory, so the installer prints the one `fpath=` line
  to add above `compinit` (quoted when the path has a space), and never writes
  a startup file. A Homebrew install links it into
  `$(brew --prefix)/share/zsh/site-functions`, already on `fpath` through
  `brew shellenv`; `ccmorph doctor` prints the line wherever zsh still does
  not find it (#281).

### Fixed

- **A routed model compacts inside its own window.** Claude Code gives a
  non-Claude model one ceiling, `CLAUDE_CODE_MAX_CONTEXT_TOKENS`, and ccmorph set
  it to the largest window the route serves. Your `autoCompactWindow` and
  `CLAUDE_AUTOCOMPACT_PCT_OVERRIDE` then applied to that number, so a 114,000-token
  model on a route with a 1,048,576-token sibling was told it had 470,000 and
  never compacted. The ceiling is now the launched model's own window, so one cap
  and one percentage give every model its own trigger. A mid-session switch to a
  larger model runs capped at the launched window; launch on the larger model to
  use all of it.
- **A profile not yet launched is ready, not broken.** The guide says a
  profile handed over by a colleague is copied in and works at once, yet
  `ccmorph doctor` failed it — `profile home: missing` — for the one state
  every copied-in or hand-written profile is in before its first run, a state
  the launch itself fixes by making the folder. The missing home is now a
  note naming that first launch, and the verdict is ready with exit status 0;
  only a path the launch cannot take — a file at the home or where the state
  keeps its profiles, or a path that cannot be read — still fails, naming the
  blocker and what clears it (#291).

- **A missing Claude Code gets one answer, and doctor's verdict names the
  fix.** With `claude` off the PATH, `ccmorph run` printed the shell's
  `claude: command not found`, doctor ended with `fix claude executable (see
  above)`, and only the installer linked Claude Code's setup page. Run, doctor
  and the installer now print one sentence with that link, and run shows the
  PATH it searched. Doctor's `not ready` line now names the command or step
  that fixes the first failed check, for every check, instead of pointing at
  the lines above (#282).
- **A budget bar never reads unpriced turns as free.** A profile with
  `monthly_budget_usd` showed its month's spend share as a bar; when every
  turn that month was unpriced the bar read `0%` — the same picture as a
  month with no spend at all, even though turns were served. The bar now
  stays empty and says `cost unknown` in place of the percent, the
  distinction the money line already makes; a profile with priced turns
  keeps its bar (#301).

- **A route through a provider profile runs on that profile's one shared
  bridge.** `ccmorph _route_env` — the seam `ccmorph probe` and the Remote
  Control addon dial a provider through — started a private bridge beside the
  shared one a session runs, and two bridges on one auth directory spend the
  same single-use refresh token twice, signing the profile out. The route now
  joins the shared bridge, starting it only when none runs; a holder process
  owns the route's use of it until `ccmorph _route_stop` retires the route, so
  neither the last session out nor a sibling route's retirement stops the
  bridge under a live route, a hold that cannot land refuses the route
  outright, and retiring a route whose bridge was replaced preserves the
  replacement's record (#300).

- **The hop help page no longer tells you to exit Claude.** The switch happens
  at once — hop itself ends the session and the relay resumes the conversation
  on the new profile — so following the page's instruction ended the freshly
  switched session. The page now says no exit is needed, shows both the
  `/ccmorph:hop` and `! ccmorph hop` forms, and `ccmorph --help` lists hop with
  how to use it inside a session (#289).

- **A private profile says what it does to the conversation.** `private=1`
  ran from a throwaway view whose transcripts were deleted at exit, yet no
  ccmorph view said so: `list`, `inspect` and `doctor` mark the profile and
  name the deleted history, a session's end reports that the conversation
  was deleted instead of leaving Claude Code's resume line pointing at one
  that no longer exists, and a hop away is refused before the session ends —
  the conversation cannot follow a switch, in words that name the option
  (#292).

- **A usage hook survives a `brew upgrade`.** A launch wrote its Stop,
  SessionStart and SessionEnd hook with the full path of the ccmorph-core
  running it — under Homebrew the versioned
  `Cellar/ccmorph/<version>/libexec/libexec`, which an upgrade moves and a
  cleanup deletes, so every session that lived across an upgrade errored on
  each hook event. The hook now names brew's stable `opt/ccmorph` path, which
  brew re-points at every upgrade, and a launch that finds a hook naming an
  older version's dead Cellar path re-points it to the same stable path. A
  clone or one-line install keeps naming the binary that wrote it (#287).

- **A pasted credential is cleaned at its prompt.** A key or token pasted from
  a password manager or a chat arrived wrapped in quotes or padding
  whitespace and was stored that way — and a key with a trailing space was
  refused only after the Base URL question, in config-file words. The key and
  token prompts now strip surrounding whitespace and one layer of matching
  quotes, and a value with whitespace inside it is named at the prompt itself
  and asked for again (#254).
- **An API key is checked with its endpoint in the add's own step.** A made-up
  key was saved as `Added` and discovered only at first launch (401) or by a
  later `doctor`. `ccmorph add` now asks the endpoint the same listing question
  `doctor` asks: an accepted key is said so, a refused one is reported and
  asked for again before anything is saved, and an endpoint that does not
  answer is said so and the profile saved (#254).
- **A Claude token is judged before it is saved, and doctor reports the
  verdict.** A plainly malformed paste was saved as `Added`, and `doctor`
  called the profile ready because it never asked. `ccmorph add` now refuses
  a paste without a token's shape at the prompt, and offers a shaped one to
  Anthropic — Bearer-only, like the launch that will spend it — reporting a
  refusal and asking for the token again before anything is saved.
  `ccmorph doctor <profile>` asks the same question for a token profile, so
  `ready` means the token was accepted, and an unanswered check says it was
  not checked (#254).
- **The usage export ships with every install.** The README's export step ran
  `scripts/usage-export`, a file only a source checkout has — a Homebrew or
  one-liner install died on the first token. The exporter now lives at
  `share/usage-export`, the tree every delivery path already copies, and the
  README names each route's path: `~/.config/ccmorph/share/usage-export` for a
  clone or one-liner install, the Homebrew prefix for a brew install;
  `scripts/usage-export` stays in a checkout as a launcher for it. A fresh
  install now passes a check that every command the README names — in a block
  or inline — is found for real on a reader's PATH (the fresh install, then
  `/usr/bin` and `/bin`; `brew` also in Homebrew's own prefix), or is spelled
  from the checkout. The README no longer prints a `ccusage` command, since no
  install route provides ccusage; it says how to point ccusage at the export
  (#261).

- **The installer's translator note speaks plainly, and its Next line waits for
  the new terminal.** The cliproxyapi note was written for people who already
  had a gateway profile: `adapter=true`, "OpenAI-shaped" — words a first
  install has never seen, sounding like an error for an optional tool. It now
  says in two plain sentences what the tool is for (using non-Anthropic models
  — gpt, kimi, glm, qwen — from a gateway with Claude Code) and that nothing
  else needs it. And when the install folder is off the `PATH`, the
  `Next: ccmorph add <name>` line stood bare beside a Check line that carried
  the full path, so typing it in the same terminal failed with "command not
  found"; it keeps its bare spelling but is now shown after a line that says to
  run it in the new terminal the `PATH` warning asked for (#273).

- **`ccmorph-rc` with no Claude account profile says how to create one.**
  It told the reader to pass `--as <profile>` in the same breath as reporting that
  none exist — advice that cannot be followed. It now says Remote Control signs the
  session in with a Claude account profile, and names `ccmorph add <name>`
  (choose "Claude account") as the command that creates it (#276).

### Changed

- Three tiny helpers every package had hand-written — a slice-contains, the
  state-directory path and the driver-script path — have one definition each
  now: `slices.Contains` from the standard library, and `paths.StateDir` and
  `paths.Script` for the two durable path contracts (where usage rows live,
  where the driver script lives), so the copies cannot drift apart. No
  behaviour changes (#303).

- Every screen names a profile kind the same way — Claude account, Claude token,
  API key, or the provider's own name — and the gateway address is called its
  endpoint everywhere. `ccmorph help add` names provider logins only when a
  provider bridge is installed (#265).

### Docs

- **The Remote Control add-on page opens with its requirements and install routes.**
  The page began with `addons/remote-control/install.sh`, a path that exists only
  inside a source checkout, although the main README installs ccmorph three ways —
  and neither Homebrew nor the one-line installer puts an `addons` folder on disk.
  The page now says who it is for, what it requires (macOS, Python 3.8+, mitmproxy,
  a Claude account profile and an endpoint profile), and plainly that the add-on
  runs from a clone, with those commands. Its examples spell the route argument as
  `<route-profile>` — `gateway` there was the operator's profile name, and read as a
  subcommand (#276).

- **`ccmorph add` says which browser logins exist.** Every browser-login row
  names the product or plan it signs in to — kimi.ai and kimi.com are told
  apart — and without cliproxyapi the menu ends with a *More sign-ins* row
  that names the six logins and the install step, saving nothing. The README
  and guide list the `provider` profile type and the program it needs (#283).

## v0.5.7 — 2026-11-08

### Fixed

- **Two sessions of one Codex profile no longer sign it out.** Each
  `ccmorph run` of a provider profile started its own cliproxyapi on the same
  sign-in files. OpenAI refresh tokens work once, and cliproxyapi joins
  concurrent refreshes only inside one process, so two sessions could send the
  same refresh token; the second got `refresh_token_reused` and the profile
  needed `ccmorph login` again. Sessions of one provider profile now share one
  bridge, and the last session to exit stops it (#250).

## v0.5.6 — 2026-11-08

### Changed

- **Usage rows are sharded by day.** Each receipt is written to
  `usage/<YYYY-MM-DD>/`, the day folder of its UTC stamp, so a reader with a
  time window opens only the folders its window touches instead of stating
  every row ever written. The report, the quota spend and the export read the
  day folders in their window beside any rows still flat at the top level (a
  report with a task verdict in its window reads every folder, because a
  task's cost is whole-task), and the report moves those flat rows into their
  day folders once, after reading its window — a row younger than an hour
  stays flat for the writer an upgrade may still have running. Before and
  after the move it prints the same totals.

### Fixed

- **A provider's first launch after sign-in shows its models.** A fresh
  Antigravity login answers `/v1/models` with an empty list while it registers
  its models, and the bridge counted that as ready, so `/model` kept Claude
  Code's own Fable and Opus rows and no context window was sized. The bridge is
  now ready only once its listing names a model.
- **Remote Control keeps the account signed in.** The supervisor refreshes the
  account login before it expires, and also checks hosts an earlier supervisor
  started for a lost login, so route sessions stop asking to sign in again.
- **A gateway turn with no billed cost is priced at the model's list price.**
  A gateway that bills nothing for some models (llmgate's OpenAI models) no
  longer shows them at $0.
- **`ccmorph doctor` ends with a verdict.** The last line says whether the
  profile is ready to run or which lines to fix, instead of leaving a reader to
  guess whether a `SKIP` meant fine or broken. An API key on Anthropic's own
  endpoint is now checked like a gateway's, and a rejected key is reported with
  the command that replaces it (`ccmorph config <name>`). The internal
  generated-state line is gone, and a running adapter's processes and ports
  appear only with `ccmorph doctor --verbose`.

## v0.5.5 — 2026-11-08

### Fixed

- **A Remote Control host that lost its login is restarted, not left serving
  errors.** Claude Code reads the account token when it starts, and a
  long-running `ccmorph-rc-hosts` host could keep one the keychain had rotated
  away: every session it spawned then answered with a login error while the
  account profile stayed logged in, and only restarting that folder's host fixed
  it (#239). The supervisor now reads that failure from the host's log and its
  sessions' debug logs, checks the account login still reads valid, and restarts
  that folder's host at its next recovery check — at most once per ten minutes,
  logging `<folder>: sessions lost their login` each time. The folder's
  `rc-host.json` row and each session's id are unchanged, so the sessions come
  back as themselves.
- **Unpriced use is not free, and an unused profile says so.** `ccmorph quota`
  read only the cost fields of a profile's receipts, so a profile whose model
  had no price showed `today $0.00 · month $0.00` — the same line as a profile
  never launched. A profile whose turns all carried no cost now shows the turns
  and tokens it served this month with `cost unknown`; a profile with some priced
  turns adds a line saying how many had no price; a profile with no receipts this month says
  `not used this month`. `--json` carries the same counts as `today_turns`,
  `month_turns`, `today_tokens`, `month_tokens` and `unpriced_turns`.
- **Nothing of a Remote Control session reaches another profile.** A launch that
  names a profile inside a Remote Control session also drops the session's CA
  path, thread setting and edge record, and an adapter or provider profile's own
  traffic no longer passes through the session's proxy.

## v0.5.4 — 2026-11-08

### Fixed

- **A named profile is not carried off by Remote Control.** `ccmorph run <profile>`
  started inside a Remote Control session now runs on that profile's own route and
  credential. It inherited the session's loopback proxy, so a request for one
  profile's model reached the session's route instead (a Fable request on a
  subscription profile was served by a gateway's mapped model) and its usage was
  recorded under the session's profile. A launch with no profile still follows the
  session's route, and a loopback proxy outside Remote Control is kept.
- **One response is one usage row, whoever recorded it.** A reply the relaying
  adapter wrote before its transcript line landed is no longer written again by
  the hook — including a reply that lands long after its turn began, and one the
  adapter had to spill under another name because a recycled response id held
  the first. A recycled id no longer swallows a new response's row. The launch's
  hook runs on `SessionStart`, `Stop` and `SessionEnd`; `SessionStart` writes no
  row, it marks where a resumed transcript begins.
- **A user's own hook is never removed.** A hook of the user's that merely
  mentions ccmorph's usage verb (a wrapper command, a redirect) is no longer
  read as ccmorph's and deleted from their layer.

## v0.5.3 — 2026-11-05

### Added

- **Usage rows for every profile.** `sub`, `token` and `provider` launches now
  write the same receipt an `apikey` profile does. A launch changes no network
  path: Claude Code already records each response's model and token counts in
  its transcript, and the launch adds one `Stop` and `SessionEnd` hook that reads the new
  assistant entries and writes one row per response, folding the several
  transcript lines a response spans into it. Remote Control, the
  first-party defaults, nested launches, Bash commands, hooks and MCP servers
  keep the connection they had, and no proxy or certificate is installed. A
  subscription's row carries `estimated_cost` at the models.dev list price,
  never a billed `cost`; the price comes from a snapshot refreshed in the
  background at launch, and the hook never waits on the network. A turn's row
  appears when the turn ends. `usage_route=direct` opts a profile out, and a
  later launch of that profile removes the hook an earlier one installed.

## v0.5.2 — 2026-11-05

### Changed

- **Session history is shared again, safely.** Every profile links
  `projects/`, the paste cache and `history.jsonl` into `~/.claude`, so
  `/resume`, the prompt history and pasted text see every profile's
  sessions. The migration v0.5.0 withdrew now copies instead of renaming —
  a destination-local temp file, fsync, a size-and-hash verify read back
  from the store's own filesystem, and a publish that never overwrites — so
  a store on another filesystem, reached through a link, takes every file.
  A profile with a live session is left unchanged at launch and merges at
  the next idle one; a divergent same-name file is kept beside `projects/`
  and reported; a failed or overtaken merge leaves the profile on its own
  history and the launch still succeeds. Prompt history merges under one
  machine-wide lock and only appends the records the shared file lacks, so
  concurrent merges and concurrent claude appends lose nothing (#177).
  This knowingly departs from INTENT.md promise 3, where one profile's history
  is its own; the disagreement is recorded in `docs/ARCHITECTURE.md` (2026-11-05
  intent note) for the maintainers' decision.

### Fixed

- A dangling link left in the shared store, where a transcript's parent dir
  belongs, no longer stops a profile's history merge on every launch (#184).
- A session carried by `hop` keeps its sidecar transcripts when the source
  profile's history merges; a shared store on an unmounted volume no longer
  fails every launch with `cannot create profile` (the profile runs on its
  own history and the next launch merges); a store without hard links takes
  transcripts; a merge never swaps shared history under a launching or live
  session, and copies never consume a prompt appended mid-merge; prompt
  history shares on a home where claude only runs through ccmorph;
  `ccmorph rm` keeps parked transcripts under a state path holding glob
  characters; and `cleanupPeriodDays` is honoured from the base settings
  alone (#185).

## v0.5.1 — 2026-11-05

### Changed

- **Session history is per profile again.** v0.5.0's shared history is
  withdrawn: on a machine whose `~/.claude/projects` lives on another volume,
  its migration cannot move a profile's transcripts and the launch failed
  (`could not migrate profile-local 'projects'`). A profile keeps its own
  `projects/` as in v0.4.7. Shared history returns once its migration copies
  across volumes (#177).

### Fixed

- Carries everything else v0.5.0 fixed, including `CCMORPH_MASK` no longer
  masking ordinary English words learned from prose (#174).

## v0.5.0 — 2026-11-05 (withdrawn)

### Changed

- **Session history is shared across profiles again.** Every profile links
  `projects/` and `history.jsonl` to `~/.claude`, so `/resume` and the prompt
  history show the sessions of every profile (#173). On first launch each
  profile's own transcripts move into the shared store; a transcript already
  there is never replaced. A profile whose `projects` you linked to your own
  store, such as another disk, keeps that link and nothing on it moves. This
  reverses the per-profile split: `cleanupPeriodDays` now lives once in the
  base settings, so one profile no longer prunes another's history.

### Fixed

- `CCMORPH_MASK` no longer learns ordinary English words from prose such as
  "Password: X to read…" and masks them everywhere; a word that opens a
  sentence is prose, not a password (#174).
- A v0.4.6 launcher's config-store and bridge-stop answer again (#162).
- `gc-stale` reaps the private views a killed session leaves (#166).
- A path or query `@` in an endpoint names no host, whatever follows it (#164).
- Uninstall names the pre-override profiles `CONFIG_DIR` still holds (#165).
- A lone surrogate or invalid UTF-8 in a settings file keeps the file intact (#163).

### Docs

- `INTENT.md` at the repo root states eight checked promises (#161).

## v0.4.7 — 2026-11-04

### Changed

- **Smaller core.** The launcher calls its helpers as plain Go functions instead
  of through a text command layer (#156), and the Python-compatibility JSON
  layer is gone: files are read and written with Go's `encoding/json`, and a
  small ordered reader keeps the key order of files you edit, such as
  `settings.json` (#157). A number in your settings is kept as you wrote it.
- **Faster tests.** Logic tests moved from the zsh and Python suites into Go;
  the Python suite runs in about 34 s instead of 45 s (#158, #159).

## v0.4.6 — 2026-11-03

### Changed

- **Uninstall names what it leaves.** `ccmorph uninstall` (and
  `install.sh --uninstall`) still removes only the command, and now lists the
  state root with its profiles, credentials and session history, the usage
  receipts under `~/.local/state/ccmorph`, and on macOS the login-keychain items
  the confs point at, each with the command that removes it. The state root is
  derived the way the runtime derives it, so a `CCMORPH_STATE_DIR` redirect is
  honoured: the redirected root is the one named, and `~/.config/ccmorph` is
  named as the installed code. Before removing the command it repairs the
  plugin index paths a profile session left in
  `~/.claude/plugins`, so a plugin installed from a profile keeps loading in
  native `claude` once the state root is deleted by hand.
- **Nothing else in `~/.local/bin` is touched.** The installer and uninstall no
  longer delete a `ccrelay` there: that cleanup of the pre-`hop` wrapper was
  unconditional, so a user's own file of that name went with it.
- **`~/.claude` keeps its mode.** Provisioning a profile links the shared layer
  into it and creates the shared directories, but no longer chmods the directory
  itself to 700; its permissions are Claude Code's and the user's.

### Fixed

- With `HOME` unset, a launch reads its settings and session history from the
  account's home directory, never a `.claude` in the current directory; with no
  home known at all it stops and asks for `HOME`.
- A private session starts when `TMPDIR` cannot be written: its throwaway view
  falls back to the state dir's `run/`, the same root the launch env file uses,
  instead of failing with `private view: mkdir …: permission denied`.
- **A gateway URL with an `@` in its path or query never invents an endpoint.**
  The v0.4.5 `<redacted>` promise held only for an `@` with a slash behind it;
  a path ending in `@team` and an `@` inside a query still printed the segment
  as a host that does not exist (`https://team` for
  `https://gw.example.com/v1/@team`). Both now print `<redacted>` (#139).

## v0.4.5 — 2026-11-02

### Changed

- The adapter starts after the model picker again, so a failed picker fails at
  once and Ctrl-C always stops a booting adapter.
- `make gate` runs `go vet` and the Go tests again.

### Fixed

- A resume or hop onto a gateway profile no longer leaves that gateway's whole
  model listing in the environment of Claude Code and its tools.
- Resume and hop checks no longer print raw curl errors, and an internal crash
  keeps the carried model instead of replacing it.
- `ccmorph models` and `doctor` print `<redacted>` instead of a wrong host for a
  gateway URL with an `@` in its path.
- With `HOME` unset, state goes to the account's home directory, never the
  current directory.

## v0.4.4 — 2026-11-02

### Changed

- **The `ccmorph` verbs run without zsh.** The env-key lists live in Go
  (`profile/envkeys.go`), and `ccmorph-core cli main` derives its paths and
  version when no shell hands them over (#130). The adapter's profile read and
  `probe`'s route still go through `lib/ccmorph.sh`, so a host's `local.sh`
  opt-ins keep applying there.
- **Fewer processes per launch.** Most internal verbs run inside the launcher
  instead of a new process each, a profile's conf is parsed directly instead of
  through a text round trip, and `claude --help` is read once per launch (#128).
- **One copy each** of URL redaction (the userinfo-safe one) and of the util conf
  reads; the config store and the keychain migration write through one atomic
  writer, the keychain one now with a unique temp file (#131).

## v0.4.3 — 2026-11-02

### Changed

- **ccmorph is a Go program.** Every verb, the menus and pickers, `doctor`,
  `probe`, help and the whole command dispatch run in `ccmorph-core`; the zsh
  library is now only the `ccmorph` entry point and the env-key lists it hands
  the core (379 lines, from 6,750). Tools that source `lib/ccmorph.sh` keep
  working unchanged (#108–#125).
- **Menus are native Go.** The ↑/↓ menu, fzf search, numbered fallback and
  hidden key input keep their keys and look; Esc and Ctrl-C cancel without
  saving, and the terminal is restored even when a key arrives as the prompt
  opens.
- **`install.sh`** asks with a plain y/N prompt and secures its directories
  through the core.

## v0.4.2 — 2026-10-31

### Changed

- **The launch runs in the Go core.** `ccmorph run` is now `ccmorph-core launch`:
  profile and model resolution, the provider bridge and adapter, settings
  projection, the Claude Code child (TERM and HUP forwarded) and the hop relay
  loop. The zsh library keeps a thin wrapper; conf reading and validation,
  profile setup, the `/v1/models` fetch, the auto-compact budget and doctor's
  route checks moved to Go before it (#86–#106).

- **Provider presets in `ccmorph add`.** An API-key profile now starts by
  choosing a provider: DeepSeek, Kimi, GLM, MiniMax, Qwen, Xiaomi MiMo, StepFun,
  OpenRouter or SiliconFlow (global and China endpoints) fill the official
  Anthropic-compatible base URL and map the opus/sonnet/haiku tiers to the
  vendor's models, so only the key is asked. *Custom endpoint* keeps the old
  base-URL prompt. Presets adapted from cc-switch (MIT).
- **`ccmorph quota` shows API balances.** API-key profiles on DeepSeek, Kimi,
  GLM, OpenRouter, SiliconFlow or StepFun show the account balance under their
  spend (and as `balance` in `--json`), read with a free GET to the provider's
  billing endpoint. The key reaches ccmorph-core on stdin, as a token does, and
  is sent only to that provider's own host.
- **A profile's `.conf` holds only what you write.** The limits `ccmorph probe`
  discovers move out of the one-line `context_discovered=` JSON into an indented
  `profiles/<name>/models.json`, and each `<name>.conf.lock` moves to
  `.locks/<name>.lock`. Existing confs migrate on next use.
- **API keys and tokens live in the macOS login keychain.** On first use each
  profile's `api_key` and `token` are stored under service `ccmorph` and the conf
  keeps `keychain:<name>.<key>`. `rm` deletes the items and `mv` moves them. With
  no login keychain (Linux, CI) the conf stays plain at mode 600, as before.

- **Hop has no manual-exit path left.** `ccmorph hop` refuses with a reason
  when it cannot find the Claude Code process to end, instead of queueing the
  switch and asking you to exit; the relay's "relay file missing" warning, only
  reachable through that path, is gone.
- **`ccmorph quota` is one finished view of every profile** (#80). It groups
  Claude subscriptions, Codex subscriptions, budget accounts and API or gateway
  profiles; each window is a bar with its percent used and local reset time; a
  plan tier comes from the provider's own account data. A rate-limited or
  unreachable read keeps the last good reading with its age instead of a bare
  error, and gateways show today's and this month's billed spend from their
  receipts. `--json` prints the same data for tools such as the model router.
- **Hop is one command.** `ccmorph hop <profile>` now ends the session it runs
  in, so the relay resumes on the new profile without a manual exit. Every
  launch also loads a `/ccmorph:hop <profile>` slash command that does the same.
- **`compat` is now `quirks`.** The package `compat/` is `quirks/` and the
  profile key `env.CCMORPH_COMPAT=off` is `env.CCMORPH_QUIRKS=off`; "quirks" is
  the usual name for per-peer workarounds. There is no alias: a profile still
  setting `CCMORPH_COMPAT` keeps the quirks on, and a custom hooks build imports
  `github.com/akleizor/ccmorph/quirks`.
- **A damaged estimated cost no longer kills the export** (#68). A receipt whose
  `usage.estimated_cost` was damaged after the fact — a number too large for a
  float, a non-numeric value, a negative one — aborted `scripts/usage-export`
  with `invalid billed cost`, where the same damage in `usage.cost` counted the
  row unpriced and the export completed. Every price no writer would store, in
  either field, now counts its row unpriced: never bill a corrupt value, never
  lose the export to it.
- **ARCHITECTURE.md no longer describes `scripts/usage-summary` (#69).** That
  section detailed a private summary command — its flags, its two output files,
  its run report and day schema — but the script was never committed to the
  repo, so a reader following the document found nothing to run. The section now
  describes the two readers that ship, `scripts/usage-export` and
  `ccmorph-core shim report`, and a docs-claims test fails when the document
  names a `scripts/` path the repo does not ship.
- **One tether per adapter instead of one per child** (#29). A gateway session
  re-executed `ccmorph-core tether` once for the `cliproxyapi` child and again
  for a profile's own `CCMORPH_SHIM_HOOKS` build, about 12 MB resident each.
  The adapter's first child now starts one tether and later children join it by
  pid, so a translator plus hooks launch costs one tether process; a SIGKILLed
  adapter still has every child stopped with the same TERM-then-KILL grace, and
  its state directory holding the credential is removed.

## v0.4.1 — 2026-10-30

### Changed

- **v0.4.0 shipped a stray `libexec/gateway-shim`.** An 11 MB arm64 build left
  in the working tree was committed (#61) after #60 dropped its ignore line, so
  the tag, the source tarball and every brew install carried a dead binary.
  `libexec/` now ignores everything but `.gitkeep`, and a layout test fails if
  it tracks anything else.

## v0.4.0 — 2026-10-29

### Added

- **Secret masking** (`env.CCMORPH_MASK=1`). The gateway shim sends API keys,
  tokens, private keys and passwords upstream as stable placeholders and puts the
  real values back in replies, streamed or not; a password-manager command's
  output (`op read`, `security … -w`, …) is masked whole, and
  `env.CCMORPH_MASK_COMMANDS` adds your own. Usage receipts count what each
  request masked.
- **`ccmorph quota [profile]`** shows each subscription's 5-hour and weekly usage
  and reset time from claude.ai's usage endpoint: no inference, nothing billed.

### Changed

- **A computed cost is no longer billed spend** (#51). The shim writes the
  models.dev list price it computes for a provider that bills outside the
  response as `usage.estimated_cost`, never as `usage.cost`, and
  `scripts/usage-export` marks it `costSource: estimate` with its own
  `estimated_usd`/`estimated_rows` totals; `ccmorph-core shim report` prints it on
  its own "estimated spend" line. Gateway-billed totals stay billed only.
- **`ccmorph-core refresh-model-registry` is now `ccmorph-core context-probe`.**
  It finds each model's context window; the shared model registry it was named
  after was folded into each profile's `.conf` long ago. Users type
  `ccmorph probe`, which is unchanged.
- **Breaking: `libexec/gateway-shim` is removed; the shim is `ccmorph-core shim`.**
  One binary now ships per platform. A script that ran `libexec/gateway-shim ...`
  (including `report`, `outcome` and `translator-user-agent`) must run
  `libexec/ccmorph-core shim ...` with the same arguments. An upgrade deletes the
  old file. `CCMORPH_SHIM_HOOKS` is unchanged: it still names your own build.
- `model-window` and `context-probe` now share one Go package, `ctxwindow/`. Both
  subcommands behave exactly as before.

## v0.3.0 — 2026-10-28

The core is Go. `ccmorph-core` replaces the four Python helpers, and `python3` is
no longer needed unless you use the Remote Control add-on.

### Breaking

- **`python3` is no longer a requirement.** Launch, install, `doctor` and the zsh
  library run on zsh and the two Go binaries only. Remote Control
  (`addons/remote-control`) is still Python and still needs `python3` 3.8+.
- **The Python helpers are gone.** `libexec/ccmorph-adapter`, `model-window`,
  `settings-compose` and `refresh-model-registry` are now
  `ccmorph-core adapter|model-window|settings-compose|refresh-model-registry`.
  A script that ran the old paths must call `ccmorph-core <verb>`. `install.sh`
  removes the old copies of the last three on upgrade and keeps
  `ccmorph-adapter` for sessions that still run it (see Fixed).

### Removed

- **The model-router add-on** (#35) moved to its own repository, with the root
  plugin marketplace. Uninstall the plugin from Claude Code if you added it.

### Added

- **`CCMORPH_COMPAT=off`** (#43) turns off every built-in gateway compatibility
  repair in the shim.

### Changed

- **One helper process per native gateway session.** The shim runs inside the
  adapter (#40) instead of beside it, so a native launch holds one process where
  it held two (idle adapter 33 MB to 13.5 MB).
- **Go ports of all four helpers** (#37 adapter, #38 settings-compose,
  model-window, refresh-model-registry) with the same flags, output and exit
  codes. Known differences: OS error wording, unknown classification-cache keys
  are dropped, an empty `CCMORPH_MODEL_MAP=` is `{}` (the Python crashed).
- **The test suite runs against the Go binaries only.** The
  `CCMORPH_TEST_ADAPTER` and `CCMORPH_TEST_HELPERS` switches are removed; Python
  white-box tests that imported the helpers are replaced by Go unit tests.

### Fixed

- **An upgrade no longer deletes `libexec/ccmorph-adapter` under sessions that
  still run it** (#52). A session launched before the Go port names that path in
  its route spec for a mid-session `/model`; deleting it broke the switch with a
  message about gateway availability that named neither the update nor the
  restart. The old copy now stays beside the binary (nothing calls it; it costs
  only disk), and when a session's adapter is missing from disk the refusal
  names the update and the restart.
- **cliproxyapi 8.0.34 and newer is no longer given `cloak: never`** (#42). From
  8.0.34 it strips Claude Code's billing header, identity prompt and
  `metadata.user_id` and rewrites the User-Agent; the adapter now writes it only
  when `cliproxyapi -h` reports an older version. The other translator
  workarounds were re-verified on 8.0.45.
- **The first turn of a session waits for the price table** (#39) instead of
  racing it.

## v0.2.0 — 2026-10-28

### Added

- **Homebrew.** `brew install akleizor/tap/ccmorph` installs a prebuilt bottle on
  Apple silicon (newest macOS) and Linux x86_64, and builds from source with Go
  elsewhere. `ccmorph update` and `ccmorph uninstall` on a brew install
  name the `brew upgrade` / `brew uninstall` command instead of running the
  installer. Profiles stay in `~/.config/ccmorph` either way.
- **model-router add-on** (#32): `addons/router`, installable as a Claude Code
  plugin from this repository's marketplace. Removed again in v0.3.0.

### Changed

- **`gateway-shim` is a Go binary.** Same flags, wire bytes, usage rows and
  `report`/`outcome` subcommands. Under a long session's multi-MB requests it
  holds about 32 MB instead of about 134 MB. Releases ship it prebuilt for macOS
  and Linux (arm64, amd64); a clone builds it with `make shim` (needs Go).
- **Gateway compatibility is built into the shim (`compat/`).** A dangling
  `tool_reference` becomes text automatically (the
  `CCMORPH_REPAIR_TOOL_REFERENCES` switch is gone), a `400` on a message request
  with `thinking` blocks is resent once without them, and two new profile keys
  exist: `CCMORPH_AFFINITY_HEADER` (session id in a header) and
  `CCMORPH_USER_AGENT` (a template with `{version}`).
- **Breaking: request hooks are a Go build, not a Python module.**
  `CCMORPH_SHIM_HOOKS` now names an executable built from a Go `main` around
  `compat.FromEnv()` and `shim.Main`, and the adapter runs it in place of the
  stock shim; it is only for behaviour the built-in compatibility does not cover.
  A Python hooks file no longer loads; the launch stops and names it.

## v0.1.0 — 2026-10-27

First public release as ccmorph. It is beta: commands and settings may still change before 1.0.

### Added

- **Usage rows carry task and attempt.** A launch through the adapter with
  `CCMORPH_TASK` (plus optional `CCMORPH_ATTEMPT`) tags every usage row;
  the shim never changes the requested model. `gateway-shim outcome <task> <result>`
  records how a task ended. See "The usage sidecar" in docs/ARCHITECTURE.md.
- **One-line install.** `sh -c "$(curl -fsSL https://github.com/akleizor/ccmorph/releases/latest/download/install.sh)"`
  downloads the latest release and runs its installer; no clone is needed.
  `CCMORPH_REF` opts into the GitHub archive of a branch or tag (`CCMORPH_REF=main`
  for unreleased code) and `CCMORPH_INSTALL_URL` replaces the whole tarball URL.
  `curl ... | sh` works too but has no terminal, so it declines the optional
  installs. The clone form still works. `make release` writes the stable-name
  `dist/ccmorph.tar.gz` the default URL downloads, to attach to the release.
- **`ccmorph doctor` reports the environment before any profile exists.** With no
  profile it shows the version, `zsh`, `python3`, `claude`, `fzf`, `cliproxyapi`
  and whether `ccmorph` is on `PATH`, read-only, and fails only for a missing or
  too-old required tool.
- **`ccmorph update` and `ccmorph uninstall`.** The installer now ships beside the
  library, so an install updates itself with `ccmorph update [ref]` (the latest
  release, or a branch or tag) and removes its command with `ccmorph uninstall`;
  profiles, credentials and `local.sh` are kept. A git checkout is refused by
  `update` and updated with git.

### Changed

- **The repository root is the launch surface.** `ARCHITECTURE.md` and
  `INTENT.md` moved to `docs/`, `SECURITY.md` and `REVIEW.md` to `.github/`
  (GitHub serves both from there), `CLAUDE.md` to `.claude/` and the `.example`
  templates to `share/`, where the installer reads them; installed paths are
  unchanged, and every link follows the move. `AGENTS.md` keeps the Hive
  contract and points to the new `.github/CONTRIBUTING.md` for verification
  and commit style, and `.git-worktree-policy` (lane tooling, read by nothing
  here) is gone.
- **The installer names what is missing for any package manager.** `zsh` and
  `python3` get the exact command for the first of `brew`, `apt-get`, `dnf`, `apk`,
  `pacman` or `zypper` found, and `claude` gets its setup page; none of the three
  is installed for you. `fzf` is offered through the same manager and still asks
  first. Windows shells (Git Bash, MSYS, Cygwin) are refused with a pointer to WSL.
- **The PATH hint and the closing report fit your shell and the run.** When
  `~/.local/bin` is off `PATH` the installer names the file and line for your
  login shell (`~/.zshrc`, `~/.bashrc` or `~/.bash_profile`, or fish's
  `config.fish` with `fish_add_path`) and still edits nothing. Every run ends with
  `Check:  ccmorph doctor`, and a fresh install adds `Next:   ccmorph add <name>`.
- **The first profile you add becomes the default.** Before, only a subscription
  profile did, so `ccmorph run` failed after adding any other kind until you
  learned `ccmorph use`. An existing default is never changed, and `ccmorph run`
  with no profiles now says to run `ccmorph add <name>`.
- **BREAKING: the project is named ccmorph.** The command, the modules, the
  environment variables (`CCMORPH_*`), the install path (`~/.config/ccmorph`),
  the LaunchAgent labels and the repository moved with it. No old name is read
  and no alias is kept: install the new name, and a profile directory under the
  old path is left where it is.
- **BREAKING: repo and install layout.** `bin/ccmorph` (command), `lib/` (`ccmorph.sh` and
  the modules), `libexec/` (internal executables) and `share/` (data), in the repo and under
  `~/.config/ccmorph` alike. `CCMORPH_LIB_DIR` now names `lib/`. The internal shell prefix
  is now `_ccm_`, so dispatch runs `source lib/ccmorph.sh && _ccm_launch -a`. Re-run
  `./install.sh`; no old path is read.
- **Spend per profile through ccusage.** `scripts/usage-export` writes one
  ccusage project per profile, keeps the gateway's billed cost on every turn
  that has one, and leaves the rest for ccusage to price at list price, so a
  gateway that bills nothing (or a translated route that drops the cost) no
  longer reads as unpriced. The private rate table is gone, days follow the
  local time zone, and the exporter ships in the public tree.

- **Session history is per profile.** Each profile keeps its own `projects/`,
  as a plain Claude Code config dir does, so `/resume` lists only that
  profile's sessions. `ccmorph hop` and `--resume <id>` link in the one
  session they continue, from any profile or native `~/.claude/projects`, and
  Claude Code appends through the link. The shared-history link is removed at
  the next launch (its target, the native history, is untouched), and
  `ccmorph rm` moves a profile's history into native history instead of
  deleting it.

- **A launch pays for fewer python3 starts: the hazard warning and the settings
  generation each ride a run the launch already makes (#433).** The warning's rows
  and its wording each took a start of their own; both now come back as one
  `hazard` record from the interpreter that already answers the launch's read-only
  questions. And the store composes the settings inside the interpreter that reads
  the profile's conf, rather than starting settings-compose from one of its own.
  A launch with a model starts 6 python3 interpreters instead of 8, one without a
  model 5 instead of 7, a token launch 4 instead of 6, and a launch whose route
  trips the warning 7 instead of 10. What the warning says is unchanged, byte for
  byte, in both the plain and the withholding wording, and a route with no hazard
  pays nothing for a record it does not get. `_ccm_switch_hazard_warn` still
  speaks for a launch that gets no record.
- **The launch's window facts come from one interpreter run.** `_ccm_launch_window`
  returns the launched model's published window (with its unprobed fallback), the
  send-id, the route ceiling and the saved `autoCompactWindow` budget in a single
  python3 start, replacing the helper runs that each computed one of them. The
  launcher also no longer re-reads the seeded model from the config store: the
  seed already froze that choice into the launch's model default. A launch with a
  model starts 8 python3 interpreters instead of 11, one without a model 7
  instead of 9.
- **ccmorph.sh loads its code from modules beside it** (`ccmorph-*.zsh`, map in docs/ARCHITECTURE.md "Code layout"). The installer ships them; behaviour is unchanged.
- **Identifier handling is a per-profile opt-in; the shim is schema-neutral by
  default.** It no longer removes `metadata` or the session and `X-Stainless-*` headers
  from every request. `env.CCMORPH_RANDOM_DEVICE_ID=1` swaps the `device_id` in
  `metadata.user_id` for a random per-session value (session id untouched).
  Add the key to a profile's `.conf` where wanted (see "Identifier handling" in
  docs/guide.md).
- **Gateway-specific rewrites left the core shim for a request-hooks module
  (issue #438).** The core shim now forwards the `User-Agent` exactly as the
  client sent it; the rewrites that exist only because one gateway misbehaves —
  the `User-Agent` restatement, dangling tool-reference repair and the
  session-affinity header — are served by a module a profile opts into with
  `env.CCMORPH_SHIM_HOOKS=<file>`, and the adapter ferries the profile's other
  `CCMORPH_*` keys to it. A profile pointing at a missing module fails the
  launch loudly. ccmorph's own quirks module ships outside the public
  snapshot, so a release names no gateway; the `--repair-tool-references` and
  `--affinity-header` shim flags are gone with it.
- **What the shim changes in an outbound request is now written down.** By
  default only transport plumbing: internal tag (`x-ccmorph-*`) and hop-by-hop
  headers are dropped, identity encoding is forced, and inbound-token
  launches replace authentication headers. `metadata`, client identifier
  headers and the `User-Agent` are preserved; identifier changes are the
  per-profile opt-in above, and any body or header rewrite is the profile's
  hooks module's doing. Model resolution and explicit model maps can change
  the requested model. This is identifier preservation, not whole-request
  pass-through.
- **A launch takes its tuning from your shell, and its backend only from the profile.**
  `MAX_THINKING_TOKENS`, `CLAUDE_CODE_SIMPLE` and
  `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC` now reach Claude Code from the shell
  when the profile does not set them (a profile's own value still wins, and a
  nested launch never inherits an outer session's, including the
  `CLAUDE_CODE_SIMPLE` that `claude --bare` sets, detected by
  `CLAUDE_CODE_CHILD_SESSION=1`, not `CLAUDECODE`, which every Claude Code shell has). Backend and credential
  variables (`CLAUDE_CODE_OAUTH_TOKEN`, `CLAUDE_CODE_OAUTH_REFRESH_TOKEN`,
  `ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN`, `ANTHROPIC_BASE_URL`,
  `ANTHROPIC_UNIX_SOCKET`, `ANTHROPIC_CUSTOM_HEADERS`,
  `CLAUDE_CODE_USE_BEDROCK/VERTEX/FOUNDRY/GATEWAY/MANTLE/ANTHROPIC_AWS/ANTHROPIC_GOOGLE_CLOUD`,
  `AWS_BEARER_TOKEN_BEDROCK`, `ANTHROPIC_AWS_API_KEY`, `ANTHROPIC_FOUNDRY_API_KEY`,
  `ANTHROPIC_FOUNDRY_AUTH_TOKEN`, `ANTHROPIC_AWS_BASE_URL`, `ANTHROPIC_BEDROCK_BASE_URL`,
  `ANTHROPIC_BEDROCK_MANTLE_BASE_URL`, `ANTHROPIC_VERTEX_BASE_URL`, `CLAUDE_CODE_API_BASE_URL`,
  `ANTHROPIC_ORGANIZATION_ID`, `ANTHROPIC_WORKSPACE_ID`, `ANTHROPIC_PROFILE`,
  `ANTHROPIC_FEDERATION_RULE_ID`, `CLAUDE_CODE_ACCOUNT_UUID`, `CLAUDE_CODE_ORGANIZATION_UUID`,
  `CLAUDE_CODE_API_KEY_FILE_DESCRIPTOR`, `CLAUDE_CODE_GATEWAY_TOKEN_FILE_DESCRIPTOR`,
  `CLAUDE_CODE_SESSION_ACCESS_TOKEN`, `CLAUDE_CODE_OAUTH_TOKEN_FILE_DESCRIPTOR`,
  `ANTHROPIC_FOUNDRY_BASE_URL`, `ANTHROPIC_GOOGLE_CLOUD_BASE_URL`, `ANTHROPIC_IDENTITY_TOKEN`,
  `ANTHROPIC_IDENTITY_TOKEN_FILE`) from the shell no longer reach a launch; the Remote Control add-on reads the same
  list from ccmorph.
- **A gateway profile needs only its base URL and key.** Every adapter launch now
  also hides the server-side advisor tool and exposes `/effort`, as it already
  kept Claude's prompt prefix stable for caching. These were per-profile `env.`
  lines that a second machine never got; a profile's own value still wins.
- **The prompt-cache mask is one rule for every model.** It no longer names
  `claude-*`: Claude Code only grants the mid-conversation system turn to ids in
  its own catalogue, so other models already ran this way and are unchanged.
- **A profile `.conf` has a template and a fixed layout.** `profile.conf.example`
  ships with the library as the documented key list for the profile's type,
  installed beside `local.sh.example`. Every writer now emits the
  same five sections in the same order — connection, model choice, behaviour,
  context, machine-written state — owned by `CONF_SECTIONS` in `model-window`, so a
  file edited by hand comes out tidy the next time ccmorph saves it. A comment
  block stays with the key line below it, and a line the layout does not know keeps
  its place after the known ones.
- **Arguments pass through untouched.** `ccmorph run <profile> [arguments]` no
  longer inserts `--settings` or `--model`, so every Claude Code subcommand —
  including `remote-control`, which refuses `--settings` — works through ccmorph,
  and no list of subcommands is needed. The launch model travels as
  `ANTHROPIC_MODEL`; endpoint and credential stay in the process environment.
- **Profiles get a generated `settings.json`.** It is written from
  `~/.claude/settings.json`, the profile's new `settings.profile.json` layer and the
  saved model defaults, so a plain `claude` run or a Remote Control session with the
  profile's `CLAUDE_CONFIG_DIR` sees the same configuration as a ccmorph launch.
  Edits Claude Code makes to `settings.json` are carried into the layer before each
  rewrite; the previous file is kept in `backups/`. The first launch adopts the old
  `settings.json` as the layer. The temporary `launch-settings.*` file is gone.
- **An explicit `--model` is no longer rewritten** to its `[1m]` id on a 1M route;
  ccmorph names the id instead. Models ccmorph chooses still launch with it.

### Fixed

- **The gateway shim starts without a reverse DNS lookup.** Python's HTTP server
  resolves its own bind address with `getfqdn`, and on macOS that lookup of
  127.0.0.1 can stall for tens of seconds before the shim reports ready, which
  delays every adapter launch behind it. The shim binds loopback only and now
  skips the lookup.
- **`--config=PATH` names a config, and a missing or flag-like value is refused.**
  The supervisor matched only the exact string `--config`, so the equals spelling
  used across ccmorph's other CLIs named nothing and the default
  `$CCMORPH_STATE_DIR/rc-hosts` was watched instead, while `--config --verbose`
  watched a file called `--verbose`. Both spellings now read the path, and a
  missing or flag-like value in either is a usage error on stderr naming the
  problem, exit 2, before any watching starts (issue #417). The LaunchAgent
  passes no arguments, so an installed supervisor is unchanged.
- **A fresh Remote Control install starts its hosts.** The supervisor's shared
  edge sits in the bridge dir under the state root, and `Host.start()` checked
  for that folder before anything created it — the log dir's own `mkdir` sits
  past that early return — so on a first install the edge backed off forever
  and, every folder host gated on edge readiness, nothing ever started
  (issue #419). The edge now creates the bridge dir before the check.
- **A turn no longer overwrites another turn's usage row.** When a turn's primary
  and spill names both hold other turns' rows, it moves to a further spill name
  instead of replacing one, and drops its own row only when all of them are
  taken. See "The usage sidecar" in docs/ARCHITECTURE.md.
- **The no-hardlink claim no longer drops a racing turn's usage row.** Where a
  filesystem has no hardlinks, claiming a row's name fell back to a
  check-then-replace, so two writers racing on one response id could both see
  the name free and the second replace clobbered the first turn's row — a row
  the displaced turn only recovered at its next usage update, which a cancelled
  stream or a killed process never writes. The claim is now an exclusive create,
  atomic like the hardlink, so the loser lands in its spill on that first write
  (issue #444). See "The usage sidecar" in docs/ARCHITECTURE.md.
- **Task tags no longer drop the user's own request headers.** A tagged launch
  sets `ANTHROPIC_CUSTOM_HEADERS` for its `x-ccmorph-task`/`-attempt` lines, and
  the generated settings strip that key (the process environment must win), which
  silently removed any `env.ANTHROPIC_CUSTOM_HEADERS` the user's own settings
  layers carry — a tenant id, say — for exactly the launches carrying a tag. The
  one diagnostics interpreter that already answers the launch's settings-layer
  questions now also brings that composed value back, and the launcher sends the
  user's lines in front of the tags; an untagged launch is unchanged, and the
  launch path starts no interpreter it did not start before.

- **A launch on a mapped alias keeps its model.** The session's `availableModels` is
  rebuilt from the endpoint's catalogue, and a `model_map` alias is never in it — the
  shim is what turns the alias into a model. So a hop, or any `--model <alias>`, was
  relaunched on a model the generated list did not carry, and a launch model outside
  that list is not refused but silently remapped onto Claude Code's own catalogue. The
  projection now keeps a launch model that is a `model_map` key whose target the
  profile does not exclude, and an id that is neither a served row nor a map key
  stays out exactly as before. A pinned family alias no longer subsumes it either,
  since `sonnet` resolves to the route's own newest sonnet while the map names
  another model. An unreachable endpoint still rebuilds nothing beyond the ids the
  profile excludes.

- **A Remote Control host config line whose folder path cannot be resolved is skipped,
  not fatal.** `resolve()` raised for a path it cannot canonicalise (a symlink loop, an
  embedded NUL byte) — out of `parse()` at every config reload and out of
  `session_entries()`/`archived_set()` at every idle check, so launchd restarted the
  supervisor into the same crash and every host restarted with it. Such a line is now
  refused with a log line, like a valueless pin. `ccmorph-rc-hosts --config` with no
  path prints usage instead of raising `IndexError`.

- **A model map is keyed by the model ID the gateway sees.** The `[1m]` window marker
  is ccmorph's own tag, stripped from the map's lookup key and from the model handed
  to adapter preparation, so a map entry keyed with it named nothing: a native client's
  `claude-sonnet-5-5[1m]` picker row reaches the wire as `claude-sonnet-5-5` (Claude Code
  normalizes it), while the shim's second lookup still honoured the suffixed spelling.
  Both ends now resolve
  one key, and a key carrying the marker — in either spelling ccmorph reads it — is
  refused with a plain error by every profile read (the launch and the adapter's
  `ccmorph _env` alike), instead of launching a session whose map silently does
  nothing.

- **The shim never falls back to an older model.** An unserved Claude id is replaced
  only by a served model of the same family whose version is the same or newer (a dated
  snapshot, a later release). With none, the request goes through unchanged, so the
  gateway's own error shows, and the shim logs one line to stderr.

- **The shim no longer doubles CJK request bodies.** Stripping `metadata` and
  repairing tool references now share one parse and one dump, written as UTF-8
  instead of `\uXXXX` escapes; unchanged or unparseable bodies pass byte for byte.
- **The usage sidecar keeps the gateway's billed cost and sits where consumers look.**
  A gateway's `usage.cost` (finite, `>= 0`) is now written into the row's `usage`,
  and the row is named `sha256(response_id).json` as documented; a recycled
  response id spills to `sha256(response_id.turn_id).json`, or on to
  `sha256(response_id.turn_id.N).json` (N = 1–3) when that name is taken too,
  keyed on a random per-turn token rather than the timestamp, so an earlier turn
  is not overwritten even when two turns carry the same microsecond timestamp.
- **Test stubs die with their launcher.** The adapter stubs in
  `adapter_route_defaults_test` and `cli_model_selection_test` honour the
  `--parent-pid` the launcher passes, so a hard-killed run stops leaking
  immortal `/bin/sh` stubs (issue #386: 124 found on the mini, ~600 process
  spawns/s of permanent load). `gateway-shim` gains `--parent-pid=<pid>` —
  the adapter's own contract — and the shim tests pass it and escalate
  teardown to SIGKILL, so a run killed outright no longer leaves shims
  listening for hours.
- **`publish_test` batches its git lookups.** One `ls-tree -r` replaces two
  `cat-file` subprocesses per string literal; the public-dependency snapshot
  check was the slowest test in the suite (52 s under load) and now runs in
  seconds.

### Removed

- **The Homebrew formula is gone.** It pointed at a private package host and the
  documented `brew install ccmorph` had no public tap behind it. Install and update
  with `./install.sh` from a clone. The launcher no longer looks for a brew keg.
- **The transport seam is gone, and an ambient `HTTPS_PROXY` now survives.**
  Bridging to a private endpoint is a separate product: start its local proxy and
  run `HTTPS_PROXY=http://127.0.0.1:<port> ccmorph run <profile>`. ccmorph passes
  `HTTPS_PROXY`, `https_proxy` and `NO_PROXY` through unchanged to the Claude child,
  the adapter, model listing, metadata discovery and forward_ip probing; only its own
  loopback health checks still bypass a proxy. This fixes a real bug — every consumer
  used to be handed `HTTPS_PROXY="${_ccm_route_https_proxy:-}"`, which BLANKED the
  proxy a user had correctly exported whenever no transport ran.
  Removed with it: the `transport=` profile key, `CCMORPH_TRANSPORT_RUNNER` /
  `CCMORPH_TRANSPORT_PROXY`, the direct-reachability probe and its cache, the
  `route` row in `ccmorph inspect`, the transport rows in `ccmorph doctor`, and
  the bundled reference transport with its `ccmorph-via-runner` and
  `ccmorph-connect-proxy` entry points. `ccmorph _route_env` / `_route_stop`
  remain, now only to start and retire a `provider` profile's bridge.
  A conf still carrying `transport=` keeps launching: the key is reported once on
  stderr and ignored. `ccmorph doctor` now probes the gateway through the caller's
  proxy rather than refusing one, so it answers for the route the user actually has.

- **`forward_ip`, `subagent_model`, and `lean` are gone.** `forward_ip`'s
  source-IP allowlist header (`X-Forwarded-For`) is removed from
  `ccmorph-adapter`, `gateway-shim`, `model-window` and
  `refresh-model-registry`, including its contribution to the adapter's route
  identity digest (now `upstream + key`). `subagent_model` was accepted by the
  profile parser but read by nothing, so it is dropped outright. `lean` and the
  `is_lean` launch logic (the `--bare --strict-mcp-config` tool-stripping path
  for a slow local backend) are gone too. All three keys still launch an old
  conf: each is reported once on stderr and ignored, the same as `transport=`.
- **Two silent env-var opt-ins are gone.** `CCMORPH_SKIP_PERMISSIONS` used to
  add `--dangerously-skip-permissions` to every launch from `local.sh`; an
  explicit `--dangerously-skip-permissions` flag on the command line still
  passes through untouched, but there is no more ambient opt-in.
  `CCMORPH_MANAGED_MCP` and `_ccm_project_mcp` used to project one externally
  rendered `mcpServers` map onto every profile at launch; a profile now always
  keeps whatever MCP set it was seeded with or added itself.
- **`.gitlab-ci.yml` and `packaging/web/` are gone.** GitHub Actions remains the
  only CI; the internal install page is retired along with the
  `.impeccable/config.json` entry that existed only for it.

## Before ccmorph

The entries below are the private predecessor's releases, kept for their history. Their version numbers are not comparable with 0.x.

## v2.5.1 — 2026-09-18

- **Fix noninteractive help output.** Print the `-i` usage line as literal text
  instead of letting zsh interpret it as an option. The installed-command test
  now requires empty stderr and the complete help line.

## v2.5.0 — 2026-09-18

- **Remove seven redundant environment overrides.** The adapter locates its
  translator through `PATH`, uses its packaged sibling shim, and keeps readiness
  and selected-model deadlines as built-in constants. Legacy registry and profile
  cache paths derive from `CCMORPH_STATE_DIR`; old default locations and migration
  backups remain supported. For unattended installation, redirect stdin from
  `/dev/null` instead of setting `CCMORPH_ASSUME_NO`. The removed names are
  `CCMORPH_ADAPTER_TRANSLATOR`, `CCMORPH_ADAPTER_GATEWAY_SHIM`,
  `CCMORPH_ADAPTER_READY_TIMEOUT`, `CCMORPH_ADAPTER_SELECT_DEADLINE`,
  `CCMORPH_PROFILE_DIRS`, `CCMORPH_MODEL_REGISTRY`, and `CCMORPH_ASSUME_NO`.
  Move nonstandard legacy data into the state root before requesting migration.

- **Consolidate three more ccmorph options.** Adapter classification uses eight
  workers and reachability caching uses 60 seconds; `CCMORPH_ADAPTER_JOBS` and
  `CCMORPH_REACHABLE_TTL` are no longer read. Adapter profile directories now
  follow `CCMORPH_STATE_DIR` (or the usual XDG default), without a separate
  `CCMORPH_PROFILE_DIRS_OVERRIDE`. Tests use the same state-root interface.

- **Remove five ccmorph environment overrides.** Forwarded-IP caching uses its
  existing one-day lifetime; adapter classification-lock waiting uses 120 seconds;
  catalogue discovery uses the two built-in models.dev URLs; provider executable
  selection uses `PATH`. `CCMORPH_FORWARD_IP_TTL`, `CCMORPH_ADAPTER_LOCK_WAIT`,
  `CCMORPH_CATALOGUE_URL`, `CCMORPH_CANONICAL_CATALOGUE_URL`, and
  `CCMORPH_PROVIDER_BIN` are no longer read. Normal defaults are unchanged.
  Restore the native Claude environment allowlist altered by the unrelated
  env-list refactor; model mappings and ambient-variable cleanup are preserved.

- **Profile state moved into ccmorph's own state root.** Per-profile runtime
  state was `~/.claude-profiles`, a hardcoded home-directory path that ignored
  both `CCMORPH_STATE_DIR` and `XDG_CONFIG_HOME` — so a host that redirected the
  root got its `.conf` files in one place and its profile homes in another. It is
  now `<state root>/profiles/<name>`, default `~/.config/ccmorph/profiles`, and
  the launcher, the adapter, and context migration all derive it from that one
  root. The move runs itself once, on the next install or command: a rename rather
  than a copy, so no credential is duplicated and modes and inner symlinks survive
  as they are. The old path is left as a compatibility symlink, so a session
  already running and any external tool holding the absolute path keep working. It
  refuses rather than merging when both locations hold real directories, refuses a
  cross-device move instead of copying, and rolls back if it cannot leave the
  symlink behind. Native `~/.claude`, the shared harness layer, and MCP secure
  storage are untouched; uninstall still retains profile state.

- **`-i` now means "ask" everywhere, not only at launch.** `ccmorph set gw model
  -i` used to be an error: the same flag meant "choose from a list" on `run` and
  "invalid argument" on `set`, so a reader who learned it once had to learn, per
  verb, whether it applied there. A gateway's model listing cannot be enumerated in
  advance — it changes without ccmorph knowing — so refusing to ask was refusing
  the only reliable way to spell a model id. `-i` now works on `set`, `get`,
  `context`, `inspect`, `use`, `login`, and `cred`, and picks the profile when none
  is named. `rm` and `mv` stay explicit: destroying or renaming should not be a
  menu selection.

- **An omitted value asks rather than printing usage.** `ccmorph set gw model` is
  the same request as `-i`, so it opens the picker. A usage line telling the reader
  to supply a value is useless precisely when they do not know the value.

- **`set` confirms what it saved.** The bare value still goes to stdout, so
  `$(ccmorph get ...)` and existing scripts are unaffected; the confirmation goes
  to stderr, where a *picked* value needs it most — the user never typed the id
  they chose, so without it the terminal showed a list closing and nothing else.

- **A missing `fzf` is not a dead end.** The picker names the direct command with
  the profile already filled in and prints the choices it would have offered.

- **`probe` now says what to do next.** A model the gateway publishes no size for
  and no catalogue knows — a model added to the gateway today — produced a run that
  named the problem (`no declared size`) and stopped. The three remedies existed but
  printed only when some *other* model in the same run resolved, so
  `ccmorph probe <profile> --model <new-id>`, the exact command a reader reaches
  for, was the one shape with no next step on screen. The advice now prints on both
  exits, ordered cheapest first, with the profile and model already substituted in.

- **`ccmorph context <profile> <model> [tokens|auto]`.** The free fix `probe` now
  recommends is a command. Setting a window by hand previously meant editing
  `context_window.<model>` into a `.conf` the CLI otherwise owns — a step no output
  ever mentioned. Reads with two arguments, sets with a token count, returns the
  model to discovery with `auto`.

- **A successful probe reports the outcome, not the write.** `wrote 1 context
  entries to gateway.conf` named a file and a count, which cannot tell a reader
  whether the model they asked about got a window or whether anything changed at
  all. Each changed limit is now printed with its model and number, catalogue
  estimates are labelled as estimates, and a run that changes nothing says so.

## v2.4.0 — 2026-09-09

- **Profiles can declare ordered transport fallback.** `transport=primary,secondary`
  keeps direct reachability first, then tests each opaque runner token against the
  real endpoint. Service answers (`2xx`, `401`, `403`, `404`) select that route for
  the session; interception/unreachable answers (`405`, `5xx`, `000`) stop it and
  advance. Single-token profiles retain the established readiness-only behavior.
  Core learns no locations, networks, products, or token meanings.

- **The window-recording verb is `ccmorph probe`.** One verb, one spelling: the
  previous name is gone from the tool, its docs, its tests and its packaging — 826
  occurrences, including the `unprobed` JSON key the resolver and the launcher
  exchange, renamed in one pass so no half of that contract could drift. The former
  spelling still dispatches, so a script that already uses it keeps working, but
  nothing teaches it and a doc guard fails if anything tries.

- **An unprobed launch now says what budget it is actually running under.** The old
  advisory reported only that the window was unknown, and was followed by a hazard
  list naming
  OTHER models' walls (131k, 128k…), leaving a reader with a 200k bar and no way to
  tell that 200k is Claude Code's fallback for an unknown model rather than their
  model's real size. The line now names the budget in force and labels it a fallback.
  The number is read from the resolver, never written into the source.

- **`--bisect` finds a ceiling a gateway refuses to state.** Some gateways strip the
  number out of their own refusal (observed: `[prompt is too long]` with the count
  removed), and the tool recorded nothing for those. A refusal is still an answer —
  it says the ceiling is below what was sent — so halving brackets the boundary with
  no cooperation from the error text.

  The cost asymmetry is the design: a refused request is free (rejected before
  inference), an accepted one is billed for its whole payload. So the descent halves
  while refused, which is free and reaches the bracket from above — making the one
  unavoidable billed request the cheapest available — and narrowing probes high in
  the remaining range so the likely outcome is another free refusal. Accepts are
  capped (default 1), because capping steps would buy a dozen accepted megabyte
  payloads while "in budget". One accept lands 6–28% low, which is safe: an
  understated window compacts early, an overstated one fails late.

  Because the worst case is large — a 46-model catalogue is ~46× one model — the flag
  prints its worst case in tokens before sending anything and, on a terminal, asks.
  Tokens rather than dollars: the tool cannot know what the operator pays, and
  inventing a figure for someone else's contract is worse than none. Non-interactive
  runs are not blocked.

- **A launch no longer re-probes what it already knows.** Three caches on the launch
  path were each defeating themselves, together turning a warm launch into a ~20s wait:

  - the per-model window cache was written with a single `>|`, so it held ONE row and
    was really a *last model* cache — launch A, launch B, then A again and A had been
    overwritten, so it probed from scratch. On a route whose models are switched
    between, that is a probe on nearly every launch. It is now a keyed table (one row
    per model, 64 max, updated in place, single atomic write).
  - the `forward_ip` cache expired every 300s, and each expiry cost a cold walk of
    every candidate — timed at 20.3s for `ccmorph _env` alone. An allowlisted
    source address changes when the pod restarts, not on a clock, so the TTL is now a
    day (`CCMORPH_FORWARD_IP_TTL`); a stale entry costs one failed request that falls
    through to a re-probe.
  - the direct-reachability verdict was not cached at all, so every launch and every
    subprocess paid a flat 2s timeout to re-learn that a private endpoint still is not
    directly reachable. Now cached with a deliberately SHORT 60s TTL
    (`CCMORPH_REACHABLE_TTL`) — reachability is exactly what flips when a laptop
    joins or leaves the private network, and being wrong there routes a launch down
    the wrong path.

  End to end: **~20s → 0.4s** warm, with `CCMORPH_REACHABLE_TTL=0` still forcing a
  real probe so a network change is detected rather than assumed away.

- **Probe search no longer rebuilds its payload every step.** Each step regenerated a
  6MB string from ~54k pieces while the caller already held a superset of it; the
  search now slices that blob (231ms → 0.6ms per model, and it no longer serialises
  `--jobs` workers behind the GIL). The oversized payload is also built lazily, so
  `--declared-only` — the mode `ccmorph add` runs synchronously while a human waits —
  builds nothing at all.

- **Fixed: a timeout could be recorded as a ceiling.** The searcher briefly reported a
  timed-out request as a refusal so it could get past a slow opening probe, which
  silently manufactured wrong answers — under `--probe-timeout 3`, a model holding
  hundreds of thousands of tokens was recorded at 23,051, a number read off the clock
  rather than the model. A timeout now ends the search and records nothing, because a
  wrong entry in a registry that is trusted permanently is worse than an absent one.

## v2.3.0 — 2026-09-08

- **The `via` key is now `transport`, and its variables are `CCMORPH_TRANSPORT_*`.**
  `via=<token>` never said what it selected — it read like a preposition, not a
  seam. A profile now writes `transport=<token>`, and the machine-local seams are
  `CCMORPH_TRANSPORT_RUNNER` / `CCMORPH_TRANSPORT_PROXY`
  (`CCMORPH_TRANSPORT_DEFAULT` for the token `add` records, `CCMORPH_TRANSPORT`
  in `_route_env` output). There is **no back-compat alias**: `via=` is no longer a
  recognised key and a profile still carrying it is rejected as invalid, so rename
  the line in any `*.conf` and the exports in `local.sh`.

- **`forward_ip` accepts a range, and ccmorph picks a working address.** A fixed
  `forward_ip` already survives a rotating pod IP (the gateway allowlists a whole
  range, and a fixed value stays inside it), but if individual addresses come and
  go you can now give a range instead of one address:

  ```
  forward_ip=192.0.2.10-20                          # one octet as lo-hi
  forward_ip=192.0.2.10,192.0.2.15,192.0.2.20    # or a comma list
  ```

  At launch ccmorph probes the candidates against `<base_url>/v1/models` (carrying
  the key and each candidate as `X-Forwarded-For`, last-good first) and uses the
  first the gateway accepts, cached briefly. The range is profile data — ccmorph
  bakes in no address, subnet, or gateway — and probing rides whatever transport the
  profile's `transport` already configures. Nothing accepted, or an unreachable endpoint,
  leaves `forward_ip` empty and the launch proceeds without the header. A single
  address is still emitted verbatim, never probed.

  This supersedes the `forward_ip=auto`/`CCMORPH_FORWARD_IP_RESOLVER` seam: the
  range and the probe are now built in and generic, so no host resolver script is
  needed.

- **`ccmorph probe` works on an account that needs a tunnel.** It read a
  profile's endpoint and credential from `ccmorph _env` and then dialled with plain
  urllib, while a LAUNCH of the same profile first asked `_ccm_route` for a
  transport. So on any account carrying `transport=`, probing from outside the private
  network could only ever time out — and the timeout was reported as
  `probed nothing; refusing to overwrite the registry`, naming a file the reader
  had not asked about instead of the network. Probing and launching now resolve
  their route through one seam (`ccmorph _route_env`), which returns the endpoint,
  the credential, the resolved `forward_ip` and the transport's proxy together; the
  requests go through it, and the route is retired when the run ends.

- **Failure messages say what happened and what to do.** Three that described
  internal mechanism to whoever wrote the code:
  - `probed nothing; refusing to overwrite the registry` → the reason the run had
    already collected (endpoint timed out, credential refused, DNS, no declared
    size) is now printed, grouped by cause, followed by how many existing values
    were kept.
  - `adapter for 'x' did not become ready` → now names what the adapter is, which of
    the three ways it failed (exited during startup / crashed / still not serving),
    the likely cause, and the last line of its log rather than only a path to it.
  - `model list unavailable (URLError(TimeoutError('timed out')))` → a python
    exception class is what the code caught, never what went wrong; the message now
    names the host, the cause, whether the account declares a transport, and the
    action.

- **Fixed: a tunnelled profile could never resolve a `forward_ip`.** Three causes,
  each independently fatal, all on the path that exists FOR a gateway behind a
  tunnel — so the feature was reachable only on a direct route:
  - the proxy flag was built as `${proxy:+--proxy "$proxy"}`, which zsh keeps as ONE
    word: curl received the literal argument `--proxy http://127.0.0.1:NNNNN`,
    rejected it as an unknown option, and scored every candidate `000`;
  - `--connect-timeout` covers the TLS handshake, not just the TCP connect. Over the
    tunnel, TCP completes in 0.0004s while appconnect takes 3.4–3.8s, so at 2s the
    probe could never succeed — 000 at exactly 2.00s, every candidate, every run.
    Raised to 10s, with 20s total (a whole successful probe probed ~5.5s);
  - one `000` abandoned the entire candidate list. A transient timeout therefore
    discarded four working addresses.

  Each ended the same way: no header, 403 on every model, reported to the user as an
  expired key.

- **A probe's own failures are explained too.** The previous entry fixed the
  listing path and left `probe()` returning `repr(exc)` and a 90-char slice, so a
  real run printed `TimeoutError('The read operation timed out')` — the class the
  code caught, not what happened. A timeout now says the probe is deliberately
  over-limit (~1,500,000 tokens), that the route answers but not within the budget,
  and names `--probe-timeout`. The opaque-body note widens 90 → 300 chars, because
  90 cut off exactly where a wrapped body's number would be: with the full text, a
  gateway that reports `[prompt is too long]` and strips the number is
  distinguishable from one whose number the patterns simply missed.

- **Fixed: a ceiling served as hex was invisible.** One gateway forwards
  Bedrock's error body as `SdkBytes(bytes=0x7b22…)`, and inside it is the ordinary
  `prompt is too long: N tokens > M maximum` the parser already understands. Every
  probe on that route reported `opaque` and probed nothing while the answer was in
  the response the whole time; the blob is now decoded before the patterns run.

## v2.1.0 — 2026-09-08

- **`forward_ip` for gateways that allowlist by source IP.** Some gateways accept a
  request only from an allowlisted address and trust a client-supplied
  `X-Forwarded-For` to carry it — so a laptop outside that network is refused (403)
  with a perfectly valid key. A profile can now present a fixed one:

  ```
  forward_ip=192.0.2.46
  ```

  The adapter sends `X-Forwarded-For` on every upstream call: its own model-discovery
  probes (which hit the gateway directly) and the served inference traffic (through
  cliproxyapi's per-entry `headers:` map — the one config field that reaches the
  upstream call; the others were verified to leave it at 403). The gateway-shim is
  force-interposed when `forward_ip` is set, since it is the last hop before the
  translator and Claude Code sends no such header itself.

  This is what makes a shared-pool gateway usable from a machine outside its network.
  Two caveats, both documented: the value is only as stable as that IP (a workspace
  pod's changes on restart), and it relies on the gateway trusting a client
  `X-Forwarded-For` — confirm that path is intended before relying on it. Absent the
  key, nothing is added and traffic is byte-for-byte unchanged.

## v2.0.0 — 2026-09-08

**ccmorph is now one ordinary command.** It does not edit your shell, define
shell functions, or shadow `claude`. This is a breaking change with no
compatibility shims, taken during internal testing while that is still cheap.

- **`brew install` is the whole install.** There is no wiring step, no
  `exec zsh`, and nothing to add to a startup file: brew puts one executable on
  `PATH` and it works immediately, in any shell. The previous design shipped the
  tool as zsh *functions*, which a package manager cannot place on `PATH`, so a
  fresh install answered its own first documented step with
  `command not found: ccmorph`. Every fix inside that design was a better way of
  explaining a broken first impression; the fix was to remove the step.

- **The command surface collapsed to one word.**

  | Was | Now |
  |---|---|
  | `claude` | `ccmorph start` |
  | `claude -a <account>` | `ccmorph <account>` |
  | `claude -a ? --model ?` | `ccmorph start -i` |
  | `ccrelay <account>` | `ccmorph hop <account>` |
  | `ccmorph` (list) | `ccmorph list` |
  | `ccmorph-init`, `ccmorph init` | removed — nothing to wire |

  `ccmorph start` launches the default account and a bare `ccmorph` prints usage,
  the way every tool with a verb vocabulary does — `git`, `docker`, `npm`, `gh`,
  `kubectl`, `brew`. Only single-purpose tools (`fzf`, `vim`, `top`) act on a bare
  invocation, and ccmorph has twelve verbs. Everything after the account name
  passes through to Claude Code untouched, so `ccmorph work --resume` and
  `ccmorph work -p '…'` work as written; a leading flag with no account launches
  the default one.

- **`claude` is yours again.** Shadowing it was the same mistake one level up: a
  switcher that overrides the tool it switches makes every session's behaviour
  depend on whether one file was sourced. Anyone who wants `claude` to mean
  "launch through ccmorph" can write that alias themselves — a personal
  convention, not something the product imposes.

- **`-i` / `--interactive` is the one way to say "ask me",** at every site that
  takes a choice: a launch, `set <acct> model`, `set <acct> effort`. It is a flag,
  never a value, so it appears once per line and its position says what it applies
  to — `ccmorph -i` asks for account then model, `ccmorph work -i` asks only for
  the model.

  This retires both earlier spellings outright, with no synonyms left behind.
  `@menu` was a *value*, so it had to be repeated once per slot: the documented
  launch line read `ccmorph @menu --model @menu` — one token twice for two
  different questions, with nothing on the line saying which was which. `?` was an
  alias for it and worse than ambiguous: ccmorph is an executable, so the caller's
  shell expands a bare `?` before it starts, and in a directory holding any
  one-character file `set <acct> model ?` silently recorded that *filename* as the
  default and reported success. A `noglob` alias used to hide that, which meant the
  protection existed only in shells that had sourced the library — absent on
  exactly the fresh machines reading the docs that advertised it.

- **The installer removes an older version's rc block** rather than leaving a
  managed block behind that sources a library which no longer defines any command.
  It reports the removal instead of editing your rc silently, and it checks
  `~/.local/bin` is on `PATH` rather than arranging that behind your back.

- **`CCMORPH_LIB_DIR` is passed into each session**, so `! ccmorph hop <account>`
  typed inside Claude Code resolves the same library that launched it. The launcher
  prefers `<prefix>/opt/ccmorph` over the versioned Cellar path, so nothing it
  hands to a child dies on the next `brew upgrade`.

- **Claude Code's own subcommands reach it through ccmorph.** `ccmorph mcp list`
  was read as an *account* name and answered `unknown command or account 'mcp'`,
  which made all 19 of them unreachable — wrong twice over, because MCP servers,
  logins and plugins are per-profile state, so they are exactly what a switcher has
  to be able to address, and routing them through the launch pipeline is what points
  them at the right profile's config directory. `ccmorph mcp list` uses the default
  account, `ccmorph work mcp list` a named one. The list is explicit, not a
  catch-all: `ccmorph mpc list` is still an error naming both readings rather than a
  typo handed to Claude Code to reject.

- The permission-bypass opt-in (`CCMORPH_SKIP_PERMISSIONS`) moved from the
  retired `claude` wrapper into the launch driver, so it now applies to every
  launch path instead of only to shells that had sourced the library.

## v1.20.5 — 2026-09-07

- **Sandboxed launches no longer print a shell permission error before Claude
  starts.** After v1.20.4 made the adapter lock optional, the full launch reached
  Claude Code but exposed one more best-effort write to the same boundary: saving
  the resolved context window under the profile cache. The trailing `|| :` kept
  the launch alive, but zsh reports a redirection failure before the command's
  own stderr redirect exists, so every launch still printed a shell-level
  `operation not permitted` error. The write and its directory creation are now
  one stderr-suppressed group. An unwritable cache is not a launch failure; the
  registry remains authoritative and the next launch simply resolves it again.

## v1.20.4 — 2026-09-07

- **A launch no longer dies because the classification lock could not be opened.**
  The shared adapter cache is guarded by a sidecar `.lock` file, and opening it is
  a write. In a sandboxed launch context that write can be refused on a path an
  ordinary shell in the same session writes fine — reported as `[Errno 1]
  Operation not permitted` — and the exception escaped `classify()`, killing the
  adapter about a second into every launch with `adapter for '<name>' did not
  become ready` and the real cause only in the log. The lock is an optimisation,
  never a precondition: if it cannot be opened, the sweep now runs unlocked and
  the launch proceeds from cache. Losing serialisation costs a redundant probe
  sweep; losing the launch costs the session. `refresh-model-registry`'s commit
  lock had the same shape and now degrades the same way, reporting rather than
  raising.

## v1.20.3 — 2026-09-03

- **The wiring now survives `brew upgrade`.** v1.20.2's `ccmorph-init` resolved
  its own symlink chain to find the library, which on a real install ends in the
  versioned keg — so the block it wrote named a directory the next upgrade
  deletes. The guard on that line then failed silently and a new shell was back
  to `command not found`: the bug v1.20.2 fixed, returning on a delay with
  nothing to explain it. It now records the version-stable `opt` path, derived
  from where the script actually sits rather than from an assumed prefix. A test
  builds a keg layout, upgrades it, and asserts a new shell still works.
- **`CCMORPH_LIB_DIR` works as an override.** It was consulted last, so it could
  never beat a library sitting beside the script, and its emptiness guard was
  dead. It is now authoritative and checked first, and a wrong value fails loudly
  instead of quietly loading a different library than the one named.

## v1.20.2 — 2026-09-02

- **`brew install` then `ccmorph` no longer says `command not found`.** The
  packaged install documented `ccmorph init` as its first step, but `ccmorph`
  is a zsh *function* that only exists once the shell has sourced the library —
  and sourcing it is exactly what that step was meant to arrange. The instruction
  required the thing it created, and the formula installed no executable that
  could do it, so every fresh user was told to run a command that could not exist
  yet. There is now a real `ccmorph-init` on `PATH`: it finds the library beside
  its own installed location, adds one managed block to the shell config, and is
  safe to re-run. Homebrew's caveats, the web page, and the README all lead with
  it, and the formula's own test asserts it runs and stays idempotent.
- **An unreachable internal endpoint now names the network, not an internal
  variable.** With the VPN off, a launch reported `'gateway' endpoint
  unreachable directly and no CCMORPH_VIA_RUNNER configured for via=default` —
  leading with a private seam a new user has never heard of and cannot usefully
  set, while never mentioning the VPN that was actually off. It now reads
  `'gateway' did not answer at <host> — connect your private network and try
  again`, with the transport seam demoted to a dim second line for the operators
  who run one.

## v1.20.1 — 2026-09-02

- **Gateway `add` now auto-detects whether a translating adapter is needed.**
  The add flow used to ask "Does this endpoint need a translating adapter?" — a
  question the user cannot answer without knowing the endpoint's API dialect. It
  now probes automatically: a minimal POST to `/v1/messages`; a 404/405/timeout
  means the endpoint does not speak Anthropic natively and `adapter=true` is set
  for you. Background context-window probing and adapter warm-up are also
  suppressed under test so the suite never hangs on them.

## v1.20.0 — 2026-09-02

- **Fixed: launch no longer looks hung on gateway/provider profiles.** The
  `/model` picker projection ran synchronously on every launch (a `/v1/models`
  fetch plus a projection, probed 2–5.6s) and blocked Claude Code from
  starting; it now runs in the background, so the launch returns immediately and
  the picker rows populate a second or two into the session.
- **Fixed: adding a second profile on an already-used gateway is no longer a
  ~60s wait.** The adapter classifies every model a gateway serves on first
  contact (probed 60s for 41 models). That cache was keyed per-profile, so a
  new profile on a gateway another profile had already classified re-probed the
  whole catalogue. The classification cache is now keyed by endpoint and shared
  across profiles (`~/.claude-profiles/.adapter-cache/`), and serialized with a
  lock so a background warmup and a launch never double-probe. Second profile on
  a known gateway: ~60s → ~1s.
- **Fixed: first-launch context-window probe scoped to the launched model.** It
  probed the whole gateway catalogue to learn one model's window; `--model`
  now scopes it, so a first launch is a single probe, not an N-model sweep.
- **Fixed: two write races the latency work exposed** — the model registry write
  is now atomic and lock-serialized (concurrent first-launches can't lose each
  other's probe), and the backgrounded picker re-reads `.claude.json`
  before its atomic replace so it can't clobber a value Claude Code wrote
  concurrently.
- **Progress is now visible during a full `ccmorph probe`.** Per-model
  results stream as each probe lands instead of appearing all at once at the end.

## v1.19.0 — 2026-09-01

- **Added: provider profiles for independent OAuth identities.** `type=provider`
  supports Codex, Gemini, Grok, Kimi, and any future cliproxyapi provider. Each
  profile owns an isolated auth directory and launches a per-session provider proxy
  on an ephemeral loopback port with a temporary inbound key — no user-visible URL,
  port, or credential entry. `ccmorph add` discovers available providers from
  cliproxyapi at runtime. `ccmorph login <name>` re-authenticates a provider
  profile.

- **Added: `ccmorph init` for one-time shell integration.** Idempotently wires
  the source line into `~/.zshrc`, matching the fzf/nvm industry pattern. Homebrew
  caveats updated to recommend `ccmorph init` instead of manual editing.

- **Changed: adapter auto-on for gateways.** New `apikey` profiles with a
  `base_url` automatically set `adapter=true`; the manual prompt is removed.

## v1.18.1 — 2026-08-31

- **Changed: `proxy` is folded into `apikey` for new profiles.** Both types used
  the same API-key and base-URL launch path, while the duplicate names made a
  gateway look like a different credential mechanism. `ccmorph add` now offers
  one API-key type for native Anthropic and gateways, asks directly whether a
  routed endpoint needs the adapter, and writes no speculative tool restrictions.
  Existing `type=proxy` files remain valid as a legacy alias.

## v1.18.0 — 2026-08-30

- **Fixed: a carried model falls back to the profile default when the target cannot
  serve it.** `ccmorph hop` and a cross-profile `--resume` both hand the session's
  model to the next launch, which sent a gateway id to a Claude account (a name
  Anthropic has never heard of) and a Claude id to a gateway that does not serve it.
  The model is now carried only where the target's own resolver knows it — Claude
  Code's built-in catalogue for an account with no `base_url`, the endpoint's
  `/v1/models` for one with a gateway — and a definite no is reported and dropped so
  the profile's own default takes over. An unreachable endpoint or a missing key
  stays a carry: ignorance is not absence.

## v1.17.2 — 2026-08-30

- **Changed: Claude profile compaction now consumes the fleet policy.** The 80%
  default no longer lives as a second constant in ccmorph. Unoverridden launches read
  `~/.agents/runtime/policies/context.json`; explicit profile and engine-valid settings
  overrides still win. An absent policy falls back to the built-in 80%, while a present
  malformed policy fails loudly.

## v1.17.1 — 2026-08-28

- **Fixed: a flag-shaped or multi-token value is refused where a model belongs.**
  `ccmorph set <account> model --menu` wrote the literal string `--menu` as the
  default model, and the next launch tried to run a model by that name. Effort has a
  closed enum to validate against; a model id has none, so the only guard was "no
  CR/LF". A model id is a single token that never begins with `-` or `@` — both are
  how a value would be misread downstream as a flag or a picker token — so those
  shapes are now refused, with the command that was actually meant. The guard runs
  before the picker, so `@menu` and `?` still reach it.

- **Fixed: a stale usage string in `set`.** The shared implementation still said
  `ccmorph model <name>` — the retired spelling — when the account argument was
  invalid. It now names `set`, and an unknown account lists the ones that exist.

## v1.17.0 — 2026-08-28

### Round three

Round three. Two more defects from `gpt-5.6-sol`, both in code round two had just
touched, and a guard for a mistake that broke this file three times in one sitting.

- **Fixed: a schema-invalid saved `autoCompactWindow` was treated as effective.**
  Round two clamped the env path but left the saved path accepting any positive
  integer. The correction differs between them, which is the point: the engine
  CLAMPS the env var (`Math.max(1e5, ...)`) but DISCARDS an out-of-range settings
  value, since the schema is `.int().min(1e5).max(1e6)`. So a saved 50,000 gave
  ccmorph a 17,000 trigger while the engine used 784,000, and a 400,000-token model
  died uncompacted with nothing naming it.

- **Fixed: `float()` is not `parseFloat()`.** The engine reads
  `CLAUDE_AUTOCOMPACT_PCT_OVERRIDE` with `parseFloat`, which consumes a leading
  numeric prefix — `parseFloat("90junk")` is 90. Python rejected the whole value, so
  ccmorph dropped a live override and computed 967,000 where the engine uses
  882,000, naming a safe 900,000 model fatal. Now matches, including whitespace, a
  sign, and exponent forms, with the engine's own `(0,100]` guard.

- **Changed: one budget resolver.** `_ccm_effective_acw` resolves env → saved →
  derived once; two open-coded copies are gone. That duplication is exactly why one
  copy received the schema clamp and the other did not. Flagged independently by two
  reviewers, and the fourth defect this review traced to a drifted copy.

- **Added: `test_no_embedded_program_carries_a_bare_apostrophe`.** An apostrophe in
  an English comment inside `python3 -c '...'` closes the single-quoted zsh string,
  the remainder parses as shell, and the enclosing function silently stops being
  defined — while `zsh -n` may still call the file valid, so the symptom surfaces far
  from the cause. That happened three times in one session, including once while
  fixing the items above. The test is verified to fail against a reintroduced
  apostrophe, and to allow the escaped form the file already uses in two places.

- Tests: 176 → 177.

### Round two

Round two closes. `opus-5` found the defect the other four missed, and it overturned
a verification that had already closed the file.

- **Fixed: the trigger used the wrong engine threshold.** `YRt` is the function that
  returns `"compact"`, and it thresholds on `xWe()` alone. ccmorph was adding
  `KRt`'s `0.2` precompute-buffer term — `KRt` is the separate precompute-ARMING
  threshold, behind its own gate. The two are identical at pct=80 and diverge
  everywhere else: 98,000 low at pct=90, 183,000 low at pct=100 or unset. At pct=90
  a model walled at 800,000 is fatal (engine compacts at 882,000) but ccmorph
  computed 784,000, judged it safe, and printed nothing.

  This is why 175 passing tests could not see it, and why another reviewer's
  numeric sweep over 20,000 randomized pairs confirmed the wrong formula as correct
  — it compared against the same wrong function. The new pct=90 test is verified to
  FAIL against the buffered form.

- **Fixed: a sub-100k `CLAUDE_CODE_AUTO_COMPACT_WINDOW` pin was used raw.** The
  engine floors it (`Math.max(1e5, effective)`), so a 50,000 pin still yields a
  100,000 window there — while ccmorph computed a 17,000 trigger and called a
  40,000-wall model safe. `_ccm_clamp_acw` now applies the same bounds to both env
  scans.

- **Changed: one definition of the settings the engine will see.** "Canon first,
  profile on top, last writer wins" was open-coded four times, and every copy that
  had not been updated produced a different wrong answer — an unresolved tier alias
  (no budget at all), a route ceiling that clamped the largest model, a hazard set
  that disagreed with the withhold. `_ccm_settings_sources` now defines it once and
  five readers consume it. The dead 4th parameter of `_ccm_switch_hazard_warn` is
  gone with it.

- Tests: 175 → 176.

### Round one

Round two of the five-model review. Every finding was reproduced before it was
fixed; three of these were defects introduced by the fixes in v1.15.5 (below).

- **Fixed: a conf-pinned ceiling skipped hazard analysis entirely.** The whole
  window-derivation block is guarded on ccmorph not finding
  `CLAUDE_CODE_MAX_CONTEXT_TOKENS` already in the launch env, so a profile that
  pins it in its conf never reached the advisory or the withhold — while the engine
  still resolved a window from that pin and still refused to compact a model whose
  wall sat under the trigger. The hazard path now runs outside that branch and
  resolves the ceiling and the budget from `penv` and the saved settings when
  ccmorph did not derive them.

- **Fixed: the advisory and the withhold disagreed.** Round one corrected the
  advisory to the effective budget but left the withhold on the derived one, so a
  saved `autoCompactWindow` made one name a model the other never removed — or
  worse, made the withhold drop a model the advisory had cleared. Reported
  independently by three reviewers. Both call sites now take the effective value.

- **Fixed: tier aliases and the route ceiling read profile-only settings.** Both
  now merge canon then profile, the order the launch overlay itself uses. A tier
  mapping or an `availableModels` list declared in `~/.claude/settings.json` reaches
  the engine through that merge, so reading only the profile left an alias
  unresolved (no budget at all) and clamped the route's largest model to a smaller
  one's window.

- **Fixed: `CLAUDE_AUTOCOMPACT_PCT_OVERRIDE` parsing did not match the engine.**
  The engine takes it through `parseFloat` and ignores anything outside `(0, 100]`,
  keeping its 20% precompute reserve — it does not stop compacting. Treating an
  invalid value as "no trigger" made ccmorph fall silent on a session that would
  still have compacted. The percentage is now a cap applied only when valid.

- **Fixed: the hazard functions assumed zsh-native array indexing.** Under
  `KSH_ARRAYS` in a caller, `rows[1]` would read the first hazard as the trigger
  line. All three now carry `setopt localoptions noksharrays`.

- Note on v1.15.5's defect 4: hoisting the `local _pceil` declaration was a
  no-op, since zsh `local` is already function-scoped. That defect was in fact
  resolved by moving the hazard call out of the derivation branch — a different
  reviewer's finding. Recorded because the stated fix was not the real one.

- Tests: 173 → 175. The two new ones pin a conf-pinned ceiling with a saved budget,
  and the advisory/withhold agreement.

## v1.16.1 — 2026-08-28

Retired verbs are now rejected rather than silently still working (see the note at the
end of v1.16.0).

## v1.16.0 — 2026-08-28

**The command surface is rewritten. Backward compatibility was deliberately waived**,
so every retired spelling is gone rather than aliased — one spelling per concept was
the point. Designed against two independent proposals (Codex and Kimi K3) answering
the same brief; where they disagreed, the reasoning is recorded below.

```
ccmorph                        List accounts; the default is marked
ccmorph list                   The same list, spelled out
ccmorph use <account>          Make it the default for new sessions
ccmorph show [<account>]       What it launches as, and where each value comes from
ccmorph add | rm | mv          Manage accounts
ccmorph set <account> model  [<model>|?]
ccmorph set <account> effort [<level>|?]
ccmorph creds <account>        Print the credential
ccmorph probe [<account>]    Record context windows
```

- **`set <account> <key> [<value>|?]` replaces the `model` and `effort` verbs.** Two
  verbs for one mechanism — get-or-set a `settings.json` key — did not scale to a third
  preference, and `model` read as a noun where an action belonged.

- **`?` replaces `@menu`.** The old sentinel was an *instruction* occupying a *value's*
  slot: `set gw model kimi-k3` and `set gw model @menu` looked identical but were
  different kinds of thing. `?` is punctuation, already the terminal convention for
  "offer me the options", and it cannot collide — account names are `[A-Za-z0-9_]+`.
  A flag (`--menu`, `--select`) was rejected because it breaks at launch:
  `claude -a gateway --model --select` cannot be parsed without look-ahead, where a
  sentinel keeps arity fixed.

- **`show` is new, and answers the question nothing did:** what will this account
  actually launch as? Every line names the layer its value came from, and the last line
  is the command the launcher will run. It reports an unprobed window as unprobed
  rather than printing the resolver's 200,000 default as though it were a probe,
  and claims no window at all for native accounts, which Claude Code sizes itself.

- **`creds` replaces `key` and `token`** — one operation split by account type, which
  made the user learn the internal schema before choosing a command. The conf knows
  which secret it holds.

- **`use` replaces `default`, `mv` replaces `rename`.** `default` was a noun and a
  setter depending on argument count; reading now belongs to `show`. `mv` is what the
  operation is — a conf and a profile directory move.

- **`probe <account>` is positional**, no longer `--profile <account>` alone among
  every other command.

- **Argument mistakes are named, not just rejected.** `ccmorph set high` reported "no
  account 'high'"; it now says `high` is an effort level, shows the command that was
  meant, and lists the accounts that exist. Effort is a closed four-word enum, so the
  transposition can be identified rather than guessed at.

Retired from the taught surface: `model`, `effort`, `menu`, `pick`, `models`, `key`,
`token`, `default`, `rename`, and `@menu`. `list` is kept beside the bare form on
purpose: a word in `--help` and tab completion is findable where a bare invocation is
not.

Every one of those is REJECTED, not merely undocumented: an undocumented command that
still works teaches a spelling the next release removes. `model` and `effort` initially
survived as the fallthrough label `set` jumps into; that target is now spelled `_set_kv`,
which no account name can reach.

Two things are deliberately still accepted while going undocumented — `@menu`, so a
script written against it does not break silently, and the `-v`/`-V`/`version`
spellings, since a habit from another CLI meeting "unknown command" is friction with
nothing behind it. The internal `_menu`, `_models` and `_set_kv` labels are plumbing,
not surface.

## v1.15.5 — 2026-08-28

_Renumbered on merge: this section shipped as v1.16.0 on the
window/auto-compact line, which collided with an unrelated v1.16.0 on the
command-surface line. The content is unchanged._

Five independent cross-model reviewers (opus-5, gpt-5.6-sol, glm-5.2, kimi-k3,
qwen3.8-max) audited v1.15.0. Six defects, all reproduced before being fixed.

- **Fixed: the reported trigger was not the engine's.** The hazard math computed
  `window * pct / 100`. Claude Code deducts a 20,000-token output reserve BEFORE
  the percentage, then applies two further caps — a constant 16,000 overstatement
  at every window size. A 200,000 launch offering a 150,000 model called it fatal
  when the engine would in fact have compacted at 144,000.

- **Fixed: a fatal switch could go unreported.** The advisory used the DERIVED
  budget, but the overlay applies that with setdefault semantics, so a saved
  `autoCompactWindow` (or a conf-pinned `env.CLAUDE_CODE_AUTO_COMPACT_WINDOW`,
  which the engine reads before the settings layer) outranks it. With a saved 1M
  budget and a launch on a 272,000 model the real trigger is 800,000 — above that
  model's wall, the exact wedge this feature exists to prevent — yet the advisory
  computed 217,600, found no hazard, and printed nothing. The effective budget is
  now resolved in the engine's own precedence order: env, then saved, then derived.

- **Fixed: the advisory and the withhold acted on different model sets.** The
  advisory read `availableModels` from the profile's `settings.json` while the
  withhold read the merged overlay. A route whose models are declared in canon
  settings therefore had models removed from its picker with nothing naming them,
  breaking this code's own "named, never silently dropped" invariant. Both now read
  the same merged view.

- **Fixed: `_pceil` was scoped to the branch that computed it.** Declared inside
  the derivation block but read after it closed, so on a profile pinning
  `CLAUDE_CODE_MAX_CONTEXT_TOKENS` in its conf — where that block is skipped — the
  `${_pceil:-}` at the call site masked the unset and `CCMORPH_WITHHOLD_FATAL=1`
  silently withheld nothing.

- **Fixed: `fable` was missing from the route-ceiling alias exclusion.** Three of
  the four tier aliases were excluded; a bare `fable` was treated as a model id.

- **Changed: one hazard computation instead of two.** All four reporting reviewers
  independently flagged the near-duplicate embedded Python in
  `_ccm_switch_hazard_warn` and `_ccm_withhold_fatal_switches`; the two copies had
  already drifted, which is what produced the arithmetic and `fable` defects. Both
  now consume `_ccm_hazard_set`, which computes the set once using the engine's own
  formula and returns it largest-wall-first.

- Tests: 172 → 173.

## v1.15.4 — 2026-08-28

- **Fixed: the listing showed a different model than the one that launches.** v1.15.1
  taught the launcher to read the account's default from `settings.json` instead of the
  conf's bootstrap `model=`, but the listing kept reading the conf — so `ccmorph list`
  said `gpt-5.6-sol` while `ccmorph model <account>` said `kimi-k3`, and the listing
  disagreed with the session it described. One reader, `_ccm_account_model`, now answers
  for the listing, the picker label and the launcher, so they cannot diverge again.

  The conf's `model=` stays reachable as the fallback: a routed account whose model
  lives only there must still launch with an explicit `--model`, because Claude Code
  cannot infer a non-Anthropic backend and would silently pick an Anthropic model the
  gateway does not serve. Order is what matters — a chosen default wins, and the conf
  answers only when nothing has been chosen. An account with neither now reads "no
  default model" rather than a bare `?`.

## v1.15.3 — 2026-08-28

Two places where ccmorph overwrote state no declaration made it the owner of, found
by a three-way adversarial audit (Codex, Fable 5, and a general reviewer) against one
rule: ccmorph may build on Claude Code's settings, never destructively hijack them.

- **Fixed: the 80% compaction default overruled a trigger the user had set.** The
  canonical trigger was injected after checking only the profile's conf. But the launch
  overlay merges canon + profile `settings.json` and *then* writes injected env over the
  result, so a `CLAUDE_AUTOCOMPACT_PCT_OVERRIDE` set in either settings file was
  silently replaced by `80`. Both layers are now consulted first, and a value found in
  either is left alone — a ccmorph default may fill a gap, never overrule a choice.

- **Fixed: statusline cleanup deleted bars ccmorph never installed.** The guard matched
  `command.endswith("/ccmorph/statusline")` — a path *suffix*, so a personal bar at
  `~/bin/ccmorph/statusline` was deleted while the function's own comment promised "a
  user's own bar is never touched". Ownership is now proven by exact path (both the
  state-dir and lib-dir spellings, since a pre-1.8 profile may hold either). The v1.7
  wire function this cleans up after wrote an exact path and refused to replace an
  existing command, so an exact match cannot miss anything ccmorph installed.

**Deliberately not changed**, recorded so it is not refiled as new: `set_allowed`
replaces `availableModels` wholesale, which is *declared* behaviour for routed profiles
(documented per-profile, with withdrawal semantics stated and pinned by test). The
audit's remaining concern is that the hand-curated regime ARCHITECTURE.md names is not
enforced in code — `qwen` sits inside the destructive path, protected today only by
coincidence. Latent, not live: no profile loses data. See ARCHITECTURE.md § 5b for the
trigger that would warrant the fix and its shape.

Also: `_ccm_project_mcp`'s wholesale `mcpServers` replacement was audited and **cleared**
— `CCMORPH_MANAGED_MCP` declares the managed file canonical, so erasing local drift is
centralised management working, not a violation.

## v1.15.2 — 2026-08-28

- **Fixed: `ccmorph effort` no longer deletes Claude Code's per-model effort.**
  v1.15.1 removed `modelSettings.<id>.effortLevel` entries so the level it wrote
  would always win. Those entries are native state, written by `/effort` inside a
  session — so the command destroyed a choice made natively in order to win a
  precedence argument, which is the opposite of what this tool is for.

  `settings.json` belongs to Claude Code. ccmorph is one entry point for editing
  it, alongside `/model` and `/effort`, and a convenience for setting a default
  before a session exists. It writes exactly the one key asked for and reflects
  everything else. The per-model-then-default hierarchy is Claude Code's to
  arbitrate, not ours to defeat.

  Profiles whose `modelSettings` v1.15.1 already cleared cannot have it restored —
  the entries are gone. Set them again with `/effort` in a session on that model, or
  leave them absent and the profile default applies.

## v1.15.1 — 2026-08-28

`ccmorph model` and `ccmorph effort` (v1.13.0) wrote the right settings key and
were overridden anyway. Both wrote to the profile's `settings.json` — the same place
`/model` and `/effort` persist a choice — and on the profiles the commands exist for,
something outranked that file on the next launch. Setting a model and effort, then
starting a fresh session, changed nothing.

The effort half of this release was wrong and is reverted in v1.15.2; the entry below
records what shipped.

- **Fixed: the conf's `model=` overrode the saved default model.** A
  `proxy`/`apikey` profile naming `model=` gets it injected as `--model` at launch,
  and a CLI argument beats every settings layer in Claude Code — so the launcher
  handed back the conf value every time and the saved one was never read. Injection
  itself has to stay: Claude Code cannot infer a routed backend and silently falls
  back to an Anthropic model without it. The conf value is a bootstrap — the one id
  needed to reach a gateway before anything is chosen — so the launcher now reads the
  saved default from `settings.json` and injects that instead. An explicit `--model`
  on the command line still wins over both.

- **Fixed: a stale per-model effort silently pinned the old level.** Claude Code
  resolves effort per model: it scans `modelSettings.<id>.effortLevel` for the
  launched model and consults the top-level `effortLevel` only when nothing matches.
  An in-session `/effort` writes a per-model entry, so one left behind outranked
  every later `ccmorph effort`. The command owns exactly one fact — the profile's
  default effort — so it now clears the per-model efforts that contradict it, rather
  than leaving a second source of truth. Only that key is removed: an entry carrying
  other per-model settings keeps them, and an entry left empty goes.

  Existing profiles carry these stale entries. Re-running `ccmorph effort <name>
  <level>` once clears them.

The shared lesson, recorded in ARCHITECTURE.md § 5b: writing the key Claude Code
reads is not the same as writing the layer Claude Code wins from. Before adding a
third such setting, check what outranks it — argv, and any per-model map.

## v1.15.0 — 2026-08-28

- **Changed: a model the session cannot compact is now named, not hidden.**
  v1.14.0 removed those models from the session's `/model` picker. That is the
  wrong default: it takes away a model the user chose on purpose — often the one
  they wanted as a reviewer — to prevent a failure only they can foresee.

  How narrow the exposure actually is: `autoCompactWindow` is one integer per
  session, but the engine uses `min(ceiling(model), scalar)` and recomputes
  `ceiling(model)` from the model in force on every call — so one scalar already
  produces per-model windows. A session capped at 1,000,000 gives
  `claude-opus-5[1m]` a 784,000 trigger and `claude-haiku-4-5` a 144,000 one,
  natively, with nothing from ccmorph. Claude models were never at risk.

  The gap is confined to the non-claude family, which shares the single
  `CLAUDE_CODE_MAX_CONTEXT_TOKENS` ceiling, so `min()` cannot tell a 700,000-token
  model from a 1,048,576-token one. Nothing in the engine narrows that per model:
  `DM()` is hardcoded to `claude-sonnet-4-6`, `modelOverrides` maps only the four
  tier aliases, and the per-model window map is gated on a first-party connection.
  Lowering the scalar to the smallest model's wall would surrender 640k of headroom
  on a 1M-to-200k route to protect a model that may never be selected. Subagents
  are unaffected; each query carries its own window.

  So the launch advisory now names each risky model with the exact token count past
  which it stops compacting, **largest wall first** — the useful warning is the
  700k model that dies at 700k, not the 258k one nobody takes into a long session.
  Below the trigger every model is safe. `CCMORPH_WITHHOLD_FATAL=1` restores
  v1.14.0's removal behaviour (launch overlay only; the profile always keeps every
  model).

## v1.14.0 — 2026-08-28

The per-model window mechanism shipped in v1.11.0 did not actually reach most
sessions, and the one case it left open killed a real session.

- **Fixed: most launches carried no auto-compact budget at all.** The window
  lookup was fed a model name that had already been blanked for the `claude-*`
  family — correct for the env ceiling (Claude Code sizes those ids itself, and
  ignores `CLAUDE_CODE_MAX_CONTEXT_TOKENS` for them) but wrong for the budget,
  which every launch needs. So any session started on a `claude-*` id or a tier
  alias got **no `autoCompactWindow`**, fell back to `source:"auto"` against the
  route-wide ceiling, and put its trigger above the launched model's real wall.

  Probed on 16 live sessions before the fix: every compaction was `manual`,
  none `auto`, and the running processes' overlays showed `autoCompactWindow`
  absent. One session reached 921,054 tokens on a 922,000-token model — 946
  tokens of headroom — where `/compact` could no longer fit its own
  summarization request. It could neither proceed nor compact.

  The env-ceiling exclusion now narrows a copy, the `[1m]` tag is stripped before
  the registry lookup, and a tier alias resolves through the profile's own
  `ANTHROPIC_DEFAULT_<TIER>_MODEL` to the model that answers. All 35 models and 4
  aliases on a real route now resolve a probed window and their own trigger.

- **Fixed: a mid-session switch to a smaller model could kill the session.** The
  trigger is fixed at launch and nothing but the user's own `/autocompact` moves
  it in process, so a switch DOWN to a model whose wall sits under that trigger
  can never compact: it runs into the gateway's over-limit error, and by then the
  transcript is too large to summarize, so the session is unrecoverable rather
  than merely inexact. v1.13.0 only warned about this.

  Those models are now **withheld** from the session's `/model` picker
  (`_ccm_withhold_fatal_switches`), written into the launch overlay only — the
  profile keeps every model, and a session launched on a smaller one offers the
  whole route again. One advisory names what was held back and why. The launched
  model keeps its own budget; it is never dragged down to the route's floor.

- **Changed: no context window is written in the source.** Two `claude-*` window
  literals are gone; every window is a probed registry fact. The only remaining
  numbers are `_CCMORPH_ACW_MIN`/`_CCMORPH_ACW_MAX`, Claude Code's own schema
  bounds on the setting — a value outside them is dropped silently, which would
  put the session back on the default budget. A test fails the build if a window
  literal reappears.

- Tests: 168 → 171.


## v1.13.0 — 2026-08-27

- **Fixed: the launch advisories warned nobody.** Both of them — the
  switch-hazard line and the unprobed-model hint — were printed to stderr
  before `exec`. Claude Code takes several seconds to start and then draws its
  own alternate screen over anything written before it, so each line was visible
  for a fraction of a second and then gone. A correct warning on a surface no
  one can read is the same defect as a correct number on a status line the
  engine ignores.

  They now travel in the launch overlay as a `SessionStart` hook emitting a
  `systemMessage`, which renders inside the TUI and stays on screen — Claude
  Code's own unknown-model warning uses the same channel. The hook is a
  self-contained `printf` of a pre-built JSON literal: nothing to install on
  disk, nothing to read at fire time, and it is appended, so every hook the
  profile or canon settings already declare still runs. Advisories are queued
  during the launch and one hook carries them all.

  A test now fails if any launch advisory goes to stderr for a human to read.


## v1.12.0 — 2026-08-27

Publish readiness, from the outside in — what someone who cannot ask the author
anything needs in order to install and trust this.

- **Added: a Linux CI pipeline** alongside the GitHub workflow, so every suite
  runs before release rather than relying on one machine. Linux covers the Python
  floor; GitHub keeps the macOS runner for BSD-tool differences. Both prove the
  release tarball carries no live state.
- **Fixed: the README opened with an instruction nobody could follow** — a
  `<ccmorph-repo-url>` placeholder in the clone line. A test now fails if
  reader-facing prose contains a slot only the author could fill. Deliberately
  narrow: a packaging file's `REPLACE_WITH_…` is a release-time slot addressed
  to whoever cuts the release, and pasting a real URL into shipped files is
  itself forbidden (see below).
- **Added: verify-the-install step.** `ccmorph --version` first, with the fix
  when it fails, before any command that assumes the shell reloaded. Plus what
  `ccmorph add` actually asks for, which the README never said.
- **Fixed: the docs said "profile", the CLI says "account".** The README now
  states once that they are the same thing, and uses `<account>` wherever the
  commands do. `--profile` and `~/.claude-profiles` keep their names: they are
  identifiers, not prose.
- **Added: the formula's version is pinned by a test.** It sat at v1.7.0 through
  four releases; a formula pinned to an old tag installs an old tool while
  reporting the new one.

Note for anyone editing shipped files: `test_source_carries_no_host_specific_defaults`
forbids an org or host identifier in every tracked file, so the repository's own
URL cannot appear in them. That rule caught this change adding one, which is why
the clone line names no host.


## v1.11.0 — 2026-08-27

CLI conventions, from a reader hitting a genuine ambiguity in the help text.

- **Fixed: `<name>` meant two different things.** Every account argument is
  now spelled `<account>`, and a model argument `<model>`. Under a heading
  about models, `ccmorph menu <name>` read as though it should print a model
  name from nowhere — the argument is the account. A test fails if an account
  argument is ever spelled with the overloaded `<name>` again.
- **Fixed: `ccmorph menu` with no account errored** instead of chaining from
  the account chooser, so one concept behaved two ways depending on where it
  was typed (`claude -a @menu --model @menu` has always chained). It now asks
  which account, then which of that account's models.
- **Added: `-V` and `version`** alongside `-v` and `--version`. A habit from
  another CLI meeting "unknown command" is friction with nothing behind it.
- **Added: `--version` and `--help` are listed in the help text.** A tool that
  does not document its own flags makes the reader guess.

Checked and already correct, recorded so nobody re-audits: help goes to stdout,
errors to stderr, an unknown command exits 1, and `-h`/`--help`/`help` are all
accepted.

## v1.10.0 — 2026-08-27

- **Changed: the interactive chooser is `@menu`, and the subcommand is
  `ccmorph menu`.** `@pick` and `ccmorph pick` were two words for one
  concept, and `@pick` was a token this tool invented rather than any
  convention — so it was renamed rather than defended. `@menu` reads as an
  instruction in a slot that otherwise holds arbitrary model ids, and the `@`
  keeps it unmistakably not-an-id.

  `ccmorph pick` still works as an undocumented alias: a rename that breaks
  someone's script to tidy a vocabulary is not a tidy-up. A test pins both the
  alias and the migration, and fails if `@pick` reappears in the code or if the
  docs teach two spellings.

## v1.9.0 — 2026-08-27

- **Added: `ccmorph model <name> [<id>|@pick]` and `ccmorph effort <name>
  [<level>|@pick]`** — set (or show) an account's default model and effort from
  the command line, instead of launching a session to change them. `@pick`
  reuses the existing fzf choosers: models come from the endpoint's live
  listing (`ccmorph pick`), effort from Claude Code's fixed
  `low|medium|high|xhigh` enum, which needs no call. An effort outside that
  enum is refused rather than written, because the binary would drop it and
  leave the account silently on its previous level.

  Both write Claude Code's OWN settings keys (`model`, `effortLevel`) in the
  account's settings.json — the same place an in-session `/model` or `/effort`
  persists a choice — so the two paths are one setting and neither silently
  overrides the other. The conf's `model=` stays what it was: the backend model
  a routed profile cannot be inferred without, not a preference.

## v1.8.0 — 2026-08-27

Per-model context windows, delivered engine-side. Claude Code fixes its window
and auto-compact numbers at process start and re-reads nothing from disk
mid-session (verified live against 2.1.246), so ccmorph now sets both at the
only moment they can be set, from the model registry:

- **Added: the session's context ceiling covers the whole route.**
  `CLAUDE_CODE_MAX_CONTEXT_TOKENS` is now the LARGEST probed window among the
  models the route serves (`_ccm_route_ceiling`), not the launched model's — a
  mid-session `/model` switch can no longer run a 1M model clamped at the
  launched model's window, and a profile whose default is a `claude-*` id no
  longer leaves every routed model at Claude Code's 200k
- **Changed: the launched model's budget rides the native `autoCompactWindow`
  setting** (injected into the launch overlay, clamped to the setting's
  100k–1M schema range) instead of the `CLAUDE_CODE_AUTO_COMPACT_WINDOW` env
  var. The binary consults that env var before the settings layer on every
  resolution, so the old pin silently disabled the user's own `/autocompact`
  command for the whole session. A value the user saved — `/autocompact`
  persists into the profile settings — always beats the derived one
- **Added: the saved `/model` default drives derivation.** When neither
  `--model` nor the conf names a model, Claude Code runs the choice saved in
  the profile's settings.json; the window is now sized from that same model
  instead of not at all
- **Removed: the v1.7.x statusline.** It was display-only — it repainted a
  number the engine never used, while compaction kept firing at the stale one.
  The script no longer ships; provisioning now removes a statusLine entry it
  previously wired (a user's own statusLine is never touched). What the engine
  budgets, Claude Code's own surfaces display natively

## v1.7.0 — 2026-08-25

Findings from a ten-component review against one question: what breaks when
someone who is not the author installs this on a machine that is not this one.

- **Fixed: a subscription profile could be created without a subscription.**
  `ccmorph add` verified the login by grepping `claude auth status` for
  `"loggedIn": true` and never asked which credential answered. An exported
  `ANTHROPIC_API_KEY` satisfies that check for a config dir that never completed a
  browser login — and ccmorph exports that variable per profile, so any shell it
  launched poisoned the next `add`. The email came back empty, blank passed the
  only validation there was, and a `type=sub` profile with no account was written
  and marked active, silently. The credential environment is now scrubbed before
  every auth call, `authMethod` must not be key-shaped, and a blank email rolls the
  profile back. `_ccm_read` gained the matching rule, so an already-written blank
  profile is caught on read with the command that fixes it
- **Fixed: `ccrelay` could not run on many Linux distributions.** It shipped
  `#!/bin/zsh`, a path that does not exist where zsh lives in `/usr/bin`. The
  installer was fixed for exactly this; `ccrelay` was missed, and the test that
  pins it only looked at the installer
- **Fixed: `bash install.sh` died with `A: unbound variable`** — bash reading a zsh
  parameter expansion, before the dependency checks that would have named the real
  requirement. It now re-execs under zsh, or says plainly that zsh is required
- **Added: the context size a gateway publishes is finally read.** Only
  `max_input_tokens` was consulted at launch, but OpenRouter and most
  OpenAI-compatible gateways publish `context_length`. Such a gateway was treated
  as publishing nothing: the window fell back to the stock 200k and the picker
  dropped every row for want of a ceiling, on a gateway stating the number for
  everything it serves. The invented-default guard still rejects a flat value
  whichever field carried it
- **Added: probing says what it costs before it spends.** Both the first-contact
  sweep and the probe pass now disclose the worst case up front, and
  `--check` no longer implies it is free — it probes like any run and only skips the
  write, which the help text now says. The over-limit probe keeps its 32000, because
  a smaller one is accepted by everything and records no cap; its acceptance is
  bounded with a stop sequence instead
- **Added: `SECURITY.md`** — where credentials live, what protects them, and the
  five things that do not
- Fixed: `ln -sh` is BSD-only, so the profile-symlink repair failed on Linux. `-n`
  is correct on both
- Fixed: `python3` was checked for existence but not version. The floor is 3.8, and
  below it an install succeeded and then failed days later inside a child process
- Changed: one `/v1/models` listing per launch instead of two identical fetches
- Changed: a guard test now scans every tracked file for host-specific and
  organisation-specific strings, rather than one file for two of them, so a
  machine-specific default cannot reach a release unnoticed
- Added: `make release` builds from `git archive` at a tag, never the working tree,
  and `make check-version` requires source, changelog and tag to agree. v1.5.1 was
  released without a tag and is now tagged

## v1.6.0 — 2026-08-25

Onboarding: the gaps a colleague's first hour actually hits.

- Added: the installer offers the optional dependencies it finds missing.
  `cliproxyapi` (the dialect translator `adapter=true` needs) and `fzf` were
  undocumented and unchecked, so a fresh install reached only the Claude-family
  half of a multi-vendor gateway and nobody was told why. Each is now named with
  what it unlocks and installed on confirm — never silently, and never at all
  without a tty
- Added: a re-run REPORTS that it is an update. It always preserved profiles, the
  probed registry and `local.sh`, but it closed by printing "fresh install",
  which reads as data loss to anyone who just updated over eight live profiles.
  It now names the version it moved you from and what it kept, and a test
  enforces the preservation rather than leaving it a property of the manifest
- Added: an unprobed routed profile is diagnosed at install time. A profile
  copied from a colleague launches fine but shows an EMPTY model picker, because
  rows are gated on a probed context window — indistinguishable from "ccmorph
  cannot see the gateway". The installer now names the cause and offers to run
  the probe
- Fixed: a declined optional dependency aborted the install. `set -e` turned the
  decline into a failure, breaking exactly the first-run case the offer exists to
  improve (caught by the new test, never shipped)
- Changed: the missing-translator error names `brew install cliproxyapi` instead
  of a path that does not exist on the machine reading it

## v1.5.2 — 2026-08-25

Findings from an adversarial review pass, and the gap behind a real data loss.

- Fixed: a failed state migration was silent. On a read-only state directory the
  rename fails, every reader then looks for a name that is not there, and the
  profile drops to a default context budget while compaction plans against that
  wrong number. It now warns once per shell, naming the consequence rather than
  just the failure
- Fixed: the shell-rc rewrite leaked temp files. `cp -p` and `mv` are unguarded
  under `set -e`, so a read-only rc directory aborted the installer between
  creating its temps and removing them, littering files beside your `.zshrc`
- Fixed: `#!/bin/zsh` is not a portable interpreter path — zsh lives at
  `/usr/bin/zsh` on several Linux distributions, where the installer failed with
  "command not found" for an interpreter the machine had installed
- Added a test that every machine-local state file is gitignored, and that no
  shipped component is. v1.4.0 renamed the probed-window registry off the
  `*.conf` suffix, which had been the rule keeping it out of git — so for nine
  minutes the file was ignored by nothing, and a worktree reconciler correctly
  read 52 probed windows as a stray edit and swept them aside. A state file's
  name and its ignore rule are one fact; nothing had checked they agreed

## v1.5.1 — 2026-08-25

- Added: `ccmorph key <name>` prints an apikey/proxy account's API key. Until
  now the only way to reach a key was `_env`, which also provisions the
  profile's Claude Code state (directory, shared symlinks, `.claude.json`) as a
  side effect — so a non-Claude consumer reading a key silently created a
  Claude profile. `key` is a pure read, the same shape as `token`

## v1.4.2 — 2026-08-24

- Fixed: upgrading no longer asks you to run anything. v1.4.0 renamed the
  probed-window registry and the release notes told users to `mv` it
  themselves — an upgrade step most people never perform, and missing it
  silently dropped every probed window back to a default. ccmorph now
  carries the file across itself, at load and in the installer: once, only when
  the old name exists and the new one does not, never following a symlink, and
  never overwriting a registry that is already there

## v1.4.0 — 2026-08-24

Only what a user of ccmorph needs now ships, and a data file stops
impersonating an account.

- Removed from the published repo: a private probe record that was never
  part of the tool, `probe-context-window.py` (orphaned — `ccmorph probe`
  calls `refresh-model-registry`, which probes on its own), and
  `.git-worktree-policy` (the author's lane-tooling config, read by nothing in
  this repository; now gitignored so local tooling keeps working)
- The `routed-model-onboarding` skill keeps its content and loses its
  indirection: it lived under `.agents/skills` with a tracked symlink from
  `.claude/skills`, and is now simply `.claude/skills/<name>/SKILL.md` where
  Claude Code natively finds a project skill. The 63-line test that policed
  that symlink's target and mode went with it — its own comment conceded it
  was "repository-wiring governance, not a deployed runtime invariant"
- Renamed `model-registry.conf` to `model-registry`. In this directory `*.conf`
  means a profile holding a credential — it is what the profile glob
  enumerates and what `.gitignore` excludes — so the probed-window table was
  parsed as an account and every command printed
  `skipping invalid profile 'model-registry'`. Harmless, but it told a new user
  their setup was broken when it was not. `CCMORPH_MODEL_REGISTRY` still
  repoints it, so a host that set that is unaffected; every other host is
  migrated automatically, at load and by the installer — nothing to run

## v1.3.2 — 2026-08-24

- Flag diagnostics now name the spelling you typed: `--profile requires an
  account name` instead of reporting `-a` for every form

## v1.3.1 — 2026-08-24

- Documented that `-a <name>` also spells as `--profile <name>` /
  `--profile=<name>` (README + `ccmorph help`)
- Documented that `ccrelay` runs from **inside** a Claude Code session — at
  the prompt, `! ccrelay <name>` — and what each refusal means outside one

## v1.3.0 — 2026-08-24

Nobody has to know `ccmorph probe` exists to benefit from it.

- Adding a routed profile (apikey with a base_url, or proxy) harvests the
  gateway's listing-stated context sizes on the spot — free — and reports;
  a route that states none gets one line naming the command and its cost
- A launch whose routed model still has no known window prints one dim
  line: what happened (running at Claude Code's default budget) and the
  fix — present exactly while true, gone once probed
- The resolver's own unprobed warning names `ccmorph probe` instead
  of the internal tool name
- Fixed: the `ccmorph models` ceiling column missed the v1.2.0 native
  registry default and stayed off unless the env override was set

## v1.2.0 — 2026-08-24

Probed context windows are now built in — `ccmorph probe`.

- `model-window`, the canonical window/send_id resolver, ships beside
  ccmorph.sh: launches and the picker use it natively (a `claude-*` model
  probed at 1M is sent as its `[1m]` variant), no host wiring required
- `ccmorph probe` records routed models' windows into the registry
  (`model-registry` beside ccmorph.sh, machine-local, never shipped; it
  shipped as `model-registry.conf` until the name collided with the profile
  glob — see the entry below).
  Sizes a gateway states in its /v1/models listing are recorded free and
  never probed; only opaque gateways are probed, only when you run it —
  rejection costs nothing, and the one call that can spend tokens (the
  confirming request after an accepted overshoot) is documented in --help
- `CCMORPH_MODEL_REGISTRY` now only repoints the registry file;
  `CCMORPH_MODEL_WINDOW` is gone — the resolver has exactly one
  implementation, and removing the shipped file is the only off-switch

## v1.1.0 — 2026-08-24

The shared harness layer is now guaranteed on fresh machines.

- Shared dirs (`skills`, `plugins`, `commands`, `hooks`, `output-styles`,
  `session-env`, `file-history`, `projects`) are created in `~/.claude` and
  linked at provisioning even while empty — content installed later reaches
  every profile
- Shared files (`CLAUDE.md`, `keybindings.json`, `settings.local.json`)
  appearing after a profile existed are linked by the next launch's setup pass
- A profile-local real dir is migrated into the shared store (never
  overwriting a file) and linked; a profile-local real file is respected as a
  deliberate override
- One manifest drives provisioning and the launch health check, so the two
  cannot drift

## v1.0.0 — 2026-08-23

Initial release.

- Profiles: `sub`, `token`, `apikey`, `proxy` — one credential and config
  directory per backend, switchable per session (`claude -a <name>`) or
  mid-session (`ccrelay`)
- Model choosers (`@pick`), per-endpoint model lists, and probed
  context-window budgets so compaction fires before an endpoint refuses
- One-command install and uninstall: a single managed `.zshrc` block,
  re-runnable, never double-edited
- Optional seams (all off by default, declared in `local.sh`): managed MCP
  projection, model registry/window resolvers, and a via-transport runner for
  endpoints only another process tree can dial
