# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

FROM --platform=$BUILDPLATFORM mcr.microsoft.com/azurelinux/base/nodejs:24.23@sha256:71e1e7195cc8811513b5a82f8baea5af24f29ca8bfe7af4b1b8e9e4b96930a93 AS frontend

ARG NPM_CONFIG_REGISTRY

WORKDIR /app/portal/frontend
COPY portal/frontend/package.json portal/frontend/package-lock.json portal/frontend/.npmrc ./
RUN --mount=type=cache,target=/root/.npm npm ci ${NPM_CONFIG_REGISTRY:+--registry="$NPM_CONFIG_REGISTRY"}
COPY portal/frontend ./
RUN npm run build

FROM --platform=$BUILDPLATFORM mcr.microsoft.com/oss/go/microsoft/golang:1.27.5-1-azurelinux3.0@sha256:01be79e066b83196e45812051ab0f03c9a848e20458b5e6867455361a58298a7 AS builder

ENV GOTOOLCHAIN=go1.27.5 \
    MS_GOTOOLCHAIN_ALLOW_NON_LOCAL=1

ARG GOPROXY
ARG TARGETOS
ARG TARGETARCH

WORKDIR /app
COPY core/go.mod core/go.sum ./core/
COPY portal/go.mod portal/go.sum ./portal/
WORKDIR /app/portal
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go mod download

WORKDIR /app
COPY core ./core
COPY portal ./portal
COPY --from=frontend /app/portal/internal/portalapi/assets ./portal/internal/portalapi/assets

WORKDIR /app/portal
ARG VERSION=dev
ARG COMMIT=none
ARG DATE=unknown
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    GOEXPERIMENT=none CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build \
    -ldflags "-s -w -X github.com/Azure/taugrid/core/version.Version=${VERSION} -X github.com/Azure/taugrid/core/version.Commit=${COMMIT} -X github.com/Azure/taugrid/core/version.Date=${DATE} -X=runtime.godebugDefault=ms_tlsmldsacert=0" \
    -o /taugrid-portal ./cmd/taugrid-portal

FROM mcr.microsoft.com/azurelinux/distroless/base:3.0@sha256:e952865122598043cfb54f0257f016e28e02c21904e172b47dcb2148e095693a

COPY --from=builder /taugrid-portal /usr/local/bin/taugrid-portal
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/taugrid-portal"]
