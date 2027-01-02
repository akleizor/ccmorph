# rig-needs: go uv zsh curl
# rig reads this line (in the first 4096 bytes) to place `make` on a pool node with these tools; a name no node has parks the job at exit 75 instead of pinning it here.
# ccmorph — test and release.
#
# `make release` exists because a release tarball must never be built from a
# working tree. This repository's own working directory doubles as the runtime
# install for its author, so `tar` over it would package live credentials.
# `git archive` only ever sees tracked files at a named ref, which makes that
# mistake unrepresentable rather than merely discouraged.
#
# Every release's record lands on main via chore/sync-05NN; check-version's
# newest-tag guard is what notices when a sync skips.
# The guard reads ancestry, not the record: main lands squashed, so a tag cut
# off main stays off it after its sync lands, and check-version (and dist,
# through tag-on-main) stays red until a release is tagged on a commit
# origin/main contains.

SHELL := /bin/sh
VERSION := $(shell sed -n 's/^const Version = "\(.*\)"$$/\1/p' cli/version.go)
TAG := v$(VERSION)
# The one name both release guards read for main (check-version, tag-on-main).
MAIN_REF := refs/remotes/origin/main
# Release refs are read by their exact full name, never through git's revision
# lookup (#928). rev-parse, merge-base and archive try refs/heads/<name> and
# refs/remotes/<name> too, so a branch spelled like a tag (`v0.9.0`, or
# `refs/tags/v0.9.0` kept under refs/heads/) stood in for a tag that does not
# exist. `git show-ref --verify` matches only the full ref it is given, and every
# later step takes the commit id read here, never the name again.
# exact_commit REF prints the commit REF peels to, or nothing.
exact_commit = $(shell oid=$$(git show-ref --verify --hash '$(1)' 2>/dev/null) && git rev-parse -q --verify "$$oid^{commit}" 2>/dev/null)
override TAG_COMMIT := $(call exact_commit,refs/tags/$(TAG))
override MAIN_COMMIT := $(call exact_commit,$(MAIN_REF))
DIST := dist
TARBALL := $(DIST)/ccmorph-$(TAG).tar.gz

.PHONY: help build shim test-harness test test-go test-go-vet test-go-race test-go-default test-go-umask test-go-proxy test-go-session test-go-tier test-go-legacyhome test-file verify gate check gate-launch gate-configure gate-py check-psgrace check-coverage boundaries deadcode check-version tag-on-main dist release clean

help:
	@echo "ccmorph $(VERSION)"
	@echo "  make build          build bin/ccmorph and bundled driver (needs Go)"
	@echo "  make test           run every suite"
	@echo "  make test-file FILES=...  run the named python test files"
	@echo "  make verify         drive every gate feature of verify-ccmorph"
	@echo "  make boundaries     check the Go import boundaries"
	@echo "  make check-version  version, changelog and tag must agree"
	@echo "  make release        verify, then build $(TARBALL) + the stable ccmorph.tar.gz"

# Alias kept for callers (the landing gate, verify-eval) that build with `make shim`.
# It must stay phony and delegate to build, or make matches the tracked shim/
# directory as an existing target and builds nothing.
shim: build

# The compiled binaries used by the source checkout and tests.
# macOS keys privacy grants to an ad-hoc binary's hash, so each build asks again;
# a real identity (CCMORPH_CODESIGN_IDENTITY) keeps them.
# Both binaries are built and signed in a private directory on the same filesystem,
# then renamed into place only after both steps succeed, so bin/ccmorph only ever
# names a finished, signed build: a build that fails, is killed or times out
# leaves the published binary as it was, and nothing reads a half-written or
# unsigned file (#714). Same filesystem, so the rename is atomic; it also gives
# the new binary its own inode, never the bytes of a copy still running.
# A sandbox that refuses new names in the checkout — the landing gate's runner
# answers `mkdir bin/.build.<pid>`, and the same name in the checkout
# root, with "Operation not permitted" — still gets the same build: the staging
# name is tried in bin/ first, then without the leading dot, then in libexec/,
# then in the checkout root, then under ${TMPDIR} (made with mkdir -p, so
# a temp root that does not exist yet works). Every candidate is on bin/libexec's
# filesystem (device numbers compared, so a cross-filesystem `mv` — a copy, not a
# rename — is never used) and the publish is one atomic rename, never a write in
# place; when no staging name can be made, or the rename is refused, the build
# fails and the published binary is left exactly as it was. A staging name is
# reserved only by `mkdir`, which refuses any entry already at that name — a file,
# a FIFO or a directory — without opening it, so a shared ${TMPDIR} can never make
# the build write into or wait on something it did not make. Cleanup removes only
# the staging directory this run created; the caller's ${TMPDIR} is not this
# build's to remove.
# An identity this Mac no longer holds (a stale CCMORPH_CODESIGN_IDENTITY in
# the environment) is named and skipped rather than failing the build: Go's
# darwin linker already gives the binary an ad-hoc signature, and a build that
# cannot run is a worse answer than the grant-less one.
build:
	@ident="$(CCMORPH_CODESIGN_IDENTITY)"; \
	sign() { [ -z "$$ident" ] && return 0; \
	if [ "$$(command -v codesign)" = /usr/bin/codesign ] && \
	   ! security find-identity -v -p codesigning 2>/dev/null | grep -qF "$$ident"; then \
	  echo "build: no codesigning identity $$ident on this Mac; leaving the linker's ad-hoc signature" >&2; return 0; fi; \
	codesign -f -s "$$ident" -i "$${1##*/}" "$$1"; }; \
	buildit() { go build -p $(GATE_CPUS) -trimpath -ldflags "-X main.version=$(VERSION)" -o "$$1" "./cmd/$${1##*/}" && sign "$$1"; }; \
	dev() { stat -c %d "$$1" 2>/dev/null || stat -f %d "$$1" 2>/dev/null; }; \
	same() { [ -n "$$(dev "$$1")" ] && [ "$$(dev "$$1")" = "$$(dev bin)" ] && [ "$$(dev "$$1")" = "$$(dev libexec)" ]; }; \
	stage=; made=; \
	for d in bin/.build.$$$$ bin/build.$$$$ libexec/.build.$$$$ libexec/build.$$$$ .build.$$$$ build.$$$$ "$${TMPDIR:-/tmp}/ccmorph-build.$$$$"; do \
	  rm -rf "$$d"; \
	  if mkdir -p "$$d" 2>/dev/null && same "$$d"; then made="$$d"; stage="$$d/ccmorph"; break; fi; \
	  rm -rf "$$d"; \
	done; \
	if [ -z "$$stage" ]; then \
	  echo "build: no staging name on bin/libexec's filesystem can be made; bin/ccmorph is untouched" >&2; exit 1; \
	fi; \
	driver="$$made/ccmorph-driver-agy"; \
	buildit "$$driver" && buildit "$$stage" && \
	  mv -f "$$driver" libexec/ccmorph-driver-agy && mv -f "$$stage" bin/ccmorph; \
	rc=$$?; rm -f "$$stage"; if [ -n "$$made" ]; then rm -rf "$$made"; fi; exit $$rc

# Test-only commands never enter build or the release tarball. Build privately
# beside the destination, then publish the finished binary by atomic rename.
# `make gate` builds it once, serially, in its build-check phase and passes
# GATE_HARNESS_READY=1 to the suite sub-makes, so the suites reuse that binary
# instead of starting an unbounded build alongside the budgeted workers.
ifeq ($(GATE_HARNESS_READY),)
test-harness:
	@stage=$$(mktemp -d libexec/.test-harness.XXXXXX) || exit 1; \
	trap 'rm -rf "$$stage"' EXIT; trap 'exit 1' HUP INT TERM; \
	go build -p $(GATE_CPUS) -tags ccmorph_test_harness -trimpath -ldflags "-X main.version=$(VERSION)" \
	  -o "$$stage/ccmorph-test" ./cmd/ccmorph && \
	  { cmp -s "$$stage/ccmorph-test" libexec/ccmorph-test 2>/dev/null || \
	    mv -f "$$stage/ccmorph-test" libexec/ccmorph-test; }
else
test-harness:
	@:
endif

test: gate

# The Hive repo contract's fast pre-push check: this repo's whole gate is the fast check (~1 minute at once on a quiet host).
check: gate

# The suite runs a second time under umask 077, which catches mode-vs-umask
# fixture tests by name: os.WriteFile filters the mode it asks for through the
# host umask, so a test that writes 0644 and asserts it is born 0600 on a 077
# host. -count=1 keeps the cached 022 result from answering for it (#704).
# Env is a tool too, so the suite runs once more under NO_PROXY='*', the
# hostile shell of every machine that carries proxy exemptions: a test whose
# subject routes by env must not quietly assert what a scrubbed shell produced
# (#774, REVIEW.md). -count=1 for the same reason as above.
# And once more under the env a live ccmorph session itself carries, so a test
# that reads the session's ANTHROPIC_BASE_URL or https_proxy fails on the dev
# machine that runs it from inside a session, not only on that machine (#973).
# `make gate` runs gate-py and test-go at the same time, and each test-go pass
# spawns a Go test/compile pool. scripts/ci/gate-budget is the single budget:
# it splits host cores between pytest-xdist and Go when the two overlap, then
# splits the Go share across the six variants so `variants x (workers - 1 + -p)`
# never exceeds it. Build checks run first inside that Go share so their go run
# builds never overlap the suites. CCMORPH_GATE_CPUS overrides detection (dry
# runs and tests).
GATE_BUDGET := scripts/ci/gate-budget
GATE_CPUS ?= $(shell $(GATE_BUDGET) --cpus)
GATE_PY_WORKERS ?= $(shell $(GATE_BUDGET) --mode gate --cpus-count $(GATE_CPUS) --get py)
# gate-py standalone gets the whole host; gate passes its pytest share as TEST_PY_WORKERS.
TEST_PY_WORKERS ?= $(GATE_CPUS)
GATE_GO_BUDGET ?= $(shell $(GATE_BUDGET) --mode gate --cpus-count $(GATE_CPUS) --get go)
# test-go standalone gets the whole host; gate passes its Go share as TEST_GO_BUDGET.
TEST_GO_BUDGET ?= $(GATE_CPUS)
GATE_GO_VARIANTS ?= $(shell $(GATE_BUDGET) --budget $(TEST_GO_BUDGET) --get variants)
GATE_GO_WORKERS ?= $(shell $(GATE_BUDGET) --budget $(TEST_GO_BUDGET) --get workers)
GATE_GO_P ?= $(shell $(GATE_BUDGET) --budget $(TEST_GO_BUDGET) --get p)
GATE_ZSH_WORKERS ?= $(shell $(GATE_BUDGET) --mode gate --cpus-count $(GATE_CPUS) --get zsh)
# `make gate` never schedules more workers than host cores. The build
# and check phase is serial (-j1): build, test-harness, check-psgrace,
# boundaries, deadcode, check-coverage and gate-configure. The suites then
# overlap only as far as the budget leaves room: gate-py and test-go always;
# gate-launch joins them when the host has cores for its shards on top (>= 3),
# otherwise it runs in a serial -j1 phase after them.
ifeq ($(shell [ "$(GATE_CPUS)" -ge 3 ] && echo 1 || echo 0),1)
GATE_PARALLEL_TARGETS := gate-launch gate-py test-go
GATE_SERIAL_TARGETS :=
else ifeq ($(shell [ "$(GATE_CPUS)" -ge 2 ] && echo 1 || echo 0),1)
GATE_PARALLEL_TARGETS := gate-py test-go
GATE_SERIAL_TARGETS := gate-launch
else
GATE_PARALLEL_TARGETS := gate-py
GATE_SERIAL_TARGETS := test-go gate-launch
endif

# The six passes are independent processes with their own scratch dirs, so they run at once
# (`make -j`): vet once, build once to warm the cache, then every pass in parallel. Each pass
# buffers its output and prints it whole when it ends, so logs never interleave; a red pass
# prints its own message and exits non-zero, and make reports the first failure.
GOTEST_RUN = out=$$(mktemp); ( $(1) ) >"$$out" 2>&1; rc=$$?; cat "$$out"; rm -f "$$out"
test-go: test-go-vet
	@$(MAKE) --no-print-directory -j$(GATE_GO_VARIANTS) GATE_GO_WORKERS=$(GATE_GO_WORKERS) GATE_GO_P=$(GATE_GO_P) test-go-default test-go-umask test-go-proxy test-go-session test-go-tier test-go-legacyhome

# Run the race detector across all Go packages independently of the gate fan-out and in CI.
# RACE_SHARD=idx/total splits the same suite across CI VMs (see scripts/ci/test-go-race);
# the default 1/1 runs the whole suite on one host.
RACE_SHARD ?= 1/1
test-go-race:
	@$(call GOTEST_RUN,CCMORPH_RACE_SHARD=$(RACE_SHARD) CCMORPH_GO_WORKERS=$(GATE_GO_WORKERS) CCMORPH_GO_P=$(GATE_GO_P) python3 scripts/ci/test-go-race); [ $$rc -eq 0 ] || exit $$rc

test-go-vet:
	@unformatted=$$(gofmt -l .); if [ -n "$$unformatted" ]; then echo "these files are not gofmt-clean:"; printf '%s\n' "$$unformatted"; printf '%s\n' "$$unformatted" | xargs gofmt -d; exit 1; fi
	go vet -p $(TEST_GO_BUDGET) ./...
	go build -p $(TEST_GO_BUDGET) ./...
	go vet -p $(TEST_GO_BUDGET) -tags ccmorph_test_harness ./...
	go build -p $(TEST_GO_BUDGET) -tags ccmorph_test_harness ./...

test-go-default:
	@$(call GOTEST_RUN,CCMORPH_GO_WORKERS=$(GATE_GO_WORKERS) CCMORPH_GO_P=$(GATE_GO_P) scripts/ci/test-go-variant && { [ -n "$${CCMORPH_GO_JOB_SHARD:-}" ] && [ "$${CCMORPH_GO_JOB_SHARD}" != cli ] || go test -p $(GATE_GO_P) -tags ccmorph_test_harness -count=1 ./cli; }); [ $$rc -eq 0 ] || exit $$rc

test-go-umask:
	@$(call GOTEST_RUN,umask 077 && CCMORPH_GO_WORKERS=$(GATE_GO_WORKERS) CCMORPH_GO_P=$(GATE_GO_P) scripts/ci/test-go-variant -count=1); [ $$rc -eq 0 ] || exit $$rc

test-go-proxy:
	@$(call GOTEST_RUN,NO_PROXY='*' no_proxy='*' CCMORPH_GO_WORKERS=$(GATE_GO_WORKERS) CCMORPH_GO_P=$(GATE_GO_P) scripts/ci/test-go-variant -count=1); [ $$rc -eq 0 ] || { echo "red under a hostile proxy env (NO_PROXY='*'): env is a tool too — a test that reads the operator's proxy env is the same failure as a test that sees the operator's bridge binary; fix it with t.Setenv in the test, not by scrubbing this line (#774, REVIEW.md)"; exit 1; }

test-go-session:
	@$(call GOTEST_RUN,ANTHROPIC_BASE_URL=http://127.0.0.1:1 https_proxy=http://127.0.0.1:1 CCMORPH_GO_WORKERS=$(GATE_GO_WORKERS) CCMORPH_GO_P=$(GATE_GO_P) scripts/ci/test-go-variant -count=1); [ $$rc -eq 0 ] || { echo "red under a hostile session env (ANTHROPIC_BASE_URL, https_proxy): env is a tool too — a test that reads the operator's session env is the same failure as a test that sees the operator's bridge binary; fix it with t.Setenv in the test, not by scrubbing this line (#973)"; exit 1; }

test-go-tier:
	@$(call GOTEST_RUN,ANTHROPIC_DEFAULT_HAIKU_MODEL=claude-haiku-5-5 ANTHROPIC_DEFAULT_SONNET_MODEL=claude-sonnet-5-5 ANTHROPIC_DEFAULT_OPUS_MODEL=claude-opus-5-5 CCMORPH_GO_WORKERS=$(GATE_GO_WORKERS) CCMORPH_GO_P=$(GATE_GO_P) scripts/ci/test-go-variant -count=1); [ $$rc -eq 0 ] || { echo "red under the tier env a live ccmorph session carries (ANTHROPIC_DEFAULT_HAIKU/SONNET/OPUS_MODEL): env is a tool too — the launcher exports these for every session, so every package's tests run on the machine that carries them; fix it by pinning with t.Setenv every tier env the subject reads and by paying a stub's first exec in the test, not by scrubbing this line (#1146, #1155, REVIEW.md)"; exit 1; }

# And once more with a hostile HOME: an outer HOME whose ~/.claude-profiles is
# an existing link pointing elsewhere. The refusal there is production
# behavior and right for the real home; the constraint a fixture must keep is
# to never read the operator's home before its own assertions, so the link
# here is synthetic and this pass must hold on every host. The hostile HOME
# belongs to the test process, never to the Go build: HOME-relative caches
# and settings answer for the compiler on every host, so the cli test binary
# is compiled first and handed to the runner prebuilt, and only its runs see
# the synthetic home — and the synthetic home travels alone: the toolchain's
# own HOME-relative answers, resolved from the real home beside the compile,
# are handed to the runner as answers, so a test that runs the Go tool builds
# on the operator's caches instead of resolving them again under the fake
# home. secureDirs is the CLI's door, so the pass runs the cli suite.
test-go-legacyhome:
	@$(call GOTEST_RUN,bins="$$(mktemp -d)" && home="$$(mktemp -d)" && go test -c -p $(GATE_GO_P) -ldflags="-s -w" ./cli -o "$$bins/cli.test" && mkdir "$$home/foreign" && ln -s foreign "$$home/.claude-profiles" && gomodcache="$$(go env GOMODCACHE)" && gocache="$$(go env GOCACHE)" && gopath="$$(go env GOPATH)" && goproxy="$$(go env GOPROXY)" && goflags="$$(go env GOFLAGS)" && goenv="$$(go env GOENV)" && CCMORPH_GO_PREBUILT_DIR="$$bins" HOME="$$home" GOMODCACHE="$$gomodcache" GOCACHE="$$gocache" GOPATH="$$gopath" GOPROXY="$$goproxy" GOFLAGS="$$goflags" GOENV="$$goenv" CCMORPH_GO_JOB_SHARD=cli CCMORPH_GO_WORKERS=$(GATE_GO_WORKERS) CCMORPH_GO_P=$(GATE_GO_P) scripts/ci/test-go-variant -count=1; rc=$$?; rm -rf "$$bins" "$$home"; exit $$rc); [ $$rc -eq 0 ] || { echo "red under a legacy ~/.claude-profiles link in the outer HOME (#2138): env is a tool too — a fixture that reads the operator's home is the same failure as a test that reads the operator's bridge binary; fix it with t.Setenv in the test, or let the CLI harness's private home answer, not by scrubbing this line"; exit 1; }

# The Hive's gate on every landing, and what `make test` runs. Build checks run
# first, sequentially inside the Go share so their go run builds never overlap
# the suites. The suites then overlap: each works in its own scratch homes and
# mostly waits on process spawns, so one after another is 185 s but about a
# minute at once on a quiet host. Never chain the suites. `build` and
# `check-psgrace` are not prerequisites: as independent prerequisites a top-level
# `make -j gate` would run both Go compiles at once, doubling the host's workers.
# They run in the serial sub-make below so the whole build-check phase stays
# within one host-core share.
gate:
	@$(MAKE) --no-print-directory -j1 GATE_CPUS=$(GATE_CPUS) GATE_GO_BUDGET=$(GATE_GO_BUDGET) build check-psgrace test-harness boundaries deadcode check-coverage gate-configure
	@$(MAKE) -j6 GATE_CPUS=$(GATE_CPUS) TEST_PY_WORKERS=$(GATE_PY_WORKERS) GATE_PY_WORKERS=$(GATE_PY_WORKERS) TEST_GO_BUDGET=$(GATE_GO_BUDGET) GATE_ZSH_WORKERS=$(GATE_ZSH_WORKERS) GATE_HARNESS_READY=1 $(GATE_PARALLEL_TARGETS)
ifeq ($(GATE_SERIAL_TARGETS),)
else
	@$(MAKE) --no-print-directory -j1 GATE_CPUS=$(GATE_CPUS) GATE_ZSH_WORKERS=$(GATE_ZSH_WORKERS) GATE_HARNESS_READY=1 $(GATE_SERIAL_TARGETS)
endif

gate-launch: test-harness
	@CCMORPH_TEST_JOBS=$(GATE_ZSH_WORKERS) zsh tests/ccmorph_test.zsh

gate-configure: test-harness
	@zsh tests/cli_configure_test.zsh

gate-py: test-harness
	@CCMORPH_LIB_DIR="$$PWD/lib" CCMORPH_PYTEST_WORKERS=$(TEST_PY_WORKERS) uv run python -m pytest tests/ -q

# The named python test files only, with gate-py's runner: test-guard runs a change's own tests through this.
test-file: test-harness
	@CCMORPH_LIB_DIR="$$PWD/lib" uv run python -m pytest -q $(FILES)

# The real CLI, feature by feature, in disposable homes (.agents/skills/verify-ccmorph): every gate feature.
# Evidence lands in .verify/<UTC stamp>/.
verify: build
	@.agents/skills/verify-ccmorph/bin/verify-ccmorph all

# Import boundaries (.go-arch-lint.yml, docs/ARCHITECTURE.md "Import boundaries"): a package imports only
# the tiers below it, and nothing below the gateway tier imports quirks or adapter. A violation prints the
# component and the import. The tool is pinned and run by version, so the module's go.mod gains nothing.
GO_ARCH_LINT := github.com/fe3dback/go-arch-lint@v1.19.3
GO_ARCH_LINT_CMD ?= go run -p $(GATE_GO_BUDGET) $(GO_ARCH_LINT)
boundaries:
	@$(GO_ARCH_LINT_CMD) check || { echo "ERROR: an import crosses a boundary in .go-arch-lint.yml. Fix: import from the tier below, or move the code; see docs/ARCHITECTURE.md \"Import boundaries\"."; exit 1; }

# Dead-code gate (#1351): check test binaries and production entry points separately
# so references from tests do not hide unused production functions. Pin the tool
# by version, matching GO_ARCH_LINT, so go.mod gains no tool dependency.
DEADCODE := golang.org/x/tools/cmd/deadcode@v0.54.0
DEADCODE_CMD ?= go run -p $(GATE_GO_BUDGET) $(DEADCODE)
deadcode:
	@out=$$($(DEADCODE_CMD) -test ./...); rc=$$?; \
	out2=$$($(DEADCODE_CMD) ./cmd/...); rc2=$$?; \
	if [ $$rc -ne 0 ] || [ $$rc2 -ne 0 ] || [ -n "$$out" ] || [ -n "$$out2" ]; then \
		[ -n "$$out" ] && printf 'With test entry points:\n%s\n' "$$out"; \
		[ -n "$$out2" ] && printf 'With production entry points:\n%s\n' "$$out2"; \
		echo "ERROR: deadcode reported findings or failed; see diagnostics above."; \
		exit 1; \
	fi

# Only the body of psOutput owns the ps spawn and pipe grace (#1064/#1072).
# The Go parser guard in util/psgrace_guard_test.go sees function scope: a
# file-wide exemption also let callers in util/hop.go bypass the shared read.
check-psgrace:
	@go test -p $(GATE_CPUS) ./util/ -run '^TestPsGrace' -count=1 || { printf '%s\n' 'ERROR (#1072): ps grace guard failed; see the finding above. Fix: call psOutput and use its graced result to make only the consumer’s own decision.'; exit 1; }

# Per-package Go unit statement coverage floor (80% across every non-testdata
# package). The runner fans out shard processes and a bounded go test; --workers
# caps their combined concurrency at this host's core count so the coverage
# phase never exceeds it. Standalone `make check-coverage` reads the same default.
check-coverage:
	@python3 scripts/ci/check-coverage --floor 80 --workers $(GATE_CPUS)

# Three places state the version and nothing checked they agree: the assignment
# the binary reports, the changelog a reader trusts, and the tag a package
# manager resolves. A release that disagrees with itself is how v1.5.1 came to
# have a changelog entry and no tag, invisible to anything resolving by tag.
# "Newest entry" is a fact about content, not about line numbers: the live
# Unreleased block sits above every release heading and grows with every
# landing, so the gate skips the first heading only when it is exactly
# `## Unreleased`; the next one must be TAG's. The
# `head -20` window this replaced held zero slack once v0.5.13 landed, and the
# next Unreleased bullet would have blocked `make release` (#610).
#
# The tag main carries is not the newest release: a skipped sync leaves
# `cli.Version` behind and every check above agrees with itself (#928).
# Resolve the newest v* tag in version order and pass only when that tag's
# commit is reachable from origin/main. Main carrying the tag's version and its
# `## vX` section is not enough: main lands squashed, so a release record
# (chore/sync-05NN) can carry the section while the release commit stays off
# main. There is no fallback to HEAD when origin/main is missing; the guard
# refuses and names the fetch.
check-version:
	@test -n "$(VERSION)" || { echo "no Version const in cli/version.go"; exit 1; }
	@grep -q '^## $(TAG) ' CHANGELOG.md || { \
	  echo "CHANGELOG.md has no '## $(TAG)' section"; exit 1; }
	@awk '/^## /{ if (!n++ && $$0 == "## Unreleased") next; print; exit }' CHANGELOG.md | \
	  grep -q '^## $(TAG) ' || { \
	  echo "'## $(TAG)' is not the newest CHANGELOG entry"; exit 1; }
	@test -n "$(TAG_COMMIT)" || { \
	  echo "tag $(TAG) does not exist — create it before releasing:"; \
	  echo "  git tag $(TAG)"; exit 1; }
	@test -n "$(MAIN_COMMIT)" || { \
	  echo "origin/main does not resolve — fetch it first:"; \
	  echo "  git fetch origin main --tags"; exit 1; }
	@set -- $$(git for-each-ref --sort=-v:refname --count=1 --format='%(objectname) %(refname)' 'refs/tags/v*'); \
	newest=$${2#refs/tags/}; \
	commit=$$(git rev-parse -q --verify "$$1^{commit}" 2>/dev/null); \
	if [ -n "$$newest" ] && ! { [ -n "$$commit" ] && git merge-base --is-ancestor "$$commit" "$(MAIN_COMMIT)"; }; then \
	  n=$${newest#v}; \
	  echo "tag $$newest is not on main — record the release:"; \
	  if [ "$$n" = "$(VERSION)" ] && grep -q "^## $$newest " CHANGELOG.md; then \
	    echo "  main records $$newest's version and changelog, but not its commit"; \
	    echo "  (main lands squashed, so a tag cut off main never joins it): cut the"; \
	    echo "  next release from a commit on origin/main; never move a shipped tag"; \
	  else \
	    echo "  land $$newest's version and CHANGELOG section on main via"; \
	    echo "  chore/sync-$$(echo $$n | tr -d .), then cut the next release from origin/main"; \
	  fi; \
	  exit 1; \
	fi
	@echo "version $(VERSION): source, changelog and tag agree"

# Built from the TAG, never from the working tree — see the note at the top.
# TWO tarballs, one archive: the tag-named file, and a byte-identical copy under
# the stable name ccmorph.tar.gz.
# Split out of `release` because its own `test` prerequisite would recurse into
# the suite that tests this step.
# The tarball also carries one bin/ccmorph and libexec/ccmorph-driver-agy per
# platform, built from the same tag export (never the working tree), so a user's
# install needs no Go.
PLATFORMS := darwin/arm64 darwin/amd64 linux/arm64 linux/amd64
STAGE := $(DIST)/stage/ccmorph-$(TAG)

# dist archives only a tag origin/main contains (#928): a tag off main ships a
# tree main never carried, which is how `make dist` on main kept packaging
# v0.5.13. This checks TAG, not the newest release, so a deliberate rebuild of
# an older tag on main stays possible. It reads TAG_COMMIT and MAIN_COMMIT,
# resolved once by exact ref above, and dist archives TAG_COMMIT itself: a
# branch spelled like the tag never satisfies the check or the archive.
tag-on-main:
	@test -n "$(TAG_COMMIT)" || { echo "tag $(TAG) does not exist"; exit 1; }
	@test -n "$(MAIN_COMMIT)" || { \
	  echo "origin/main does not resolve — fetch it first:"; \
	  echo "  git fetch origin main --tags"; exit 1; }
	@git merge-base --is-ancestor "$(TAG_COMMIT)" "$(MAIN_COMMIT)" || { \
	  echo "tag $(TAG) is not on main — make dist archives only a tag origin/main contains"; exit 1; }

dist: tag-on-main
	@rm -rf $(DIST)/stage && mkdir -p $(STAGE)
	git archive --format=tar "$(TAG_COMMIT)" | tar -x -C $(STAGE)
	@pids=""; fail=0; for p in $(PLATFORMS); do \
	  os=$${p%/*}; arch=$${p#*/}; \
	  (cd $(STAGE) && \
	    CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "-X main.version=$(VERSION)" \
	      -o bin/ccmorph-$$os-$$arch ./cmd/ccmorph && \
	    CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "-X main.version=$(VERSION)" \
	      -o libexec/ccmorph-driver-agy-$$os-$$arch ./cmd/ccmorph-driver-agy) \
	    > $(DIST)/build-$$os-$$arch.log 2>&1 & \
	  pids="$$pids $$!"; \
	done; \
	for pid in $$pids; do wait $$pid || fail=1; done; \
	if [ $$fail -ne 0 ]; then cat $(DIST)/build-*.log; exit 1; fi; \
	rm -f $(DIST)/build-*.log
	tar -czf $(TARBALL) -C $(DIST)/stage ccmorph-$(TAG)
	@rm -rf $(DIST)/stage
	cp $(TARBALL) $(DIST)/ccmorph.tar.gz
	@cd $(DIST) && shasum -a 256 ccmorph-$(TAG).tar.gz > ccmorph-$(TAG).tar.gz.sha256
	@echo
	@echo "$(TARBALL)"
	@echo "$(DIST)/ccmorph.tar.gz"
	@cat $(TARBALL).sha256
	@echo
	@echo "Verify the archive carries no untracked state:"
	@echo "  tar tzf $(TARBALL) | grep -E '\\.conf$$|^.*/(active|local\\.sh|model-registry)$$' && echo LEAK || echo clean"

release: check-version test dist

clean:
	rm -rf $(DIST)

