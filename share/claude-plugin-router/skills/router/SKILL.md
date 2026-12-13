---
name: router
description: Route subagent work through ccmorph's router, which picks the profile, model and effort from the task's kind and tier and each profile's quota.
---

# ccmorph router

You decide whether to delegate. The router decides where it runs.

Use Claude Code's native **Agent** tool for subagent work and leave its `model` and `effort` unset. The router's `PreToolUse` hook picks the best profile, model and effort automatically: same-profile picks set the native model alias and effort, and cross-profile picks route transparently through ccmorph's agent proxy (or Remote Control edge) while keeping native Agent streaming, background execution, worktree isolation and `SendMessage`.

An explicit `model` on an Agent call, or `subagent_type: "fork"`, is never overridden.

For standalone headless delegation outside a Claude Code session (or an explicit CLI second opinion), run `ccmorph router dispatch` from the shell. It passes `--strict-mcp-config` to the worker by default so headless workers skip global MCP servers; pass `-- --mcp-config <file>` to attach specific ones.
