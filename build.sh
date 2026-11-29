#!/bin/sh
# build.sh OUT [VERSION]: fplus for each system it is released for, stamped with VERSION, their SHA256SUMS and the
# licences of what they are built from (THIRD_PARTY).
# Reproducible: the same commit, version and go.mod toolchain give the same binaries (-trimpath, no cgo, no VCS stamp).
set -eu
out=${1:?usage: build.sh OUT [VERSION]}
v=${2:-}
case $v in "") ;; *) echo "$v" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$' || { echo "build.sh: version must be vX.Y.Z, not $v" >&2; exit 1; } ;; esac
mkdir -p "$out"
for t in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do
  GOOS=${t%/*} GOARCH=${t#*/} CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="-s -w${v:+ -X exfun.app/fplus/fplus.version=$v}" -o "$out/fplus-${t%/*}-${t#*/}" ./cmd/fplus
done
(cd "$out" && shasum -a 256 fplus-* > SHA256SUMS)
cp THIRD_PARTY "$out/"
