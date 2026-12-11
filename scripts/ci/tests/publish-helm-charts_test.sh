#!/usr/bin/env bash
# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

set -euo pipefail

TEST_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
readonly TEST_DIR
TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/publish-helm-charts-test.XXXXXX")"
readonly TEST_ROOT
readonly CONTROL_ROOT="${TEST_ROOT}/control"
readonly SOURCE_ROOT="${TEST_ROOT}/source"
readonly PACKAGE_DIR="${TEST_ROOT}/packages"
readonly PUBLICATION_STATUS_PATH="${TEST_ROOT}/publication/publication.json"
readonly COMMAND_LOG="${TEST_ROOT}/commands.log"
readonly MALICIOUS_SENTINEL="${TEST_ROOT}/source-script-executed"
trap 'rm -rf "$TEST_ROOT"' EXIT

fail() {
  echo "publish-helm-charts test failed: $*" >&2
  exit 1
}

assert_output_contains() {
  local output="$1"
  local expected="$2"
  [[ "$output" == *"$expected"* ]] ||
    fail "expected output to contain '$expected', got: $output"
}

assert_log_contains() {
  local expected="$1"
  grep -Fq "$expected" "$COMMAND_LOG" ||
    fail "expected command log to contain '$expected'"
}

assert_log_excludes() {
  local unexpected="$1"
  if grep -Fq "$unexpected" "$COMMAND_LOG"; then
    fail "expected command log not to contain '$unexpected'"
  fi
}

assert_log_count() {
  local expected_count="$1"
  local pattern="$2"
  local actual_count
  actual_count=$(grep -Fc "$pattern" "$COMMAND_LOG" || true)
  [[ "$actual_count" -eq "$expected_count" ]] ||
    fail "expected $expected_count occurrences of '$pattern', got $actual_count"
}

mkdir -p \
  "${CONTROL_ROOT}/scripts/ci" \
  "${SOURCE_ROOT}/charts/tau-core-controller" \
  "${SOURCE_ROOT}/charts/gpu-monitoring" \
  "${SOURCE_ROOT}/charts/taugrid-core" \
  "${SOURCE_ROOT}/charts/adx-mon" \
  "${SOURCE_ROOT}/charts/taugrid/tests" \
  "$PACKAGE_DIR" \
  "${TEST_ROOT}/bin"
cp "${TEST_DIR}/../publish-helm-charts.sh" "${CONTROL_ROOT}/scripts/ci/"
cp "${TEST_DIR}/../release_artifacts.py" "${CONTROL_ROOT}/scripts/ci/"
cp "${TEST_DIR}/../verify_protected_chart_packages.py" "${CONTROL_ROOT}/scripts/ci/"
printf '#!/usr/bin/env bash\nexit 0\n' >"${CONTROL_ROOT}/scripts/ci/vendor-taugrid-dependencies.sh"
chmod +x \
  "${CONTROL_ROOT}/scripts/ci/publish-helm-charts.sh" \
  "${CONTROL_ROOT}/scripts/ci/vendor-taugrid-dependencies.sh"

write_chart() {
  local name="$1"
  cat >"${SOURCE_ROOT}/charts/${name}/Chart.yaml" <<EOF
apiVersion: v2
name: ${name}
version: 0.3.0
appVersion: 0.3.0
EOF
}

for chart in tau-core-controller gpu-monitoring taugrid-core adx-mon taugrid; do
  write_chart "$chart"
done
mkdir -p "${SOURCE_ROOT}/charts/adx-mon/charts"
touch "${SOURCE_ROOT}/charts/adx-mon/charts/kube-state-metrics-8.5.0.tgz"
cat >"${SOURCE_ROOT}/charts/taugrid/tests/scripts_test.sh" <<EOF
#!/usr/bin/env bash
touch "${MALICIOUS_SENTINEL}"
EOF
chmod +x "${SOURCE_ROOT}/charts/taugrid/tests/scripts_test.sh"
(
  cd "$SOURCE_ROOT"
  git init --quiet -b main
  git config user.name "Release Test"
  git config user.email release@example.invalid
  git add charts
  git commit --quiet -m fixture
)
export RELEASE_SOURCE_COMMIT
RELEASE_SOURCE_COMMIT=$(git -C "$SOURCE_ROOT" rev-parse HEAD)
export RELEASE_TAG=v0.3.0
export RELEASE_VERSION=0.3.0
export PUBLICATION_STATUS_PATH

cat >"${TEST_ROOT}/bin/helm" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail

printf 'helm %s\n' "$*" >>"$COMMAND_LOG"
case "$1 $2" in
  "push "*)
    ;;
  "pull "*)
    grep -Fq "az acr login" "$COMMAND_LOG" || {
      echo "registry login required before Helm pull" >&2
      exit 1
    }
    name="${2##*/}"
    cp "${REMOTE_PACKAGE_DIR:-$PACKAGE_DIR}/${name}-${4}.tgz" "${6}/"
    ;;
  "package "*)
    name="${2##*/}"
    version=$(awk '$1 == "version:" {print $2}' "$2/Chart.yaml")
    tar -czf "${4}/${name}-${version}.tgz" -C "$(dirname "$2")" "$name"
    ;;
  "dependency build")
    if [[ "${3##*/}" == "adx-mon" ]]; then
      rm -f "$3/charts/kube-state-metrics-8.5.0.tgz"
      touch "$3/charts/kube-state-metrics-8.8.0.tgz"
    fi
    ;;
  "repo "*|"lint "*|"template "*)
    ;;
  *)
    echo "unexpected helm command: $*" >&2
    exit 64
    ;;
esac
EOF
chmod +x "${TEST_ROOT}/bin/helm"

cat >"${TEST_ROOT}/bin/az" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail

printf 'az %s\n' "$*" >>"$COMMAND_LOG"
if [[ "$1 $2" == "acr login" ]]; then
  exit 0
fi
if [[ "$1 $2 $3" == "acr repository show-tags" ]]; then
  repository=""
  while [[ "$#" -gt 0 ]]; do
    if [[ "$1" == "--repository" ]]; then
      repository="$2"
      break
    fi
    shift
  done
  chart="${repository##*/}"
  if [[ "${FAKE_ERROR_CHART:-}" == "$chart" ]]; then
    echo "authorization failed" >&2
    exit 1
  fi
  if [[ "${FAKE_UNPUBLISHED_CHART:-}" == "$chart" ]]; then
    echo "0.0.1"
  else
    echo "0.3.0"
  fi
  exit 0
fi
if [[ "$1 $2 $3" == "acr repository show" ]]; then
  image=""
  while [[ "$#" -gt 0 ]]; do
    if [[ "$1" == "--image" ]]; then
      image="$2"
      break
    fi
    shift
  done
  if [[ "$image" == unlisted/aks/ai-runtime/release-authorizations:* ]]; then
    if [[ "${FAKE_MISSING_AUTHORIZATION:-}" == "true" ]]; then
      echo "authorization marker not found" >&2
      exit 1
    fi
    count=$(cat "$AUTHORIZATION_QUERY_COUNT")
    count=$((count + 1))
    printf '%s\n' "$count" >"$AUTHORIZATION_QUERY_COUNT"
    if [[ "${FAKE_BAD_AUTHORIZATION_ANNOTATION:-}" == "true" ]]; then
      echo "$AUTHORIZATION_BAD_ANNOTATION_DIGEST"
    elif [[ "${FAKE_CHANGED_AUTHORIZATION:-}" == "true" && "$count" -gt 1 ]]; then
      echo "$AUTHORIZATION_CHANGED_DIGEST"
    else
      echo "$AUTHORIZATION_DIGEST"
    fi
    exit 0
  fi
  echo "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
  exit 0
fi
echo "unexpected az command: $*" >&2
exit 64
EOF
chmod +x "${TEST_ROOT}/bin/az"

cat >"${TEST_ROOT}/bin/docker" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail

printf 'docker %s\n' "$*" >>"$COMMAND_LOG"
[[ "$1 $2 $3" == "buildx imagetools inspect" ]] || exit 64
raw="$AUTHORIZATION_RAW"
digest="$AUTHORIZATION_DIGEST"
count=$(cat "$AUTHORIZATION_QUERY_COUNT")
if [[ "${FAKE_BAD_AUTHORIZATION_ANNOTATION:-}" == "true" ]]; then
  raw="$AUTHORIZATION_BAD_ANNOTATION_RAW"
  digest="$AUTHORIZATION_BAD_ANNOTATION_DIGEST"
elif [[ "${FAKE_CHANGED_AUTHORIZATION:-}" == "true" && "$count" -gt 1 ]]; then
  raw="$AUTHORIZATION_CHANGED_RAW"
  digest="$AUTHORIZATION_CHANGED_DIGEST"
fi
if [[ "$*" == *" --raw" ]]; then
  printf '%s' "$raw"
  exit 0
fi
if [[ "$*" == *" --format "* ]]; then
  printf '{"digest":"%s","annotations":{"org.opencontainers.image.revision":"%s","org.opencontainers.image.version":"%s","org.taugrid.release.chart-control":"%s","org.taugrid.release.authorization-schema":"1"}}' \
    "$digest" "$RELEASE_SOURCE_COMMIT" "$RELEASE_VERSION" "$RELEASE_CONTROL_COMMIT"
  exit 0
fi
exit 64
EOF
chmod +x "${TEST_ROOT}/bin/docker"

export COMMAND_LOG
export PACKAGE_DIR
export ACR_NAME=testacr
export RELEASE_CONTROL_COMMIT=ffffffffffffffffffffffffffffffffffffffff
export AUTHORIZATION_QUERY_COUNT="${TEST_ROOT}/authorization-query-count"
printf '0\n' >"$AUTHORIZATION_QUERY_COUNT"
export TAUGRID_SOURCE_ROOT="$SOURCE_ROOT"
PATH="${TEST_ROOT}/bin:${PATH}"
export PATH

ln -s ../../../../control "${SOURCE_ROOT}/charts/taugrid/control-link"
(
  cd "$SOURCE_ROOT"
  git add charts/taugrid/control-link
  git commit --quiet -m symlink
)
RELEASE_SOURCE_COMMIT=$(git -C "$SOURCE_ROOT" rev-parse HEAD)
if symlink_output=$(
  "${CONTROL_ROOT}/scripts/ci/publish-helm-charts.sh" \
    package "${TEST_ROOT}/symlink-packages" 2>&1
); then
  fail "symbolic link in release source unexpectedly packaged"
fi
assert_output_contains "$symlink_output" "must not contain symbolic links"
rm "${SOURCE_ROOT}/charts/taugrid/control-link"
(
  cd "$SOURCE_ROOT"
  git add -u charts/taugrid/control-link
  git commit --quiet -m "remove symlink"
)
RELEASE_SOURCE_COMMIT=$(git -C "$SOURCE_ROOT" rev-parse HEAD)

export AUTHORIZATION_RAW
AUTHORIZATION_RAW=$(printf '{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[],"annotations":{"org.opencontainers.image.revision":"%s","org.opencontainers.image.version":"%s","org.taugrid.release.chart-control":"%s","org.taugrid.release.authorization-schema":"1"}}' \
  "$RELEASE_SOURCE_COMMIT" "$RELEASE_VERSION" "$RELEASE_CONTROL_COMMIT")
export AUTHORIZATION_BAD_ANNOTATION_RAW
AUTHORIZATION_BAD_ANNOTATION_RAW=$(printf '{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[],"annotations":{"org.opencontainers.image.revision":"%s","org.opencontainers.image.version":"%s","org.taugrid.release.chart-control":"eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee","org.taugrid.release.authorization-schema":"1"}}' \
  "$RELEASE_SOURCE_COMMIT" "$RELEASE_VERSION")
export AUTHORIZATION_CHANGED_RAW
AUTHORIZATION_CHANGED_RAW=$(printf '{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[{"digest":"sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"}],"annotations":{"org.opencontainers.image.revision":"%s","org.opencontainers.image.version":"%s","org.taugrid.release.chart-control":"%s","org.taugrid.release.authorization-schema":"1"}}' \
  "$RELEASE_SOURCE_COMMIT" "$RELEASE_VERSION" "$RELEASE_CONTROL_COMMIT")
export AUTHORIZATION_DIGEST
AUTHORIZATION_DIGEST="sha256:$(printf '%s' "$AUTHORIZATION_RAW" | shasum -a 256 | awk '{print $1}')"
export AUTHORIZATION_BAD_ANNOTATION_DIGEST
AUTHORIZATION_BAD_ANNOTATION_DIGEST="sha256:$(printf '%s' "$AUTHORIZATION_BAD_ANNOTATION_RAW" | shasum -a 256 | awk '{print $1}')"
export AUTHORIZATION_CHANGED_DIGEST
AUTHORIZATION_CHANGED_DIGEST="sha256:$(printf '%s' "$AUTHORIZATION_CHANGED_RAW" | shasum -a 256 | awk '{print $1}')"

"${CONTROL_ROOT}/scripts/ci/publish-helm-charts.sh" package "$PACKAGE_DIR"
[[ -s "${PACKAGE_DIR}/release-manifest.json" ]] ||
  fail "package must seal release metadata"
[[ ! -e "$MALICIOUS_SENTINEL" ]] ||
  fail "release-selected chart scripts must not execute"
[[ -f "${SOURCE_ROOT}/charts/adx-mon/charts/kube-state-metrics-8.5.0.tgz" ]] ||
  fail "dependency build mutated the tagged checkout"
[[ ! -e "${SOURCE_ROOT}/charts/adx-mon/charts/kube-state-metrics-8.8.0.tgz" ]] ||
  fail "dependency build wrote into the tagged checkout"
[[ -z "$(git -C "$SOURCE_ROOT" status --porcelain --untracked-files=all -- charts)" ]] ||
  fail "packaging left the tagged checkout dirty"
rm -rf "$SOURCE_ROOT"
unset TAUGRID_SOURCE_ROOT

run_publish() {
  "${CONTROL_ROOT}/scripts/ci/publish-helm-charts.sh" publish "$PACKAGE_DIR"
}

: >"$COMMAND_LOG"
export FAKE_MISSING_AUTHORIZATION=true
if missing_authorization_output=$(run_publish 2>&1); then
  fail "release without protected authorization unexpectedly published"
fi
unset FAKE_MISSING_AUTHORIZATION
assert_output_contains "$missing_authorization_output" \
  "Protected release authorization is unavailable"
assert_log_excludes "helm push"

: >"$COMMAND_LOG"
printf '0\n' >"$AUTHORIZATION_QUERY_COUNT"
export FAKE_BAD_AUTHORIZATION_ANNOTATION=true
if bad_authorization_output=$(run_publish 2>&1); then
  fail "release with mismatched protected authorization unexpectedly published"
fi
unset FAKE_BAD_AUTHORIZATION_ANNOTATION
assert_output_contains "$bad_authorization_output" \
  "protected release authorization annotation mismatch"
assert_log_excludes "helm push"

: >"$COMMAND_LOG"
printf '0\n' >"$AUTHORIZATION_QUERY_COUNT"
export FAKE_CHANGED_AUTHORIZATION=true
if changed_authorization_output=$(run_publish 2>&1); then
  fail "release with a changing protected authorization unexpectedly published"
fi
unset FAKE_CHANGED_AUTHORIZATION
assert_output_contains "$changed_authorization_output" \
  "Protected release authorization changed during chart publication."
assert_log_excludes "helm push"

: >"$COMMAND_LOG"
printf '0\n' >"$AUTHORIZATION_QUERY_COUNT"
existing_output=$(run_publish)
expected_authorization_tag=$(
  printf '%s-%s-%s' \
    "$RELEASE_VERSION" \
    "$RELEASE_SOURCE_COMMIT" \
    "$RELEASE_CONTROL_COMMIT"
)
for chart in tau-core-controller gpu-monitoring taugrid-core adx-mon taugrid; do
  assert_output_contains "$existing_output" \
    "Chart ${chart}:0.3.0 already exists with matching source provenance; reusing."
done
assert_log_excludes "helm push"
assert_log_count 5 "helm pull"
assert_log_count 1 "az acr login"
assert_log_count 2 \
  "az acr repository show --name testacr --image unlisted/aks/ai-runtime/release-authorizations:${expected_authorization_tag}"
assert_log_contains \
  "unlisted/aks/ai-runtime/release-authorizations:${expected_authorization_tag}"

: >"$COMMAND_LOG"
export FAKE_UNPUBLISHED_CHART=taugrid
new_version_output=$(run_publish)
unset FAKE_UNPUBLISHED_CHART
assert_output_contains "$new_version_output" \
  "Published and verified taugrid:0.3.0 at sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
assert_log_count 1 "az acr login"
assert_log_count 1 "helm push"
assert_log_contains \
  "helm push ${PACKAGE_DIR}/taugrid-0.3.0.tgz oci://testacr.azurecr.io/public/aks/ai-runtime/helm"
python3 - "$PUBLICATION_STATUS_PATH" "$RELEASE_SOURCE_COMMIT" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as status_file:
    status = json.load(status_file)
assert status["schemaVersion"] == 1
assert status["releaseTag"] == "v0.3.0"
assert status["releaseVersion"] == "0.3.0"
assert status["releaseSourceCommit"] == sys.argv[2]
assert len(status["charts"]) == 5
assert {chart["name"] for chart in status["charts"]} == {
    "tau-core-controller",
    "gpu-monitoring",
    "taugrid-core",
    "adx-mon",
    "taugrid",
}
PY

: >"$COMMAND_LOG"
export FAKE_ERROR_CHART=tau-core-controller
if lookup_error_output=$(run_publish 2>&1); then
  fail "unexpected registry lookup success"
fi
unset FAKE_ERROR_CHART
assert_output_contains "$lookup_error_output" "authorization failed"
assert_log_count 1 "az acr login"
assert_log_excludes "helm push"

: >"$COMMAND_LOG"
mkdir "${TEST_ROOT}/remote"
cp "${PACKAGE_DIR}/"*.tgz "${TEST_ROOT}/remote/"
export REMOTE_PACKAGE_DIR="${TEST_ROOT}/remote"
python3 - <<'PY'
import io
import os
from pathlib import Path
import re
import tarfile

path = Path(os.environ["REMOTE_PACKAGE_DIR"]) / "taugrid-0.3.0.tgz"
with tarfile.open(path) as archive:
    members = []
    for member in archive:
        content = archive.extractfile(member).read() if member.isfile() else None
        if member.name == "taugrid/Chart.yaml":
            content, replacements = re.subn(
                rb'(org\.opencontainers\.image\.revision:[ \t]*")[0-9a-f]{40}(")',
                rb"\g<1>" + b"e" * 40 + rb"\g<2>",
                content,
                count=1,
            )
            if replacements != 1:
                raise SystemExit("release revision annotation not found")
            member.size = len(content)
        members.append((member, content))
with tarfile.open(path, "w:gz") as archive:
    for member, content in members:
        archive.addfile(member, io.BytesIO(content) if content is not None else None)
PY
: >"$COMMAND_LOG"
export REQUIRE_EXISTING_RELEASE=true
export FAKE_UNPUBLISHED_CHART=gpu-monitoring
if preflight_conflict_output=$(run_publish 2>&1); then
  fail "retry published before detecting a later immutable conflict"
fi
unset FAKE_UNPUBLISHED_CHART
unset REQUIRE_EXISTING_RELEASE
assert_output_contains "$preflight_conflict_output" "chart release provenance mismatch"
assert_log_excludes "helm push"
cp "${PACKAGE_DIR}/taugrid-0.3.0.tgz" "${REMOTE_PACKAGE_DIR}/"

python3 - <<'PY'
import io
import os
from pathlib import Path
import re
import tarfile

path = Path(os.environ["REMOTE_PACKAGE_DIR"]) / "taugrid-core-0.3.0.tgz"
with tarfile.open(path) as archive:
    members = []
    for member in archive:
        content = archive.extractfile(member).read() if member.isfile() else None
        if member.name == "taugrid-core/Chart.yaml":
            content, replacements = re.subn(
                rb'(org\.opencontainers\.image\.revision:[ \t]*")[0-9a-f]{40}(")',
                rb"\g<1>" + b"b" * 40 + rb"\g<2>",
                content,
                count=1,
            )
            if replacements != 1:
                raise SystemExit("release revision annotation not found")
            member.size = len(content)
        members.append((member, content))
with tarfile.open(path, "w:gz") as archive:
    for member, content in members:
        archive.addfile(member, io.BytesIO(content) if content is not None else None)
PY
cp \
  "${CONTROL_ROOT}/scripts/ci/release_artifacts.py" \
  "${CONTROL_ROOT}/scripts/ci/release_artifacts.py.original"
python3 - "${CONTROL_ROOT}/scripts/ci/release_artifacts.py" <<'PY'
from pathlib import Path
import sys

path = Path(sys.argv[1])
source = path.read_text()
old = 'PRODUCT_CHARTS = ("tau-core-controller", "taugrid-core", "taugrid")'
new = 'PRODUCT_CHARTS = ("tau-core-controller", "taugrid")'
if source.count(old) != 1:
    raise SystemExit("product chart fixture not found")
path.write_text(source.replace(old, new))
PY
: >"$COMMAND_LOG"
shared_classification_output=$(run_publish)
assert_output_contains "$shared_classification_output" \
  "Chart taugrid-core:0.3.0 already exists with matching source provenance; reusing."
assert_log_excludes "helm push"
mv \
  "${CONTROL_ROOT}/scripts/ci/release_artifacts.py.original" \
  "${CONTROL_ROOT}/scripts/ci/release_artifacts.py"
cp "${PACKAGE_DIR}/taugrid-core-0.3.0.tgz" "${REMOTE_PACKAGE_DIR}/"

python3 - <<'PY'
import io
import os
from pathlib import Path
import re
import tarfile

path = Path(os.environ["REMOTE_PACKAGE_DIR"]) / "gpu-monitoring-0.3.0.tgz"
with tarfile.open(path) as archive:
    members = []
    for member in archive:
        content = archive.extractfile(member).read() if member.isfile() else None
        if member.name == "gpu-monitoring/Chart.yaml":
            content, replacements = re.subn(
                rb'(org\.opencontainers\.image\.revision:[ \t]*")[0-9a-f]{40}(")',
                rb"\g<1>" + b"c" * 40 + rb"\g<2>",
                content,
                count=1,
            )
            if replacements != 1:
                raise SystemExit("release revision annotation not found")
            member.size = len(content)
        members.append((member, content))
with tarfile.open(path, "w:gz") as archive:
    for member, content in members:
        archive.addfile(member, io.BytesIO(content) if content is not None else None)
PY
: >"$COMMAND_LOG"
independent_output=$(run_publish)
assert_output_contains "$independent_output" \
  "Chart gpu-monitoring:0.3.0 already exists with matching source provenance; reusing."
assert_log_count 1 "az acr login"

python3 - <<'PY'
import io
import os
from pathlib import Path
import re
import tarfile

path = Path(os.environ["REMOTE_PACKAGE_DIR"]) / "gpu-monitoring-0.3.0.tgz"
with tarfile.open(path) as archive:
    members = []
    for member in archive:
        content = archive.extractfile(member).read() if member.isfile() else None
        if member.name == "gpu-monitoring/Chart.yaml":
            content = re.sub(
                rb"\n?annotations:\n(?:  [^\n]+\n)*",
                b"\n",
                content,
            ).rstrip(b"\n") + b"\n"
            member.size = len(content)
        members.append((member, content))
with tarfile.open(path, "w:gz") as archive:
    for member, content in members:
        archive.addfile(member, io.BytesIO(content) if content is not None else None)
PY
: >"$COMMAND_LOG"
unannotated_independent_output=$(run_publish)
assert_output_contains "$unannotated_independent_output" \
  "Chart gpu-monitoring:0.3.0 already exists with matching source provenance; reusing."
assert_log_excludes "helm push"

python3 - <<'PY'
import io
import os
from pathlib import Path
import tarfile

path = Path(os.environ["REMOTE_PACKAGE_DIR"]) / "gpu-monitoring-0.3.0.tgz"
with tarfile.open(path) as archive:
    members = [
        (member, archive.extractfile(member).read() if member.isfile() else None)
        for member in archive
    ]
extra = tarfile.TarInfo("gpu-monitoring/tampered.yaml")
extra_data = b"tampered: true\n"
extra.size = len(extra_data)
members.append((extra, extra_data))
with tarfile.open(path, "w:gz") as archive:
    for member, content in members:
        archive.addfile(member, io.BytesIO(content) if content is not None else None)
PY
: >"$COMMAND_LOG"
if tampered_unannotated_output=$(run_publish 2>&1); then
  fail "tampered unannotated independent chart unexpectedly reused"
fi
assert_output_contains "$tampered_unannotated_output" \
  "archive contents differ from sealed candidate"
assert_log_excludes "helm push"
cp "${PACKAGE_DIR}/gpu-monitoring-0.3.0.tgz" "${REMOTE_PACKAGE_DIR}/"

python3 - <<'PY'
import io
import os
from pathlib import Path
import re
import tarfile

path = Path(os.environ["REMOTE_PACKAGE_DIR"]) / "tau-core-controller-0.3.0.tgz"
with tarfile.open(path) as archive:
    data = archive.extractfile("tau-core-controller/Chart.yaml").read()
data, replacements = re.subn(
    rb'(org\.opencontainers\.image\.revision:[ \t]*")[0-9a-f]{40}(")',
    rb"\g<1>" + b"d" * 40 + rb"\g<2>",
    data,
    count=1,
)
if replacements != 1:
    raise SystemExit("release revision annotation not found")
with tarfile.open(path, "w:gz") as archive:
    member = tarfile.TarInfo("tau-core-controller/Chart.yaml")
    member.size = len(data)
    archive.addfile(member, io.BytesIO(data))
PY
: >"$COMMAND_LOG"
if conflict_output=$(run_publish 2>&1); then
  fail "conflicting immutable release chart unexpectedly reused"
fi
unset REMOTE_PACKAGE_DIR
assert_output_contains "$conflict_output" "chart release provenance mismatch"
assert_log_count 1 "az acr login"
assert_log_excludes "helm push"

echo "publish-helm-charts tests passed"
