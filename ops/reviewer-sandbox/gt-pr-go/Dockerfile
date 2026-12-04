# Image for "gt reviewer exec --sandbox" on Go rigs. Operator-built, not part of
# the gt build:
#
#   docker build -t gt-pr-go -f ops/reviewer-sandbox/gt-pr-go/Dockerfile ops/reviewer-sandbox/gt-pr-go
#
# The image holds toolchains only. The sandbox supplies the checkout, module
# cache, user, limits and environment when it starts the container.
ARG GO_VERSION=1.26.2
FROM golang:${GO_VERSION}-bookworm

# git for tests that call it; libicu-dev for the cgo regex dependency.
RUN apt-get update \
    && apt-get install -y --no-install-recommends git libicu-dev pkg-config \
    && rm -rf /var/lib/apt/lists/*

ENV GOTOOLCHAIN=local
