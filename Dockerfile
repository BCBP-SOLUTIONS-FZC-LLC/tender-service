# One image carries the four binaries of the Tender Service (LLD §17.6):
# /server (API), /worker, /reconciler (every CronJob) and /migrate (the Helm
# hook Job). The chart sets each workload's command; the default is the API.
#
# Base images are pinned to SHA digests for reproducible, supply-chain-safe
# builds (LLD §17.1 rule 2). The digests are tracked in .docker-digests; CI
# (validate-quality.yml, "Dockerfile base image digest check") fails on an
# unpinned FROM line.
FROM golang:1.26.11-alpine@sha256:ae52b5bc6ed045a9ed26ab03dc19327a802a9cc9aa8b27ed57f5c6b60579b0bb AS builder

WORKDIR /build

# hadolint ignore=DL3064
ENV GOPRIVATE="github.com/BCBP-SOLUTIONS-FZC-LLC/*"
# hadolint ignore=DL3064
ENV GONOSUMDB="github.com/BCBP-SOLUTIONS-FZC-LLC/*"

# hadolint ignore=DL3018
RUN apk add --no-cache git

ARG BUILD_VERSION=dev
ARG SOURCE_DATE_EPOCH=0

COPY go.mod go.sum ./

RUN --mount=type=secret,id=go_private_token \
    TOKEN=$(cat /run/secrets/go_private_token 2>/dev/null || true) && \
    if [ -z "$TOKEN" ]; then echo "ERROR: go_private_token secret is missing or empty — pass --secret id=go_private_token,src=<token-file>"; exit 1; fi && \
    git config --global url."https://x-access-token:${TOKEN}@github.com/".insteadOf "https://github.com/" && \
    go mod download && \
    git config --global --unset url."https://x-access-token:${TOKEN}@github.com/".insteadOf

COPY --link . .

RUN export CGO_ENABLED=0 GOOS=linux SOURCE_DATE_EPOCH="${SOURCE_DATE_EPOCH}" && \
    LDFLAGS="-s -w -X github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/boot.BuildVersion=${BUILD_VERSION}" && \
    go build -trimpath -ldflags="${LDFLAGS}" -o bin/server ./cmd/server && \
    go build -trimpath -ldflags="${LDFLAGS}" -o bin/worker ./cmd/worker && \
    go build -trimpath -ldflags="${LDFLAGS}" -o bin/reconciler ./cmd/reconciler && \
    go build -trimpath -ldflags="-s -w" -o bin/migrate ./cmd/migrate

# Debian bookworm's current CA bundle for the runtime image, as in the IAM
# services: the pinned distroless static-debian12 image ships
# ca-certificates 20250419~deb12u1, and deb12u2 (DLA-4845-1) removes two
# distrusted roots. The Go binaries trust exactly this file for every outbound
# TLS connection (peers, OpenBao, the timestamp authority, AWS). Drop this
# stage and the COPY below once distroless ships deb12u2.
FROM debian:bookworm-slim@sha256:7ff6ba31527b9e336162fa061746c366c4b2032f4d2cff2078bea43f78efe3f8 AS certs
# hadolint ignore=DL3008
RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates && \
    rm -rf /var/lib/apt/lists/*

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

ARG BUILD_VERSION=dev
ENV BUILD_VERSION=${BUILD_VERSION}

LABEL org.opencontainers.image.title="tender-service" \
      org.opencontainers.image.source="https://github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service" \
      org.opencontainers.image.vendor="BCBP Solutions FZC LLC" \
      org.opencontainers.image.revision="${BUILD_VERSION}"

COPY --from=builder /build/bin/server /server
COPY --from=builder /build/bin/worker /worker
COPY --from=builder /build/bin/reconciler /reconciler
COPY --from=builder /build/bin/migrate /migrate
COPY --from=certs /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt

EXPOSE 8080 9090

CMD ["/server"]
