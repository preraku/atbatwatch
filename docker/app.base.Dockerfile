FROM alpine:3.25
LABEL org.opencontainers.image.source="https://github.com/preraku/atbatwatch"
RUN apk add --no-cache ca-certificates tzdata wget
USER nobody
ENTRYPOINT ["atbatwatch"]
CMD ["--help"]
