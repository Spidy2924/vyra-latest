#!/bin/sh
# Serves one RTSP camera called $RTSP_PATH, looping a still photo with a slow
# zoom so the scene has motion for the tracker.
set -eu

RTSP_PATH="${RTSP_PATH:-demo}"
DEMO_FPS="${DEMO_FPS:-15}"
SOURCE="${DEMO_SOURCE:-/assets/no_hardhat.jpeg}"
CLIP="/tmp/demo.mp4"

cat > /tmp/mediamtx.yml <<EOF
logLevel: info
rtsp: yes
rtspAddress: :8554
rtmp: no
hls: no
webrtc: no
srt: no
api: no
paths:
  all_others:
EOF

mediamtx /tmp/mediamtx.yml &
MTX_PID=$!
trap 'kill "$MTX_PID" 2>/dev/null || true' INT TERM

if [ ! -s "$CLIP" ]; then
  echo "[demo-rtsp] rendering demo clip from $SOURCE at ${DEMO_FPS}fps"
  ffmpeg -y -nostdin -loglevel error -loop 1 -i "$SOURCE" -t 12 \
    -vf "scale=1280:720:force_original_aspect_ratio=increase,crop=1280:720,zoompan=z='min(1.0+0.0009*on,1.25)':x='iw/2-(iw/zoom/2)':y='ih/2-(ih/zoom/2)':d=1:s=1280x720:fps=${DEMO_FPS},format=yuv420p" \
    -c:v libx264 -preset veryfast -tune zerolatency -g 30 "$CLIP"
fi

echo "[demo-rtsp] publishing rtsp://0.0.0.0:8554/${RTSP_PATH}"
while true; do
  ffmpeg -nostdin -loglevel warning -re -stream_loop -1 -i "$CLIP" \
    -c copy -f rtsp -rtsp_transport tcp "rtsp://127.0.0.1:8554/${RTSP_PATH}" || true
  echo "[demo-rtsp] publisher stopped, retrying in 2s"
  sleep 2
done
