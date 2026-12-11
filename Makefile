SHELL := /usr/bin/env bash
BIN := bin
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X github.com/ssk2/node-health/internal/stub.Version=$(VERSION)
CHART := deploy/helm/node-health
CLUSTER ?= node-health

IMAGE ?= node-health
TAG ?= dev
REGISTRY_PORT ?= 5111
NAMESPACE ?= node-health
KUBECTL := kubectl --context k3d-$(CLUSTER)
# Use helm if it is installed, otherwise the helm container image.
HELM := $(shell command -v helm 2>/dev/null || echo "docker run --rm -v $(CURDIR)/deploy/helm:/charts alpine/helm:3.16.4")
CHART_REF := $(if $(shell command -v helm 2>/dev/null),$(CHART),/charts/node-health)

.PHONY: all build test lint fmt sync-policy helm-lint k3d-up k3d-down clean image image-push render deploy undeploy demo dash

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
	$(HELM) lint $(CHART_REF)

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

## image: build the one image that holds every binary
image:
	docker build --build-arg VERSION=$(VERSION) -t $(IMAGE):$(TAG) .

## image-push: push the image to the k3d registry
image-push: image
	docker tag $(IMAGE):$(TAG) localhost:$(REGISTRY_PORT)/$(IMAGE):$(TAG)
	docker push localhost:$(REGISTRY_PORT)/$(IMAGE):$(TAG)

## render: print the manifests the k3d install applies
render:
	@$(HELM) template node-health $(CHART_REF) --namespace $(NAMESPACE) -f $(CHART_REF)/values-k3d.yaml \
		--set image.registry=$(CLUSTER)-registry:5000 --set image.name=$(IMAGE) --set image.tag=$(TAG)

## deploy: install or update the stack in the k3d cluster
deploy: image-push
	$(KUBECTL) create namespace $(NAMESPACE) --dry-run=client -o yaml | $(KUBECTL) apply -f -
	$(KUBECTL) -n $(NAMESPACE) delete job node-health-migrate --ignore-not-found
	$(MAKE) -s render | $(KUBECTL) apply -n $(NAMESPACE) -f -
	$(KUBECTL) -n $(NAMESPACE) wait --for=condition=complete --timeout=180s job/node-health-migrate
	@# Pick up the new image. The emulator is left alone: restarting it loses the database.
	$(KUBECTL) -n $(NAMESPACE) rollout restart daemonset/node-monitor deployment/node-health-controller deployment/node-health-dash deployment/csp-mock

## undeploy: remove the stack from the k3d cluster
undeploy:
	$(KUBECTL) delete namespace $(NAMESPACE) --ignore-not-found

## demo: fresh k3d cluster with the stack deployed and every node tested
demo: k3d-down k3d-up deploy
	go build -o bin/nhctl ./cmd/nhctl
	hack/demo.sh 1
	@echo "Now: make dash (in another terminal), then hack/demo.sh 2, 3, 3b, 4"

## dash: forward the dashboard to http://localhost:8088
dash:
	$(KUBECTL) -n $(NAMESPACE) port-forward svc/node-health-dash 8088:80

clean:
	rm -rf $(BIN)
