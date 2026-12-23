#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Makes the registry archive for this platform in dist/. It publishes nothing.
#
#   tools/package.sh <version>    such as 0.1.0
set -euo pipefail
here=$(cd "$(dirname "$0")/.." && pwd)
version=${1:?the version, such as 0.1.0}
[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$ ]] || { echo "$version is not a version" >&2; exit 2; }
cd "$here"
export GOWORK="$here/build/go.work" CGO_ENABLED=1 CGO_LDFLAGS="-L$here/build/release"
platform="$(go env GOOS)_$(go env GOARCH)"
name="terraform-provider-bigip-control"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
binary="$work/${name}_v$version"
go build -trimpath -ldflags '-s -w' -o "$binary" .
# The synthetic capabilities of the tests qualify writes. They must not ship.
if LC_ALL=C grep -aq 'terraform-fixture' "$binary"; then
  echo "The library has the synthetic capabilities of the tests." >&2
  exit 1
fi
cp LICENSE README.md "$work/"
mkdir -p dist
archive="$here/dist/${name}_${version}_$platform.zip"
rm -f "$archive"
(cd "$work" && zip -q -X "$archive" "$(basename "$binary")" LICENSE README.md)
cp terraform-registry-manifest.json "dist/${name}_${version}_manifest.json"
(cd dist && shasum -a 256 "${name}_${version}"_*.zip "${name}_${version}_manifest.json" > "${name}_${version}_SHA256SUMS")
ls -l "$archive"
