.PHONY: build fmt fmt-check lint lint-rust lint-js lint-sh lint-deps test crap check install e2e

WORKTREE := $(dir $(abspath $(lastword $(MAKEFILE_LIST))))bin/worktree
SHELL_SCRIPTS := bin/crap bin/dev bin/pr-wait bin/verify .claude/hooks/worktree-bash.sh .claude/hooks/worktree-env.sh .claude/hooks/worktree-sweep.sh

build:
	cargo build --release --locked

fmt:
	cargo fmt --all

fmt-check:
	cargo fmt --all -- --check

lint-rust:
	cargo clippy --locked --workspace --all-targets -- -D warnings

lint-js:
	biome lint --error-on-warnings

lint-sh:
	shellcheck $(SHELL_SCRIPTS)

lint-deps:
	cargo machete
	cargo deny --workspace --locked check --hide-inclusion-graph

lint: lint-rust lint-js lint-sh lint-deps

test:
	cargo nextest run --locked --workspace
	cargo test --locked --doc --workspace

crap:
	./bin/crap

check: fmt-check lint test

# Dashboard journey tests: real `fleet daemon` per test, driven by Playwright.
e2e:
	cargo build --locked
	cd tests/e2e && npm ci --ignore-scripts --no-audit --no-fund && npx playwright install chromium && npx playwright test

install:
	@"$(WORKTREE)" guard --deny "make install"
	$(MAKE) build
	./target/release/fleet install
