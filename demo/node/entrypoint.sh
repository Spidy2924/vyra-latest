#!/bin/sh
# Waits for the enrolment token and the camera id, then connects to the relay
# and announces the camera as one of its services.
set -eu

STATE_DIR="${DEMO_STATE_DIR:-/state}"
NODE_JSON="$STATE_DIR/node.json"
CAM_JSON="$STATE_DIR/camera.json"

i=0
while [ ! -f "$NODE_JSON" ] || [ ! -f "$CAM_JSON" ]; do
  i=$((i + 1))
  if [ "$i" -gt 300 ]; then
    echo "[demo-node] timed out waiting for $NODE_JSON and $CAM_JSON" >&2
    exit 1
  fi
  sleep 1
done

NODE_ID=$(jq -r '.node_id // empty' "$NODE_JSON")
TOKEN=$(jq -r '.node_token // empty' "$NODE_JSON")
CAMERA_ID=$(jq -r '.camera_id // empty' "$CAM_JSON")

if [ -z "$NODE_ID" ] || [ -z "$TOKEN" ] || [ -z "$CAMERA_ID" ]; then
  echo "[demo-node] state files are incomplete (node=$NODE_ID camera=$CAMERA_ID)" >&2
  exit 1
fi

cat > /tmp/node.hujson <<EOF
{
  // Relay WebSocket endpoint for nodes.
  "relay_address": "${RELAY_WS_URL}",
  "node_id": "${NODE_ID}",
  "token": "${TOKEN}",
  "reconnect": { "max_num_attempts": 1000 },
  "services": [
    {
      // The service id is the camera id from the relay database, so the camera
      // record and this service are the same stream rather than two decoders.
      "id": "${CAMERA_ID}",
      "name": "${SERVICE_NAME}",
      "type": "rtsp",
      "addr": "${RTSP_ADDR}",
      "port": ${RTSP_PORT},
      "path": "${RTSP_PATH}"
    }
  ]
}
EOF

echo "[demo-node] connecting to ${RELAY_WS_URL} as node ${NODE_ID}, service ${CAMERA_ID} -> rtsp://${RTSP_ADDR}:${RTSP_PORT}${RTSP_PATH}"
exec /usr/local/bin/unblink -config /tmp/node.hujson
