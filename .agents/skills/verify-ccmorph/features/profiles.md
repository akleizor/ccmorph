# Profiles

One profile per backend: each Claude account, Claude token, API key or provider gets its own login
and settings, while skills, plugins, hooks, `CLAUDE.md` and session history stay shared. `ccmorph
list` is how a person sees what they have.

## Sub-features

- `profiles-list` every profile named, with its backend kind and endpoint.
- `profiles-model` a profile's saved model shown on its row, and where it was saved.
- `profiles-redact` no credential ever appears in the listing.

## How to get to it (user POV)

- Run `ccmorph list` at any prompt.
- `ccmorph --help` names it among the everyday commands.

## Driving it with verify-ccmorph

Preconditions:

- `make build` has run.
- A disposable home with two seeded profiles: `work` (API key, no saved model) and `gw` (API key,
  `model=claude-opus-4-1`). The driver seeds both; no real profile is read.

- **List them.** Run `ccmorph list`. Exit 0.
- **Proof: each profile is named.** `work` and `gw` both appear on their own rows.
- **Proof: the backend is named.** The rows read `API key`, so the listing says what each one talks to,
  not only that it exists.
- **Proof: the saved model is named.** `claude-opus-4-1` appears on `gw`'s row, which is the model its
  conf holds.
- **Proof: nothing leaks.** The seeded key does not appear anywhere in stdout or stderr.

## Gotchas

- The listing reads `$CCMORPH_STATE_DIR`, else `$XDG_CONFIG_HOME/ccmorph`, else `~/.config/ccmorph`.
  A run that forgets `CCMORPH_STATE_DIR` reads the **operator's real profiles**. The driver always
  sets it; never drop it to "just see what happens".
- A profile's model can come from the conf, from the endpoint's default, or from a `--model` the
  launch passes. The row says which; asserting the value alone is weaker than asserting the source.
- REVIEW.md kind 9: a redaction helper whose error path returns the thing it was meant to hide. The
  "no key in output" check is the cheap guard for it; it is not a substitute for the suite's own
  `credential_url_redact_test.py`.
