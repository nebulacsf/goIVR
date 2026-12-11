# goIVR — build automation.
#
# The important rule lives here: every binary is built with CGO_ENABLED=0 so it
# is statically linked. goivr needs no cgo (modernc.org/sqlite is pure Go), and a
# dynamic build silently inherits the glibc of the machine that compiled it,
# which then explodes on older hosts with:
#
#   ./goivr: /lib64/libc.so.6: version `GLIBC_2.34' not found
#
# `make verify` turns that deployment failure into a build failure by asserting
# the binary has no dynamic dependencies.

BINARY  ?= goivr
PKG     ?= ./cmd/goivr
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.0.0-dev)

# Verification tools are optional: the checks degrade gracefully when missing.
GO      ?= go
GOFLAGS ?=
# -trimpath drops absolute paths; -s -w strips the symbol and debug tables.
LDFLAGS_RELEASE := -s -w -X goivr/internal/cli.Version=$(VERSION)

.DEFAULT_GOAL := build
.PHONY: all build release test lint fmt verify clean help

all: build

## build: development binary, statically linked (the default target)
build:
	CGO_ENABLED=0 $(GO) build $(GOFLAGS) -o $(BINARY) $(PKG)
	@$(MAKE) --no-print-directory verify BINARY=$(BINARY)

## release: stripped, reproducible binary with the version stamped in
release:
	CGO_ENABLED=0 $(GO) build $(GOFLAGS) -trimpath -ldflags "$(LDFLAGS_RELEASE)" -o $(BINARY) $(PKG)
	@$(MAKE) --no-print-directory verify BINARY=$(BINARY)
	@echo "version: $$(./$(BINARY) version)"

## test: run the whole test suite (no Asterisk required)
test:
	$(GO) test $(GOFLAGS) ./...

## lint: formatting check plus go vet
lint:
	@out="$$(gofmt -l .)"; \
	if [ -n "$$out" ]; then \
		echo "gofmt found unformatted files:"; echo "$$out"; exit 1; \
	fi
	$(GO) vet ./...

## fmt: rewrite files in canonical gofmt form
fmt:
	gofmt -w .

## verify: fail unless $(BINARY) is statically linked (no glibc dependency)
verify:
	@test -f "$(BINARY)" || { echo "ERROR: $(BINARY) not found, run 'make build' first"; exit 1; }
	@if command -v file >/dev/null 2>&1; then \
		desc="$$(file -b "$(BINARY)")"; \
		echo "file: $$desc"; \
		case "$$desc" in \
			*dynamically\ linked*) \
				echo "ERROR: $(BINARY) is dynamically linked — it will require the build host's glibc."; \
				echo "       Rebuild with 'make build' (CGO_ENABLED=0)."; \
				exit 1;; \
		esac; \
	else \
		echo "warning: 'file' not available, skipping the ELF type check"; \
	fi
	@if command -v ldd >/dev/null 2>&1; then \
		out="$$(ldd "$(BINARY)" 2>&1 || true)"; \
		echo "ldd:  $$out"; \
		if printf '%s' "$$out" | grep -q '=>'; then \
			echo "ERROR: $(BINARY) depends on shared libraries (see above)."; \
			echo "       Rebuild with CGO_ENABLED=0."; \
			exit 1; \
		fi; \
	else \
		echo "warning: 'ldd' not available, skipping the dependency check"; \
	fi
	@echo "OK: $(BINARY) is statically linked — safe to copy to any Linux host with the same GOARCH."

## clean: remove build output
clean:
	rm -f $(BINARY)

deploy:
	scp ./goivr oceanocc-vicidial:/root/goivr/goivr
	scp ./goivr oceanocc-vicidial2:/root/goivr/goivr

deploy-audio:
	scp ./audios/* oceanocc-vicidial:/var/lib/asterisk/sounds
	scp ./audios/* oceanocc-vicidial2:/var/lib/asterisk/sounds

## help: list available targets
help:
	@echo "goIVR make targets:"
	@grep -E '^## ' $(MAKEFILE_LIST) | sed 's/^## /  /'
	@echo
	@echo "variables: BINARY=$(BINARY) VERSION=$(VERSION)"
