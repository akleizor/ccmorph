# Default profile

`ccmorph use <profile>` makes a profile the default for `ccmorph run` with no argument. It is the
user's standing choice about which backend their sessions start on, so losing it is REVIEW.md kind 4
(the user's choice silently overruled).

## Sub-features

- `default-set` `ccmorph use <profile>` records the choice and says so.
- `default-shown` the listing marks exactly one profile as the default.
- `default-single` choosing a new default unmarks the old one; there is never more than one.

## How to get to it (user POV)

- Run `ccmorph use personal` at any prompt.
- `ccmorph list` shows which profile carries the mark.

## Driving it with verify-ccmorph

Preconditions:

- A disposable home with two seeded profiles, `work` and `gw`, neither one the default yet.

- **Choose a default.** Run `ccmorph use gw`. Exit 0, and it answers `Default set to gw`.
- **Read it back.** Run `ccmorph list`. Exit 0.
- **Proof: exactly one row is marked.** One listing row begins with the default mark, not zero and not
  two — a second mark means the previous default was never cleared.
- **Proof: the marked one is the one chosen.** That row names `gw`.

## Gotchas

- Asserting only "gw is marked" passes a bug that marks everything. Count the marked rows; the
  single-mark check is the one that can fail.
- The choice is a file in the state root. A run without `CCMORPH_STATE_DIR` would rewrite the
  operator's real default — the one setting most likely to be noticed and least likely to be
  attributed to a verification run.
- REVIEW.md kind 4: a lifecycle that writes the file holding a person's choice must compare the
  literal ask it last applied, never a word derived from live state. A change near this file deserves
  the suite's own regression, not only this walk.
