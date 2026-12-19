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

## Deploying for real

[`docs/DEPLOYMENT.md`](docs/DEPLOYMENT.md) is the single-machine guide: what the
host needs, the three secrets and what each one protects, the first-run owner
account, pointing the box at cameras, backups and restore, and how to upgrade
without losing evidence. Start there if this is the first install.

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
- Otherwise it creates `admin@vyra.local` with a random password and writes it
  to `/var/lib/vyra/relay/first-run-admin.txt` inside the `relay_data` volume
  (mode 0600). It is never printed to the log.

```bash
docker compose exec relay cat /var/lib/vyra/relay/first-run-admin.txt
```

Store the password and delete that file. The bootstrap only runs while the
database has no users, so it will not overwrite an existing account. There is
no password-change endpoint yet: to pick a different password, set
`ADMIN_PASSWORD` before the first start and remove only the account, or start
over. Starting over means deleting the `relay_data` volume, which erases every
camera, snapshot, clip, event and Timeline record on the box, so treat it as a
last resort and back the volume up first.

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

## Clips

Every event can come with a video clip: fifteen seconds before it and
forty-five after. The relay keeps a rolling cache of short fMP4 segments per
camera and, once the post-event window has passed, concatenates the segments
covering the event into one MP4 with `ffmpeg -c copy`. Nothing is re-encoded, so
a clip costs no GPU and very little CPU. It is a copy of bytes the camera
already sent.

How it runs:

- While a camera has an agent running, the relay starts a second ffmpeg per
  camera that records the same stream into `CLIP_SEGMENT_SECONDS`-long segments
  under `storage/segments/<camera>/`. It reaches the camera through the same
  bridge the frame extractor uses, so the camera still needs no inbound port.
- The segment cache is trimmed by age (`CLIP_CACHE_SECONDS`) and by total size
  across all cameras (`CLIP_CACHE_MAX_MB`), so it stays flat between events
  instead of growing.
- When an event is persisted, the relay marks it `clip_status: pending` and
  schedules the cut for `CLIP_POST_SECONDS` after the event.
- The cut writes `storage/clips/YYYY-MM-DD/clip_<event>.mp4` and puts
  `clip_path`, `clip_status: ready` and `clip_seconds` into the event metadata,
  the same way a snapshot is attached.
- Stopping the agent stops the recorder and drops that camera's segments.

| Setting | Default | What it covers |
| --- | --- | --- |
| `CLIPS_ENABLED` | `true` | Master switch. Off means no segments and no clips |
| `CLIP_SEGMENT_SECONDS` | `2` | Segment length. Shorter gives a tighter cut, more files |
| `CLIP_CACHE_SECONDS` | `120` | How much past footage is kept per camera |
| `CLIP_CACHE_MAX_MB` | `512` | Total segment bytes across all cameras |
| `CLIP_PRE_SECONDS` | `15` | Footage before the event |
| `CLIP_POST_SECONDS` | `45` | Footage after the event |

Reading a clip:

```bash
# Status for one event (404 with {"status":"pending"} until the cut lands)
curl -H "Authorization: Bearer $TOKEN" http://localhost:8020/events/$EVENT_ID/clip

# The file itself; add &download=1 to save it instead of playing it
curl -H "Authorization: Bearer $TOKEN" \
  "http://localhost:8020/storage/clips/2026-02-11/clip_$EVENT_ID.mp4"
```

In the dashboard the clip sits next to the snapshot on the event card in
Investigate > Events: a `Clip 24s` chip that downloads it, or `Clip pending`
until the cut lands.

**What it costs on disk.** The clip is a copy of the camera's own stream at the
camera's own bitrate. The 1 fps processing rate does not shrink it: detection
samples the stream, the recorder records it. Two separate numbers:

- The rolling cache, which is flat and independent of how many events happen:
  `CLIP_CACHE_SECONDS x bitrate`, so 120 s at 2 Mbps is about 30 MB per camera.
  With the default `CLIP_CACHE_MAX_MB` of 512 that cache holds roughly 16
  cameras at 2 Mbps before it starts evicting early.
- The clips themselves: one 60 s window at the camera's bitrate. At 2 Mbps that
  is about 15 MB per event; at the 1.15 Mbps of the 1280x720 demo stream,
  about 8.6 MB. A camera producing 20 events a day costs roughly 300 MB a day
  at 2 Mbps, 9 GB a month. 100 events a day is about 1.5 GB a day.

Clips die with their events. The retention sweep below deletes the clip file and
its row whenever it deletes the event, and an evidence lock protects both.

Two honest limits. The cut is segment-aligned, because nothing is re-encoded, so
a 60 s window comes out at 60 s plus up to one segment (the measured 10 s window
produced a 12 s clip from six 2 s segments). And the cache is memory-of-the-moment:
an event older than `CLIP_CACHE_SECONDS` that the relay did not see live, and
anything from before a relay restart, has no segments left to cut.

## Security

What this box does to protect itself, and what you have to set.

**Both secrets are required.** `JWT_SECRET` signs session tokens and the signed
snapshot/clip URLs, so a placeholder makes both forgeable: the relay refuses to
start with the old `change-me-in-production` value, with an empty one, or with
anything shorter than 16 characters.

```bash
openssl rand -hex 32        # JWT_SECRET
```

`WORKER_SECRET` authenticates three hops: a
worker registering with the relay, the relay-side adapter registering with the
engine, and a Python worker registering with the engine. It must be at least 16
characters and cannot be the old `change-me` placeholder: the relay, the engine
and the adapter all refuse to start without a real one.

```bash
openssl rand -hex 24        # put the result in .env as WORKER_SECRET
```

If you are upgrading an existing install, add `WORKER_SECRET` to `.env` before
you pull: Compose now stops with "set WORKER_SECRET in .env" rather than
defaulting, and the relay, engine and adapter exit on the placeholder. Set the
same value in every service; Compose passes it to all of them.

**WebSocket origins are checked.** `DASHBOARD_URL` is the default allowlist;
`ALLOWED_ORIGINS` adds more (comma separated, `scheme://host[:port]`). A browser
origin that is not on the list is rejected on `/client/connect`,
`/node/connect` and `/worker/connect`. A connection with no `Origin` header at
all is a native client (node agent, worker, curl) and is allowed, but it still
has to authenticate: the worker socket now demands `WORKER_SECRET` in its
registration frame, and the engine rejects an `i_am_server` registration without
it.

**Camera passwords are encrypted at rest.** With `CREDENTIAL_KEY` set, every
camera password is stored as AES-256-GCM ciphertext (`enc:v1:...`) and decrypted
only in memory when the relay builds an RTSP URL. Without the key the relay
still runs and still reads rows written by an older build, but it refuses to
save a new camera password rather than writing one in the clear: creating or
editing a camera answers with an error naming `CREDENTIAL_KEY`.

```bash
openssl rand -base64 32       # put the result in .env as CREDENTIAL_KEY
```

Upgrading: set `CREDENTIAL_KEY`, restart, and the relay re-encrypts every
plaintext camera row on startup and logs how many it rewrote. Keep the key: a
stored password cannot be decrypted without it, and losing it means re-entering
each camera's password. Changing the key has the same effect.

**Snapshot and clip URLs are signed, not token-bearing.** The session JWT is no
longer accepted in a query string, so it cannot leak into access logs, browser
history or referrers. Instead the dashboard asks the relay for a URL for one
object and gets a link that carries an expiry and an HMAC over that object's
kind and path:

```bash
curl -X POST -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"kind":"snapshot","path":"2026-02-11/snapshot_ab12.jpg"}' \
  http://localhost:8020/storage/sign
# {"url":"/storage/snapshots/2026-02-11/snapshot_ab12.jpg?exp=...&sig=...","expires_at":"..."}
```

A signed URL is valid for 10 minutes, works only for the object it names, and
cannot be replayed against a clip or another snapshot. The signing key is
derived from `JWT_SECRET`, so rotating that secret invalidates every signed URL.
`GET /storage/snapshots/...` and `GET /storage/clips/...` still accept a normal
`Authorization` header for curl and API clients. Both now send
`Cache-Control: private`, so no shared cache holds a snapshot.

If you had bookmarked a snapshot URL with `?token=`, it will 401 now: reload the
dashboard, which mints a fresh signed URL.

**Media follows camera ownership.** A snapshot or clip belongs to one camera,
and a camera belongs to one account. A signed URL is only minted for the camera's
owner, the signature binds the account and the camera as well as the file, and
the media handlers re-check ownership on every request, so moving a camera to
another account invalidates URLs that are already out there. `GET /cameras` lists
only the requester's cameras, so the dashboard never offers one whose evidence it
cannot open. An object the relay cannot attribute to a camera is not served at
all.

Two consequences worth knowing before you add a second account:

- Cameras are per-owner now. A second account starts with no cameras and cannot
  see or fetch the first account's evidence. There is no sharing model yet, so
  each account has its own cameras and their media.
- Events, sightings, persons and the timeline are still workspace-wide: they are
  not filtered by camera ownership, so a second account can see that an event
  happened on a camera it cannot open the snapshot for. Per-camera sharing (and
  scoping those feeds) is the next step, not something this release claims.

**Alert webhooks carry a fetchable snapshot URL.** The webhook payload gained
`snapshot_signed_url`: a 24-hour signed link scoped to the camera's owner, so a
receiver can fetch the image without a session. `snapshot_url` is unchanged (the
relative path) for consumers that already join it with their own relay base. Set
`PUBLIC_API_URL` (for example `https://cam.example.com`) to make the signed link
absolute; without it the link is relative to the relay.

**Roles: owner, admin, viewer.** The first account on a fresh install is the
`owner`. Accounts created through signup start as `viewer`, which is read-only:
a viewer can read events, cameras and evidence it owns, sign a media URL for a
camera it can see, and nothing else. Any non-GET request outside a small
allowlist (login, signup, logout, media signing, worker snapshot upload) is
refused with 403 for a viewer. Every entry on that allowlist authenticates
itself inside its handler, because the gate skips it: the sign-in routes take a
credential, media signing calls the session check, and the snapshot upload
requires the worker secret. Authorizing a node writes its owner, so it is not on
the allowlist and additionally requires an owner or admin inside the handler.
`owner` and `admin` can change the box; only an `owner` can change roles, and the
last owner cannot be demoted.

```bash
# who is on this box
curl -H "Authorization: Bearer $TOKEN" http://localhost:8020/users

# make an account an admin (owner only)
curl -X PATCH -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"role":"admin"}' http://localhost:8020/users/2/role
```

Roles are checked at the HTTP boundary and again where camera access is decided,
so an admin can open any camera on the box while a viewer only reaches the
cameras it owns. Upgrading an existing database adds the column and makes the
oldest account the owner, which is the account bootstrap created.

**The first-run admin password is never logged.** On a fresh database the relay
writes it to `<APP_DIR>/first-run-admin.txt` (mode 0600) and logs only the path.
If that file cannot be written the relay refuses to start, rather than creating
an account whose password nobody can read. Read it, then delete it, or set
`ADMIN_EMAIL` and `ADMIN_PASSWORD` before the first start and skip the file
entirely.

## Retention

The box deletes what it no longer needs on a timer, and on demand:

| Setting | Default | What it covers |
| --- | --- | --- |
| `SNAPSHOT_RETENTION_DAYS` | 7 | JPEG snapshots in `storage/snapshots/YYYY-MM-DD/` |
| `EVENT_RETENTION_DAYS` | 30 | `agent_events` and the Timeline sightings derived from them |
| `ALERT_RETENTION_DAYS` | 30 | `alert_deliveries` rows |
| (events) | - | Clips in `storage/clips/` go with the event they belong to |
| `RETENTION_SWEEP_INTERVAL_MINUTES` | 360 | How often the sweep runs (the first one a minute after boot) |
| `RETENTION_ENABLED` | true | Set false to turn the whole policy off |

`0` days means keep that class forever.

**Evidence locks win.** Anything a live Timeline evidence lock points at is
never deleted, and neither is the event behind it: the sweep resolves locked
moments to their events and snapshot files first and skips them. An expired lock
protects nothing. Snapshots are pruned file by file, not directory by directory,
so one locked file does not pin a whole day and one unlocked file does not take a
locked one with it.

Every sweep logs what it removed:

```
[Retention] Sweep done in 12ms: 84 snapshot(s) (12.4 MB), 1203 event(s),
  980 sighting(s), 1198 clip(s), 12 alert record(s) removed; 3 event(s) and
  3 snapshot(s) held by evidence locks
```

Inspect or trigger it:

```bash
curl -H "Authorization: Bearer $TOKEN" http://localhost:8020/system/retention
curl -X POST -H "Authorization: Bearer $TOKEN" http://localhost:8020/system/retention/sweep
```

## Configuration

`.env` in the repository root is read by Compose. `.env.example` lists every
value. The important ones:

| Variable | Default | Meaning |
| --- | --- | --- |
| `JWT_SECRET` | none (required) | Signs session tokens and the signed media URLs. At least 16 characters; the relay refuses to start without it. |
| `WORKER_SECRET` | none (required) | Shared secret between relay, engine and workers. At least 16 characters; the relay and engine refuse to start without it. |
| `ADMIN_EMAIL` / `ADMIN_PASSWORD` / `ADMIN_NAME` | empty | First-run account; only used on an empty database |
| `SIGNUP_ENABLED` | `false` | Allow `POST /auth/register` |
| `ALLOWED_ORIGINS` | empty | Extra WebSocket origins, comma separated; `DASHBOARD_URL` is always allowed |
| `PUBLIC_API_URL` | empty | Public base URL for outbound links (the signed snapshot URL in an alert) |
| `CREDENTIAL_KEY` | empty | Encrypts camera passwords at rest. Empty means camera passwords cannot be saved |
| `DEFAULT_PROCESSING_FPS` | `5` | Detection rate for new cameras (1 – 60) |
| `CV_FRAME_BATCH_SIZE` | `4` | Frames per dispatch |
| `SNAPSHOT_RETENTION_DAYS` | `7` | Snapshot retention, enforced by the sweep |
| `EVENT_RETENTION_DAYS` | `30` | Event and Timeline sighting retention |
| `RETENTION_SWEEP_INTERVAL_MINUTES` | `360` | Sweep cadence |
| `CLIPS_ENABLED` | `true` | Record event clips at all |
| `CLIP_SEGMENT_SECONDS` | `2` | Cached segment length |
| `CLIP_CACHE_SECONDS` / `CLIP_CACHE_MAX_MB` | `120` / `512` | Rolling segment cache, by age and total size |
| `CLIP_PRE_SECONDS` / `CLIP_POST_SECONDS` | `15` / `45` | Clip window around the event |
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

**No account to log in with** — the bootstrap only runs on an empty database, so
an existing install keeps its existing account. The generated first-run password
is in `/var/lib/vyra/relay/first-run-admin.txt` inside the `relay_data` volume
(`docker compose exec relay cat /var/lib/vyra/relay/first-run-admin.txt`), never
in the log. Deleting the `relay_data` volume does force a fresh bootstrap, but it
also deletes every camera, snapshot, clip, event and Timeline record on the box,
so it is a last resort, not a login fix.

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
- Clips are single-camera and cut at segment boundaries, so a clip is the window
  plus up to one segment. There is no cross-camera clip stitching.
- A clip needs the relay to have been recording when the event happened: events
  from before a restart, or older than the segment cache, have no clip.
- Single-user ownership: no roles, teams or per-camera sharing.
- Camera media is per-owner (admins see all), but there is no per-camera sharing:
  no way to give one viewer access to one camera short of making it the owner or
  giving it a managing role. Events, sightings, persons and the timeline are
  still workspace-wide rather than filtered per camera.
- The dashboard does not hide controls a viewer cannot use yet; the API refuses
  them with 403, so the UI shows the action and then the error.

## License

`application/` and `engine/` are AGPL-3.0. If you run a modified version as a
network service, the license requires you to offer the source.
