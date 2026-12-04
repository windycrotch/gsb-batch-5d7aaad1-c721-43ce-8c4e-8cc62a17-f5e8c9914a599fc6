VERSION ?= $(shell head -n1 VERSION | tr -d '\r\n')
# Default runner image baked into the binary; release CI pins it to the image
# built from the same commit (IMAGE_TAG), so binary and image always match.
IMAGE      ?= ghcr.io/bigbadbyte/runbox/gha-runner
IMAGE_TAG  ?= $(VERSION)
PKG        := github.com/bigbadbyte/runbox
LDFLAGS    := -s -w -X main.version=$(VERSION) -X $(PKG)/internal/config.DefaultRunnerImage=$(IMAGE):$(IMAGE_TAG)
PKGS       := ./cmd/... ./internal/...
# Release targets: one binary per OS/arch (Go can't mix ELF and Mach-O in one file).
PLATFORMS  ?= linux/amd64 linux/arm64 darwin/arm64
# Runner image platforms (one multi-arch image).
IMAGE_PLATFORMS ?= linux/amd64,linux/arm64

.PHONY: test gate ci sizecaps cover cross build dist dist-all binaries image image-multiarch schema lint clean

test:
	go vet $(PKGS)
	GOOS=darwin GOARCH=arm64 go vet $(PKGS)
	go test -race -count=1 $(PKGS)

# Everything CI enforces (DEVELOPMENT.md §3.3): formatting, vet, race tests,
# size caps (§2.6), coverage floor (§3.2), schema up to date.
gate: test sizecaps cover
	@out=$$(gofmt -l cmd internal); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi
	go run ./cmd/runbox -print-schema | diff -q - config.schema.json

# Hard size caps; exceptions (with reasons) in sizecaps-exceptions.txt.
sizecaps:
	go run ./cmd/sizecaps -exceptions sizecaps-exceptions.txt cmd internal

# Coverage floor: total >= 80%, every package >= 80% unless coverage-floors.txt
# gives a lower floor with a reason. -race too, so CI runs the suite once for
# both (`make ci`); `make test` stays the quick run without coverage.
cover:
	@go test -race -count=1 -coverprofile=coverage.out $(PKGS) >coverage.log 2>&1 || { grep -E -B5 -A30 '^(--- FAIL|panic|FAIL)' coverage.log | head -200; exit 1; }
	go run ./cmd/covergate -profile coverage.out -floors coverage-floors.txt

# What CI runs, each check once: vet (both OS), size caps, then one race
# run of the whole suite with coverage (is also the test run).
ci:
	go vet $(PKGS)
	GOOS=darwin GOARCH=arm64 go vet $(PKGS)
	$(MAKE) sizecaps cover

# Compile-check every release platform.
cross:
	@set -e; for p in $(PLATFORMS); do \
	  echo "build $$p"; GOOS=$${p%/*} GOARCH=$${p#*/} CGO_ENABLED=0 go build -o /dev/null ./cmd/runbox; \
	done

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/runbox ./cmd/runbox

dist: test build

# bin/runbox-<version>-<os>-<arch> for every platform, after the tests.
dist-all: test binaries

# The release binaries only (CI: the tests ran in an earlier step).
binaries:
	@set -e; for p in $(PLATFORMS); do \
	  os=$${p%/*}; arch=$${p#*/}; out=bin/runbox-$(VERSION)-$$os-$$arch; \
	  echo "build $$out"; \
	  GOOS=$$os GOARCH=$$arch CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $$out ./cmd/runbox; \
	done

REVISION   ?= $(shell git rev-parse HEAD 2>/dev/null || echo unknown)
IMAGE_ARGS := --build-arg GHA_RUNNER_VERSION=$(VERSION) --build-arg GHA_RUNNER_REVISION=$(REVISION)

image:
	docker build $(IMAGE_ARGS) -f image/Dockerfile -t $(IMAGE):$(IMAGE_TAG) .

# Needs buildx with arm64 emulation (binfmt qemu-aarch64) on amd64 hosts.
image-multiarch:
	docker buildx build $(IMAGE_ARGS) --platform $(IMAGE_PLATFORMS) -f image/Dockerfile -t $(IMAGE):$(IMAGE_TAG) .

# Regenerate config.schema.json from the option table (a test fails if stale).
schema:
	go run ./cmd/runbox -print-schema > config.schema.json

lint:
	shellcheck -S warning deploy/*.sh image/*.sh examples/*.sh

clean:
	rm -rf bin
