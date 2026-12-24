# ccmorph user guide

The full reference behind the [README](../README.md): installation details, profile
settings, model and context-window handling, switching, and state layout. For the
reasoning behind each behavior, see [ARCHITECTURE.md](ARCHITECTURE.md).

## Install details

With Homebrew: `brew install akleizor/tap/ccmorph` (the full name, so Homebrew
trusts the third-party tap). Homebrew owns the command and runtime under its
prefix; profiles still live in `~/.config/ccmorph`. Prebuilt bottles cover Apple
silicon on the newest macOS and Linux x86_64; elsewhere Homebrew builds from
source with Go. The rest of this section is about the clone and one-liner.

From a clone: `git clone https://github.com/akleizor/ccmorph && cd ccmorph && ./install.sh`.

Or the one-liner:

```sh
sh -c "$(curl -fsSL https://github.com/akleizor/ccmorph/releases/latest/download/install.sh)"
```

Run outside a source tree, `install.sh` downloads the latest release's tarball
(`releases/latest/download/ccmorph.tar.gz`), unpacks it in a temporary directory
and runs the installer from there, which then takes the same path as a clone.
`CCMORPH_REF` (a branch or tag) selects the GitHub archive of that ref instead
— `CCMORPH_REF=main` for unreleased code — but a ref archive contains no
ccmorph-core binary, so the installer refuses the download before anything
changes: nothing was changed. To run unreleased code, clone and build
(`make shim`). `CCMORPH_INSTALL_URL` replaces the whole tarball URL, for a
mirror or a local file. It needs `curl` or `wget`,
and `tar`. The `sh -c "$(curl ...)"` form keeps
the terminal attached, so the optional installs below can ask. Piping
(`curl -fsSL ... | sh`) works too, but there is no terminal to ask on: the
installer skips those offers and prints the commands to run yourself.

That is the whole install. ccmorph installs only its own command and runtime.
It never edits shell startup files, including obsolete integration blocks:
it reports those for the user to remove.

**Platforms:** macOS and Linux. Windows shells (Git Bash, MSYS, Cygwin) are
refused with a pointer to WSL; install inside a WSL distribution instead.

**Required:** the `claude` CLI (`ccmorph` itself is one Go binary; `install.sh`
is plain POSIX sh, so no zsh is needed to install; `python3` only for the
remote-control add-on) — the installer refuses without it. It never installs
it: it needs root or belongs to another vendor. It names the command for the
package manager it finds (the first of `brew`, `apt-get`, `dnf`, `apk`,
`pacman`, `zypper`) and stops. Claude Code gets a link to its setup page
instead of a command.

**Optional** (the installer explains what each one unlocks and installs on
confirm — never silently, and never without a terminal):

| | Needed for | Without it | Installer |
|---|---|---|---|
| `fzf` | searchable profile and model pickers | numbered choices that also take a typed name; explicit arguments in scripts | offered through the detected package manager |
| `cliproxyapi` | non-native custom endpoints — automatic dialect translation; `provider` profiles — browser sign-in | only the endpoint's Claude-family models are reachable; `ccmorph add` offers no browser sign-in and names the install step | offered through `brew` only; elsewhere it points to the project page |

The installer copies the runtime (`lib/`, `libexec/`, `share/`) into `~/.config/ccmorph` and the `ccmorph`
command into `~/.local/bin`. It does not edit your shell config; if
`~/.local/bin` is not already on your `PATH` it says so and prints the one line
to add, for your login shell:

| Shell | File | Line |
|---|---|---|
| zsh | `~/.zshrc` | `export PATH="$HOME/.local/bin:$PATH"` |
| bash | `~/.bashrc` (Linux), `~/.bash_profile` (macOS) | `export PATH="$HOME/.local/bin:$PATH"` |
| fish | `~/.config/fish/config.fish` | `fish_add_path $HOME/.local/bin` |

Tab completion for zsh is one file, `_ccmorph`, installed with the runtime in
`~/.config/ccmorph/share/zsh/site-functions`. Stock zsh searches no such
directory and starts no completion system by itself — a Mac's `/etc/zshrc`
never runs `compinit` — so a new zsh completes ccmorph only when the directory
is on `fpath` and something has run `compinit` (Oh My Zsh runs it). The
installer prints exactly the line or lines your `~/.zshrc` still misses, as it
does for `PATH`; it never writes them. On a home where nothing runs `compinit`
that is two lines:

```zsh
fpath=(~/.config/ccmorph/share/zsh/site-functions $fpath)
autoload -Uz compinit && compinit
```

After that, Tab completes the command names after `ccmorph`, and the profile
names after `run`, `use`, `rm`, `mv`, `config`, `doctor`, `inspect`, `quota`,
`set`, `get`, `models`, `login`, `cred`, `hop`, `probe` and `context`.

A Homebrew install links the same file into
`$(brew --prefix)/share/zsh/site-functions`, which `brew shellenv` already
puts on `fpath`, and `brew install` says so (`zsh completions have been
installed to: …`); it needs no fpath line. `ccmorph doctor` does not guess
from `fpath`: it starts a new zsh the way a new terminal does and asks whether
that shell completes the `ccmorph` command. The row goes quiet only on a yes —
a shell that cannot answer gets the same advice, never a verdict of working —
and the whole hint is two short lines: the line or lines your `~/.zshrc` still
misses, quoted when a path has a space.

Every install ends with `Check:  ccmorph doctor`; a fresh install adds
`Next:   ccmorph add <name>`. While `~/.local/bin` is off your `PATH` the check
keeps the full path, so it runs in the terminal you are already in; the next
step keeps its bare spelling and is shown after the instruction to open a new
terminal, where the bare command works.


## Updating

A Homebrew install updates with `brew upgrade ccmorph` and is removed with
`brew uninstall ccmorph`; `ccmorph update` and `ccmorph uninstall` refuse it and
print those commands. For a clone or one-liner install, run `ccmorph update` (the latest release); a branch or tag
may be named (`ccmorph update main`), but that archive contains no ccmorph-core
binary, so it is refused before anything changes: nothing was changed; the way to
unreleased code is a clone built with `make shim`. You can also run the
one-line install again, or run `./install.sh` from a clone that has run
`make shim`. A git checkout is
updated with git; `ccmorph update` refuses it. **It is an
update, not a reinstall** — it replaces the runtime scripts and never touches
your profiles' settings or credentials, or `local.sh`.
It reports the version it moved you from and names what it preserved, so you can
see that nothing was lost. One exception, and it only adds: if legacy
shared-registry or per-profile cache state is present, install folds it into the
owning profile's `.conf` as `context_discovered` and leaves the original behind
as a `.migrated` backup — your profile gains its own context data, nothing in it
is removed. There is no shell to re-source: the
new code is live on the next run. `ccmorph uninstall` removes the command
and leaves your profiles alone: it lists what stays, wherever one of these
exists — the state root with its profiles and credentials (unless
`CCMORPH_STATE_DIR` moved it, that is also the install directory, so its line
names ccmorph's own program files beside the profiles); when
`CCMORPH_STATE_DIR` moved that root, the install directory with the
installed code (and any profiles that were already in it); the shared
session history under `~/.claude` (transcripts, prompt history and pasted
text); the usage receipts; and on macOS the keychain items your profiles
reference — with the commands that remove them. Where one of these is a
symlink, the list says where it leads and whether the printed `rm -rf`
removes that target or only the link. A session-history link is followed
only to a file or directory of its own name outside `~/.claude`; any other
target is named and left alone. An entry whose removal would reach what
native `claude` reads stays on the list but off the command, with a line that
says so: the home, `~/.claude`, `~/.claude.json`, anything inside `~/.claude`
but the session history, what a symlink there leads to (link after link), or
any link or directory on the way to one of them. When `~/.claude` itself, or
a symlink in it or in what one leads to (a session-history store aside),
leads to the home or a directory above it, nothing bounds what native
`claude` reads there, so every entry stays off the command and no `rm -rf`
line is printed. The command never reaches native `claude`'s settings or
plugins. It first repairs the plugin
index paths a profile session left in `~/.claude/plugins`, so a plugin installed
from a profile keeps loading in native `claude` after the state root is gone.

Profile runtime state moved from `~/.claude-profiles` to
`~/.config/ccmorph/profiles`, so everything ccmorph stores now sits under one
root that honours `CCMORPH_STATE_DIR` and `XDG_CONFIG_HOME`. The move happens
once, by itself, on the next install or command — see *Where state lives* below.

Confirm it:

```sh
ccmorph doctor
```

With no profiles yet, `doctor` reports the machine instead of a profile:
the version, `claude`, `fzf`, `cliproxyapi`, and whether
`ccmorph` is on your `PATH`. It changes nothing, and fails only when a required
tool is missing or too old. After you add a profile, `ccmorph doctor <profile>`
checks that profile, including whether its token or API key is accepted. A
Claude-account sign-in is checked the same way where Claude Code keeps it in
the profile home; where it does not (on macOS the item can be in the keychain),
the report says the sign-in was not checked rather than vouching for it. Its
last line says whether the profile is ready to run or which lines to fix;
`--verbose` adds a running adapter's processes and ports. The exit code agrees
with that last line (#970): it is 0 only when the line says the profile is
ready, and non-zero when it names fixes or says the profile may not start, so
`ccmorph doctor <profile> && ccmorph run <profile>` gates a launch on the report.

Then set up your first profile:

```sh
ccmorph add work         # one-time login or credential paste
ccmorph run              # launch on it
```

The first profile you add becomes the default, so `ccmorph run` needs no
argument. Adding another never changes the default; `ccmorph list` marks it and
`ccmorph use <profile>` moves it. With no profiles, `ccmorph run` tells you to
run `ccmorph add`.

`ccmorph add <profile>` takes the profile name directly, without a `--`
separator or a `--type` option. If either is used before the name, `add` names
that token and exits with status 1 without creating a profile.

`ccmorph add` asks which kind of profile (see *Profile types* below) and prompts
only for what that kind needs: a Claude account opens the normal browser login, a
Claude token asks you to paste one, an API key asks which provider and then only for
the key, and a provider profile opens that product's browser sign-in through
cliproxyapi; without cliproxyapi the menu ends with *More sign-ins*, which names
the install step. The provider list opens with *Anthropic* itself (no address, no
model mapping), followed by the preset gateways (DeepSeek,
Kimi, GLM, MiniMax, Qwen, Xiaomi MiMo, StepFun, OpenRouter, SiliconFlow; the list is
`share/provider-presets.tsv`) fills its official Anthropic-compatible endpoint and
maps Claude Code's opus, sonnet and haiku tiers to its models; *Custom endpoint*
asks for the endpoint first (blank = api.anthropic.com), so the key prompt can
name the service it belongs to. The endpoint is then asked
whether it accepts the pasted key — in this step, not at first launch — and a
refused key is asked for again rather than saved; when the endpoint does not
answer, or answers without a verdict, the profile is saved unchecked and the
add says so. On macOS a new API-key profile tries the login keychain at add:
the success line names the login keychain item, and with no usable keychain the
key stays in the mode-`600` conf and the line names that path instead. A pasted
Claude token is judged the same way: a paste without a token's shape is refused
at the prompt,
and a shaped one is offered to Anthropic — Bearer-only, like the launch that
will spend it — before it is saved. Adding a profile also seeds the shared
Claude Code home `~/.claude`: the harness layer and session history every
profile links into, one set for the whole machine (see *What is isolated,
and what is shared* below). `ccmorph uninstall` removes the command, keeps
that home in place and names the shared session history it retains.

A fresh install has **no profiles** — like a newly installed app. Nothing is
carried over from the machine it was built on.

If you were handed a working profile by a colleague, copy the `.conf` in but
**use your own credential**. The model picker offers every chat-capable model the
endpoint serves, probed or not, so a copied profile works immediately. Running
`ccmorph models probe <profile>` is still worth it — by default it records published
metadata only, without inference tokens — but a model with no known window is
budgeted at Claude Code's 200,000 default. A colleague's discovered context data
(`context_discovered` in that `.conf`) is bound to their route's fingerprint, so
it is ignored the moment your credential or endpoint differs, and reprobes clean
on your own route.

## Profile types

A profile is the unit you choose and isolate. Its runtime state lives under
`~/.config/ccmorph/profiles/<name>`.

| Shown as | `type` in the file | What it holds | Backend |
|---|---|---|
| Claude account | `sub` | the browser sign-in | Anthropic |
| Claude token | `token` | a token pasted from `claude setup-token` | Anthropic |
| API key | `apikey` | key presented to the selected endpoint, optional `base_url` | Anthropic or any API-key gateway; custom endpoint translation is automatic |
| Antigravity, Codex, Kimi For Coding (global), … | `provider` | the browser login of that product, through `cliproxyapi` | Antigravity, Codex (ChatGPT), Devin, Kimi For Coding (global) and Kimi For Coding (China), Meta, xAI |

A Claude token profile is for unattended use — scripts, CI, a server — where
signing in with a browser is impractical: it holds a Claude token, pasted
once. Claude Code's `claude setup-token` prints such a token (a valid one
starts with `sk-ant-oat01-`); run `ccmorph add <name>` and choose *Claude
token* to paste it (typing is hidden). One thing it cannot do: read plan usage,
so `ccmorph quota` shows no plan windows for it.

Signing in again, per kind: a Claude account profile reopens the browser login
with `ccmorph login <profile>`, a provider-backed profile renews its login the
same way, and a Claude token or API key profile has its credential replaced
with `ccmorph config <profile>` — though an API key Claude Code was told to
refuse is re-allowed by `ccmorph login <profile>` instead.

A provider bridge runs on the product's own model catalogue. For Antigravity,
the installed cliproxyapi can lose the account's model families when its remote
catalogue refresh drops them — 8.0.76-akleizor.7 had registered ten and answered
`unknown provider for model` for the rest of the account's list — so a bridge
whose sign-ins are all Antigravity starts on CLIProxyAPI's wider Antigravity
catalogue instead. Every model that build can route is then listed and
answerable from the first second, not just the survivors of a refresh. A bridge
that also holds another provider's sign-in keeps the binary's own catalogue:
`models.catalog` replaces every section, and that provider's models would be
lost.

A profile whose `provider` is `agy` is served by ccmorph itself: the core starts
a loopback endpoint that speaks the Anthropic Messages API and runs each request
as one agy turn (the Antigravity CLI), so Claude Code, the router and
Remote Control route at it like any other provider. Remote Control serves a
folder on it directly — its edge proxy dials this endpoint instead of starting
an adapter — and a streaming request reads agy's answer as it is written, not
after the turn ends. `ccmorph models <profile>`
lists the CLI's own catalogue (`agy models`), and `ccmorph quota` reads the
CLI's own plan windows (`agy usage`) — every pool the CLI reports, each with a
weekly and a five-hour window under the pool name the CLI gives it — so the
router paces an agy route on its real quota. A pool whose models cannot be
matched to the CLI's catalogue stays visible in the view, under its own name,
but paces nothing. A request's tools run inside agy: a
client's tool calls are described to it as text rather than executed by the
caller. The endpoint keeps the bridge contract — one detached process per
profile, readiness on its own health endpoint, and `bridge-stop` to retire it —
and needs neither cliproxyapi nor an auth directory.

`proxy` is a legacy alias retained only so existing profile files keep working.
New profiles use `apikey`; endpoint, dialect, network route, model, and effort are
separate settings rather than additional profile types.

A profile is one file, `~/.config/ccmorph/<name>.conf`, holding `key=value`
lines. All `*.conf` are gitignored: they carry credentials and never enter
history.

```sh
ccmorph list               # list profiles; the default is marked, and a private profile is marked private
ccmorph inspect [<profile>] # effective configuration and its sources
ccmorph use <profile>      # make it the default for new sessions
ccmorph add <profile>      # create one with guided setup
ccmorph config <profile>   # choose which settings to change
ccmorph login <profile>    # sign an account or provider profile in again, or re-allow a refused key
ccmorph rm <profile>       # remove it and its config directory
ccmorph mv <old> <new>     # rename it
ccmorph get <profile> api_key # print its credential to stdout; warns on stderr
```

`ccmorph --help` shows everyday actions. Use `ccmorph help all` for the full
command list and `ccmorph help <command>` for details. `-h` or `--help` anywhere
after a command shows that command's page, and a word beyond the arguments a
command takes is refused. `ccmorph run <profile> --help` still opens Claude's
native help. Help and version requests do not load host overrides, migrate
state, or launch.

In a terminal, `config` asks what you want to change: **model and effort** or
**connection/sign-in details**, where applicable. Changing a model does not ask
for a URL or credential; replacing a key does not fetch or ask for models.
Use ↑/↓ to move, Enter to select one option, and Esc to cancel. Sign-in methods,
settings sections, effort levels, and yes/no confirmations use one native
selector: warm orange headings, a lavender `❯` selection marker, blank-line
separation, and aligned gray descriptions, matching Claude Code’s dark palette. Profile and **all model lists** use `fzf` for search,
including Claude aliases and the keep/custom fallback when discovery fails.
Both renderers share the same theme. Routine status messages, resume banners,
installer output, and successful doctor checks use the same orange—not green.
Confirmation defaults to **No**.
Text and secret prompts show **Enter Submit · Esc Cancel**. Escape immediately
cancels without saving partial input; Ctrl+C also exits cleanly without a traceback.
Piped input retains its line-based behavior. An answered question or picker folds
to one summary line — `Title › choice`; a secret shows the question alone, and an
answer longer than the terminal wraps beneath its question.
Prompts use sentence case; product names retain their casing, and profile names
and model IDs remain literal. Changes save when you finish; cancelling an
unfinished edit leaves settings intact.
The existing piped-input configuration sequence is unchanged for scripts.

### Reusable CLI UI

[`cli/ui.go`](../cli/ui.go) owns every interactive renderer and theme. Commands supply
rows and choose `native` (↑/↓ menu) or `search` (fzf); they do not implement key
handling, cursor movement, or styling. `NO_COLOR` disables styling; `TERM=dumb` and
missing `fzf` use the numbered fallback: row numbers or a typed name, never
longer than the screen. On fzf 0.36 and later the search list shows a
scrollbar and Home/End jump to either end; an older fzf gets a window sized to the
whole list when the terminal allows, and otherwise its header begins *More rows than
fit here*. Claude Code's own in-session menus are
owned by Claude Code, not rendered or replaced by ccmorph.

Profile pickers offer only usable profiles: `models` lists API-key and provider
profiles, and `login` lists account, provider and API-key profiles.

Use `rm` and `mv` instead of deleting or renaming `.conf` files by hand. Both
manual context overrides and discovered context data live in the one `.conf`, so
these commands move or remove them along with everything else — no separate
registry file, no prefix bookkeeping. `rm` always confirms first, defaulting to
**No**: a terminal is asked **No / Yes**, a pipe answers the `[y/N]` prompt with
one line (`printf 'y' | ccmorph rm <profile>`), and a stdin holding no answer
removes nothing, naming the command that confirms. The profile's conversation
history is not deleted: shared sessions already live in `~/.claude/projects`,
and a profile still on its own history moves into it, where any profile can
still resume a session by id. If a `.conf` was removed manually, `rm` recognizes any
leftover runtime or auth state for that name, lists the exact paths, and asks
**No / Yes** (or `[y/N]` with piped input) before touching them — no manual filesystem surgery needed, and nothing
is removed without that confirmation.

`ccmorph models price <model>... [--json]` shows cached list prices per million tokens; models without a cached price are unpriced.

`ccmorph doctor check <profile> <model> [--json]` asks one model whether it answers right now: one real request with one output token (16 on the Responses route, its floor), no tools, on the route a session of that profile takes (an API key's cached dialect, else the Anthropic, Responses and Chat routes in turn, each at most once; a Claude account or token with its own sign-in; a provider through its bridge, started for the check and stopped after it). `--json` prints `{"ok":bool,"route":"anthropic|responses|chat","status":int,"ms":int,"note":string}`, where note is the upstream's own reason, empty when it answers. Exit 0 when it answers, 1 when it refuses, 2 for a usage error. No key or token is ever printed.

Each profile can carry its own default model and effort, used by every new
session on it. `get` reads one setting; `set` writes one:

```sh
ccmorph get <profile> model             # or effort
ccmorph get <profile> base_url          # scripts never read the .conf
ccmorph get <profile> api_key           # deliberate reveal of the secret
ccmorph get <profile> --json            # profile, type, base_url, model,
                                        # effort and tiers as one JSON object:
                                        # never the stored key or token
ccmorph set <profile> model kimi-k3
ccmorph set <profile> effort xhigh      # low | medium | high | xhigh | max
ccmorph set <profile> model -i          # choose from what the endpoint serves
ccmorph set <profile> model             # a missing value asks the same way
ccmorph set -i                          # choose the profile too
ccmorph get model                       # the profile can be omitted too: with
ccmorph set effort xhigh                # one profile it is chosen, with more its
                                        # picker is opened
ccmorph get model effort                # a profile named after a setting stays
ccmorph set model effort xhigh          # reachable: name both words, the profile
                                        # first
ccmorph get model base_url              # ... and its other fields read the same
                                        # way
ccmorph get --json                      # --json may stand before or after the
                                        # profile; omitted, it is chosen the same way
```

`get --json` is for configuration, not for sharing. It prints `profile`, `type`,
`base_url`, `model`, `effort` and `tiers`, and never the stored key or token.
A deliberate reveal is `ccmorph get <profile> api_key`: it writes one warning
line naming the profile to stderr before the secret goes to stdout, so
`$(ccmorph get work api_key)` captures only the value. The
saved `base_url` is printed verbatim and may itself contain credentials, so
even the JSON is not a share-safe dump.

`-i` — or simply omitting the value — asks instead of failing. A model id cannot
be enumerated in advance, since a gateway's listing changes without ccmorph
knowing, so being asked is the only reliable way to spell one correctly; the
model list comes from the endpoint itself, and effort from Claude Code's four
levels. `-i` works the same way on `run`, `set`, `get`, `context`, `inspect`,
`use`, `login`, and `cred`, and picks the profile when none is named. With
`fzf`, dynamic catalogues support type-to-filter; without it they use numbered
choices that also take a typed id or part of one, cut to the screen with a "more"
line when the list is long (`q` cancels). Fixed menus always use native arrow keys, regardless of
whether `fzf` is installed; `TERM=dumb` uses the numbered fallback. Scripts should pass explicit arguments: a picker that finds no terminal — a pipe, a
redirected stdin, a CI job — is not opened at all, and the command refuses by name
(`ccmorph: selection needs a terminal; pass the value directly`) with the choices
and a non-zero status, never waiting for keys that cannot arrive. `rm` and `mv`
stay explicit — destructive operations should not be a menu selection.

`set` writes the profile's saved model or effort default. Native `/model` and
`/effort` choices affect the current session, not the next ccmorph launch.
It prints the bare value to stdout
(so `m=$(ccmorph get gw model)` and existing scripts keep working) and confirms
the save on stderr. On a terminal that shows both, the value line folds into that
confirmation, so a person reads the save once; `TERM=dumb`, which cannot fold,
shows only the confirmation. An unset setting reads back an empty stdout; the
explanation — no model saved, so Claude Code picks the model (a gateway is
asked which model at each launch), or no effort saved, so the session starts
at Claude Code's own default — goes to stderr. `inspect` reports the effective
selection.

`ccmorph inspect` is the one to reach for when a session does not behave as
expected: every line names the layer its value came from, and the last line is
the command the launcher will actually run.

### Saved defaults versus session choices

`ccmorph set <profile> model|effort <value>` changes future launch defaults.
Claude's `/model` and `/effort` change the current session. Claude may still say
it saved a default and write its own settings; ccmorph does not adopt those
writes as configured defaults on the next launch.

The profile's `~/.config/ccmorph/<profile>.conf` owns model defaults and mappings,
alongside connection settings. The keys a profile may carry are fixed by its type,
and `profile.conf.example` is the template: copy it, or read it in full. A clone or
one-liner install keeps it at `~/.config/ccmorph/profile.conf.example`, a Homebrew
install at `"$(brew --prefix ccmorph)/libexec/share/profile.conf.example"`, and
`ccmorph help config` prints where this install keeps it. In brief:

| `.conf` field | Purpose |
|---|---|
| `type` | `sub`, `token`, `apikey` or `provider` (required) |
| `email`, `token` | Identity for `sub` and `token` profiles |
| `provider` | Provider name, on a `provider` profile |
| `base_url`, `api_key` | Endpoint and key, on an `apikey` profile |
| `adapter` | `true`/`false`: force or forbid the translator |
| `tag` | Label for this route in the model picker |
| `model`, `effort`, `effort.<model>` | Saved default model and effort; per-model override |
| `env.<NAME>` | Launch environment; see section 3 of the template for the allowlist |
| `private=1` | Run from a throwaway view: config and settings are linked in, transcripts, prompt history and session state are deleted when the session exits — marked in `list`, `inspect` and `doctor`; the ended session says the conversation was deleted, and a hop away is refused |
| `usage_route=direct` | `sub`, `token`, `provider`: install no usage hook, so the profile writes no usage receipts (default: the hook) |
| `excluded_models=<id>,<id>` | Gateway picker exclusions (exact IDs, no spaces) |
| `window_sources=<name>` | Shipped catalogue to size this route by |
| `context_window.<model>` | Pinned token limit; beats discovery |
| `model_defaults=1` | This profile owns its model defaults (written once; keep it) |
| `model_source=claude-settings` | Written by ccmorph: the saved model was imported from `~/.claude/settings.json`; `list`, `inspect`, `doctor` and `run` name that source. Dropped when you save a model with `set` or answer `config`'s model step; kept when `config` keeps the model |
| `api_key=keychain:<name>.api_key` | On macOS a new API key is stored in the login keychain when `ccmorph add` saves it; a plain key already in a conf moves there on first use, and with no usable login keychain it stays in this file, mode `600` |

The model-mapping keys in the table are the `env.ANTHROPIC_*` names listed in the
template's second section. Add only overrides you need; leave unused fields absent rather than blank or
`null`. A tier field says which model that alias resolves to on this route — set
one to repair a tier whose native target the endpoint does not serve, or to make
the tier mean a model you chose on merit. Either way the alias, not just the
picker row, resolves to it: helper calls and subagents follow, so a cross-family
mapping answers from a different model than the row's name suggests.

A launch whose route answers its listing names, before Claude Code starts, each
mapping the listing does not carry — the conf key, the id, the conf to repair and
the command that lists what is served. The session still starts; the line is
there because a subagent or `/model` on that tier would otherwise answer the
gateway's error on first use. The same listing refuses an explicit
`ccmorph run <profile> --model <id>` a provider bridge does not carry, before the
session opens.

A mapping does **not** grant the 1M window. For a `claude-*` id the window comes
from the id itself, and ccmorph adds the `[1m]` suffix only to an explicit launch
target — never to a tier alias — so a mapped `opus` still runs at 200,000. For 1M,
launch the suffixed id (`--model claude-opus-5[1m]`) and make sure
`availableModels` does not also permit the bare `opus`, which would shadow that
row. See ARCHITECTURE.md, "What a tier mapping does".

On first launch or explicit save, existing effective model settings are
imported once, preserving current defaults. `model_defaults=1` records that the
profile has adopted this separation; keep that marker when editing defaults.

A Claude model alias such as `opus` that the profile maps to no gateway model
stops `ccmorph run` — in a terminal the model picker opens instead, for that
session only — and fails `ccmorph doctor`. Both name the alias, say where it came
from (`~/.claude/settings.json` or this profile) and print the command that saves
a served one: `ccmorph set <profile> model -i`.

A gateway whose model list names no chat model leaves a profile with no saved
model nothing to pick: `ccmorph run` stops and `ccmorph doctor` fails, both
naming the fix `ccmorph set <profile> model <model-id>`.

Other Claude preferences live in the profile's layer,
`~/.config/ccmorph/profiles/<profile>/settings.profile.json`. At each launch ccmorph
writes the profile's `settings.json` from `~/.claude/settings.json`, that layer and the
configured model values, and carries any edit Claude Code made to `settings.json`
back into the layer first. Your arguments reach Claude Code exactly as typed:
`ccmorph run <profile> mcp list`, `remote-control`, `-p …` or any future
subcommand need nothing from ccmorph. No write-back hook, credential copy, or
transcript rewrite is needed. Explicit launch flags win for that invocation;
configured per-model effort overrides general effort. Managed policy remains
authoritative.

This applies to sessions launched through `ccmorph run` (including a personal
alias pointing to it). Installing ccmorph does not replace or change independently
launched native `claude`. Existing sessions need a relaunch to adopt the new
launch behavior.

### Exclude unwanted gateway models

For an API-key gateway profile, edit its `.conf` rather than maintaining a full
allowlist:

```ini
excluded_models=unwanted-model,text-embedding-3-large
```

ccmorph refreshes the gateway catalogue and generates Claude's native
`availableModels` minus these IDs. Command-line selection (`--model -i`,
`set <profile> model -i`) honors the same exclusions. Newly added models appear
automatically. Use `ccmorph models <profile>` to inspect the unfiltered
chat-capable gateway catalogue, including models excluded from selection.
Matching is exact and case-sensitive; derived `[1m]` variants and configured tier
aliases targeting an excluded ID are excluded too. Cached rows are filtered even
when discovery is offline. An exclusion that leaves no rows stops launch rather
than accidentally restoring Claude's unrestricted picker. That refusal is for a
gateway that answered; a gateway that answers nothing gets the wait and the
retry-later exit status (75) that names the unreachable route instead — its
silence is never reported as a picker to revise. When the list removes every
model the gateway serves, `run` and `doctor` both say so and name the list to
shorten; `ccmorph inspect` shows the exclusions on its `excluded` row.

This is picker configuration, not gateway access control. It does not delete model
metadata or silently change the saved default. Remove the `.conf` field to stop
excluding models, then relaunch with the gateway reachable to refresh the list.

### Gateway quirks

Two repairs are automatic, with nothing to configure. A `tool_reference` left in an
old tool result whose tool is no longer declared in the request (the gateway's
`Tool reference '…' not found in available tools`) is sent as text naming the tool;
declared references and saved transcripts are untouched. A `400` on a message
request that carries `thinking` blocks is retried once without them (one line on the
shim's stderr each time); if the retry is refused with another 4xx, you get the first
refusal. On
a model the translator serves on its chat path, the retry keeps the block that
carries Gemini's thought signatures.

Three optional profile keys, relaunch to apply:

- `env.CCMORPH_AFFINITY_HEADER=<name>` sends the Claude Code session id in that
  header, for gateways that pin a conversation to one backend. The name is letters,
  digits and `-`; anything else stops the launch.
- `env.CCMORPH_USER_AGENT=<template>` sets the outbound `User-Agent`, with
  `{version}` replaced by the version in Claude Code's own (`claude-cli/X.Y.Z`), for
  example `claude-cli/{version} (external, cli)`. A client without a version keeps
  its own `User-Agent`.
- `env.CCMORPH_QUIRKS=off` turns the two automatic repairs and both keys above off:
  the shim passes requests through untouched.

Anything else a gateway needs is a custom build: a small Go `main` that calls
`quirks.FromEnv()`, wraps the hooks it returns (the contract is `shim.Hooks`) and
passes them to `shim.Main`; `env.CCMORPH_SHIM_HOOKS=<binary>` runs it in place of the
stock shim.

### Identifier handling

By default the shim forwards `metadata` and every header exactly as Claude Code sent
them. A profile opts in with `env.CCMORPH_RANDOM_DEVICE_ID=1` to send a random
per-session `device_id` in `metadata.user_id` instead of the real one (the session
id passes through, so caching is unaffected). Relaunch to apply.

### Secret masking

`env.CCMORPH_MASK=1` keeps secrets out of what the gateway sees. API keys, tokens,
private keys and passwords (in URLs, connection strings and `password=`-style
assignments), and personal data (HKID numbers written as `A123456(7)` with a valid check digit, 16-digit card
numbers that pass Luhn, `+852` and `+86` phone numbers, and email addresses other than
no-reply and `example.com` ones) go upstream as placeholders such as `{{API_KEY_k3v9x2mqa7bc}}`, and the
shim puts the real value back in the reply, so Claude Code, its files and the commands
it runs keep the real value. The output of a password-manager command run on its own
(`op read`, `op item get --reveal`, `security find-generic-password -w`, `bw get
password`, `pass show`) is masked whole: an agent can fetch a password and use it
without the provider ever seeing it. `env.CCMORPH_MASK_COMMANDS=<regexp>` adds your
own command, for example `^secrets get\b`. Relaunch to apply.

The cost: the model sees the placeholder, not the value, so it cannot work on the value
itself (why is this token rejected?). Values shorter than six characters and passwords
with no label around them are not found, and neither is a value of letters only after a `password:`-style label,
or one whose label names something about the secret (`secret_name`, `token_id`): masking
what is only probably a secret would hide ordinary words from the model in every turn. Each usage receipt counts what was masked in
its `masked` field. Masking covers every route the shim fronts; a Claude account or
`api.anthropic.com` profile keeps its own direct connection and is not masked.

### Gateway edge

Every route the adapter serves goes through its request shim. A gateway may answer
under internal model names, retire the id Claude Code asks for, wrap its errors
unreadably, or stall. Claude Code and the Claude apps see only Anthropic ids: an
unserved `claude-*` id goes to a served model of the same family at the same
version or newer — never an older one, and through unchanged when none exists —
replies carry that Anthropic id, and hex-wrapped gateway errors are unwrapped so
Code's own recovery can run. By default the shim imposes no read or stall
timeout on an open upstream request: it stays bound to Claude Code's own
connection lifecycle (cancelling upstream immediately when Claude Code cancels
or times out), while TCP dial and TLS handshake stay capped at 30 s. Setting
`env.CCMORPH_STALL_TIMEOUT` opts in to a per-silence limit in seconds, before a
reply or mid-stream, that ends a quiet gateway turn with an error Claude Code
can retry; launch waits up to
`env.CCMORPH_ADAPTER_START_TIMEOUT` seconds (default 600) for the translator to
become ready. Both take a whole or fractional number of seconds from 0.000000001 to
9223372036; any other value stops what reads it — the shim refuses to start and
names the knob, while the launcher keeps its default. A gateway that already
speaks Anthropic is fronted by the shim alone, with no translator.
Set `env.CCMORPH_UPSTREAM_PROXY` (an `http://` CONNECT proxy) to route the
profile's session through a proxy, e.g. a loopback bridge holding the macOS
Local Network grant for a gateway on the LAN. It covers the reachability
check `ccmorph run` asks first, the compatibility probes that admit a launch,
the translator, and the request shim on either serve path — one resolver for
all of them. It is the profile's explicit route, so an inherited `NO_PROXY`
exemption for its upstream does not bypass it; ordinary clients still honour
`NO_PROXY`, and a loopback gateway is never sent through the proxy. Reads that
are not the session's requests — a context window, quota, a listing, the price
book — keep the ambient `HTTPS_PROXY`/`NO_PROXY` contract under "Reaching a
private endpoint".

### Gateway startup

Custom endpoints use the automatic adapter path. Launch passes `--auto`; native
Anthropic-compatible endpoints return a pass-through result, while other dialects
get a per-launch translator. Protocol selection first uses the proven cache or an
explicit per-model `supported_endpoints` declaration from `/v1/models`. If metadata
is absent, selecting a model triggers bounded compatibility requests and caches the
working protocol. A fresh terminal launch without a saved model opens the existing
model picker; the choice applies only to that invocation. Headless launches require
an explicit or saved model when no usable protocol is cached or declared. Resume
and native subcommands never trigger this automatic picker. Endpoint failures still
fail explicitly.

OpenAI-compatible endpoints may include an API version, such as `/api/v4`.
Anthropic-compatible bases must be the prefix before `/v1/messages`, as required by
Claude Code and the translator. Compatibility and context probes use those same
client URL conventions.

Context-limit inference probes remain opt-in; ordinary context refresh reads free
endpoint or catalogue metadata automatically, and an unknown limit uses the
conservative 200,000-token fallback without blocking launch.

In translating sessions, selecting an uncached model with `/model` prepares its
route before the first inference request. The adapter confirms gateway membership,
classifies only that model, and waits for the translator to hot-load the updated
configuration on the same port. Preparation can incur the bounded compatibility
charges described above. Failure does not send or replay the user's request;
a later request can retry. Native pass-through sessions remain unchanged.

Startup identifies the connecting and native-Claude handoff stages. If adapter
startup lasts over one second it shows progress, then repeats the wait status
every five seconds. A selected-model startup that is not ready within 45 seconds
stops with the log location instead of waiting silently for ten minutes. This
bounds ccmorph's adapter wait, not Claude Code's subsequent MCP initialization
or the gateway's time to answer a real prompt.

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

## Switching

```sh
ccmorph run                        # the default profile
ccmorph run <profile>              # this session only
ccmorph run -i                     # ask which profile, then which model
ccmorph run --model -i              # default profile, ask only for model
ccmorph run <profile> --model -i    # named profile, ask only for model
ccmorph run <profile> --model <id> # profile plus explicit model
ccmorph hop [profile]              # hop a RUNNING session, keeping model + effort
ccmorph profile                    # name the profile this session runs on
```

After the optional profile and ccmorph's interactive selection flag, native
arguments pass through to Claude Code. `ccmorph run work -p 'summarise this'`
and `ccmorph run work --resume <session-id>` work as
you would expect. A leading flag belongs after the verb: `ccmorph run -p 'hi'`.

When a launched session ends, Claude Code prints the id it would resume with as
a bare `claude --resume <id>` — a command that opens the default config folder,
not the profile the session ran on. ccmorph prints the working one right after
it, naming the profile's own config:

```
ccmorph: resume: ccmorph run work --resume <session-id>
```

After a hop the line names the profile the session ended on. Resuming by
session id inherits the session's last recorded permission mode automatically
unless you pass `--permission-mode` or `--dangerously-skip-permissions`. A `--print` or background run ends without a resume line — captured output stays
clean. One-shot `-p`/`--print` launches also default prompt cache TTLs to `5m`
via `--settings` (leaving `--sdk-url`, `--input-format stream-json`, and
explicit `--settings` TTL values untouched).

Claude Code's own subcommands work the same way, on the default profile or a named
one — and going through ccmorph is what points them at the right profile's config
directory, which matters because MCP servers, logins and plugins are per-profile:

```sh
ccmorph run mcp list         # the default profile's MCP servers
ccmorph run work mcp list    # the work profile's
ccmorph run doctor           # diagnose the default profile's install
```

None of these opens a session, so none asks the route for anything: a Claude
subcommand, `--help`, or a version request starts no adapter and waits on no
readiness, and answers while the profile's endpoint is down. `ccmorph run work
version`, `ccmorph run work --version` and `ccmorph run work -v` all print Claude
Code's version the same way: Claude Code has no `version` command of its own, so
ccmorph reads the lone word as the version request.

An *unrecognised* top-level word is an error. If it matches a profile, ccmorph
prints the explicit replacement: `ccmorph run <profile>`.

A bare `ccmorph` prints usage, the way `git` and `docker` do — launching always
uses `run`, so nothing starts a session by accident.

`-i` is the one spelling for interactive selection, at launch and everywhere else.
At launch it chooses the profile first, then the model when ccmorph can list
models. With a named profile you can use Claude Code's native `--model <id>`
instead, or `ccmorph set <profile> model -i` to pick from the endpoint's listing.

`ccmorph hop` ends the current Claude Code session and the relay resumes it on
the new profile with its current model and effort intact — one command, no
exit. A hop typed before the session's first message has no conversation to
resume, so the target starts a new one and says so in one line. It only works
**from inside a running Claude Code session** — it reads
that session's id, model, and effort to hand them to the next one. In the
Claude Code prompt, use the `/ccmorph:hop` command every ccmorph launch loads,
or run it with a leading `!`:

```
/ccmorph:hop personal
! ccmorph hop personal
```

`/ccmorph:hop` with no profile names the other profiles to choose from, the one
the session runs on marked; hopping to that profile changes nothing. In a plain
terminal a bare hop prints its usage line, a named one exits with `not inside a
Claude Code session`, and a session started by plain `claude` (bypassing the
launcher) reports `this session was not launched by the ccmorph relay` — start
it with `ccmorph` and hop from there.

Both informational in-prompt forms — bare `/ccmorph:hop` and `/ccmorph:profile`
— answer without a model turn: the plugin ships a `UserPromptSubmit` hook that
displays ccmorph's own local answer the moment you submit them, so Claude
Code's `UserPromptSubmit operation blocked by hook` label is how the answer is
rendered — expected, not an error. Named hops and ordinary prompts pass the
hook untouched. With plugin hooks disabled Claude Code never asks the hook,
so use `! ccmorph hop` and `! ccmorph profile` there for guaranteed local
output.

Which profile a session runs on is visible without running anything: every
launch gives the session a default status line reading `profile: <name>`, and a
hop changes it with the profile it resumes on. A `statusLine` of your own,
wherever you set it, wins over that line and is never touched (with no extra
startup banner). Deleting the status line opts out for good. To ask outright,
`/ccmorph:profile` in the Claude Code prompt — or `! ccmorph profile` — prints
the name; in a plain terminal it answers `not inside a ccmorph session`.


### Plan usage and balance before a hop

`ccmorph quota` shows every profile in one view, grouped by kind, so you can pick the
profile to hop to or see what a gateway is costing. Each plan window is a bar with the
percent used and its reset time (local; "in 2h 14m" inside a day, else "Tue 09:00"):

```
Claude accounts and tokens
alex  Max 20x
  5h       ██░░░░░░░░░░░░░░  12%  in 4h 10m
  7d       ██████░░░░░░░░░░  40%  Tue 09:00
kathy  Pro  12 min old, rate-limited
  5h       ███░░░░░░░░░░░░░  20%  in 1h 0m

Codex subscriptions
cx  Plus
  5h       ██████░░░░░░░░░░  35%  in 2h 14m

Google AI plans
gpro
  5h gemini ░░░░░░░░░░░░░░░░   0%  in 4h 59m
  7d claude █████████░░░░░░░  59%  Tue 14:29

Budget accounts
main
  month    ███░░░░░░░░░░░░░  20%  Nov 1
  today $0.00 · month $100.00 of $500
side
  month    ░░░░░░░░░░░░░░░░ cost unknown  Nov 1
  2 turns · 280 tokens this month · cost unknown

API key and provider profiles
work
  today $1.70 · month $5.00 (est.)
ds
  today $0.20 · month $3.10
  balance ¥40.75
gw
  6 turns · 804 tokens this month · cost unknown
spare
  not used this month
```

A plan tier (Pro, Max 5x, Max 20x, Team, Plus, Pro for Codex) is read from the
provider's own account data, never guessed. Claude account usage is read from
claude.ai's usage endpoint (the one `/usage` shows) with the profile's own sign-in,
Codex subscriptions from Codex's own usage endpoint, and Google AI plans (an
`antigravity` provider profile) from the plan's own quota summary; no inference,
nothing billed. A Google plan keeps separate pools (Gemini models, and a pool the
Claude and gpt-oss models share); each pool carries a weekly window and a
five-hour one, and `--json` lists the model ids each window covers. An `agy`
provider profile reads the Antigravity CLI's own usage reply: one window per
pool and length under the pool name the CLI reports, with the share used taken
as one minus the fraction the CLI says remains. A pool the CLI reports but its
catalogue cannot match keeps its measured windows and is marked `display_only`
in `--json` — visible in the view, pacing no model; when the catalogue command
itself fails, every measured window is display-only and the row's `error` names
the failed command. `--json` keeps a pool's full name where the text view may
shorten it to fit the width.
An expired sign-in is reported, not refreshed; the next session on that profile refreshes
it. A missing sign-in is reported with the command that restores it, and a
Claude token is not allowed to read plan usage.

When a read is rate-limited or unreachable, the last good reading stays on screen,
dimmed, with its age ("12 min old"); only a profile never read shows the error. Gateways
and API keys show today's and this month's billed spend from the receipts at
`~/.local/state/ccmorph/usage/<YYYY-MM-DD>/` — under
`$XDG_STATE_HOME/ccmorph/usage` when `XDG_STATE_HOME` is set, and the view's
last line prints the receipts folder it read — the day folder of each receipt's
UTC stamp, so a time-window read opens only the folders its window touches,
marked `(est.)` when a row carried only a list-price
estimate, and a profile with `monthly_budget_usd` adds a bar against that budget.
A turn whose model had no price is never read as free: when no turn of the month carried
a cost, the profile shows the turns and tokens it served and `cost unknown`, and its
budget bar says `cost unknown` in place of a percent — never the 0% of a month with no
spend; when only some did, a second line says how many turns had no price; and a profile
with no receipts this month says `not used this month`. An API-key gateway's own endpoint
is also asked whether it answers (its model list, a free GET, the way doctor asks it),
and the answer is read as a verdict: a refused key (HTTP 401) adds `sign-in refused —
replace it: ccmorph config <profile>`, a server error (HTTP 5xx) adds `gateway answered
<status> — check it: ccmorph doctor <profile>`, and only an endpoint that answers nothing
adds `gateway not reachable — spend from local receipts only` with `ccmorph doctor`, so
neither a dead gateway nor a broken credential reads as a free month. Other answers — a
200, or a 403, 404 or 405 that can mean the listing is not permitted — leave the probe
marked `checked` true.
A Claude account, Claude token or provider profile writes the same receipts: a Claude account is not
billed per token, so its row carries `estimated_cost` at the models.dev list price and
the screen marks it `(est.)`. `usage_route=direct` turns that off for one profile.
An API-key profile on DeepSeek, Kimi, GLM, OpenRouter, SiliconFlow or StepFun also
shows its account balance, read with the profile's own key from that provider's billing
endpoint (a free GET); the provider is recognised by the endpoint's host, and a key is
never sent to any other host.

`ccmorph quota --json` prints the same data for tools (profile, kind, plan, windows with
`used` as a fraction and `resets_at` as a Unix second, `read_at`, `age_seconds`, `stale`,
`error`, `spend`, `balance`, and, for a gateway profile whose endpoint was probed,
`checked`: `false` when the endpoint answered nothing, refused the key (401) or reported
a server error (5xx) this run, so the spend beside it is local receipts only, and a
refusal or server error also carries `gateway_probe_error` with the HTTP `status`, the
`reason` and the `next_step` the text row prints). `plan`, `error`, `spend` and
`balance` are on every row: empty strings for missing `plan`, `error` or `balance`, and
`null` for missing `spend`.

## Subagent router

The subagent router (`ccmorph router`) is opt-in and off by default. When enabled,
new `ccmorph run` sessions automatically route Claude Code `Agent` subagent calls
whose `model` is left unset across your configured profiles — keeping subagents
native inside Claude Code and leaving explicit `--model` or pinned agent calls
untouched.

### Explicit per-call pinning on native `Agent`

When a Claude Code session needs a specific `(profile, model, effort)` for one
native `Agent` call — including non-alias gateway models or `subagent_type: "fork"`
— put a `@ccmorph` directive on the first line of `prompt`:

```
@ccmorph <profile>[/<model>] [effort=<level>]

<task prompt>
```

Key=value forms (`@ccmorph profile=... model=... effort=...`) are also accepted,
and `effort` may be passed via Claude Code's native `Agent` `effort` parameter.
`PreToolUse` strips the directive line before the subagent sees the prompt, routes
the subagent through the session's native alias, RC edge, or launcher agent proxy,
and fails closed (`deny` / 502) if the requested profile cannot be served — an
explicit pin never silently falls back to another profile or model, and works even
when automatic routing is turned off.

To steer the automatic router without pinning a specific profile or model (skipping
the task classifier), put a domain/tier hint on the first line of `prompt`:

```
@ccmorph <domain>[/<tier>] [effort=<level>]

<task prompt>
```

Key=value forms (`@ccmorph domain=... [tier=...] [effort=...]`) are also accepted.
Tiered domains (`code`, `mechanical`) accept `small`, `mid`, or `top`; flat domains
(`writing`, `vision`, `design`, `search`) reject a tier. `PreToolUse`
strips the directive line before the subagent sees the prompt.

### Prerequisites

Add at least two profiles first (for example, a Claude subscription plus a free
gateway or a cheap API-key provider):

```sh
ccmorph add main       # e.g. Claude subscription
ccmorph add freegw     # e.g. free or internal gateway (API key + custom endpoint)
ccmorph add deepseek   # e.g. low-cost API key
```

### Quick setup

Run the interactive setup wizard:

```sh
ccmorph router setup
```

`setup` walks through three steps:

1. **Profile classes & roles.** Confirm each profile's class (`subscription`,
   `free`, `budget`, or `api`), mark your interactive profile `reserved` so
   subagents never consume its quota, or disable profiles you want kept out of
   routing. Custom-endpoint gateways default to `api`; type `free` during setup
   if a gateway costs you nothing.
2. **Task classifier (optional).** Pick any API-key profile (for example a fast
   Haiku or Flash endpoint) to classify task kind/tier and label unknown model
   IDs over the standard Anthropic Messages API. Choose `0` to stay offline
   with built-in keyword rules at zero cost.
3. **Enable & verify.** Writes `~/.config/ccmorph/router.json`, turns routing
   on for future sessions, and prints `ccmorph router status`.

### Non-interactive setup

Every setting is scriptable without editing `router.json` by hand:

```sh
ccmorph router set freegw --class free
ccmorph router set main --reserved
ccmorph router set --classifier deepseek:deepseek-chat   # or "off" for keyword rules
ccmorph router off backup
ccmorph router on
```

To revert a profile's class override back to its `.conf` default, pass
`--class auto`. To unreserve a profile, pass `--no-reserved`.

### Checking and tuning

```sh
ccmorph router status
ccmorph router dispatch --dry-run --explain "fix the bug in auth handler"
ccmorph router report
ccmorph router report accept <route-id> pass --by "tests passed"
```

- `status` shows every profile's class, quota runway `R` and shadow price `λ`
  (`R >= 1` = behind pace, `λ = 0`; `R < 1` = ahead of pace, `λ = 1 - R`),
  reading age, and a read-only preview pick (pass `--refresh` to sweep live).
- `dispatch --dry-run --explain` shows the classified kind/tier, shortlisted
  candidates, and why other models were skipped, without running a worker.
- `report` summarizes recent routes, pass/error rates, and route IDs for
  `router report accept`.
- Turn routing off anytime with `ccmorph router off`, or toggle one profile
  with `ccmorph router on <profile>` / `ccmorph router off <profile>`.
- Providers whose quota splits into disjoint pools (for example `agy`'s
  `agy:claude` and `agy:gemini` pools) appear as separate router profiles: each
  pool tracks its own pace and backoff and can be toggled (`on`/`off`), reserved,
  or pinned (`--profile agy:gemini`) independently while still running through
  the underlying profile.

All router configuration lives in `~/.config/ccmorph/router.json` (mode `0600`).
Advanced users running a custom typed-decision HTTP service can set `"decider"`
in `router.json`; when present, `"decider"` takes precedence over `"classifier"`.

## What is isolated, and what is shared

Each profile gets its own `CLAUDE_CONFIG_DIR` under
`~/.config/ccmorph/profiles/<name>`, so profile state, settings layers, and
model choices never bleed between profiles.

Deliberately **shared** — your harness is per-machine, not per-profile: skills,
plugins, commands, hooks, output styles, `CLAUDE.md`, keybindings, and session
history are one set, symlinked into `~/.claude`, identical in every profile. MCP
servers are shared as capsules: each holds its own credentials and every profile
reaches the same service. A remote OAuth MCP registered directly in one profile,
not as a capsule, is authorized per profile, because Claude Code keeps its grants
beside that profile's sign-in. Install a plugin or write a skill once and every profile has
it — including things you add *after* a profile was created (the next launch
wires them in). Two profiles are two identities against a backend, not two
people. `ARCHITECTURE.md` §2 has the reasoning and the full table.

### Where state lives

Everything ccmorph configures is under one root: profile `.conf` files sit in
it, and profile runtime state sits in `profiles/<name>` beneath it, with the
registry and router settings beside them. The root is
`$CCMORPH_STATE_DIR` if you set it, otherwise `$XDG_CONFIG_HOME/ccmorph`,
otherwise `~/.config/ccmorph`. The launcher, adapter, and context migration derive the profile directory from
that root. These variables select a location; changing them after migration does
not automatically move an existing state tree.

Derived state lives under a second root, and a different variable moves it:
the usage receipts and `ccmorph quota`'s spend cache resolve against the XDG
state root — `$XDG_STATE_HOME/ccmorph`, else `~/.local/state/ccmorph`.
`CCMORPH_STATE_DIR` does not move them, so setting both keeps your settings in
one tree and your receipts in the other; `ccmorph quota` prints the receipts
folder it read, and `usage-export --help` prints the folder it reads. The
receipts and the spend cache are derived: deleting that tree loses no
configuration, no profile and no credential, and the spend cache rebuilds from
whatever receipts remain.

Profile state used to live in `~/.claude-profiles`. Upgrading moves it for you,
once:

- The old directory is **renamed**, not copied, so no credential is ever
  duplicated on disk and file modes and inner symlinks are carried as-is.
- `~/.claude-profiles` is left behind as a symlink to the new location, so a
  Claude Code session that is already running — or an external tool holding the
  old absolute path — keeps working without a relaunch.
- If both locations already hold a real directory, the move **refuses** and
  changes nothing rather than merging two profile homes. Same for a rename that
  would cross filesystems: it is reported and nothing is copied. Resolve it by
  hand, then run any ccmorph command again.
- An already-migrated host keeps the existing compatibility link unchanged.
  Fresh installs create only the nested directory, with no legacy link.

Untouched by all of this: native `~/.claude` and the shared harness layer inside
it. Each profile keeps its own secure storage, so a Claude account login made in one
profile is never visible to another; MCP credentials are shared through MCP
capsules instead. `./install.sh --uninstall` still leaves your
profile state and credentials in place — removing the state root remains a
deliberate, manual step, and the uninstall prints the command for it.

### Context windows behind a gateway

Context limits belong to a profile and model pair, not to a model name across
all gateways. Launch reads local configuration and cached limits; metadata
discovery runs in the background. If no limit is known, launch warns and uses
Claude Code's 200,000 fallback. That fallback is not a verified gateway limit.

The built-in compaction target is **75%**; a fleet policy or explicit profile
percentage can override it. Claude Code checks compaction between requests, so a
large response or tool result can temporarily cross the target. Disabled
compaction, repeated compaction failures, or an explicit opt-out of unknown-model
window enforcement can prevent proactive compaction; a percentage alone does not
enable it. Existing sessions must be resumed in a new process to load changed
launch settings.

Context limits are managed automatically from endpoint metadata and route-bound
profile state. `models probe` is the explicit command for refreshing metadata, and
`ccmorph models context <profile> <model> [tokens|auto]` reads, sets, or clears one
model's limit by hand — the free answer for a model too new for the gateway and
every catalogue to publish a size, where the only alternative is a paid probe.
`auto` returns that model to discovery. Reading answers the window the session
will use — the same count `inspect` shows — as a token count with where it came
from: set by hand, found by ccmorph, estimated from the model catalogue, or left
at Claude Code's default. A `CLAUDE_CODE_MAX_CONTEXT_TOKENS` ceiling set by hand
in the profile's env is the cap every model launches under, so the read answers
it over any window, and `inspect`'s window line shows the same cap as
`manual (env.CLAUDE_CODE_MAX_CONTEXT_TOKENS)`. A model the route does not serve
is named rather than answered; a pinned override still reads back. Saving a
limit for a model the route's listing does not carry warns that the route does
not list it — the limit is kept for when the model appears, a model the map
rewrites still counts as one the listing spells, and a listing that cannot be
read saves in silence. A provider answers through the record its probe keeps,
so an unprobed model warns with the probe that would list it.

`ccmorph models probe <profile>` refreshes that profile's discovered context data,
stored as `context_discovered` in the same `.conf`. The default probe is
metadata-only: it lists the route, accepts positive integer context fields even
when they are equal, preserves existing readings for the current route, and
spends **0 inference tokens**. The whole run has a 30s deadline, with
`min(1s, 10%)` reserved for cleanup; `--deadline` can raise it. Conflicting
metadata is disclosed, but only an existing value for that same model on the
profile's *current* route wins
automatically. Changing a profile's route (endpoint or credential)
invalidates its discovered data — a fresh probe starts clean; a manual
`context_window.<model>` override is unaffected and always persists.

If gateway metadata is missing, discovery consults the maintained
[Models.dev catalogue](https://models.dev): an exact provider/model match first,
then an unambiguous canonical model ID. It uses the smaller of published input
and combined-context limits when both exist. These values are labelled
`catalogue-estimate` by `ccmorph inspect`, recorded with source/date in the profile,
and replaced by gateway-declared values when those become available. They are
not proof of a custom gateway's enforced limit. Ambiguous aliases remain unknown;
manual overrides and verified gateway values are never replaced by estimates.
A dated, MIT-licensed snapshot ships as `share/model-catalogue.json`: a recognised model
can use it on its first launch without any network lookup. Background discovery
still tries current metadata; if public access is blocked, it reports that it is
using the bundled snapshot. A model newer than both sources remains unresolved. An
exact catalogue family alias is accepted when every published window for that family
agrees; variants without a published window are ignored, while conflicting values
remain unknown rather than guessed.

Some providers publish their own model catalogue, and a gateway in front of them
may only echo the provider's default window. `share/window-sources.json` ships those
catalogues: which listing owners each one speaks for, where it lives, and which
fields name the model, its default and its usable window. A profile opts in with
`window_sources=<name>[,<name>]` in its `.conf`; no other profile is re-sized, and
a gateway's own figure is never lowered or overridden (rules: ARCHITECTURE.md §5).
Supporting a new provider is one entry in the shipped file; installs and upgrades
replace it, so add entries upstream, not locally.

Paid probing is explicit. Use
`ccmorph models probe <profile> --model <id> --allow-inference` when metadata cannot
answer one profile/model pair. Known models are skipped unless `--probe-all` is
also set. `--bisect` additionally enables hidden-ceiling search and requires
`--allow-inference`. Bisection starts only after an explicit context-overflow
refusal; the refusal need not contain a number. Generic errors and timeouts stop
the search without recording a new limit. A retry is a separate, potentially paid
operator decision; the tool does not automatically retry with a larger budget.
`--probe-timeout` defaults to 10 seconds per wait on the gateway — connect, first
byte, each read — so a slow but flowing response is not cut off; the run's
`--deadline` bounds the whole command. Rejections and timeouts are not guaranteed to be free, and the first
accepted prompt — up to 6,000,000 characters — can be billed; character estimates
are not known token counts.

Probing never changes WHICH models the picker offers — that is the endpoint's
answer alone — only how large a window each one is given. Values discovered in a
background launch helper or a probe apply to subsequent launches; Claude Code
fixes the current process environment at start and does not reread the profile's
`.conf` mid-session. Your own `/autocompact` choice, if you make one, still wins
over the derived number.

### A note on the `claude` command

`claude` remains Anthropic's command. To use a ccmorph profile, run
`ccmorph run [profile]`. Personal aliases are the user's choice and are not a
ccmorph installation or configuration feature. An alias does not add profile
flags to Anthropic's CLI; profile selection belongs to `ccmorph run`.

### Reaching a private endpoint

ccmorph ships no transport. If a gateway is only reachable through a bridge,
run the bridge's local proxy and export `HTTPS_PROXY` for the command:

```sh
HTTPS_PROXY=http://127.0.0.1:<port> ccmorph run <profile>
```

ccmorph passes `HTTPS_PROXY`, `https_proxy` and `NO_PROXY` through unchanged to
every network consumer — the Claude child, the adapter, model listing and
metadata discovery. Its own loopback health checks never go through a proxy.
No launch clears them, and none sets them except one: with the router on, a
native Claude Code session is started behind a per-run local proxy, so it gets
`HTTPS_PROXY`, `https_proxy` and `NODE_EXTRA_CA_CERTS` for that proxy (yours
becomes the proxy's upstream). Bash commands get your own values back; hooks,
stdio MCP servers and the statusline inherit the proxy, which Node clients trust
and other TLS stacks do not. A usage receipt is read from the session's own
transcript instead. `ARCHITECTURE.md` has the detail.

`env.CCMORPH_UPSTREAM_PROXY` is narrower than this ambient contract: it names
the route for one profile's session only, wins over an inherited `NO_PROXY`
exemption for non-loopback targets, and leaves loopback direct. The
model-window read, quota, listings and the price book do not read it; they
resolve through `HTTPS_PROXY`/`NO_PROXY` as above.

## Evidence markers in ARCHITECTURE.md

`ARCHITECTURE.md` marks claims by evidence: **[wire]** observed in a captured
request, **[src]** read from vendor source, **[test]** pinned by the suite.
Anything unmarked is a design statement, not a probe. Read it before
changing behavior — most of its sections exist because something was once a bug.

## Tests

```sh
make test                        # every suite, at once
zsh tests/ccmorph_test.zsh      # profiles, launch, routing, model choosers
zsh tests/install_test.zsh       # the installer against a throwaway $HOME
go test ./...                   # Go units: adapter, shim, helpers
CCMORPH_LIB_DIR="$PWD/lib" uv run python -m pytest tests/ -q  # black-box suite against the built binaries
```

TDD is the convention here: a behavior worth keeping gets a test that fails
without it.

CI runs the same suites on every push (`.github/workflows/ci.yml`), on Linux
and on a macOS runner for the BSD-tool differences. It also proves the release
tarball carries no live state, because this repository's working directory
doubles as its author's live install.
