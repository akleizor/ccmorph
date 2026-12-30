# ccmorph — architecture

**The one question this document answers:** how does a Claude Code session get
pointed at a chosen account or backend, and what does each profile control?

Evidence tags used below: **[wire]** observed in a captured request or response,
**[src]** read from vendor source, **[test]** pinned by this repo's suite.
Anything unmarked is a design statement, not a probe.

Most `[src]` citations for provider OAuth bridges (`util/bridge/bridge.go`) and
historical effort notes are against **cliproxyapi 7.2.110** (upgraded from
7.2.70 on 2026-08-02) and **8.0.45**. Non-Anthropic `apikey` gateways no longer
use `cliproxyapi`; they run the built-in `ccmorph-core translator`
(`translator/`). Re-verify provider-bridge citations after upgrading
`cliproxyapi`; do not carry them forward unchecked.

The repo suite: `tests/ccmorph_test.zsh`,
`tests/install_test.zsh` (installer against a throwaway `$HOME`),
`tests/cli_configure_test.zsh`, the black-box Python suites in `tests/`,
and the Go unit and AST-guard tests in each package. `make test` and `make gate`
run the full suite in parallel, using disjoint scratch homes. The suites mostly
wait on process spawns, so the full suite takes about a minute on a quiet host
(see [test runtime](test-runtime.md)). Run `make test-go-race` separately to run
the default Go suite with `-race ./...` and the CLI harness suite with
`-race -tags ccmorph_test_harness ./cli`.

## Scope and ownership

ccmorph owns profile selection, its profile configuration, automatic backend
compatibility, and the child processes it starts. It integrates with other tools
through their supported commands and configuration interfaces; integration does
not transfer ownership of those tools.

- Anthropic owns the `claude` executable and its command vocabulary. ccmorph
  never ships that name, renames it, installs over it, or registers a shell alias
  or function in its place. Users may create personal aliases themselves.
- Shell startup files, PATH ordering, global package wiring, unrelated services,
  and another product's configuration remain with their owners. Installation,
  upgrade, uninstall, and migration preserve them; an obsolete integration is
  reported rather than silently repaired outside ccmorph's scope.
- ccmorph owns each profile's generated `settings.json` (canonical settings plus
  the profile's own `settings.profile.json` layer, see
  [Launch contract](#launch-contract-arguments-pass-through)). Edits Claude Code or the
  user make to that file are carried into the layer, never discarded; the layer and
  `~/.claude/settings.json` are edited only for the requested supported fields, and
  conversation history is preserved.
  One narrow exception repairs Claude plugin index paths invalidated by ccmorph's
  own shared-plugin topology; package intent, installation, wiring, cache contents,
  and marketplace source identity remain with apm and Claude.
  Permission bypass remains an explicit host opt-in.
- **Shared history vs. profile isolation.** Sharing session history across
  profiles (`projects/`, `paste-cache`, and `history.jsonl` linked into
  `~/.claude`) is an accepted design decision: credentials, `CLAUDE_CONFIG_DIR`,
  and `settings.profile.json` remain strictly isolated per profile while
  conversation history is shared so `/resume` and `ccmorph hop` work across
  profiles. See [ADR 0005](adr/0005-shared-history-and-profile-isolation.md)
  and `INTENT.md` promise 3.
- A convenience feature must fit this boundary in every delivery path: source
  installer, launcher, recovery, tests, and documentation.
  Shorter typing never justifies taking over a neighboring tool.

This project-wide decision supersedes the temporary managed `claude` wrapper.
Installer preservation tests and the public command manifest enforce the boundary.


### Guarded ticket launches

For a shim-fronted API gateway, set both `CCMORPH_REMAINING_BUDGET_MICRO_USD`
and `CCMORPH_MAX_ATTEMPT_MICRO_USD` on `ccmorph run`. Supply whole micro-USD,
with a strictly positive maximum. A zero remainder deliberately blocks paid
requests. The maximum must be an externally guaranteed bound for any attempt
this launch can make, including input, output, cache, server-side tools and fees.
A price estimate, receipt, or output-token limit is not such a guarantee.

Each provider attempt reserves the maximum before sending, including retries.
The private adapter never refunds a reservation, even for a failed, cancelled
or cheaper request. On translated routes the reservation is made after the
translator, at the provider connection. Unguarded routes refuse the opt-in;
a translated model not already prepared must be selected on a new launch.

The caller owns the ticket cap and lifetime spend. Serialize launches on one
ticket or give concurrent launches disjoint allowances. Reconcile incomplete or
unknown charges conservatively before supplying a fresh remainder to
`ccmorph run <profile> --resume <session-id>`. Neither a new session header nor a
client retry refills a running launch.

## Model mapping and terminal pass-through

The client surface decides how to interpret a picker selection. The launcher
preserves an explicit terminal argument. These are separate decisions from
how a backend sends a request.

1. **Client surface.** Desktop, Mobile and Remote Control can send a native
   `claude-*` picker choice without knowing the backend catalogue. `edge-proxy`
   intercepts those choices on Remote Control routes and applies the profile's
   `model_map` or tier routing, while local `agentproxy` handles agent-tagged
   subagent picks without carrying `model_map`. The app does not need a
   backend-specific picker.
2. **Pure core.** `profile`, `shim`, `router` and the `cli` launcher share
   profile and routing rules. `ccmorph run <profile> --model X` passes `X`
   through to Claude Code, and the launcher exports whatever `env.*` tier
   aliases (`ANTHROPIC_DEFAULT_*_MODEL`) the profile conf defines for internal
   calls such as subagents, compaction and side queries. Argument pass-through
   does not disable an explicit profile map: preparation and the shim still
   resolve the wire ID as described under **Explicit profile model map** below.
3. **Backend drivers.** A route uses direct Anthropic HTTP, an HTTP dialect
   translator in `translator/` supervised by `adapter/`, or a managed local bridge. `bridge.BridgeDriver` (`util/bridge`)
   uses the built-in `ccmorph-core translator` in front of `cliproxyapi` as the fallback.
   The translator owns the published port and supervises the private loopback
   OAuth bridge. It passes model listings through and chooses the provider endpoint
   from the model ID, listing metadata and provider hint. External drivers serve
   their own traffic directly. All other daemons use the
   [external bridge contract](BRIDGE_CONTRACT.md). The bundled
   `share/drivers/agy.json` selects the standalone `ccmorph-driver-agy`;
   the core neither links `agyadapter` nor dispatches its commands.
   The driver describes prerequisites,
   startup, process identity and replacement policy. The shared lifecycle
   owns locks and publication. It identifies an existing process by its
   arguments, not by a profile that may have changed since launch.

Remote Control reads the derived `Profile.BridgeCoreStamped` field through
`rc.ReadProfile`, backed by
`bridge.BridgeDriverForIn` (`util/bridge`), to check whether a core upgrade invalidates a cached
route. Only route resolution starts a bridge, never this check.

## Code layout

The `ccmorph` command is `ccmorph-core` itself: `bin/ccmorph` is a link to
`libexec/ccmorph-core`, and the binary run under the name `ccmorph` (`cli/entry.go`)
finds its install by following that link, reads the host's `local.sh` as `NAME=value`
lines (read, never run), and dispatches the verb. No shell runs between the person and
the core, and the core's own callers (the adapter, the context probe, the Remote Control
add-on) run it the same way, under that name. No zsh library ships: the tests source
`tests/harness/`, which only curries that vocabulary onto the core.

The repository and the installed copy under `~/.config/ccmorph` share one layout:
`bin/ccmorph` (the command, a link to the core), `libexec/`
(Go binaries `ccmorph-core` and `ccmorph-driver-agy`, built by `make shim` from `cmd/`);
`ccmorph-core` is the one binary every launch, install, daemon, Remote Control,
and zsh caller runs (`cmd/ccmorph-core/main.go` owns its subcommand table);
the CLI calls `ctxwindow/` directly for context discovery and resolution;
`ccmorph-core shim` is the standalone stock shim, for a script that runs it directly.
The install is recognized by its `libexec/`: the command finds it beside itself.
No Python runs in the core or the usage export; the Remote Control launcher and supervisor are the compiled `ccmorph-core` (`rc`, `rc-hosts`). `share/` holds data (
`model-catalogue.json`, `window-sources.json`) and `usage-export`, a POSIX sh script that execs `ccmorph-core usage-export`.
`CCMORPH_LIB_DIR` still names the `lib/` beside it: the anchor every caller and
older release spells, kept empty by the installer.

| Part | Purpose |
|---|---|
| `cli/entry.go` | The `ccmorph` command: install lookup, `local.sh`, verb dispatch. |
| `cli/version.go` | The version (`cli.Version`), the one place it is written. |
| `cli/` | The command: dispatch, help, every verb, doctor, profile-aware menus (`menus.go`) and the launch (profile and model resolution, bridge and adapter, settings projection, the claude child, the relay loop). |
| `cli/gatewayd/` | Single gateway daemon lifecycle (`ccmorph serve` / auto-daemon), Unix-socket `/lease` & `/drain` control plane, and `/p/<profile>/...` reverse proxy. |
| `cli/store/` | Profile and config store persistence, symlinked shared-harness setup and migration, live locks, history merge, keychain and key approval, and native HTTP client (`nativehttp.go`). |
| `cli/ui/` | Terminal menus, input, display layout, and TTY handling (the Go standard library plus leaf packages such as `util/proc`). |
| `cli/install/` | Installer and uninstaller: artifact placement, dependency checks, and preservation of user state. |
| `cli/ops/` | CLI launch and verb helpers: adapter process start, model listing and interactive picker, doctor diagnostics, session transcript and hop helpers. |
| `profile/` | Reading and validating a profile's conf, and the environment-name lists (`envkeys.go`). |
| `util/` | Shared runtime helpers imported across layers: `util` subcommand dispatch, bounded `ps` reader (`psOutput`), transcript/stale-GC utilities, and sign-in file manifest. |
| `util/paths`, `util/modelid`, `util/modelsdev`, `util/proc`, `util/argparse`, `util/wire`, `util/budget` | Leaf packages: file layout and live locks; model-id spellings and `[1m]` window marker; bundled models.dev catalogue; process liveness probing (`Probe`), shared termination signals (`TermSignals`), process-group teardown (`StopGroup`/`DrainGroup`/`WaitGroupGone`), and bounded process-group commands (`BoundedCmd`/`IsolateCmd`/`IsolateGracefulCmd`/`Run*`); argv parsing; shared wire helpers; guarded ticket budgets. See [ADR 0001](adr/0001-leaf-packages-own-shared-rules.md). |
| `netroute/` | Leaf package: proxy and CA routing (`Parse`, `Proxy`, `ExtraCAs`, `LoopbackHost`) and HTTP transport/server lifecycle helpers (`Transport`, `LocalTransport`, `NewServer`, `Shutdown`). See [ADR 0001](adr/0001-leaf-packages-own-shared-rules.md). |
| `util/agymodel`, `util/bridge`, `util/daemonclient` | Narrow shared helper packages above leaves: Antigravity catalogue/effort rules; managed provider bridge lifecycle and binary identity; single-daemon Unix-socket client and lease wire types. |

### Import boundaries

`.go-arch-lint.yml` (go-arch-lint, `make boundaries`, a `make gate` step and a CI step) holds the Go import graph to
these tiers, and `TestArchLintGrantsAreMinimal` rejects any unused dependency grant. Test files are out of scope.
One row per component: the May import column lists exactly the components the `.go-arch-lint.yml` `deps` grant, and
`test_import_boundaries_table_matches_arch_lint` fails on any name it does not know or any grant either side misses.

| Tier | Packages | May import |
|---|---|---|
| leaf | `ordjson`, `util/{paths,modelid,modelsdev,proc,argparse,wire,budget}` | `leaf` |
| netroute (leaf tier) | `netroute` | none |
| domain | `profile`, `ctxwindow`, `settingscompose` | `leaf`, `netroute`, `domain` |
| util | `util` | `leaf`, `domain` |
| agymodel | `util/agymodel` | `leaf`, `domain` |
| bridge | `util/bridge` | `leaf`, `netroute`, `domain`, `util` |
| daemonclient | `util/daemonclient` | `leaf`, `domain`, `bridge` |
| shim | `shim` | `leaf`, `netroute`, `domain` |
| quota | `quota` | `leaf`, `netroute`, `domain`, `util`, `agymodel`, `bridge`, `shim` |
| agentproxy | `agentproxy` | `leaf`, `netroute`, `domain`, `daemonclient`, `shim`, `quota` |
| router | `router` | `leaf`, `netroute`, `domain`, `util`, `agymodel`, `shim`, `quota`, `agentproxy` |
| quirks | `quirks` | `leaf`, `shim` |
| translator | `translator` | `leaf`, `netroute`, `domain`, `shim` |
| adapter | `adapter` | `leaf`, `netroute`, `domain`, `util`, `bridge`, `shim`, `quirks`, `translator` |
| rc extension | `rc` | `leaf`, `domain`, `util`, `bridge`, `daemonclient`, `agentproxy` |
| store | `cli/store` | `leaf`, `netroute`, `domain`, `util` |
| ops | `cli/ops` | `leaf`, `netroute`, `domain`, `util`, `store` |
| gatewayd | `cli/gatewayd` | `leaf`, `netroute`, `domain`, `util`, `bridge`, `daemonclient`, `quota`, `agentproxy`, `adapter` |
| ui | `cli/ui` | `leaf` |
| install | `cli/install` | `leaf`, `domain`, `util`, `store`, `ops`, `adapter` |
| cli | `cli` | `leaf`, `netroute`, `domain`, `util`, `bridge`, `daemonclient`, `shim`, `quota`, `agentproxy`, `router`, `adapter`, `gatewayd`, `store`, `ops`, `ui`, `install` |
| cmd | `cmd/ccmorph-core` | `leaf`, `domain`, `util`, `bridge`, `shim`, `quota`, `agentproxy`, `quirks`, `adapter`, `translator`, `gatewayd`, `ops`, `cli`, `rc` |
| external bridge base | `acpbridge` | `leaf`, `domain`, `bridge` |
| external adapter | `agyadapter` | `leaf`, `agymodel`, `bridge`, `acpbridge` |
| external command | `cmd/ccmorph-driver-agy` | `leaf`, `agymodel`, `bridge`, `agyadapter` |
| test fixture | `cmd/testdata/fakedriver` | none |

The only third-party import allowed is `golang.org/x/net/http/httpproxy`, and only `netroute` may import it.

The core stays generic: nothing below the gateway tier imports `quirks`, `translator` or `adapter`, and `shim` takes the quirks as hooks
that `cmd` hands it (`cmd` also wires runtime hooks explicitly with zero package `init()` registrations, enforced by `TestNoNonTestInit`).
Optional extensions (`agentproxy`, `router`) sit above the core engine (`shim`, `quota`). The gateway packages
`quirks`, `translator` and `adapter` cannot import either extension. `cli/gatewayd` is the daemon exception:
it imports `agentproxy`, but not `router`.
The optional `rc` extension sits above the core engine and gateway too and imports only leaf, domain, util, `bridge`, `daemonclient` and `agentproxy`; only `cmd` may import it,
so the core, `cli` and every lower layer never import `rc`. A new package joins a tier in `.go-arch-lint.yml` in the commit that adds it.

## 1. Profile model

A profile's editable configuration is `<name>.conf`, holding `key=value` lines.
It includes manual `context_window.<model>` overrides. What ccmorph writes for itself
lives beside the profile, not in it: `profiles/<name>/models.json` (indented JSON,
`{route: <fingerprint>, models: {<id>: <tokens>}}`) holds the limits `ccmorph models probe`
discovered for the profile's current route, and `.locks/<name>.lock` is its writer
lock. A key approval an open session holds off is kept the same way:
`.locks/<name>.approve-<digest>` is an empty, owner-only file named by a digest of
the key's last 20 characters (the part Claude Code itself stores in plain text),
kept until the next launch records it and removed by `rm`. `.locks/<name>.live` is
the profile's live lock: every session holds it shared for its life, and every
whole-file rewrite ccmorph makes of the profile's `config.json` or `.claude.json`
(a launch's provisioning, a key approval, the picker's rows, the first-run
answers) or, by the picker, of its settings layer
holds it exclusively from its read to its rename. A conf from before this
split still carrying an inline `context_discovered=`
line is read in place until the next discovery save writes the sidecar. On macOS a new
API-key profile stores its key in the login keychain (service `ccmorph`) when
`add` saves it, and keeps the mode-`0600` conf if that fails; plain `api_key` and
`token` values already in a conf move there on first use. The conf keeps
`keychain:<account>` and `profile.Read` resolves it, so no caller sees the reference.
New accounts are unique per item, not derived solely from the profile name.
New references target the login keychain explicitly; older name-based references
still use the keychain search list.
There is no separate shared registry file: `rm` and `mv` move or delete the
`.conf` and the profile directory together, discovered data, keychain items and
the shared bridge's `auth/.<name>.bridge*` files included, with no registry-prefix
bookkeeping. A login keychain reference travels with the renamed conf and `rm`
deletes the item it references. `add`
refuses orphaned private state left by a manually deleted configuration. Shared
conversation history survives profile removal. All `*.conf` are gitignored: they
carry credentials and never enter history.

**The key set is a contract, and the layout is one too.** Which keys a profile may
carry is decided in `profile.Read` (`profile/profile.go`) by type — one shared list, one list
per type, the `env.` allowlist, and the removed keys that report themselves and are
ignored. Unknown keys and wrong-type keys refuse the profile. `profile.conf.example`
is the same contract in human form: what it names must load, and every accepted key
must appear in it, both pinned by `TestTheProfileTemplateLoadsAndDocumentsEveryAcceptedKey`.
`ctxwindow.CanonicalConf` owns key ordering. Every writer uses it, including
`ctxwindow.SetContext` for `context_window.<model>` and `util config-store` for model, effort, mappings and
a first configure — so a file rewritten by any of them comes out in the same five
sections (connection, model choice, behaviour, context, machine-written state),
regardless of how it was hand-edited. Comments travel with the key line below them,
and a line the layout does not know keeps its place after the known ones.

### One state root, and the overrides that must reach all of it

The state root is `$CCMORPH_STATE_DIR`, else `$CCMORPH_HOME/config`, else
`$XDG_CONFIG_HOME/ccmorph`, else `~/.config/ccmorph`. Profile runtime state is
`profiles/<name>` **under that root**, not a sibling of `~/.claude`. Both
overrides therefore mean what they say: every reader — launcher, adapter, and
context resolver — derives the profile directory from the same root. Setting
`CCMORPH_HOME=<dir>` (or passing `ccmorph --home <dir> <command>`) redirects
all three roots into disjoint subdirectories of `<dir>` (`config/`, `state/`,
`claude/`), overriding `XDG_CONFIG_HOME`, `XDG_STATE_HOME` and `~/.claude` so
sandboxed environments with a read-only `$HOME` never touch `$HOME`. Overrides
select a location; changing one later does not move an existing state tree.

Fresh installs create only the profile root, with no legacy compatibility link.
Native `~/.claude` and the shared harness layer symlinked into it are untouched.
Each profile's secure storage follows its own `CLAUDE_CONFIG_DIR` (§2).
Uninstall retains profile state, as before.

| Type | What it sets | Backend |
|---|---|---|
| `sub` | OAuth subscription state | Anthropic |
| `token` | long-lived token | Anthropic |
| `apikey` | credential presented to the selected endpoint, optional `base_url` | Anthropic or any API-key gateway |
| `provider` | named provider sign-in and bridge | the selected provider |
| `proxy` | legacy alias for `apikey` that requires `base_url`; use `apikey` for new API-key profiles | same as `apikey` |

| Key | Applies to | Meaning |
|---|---|---|
| `type` | all | Required profile type from the table above. |
| `model` | all | Saved default model. |
| `effort` | all | Default reasoning effort: `low`, `medium`, `high`, `xhigh`, or `max`. |
| `effort.*` | all | Effort override for one model, written as `effort.<model>`. |
| `private` | all | `1` uses a temporary session view; its transcripts and session state are removed on exit. |
| `monthly_budget_usd` | all | Positive local monthly spend cap in USD. |
| `prepare_cmd` | all | Shell command run via `/bin/sh -c` on `ccmorph use` and before session launch. |
| `model_defaults` | all | `1` marks that the profile owns its model defaults. |
| `model_source` | all | `claude-settings` marks a saved model imported from `~/.claude/settings.json`. |
| `context_discovered` | all | Legacy inline discovered context limits, migrated to the sidecar on the next discovery save. |
| `email` | sub | Required account email. |
| `token` | token | Required long-lived token from `claude setup-token`. |
| `api_key` | apikey | Credential sent to the selected endpoint. |
| `base_url` | apikey | Endpoint URL; omit for native Anthropic. Required for the legacy `proxy` spelling. |
| `adapter` | apikey | `true` forces the translator; `false` forbids it. When unset, launch detects whether translation is needed. |
| `model_map` | apikey | JSON object mapping wire model IDs to gateway model IDs in the adapter. Keys cannot end in `[1m]`. |
| `provider` | provider | Required provider name. |
| `excluded_models` | apikey, provider | Comma-separated exact model IDs to hide from the picker. |
| `tag` | apikey, provider | Route label. |
| `env.*` | apikey, provider; mapping keys only on sub and token | `env.<NAME>` sets a launch environment variable. `ProfileEnv` defines the allowed names; subscription and token profiles accept only the `MappingEnv` subset. |
| `context_window.*` | apikey, provider | `context_window.<model>` pins a model's context limit to a positive token count, overriding discovery. |
| `window_sources` | apikey, provider | Comma-separated shipped context-window catalogues to consult for this route. |
| `usage_route` | sub, token, provider | `direct` disables the usage hook and its receipts without changing the upstream route. |

Removed keys (`transport`, `forward_ip`, `subagent_model`, `lean`, `role`) are
ignored with a warning. They no longer configure the launch.

The live subagent-model knob is `CLAUDE_CODE_SUBAGENT_MODEL`, owned by the
profile `.conf` as `env.` and passed in the launch environment (forces every
Task subagent to that model; `inherit` disables). Both gateway profiles set it
so bulk subagent fan-out does not run on the session's own model.

### The env lists and the sweep

The lists in `profile/envkeys.go` decide what a launch clears from its environment:

- `ProfileEnv` is the set of keys a conf may declare as `env.<NAME>`.
- `TuningEnv` (`CLAUDE_CODE_SIMPLE`, `MAX_THINKING_TOKENS`,
  `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC`) is a subset of it: client tuning that
  does not pick a backend or account. The shell's value **passes through** unless the
  profile declares the key. The launcher records the tuning keys it set in
  `CCMORPH_SET_ENV` (names only); a nested launch clears those, since they are the
  outer session's values, not the shell's. `CLAUDE_CODE_SIMPLE` is also cleared inside
  a Claude Code child session (`CLAUDE_CODE_CHILD_SESSION=1`; `CLAUDECODE=1` alone is set in every shell Claude Code spawns and does not count), because `claude --bare` sets it itself and
  no launch records it.
- `BackendEnv` (provider switches, base URL, API keys, OAuth tokens) is
  **always cleared** and is not declarable by a profile; the launcher sets its own
  credential and endpoint. `ccmorph _backend_env` prints it, answered before any state
  work, so the Remote Control add-on builds its strip list from this one list.

Every other key on `ProfileEnv`, plus `LaunchEnv` (keys a launch
sets for itself), is cleared unconditionally. The permit set and the clear set once
diverged: `MAX_CONTEXT_TOKENS`, `AUTO_COMPACT_WINDOW` and `AUTOCOMPACT_PCT_OVERRIDE`
were permitted but never cleared, so exporting one in a shell silently changed
compaction for every profile that omitted it.

Consequence: never remove a key from `ProfileEnv` to "clean up" an unused
setting. Removing it stops the value being cleared, which reintroduces the leak. A key
joins the tuning list only if a shell value is harmless to every backend.

`test_the_launch_sweep_clears_every_allowlisted_env_key` pins that behaviourally:
it exports every allowlisted key, enters the launch path against a stub `claude` that
reports what survived, and requires that no key survives except the tuning keys, which
must pass through. Asserting on the source
text instead proved nothing — an earlier version did, was defeated by a comment block
growing under its `grep -A6`, and would equally have passed with `unset` replaced by
`:`.

## 2. What is per-profile, and what is deliberately global

Profile files and launch environments select model credentials and backends.
MCP credentials (through capsules), settings, history, and tooling are **global on purpose**.

| Concern | Scope | Mechanism |
|---|---|---|
| Profile configuration and model credential injection | per profile | `~/.config/ccmorph/<name>.conf` + `~/.config/ccmorph/profiles/<name>/` |
| claude.ai sign-in and native secure storage | per profile | no launch sets `CLAUDE_SECURESTORAGE_CONFIG_DIR` except a private launch, which sets it to the real profile dir so the key is unchanged; otherwise Claude Code keys the keychain entry by the profile's `CLAUDE_CONFIG_DIR`; an interactive login stays in its profile and no other profile can see it. |
| MCP credentials | global | owned by MCP capsules (`~/.agents/mcp/<name>/state/`); every profile reaches the same local service, so one grant serves every profile and every agent. A remote OAuth MCP joins as a capsule, never through Claude Code's per-profile store. |
| Session history | global, merged per profile | every profile links `projects/`, `paste-cache` and `history.jsonl` into `~/.claude`, so `/resume`, the prompt history and pasted text see every profile's sessions (#177). A profile's pre-existing history merges into the store first, by copy-and-verify — destination-local temp file, fsync, size and hash read back, a `link(2)` publish that never overwrites — so a store on another filesystem, reached through a link, takes every file; the originals go only where nothing touched them since the walk, and only the dirs left empty are removed — a file that arrives mid-merge, or a line appended to a copied file, keeps the profile on its own dir for the next launch. Prompt history shares by appending, under one machine-wide lock beside the shared file, the records the shared file lacks (deduplicated, in their own timestamp order): the file's inode never changes, so concurrent merges and concurrent claude appends lose nothing. A same-name entry the store already holds wins unless it is a carried link giving way or a byte-identical duplicate; a divergent one is kept side by side in `projects.premigration.<pid>.<n>` and reported. A profile with a live session (`sessions/<pid>.json`, checked under the profile's setup lock) is left unchanged at launch — no swap, no failure — and merges at the next idle launch, because Claude Code's sandbox quarantines a replaced `projects/` and its transcript appends reopen by pathname. A merge that cannot complete leaves the profile on its own copy, logged, and the launch still succeeds. A profile whose `projects` links at the user's own store on another disk merges the same way, its disk left intact. A hop, or `--resume <id>` naming a session from anywhere, links that one transcript and its sidecar dir into the target (`carrySessionFor` (`cli/run_session.go`)); Claude Code appends through the link, so the history stays one file. |
| Adapter probe cache | **per endpoint**, shared across profiles | `.adapter-cache/<sha256(base_url)[:16]>.json`, beside the profile dirs — keyed by endpoint so a second profile on an already-classified gateway starts instantly; the stored `endpoint` is re-checked on read, so a moved URL or hash collision re-probes instead of mis-serving |
| Adapter runtime config and auth | per standalone or guarded adapter | mode-0700 directory under `${TMPDIR:-/tmp}`; removed when the adapter exits. The gateway daemon keeps its adapter config in memory and writes no temporary config directory. |
| Gateway adapter daemon (socket, lock, log) | single daemon per state dir — shared by every gateway profile, session, and model | The socket (mode `0600`) is `<state>/run/daemon.sock`. If the direct path is too long for Unix `sun_path`, the socket is `/tmp/ccmd-<uid>-<sha256(real_state_dir)[:16]>.sock`, independent of `TMPDIR` so all callers for the same state dir reach the same daemon. The lock and log stay at `<state>/run/daemon.start.lock` and `<state>/run/daemon.log`. Sessions hold streaming HTTP `POST /lease` connections over the Unix socket instead of per-adapter lock/users files (see [ADR-0002](adr/0002-single-daemon-leases-and-handover.md)). |
| `settings.json` | **generated** per profile | canonical `~/.claude/settings.json` + the profile's `settings.profile.json` layer + saved model defaults, written by `settings-compose` at launch; edits made to it are folded back into the layer — see [Launch contract](#launch-contract-arguments-pass-through) |
| Shared harness layer — `skills`, `plugins`, `commands`, `hooks`, `output-styles`, `rules`, `agents`, `session-env`, `file-history`, `CLAUDE.md`, `keybindings.json`, `settings.local.json`, `.i-have-adhd-always` | global | one manifest (`sharedDirs` and `sharedFiles = []string` in `cli/store/profile_links.go`), symlinked into `~/.claude`. Dirs are created-and-linked even while empty, so content installed later reaches every profile; a file appearing in `~/.claude` after a profile existed is linked by the next launch's setup pass. A profile-local REAL dir is merged into the shared store and linked only for the mergeable stores — `rules`, `agents`, `session-env`, `file-history`, `paste-cache` — never overwriting an existing entry (a divergent same-name file is parked beside the profile dir and reported, and the originals go only after every file verified). Links move as links, not followed (a symlinked dir is one link): an absolute link as is, a relative one rewritten to an absolute path — into the shared store when its target is inside the migrated tree, else to the target's physical path — and its original is removed only once the new link exists; one that resolves nowhere, or cannot be created in the store, is parked with the divergent keeps in `<name>.premigration.<pid>.<n>` and reported, to be reconciled through its owning tool instead. A profile-local real file is a deliberate override, respected. Claude may persist the profile spelling used during installation in its plugin indexes; `NormalizePluginIndexIn` maps only those stale `installLocation`/`installPath` prefixes back to an existing canonical `<claude-home>/plugins` target. It never changes source URLs, package metadata, or missing targets. |
| Translator instance | in-process in each daemon-hosted adapter | each profile and conf stamp shares one adapter and, when translation is needed, its in-process translator across all sessions and models. Native endpoints use no translator. On the daemon path, only provider bridges spawn an external translator or driver child. Outside the daemon, standalone and guarded adapters can launch an external translator child (`adapter/adapter.go`). |
| MCP servers | per profile | each profile keeps the `mcpServers` it was seeded with at provision (or added via `claude mcp add`); nothing projects an external set onto it at launch. |

### Launch contract: arguments pass through

`ccmorph run <profile> [arguments]` passes the caller's arguments to Claude Code
unchanged, with these exceptions:

- A hop supplies the resume arguments for its own relaunch.
- On a new session, ccmorph inserts the saved `--effort` if the caller omitted it
  and Claude Code advertises the flag.
- On resume, ccmorph can restore the recorded `--permission-mode` (or the
  supported bypass flag), unless the caller specified permissions or `--restricted`.
- A lone `version` becomes `--version` (#650). `ccmorph run -a` passes the word
  through as a prompt.

Launch state also reaches Claude Code through the two channels it reads at
every entry point — a session, any subcommand, the sessions Remote Control spawns:

| State | Channel | Why |
|---|---|---|
| Profile | `CLAUDE_CONFIG_DIR=profiles/<name>` | Claude Code's only user settings root |
| Endpoint, credential, launch model, per-session compaction budget, advisory text | process environment (`ANTHROPIC_BASE_URL`, `ANTHROPIC_API_KEY`, `ANTHROPIC_MODEL`, `CLAUDE_CODE_AUTO_COMPACT_WINDOW`, `CCMORPH_ADVISE`) | per launch; nothing on disk, parallel sessions never collide |
| Canonical settings, profile layer, saved model and effort defaults, the default model's `autoCompactWindow`, a static advisory `SessionStart` hook | generated `profiles/<name>/settings.json` | per profile; read natively everywhere |

Verified **[wire]** against Claude Code 2.1.283 with a recording gateway:

- `ANTHROPIC_MODEL` beats the `model` setting, a caller's `--model` beats the
  variable, and the variable re-forces a routed model on `--resume` (without it the
  resumed session fell back to Claude Code's own default).
- `CLAUDE_CODE_EFFORT_LEVEL` beats `effortLevel`; the binary states that
  `CLAUDE_CODE_AUTO_COMPACT_WINDOW` takes precedence over `autoCompactWindow`.
- A settings file's `env` block **beats the process environment**, so the generated
  file never carries a variable the launch sets itself.
- With `CLAUDE_CONFIG_DIR` set, `~/.claude/settings.json` is not read at all — hence
  the generated file.
- `--settings` before `remote-control` is refused outright ("not carried over to the
  sessions Remote Control starts") — the reason argv injection was abandoned.

**Generation and edit tracking** (`settings-compose`). Under a lock, each launch
first folds pending edits — the difference between `settings.json` and the copy last
written (`cache/settings.base.json`) — into `settings.profile.json`, before any reader
consults the layer; removing a key that came from canonical settings is recorded as
a removal. It then writes `settings.json` = canonical + layer + saved defaults, only
when that changes, keeping the previous version in `backups/`. Keys ccmorph renders
from the conf (`model`, `effortLevel`, per-model effort, tier mappings,
`availableModels`, the advisory hook) are never folded, so an in-session `/model`
choice stays session-local as before. A missing `settings.json` is regenerated, never
read as removals. On the first launch after upgrade the old `settings.json` — which
was the profile layer — becomes `settings.profile.json`. A projection that cannot
write (a sandbox denying new files) warns and the session starts on the previous
generated file; per-launch state still arrives through the environment. It refuses
(exit 3, and the launch refuses with it) when that file does not already carry the
profile's linked policy — one that appeared since it was generated, or one that
cannot be read — because such a fallback would run the session without the sandbox
the policy configures.

**Compaction budget.** The profile default model's derived budget is written as the
native `autoCompactWindow`, so the user's `/autocompact` keeps working. Any other
launched model (explicit, picked, resumed) is per-session: parallel sessions share
one `settings.json`, so its budget rides `CLAUDE_CODE_AUTO_COMPACT_WINDOW` unless the
user saved a budget, which always wins.

**A caller's `--model` is never rewritten.** ccmorph used to swap an explicit
`--model claude-…` for its `[1m]` id on a 1M route; it now leaves the flag as typed
and names the `[1m]` id on stderr. Models ccmorph chooses itself (the default, the
picker, a resume) still launch with the derived id.

**The plugin the launch loads is also a channel back.** Every launch points
`CLAUDE_CODE_PLUGIN_DIRS` at `share/claude-plugin` (the `/ccmorph:hop` command
comes from there), and that plugin's `SessionEnd` hook writes the ended
session's id to `$TMPDIR/ccmorph-session-end.<claude pid>` — only for a session
a user attended on a profile, so a `--print` or background run records nothing.
The launcher reads and removes that file the moment its claude exits and prints
the command that resumes the session on that profile; after a hop the final
pass's line names the profile the session ended on. A launcher that died
before reading leaves reaping to gc-stale, a minute old like every other
TMPDIR record, and a record that is not a session id reads as no session (#285).
The hook also keeps Claude Code's own input, whose `transcript_path` names where
that session's conversation is, in `ccmorph-session-end.<claude pid>.json`. When
that transcript holds no conversation — the session was closed before its first
message, or was a resume of an id Claude Code could not find — no line prints,
since the command could only fail with "No conversation found" (#359).

### Interactive selection is one flag, resolved per verb

`ccmorph run -i` resolves one saved profile through a credential-free `fzf`
list, then enters the same launch pipeline as an explicit profile name. The
sentinel is never stored or passed to Claude Code, and selection never changes
the saved default. With no `--model` given, `-i` resolves the profile first
because the selected profile owns the endpoint and credential used for model
discovery. Model discovery uses the same direct-first route resolution as launch,
so profile and model selection do not diverge across process boundaries.

The same flag applies to `set`, `get`, `inspect`, `use`, `login`,
`config`, `models`, `doctor`, and `hop`. Existing default/report
semantics stay unchanged when the flag is absent; an omitted model/effort value
opens its picker. `set` and `get` also offer their setting names when omitted.
`rm` and `mv` remain explicit-target operations, never inferred from a menu.

All ccmorph-owned prompts use the Go UI in `cli/ui/`: a native ↑/↓ menu or fzf search
over tab-separated ID/label/description rows, line input with hidden credential entry,
and a confirm whose default is No. It holds no profile or persistence logic.

Native selection uses one Claude Code-style layout for sign-in, settings,
effort, and confirmation: orange headings, lavender chevrons, gray descriptions,
and blank-line spacing. Layout has one left edge: headings, labels, hints and
numbered indexes start after a two-cell margin, and only the `❯` pointer hangs in
it. Descriptions start a fixed four-cell gap after the widest label. Headings,
rows, hints and the one-line `Title › choice` receipt are fitted to the terminal
width in cells, measured in UTF-8 even under a byte locale; the choice keeps
priority over the title. Output that is not a terminal is never truncated.
Help and `inspect` share one two-column grid. The palette comes from the installed Claude Code 2.1.278
dark-theme roles; native ANSI and fzf colors derive from the same values. Profile and all model selectors use the
single `fzf` adapter, including Claude aliases and unavailable-list keep/custom
choices. Both adapters share label rendering, column widths, and theme tokens.
Only the module handles key reads, terminal modes, cursor movement, and fzf argv.
It is Go code compiled from `cli/ui/` into `libexec/ccmorph-core` like every other
verb; no UI script ships beside the binaries.

`TERM=dumb` and search without fzf use the module's numbered renderer. `NO_COLOR`
removes styling. A selection needs a terminal: when neither stdin nor `/dev/tty`
can carry the picker, the picker is not launched at all, and the command prints
`ccmorph: selection needs a terminal; pass the value directly` with the offered
rows and a non-zero exit status — a script, pipe or CI job never waits for keys
that cannot arrive, and no answer produced without a terminal is taken (#725).
Esc/EOF cancels selection; confirmations never default to Yes.
Menus go to stderr, selected IDs alone to stdout. The Go input API returns the
answer and status directly: `Input` returns `(string, int)`, with `0` for an
answer and `1` for cancellation. Its plain line reader returns `(string, bool)`.
Hidden input disables echo before displaying its prompt. Explicit arguments
and the existing piped configuration sequence retain their behavior.

`add` offers profile types and discovered providers, then only the corresponding
sign-in fields. `config` separates model/effort from connection editing.
The picker builds model choices in `(*configFlow).valueRows` (`cli/menus.go`).
For API-key profiles, `GwModels` (`cli/ops/model_listing.go`) builds rows from
the endpoint's model listing. Subscription/token profiles use Claude aliases;
provider profiles reuse saved rows. If discovery fails, you can still keep the
current default or enter a custom ID. No versioned model catalogue is embedded
in the UI.
Cancellation writes no pending configuration. Claude Code's native `/model`
menu remains vendor-owned; ccmorph supplies supported configuration only.

### settings.json is layered, not global

Claude Code reads the generated `settings.json` under the profile's
`CLAUDE_CONFIG_DIR`. The profile layer overrides canonical settings during
[launch composition](#launch-contract-arguments-pass-through), and tracked edits
to the generated file are folded back into that layer on the next launch.

- A change to `~/.claude/settings.json` reaches profiles on their next launch
  unless their layer overrides or removes the changed key.
- `doctor` recognizes profiles by their `*.conf` files, not by leftover settings
  directories. It ignores an orphan directory; `doctor <name>` reports
  `no profile '<name>'` if the conf is gone. Plain `doctor` reports the same
  error if the selected default still names that profile.

### Host opt-ins live in `local.sh`, never in shipped source

The `ccmorph` command reads `~/.config/ccmorph/local.sh` if it exists: `NAME=value`
lines, optionally behind `export`, quoted as in a shell. If any line requires shell
evaluation, the whole file is left unapplied. Help and version skip the file.
`doctor` uses `loadLocalProxy` to apply only proxy and exemption variables.
`doctor check` re-applies them via `leaveEdge` when it leaves a Remote Control edge.
The file is gitignored and never ships. It is the single seam where a host's own tooling
opts into optional behavior without the product carrying any knowledge of that
tooling. Host opt-ins via `local.sh`: `CCMORPH_PRELAUNCH`, naming an executable
to run before launch. ccmorph runs it in its own process group (`Setpgid`).
When the script exits, ccmorph immediately kills any backgrounded descendants
that are still in that group.
A fresh install has no `local.sh`, every opt-in defaults off, and no tracked
source names this host's layout; `test_source_carries_no_host_specific_defaults`
pins that. A hardcoded institution path in shipped code is contamination; an
env var read from `local.sh` is the fix.

**Trust boundary.** `local.sh` is configuration, not code: the `ccmorph`
command reads it as `NAME=value` lines (optionally behind `export`) and never
runs it. Single quotes are literal; double quotes and bare words expand `$NAME`
and `${NAME}`, and a bare word expands a leading `~`. A line that only a shell
could evaluate (a command, control flow, `$(...)`, `${NAME:-x}`, a backslash,
an unquoted space) is named on stderr and the whole file is left unapplied,
because the assignments around it may depend on it; nothing in it ever runs.
`CCMORPH_*` opt-ins, `export`ed names and names already in the environment
reach the process; other plain assignments only feed later lines. `help` and
`--version` skip the file. `doctor` applies only proxy and exemption variables
via `loadLocalProxy` when there is no inherited HTTPS proxy. `doctor check`
re-applies them via `leaveEdge` if it clears the edge proxy. The file cannot move
the state root. `TestLoadLocalRunsNothingAndAppliesNothingWhenALineNeedsAShell`
pins this.

### Runtime logging is ephemeral and optional

Launch and adapter stderr go to `${TMPDIR:-/tmp}/ccmorph-$UID.log`, not durable
state under the home directory. A sandbox may deny writes across directory trees;
a shell redirection to an unwritable log fails before the adapter process starts.
The adapter therefore probes the log path first and falls back to `/dev/null`, so
optional diagnostics can never become a launch dependency.

The one exception is the auto-spawned gateway adapter daemon's own stderr: it
is shared across leased gateway sessions, so it logs to
`<state>/run/daemon.log` (`DaemonLogPath`), never into the log of the launch
that happened to spawn it.

### The isolation boundary is the credential, not the profile

What isolation protects is **authority to spend**. So the unit that must not be
shared is a credential domain, and profiles inside one domain may share its
endpoint freely.

| Domain | Credential | Endpoint | Shared by |
|---|---|---|---|
| Local models | **none** | ollama on port 11434, direct | any number of profiles — safe |
| Codex | OAuth token in `~/.cli-proxy-api` (one file) | dedicated cliproxyapi `:<translator-port>` | `codex` alone |
| Private gateway | API key held in the profile conf | one shared daemon-hosted adapter per profile (credential domain + conf stamp), serving every model on that gateway | `gateway` alone |

Two consequences that look contradictory until the rule is stated:

- `codex` and `qwen` sharing `:<translator-port>` **was** a violation — cliproxyapi's inbound
  `api-keys` is instance-wide, so the credential-free profile held the key that
  spends the codex account.
- Several local profiles sharing ollama is **not** a violation. There is no
  credential, therefore no authority to leak. Giving each local model its own
  process would be machinery with no invariant behind it.

The visible symptom that started this — a foreign model in the picker — is a
consequence of multi-tenancy, not the reason to fix it. Local profiles listing each
other's models is expected and useful, because they are one domain.

### Adding a local model

Local models are model-addressed, not credential-addressed, so a new one is a
profile and nothing else. No change to `codex` or `gateway`, no new service.

1. `<name>.conf`: `type=apikey`, `base_url=http://localhost:11434`,
   `model=<ollama tag>`, and a placeholder `api_key` (ollama ignores it).
2. No adapter setting is needed. ollama answers `/v1/messages` itself **[wire]**;
   automatic launch classification keeps the native path. A future local server
   speaking OpenAI only is handled by the same automatic adapter path.
3. Nothing. `LaunchWindow` reads `num_ctx` from the endpoint's own
   `/api/show` at launch, so an authored copy could only drift from it.
4. Nothing else required — an unprobed tag is clamped to Claude Code's 200,000
   default. Optionally, the context resolver records
   a manual `context_window.<tag>` override in that profile's `.conf` ahead of
   any glob a discovered entry might match.

Both use `num_ctx`, not the model's advertised context length. The two
`qwen3-coder` tags serve 65,536 and 16,384 while both advertising 262,144, and
ollama truncates silently — so the advertised figure over-promises without erroring.

## 2b. Reaching a private endpoint

**ccmorph ships no transport.** Bridging to an endpoint this process tree cannot
dial is a separate product: it starts a local CONNECT proxy, and the caller runs
`HTTPS_PROXY=http://127.0.0.1:<port> ccmorph run <profile>`.

ccmorph's whole duty is to pass that ambient value through **unchanged** —
`HTTPS_PROXY`, `https_proxy` and `NO_PROXY` reach the Claude child, the adapter,
`ccmorph-core adapter`'s built-in translator, model listing, and `ccmorph models probe`
exactly as exported; a `settings.json` spelling of any proxy URL or `NO_PROXY`/`no_proxy`
var is stripped on projection so it never overrides what the launch exported. `HTTPS_PROXY` is deliberately absent from
`ProfileEnv`, so [the launch sweep](#the-env-lists-and-the-sweep)
never clears it. Nothing sets or blanks it for the adapter, the bridge or a
probe. The one launch that sets it is a native session with the router on: it
gets `HTTPS_PROXY`, `https_proxy` and `NODE_EXTRA_CA_CERTS` for its own per-run
agent proxy (see [the agent proxy](#6b-subagent-router)); the
person's own `HTTPS_PROXY` then becomes that proxy's upstream, not the
session's.

Readiness probes for ccmorph's own adapter and provider bridge connect directly
to `127.0.0.1`. The Go HTTP clients in `adapter/probe.go` and
`util/bridge/bridge.go` use an `http.Transport` with `Proxy: nil`, so the
ambient proxy is not consulted and the proxy environment stays unchanged.

A profile's own `env.CCMORPH_UPSTREAM_PROXY` is an explicit route for that profile's
session and wins over an inherited `NO_PROXY` exemption for its upstream; loopback
is still dialed directly. Ordinary clients without that knob keep the ambient
`NO_PROXY` contract above.

**Why the seam is gone.** Until 2026-10 a profile could declare `transport=<token>`
and ccmorph called out to a host runner to open the crossing. Every consumer then
had to be handed the resulting proxy explicitly — and each of those sites spelled
the hand-off as `HTTPS_PROXY=""`, which **blanks** an
ambient proxy when no runner ran. A user who had already bridged correctly got
their proxy deleted by the tool that was supposed to use it. Removing the seam
removes the override: there is one value, the caller's, and it is never rewritten.
`test_shipped_surface_never_names_the_transport_product` pins the boundary from
this side: ccmorph ships no transport file, path, or even name.

A conf still carrying `transport=` keeps launching: `profile.Read` prints one line
naming the replacement and ignores the key.

## 3. The adapter

Claude Code speaks exactly one dialect: Anthropic `/v1/messages`. A gateway that
also serves OpenAI-shaped models needs translation. Automatic launch classification
selects native pass-through or `ccmorph-core adapter`; nothing about it is specific to
a vendor or model list.

Lifecycle, per adapter (shared by every session and model of one profile):

1. Read endpoint and credential from the profile via `ccmorph _env`.
2. Ask the endpoint what it serves. Discovery must **not** send
   `anthropic-version`, or proxies rewrite non-Claude ids into
   `claude-fable-5-dd-<reversed-id>` **[wire]**.
3. A fresh terminal launch without a saved model opens the existing model picker.
   Use a declared or cached per-model dialect when present; otherwise check only
   the selected model, using the serving client's URL convention. Headless launches
   without usable metadata/cache ask for an explicit model instead of probing the
   whole catalogue. Cache proven results.
4. Inside the single `ccmorph` daemon (`ccmorph serve` when supervised, or auto-spawned `ccmorph-core daemon`), start an in-process `translator.Handler` and in-process `shim` (`adapter.StartInstance`) for the profile — zero child `translator`, zero `tether`, and zero temporary `config.json` on disk.
5. Hand the profile's loopback port back over the owner-only Unix control socket (`run/daemon.sock`) on a streaming `/lease` connection.
6. Rewrite `ANTHROPIC_BASE_URL` to that port, then launch Claude Code.

Steps 4 and 5 run once per profile and conf stamp (a rotated key or `base_url` evicts the cached instance once drained, and an upgraded binary drains an auto-spawned daemon smoothly by unlinking `daemon.sock` so new launches start on the new binary while active sessions finish). Each launch holds its `/lease` Unix socket connection open for the life of the session (`role="session"` for the launcher's own profile, `role="subagent"` for router subagent picks so `ccmorph hop` ignores subagent routes, #1022). Closing the lease or killing the launcher (`SIGKILL`) closes the socket immediately via the kernel, releasing the lease with zero `route-hold` child processes and zero `.adapter.*` flock files. `ccmorph hop` and `ccmorph sessions` query `GET /sessions` on `daemon.sock` (falling back to `ops.SessionAdapter` in `cli/ops` for private guarded adapters). When supervised via `ccmorph serve --listen ...`, the same daemon serves external `/p/<profile>/...` HTTP clients and local `daemon.sock` leases from one process; an auto-spawned daemon exits cleanly after an idle grace with zero active adapter leases and zero in-flight routed requests. Provider bridges (`cliproxyapi`) keep their shared bridge lock. `--parent-pid` stays for guarded ticket launches and tests; `--port` runs until signalled.

`Drain()` and the unsupervised idle exit (`expireIdleDaemon`) both require
zero active adapter leases and zero in-flight routed requests
(`routes.InFlight() == 0`) before shutdown. `ReleaseLease` and `routesIdle`
recheck both conditions when the last lease or routed request finishes, so
whichever finishes last completes a pending drain.

```
  [stopped]
      |  ensureDaemonRunning() acquires flock(DaemonLockPath), spawns daemon
      v  with inherited CCMORPH_DAEMON_LOCK_FD (or `ccmorph serve` binds TCP first)
  [starting]
      |  StartControl() binds 0600 run/daemon.sock, arms idle timer (auto mode),
      v  releases DaemonLockPath
  [serving: adapter leases and routed requests]
      |  POST /lease streams over the Unix socket and cancels the idle timer
      |  /drain seals admission and unlinks daemon.sock immediately;
      |  idle expiry seals admission only when both counts are zero
      v
  [draining]  (new /lease -> HTTP 503 + X-Ccmorph-Draining: 1; client retries)
      |  both counts are zero: mark closed under d.mu
      |  bounded http.Server.Shutdown() + adapter instance Close()
      v
  [stopped]
```

See [ADR 0002](adr/0002-single-daemon-leases-and-handover.md) for the full
handover and lock-FD contract.

### The long-lived endpoint form

A launch is per session. A non-Claude client that outlives sessions — Hermes
— needs a fixed address and a fixed credential instead, on the same adapter:

```
ccmorph-core adapter <profile> --auto --model <id> --port <n> --inbound-token-file <path>
```

Loopback only, like every route the adapter serves. The port is served exactly
as given, and refused up front when out of range (1024–65535) or already
taken; from validation until the shim binds it stays reserved, so no other
process can take it mid-startup and collect the readiness probe's credential,
and the adapter can never health-check a stranger's server and report it as
its own **[test]**. The token file must be a regular `0600` file owned by
the user holding at least 32 characters; anything else — a symlink, a broader
mode, a shorter file, control characters — is refused before anything
starts **[test]**. The
token is never printed: a service's stdout may be redirected to a file, so
unlike a minted per-launch token there is no `TOKEN=` line **[test]**. At the
shim the client's token is swapped for the profile key, and the shim's
outbound rules below apply unchanged — the same task-tag, hooks and
identifier handling as every other profile's traffic **[test]**.

Without `--parent-pid` the adapter runs until signalled; running it as a
service is the caller's job, not ccmorph's.

### Why a credentialled endpoint gets its own instance

The built-in translator's inbound `api_key` is instance-wide (just as
`cliproxyapi`'s inbound `api-keys` is for provider bridges), so an instance
shared across credential domains lets one profile spend another's credential. A
profile holding a credential therefore gets its own instance, with its own key
as the inbound key — nothing new is minted and no second credential exists on
disk beyond the rendered config. This is the mechanism behind the boundary rule
above; it is not an argument for one process per profile.

### Supervision details that were each a bug once

- Signal handling runs in Go (`cli/launch.go`): while Claude Code is running,
  `SIGINT` and `SIGQUIT` belong to Claude Code's foreground terminal group (so
  interactive Ctrl-C never unwinds the relay loop or loses a queued profile
  hop), and `SIGTERM`/`SIGHUP` are forwarded to the child; before Claude Code
  starts, all four signals cancel in-flight pre-launch waits (reachability
  probes, hooks, provider bridge startup, and daemon leases). The launcher gives
  the launch a bounded wait to finish, then stops its helpers and exits.
- `SIGHUP` is trapped so `tmux kill-session` runs helper cleanup instead of
  leaving credentials or detached helpers behind.
- `--parent-pid` watchdog: a private guarded adapter started with it exits when
  that launcher process dies; shared gateway adapters instead run inside the
  single daemon and evict after their last streaming `/lease` disconnects
  **[test]**.
- Adapter reconciliation happens **inside** the relay loop, because a hop changes
  the profile and therefore the required instance.
- **The single daemon runs locally** on loopback, auto-spawned in its own session
  (`Setsid`) so one launcher's terminal signals cannot kill adapters leased by
  other sessions, or supervised via `ccmorph serve`; it inherits the ambient
  environment of the process that started it (including any ambient proxy, while
  per-profile `env.CCMORPH_UPSTREAM_PROXY` overrides the route per adapter). Only
  the Claude child of a router-on or budget-guarded launch gets the local agent
  proxy **[test]**.
- **A subprocess that must REACH the endpoint asks for the route, not just the
  environment.** `ccmorph _env` answers "what does this account launch as", which
  for every type but `provider` is also enough to dial it. A `provider` has no
  endpoint until its bridge process runs, so `ccmorph _route_env` prints
  `CCMORPH_ROUTE_HANDLE` naming the profile's **shared** bridge — the one a
  session of that profile runs, started only when none does, never a second one
  beside it — and a holder process keeps the route's use of that bridge until
  `ccmorph _route_stop <handle>` retires it, so the last session out or a
  sibling route's retirement cannot stop the bridge under a live route. The
  holder keeps none of the caller's streams, so a caller capturing the route
  env's output sees it end when the env process exits. A hold that never lands
  refuses the route outright rather than leave it unprotected, and a retirement
  preserves the record of a bridge that replaced the handle's own **[test]**. It
  signals the bridge only while the process table shows it running the handle's
  config, and the holder only while the table shows the ccmorph-core executable
  running `util route-hold` on the route's users file, so neither a PID the
  system reused nor a program whose arguments carry the same words is ever
  stopped **[test]**.

### When no translator is needed at all

Automatic classification keeps native endpoints direct. Local ollama serves
`/v1/messages` and answers 200 **[wire]**, so a profile pointed at it runs
`type=apikey` straight to `http://localhost:11434` with a live turn confirmed and
zero adapter processes.
The adapter's own classification is the tell — it labelled both ollama models
`anthropic`, i.e. it would have proxied Anthropic to Anthropic and translated
nothing.

`codex` remains on the shared brew `:<translator-port>` because its upstream authenticates by
OAuth held inside that instance's config, which a profile-rendered config cannot
reproduce. That is a real constraint, not a preference.

Isolating `qwen` off `:<translator-port>` was worth doing for a reason that is not tidiness.
cliproxyapi's inbound `api-keys` is instance-wide, and `codex` and `qwen` were
probed to present the **identical key string** (same sha256), each able to drive
the other's backend. `qwen` needs no credential at all, so it was holding the one
key that can spend the codex account. Moving it to ollama removes that reach;
`:<translator-port>` now serves one profile, so the shared key is no longer shared.

`adapter` is valid on `apikey` and tolerated on legacy `proxy` profiles. It
describes the endpoint's dialect, which does not depend on how the endpoint
authenticates — and the launcher already read it for either type, so only
validation had disagreed **[test]**.

### What the shim changes in an outbound request

First-party targets keep their server tools and `cache_control` markers.
On non-first-party model endpoints, the shim drops Anthropic server tool
declarations and their message history by default (a profile can opt in to
keeping Advisor). For non-Claude models, it also makes `cache_control` markers
portable by removing Anthropic-only fields such as `ttl` and `scope`. These
rewrites run before request hooks (see `shim/server.go`).

| Profile key | Shim flag | Effect |
|---|---|---|
| `env.CCMORPH_RANDOM_DEVICE_ID=1` | `--random-device-id` | On `POST /v1/messages` and `/count_tokens`, `device_id` inside `metadata.user_id` (a JSON string) becomes a random 64-hex value minted once per session and stable within it (keyed by the session id, held in memory only). `session_id`, `account_uuid`, every other key and every header are untouched, so prompt caching and gateway affinity do not move. A body it cannot parse, or whose `user_id` is not that JSON shape, goes upstream byte-identical. |
| `env.CCMORPH_MASK=1` | — (`CCMORPH_MASK` in the shim's environment) | On `POST /v1/messages` and `/count_tokens`, secrets, passwords and personal data (HKID, card, `+852`/`+86` phone, email) in system text, message text, tool input and tool results become `{{KIND_<12 base32>}}`, an HMAC of the value under the install key `$XDG_STATE_HOME/ccmorph/mask.key` (0600), so the same value is the same placeholder in every turn and across relaunches. Every value found is masked wherever it appears in the request. Replies have each placeholder put back in text and tool input, streamed (a delta ending in a possible placeholder start is joined to the next delta of its block) or not. Thinking is neither masked nor restored, so signatures stay valid. Values live in memory only. A body masking cannot read is refused with a 503 and nothing is sent. `env.CCMORPH_MASK_COMMANDS=<regexp>` adds password commands whose one-line output is masked whole, beside the built-in `op read`, `op item get --fields/--reveal`, `security find-*-password -w`, `bw get password` and `pass show`. Shim code: `shim/mask.go` **[test]**. |

Gateway quirks live in `quirks/`, which imports `shim` (never the
reverse); `ccmorph-core shim` passes `quirks.FromEnv()` to `shim.Main`. Each
rule is decided by the request's structure or the HTTP status, never by a gateway's
error text. Always on: a `tool_reference` inside a `tool_result` whose `tool_name` the
request does not declare in `tools` becomes a text block (declared references and every
other byte stay), and a 400 on `POST /v1/messages` with nothing yet sent downstream is
resent once with `thinking` and `redacted_thinking` blocks removed from assistant turns
(`Hooks.ResendBody`; not a transport retry, not counted by the breaker; when the resend
is refused with a non-retryable 4xx too, the client gets the first 400, and a retryable
429 is passed through and counted by the breaker) **[test]**. Profile keys, ferried as `CCMORPH_*` env: `env.CCMORPH_AFFINITY_HEADER=<name>`
sends the session id in that header, `env.CCMORPH_USER_AGENT=<template>` sets the outbound
`User-Agent` from the client's `claude-cli` version. For passthrough entries,
`adapter/render.go` reads `Hooks.TranslatorUserAgent` in-process in `shimUserAgent`
via `quirks.FromGetenv` **[test]**. `env.CCMORPH_QUIRKS=off` gives the shim no hooks
at all (no repair, no resend, no affinity header, no User-Agent rewrite) **[test]**.

### Transport retry and the provider breaker (direct route only)

In `frontDirectly`, the adapter sets `shim.Options.RetryTransport` in-process.
It leaves shim retries off on the translator path because the built-in translator's
`request_retry` (default `3`) retries 408, 429, 5xx
and pre-stream transport failures. On a 429, 5xx or
refused connection — and only before the client has any byte — the shim resends the same
body to the same target twice, waiting a random interval each time (full jitter, up to
0.5 s then 1 s; `CCMORPH_RETRY_BASE` sets the base and the tests set it to a
near-zero value). A stall is
not retried: it already waited the stall timeout and Claude Code retries it itself
**[test]**. Each retry is the same bytes to the same target, so no retry can move a call
to another model or provider, and the tier cannot change under load **[test]**.

Three requests whose reply was a retryable status, or whose transport failed before any
reply, and that **still failed after their retries**, within 5 minutes, open a per-shim —
that is, per-provider — breaker for 10 minutes. While it is open the shim answers a
readable 503 without sending the request upstream (a route it has not seen may still cost
one model-catalogue read before that answer); the next real request past those 10 minutes
is the probe, and success closes the breaker while failure reopens it. No synthetic test
call is ever made, and the state is in-process only (a relaunched shim starts closed)
**[test]**. The breaker reads the reply's status, not the stream, so a 200 that breaks
mid-stream neither counts as a failure nor keeps a failure history alive — the streaming
path is deliberately unchanged here. Counting failed requests rather than attempts is what
keeps a blip from taking a single-provider route offline.

### Usage accounting (sidecar, export, and native hook)

Gateway shims write one metadata-only JSONL row per response under `$XDG_STATE_HOME/ccmorph/usage` (default `~/.local/state/ccmorph/usage`), and native subscription/token/provider profiles record rows via the `ccmorph-core usage-row` hook without changing their network path. See [Usage sidecar, billing export, and native usage hook](architecture/usage-ledger.md) for the full schema, compaction lock protocol, receipt export, and hook contract.

## 4. Dialects

Probed in preference order, cheapest translation first. The tool shape differs
between the two OpenAI dialects and getting it wrong yields a confident
misclassification:

| Dialect | Endpoint | Tool shape |
|---|---|---|
| `anthropic` | `/v1/messages` | Anthropic |
| `responses` | `/v1/responses` | flat `{"type":"function","name":...}` |
| `chat` | `/v1/chat/completions` | nested `{"type":"function","function":{...}}` |
| `chat-noreason` | `/v1/chat/completions` | as `chat`, minus `reasoning_effort` |

The Anthropic probe must not force `thinking: adaptive`. Claude Code adapts
thinking per model for ids in its own catalogue; forcing it made
`claude-opus-4-5`, `claude-sonnet-4-5` and `claude-haiku-4-5` report "adaptive
thinking is not supported" and look unusable when all three work **[wire]**.

Rejecting a parameter is not grounds for dropping a model. The built-in
translator (`ccmorph-core translator -config config.json`, `translator/`) reads
snake_case JSON (`host`, `port`, `api_key`, `upstream`, `openai_base`, optional
`proxy_url`, `user_agent`, `request_retry`, and `models` entries with `name`,
`dialect`, optional `max_tokens` and `nothink`):

- The four wire formats are `anthropic` (Messages passthrough), `chat` (Chat
  Completions), `responses` (Responses), and `gemini` (GenerateContent or
  streaming GenerateContent). A request uses only one codec.
- `dialect: "chat-noreason"` omits `reasoning_effort` on outbound Chat requests.
- `max_tokens` clamps each model's cap to its own stated limit, read from that
  model's error text rather than assumed.
- `nothink: true` sets `thinking: {"type": "disabled"}` on Anthropic-dialect
  routes only.
- Mid-conversation `role: "system"` messages are folded to `role: "user"`.
- No YAML, no `cloak` option, and no `payload.filter`/`payload.override` rules
  are rendered for `apikey` routes.

### Translator config and provider-bridge settings

The built-in translator replaces `cliproxyapi` for `apikey` gateways:

| Setting | Owner | Behaviour |
|---|---|---|
| `request_retry: 3` | `translator/server.go` | retries 408, 429, 5xx and pre-stream transport EOF/errors |
| `proxy_url` | `translator/server.go` | explicit upstream proxy (`CCMORPH_UPSTREAM_PROXY`), skipped for loopback upstreams |
| `user_agent` | `adapter/render.go` | set for Anthropic passthrough entries by `shimUserAgent`, which reads `Hooks.TranslatorUserAgent` in-process via `quirks.FromGetenv` |
| `max_tokens` / `nothink` | `translator/codec.go` | per-model cap clamp and Anthropic-only thinking disable |
| `antigravity: sensitive-patterns-replace` | `util/bridge/bridge.go` (provider OAuth `cliproxyapi` only) | **version-gated, floor 8.0.70**. Rewrites the Claude Code system-prompt lines Antigravity answers with 429 RESOURCE_EXHAUSTED (identity, security and pasted-content lines). Below the floor the section is omitted and the bridge prints `upgrade cliproxyapi`. |
| `display-name` on `oauth-model-alias` | provider OAuth `cliproxyapi` only | not written by the adapter |

### Gemini thought signatures on the chat path (#646)

Gemini 3 and later reject a tool turn unless each `functionCall` comes back with
the `thought_signature` the model issued for it (Vertex answers `400 ... missing a
thought_signature in functionCall parts`). Behind a chat-completions gateway the
signature arrives in `choices[].delta.reasoning_details[]` or
`tool_calls[].extra_content.google.thought_signature`.

The built-in translator emits thinking blocks only for real reasoning text. Tool-call metadata
(`extra_content`, `reasoning_details`, and Responses `reasoning` items) is
retained in a bounded in-process sidecar (`sidecar`, capped at 4096 entries)
keyed by `(model, tool_id)` inside `translator/sidecar.go` and reattached on
subsequent turns. On outbound Chat requests to Gemini models (`isGeminiModel`),
`normalizeGeminiSignatures` fills any missing `extra_content.google.thought_signature`
with `"skip_thought_signature_validator"` when no `reasoning_details` tool
signature is present.

Only Gemini's own refusal is rewritten to one line, by `thoughtSignatureRefusal`
(`shim/transform.go`): a 400 whose error message, read from the JSON rather than
the whole body, starts with `Function call is missing a thought_signature in
functionCall parts` (Vertex relays it behind `Google Vertex bad request: `). A
400 that only names the field, a 400 that merely quotes the sentence, and every
other status pass through unchanged. Both behind the translator and on a direct
route, the line names the dropped signature and suggests `/clear` to start a
fresh turn.

`resendWithoutThinking` (`quirks/quirks.go`) drops every `thinking` and
`redacted_thinking` block on its single 400 resend (no carrier exception is
needed because metadata never crosses the Messages boundary). When the resend is
refused with a non-retryable 4xx too, the client gets the upstream's first 400,
never the refusal the repair provoked; a retryable 429 is passed through, so the
breaker counts it. A mid-session prepare that fails puts the previous config and
active rows sidecar back before it exits, so the running translator keeps its
route **[test]**.

## 5. Context window

Two separate things, often confused:

| Control | Applies to | Effect |
|---|---|---|
| `[1m]` model suffix | any id | window becomes 1M, on any endpoint — the first test in the chain |
| `CLAUDE_CODE_MAX_CONTEXT_TOKENS` | ids whose name does **not** start with `claude-` | functional — drives compaction |
| `CLAUDE_CODE_AUTO_COMPACT_WINDOW` | any id | a ceiling on the compaction trigger, capped by the window above |
| `context_window.<model>` | one profile/model pair | manual context limit stored in the profile configuration; wins over discovered values. Set with `ccmorph models context <profile> <model> <tokens>`, cleared with `auto` |
| `context_discovered` | one profile, route-bound | `profiles/<name>/models.json`; limits `ccmorph models probe` discovered for the profile's current route, invalidated when the route changes |

So on one profile a `claude-*` model and a routed model get different windows from
the same config, and both are correct.

For a routed id, the launcher reads only local data. `LaunchWindow`
uses the canonical `ctxwindow` resolver: an explicit `CLAUDE_CODE_MAX_CONTEXT_TOKENS`
pin wins outright; otherwise the profile's exact manual override
(`context_window.<model>`) wins over its `context_discovered` metadata, which is
tried by exact model id first and then by glob pattern. If no value is known
there, `ctxwindow` falls to `MODEL_WINDOW_ENDPOINT_JSON` (the current launch's
own endpoint listing), then to Claude Code's 200,000 default. Manual
`context_window.<model>` overrides stay in `<name>.conf`. Discovered limits are
stored in `profiles/<name>/models.json`, with no cross-profile registry read.
Legacy inline `context_discovered=` entries are read in place until the next
discovery save writes the sidecar and removes the inline entry.
Gateway-declared sizes pass through `window-sources.json` before they are stored:
a provider's own catalogue applies only to profiles that name it
(`window_sources=`), scoped further by listing `owned_by`. It raises a declared size
only when that size is exactly the provider's published default (the gateway is
echoing it). Any other declared figure stands, nothing is lowered, and a size the
gateway omits is left to the tagged catalogue estimate. While a source cannot be
read, the models it speaks for stay undecided and are retried on the next run.
The shipped file is the whole contract; supporting a provider adds an entry, not code.
Positive integer metadata is usable even when fields are equal. A background
refresh preserves an existing discovered value for the same model on conflict and
discloses the listing's different claim rather than overwriting silently.
Discovered data is keyed to a route fingerprint (endpoint, credential,
and the `ANTHROPIC_*` env overrides other than tier mappings and model choice, which
select a model rather than a route); the moment any of those change, the stored
`context_discovered` for that profile is treated as absent and a fresh probe
starts clean. A manual override is never route-bound and always wins
**[test]**.

The window is resolved by a fixed chain, first match wins **[src]**:

1. id ends in `[1m]` → 1,000,000
2. the request carries `context-1m-2025-08-07` and the model supports it → 1,000,000
3. the model is natively 1M **and the base URL is `api.anthropic.com`** → 1,000,000
4. `CLAUDE_CODE_MAX_CONTEXT_TOKENS`, but only if the id does not start with `claude-`
5. otherwise 200,000

Every routed profile fails step 3 by construction, and a `claude-*` id fails step 4
on its prefix. So a Claude model reached through a gateway lands on **200,000** no
matter what the conf declares — the trap that made gateway read `27k/200k` after a
`/model` pick. Step 1 is the only escape, which is why `gateway` sets
`model=claude-opus-4-8[1m]` and pins the native `opus` family alias to the same suffix.

Verified on the live route **[wire]**: a request on `claude-opus-4-8[1m]` succeeds
and reports usage under that exact id, so the suffix survives the translator. The
gateway itself is not the limit — `claude-opus-4-8` accepted **935,511** input
tokens there.

### The compaction trigger runs on a different number than the display

Codex compacted at `34% (120k/350k)`. Both numbers were right and neither was the
one that fired it. `/context` on that session showed the split **[wire]**:

| | Tokens |
|---|---|
| header, statusline, and the provider's own `usage` | 120,491 |
| `/context` → Messages | 300,100 |
| `/context` → autocompact buffer | 33,000 |

Claude Code decides on its **local estimate**, which read 317k of a 350k window —
correctly at the limit — while every visible counter showed the provider's 120k.
The estimate ran **2.6×** the truth.

The route is not at fault, which took probing to establish. Sent prompts of
rising size against `:<translator-port>`, each with a unique prefix so nothing was served from
cache **[test]**:

| Sent | Reported | |
|---|---|---|
| ~130k | 182,314 | ratio 1.40 |
| ~265k | 371,314 | ratio 1.40 |
| ~280k | — | `400 Your input exceeds the context window of this model` |

Reported tokens track the input linearly to the last accepted size and then the
endpoint **refuses**. Nothing is silently trimmed, and `cache_read_input_tokens` is
reported (120,320 of that 120,491), so the provider's figure is the whole prompt.

Two consequences:

- **`gpt-5.6-sol` through `:<translator-port>` holds ~371k, refusing by ~392k.** The declared
  350,000 was already honest — the window was never the bug.
- **The window is the only lever on the trigger.** Claude Code uses the smaller of the
  context window and `CLAUDE_CODE_AUTO_COMPACT_WINDOW`, so raising the larger one does
  not move the trigger. `launchController.runLaunch` (`cli/run.go`) applies
  the context plan; `contextLaunchSettings` derives the auto-compact override when
  appropriate and leaves an explicit `--autocompact` flag in control.

### The invariant: compaction must fire before the endpoint refuses

```
usable  = window − min(max output tokens, 20,000)
trigger = min(usable − usable×0.15, usable − 13,000)
```

The estimate Claude Code probes is never *below* the true prompt, so:

> **`trigger < the real ceiling of every model the profile can reach`.**

Satisfy that and compaction always arrives first. Violate it and the session dies on
`Your input exceeds the context window of this model` with no warning, because
nothing in Claude Code knows the real ceiling. `window ≤ ceiling` is sufficient.

Launch uses a manual profile/model override when configured, then the profile's
own `context_discovered` metadata. Before the picker projection, launch hands the
`/v1/models` listing it already fetched to `ctxwindow.SizeListing`,
which sizes only listed models the profile has no limit for, in this order:

1. the gateway's declared size in the listing;
2. a models.dev estimate (3s per catalogue fetch);
3. the total length the server states when refusing a `max_tokens` of 100M. The
   refusal happens at validation, before generation, and vLLM-backed internal models
   name `max_model_len` there (`Qwen3.8-27B-FP8` → 1,000,000, 2026-09-24). Only a
   total-length phrase is read: `[1,131072]`-style ranges are output caps;
4. otherwise a dated entry in `context_discovered.misses`, retried after 7 days.

With nothing new it is a local comparison. Everything goes to the log; nothing asks
the person launching to act. A model still unknown after all four is budgeted at
128,000 (`UnknownBudget` in `ctxwindow/`) rather than Claude Code's 200,000, because
measured walls on one route sat at 131,072 and 128,000: early compaction on a big
model is recoverable, a session past its wall is not. Two traps, both found by probe:

- The field appears **only** on the Anthropic-shaped route and **only** when
  `anthropic-version` is sent. Without the header the same endpoint answers four bare
  fields, which is why `ccmorph models` — which drops the header deliberately to keep
  ids readable — cannot supply it.
- Sending the header is what makes translators disguise non-Claude ids as
  `claude-<cover>-dd-<reversed id>`, so `gpt-5.6-sol` comes back as
  `claude-fable-5-dd-los-6.5-tpg`. Matching undoes the reversal, keying on the `-dd-`
  shape rather than the cover name so a different cover still resolves.

The answer is remembered per model in the profile's own `context_discovered`
field, and a launch that cannot reach the endpoint reuses it. Without that, one
timed-out request drops the
window to Claude Code's 200,000 and moves the trigger from 299,200 to **153,000** — a
session quietly losing two fifths of its context because of a network blip, with
nothing said. A ceiling does not change between launches; reachability does **[test]**.

Derivation applies **only to ids that do not start with `claude-`** — the same prefix
test Claude Code applies to `CLAUDE_CODE_MAX_CONTEXT_TOKENS`, for the same reason.
Claude Code resolves a `claude-` id from its own catalogue and is right where the
endpoint is not: the gateway adapter declares **200,000** for `claude-opus-4-8`, a
model probed at **935,511** through that same gateway. Honouring that declaration
would have cut the window fivefold, so a `[1m]` profile keeps what Claude Code knows
**[test]**. A conf that pins a ceiling also still wins — an author may want a smaller
budget on purpose, so derivation fills a gap rather than overruling one **[test]**.

`invariantRecords` is that check (a launch reaches the same two halves through the
one interpreter it runs, `LaunchDiagnostics`) and it names any offender, rather than
leaving it to arithmetic in this document that stops being done. It reads each
profile's `availableModels`, undoes the translator disguise, and compares the ceiling
in that profile's `context_discovered` data against the trigger the id will actually
get. A warning, never
a refusal — the ceiling data is best-effort and stale discovered data must not be able to
block a launch **[test]**.

Checked for every reachable model, 2026-08-02 — **0 exposed** (was 2):

| Profile | Model as Claude Code sees it | Window | Trigger | Ceiling |
|---|---|---|---|---|
| codex | `gpt-5.6-sol` | 372,000 *(derived)* | 299,200 | 372,000 |
| codex | any cloaked gateway id | 200,000 | 153,000 | ≥ 272,000 |
| qwen | `qwen3-coder:64k` | 65,536 | 32,536 | 65,536 |
| gateway | `claude-opus-4-8[1m]` | 1,000,000 | 833,000 | 935,511 |
| gateway | the other six Claude families | 200,000 | 153,000 | ≥ 200,000 |
| gateway | `claude-sonnet-4-6[1m]` | 1,000,000 | 833,000 | 1,000,000 |
| gateway | `glm-5.2` and 19 others | 200,000 | 153,000 | ≥ 258,048 |

The two that were exposed, and why each resisted the obvious fix:

- **codex at 550,000** put the trigger at 450,500 against a 372,000 ceiling. Raising
  the window to buy back context from the 2.6× over-count had walked straight past
  the wall. Typing 372,000 instead only moved the hardcode, so the value is now read
  from the endpoint on every launch and the conf carries no ceiling at all.
- **gateway's cloaked third-party ids** included `Qwen3.6-27B-FP8` (131,072),
  `gpt-4o` and `gpt-4o-mini` (128,000), all under that profile's 153,000 trigger. No
  env var reaches them: a cloaked id starts with `claude-`, which skips
  `CLAUDE_CODE_MAX_CONTEXT_TOKENS` entirely, and lowering the profile's window would
  have cost `claude-opus-4-8[1m]` its 1M. Only the allowlist could — so those three
  are excluded by id and the other **20 were restored**, having been removed as
  collateral in the first pass.

### Context ceilings, model picker projection, and historical notes

Picker rows are projected from cached/discovered endpoint metadata and profile settings rather than hard-coded vendor lists; unserved models are filtered out, tier mappings rewrite wire IDs without inflating context ceilings, and saved profile defaults stay separate from inline `--model` choices. See [Context ceilings and model picker projection](architecture/context-and-picker.md) and [Historical incident: duplicate picker rows (2026-08-02)](architecture/picker-deduplication-history.md).

## 6. Effort

Claude Code sends the level as **`output_config.effort`** alongside
`thinking: {"type":"adaptive"}`, with `effort-2025-11-24` in `anthropic-beta`
**[wire]**. Every adapter launch sets `CLAUDE_CODE_ALWAYS_ENABLE_EFFORT=1` to
expose the `/effort` selector; a profile's own `env.` value overrides it.

The built-in translator reads `output_config.effort` independently of `thinking`.
`max` maps to `xhigh`. With no explicit effort, adaptive thinking requests `high`
and enabled thinking uses the token budget. Disabled thinking omits the effort
field on OpenAI dialects (reasoning models reject `effort: "none"` with a 400).

| Dialect | Effort field |
|---|---|
| `responses` | `reasoning.effort` with `summary: "auto"` |
| `anthropic` | unchanged, except for the probed `nothink` override |
| `chat` | `reasoning_effort` |
| `chat-noreason` | omitted |

### Effort by model id — the form that survives a model switch

On provider bridges only, cliproxyapi reads a **parenthesised** suffix on the model id and turns it into
`reasoning.effort`. Verified end to end with no `thinking` and no `output_config`
in the request, so the id alone produced the effort **[wire]**:

| requested id | upstream model | `reasoning.effort` | upstream |
|---|---|---|---|
| `gpt-5.6-sol` | `gpt-5.6-sol` | `medium` | 200 |
| `gpt-5.6-sol(low)` | `gpt-5.6-sol` | `low` | 200 |
| `gpt-5.6-sol(max)` | `gpt-5.6-sol` | `max` | 200 |
| `gpt-5.6-sol-low` | forwarded unchanged | `medium` | **404 on the gateway** |
| `gpt-5.6-sol-max` | forwarded unchanged | `medium` | **404 on the gateway** |

Three things follow.

**The default is `medium`.** A routed session with no effort set anywhere runs at
medium, not high. `reasoningEffort := "medium"` is the initialiser in
`codex_claude_request.go` **[src]**.

**Dashes are not a cliproxyapi suffix, but they are not inert either.** The gateway
has no such ids, hence the 404 above. On the codex route they return **200** and
resolve upstream to `gpt-5.6-sol`, because `:<translator-port>`'s config declares them as
`oauth-model-alias` entries with `fork: true` **[src]**. So on that route the dash
forms are working effort aliases; on gateway they do not exist. Do not generalise
either way from one route.

**Parentheses survive Claude Code.** `model=gpt-5.6-sol(max)` in a conf, or
`/model gpt-5.6-sol(max)` mid-session, is accepted and sent verbatim **[wire]**.
This is the only effort mechanism that survives a model switch, because the level
*is* the id — where `/effort` is session state that a `/model` change can outlive.

Confirmed on the real routes, not just a hand-built config: both the brew `:<translator-port>`
and a live ccmorph adapter return 200 for `gpt-5.6-sol(low)` and
`gpt-5.6-sol(max)` **[wire]**. This mattered because each route builds its model
allowlist from the endpoint's `/v1/models`, which advertises no parenthesised
forms — the suffix is stripped before that match, so the allowlist is not a
barrier. The suffix-to-`reasoning.effort` conversion itself was captured on the
gateway upstream; the codex upstream cannot be intercepted, but it is the same
binary and the same code path.

Caveat: a parenthesised id matches neither Claude Code's catalogue nor a
`context_discovered` glob, so it budgets at `CLAUDE_CODE_MAX_CONTEXT_TOKENS` — the
route ceiling on `gateway` and `codex`, which both derive one, and Claude
Code's conservative 200,000 on a profile that does not.

### Do not verify effort with token counts

Per-request variance swamps the effect. `low` versus `max` gave medians of 166
and 178 output tokens over five trials each — a null result regardless of the
truth. Capture the outbound request instead: put a recorder between cliproxyapi
and the upstream and read the `reasoning` object.

## 6b. Subagent router

`ccmorph router on` enables an optional module, disabled by default, that
decides where a session's subagent work runs. `router/` holds it; `router.json`
beside the profiles holds its settings, and `enabled` is the switch. Off, a
launch is unchanged: `pluginDirs` (`cli/run_args.go`) adds
`share/claude-plugin-router` to `CLAUDE_CODE_PLUGIN_DIRS` only while `enabled`
is true, so no hook, no proxy wiring, and no routing state exist when off. A
delegated worker (`CCMORPH_ROUTER_WORKER=1`) never loads it, so a worker cannot
delegate again.

The plugin registers Claude Code's native Agent hooks (`ccmorph router hook
pre|post|fail|stop|stopfailure`) and routing skill — no MCP server is
auto-loaded into Claude Code sessions. Every enabled route goes through `Authorize`:

- **Policy gate (`Authorize`).** Aliases, `model=`, subagent frontmatter
  `model`, and profile-only pins (`@ccmorph <profile>`) are all subject to
  `disabled`, `advisor_only`, and tier ceiling checks — even on `free`
  profiles.
- **Only bypass.** A full explicit `@ccmorph <profile>/<model> [effort=<level>]`
  line in `prompt` bypasses policy (`disabled`, `advisor_only`, tier ceiling),
  but the target must still be served — otherwise the route denies loudly with
  no fallback. `PreToolUse` strips the `@ccmorph` directive line from
  `updatedInput`.
- **Domain/tier hint.** `@ccmorph <domain>[/<tier>] [effort=<level>]` (or
  `domain=... tier=... effort=...`) steers automatic selection and skips the
  task classifier when the hint is complete. The router's `tiered()` rule separates
  tiered domains (`code`, `mechanical`) from flat domains (`writing`, `vision`, `design`,
  `search`).
- **Fail closed.** There is no implicit fallback to the parent session or its
  native aliases. Missing eligible candidates or a configured
  classifier/decider failure deny the route.

For standalone CLI delegation outside Claude Code, `ccmorph router dispatch`
runs headlessly via `ccmorph run <profile> --model <id>` with
`--strict-mcp-config` and `disableAllHooks` set in headless settings. Child
overrides are disallowed. Preflight failover runs only before inference starts
and retries only at the same or lower tier (never escalates).

Cross-profile picks for Remote Control edge sessions and launcher `agentproxy`
sessions travel as strict `pin-<id>.json` files paired with a unique marker
scoped to the session folder:

- In a Remote Control edge session (`ccmorph-rc`), the hook has the edge's
  proxy hold the profile (`ccmorph-rc <profile> --switch --rehand`, which
  changes no switch word), writes a strict `pin-<id>.json` record in
  `.rc-bridge/agents/pending/<session id>/` tied to a unique marker inserted
  for that call, and lets the proxy match the marker strictly when the subagent
  request arrives (renaming the pin to `agents/<agent id>.json` and stripping
  the marker before forwarding). A missing or unservable pin fails closed
  (no fallback to native aliases).
- A binding outlives `SubagentStop`, because Claude Code can resume a stopped
  agent under the same id and its transcript carries the pick's reasoning
  blocks; it is cleaned up with the run's proxy dir (or swept after a week on
  the edge). Unclaimed pending picks expire after ten minutes.

Every other session the launcher opens with the router on runs behind the
launcher's agent proxy (`agentproxy/`, wired in `cli/agentproxy.go`), which
uses the same session-scoped strict `pin-<id>.json` + unique marker protocol
in `run/agent-proxy.<launcher pid>/agents` and names that dir to the session in
`CCMORPH_AGENT_PROXY`. Its proxy reads the request's
`X-Claude-Code-Session-Id` as the edge's does, so an agent claims only a pick
its own session left. Each Claude Code run gets its own proxy, stopped when
that run exits. A session on Anthropic's own endpoint keeps `api.anthropic.com`
as its base URL, so Claude Code keeps its first-party behaviour, and reaches
it through the proxy as `HTTPS_PROXY`: the proxy decrypts only
`api.anthropic.com`, with a leaf from ccmorph's own CA (`agent-proxy/ca.pem`,
key 0600, generated on first use), which only that Claude Code trusts through
`NODE_EXTRA_CA_CERTS` (a bundle of the CA and any the session already trusted;
the session's own `HTTPS_PROXY` becomes the proxy's upstream). This changes
the session's network path: the session gets `HTTPS_PROXY`, `https_proxy` and
`NODE_EXTRA_CA_CERTS`, and `CLAUDE_CODE_TETHER_LIVE=0` (the proxy cannot serve
a tether `thread: continue` request on a routed agent, as the edge's session
env also sets). Only Bash commands get the session's own values back, through
a `CLAUDE_ENV_FILE` the launcher writes (after the person's own, if set), so
curl or Python run by Bash never meet the proxy. Hooks, stdio MCP servers and
the statusline inherit the proxy: Node clients and clients built on
`netroute.ExtraCAs` trust the CA, other TLS stacks do not and fail their
handshake to `api.anthropic.com`. A backend key the session never had (such as
`ANTHROPIC_BASE_URL`) is unset in that file, not restored from the launcher.
The run dir `run/agent-proxy.<launcher pid>/` is removed when the run ends, and
`gc-stale` removes one whose launcher died. Every other host is a CONNECT
tunnel the proxy never reads. A session on any other endpoint gets the proxy
as its base URL, and the proxy sends everything on to that endpoint. Only a
request whose agent holds a pick changes: it leaves for the picked profile with
that profile's credential (a Claude token, or another Claude account's keychain
sign-in, as OAuth bearer; an API key; a gateway through an adapter shared by
every session and model on that profile and held for the session; a provider
profile through its shared bridge, joined or started as its own launch does and
released when the session ends), its model set to the pick, and, off first
party, the fields only first party accepts made portable as the edge does.
Main-thread requests pass through untouched. An expired account sign-in is
renewed by Claude Code itself (`claude auth status`), never by a token call of
ccmorph's. Unservable picks fail closed rather than falling back to session
aliases.

**The Remote Control edge is the same proxy in edge mode** (`agentproxy/edge*.go`,
started as `ccmorph-core edge-proxy` by `ccmorph-rc`). One option set, not a second
proxy: the same CONNECT handler, CA and `Rewrite`, plus a decision made before any
dial, from the files `ccmorph-rc` writes under `profiles/.rc-bridge/`. The word file
`inference` and `sessions/<cse id>` (read by the UUIDv5 Claude Code sends in
`X-Claude-Code-Session-Id`) name where a turn goes: `account` (untouched, on the
claude.ai login), `route` (the edge's own endpoint) or a profile handed over by
`ccmorph-rc <profile> --switch` (`switch-<profile>.json`, taken within 500 ms by
the proxy of the edge it names, which records it in `held.<edge pid>.json`). A
subagent's pick is the per-session strict pick above, so a pick reaches an RC
agent through its own session's folder (#959). A switch takes effect at a
session's next turn, never inside a tool loop: every backend wants its own
reasoning blocks on the assistant turns of the current loop and accepts none
before it, so a loop that changed backend halfway would carry the old
backend's thinking into one that refuses it (llmgate to DeepSeek: `thinking ...
must be passed back`; the reverse: a foreign signature on Anthropic). The edge
keeps, in memory per session and agent id, the route that served the request
that began the loop. A request whose last message is a user message holding a
`tool_result` block continues the loop and goes to that route; anything else
(a string or text prompt, an image, a stop-hook or resume continuation, which
arrive as text) is a new turn: it takes the word held now and re-pins.
`Edge.route` calls `inferenceBody` (`agentproxy/edge.go`) to decode every routed
inference request body before resolving the requested tier or model against
the held word and comparing that route with the loop pin. No pin (edge
restart, or idle past two hours) means the held word, as before. A subagent's
loop is keyed apart from its session's, and a picked agent is bound to its pick
for life, so neither has the exposure. Each inference turn logs `asked=` and
`served-by=` (`miss` when another endpoint answered). Unrouted first-party
inference never dials: a decision error is a 502, and the transport refuses
`api.anthropic.com/v1/messages` unless the account word applies. Event uploads
(`/v1/code/sessions/<cse>/worker/events`) are slimmed for the phone, and
rerouted bodies are made portable. On first start the edge makes its own CA
under the bridge, kept across restarts so running sessions keep trusting it.

One route, in order:

1. **Classification.** Caller-provided domain/tier, else the configured decider
   or classifier. If a configured classifier/decider fails, deny (fail closed).
2. **Candidates & `Authorize`.** Every ccmorph profile is considered. Unknown
   profile class defaults to `api` (`λ = 1`). All routes except a full explicit
   `@ccmorph <profile>/<model>` pass `Authorize` (`disabled`, `advisor_only`,
   tier ceiling), even on `free` profiles. Missing eligible candidates deny.
3. **Quota.** Read directly from `ccmorph quota`'s profile/model windows — no
   `pools.json` and no pool identity reconciliation. Active covering windows
   compute runway `R = (1 - used) / (1 - elapsed)` and shadow price
   `λ = clamp(1 - R, 0, 1)` (tightest `R` / largest `λ`): `free` has `λ = 0`,
   behind pace (`R >= 1`) has `λ = 0`, ahead of pace (`R < 1`) approaches `1`,
   and `api` or unread `budget` profiles have `λ = 1`.
4. **Capabilities.** `image_gen` and `vision` are tri-state (supported,
   unsupported, unknown) and cached for 7 days.
5. **Benchmarks.** Load the shipped `share/benchmarks.json` snapshot, with
   optional local file or URL overrides (`--benchmarks-file` /
   `--benchmarks-url`).
6. **Scoring.** Combine `price` (scaled by `λ`), `time`, `cold`, and `family`
   prior/rank. Candidates within `tieBand` of the best score form a tie band;
   bounded UCB breaks ties within that band.

State and outcomes stay minimal:

- **Single atomic `state.json`.** Health, backoff, and capability entries
  (including tri-state `image_gen`/`vision` with 7-day TTL) live in one atomic
  `state.json` map with TTL expiry and no probe leases.
- **Append-only `outcomes.jsonl`.** Route decisions and outcomes append to
  `outcomes.jsonl` for audit.

## 7. Known gaps

### Optional server-side tools are route capabilities

An Anthropic-shaped endpoint accepting ordinary tools does not prove that it
implements Anthropic's server-side tools. On 2026-09-18, bounded direct requests
with `claude-opus-5` succeeded for text and a custom-tool/result round trip on
both tested gateways. Adding `advisor_20260301`, even with
`anthropic-beta: advisor-tool-2026-03-01`, failed before inference: one route
reported a Bedrock unsupported-tool error; the other rejected the tool-type
union. These requests bypassed the local adapter entirely **[wire]**.

Every adapter launch therefore sets `CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1`; a route
that does serve the advisor declares `env.CLAUDE_CODE_DISABLE_ADVISOR_TOOL=0`. This native Claude Code
control prevents the optional advisor from being offered; ordinary tools remain
available. ccmorph accepts and isolates the control, but does not infer advisor
support from model names, strip arbitrary tool definitions, or emulate the
server-side consultation. Restoring advisor requires upstream support for its
schema, beta, result blocks and accounting, followed by a new route test.

Claude Code can add `thinking.<adaptive|enabled>.block_binding.prefix_mismatch_behavior` to a
request. (Historically, `cliproxyapi` 8.0.35+ also injected it on Claude 5.5 signed-thinking
replays, which Bedrock-backed gateways rejected with a 400 and masked as `***.` — the old YAML
translator config filtered `thinking.block_binding` to work around it.) On the built-in
translator's Anthropic passthrough, requests are forwarded without injecting `block_binding`.

**Nested launches.** A Remote Control bridge session exports its edge's loopback
`HTTPS_PROXY`, which carries every api.anthropic.com request to the session's route.
A launch that names a profile runs on that profile's own route and credential, so
inside the edge (the add-on's `CCMORPH_EDGE_ROUTE_ENV` set and `HTTPS_PROXY` is
`http://127.0.0.1:<port>`) `leaveEdge` clears all seven variables in `edgeEnv`:
`HTTPS_PROXY`, `https_proxy`, `NO_PROXY`, `no_proxy`, `NODE_EXTRA_CA_CERTS`,
`CLAUDE_CODE_TETHER_LIVE`, and `CCMORPH_EDGE_ROUTE_ENV`. It then restores the host's
proxy and exemption variables from `local.sh` before the adapter or Claude Code
starts. `doctor check` uses the same `leaveEdge` path before probing the named
profile. A nested launch would otherwise reach the edge's route, which may map
the model it asked for to another, and its rows would land under the edge's
profile **[test]**. A loopback proxy without the edge record is the user's own and stays **[test]**.
A launch with no profile keeps the session's route: every launch clears the route
flags, so it would reach that route without the advisor opt-out and be rejected
with a 400. The add-on's session sets `CCMORPH_EDGE_ROUTE_ENV` (`KEY=VALUE` per line,
the effective values of `CLAUDE_CODE_DISABLE_ADVISOR_TOOL`,
`CLAUDE_CODE_MODEL_CAPABILITIES`, and `CLAUDE_CODE_ALWAYS_ENABLE_EFFORT`, defaults
included), and a profileless launch re-applies exactly those lines after clearing
**[test]**. The variable is the whole interface; core reads no add-on file.

The flag and its boolean parsing were checked in Claude Code 2.1.276. The launch
regression checks delivery to the child and absence of cross-profile leakage.
`python3 tests/native_advisor_smoke.py --claude-bin /path/to/claude` checks actual
request omission on main and Opus subagent calls against an isolated local stub,
with advisor-enabled positive controls. Re-run it after client upgrades; neither
a schema label nor a successful text-only probe establishes complete tool
compatibility.

| Gap | Detail |
|---|---|
| ~~Entry points live outside the repo~~ | **Closed, then removed entirely.** There is now ONE tracked entry point: `bin/ccmorph`, a symlink to the compiled `libexec/ccmorph-core` Go binary (no shell library ships). No shell function, no startup-file block, no shadow of the native CLI, and no second command for the mid-session hop — that is `ccmorph hop`. The permission bypass that used to ride along outside review as a silent env-var opt-in is gone; `--dangerously-skip-permissions` only ever reaches a launch as an explicit flag the caller typed **[test]**. |
| No launch preflight for a plain proxy | An adapter profile fails loudly (`adapter for 'gateway' did not become ready`). A plain `proxy` profile never checks its endpoint, so a down backend first appears as a mid-session API error. Low severity: the brew `:<translator-port>` plist carries `KeepAlive: true`, so launchd restarts it — the gap is the error message, not availability. |
| Mid-session `408` | `stream disconnected before completion` appears intermittently on the gpt route. A fault-injection proxy exists; Claude Code's recovery behaviour is uncharacterised. |
| Forced summarisation compact | Never observed. Context would not grow past 47k against the windows in use. |
| The invariant check is only as current as the last probe | `invariantRecords` — reached from a launch through `LaunchDiagnostics` — compares each offered model against the profile's own `context_discovered` data at launch, so a widened allowlist is caught. What it cannot catch is a ceiling that changed since it was last discovered, or a model that was never discovered at all — an unknown id is passed over rather than flagged, on the grounds that a check which cries wolf gets ignored. Refresh metadata with `ccmorph models probe <account>`. |

## 8. Re-verifying any claim here

| Claim | Method |
|---|---|
| A model's real ceiling | over-limit request, output capped, unique prefix; read the cap from the error |
| Which window Claude Code budgets | launch it and run `/context` or `/autocompact` |
| Whether effort reaches the provider | recorder between cliproxyapi and upstream; inspect `reasoning` |
| What Claude Code puts on the wire | point a profile at a stub that records and returns a valid SSE response |
| A model's dialect | `.adapter-cache/<sha256(base_url)[:16]>.json` (endpoint-keyed, shared) |
