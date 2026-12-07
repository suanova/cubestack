IMG ?= harbor.isuanova.com/suanova/cubestack-file-service:latest
CONTAINER_TOOL ?= docker
GOLANGCI_LINT_VERSION ?= v2.13.2
# The chart fails when staticVolume.monitors is empty, so rendering needs a
# placeholder. Override with the real comma-separated monitors for a preview.
# --set-json reads the value as one JSON string, so the commas survive.
MONITORS ?= 127.0.0.1:6789

SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

.PHONY: build
build: ## Build the file service binary.
	go build -o bin/file-service ./cmd/file-service

.PHONY: test
test: ## Run unit tests.
	go test ./...

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: lint
lint: ## Run golangci-lint.
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) run

.PHONY: docker-build
docker-build: ## Build the container image.
	$(CONTAINER_TOOL) build -t $(IMG) .

.PHONY: helm-template
helm-template: ## Render the chart (override MONITORS for real monitor addresses).
	helm template cubestack-file-service helm/cubestack-file-service-chart \
		--set-json staticVolume.monitors='"$(MONITORS)"'
