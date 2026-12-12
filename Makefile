.PHONY: build fmt fmt-check lint lint-go lint-js lint-sh test check install e2e

WORKTREE := $(dir $(abspath $(lastword $(MAKEFILE_LIST))))bin/worktree
SHELL_SCRIPTS := bin/dev bin/pr-wait bin/verify bin/worktree.lane .claude/hooks/worktree-bash.sh .claude/hooks/worktree-env.sh .claude/hooks/worktree-sweep.sh
GO_DIRS := assets cmd internal
FLEET_OUT := target/fleet

build:
	@mkdir -p target
	go build -trimpath -o $(FLEET_OUT) ./cmd/fleet

fmt:
	gofmt -w $(GO_DIRS)

fmt-check:
	@unformatted="$$(gofmt -l $(GO_DIRS))"; \
	if [ -n "$$unformatted" ]; then \
		echo "Unformatted Go files:"; \
		printf '%s\n' "$$unformatted"; \
		exit 1; \
	fi

lint-go:
	go vet ./...

lint-js:
	biome lint --error-on-warnings

lint-sh:
	shellcheck $(SHELL_SCRIPTS)

lint: lint-go lint-js lint-sh

test:
	go test -race -count=1 ./...

check: fmt-check lint test

# Dashboard journey tests: real `fleet daemon` per test, driven by Playwright.
e2e: build
	cd tests/e2e && npm ci --ignore-scripts --no-audit --no-fund && npx playwright install chromium && FLEET_BIN="$(CURDIR)/$(FLEET_OUT)" npx playwright test

install:
	@"$(WORKTREE)" guard --deny "make install"
	$(MAKE) build
	./$(FLEET_OUT) install
