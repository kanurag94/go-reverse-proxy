GO ?= go

.PHONY: build test race vet lint fmt-check

build:
	$(GO) build -o bin/proxy ./cmd/proxy

test:
	$(GO) test -timeout 2m ./...

race:
	$(GO) test -race -timeout 2m ./...

vet:
	$(GO) vet ./...

lint:
	$(GO) run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./...

fmt-check:
	@out="$$(gofmt -l .)"; \
	if [ -n "$$out" ]; then echo "gofmt needed on:"; echo "$$out"; exit 1; fi
