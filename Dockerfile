# syntax=docker/dockerfile:1

# Build:  make docker-build   (or docker build --build-arg VERSION=v1.0.0 -t telegram-download-golang .)
#
# Run (keys are never baked into the image; mount them read-only):
#   docker run --rm -p 8080:8080 \
#     -v "$PWD/keys:/app/keys:ro" \
#     telegram-download-golang:<version>
#
# The JWT key paths default to keys/private.pem and keys/public.pem relative
# to the working directory /app. Point them elsewhere (for example at a
# mounted secret) with APP_JWT_PRIVATE_KEY_PATH and APP_JWT_PUBLIC_KEY_PATH.
#
# There is no HEALTHCHECK instruction: the distroless image has no shell or
# HTTP client. Orchestrators should probe GET /livez (liveness) and
# GET /readyz (readiness) instead.

# Base images are pinned by the digest of their multi-arch index, so a moved
# tag never changes the build; the tag stays for readers and for Dependabot
# (.github/dependabot.yml, docker ecosystem), which updates tag and digest
# together. Refresh by hand with:
#   podman manifest inspect docker://<image>:<tag>   (or the registry's
#   Docker-Content-Digest header) and replace both.
#
# The Go tag matches the go directive in go.mod and .go-version, to the
# exact patch: the golang image sets GOTOOLCHAIN=local, so an older
# toolchain would fail the build. It is a literal, not a build argument,
# so Dependabot can parse and update it.
# golang:1.27.5-alpine, index digest as of 2026-12-12.
FROM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .

# Same build metadata as the Makefile LDFLAGS.
ARG VERSION=dev
ARG BUILD_TIME=unknown
ARG APP_NAME=telegram-download-golang
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X main.buildTime=${BUILD_TIME} -X main.appName=${APP_NAME}" \
      -o /out/api ./cmd/api

# gcr.io/distroless/static-debian12:nonroot, index digest as of 2026-12-08.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

WORKDIR /app
COPY --from=builder /out/api /app/api

USER nonroot:nonroot
# Listen on all interfaces inside the container (APP_PORT defaults to 8080).
ENV APP_ADDRESS=0.0.0.0
# 8080: the API; 9090: the metrics listener (APP_METRICS_PORT).
EXPOSE 8080 9090

ENTRYPOINT ["/app/api"]
