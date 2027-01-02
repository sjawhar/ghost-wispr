COMMIT     := $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILD_TIME := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
# The commit of Envoy's Go library that third_party/envoy copies: its build
# stamp names it in the name of each connection on Envoy's native path.
ENVOY_COMMIT := $(shell cat third_party/envoy/COMMIT)
LDFLAGS    := -X main.Commit=$(COMMIT) -X main.BuildTime=$(BUILD_TIME) -X github.com/sjawhar/envoy/internal/buildversion.commit=$(ENVOY_COMMIT)

.PHONY: build frontend-build embed-assets backend-build clean run

build: frontend-build embed-assets backend-build

# The stamp exists only after npm ci succeeds, so a failed install is retried.
web/node_modules/.install-stamp: web/package-lock.json
	npm --prefix web ci
	touch $@

frontend-build: web/node_modules/.install-stamp
	npm --prefix web run build

embed-assets:
	rm -rf cmd/ghost-wispr/static
	mkdir -p cmd/ghost-wispr/static
	cp -R web/dist/. cmd/ghost-wispr/static/

backend-build:
	go build -ldflags '$(LDFLAGS)' -o ghost-wispr ./cmd/ghost-wispr

clean:
	rm -rf web/dist cmd/ghost-wispr/static ghost-wispr

# Dev: build and run locally on :8081
run: build
	GHOST_WISPR_ADDR=:8081 ./ghost-wispr
