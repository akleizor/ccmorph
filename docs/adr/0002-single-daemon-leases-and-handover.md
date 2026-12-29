# ADR 0002: Single gateway daemon, HTTP-held leases, and atomic handover

Status: accepted (2026-12-29)

## Context

Earlier versions of ccmorph spawned a separate adapter process per launched
profile and relied on PID files, shell traps, and per-profile lock files to
deduplicate and reap gateway processes. That design had three structural flaws:

1. **Duplicate processes and cold starts:** concurrent sessions and routed
   subagents against the same gateway profile each paid startup latency and
   fought over shared ports and bridge processes.
2. **Zombie and orphan races:** SIGKILL skips shell traps, recycled PIDs fooled
   naive liveness probes, and a crashed daemon could leave a stale control
   socket behind.
3. **Rolling upgrades and supervised restarts:** replacing a running daemon (on
   binary upgrade, proxy env change, or supervised `ccmorph serve` restart)
   needed a clean drain without dropping in-flight leases or letting two
   daemons race on the same control socket.

## Decision

A single per-state-dir daemon (`ccmorph-core daemon`, implemented in `cli/gatewayd`,
or supervised via `ccmorph serve`) owns every active gateway adapter pool, exposed
over a Unix domain socket (`<state-dir>/run/daemon.sock`) with mode `0600`.
Production code carries no script-file or test-double bypass; black-box test
suites exercise the real `daemon.sock` protocol via `tests/fake_daemon.py`.

### Lease lifecycle

- **Acquisition:** a client (`util/daemonclient.AcquireDaemonLeaseContext`) opens a
  streaming `POST /lease` request over `daemon.sock` carrying profile, bare
  model, role, and launcher PID, honouring caller context cancellation across
  startup locks, readiness waits, drain requests, and lease dial/header waits.
  The daemon ensures the target profile's in-process adapter instance is
  running, writes one JSON readiness line (`LeaseResponse`), and keeps the HTTP
  response stream open for the lifetime of the lease.
- **Release:** closing the client connection (either clean `Close()` or process
  crash / SIGKILL) cancels the server request context and releases the lease
  immediately, with zero PID-polling delay.
- **Eviction and idle exit:** when a profile's active lease count drops to
  zero, its adapter instance enters a bounded eviction grace period before
  shutting down gracefully (`http.Server.Shutdown` with bounded timeout and
  `Close` fallback). An auto-spawned (unsupervised) daemon arms an idle-exit
  timer both on `StartControl` (so a daemon whose first `/lease` fails never
  leaks forever) and whenever both its lease count and in-flight routed requests
  reach zero (`ReleaseLease` or `routesIdle`, whichever finishes last).

### Startup serialization and atomic handover

- **Startup lock:** `ensureDaemonRunning` acquires an exclusive `flock` on
  `DaemonLockPath` before spawning a daemon and passes the open lock file
  descriptor to the child (`CCMORPH_DAEMON_LOCK_FD`). The daemon holds that
  lock through `StartControl` until `daemon.sock` is listening, then releases
  it — eliminating the TOCTOU window where two concurrent launchers both see
  no socket and spawn competing daemons.
- **Bind before drain:** `ccmorph serve` binds its TCP gateway listener before
  taking over the control socket, so a failed second `ccmorph serve` (for
  example on an already-bound port) exits cleanly without draining or breaking
  the running daemon.
- **Drain vs. lease race:** a replacement daemon sends `POST /drain`;
  `Drain()` then sets `draining = true` under `d.mu`, unlinks and closes the
  control socket, and keeps existing leases and routed requests alive until
  they finish. `Drain()` marks `closed = true` and starts shutdown only when
  there are both zero active adapter leases and zero in-flight routed requests
  (`routes.InFlight() == 0`). If either remains, `ReleaseLease` or `routesIdle`
  completes the pending drain under the same mutex when the last lease or
  routed request finishes. The unsupervised idle exit (`expireIdleDaemon`)
  requires the same two conditions and rechecks them after sealing route
  admission. If a request entered between the idle check and sealing,
  `routesIdle` completes the pending drain when that request finishes. Either way,
  while `closed || draining` holds any `/lease` is rejected with HTTP `503
  Service Unavailable`, header `X-Ccmorph-Draining: 1`, and body
  `{"error":"daemon draining","draining":true}`. A lease checking in while
  its adapter is still starting is caught by `AcquireProfile`'s post-start
  `closed` re-check, released, and answered with the same draining refusal.
  `AcquireDaemonLeaseContext` retries the ensure-and-lease cycle with exponential
  backoff (50 ms, doubling, five attempts) against a freshly spawned or
  replacement daemon instead of failing the launch.
- **Supervised ownership:** two supervised `ccmorph serve` daemons with the
  same binary coexist on one state dir — `StartControl` returns without
  touching the socket the first one owns — and `StartControl` drains an
  existing healthy owner before binding only when that owner is unsupervised
  or runs a different binary. An unsupervised auto-daemon refuses to take
  `daemon.sock` from a healthy supervised owner
  (`TestUnsupervisedDaemonCannotTakeSupervisedSocket`), and
  `ensureDaemonRunning` treats a healthy supervised daemon as reusable and
  waits a bounded restart grace before auto-spawning anything.

## Enforcement

- `cmd/ccmorph-core/runtime_guards_test.go` — `TestHTTPServersSetReadHeaderTimeout`
  and `TestNoLibraryOsExit` enforce header timeouts and keep process exits out of libraries.
- `cmd/ccmorph-core/arch_guards_test.go` — `TestHTTPServersHandleServeErrors`
  and `TestHTTPServersUseBoundedShutdown` enforce serve-error handling and bounded shutdown.
- `tests/daemon_conformance_test.py` black-box checks the `daemon.sock`
  protocol: the `/health` contract, NDJSON `/lease` and `/sessions` release,
  and that a drain rejects a new `/lease` and exits after the last lease.
- The daemon tests in `cli/gatewayd/daemon_test.go` and
  `util/daemonclient/daemonclient_test.go` run with `-race` in the separate
  `make test-go-race` CI and local check. They cover zero-lease auto-daemon exit, concurrent
  acquire-vs-idle-expiry handoff, failed second `serve` non-interference,
  startup lock serialization, and supervised socket ownership.

## Consequences

- Launchers, subagent proxies, and Remote Control edges all share one adapter
  pool per profile and one client contract (`util/daemonclient`).
- Every HTTP server in the daemon and adapter stack sets an explicit
  `ReadHeaderTimeout`, logs non-`http.ErrServerClosed` errors from `Serve`,
  and shuts down via bounded `Shutdown`.
