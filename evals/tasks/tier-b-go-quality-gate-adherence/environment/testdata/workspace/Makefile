.PHONY: fmt-check lint vet test tidy-check check

fmt-check:
	golangci-lint fmt --diff ./...

lint:
	golangci-lint run ./...

vet:
	go vet ./...

test:
	CGO_ENABLED=1 go test -race ./...

tidy-check:
	go mod tidy -diff

check: fmt-check lint vet test tidy-check
