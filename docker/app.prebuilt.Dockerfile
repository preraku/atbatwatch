FROM alpine:3.25
LABEL org.opencontainers.image.source="https://github.com/preraku/atbatwatch"
RUN apk add --no-cache ca-certificates tzdata wget
COPY atbatwatch /usr/local/bin/atbatwatch
USER nobody
ENTRYPOINT ["atbatwatch"]
CMD ["--help"]
