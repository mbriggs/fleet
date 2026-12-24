.PHONY: mac-app mac-install mac-test phone-app phone-walks build fmt fmt-check lint lint-go lint-js lint-sh audit test crap crap-report check install e2e

WORKTREE := $(dir $(abspath $(lastword $(MAKEFILE_LIST))))bin/worktree
SHELL_SCRIPTS := bin/crap bin/dev bin/mac-app bin/phone-app bin/phone-walks bin/pr-wait bin/test-daemon bin/verify bin/worktree.lane .claude/hooks/worktree-bash.sh .claude/hooks/worktree-env.sh .claude/hooks/worktree-sweep.sh
GO_DIRS := assets cmd internal tools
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
	golangci-lint run ./...

lint-js:
	biome lint --error-on-warnings

lint-sh:
	shellcheck $(SHELL_SCRIPTS)

lint: lint-go lint-js lint-sh

audit:
	go mod verify
	go mod tidy -diff
	@if [ "$${FLEET_OFFLINE:-0}" = "1" ]; then \
		echo "audit: skipping govulncheck (FLEET_OFFLINE=1)"; \
	else \
		govulncheck ./...; \
	fi

test:
	go test -race -count=1 ./...

crap:
	./bin/crap

crap-report:
	./bin/crap --report

check: fmt-check lint audit
	@mkdir -p target
	go test -race -count=1 -covermode=atomic -coverpkg=./... -coverprofile=target/coverage.out ./...
	./bin/crap --coverprofile target/coverage.out

# Dashboard journey tests: real `fleet daemon` per test, driven by Playwright.
e2e: build
	cd tests/e2e && npm ci --ignore-scripts --no-audit --no-fund && npx playwright install chromium && FLEET_BIN="$(CURDIR)/$(FLEET_OUT)" npx playwright test

# Native Mac app. Needs Xcode.
mac-app:
	./bin/mac-app

mac-install:
	./bin/mac-app install

phone-app:
	./bin/phone-app

mac-test: build
	FLEET_BIN="$(CURDIR)/$(FLEET_OUT)" swift test --package-path apps

phone-walks: build
	FLEET_BIN="$(CURDIR)/$(FLEET_OUT)" ./bin/phone-walks

install:
	@"$(WORKTREE)" guard --deny "make install"
	$(MAKE) build
	./$(FLEET_OUT) install
