# One image with every binary under cmd/. Each workload picks its binary with
# `command:`; the preflight and node-action Jobs do the same.
#
# The build stage runs on the build machine's own architecture and
# cross-compiles, so `docker build --platform linux/amd64` on an arm64 laptop
# does not run the Go toolchain under emulation.
FROM --platform=$BUILDPLATFORM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
      -ldflags "-s -w -X github.com/ssk2/node-health/internal/stub.Version=${VERSION}" \
      -o /out/ ./cmd/...

# The component preflight suite (preflight-rs/) is Rust. On Alpine the host
# target is musl, so the binary is static and runs in the distroless image.
# Keep the version in step with RUST_IMAGE in the Makefile.
FROM rust:1.100-alpine AS rust-build
WORKDIR /src
COPY preflight-rs/ ./
RUN cargo build --locked --release \
    && ! (readelf -ldW target/release/node-component-preflight | grep -Eq 'INTERP|NEEDED')

# The same crate built against glibc. The GPU stressors load the NVIDIA
# driver's libcuda.so.1 and libnvidia-ml.so.1 at run time, and a static musl
# binary has no dynamic loader to do that with. This binary runs every check;
# the static one above runs the host checks and reports the GPU ones
# unavailable.
FROM rust:1.100-bookworm AS rust-build-gpu
WORKDIR /src
COPY preflight-rs/ ./
RUN cargo build --locked --release \
    && readelf -ldW target/release/node-component-preflight | grep -q INTERP

# The component preflight image for GPU nodes: `docker build --target
# component-preflight` (make component-image). glibc and libgcc, and nothing
# from NVIDIA: the driver libraries come from the node, mounted by the
# container runtime or the GKE device plugin.
FROM gcr.io/distroless/cc-debian12 AS component-preflight
COPY --from=rust-build-gpu /src/target/release/node-component-preflight /usr/local/bin/
ENV PATH=/usr/local/bin
ENTRYPOINT ["/usr/local/bin/node-component-preflight"]

# The node-health image. It stays the last stage, so a plain `docker build`
# gives it.
FROM gcr.io/distroless/static-debian12
COPY --from=build /out/ /usr/local/bin/
COPY --from=rust-build /src/target/release/node-component-preflight /usr/local/bin/
ENV PATH=/usr/local/bin
