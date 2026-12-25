FROM golang:1.27-alpine AS builder
WORKDIR /build
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY internal/ ./internal/
COPY cmd/ ./cmd/
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /atbatwatch ./cmd/atbatwatch

FROM alpine:3.25
LABEL org.opencontainers.image.source="https://github.com/preraku/atbatwatch"
RUN apk add --no-cache ca-certificates tzdata wget
COPY --from=builder /atbatwatch /usr/local/bin/atbatwatch
USER nobody
ENTRYPOINT ["atbatwatch"]
CMD ["--help"]
