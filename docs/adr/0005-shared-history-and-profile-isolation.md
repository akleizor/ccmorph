# ADR 0005: Credentials and profile settings stay isolated while session history is shared under `~/.claude`

Status: accepted (2026-12-29; resolves the 2026-11-05 Promise 3 note)

## Context

`INTENT.md` Promise 3 originally stated (2026-11-04) that two terminals running
different profiles change neither each other's login, settings, nor history.
One day later (#177, #185, v0.5.2), ccmorph intentionally began symlinking each
profile's `projects/`, `paste-cache`, and `history.jsonl` into `~/.claude` so
`/resume`, prompt history, and pasted text work seamlessly across profiles and
mid-session `ccmorph hop` switches.

Leaving Promise 3 unchanged while `docs/ARCHITECTURE.md` carried an open
"Intent note" left an unresolved contract contradiction between `INTENT.md` and
shipped behavior.

## Decision

Keep the shipped boundary and align `INTENT.md` Promise 3 to state it
explicitly:

1. **Strictly per-profile (isolated):** account login / Claude secure storage,
   API keys and OAuth tokens, `.conf` files, `settings.profile.json`, generated
   `settings.json`, active session locks, and credential domains. Two
   simultaneous launches on different profiles never modify or leak into each
   other's login, credentials, or settings.
2. **Intentionally shared (under `~/.claude`):** conversation transcripts
   (`projects/`), `paste-cache`, and `history.jsonl`. Pre-existing per-profile
   history merges into `~/.claude` only when a profile is idle (never swapping
   `projects/` under a live session), using copy-and-verify (`fsync` + hash +
   `link(2)`) and locked append-only deduplication for `history.jsonl` so
   concurrent launches never lose or corrupt records.
3. **Private opt-in:** profiles with `private=1` remain isolated in a throwaway
   view deleted on exit and never share or hop conversations.

## Enforcement

- `tests/profile_directory_test.py`
  (`test_two_simultaneous_launches_keep_credentials_and_settings_isolated`)
  runs two overlapping launches on distinct profiles and asserts strict
  isolation of credentials, `CLAUDE_CONFIG_DIR`, and `settings.json`.
- `tests/launch_env_rules_test.py`
  (`test_launch_does_not_inherit_other_backends_credentials`) pins credential
  isolation across launches.
- `tests/ccmorph_test.zsh` (`test_resume_by_id_reaches_another_profiles_session`)
  pins cross-profile session continuity.

## Consequences

- `INTENT.md` Promise 3 and `docs/ARCHITECTURE.md` now tell one consistent
  story with zero open contract conflict.
- Concurrent multi-profile usage is directly tested rather than left as an
  untested measurement gap.
