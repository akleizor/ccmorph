---
name: router
description: Route subagent work through ccmorph's router, which jointly picks the profile, model and effort from the task's domain and each profile's quota.
---

# ccmorph router

You decide whether to delegate. The router decides where it runs.

Use Claude Code's native **Agent** tool for subagent work and leave its `model` and `effort` unset. The router's `PreToolUse` hook picks the best profile, model and effort automatically: same-profile picks set the native model alias and effort, and cross-profile picks route transparently through ccmorph's agent proxy (or Remote Control edge) while keeping native Agent streaming, background execution, worktree isolation and `SendMessage`. Plain `Agent` calls never fail with a synthetic hook error: if `model` or `subagent_type: "fork"` is set, or if automatic routing cannot select or stage a route (no eligible candidates, backoff, classifier outage), `PreToolUse` passes through so Claude Code runs the call natively.

Only explicit `@ccmorph <profile>[/<model>]` directives fail closed when the requested target cannot be served or staged; a full `profile/model` pin bypasses policy (`disabled`, `reserved`, `advisor_only`, and local `backoff`).

To pin a specific `(profile, model, effort)` on a native **Agent** call — including non-alias gateway models, explicit second opinions, or `subagent_type: "fork"` — put a `@ccmorph` directive on the first line of `prompt`:

```
@ccmorph <profile>[/<model>] [effort=<level>]
<task prompt>
```

Key=value forms (`@ccmorph profile=... model=... effort=...`) are also accepted. `PreToolUse` strips the directive line, routes strictly through the native alias, agent proxy, or Remote Control edge (failing closed rather than falling back silently), and works even when automatic routing is off.

To tell the automatic router the task's domain without pinning a specific model — skipping the classifier — put a domain hint on the first line of `prompt`:

```
@ccmorph <domain> [effort=<level>]
<task prompt>
```

Key=value forms (`@ccmorph domain=... [effort=...]`) are also accepted. Domains are `mechanical`, `code`, `architecture`, `design`, `writing`, `vision`, and `search`. Omit `effort` to let the router pick `(model, effort)` jointly from benchmark curves. `PreToolUse` strips the directive line and lets the router pick the best qualifying profile, model, and effort.

For standalone headless delegation outside a Claude Code session (scripts, services, cron), run `ccmorph router dispatch` from the shell. It passes `--strict-mcp-config` to the worker by default so headless workers skip global MCP servers; pass `-- --mcp-config <file>` to attach specific ones.
