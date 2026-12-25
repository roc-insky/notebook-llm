#!/usr/bin/env bash
set -euo pipefail

NAME=notebook-pg-dev
VOLUME=notebook-pg-dev-data
IMAGE=postgres:17
TEST_URL='postgres://notebook:notebook@127.0.0.1:55432/notebook_test?sslmode=disable'

usage() {
    echo "usage: $0 {start|stop|reset}" >&2
    exit 2
}

case "${1:-}" in
start)
    if docker container inspect "$NAME" >/dev/null 2>&1; then
        docker start "$NAME" >/dev/null
    else
        docker run -d --name "$NAME" \
            -e POSTGRES_USER=notebook \
            -e POSTGRES_PASSWORD=notebook \
            -e POSTGRES_DB=notebook_test \
            -p 127.0.0.1:55432:5432 \
            -v "$VOLUME:/var/lib/postgresql/data" \
            "$IMAGE" >/dev/null
    fi
    echo "PostgreSQL is starting (postgres:17). Test database URL:"
    echo "NOTEBOOK_TEST_DATABASE_URL=$TEST_URL"
    ;;
stop)
    docker stop "$NAME"
    ;;
reset)
    docker rm -f "$NAME" >/dev/null 2>&1 || true
    docker volume rm "$VOLUME" >/dev/null 2>&1 || true
    exec "$0" start
    ;;
*)
    usage
    ;;
esac
