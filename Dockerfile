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

FROM gcr.io/distroless/static-debian12
COPY --from=build /out/ /usr/local/bin/
ENV PATH=/usr/local/bin
