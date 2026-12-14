#!/usr/bin/env bash
# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

set -euo pipefail

REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../../.." && pwd)"
readonly REPO_ROOT
readonly PUBLISHER="${REPO_ROOT}/.pipelines/publish-helm-charts.yml"
readonly READINESS_PIPELINE="${REPO_ROOT}/.github/workflows/release-ready.yaml"
readonly ASSET_BUILD="${REPO_ROOT}/.github/workflows/release-tau.yaml"

fail() {
  echo "release publisher contract test failed: $*" >&2
  exit 1
}

for parameter in releaseTag releaseSourceCommit releaseVersion; do
  grep -Fq -- "- name: ${parameter}" "$PUBLISHER" ||
    fail "protected publisher must define ${parameter}"
done
grep -Fq 'RELEASE_TAG: ${{ parameters.releaseTag }}' "$PUBLISHER" ||
  fail "releaseTag must enter tasks through the environment"
grep -Fq 'RELEASE_SOURCE_COMMIT: ${{ parameters.releaseSourceCommit }}' "$PUBLISHER" ||
  fail "releaseSourceCommit must enter tasks through the environment"
grep -Fq 'RELEASE_VERSION: ${{ parameters.releaseVersion }}' "$PUBLISHER" ||
  fail "releaseVersion must enter tasks through the environment"
if grep -Eq -- '- name: (sourceRef|sourceTag|forcePublish)' "$PUBLISHER"; then
  fail "protected publisher must expose only the approved release interface"
fi

grep -Fq 'repository: releaseSource' "$PUBLISHER" ||
  fail "protected publisher must define a separate release source"
grep -Fq 'job: package_charts' "$PUBLISHER" ||
  fail "protected publisher must package without credentials"
grep -Fq 'job: publish_charts' "$PUBLISHER" ||
  fail "protected publisher must publish in a fresh job"
grep -Fq 'PublishPipelineArtifact@1' "$PUBLISHER" ||
  fail "sealed packages must cross the job boundary as a pipeline artifact"
grep -Fq 'DownloadPipelineArtifact@2' "$PUBLISHER" ||
  fail "the credentialed job must download sealed packages"
grep -Fq 'artifact: taugrid-chart-publication' "$PUBLISHER" ||
  fail "publisher must emit the machine-verifiable completion artifact"
grep -Fq 'AzureCLI@2' "$PUBLISHER" ||
  fail "only the protected publisher may receive registry credentials"
grep -Fq 'validate_release_source.py' "$PUBLISHER" ||
  fail "the package job must validate the annotated source tag and SHA"
if grep -Fq 'publish-release-helm-charts.sh' "$PUBLISHER"; then
  fail "publisher must invoke the canonical protected helper"
fi
grep -Fq 'scripts/ci/publish-helm-charts.sh' "$PUBLISHER" ||
  fail "publisher must invoke the canonical protected helper"
grep -Fq 'verify_protected_chart_packages.py' \
  "${REPO_ROOT}/scripts/ci/publish-helm-charts.sh" ||
  fail "the publisher must verify sealed packages without a source checkout"
grep -Fq 'test "$release_version" = "${release_tag#v}"' "$PUBLISHER" ||
  fail "release tag and version must agree"
grep -Fq 'merge-base --is-ancestor' "$PUBLISHER" ||
  fail "publisher control must be a protected-main commit"
grep -Fq 'RELEASE_CONTROL_COMMIT: $(Build.SourceVersion)' "$PUBLISHER" ||
  fail "publisher must bind the release to its protected control SHA"
grep -Fq 'RELEASE_AUTHORIZATION_REPOSITORY' "$PUBLISHER" ||
  fail "publisher must verify protected release authorization"
grep -Fq 'persistCredentials: false' "$PUBLISHER" ||
  fail "publisher checkouts must not persist repository credentials"

package_block=$(awk '
  /- job: package_charts/ { capture = 1 }
  /- job: publish_charts/ { capture = 0 }
  capture { print }
' "$PUBLISHER")
publish_block=$(awk '
  /- job: publish_charts/ { capture = 1 }
  capture { print }
' "$PUBLISHER")
grep -Fq 'checkout: releaseSource' <<<"$package_block" ||
  fail "the unprivileged package job must receive the release source"
if grep -Fq 'AzureCLI@2' <<<"$package_block"; then
  fail "the package job must not receive publication credentials"
fi
if grep -Fq 'checkout: releaseSource' <<<"$publish_block"; then
  fail "the credentialed publish job must not receive the release source"
fi
if grep -Fq 's/release' <<<"$publish_block"; then
  fail "the credentialed publish job must not access the release workspace"
fi

if awk '
  /^[[:space:]]*(- )?bash: \|[[:space:]]*$/ ||
  /^[[:space:]]*inlineScript: \|[[:space:]]*$/ {
    in_block = 1
    content_indent = -1
    next
  }
  in_block {
    if ($0 ~ /^[[:space:]]*$/) {
      print
      next
    }
    line_indent = match($0, /[^ ]/) - 1
    if (content_indent < 0) {
      content_indent = line_indent
    }
    if (line_indent < content_indent) {
      in_block = 0
      next
    }
    print
  }
' "$PUBLISHER" |
  grep -Eq '\$\{\{ parameters\.(releaseTag|releaseSourceCommit|releaseVersion) \}\}'; then
  fail "release parameters must not appear in generated shell source"
fi

if grep -Fq 'tests/scripts_test.sh' \
  "${REPO_ROOT}/scripts/ci/publish-helm-charts.sh"; then
  fail "protected packaging must not execute release-selected chart scripts"
fi
for makefile in \
  images/tau/Makefile \
  images/taugrid-portal/Makefile \
  images/tau-core-controller/Makefile \
  images/taugrid-metrics-collector/Makefile; do
  grep -Fq 'DOCKER_BUILD_ARGS ?=' "${REPO_ROOT}/${makefile}" ||
    fail "${makefile} must accept protected provenance build arguments"
  grep -Fq '$(DOCKER_BUILD_ARGS)' "${REPO_ROOT}/${makefile}" ||
    fail "${makefile} must pass protected provenance build arguments"
done
grep -Fq 'verify-release-readiness.py' "$READINESS_PIPELINE" ||
  fail "public readiness must remain a separate read-only verifier"
if grep -Eq 'AzureCLI@2|azureServiceConnection|az acr login|helm push' \
  "$READINESS_PIPELINE"; then
  fail "public readiness must not receive publication credentials"
fi
[[ -e "$ASSET_BUILD" ]] ||
  fail "the supported GitHub release asset build must remain available"
if grep -Eq 'contents:[[:space:]]*write|gh (api|release)' \
  "$ASSET_BUILD"; then
  fail "standalone release asset builds must not publish a GitHub Release"
fi
if grep -Eq '^[[:space:]]+(publish|smoke|smoke-windows):' "$ASSET_BUILD"; then
  fail "standalone release workflow must remain build-only"
fi
asset_job_block() {
  local job="$1"
  awk -v job="${job}" '
    $0 == "  " job ":" {
      in_job = 1
    }
    in_job && $0 ~ /^  [[:alnum:]_-]+:$/ && $0 != "  " job ":" {
      exit
    }
    in_job {
      print
    }
  ' "$ASSET_BUILD"
}

build_block="$(asset_job_block build)"
grep -Fq 'go-version: "1.27.5-1"' <<<"${build_block}" ||
  fail "release assets must use Microsoft Go 1.27.5-1"
grep -Fq 'go-download-base-url: https://aka.ms/golang/release/latest' <<<"${build_block}" ||
  fail "release assets must use the Microsoft Go download source"
grep -Fq 'microsoft_toolset_version=go1.27.5-1-microsoft' <<<"${build_block}" ||
  fail "release assets must verify the Microsoft Go toolset identity"
grep -Fq 'runs-on: ubuntu-latest' <<<"${build_block}" ||
  fail "release assets must build on Linux"
windows_block="$(asset_job_block validate-windows-assets)"
grep -Fq 'needs: build' <<<"${windows_block}" ||
  fail "Windows binaries must retain native validation after the build"
grep -Fq 'runs-on: windows-latest' <<<"${windows_block}" ||
  fail "Windows binaries must retain a native Windows validation host"
readonly PREFLIGHT="${REPO_ROOT}/.github/workflows/taugrid-validation.yml"
for workflow in "${ASSET_BUILD}" "${PREFLIGHT}"; do
  if grep -Eiq 'macos' "${workflow}"; then
    fail "release workflows must not require macOS build hosts"
  fi
  grep -Fq 'run: bash scripts/ci/build-release-assets.sh' "${workflow}" ||
    fail "both release jobs must invoke the shared reproducible build"
done
scope_expression="$(grep 'if grep -Eq ' "${PREFLIGHT}")"
scope_expression="${scope_expression#*if grep -Eq \'}"
scope_expression="${scope_expression%%\'*}"
for changed_file in scripts/ci/build-release-assets.sh scripts/ci/tests/build-release-assets_test.sh; do
  grep -Eq "${scope_expression}" <<<"${changed_file}" ||
    fail "${changed_file} changes must enable release preflight"
done
grep -Fxq 'RELEASE_TARGETS := darwin/amd64 darwin/arm64 linux/amd64 linux/arm64 windows/amd64' "${REPO_ROOT}/cli/Makefile" ||
  fail "both binaries must use the supported macOS, Linux, and Windows release targets"
if grep -Fq 'GOHOSTOS' "${REPO_ROOT}/cli/Makefile"; then
  fail "cross-compiled release assets must not require a macOS host"
fi

bash "${REPO_ROOT}/scripts/ci/tests/build-release-assets_test.sh"

echo "Release publisher contract tests passed"
