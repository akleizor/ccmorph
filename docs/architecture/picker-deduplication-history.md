# Historical incident: duplicate picker rows (2026-08-02)

Incident history moved out of [docs/ARCHITECTURE.md](../ARCHITECTURE.md).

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

