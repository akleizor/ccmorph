# Native Claude Code Parity Matrix

Baseline audited: **Claude Code `2.1.349`** vs **ccmorph `0.6.71+`** (`origin/main` updated 2026-12-28).

Architectural north star: `ccmorph` is a **thin, low-friction layer over native Claude Code**.
- Configure once at `~/.claude`; every profile inherits cleanly with targeted overrides.
- Rely on native Claude Code capabilities first; delete custom wrappers once upstream covers them cleanly.
- Keep extensions (`router`, `agentproxy`, `addons/remote-control`, `translator`/`quirks`/`adapter`) strictly isolated from the thin core via `.go-arch-lint.yml` (`make boundaries`).

## Classification Legend

| Class | Meaning |
|---|---|
| `native-passthrough` | Native Claude Code handles it directly; `ccmorph` passes flags/files/env through untouched. |
| `thin-extension` | Intentional, minimal `ccmorph` value-add that preserves native behavior and degrades cleanly. |
| `over-engineered` | Heavy custom wrapper or duplicated logic where upstream now handles much of it or code can be simplified. |
| `gap` | Missing parity, silent interference with a native flag/feature, or degraded behavior on routed profiles. |

---

## 1. Base-to-Child Profile Inheritance (`~/.claude` -> profile home)

| Feature | Native Claude Code (`2.1.349`) | `ccmorph` Behavior (file and symbol) | Class | Notes / Next Action |
|---|---|---|---|---|
| Shared dirs (`skills`, `hooks`, `plugins`, `commands`, `output-styles`, `rules`, `agents`, `session-env`, `file-history`, `projects`, `paste-cache`) | Read from `$CLAUDE_CONFIG_DIR` (default `~/.claude`) | Symlinked from each profile dir to `~/.claude/<item>` (`cli/store/profile_links.go`, `cli/store/profile_setup.go`) | `thin-extension` | Real profile-local files override; mergeable stores merge when idle; `rules/` inherited for modular user rules (`claude 2.1.x`). |
| Shared files (`settings.local.json`, `keybindings.json`, `CLAUDE.md`) | Read from `$CLAUDE_CONFIG_DIR` | Symlinked to `~/.claude/<item>` when present (`cli/store/profile_links.go`, `cli/store/profile_setup.go`) | `thin-extension` | Profile-local copy acts as explicit override. |
| Prompt history (`history.jsonl`) | Stored in `$CLAUDE_CONFIG_DIR/history.jsonl` | Symlinked into `~/.claude/history.jsonl` (`cli/store/profile_links.go`, `cli/store/profile_setup.go`) | `thin-extension` | Shared across profiles (see `docs/ARCHITECTURE.md` intent note). |
| Settings composition (`settings.json`) | Single user `settings.json` + project/local layers | Composes `~/.claude/settings.json` + per-profile `settings.profile.json`, folding user/CLI edits back (`compose` in `settingscompose/compose.go`) | `thin-extension` | Protects canonical permission deny/allow/ask rules against tombstones (`permissionRule` and `applyTombstones` in `settingscompose/rules.go`). |
| Credentials & auth isolation | Keychain / `~/.claude/.credentials.json` / `ANTHROPIC_API_KEY` | Isolated per profile (`CLAUDE_CONFIG_DIR`, `profile/envkeys.go`, `resolveLaunch` in `cli/run.go`) | `thin-extension` | Core security boundary (INTENT promise 5). |
| MCP server configuration (`--mcp-config`, `--strict-mcp-config`, `claude mcp`) | Native JSON config + `mcp` subcommand | Flags and subcommand pass through (`claudeVerbs` in `cli/claudehelp.go` and `runVerb` in `cli/main.go`) | `native-passthrough` | Subcommand launches skip route/bridge startup (`resolveLaunch` and `prepareLaunchRoute` in `cli/run.go`). |
| Plugins (`--plugin-dir`, `--plugin-url`, `claude plugin`) | Native plugin loading and management | Prepends `share/claude-plugin` (and `share/claude-plugin-router` only when router is on) via `CLAUDE_CODE_PLUGIN_DIRS` (`sessionPluginDirs` in `cli/run_args.go`) | `thin-extension` | Stripped cleanly under `--bare`/`--safe-mode` (`#1803`, Section 6). |
| Sandbox settings & isolation | Native `settings.json` `sandbox` block | Inherited directly from canonical `settings.json` through `settingscompose` | `native-passthrough` | No custom sandbox wrapper in core. |

---

## 2. Subagents, Agent Routing & Advisor

| Feature | Native Claude Code (`2.1.349`) | `ccmorph` Behavior (file and symbol) | Class | Notes / Next Action |
|---|---|---|---|---|
| Built-in subagents (`worker`, `general-purpose`, `Explore`, `Plan`) | Native `Agent` tool with optional `model` / `effort` / `subagent_type` | Shared `agents/` symlinked (`cli/store/profile_links.go`); router hooks load only when routing is enabled and pass every enabled route through `Authorize` | `thin-extension` | Cross-profile picks use strict `pin-<id>.json` + unique marker via `agentproxy/` or RC edge; runtime health uses atomic `state.json` (TTL, no leases); outcomes append to `outcomes.jsonl`. |
| `--agent <agent>` / `--agents <json-or-file>` | Native session agent & inline custom agent definitions | Passed through untouched via dynamic arity table (`claudeOptArities` in `cli/claudehelp.go` and `parseLaunchArgv` in `cli/launchargv.go`) | `native-passthrough` | Verified in `cli/native_parity_test.go`. |
| Subagent `fork` & explicit model pin | `subagent_type: "fork"` or explicit `model` | Plain native `Agent` calls with `model=`, frontmatter `model:`, or `subagent_type: "fork"` pass straight through untouched; automatic `PreToolUse` routing also passes through to native Claude Code on any routing/classifier failure. Only explicit `@ccmorph <profile>[/<model>]` pins fail closed when unservable or unstaged (`fullPin` bypasses policy and backoff) | `thin-extension` | Wrapper never invents synthetic `PreToolUse` denies on plain native `Agent` calls. |
| `--forward-subagent-text` | Streams subagent text/thinking with `parent_tool_use_id` | Passed through untouched via dynamic arity table | `native-passthrough` | — |
| Native Advisor tool (`advisor_20260301`) | Anthropic server-side advisor tool controlled by `CLAUDE_CODE_DISABLE_ADVISOR_TOOL` | Defaults to `CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1` on non-first-party adapters/providers (`routeDefaults` in `cli/context.go`) and strips server tools in `shim/servertools.go`; declaring `env.CLAUDE_CODE_DISABLE_ADVISOR_TOOL=0` on a capable gateway now forwards `CCMORPH_KEEP_ADVISOR=1` (`adapter/adapter.go`) so `advisor_*` declarations and history pass through untouched on the wire while still dropping unsupported non-advisor server tools | `thin-extension` | Honors documented opt-in contract end-to-end on the wire; future enhancement could add router-backed advisor emulation on non-Anthropic backends. |
| Standalone router delegation (`ccmorph router dispatch`) | Native `claude -p --output-format stream-json` | Runs headlessly with `--strict-mcp-config` and `disableAllHooks` enabled; rejects child overrides | `thin-extension` | Preflight retry only retries at the same or lower tier. |

---

## 3. Resume, Continuity & Mid-Session Hop

| Feature | Native Claude Code (`2.1.349`) | `ccmorph` Behavior (file and symbol) | Class | Notes / Next Action |
|---|---|---|---|---|
| `-r` / `--resume [value]`, `-c` / `--continue`, `--from-pr [value]` | Resumes conversation by ID/name/PR or picker | Parsed to carry model/effort/permission mode and sanitize foreign thinking blocks across providers (`applyResumeOption` in `cli/launchflags.go`; `carryResumeModel`, `finishNamedRuntime`, and `prepareClaudePass` in `cli/run.go`) | `thin-extension` | Necessary because native Claude Code cannot restore routed models or replay foreign thinking signatures. |
| `--fork-session`, `--session-id <uuid>`, `--no-session-persistence` | Native session branching / ID control | Passed through untouched (`parseLaunchArgv` in `cli/launchargv.go`) | `native-passthrough` | Passed through cleanly; headless `router dispatch` stays preflight-only failover without mid-run resume. |
| `--allow-account-switch` | Allows `--print` resume across accounts/API keys | Passed through untouched | `native-passthrough` | Could simplify future headless cross-profile resume flows. |
| Mid-session profile hop (`ccmorph hop` / `/ccmorph:hop`) | Not native (Anthropic CLI is single-account) | Relaunches in-process via relay file carrying session, model, effort, and live permission mode (`switchHopSession` in `cli/hop.go` and `handleRelayExit` in `cli/run.go`) | `thin-extension` | Core differentiator (INTENT promise 4). |

---

## 4. Background Sessions & Native Subcommands

| Feature | Native Claude Code (`2.1.349`) | `ccmorph` Behavior (file and symbol) | Class | Notes / Next Action |
|---|---|---|---|---|
| `--bg` / `--background` | Detaches session immediately and prints short ID for `attach`/`logs`/`stop`/`rm` | Parsed by `launchflags.go` (`Background=true`); skips ephemeral `agentproxy` on direct Anthropic profiles (`sub`, `token`, native `apikey`) so detached sessions survive launcher exit, and fails loudly before launch on adapter, bridge, or `monthly_budget_usd` profiles whose local helper stops when `ccmorph` exits (`cli/run.go`) | `thin-extension` | Direct Anthropic `--bg` sessions work cleanly; routed/budget profiles give an honest actionable error instead of dying with `ECONNREFUSED`. |
| `claude agents`, `attach`, `logs`, `stop`/`kill`, `rm`, `respawn` | Native background session lifecycle subcommands | Detected dynamically via `claudeVerbs(claude --help)` (`claudeVerbs` in `cli/claudehelp.go` and `runVerb` in `cli/main.go`), skipping route startup (`opensSession=false`) | `native-passthrough` | Works cleanly for native profiles; `respawn` on routed profiles inherits the same `--bg` helper-lifetime gap. |
| Other native subcommands (`auth`, `auto-mode`, `doctor`, `gateway`, `import`, `install`, `mcp`, `plugin`, `purge`, `setup-token`, `ultrareview`, `update`, `accept-program`) | Native CLI subcommands | Detected dynamically via `claudeVerbs` and passed through with `CCMORPH_SUBCOMMAND_LAUNCH=1` (`runVerb` in `cli/main.go`) | `native-passthrough` | Zero hardcoded subcommand list to drift on upstream upgrades. |

---

## 5. Context Window, Compaction, Model & Effort

| Feature | Native Claude Code (`2.1.349`) | `ccmorph` Behavior (file and symbol) | Class | Notes / Next Action |
|---|---|---|---|---|
| `--model <model>` | Explicit session model | Passed through untouched (INTENT promise 2); resolves tier aliases for window probing (`parseLaunchFlags` in `cli/launchflags.go` and `planContextWindow` in `cli/context.go`) | `thin-extension` | Preserves user choice while checking served status on routed profiles. |
| `--effort <level>` | Session effort (`low`, `medium`, `high`, `xhigh`, `max`) | Passed through; injects saved default only on new sessions when user omitted `--effort` and `claude --help` advertises it (`launchEffort` in `cli/run.go`) | `thin-extension` | Honors user flag first. |
| `--fallback-model <model>` | Comma-separated fallback models when main model is busy/unavailable | Parsed into the `Fallbacks` field in `cli/launchflags.go`; passed through untouched while validating every entry against `resolveTier`, `model_map`, and the route's served listing on gateway/provider profiles (`cli/run_env.go`) | `thin-extension` | Catches unmapped tier aliases and unserved fallback IDs before launch while keeping native fallback passthrough intact. |
| `--autocompact <auto\|tokens>` | Native CLI flag setting auto-compact window (`auto` or `>= 100k`) | Parsed by `launchflags.go` (`UserAutoCompact=true`); passes through untouched, suppresses conflicting `CLAUDE_CODE_AUTO_COMPACT_WINDOW` / `CLAUDE_AUTOCOMPACT_PCT_OVERRIDE` injection, and leaves `settings.json` `autoCompactWindow` / `modelSettings` untouched (`cli/context.go`) | `thin-extension` | Honors explicit native `--autocompact` flag without mutating derived profile settings for concurrent sessions. |
| Context window discovery & `modelSettings.<m>.autoCompactWindow` | Native `modelSettings.<model>.autoCompactWindow` + `CLAUDE_CODE_MAX_CONTEXT_TOKENS` | `ctxwindow/` + `cli/context.go` + `settingscompose` compute ceiling, per-model ACW, and compaction hazard advisories | `thin-extension` | **Simplified in `#2053` (-5,352 net LOC) & `#2151`** — consolidated window resolution/discovery and removed redundant legacy branches while keeping non-Claude gateway ceiling discovery intact. |
| `--exclude-dynamic-system-prompt-sections`, `--system-prompt-snapshot <on\|off>` | Native prompt-cache optimization flags | Passed through untouched via dynamic arity table | `native-passthrough` | — |

---

## 6. Permissions, Isolation Modes & Hooks

| Feature | Native Claude Code (`2.1.349`) | `ccmorph` Behavior (file and symbol) | Class | Notes / Next Action |
|---|---|---|---|---|
| `--permission-mode <mode>`, `--dangerously-skip-permissions`, `--allow-dangerously-skip-permissions` | Native permission mode flags | Passed through; recorded in `Relay` for hops and restored on `--resume` from transcript when caller omitted them (`relayPermission` in `cli/launchflags.go` and `inheritResumePermission` in `cli/run_args.go`) | `thin-extension` | Restores mid-session mode across hops/resumes. |
| `--restricted` | Removes code-running tools, ignores user/project/local settings, **refuses `bypassPermissions`** | Parsed by `launchflags.go` (`UserPermission=true`, relayed across hops); `inheritResumePermission` never injects bypass or permission-mode flags when `--restricted` is present | `thin-extension` | Preserves native restriction cleanly across `--resume` and hops. |
| `--bare` & `--safe-mode` | Minimal/safe startup disabling hooks, plugins, customizations | Parsed by `launchflags.go` (`Minimal=true`); strips `ccmorph`'s own plugins and router hooks from `CLAUDE_CODE_PLUGIN_DIRS` and skips optional `agentproxy` auto-start (preserving hard budget caps) (`cli/run.go`) | `thin-extension` | Honors native minimal/safe startup without injecting wrappers. |
| `--permission-prompts <host\|none>` | Controls headless permission prompt handling with `--print` | Passed through untouched | `native-passthrough` | — |
| `--allowedTools`, `--disallowedTools`, `--tools`, `--add-dir` | Native tool and directory scoping | Passed through untouched | `native-passthrough` | — |
| `--worktree [name]` (`-w`), `--tmux` | Native git worktree + tmux session creation | Passed through untouched | `native-passthrough` | — |
| `--include-hook-events`, `--disable-slash-commands`, `--setting-sources`, `--settings` | Native hook/skill/settings controls | Passed through untouched (`--settings` validated on metered tickets, `validateMeteredArgs` in `cli/run.go`) | `native-passthrough` | — |

---

## 7. Remote Control & I/O / Display Flags

| Feature | Native Claude Code (`2.1.349`) | `ccmorph` Behavior (file and symbol) | Class | Notes / Next Action |
|---|---|---|---|---|
| `--remote-control [name]`, `--remote-control-session-name-prefix <prefix>` | Native interactive Remote Control session + prefix | Flags pass through natively on `ccmorph run`; optional Go `rc/` (`rc/launcher.go`, `rc/hosts.go`) behind thin POSIX sh wrappers (`addons/remote-control/ccmorph-rc`, `addons/remote-control/ccmorph-rc-hosts`) plus `agentproxy/edge.go` manage multi-host RC supervision and live profile switching | `thin-extension` | **Migrated to native Go in `#1991` / `#2158` / `#2160` (-14,344 net LOC)** after `#1962`–`#1964`; strictly decoupled in `.go-arch-lint.yml` (`rc` may depend only on `leaf`, `domain`, `util`, `bridge`, `daemonclient`, and `agentproxy`). |
| `-p`/`--print`, `--input-format`, `--output-format`, `--json-schema`, `--max-budget-usd`, `--include-partial-messages`, `--replay-user-messages`, `--prompt-suggestions` | Native headless/SDK I/O flags | Passed through untouched; `-p`/`--print` disables automatic missing-model prompts (`applyLaunchOption` in `cli/launchflags.go`) | `native-passthrough` | — |
| `--system-prompt`, `--append-system-prompt`, `--betas`, `--file`, `-n`/`--name`, `--verbose`, `-d`/`--debug`, `--debug-file` | Native prompt/session/debug flags | Passed through untouched via dynamic arity table | `native-passthrough` | — |
| `--chrome`, `--no-chrome`, `--ide`, `--desktop`, `--cloud`, `--environment`, `--teleport`, `--brief`, `--ax-screen-reader` | Native client/UI/cloud flags | Passed through untouched via dynamic arity table | `native-passthrough` | — |
| `-h`/`--help`, `-v`/`--version` | Print and exit without opening a session | Detected by `opensNoSession` in `cli/launchflags.go`, skipping route/adapter/bridge startup | `native-passthrough` | Guarded by INTENT promise 6. |

---

## 8. Extension & Thin-Core Boundaries (`.go-arch-lint.yml`)

| Layer | Current `.go-arch-lint.yml` | Issue / Target | Class |
|---|---|---|---|
| core engine (`shim`, `quota`) & extensions (`agentproxy`, `router`) | `shim` may import `leaf`, `netroute`, and `domain`; `quota` may import `shim`, `agentproxy` may import both core components, and `router` may also import `agentproxy`. None may import the gateway tier. | See the canonical [package boundaries](ARCHITECTURE.md#import-boundaries), enforced by `make boundaries` (#1800). | `thin-extension` |
| `gateway` tier (`quirks`, `translator`, `adapter`) | `quirks` may import `leaf` and `shim`; `translator` may import `leaf`, `netroute`, `domain`, and `shim`; `adapter` may import `leaf`, `netroute`, `domain`, `util`, `bridge`, `shim`, `quirks`, and `translator`. None may import `agentproxy` or `router`. | Keeps the core generic. | `thin-extension` |

---

## Ranked Backlog for Subsequent Cycles

1. **Completed Thin-Core Simplifications (Track 2 & 3 — zero `over-engineered` rows remaining)**:
   - `#1800`–`#1904`: thin-core `.go-arch-lint.yml` boundary isolation, in-process window/lock calls, zero-alloc scans, single-pass diagnostics, and gateway/translator/agentproxy cleanups.
   - `#2053` & `#2151`: full `ctxwindow/` consolidation (-5,352 net LOC).
   - `#2037` (`#2068`, `#2127`, `#2128`, `#2129`, `#2141`, `#2157`): dissolved the old misc helper file, split `util/{setup,migrate,history,fetch}.go`, retired installer-only `util` verbs, and cut the former shell bootstrapper from 1,628 to 156 LOC by delegating to Go (-1,412 net LOC).
   - `#1991` (`#1962`–`#1964`, `#2150`, `#2158`, `#2160`): ported Remote Control launcher and `rc-hosts` supervisor from Python to native Go (`rc/launcher.go`, `rc/hosts.go`) and cut `addons/remote-control/` over to thin POSIX sh wrappers (-14,344 net LOC).
   - Removed the core installer and uninstaller. Homebrew manages packages;
     `make build` builds the source checkout. The Remote Control add-on is separate.
   - Next: `SLIM-18`/`SLIM-19` final `util/` filename tidy-up and post-`#1991` cleanup.
2. **Router v2 rewrite & benchmark hardening (Track 1 — `v0.6.61+`)**:
   - Shipped `#1941`, `#1943`, `#1944` (disabled by default; single `Authorize` policy gate; no implicit parent fallback; direct quota windows; tri-state `image_gen`/`vision`; atomic `state.json`; append-only `outcomes.jsonl`; strict `pin-<id>.json`; headless `dispatch` with preflight failover), shared per-profile gateway adapters (`#1942`), and benchmark ID suffix/alias normalization (`#2145`).
3. **Completed Native Parity Gaps & Inheritance (zero `gap` rows remaining)**:
   - `#1803`/`#1828`: `--restricted`, `--bare`, `--safe-mode`, `--autocompact` native passthrough and isolation (preserving `settings.json` `autoCompactWindow` untouched under `--autocompact`).
   - `#1804`: Advisor opt-in wire pass-through (`CCMORPH_KEEP_ADVISOR` + `CLAUDE_CODE_DISABLE_ADVISOR_TOOL=0/false`).
   - `#1805`: `--bg` / `--background` helper-lifecycle guard and ephemeral `agentproxy` skip.
   - `#1806`: `--fallback-model` tier/alias/`model_map` and served-listing validation on routed profiles.
   - `#1898`: `POST /v1/messages/count_tokens` verbatim passthrough on `anthropic`-dialect translator routes.
   - Base -> child inheritance: `~/.claude/rules/` modular user rules shared across all profiles (`cli/store/profile_links.go`).
