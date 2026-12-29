<div align="center">

# ccmorph

**Every Claude Code account, API key and gateway behind one command.**

[Install](#install) · [Quick start](#quick-start) · [Usage](#usage) · [Docs](docs/guide.md)

<img src="assets/demo.gif" alt="Terminal demo: a conversation started on the work profile shows profile: work in its status line and answers ccmorph profile; after ccmorph hop personal it resumes with the status line reading profile: personal" width="780">

</div>

## Highlights

- **One profile per backend.** Each Claude account, Claude token, API key or
  provider gets its own login and settings. Skills, plugins, hooks, `CLAUDE.md` and session history
  stay shared.
- **Hop mid-session.** `ccmorph hop [profile]` moves a running conversation to
  another profile, keeping its model and effort; without a profile it names the
  others to choose from. The status line names the profile a session runs on,
  and `ccmorph profile` answers from the prompt.
- **Any endpoint.** Gateways that do not speak Anthropic's API are translated
  automatically through a per-launch adapter.
- **Model router.** Opt-in subagent routing across your profiles (disabled by
  default). `ccmorph router on` enables it, `ccmorph router status` shows each
  profile's standing, and every enabled route passes `Authorize` policy checks.
  See [Subagent router](docs/guide.md#subagent-router).
- **Cost per profile.** Every gateway turn leaves a receipt with the billed cost;
  [ccusage](https://github.com/ccusage/ccusage) turns them into daily reports.
- **Leaves `claude` alone.** No wrapper, no patch: native arguments pass through.
  See [Scope and ownership](docs/ARCHITECTURE.md#scope-and-ownership).

```
                   +--> work       Claude account      -->  Anthropic
ccmorph run  ------+--> personal   API key             -->  Anthropic API
                   +--> gateway    API key             -->  any other model API
                                                            (translated for you)
```

## Requirements

- The `claude` CLI. `ccmorph` itself is one Go binary, and `install.sh` is plain
  POSIX sh: no zsh is needed to install or run ccmorph (zsh is only what
  completes the command, see below). The installer names the command to install
  a missing `claude` for your package manager, and stops. No Python is needed,
  including for the optional Remote Control add-on.
- A release ships `ccmorph-core` prebuilt for macOS and Linux (arm64, amd64).
  Installing from a clone needs Go to build it (`make shim`).
- Optional: `cliproxyapi` for `provider` profiles
  (browser sign-in to Antigravity, Codex, Devin, Kimi For Coding (global), Kimi
  For Coding (China), Meta and xAI), `fzf` for searchable pickers. Non-Anthropic
  `apikey` gateways use the built-in translator and
  need no external binary. The installer offers fzf through your package manager
  and cliproxyapi through Homebrew, and installs only on confirm.
- To install: `brew` for Homebrew, `git` and `make` for a clone, or `curl`
  and `sh` for the one-liner. Reading the usage export needs `ccusage`, which
  no install route provides: get it from [ccusage](https://github.com/ccusage/ccusage).
- macOS or Linux. On Windows, use WSL.

## Install

With Homebrew:

```sh
brew install akleizor/tap/ccmorph
ccmorph doctor
```

Type the full `akleizor/tap/ccmorph` name: Homebrew trusts a third-party tap's
formula only when it is named that way. Prebuilt bottles cover Apple silicon on
the newest macOS and Linux x86_64; anywhere else Homebrew builds from source and
installs Go for the build. Update with `brew upgrade ccmorph` and remove with
`brew uninstall ccmorph`: `ccmorph update` and `ccmorph uninstall` refuse a
Homebrew install and print those commands.

From a clone:

```sh
git clone https://github.com/akleizor/ccmorph && cd ccmorph && make shim && ./install.sh
```

Or the one-liner:

```sh
sh -c "$(curl -fsSL https://github.com/akleizor/ccmorph/releases/latest/download/install.sh)"
ccmorph doctor
```

The one-liner installs the latest release: it downloads that release's
`ccmorph.tar.gz` and runs its installer. `CCMORPH_REF` (a branch or tag) selects
the GitHub archive of that ref instead — `CCMORPH_REF=main` for the bleeding edge
— but a ref archive contains no ccmorph-core binary, so the installer refuses the
download before anything changes: nothing was changed. For unreleased code, clone
and build (`make shim`). `CCMORPH_INSTALL_URL` replaces the whole tarball URL.
`curl -fsSL ... | sh` also works, but it has no terminal to ask on, so it declines
the optional installs and prints the commands instead.

The installer (clone or one-liner) copies the runtime (`lib/`, `libexec/`, `share/`) into `~/.config/ccmorph` and the `ccmorph`
command into `~/.local/bin`. It never edits shell startup files; if
`~/.local/bin` is not on your `PATH`, it prints the line to add, for your shell.

For a clone or one-liner install, update with `ccmorph update` (the latest release; a branch or tag
may be named — `ccmorph update <branch-or-tag>` — but its archive contains no
ccmorph-core binary, so the update is refused before anything changes: nothing was
changed), or run the same install again; profiles, credentials, and `local.sh`
are preserved. A git clone is updated with git, rebuilt with `make shim` and
reinstalled from the clone — that is also the way to unreleased code.
`ccmorph uninstall` removes the command and
leaves your profiles alone; it lists what it left and the commands that remove it.

## Quick start

A fresh install has no profiles.

```sh
ccmorph doctor           # check claude and PATH
ccmorph add work         # create a profile: login or credential paste
ccmorph run              # launch Claude Code on it
```

The first profile you add becomes the default. `ccmorph list` shows the
profiles with the default marked, and `ccmorph use <profile>` changes it.

## Usage

```sh
ccmorph run <profile>              # launch on a profile for this session
ccmorph use <profile>              # make a profile the default for `ccmorph run`
ccmorph run -i                     # choose the profile, then the model
ccmorph run <profile> --model <id> # profile plus explicit model
ccmorph run work mcp list          # native Claude Code arguments pass through
ccmorph config <profile>           # change model, effort, or connection
ccmorph set <profile> model -i     # save a default model, chosen from the endpoint
ccmorph inspect [<profile>]        # effective settings and where each came from
ccmorph doctor [<profile>]         # check why a profile is not working
ccmorph quota [<profile>] [--json] # every profile's plan usage, spend and API balance
ccmorph router on                  # route subagents across your profiles (disabled by default)
```

To switch a running session, type in the Claude Code prompt:

```
/ccmorph:hop personal
```

`! ccmorph hop personal` does the same. `/ccmorph:hop` with no profile names the
other profiles to choose from; hopping to the profile the session already runs
on changes nothing. Both informational forms — bare `/ccmorph:hop` and
`/ccmorph:profile` — answer from ccmorph itself with no model turn: a plugin
hook displays ccmorph's local answer the moment you submit, so Claude Code's
"blocked by hook" label is expected, not an error. With plugin hooks disabled,
use `! ccmorph hop` and `! ccmorph profile`, which print locally either way.

The session's status line names the profile it runs on, and changes with a hop.
`/ccmorph:profile` (or `! ccmorph profile`) prints the name.

`ccmorph --help` shows everyday commands, `ccmorph help all` the full list, and
`ccmorph help <command>` the details of one.

## Usage and cost

Each turn a profile serves writes one receipt under
`~/.local/state/ccmorph/usage/<YYYY-MM-DD>/` — under
`$XDG_STATE_HOME/ccmorph/usage/` when `XDG_STATE_HOME` is set — the day folder
of the receipt's UTC stamp: tokens, the model that answered, and the
cost the gateway billed when it reports one — otherwise an estimated cost at
the provider's models.dev list price, marked as an estimate in the receipt and
the export. The day folders are an index, so a reader with a time window opens
only the folders its window touches rather than every receipt ever written;
rows a pre-shard store still holds flat at the top level are read beside them,
never rewritten. No prompt, header or credential is stored. Export the
receipts and read them with ccusage — where `ccmorph quota` shows each
profile's live plan usage and spend, the export turns the whole receipt
history into a ccusage report under the `--output` directory:

```sh
~/.config/ccmorph/share/usage-export --output ~/.cache/ccmorph-usage
```

No ccmorph install provides [ccusage](https://github.com/ccusage/ccusage); see
[Requirements](#requirements). With it installed, set `CLAUDE_CONFIG_DIR` to the
`--output` directory and ask ccusage for its daily Claude report with
`--instances`, passing the `ccusage.json` the export wrote there as `--config`;
the exporter's `--help` prints that command in full.
Each profile is one ccusage project. A billed cost is used as is and a
shim-computed one is marked `costSource: estimate`; a turn with neither is
priced by ccusage at the provider's list price. A Homebrew install keeps the
runtime in the formula's prefix, so run the exporter from there instead:
`"$(brew --prefix ccmorph)/libexec/share/usage-export" --output ~/.cache/ccmorph-usage`.
From a clone, `./share/usage-export --output ~/.cache/ccmorph-usage` runs as is, and
`./scripts/usage-export` still reaches it.

Every profile writes these receipts: API key, provider, and also Claude account
and Claude token. No launch changes how a session reaches its backend: a Claude
account or Claude token session keeps talking to api.anthropic.com with its own credential, and the
launch installs a `SessionStart`, `Stop` and `SessionEnd` hook that reads the
usage Claude Code itself records in the session's transcript, one row per API
response, however many transcript lines it spans. `SessionStart` writes no row:
it marks where this launch begins reading, so a resumed transcript's earlier
turns are not charged to this profile. A gateway's billed
`cost` is only ever what it charged. A Claude account or Claude token is not
billed per token, so its row carries `estimated_cost` instead — the same
models.dev list price, marked `costSource: estimate` in the export, and never
added to a billed total. A row's estimate uses the price snapshot cached at
launch; a model with no cached price keeps its tokens and carries no estimate.
`usage_route=direct` in a profile's conf installs no hook and writes no
receipts.

## Configuration

A profile is one file, `~/.config/ccmorph/<name>.conf`, of `key=value` lines;
`profile.conf.example` is the template and lists every allowed key, including
ones no picker offers, such as `model_map` and `env.CCMORPH_MASK`. A clone or
one-liner install keeps it at `~/.config/ccmorph/profile.conf.example`; a
Homebrew install keeps it in the formula's prefix, at
`"$(brew --prefix ccmorph)/libexec/share/profile.conf.example"`. On any install,
`ccmorph help config` prints the path of the template it holds. Runtime state
lives under `~/.config/ccmorph/profiles/<name>`. The state root is
`$CCMORPH_STATE_DIR`, else `$CCMORPH_HOME/config`, else `$XDG_CONFIG_HOME/ccmorph`,
else `~/.config/ccmorph`.
That root holds profile `.conf` files, runtime state under `profiles/<name>`,
and router settings in `router.json`. Derived state lives under a second
root and follows a different variable: the usage receipts above and
`ccmorph quota`'s spend cache resolve against `$CCMORPH_HOME/state`, else the
XDG state root `$XDG_STATE_HOME/ccmorph`, else `~/.local/state/ccmorph`. `CCMORPH_STATE_DIR`
does not move them, so a run that sets both keeps two trees; `ccmorph quota`
prints the receipts folder it reads, and the exporter's `--help` prints the
folder it reads. To keep everything self-contained in one directory (for
example when `$HOME` is read-only or sandboxed), set `CCMORPH_HOME=<dir>` or
pass `ccmorph --home <dir> <command>`: profiles live under `<dir>/config`,
derived state under `<dir>/state`, and the shared Claude layer under
`<dir>/claude`, with no writes to `$HOME`. Use `ccmorph rm` and `ccmorph mv`
rather than editing files by hand.

Common keys: `type`, `base_url`, `api_key`, `model`, `effort`,
`excluded_models`, and `context_window.<model>`. To reach a private endpoint,
export `HTTPS_PROXY` for the command; ccmorph passes it through unchanged.

The [user guide](docs/guide.md) covers every setting, gateway behavior, context
windows and probing, switching, and profile state.

## Documentation

| Doc | Covers |
|---|---|
| [INTENT.md](INTENT.md) | Enduring promises to users and their verification Checks |
| [docs/guide.md](docs/guide.md) | Full usage and configuration reference |
| [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) | How sessions reach a backend, and why |
| [docs/BRIDGE_CONTRACT.md](docs/BRIDGE_CONTRACT.md) | External bridge driver contract (version 1) |
| [docs/adr/](docs/adr/README.md) | Architecture Decision Records (ADRs 0001–0005) |
| [.github/SECURITY.md](.github/SECURITY.md) | Where credentials live and what protects them |
| [CHANGELOG.md](CHANGELOG.md) | What changed in each version |
| [addons/remote-control/README.md](addons/remote-control/README.md) | Remote Control bridge add-on |

## Tests

```sh
make test
```

CI runs the same suites on Linux and macOS (`.github/workflows/ci.yml`).

## License

MIT — see [LICENSE](LICENSE).
