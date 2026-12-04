# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS build

ARG VERSION=1.1.0
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal

RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags="-s -w -X github.com/desynkro/repoherder/internal/web.Version=${VERSION}" \
    -o /out/repoherder \
    ./cmd/repoherder

FROM alpine:3.22

RUN apk add --no-cache ca-certificates git tzdata \
    && addgroup -g 10001 -S repoherder \
    && adduser -u 10001 -S -G repoherder -h /data repoherder

COPY --from=build /out/repoherder /usr/local/bin/repoherder

WORKDIR /app
ENV HOME=/data \
    REPOHERDER_DATA=/data \
    REPOHERDER_ADDR=:8080

VOLUME ["/data", "/repos"]
EXPOSE 8080

USER 10001:10001

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget -qO- http://127.0.0.1:8080/healthz >/dev/null || exit 1

ENTRYPOINT ["/usr/local/bin/repoherder"]
