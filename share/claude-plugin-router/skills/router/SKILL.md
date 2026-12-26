---
name: router
description: Route subagent work through ccmorph's router, which picks the profile, model and effort from the task's domain and tier and each profile's quota.
---

# ccmorph router

You decide whether to delegate. The router decides where it runs.

Use Claude Code's native **Agent** tool for subagent work and leave its `model` and `effort` unset. The router's `PreToolUse` hook picks the best profile, model and effort automatically: same-profile picks set the native model alias and effort, and cross-profile picks route transparently through ccmorph's agent proxy (or Remote Control edge) while keeping native Agent streaming, background execution, worktree isolation and `SendMessage`. When automatic routing is enabled and no eligible profile qualifies, `PreToolUse` denies rather than passing through.

Explicit `model`, alias, or frontmatter values and profile-only `@ccmorph` pins are checked by routing (including disabled, advisor, and tier rules); only a full `profile/model` pin is exempt from autorouting checks.

To pin a specific `(profile, model, effort)` on a native **Agent** call — including non-alias gateway models, explicit second opinions, or `subagent_type: "fork"` — put a `@ccmorph` directive on the first line of `prompt`:

```
@ccmorph <profile>[/<model>] [effort=<level>]
<task prompt>
```

Key=value forms (`@ccmorph profile=... model=... effort=...`) are also accepted. `PreToolUse` strips the directive line, routes strictly through the native alias, agent proxy, or Remote Control edge (failing closed rather than falling back silently), and works even when automatic routing is off.

To tell the automatic router the task's domain (and tier for tiered domains) without pinning a specific model — skipping the classifier when the domain and tier are already known — put a domain hint on the first line of `prompt`:

```
@ccmorph <domain>[/<tier>] [effort=<level>]
<task prompt>
```

Key=value forms (`@ccmorph domain=... [tier=...] [effort=...]`) are also accepted. Domains `code` and `mechanical` are tiered (`small|mid|top`); `writing`, `vision`, `design` and `search` are flat (no tier). `PreToolUse` strips the directive line and lets the router pick the best qualifying profile and model.

For standalone headless delegation outside a Claude Code session (scripts, services, cron), run `ccmorph router dispatch` from the shell. It passes `--strict-mcp-config` to the worker by default so headless workers skip global MCP servers; pass `-- --mcp-config <file>` to attach specific ones.
