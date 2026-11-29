FROM node:26-alpine AS frontend
WORKDIR /web
COPY web/package*.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

FROM postgres:19-trixie AS postgres-tools
# Debian's own libpq5 lags the PGDG clients (psql then fails with undefined
# libpq symbols), so ship the libpq that matches them.
RUN cp -L /usr/lib/*-linux-gnu/libpq.so.5 /libpq.so.5

FROM golang:1.27-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY third_party/ ./third_party/
RUN go mod download
COPY . .
COPY --from=frontend /web/build ./internal/frontend/build
# rapidyenc (SIMD/CGO yEnc decoder) ships prebuilt static libs per-platform
# but still needs a C++ toolchain to link the small cgo glue against them --
# alpine's golang image has no compiler at all, and even with one added,
# linking a glibc-built static archive against musl is a real ABI risk.
# Building on Debian (glibc) sidesteps that entirely. Without this tag the
# build silently falls back to yenc's pure-Go decoder (see
# internal/yenc/decoder_purego.go's `!rapidyenc || !cgo` constraint), which
# is what production had been running the whole time -- confirmed as the
# root cause of a CPU-bound (341% CPU, one process) streaming bottleneck
# that plain read-ahead parallelism tuning couldn't fix.
ENV CGO_ENABLED=1
RUN go build -tags rapidyenc -o /out/drakkar ./cmd/drakkar
RUN go build -o /out/drakkar-restore ./cmd/drakkar-restore

FROM debian:trixie-slim
# wget is used by the container healthcheck (docker-compose.yml) -- alpine's
# base image included it implicitly (busybox), debian-slim does not, so the
# healthcheck silently failed every 15s ("wget: not found", exit 1) from the
# moment this image switched to Debian, unrelated to actual app health.
# ffmpeg is only needed for its ffprobe binary (internal/mediaprobe --
# detects subtitle languages already embedded in a published file's own
# container, so internal/subtitles can skip a redundant download). Debian
# doesn't ship ffprobe as a separate, smaller package -- it's bundled with
# the full ffmpeg package and its libavcodec/libavformat/etc dependency
# tree, a real image-size tradeoff accepted deliberately here since it's
# the only realistic way to get a robust, well-tested container-probing
# tool without hand-rolling MKV/EBML parsing.
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates fuse3 par2 p7zip-full tzdata libstdc++6 wget ffmpeg libpq5 libreadline8t64 \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /app
COPY --from=postgres-tools /usr/lib/postgresql/19/bin/pg_dump /usr/local/bin/pg_dump
COPY --from=postgres-tools /usr/lib/postgresql/19/bin/pg_restore /usr/local/bin/pg_restore
COPY --from=postgres-tools /usr/lib/postgresql/19/bin/psql /usr/local/bin/psql
COPY --from=postgres-tools /usr/lib/postgresql/19/bin/dropdb /usr/local/bin/dropdb
COPY --from=postgres-tools /usr/lib/postgresql/19/bin/createdb /usr/local/bin/createdb
COPY --from=postgres-tools /libpq.so.5 /usr/local/lib/libpq.so.5
RUN ldconfig
COPY --from=build /out/drakkar /app/drakkar
COPY --from=build /out/drakkar-restore /app/drakkar-restore
# migrations are embedded in the binary (migrations/embed.go)
COPY docker-entrypoint.sh /app/docker-entrypoint.sh
RUN chmod 0755 /app/docker-entrypoint.sh
# Every copied Postgres client must actually start: psql needs libreadline,
# which once went missing silently and broke backup restore.
RUN for tool in pg_dump pg_restore psql dropdb createdb; do "$tool" --version | grep -q ' 19\.' || exit 1; done
# Soft heap target for the Go GC (not a hard cap): keeps the collector from
# letting the heap balloon to ~2x live under heavy segment churn on a host
# shared with the media server. Override per deployment if needed.
ENV GOMEMLIMIT=6GiB
EXPOSE 8080
ENTRYPOINT ["/app/docker-entrypoint.sh"]
