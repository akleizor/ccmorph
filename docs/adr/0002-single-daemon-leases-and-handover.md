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

- **Acquisition:** a client (`util/daemonclient.AcquireDaemonLease`) opens a
  streaming `POST /lease` request over `daemon.sock` carrying profile, bare
  model, role, and launcher PID. The daemon ensures the target profile's
  in-process adapter instance is running, writes one JSON readiness line
  (`LeaseResponse`), and keeps the HTTP response stream open for the lifetime
  of the lease.
- **Release:** closing the client connection (either clean `Close()` or process
  crash / SIGKILL) cancels the server request context and releases the lease
  immediately, with zero PID-polling delay.
- **Eviction and idle exit:** when a profile's active lease count drops to
  zero, its adapter instance enters a bounded eviction grace period before
  shutting down gracefully (`http.Server.Shutdown` with bounded timeout and
  `Close` fallback). An auto-spawned (unsupervised) daemon arms an idle-exit
  timer both on `StartControl` (so a daemon whose first `/lease` fails never
  leaks forever) and whenever its total lease count returns to zero.

### Startup serialization and atomic handover

- **Startup lock:** `EnsureDaemonRunning` acquires an exclusive `flock` on
  `DaemonLockPath` before spawning a daemon and passes the open lock file
  descriptor to the child (`CCMORPH_DAEMON_LOCK_FD`). The daemon holds that
  lock through `StartControl` until `daemon.sock` is listening, then releases
  it — eliminating the TOCTOU window where two concurrent launchers both see
  no socket and spawn competing daemons.
- **Bind before drain:** `ccmorph serve` binds its TCP gateway listener before
  taking over the control socket, so a failed second `ccmorph serve` (for
  example on an already-bound port) exits cleanly without draining or breaking
  the running daemon.
- **Atomic drain vs. lease race:** when the idle timer fires or a replacement
  daemon requests `/drain`, the daemon sets `closed = true` and `draining =
  true` atomically under `d.mu` before rejecting any subsequent `/lease` with
  HTTP `503 Service Unavailable` (`X-Ccmorph-Draining: 1`, `{"draining":true}`).
  `AcquireDaemonLease` retries with exponential backoff against a freshly
  spawned or replacement daemon instead of failing the launch.

## Consequences

- Launchers, subagent proxies, and Remote Control edges all share one adapter
  pool per profile and one client contract (`util/daemonclient`).
- Every HTTP server in the daemon and adapter stack sets an explicit
  `ReadHeaderTimeout`, logs non-`http.ErrServerClosed` errors from `Serve`,
  and shuts down via bounded `Shutdown`.
- Daemon server and client tests run under `-race` in `make gate`, pinning
  zero-lease auto-daemon exit, concurrent acquire-vs-idle-expiry handoff,
  failed second `serve` non-interference, and startup lock serialization.
