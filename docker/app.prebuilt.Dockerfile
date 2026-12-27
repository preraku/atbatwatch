ARG APP_BASE_IMAGE=ghcr.io/preraku/atbatwatch-base:latest

FROM ${APP_BASE_IMAGE} AS prebuilt-base
COPY atbatwatch /usr/local/bin/atbatwatch

FROM alpine:3.25 AS standalone
LABEL org.opencontainers.image.source="https://github.com/preraku/atbatwatch"
RUN apk add --no-cache ca-certificates tzdata wget
COPY atbatwatch /usr/local/bin/atbatwatch
USER nobody
ENTRYPOINT ["atbatwatch"]
CMD ["--help"]
