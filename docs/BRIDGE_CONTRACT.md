# External bridge driver contract (version 1)

A bridge translates the local HTTP API into a harness or runtime protocol.
Install its executable and a trusted JSON manifest. `ccmorph add` lists the
provider when it finds the executable. An existing profile selects it with
`type=provider` and `provider=demo` on separate lines. No core rebuild is needed.

## 1. Process and environment

ccmorph starts `binary` in a detached session and process group. Each
`start_args` element becomes one argument. Substitutions work anywhere in an
argument, with no shell, quoting, word splitting, or variable expansion.

| Token | Value |
| --- | --- |
| `{{port}}` | Assigned TCP port on `127.0.0.1` |
| `{{tmp}}` | Private scratch directory unique to this instance |
| `{{profile}}` | Profile name |
| `{{auth_dir}}` | Profile path under the state directory's `auth/` |
| `{{bridge_state}}` | Shared handle file managed by ccmorph; read only |

**Keep the process in the foreground and preserve its argv.** Include `{{tmp}}`
in at least one argument. The core uses the executable, arguments and scratch
path to identify the process before stopping it and to protect live scratch
files from garbage collection. Keep the manifest installed until all users
have disconnected. On last release the core sends `SIGTERM`. Drain requests
and exit within five seconds or the core sends `SIGKILL`. During shutdown or
failed startup, as soon as ccmorph confirms the driver has exited, it kills
any remaining processes in the driver's `Setsid` process group without a
separate grace period. This applies whether the driver exits cleanly, exits
before it becomes ready, or exits after `SIGKILL` escalation. The driver must
wait for its helpers to flush and stop before it exits.

The child receives OS, locale, proxy and certificate settings, `LC_*`,
`XDG_*`, and variables selected by `env_prefixes`. Caller backend credentials,
nested session markers and dispatch job IDs are excluded. The core supplies a
fresh instance key through `key_env`, never argv. Do not log the key. A
manifest author chooses the program that runs as the current user; environment
filtering is not a sandbox.

## 2. HTTP API

Bind only to `127.0.0.1`. Require the instance key on both `/v1` routes;
accept `x-api-key: <key>` or `Authorization: Bearer <key>`.

| Request | Response |
| --- | --- |
| `GET /health` (or `health_path`) | Unauthenticated `200` only when both API routes are ready. No redirects or model probe fallback. Optional version in `X-Ccmorph-Driver-Version`, `X-Ccmorph-Core-Id` or JSON `{"version":"1"}`. |
| `GET /v1/models` | `200` JSON list, e.g. `{"data":[{"id":"example","type":"model","display_name":"Example"}]}`. |
| `POST /v1/messages` | Anthropic Messages request (`model`, `max_tokens`, `messages`, optional `stream`, tools and system prompt). Return a Messages JSON object or Messages server-sent events for streaming. Use appropriate HTTP error statuses and Messages error JSON. |

## 3. Manifest

Save this example as `~/.config/ccmorph/drivers/demo.json`, or under
`drivers/` in the selected state directory. Neither the directory nor the
file can be a symlink. The file must be a single JSON object at most 64 KiB.
Invalid manifests are ignored. The built-in `cliproxyapi` fallback is reserved.
Bundled manifests in the installation's `share/drivers/` take precedence over
user manifests with the same provider. For example, `share/drivers/agy.json`
selects `libexec/ccmorph-driver-agy` and requires `agy` on `PATH`.

```json
{
  "schema_version": 1,
  "provider": "demo",
  "name": "Example Harness",
  "binary": "my-harness",
  "start_args": ["serve", "--port={{port}}", "--tmp", "{{tmp}}"],
  "env_prefixes": ["DEMO_"],
  "verify_login_args": ["auth", "status"]
}
```

The first five fields are required. `provider` must be a valid profile name
matching the filename stem. `name` is the display label. `binary` is a
bare executable name or an absolute path without whitespace or NUL. The core
looks for bare names in the installation's `libexec/` first, then on `PATH`.

| Optional field | Default | Meaning |
| --- | --- | --- |
| `requires_binary` | unset | Additional CLI name required on `PATH` for discovery, login and launch. Shown as the sign-in command. |
| `quota_command` | unset | Bare executable name supplied to the quota reader. |
| `version_stamped` | `false` | Set `Profile.BridgeCoreStamped` to true for Remote Control and compare the live identity with the installed driver at acquisition. |
| `key_env` | `CCMORPH_BRIDGE_KEY` | Uppercase variable name (`[A-Z_][A-Z0-9_]*`); excludes `PATH`, `HOME`, `LD_*`, `DYLD_*`, backend credentials and session markers. |
| `health_path` | `/health` | Absolute HTTP path without `..`, query or fragment. |
| `ready_timeout_sec` | `60` | Startup deadline, integer 1 to 600. |
| `check_timeout_sec` | `60` | Profile check and login verification limit in seconds, integer 1 to 600. A shorter caller deadline still applies. |
| `env_prefixes` | `[]` | Prefixes matching `[A-Z][A-Z0-9_]*_`. Reserved namespaces: `CCMORPH_`, `ANTHROPIC_`, `CLAUDE_`, `AWS_`, `OPENAI_`, `GOOGLE_`, `GEMINI_`, `LD_`, `DYLD_`. |
| `verify_login_args` | `[]` | Literal arguments for a filtered, noninteractive login check. Exit 0 means signed in. Empty checks only executable availability. |
| `uses_auth_dir` | `false` | Create the profile auth directory at login and require it at launch. |
| `uses_discovered_catalog` | `true` | Use discovered models and known misses when checking model availability. |
| `owns_placeholder_thinking` | `false` | Preserve placeholder thinking when resuming onto this driver. |

## 4. Version-stamped drivers

Return `X-Ccmorph-Driver-Version` on the health endpoint (`X-Ccmorph-Core`
is also accepted). Use the same release version as the core, in the format
`version|mtime_ns|sha256_16` from `bridge.BinaryIdentity`: semantic version,
executable modification time in nanoseconds and the first 16 hex digits of
its SHA-256. A newer release or a later rebuild supersedes the running
instance. A removed executable with a different identity also qualifies, as
does an idle instance with matching identity but missing scratch directory.
A held instance must drain after the replacement publishes its handle.
