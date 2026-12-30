#!/bin/sh
# Builds the orchivio command line tool for all platforms into a directory:
# scripts/build-cli.sh <version> <directory>
set -eu
version=${1#v} out=$2
mkdir -p "$out"
for platform in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do
	os=${platform%/*} arch=${platform#*/}
	tmp=$(mktemp -d)
	CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags="-s -w -X main.version=$version" -o "$tmp/orchivio" ./cmd/orchivio
	tar -czf "$out/orchivio_${version}_${os}_${arch}.tar.gz" -C "$tmp" orchivio
	rm -r "$tmp"
done
cd "$out"
if command -v sha256sum >/dev/null; then sha256sum -- *.tar.gz; else shasum -a 256 -- *.tar.gz; fi >checksums.txt
