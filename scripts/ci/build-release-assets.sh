#!/usr/bin/env bash
# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

set -euo pipefail

: "${VERSION:?VERSION must be set}"
: "${RUNNER_TEMP:?RUNNER_TEMP must be set}"

REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$REPO_ROOT"

COMMIT="$(git rev-parse HEAD)"
DATE="$(git show -s --format=%cI HEAD)"
first="$RUNNER_TEMP/tau-release-a"
second="$RUNNER_TEMP/tau-release-b"
wheel_first_dir="$RUNNER_TEMP/tau-python-wheel-a"
wheel_second_dir="$RUNNER_TEMP/tau-python-wheel-b"

SOURCE_DATE_EPOCH="$(git show -s --format=%ct HEAD)"
export SOURCE_DATE_EPOCH
python -m build --wheel --outdir "$wheel_first_dir" ./sdk/python/python
python -m build --wheel --outdir "$wheel_second_dir" ./sdk/python/python

shopt -s nullglob
wheel_first=("$wheel_first_dir"/tau-*.whl)
wheel_second=("$wheel_second_dir"/tau-*.whl)
if (( ${#wheel_first[@]} != 1 || ${#wheel_second[@]} != 1 )); then
  echo "expected exactly one Tau SDK wheel from each build" >&2
  exit 1
fi
wheel_name="$(basename "${wheel_first[0]}")"
test "$(basename "${wheel_second[0]}")" = "$wheel_name"
cmp "${wheel_first[0]}" "${wheel_second[0]}"

make -C cli release-assets \
  VERSION="$VERSION" COMMIT="$COMMIT" DATE="$DATE" RELEASE_DIR="$first" \
  PYTHON_WHEEL="${wheel_first[0]}"
make -C cli release-assets \
  VERSION="$VERSION" COMMIT="$COMMIT" DATE="$DATE" RELEASE_DIR="$second" \
  PYTHON_WHEEL="${wheel_second[0]}"

expected=(
  LICENSE
  SHA256SUMS
  install.sh
  install.ps1
  tau-darwin-amd64
  tau-darwin-arm64
  tau-gen-darwin-amd64
  tau-gen-darwin-arm64
  tau-gen-linux-amd64
  tau-gen-linux-arm64
  tau-linux-amd64
  tau-linux-arm64
  tau-windows-amd64.exe
  tau-gen-windows-amd64.exe
  "$wheel_name"
)
printf '%s\n' "${expected[@]}" | sort > "$RUNNER_TEMP/expected-assets"
find "$first" -maxdepth 1 -type f -exec basename {} \; | sort > "$RUNNER_TEMP/actual-assets"
diff -u "$RUNNER_TEMP/expected-assets" "$RUNNER_TEMP/actual-assets"

diff -u "$first/SHA256SUMS" "$second/SHA256SUMS"
(cd "$first" && shasum -a 256 --check SHA256SUMS)
while read -r _ asset; do
  cmp "$first/$asset" "$second/$asset"
  case "$asset" in
    tau-darwin-* | tau-linux-* | tau-windows-* | tau-gen-darwin-* | tau-gen-linux-* | tau-gen-windows-*)
      go version -m "$first/$asset"
      ;;
  esac
done < "$first/SHA256SUMS"

host_arch="$(go env GOHOSTARCH)"
test "$("$first/tau-linux-$host_arch" version --short)" = "$VERSION"
"$first/tau-linux-$host_arch" --help >/dev/null
"$first/tau-gen-linux-$host_arch" --help >/dev/null
