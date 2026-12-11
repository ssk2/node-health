# One image with every binary under cmd/. Each workload picks its binary with
# `command:`; the preflight and node-action Jobs do the same.
FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath \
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

FROM gcr.io/distroless/static-debian12
COPY --from=build /out/ /usr/local/bin/
COPY --from=rust-build /src/target/release/node-component-preflight /usr/local/bin/
ENV PATH=/usr/local/bin
