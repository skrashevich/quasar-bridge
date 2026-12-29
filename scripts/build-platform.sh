#!/bin/sh
# Build on a development machine. The target needs no Python or Go toolchain.
set -eu
umask 077
cd "$(dirname "$0")/.."
arch=${1:-arm64}
case "$arch" in
  arm64|amd64) target=linux-$arch ;;
  armv7) arch=arm; export GOARM=7; target=linux-armv7 ;;
  *) echo "usage: $0 [arm64|armv7|amd64]" >&2; exit 2 ;;
esac
out=dist/platform-$target
mkdir -p "$out"
export GOOS=linux GOARCH=$arch CGO_ENABLED=0
go build -trimpath -ldflags="-s -w" -o "$out/quasar-bridge" ./cmd/quasar-bridge
cp config.platform.example.json LICENSE NOTICE THIRD_PARTY_NOTICES "$out/"
cp docs/platform-plugins.md "$out/README.md"
printf '%s\n' "$out"
