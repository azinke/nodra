GO ?= go

.PHONY: build test

build:
	$(GO) build -o nod ./cmd/nod

test:
	$(GO) test -race -timeout 3m ./...
	cd examples/external && $(GO) test -race -timeout 3m ./...
