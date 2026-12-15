# A camera that does not exist: mediamtx plus an ffmpeg publisher looping a
# still photo of two riders without helmets (engine/no_hardhat.jpeg).
#
# Build context is the repository root so the image can pick up the asset.
FROM alpine:3.20

RUN apk add --no-cache ffmpeg curl

ARG TARGETARCH=amd64
ARG MEDIAMTX_VERSION=v1.22.1
RUN curl -fsSL -o /tmp/mediamtx.tgz \
      "https://github.com/bluenviron/mediamtx/releases/download/${MEDIAMTX_VERSION}/mediamtx_${MEDIAMTX_VERSION}_linux_${TARGETARCH}.tar.gz" \
    && tar -xzf /tmp/mediamtx.tgz -C /usr/local/bin mediamtx \
    && rm -f /tmp/mediamtx.tgz \
    && mediamtx --version

COPY engine/no_hardhat.jpeg /assets/no_hardhat.jpeg
COPY demo/rtsp/entrypoint.sh /entrypoint.sh
RUN chmod +x /entrypoint.sh

EXPOSE 8554
ENTRYPOINT ["/entrypoint.sh"]
