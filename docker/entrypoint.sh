#!/bin/sh
set -e

if [ "${1:-}" = "atbatwatch" ]; then
    shift
fi

case "${1:-}" in
    run-api)
        exec /usr/local/bin/api "$@"
        ;;
    run-poller|poll-once|parse-diff-patch)
        exec /usr/local/bin/poller "$@"
        ;;
    run-fanout|fanout-once)
        exec /usr/local/bin/fanout "$@"
        ;;
    run-delivery|delivery-once)
        exec /usr/local/bin/delivery "$@"
        ;;
    --help|-h|help|"")
        echo "Usage: atbatwatch <run-api|run-poller|poll-once|parse-diff-patch|run-fanout|fanout-once|run-delivery|delivery-once>"
        exit 0
        ;;
    *)
        echo "unknown command: $1" >&2
        exit 1
        ;;
esac
