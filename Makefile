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
	@awk -F ':.*## ' '/^[a-z-]+:.*## / {printf "  %-14s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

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

# DIST_OS=linux only builds the files of Linux.
DIST_OS ?=

.PHONY: dist
dist: ## Build the files of a release for all the platforms, in dist/
	./packaging/dist.sh "$(VERSION)" $(DIST_OS)

.PHONY: image
image: ## Build the Docker images, such as bealerted:dev
	VERSION=$(VERSION) docker buildx bake --load

.PHONY: chart
chart: ## Build the Helm chart, in dist/
	helm package charts/bealerted --version $(PACKAGE_VERSION) --app-version $(PACKAGE_VERSION) --destination dist

.PHONY: test-chart
test-chart: ## Test the chart in Kubernetes, needs "make image", kind, kubectl and helm
	./test/helm/run.sh

# In four processes: most of the tests wait more than they compute.
.PHONY: test
test: ## Run the tests with the race detector
	go test -race -shuffle=on -count=1 -timeout 20m -exec "$(CURDIR)/test/parallel.sh" ./...

.PHONY: test-databases
test-databases: ## Test ba-incident on real databases, needs Docker
	./test/databases/run.sh

# One target for each file, such as test-ui-dashboard: "make -j2 test-ui" runs two at a time.
UI_TESTS := $(patsubst test/ui/%.mjs,test-ui-%,$(filter-out %/browser.mjs,$(wildcard test/ui/*.mjs)))

.PHONY: test-ui $(UI_TESTS)
test-ui: $(UI_TESTS) ## Test the interfaces in a browser, needs Node.js and Firefox
$(UI_TESTS): test-ui-%: build
	node --experimental-websocket --no-warnings test/ui/$*.mjs $(BIN_DIR)$(if $(filter run,$*),/$(BINARY))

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

ACTIONLINT  := github.com/rhysd/actionlint/cmd/actionlint@v1.7.12
GOVULNCHECK := golang.org/x/vuln/cmd/govulncheck@v1.9.0

.PHONY: lint-scripts
lint-scripts: ## Check the scripts and the workflows, needs shellcheck
	shellcheck -x -P SCRIPTDIR packaging/*.sh test/*.sh test/*/run.sh internal/tool/completion/*.bash
	go run $(ACTIONLINT)

.PHONY: vulncheck
vulncheck: ## Look for known vulnerabilities in the dependencies
	go mod verify
	go run $(GOVULNCHECK) ./...

.PHONY: check
check: fmt-check tidy-check vet test build ## Run all checks
