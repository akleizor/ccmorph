# ccmorph verification map

What ccmorph offers a person at the prompt, how to reach it, and what observable end state proves it.
This is the maintained source for driving the CLI: read the index, then the feature file, then drive.

## Baseline preconditions

- Your own worktree off main. `make shim` has run (the Go core at `libexec/ccmorph-core`).
- Driver: `.agents/skills/verify-ccmorph/bin/verify-ccmorph <feature>|all|--changed PATH...`.
- Which source paths each feature proves, and whether the gate drives it: [`../features.json`](../features.json),
  the one routing table. `verify-ccmorph --route PATH` answers for one path.
- Every feature runs in its own disposable home, offline, with a stub `claude` on `PATH`. The
  operator's `~/.config/ccmorph`, profiles, credentials and settings are never read or written.
  See `SKILL.md` → Isolation for the exact environment.
- No feature needs a credential, a network, a tty or a running session. A feature that would is
  `gate: no` and refuses with its reason.

## Driving conventions

- Type the verbs a person types (`list`, `use`, `set`, `inspect`, `run`, `doctor`, `router status`).
  Never call an internal function; there is no test-only entry point.
- Prove by the **end state**, not the command's own words: the conf on disk, the listing read back,
  the `settings.json` the launch wrote.
- Every feature that prints asserts the seeded fake key is **absent** from the output. A redaction
  regression (REVIEW.md kind 9) must fail a proof, not pass quietly.
- A profile is seeded by writing its `.conf` into the disposable state dir; `ccmorph rm` and `mv` are
  the only supported ways to change one on a real home, and this skill touches no real home.

## Features

| ID | Verb | Gate | File | Proof |
|---|---|---|---|---|
| profiles | `ccmorph list` | yes | [profiles.md](profiles.md) | each profile named with its backend and saved model |
| default | `ccmorph use <p>` | yes | [default.md](default.md) | exactly one profile marked default in the listing |
| settings | `ccmorph set` / `inspect` | yes | [settings.md](settings.md) | the conf on disk holds the new model; `inspect` says where it came from |
| launch | `ccmorph run <p>` | yes | [launch.md](launch.md) | `claude` launched on that profile's own home, its `settings.json` carrying the model and status line |
| doctor | `ccmorph doctor <p>` | yes | [doctor.md](doctor.md) | each check named, the credential hidden |
| router | `ccmorph router status` | yes | `SKILL.md` | off by default, every profile's class named |
| help | `ccmorph --help` | yes | `SKILL.md` | answers on a home with no profile, without sourcing a host opt-in |
| quota | `ccmorph quota` | no | `SKILL.md` | needs a real plan and credential over the network |
| picker | `ccmorph set -i` | no | `SKILL.md` | needs real `fzf` on a real tty (`tests/native_picker_smoke.py`) |
| hop | `ccmorph hop <p>` | no | `SKILL.md` | needs a **running** Claude Code session to move |
| adapter | translated endpoints | no | `SKILL.md` | needs a real non-Anthropic gateway (`tests/adapter_test.py`) |

## Relation to the four suites

This skill does not replace `make gate`. The four suites (`tests/ccmorph_test.zsh`,
`tests/install_test.zsh`, `tests/cli_configure_test.zsh`, `pytest tests/`) are the repo's verification
and own every regression: CONTRIBUTING requires a regression test in `tests/` with every patch. This
skill sits on top, proving the **user-facing commands end to end** so a review can cite a run rather
than read a diff. Where a feature here is `gate: no`, the suite file that covers it is named above.

## Proof and skip reporting

- Every artifact names its feature ID and entry point (the JSON's `entry_point` carries the verb).
- A feature not driven is reported "not driven", never "verified" through another command.
- A missing or non-executable core gives one stdout `PRECONDITION:` line and exit 3 before any
  probe runs (`SKILL.md` → Merge gate). A feature failure still reports its own reason. Never
  weaken a check to make a run pass.
- A `gate: no` feature named on the command line refuses with its reason and exits 2, rather than
  inventing a proof it cannot give.
