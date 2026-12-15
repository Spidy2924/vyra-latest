# VYRA

VYRA is a self-hosted AI camera platform. A Go relay serves the API, keeps the
database, holds the frame store and streams video to the browser. A Solid/Vite
dashboard is the UI. A Bun engine dispatches inference jobs, and Python workers
run the models (PPE detection, person detection, face recognition, VLM
description, embeddings, RAG reranking, Ask-AI).

It runs without a GPU. Every worker on the product path picks `cpu` on its own
when no CUDA device is present; the CPU build is the default in this tree.

## Requirements

- Docker Engine with Compose v2 (the documented path), or
- for local development: Go 1.24+ with a C compiler, Bun, Python 3.12, `uv`

A CUDA GPU is optional. With one, raise the frame rates and model sizes (see
[Running without a GPU](#running-without-a-gpu) for the knobs).

## See it working in one command (no GPU, no camera)

```bash
./demo/run-demo.sh
```

That builds and starts the relay, dashboard, engine, one CPU CV worker, a
synthetic RTSP camera and a node, then drives the public API to create a camera
and a PPE agent, and waits for the first detections. It ends by printing the
event count, the snapshot path and the Timeline moments it created.

What the demo actually is:

- `demo-rtsp` is mediamtx plus an ffmpeg publisher looping a photo of two
  riders without helmets (`engine/no_hardhat.jpeg`) as a 720p RTSP stream.
  No camera hardware, no network video source.
- `demo-node` is the real `unblink` node binary. It connects to the relay with
  an enrolled token and proxies the RTSP TCP stream, exactly as a node on a
  customer site would.
- The relay pulls that stream through the node, runs ffmpeg to cut JPEG frames
  at the camera's `processing_fps`, and dispatches them to the PPE worker.
- The worker runs the real PPE checkpoint on CPU, saves a snapshot with boxes,
  and posts the event. It reaches history, the snapshot is served from
  `/storage/snapshots/`, and the Timeline picks it up.

The first run downloads the PPE checkpoint (about 52 MB) plus the CPU torch
wheels for the worker image (about 1.5 GB of image). Later runs reuse both.

```bash
./demo/run-demo.sh --mock   # same wiring, no model: fake boxes, proves the plumbing
```

`--mock` swaps the PPE worker for `demo/mock_worker.py`, which returns made-up
detections. Use it when a model download fails or when you want to know whether
a problem is in the pipeline or in the model.

To watch the fake camera: `ffplay rtsp://localhost:8554/demo`. Stop everything
with `docker compose -f docker-compose.yml -f docker-compose.demo.yml down`.

## Quick start (Docker, no GPU)

```bash
git clone <your-repo-url> VYRA
cd VYRA
cp .env.example .env
# edit .env: set JWT_SECRET and WORKER_SECRET, and ADMIN_PASSWORD if you want
# to choose your own first password
docker compose --profile core --profile cv up -d --build
```

Open:

- Dashboard: http://localhost:5173
- Relay API: http://localhost:8020 (`GET /flags` is the health check)

### The first login

Signups are disabled by default, so the relay creates the first account on an
empty database:

- If `ADMIN_EMAIL` / `ADMIN_PASSWORD` are set in `.env`, that account is created.
- Otherwise it creates `admin@vyra.local` with a random password, prints the
  password once in the relay log, and writes it to
  `/var/lib/vyra/relay/first-run-admin.txt` inside the `relay_data` volume
  (mode 0600).

```bash
docker compose logs relay | grep -i bootstrap
docker compose exec relay cat /var/lib/vyra/relay/first-run-admin.txt
```

Store the password and delete that file. The bootstrap only runs while the
database has no users, so it will not overwrite an existing account. There is
no password-change endpoint yet: to pick a different password, set
`ADMIN_PASSWORD` before the first start or remove the relay volume and start
again.

To add more accounts, set `SIGNUP_ENABLED=true` temporarily and use the
dashboard's register form (or `POST /auth/register`), then set it back to
`false`.

### Profiles

| Profile | Services |
| --- | --- |
| `core` | relay (API + WebSocket), dashboard, engine |
| `cv` | CV adapters and Python workers: PPE, person detection, VLM, face |
| `llm` | Ask-AI worker (`google/gemma-3-1b-it`) |
| `gpu` | extra tag on the same workers; nothing GPU-specific is required |

```bash
docker compose --profile core up -d --build                    # platform only
docker compose --profile core --profile cv up -d --build       # + CV
docker compose --profile core --profile cv --profile llm up -d --build
docker compose down
```

Persistent relay state lives in the `relay_data` volume, not in the checkout.
`docker-compose.resilient.yml` is an overlay that adds `restart: unless-stopped`
to every service:

```bash
docker compose -f docker-compose.yml -f docker-compose.resilient.yml up -d
```

## Running without a GPU

The defaults in this tree are sized for CPU:

| Knob | Where | CPU default | GPU value |
| --- | --- | --- | --- |
| Detection rate per camera | `DEFAULT_PROCESSING_FPS` (relay), then per camera in Settings | 5 | 15 – 20 |
| Person detector | `MODEL_ID` (worker-objdet) | `yolov8n.pt` | `yolov8m.pt` |
| Person detector input | `OBJECT_DET_IMG_SIZE` | 640 | 960 |
| PPE input | `PPE_IMG_SIZE` | 640 | 640 |
| Frames per dispatch | `CV_FRAME_BATCH_SIZE` (relay) | 4 | 10 |
| Worker batch | `MAX_BATCH_SIZE` per worker in `docker-compose.yml` | 4 | 32 – 64 |
| Jobs in flight per adapter | `MAX_IN_FLIGHT` / `MAX_QUEUE_SIZE` | 1 / 16 | 4 / 64 |

Camera detection rates accept anything from 1 to 60 fps (`processing_fps` on
the camera, or `PATCH /system/frame-interval` with `{"fps": 1}` to set them all
at once). Below 15 fps the UI and API both accept the value now.

The PPE detector is a fine-tuned yolov8m checkpoint
(`hf://Hexmon/vyra-yolo-ppe-detection/best.pt`). There is no nano version with
those 14 classes, so on CPU the win comes from input size and frame rate. If
torch inference is too slow, point `PPE_MODEL_ID` at
`hf://Hexmon/vyra-yolo-ppe-detection/best.onnx`, which runs the same weights
through onnxruntime.

The VLM worker (`worker_vlm.py`, SmolVLM2) is the one piece that is genuinely
impractical on CPU: it needs about 9 GB of RAM and takes over a minute per
image. Leave the `cv` VLM worker scaled to 0 on a CPU box, or accept that it
describes frames very slowly.

### Switching to CUDA wheels

`engine/py/pyproject.toml` pins torch, torchvision and torchaudio to the
`pytorch-cpu` index. To build for a GPU box, change those three source markers
to `pytorch-cu128` (the index is already declared) and run `uv lock` in
`engine/py`. Nothing in the worker code needs changing; device selection is
automatic.

## Alerts

The relay pushes events out to a webhook and, if SMTP is configured, email. It
fires for the same events that get written to history, so the alert and the
record can never disagree.

Configure it in **Settings > Alerts** in the dashboard (webhook URL, optional
signing secret, minimum severity, email recipient), or seed it from `.env` on
first run with `ALERT_WEBHOOK_URL`, `ALERT_WEBHOOK_SECRET`,
`ALERT_MIN_SEVERITY` (low, medium or high, default medium) and `ALERT_EMAIL_TO`.
The UI value wins after the first save.

What gets sent:

```json
{
  "event_id": "a6e2e58d-...",
  "agent_id": "9e03e644-...",
  "camera_id": "de88088f-...",
  "severity": "medium",
  "event_kind": "ppe_violation",
  "activity_brief": "Person detected without a hardhat",
  "violation_count": 1,
  "violation_labels": ["NO-Hardhat"],
  "snapshot_url": "/storage/snapshots/2026-12-15/snapshot_719a54a4.jpg",
  "snapshot_path": "2026-12-15/snapshot_719a54a4.jpg",
  "created_at": "2026-12-15T10:00:00Z",
  "source": "webhook"
}
```

Headers: `X-VYRA-Event`, `X-VYRA-Severity`, and, when a secret is set,
`X-VYRA-Signature: sha256=<hex hmac of the raw body>`. The body is sent
byte-for-byte, so verify the signature against the raw request body, not a
re-serialised copy.

Delivery behaviour:

- Severity below `min_severity` is dropped. An event with no severity counts as
  medium, so a worker that omits the field does not silence a violation.
- Three attempts per alert, with 1s and 5s backoff, 10 second timeout per
  request. A 2xx is success; anything else is a failure.
- Every attempt is recorded in `alert_deliveries` and shown in the Alerts tab
  under "Recent deliveries", with the last error. A failed alert is visible
  there and in the relay log (`[Alerts] ... failed (attempt 2/3)`), not silent.
- `Send test alert` in the Alerts tab posts a synthetic payload and reports the
  result immediately.

Email needs `SMTP_HOST`, `SMTP_PORT` (default 587), `SMTP_USERNAME`,
`SMTP_PASSWORD` and `SMTP_FROM` in the relay environment, plus a recipient in
the Alerts tab (or `ALERT_EMAIL_TO`). Without SMTP configured, an email
recipient produces a recorded failure rather than silence.

## Configuration

`.env` in the repository root is read by Compose. `.env.example` lists every
value. The important ones:

| Variable | Default | Meaning |
| --- | --- | --- |
| `JWT_SECRET` | `change-me-in-production` | Signs session tokens. Set it. |
| `WORKER_SECRET` | `change-me` | Shared secret between engine and workers. Set it. |
| `ADMIN_EMAIL` / `ADMIN_PASSWORD` / `ADMIN_NAME` | empty | First-run account; only used on an empty database |
| `SIGNUP_ENABLED` | `false` | Allow `POST /auth/register` |
| `DEFAULT_PROCESSING_FPS` | `5` | Detection rate for new cameras (1 – 60) |
| `CV_FRAME_BATCH_SIZE` | `4` | Frames per dispatch |
| `SNAPSHOT_RETENTION_DAYS` | `7` | Setting exists; nothing deletes snapshots yet |
| `DASHBOARD_URL` | `http://localhost:5173` | Used for CORS and links |
| `VITE_RELAY_API_URL` | `http://localhost:8020` | Baked into the dashboard at build time |
| `LLM_MODEL_ID` | `google/gemma-3-1b-it` | Ask-AI model |
| `ALERT_WEBHOOK_URL` | empty | Seeds the alert webhook on first run; the Alerts tab owns it after that |
| `ALERT_MIN_SEVERITY` | `medium` | low, medium or high |
| `ALERT_EMAIL_TO` | empty | Email recipient for alerts |
| `SMTP_HOST` / `SMTP_PORT` / `SMTP_USERNAME` / `SMTP_PASSWORD` / `SMTP_FROM` | empty / 587 | SMTP for alert email |

The relay refuses to start without `APP_DIR`, `FRAME_INTERVAL_SECONDS`,
`RELAY_PORT`, `API_PORT` and `DASHBOARD_URL`; Compose sets all of them.

## Local development

Relay (needs cgo: `gcc` and `libc` headers, because the SQLite driver is cgo):

```bash
cd application/relay
CGO_ENABLED=1 go build -tags sqlite_fts5 -o /tmp/relay ./cmd/relay
CGO_ENABLED=1 go test -tags sqlite_fts5 ./...

APP_DIR=/tmp/vyra-relay \
FRAME_INTERVAL_SECONDS=0.2 RELAY_PORT=9020 API_PORT=8020 \
DASHBOARD_URL=http://localhost:5173 \
/tmp/relay
```

`-tags sqlite_fts5` is required: the knowledge-base index is an FTS5 virtual
table and is skipped without the tag.

Dashboard:

```bash
cd application/app
bun install
bun run dev
```

Engine:

```bash
cd engine
bun install
bun run start
```

Python workers (CPU wheels, no CUDA):

```bash
cd engine/py
uv sync --no-dev
uv run python -m worker_object_detection
uv run python -m worker_ppe
```

The first CV run downloads model weights (yolov8n is a few MB; the PPE
checkpoint is about 52 MB; SmolVLM2 is several GB).

## Troubleshooting

**`Binary was compiled with 'CGO_ENABLED=0', go-sqlite3 requires cgo to work.
This is a stub`** — the relay was built without cgo. Build with
`CGO_ENABLED=1` and a C compiler present. `application/relay/Dockerfile` does
this already.

**`no such module: fts5`** in the relay log — the binary was built without
`-tags sqlite_fts5`. Knowledge-base search falls back to `LIKE` until you
rebuild with the tag.

**No account to log in with** — the bootstrap only runs on an empty database.
Check `docker compose logs relay | grep -i bootstrap`, or delete the
`relay_data` volume and start again with `ADMIN_EMAIL` and `ADMIN_PASSWORD`
set.

**Cameras drop frames** — lower `processing_fps` for that camera (1 – 5 on
CPU), or lower `OBJECT_DET_IMG_SIZE` to 480.

**Worker exits immediately** — check `docker compose logs worker-ppe`. Model
downloads need outbound network on first run.

## Repository layout

```
application/relay     Go relay: HTTP API, WebSocket, SQLite, frame store, WebRTC
application/app       Solid/Vite dashboard
application/node      Go node library used by the relay (replace target in go.mod)
engine                Bun engine: worker registry and job dispatch
engine/py             Python inference workers and their pyproject
deploy                Kubernetes placeholders
scripts               Helper scripts for local runs and smoke tests
docs                  Design notes
```

## How the demo maps to a real install

The demo adds three services on top of the platform and changes nothing about
the pipeline. On a real install you replace `demo-rtsp` with your cameras, run
`demo-node` (or the packaged node) on the network that can reach them, and
create cameras that point at their RTSP addresses. `demo-init` is only there to
avoid clicking through the UI: the same steps are "log in, add a camera, add a
PPE agent" in the dashboard.

## Known gaps

These are known and not fixed in this tree:

- Alerts are webhook and email only. No SMS, push or chat integrations yet.
- Snapshots only, no video clips. Retention settings are parsed but nothing
  deletes old data yet.
- Single-user ownership: no roles, teams or per-camera sharing.
- Camera credentials are stored in plaintext in SQLite, and snapshot URLs carry
  the session token in the query string. Run this on a trusted network.

## License

`application/` and `engine/` are AGPL-3.0. If you run a modified version as a
network service, the license requires you to offer the source.
