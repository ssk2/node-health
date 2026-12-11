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

# The component preflight suite (preflight-rs/) is Rust. It is built and tested
# in the Rust image, so no local toolchain is needed; keep the version in step
# with the Dockerfile.
RUST_IMAGE ?= rust:1.100-alpine
CARGO_RUN := docker run --rm -v $(CURDIR)/preflight-rs:/src -w /src -e CARGO_HOME=/src/target/cargo-home $(RUST_IMAGE)
COMPONENT_BIN := preflight-rs/target/release/node-component-preflight
# The GPU stressors load the NVIDIA driver at run time, which needs a glibc
# build of the same crate (the static musl one has no dynamic loader). Its
# kernels are PTX generated once with nvcc from the CUDA toolkit image.
RUST_GNU_IMAGE ?= rust:1.100-bookworm
CARGO_RUN_GNU := docker run --rm -v $(CURDIR)/preflight-rs:/src -w /src -e CARGO_HOME=/src/target/cargo-home $(RUST_GNU_IMAGE)
COMPONENT_GPU_BIN := preflight-rs/target/gnu/release/node-component-preflight
CUDA_IMAGE ?= nvidia/cuda:12.2.2-devel-ubuntu22.04
COMPONENT_IMAGE ?= component-preflight

.PHONY: all build test lint fmt sync-policy helm-lint k3d-up k3d-down clean image image-push render deploy undeploy demo dash rs-test rs-build component-integration rs-build-gpu rs-ptx rs-test-known-answers component-image

all: lint test build

## build: compile every Go binary under cmd/ into bin/ (the Rust binary: make rs-build)
build:
	go build -ldflags "$(LDFLAGS)" -o $(BIN)/ ./cmd/...

## test: run all Go tests (no network, GPUs, Rust or Docker needed)
# The Rust crate is not tested here: that is `make rs-test`, which needs
# Docker. The adapter test that runs the real binary skips unless it finds
# one; `make component-integration` runs it.
test:
	go test ./...

## rs-test: cargo fmt --check, clippy and tests of preflight-rs, in Docker
rs-test:
	$(CARGO_RUN) sh -c 'rustup component add rustfmt clippy >/dev/null 2>&1 && cargo fmt --check && cargo clippy --locked --all-targets -- -D warnings && cargo test --locked'

## rs-build: build the static (musl) node-component-preflight for Linux, in Docker
rs-build:
	$(CARGO_RUN) cargo build --locked --release
	@ls -l $(COMPONENT_BIN)

## rs-build-gpu: build the glibc node-component-preflight, which can load the NVIDIA driver, in Docker
rs-build-gpu:
	$(CARGO_RUN_GNU) cargo build --locked --release --target-dir target/gnu
	@ls -l $(COMPONENT_GPU_BIN)

## rs-ptx: regenerate the GPU kernels' PTX (kernels/stress.ptx) from stress.cu with nvcc, in Docker
# --fmad=false keeps the float results bit-exact against the CPU reference;
# sm_75 is the oldest GPU the PTX is for (the driver compiles it for the GPU
# it finds). Commit stress.cu and stress.ptx together.
rs-ptx:
	docker run --rm -v $(CURDIR)/preflight-rs/kernels:/k -w /k $(CUDA_IMAGE) \
		nvcc -ptx --fmad=false -O3 -arch=sm_75 -o stress.ptx stress.cu

## rs-test-known-answers: recompute the GPU known answers on the CPU and compare (minutes), in Docker
rs-test-known-answers:
	$(CARGO_RUN) cargo test --locked --release --lib known_answer -- --include-ignored

## component-image: build the component preflight image for GPU nodes (glibc build, no NVIDIA libraries)
component-image:
	docker build --target component-preflight -t $(COMPONENT_IMAGE):$(TAG) .

## component-integration: run the Go adapter against the real Rust binary, in Docker
component-integration: rs-build
	docker run --rm -v $(CURDIR):/src -w /src -e NODE_HEALTH_COMPONENT_PREFLIGHT=/src/$(COMPONENT_BIN) \
		golang:1.27 go test -count=1 -run Integration -v ./pkg/preflight/component/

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
	@echo "Now: make dash (in another terminal), then hack/demo.sh 2, 3, 3b, 5, 4"

## dash: forward the dashboard to http://localhost:8088
dash:
	$(KUBECTL) -n $(NAMESPACE) port-forward svc/node-health-dash 8088:80

clean:
	rm -rf $(BIN) preflight-rs/target
