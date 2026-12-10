#!/usr/bin/env bash
# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
installer="$script_dir/install-tau.sh"
tmp_dir="$(mktemp -d "${TMPDIR:-/tmp}/tau-installer-test.XXXXXX")"
trap 'rm -rf "$tmp_dir"' EXIT
stamped_installer="$tmp_dir/install.sh"
sed 's/@TAU_VERSION@/v1.2.3/g' "$installer" > "$stamped_installer"
chmod 0755 "$stamped_installer"

mock_bin="$tmp_dir/bin"
release_dir="$tmp_dir/release"
mkdir -p "$mock_bin" "$release_dir"
cp "$script_dir/../../LICENSE" "$release_dir/LICENSE"

cat > "$mock_bin/uname" <<'EOF'
#!/bin/sh
case "$1" in
  -s) printf '%s\n' "$MOCK_UNAME_S" ;;
  -m) printf '%s\n' "$MOCK_UNAME_M" ;;
  *) exit 2 ;;
esac
EOF

cat > "$mock_bin/curl" <<'EOF'
#!/bin/sh
set -eu
if [ -e "$MOCK_RELEASE_DIR/network-forbidden" ]; then
  touch "$MOCK_RELEASE_DIR/network-attempted"
  exit 1
fi
output=""
url=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --output | -o)
      output="$2"
      shift 2
      ;;
    -*)
      shift
      ;;
    *)
      url="$1"
      shift
      ;;
  esac
done
test -n "$output"
test -n "$url"
cp "$MOCK_RELEASE_DIR/${url##*/}" "$output"
EOF

cat > "$mock_bin/gh" <<'EOF'
#!/bin/sh
set -eu
if [ -e "$MOCK_RELEASE_DIR/network-forbidden" ]; then
  touch "$MOCK_RELEASE_DIR/network-attempted"
  exit 1
fi
case "${1:-} ${2:-}" in
  "auth status")
    test "${MOCK_GH_AUTH:-0}" = "1"
    ;;
  "release view")
    printf '%s\n' 'v1.2.3'
    ;;
  "release download")
    shift 3
    download_dir=""
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --dir)
          download_dir="$2"
          shift 2
          ;;
        --pattern)
          test -n "$download_dir"
          cp "$MOCK_RELEASE_DIR/$2" "$download_dir/$2"
          shift 2
          ;;
        --repo)
          shift 2
          ;;
        *)
          exit 2
          ;;
      esac
    done
    ;;
  *)
    exit 2
    ;;
esac
EOF
chmod 0755 "$mock_bin/uname" "$mock_bin/curl" "$mock_bin/gh"

write_binary() {
  asset="$1"
  cat > "$release_dir/$asset" <<'EOF'
#!/bin/sh
if [ "${1:-}" = "version" ] && [ "${2:-}" = "--short" ]; then
  printf '%s\n' 'v1.2.3'
  exit 0
fi
exit 2
EOF
  chmod 0755 "$release_dir/$asset"
}

write_checksums() {
  (
    cd "$release_dir"
    shasum -a 256 tau-* LICENSE > SHA256SUMS
  )
}

run_stamped_case() {
  os_name="$1"
  machine="$2"
  asset="$3"
  gh_auth="$4"
  install_dir="$tmp_dir/install-$os_name-$machine"
  license_dir="$tmp_dir/license-$os_name-$machine"

  MOCK_RELEASE_DIR="$release_dir" \
    MOCK_GH_AUTH="$gh_auth" \
    MOCK_UNAME_M="$machine" \
    MOCK_UNAME_S="$os_name" \
    PATH="$mock_bin:$PATH" \
    TAU_INSTALL_DIR="$install_dir" \
    TAU_LICENSE_DIR="$license_dir" \
    "$stamped_installer" >/dev/null

  cmp "$release_dir/$asset" "$install_dir/tau"
  cmp "$release_dir/LICENSE" "$license_dir/LICENSE"
  test "$("$install_dir/tau" version --short)" = "v1.2.3"
}

write_binary "tau-linux-amd64"
write_binary "tau-linux-arm64"
write_checksums

run_stamped_case "Linux" "x86_64" "tau-linux-amd64" "1"
run_stamped_case "Linux" "aarch64" "tau-linux-arm64" "0"

touch "$release_dir/network-forbidden"
for machine in x86_64 arm64; do
  for candidate in "$installer" "$stamped_installer"; do
    unsupported_install_dir="$tmp_dir/install-Darwin-$machine"
    if MOCK_RELEASE_DIR="$release_dir" \
      MOCK_UNAME_M="$machine" \
      MOCK_UNAME_S="Darwin" \
      PATH="$mock_bin:$PATH" \
      TAU_INSTALL_DIR="$unsupported_install_dir" \
      "$candidate" >"$tmp_dir/unsupported.log" 2>&1; then
      echo "installer accepted macOS" >&2
      exit 1
    fi
    grep -Fq "macOS release downloads are not supported" "$tmp_dir/unsupported.log"
    grep -Fq "build from source:" "$tmp_dir/unsupported.log"
    test ! -e "$unsupported_install_dir"
    test ! -e "$release_dir/network-attempted"
  done
done
rm "$release_dir/network-forbidden"

latest_install_dir="$tmp_dir/install-latest"
MOCK_GH_AUTH="1" \
  MOCK_RELEASE_DIR="$release_dir" \
  MOCK_UNAME_M="x86_64" \
  MOCK_UNAME_S="Linux" \
  PATH="$mock_bin:$PATH" \
  TAU_INSTALL_DIR="$latest_install_dir" \
  TAU_LICENSE_DIR="$tmp_dir/license-latest" \
  "$installer" >/dev/null
test "$("$latest_install_dir/tau" version --short)" = "v1.2.3"

printf '%064d  tau-linux-amd64\n' 0 > "$release_dir/SHA256SUMS"
bad_install_dir="$tmp_dir/install-bad-checksum"
if MOCK_RELEASE_DIR="$release_dir" \
  MOCK_GH_AUTH="1" \
  MOCK_UNAME_M="x86_64" \
  MOCK_UNAME_S="Linux" \
  PATH="$mock_bin:$PATH" \
  TAU_INSTALL_DIR="$bad_install_dir" \
  TAU_LICENSE_DIR="$tmp_dir/license-bad-checksum" \
  TAU_VERSION="v1.2.3" \
  "$installer" >/dev/null 2>&1; then
  echo "installer accepted a mismatched checksum" >&2
  exit 1
fi
test ! -e "$bad_install_dir/tau"

echo "tau installer tests passed"
