# Test suite runtime and profiling

This page documents how to run, parallelize, and profile ccmorph's test suites using
only commands tracked in this repository.

## Running the suites

Run the full verification gate in parallel:

```sh
make test
```

`make test` runs `make gate`, which builds `ccmorph-core` and `ccmorph-driver-agy` once,
checks `TestPsGraceIsDecidedOnlyInPsOutput`, and then runs the independent suites concurrently in disjoint
scratch homes (`boundaries`, `deadcode`, `check-coverage`, `gate-launch`,
`gate-install`, `gate-configure`, `gate-py`, `test-go`). CI and local checks run
`make test-go-race` separately.

Individual suites when iterating on one area:

| Target / command | Scope | Parallelism |
|---|---|---|
| `go test ./...` | Go unit & integration tests | Go package parallelism |
| `make test-go` | Go vet + 6 hostile-env passes (`default`, `umask 077`, `NO_PROXY='*'`, session env, tier env, legacy home) | 6 passes in parallel (`-j6`) |
| `make test-go-race` | Race detector for the default Go suite (`go test -race -count=1 ./...`) and CLI harness (`go test -race -tags ccmorph_test_harness -count=1 ./cli`) | Go package parallelism |
| `CCMORPH_LIB_DIR="$PWD/lib" uv run python -m pytest tests/ -q` | Black-box Python suites against built binaries | `pytest-xdist` (`-n auto --dist worksteal`, configured in `tests/conftest.py`) |
| `zsh tests/ccmorph_test.zsh` | End-to-end launch and CLI zsh suite | Sharded across cores (`scripts/ci/shard-tests`) |
| `zsh tests/install_test.zsh` | Installer suite in isolated scratch `$HOME` | 8 shards (`CCMORPH_INSTALL_JOBS=1` for serial) |
| `zsh tests/cli_configure_test.zsh` | Interactive configure flow | Single runner |
| `make boundaries` | Go import-tier linter (`.go-arch-lint.yml`) | Single pass |
| `make deadcode` | Unreachable functions in test binaries (`deadcode -test ./...`) and production entry points (`deadcode ./cmd/...`) | Two passes |

## Reproducible profiling commands

To inspect where wall time goes on your machine without external instrumentation:

1. **Slowest Python tests (top 25):**

   ```sh
   CCMORPH_LIB_DIR="$PWD/lib" uv run python -m pytest tests/ -q --durations=25
   ```

2. **Per-package Go test timings:**

   ```sh
   go test -v ./... | grep -E '^(ok|--- PASS:.* \([1-9])'
   ```

3. **Full gate wall time:**

   ```sh
   /usr/bin/time -p make test
   ```

## Why wall time varies across hosts

Most black-box tests in `tests/` spawn real `ccmorph-core`, `zsh`, and `git` processes in
isolated temporary homes. Under heavy host CPU contention, process-spawn overhead scales
sharply even when per-process CPU time stays constant. Compare changes using either
quiet-host back-to-back runs on the same checkout or per-test `--durations` output rather
than absolute wall time across unrelated loads.

## Historical note

An earlier measurement pass (2026-10-20) profiled the Python suite under host contention
and established that running suites in parallel via `make gate` cuts wall clock from ~3 min
sequential to ~1 min on a quiet host, and that `pytest-xdist` must ride in
`pyproject.toml`'s default `test` group so bare `uv run python -m pytest tests/` stays
parallel (pinned by `tests/repo_layout_test.py`).
