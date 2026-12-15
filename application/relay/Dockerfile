FROM golang:1.24-bookworm AS builder
WORKDIR /src

# go-sqlite3 is a cgo driver: without CGO_ENABLED=1 the binary builds but every
# database open fails at runtime with "requires cgo to work. This is a stub".
ENV CGO_ENABLED=1

COPY go.mod go.sum ./
COPY --from=node_module . /node
RUN go mod download

COPY . .
# sqlite_fts5 enables the FTS5 module used by the knowledge-base index
# (rag_kb.go). Without the tag the virtual table cannot be created.
RUN go build -tags sqlite_fts5 -trimpath -ldflags="-s -w" -o /out/relay ./cmd/relay

FROM debian:bookworm-slim AS runtime
# ffmpeg is not optional: the relay shells out to it to turn each camera's
# H.264/H.265 stream into the JPEG frames the CV workers receive
# (cv/frame_extractor.go). Without it the pipeline runs and produces no frames.
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl ffmpeg \
    && rm -rf /var/lib/apt/lists/*

ENV APP_DIR=/var/lib/vyra/relay \
    FRAME_INTERVAL_SECONDS=0.2 \
    CV_FRAME_BATCH_SIZE=10 \
    RELAY_PORT=9020 \
    API_PORT=8020 \
    ENGINE_PORT=5000 \
    DASHBOARD_URL=http://localhost:5173 \
    AUTO_REQUEST_REALTIME_STREAM=true \
    SNAPSHOT_RETENTION_DAYS=7 \
    SIGNUP_ENABLED=false
# JWT_SECRET and WORKER_SECRET are deliberately not defaulted here: the relay
# refuses to start with a placeholder, so the image cannot come up with a
# known signing key. Set both in .env (see .env.example).

WORKDIR /app
COPY --from=builder /out/relay /usr/local/bin/relay

VOLUME ["/var/lib/vyra/relay"]
EXPOSE 8020 9020
HEALTHCHECK --interval=15s --timeout=5s --retries=5 CMD curl -fsS http://127.0.0.1:8020/flags > /dev/null || exit 1

ENTRYPOINT ["relay"]
