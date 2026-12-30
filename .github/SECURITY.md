# Security

ccmorph stores credentials on disk. This document says exactly where, what
protects them, and what does not — so you can decide whether to trust it with an
API key before you do.

## Reporting a vulnerability

Open an issue for anything already public. For anything that would expose a
credential if described publicly, contact the maintainer directly rather than
filing a public issue, and allow time for a fix before disclosure.

Include the ccmorph version (`ccmorph --version`), your OS and zsh version, and
the smallest reproduction you have. Never paste a real key, token, or `.conf` file
into a report — describe the shape instead.

## Supported versions

The latest released version. There are no backported security fixes for older
tags; update rather than patch in place.

## What is stored, and where

| Path | Holds | Mode |
|---|---|---|
| `~/.config/ccmorph/<name>.conf` | one profile: API key, OAuth token, or an email for a subscription login. On macOS a new API-key profile stores its key in the login keychain when `add` saves it, and a plain key or token already in a conf moves there on first use; the conf keeps only `keychain:<account>`. With no usable login keychain (for example, on Linux) they stay in this file in plain text | `600` |
| login keychain, service `ccmorph` | that profile's API key or OAuth token (macOS) | keychain ACL |
| `~/.config/ccmorph/profiles/<name>/models.json` | context limits `ccmorph models probe` discovered for the profile's route; no credential | `600` |
| `~/.config/ccmorph/` | the state root (honours `CCMORPH_STATE_DIR`, then `CCMORPH_HOME/config`, then `XDG_CONFIG_HOME`) | `700` |
| `~/.config/ccmorph/profiles/<name>/` | that profile's Claude Code config, including its own auth state | `700` |
| `${TMPDIR}/ccmorph-<uid>.log` | launch and adapter diagnostics | ephemeral; created `600`, and an existing log of ours is tightened to `600` |
| `${CCMORPH_HOME}/state/usage/` or `${XDG_STATE_HOME:-~/.local/state}/ccmorph/usage/` | one metadata receipt per response: profile, model, token counts, cost; no prompt, header or credential | `600` |
| `${CCMORPH_HOME}/state/usage-cursors/` or `${XDG_STATE_HOME:-~/.local/state}/ccmorph/usage-cursors/` | one session transcript's read position for the usage hook; a path digest and an offset, no credential | `600` |
| `${CCMORPH_HOME}/state/mask.key` or `${XDG_STATE_HOME:-~/.local/state}/ccmorph/mask.key` | persistent 32-byte key for deterministic `CCMORPH_MASK` placeholders; delete to rotate | `600` |
| `${TMPDIR:-/tmp}/ccmorph-adapter-<uid>-*/` | a rendered translator config, created per session | `700`, removed on exit |
| `<state>/agent-proxy/ca.key` (and `ca.pem`) | the router's agent-proxy CA: the key signs leaf certificates for `api.anthropic.com` (certificate is public) | `600`; the directory `700` |
| `<state>/profiles/.rc-bridge/edge-ca/ca.key` (and `ca.pem`) | the Remote Control edge's CA: signs leaf certificates trusted only via `NODE_EXTRA_CA_CERTS` by Remote Control sessions (certificate is public) | `600`; the directory `700` |
| `<state>/run/agent-proxy.<pid>/` | one run's trust bundle, Bash env file and pick files, written while the router is on | `700`, files `600`; removed on exit, swept by `gc-stale` if the launcher is killed |

Every `*.conf` is gitignored, including the manual `context_window.<model>`
overrides it holds. No
credential has ever been tracked in this repository.

## What protects them

- **The usage hook holds no credential.** A `sub`, `token` or `provider` launch
  adds one `Stop` hook that reads the session's own transcript after a stored
  offset. It reads only each assistant entry's id, model, timestamp and token
  counts: no prompt, header, cookie or credential is copied into a receipt, and
  the hook changes no network path, proxy or certificate (the router's agent
  proxy, below, is separate and off by default). The hook command is
  a path and a profile name; the credential never appears on it.

- **Atomic writes.** A profile is written to a `mktemp` file and renamed into
  place, so an interrupted write cannot leave a half-file that still parses.
- **Modes set before content.** Files are created `600` and directories `700`
  before anything is written to them, not fixed up afterwards.
- **Symlink refusal.** ccmorph removes a profile-local `settings.json` only when
  it is a symlink, and refuses to generate settings through a symlinked
  `settings.json` or `settings.profile.json`. Writers refuse to follow a symlink
  into a location they did not choose.
- **No credential in generated settings.** A profile's `settings.json` is generated,
  but every variable a launch sets — endpoint and API key included — is left out of
  its `env` block; credentials reach Claude Code only through the process
  environment.
- **No credential in a log or an error.** No log line or error message
  interpolates a key, a token, or a raw `auth status` payload.
- **No credential on a command line.** Credentials reach Claude Code and the
  translator through the environment or a `600` file, never as an argument, so
  they do not appear in `ps` output.
- **Secret prompts do not echo.** `ccmorph add` reads keys and tokens with
  terminal echo turned off, so they do not reach your terminal or your shell history.
- **Per-credential isolation.** A profile holding a credential gets its own
  translator instance. A shared instance would let one profile spend another's
  credential, because the translator's inbound key list is instance-wide.
- **A non-subscription profile does not inherit your subscription.** When seeding
  a new profile, OAuth caches and subscription markers are stripped.

## What does not protect them

Know these before trusting the tool with a key.

- **With no usable login keychain the credential sits in the conf unencrypted**
  (for example, on Linux): mode `600`, file permissions alone, and a
  copy of the file is the credential itself. On macOS the same is true only
  until `add` stores a new API key, or first use moves an existing one, to the
  keychain.
- **The login keychain is not a boundary inside your own session.** ccmorph
  reads the item back on every launch, with no passphrase, through the
  `security` command — and anything running as your user can run that same
  command and read the key too. What it does buy: the conf then holds only the
  `keychain:<account>` reference, so a copied, synced or stolen conf never
  holds the credential itself, and the item is encrypted at rest instead of
  lying in a readable file. New items are created explicitly in the login
  keychain under fresh accounts, so same-named profiles in different state
  roots do not overwrite one another. Older name-based references still use
  the keychain search list.
- **`ccmorph get <profile> api_key` prints a stored
  credential to stdout** by design, for piping into another command. It writes
  a warning naming the profile to stderr before the value, so capturing stdout
  still yields only the secret; redirect it deliberately, because a shell
  that logs the terminal captures the value too. `ccmorph get <profile> --json`
  omits the stored key or token; its saved `base_url` is printed verbatim and
  may itself contain credentials, so it is not a share-safe dump.
- **`local.sh` is read, never run.** ccmorph takes `NAME=value` lines from it
  and skips anything a shell would have to evaluate, naming the line on stderr.
  It still sets the environment Claude Code runs with, so read anything you
  copy into it.
- **`--uninstall` deliberately leaves your profiles in place**, credentials and
  per-profile runtime state included. Removing the state root
  (`~/.config/ccmorph`, which now holds `profiles/`) is a separate, manual step.
- **A gateway you point a profile at receives your prompts.** ccmorph does not
  inspect, filter, or retain them, and adds no telemetry of its own — but pointing
  a profile at an endpoint is a decision to send your conversations there.
- **Discovered context limits (`profiles/<name>/models.json`) are
  machine-local and route-bound.** Never copy another host's `.conf` wholesale:
  its ceilings were probed against that host's route, and a wrong ceiling means
  a session that dies mid-conversation instead of compacting. A route change
  invalidates the stored discovery automatically; a manual `context_window.<model>`
  override is not route-bound and travels with the profile on purpose.

## Network behavior

ccmorph itself makes only metadata requests — model listings and reachability
probes — never inference, except where it says so:

- `ccmorph models probe` reads only model metadata and catalogues. Launch may
  also send a short validation request to a gateway with an unknown window.
  It asks for an impossible output limit so the gateway can state its ceiling
  in the refusal. Provider bridges skip this validation.
- Automatic compatibility uses cache and per-model protocol metadata first. If
  those cannot answer, it may send up to four requests for the selected model,
  capped at 8 output tokens for Messages/Chat or 16 for Responses within a
  30-second classification deadline. Charges are disclosed before the check;
  successful verdicts are cached. No selected model means no paid inventory sweep.

`--check` skips persistence; inference remains a separate explicit opt-in.

Command, installation, and host-integration boundaries are defined in
[Scope and ownership](../docs/ARCHITECTURE.md#scope-and-ownership).
