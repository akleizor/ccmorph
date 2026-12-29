# Context ceilings and model picker projection

Detailed design reference extracted from [docs/ARCHITECTURE.md](../ARCHITECTURE.md).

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

> **The ceiling is the route's largest non-claude window; per-model budgets travel in `modelSettings.<model>.autoCompactWindow`.**
> `CLAUDE_CODE_MAX_CONTEXT_TOKENS` is fixed at process start and is the only
> ceiling a non-claude id has, so ccmorph sets it to the route's largest
> non-claude window (clamped down to the launched model only when that model
> sits under Claude Code's 100,000-token `autoCompactWindow` minimum). Beside
> it, ccmorph projects `modelSettings.<model>.autoCompactWindow` for every
> offered non-claude model with a known window of at least 100,000 tokens
> (including values above 1,000,000, such as 1,048,576).
>
> Verified live on Claude Code 2.1.349 **[wire]**: the engine re-evaluates
> `modelSettings.<model>.autoCompactWindow` dynamically on mid-session model
> switches (`set_model` / `/model`), replacing the top-level `autoCompactWindow`
> for that model. Switching UP from a 200k model to a 1M model unlocks the full
> 1M window instead of staying capped at the launched model; switching DOWN from
> 1M to 262k tightens `effectiveWindow` immediately to 242k so compaction fires
> before the smaller model's wall.
>
> **Precedence stays native.** A user-set top-level `autoCompactWindow` caps
> every model whose real limit is at or above it (no per-model entry overrides
> the user's top-level cap upward), while smaller models still receive their
> tighter `modelSettings.<model>.autoCompactWindow`. Any per-model choice the
> user saves via `/autocompact` (numeric `>= 100,000` or `"auto"`) folds into
> `settings.profile.json` and is never overwritten. Unknown/unprobed models have
> no per-model entry and fall back to the conservative top-level
> `autoCompactWindow`. Explicit `--model` launches omit
> `CLAUDE_CODE_AUTO_COMPACT_WINDOW` from the environment whenever the launched
> model is already covered by `modelSettings.<model>.autoCompactWindow`, because
> the env variable shadows `modelSettings` across mid-session `/model` switches;
> parallel sessions on different models on the same profile read their own key
> without colliding.
>
> **Remaining hazard surface.** Switching down *before* the conversation crosses
> a smaller model's wall now compacts safely because its per-model
> `autoCompactWindow` takes effect immediately. Switching down *after* the
> launched session has already grown past a smaller sibling's physical wall
> still cannot fit a `/compact` summarization request into that sibling. Normal
> launches stay silent at `SessionStart` so startup feels native; opt-in
> `CCMORPH_WITHHOLD_FATAL=1` removes sub-trigger siblings from `/model` and
> emits a concise `SessionStart` notice naming what was hidden.
> `CLAUDE_CODE_DISABLE_UNKNOWN_MODEL_WINDOW_ENFORCEMENT=1` stays set because the
> engine's own enforcement would clamp a routed model to its guessed default
> rather than the probed one.

`CLAUDE_AUTOCOMPACT_PCT_OVERRIDE` is removed from codex. It enters as
`min(usable − usable×reserve, usable×pct/100, usable − 13000)` **[src]** — a ceiling,
never a floor, so the 90 it carried could only ever compact *sooner*.

ccmorph ships **no display machinery** for any of this. A v1.7.x statusline
(display-only — it repainted a number the engine never used) was removed; a
leftover `statusLine` entry it wired into a profile is cleaned up by
`UnwireStatusline` at provisioning, and a statusLine the user set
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
(see [Launch contract](../ARCHITECTURE.md#launch-contract-arguments-pass-through)). A conf that pins `env.CLAUDE_CODE_AUTO_COMPACT_WINDOW` keeps env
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
source. `ccmorph models context` sets or removes an exact manual override in
the profile `.conf`. `ccmorph models probe` saves discovered sizes in
`profiles/<name>/models.json`, keyed by the route fingerprint. A tier alias (`opus`, `fable`) resolves
through the profile's own `ANTHROPIC_DEFAULT_<TIER>_MODEL` to the model that
actually answers. No schema bound, budget or window lives in `ccmorph-core`
either — a value outside Claude Code's own bounds on the setting
(`.int().min(1e5).max(1e6)`) is dropped silently, so a clamped constant would
only pretend to guard it.
`test_no_context_window_is_written_into_the_source` fails the build if a window
literal reappears.

`ccmorph models probe <account>` is metadata-only. It spends 0 inference
tokens, runs under a 30s whole-run deadline with `min(1s, 10%)` reserved for
cleanup, and records positive integer gateway fields even when their values are
equal. A new declaration supersedes a catalogue estimate. If it conflicts
with a saved gateway limit, the report names both and keeps the saved limit.
A route
change (endpoint or credential) invalidates the whole
`context_discovered` blob for that profile, so stale data from a retired route
can never masquerade as proof for the new one.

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
conf (for example, `Primary` or `Alternate`); the launcher passes it to `ProjectPicker`,
which stamps it on every projected row. A profile that declares none falls back to the
concise built-in `Gateway`, so an untagged route still reads honestly **[test]**. This is
a bootstrap display value, not a capability claim — it says where the model comes from and
infers nothing about what it can do.

Everything else in a row is derived. Ids and names come from the endpoint as it answers
now, and **every chat-capable model it serves is offered, probed or not**. A row used to
require a ceiling — from the endpoint's declaration or from discovered data — and was
dropped otherwise, so as never to promise headroom a model lacks. That reasoning was
inverted: with no window, `ctxwindow` falls to its last rung and the session gets Claude
Code's 200,000, the *smallest* budget available, so such a row under-promises and cannot
overflow. What the gate cost was every model added since the last successful probe,
and every model whose provider refuses the probe at all — a permanent condition, not a
temporary gap. Probed on one gateway 2026-09-08: **43 served, 30 offered**; four models
were invisible for having no discovered entry, and one for having an entry bound to a
different
route. Existence is the endpoint's fact, capacity is `ctxwindow`'s, and fusing the two
questions into one `if` answered neither. A model whose window is genuinely too small to
compact remains selectable and is handled downstream, where the real budget is known: the
live launch advisory names it, and `CCMORPH_WITHHOLD_FATAL=1` removes it from that session
only. Note the split precisely — both of those read a **probed** wall (`hazardRowsWith`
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

A ceiling comes from local data at **launch**: `LaunchWindow` reads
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
discovered-window data, so newly served chat-capable models are selectable even
without a known limit. Known sub-trigger models are still named by that invariant check, and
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
endpoint is reached. `readLaunchRoute` in `cli/run.go` classifies `type=provider`
profiles as bridge routes (`isProvider = true`, `needsAdapter = false`), so they
skip this adapter-only refusal. Where a launch does proceed, an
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
- **Ownership is proven by exact path, never by a suffix.** `UnwireStatusline`
  matched `command.endswith("/ccmorph/statusline")` — a strictly broader class than
  ccmorph ever wrote, so a personal bar at `~/bin/ccmorph/statusline` was deleted
  while the function's own comment promised the opposite. The v1.7 wire function it
  cleans up after wrote an exact path *and* refused to replace an existing command, so
  an exact match cannot miss anything ccmorph installed; both the state-dir and
  lib-dir spellings are checked, since a pre-1.8 profile may hold either **[test]**.

One finding was deliberately **not** fixed, recorded so it is not rediscovered as new:
in `cli/ops/picker.go`, `editPickerLayer` replaces `availableModels` on a fresh
projection with the list built by `freshPickerAllowlist`. For routed profiles this is
by design: the table above gives gateway's list as tier aliases plus the projected
served ids, and `ProjectPicker` documents withdrawal. The rebuilt list also keeps
eligible Claude entries and the profile's configured and stored models, as pinned by
`test_projection_never_drops_the_profiles_own_model`. A hop can relaunch with a
`--model` alias the endpoint never lists. The launch id is retained when its bare id
maps to a non-excluded target and the launch id itself is not excluded, even if a
family alias would otherwise shadow it. An unmapped launch id gets no such exception;
`test_relay_relaunch_keeps_a_mapped_alias_allowed` pins the distinction **[test]**.
Without a fresh listing, the cached projection path keeps the current non-excluded
entries and adds an eligible mapped launch id rather than rebuilding the list. The real gap
is that the *hand-curated* regime this document names is not enforced in code: `qwen`
declares `base_url`+`api_key`, so it sits inside the destructive path, protected today
only by coincidence (its endpoint serves no above-trigger probed model, and its one
curated entry equals the stored model). Latent, not live — no profile loses data as of
v1.15.3. The fix, when a second curated entry appears in a routed profile, is a conf
declaration in the shape of `adapter=true`: projection-owned by default, hand-curated
makes ccmorph read-and-warn.

