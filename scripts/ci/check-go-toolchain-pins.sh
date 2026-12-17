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

check_go_mod() {
  local mod_file="$1"
  local relative_path="$2"
  local raw_line line
  local go_count=0
  local tc_count=0
  local mod_spec mod_version tc_value tc_version

  while IFS= read -r raw_line || [[ -n "${raw_line}" ]]; do
    line="${raw_line%$'\r'}"
    line="${line%%//*}"
    line="${line#"${line%%[![:space:]]*}"}"
    line="${line%"${line##*[![:space:]]}"}"
    [[ -n "${line}" ]] || continue

    if [[ "${line}" =~ ^go([[:space:]]|$) ]]; then
      go_count=$((go_count + 1))
      if ((go_count > 1)); then
        fail "${relative_path} contains multiple 'go' directives"
      fi
      if [[ "${line}" =~ ^go[[:space:]]+(([0-9]+\.[0-9]+(\.[0-9]+)?)((alpha|beta|rc)[0-9]+)?)$ ]]; then
        mod_spec="${BASH_REMATCH[1]}"
        mod_version="${BASH_REMATCH[2]}"
        version_lte "${mod_version}" "${TOOLCHAIN_VERSION}" ||
          fail "${relative_path} requires Go ${mod_spec}, which exceeds .go-version (${TOOLCHAIN_VERSION})"
      else
        fail "${relative_path} has an invalid 'go' directive: '${line}'"
      fi
    elif [[ "${line}" =~ ^toolchain([[:space:]]|$) ]]; then
      tc_count=$((tc_count + 1))
      if ((tc_count > 1)); then
        fail "${relative_path} contains multiple 'toolchain' directives"
      fi
      if [[ "${line}" =~ ^toolchain[[:space:]]+([^[:space:]]+)$ ]]; then
        tc_value="${BASH_REMATCH[1]}"
        if [[ "${tc_value}" == "default" ]]; then
          continue
        fi
        if [[ "${tc_value}" =~ ^go([0-9]+\.[0-9]+(\.[0-9]+)?)((alpha|beta|rc)[0-9]+)?(-[^[:space:]]+)?$ ]]; then
          tc_version="${BASH_REMATCH[1]}"
          version_lte "${tc_version}" "${TOOLCHAIN_VERSION}" ||
            fail "${relative_path} pins toolchain ${tc_value}, which exceeds .go-version (${TOOLCHAIN_VERSION})"
        else
          fail "${relative_path} has an invalid 'toolchain' directive: '${line}'"
        fi
      else
        fail "${relative_path} has an invalid 'toolchain' directive: '${line}'"
      fi
    fi
  done <"${mod_file}"

  ((go_count == 1)) || fail "${relative_path} is missing a valid 'go X.Y[.Z]' directive"
}

for relative_path in "${MODULE_FILES[@]}"; do
  mod_file="${REPO_ROOT}/${relative_path}"
  [[ -f "${mod_file}" ]] || fail "missing ${relative_path}"
  check_go_mod "${mod_file}" "${relative_path}"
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
