#!/usr/bin/env bash
# Starts a Postgres whose data directory is a RAM disk, with durability turned
# off. Nothing is written to disk and everything is gone when it stops. This
# is nico-go's "in-memory database"; any other Postgres works the same way by
# changing the database URL.
#
#   dev/ram-postgres.sh            # listens on 127.0.0.1:15432
#   PORT=25432 SIZE=16g dev/ram-postgres.sh
set -euo pipefail

PORT="${PORT:-15432}"
SIZE="${SIZE:-4g}"
NAME="${NAME:-nico-go-ram-postgres}"
IMAGE="${IMAGE:-postgres:14.5-alpine}"

docker run -d --name "$NAME" \
  --tmpfs "/var/lib/postgresql/data:rw,size=$SIZE" \
  --shm-size 1g \
  -e POSTGRES_PASSWORD=nico -e POSTGRES_DB=nico \
  -p "127.0.0.1:$PORT:5432" \
  "$IMAGE" \
  -c fsync=off -c synchronous_commit=off -c full_page_writes=off \
  -c max_connections=1000 -c shared_buffers=1GB >/dev/null

echo "postgres://postgres:nico@127.0.0.1:$PORT/nico?sslmode=disable"
