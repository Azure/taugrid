#!/usr/bin/env bash
# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

set -euo pipefail

REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../../.." && pwd)"
readonly REPO_ROOT
readonly SCRIPT="${REPO_ROOT}/scripts/ci/check-go-toolchain-pins.sh"

TMP_DIR="$(mktemp -d)"
readonly TMP_DIR
trap 'rm -rf -- "${TMP_DIR}"' EXIT

make_fixture() {
  local dir="$1"
  local toolchain="$2"
  local mod_version="$3"
  mkdir -p \
    "${dir}/.ado" \
    "${dir}/.github/workflows" \
    "${dir}/.pipelines" \
    "${dir}/cli" \
    "${dir}/controllers/tau-core" \
    "${dir}/core" \
    "${dir}/images/adx-mon" \
    "${dir}/images/gpu-metrics-collector" \
    "${dir}/images/tau-core-controller" \
    "${dir}/images/tau" \
    "${dir}/images/taugrid-metrics-collector" \
    "${dir}/images/taugrid-portal" \
    "${dir}/metrics/experiment-metrics-collector" \
    "${dir}/monitoring/gpu-health-checker" \
    "${dir}/monitoring/gpu-metrics-collector" \
    "${dir}/portal" \
    "${dir}/site" \
    "${dir}/tests/e2e"

  printf '%s\n' "${toolchain}" >"${dir}/.go-version"
  printf 'go-version-file: .go-version\n' >"${dir}/.github/workflows/taugrid-validation.yml"

  local f
  for f in \
    cli/go.mod \
    controllers/tau-core/go.mod \
    core/go.mod \
    metrics/experiment-metrics-collector/go.mod \
    monitoring/gpu-health-checker/go.mod \
    monitoring/gpu-metrics-collector/go.mod \
    portal/go.mod \
    site/go.mod \
    tests/e2e/go.mod; do
    printf 'module example.com/test\n\ngo %s\n' "${mod_version}" >"${dir}/${f}"
  done

  for f in \
    .ado/tau-aks-e2e.yml \
    .ado/tau-cli-e2e.yml \
    .ado/tau-core-e2e.yml \
    .pipelines/taugrid-flex-nightly.yml \
    .pipelines/taugrid-unbounded-stable-nightly.yml \
    images/adx-mon/Dockerfile.alerter \
    images/adx-mon/Dockerfile.collector \
    images/adx-mon/Dockerfile.ingestor \
    images/adx-mon/Dockerfile.operator \
    images/gpu-metrics-collector/Dockerfile \
    images/tau-core-controller/Dockerfile \
    images/tau/Dockerfile \
    images/taugrid-metrics-collector/Dockerfile \
    images/taugrid-portal/Dockerfile; do
    printf 'FROM mcr.microsoft.com/oss/go/microsoft/golang:%s-1-azurelinux3.0\n' "${toolchain}" >"${dir}/${f}"
  done
}

# 1. Real repository passes.
bash "${SCRIPT}" "${REPO_ROOT}" >/dev/null

# 2. Mixed module versions <= .go-version pass (including 2-part and 1.27.4 / 1.27.5).
fx="${TMP_DIR}/mixed-ok"
make_fixture "${fx}" "1.27.5" "1.27.2"
printf 'module example.com/test\n\ngo 1.27.4\n' >"${fx}/monitoring/gpu-health-checker/go.mod"
printf 'module example.com/test\n\ngo 1.27.5\n' >"${fx}/cli/go.mod"
printf 'module example.com/test\n\ngo 1.27\n' >"${fx}/site/go.mod"
bash "${SCRIPT}" "${fx}" >/dev/null

# 3. Module go directive exceeding .go-version fails.
fx="${TMP_DIR}/mod-too-high"
make_fixture "${fx}" "1.27.5" "1.27.2"
printf 'module example.com/test\n\ngo 1.27.6\n' >"${fx}/monitoring/gpu-health-checker/go.mod"
if bash "${SCRIPT}" "${fx}" >/dev/null 2>&1; then
  echo "expected failure when module go version exceeds .go-version" >&2
  exit 1
fi

# 4. Module toolchain directive exceeding .go-version fails.
fx="${TMP_DIR}/tc-too-high"
make_fixture "${fx}" "1.27.5" "1.27.2"
printf 'module example.com/test\n\ngo 1.27.4\ntoolchain go1.27.6\n' >"${fx}/monitoring/gpu-health-checker/go.mod"
if bash "${SCRIPT}" "${fx}" >/dev/null 2>&1; then
  echo "expected failure when module toolchain directive exceeds .go-version" >&2
  exit 1
fi

# 5. Drifted Dockerfile fails.
fx="${TMP_DIR}/dockerfile-drift"
make_fixture "${fx}" "1.27.5" "1.27.2"
printf 'FROM mcr.microsoft.com/oss/go/microsoft/golang:1.27.4-1-azurelinux3.0\n' >"${fx}/images/tau/Dockerfile"
if bash "${SCRIPT}" "${fx}" >/dev/null 2>&1; then
  echo "expected failure when Dockerfile drifts from .go-version" >&2
  exit 1
fi

echo "check-go-toolchain-pins tests passed"
