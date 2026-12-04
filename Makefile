GO ?= go
GOCACHE ?= $(CURDIR)/.cache/go-build
GOMODCACHE ?= $(CURDIR)/.cache/go-mod
export GOCACHE
export GOMODCACHE

.PHONY: build test vet fmt run up down

build:
	$(GO) build -trimpath -ldflags="-s -w" -o .cache/repoherder ./cmd/repoherder

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

fmt:
	$(GO) fmt ./...

run:
	REPOHERDER_DATA=$(CURDIR)/data $(GO) run ./cmd/repoherder

up:
	docker compose up -d --build

down:
	docker compose down
