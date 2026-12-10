#!/usr/bin/env bash
# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

set -euo pipefail

REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../../.." && pwd)"
TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/build-release-assets-test.XXXXXX")"
trap 'rm -rf "$TEST_ROOT"' EXIT

mkdir -p "$TEST_ROOT/source/scripts/ci" "$TEST_ROOT/bin"
cp "$REPO_ROOT/scripts/ci/build-release-assets.sh" "$TEST_ROOT/source/scripts/ci/"

cat > "$TEST_ROOT/bin/git" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
case "$*" in
  "rev-parse HEAD") printf '%040d\n' 1 ;;
  "show -s --format=%cI HEAD") echo "2026-01-01T00:00:00Z" ;;
  "show -s --format=%ct HEAD") echo 1767225600 ;;
  *) echo "unexpected git command: $*" >&2; exit 64 ;;
esac
EOF

cat > "$TEST_ROOT/bin/python" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
test "$1 $2 $3 $4" = "-m build --wheel --outdir"
mkdir -p "$5"
content=wheel
if [[ "$TEST_MODE" == wheel-mismatch && "$5" == *-b ]]; then
  content=different-wheel
fi
printf '%s\n' "$content" > "$5/tau-0.1.3-py3-none-any.whl"
EOF

cat > "$TEST_ROOT/bin/make" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
out=""
wheel=""
for arg in "$@"; do
  case "$arg" in
    RELEASE_DIR=*) out="${arg#*=}" ;;
    PYTHON_WHEEL=*) wheel="${arg#*=}" ;;
  esac
done
test -n "$out"
mkdir -p "$out"
for binary in tau tau-gen; do
  for target in darwin-amd64 darwin-arm64 linux-amd64 linux-arm64 windows-amd64.exe; do
    cat > "$out/$binary-$target" <<'BINARY'
#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  version) echo "${NATIVE_VERSION:-$VERSION}" ;;
  --help) ;;
  *) exit 64 ;;
esac
BINARY
    chmod +x "$out/$binary-$target"
  done
done
cp "$wheel" "$out/"
for file in LICENSE install.sh install.ps1; do
  printf '%s\n' "$file" > "$out/$file"
done
(cd "$out" && shasum -a 256 tau-* install.sh install.ps1 LICENSE > SHA256SUMS)
case "$TEST_MODE" in
  binary-mismatch)
    if [[ "$out" == *-b ]]; then
      printf 'different binary\n' > "$out/tau-linux-amd64"
    fi
    ;;
  checksum-mismatch)
    sed 's/^[0-9a-f]/x/' "$out/SHA256SUMS" > "$out/invalid-checksums"
    mv "$out/invalid-checksums" "$out/SHA256SUMS"
    ;;
  unexpected-asset)
    touch "$out/unexpected-asset"
    ;;
esac
EOF

cat > "$TEST_ROOT/bin/go" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
case "$1 $2" in
  "env GOHOSTARCH") echo amd64 ;;
  "version -m") test -s "$3" ;;
  *) echo "unexpected go command: $*" >&2; exit 64 ;;
esac
EOF
chmod +x "$TEST_ROOT/bin/"*

run_case() {
  local mode="$1"
  mkdir -p "$TEST_ROOT/$mode"
  PATH="$TEST_ROOT/bin:$PATH" VERSION=v1.2.3 TEST_MODE="$mode" \
    RUNNER_TEMP="$TEST_ROOT/$mode" NATIVE_VERSION="${2:-v1.2.3}" \
    bash "$TEST_ROOT/source/scripts/ci/build-release-assets.sh" \
    > "$TEST_ROOT/$mode.log" 2>&1
}

run_case valid
for mode in wheel-mismatch binary-mismatch checksum-mismatch unexpected-asset bad-native-version; do
  native_version=v1.2.3
  if [[ "$mode" == bad-native-version ]]; then
    native_version=v9.9.9
  fi
  if run_case "$mode" "$native_version"; then
    echo "shared release build accepted $mode" >&2
    exit 1
  fi
done
grep -Fq "differ" "$TEST_ROOT/wheel-mismatch.log"
grep -Fq "differ" "$TEST_ROOT/binary-mismatch.log"
grep -Fq "shasum:" "$TEST_ROOT/checksum-mismatch.log"
grep -Fq "unexpected-asset" "$TEST_ROOT/unexpected-asset.log"

echo "Shared release asset build tests passed"
