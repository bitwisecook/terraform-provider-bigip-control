#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Builds the native library of the SDK at the revision in sdk.rev.
#
#   tools/sdk.sh fetch    clone the SDK next to this repository, and its dependencies
#   tools/sdk.sh build    build/release/libbigip-control.a, for packages and tests
#   tools/sdk.sh fixture  build/fixture/libbigip-control.a, with the synthetic
#                         capabilities of the tests. Never put it in a package.
#
# BIGIP_CONTROL_SDK is the SDK folder, if it is not ../bigip-control-rs.
# SDK_ANY_REVISION=1 permits another revision or local changes, for SDK work.
set -euo pipefail
here=$(cd "$(dirname "$0")/.." && pwd)
sdk=${BIGIP_CONTROL_SDK:-$here/../bigip-control-rs}
revision=$(<"$here/sdk.rev")

fetch() {
  [[ -e "$sdk" ]] || git clone --quiet --no-checkout https://github.com/bitwisecook/bigip-control-rs.git "$sdk"
  if [[ "$(git -C "$sdk" rev-parse HEAD)" != "$revision" || ! -e "$sdk/Cargo.toml" ]]; then
    if [[ -e "$sdk/Cargo.toml" && -n "$(git -C "$sdk" status --porcelain)" ]]; then
      echo "Keep your changes in $sdk before you change its revision." >&2
      exit 1
    fi
    git -C "$sdk" fetch --quiet origin
    git -C "$sdk" -c advice.detachedHead=false checkout --quiet --detach "$revision"
  fi
  bash "$sdk/tools/sync-bigip-conf-tree-rs.sh"
}

check() {
  [[ -z "${SDK_ANY_REVISION:-}" ]] || return 0
  if [[ "$(git -C "$sdk" rev-parse HEAD)" != "$revision" || -n "$(git -C "$sdk" status --porcelain)" ]]; then
    echo "$sdk is not a clean checkout of $revision." >&2
    exit 1
  fi
}

library() {
  check
  name=$1
  target=${CARGO_TARGET_DIR:-$here/build/target}
  (cd "$sdk" && CARGO_TARGET_DIR="$target" cargo build --locked --release -p bigip-control-c)
  mkdir -p "$here/build/$name"
  cp "$target/release/libbigip_control_c.a" "$here/build/$name/libbigip-control.a"
  workspace
  echo "$here/build/$name/libbigip-control.a"
}

# The workspace file names the SDK folder. go.mod names only the default one.
workspace() {
  go_version=$(awk '$1 == "go" {print $2}' "$here/go.mod")
  printf 'go %s\n\nuse %s\n\nreplace github.com/bitwisecook/bigip-control-rs/bindings/go => %s\n' \
    "$go_version" "$here" "$(cd "$sdk" && pwd)/bindings/go" > "$here/build/go.work"
}

case "${1:-}" in
  fetch) fetch ;;
  build) unset BIGIP_PRIVATE_CATALOGUE; library release ;;
  fixture)
    export BIGIP_PRIVATE_CATALOGUE="$here/internal/provider/testdata/private-capability"
    library fixture ;;
  *) sed -n '3,12p' "$0" >&2; exit 2 ;;
esac
