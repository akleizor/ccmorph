# ccmorph — architecture

**The one question this document answers:** how does a Claude Code session get
pointed at a chosen account or backend, and what does each profile control?

Evidence tags used below: **[wire]** observed in a captured request or response,
**[src]** read from vendor source, **[test]** pinned by this repo's suite.
Anything unmarked is a design statement, not a probe.

Most `[src]` citations are against **cliproxyapi 7.2.110** (upgraded from 7.2.70 on
2026-08-02). The installed version is now **8.0.45**; the translator-config workarounds
were re-verified on it (table in section 4), the rest were not.
7.2.113 differs inside the same effort pipeline — `internal/thinking/validate.go`
adds clamping of the generated fallback level and `apply.go` adds cross-format
`xhigh`/`max` remapping — so an upgrade can change effort behaviour even though
the `reasoningEffort` block itself is byte-identical. Re-verify after upgrading;
do not carry these citations forward unchecked.

The repo suite: `tests/ccmorph_test.zsh` (112 zsh tests),
`tests/install_test.zsh` (installer against a throwaway `$HOME`),
`tests/adapter_test.py`, `tests/gateway_shim_test.py` (black-box, against the
built binaries) and the Go unit tests in each package. Run them all with
`make test`: the suites work in disjoint scratch homes and mostly wait on
process spawns, so it runs them at once — minutes one after another, about a
minute on a quiet host (where the time goes: `docs/test-runtime.md`).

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
- **Intent note (2026-11-05).** Sharing session history across profiles (#177,
  #185) knowingly departs from INTENT.md promise 3's "neither changes the
  other's ... history": every profile links `projects/`, the paste cache and
  `history.jsonl` into `~/.claude`, so one profile's sessions and prompt history
  are visible to another. The promise is the maintainers' to restate or the
  sharing to narrow; this record names the disagreement and does not settle it.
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
   translator in `adapter/`, or a managed local bridge. `util.BridgeDriver`
   uses `cliproxyapi` as the fallback. All other daemons use the
   [external bridge contract](BRIDGE_CONTRACT.md). The bundled
   `share/drivers/agy.json` selects the standalone `ccmorph-driver-agy`;
   the core neither links `agyadapter` nor dispatches its commands.
   The driver describes prerequisites,
   startup, process identity and replacement policy. The shared lifecycle
   owns locks and publication. It identifies an existing process by its
   arguments, not by a profile that may have changed since launch.

Remote Control reads the derived `bridge_core_stamped` field through
`util rc-conf` to check whether a core upgrade invalidates a cached route.
Only route resolution starts a bridge, never this check.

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
`ccmorph-core <cli|launch|adapter|shim|settings-compose|model-window|context-probe|quota|usage-export|util>`
is the one binary every launch, install and zsh caller runs;
`model-window` and `context-probe` are one Go package, `ctxwindow/`;
`ccmorph-core shim` is the standalone stock shim, for a script that runs it directly.
The install is recognized by its `libexec/`: the command finds it beside itself.
No Python runs in the core or the usage export: `python3` is needed only by the Remote Control launcher in `addons/remote-control/`. `share/` holds data (
`model-catalogue.json`, `window-sources.json`) and `usage-export`, a POSIX sh script that execs `ccmorph-core usage-export`.
`CCMORPH_LIB_DIR` still names the `lib/` beside it: the anchor every caller and
older release spells, kept empty by the installer.

| Part | Purpose |
|---|---|
| `cli/entry.go` | The `ccmorph` command: install lookup, `local.sh`, verb dispatch. |
| `cli/version.go` | The version (`cli.Version`), the one place it is written. |
| `cli/` | The command: dispatch, help, every verb, doctor, the menus (`ui.go`, `menus.go`) and the launch (profile and model resolution, bridge and adapter, settings projection, the claude child, the relay loop). |
| `profile/` | Reading and validating a profile's conf, and the environment-name lists (`envkeys.go`). |
| `util/` | The small verbs the CLI and launch share: config store, profile setup, migrations, listings, process readers. |
| `util/paths`, `util/modelid`, `util/proc` | Leaf packages every layer imports: the file layout and its locks; the model-id spellings (tier words, the `[1m]` window marker, the tier env key); whether a recorded pid is alive, gone or cannot be told (EPERM). See [ADR 0001](adr/0001-leaf-packages-own-shared-rules.md). |

### Import boundaries

`.go-arch-lint.yml` (go-arch-lint, `make boundaries`, a `make gate` step and a CI step) holds the Go import graph to
these tiers. A package imports its own tier and the tiers below it; test files are not judged.

| Tier | Packages | May import |
|---|---|---|
| leaf | `netroute`, `ordjson`, `util/*` leaves | leaves |
| domain | `profile`, `ctxwindow`, `settingscompose` | leaf |
| util | `util` | leaf, domain |
| engine | `shim`, `quota`, `agentproxy`, `router` | leaf, domain, util |
| gateway | `quirks`, `adapter` | the tiers above; `adapter` also `quirks` |
| cli | `cli` | leaf, domain, util, engine, adapter |
| cmd | `cmd/ccmorph-core` | leaf, domain, util, engine, gateway, cli |
| external adapter | `agyadapter` | leaf, domain, util |
| external command | `cmd/ccmorph-driver-agy` | util, agyadapter |

The core stays generic: nothing below the gateway tier imports `quirks` or `adapter`, and `shim` takes the quirks as hooks
that `cmd` hands it. A new package joins a tier in `.go-arch-lint.yml` in the commit that adds it.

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
line is read as before and moved out by the next migration. On macOS a new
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
must appear in it, both pinned by `test_the_profile_template_is_a_valid_conf_naming_every_key`.
Ordering is separate and has one owner: `CONF_SECTIONS` with `canonical_conf()` in
model-window. Every writer goes through it — `replace_fields` for `context_discovered`
and `context_window.<model>`, and `util config-store` for model, effort, mappings and
a first configure — so a file rewritten by any of them comes out in the same five
sections (connection, model choice, behaviour, context, machine-written state),
regardless of how it was hand-edited. Comments travel with the key line below them,
and a line the layout does not know keeps its place after the known ones.

**Migration off the legacy shared registry runs automatically.** `model-window
--migrate` looks for a legacy `model-registry` file and per-profile
`cache/context-window` files; `install.sh` invokes it on every install/upgrade,
and the CLI's state migration (`cli/main.go`) invokes it again from the CLI path the
first time it sees leftover legacy state (so a host that skips reinstalling still
gets migrated on next use). A row scoped to a profile (`<profile>:<model>`)
migrates straight into that profile's `context_discovered`. An unscoped legacy
row has no route provenance of its own — it is attributed to a profile only when
that profile's own `cache/context-window` corroborates it; otherwise it is left
in the archived legacy file rather than guessed into a profile it might not
belong to. Migrated source files are never deleted, only renamed to `.migrated`
(numbered on collision), so a mis-migration is always recoverable by hand.

### One state root, and the overrides that must reach all of it

The state root is `$CCMORPH_STATE_DIR`, else `$XDG_CONFIG_HOME/ccmorph`, else
`~/.config/ccmorph`. Profile runtime state is `profiles/<name>` **under that
root**, not a sibling of `~/.claude`. Both overrides therefore mean what they
say: every reader — launcher, adapter, and context migration — derives the
profile directory from the same root. Overrides select a location; changing one
after migration does not move an existing state tree. A hardcoded
`~/.claude-profiles` silently ignored both, which is
the same class of bug the state/code split in `ccmorph.sh`'s header exists to
prevent: a host that set `XDG_CONFIG_HOME` got its confs in one place and its
profile homes in another, and the two disagreed about which machine they were on.

**The rename runs itself, once, and is conservative in every direction.**
`_ccm_migrate_profile_home` runs inside `_ccm_secure_dirs`, so it is on both the
install path and the ordinary CLI path — a host that never reinstalls migrates on
next use. It holds an exclusive `flock` on a lock file in the state root, so two
concurrent launches cannot both move the same directory. Its rules:

- **Rename, never copy.** `os.rename` moves the inode, so credentials are not
  duplicated on disk, modes survive without a chmod pass, and inner symlinks
  (each profile's links into the shared harness) are preserved rather
  than dereferenced. A cross-device rename fails loudly instead of degrading into
  a copy.
- **The legacy path becomes a compatibility symlink** to the new location. A
  Claude Code session already running holds `CLAUDE_CONFIG_DIR` as an absolute
  path; without the link, a live session's writes would land in a directory that
  no longer exists. External tools reading the old path keep working too. If the
  symlink cannot be created, the rename is rolled back — a moved directory with
  no way back to its old name is worse than not moving.
- **Collisions refuse.** Two real directories, a non-directory at either end, or
  a legacy symlink pointing somewhere other than the target: nothing is moved,
  merged, or overwritten. Merging two profile homes would silently mix identities.
- **Already-migrated and fresh installs are no-ops**, checked before spawning an
  interpreter or taking the lock: a legacy symlink already resolving to the target
  returns immediately, and a host with no legacy path never gains one.
- **`ccmorph doctor` stays read-only**, so it does not migrate. It falls back to
  reading the legacy path when the new one does not yet exist, so diagnostics on a
  pre-migration host still describe the profiles that are actually there.

Unaffected: native `~/.claude` and the shared harness layer symlinked into it.
Each profile's secure storage follows its own `CLAUDE_CONFIG_DIR` (§2).
Uninstall retains profile state, as before.

Context migration (`model-window`) reads its per-profile `cache/context-window`
files from the new root, and falls back to the legacy root only when the new one
does not exist and no explicit `CCMORPH_PROFILE_DIRS` was given — legacy cache
recovery must still work on a host whose profile move has not happened yet.

| Type | What it sets | Backend |
|---|---|---|
| `sub` | OAuth subscription state | Anthropic |
| `token` | long-lived token | Anthropic |
| `apikey` | credential presented to the selected endpoint, optional `base_url` | Anthropic or any API-key gateway |

`proxy` remains a parser-compatible legacy alias, not a distinct architecture.
New profiles use `apikey`. `base_url` selects the endpoint; custom endpoint
translation is automatic at launch (`--auto`) and is not a profile knob.
Model and effort settings select behavior; none of those facts changes the
credential type.

Recognised keys: `type`, `email`, `token`, `base_url`, `api_key`, `model`,
`effort`, `effort.<model>`, `model_defaults`, `model_source`, `model_map` (apikey only), `adapter`,
`context_window.<model>`, and `env.<NAME>` for the model-behaviour variables listed in
`ProfileEnv`.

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
| Session history | global, merged per profile | every profile links `projects/`, `paste-cache` and `history.jsonl` into `~/.claude`, so `/resume`, the prompt history and pasted text see every profile's sessions (#177). A profile's pre-existing history merges into the store first, by copy-and-verify — destination-local temp file, fsync, size and hash read back, a `link(2)` publish that never overwrites — so a store on another filesystem, reached through a link, takes every file; the originals go only where nothing touched them since the walk, and only the dirs left empty are removed — a file that arrives mid-merge, or a line appended to a copied file, keeps the profile on its own dir for the next launch. Prompt history shares by appending, under one machine-wide lock beside the shared file, the records the shared file lacks (deduplicated, in their own timestamp order): the file's inode never changes, so concurrent merges and concurrent claude appends lose nothing. A same-name entry the store already holds wins unless it is a carried link giving way or a byte-identical duplicate; a divergent one is kept side by side in `projects.premigration.<pid>.<n>` and reported. A profile with a live session (`sessions/<pid>.json`, checked under the profile's setup lock) is left unchanged at launch — no swap, no failure — and merges at the next idle launch, because Claude Code's sandbox quarantines a replaced `projects/` and its transcript appends reopen by pathname. A merge that cannot complete leaves the profile on its own copy, logged, and the launch still succeeds. A profile whose `projects` links at the user's own store on another disk merges the same way, its disk left intact. A hop, or `--resume <id>` naming a session from anywhere, links that one transcript and its sidecar dir into the target (`_ccm_carry_session`); Claude Code appends through the link, so the history stays one file. |
| Adapter probe cache | **per endpoint**, shared across profiles | `.adapter-cache/<sha256(base_url)[:16]>.json`, beside the profile dirs — keyed by endpoint so a second profile on an already-classified gateway starts instantly; the stored `endpoint` is re-checked on read, so a moved URL or hash collision re-probes instead of mis-serving |
| Adapter runtime config and auth | per adapter | mode-0700 directory under `${TMPDIR:-/tmp}`; removed when the adapter exits |
| Gateway adapter (record, mutex, users lock, log) | per (profile, model, conf, core binary) — shared by every session with that key | `<state>/auth/.<profile>.adapter.<key>{,.lock,.users,.log}`; `rm` and `mv` of the profile take them. The log holds one adapter's lifetime, so a launch ending never takes it away |
| `settings.json` | **generated** per profile | canonical `~/.claude/settings.json` + the profile's `settings.profile.json` layer + saved model defaults, written by `settings-compose` at launch; edits made to it are folded back into the layer — see [Launch contract](#launch-contract-arguments-pass-through) |
| Shared harness layer — `skills`, `plugins`, `commands`, `hooks`, `output-styles`, `agents`, `session-env`, `file-history`, `CLAUDE.md`, `keybindings.json`, `settings.local.json` | global | one manifest (`sharedDirs` and `sharedFiles = []string` in `util/setup.go`), symlinked into `~/.claude`. Dirs are created-and-linked even while empty, so content installed later reaches every profile; a file appearing in `~/.claude` after a profile existed is linked by the next launch's setup pass. A profile-local REAL dir is merged into the shared store and linked only for the mergeable stores — `agents`, `session-env`, `file-history`, `paste-cache` — never overwriting an existing entry (a divergent same-name file is parked beside the profile dir and reported, and the originals go only after every file verified). Links move as links, not followed (a symlinked dir is one link): an absolute link as is, a relative one rewritten to an absolute path — into the shared store when its target is inside the migrated tree, else to the target's physical path — and its original is removed only once the new link exists; one that resolves nowhere, or cannot be created in the store, is parked with the divergent keeps in `<name>.premigration.<pid>.<n>` and reported, to be reconciled through its owning tool instead. A profile-local real file is a deliberate override, respected. Claude may persist the profile spelling used during installation in its plugin indexes; `_ccm_normalize_plugin_index_paths` maps only those stale `installLocation`/`installPath` prefixes back to an existing canonical `~/.claude/plugins` target. It never changes source URLs, package metadata, or missing targets. |
| Translator instance | per credential domain — one adapter per credential domain | one adapter (and its translator child) per key of profile, model, conf content and core binary, however many sessions use it: a hundred sessions on one gateway model run one adapter. Native endpoints use none |
| MCP servers | per profile | each profile keeps the `mcpServers` it was seeded with at provision (or added via `claude mcp add`); nothing projects an external set onto it at launch. |

### Launch contract: arguments pass through

`ccmorph run <profile> [arguments]` hands Claude Code the caller's arguments
exactly as given. Nothing is inserted, removed or rewritten, so no subcommand —
listed, hidden or released tomorrow — meets a flag ccmorph invented, and ccmorph
never needs Claude Code's command grammar. (The additions are a hop's resume,
which is ccmorph's own relaunch. The one rewrite is `ccmorph run <profile>
version`: Claude Code has no `version` command, so that lone word becomes its
`--version` request (#650); `_ccm_launch -a` passes the word through as a
prompt.) Launch state reaches Claude Code through the
two channels it reads at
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

The same flag applies to `set`, `get`, `context`, `inspect`, `use`, `login`,
`cred`, `config`, `models`, `doctor`, `probe`, and `hop`. Existing default/report
semantics stay unchanged when the flag is absent; an omitted model/effort value
opens its picker. `set` and `get` also offer their setting names when omitted.
`rm` and `mv` remain explicit-target operations, never inferred from a menu.

All ccmorph-owned prompts use the Go UI in `cli/ui.go`: a native ↑/↓ menu or fzf search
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
The source installer ships it beside `libexec/`.

`TERM=dumb` and search without fzf use the module's numbered renderer. `NO_COLOR`
removes styling. A selection needs a terminal: when neither stdin nor `/dev/tty`
can carry the picker, the picker is not launched at all, and the command prints
`ccmorph: selection needs a terminal; pass the value directly` with the offered
rows and a non-zero exit status — a script, pipe or CI job never waits for keys
that cannot arrive, and no answer produced without a terminal is taken (#725).
Esc/EOF cancels selection; confirmations never default to Yes.
Menus go to stderr, selected IDs alone to stdout; text and secret input return in
`REPLY`. Hidden input disables echo before displaying its prompt. Explicit
arguments and the existing piped configuration sequence retain their behavior.

`add` offers profile types and discovered providers, then only the corresponding
sign-in fields. `config` separates model/effort from connection editing.
Model rows come from `_ccm_value_rows`: API-key endpoints advertise their own
models; subscription/token profiles use Claude aliases; provider profiles reuse
saved rows. Model discovery failure still permits keeping the current default or
entering a custom ID. No versioned model catalogue is embedded in the UI.
Cancellation writes no pending configuration. Claude Code's native `/model`
menu remains vendor-owned; ccmorph supplies supported configuration only.

### settings.json is layered, not global

The launch line passes `~/.claude/settings.json`, but every profile also has a real
`settings.json` at its root, and **its keys win**. Probed: all nine shadow `hooks`;
`codex` shadows fourteen keys including `permissions` and `theme` **[wire]**.

This is not drift to be cleaned up. Claude Code writes those files itself — theme,
onboarding state, the model last chosen — so a populated per-profile file is expected,
not the failure; an empty `hooks` block is what a host's own verifier (if any) should
flag. `ccmorph` removes a profile-local `settings.json` only when it is a *symlink*,
which is the mechanism that keeps a real file authoritative.

Two consequences worth holding:

- A global-only change does not reach a profile that shadows that key. Edit the
  global file for a new key, and expect to touch each profile for a shadowed one.
- A profile directory left behind by a deleted conf keeps its `settings.json`, and
  doctor then reports it as a broken settings home. One stale throwaway accounted
  for 25 of 26 failures until it was removed, so profile directories need
  reconciling against confs — nothing does that automatically.

### Host opt-ins live in `local.sh`, never in shipped source

The `ccmorph` command reads `~/.config/ccmorph/local.sh` if it exists: `NAME=value`
lines, optionally behind `export`, quoted as in a shell; a line only a shell could
evaluate is named and skipped, never run. Help, version and doctor skip the file. That file
is gitignored and never ships — it is the single seam where a host's own tooling
opts into optional behavior without the product carrying any knowledge of that
tooling. Host opt-ins via `local.sh`: `CCMORPH_PRELAUNCH`, naming an executable
to run before launch. Legacy context migration reads `model-registry` or
`model-registry.conf` under the state root. Profile caches live under that same
root's `profiles/` directory, with recovery from the old `~/.claude-profiles`
location retained when the new directory does not exist.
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
reach the process; other plain assignments only feed later lines. `help`, `--version` and `doctor` skip it, and it cannot move the
state root. `TestLoadLocalRunsNothingAndAppliesNothingWhenALineNeedsAShell`
pins this.

### Runtime logging is ephemeral and optional

Launch and adapter stderr go to `${TMPDIR:-/tmp}/ccmorph-$UID.log`, not durable
state under the home directory. A sandbox may deny writes across directory trees;
a shell redirection to an unwritable log fails before the adapter process starts.
The adapter therefore probes the log path first and falls back to `/dev/null`, so
optional diagnostics can never become a launch dependency.

The one exception is a gateway adapter's own stderr: it is shared by sessions, so it
logs beside its record (`<state>/auth/.<profile>.adapter.<key>.log`), emptied when
a new adapter starts for that key, never into the log of the launch that
happened to start it.

### The isolation boundary is the credential, not the profile

What isolation protects is **authority to spend**. So the unit that must not be
shared is a credential domain, and profiles inside one domain may share its
endpoint freely.

| Domain | Credential | Endpoint | Shared by |
|---|---|---|---|
| Local models | **none** | ollama `:11434`, direct | any number of profiles — safe |
| Codex | OAuth token in `~/.cli-proxy-api` (one file) | dedicated cliproxyapi `:<translator-port>` | `codex` alone |
| Private gateway | API key held in the profile conf | one shared adapter per model, ephemeral port | `gateway` alone |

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
3. Nothing. `_ccm_launch_window` reads `num_ctx` from the endpoint's own
   `/api/show` at launch, so an authored copy could only drift from it.
4. Nothing else required — an unprobed tag is clamped to Claude Code's 200,000
   default. Optionally, the internal model-window resolver records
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
`ccmorph-core adapter`'s cliproxyapi, model listing, and `ccmorph-core context-probe`
exactly as exported; a `settings.json` spelling of any proxy URL or `NO_PROXY`/`no_proxy`
var is stripped on projection so it never overrides what the launch exported. `HTTPS_PROXY` is deliberately absent from
`ProfileEnv`, so [the launch sweep](#the-env-lists-and-the-sweep)
never clears it. Nothing sets or blanks it for the adapter, the bridge or a
probe. The one launch that sets it is a native session with the router on: it
gets `HTTPS_PROXY`, `https_proxy` and `NODE_EXTRA_CA_CERTS` for its own per-run
agent proxy (see [the agent proxy](#6b-subagent-router)); the
person's own `HTTPS_PROXY` then becomes that proxy's upstream, not the
session's.

The one exception is a probe of ccmorph's own loopback services — adapter and
provider-bridge readiness on `127.0.0.1`. Those carry `--noproxy '*'`, because an
ambient proxy answers `000` for a service that is serving perfectly, and readiness
would never arrive.

A profile's own `env.CCMORPH_UPSTREAM_PROXY` is an explicit route for that profile's
session and wins over an inherited `NO_PROXY` exemption for its upstream; loopback
is still dialed directly. Ordinary clients without that knob keep the ambient
`NO_PROXY` contract above.

**Why the seam is gone.** Until 2026-10 a profile could declare `transport=<token>`
and ccmorph called out to a host runner to open the crossing. Every consumer then
had to be handed the resulting proxy explicitly — and each of those sites spelled
the hand-off as `HTTPS_PROXY="${_ccm_route_https_proxy:-}"`, which **blanks** an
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

Lifecycle, per adapter (shared by every session of one profile and model):

1. Read endpoint and credential from the profile via `ccmorph _env`.
2. Ask the endpoint what it serves. Discovery must **not** send
   `anthropic-version`, or proxies rewrite non-Claude ids into
   `claude-fable-5-dd-<reversed-id>` **[wire]**.
3. A fresh terminal launch without a saved model opens the existing model picker.
   Use a declared or cached per-model dialect when present; otherwise check only
   the selected model, using the serving client's URL convention. Headless launches
   without usable metadata/cache ask for an explicit model instead of probing the
   whole catalogue. Cache proven results.
4. Render a `0600` cliproxyapi config under `<profile>/adapter/`.
5. Supervise cliproxyapi on an ephemeral loopback port; print `PORT=<n>`.
6. Rewrite `ANTHROPIC_BASE_URL` to that port, then launch Claude Code.

Steps 4 and 5 run once per key — profile, bare model id, the conf's content (a
rotated key or `base_url` is a new adapter) and the `ccmorph-core` binary (an
upgrade is a new adapter). A launch takes the key's mutex, takes a shared lock on
its users file, and reads its record: an adapter that is running with the key's
`--shared <base>` argument is joined and its `PORT` handed back at once; else one
is started (own session, so no terminal's Ctrl-C reaches it) and recorded. The
same mechanism shares the provider bridge. The last session out (`Release`)
stops it; a launcher never signals an adapter other sessions hold, and a hop
releases its use of the profile it leaves. Each session also keeps one child,
`ccmorph-core util route-hold <users> --exit-on-stdin-eof`, on the key's users
file; it carries the session's shared lock, ends when its launcher dies (its
stdin is a pipe only the launcher keeps), and is how `ccmorph hop` names the
profile of a session that joined an adapter it did not start
(`util.SessionAdapter`); `Release` ends it first, under the mutex. A subagent
pick's hold (`--subagent`) has the same lifetime but answers for the profile the
subagent borrowed, never for the session's own, so hop ignores it. An adapter
whose last session was SIGKILLed notices on its own poll, under the mutex, that
no one holds the users lock any more, removes its record and exits. `--parent-pid` stays for callers
without sessions (the Remote Control edge, tests); `--port` runs until signalled.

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

cliproxyapi's inbound `api-keys` is instance-wide, so an instance shared across
credential domains lets one profile spend another's credential. A profile holding a
credential therefore gets its own instance, with its own key as the inbound key —
nothing new is minted and no second credential exists on disk beyond the rendered
config. This is the mechanism behind the boundary rule above; it is not an argument
for one process per profile.

### Supervision details that were each a bug once

- Cleanup runs on **EXIT only**. The pre-existing `trap ':' INT` must stay: an
  INT handler unwinds the relay loop and loses a queued profile hop.
- `SIGHUP` is trapped. Without it, `tmux kill-session` left a `0600` config
  holding the credential on disk.
- `--parent-pid` watchdog: an adapter started with it exits when that process dies; a shared adapter instead exits when no session holds its users lock **[test]**.
- Adapter reconciliation happens **inside** the relay loop, because a hop changes
  the profile and therefore the required instance.
- **The adapter always runs locally**, in the launcher's own process tree, so it
  inherits the launcher's environment — including any ambient proxy. Nothing on the
  launch path sets or clears `HTTPS_PROXY` for it; only the Claude child of a native
  router-on launch gets a different one (the agent proxy's) **[test]**.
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

Nothing, by default. The body, `metadata` and every header — including
`X-Claude-Code-Session-Id`, `X-Stainless-*` and the `User-Agent` — go upstream
as the client sent them **[test]**. The one per-profile opt-in that remains core
is identifier randomisation **[test]**:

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
`User-Agent` from the client's `claude-cli` version, and the adapter's passthrough entries
take theirs from the shim's `translator-user-agent` subcommand **[test]**. `env.CCMORPH_QUIRKS=off` gives the shim no hooks at all (no repair, no resend, no affinity header, no User-Agent rewrite) **[test]**. Anything beyond
that is a custom build: `env.CCMORPH_SHIM_HOOKS=<binary>` names a Go `main` that wraps
`quirks.FromEnv()` and calls `shim.Main`; the adapter runs it in place of the stock shim,
and a missing or non-executable file fails the launch.

### Transport retry and the provider breaker (direct route only)

The adapter passes `--retry-transport` to the shim it starts in `front_directly` and never
to the translator path's shim: with no translator underneath, nobody else retries, while
behind cliproxyapi a shim retry would multiply its own `request-retry` (which on 8.0.45
also retries 403 and 429). On a 429, 5xx or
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

### The usage sidecar: one metadata row per response id

The adapter hands the selected route to the shim in
`CCMORPH_MODEL_ROUTE` (it needs the spec anyway to prepare a newly picked
model). A shim holding that spec writes one metadata-only row for every
`/v1/messages` response it relays, at

```
${XDG_STATE_HOME:-~/.local/state}/ccmorph/usage/<YYYY-MM-DD>/<sha256(response_id)>.json
${XDG_STATE_HOME:-~/.local/state}/ccmorph/usage/<YYYY-MM-DD>.jsonl
${XDG_STATE_HOME:-~/.local/state}/ccmorph/usage/<YYYY-MM-DD>.jsonl.idx
```

Live rows use the day folder; a closed UTC day older than yesterday is compacted
into JSONL, one byte-identical row per line in original filename order. Its
hash-bound `.idx` keeps each original filename and modification time, so spill
names and incremental spend cursors survive. During replacement it also keeps
one `previous` index; a reader uses the generation matching the JSONL digest,
so a process killed between the two renames still has a readable archive. Every reader merges the archive
with any recreated day folder; a later file replaces its archived filename only
when it carries the same response and turn. A conflicting identity keeps both
rows, the archived one under a spill-style name. A multiline receipt, which
readers count but one archive line cannot hold, stays in its folder. A row no
reader counts (zero bytes, truncated, not one JSON object) is moved to
`ccmorph/usage-dropped/<day>/<mtime_ns>-<name>` with one stderr line, so the
day can close and its bytes stay as the record. A failed verification leaves
the source files untouched.
Compaction uses the existing store move lock, writes atomically, and re-reads
and verifies the full content, row count and response/turn identities before
removing any source file. Multiply-linked receipts remain in their folder until
the legacy move resolves their aliases. A quota call compacts at most one closed
day, held to a statusline's budget: a day folder over 2000 entries or 2 MiB of
receipts, or an archive and index over 2 MiB, is left whole after reading at
most that much, and no step starts after half a second.
`ccmorph-core usage-compact` drains the backlog and those larger days. A report refuses a busy
store with a plain error rather than printing a partial total. No daemon is added.
Every store read opens a receipt or archive without waiting on the open and
refuses anything but a regular file, so a FIFO or device left under a
receipt's name is named, never waited on. A receipt still there that a run
cannot read is skipped and named by quota, the report and the export alike,
and each still totals every other receipt, so the three agree: the report
goes on; quota carries that total beside its reason and fails the run; the
export writes nothing over the export already there and fails the run. A
receipt gone between listing and read is the store's own relocation, which
all three skip. A response held under both a flat name and a day folder's
counts once in every reader, by the day folder's copy.

The row is initially written in the day folder of the row's own UTC stamp, so a response id quoted in a Claude
Code transcript joins to what that turn
cost by computing that filename directly. The day folders are an index a
time-window read uses: it opens only the folders its window touches — a row
never sits in a folder before its stamp's day — plus any rows a pre-shard
build (or a move that could not rename) still holds flat at the top level.
If a gateway recycles an id, the
earlier row is never overwritten: when that file already holds a row with a
different `turn_id` (or one that cannot be parsed), the later turn is written
to `<sha256(response_id)>.<16-hex spill key>.json` instead, and a consumer that
needs every turn for an id reads the day folders, archives and flat store,
matching the `response_id` field. The spill key hashes `response_id.turn_id`.
If that name too holds another turn's row, the later turn takes the first free
spill keyed by `response_id.turn_id.N`, N = 1–3; a write only takes a name that
is free or already holds its own turn's row — the claim is a hardlink where the
filesystem has them and an exclusive create where it does not, atomic either
way — so a turn whose every name is taken loses its own row rather than destroy
one **[test]**.
Rewrites of the same record (the usage updates and `message_stop`) share its
`turn_id` and keep their file. `turn_id` is a random per-turn token, not the
`timestamp`, because separate turns can carry the same microsecond timestamp
and a timestamp was therefore not a usable ownership key. Rows written before
`turn_id` existed carry no token and stay readable:

```
{schema: 1, response_id, turn_id, route_id, profile, requested_model, task, session?, parent?, attempt,
 served_model, retries, masked?, response_model, timestamp, usage, complete}
```

`masked` is present only when secret masking replaced something: the number of distinct
values masked in that request, by kind (`{"API_KEY":1,"PASSWORD":2}`). Each request
carries the whole history, so it counts what that request kept back, not new finds
**[test]**.

`task` and `attempt` are the task tags below (`null`, `1` when a launch set none).
`session` is Claude Code's own session id, from the `x-claude-code-session-id` request
header (the usage hook reads `sessionId` from the transcript line), written only when it
matches the task tag's shape (`[A-Za-z0-9._-]{1,64}`) and is not the request's own
key (`x-api-key` or bearer token), and absent otherwise **[test]**. It is an opaque
grouping key, never a credential. `parent` is the launching session's id, subject to
the same validation and key exclusion, and is absent when unavailable or invalid.
`retries` is how many times the shim re-sent the request before the response this row
describes: up to two transport retries under `--retry-transport`, otherwise the single
unexpected-EOF replay, so `0` when it re-sent nothing **[test]**.

`usage` carries whitelisted numeric buckets only — `input_tokens`,
`output_tokens`, `cache_read_input_tokens`, `cache_creation_input_tokens`, the nested
`cache_creation` split, and the gateway's own billed `cost` when it reports one as a
number `>= 0` below the shim's `COST_LIMIT` (the largest amount a float still holds to
the cent, `2 ** 53 / 100`). `cost` is that billed amount and nothing else: no conversion
and no list price ever enters it. When the upstream bills outside the response (a provider reached directly, such as
DeepSeek's own API) the shim writes its computed amount as `estimated_cost` instead, in the
same US dollars: the four token
classes times the per-million price models.dev lists for the served model under the provider
whose `api` host is the route's upstream host (a class with no listed price is charged at the
input price; context tiers are not applied, so `estimated_cost` is a list price and an
under-estimate on a prompt past a tier). An upstream models.dev does not know gets no
`estimated_cost`. The shim never writes `estimated_cost` from an upstream's response and
never writes `cost` itself, so a reader that sums billed spend never adds an estimate.
The usage hook below writes rows in the same schema and with the same rule: its
rows carry `estimated_cost` at a list price and never `cost`, because a
subscription or long-lived token bills nothing per token.
The host's slice of `api.json` is cached in `prices-<host>.json` beside the receipts and
refreshed after a day. A billed cost is never replaced, and rows written before this existed
are not recomputed; rows written by builds that carried #34 before `estimated_cost` existed
hold that computed amount in `cost`, and nothing marks them as estimates. A string (`service_tier`), an unknown key or
a bool never enters the file, and neither does a prompt, a header or a credential
**[test]**; session identifiers are limited to `session` and `parent` above. `route_id` is a domain-separated digest
of the profile and the adapter's route identity; that identity is itself a
digest of `upstream + key`, so it, the key, its hash, the rendered config path
and the token are never written anywhere in the row.

**Task tags.** A launch through the adapter may carry `CCMORPH_TASK` (opaque
id, `[A-Za-z0-9._-]{1,64}`) and `CCMORPH_ATTEMPT` (digits). The launcher's
`CLAUDE_CODE_SESSION_ID` supplies `x-ccmorph-parent`; the child does not inherit it.
The launcher turns the
well-formed ones into Claude Code's `ANTHROPIC_CUSTOM_HEADERS` (`x-ccmorph-task`,
`-attempt`) and clears the variables so the session's children never inherit
them; a direct (no-adapter) launch carries none. Because the generated settings
strip every key the launch sets itself (the process environment must win), the
one diagnostics interpreter that answers the launch's other settings-layer
questions also brings back the user's own `env.ANTHROPIC_CUSTOM_HEADERS`, and
the launcher sends their lines in front of the tags, so a tagged launch no
longer drops a header such as a tenant id. After verifying the key the shim tags
the row and drops the internal headers before the upstream. **Task tags never
change the requested model**: the caller picks the model once per task with `--model`,
because a gateway rewrite would also override subagents.
`requested_model` is the exact client ID, `served_model` is the ID sent upstream after
resolution, and `response_model` is the ID reported to the client.

**Explicit profile model map.** An apikey profile may declare a JSON object such as
`model_map={"claude-sonnet-5-5":"gpt-6.1-sol"}` in its `.conf`. The adapter carries only
that profile's map into its native or translator shim. `/v1/messages` and
`/v1/messages/count_tokens` apply one exact lookup before preparing or sending the
model, and its key is the **wire** model ID: the id with the `[1m]` window marker
stripped, which is what the gateway is asked for — the shell strips that marker before
it hands the adapter a model to prepare, and a native client's `claude-sonnet-5-5[1m]`
picker row reaches the wire as `claude-sonnet-5-5` because Claude Code normalizes it,
so the launch, preparation and the request all resolve one key. The marker is
ccmorph's own tag, never part of a model id, so a key carrying it names nothing:
reading the profile refuses one with a plain error — at launch, and in the
`ccmorph _env` the adapter reads the map through — instead of running a map that
decides nothing **[test]**. Mapped targets are final: no family substitution or
recursive mapping. Responses keep the requested picker identity, while the usage row
records the gateway target separately. Missing maps and unknown keys retain the
existing resolution behaviour, including the no-downgrade rule for messages.
Unmapped token-count requests keep the pre-map pass-through: no
catalogue lookup, no compatibility preparation, and the next hop authenticates
them, while the per-launch inbound token check remains unconditional. The
opt-in device-id swap and tool-reference repair apply to them as to any count
post; only the model work is skipped.
The map applies to any matching request on that profile, including subagents; it
does not install a default map. Existing RC `tier.*` pins
run earlier in the proxy, so a map sees the pinned ID when a host has one.
Outcomes are appended with `ccmorph-core shim outcome <task>
accepted|rejected|escalated|parked` to `<state>/ccmorph/outcomes.jsonl`
(`{task, outcome, timestamp}`), joined to rows by task.

**Ownership.** The shim owns the write, ccmorph owns the format and retention.
Compaction changes storage only; no retention pruning deletes rows or days.
The consumer — Helm, or anything joining response ids — reads the live rows and
closed-day archives, with their index metadata, and nothing else. Nothing reads them back into a launch, they never
travel to a remote host, and they sit under the XDG *state* root rather than the
profile root because they are derived state: deleting the directory loses no
configuration, no profile and no credential, and the state root keeps containing
only what a launch needs.

**Lifecycle.** An SSE row is written at `message_start`, before the turn can
finish, rewritten on each usage update (`message_delta`) and once more at
`message_stop` — the only event that sets `complete: true`. Writes are atomic
(tmp + rename) at `0600`, so a crash, a truncated stream or a client disconnect
leaves the last known partial row rather than a half-written one, and a sidecar
that cannot write leaves the relayed response byte-identical. A non-stream JSON
message is one complete row.

**Limits.** The response id is the join key; `session` is an optional extra, absent from
rows written before it existed and whenever the client sent no usable session id. A response
whose id never reaches the client cannot be attributed: the shim's own
unexpected-EOF retry consumes an upstream 500 whose body carries no id, so that
call produces no row at all. Capture is off unless the adapter passed the route
spec, so a hand-launched shim writes nothing. Every session that runs through
`ccmorph-core adapter` carries the shim — it is the stable request shim, served inside the adapter's own process (one helper per gateway session; only a translator route adds the `cliproxyapi` child, a profile's `CCMORPH_SHIM_HOOKS` build is still spawned as its own executable, and one tether per adapter watches every child it spawns), interposed
with `--preserve-tool-ids` where the upstream does not recycle ids. A profile
with a `sub`, `token` or `provider` type writes them through its own usage hook
instead (below); `usage_route=direct` and an `apikey` profile on Anthropic's own
host are the paths with no row, and a Remote Control session's traffic is
already recorded by the add-on adapter that relays it, so the hook leaves those
rows alone. Coverage is per launched session, not per profile.

### What the gateway billed: the export and the report

A monitor reading transcripts cannot price gateway-routed traffic itself: the gateway serves
a model the client did not ask for and bills its own price, so the model a transcript names
is not the model that answered and a list price is not what was paid. The receipts above are
the record of what each turn cost, and two readers in this repo answer from them: the export
and the report. A third reader this section described from the first release — a private
usage-summary over a sqlite index — never shipped; #69 took the description out, and the
suite now fails if the document names a `scripts/` path the repo does not ship.

**The export.** `ccmorph-core usage-export` (`quota/export.go`) turns the receipts into a ccusage config dir, so the
ledger is ccusage and not a report tool of our own. It lives in `share/`, the one tree
every delivery path copies, so a Homebrew or one-liner install has it too, not only a
checkout (#261); `share/usage-export` is a short sh script that finds `libexec/ccmorph-core` beside it and execs the verb, and a checkout's `scripts/usage-export` only forwards to it. Run it as `share/usage-export --output ROOT [--since YYYYMMDD]`;
`--source` defaults to the state root's `usage/`, every `*.json` in it is parsed — the day
folders at or after the range's first day beside the flat rows, every folder when no range
is given — and it writes one project per profile, named with the profile alone so a
label cut to its head at a narrow terminal still names the profile (#383) — an unsafe
character in a profile name is replaced, a row with no profile lands in `unknown`, and
each folder carries a marker file that says whose it is, so a folder the exporter does
not own is never reconciled and never written into — a destination such a folder
already holds fails the whole export before anything is written, naming the folder,
exactly like a malformed receipt **[test]** — one `YYYY-MM-DD.jsonl` per local-time day,
and a `ccusage.json` that prices a billed or estimated cost as is and leaves every other
turn to ccusage's own list prices. It runs no Python, starts no service, and reads no
transcript and no credential. It reads the store through `shim.ReadUsageReceipts`, the reader the report and quota use, keys a response with `util.ResponseKey` and prices it with quota's `priceOf`, so a turn is one turn, and billed, estimated or unpriced the same way, in all three; `tests/go_helper_dedup_test.py` fails if the export or quota stops calling them. The export is stricter than quota on one point: a complete receipt it cannot place fails the whole export, where quota skips it. Each receipt's own `timestamp` decides
its day and its range, never the file's mtime **[test]**, and the exported stamp is UTC
milliseconds with a `Z`, the one spelling ccusage reads **[test]**. A turn the gateway
billed exports that billed `cost` (`costSource: gateway`); a turn the shim priced itself
exports its `estimated_cost` (`costSource: estimate`); a turn with neither exports unpriced
(`costSource: list`) and ccusage prices it **[test]**. A mapped row — the served id
differing from the requested one past one trailing `[1m]` either side — groups under the
served model, and every recorded identity stays in the row's `ccmorph` metadata **[test]**.
A damaged price — in `cost` or `estimated_cost`, with no good one beside it (a good estimate beside a damaged `cost` is used, as quota uses it) — a number no writer could have stored
(too large for a float, at or above the shim's own `COST_LIMIT`, negative, or not a
number at all), counts `unpriced` and exports nothing — never a corrupt number, never
fatal **[test]** — while a malformed receipt (another schema, an impossible
token count, a profile that is not a name) fails the whole export before it replaces
anything, naming the receipt **[test]**. Each run is a snapshot of its range: a day no
usable receipt supports any more is removed, earlier days and every file the exporter does
not own stay — a `ccmorph-<profile>` folder an export before #383 wrote is still ours,
so a full rerun clears its days — two overlapping runs never undo each other's days, and
the receipts themselves are never touched **[test]**. A receipt the listing named and the store
moved before its read — the pre-shard move or compaction relocating it — is skipped and
counted in the summary, never fatal, while one still there that cannot be read fails the
run **[test]**. The run ends with a summary for the person who
ran it, not a machine's JSON line: where the files went, every count by a name — the
three priced kinds, gateway, estimate and list, add up to the whole — money at cents,
and the exact ccusage command for that output folder, both paths shell-quoted so a
folder with spaces in its name does not break it **[test]**. A `--since` that is not
eight digits YYYYMMDD — dashes, an unpadded field, an empty value — is answered with
that format and an example, never a parse error **[test]**, and the help page keeps its
authored lines — the ccusage command on its own line, ready to copy — with every option
described **[test]**.

**The report.** `ccmorph-core shim report [--days N]` is the spend window over
the same receipts plus the outcome log, one day by default and wider with `--days`
**[test]**. It reads the outcome log first, then the day folders its rows need, beside
any rows still flat at the top level — a row never sits in a folder before its stamp's
UTC day — and each row's own `timestamp` still decides the window **[test]**. A report
with no task verdict in its window opens only its window's day folders; one with a
verdict reads every folder, because a task's earlier usage has no bound. After its rows
are read and its totals printed it moves the flat rows into the day folders of their
mtimes, once: the move reads no receipt, takes a name only the sidecar's own claim would
(a taken name leaves the flat row be), leaves a row younger than an hour flat (a writer
of the build before the shards may still rewrite it inside its live stream), and is safe
to run again; before and after it the report
prints the same totals **[test]**. It prints the total spend (the gateway's billed costs
only), unknown spend rows
(no cost, not estimated), estimated spend (a models.dev list price, never billed), and
spend by served model, where the model is `served_model` else `response_model` with one
trailing `[1m]` stripped and a row carrying neither is `(unknown)` **[test]**. Under
`tasks with outcomes` it prints the accepted count, the cost per accepted task —
whole-task, so a task's usage before the window counts, and `n/a` the moment any accepted task's
spend is unknown — and the first-pass and escalated shares **[test]**. A billed cost that
is not a finite non-negative number under the shim's bound is unknown spend, never a total
and never fatal **[test]**, and only `*.json` names are read, so the writer's own in-flight
`tmp*` name is never a second copy of a row **[test]**. The report prints aggregates only —
no task name, no path, no state directory **[test]** — a model label carrying a newline or
an escape cannot forge a line of it **[test]**, and the daily publish runs exactly
`report --days 1` and sends its stdout on **[test]**.

### The usage hook: subscription, long-lived token and provider

Pointing a `sub` or `token` launch at a loopback `ANTHROPIC_BASE_URL` loses two
things the session is entitled to. Claude Code 2.1.318 refuses Remote Control
outright under it ("ANTHROPIC_BASE_URL is set and does not point at
api.anthropic.com"; `_CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL` "does not apply
to Remote Control"), and a non-Anthropic base URL stops the first-party
defaults (the native 1M window, server-managed settings). A process-wide proxy
would keep those but change what every other process in the session reaches: a
Bash command, a hook or an MCP server using a TLS stack that does not trust a
per-launch CA fails its handshake, a nested `ccmorph run` would inherit the proxy
and attribute its rows to the outer profile, and a background job outlives
the launcher holding a dead address.

So the usage hook changes no network path. (With the router on, a native launch is separately put behind the per-run agent proxy; see [the subagent router](#6b-subagent-router).) Claude Code already records
what each response spent in the session transcript, and its `Stop` hook is
handed that transcript's path. The settings composed for the session carry one
extra owned entry in `hooks.Stop`:

```
<libexec>/ccmorph-core usage-row --profile NAME --pricing anthropic|any
```

It runs at the end of every turn with the hook JSON (`transcript_path`,
`session_id`) on stdin. The hook reads the assistant entries after its cursor —
a per-transcript offset under `usage-cursors/` in the state root, so two
sessions never share one — and writes one schema-1 row per response, keyed as
any other row: `response_id` from `message.id`, `served_model` from
`message.model`, `timestamp` from the entry, and `turn_id` the digest of
`message.id` and `requestId`. That token makes the write idempotent: the same
response always owns the same row, so reading a transcript again replaces the
row instead of spilling a duplicate, and a line still being written waits for
its newline. Claude Code writes one transcript line per content block of a
response — a thinking block, a text block and a tool_use block are three lines
with one `message.id`, one `requestId` and the same usage — so the hook folds a
response's lines into its one row, keeping the per-key maximum of their usage
objects, including lines a later pass reads; a response is never counted twice
**[test]**. `requested_model` is null — the transcript names only the model
that answered — and `complete` is true, because an entry exists only once its
response finished.
The line's content, headers and credential are not read and never stored
**[test]**. If a row for that response id already exists from another ccmorph
writer — a Remote Control session and a launch nested inside one run the
traffic through an adapter that records it — the hook leaves that row alone, so
one turn still writes one row **[test]**. Inside a Remote Control edge (`CCMORPH_EDGE_ROUTE_ENV` set) the hook writes
nothing at all: the adapter translates usage, so the id check alone cannot see
the twin **[test]**.

Rows from these launches carry `estimated_cost`, never `cost`: a subscription or
long-lived token bills nothing per token, so there is no billed amount to
record. The price comes from models.dev by provider id (`anthropic` for sub and
token, any provider for a bridge, its vendor's own entry first), because
models.dev gives a first-party vendor no `api` host for the host-keyed book to
find. The launcher refreshes that slice in the background at start; the hook
prices from the cached slice and never waits on the network, so a model with no
cached price keeps its tokens and carries no estimate. `route_id` is a digest of
the profile and the `transcript` source, and the row holds no header, body,
token or cookie **[test]**.

Non-failures: the hook swallows every error and exits 0, so a missing or
unreadable transcript can never fail a turn. The ways a launch declines are an
`apikey` profile, no profile, and the profile's `usage_route=direct`; all three
compose no hook, and `settings-compose` strips the owned Stop entry first, so a
direct launch also removes one an earlier launch installed. A user's own Stop
hooks are kept, and the owned entry is never folded into the profile layer
**[test]**.

What is not covered: rows appear when a turn ends, not while it streams; a
session killed mid-turn records nothing for that turn; and an entry with no
`message.id` or no usage object writes no row. Nothing else in the session —
Remote Control, a nested launch, a Bash command, an MCP server, a background
job — sees any difference from a plain `claude`.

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

Rejecting a parameter is not grounds for dropping a model. Two config mechanisms
absorb the difference instead:

- `payload.filter` strips `reasoning_effort` for `chat-noreason` models.
- `payload.override` clamps `max_tokens` to each model's own stated cap, read
  from that model's error text rather than assumed.

`disable-image-generation: "chat"` is required. Without it the Responses provider
injects an image_generation tool and the upstream rejects the call with
`imagegen deployment must be provided through header
x-ms-oai-image-generation-deployment` **[wire]**.

### Translator config workarounds

Each workaround `adapter/render.go` writes was re-checked against 8.0.45 source and
a black-box run (real binary, loopback fake upstream) **[src][wire]**. The
Antigravity rewrite is the one row `util/bridge.go` writes, and it carries its own
floor:

| Setting | source | Verdict |
|---|---|---|
| `request-retry: 3` | `sdk/cliproxy/auth/conductor_selection.go` `isCredentialRetryRoundStatus`: 403, 408, 429, 500, 502, 503, 504 plus transport EOF | keep. **429 and 403 are now retried too**, immediately and without backoff; one 502, 429 or EOF then 200 reached the upstream twice, `request-retry: 0` did not retry |
| `disable-image-generation: "chat"` | `internal/config/disable_image_generation_mode.go` | keep. Without it a Responses call carries `tools:[{"type":"image_generation"}]` upstream |
| `disable-cooling: true` | `internal/watcher/synthesizer/config.go` (`disable_cooling` metadata) | keep. Without it the call after one 500 returns 503 `auth_unavailable` with no upstream hit |
| `rebuild-mid-system-message: true` | `internal/runtime/executor/claude_signing.go` `rebuildMidSystemMessageEnabled` | keep. Off: a `role:"system"` message reaches the upstream; on: it is folded into `system` |
| `cloak: mode never` | `internal/runtime/executor/claude_executor_cloaking.go` `resolveClaudeWirePolicy` (`Uncloak`); 7.2.110 `helps/cloak_utils.go:41` `ShouldCloak` | **version-gated**. On 7.2.110 no block means `auto`, which cloaks any client whose User-Agent is not `claude-cli` (frozen cc_version billing header), so `never` is written for translators < 8.0.34. Since 8.0.34 `never` strips Claude Code's billing header, identity system block, `metadata.user_id` and `diagnostics` and rewrites the User-Agent, while no block forwards the caller verbatim, so it is omitted. The version comes from `cliproxyapi -h` (banner, exit 0); an unparseable version counts as new |
| `antigravity: sensitive-patterns-replace` | upstream 905e70c48 (2026-11-14), first released in 8.0.70 | **version-gated, floor 8.0.70**. Rewrites the Claude Code system-prompt lines Antigravity answers with 429 RESOURCE_EXHAUSTED (identity, security and pasted-content lines). Below the floor the section does not exist: the bridge's plain `yaml.Unmarshal` (no `KnownFields`) drops it without a word, so the bridge starts, lists models, and every turn answers 429. The bridge reads the same binary's `-h` banner once before rendering; below the floor it writes no section and prints the repair (`upgrade cliproxyapi`). At or above the floor, and on an unparseable banner, the section is written. |
| `thinking.block_binding` filter | `claude_executor_request.go` `applyClaudePreservedThinkingBinding` runs before `ApplyPayloadConfigWithTrackedPaths` (`claude_executor_execute.go:246-249`) | keep. Sonnet 5.5 with a signed thinking replay: field and `thinking-binding-controls-2026-08-01` beta header present without the filter, absent with it |
| never put `system` in `payload.override` | payload override | keep. `override: system` replaces the whole field |
| `display-name` on `oauth-model-alias` | `internal/config/config_types.go` `OAuthModelAlias.DisplayName` | keep. Not written by the adapter; only the root-owned `:<translator-port>` config uses it |

### Gemini thought signatures on the chat path (#646)

Gemini 3 and later reject a tool turn unless each `functionCall` comes back with
the `thought_signature` the model issued for it (Vertex answers `400 ... missing a
thought_signature in functionCall parts`). Behind a chat-completions gateway the
signature arrives in `choices[].delta.reasoning_details[]`. Each hop, checked
for `gemini-4-carbon` (wire capture 2026-11-18, tests 2026-11-20):

| Hop | Verdict |
|---|---|
| Gateway | carries it, as `{"type":"tool","text":"Bash","signature":"..."}` entries **[wire]** |
| cliproxyapi up to 8.0.76 (upstream) | **drops it**: the next request's assistant message has `tool_calls` but no `reasoning_details`. It also merges parallel tool calls that share `index: 0` into one call with two JSON objects as arguments **[wire]** |
| akleizor/CLIProxyAPI from `v8.0.76-akleizor.4` (the carrier landed in `.1`, the final-text fixes around it in `.2` to `.4`) | keeps it: the reply ends with a thinking block whose signature is `cliproxy-reasoning-details:` plus the base64 of the gateway's array, and the next request turns that block back into `reasoning_details`; a new `id` at a used index starts a new tool call. Its tests `TestReasoningDetails_StreamReplayIssue646` and `TestStreaming_ReusedToolIndexIssue646` (package `internal/translator/openai/claude`) fail on `9adde20a47^` and pass on the tag **[test]** |
| Claude Code, unrecognized model | replays the signed block on the next request **[test]** |
| ccmorph shim | passes it through: `malformedThinking` (`shim/transform.go`) keeps the block (text `.`, signed); `resendWithoutThinking` (`quirks/quirks.go`) runs only after a 400, and on a model the translator serves on its chat path it drops every other thinking block but keeps the carrier **[test]** |

Install the fork with `brew install akleizor/tap/cliproxyapi` (macOS arm64 only);
`findTranslator` finds it unchanged. `make shim && python3 tests/native_gemini_signature_smoke.py`
runs one Bash turn through the real Claude Code, `ccmorph-core adapter`, the
translator on PATH and a loopback fake of the gateway that answers Vertex's 400
when the signature is missing. It prints `ASSERTION PASS` on the fork;
`--translator <path>` with an upstream build fails the turn and prints one line
that names `thought_signature` and the upgrade, never the raw Vertex paragraph.

Only Gemini's own refusal is rewritten to one line, by `thoughtSignatureRefusal`
(`shim/transform.go`): a 400 whose error message, read from the JSON rather than
the whole body, starts with `Function call is missing a thought_signature in
functionCall parts` (Vertex relays it behind `Google Vertex bad request: `). A
400 that only names the field, a 400 that merely quotes the sentence, and every
other status pass through unchanged.
Behind the translator the line names the cliproxyapi build that sends the
signature back and the command that installs it; on a direct route it names the
gateway, because there the shim relays the history unchanged.

The 400 resend keeps the carrier where the route needs it. The adapter writes the
ids of its chat-path rows (`chat` and `chat-noreason`) to a file beside the
translator config and names it in `CCMORPH_TRANSLATOR_CHAT_MODELS_FILE`; the shim
rereads that file on each resend, so a model selected mid-session is already on
the side of the adapter that wrote it. For a request to a listed model the resend
drops every other thinking block but keeps the carrier, and sends nothing when
the carrier is all it could drop. Everywhere else (a direct route, and the
translator's Anthropic passthrough) the carrier goes with the rest, because a
native Anthropic route rejects that signature: that is what lets a conversation
continue there after a hop or a `/model` switch. When the resend is refused with
a non-retryable 4xx too, the client gets the upstream's first 400, never the
refusal the repair provoked; a retryable 429 is passed through, so the breaker
counts it. A mid-session prepare that fails, a failed write of the list itself
included, puts the previous config and list back before it exits, so the running
translator keeps its route **[test]**. Known limit: `ccmorph add` and doctor still
name `brew install cliproxyapi`, the upstream build without the fix, because the
fork's package exists only for macOS arm64.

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

For a routed id, the launcher reads only local data. `_ccm_launch_window`
uses the canonical `model-window` resolver: an explicit `CLAUDE_CODE_MAX_CONTEXT_TOKENS`
pin wins outright; otherwise the profile's exact manual override
(`context_window.<model>`) wins over its `context_discovered` metadata, which is
tried by exact model id first and then by glob pattern. If no value is known
there, `model-window` falls to `MODEL_WINDOW_ENDPOINT_JSON` (the current launch's
own endpoint listing), then to Claude Code's 200,000 default. There is no
separate on-disk cache file and no cross-profile registry read — everything but
the endpoint listing lives in the one profile's `.conf`.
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
- **The window is the only lever on the trigger.** `aY` takes
  `min(context window, CLAUDE_CODE_AUTO_COMPACT_WINDOW)`, so raising one without the
  other changes nothing. `_ccm_launch` sets both together or neither.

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
`/v1/models` listing it already fetched to `ccmorph-core context-probe --listing-stdin`,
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

`_ccm_invariant_warn` is that check (a launch reaches the same two halves through the
one interpreter it runs, `_ccm_launch_diagnostics`) and it names any offender, rather than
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

### Two ceilings that were guesses

| Model | Ceiling | How it was established |
|---|---|---|
| `claude-sonnet-4-6` | **1,000,000** | the gateway states it: `prompt is too long: 1201388 tokens > 1000000 maximum` |
| `glm-5.2` | **700,000 – 1,400,000** | 700,000 arrived intact, markers at both ends echoed; 1.4M, 2.1M and 3M all refused |

`claude-sonnet-4-6[1m]` matters because Claude Code offers that row unconditionally and
no allowlist can remove it: `[1m]` forces a 1M window and an 833,000 trigger, which the
probed 1,000,000 clears.

**glm-5.2 did not truncate, and did not error either.** In the 2026-08-02 check, an
over-limit request answered **HTTP 200** with empty content,
`stop_reason: "model_context_window_exceeded"`, and `usage` all zeroes. That is an
observed result for that route, not a billing guarantee for future probes. Claude Code
recognises that stop reason and reports "The model has reached its context window limit"
**[src]**, so the failure is visible rather than silent. The registry's standing note
that it "truncates silently" was inferred from acceptance alone; acceptance is neither
truncation nor success.

Hence the rule that makes the invariant maintainable rather than a coincidence:

> **The ceiling is the launched model's window; the budget is the user's.**
> `CLAUDE_CODE_MAX_CONTEXT_TOKENS` is fixed at process start and is the only
> ceiling a non-claude id has, so ccmorph sets it to the LAUNCHED model's sized
> window. The user's own `autoCompactWindow` and `CLAUDE_AUTOCOMPACT_PCT_OVERRIDE`
> then apply to that window natively: one cap and one percentage serve every
> model, because the engine's trigger is `min(ceiling, cap) × pct`. A model with
> no size keeps the route's largest window and a conservative budget.
>
> The earlier rule set the ceiling to the route's LARGEST window, so a mid-session
> switch up could use its full window. That made the user's cap the only limit for
> every non-claude model: on a route with a 1,048,576-token sibling, a 114,000-token
> model launched directly was told it had 470,000 and never compacted. The trigger
> is fixed for the session's life, so a switch DOWN is still fatal; a switch UP now
> runs capped at the launched window, which wastes room but never fails. A switch
> down is fatal because a model whose wall sits under the trigger can never
> compact, so it runs into the gateway's over-limit error — and by then the
> transcript no longer fits in a `/compact` summarization request either, so the
> session cannot be recovered at all.
>
> **The scalar is a cap, not the window.** `autoCompactWindow` is one integer per
> session, but the engine never uses it directly: `CL()` returns
> `min(ceiling(model), scalar)`, and `ceiling(model)` is recomputed **from the
> model in force on every call** — `[1m]` → 1e6, any other `claude-` id → 200,000,
> a non-claude id → `CLAUDE_CODE_MAX_CONTEXT_TOKENS` **[src `zE`]**. So one scalar
> already yields per-model windows. In a session capped at 1,000,000, a switch to
> `claude-haiku-4-5` self-corrects to a 200,000 window and a 144,000 trigger, and
> `claude-opus-5[1m]` sits at 1,000,000/784,000 — each at ~78% of its OWN ceiling,
> natively, with nothing from ccmorph.
>
> The gap is narrower than "one window per session" suggests, and it is entirely
> in the **non-claude** family: every routed model shares the single env ceiling,
> so `min()` cannot tell a 700,000-token model from a 1,048,576-token one. There is
> no general per-model hook to fix that with — `DM()` is hardcoded to
> `claude-sonnet-4-6`, `modelOverrides` maps only the four tier aliases, and the
> engine's own per-model map is gated on a first-party connection
> (`if (k() !== "firstParty") return null`, which is why `~/.claude.json` carries
> `"autoCompactWindowsCache": null`). Subagents are unaffected either way: each
> query carries its own window.
>
> **Therefore the default names, and does not hide.** The exposure is one family
> and one direction: a switch to a *smaller non-claude* model. Making it safe would
> mean lowering the scalar to that model's wall, which taxes every large model in
> the same session — on a 1M-to-200k route that is 640k of headroom surrendered to
> protect a model the user may never select. Hiding it instead costs them a model
> they chose on purpose, often a reviewer. Both are worse than telling the truth:
> the launch advisory names each risky model with the exact token count past which
> it stops compacting, largest first, because the useful warning is the 700k model
> that dies at 700k and not the 258k one nobody would take into a long session.
> Below the trigger every model is safe; the person holding the session is the one
> who knows whether it will grow past that. `CCMORPH_WITHHOLD_FATAL=1` switches to
> removal (`_ccm_withhold_fatal_switches`, generated settings only — the layer always
> keeps every model, and a session launched on a smaller one offers the whole route
> again).
>
> The remaining direction is safe: switching to a LARGER model compacts early, and
> becomes exact when explicitly selected for a future launch.
> `CLAUDE_CODE_DISABLE_UNKNOWN_MODEL_WINDOW_ENFORCEMENT=1` stays set because the
> engine's own enforcement would clamp a routed model to its guessed default
> rather than the probed one.

`CLAUDE_AUTOCOMPACT_PCT_OVERRIDE` is removed from codex. It enters as
`min(usable − usable×reserve, usable×pct/100, usable − 13000)` **[src]** — a ceiling,
never a floor, so the 90 it carried could only ever compact *sooner*.

ccmorph ships **no display machinery** for any of this. A v1.7.x statusline
(display-only — it repainted a number the engine never used) was removed; a
leftover `statusLine` entry it wired into a profile is cleaned up by
`_ccm_unwire_statusline` at provisioning, and a statusLine the user set
themselves is never touched. What the engine budgets, its own surfaces
(`/context`, `/autocompact`, the built-in indicator, any statusLine the user
runs) display natively.

Why the settings key and not the env var: the binary consults
`CLAUDE_CODE_AUTO_COMPACT_WINDOW` BEFORE the settings layer on every
resolution, so an env pin permanently shadows the user's own `/autocompact`
command. The derived budget therefore enters as the native `autoCompactWindow`
setting in the generated settings — filled only where no valid value exists, so a
value the user saved (canonical settings, or `/autocompact`, which lands in the
generated file and is folded into the profile layer) always wins. A launch on a
model other than the profile default carries its budget in the environment instead
(see [Launch contract](#launch-contract-arguments-pass-through)). A conf that pins `env.CLAUDE_CODE_AUTO_COMPACT_WINDOW` keeps env
semantics: an author override outranks everything, including `/autocompact`.

Mid-session, the running engine re-reads nothing from disk — verified live
(2.1.246): an external `settings.json` edit is invisible to the session, across
`/model` switches and turn starts; only `/autocompact` itself (which patches the
flag layer in-process) moves the trigger inside a session. So per-model
exactness is delivered at launch, the ceiling covers every switch target, a
model the session's budget cannot compact is named by the live advisory (and
withheld only under the opt-in `CCMORPH_WITHHOLD_FATAL`) rather than hidden by
default, and a switched-into model becomes exact again when explicitly
selected for a future launch.

Context limits are configuration or discovered data, never constants in the
source. the internal model-window resolver sets or removes an
exact manual override in the profile `.conf`. That same `.conf` also holds
`context_discovered`, a JSON blob keyed by the profile's current route
fingerprint that `ccmorph models probe` writes. A tier alias (`opus`, `fable`) resolves
through the profile's own `ANTHROPIC_DEFAULT_<TIER>_MODEL` to the model that
actually answers. No schema bound, budget or window lives in `ccmorph.sh`
either — a value outside Claude Code's own bounds on the setting
(`.int().min(1e5).max(1e6)`) is dropped silently, so a clamped constant would
only pretend to guard it.
`test_no_context_window_is_written_into_the_source` fails the build if a window
literal reappears.

`ccmorph models probe <account>` is metadata-only by default. It spends 0 inference
tokens, runs under a 30s whole-run deadline with `min(1s, 10%)` reserved for
cleanup, and records positive integer gateway fields even when their values are
equal. It preserves an existing discovered value for a model already known on
the current route; if the listing now states a
different value for that same profile/model, `context_discovered` records a note and
waits for explicit retest rather than guessing which value is right. A route
change (endpoint or credential) invalidates the whole
`context_discovered` blob for that profile, so stale data from a retired route
can never masquerade as proof for the new one.

Inference probing is a paid last resort: `ccmorph models probe <account> --model <id>
--allow-inference` requires a single profile/model pair, skips already known
windows unless `--probe-all` is also set, and uses a 10s per-wait
`--probe-timeout` by default (each socket wait, not the whole exchange; the run's
`--deadline` bounds the total). `--bisect` additionally enables hidden-ceiling
search and requires `--allow-inference`; only an actual context overflow counts
as the ceiling, not generic errors or timeouts. Rejections and timeouts are not
guaranteed free, and the first accepted prompt itself can be billed; the request
uses character estimates up to 6,000,000 characters, not a known token count. No
live paid probe evidence exists for this change.

## 5b. Choosing a model

Claude Code can list what the endpoint serves. It is off by default:

```
env.CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1
```

With it set, Claude Code GETs `/v1/models?limit=1000` at bootstrap and adds the
results to the `/model` picker, labelled `From gateway`, with the active one shown
as `Custom model`. Unset, it logs `[Bootstrap] Skipped gateway /v1/models
(CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY not set)` and the picker shows only the
built-in catalogue — which is why a routed profile appeared to offer Claude
subscription models and none of its own.

Verified on both routes **[wire]**: gateway lists its gateway models
(`claude-opus-4-8 ✔ From gateway`, `… +30 models`), and codex lists `:<translator-port>`'s
(`GPT 5.6 Sol`, `GPT 5.6 Terra`, `qwen3-coder`). Enabled in the conf for
`gateway`, `codex` and `qwen`. Cost is one request per launch.

`modelOverrides` does not help and should not be proposed again: it maps an Anthropic
id to a provider-specific id, which would surface gateway models under Claude names —
an alias namespace that drifts against the endpoint's real list **[src]**.

### The picker rows are projected, not discovered

Claude Code builds a row three ways and only one lets a description through **[src]**:

| Source | Label | Description |
|---|---|---|
| built-in catalogue | its own | its own |
| gateway discovery (`u5r`) | **ours**, from `display_name` | hardcoded `"From gateway"` |
| `modelPicker.options` (user settings) | **ours** | **ours** |

The third reads `{model, label, description}` verbatim from user settings, so the
picker projection writes the rows into the profile's settings layer (`modelPicker` is
profile-owned, like `availableModels`) at every launch, and discovery stays **off** for
such a profile: discovery keeps only ids that name Claude, and its hardcoded string
would win the dedupe. The rows once went to `additionalModelOptionsCache` in the
profile's `.claude.json`; Claude Code owns that cache and rewrites it from its account
bootstrap whenever the profile also holds a Claude sign-in (as Remote Control needs),
which left the picker with the account's own rows and none of the gateway's
**[src][wire]**. A projection removes from that cache only a row whose value it now
carries, so a row an older launch left there does not show twice.
A profile with a session open never frees its live lock, so the projection does not wait
for one (#1113, maintainer decision 2026-11-30): when the locked rewrite is refused for
an open session, it edits only the keys it owns (`modelPicker`, `availableModels`, a
disguised `model`) in the layer and in the generated `settings.json`, and renames each
file only if it is still the file it read; a write that lands in between starts that
file's pass again. It holds the live lock shared on its own descriptor while it does,
so it still waits out a fold or any other writer that holds the lock exclusively.
`.claude.json` is left for a launch with no session open.
Keeping discovery off also keeps it out of the launch/add critical path; the background
helper may refresh the cached model inventory for the next launch.

A row's description names the route it came from. A profile declares `tag=<name>` in its
conf (for example, `Primary` or `Alternate`); the launcher passes it to `_ccm_project_picker`,
which stamps it on every projected row. A profile that declares none falls back to the
concise built-in `Gateway`, so an untagged route still reads honestly **[test]**. This is
a bootstrap display value, not a capability claim — it says where the model comes from and
infers nothing about what it can do.

Everything else in a row is derived. Ids and names come from the endpoint as it answers
now, and **every chat-capable model it serves is offered, probed or not**. A row used to
require a ceiling — from the endpoint's declaration or from discovered data — and was
dropped otherwise, so as never to promise headroom a model lacks. That reasoning was
inverted: with no window, `model-window` falls to its last rung and the session gets Claude
Code's 200,000, the *smallest* budget available, so such a row under-promises and cannot
overflow. What the gate cost was every model added since the last successful probe,
and every model whose provider refuses the probe at all — a permanent condition, not a
temporary gap. Probed on one gateway 2026-09-08: **43 served, 30 offered**; four models
were invisible for having no discovered entry, and one for having an entry bound to a
different
route. Existence is the endpoint's fact, capacity is `model-window`'s, and fusing the two
questions into one `if` answered neither. A model whose window is genuinely too small to
compact remains selectable and is handled downstream, where the real budget is known: the
live launch advisory names it, and `CCMORPH_WITHHOLD_FATAL=1` removes it from that session
only. Note the split precisely — both of those read a **probed** wall (`_ccm_hazard_set`
skips any model without one), so they speak about known-and-small models; an *unprobed*
model is covered instead by the unprobed advisory and conservative compaction fallback below. Projection is a full replacement, like the MCP projection,
so a withdrawn model stops being offered instead of lingering — and an unreachable
endpoint leaves both files untouched, because yesterday's rows are still true and a
model list changes far less often than a network does **[test]**.

A row's value is the model's **real id**, not the disguised one. The disguise exists so
gateway discovery will list a non-Claude model at all — it filters ids on
`^(claude|anthropic)` before adding them — and a projected row skips discovery entirely.
Carrying the disguise there is actively harmful: a value starting with `claude-` makes
Claude Code skip `CLAUDE_CODE_MAX_CONTEXT_TOKENS` and cap the session at **200,000**
however the profile is configured, so a row that promised a 372k window delivered 200k,
and the compaction trigger fell from 299,200 to 153,000 with it. Both endpoints route the
real name **[wire]**.

That mattered more than a wrong label. At a 200,000 window the gap between the trigger
and the blocked threshold is 44,000 tokens, so any single injection larger than that —
a big file read, or the 209k `claude-api` skill — clears both in one message and the
session hits `Context limit reached` without ever compacting. Restoring the real window
widens that gap to 69,800; it does not close it, and no window value can.

The picker reads the real gateway catalogue before inference is redirected to the
adapter. Projection finishes before the session budget and generated settings are read.
An incomplete protocol cache therefore cannot truncate model visibility, including on
first launch. Every valid model ID without an explicit `chat_completion: false` is
shown; model-name guesses and missing context metadata do not exclude rows. Genuine
Claude IDs remain visible too, with a derived `[1m]` suffix only when supported by the
context resolver.

`availableModels` remains the generated Claude-facing projection, not a protocol
allowlist. A listed model may still fail inference if the gateway's capability claim
is wrong or its protocol has not been classified. Classification remains separate;
listing does not probe every model or promise every model accepts `/v1/messages`.

A ceiling comes from local data at **launch**: `_ccm_launch_window` reads
the profile's manual override first, then its `context_discovered` entry for
that exact model, then a glob match within the same blob.
This rule once also governed which rows the picker offered; it no longer does,
since a row needs no ceiling. It still decides every window. When a metadata refresh conflicts with
an existing discovered value for that model, ccmorph keeps the existing value, discloses the
listing's different claim, and requires an explicit retest before replacing it.

An unprobed launch gets the resolver's **conservative compaction fallback** through
`autoCompactWindow`, while the process retains the route-wide context ceiling.
Clamping that environment ceiling to the fallback also clamped every later `/model`
choice, even when the switched-to model had a known larger limit. Both known and
unknown launches now narrow compaction through the same native setting **[test]**.
The ceiling is not a claim about the unknown model's upstream limit. Compaction
remains session-wide after a switch: launch directly with the desired model for its
exact budget, or explicitly adjust native `/autocompact` when appropriate.

A model stored from before the rows carried real ids is **rewritten** to its real name,
not merely tolerated. Otherwise the profile keeps the 200,000 window until the user
happens to re-pick, which is not a thing anyone would think to do. Both ids address the
same model, so nothing changes but the window.

The conf's model **and whatever a live session has already chosen** are kept in the
allowlist. Dropping either does not refuse it: Claude Code *remaps* an unlisted model
onto its own catalogue, which a routed endpoint has never heard of — which is how a codex
session came to ask `localhost:<translator-port>` for `claude-opus-5` and take a 502. Replacing the
list under a running session is exactly when this bites.

The profile's own model is kept in the allowlist whatever shape it has. codex's
`model=gpt-5.6-sol` is an id the endpoint only ever lists in disguise, so writing the
allowlist from the projection alone removed it — and a model outside the allowlist is
not refused but *remapped*, onto Claude Code's own catalogue, which a routed endpoint
has never heard of **[test]**.

Both routed profiles are projected **[wire]**: codex renders 13 rows including all four
effort variants (`GPT 5.6 Sol (xhigh)`), gateway its own set (`glm-5.2`), each tagged
with the profile's route. The label is the bare model name — a `· 700k` suffix went
stale the day a route was reprobed, and the session budgets the real window
engine-side anyway. `availableModels` is written from the endpoint inventory, not the
discovered-window data, so newly served chat-capable models are selectable before any paid
ceiling probe. Known sub-trigger models are still named by that invariant check, and
`CCMORPH_WITHHOLD_FATAL=1` can remove them from that launch's generated settings.

### Hiding the models the profile cannot serve

Discovery only ever **adds** rows, so a routed profile's picker still offered the
whole Claude subscription catalogue. `availableModels` in the profile's
`settings.json` removes them: Claude Code drops every picker row outside the list.
The schema calls it admin-owned ("typically set in managed settings"), but the user
tier is read — verified by a request that the allowlist refused **[test]**.

| Profile | `availableModels` | Why |
|---|---|---|
| `codex` | three tier aliases plus five explicit `gpt-*` ids | eight entries; no longer uses the cloak prefix below |
| `qwen` | `qwen2.5:32b` | exact tag; hand-curated, not projected |
| `gateway` | tier aliases plus the projected served ids | mirrors the endpoint; 21 entries as projected |
| `profile` | the projected served ids, plus `fable` | same shape, no bare `opus`/`sonnet` |

A permitted bare family alias shadows the explicit `[1m]` row for that family, so a
profile wanting a 1M Claude launch must not list both (§ what a tier mapping does).

Entries match on a `-` boundary, so **one prefix can cover a whole cloaked namespace**:
`claude-fable-5-dd` admits every disguised id the translator serves without naming any of
them, and stops matching the moment its catalogue changes shape rather than silently
going stale **[test]**. The cloaking itself is still live and pinned by the suite; the
`codex` profile simply no longer relies on the prefix, listing explicit ids instead.

Three sharp edges, each of which cost a wrong answer here:

- **The list must contain the profile's own model or its pinned family alias.** A model
  outside both is not refused, it is *remapped* — and the remap walks Claude Code's
  built-in catalogue, not the endpoint's, so the session dies on `502 unknown provider
  for model claude-opus-5` **[test]**. Both gateway profiles therefore list the
  explicit `[1m]` ids their endpoint serves; `gateway` also still permits the bare
  `opus`/`sonnet` aliases, which now resolve to those same served ids unmapped.
- **The suffix is invisible to matching.** `[1m]` is stripped before comparison. A
  permitted pinned family alias therefore owns the picker row and suppresses explicit
  versions from the same family; otherwise the 200k plain row reappears beside it.
- **Default always survives, and it is not the configured default.** The one row an
  allowlist can never remove. It resolves through Claude Code's own unpinned default,
  which need not be the id `model=` launches — `ANTHROPIC_MODEL` establishes launch
  precedence, but the row stays selectable, so an unserved resolved id is a routing
  failure waiting to be clicked, not merely misleading text. A tier mapping is the only
  lever over it, so one is warranted when that id is unserved.

### Pinning a row the endpoint cannot advertise

```
env.ANTHROPIC_CUSTOM_MODEL_OPTION=<id>
env.ANTHROPIC_CUSTOM_MODEL_OPTION_NAME=<label>
env.ANTHROPIC_CUSTOM_MODEL_OPTION_DESCRIPTION=<subtitle>
```

Adds exactly one row, deduped against the built-in catalogue. Two jobs nothing else
does. `qwen` gets a named row at all: ollama advertises `qwen3-coder:64k`, discovery
filters ids on `^(claude|anthropic)`, so without this its picker held nothing but
Default.

### What a tier mapping does, and the window it does not buy

`env.ANTHROPIC_DEFAULT_<TIER>_MODEL` names the model a tier alias resolves to on this
route. Probed against client 2.1.274 through a local recording stub, the **unmapped**
aliases send `opus` → `claude-opus-5`, `sonnet` → `claude-sonnet-5`,
`fable` → `claude-fable-5-1`, `haiku` → `claude-haiku-4-5-20251001` **[wire]**.

Two distinct reasons to set one:

- **Servability.** The client's own target for that alias is not served by the route, so
  the tier is dead without a mapping. Neither gateway serves `claude-fable-5-1`, which is
  why `fable` carries one on both.
- **Task scope.** The operator wants the tier to *mean* a model chosen on merit from the
  whole catalogue. This is a deliberate choice, not a defect, and it is what both gateway
  profiles do — a picker row's family name is then not the answering model's family. The
  cost is exactly that mismatch: everything resolving the alias, including helper calls
  and subagents, answers from the mapped model whatever the row is called.

**A mapping does not buy the `[1m]` window, and it is important not to believe it does.**
For a `claude-*` id the window is chosen by the id: `[1m]` reads 1M, a bare `claude-`
prefix takes a hardcoded 200,000 and ignores the env ceiling. ccmorph derives the
suffixed `send_id` only when the **launch target itself** starts with `claude-` — the gate
`strings.HasPrefix(target, "claude-")` in `cli/run.go`; a bare alias never does, and the mapped
target is read separately, for budget sizing alone, where `pmodel = resolved` in
`cli/context.go` swaps the alias for the model behind it. So mapping `opus` → `claude-opus-5`
leaves a `--model opus` launch on the 200,000 family ceiling — the mapping changes which
model answers, not which window it gets. Two further limits: the tag is inert under
`CLAUDE_CODE_DISABLE_1M_CONTEXT` **[src]**, and an explicit `claude-opus-5[1m]` row is
suppressed in the picker whenever `availableModels` also permits the bare family alias,
since the suffix is invisible to matching (§ sharp edges above). A 1M Claude launch
therefore needs the explicit suffixed id *and* an allowlist that does not shadow it.

Dropping a mapping costs one thing beyond the tier's meaning: a bare-alias launch
(`--model opus`) is refused outright with nothing to resolve. That refusal covers
non-Anthropic `apikey` routes, which take the adapter path regardless of how the
endpoint is reached — but **not** `type=provider` profiles, which set `_is_provider`
without `needs_adapter` and proceed to the bridge. Where a launch does proceed, an
unresolvable alias leaves no exact model to size `autoCompactWindow` from; a saved budget
or a computable route ceiling still applies, but a profile offering neither falls back to
the unprobed 200,000 default. Explicit-id launches are unaffected throughout.

Complements, still useful:

| Need | Do this |
|---|---|
| Everything an account is set to | `ccmorph inspect <account>` |
| Choose at launch | `ccmorph <account> -i` |
| Save a default you cannot spell from memory | `ccmorph set <account> model -i` |
| An id the picker cannot show, e.g. an effort suffix | `/model <exact-id>` |

`/model <id>` accepts an id outside the catalogue. Verified: a session on
`gpt-5.6-sol` switched via `/model gpt-5.6-terra`, and the next request carried the
new id **[wire]**. The switched-into model runs under the route ceiling for the
rest of the session. An explicit launch with that model gets its exact budget;
inline selection does not change the next launch's configured default.

The confirmation dialog names the real cost: the conversation is prompt-cached per
model, so switching re-reads the full history on the next message. Cheap once,
expensive if repeated.

### Model defaults belong to ccmorph; inline choices belong to the session

The profile `.conf` owns configured `model`, `effort`, `effort.<model>` and model
tier/helper mappings. `ccmorph set <profile> model|effort` changes future defaults;
advanced values are edited directly in the same file. Unused fields stay absent.
Other native settings remain in profile `settings.json` over shared settings.

Before the first interactive launch, the transactional configuration writer imports
existing effective native model settings once, retaining explicit conf values.
`model_defaults=1` marks the ownership transition, including intentionally absent
defaults. Subsequent native writes are not re-imported. Explicit setters use the
same transaction, and read-only inspection does not mutate a profile.
`model_source=claude-settings` records that the seeded model came from the shared
`~/.claude/settings.json`, and a saved model drops it; a `config` pass that keeps
the model keeps it. Doctor applies run's four model stops, in run's words: an
unmapped alias, exclusions that leave nothing, a model list that names no chat
model to pick, and no saved model without a terminal.

Claude Code's `/model` and `/effort` still write native preferences and may display
“saved as default.” Those writes are not the ccmorph defaults. Launch preparation
first seeds the conf if needed, then transactionally removes only native model,
effort, per-model effort and model-mapping preferences from the profile's
settings layer. Unrelated fields and shared settings stay untouched; concurrent
writes detected during preparation abort rather than overwrite changed data.
The generated `settings.json` supplies the configured model values.

Native user discovery stays enabled: disabling the user settings source also
hides shared skills, commands and output styles. Project/local sources and managed policy remain in force. The persistent
config directory, authentication and shared transcripts are unchanged. Inline
choices remain native session state; no exit-time restoration or continuous
synchronization is required, and they never overwrite the conf defaults.

The same default readers serve launch, listing, alias resolution and inspection.
Defaults apply across credential types. Explicit native launch flags override them
for one invocation. Configured per-model effort retains native precedence over a
general effort default, without adopting per-model effort written by an earlier
interactive session. Adapter-only controls stay outside Claude's settings.

The guarantee applies to ccmorph-launched profiles, not an independently launched
native `claude` executable. Installation does not take ownership of that command.
The optional `tests/native_session_defaults_smoke.py` exercises actual native TUI
changes, shared-skill discovery and effective settings across sequential and
concurrent launches, using an isolated home and synthetic authentication without
model inference.

Two defects of the undeclared kind, found by a three-way adversarial audit at v1.15.2
and fixed in v1.15.3:

- **A default may fill a gap, never overrule a choice.** The compaction trigger comes
  from the fleet manifest `~/.agents/runtime/policies/context.json`; ccmorph carries
  that default into every Claude profile only when neither the profile conf nor either
  settings layer declares an engine-valid `CLAUDE_AUTOCOMPACT_PCT_OVERRIDE`. Both layers
  are consulted before injecting **[test]**. An absent manifest uses the built-in 75%; a
  present invalid manifest stops an unoverridden launch. The general trap: proving "the user
  did not set this" has to happen *before* the write, because merge order will not do it
  for you.
- **Ownership is proven by exact path, never by a suffix.** `_ccm_unwire_statusline`
  matched `command.endswith("/ccmorph/statusline")` — a strictly broader class than
  ccmorph ever wrote, so a personal bar at `~/bin/ccmorph/statusline` was deleted
  while the function's own comment promised the opposite. The v1.7 wire function it
  cleans up after wrote an exact path *and* refused to replace an existing command, so
  an exact match cannot miss anything ccmorph installed; both the state-dir and
  lib-dir spellings are checked, since a pre-1.8 profile may hold either **[test]**.

One finding was deliberately **not** fixed, recorded so it is not rediscovered as new:
`set_allowed` replaces `availableModels` wholesale, and for routed profiles that is
declared — the table above gives gateway's list as tier aliases plus the projected
served ids, withdrawal semantics are stated at `_ccm_project_picker`, and
`test_projection_never_drops_the_profiles_own_model` pins what survives — and the
launch's own `--model` survives with it when the shim serves it, because a hop
relaunches on a `model_map` alias the endpoint never lists and dropping it silently
remapped the session onto Claude Code's own catalogue: a map key is kept, and stays kept
past the family-alias rule above, which would otherwise shadow the explicit row — an
unmapped id is not, pinned by `test_relay_relaunch_keeps_a_mapped_alias_allowed`
**[test]**. The real gap
is that the *hand-curated* regime this document names is not enforced in code: `qwen`
declares `base_url`+`api_key`, so it sits inside the destructive path, protected today
only by coincidence (its endpoint serves no above-trigger probed model, and its one
curated entry equals the stored model). Latent, not live — no profile loses data as of
v1.15.3. The fix, when a second curated entry appears in a routed profile, is a conf
declaration in the shape of `adapter=true`: projection-owned by default, hand-curated
makes ccmorph read-and-warn.

## 5c. Why the picker can show five identical rows

Investigated because codex's `/model` listed "GPT 5.6 Sol" five times. The cause is
none of the places first suspected, and the chain is worth recording whole.

**Claude Code does no formatting.** A discovered row is
`{value: id, label: display_name || id, description: "From gateway"}` — taken
verbatim from the models list, with no registry lookup, regex, or family rule
**[src]**. There is no setting, env var, or plugin hook that changes a label.

**`/v1/models` is a split route.** An `anthropic-version` header or a `claude-cli`
user agent returns the full model records **including `display_name`**; any other
caller gets a response stripped to `id`/`object`/`owned_by`/`created` **[src]**. A
plain `curl` therefore shows no display name and invites the wrong conclusion —
Claude Code is on the rich branch and does receive one.

**Non-Claude ids arrive disguised.** Discovery keeps only ids matching
`^(claude|anthropic)`, so the translator rewrites others as
`claude-fable-5-dd-<real-id-reversed>` — `claude-fable-5-dd-hgihx-los-6.5-tpg` is
`gpt-5.6-sol-xhigh` **[wire]**. Two consequences: the id in the picker is not the id
you type, and any row whose id contains `claude-fable-5` is relabelled
"Fable (disabled)" while a credits gate is active **[src]**.

**The collapse is one instance's defect.** `:<translator-port>` declares five
`oauth-model-alias` entries with `fork: true`; the fork path clones the model record
and rewrites only `ID`, never `DisplayName`, so all five inherit the registry's
single `"GPT 5.6 Sol"` **[src]**. Fixing it at source needs both a root-owned config
edit and cliproxyapi ≥ 7.2.113, since 7.2.70's alias struct has no `display-name`
field.

The ccmorph adapter is not affected: it emits `name == alias == real id` and no
`display-name`, so labels fall back to real ids and are already distinct. Adding
effort variants there would mean minting ids the endpoint does not serve, against a
live-probed inventory — rejected.

**The usable lever is `availableModels`**, in a profile's own
`<state root>/profiles/<name>/settings.profile.json` layer, rendered into the generated
`settings.json`. Verified **[wire]**: it is honoured (profile layer wins per key), it
accepts non-Claude ids, it filters at exact-id granularity — five
identical rows reduced to one — and it does not leak to sibling profiles.

Two traps probed while confirming it:

- The list must contain the profile's own configured model string. With only the
  disguised picker id present, the launch model is dropped and the session silently
  falls back to Default.
- `Default (recommended)` is never filtered, even by an allowlist naming only
  nonexistent ids.

Related: a profile's layer (`settings.profile.json`) persists and shadows canonical
keys for as long as it holds them; `settings.json` itself is generated.

### How it was fixed, 2026-08-02

Two defects, one change.

**The dash aliases were already working — via a different mechanism than expected.**
`:<translator-port>` declares four `oauth-model-alias` entries — `gpt-5.6-sol-low/-medium/-xhigh/
-max`, each `name: "gpt-5.6-sol"` with `fork: true`. `ParseSuffix` reads only a
**parenthesised** suffix, so the dash names carry no level *by that route*; the
effort comes from the same config's `payload.override` rules, which match
`*-low`/`*-medium`/`*-xhigh`/`*-max` by glob and set `reasoning.effort` directly.
`payload.default` sets the base `gpt-5.6-sol` to **high**.

That distinction cost a wrong change: the aliases were briefly rewritten to the
parenthesised form, which silently orphaned the override globs. Reverted. Read the
whole `payload:` section before touching an alias name — the alias and the rule that
gives it meaning are far apart in the file.

**The labels collided** because the fork path cloned the model record and rewrote
only `ID`, leaving every clone with the registry's single `"GPT 5.6 Sol"`.

The fix required a version bump: `display-name` on `OAuthModelAlias` does not exist
in 7.2.70 and lands in 7.2.100 **[src]**. Upgraded 7.2.70 → **7.2.110** via brew;
the model list stayed identical at 14 and all request forms still answered 200.

The whole change is therefore four added lines — one `display-name` per alias, with
the dash names left exactly as they were so the override globs keep matching:

```yaml
    - name: "gpt-5.6-sol"          # matches the existing model id
      alias: "gpt-5.6-sol-max"     # outward id — matched by the *-max override
      display-name: "GPT 5.6 Sol (max)"
      fork: true
```

Verified **[wire]**: the Anthropic branch of `/v1/models` returns six distinct sol
entries with distinct `display_name`s; the obfuscated ids Claude Code actually sends
(`claude-fable-5-dd-)xam(los-6.5-tpg` — reversed, parens included) round-trip 200 and
resolve to `gpt-5.6-sol`; and the picker renders `GPT 5.6 Sol (xhigh)`.

Scope limit: the suffix-to-`reasoning.effort` conversion was captured on the gateway
upstream, not this one — `:<translator-port>`'s egress cannot be intercepted. Same binary and
code path, but it is inference, not a second observation.

Operational notes:

- The edited file is `/opt/homebrew/etc/cliproxyapi.conf` — outside any repo, so it
  is not version-controlled. Backup of the pre-change state:
  `~/.config/ccmorph/backup-cliproxyapi.conf.20260802` (mode 600).
- Rollback is the cached 7.2.70 bottle; the Cellar keeps only the current version.
- `~/.config/ccmorph/profiles/<name>/cache/gateway-models.json` must be deleted after any
  change to the advertised set, or the picker serves the stale list. It is keyed on
  base URL only.

## 6. Effort

Claude Code sends the level as **`output_config.effort`** alongside
`thinking: {"type":"adaptive"}`, with `effort-2025-11-24` in `anthropic-beta`
**[wire]**. Every adapter launch sets `CLAUDE_CODE_ALWAYS_ENABLE_EFFORT=1` to
expose the `/effort` selector; a profile's own `env.` value overrides it.

**Both fields are required.** The translator reads `output_config.effort` only
inside `case "adaptive","auto"` of `thinking.type` **[src]**. Sent alone it is
never looked at and effort defaults to `medium`; adaptive thinking with no effort
is hardcoded to `xhigh`. Vary one field while omitting the other and the
probe is of a constant.

| Dialect | Effort | How |
|---|---|---|
| `responses` | yes | → `reasoning.effort`, seen leaving for the gateway as `{"effort":"low"}` / `{"effort":"max"}` **[wire]** |
| `anthropic` | yes | passes through untouched |
| `chat` | sent | → `reasoning_effort` **[src]**; this gateway's two chat models are qwen3.5 and ignore it **[wire]** |
| `chat-noreason` | **no** | `payload.filter` strips the parameter by design |

One exception on every dialect: when `tool_choice.type` is `any` or `tool`, the
executor deletes `thinking` and `output_config.effort`, because the Anthropic API
forbids thinking with a forced tool call **[src]**. Correct behaviour, but your
effort selection is dropped on those turns.

### Effort by model id — the form that survives a model switch

cliproxyapi reads a **parenthesised** suffix on the model id and turns it into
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

`ccmorph router on` turns on an optional module, off by default, that decides
where a session's subagent work runs. `router/` holds it; `router.json` beside
the profiles holds its settings, and `enabled` is the switch. Off, a launch is
unchanged: `pluginDirs` (cli/run.go) adds `share/claude-plugin-router` to
`CLAUDE_CODE_PLUGIN_DIRS` only while it is on, so no hook, no MCP server and no
ledger exist without it. A delegated worker (`CCMORPH_ROUTER_WORKER=1`) never
loads it, so a worker cannot delegate again.

The plugin gives a session Claude Code's native Agent hooks (`ccmorph router hook
pre|post|stop`) and routing skill — no MCP server is auto-loaded into Claude Code
sessions. Same-profile picks fill the call's native model alias and effort;
cross-profile picks route transparently through the agent proxy or RC edge while
keeping native Agent subagents. Unpinned auto-routing never denies a call: an
unroutable pick, no pick, or a delegated worker's own Agent call runs as written.
An Agent call with an explicit model, or a fork, is never auto-routed (promise 2).
A caller can still explicitly pin `(profile, model, effort)` on any native Agent
call (including `fork`) with a leading `@ccmorph <profile>[/<model>] [effort=<level>]`
line in `prompt` (`router/pin.go`): `PreToolUse` strips that line from `updatedInput`,
bypasses auto-router restrictions, stages a `Strict: true` pick when routed through
edge or `agentproxy` (matching both `messages[0]` and a forked subagent's last
message in `agentproxy.Claim`), and denies loudly rather than silently falling back
if the requested target cannot be served. A caller can instead hint the task's
domain and tier without pinning a model via `@ccmorph <domain>[/<tier>] [effort=<level>]`
(or `domain=... tier=... effort=...`): `PreToolUse` strips the line and passes
the domain/tier into `Decide()`, skipping the classifier when both are known.

For standalone CLI delegation outside Claude Code, `ccmorph router dispatch`
runs a brief through `ccmorph run <profile> --model <id> -- --effort <e>
--strict-mcp-config --settings <5m cache TTL> -p`, skipping global MCP servers
and defaulting both prompt cache TTLs to 5m (callers can attach specific servers
via `-- --mcp-config <file>` or override TTL keys in `-- --settings`).

In a Remote Control edge session (section on `ccmorph-rc`), a pick on any
profile still runs as Claude Code's own subagent. The Agent tool takes only
Claude's aliases, so the pick travels beside the call: the hook has the edge's
proxy hold the profile (`ccmorph-rc <profile> --switch --rehand`, which changes
no switch word), writes `{word, model}` to
`.rc-bridge/agents/pending/<session id>/<sha256 of the stripped prompt>.json`
(the session id the request carries in `X-Claude-Code-Session-Id`), and leaves the
call's model unset. Every subagent request carries `X-Claude-Code-Agent-Id` and
its session's header; the proxy parks a new agent's first request on a port
nothing answers (fail closed), reads the prompt from its first message, renames
the pending pick from that session's own folder to `agents/<agent id>.json`, and
sends that request and every later one of that agent to the pick with the pick's
model. A pick binds only an agent of the session that left it: two sessions
sending one prompt leave two picks, and in a same-session fan-out the later agent
finds none and runs on the session's own models. The binding outlives
SubagentStop, because Claude Code can resume a stopped agent under the same id
and its transcript carries the pick's reasoning blocks; it goes with the run's
proxy dir, and the edge sweeps one a week old. A pick unclaimed after ten minutes is swept. When the proxy cannot hold
the profile, the hook falls back to the session's native aliases.

Every other session the launcher opens with the router on runs behind the
launcher's agent proxy (`agentproxy/`, wired in `cli/agentproxy.go`), which
keeps the same session-scoped pick protocol in `run/agent-proxy.<launcher pid>/agents`
and names that dir to the session in `CCMORPH_AGENT_PROXY`. Its proxy reads the
request's `X-Claude-Code-Session-Id` as the edge's does, so an agent claims only
a pick its own session left. Each Claude Code run
gets its own proxy, stopped when that run exits. A session on Anthropic's own endpoint keeps
`api.anthropic.com` as its base URL, so Claude Code keeps its first-party
behaviour, and reaches it through the proxy as `HTTPS_PROXY`: the proxy
decrypts only `api.anthropic.com`, with a leaf from ccmorph's own CA
(`agent-proxy/ca.pem`, key 0600, generated on first use), which only that
Claude Code trusts through `NODE_EXTRA_CA_CERTS` (a bundle of the CA and any
the session already trusted; the session's own `HTTPS_PROXY` becomes the
proxy's upstream). This changes the session's network path: the session gets
`HTTPS_PROXY`, `https_proxy` and `NODE_EXTRA_CA_CERTS`, and `CLAUDE_CODE_TETHER_LIVE=0`
(the proxy cannot serve a tether `thread: continue` request on a routed agent, as
the edge's session env also sets). Only Bash commands get the session's own values
back, through a `CLAUDE_ENV_FILE` the launcher writes (after the person's own, if
set), so curl or Python run by Bash never meet the proxy. Hooks, stdio MCP servers
and the statusline inherit the proxy: Node clients and clients built on
`netroute.ExtraCAs` trust the CA, other TLS stacks do not and fail their handshake
to `api.anthropic.com`. A backend key the session never had (such as
`ANTHROPIC_BASE_URL`) is unset in that file, not restored from the launcher. The
run dir `run/agent-proxy.<launcher pid>/` is removed when the run ends, and
`gc-stale` removes one whose launcher died. Every other host is a CONNECT tunnel the proxy
never reads. A session on any other endpoint gets the proxy as its base URL,
and the proxy sends everything on to that endpoint. Only a request whose agent
holds a pick changes: it leaves for the picked profile with that profile's
credential (a Claude token, or another Claude account's keychain sign-in, as OAuth bearer; an API key; a gateway through an
adapter started for that profile and model and tied to the Claude process; a provider profile through its shared bridge, joined or started as its own launch does and released when the session ends), its
model set to the pick, and, off first party, the fields only first party
accepts made portable as the edge does. Main-thread requests pass through
untouched. An expired account sign-in is renewed by Claude Code itself (`claude auth status`), never by a token call of ccmorph's. The hook leaves a pick only for a profile the proxy can carry
(`token`, `apikey`, `proxy`, `provider`, `sub`); any other falls back to the session's aliases.

**The Remote Control edge is the same proxy in edge mode** (`agentproxy/edge*.go`,
started as `ccmorph-core edge-proxy` by `ccmorph-rc`). One option set, not a second
proxy: the same CONNECT handler, CA and `Rewrite`, plus a decision made before any
dial, from the files `ccmorph-rc` writes under `profiles/.rc-bridge/`. The word file
`inference` and `sessions/<cse id>` (read by the UUIDv5 Claude Code sends in
`X-Claude-Code-Session-Id`) name where a turn goes: `account` (untouched, on the
claude.ai login), `route` (the edge's own endpoint) or a profile handed over by
`ccmorph-rc <profile> --switch` (`switch-<profile>.json`, taken within 500 ms by
the proxy of the edge it names, which records it in `held.<edge pid>.json`). A
subagent's pick is the per-session pick above, so a pick reaches an RC agent through
its own session's folder (#959). A switch takes effect at a session's next turn,
never inside a tool loop: every backend wants its own reasoning blocks on the
assistant turns of the current loop and accepts none before it, so a loop that
changed backend halfway would carry the old backend's thinking into one that
refuses it (llmgate to DeepSeek: `thinking ... must be passed back`; the reverse:
a foreign signature on Anthropic). The edge keeps, in memory per session and agent
id, the route that served the request that began the loop. A request whose last
message is a user message holding a `tool_result` block continues the loop and goes
to that route; anything else (a string or text prompt, an image, a stop-hook or
resume continuation, which arrive as text) is a new turn: it takes the word held now
and re-pins. The body is read for this only when the pin and the held word differ.
No pin (edge restart, or idle past two hours) means the held word, as before. A
subagent's loop is keyed apart from its session's, and a picked agent is bound to
its pick for life, so neither has the exposure. Each inference turn logs `asked=` and `served-by=`
(`miss` when another endpoint answered). Unrouted first-party inference never dials:
a decision error is a 502, and the transport refuses `api.anthropic.com/v1/messages`
unless the account word applies. Event uploads (`/v1/code/sessions/<cse>/worker/events`)
are slimmed for the phone, and rerouted bodies are made portable. On first start the
edge adopts the CA the mitmproxy it replaced kept, so running sessions keep trusting it.
`DomainSpec` divides tasks into tiered domains (`code`, `mechanical`) and flat
domains (`writing`, `vision`, `design`, `search`), each mapped to one benchmark metric.

One route, in order:

1. Domain and tier: the caller's, else the configured decider or profile
   classifier's answer, else the neutral default (`code` / `mid`). Optional
   `tier_cap` in `router.json` caps configured domains.
2. Profiles: every ccmorph profile; reserved, disabled and unavailable ones drop.
   Class comes from the profile (Claude, Codex and Google AI plans are
   subscriptions; a `monthly_budget_usd` is a budget; other keys are API) unless
   `router.json` sets it (`free` for a gateway that costs nothing).
3. Pace: windows from `ccmorph quota`'s own readers, cached per profile for five
   minutes (`status`, `report` and hooks read cached values and trigger a
   detached lock-guarded background refresh when stale; `--refresh` sweeps
   synchronously). Split-pool providers persist their pool identities in
   `router/pools.json` (matched across label renames by model overlap) and fail
   closed so per-pool `reserved`/`disabled` flags survive cold or errored reads.
   Each active covering window has runway `R = (1 - used) / (1 - elapsed)` and
   quota price `λ = clamp(1 - R, 0, 1)` (taking the tightest `R` / largest `λ`):
   `free` has `λ = 0`, `api` has `λ = 1`, behind-pace quota (`R >= 1`) has
   `λ = 0`, ahead-of-pace quota (`R < 1`) approaches list price, and an unread
   subscription/budget has `λ = 0` while losing ties to known readings.
4. Benchmark floor: the built-in snapshot is fetched automatically, with
   `share/benchmarks.json` as the offline fallback. `router set --benchmarks-file PATH`
   selects a local snapshot; `--benchmarks-url URL` selects its refresh source. The newest scored Haiku, Sonnet or Opus sets the small, mid or top
   floor, moving up a tier if the domain score is missing. A request ruler beats
   `router set --ruler domain:tier=MODEL`, then `tier=MODEL`. Explicit models and
   tier `only` lists bypass floors. Empty paths and empty override values clear
   the corresponding settings.

   Code uses `eng`, mechanical uses `intel` (both prefer the requested effort),
   writing uses `writingElo` or `chineseElo` (`--lang zh`), vision uses `visionElo`,
   design uses `webdevElo` and search uses `searchElo`. Only releases with a score
   at least as high as the ruler on that metric qualify. Within `order`, spend
   behind-pace plans first (largest runway), then free, ahead-of-pace plans
   (lowest λ), unread plans and metered API. Within a group, prefer the lowest
   measured cost per request from three or more settled token samples for the
   model, domain and tier, otherwise benchmark cost per task, then blended list
   price. Break ties by score, warm cache, ceiling fit, effort and name.
5. Without a usable snapshot and ruler, use `order` first, then lowest expected
   cost per passed task in US dollars:

       cost = (λ × price × tokens + time_value × (T + cold_min)) / (r × q)

   - `T` is the empirical-Bayes expected wait time per `(domain, tier)` (capped at
     30 min per route, never per model so task difficulty does not distort model
     ranking).
   - `tokens` is base billable tokens per `(domain, tier)` excluding cache writes;
     a cold route (another profile, or a model outside the session's last real
     turn / aliases) adds the expected prefix write (`1.25×` list input, priced
     at `λ`) plus `0.25` min latency (`cold_min`), with no double-counting.
   - `r` is 1 for every available route. `q` is a fixed family-rank prior
     (3/4, 2/3, otherwise 1/2). Above a known capability ceiling, `q` is
     `1 / (2 + tier gap)` instead. Configured labels override declared aliases,
     then cached classifier or decider labels. Completed answers are not graded;
     historical verdicts and `report accept` remain audit data only.
   - Per profile, models deduplicate by product line (`lineOf`, collapsing
     version spans after stripping effort suffixes so sibling lines such as
     `gemini-4-neon` and `gemini-4-carbon` stay distinct), picking the newest
     release and the effort-suffixed variant matching `Efforts[task.Tier]`
     (or explicit `--effort`).
   - Options within `max($0.01, 5%)` of the cheapest cost in their `order`
     bucket form a tie band ordered by known quota, largest behind-pace runway
     `R >= 1` (spreading work across expiring subscriptions ahead of
     non-expiring free gateways), family rank, warm cache, exact cost, list
     price, smallest sufficient ceiling fit, then baked effort match.
   `domains` supplies a soft Day-0 family-rank prior without hard-dropping
   unranked families at top tier; `only` limits a tier to named models with no
   fallback.

A refused subscription quota waits until the spent covering window resets (auth
refusals back off 15 minutes). Errors, timeouts and empty answers pause only
that router profile and model for 15 minutes. Cancellation pauses nothing.
`dispatch` retries once on an account refusal before tool use. `ccmorph router report`
checks real traffic by pool: reserved profiles take no calls, enabled
subscriptions with available runway (`R >= 1` or unread) are not starved when
traffic ran, and at most a fifth of routes fail. Settled ledger rows drop their `brief`; background maintenance
prunes rows past 8 weeks, orphaned temp files, and expired backoff files.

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
request, and cliproxyapi (8.0.35+) sets it on Claude 5.5 requests whose history replays signed
thinking. The gateway rejects the field with a 400 (`Extra inputs are not permitted`) and masks the
path (`thinking.` becomes `***.`), so Claude Code's fallback never matches. The adapter's translator
config therefore filters `thinking.block_binding` for the Claude passthrough, last in the chain.

**Nested launches.** A Remote Control bridge session exports its edge's loopback
`HTTPS_PROXY`, which carries every api.anthropic.com request to the session's route.
A launch that names a profile runs on that profile's own route and credential, so
inside the edge (the add-on's `CCMORPH_EDGE_ROUTE_ENV` set and `HTTPS_PROXY` is
`http://127.0.0.1:<port>`) every launch that names a profile clears what the edge set
for its own route: `HTTPS_PROXY`, `https_proxy`, `NODE_EXTRA_CA_CERTS`,
`CLAUDE_CODE_TETHER_LIVE` and `CCMORPH_EDGE_ROUTE_ENV`, before its adapter or Claude
Code starts. It would otherwise reach the edge's route, which may map the model it
asked for to another, and its rows would land under the edge's profile **[test]**. A
loopback proxy without the edge record is the user's own and stays **[test]**.
A launch with no profile keeps the session's route: every launch clears the route
flags, so it would reach that route without the advisor opt-out and be rejected
with a 400. The add-on's session sets `CCMORPH_EDGE_ROUTE_ENV` (`KEY=VALUE` per line,
the effective `CLAUDE_CODE_DISABLE_ADVISOR_TOOL` and `CLAUDE_CODE_MODEL_CAPABILITIES`,
defaults included), and a profileless launch re-applies exactly those lines after
clearing **[test]**. The variable is the whole interface; core reads no add-on file.

The flag and its boolean parsing were checked in Claude Code 2.1.276. The launch
regression checks delivery to the child and absence of cross-profile leakage.
`python3 tests/native_advisor_smoke.py --claude-bin /path/to/claude` checks actual
request omission on main and Opus subagent calls against an isolated local stub,
with advisor-enabled positive controls. Re-run it after client upgrades; neither
a schema label nor a successful text-only probe establishes complete tool
compatibility.

| Gap | Detail |
|---|---|
| ~~Entry points live outside the repo~~ | **Closed, then removed entirely.** There is now ONE tracked entry point: the `ccmorph` executable at the repo root, which sources the library in its own process. No shell function, no startup-file block, no shadow of the native CLI, and no second command for the mid-session hop — that is `ccmorph hop`. The permission bypass that used to ride along outside review as a silent env-var opt-in is gone; `--dangerously-skip-permissions` only ever reaches a launch as an explicit flag the caller typed **[test]**. |
| No launch preflight for a plain proxy | An adapter profile fails loudly (`adapter for 'gateway' did not become ready`). A plain `proxy` profile never checks its endpoint, so a down backend first appears as a mid-session API error. Low severity: the brew `:<translator-port>` plist carries `KeepAlive: true`, so launchd restarts it — the gap is the error message, not availability. |
| Mid-session `408` | `stream disconnected before completion` appears intermittently on the gpt route. A fault-injection proxy exists; Claude Code's recovery behaviour is uncharacterised. |
| Forced summarisation compact | Never observed. Context would not grow past 47k against the windows in use. |
| The invariant check is only as current as the last probe | `_ccm_invariant_warn` — reached from a launch through `_ccm_launch_diagnostics` — compares each offered model against the profile's own `context_discovered` data at launch, so a widened allowlist is caught. What it cannot catch is a ceiling that changed since it was last discovered, or a model that was never discovered at all — an unknown id is passed over rather than flagged, on the grounds that a check which cries wolf gets ignored. Refresh metadata with `ccmorph models probe <account>`; use `--allow-inference` only as an explicit paid last resort. |

## 8. Re-verifying any claim here

| Claim | Method |
|---|---|
| A model's real ceiling | over-limit request, output capped, unique prefix; read the cap from the error |
| Which window Claude Code budgets | launch it and run `/context` or `/autocompact` |
| Whether effort reaches the provider | recorder between cliproxyapi and upstream; inspect `reasoning` |
| What Claude Code puts on the wire | point a profile at a stub that records and returns a valid SSE response |
| A model's dialect | `.adapter-cache/<sha256(base_url)[:16]>.json` (endpoint-keyed, shared) |
