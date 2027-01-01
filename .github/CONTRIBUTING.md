# Contributing to ccmorph

## Verification

Build `bin/ccmorph` with `make build` (Go from `go.mod`) before running
suites directly. On macOS, set `CCMORPH_CODESIGN_IDENTITY` to a codesigning identity
so privacy grants survive rebuilds. `make test-harness` builds
`libexec/ccmorph-test`; `make gate`, `make test-file`, and the suites that use
it refresh it automatically in a source checkout. Run `go vet ./... && go test ./...`
when you touch `shim/` or `cmd/`. While iterating, run only the tests for what you touched
(`CCMORPH_TEST_FILTER=<name> zsh tests/ccmorph_test.zsh`,
`CCMORPH_LIB_DIR="$PWD/lib" uv run python -m pytest tests/<file>.py -q`). Run the full set
once, before you commit or open the PR, never again for the same diff:
`make test`. It runs every suite at once — they work in disjoint scratch homes
and mostly wait on process spawns, so one after another is about three minutes
while at once it is about a minute on a quiet host, and one minute is the
ceiling. Never chain the suites sequentially. One suite at a time:
`zsh tests/ccmorph_test.zsh` (shards across the cores that help; about 40 s),
`zsh tests/cli_configure_test.zsh`, or
`CCMORPH_LIB_DIR="$PWD/lib" uv run python -m pytest tests/ -q`
(parallel by default: the pytest packages ride in pyproject.toml's default test
group, and conftest.py turns xdist on once it is installed; about 35 s). These
are light and run bare.
Use isolated test homes.

## Release identity

Protected-main auto-release needs a repository Actions secret named `AUTO_RELEASE_TOKEN`: a PAT or GitHub App installation token that can push branches and tags, open and merge pull requests, and read required checks. The default `GITHUB_TOKEN` is not a fallback for opening the release pull request: PR CI it triggers waits for human approval and cannot merge unattended.

The `auto-release` workflow's "Initialize release identity" preflight runs before the cutter and stops with an actionable diagnostic when `AUTO_RELEASE_TOKEN` is missing, when Git and `gh` resolve different credentials, or when `gh` cannot read the repository with push permission. It removes checkout-persisted authorization, configures the repository-local Git credential helper from the approved identity, and cross-checks Git and `gh` without printing the credential.

Verify the repository prerequisite without cutting a release or exposing a credential:

```sh
gh auth status
scripts/ci/release-identity --check-repository --repo akleizor/ccmorph
```

This is a non-mutating read: it lists repository Actions secret names via a GET request (authenticate `gh` with permission to read Actions secrets) and reports only whether `AUTO_RELEASE_TOKEN` is configured.

## Rules

- Every patch ships with a regression test in `tests/` that fails before the
  fix; an untested change does not merge.
- `source tests/harness/ccmorph.sh && _ccm_launch -a <profile> <args>` is a stable entry
  point that other tools call. The `_ccm_launch -a` cases in
  `tests/ccmorph_test.zsh` guard it and must keep passing unchanged.

## Review

Reviewers read [REVIEW.md](../REVIEW.md) first (what a real bug looks like here).

## Commits

One pull request lands as one squashed commit on `main`, so a rollback is one
revert. Conventional style: `feat(scope): …`,
`fix(scope): …`, `docs: …`, `test(scope): …`.
