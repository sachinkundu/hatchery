GOLANGCI_LINT_VERSION := 2.15.0

.PHONY: help fmt fmt-check lint vet build test test-compile tidy-check check

help:
	@echo "Available targets:"
	@echo "  make check        Run all code quality checks (style, lint, complexity, build, tests, go.mod)"
	@echo "  make fmt          Format Go code and organize imports"
	@echo "  make fmt-check    Verify Go code formatting and import ordering"
	@echo "  make lint         Run golangci-lint (lint + complexity) for linux and darwin"
	@echo "  make vet          Run go vet for linux and darwin"
	@echo "  make build        Compile all packages for linux and darwin"
	@echo "  make test         Run unit tests with race detector and coverage, plus cross-OS test compilation"
	@echo "  make tidy-check   Verify go.mod and go.sum are tidy"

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

test-compile:
	GOOS=linux go test -exec=true -run='^$$' ./...
	GOOS=darwin go test -exec=true -run='^$$' ./...

test: test-compile
	go test -race -cover ./...

tidy-check:
	go mod tidy -diff

check: fmt-check lint vet build test tidy-check
