#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Runs the checks and the tests with the libraries of tools/sdk.sh. The fixture
# library has synthetic capability records, so its run also covers the previews and
# the writes that the library of a release refuses.
set -euo pipefail
here=$(cd "$(dirname "$0")/.." && pwd)
cd "$here"
export GOWORK="$here/build/go.work" CHECKPOINT_DISABLE=1
TF_ACC_TERRAFORM_PATH=${TF_ACC_TERRAFORM_PATH:-$(command -v terraform)}
export TF_ACC_TERRAFORM_PATH
# The generator checks its own files, with the gofmt version that the SDK names.
unformatted=$(gofmt -l . | grep -v '/zz_[a-z]*\.go$' || true)
[[ -z "$unformatted" ]] || { echo "gofmt: $unformatted" >&2; exit 1; }
CGO_LDFLAGS="-L$here/build/release" go vet ./...
CGO_LDFLAGS="-L$here/build/release" go test -count=1 ./...
if [[ -e build/fixture/libbigip-control.a ]]; then
  CGO_LDFLAGS="-L$here/build/fixture" BIGIP_FIXTURE_CAPABILITY=1 go test -count=1 ./internal/provider
fi
