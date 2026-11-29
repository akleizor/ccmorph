# Settings

`ccmorph set <profile> <key> <value>` saves a default into that profile's own conf, and
`ccmorph inspect <profile>` shows the effective settings **and where each one came from**. The source
is the point: a value alone cannot tell a saved choice from an endpoint default.

## Sub-features

- `settings-set` `set` writes the value into `<profile>.conf`.
- `settings-replace` the old value is gone from the conf, not merely shadowed by a second line.
- `settings-inspect` `inspect` shows the new value and names its source.
- `settings-redact` `inspect` shows no credential.

## How to get to it (user POV)

- Run `ccmorph set work model claude-haiku-4-5`.
- Run `ccmorph set work model -i` to choose from the endpoint instead of typing an id.
- Run `ccmorph inspect work` to read what a launch would use, and why.

## Driving it with verify-ccmorph

Preconditions:

- A disposable home with one seeded profile, `work`, an API key with no saved model.

- **Save a model.** Run `ccmorph set work model claude-haiku-4-5`. Exit 0.
- **Proof: the conf holds it.** `work.conf` on disk contains `model=claude-haiku-4-5`.
- **Proof: nothing stale remains.** The conf holds no other `model=` line — a duplicate key is
  rejected by ccmorph itself, so a second line is a real failure, not a cosmetic one.
- **Read it back.** Run `ccmorph inspect work`. Exit 0.
- **Proof: the value is effective.** `claude-haiku-4-5` appears in the inspect output.
- **Proof: the source is named.** The output reads `saved in this profile`, so a reader can tell a
  saved choice from an endpoint default.
- **Proof: nothing leaks.** The seeded key does not appear in the inspect output.

## Gotchas

- `set model` also writes `model_defaults=1`, which changes whether a launch passes `--model` or lets
  the profile's settings carry it. Both are correct; assert what the conf and `inspect` say, not the
  argv you expect.
- `inspect` is documented as showing no credentials. That is a promise, so the no-leak check belongs
  here, not only in the suite.
- Writing a conf by hand is how this driver seeds, because it is a disposable home. On a real home,
  `ccmorph rm` and `ccmorph mv` are the supported way; editing by hand is not.
- REVIEW.md kind 3: one reader skipping the merged view. A change to how layers merge needs the
  suite's `settingscompose` coverage, not this walk alone.
