#!/bin/sh
# Roundtable. Free for personal use. Commercial use needs a paid licence: see COMMERCIAL.md.
#
# Builds the release: scripts/build.sh 0.1.0
# Makes dist/roundtable-VERSION-linux.tar.gz holding both programs, the
# installer, the service file, the docs and SHA256SUMS.
set -eu
cd "$(dirname "$0")/.."
v="${1:?give a version, such as 0.1.0}"
scripts/check-licence.sh --release
go vet ./...
go test -count=1 ./...
out="dist/roundtable-$v"
rm -rf "$out" && mkdir -p "$out"
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -ldflags "-s -w -X roundtable/internal/chat.Version=$v" -o "$out/roundtable-linux-$arch" ./cmd/roundtable
done
cp deploy/install.sh deploy/roundtable.service LICENSE COMMERCIAL.md README.md "$out/"
mkdir -p "$out/docs" && cp -r docs/connect docs/agents.md docs/security.md docs/operations.md docs/events.md "$out/docs/"
(cd "$out" && sha256sum roundtable-linux-* > SHA256SUMS)
tar -C dist -czf "dist/roundtable-$v-linux.tar.gz" "roundtable-$v"
echo "built dist/roundtable-$v-linux.tar.gz"
