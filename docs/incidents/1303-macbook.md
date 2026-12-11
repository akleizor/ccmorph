# Incident #1303: "ccmorph does not work on the MacBook"

## The report

2026-12-09 (UTC), dreamer session `6e868e04-a5bc-5999-9c22-2abb683bba13`,
Apple Silicon (M1 Pro) MacBook:

> "M1 pro should have the same ccmorph, it doesnt seem working at all i just
> try to use it on macbook"

The same session filed #1304 ("no switch at all"), which was closed as filed
in the wrong repository: the missing switches were a display/control defect in
Stark (Stark #1434), and the ccmorph router had those profiles enabled. That
resolution says nothing about #1303's "does not work at all" and is not a
cause for it.

## Inputs still missing (no attribution without them)

The report carries no failing command, no installed version, and no first
error. Established by 2026-12-10 from the issue thread and this tree alone;
none of the following is obtainable from a development worktree without access
to the reporting host. Before the defect itself can be pinned red/green, the
operator must supply, sanitized (no conf files, env dumps, keys, transcripts
or debug bundles):

- `uname -sm`, `type -a ccmorph claude ccmorph-rc`, `ccmorph --version`,
  `claude --version`, and the install method
- the exact failed action and the first error text
- whether the action was Remote Control (`ccmorph-rc`) or a local
  `ccmorph run` / `/ccmorph:hop`
- source/target profile types, whether state is redirected
  (`CCMORPH_STATE_DIR`), and `ccmorph doctor <affected-profile>`

## What was checked here, and what it did not show

- `99f3f2d` vs its parent, only for loopback reach probes under ambient
  proxies (the #1290 class): that fix landed 14:48 UTC on the report day and
  repaired probe routing for profiles whose gateway is reachable only through
  a loopback bridge. Nothing in the report identifies a probe failure, so it
  is not attributable as the cause of #1303.
- `499417f` vs its parent, only for inherited provider tier pins: that commit
  landed the same day before the report and #1299 (open) documents a residual
  provider-edge restart loop it introduced. A provider-route edge that
  restarts forever *would* make Remote Control "not work at all" on a MacBook
  running `ccmorph-rc-hosts` with provider routes — but #1299 is unfixed on
  main and the report names no provider route, so this is a candidate pending
  the operator's inputs above, not an attribution. A red/green attribution for
  #1303 requires the same failing input and configuration shape to be red on
  the affected revision and green on the judged tree; guessing it is refused
  (issue plan, step 1).

## What this change adds instead of a guess

A pre-use health check that turns "does not work at all" into a named phase
before the user hits it:

    ccmorph-rc <target-profile> --health-switch --from <source-profile> --as <account-profile>

It sends two tiny bounded Messages turns through the *configured* RC path —
one while a health-only session word points the shared edge at the source
route, one at the target — and demands, per phase, a fresh request-scoped
verdict from the edge plus a well-formed Messages reply from the intended
backend. The edge-side proof lives in `agentproxy` (`X-Ccmorph-Health-Expect`
/ `X-Ccmorph-Health-Verdict`, `agentproxy/edge.go`); the operator-side recipe
is in `addons/remote-control/README.md`.

Red/green commands for the added proof:

- `go test ./agentproxy -run HealthSwitch`
- `make shim && CCMORPH_LIB_DIR="$PWD/lib" uv run python -m pytest tests/rc_health_switch_test.py -q`

The defect criterion for #1303 stays blocked on the operator inputs listed
above; nothing here renames a green fixture or a neighboring issue as the
cause.
