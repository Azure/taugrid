# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

FROM mcr.microsoft.com/oss/go/microsoft/golang:1.27.5-1@sha256:efdb73944b69281a7a3befca0b33fb461bea661b9258c5152e35fae37f2a8bb9 AS microsoft-go

ARG MICROSOFT_GO_COMMIT=77f084d573a1c2efbb40e8b1c130500c717f2806

RUN apt-get update && apt-get install -y --no-install-recommends git \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /tmp/microsoft-go
RUN git init \
    && git remote add origin https://github.com/microsoft/go.git \
    && git fetch --depth 1 origin "${MICROSOFT_GO_COMMIT}" \
    && git checkout --detach FETCH_HEAD \
    && git submodule update --init --depth 1 \
    && git -C go config user.name "Microsoft Go build" \
    && git -C go config user.email "golang@microsoft.com" \
    && git -C go am /tmp/microsoft-go/patches/[0-9][0-9][0-9][0-9]-*.patch \
    && cd go/src \
    && GOROOT_BOOTSTRAP=/usr/local/go ./make.bash \
    && ../bin/go version | grep -F "go1.27.5"

FROM mcr.microsoft.com/oss/go/microsoft/golang:1.27.5-1@sha256:efdb73944b69281a7a3befca0b33fb461bea661b9258c5152e35fae37f2a8bb9 AS builder

COPY --from=microsoft-go /tmp/microsoft-go/go /usr/local/microsoft-go
ENV GOROOT=/usr/local/microsoft-go \
    GOTOOLCHAIN=local \
    PATH=/usr/local/microsoft-go/bin:${PATH}

RUN apt-get update && apt-get install -y --no-install-recommends gcc \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /src/controllers/tau-core
COPY controllers/tau-core/go.mod controllers/tau-core/go.sum ./
COPY core/go.mod core/go.sum ../../core/
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY controllers/tau-core ./
COPY core ../../core

ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -buildvcs=false -ldflags '-s -w -X=runtime.godebugDefault=ms_tlsmldsacert=0' -o /tau-core-controller ./cmd/controller

FROM mcr.microsoft.com/azurelinux/distroless/base:3.0@sha256:e952865122598043cfb54f0257f016e28e02c21904e172b47dcb2148e095693a

LABEL org.opencontainers.image.description="Tau core controller — reconciles TauCluster, TauWorkspace, and TauQuotaRequest state"

COPY --from=builder /tau-core-controller /tau-core-controller
USER 65532:65532
ENTRYPOINT ["/tau-core-controller"]
