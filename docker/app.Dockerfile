FROM golang:1.27-alpine AS builder
WORKDIR /build
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY internal/ ./internal/
COPY cmd/ ./cmd/
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    mkdir -p /out && \
    CGO_ENABLED=0 GOOS=linux go build -trimpath -o /out/ \
      ./cmd/api ./cmd/poller ./cmd/fanout ./cmd/delivery

FROM alpine:3.25
RUN apk add --no-cache ca-certificates tzdata wget
COPY --from=builder /out/ /usr/local/bin/
COPY docker/entrypoint.sh /usr/local/bin/atbatwatch
RUN chmod +x /usr/local/bin/atbatwatch
USER nobody
ENTRYPOINT ["atbatwatch"]
CMD ["--help"]
