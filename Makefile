GOLANGCI_LINT_VERSION := 2.15.0

.PHONY: help fmt fmt-check lint vet build build-ui test test-compile tidy-check security eval-check shellcheck check

help:
	@echo "Available targets:"
	@echo "  make check        Run all code quality checks (style, lint, complexity, build, tests, go.mod)"
	@echo "  make fmt          Format Go code and organize imports"
	@echo "  make fmt-check    Verify Go code formatting and import ordering"
	@echo "  make lint         Run golangci-lint (lint, complexity, gosec) for linux and darwin"
	@echo "  make vet          Run go vet for linux and darwin"
	@echo "  make build        Compile all packages for linux and darwin"
	@echo "  make build-ui     Compile the Factory Cockpit UI binary (./cmd/hatchery-ui)"
	@echo "  make test         Run unit tests with race detector and coverage, plus cross-OS test compilation"
	@echo "  make tidy-check   Verify go.mod and go.sum are tidy"
	@echo "  make security     Run govulncheck, gitleaks, and trivy fs (when installed) for local CI parity"
	@echo "  make eval-check   Run ruff and pytest (>=85% coverage) on evals/ when uv is installed"
	@echo "  make shellcheck   Run shellcheck (-S warning) on checked-in shell scripts when installed"

fmt:
	golangci-lint fmt ./...

fmt-check:
	golangci-lint fmt --diff ./...

lint:
	GOOS=linux golangci-lint run ./...
	GOOS=darwin golangci-lint run ./...

vet:
	GOOS=linux go vet ./...
	GOOS=darwin go vet ./...

build:
	GOOS=linux go build ./...
	GOOS=darwin go build ./...

build-ui:
	go build ./cmd/hatchery-ui

test-compile:
	GOOS=linux go test -exec=true -run='^$$' ./...
	GOOS=darwin go test -exec=true -run='^$$' ./...

test: test-compile
	go test -race -cover ./...

tidy-check:
	go mod tidy -diff

security:
	@if command -v govulncheck >/dev/null 2>&1; then govulncheck ./...; else go run golang.org/x/vuln/cmd/govulncheck@latest ./...; fi
	@if command -v gitleaks >/dev/null 2>&1; then gitleaks git --verbose .; else echo "gitleaks not found; skipping local secret scan (runs in Forgejo CI)"; fi
	@if command -v trivy >/dev/null 2>&1; then trivy fs --scanners vuln,misconfig,secret --severity HIGH,CRITICAL --exit-code 1 .; else echo "trivy not found; skipping local trivy fs scan (runs in Forgejo CI)"; fi

eval-check:
	@if command -v uv >/dev/null 2>&1; then \
		cd evals && uv run ruff check . && uv run pytest --cov=hatchery_evals --cov-fail-under=85; \
	elif [ -x "$$HOME/.local/bin/uv" ]; then \
		cd evals && "$$HOME/.local/bin/uv" run ruff check . && "$$HOME/.local/bin/uv" run pytest --cov=hatchery_evals --cov-fail-under=85; \
	else \
		echo "uv not found; skipping eval-check"; \
	fi

shellcheck:
	@if command -v shellcheck >/dev/null 2>&1; then \
		if git rev-parse --is-inside-work-tree >/dev/null 2>&1; then \
			git ls-files '*.sh' | while IFS= read -r f; do if [ -f "$$f" ]; then printf '%s\0' "$$f"; fi; done | xargs -0 shellcheck -S warning; \
		else \
			shellcheck -S warning deploy/*.sh; \
		fi; \
	else \
		echo "shellcheck not found; skipping local shell script lint (runs in Forgejo CI; install via 'brew install shellcheck' or 'apt-get install shellcheck')"; \
	fi

check: fmt-check lint vet build test tidy-check eval-check shellcheck
