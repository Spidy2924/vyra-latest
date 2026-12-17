#!/usr/bin/env bash
# One command demo: a synthetic camera, a node, the relay, the engine, one CV
# worker, and a check that detections reach history and the Timeline.
#
#   ./demo/run-demo.sh          real PPE worker on CPU (downloads ~60 MB of weights)
#   ./demo/run-demo.sh --mock   no model; fake boxes, proves the plumbing only
#
# Requirements: Docker with Compose v2, about 4 GB of free disk for the images.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

MODE="real"
for arg in "$@"; do
  case "$arg" in
    --mock) MODE="mock" ;;
    -h|--help)
      sed -n '2,9p' "$0" | sed 's/^# \{0,1\}//'
      exit 0
      ;;
    *) echo "unknown argument: $arg" >&2; exit 2 ;;
  esac
done

COMPOSE=(docker compose -f docker-compose.yml -f docker-compose.demo.yml)
STATE_DIR="$ROOT/demo/state"
mkdir -p "$STATE_DIR"
rm -f "$STATE_DIR/node.json" "$STATE_DIR/camera.json"

# ── .env ─────────────────────────────────────────────────────────────────────
if [ ! -f .env ]; then
  echo "[demo] no .env found; creating one from .env.example"
  cp .env.example .env
  if command -v openssl >/dev/null 2>&1; then
    jwt=$(openssl rand -hex 32)
    worker=$(openssl rand -hex 32)
    cred=$(openssl rand -base64 32 | tr -d '\n')
  else
    jwt=$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')
    worker=$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')
    cred=$(head -c 32 /dev/urandom | base64 | tr -d '\n')
  fi
  sed -i.bak "s|^JWT_SECRET=.*|JWT_SECRET=$jwt|; s|^WORKER_SECRET=.*|WORKER_SECRET=$worker|; s|^CREDENTIAL_KEY=.*|CREDENTIAL_KEY=$cred|" .env
  rm -f .env.bak
  if grep -q '^ADMIN_PASSWORD=$' .env; then
    sed -i.bak "s|^ADMIN_PASSWORD=.*|ADMIN_PASSWORD=vyra-demo-password|" .env
    rm -f .env.bak
    echo "[demo] set ADMIN_PASSWORD=vyra-demo-password in .env (change it later)"
  fi
fi

env_value() {
  # last assignment wins, ignoring comments and surrounding quotes
  grep -E "^$1=" .env | tail -n1 | cut -d= -f2- | sed -e 's/^"//' -e 's/"$//' -e "s/^'//" -e "s/'$//"
}

ADMIN_EMAIL="$(env_value ADMIN_EMAIL)"; ADMIN_EMAIL="${ADMIN_EMAIL:-admin@vyra.local}"
ADMIN_PASSWORD="$(env_value ADMIN_PASSWORD)"

if [ -z "$ADMIN_PASSWORD" ]; then
  echo "[demo] ADMIN_PASSWORD is empty in .env."
  echo "[demo] Either set one in .env, or read the generated password from the file"
  echo "[demo] the relay writes on first run (it is never logged):"
  echo "[demo]   docker compose exec relay cat /var/lib/vyra/relay/first-run-admin.txt"
  echo "[demo] Then put it in .env as ADMIN_PASSWORD and run this again."
  exit 1
fi

# ── build and start ──────────────────────────────────────────────────────────
WORKER_SERVICE="worker-ppe"
if [ "$MODE" = "mock" ]; then
  WORKER_SERVICE="demo-mock-worker"
fi

echo "[demo] building and starting: relay, app, engine, adapter-ppe, $WORKER_SERVICE, demo-rtsp, demo-node"
"${COMPOSE[@]}" up -d --build relay app engine adapter-ppe "$WORKER_SERVICE" demo-rtsp demo-node

echo "[demo] waiting for the relay to report healthy"
for i in $(seq 1 90); do
  if "${COMPOSE[@]}" exec -T relay curl -fsS http://127.0.0.1:8020/flags >/dev/null 2>&1; then
    break
  fi
  if [ "$i" -eq 90 ]; then
    echo "[demo] relay did not become healthy; check: docker compose logs relay" >&2
    exit 1
  fi
  sleep 2
done

# ── enroll the node ─────────────────────────────────────────────────────────
echo "[demo] enrolling the demo node for $ADMIN_EMAIL"
NODE_JSON="$("${COMPOSE[@]}" exec -T relay relay node enroll --email "$ADMIN_EMAIL" --name "Demo Node" --json | tr -d '\r')"
echo "$NODE_JSON" > "$STATE_DIR/node.json"
NODE_ID="$(echo "$NODE_JSON" | sed -n 's/.*"node_id":"\([^"]*\)".*/\1/p')"
if [ -z "$NODE_ID" ]; then
  echo "[demo] node enrollment failed: $NODE_JSON" >&2
  exit 1
fi
echo "[demo] node id: $NODE_ID"

# ── wire it up and prove it works ───────────────────────────────────────────
echo "[demo] running the init container (camera, agent, first detections)"
# No --rm: the container's own log is the only record of what it asserted, and
# removing it is what left earlier failures with nothing to read. `down -v`
# still removes it at teardown. The output is also kept in demo/state/init.log.
mkdir -p demo/state
if ! "${COMPOSE[@]}" run --no-deps demo-init 2>&1 | tee demo/state/init.log; then
  status=${PIPESTATUS[0]}
  echo "[demo] init failed (exit $status); its last lines, and the stages:" >&2
  # Annotations, so a red run explains itself without anyone fetching the log.
  tail -n 8 demo/state/init.log | while IFS= read -r line; do
    [ -n "$line" ] && printf '::error::demo-init: %s\n' "$(printf '%s' "$line" | tr '\r' ' ' | sed 's/%/%25/g')"
  done
  # --profile '*' because every platform service lives in a profile, and compose
  # answers "no such service" for one that is not enabled.
  for svc in relay engine adapter-ppe "$WORKER_SERVICE" demo-node demo-init; do
    echo "--- $svc ---" >&2
    docker compose --profile '*' -f docker-compose.yml -f docker-compose.demo.yml \
      logs --no-color --tail=25 "$svc" >&2 || true
  done
  exit 1
fi

cat <<EOF

[demo] stack is still running.
  dashboard : ${DASHBOARD_URL:-http://localhost:5173}
  relay API : http://localhost:8020
  rtsp      : rtsp://localhost:8554/demo   (ffplay to watch the fake camera)
  node id   : $NODE_ID

  follow the pipeline : docker compose logs -f relay adapter-ppe worker-ppe
  stop everything     : docker compose -f docker-compose.yml -f docker-compose.demo.yml down
EOF
