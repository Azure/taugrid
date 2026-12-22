#!/usr/bin/env bash
# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

set -euo pipefail

REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../../.." && pwd)"
readonly REPO_ROOT
readonly GODEBUG_LDFLAG="-X=runtime.godebugDefault=ms_tlsmldsacert=0"

GO_TOOLCHAIN_VERSION="$(tr -d '[:space:]' <"${REPO_ROOT}/.go-version")"
readonly GO_TOOLCHAIN_VERSION
[[ "${GO_TOOLCHAIN_VERSION}" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]
GO_TOOLCHAIN_VERSION_RE="${GO_TOOLCHAIN_VERSION//./\\.}"
readonly GO_TOOLCHAIN_VERSION_RE

readonly -a BUILD_FILES=(
  "cli/Makefile"
  "portal/Makefile"
  "controllers/tau-core/Makefile"
  "metrics/experiment-metrics-collector/Makefile"
  "monitoring/gpu-health-checker/Makefile"
  "monitoring/gpu-metrics-collector/Makefile"
  "images/tau/Dockerfile"
  "images/tau-core-controller/Dockerfile"
  "images/taugrid-portal/Dockerfile"
  "images/taugrid-metrics-collector/Dockerfile"
  "images/gpu-metrics-collector/Dockerfile"
  "images/adx-mon/Dockerfile.alerter"
  "images/adx-mon/Dockerfile.collector"
  "images/adx-mon/Dockerfile.ingestor"
  "images/adx-mon/Dockerfile.operator"
  "cli/scripts/test-install-tau.ps1"
)

readonly -a MICROSOFT_GO_PIPELINE_FILES=(
  ".ado/tau-aks-e2e.yml"
  ".ado/tau-cli-e2e.yml"
  ".ado/tau-core-e2e.yml"
  ".pipelines/taugrid-flex-nightly.yml"
  ".pipelines/taugrid-unbounded-stable-nightly.yml"
)

readonly -a SYSTEM_CRYPTO_BUILD_FILES=(
  "images/tau-core-controller/Dockerfile"
  "images/adx-mon/Dockerfile.alerter"
  "images/adx-mon/Dockerfile.collector"
  "images/adx-mon/Dockerfile.ingestor"
  "images/adx-mon/Dockerfile.operator"
)

grep -Eq "^MICROSOFT_GO_TOOLSET := go${GO_TOOLCHAIN_VERSION_RE}-[0-9]+-microsoft$" "${REPO_ROOT}/cli/Makefile"

for file in "${BUILD_FILES[@]}"; do
  grep -Fq -- "${GODEBUG_LDFLAG}" "${REPO_ROOT}/${file}"
done

for file in "${MICROSOFT_GO_PIPELINE_FILES[@]}"; do
  grep -Eq "${GO_TOOLCHAIN_VERSION_RE}-[0-9]+" "${REPO_ROOT}/${file}"
  grep -Fq "goDownloadUrl: https://aka.ms/golang/release/latest" "${REPO_ROOT}/${file}"
done

for file in "${SYSTEM_CRYPTO_BUILD_FILES[@]}"; do
  if grep -Eq "GOEXPERIMENT=(systemcrypto|nosystemcrypto)" "${REPO_ROOT}/${file}"; then
    exit 1
  fi
  if grep -Fq "MS_GO_NOSYSTEMCRYPTO=1" "${REPO_ROOT}/${file}"; then
    exit 1
  fi
done

grep -Fq "MS_GO_NOSYSTEMCRYPTO=1" "${REPO_ROOT}/images/gpu-metrics-collector/Dockerfile"
if grep -Eq "GOEXPERIMENT=(systemcrypto|nosystemcrypto|none)" "${REPO_ROOT}/images/gpu-metrics-collector/Dockerfile"; then
  exit 1
fi

PROBE_DIR="$(mktemp -d)"
readonly PROBE_DIR
trap 'rm -rf -- "${PROBE_DIR}"' EXIT

cat >"${PROBE_DIR}/go.mod" <<EOF
module example.com/taugrid-godebug-contract

go ${GO_TOOLCHAIN_VERSION%.*}
EOF

cat >"${PROBE_DIR}/main.go" <<'EOF'
package main

func main() {}
EOF

(
  cd "${PROBE_DIR}"
  GOTOOLCHAIN=local go build -ldflags "${GODEBUG_LDFLAG}" -o probe .
  go version -m probe | grep -Fq -- "${GODEBUG_LDFLAG}"
)

echo "Go runtime default contract tests passed"
