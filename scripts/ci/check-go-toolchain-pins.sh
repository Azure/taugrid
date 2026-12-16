#!/usr/bin/env bash
# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

set -euo pipefail

REPO_ROOT="${1:-$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)}"
readonly REPO_ROOT

fail() {
  echo "Go toolchain pin check failed: $*" >&2
  exit 1
}

[[ -f "${REPO_ROOT}/.go-version" ]] ||
  fail "missing ${REPO_ROOT}/.go-version"

TOOLCHAIN_VERSION="$(tr -d '[:space:]' <"${REPO_ROOT}/.go-version")"
readonly TOOLCHAIN_VERSION

[[ "${TOOLCHAIN_VERSION}" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] ||
  fail ".go-version must be a Go X.Y.Z version (got '${TOOLCHAIN_VERSION}')"

version_lte() {
  local lhs="$1"
  local rhs="$2"
  local l1 l2 l3 r1 r2 r3
  IFS=. read -r l1 l2 l3 <<<"${lhs}"
  IFS=. read -r r1 r2 r3 <<<"${rhs}"
  l3="${l3:-0}"
  r3="${r3:-0}"

  if ((10#${l1} != 10#${r1})); then
    ((10#${l1} < 10#${r1}))
    return
  fi
  if ((10#${l2} != 10#${r2})); then
    ((10#${l2} < 10#${r2}))
    return
  fi
  ((10#${l3} <= 10#${r3}))
}

readonly MODULE_FILES=(
  "cli/go.mod"
  "controllers/tau-core/go.mod"
  "core/go.mod"
  "metrics/experiment-metrics-collector/go.mod"
  "monitoring/gpu-health-checker/go.mod"
  "monitoring/gpu-metrics-collector/go.mod"
  "portal/go.mod"
  "site/go.mod"
  "tests/e2e/go.mod"
)

for relative_path in "${MODULE_FILES[@]}"; do
  mod_file="${REPO_ROOT}/${relative_path}"
  [[ -f "${mod_file}" ]] || fail "missing ${relative_path}"

  mod_line="$(grep -E '^go[[:space:]]+[0-9]+\.[0-9]+(\.[0-9]+)?[[:space:]]*$' "${mod_file}" | head -n 1 || true)"
  [[ -n "${mod_line}" ]] || fail "${relative_path} is missing a valid 'go X.Y[.Z]' directive"

  mod_version="$(awk '{print $2}' <<<"${mod_line}" | tr -d '\r')"
  version_lte "${mod_version}" "${TOOLCHAIN_VERSION}" ||
    fail "${relative_path} requires Go ${mod_version}, which exceeds .go-version (${TOOLCHAIN_VERSION})"

  tc_line="$(grep -E '^toolchain[[:space:]]+go[0-9]+\.[0-9]+(\.[0-9]+)?[[:space:]]*$' "${mod_file}" | head -n 1 || true)"
  if [[ -n "${tc_line}" ]]; then
    tc_version="$(awk '{print $2}' <<<"${tc_line}" | tr -d '\r')"
    tc_version="${tc_version#go}"
    version_lte "${tc_version}" "${TOOLCHAIN_VERSION}" ||
      fail "${relative_path} pins toolchain go${tc_version}, which exceeds .go-version (${TOOLCHAIN_VERSION})"
  fi
done

readonly TOOLCHAIN_PIN_FILES=(
  ".ado/tau-aks-e2e.yml"
  ".ado/tau-cli-e2e.yml"
  ".ado/tau-core-e2e.yml"
  ".pipelines/taugrid-flex-nightly.yml"
  ".pipelines/taugrid-unbounded-stable-nightly.yml"
  "images/adx-mon/Dockerfile.alerter"
  "images/adx-mon/Dockerfile.collector"
  "images/adx-mon/Dockerfile.ingestor"
  "images/adx-mon/Dockerfile.operator"
  "images/gpu-metrics-collector/Dockerfile"
  "images/tau-core-controller/Dockerfile"
  "images/tau/Dockerfile"
  "images/taugrid-metrics-collector/Dockerfile"
  "images/taugrid-portal/Dockerfile"
)

for relative_path in "${TOOLCHAIN_PIN_FILES[@]}"; do
  grep -Fq "${TOOLCHAIN_VERSION}" "${REPO_ROOT}/${relative_path}" ||
    fail "${relative_path} does not pin Go ${TOOLCHAIN_VERSION}"
done

grep -Fq "go-version-file: .go-version" \
  "${REPO_ROOT}/.github/workflows/taugrid-validation.yml" ||
  fail "TauGrid validation must use the repository Go toolchain"

echo "Go toolchain pins are consistent: toolchain ${TOOLCHAIN_VERSION}, all modules <= ${TOOLCHAIN_VERSION}"
