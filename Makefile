SHELL := /usr/bin/env bash
BIN := bin
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X github.com/ssk2/node-health/internal/stub.Version=$(VERSION)
CHART := deploy/helm/node-health
CLUSTER ?= node-health

.PHONY: all build test lint fmt sync-policy helm-lint k3d-up k3d-down clean

all: lint test build

## build: compile every binary under cmd/ into bin/
build:
	go build -ldflags "$(LDFLAGS)" -o $(BIN)/ ./cmd/...

## test: run all tests (no network or GPUs needed)
test:
	go test ./...

## lint: gofmt and go vet, plus golangci-lint and helm lint when installed
lint:
	@unformatted="$$(gofmt -l .)"; if [ -n "$$unformatted" ]; then \
		echo "gofmt needed on:"; echo "$$unformatted"; exit 1; fi
	go vet ./...
	@if command -v golangci-lint >/dev/null; then golangci-lint run ./...; \
		else echo "golangci-lint not installed; skipped"; fi
	@if command -v helm >/dev/null; then helm lint $(CHART); \
		else echo "helm not installed; skipped chart lint"; fi

## fmt: format all Go code
fmt:
	gofmt -w .

## sync-policy: copy the seed policy rules into the Helm chart
sync-policy:
	cp pkg/policy/rules/*.yaml $(CHART)/files/policy/

## k3d-up: create the local 1-server, 4-agent cluster
k3d-up:
	CLUSTER=$(CLUSTER) hack/k3d-up.sh

## k3d-down: delete the local cluster and its registry
k3d-down:
	k3d cluster delete $(CLUSTER)

clean:
	rm -rf $(BIN)
