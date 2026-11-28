# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine AS build
ARG TARGETOS TARGETARCH VERSION=dev COMMIT=none
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}" \
      -o /out/gvx-actions-runner ./cmd/gvx-actions-runner

FROM alpine:3.24 AS rungvx
ARG TARGETARCH
COPY RUNGVX_VERSION /RUNGVX_VERSION
RUN apk add --no-cache curl \
 && V=$(cat /RUNGVX_VERSION) \
 && A="rungvx-${V}-linux-${TARGETARCH}.tar.gz" \
 && cd /tmp \
 && curl -fsSLO "https://github.com/gfire-sigs/gvx/releases/download/${V}/${A}" \
 && curl -fsSLO "https://github.com/gfire-sigs/gvx/releases/download/${V}/SHA256SUMS" \
 && grep " ${A}\$" SHA256SUMS | sha256sum -c - \
 && tar -xzf "${A}" \
 && install -m 0755 "rungvx-${V}-linux-${TARGETARCH}/rungvx" /usr/local/bin/rungvx

FROM alpine:3.24
LABEL org.opencontainers.image.source="https://github.com/gosuda/gvx-serverless-actions-runner" \
      org.opencontainers.image.description="Scale-to-zero GitHub Actions runners in gvx sandboxes" \
      org.opencontainers.image.licenses="Apache-2.0"
RUN apk add --no-cache ca-certificates tzdata \
 && mkdir -p /cache && chown 65532:65532 /cache
COPY --from=rungvx /usr/local/bin/rungvx /usr/local/bin/rungvx
COPY --from=build /out/gvx-actions-runner /usr/local/bin/gvx-actions-runner
ENV HOME=/tmp \
    GVX_RUNNER_CACHE_DIR=/cache \
    GVX_RUNNER_HEALTH_ADDR=:8080
USER 65532:65532
VOLUME ["/cache"]
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/gvx-actions-runner"]
