# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

FROM mcr.microsoft.com/oss/go/microsoft/golang:1.27.5-1-azurelinux3.0@sha256:42dd2305459cb81b280e8948ee529446bc331023be00904f5c1f1c71d44f4f52 AS builder

ENV GOTOOLCHAIN=local

ARG GOPROXY
ARG TARGETOS
ARG TARGETARCH

WORKDIR /src/controllers/tau-core
COPY controllers/tau-core/go.mod controllers/tau-core/go.sum ./
COPY core/go.mod core/go.sum ../../core/
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY controllers/tau-core ./
COPY core ../../core

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -buildvcs=false -ldflags '-s -w -X=runtime.godebugDefault=ms_tlsmldsacert=0' -o /tau-core-controller ./cmd/controller

FROM mcr.microsoft.com/azurelinux/distroless/base:3.0@sha256:e952865122598043cfb54f0257f016e28e02c21904e172b47dcb2148e095693a

LABEL org.opencontainers.image.description="Tau core controller — reconciles TauCluster, TauWorkspace, and TauQuotaRequest state"

COPY --from=builder /tau-core-controller /tau-core-controller
USER 65532:65532
ENTRYPOINT ["/tau-core-controller"]
