# Doctor

`ccmorph doctor [<profile>]` answers one question: why is this profile not working? It is the command
a person reaches for when a launch fails, so it must name every check it ran, say what it could not
check and why, and never print the credential it is checking.

## Sub-features

- `doctor-profile` names the profile and its backend kind.
- `doctor-command` names the `claude` executable it found, and the ccmorph version.
- `doctor-endpoint` reports whether the endpoint answered, and says so plainly when it could not check.
- `doctor-redact` the credential is marked present, never printed.
- `doctor-readonly` `doctor` takes the read-only path: no host opt-in (`local.sh`) is sourced.

## How to get to it (user POV)

- Run `ccmorph doctor` for every profile, or `ccmorph doctor work` for one.
- It is the command the error paths point at: "WARN may not start: check endpoint; then: ccmorph run work".

## Driving it with verify-ccmorph

Preconditions:

- A disposable home with one seeded profile, `work` (API key).
- The proxy env points at a dead port, so the endpoint check **cannot** reach the network and must
  say so rather than hanging or guessing.

- **Ask the doctor.** Run `ccmorph doctor work`. Exit 0 or 1 — a profile with findings exits non-zero
  and that is correct behaviour, so the check is "did not crash", not "exited 0".
- **Proof: the profile is named.** `work` appears in the output.
- **Proof: the executable is named.** The output carries a `claude executable` line, so a reader knows
  which binary a launch would reach.
- **Proof: the endpoint is reported.** An `endpoint` line is present. Offline, it reads that the key
  was not checked — the honest answer, which is what the dead-port proxy exists to force.
- **Proof: nothing leaks.** The seeded key is not in stdout or stderr; the credential line says the
  value is hidden.

## Gotchas

- **Exit 1 is normal.** Doctor exits non-zero on findings about the live profile. Asserting exit 0
  makes the check fail on exactly the input it exists to describe.
- The endpoint check reaches the network on a machine that has one. Offline here is deliberate: it
  pins the "could not check" branch, which is the branch that regresses silently. Driving it online
  proves a different thing and needs a real credential.
- `doctor` is one of the verbs `bin/ccmorph` marks `CCMORPH_DOCTOR_READONLY` before loading the
  library, so it must not source `local.sh`. A change that moves the verb out of that case is a real
  bug: help, version and doctor must stay on the read-only path.
- REVIEW.md kind 11: an observer still looking for a child process after the component moved
  in-process. Doctor's view of the adapter and shim is exactly that kind of code; a change near it
  needs `tests/doctor_test.py`, not this walk alone.
