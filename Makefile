.PHONY: build test lint check install e2e

build:
	cargo build --release

test:
	cargo test

lint:
	cargo clippy --all-targets -- -D warnings

check: lint test

# Dashboard journey tests: real `fleet daemon` per test, driven by Playwright.
e2e:
	cargo build
	cd tests/e2e && npm ci --no-audit --no-fund && npx playwright install chromium && npx playwright test

install: build
	./target/release/fleet install
