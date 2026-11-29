---
name: verify-ccmorph
description: Prove a change to ccmorph (the CLI that puts every Claude account, API key and gateway behind one command) by running the real `bin/ccmorph` in a disposable home with a stub `claude`, and keeping the evidence. Use after editing lib/, cli/ or bin/, before claiming a command works, or when a review needs proof instead of a diff.
---

# verify-ccmorph

ccmorph's surface is a CLI a person types. So a proof here is the real `bin/ccmorph` run the way a
person runs it, against a profile the run made itself, with the **end state read back**: the conf on
disk, the listing, the `settings.json` the launch wrote into the profile's own home.

## Launch

No server, no daemon. Build the Go core once per worktree, then drive:

```sh
make shim                                                   # builds libexec/ccmorph-core
.agents/skills/verify-ccmorph/bin/verify-ccmorph all --evidence dist/verify/run1
```

The driver also runs `make shim` itself when `libexec/ccmorph-core` is missing, so a fresh
landing tree with no build artifacts drives too instead of failing 127 in the first verb.

Ready = every line reads `PASS`. The whole `all` run is about 2 s once the core is built: seven
features, each in its own disposable home.

## Isolation

This is the part that matters: ccmorph holds every profile's credentials and routes every Claude Code
session on this Mac. A verification run must be unable to touch any of that.

Every feature gets a fresh `mktemp -d` home, and the child process sees **only** this environment:

| Variable | Points at | Why |
|---|---|---|
| `HOME`, `ZDOTDIR` | the disposable dir | no startup file of the operator's is read |
| `XDG_CONFIG_HOME`, `XDG_STATE_HOME` | inside it | config and the usage receipts stay in the dir |
| `CCMORPH_STATE_DIR` | its `state/` | profiles, conf, registry and router settings land there |
| `CCMORPH_LIB_DIR` | this checkout's `lib/` | the code under test, not an installed copy |
| `PATH` | `<dir>/native` first, then the system dirs | a **stub `claude`** answers, never the real one |
| `HTTP(S)_PROXY`, `http(s)_proxy` | `127.0.0.1:1` | nothing reaches the network; an endpoint check answers "not checked" |

Nothing of the operator's session is inherited: the env is built from scratch, not filtered. `NO_PROXY`
is never set, so no host is exempted back into reaching the network.

Consequently this skill **never**: reads or writes `~/.config/ccmorph`, the operator's profiles,
credentials, keychain refs or settings; runs `install.sh` (CONTRIBUTING: never against a real home);
launches the real `claude`; reaches a gateway; or needs a credential. The stub `claude` records the
`CLAUDE_CONFIG_DIR` and argv it was handed, which is how a launch is proven.

Each disposable home is removed when its feature ends, pass or fail. The evidence is not.

## Doctor

```sh
test -x libexec/ccmorph-core && bin/ccmorph --version   # the core is built and the CLI answers
```

`bin/ccmorph --version` and `--help` take the read-only path (no host opt-in is sourced), so they are
safe anywhere. If `--version` fails, run `make shim` before driving anything.

## Drive

```sh
verify-ccmorph --list                      # every feature and whether the gate drives it
verify-ccmorph all [--evidence DIR]        # every gate-safe feature
verify-ccmorph <feature> [--evidence DIR]  # one, e.g. launch
verify-ccmorph --changed PATH... --evidence DIR     # the merge gate
```

`--changed` drives every gate-safe feature whose source paths the given paths fall under. The source
globs live in **one table**, `FEATURES` in `bin/verify-ccmorph`. With nothing touched it prints
nothing and exits 0.

Gate-safe (`gate: yes`): `profiles`, `default`, `settings`, `launch`, `doctor`, `router`, `help`.
See [`features/README.md`](features/README.md) for what each drives and proves.

Opt-in only (`gate: no`), each because of what it needs, not because it is unimportant:

| Feature | Needs | Drive it with |
|---|---|---|
| `quota` | a real plan's usage over the network, with a real credential | `ccmorph quota` on a machine with one |
| `picker` | a real `fzf` on a real tty | `tests/native_picker_smoke.py` (a pty smoke) |
| `hop` | a **running** Claude Code session to move | `/ccmorph:hop <profile>` in a live session |
| `adapter` | a real non-Anthropic gateway to translate for | `tests/adapter_test.py` and a live gateway |

Naming one of these asks the driver to refuse with that reason and exit 2, rather than inventing a
proof it cannot give.

## Evidence

`DIR/<feature>.json` and `DIR/<feature>.log`; default `dist/verify/<UTC stamp>/` (`dist/` is
gitignored). The JSON carries `{feature, entry_point, cmd, exit, checks, passed, seconds}`; each check
is one named boolean read off the real end state. Cite the JSON path as the evidence for a criterion.

Proof standards: the real `bin/ccmorph`, the verbs a person types, and the **observable end state** —
`profiles` reads the listing back, `settings` reads the profile's conf off disk and asks `inspect`
where the value came from, `launch` reads the `settings.json` the launch wrote into the profile's own
home. No internal function is called, no test-only entry point exists. Every feature that prints
anything also asserts the fake key is **not** in the output, so a redaction regression (REVIEW.md kind
9) fails a proof rather than passing one quietly.

What a dry-run skips is checked by observing, not by its name: `run` is "safe" only because the
`claude` on `PATH` is a stub, and the proof is the file that stub wrote.

## Cleanup

Each disposable home is removed in a `finally`, so a failed or raising feature strands nothing. No
process is started that outlives the run: the stub `claude` writes two files and exits. Kill only pids
you started; never `pkill claude` or `pkill ccmorph` on this Mac, where the operator's own sessions run
under those names.

Cleanup removes no evidence: `--evidence DIR` survives. Delete only your own `dist/verify/<stamp>`
once the proof it holds is no longer cited.

## Merge gate

The gate calls, on the landing tree:

```sh
make shim
.agents/skills/verify-ccmorph/bin/verify-ccmorph --changed <paths> --evidence <dir>
```

If the tree carries no `libexec/ccmorph-core` (a fresh landing worktree), the driver builds it
with `make shim` before the first feature, so the proof runs instead of dying 127 on a missing
core. A build failure is reported as the driver's reason and exits 2.

Exit 1 refuses the landing; `<dir>/<feature>.json` joins the reviewer's evidence. Every gate-safe
feature is offline, credential-free and operator-isolated, and the whole `--changed` run is about 2 s
once the core is built, far under the 120 s budget. This does not replace `make gate`: the four suites are the repo's own
verification, and this skill proves the user-facing commands on top of them.
