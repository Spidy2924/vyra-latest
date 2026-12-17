#!/bin/sh
# Wires the demo together through the public API and then proves it works:
# log in, create the camera, publish the camera id for the node, wait for the
# node, attach a PPE agent, wait for detections, build the Timeline, report.
set -eu

RELAY="${RELAY_URL:-http://relay:8020}"
STATE_DIR="${DEMO_STATE_DIR:-/state}"
NODE_JSON="$STATE_DIR/node.json"
CAM_JSON="$STATE_DIR/camera.json"

CAM_NAME="${DEMO_CAMERA_NAME:-Demo Line}"
FPS="${DEMO_FPS:-2}"
RTSP_ADDR="${DEMO_RTSP_ADDR:-demo-rtsp}"
RTSP_PORT="${DEMO_RTSP_PORT:-8554}"
RTSP_PATH="${DEMO_RTSP_PATH:-demo}"
EVENT_TIMEOUT="${DEMO_EVENT_TIMEOUT:-240}"

say() { echo "[demo] $*"; }
die() { echo "[demo] ERROR: $*" >&2; exit 1; }

# ── 1. relay reachable ───────────────────────────────────────────────────────
i=0
until curl -fsS "$RELAY/flags" >/dev/null 2>&1; do
  i=$((i + 1)); [ "$i" -gt 120 ] && die "relay not reachable at $RELAY"
  sleep 1
done
say "relay is up at $RELAY"

# ── 2. node enrolment written by run-demo.sh ─────────────────────────────────
i=0
until [ -f "$NODE_JSON" ]; do
  i=$((i + 1)); [ "$i" -gt 300 ] && die "no $NODE_JSON; demo/run-demo.sh should enroll the node first"
  sleep 1
done
NODE_ID=$(jq -r '.node_id // empty' "$NODE_JSON")
[ -n "$NODE_ID" ] || die "node.json has no node_id"
say "node id: $NODE_ID"

# ── 3. log in ────────────────────────────────────────────────────────────────
[ -n "${ADMIN_EMAIL:-}" ] && [ -n "${ADMIN_PASSWORD:-}" ] || die "ADMIN_EMAIL and ADMIN_PASSWORD must be set (they come from .env)"
LOGIN=$(curl -fsS -X POST "$RELAY/auth/login" -H 'Content-Type: application/json' \
  -d "$(jq -nc --arg e "$ADMIN_EMAIL" --arg p "$ADMIN_PASSWORD" '{email:$e,password:$p}')") \
  || die "login request failed"
TOKEN=$(echo "$LOGIN" | jq -r '.token // empty')
[ -n "$TOKEN" ] || die "login failed for $ADMIN_EMAIL: $LOGIN"
AUTH="Authorization: Bearer $TOKEN"
say "logged in as $ADMIN_EMAIL"

# Every API call goes through here. Under `set -e` a failing curl used to end
# the script with no message at all, which is why a failed demo said nothing
# about which request broke. Now the URL, the HTTP status and the body are
# printed before it exits.
api() {
  _body="$(mktemp)"
  if ! _code="$(curl -sS -o "$_body" -w '%{http_code}' -H "$AUTH" "$@")"; then
    rm -f "$_body"
    die "request failed, no response: $*"
  fi
  if [ "$_code" -ge 400 ]; then
    _err="$(head -c 300 "$_body")"
    rm -f "$_body"
    die "HTTP $_code from $*: $_err"
  fi
  cat "$_body"
  rm -f "$_body"
}

# jq, but a shape mismatch names itself: the payload it could not read is
# printed before exiting, instead of only jq's own one-line complaint.
jqo() {
  _payload="$(cat)"
  if _out="$(printf '%s' "$_payload" | jq "$@")"; then
    printf '%s' "$_out"
  else
    echo "[demo] jq $* failed on this payload: $(printf '%s' "$_payload" | head -c 400)" >&2
    exit 1
  fi
}

# ── 4. camera (reuse if it already exists) ───────────────────────────────────
CAMERA_ID=$(api "$RELAY/cameras" | jqo -r --arg n "$CAM_NAME" '.[] | select(.name==$n) | .id' | head -n1)
if [ -z "$CAMERA_ID" ]; then
  BODY=$(jq -nc --arg n "$CAM_NAME" --arg a "$RTSP_ADDR" --argjson p "$RTSP_PORT" --arg path "$RTSP_PATH" --argjson f "$FPS" \
    '{name:$n,type:"rtsp",addr:$a,port:$p,path:$path,processing_fps:$f,vlm_fps:1}')
  CAMERA_ID=$(api -X POST "$RELAY/cameras" -H 'Content-Type: application/json' -d "$BODY" | jqo -r '.camera.id // empty')
  [ -n "$CAMERA_ID" ] || die "could not create the camera"
  say "created camera '$CAM_NAME' ($CAMERA_ID) at rtsp://$RTSP_ADDR:$RTSP_PORT$RTSP_PATH, ${FPS} fps"
else
  say "reusing camera '$CAM_NAME' ($CAMERA_ID)"
fi

jq -nc --arg c "$CAMERA_ID" '{camera_id:$c}' > "$CAM_JSON"
say "wrote $CAM_JSON; the node can start now"

# ── 5. node online ───────────────────────────────────────────────────────────
i=0
until api "$RELAY/nodes" | jq -e --arg id "$NODE_ID" '.[] | select(.id==$id and .status=="online")' >/dev/null; do
  i=$((i + 1)); [ "$i" -gt 180 ] && die "node $NODE_ID never came online (check docker compose logs demo-node)"
  sleep 2
done
say "node is online"

# ── 6. bind the camera to the node (idempotent) ──────────────────────────────
api -X PATCH "$RELAY/cameras/$CAMERA_ID" -H 'Content-Type: application/json' \
  -d "$(jq -nc --arg n "$NODE_ID" '{node_ids:[$n]}')" >/dev/null || die "could not assign the camera to the node"
say "camera bound to the node"

# ── 7. PPE agent on this camera (reuse if present) ───────────────────────────
AGENT_ID=$(api "$RELAY/agents" | jqo -r --arg c "$CAMERA_ID" \
  '.[] | select(.worker_id=="vyra/ppe_detection") | select(.service_ids | index($c)) | .id' | head -n1)
if [ -z "$AGENT_ID" ]; then
  BODY=$(jq -nc --arg c "$CAMERA_ID" '{name:"PPE Detection",instruction:"Detect PPE violations in real time. Save violation snapshots and generate a concise risk brief and AI analysis summary.",worker_id:"vyra/ppe_detection",service_ids:[$c]}')
  AGENT_ID=$(api -X POST "$RELAY/agents" -H 'Content-Type: application/json' -d "$BODY" | jqo -r '.id // .agent.id // empty')
  [ -n "$AGENT_ID" ] || die "could not create the PPE agent"
  say "created PPE agent ($AGENT_ID) on this camera"
else
  say "reusing PPE agent ($AGENT_ID)"
fi

# ── 8. wait for detections ───────────────────────────────────────────────────
say "waiting up to ${EVENT_TIMEOUT}s for the first detection (worker downloads its model on first run)"
i=0
COUNT=0
while [ "$COUNT" -eq 0 ]; do
  COUNT=$(api "$RELAY/events/count" | jqo -r '.total // 0')
  [ "$COUNT" -gt 0 ] && break
  i=$((i + 2))
  if [ "$i" -ge "$EVENT_TIMEOUT" ]; then
    echo "[demo] no events after ${EVENT_TIMEOUT}s. Useful checks:" >&2
    echo "  docker compose logs --tail=80 worker-ppe    # model download and inference" >&2
    echo "  docker compose logs --tail=80 adapter-ppe   # frame dispatch" >&2
    echo "  docker compose logs --tail=80 relay | grep -i 'frame extraction\\|ffmpeg'" >&2
    exit 1
  fi
  sleep 2
done
say "detections are landing: $COUNT event(s) in history"

# ── 9. Timeline entry from those events ──────────────────────────────────────
PROCESSED=$(api -X POST "$RELAY/timeline/backfill" | jqo -r '.processed // 0')
MOMENTS=$(api "$RELAY/timeline/moments?limit=5" | jqo 'length')
say "timeline backfill processed $PROCESSED event(s); moments now: $MOMENTS"

# ── 10. snapshot on disk ─────────────────────────────────────────────────────
# /events answers with a bare array (the dashboard reads it the same way), not
# an object with an "events" key.
LATEST=$(api "$RELAY/events?limit=1" | jqo -r '.[0].metadata.snapshot_path // empty')
if [ -n "$LATEST" ]; then
  CODE=$(curl -s -o /dev/null -w '%{http_code}' -H "$AUTH" "$RELAY/storage/snapshots/$LATEST")
  say "latest snapshot: $LATEST (HTTP $CODE from /storage/snapshots/)"
else
  say "latest event has no snapshot_path yet (the PPE worker only saves on a gated violation)"
fi

echo
say "demo is running"
say "  dashboard: ${DASHBOARD_URL:-http://localhost:5173}"
say "  camera:    $CAM_NAME (${FPS} fps, node $NODE_ID)"
say "  events:    $COUNT"
say "  moments:   $MOMENTS"
[ "$MOMENTS" -gt 0 ] || echo "[demo] NOTE: no Timeline moments yet; the backfill needs a person box with an identity on the event" >&2
