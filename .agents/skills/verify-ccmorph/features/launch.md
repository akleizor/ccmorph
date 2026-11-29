# Launch

`ccmorph run <profile>` is the product: it launches Claude Code on that profile's own login and
settings, leaving `claude` itself alone (no wrapper, no patch, native arguments pass through). A bug
here is a session reaching the wrong backend, which is the first sentence of REVIEW.md.

## Sub-features

- `launch-home` `claude` is launched with `CLAUDE_CONFIG_DIR` set to that profile's own home.
- `launch-settings` the launch writes that home's `settings.json` with the profile's saved model.
- `launch-statusline` the status line names the profile the session runs on.
- `launch-passthrough` native Claude Code arguments pass through (`ccmorph run work mcp list`).

## How to get to it (user POV)

- Run `ccmorph run work` at a prompt.
- Run `ccmorph run` with no profile to use the default (`ccmorph use`).
- Run `ccmorph run work mcp list` to pass native arguments through.

## Driving it with verify-ccmorph

Preconditions:

- A disposable home with one seeded profile, `work` (API key, `model=claude-haiku-4-5`).
- A **stub `claude`** first on `PATH`, which records its `CLAUDE_CONFIG_DIR` and argv and exits. The
  real `claude` is never launched; `PATH` is rebuilt, not filtered.

- **Launch.** Run `ccmorph run work`. Exit 0.
- **Proof: claude was launched.** The stub wrote its `launched-profile` file, so the launch reached it.
- **Proof: on this profile's own home.** That value ends in `profiles/work`.
- **Proof: inside the disposable home.** It starts with the run's own temp dir, and does not contain
  `~/.config/ccmorph`. Both are asserted: the second is the one that catches a leak into the
  operator's real tree.
- **Proof: the settings carry the model.** `<home>/settings.json` holds `"claude-haiku-4-5"` — the
  saved model reached the session, which is what the profile is for.
- **Proof: the status line names the profile.** That file holds `profile: work`, the line a person
  reads to know which backend the session runs on.
- **Proof: nothing leaks.** The seeded key is not in `settings.json`.

## Gotchas

- **argv is usually empty.** With the model saved in the profile, ccmorph carries it in the profile's
  settings rather than passing `--model`. An earlier version of this check asserted `--model` in argv
  and failed a working launch. Prove the launch by the home it handed over and the settings in it.
- The stub is why this is safe. Remove it and `ccmorph run` starts a **real Claude Code session** on
  the operator's machine. `PATH` is rebuilt from scratch with the stub dir first, for exactly this.
- REVIEW.md kinds 1 and 2: a launch must not carry backend, identity or credential env, nor inherit a
  parent session's state. Those are the suite's `launch_env_rules_test.py` and the zsh `_ccm_launch -a`
  cases, which CONTRIBUTING says must keep passing unchanged. This walk proves the happy path reaches
  the right home; it does not replace them.
- `_ccm_launch -a <profile>` is a stable entry point other tools call. A change near it is guarded by
  the zsh suite, and that guard is not optional.
