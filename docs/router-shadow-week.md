# Judging the shadow picker on a week (#945)

The shadow bandit recorded a pick beside routed tasks but acted on nothing.
This page explains the offline comparison and its two outcomes: **switch** or
**remove**. The verdict on 2026-12-03 was **remove**. The shipped router no
longer runs the shadow picker; the report and historical policy are test-only.

Tests under `router/` read fixtures or supplied copies. They never touch a
live home or telemetry.

## The judged window

`[2026-11-26T00:00:00Z, 2026-12-03T00:00:00Z)`, half open, by reservation
`ts`. Rows before the window are training history only; the report's evidence
timelines are **strictly as-of each pick** — a verdict counts at its settle
time, an acceptance counts at `accepted_at` and *replaces* the verdict there,
and an observation usable exactly at a pick's second trains nothing for it.

## The five measures, per tier (small / mid / top)

1. **Pass rate.** Evidence-weighted (accepted = 1.0, decider verdict = 0.5;
   timeout/empty/error are strong fails; format/quota/auth/aborted excluded),
   with the real policy and the shadow compared **on the same eligible
   routes** (paired). Strong-only rates are reported alongside.
2. **Coverage and evidence weight.** Paired rows over execution rows with a
   recorded shadow, and total paired evidence weight with strong real and
   strong peer units counted separately.
3. **Cost per passed task.** Dollars are call money + minutes × the
   configured time value; four cold-prefix assumptions are bracketed
   (`base_warm`, both-cold, real-cold, shadow-cold). An unknown price or a
   missing duration is **unavailable, never free or instant**. Observed
   dollars/minute rides along as a baseline.
4. **Exploration share.** The share of shadow picks whose arm had **pre-pick**
   earned weight under 5 units.
5. **Signed regret.** Shadow minus real, dollars per passed task, through one
   estimator on both sides: agreement is exactly zero, and `p ≤ 0`, no earned
   evidence, unknown price or untimed arms are unscoreable. The decision
   judges the mean under the adverse bound (real warm, shadow cold).

Dry-run `route-` reservations train nothing and are excluded from execution
metrics; edge/proxy rows are attribution only; a shadow row for a model
different from the real pick is never credited with the real result. Latency
uses only **supplied paired benchmark samples** (`Decide` timed with and
without the shadow on identical cached inputs). The offline report computes
nearest-rank p95 per tier and fixture size; it never times the live picker or
uses historical route duration.

## Running it

```
go test ./router -run '^TestShadowWeek' -count=1     # fixtures, rules, golden, decision
CCMORPH_SHADOW_WEEK_LEDGER=<copy> CCMORPH_SHADOW_WEEK_CONFIG=<sanitized copy> \
  CCMORPH_SHADOW_WEEK_INPUTS=<options/benchmarks> \
  go test ./router -run '^TestShadowWeekOptInRealPaths$' -count=1          # the owner's snapshot
```

The real-path runner takes **copies**; briefs, tokens, raw profile files, and
real-home probing are out of scope. Inputs JSON: option metadata keyed
`profile/model` (`class`, `price`, `known_price`, `family`) and benchmark
samples keyed `size/tier/mode`; `"acquisition": "supplied"`. For a paid model,
`known_price: true` requires an explicit finite, nonnegative `price`; zero is
valid, but missing or null is not zero. Every elapsed sample in both modes
must be a finite, nonnegative number of milliseconds. A missing or invalid
sample makes the pair unavailable; samples are never dropped to make a pair.

## The decision rule

`switch` needs **every** tier to pass **every** gate and at least one tier to
strictly improve — and a strict improvement means better pass rate or cheaper
cost per passed task **and** negative bound regret: a rate tick paid for by
zero-or-worse regret proves nothing. A gate is: paired coverage ≥ 50 %; ≥ 20
paired weight units with ≥ 5 strong units on the paired set; no weighted or
strong-only pass-rate drop (both sides share one route set — a strong row
whose shadow arm lacks strong as-of history counts toward neither rate); cost
per passed task non-increasing under the adverse cold bound; nonpositive mean
bound-regret; p95 ≤ no-shadow p95 + 25 ms on every fixture size and under the
16 s hook budget, from **equal-count** paired samples (unequal counts are
unavailable, never a measured pair). Money is measured at the supplied
router config's `time_value` when it states one; an unreadable config or a
nonpositive value is an error. Training is strict as-of: a verdict is usable
only from its settle time and an acceptance only from an `accepted_at` after
the reservation — rows without those stamps train nothing — and edge/proxy
rows, attribution-only, never train an arm. A complete supplied snapshot with
a failed gate — including a measurement that could not be made — is `remove`.
Missing or partial acquisition is also **`remove`**: it cannot show the
shadow winning. The opt-in runner classifies acquisition from what arrived.
No usable ledger rows or no option metadata means missing. When some rows
are usable, invalid JSON, wrong types in consumed fields, missing route
identity, and malformed shadow picks make acquisition partial. Valid older
rows with no shadow pick or outcome timing still count as rows; the missing
evidence is reported separately.

## The verdict as of 2026-12-03

`router/testdata/shadow_week_verdict.json` records **remove**. No complete
sanitized week export arrived by the due date. The only measurement on the
issue, the day-zero replay, put the shadow below the current router on top
(0.446 ± 0.092 vs. 0.557, about 21 counted shadow routes); every tier must
pass. The same post reported terra taking 13 of 20 live shadow picks despite
thin timing evidence. These observations are not a substitute for the week.
**The real-week comparison remains unmeasured.** The artifact records only
what the missing-acquisition rule returns. To complete the comparison, run
the opt-in command above on the owner's sanitized ledger, config, and paired
timing inputs. The synthetic fixture validates the report, not the verdict.
Legacy selection stays in place, and #910 stays **open**.

## Caveats on real-week data

- terra (subscription) concentrates mid/top traffic; a verdict inherits that
  mix, and coverage for barely-used kinds can gate a tier on its own.
- served-version churn puts several versions of one family in the shadow pool
  (each its own arm there, newest-only in production); weight per arm splits.
- early-days rows carry no `shadow` field: they are counted as missing shadow,
  not as agreement, and never enter paired totals.
- the day-zero ledger (~1.2 k rows) predates the window; its evidence trains
  the as-of timelines but its rows are outside the cohort counts.
