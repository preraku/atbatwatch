FROM golang:1.27-alpine AS builder
WORKDIR /build
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY internal/ ./internal/
COPY cmd/delivery/ ./cmd/delivery/
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build -trimpath -o atbatwatch ./cmd/delivery/

FROM alpine:3.25
RUN apk add --no-cache ca-certificates tzdata
COPY --from=builder /build/atbatwatch /usr/local/bin/atbatwatch
USER nobody
ENTRYPOINT ["atbatwatch"]
CMD ["--help"]
