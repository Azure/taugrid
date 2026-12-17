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

assert_fails() {
  local dir="$1"
  local expected_msg="$2"
  local desc="$3"
  local output
  if output="$(bash "${SCRIPT}" "${dir}" 2>&1)"; then
    echo "expected failure (${desc}), but script succeeded" >&2
    exit 1
  fi
  if [[ "${output}" != *"${expected_msg}"* ]]; then
    echo "expected failure output for '${desc}' to contain '${expected_msg}', got: ${output}" >&2
    exit 1
  fi
}

# 1. Real repository passes.
bash "${SCRIPT}" "${REPO_ROOT}" >/dev/null

# 2. Mixed module versions <= .go-version pass (including 2-part, trailing comments, custom suffixes, and toolchain default).
fx="${TMP_DIR}/mixed-ok"
make_fixture "${fx}" "1.27.5" "1.27.2"
printf 'module example.com/test\n\ngo 1.27.4\ntoolchain default\n' >"${fx}/monitoring/gpu-health-checker/go.mod"
printf 'module example.com/test\n\ngo 1.27.5 // matches repo toolchain\ntoolchain go1.27.5 // compiler selection\n' >"${fx}/cli/go.mod"
printf 'module example.com/test\n\ngo 1.27\ntoolchain go1.27.5-custom\n' >"${fx}/site/go.mod"
printf 'module example.com/test\n\ngo 1.27.4\ntoolchain default // use local toolchain\n' >"${fx}/portal/go.mod"
printf 'module example.com/test\n\ngo 1.27.4\n// toolchain go1.27.6\n' >"${fx}/core/go.mod"
bash "${SCRIPT}" "${fx}" >/dev/null

# 3. Module go directive exceeding .go-version fails.
fx="${TMP_DIR}/mod-too-high"
make_fixture "${fx}" "1.27.5" "1.27.2"
printf 'module example.com/test\n\ngo 1.27.6\n' >"${fx}/monitoring/gpu-health-checker/go.mod"
assert_fails "${fx}" "requires Go 1.27.6, which exceeds .go-version (1.27.5)" \
  "module go version exceeds .go-version"

# 4. Module go directive with trailing comment exceeding .go-version fails.
fx="${TMP_DIR}/mod-too-high-comment"
make_fixture "${fx}" "1.27.5" "1.27.2"
printf 'module example.com/test\n\ngo 1.27.6 // trailing comment\n' >"${fx}/monitoring/gpu-health-checker/go.mod"
assert_fails "${fx}" "requires Go 1.27.6, which exceeds .go-version (1.27.5)" \
  "module go version with trailing comment exceeds .go-version"

# 5. Module toolchain directive exceeding .go-version fails.
fx="${TMP_DIR}/tc-too-high"
make_fixture "${fx}" "1.27.5" "1.27.2"
printf 'module example.com/test\n\ngo 1.27.4\ntoolchain go1.27.6\n' >"${fx}/monitoring/gpu-health-checker/go.mod"
assert_fails "${fx}" "pins toolchain go1.27.6, which exceeds .go-version (1.27.5)" \
  "module toolchain directive exceeds .go-version"

# 6. Module toolchain directive with trailing comment exceeding .go-version fails.
fx="${TMP_DIR}/tc-too-high-comment"
make_fixture "${fx}" "1.27.5" "1.27.2"
printf 'module example.com/test\n\ngo 1.27.4\ntoolchain go1.27.6 // compiler selection\n' >"${fx}/monitoring/gpu-health-checker/go.mod"
assert_fails "${fx}" "pins toolchain go1.27.6, which exceeds .go-version (1.27.5)" \
  "module toolchain directive with trailing comment exceeds .go-version"

# 7. Module toolchain directive with no-space trailing comment exceeding .go-version fails.
fx="${TMP_DIR}/tc-too-high-nospace-comment"
make_fixture "${fx}" "1.27.5" "1.27.2"
printf 'module example.com/test\n\ngo 1.27.4\ntoolchain go1.27.6//compiler selection\n' >"${fx}/monitoring/gpu-health-checker/go.mod"
assert_fails "${fx}" "pins toolchain go1.27.6, which exceeds .go-version (1.27.5)" \
  "module toolchain directive with no-space trailing comment exceeds .go-version"

# 8. Module toolchain directive with custom suffix exceeding .go-version fails.
fx="${TMP_DIR}/tc-too-high-suffix"
make_fixture "${fx}" "1.27.5" "1.27.2"
printf 'module example.com/test\n\ngo 1.27.4\ntoolchain go1.27.6-custom\n' >"${fx}/monitoring/gpu-health-checker/go.mod"
assert_fails "${fx}" "pins toolchain go1.27.6-custom, which exceeds .go-version (1.27.5)" \
  "module toolchain directive with custom suffix exceeds .go-version"

# 9. Module toolchain directive with custom suffix and trailing comment exceeding .go-version fails.
fx="${TMP_DIR}/tc-too-high-suffix-comment"
make_fixture "${fx}" "1.27.5" "1.27.2"
printf 'module example.com/test\n\ngo 1.27.4\ntoolchain go1.27.6-custom // compiler selection\n' >"${fx}/monitoring/gpu-health-checker/go.mod"
assert_fails "${fx}" "pins toolchain go1.27.6-custom, which exceeds .go-version (1.27.5)" \
  "module toolchain directive with custom suffix and comment exceeds .go-version"

# 10. Invalid toolchain directives fail rather than being ignored.
fx="${TMP_DIR}/tc-invalid-name"
make_fixture "${fx}" "1.27.5" "1.27.2"
printf 'module example.com/test\n\ngo 1.27.4\ntoolchain local\n' >"${fx}/monitoring/gpu-health-checker/go.mod"
assert_fails "${fx}" "invalid 'toolchain' directive" \
  "invalid toolchain directive value"

fx="${TMP_DIR}/tc-invalid-extra-arg"
make_fixture "${fx}" "1.27.5" "1.27.2"
printf 'module example.com/test\n\ngo 1.27.4\ntoolchain go1.27.5 extra\n' >"${fx}/monitoring/gpu-health-checker/go.mod"
assert_fails "${fx}" "invalid 'toolchain' directive" \
  "toolchain directive with extra argument"

fx="${TMP_DIR}/tc-invalid-empty"
make_fixture "${fx}" "1.27.5" "1.27.2"
printf 'module example.com/test\n\ngo 1.27.4\ntoolchain\n' >"${fx}/monitoring/gpu-health-checker/go.mod"
assert_fails "${fx}" "invalid 'toolchain' directive" \
  "empty toolchain directive"

# 11. Invalid go directive fails.
fx="${TMP_DIR}/mod-invalid-extra-arg"
make_fixture "${fx}" "1.27.5" "1.27.2"
printf 'module example.com/test\n\ngo 1.27.5 extra\n' >"${fx}/monitoring/gpu-health-checker/go.mod"
assert_fails "${fx}" "invalid 'go' directive" \
  "go directive with extra argument"

# 12. Drifted Dockerfile fails.
fx="${TMP_DIR}/dockerfile-drift"
make_fixture "${fx}" "1.27.5" "1.27.2"
printf 'FROM mcr.microsoft.com/oss/go/microsoft/golang:1.27.4-1-azurelinux3.0\n' >"${fx}/images/tau/Dockerfile"
assert_fails "${fx}" "images/tau/Dockerfile does not pin Go 1.27.5" \
  "Dockerfile drifts from .go-version"

echo "check-go-toolchain-pins tests passed"
