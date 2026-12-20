---
name: router
description: Route subagent work through ccmorph's router, which picks the profile, model and effort from the task's domain and tier and each profile's quota.
---

# ccmorph router

You decide whether to delegate. The router decides where it runs.

Use Claude Code's native **Agent** tool for subagent work and leave its `model` and `effort` unset. The router's `PreToolUse` hook picks the best profile, model and effort automatically: same-profile picks set the native model alias and effort, and cross-profile picks route transparently through ccmorph's agent proxy (or Remote Control edge) while keeping native Agent streaming, background execution, worktree isolation and `SendMessage`.

An explicit `model` on an Agent call, or `subagent_type: "fork"`, is never overridden by automatic routing.

To pin a specific `(profile, model, effort)` on a native **Agent** call — including non-alias gateway models, explicit second opinions, or `subagent_type: "fork"` — put a `@ccmorph` directive on the first line of `prompt`:

```
@ccmorph <profile>[/<model>] [effort=<level>]
<task prompt>
```

Key=value forms (`@ccmorph profile=... model=... effort=...`) are also accepted. `PreToolUse` strips the directive line, routes strictly through the native alias, agent proxy, or Remote Control edge (failing closed rather than falling back silently), and works even when automatic routing is off.

Domains `code` and `mechanical` are tiered; `writing`, `vision`, `design`, `search`, `x` and `image_gen` are flat. For standalone headless delegation outside a Claude Code session (scripts, services, cron), run `ccmorph router dispatch` from the shell. Use `--domain` to select a domain and `--tier` only for tiered domains. It passes `--strict-mcp-config` to the worker by default so headless workers skip global MCP servers; pass `-- --mcp-config <file>` to attach specific ones.
