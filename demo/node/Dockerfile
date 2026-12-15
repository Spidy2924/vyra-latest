# The node binary. It runs on the same network as the cameras and proxies their
# RTSP TCP streams to the relay, so the relay never needs direct camera access.
FROM golang:1.24-bookworm AS build
WORKDIR /src
COPY application/node/go.mod application/node/go.sum ./
RUN go mod download
COPY application/node/ ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/unblink ./cmd/unblink

FROM alpine:3.20
RUN apk add --no-cache ca-certificates jq
COPY --from=build /out/unblink /usr/local/bin/unblink
COPY demo/node/entrypoint.sh /entrypoint.sh
RUN chmod +x /entrypoint.sh
ENTRYPOINT ["/entrypoint.sh"]
