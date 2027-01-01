# syntax=docker/dockerfile:1
# Two images from one build: --target cli, and the server as the default.
# Cross-compiles on the build platform; no emulation needed for multi-arch.
FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm AS build
ARG TARGETOS TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
COPY contract/go.mod contract/go.sum ./contract/
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w -X main.version=$VERSION" -o /out/ ./cmd/orchivio-server ./cmd/orchivio

# CI systems start their own shell in the image, so it has one, runs as root
# and has no entrypoint.
FROM alpine:3.24 AS cli
COPY --from=build /out/orchivio /usr/local/bin/
CMD ["orchivio", "--help"]

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/orchivio-server /orchivio-server
ENTRYPOINT ["/orchivio-server"]
