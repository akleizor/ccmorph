# Native Claude Code Parity Matrix

Baseline audited: **Claude Code `2.1.349`** vs **ccmorph `0.6.58`** (`origin/main` at `247b5659`).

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

| Feature | Native Claude Code (`2.1.349`) | `ccmorph` Behavior (`file:line`) | Class | Notes / Next Action |
|---|---|---|---|---|
| Shared dirs (`skills`, `hooks`, `plugins`, `commands`, `output-styles`, `agents`, `session-env`, `file-history`, `projects`, `paste-cache`) | Read from `$CLAUDE_CONFIG_DIR` (default `~/.claude`) | Symlinked from each profile dir to `~/.claude/<item>` (`util/setup.go:25,86-91`) | `thin-extension` | Real profile-local files override; mergeable stores merge when idle. |
| Shared files (`settings.local.json`, `keybindings.json`, `CLAUDE.md`) | Read from `$CLAUDE_CONFIG_DIR` | Symlinked to `~/.claude/<item>` when present (`util/setup.go:26,92-100`) | `thin-extension` | Profile-local copy acts as explicit override. |
| Prompt history (`history.jsonl`) | Stored in `$CLAUDE_CONFIG_DIR/history.jsonl` | Symlinked into `~/.claude/history.jsonl` (`util/setup.go:106`) | `thin-extension` | Shared across profiles (see `docs/ARCHITECTURE.md` intent note). |
| Settings composition (`settings.json`) | Single user `settings.json` + project/local layers | Composes `~/.claude/settings.json` + per-profile `settings.profile.json`, folding user/CLI edits back (`settingscompose/compose.go:38-45`) | `thin-extension` | Protects canonical permission deny/allow/ask rules against tombstones (`settingscompose/compose.go:67-71`). |
| Credentials & auth isolation | Keychain / `~/.claude/.credentials.json` / `ANTHROPIC_API_KEY` | Isolated per profile (`CLAUDE_CONFIG_DIR`, `profile/envkeys.go`, `cli/run.go:461-515`) | `thin-extension` | Core security boundary (INTENT promise 5). |
| MCP server configuration (`--mcp-config`, `--strict-mcp-config`, `claude mcp`) | Native JSON config + `mcp` subcommand | Flags and subcommand pass through (`cli/claudehelp.go:11`, `cli/main.go:465-468`) | `native-passthrough` | Subcommand launches skip route/bridge startup (`cli/run.go:261`). |
| Plugins (`--plugin-dir`, `--plugin-url`, `claude plugin`) | Native plugin loading and management | Prepends `share/claude-plugin` (and `share/claude-plugin-router` only when router is on) via `CLAUDE_CODE_PLUGIN_DIRS` (`cli/run_args.go:195-206`) | `thin-extension` | **Gap under `--bare`/`--safe-mode`**: see Section 6. |
| Sandbox settings & isolation | Native `settings.json` `sandbox` block | Inherited directly from canonical `settings.json` through `settingscompose` | `native-passthrough` | No custom sandbox wrapper in core. |

---

## 2. Subagents, Agent Routing & Advisor

| Feature | Native Claude Code (`2.1.349`) | `ccmorph` Behavior (`file:line`) | Class | Notes / Next Action |
|---|---|---|---|---|
| Built-in subagents (`worker`, `general-purpose`, `Explore`, `Plan`) | Native `Agent` tool with optional `model` / `effort` / `subagent_type` | Shared `agents/` symlinked (`util/setup.go:25`); router hooks (`PreToolUse`/`PostToolUse`/`SubagentStop`) loaded only when router is enabled (`router/hook.go:186-403`) | `thin-extension` | Same-profile picks use native aliases; cross-profile picks route via `agentproxy/` or RC edge. |
| `--agent <agent>` / `--agents <json-or-file>` | Native session agent & inline custom agent definitions | Passed through untouched via dynamic arity table (`cli/claudehelp.go:29-60`, `cli/launchargv.go:50`) | `native-passthrough` | Verified in `cli/native_parity_test.go`. |
| Subagent `fork` & explicit model pin | `subagent_type: "fork"` or explicit `model` | Auto-router skips and logs `unrouted: pinned`; `@ccmorph` line overrides explicitly (`router/hook.go:201-248`) | `thin-extension` | Telemetry collapses user `model:`, `fork`, and frontmatter `model:` into one opaque `"pinned"` reason. |
| `--forward-subagent-text` | Streams subagent text/thinking with `parent_tool_use_id` | Passed through untouched via dynamic arity table | `native-passthrough` | — |
| Native Advisor tool (`advisor_20260301`) | Anthropic server-side advisor tool controlled by `CLAUDE_CODE_DISABLE_ADVISOR_TOOL` | Blanket `CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1` injected on every `needsAdapter || isProvider` launch (`cli/context.go:24`) and RC edge (`addons/remote-control/ccmorph-rc:400`); `shim/servertools.go:21` also strips server tools on non-first-party endpoints | `gap` | **High-leverage gap**: blanket opt-out prevents advisor even on capable/Anthropic-passthrough routes and offers no router-backed advisor bridge option. |
| Standalone router delegation (`ccmorph router dispatch`) | Native `claude -p --output-format stream-json` | Spawns `ccmorph run <profile> --model <id> -- --effort <e> --strict-mcp-config --settings <5m TTL> -p` (`router/run.go:618-629`) | `thin-extension` | **Router gap**: pre-launch `ccmorph:` stderr exits yield `exec_phase: unknown` (`router/failure.go:95-103`) instead of `not_started`, blocking automatic failover. |

---

## 3. Resume, Continuity & Mid-Session Hop

| Feature | Native Claude Code (`2.1.349`) | `ccmorph` Behavior (`file:line`) | Class | Notes / Next Action |
|---|---|---|---|---|
| `-r` / `--resume [value]`, `-c` / `--continue`, `--from-pr [value]` | Resumes conversation by ID/name/PR or picker | Parsed to carry model/effort/permission mode and sanitize foreign thinking blocks across providers (`cli/launchflags.go:131-148`, `cli/run.go:370-379,664-666`) | `thin-extension` | Necessary because native Claude Code cannot restore routed models or replay foreign thinking signatures. |
| `--fork-session`, `--session-id <uuid>`, `--no-session-persistence` | Native session branching / ID control | Passed through untouched (`cli/launchargv.go:50`) | `native-passthrough` | Rejected cleanly with `--resume-on-transient` in `router/dispatch.go:62`. |
| `--allow-account-switch` | Allows `--print` resume across accounts/API keys | Passed through untouched | `native-passthrough` | Could simplify future headless cross-profile resume flows. |
| Mid-session profile hop (`ccmorph hop` / `/ccmorph:hop`) | Not native (Anthropic CLI is single-account) | Relaunches in-process via relay file carrying session, model, effort, and live permission mode (`cli/hop.go`, `cli/run.go:739-798`) | `thin-extension` | Core differentiator (INTENT promise 4). |

---

## 4. Background Sessions & Native Subcommands

| Feature | Native Claude Code (`2.1.349`) | `ccmorph` Behavior (`file:line`) | Class | Notes / Next Action |
|---|---|---|---|---|
| `--bg` / `--background` | Detaches session immediately and prints short ID for `attach`/`logs`/`stop`/`rm` | Recognized only to set `AskMissingModel=false` (`cli/launchflags.go:70,150`) and rejected on metered tickets (`cli/run.go:275`); **launcher exits immediately and runs `defer l.stopHelpers()`** (`cli/launch.go:123,319-323`) | `gap` | **High-leverage gap**: `stopHelpers()` stops the session's `agentproxy` and releases adapter/bridge holds immediately while the detached background Claude process is still alive. |
| `claude agents`, `attach`, `logs`, `stop`/`kill`, `rm`, `respawn` | Native background session lifecycle subcommands | Detected dynamically via `claudeVerbs(claude --help)` (`cli/claudehelp.go:11`, `cli/main.go:465-468`), skipping route startup (`opensSession=false`) | `native-passthrough` | Works cleanly for native profiles; `respawn` on routed profiles inherits the same `--bg` helper-lifetime gap. |
| Other native subcommands (`auth`, `auto-mode`, `doctor`, `gateway`, `import`, `install`, `mcp`, `plugin`, `purge`, `setup-token`, `ultrareview`, `update`, `accept-program`) | Native CLI subcommands | Detected dynamically via `claudeVerbs` and passed through with `CCMORPH_SUBCOMMAND_LAUNCH=1` (`cli/main.go:465-473`) | `native-passthrough` | Zero hardcoded subcommand list to drift on upstream upgrades. |

---

## 5. Context Window, Compaction, Model & Effort

| Feature | Native Claude Code (`2.1.349`) | `ccmorph` Behavior (`file:line`) | Class | Notes / Next Action |
|---|---|---|---|---|
| `--model <model>` | Explicit session model | Passed through untouched (INTENT promise 2); resolves tier aliases for window probing (`cli/launchflags.go:93-109`, `cli/context.go:115-120`) | `thin-extension` | Preserves user choice while checking served status on routed profiles. |
| `--effort <level>` | Session effort (`low`, `medium`, `high`, `xhigh`, `max`) | Passed through; injects saved default only on new sessions when user omitted `--effort` and `claude --help` advertises it (`cli/run.go:701-714`) | `thin-extension` | Honors user flag first. |
| `--fallback-model <model>` | Comma-separated fallback models when main model is busy/unavailable | Passed through raw without `model_map` / tier resolution or served-model checks | `gap` | On routed profiles, unmapped aliases or unserved fallback IDs are not checked or resolved. |
| `--autocompact <auto\|tokens>` | Native CLI flag setting auto-compact window (`auto` or `>= 100k`) | **Not inspected by `launchflags.go`**: `cli/context.go:175-319` still computes and projects `CLAUDE_CODE_AUTO_COMPACT_WINDOW`, `autoCompactWindow`, `modelSettings.<m>.autoCompactWindow`, and `CLAUDE_AUTOCOMPACT_PCT_OVERRIDE=75` | `gap` | **High-leverage gap**: explicit `--autocompact` on argv should override or suppress conflicting env/settings projection; also audit whether `ctxwindow` + `cli/context.go` projection can be simplified now that native `--autocompact` and `modelSettings.<m>.autoCompactWindow` exist. |
| Context window discovery & `modelSettings.<m>.autoCompactWindow` | Native `modelSettings.<model>.autoCompactWindow` + `CLAUDE_CODE_MAX_CONTEXT_TOKENS` | `ctxwindow/` + `cli/context.go` (~360 LOC) + `settingscompose` compute ceiling, per-model ACW, and compaction hazard advisories | `over-engineered` | Necessary for non-Claude gateways, but carries legacy fallback paths (`CLAUDE_CODE_AUTO_COMPACT_WINDOW` env vs `modelSettings` vs `autoCompactWindow` top-level) that can be trimmed as upstream stabilizes. |
| `--exclude-dynamic-system-prompt-sections`, `--system-prompt-snapshot <on\|off>` | Native prompt-cache optimization flags | Passed through untouched via dynamic arity table | `native-passthrough` | — |

---

## 6. Permissions, Isolation Modes & Hooks

| Feature | Native Claude Code (`2.1.349`) | `ccmorph` Behavior (`file:line`) | Class | Notes / Next Action |
|---|---|---|---|---|
| `--permission-mode <mode>`, `--dangerously-skip-permissions`, `--allow-dangerously-skip-permissions` | Native permission mode flags | Passed through; recorded in `Relay` for hops and restored on `--resume` from transcript when caller omitted them (`cli/launchflags.go:118-130`, `cli/run_args.go:139-163`) | `thin-extension` | Restores mid-session mode across hops/resumes. |
| `--restricted` | Removes code-running tools, ignores user/project/local settings, **refuses `bypassPermissions`** | Not inspected by `launchflags.go`; on `--resume --restricted`, `inheritResumePermission` (`cli/run_args.go:139-163`) can inject `--dangerously-skip-permissions` or `--permission-mode bypassPermissions` | `gap` | **Quick high-leverage fix**: treat `--restricted` as `UserPermission=true` (never inject bypass/permission-mode on resume). |
| `--bare` & `--safe-mode` | Minimal/safe startup disabling hooks, plugins, customizations | Not inspected by `launchflags.go`: launcher still injects `CLAUDE_CODE_PLUGIN_DIRS`, `SessionStart` advise hook, and starts `agentproxy` (`HTTPS_PROXY` + `CLAUDE_ENV_FILE`) (`cli/run.go:420-429,673-678`) | `gap` | **High-leverage gap**: when `--bare` or `--safe-mode` is passed, skip `CLAUDE_CODE_PLUGIN_DIRS` injection and `agentproxy` auto-start (unless a budget cap requires it). |
| `--permission-prompts <host\|none>` | Controls headless permission prompt handling with `--print` | Passed through untouched | `native-passthrough` | — |
| `--allowedTools`, `--disallowedTools`, `--tools`, `--add-dir` | Native tool and directory scoping | Passed through untouched | `native-passthrough` | — |
| `--worktree [name]` (`-w`), `--tmux` | Native git worktree + tmux session creation | Passed through untouched | `native-passthrough` | — |
| `--include-hook-events`, `--disable-slash-commands`, `--setting-sources`, `--settings` | Native hook/skill/settings controls | Passed through untouched (`--settings` validated on metered tickets, `cli/run.go:278-294`) | `native-passthrough` | — |

---

## 7. Remote Control & I/O / Display Flags

| Feature | Native Claude Code (`2.1.349`) | `ccmorph` Behavior (`file:line`) | Class | Notes / Next Action |
|---|---|---|---|---|
| `--remote-control [name]`, `--remote-control-session-name-prefix <prefix>` | Native interactive Remote Control session + prefix | Flags pass through natively on `ccmorph run`; separate optional add-on (`addons/remote-control/ccmorph-rc` 78 KB + `ccmorph-rc-hosts` 207 KB Python) plus Go `agentproxy/edge*.go` manage multi-host RC daemons and live profile switching | `over-engineered` | **Simplification candidate**: 285 KB of Python wrappers (the only Python left in the repo, INTENT promise 7) duplicate session launching/naming that native `--remote-control` now owns; keep `edge-proxy` (Go) strictly decoupled and trim Python wrapper surface over time. |
| `-p`/`--print`, `--input-format`, `--output-format`, `--json-schema`, `--max-budget-usd`, `--include-partial-messages`, `--replay-user-messages`, `--prompt-suggestions` | Native headless/SDK I/O flags | Passed through untouched; `-p`/`--print` sets `AskMissingModel=false` (`cli/launchflags.go:149-151`) | `native-passthrough` | — |
| `--system-prompt`, `--append-system-prompt`, `--betas`, `--file`, `-n`/`--name`, `--verbose`, `-d`/`--debug`, `--debug-file` | Native prompt/session/debug flags | Passed through untouched via dynamic arity table | `native-passthrough` | — |
| `--chrome`, `--no-chrome`, `--ide`, `--desktop`, `--cloud`, `--environment`, `--teleport`, `--brief`, `--ax-screen-reader` | Native client/UI/cloud flags | Passed through untouched via dynamic arity table | `native-passthrough` | — |
| `-h`/`--help`, `-v`/`--version` | Print and exit without opening a session | Detected by `opensNoSession` (`cli/launchflags.go:167-179`), skipping route/adapter/bridge startup | `native-passthrough` | Guarded by INTENT promise 6. |

---

## 8. Extension & Thin-Core Boundaries (`.go-arch-lint.yml`)

| Layer | Current `.go-arch-lint.yml` | Issue / Target | Class |
|---|---|---|---|
| `engine` tier (`shim`, `quota`, `agentproxy`, `router`) | Single component where all 4 packages may mutually depend on `engine` | Actual imports are already strictly acyclic (`shim` -> `quota` -> `agentproxy` -> `router`). Splitting into `shim`, `quota`, `agentproxy`, `router` (or core vs extensions) enforces thin-core isolation mechanically via `make boundaries`. | `gap` |
| `gateway` tier (`quirks`, `translator`, `adapter`) | Strictly above `engine`; nothing below imports gateway | Already well-isolated ("core stays generic"). | `thin-extension` |

---

## Ranked Backlog for Subsequent Cycles

1. **Router completion rate & health gating (Track 1 — highest live impact)**:
   - Classify pre-launch `ccmorph:` stderr errors (zero turns, unparsed stream) as `PhaseNotStarted` with failover enabled instead of `PhaseUnknown` + `Failover: false` (`router/failure.go:95-103`).
   - Stop hiding confirmed auth errors on stale quota readings (`router/eligibility.go:14-28`) so signed-out accounts aren't picked repeatedly.
   - Break down `unrouted: pinned` in `router/hook.go:245` into `pinned:input`, `pinned:fork`, and `pinned:agent` so friction is measurable and fixable.
2. **Enforce extension isolation in `.go-arch-lint.yml` (Track 3 — thin-core guardrail)**:
   - Split `engine` into `shim`, `quota`, `agentproxy`, and `router` so core packages can never import extensions (`make boundaries`).
3. **Fix native isolation flags (`--bare`, `--safe-mode`, `--restricted`) & `--autocompact` (Track 2 — quick, high-leverage gaps)**:
   - `--restricted`: never inject `--dangerously-skip-permissions` / `--permission-mode` on `--resume`.
   - `--bare` / `--safe-mode`: suppress `CLAUDE_CODE_PLUGIN_DIRS` injection and optional `agentproxy` startup.
   - `--autocompact`: honor explicit native `--autocompact` flag over projected `CLAUDE_CODE_AUTO_COMPACT_WINDOW` / `autoCompactWindow`.
4. **Native Advisor pass-through / capability-aware opt-in (Track 2 — high-leverage gap)**:
   - Replace blanket `CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1` on capable/first-party-passthrough routes (or allow clean router/bridge opt-in) while keeping `shim/servertools.go` as the safety net for non-first-party endpoints.
5. **Background session (`--bg` / `--background`) helper lifecycle (Track 2 — gap)**:
   - Prevent `stopHelpers()` from killing `agentproxy` / shared adapters underneath a detached `--bg` Claude process, or explicitly detach/refcount helpers against the background session.
6. **Trim `over-engineered` layers (Track 2 & 3 — net-negative LOC)**:
   - Simplify legacy `ctxwindow` / `cli/context.go` ACW fallback branches where native `modelSettings.<m>.autoCompactWindow` and `--autocompact` suffice.
   - Reduce `addons/remote-control/` Python wrapper surface where native `--remote-control` + Go `edge-proxy` cover it.
