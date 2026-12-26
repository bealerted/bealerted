# The service, and the programs of the package ba-utils.
BINARY  := bealerted
UTILS   := ba-tool ba-dashboard ba-display ba-incident ba-status ba-inventory ba-action
BIN_DIR := bin
VERSION ?= $(or $(shell git describe --tags --always --dirty 2>/dev/null | sed 's/^v//'),dev)
# The one of the Go that go.mod asks for, as in the CI: the one of the system may be older.
GOFMT    = $(shell go env GOROOT)/bin/gofmt
LDFLAGS := -s -w -X main.version=$(VERSION)

.DEFAULT_GOAL := help

.PHONY: help
help: ## Show this help
	@awk -F ':.*## ' '/^[a-z-]+:.*## / {printf "  %-12s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

.PHONY: build
build: ## Build the static binaries into bin/
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN_DIR)/ $(addprefix ./cmd/,$(BINARY) $(UTILS))

.PHONY: licenses
licenses: ## Write the licenses of the dependencies into bin/
	@mkdir -p $(BIN_DIR)
	./packaging/licenses.sh $(BINARY) > $(BIN_DIR)/THIRD_PARTY_LICENSES
	./packaging/licenses.sh $(UTILS) > $(BIN_DIR)/THIRD_PARTY_LICENSES.ba-utils

# A package needs a version with numbers, which a commit without tag does not have.
PACKAGE_ARCH    ?= $(shell go env GOARCH)
PACKAGE_VERSION ?= $(or $(shell echo '$(VERSION)' | grep -E '^v?[0-9]+\.[0-9]+\.[0-9]+' | sed 's/^v//'),0.0.0-dev)
NFPM            := github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.49.2

.PHONY: package
package: ## Build the Debian and RPM packages of bin/, in dist/
	@mkdir -p dist
	@for name in bealerted ba-utils; do for format in deb rpm; do \
		PACKAGE_ARCH=$(PACKAGE_ARCH) PACKAGE_VERSION=$(PACKAGE_VERSION) GOOS= GOARCH= GOARM= \
			go run $(NFPM) package -f packaging/$$name.yaml -p $$format -t dist/ || exit 1; \
	done; done

.PHONY: image
image: ## Build the Docker images bealerted:dev, ba-dashboard:dev, ba-display:dev, ba-incident:dev, ba-status:dev, ba-inventory:dev and ba-action:dev
	docker build -t bealerted:dev --build-arg VERSION=$(VERSION) .
	docker build -t ba-dashboard:dev --target ba-dashboard --build-arg VERSION=$(VERSION) .
	docker build -t ba-display:dev --target ba-display --build-arg VERSION=$(VERSION) .
	docker build -t ba-incident:dev --target ba-incident --build-arg VERSION=$(VERSION) .
	docker build -t ba-status:dev --target ba-status --build-arg VERSION=$(VERSION) .
	docker build -t ba-inventory:dev --target ba-inventory --build-arg VERSION=$(VERSION) .
	docker build -t ba-action:dev --target ba-action --build-arg VERSION=$(VERSION) .

.PHONY: test
test: ## Run the tests with the race detector
	go test -race -shuffle=on -timeout 20m ./...

.PHONY: test-ui
test-ui: build ## Test the interfaces in a browser, needs Node.js and Firefox
	node --experimental-websocket --no-warnings test/ui/run.mjs $(BIN_DIR)/$(BINARY)
	node --experimental-websocket --no-warnings test/ui/dashboard.mjs $(BIN_DIR)
	node --experimental-websocket --no-warnings test/ui/display.mjs $(BIN_DIR)
	node --experimental-websocket --no-warnings test/ui/incident.mjs $(BIN_DIR)
	node --experimental-websocket --no-warnings test/ui/status.mjs $(BIN_DIR)
	node --experimental-websocket --no-warnings test/ui/inventory.mjs $(BIN_DIR)
	node --experimental-websocket --no-warnings test/ui/action.mjs $(BIN_DIR)

.PHONY: cover
cover: ## Measure test coverage
	go test -coverpkg=./... -coverprofile=coverage.out ./test/...
	go tool cover -func=coverage.out

.PHONY: vet
vet: ## Run go vet
	go vet ./...

.PHONY: fmt
fmt: ## Format the code
	$(GOFMT) -w cmd internal test

.PHONY: fmt-check
fmt-check: ## Check formatting without changing files
	@files="$$($(GOFMT) -l cmd internal test)" || exit 1; \
	if [ -n "$$files" ]; then echo "Not formatted (run make fmt):"; echo "$$files"; exit 1; fi

.PHONY: tidy-check
tidy-check: ## Check that go.mod and go.sum are tidy
	go mod tidy -diff

.PHONY: check
check: fmt-check tidy-check vet test build ## Run all checks
