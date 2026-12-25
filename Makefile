# Makefile for mt. `make help` lists the targets.
#
# Any variable can be overridden on the command line, for example
# `make run CONFIG=~/.mt.yaml` or `make test GO=/path/to/go`.

BINDIR  := bin
BINARY  := $(BINDIR)/mt
EXAMPLE := config.example.yaml
GO     ?= go
# The configuration file `make run` serves. Empty means whatever mt itself
# defaults to, which is ~/.mt.yaml.
CONFIG ?=

.DEFAULT_GOAL := build
.PHONY: help build run test fmt check vet fmt-check clean

help: ## List the targets
	@awk 'BEGIN { FS = ":.*##" } /^[a-zA-Z_-]+:.*##/ { printf "  %-11s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

build: ## Build bin/mt, and put a copy of the example configuration beside it
	mkdir -p $(BINDIR)
	$(GO) build -o $(BINARY) .
	cp $(EXAMPLE) $(BINDIR)/

run: build ## Build, then serve CONFIG; without it mt reads ~/.mt.yaml
	$(BINARY) $(if $(CONFIG),--config $(CONFIG))

# The race detector needs cgo, and a Go installation may have it off by
# default, so it is forced on for this target whatever the environment says.
test: export CGO_ENABLED = 1
test: ## Run every test with the race detector; about 90 seconds
	$(GO) test -race -count=1 ./...

fmt: ## Format the source
	$(GO) fmt ./...

check: vet fmt-check ## Vet the source, then fail on anything unformatted

vet:
	$(GO) vet ./...

fmt-check:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "not gofmt-clean:"; echo "$$out"; exit 1; fi

# Only what `make build` created goes, so a configuration of your own that
# you keep in bin/ survives; the directory itself goes once nothing is left.
clean: ## Remove what `make build` put in bin/
	rm -f $(BINARY) $(BINDIR)/$(EXAMPLE)
	@rmdir $(BINDIR) 2>/dev/null || true
