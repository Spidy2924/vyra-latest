# Deploying VYRA on a single machine

This is the guide for one install: one Linux machine, one Docker Compose stack,
one team using it. It takes you from a bare server to a running system, then
through cameras, backups and upgrades. It assumes you have never seen this
repository before.

If you are deploying without internet access, read
[`deploy/AIRGAP_DEPLOYMENT.md`](../deploy/AIRGAP_DEPLOYMENT.md) alongside this
guide.

---

## 1. What you need before you start

**The machine**

| Item | Minimum | Notes |
| --- | --- | --- |
| OS | Linux with Docker Engine 24+ and Compose v2 | `docker compose version` must work |
| CPU | 4 cores | Detection runs on CPU by default |
| RAM | 8 GB | 16 GB if you run the Ask-AI worker |
| Disk | 40 GB free | Evidence grows with cameras, FPS and retention; see §7 |
| GPU | none | Optional; the same images use CUDA when it is present |

**Network**

- Inbound TCP 5173 (dashboard), 8020 (HTTP API, including the `/flags` health
  check), and 9020 (WebSocket for nodes and workers), when clients connect
  directly. Behind a reverse proxy, route the dashboard and HTTP API, and make
  the WebSocket endpoint reachable by nodes and workers through the proxy or
  directly.
- Outbound internet for the first build, unless you follow the air-gap guide.
- The cameras must be reachable from this machine over RTSP or MJPEG. Test that
  before anything else:

  ```bash
  ffprobe -v error -rtsp_transport tcp -i 'rtsp://user:pass@10.0.0.11:554/stream1' -show_entries stream=codec_name
  ```

  If that does not print a codec, VYRA will not see the camera either.

**The checkout**

```bash
git clone <your-repo-url> VYRA
cd VYRA
```

---

## 2. Create the secrets

Secrets are read from a `.env` file next to `docker-compose.yml`, and `.env`
must never be committed. Set `JWT_SECRET` and `WORKER_SECRET` before the first
start. The relay refuses to start with a placeholder or short value for either.
Set `CREDENTIAL_KEY` before saving any camera passwords. The relay can start
without it, but it will refuse to save camera passwords until the key is set.

```bash
cp .env.example .env
```

| Variable | What it protects | How to generate |
| --- | --- | --- |
| `JWT_SECRET` | session tokens, and the signatures on snapshot/clip URLs | `openssl rand -hex 32` |
| `WORKER_SECRET` | the engine and every CV worker; the engine will not start without it | `openssl rand -hex 24` |
| `CREDENTIAL_KEY` | camera passwords, encrypted at rest (AES-256-GCM) | `openssl rand -base64 32` |

Three more are worth setting now:

```ini
# Who the first account is. Only used while the database has no users.
ADMIN_EMAIL=you@your-company.com
# Leave empty to have a password generated; read it in §4.
ADMIN_PASSWORD=

# The address people type into a browser. It also becomes the allowed WebSocket
# origin, so getting it wrong breaks live video and nothing else.
DASHBOARD_URL=http://vyra.internal:5173
VITE_RELAY_API_URL=http://vyra.internal:8020
```

If you put a reverse proxy with TLS in front, set `DASHBOARD_URL` to the
public dashboard origin and `VITE_RELAY_API_URL` to the API URL the browser can
reach. Make the proxy route HTTP API traffic on 8020 and the node/worker
WebSocket on 9020, or make those endpoints reachable directly. Add any other
dashboard origin to `ALLOWED_ORIGINS` (comma separated). `VITE_RELAY_API_URL`
is compiled into the dashboard at build time, so change it before the first
`docker compose build`, or rebuild the `app` service afterwards.

Store a copy of `.env` somewhere safe. Losing `JWT_SECRET` logs everyone out;
losing `CREDENTIAL_KEY` makes the stored camera passwords unreadable and you
will have to re-enter them.

---

## 3. Start the stack

```bash
# Platform only: relay, dashboard, engine. No detection yet.
docker compose --profile core up -d --build

# Platform plus the detection workers (CPU path).
docker compose --profile core --profile cv up -d --build
```

The first build compiles the relay, the dashboard and the Python workers; it
takes a while. After that, `up -d` is seconds.

Check that it came up:

```bash
docker compose ps                        # every service "running" or "healthy"
curl -fsS http://localhost:8020/flags    # prints JSON, not an error
docker compose logs --tail=50 relay
```

The dashboard is on <http://localhost:5173>. If the page loads but says it
cannot reach the API, `VITE_RELAY_API_URL` is wrong for the browser's point of
view, not the server's.

Profiles are how optional parts are switched on:

| Profile | What it adds |
| --- | --- |
| `core` | relay, dashboard, engine. Required. |
| `cv` | the detection workers and their adapters: PPE, object detection, VLM, face |
| `llm` | the Ask-AI worker and its embedding and reranking workers |
| `gpu` | the same workers, built for CUDA |

---

## 4. The first account

The relay creates one owner account the first time it starts against an empty
database. It writes the password to a file inside the relay volume, readable
only by its owner, and never to the log:

```bash
docker compose exec relay cat /var/lib/vyra/relay/first-run-admin.txt
```

Sign in with that email and password, then delete the file:

```bash
docker compose exec relay rm /var/lib/vyra/relay/first-run-admin.txt
```

There is no password-change screen yet. If you would rather choose the password
yourself, set `ADMIN_PASSWORD` in `.env` before the very first start. Changing it
later means editing the account in the database, so decide now.

**Roles.** The first account is the `owner`. Accounts created through signup are
`viewers`: they can see everything they are allowed to see and change nothing.
An owner can promote someone to `admin` (same powers as owner for day-to-day
work) with:

```bash
curl -X PATCH http://localhost:8020/users/<id>/role \
  -H "Authorization: Bearer <owner token>" \
  -H 'Content-Type: application/json' \
  -d '{"role":"admin"}'
```

Signup is off by default (`SIGNUP_ENABLED=false`). Turn it on only while you are
creating accounts, then turn it off again.

---

## 5. Point it at cameras

1. **Create a node.** Control → Nodes → *Create Node*. A node is a supervised
   process group that pulls frames from the cameras assigned to it.
2. **Add a camera.** Control → Cameras → *Add Camera*:

   | Field | Example | Notes |
   | --- | --- | --- |
   | Name | `Gate North` | what people will see |
   | Type | `rtsp` | or `mjpeg` |
   | Address | `10.0.0.11` | host only, no scheme |
   | Port | `554` | |
   | Path | `/stream1` | the rest of the URL |
   | Username / password | | stored encrypted when `CREDENTIAL_KEY` is set |
   | Processing FPS | `5` | detections per second; this drives CPU load |

3. **Assign the camera to the node.** Control → Nodes → the node's *Cameras*
   button. A camera with no node is inventory only: nothing reads it.
4. **Start the node.** The node row's *Start* button. Status goes `Starting` then
   `Running`.
5. **Choose what runs on the camera.** Command Center → pick the camera → assign
   an agent (PPE Detection, Person Detection, Situational Awareness). The agent
   is what turns frames into events.

**Check it works.** Walk in front of the camera, or point it at something that
moves. Within a few seconds the camera tile shows a live frame, and events
appear on the Timeline. If the tile stays black:

```bash
docker compose logs --tail=100 engine            # is the camera connecting?
docker compose logs --tail=100 worker-ppe        # is a worker registering?
docker compose logs --tail=100 adapter-ppe       # are snapshots uploading?
```

The most common causes, in order: the camera URL is wrong from inside the
container (test with `ffprobe` in §1 from the host, then from inside the engine
container), the node was never started, or no agent is assigned to the camera.

---

## 6. Alerts

System → Alerts. A webhook gets a JSON POST per alert, optionally signed with
`X-VYRA-Signature: sha256=...` when you set a signing secret. Email needs the
`SMTP_*` variables in `.env` and an email recipient. *Send test alert* proves
the path end to end before you rely on it.

---

## 7. Disk, retention and evidence

Everything that matters lives in three Docker volumes, not in the checkout:

| Volume | Holds |
| --- | --- |
| `relay_data` | the database (`relay.db`), snapshots, clips, the first-run password file |
| `engine_frames` | the frame files workers read |
| `worker_snapshots` | snapshots on their way from worker to relay |

Retention is set in `.env` and applies from the next sweep:

```ini
SNAPSHOT_RETENTION_DAYS=7
EVENT_RETENTION_DAYS=30
ALERT_RETENTION_DAYS=30
RETENTION_ENABLED=true
```

`0` means keep forever for that class. Evidence locked on the Timeline, and the
events behind it, are never deleted by the sweep.

Estimate disk use from the evidence your site actually stores: snapshot/event
rate, average compressed image size, retention days, and clip seconds per event.
FPS sets how often detection runs, but does not guarantee one stored snapshot per
frame. Measure volume growth and check `docker system df` during the first week,
then adjust retention using the observed rate.

---

## 8. Backups

Back up the database and the evidence together. Both live in `relay_data`.

The examples use volume `vyra_relay_data`. Before running them, confirm the
actual name with `docker volume ls`. Compose names volumes `<project>_relay_data`;
if the project name differs, replace `vyra_relay_data` throughout the commands,
including `docker volume create` in the restore section.

**Stop-and-copy (simplest, a few seconds of downtime):**

```bash
docker compose stop relay
docker run --rm -v vyra_relay_data:/data -v "$PWD":/backup alpine \
  tar czf /backup/vyra-$(date +%F).tar.gz -C /data .
docker compose start relay
```


The relay image does not ship a `sqlite3` binary, and copying a SQLite file
while the relay is writing to it can capture a torn database. Stop the relay for
the copy, as above; it takes seconds and it is the only copy that is known good.

Also copy `.env` somewhere safe, separately from the data.

**Restore into a fresh machine:**

```bash
docker compose down                       # NOT "down -v": that deletes the volumes
docker volume create vyra_relay_data
docker run --rm -v vyra_relay_data:/data -v "$PWD":/backup alpine \
  sh -c 'cd /data && tar xzf /backup/vyra-2026-01-31.tar.gz'
# restore .env too, then:
docker compose --profile core --profile cv up -d
```

The relay runs its schema migrations at startup, so an older backup is brought
forward automatically. A backup from a *newer* version may not be usable by an
older one: restore onto the same or a newer release.

**Test the restore.** A backup nobody has restored is a guess. Once, on a spare
machine, restore yesterday's backup and check that the Timeline shows the same
events.

---

## 9. Upgrading without losing evidence

The rule is: evidence lives in volumes, and volumes are only destroyed by
`docker compose down -v`. Never use `-v` on a system you care about.

```bash
# 1. Back up first. Always.
docker compose stop relay
docker run --rm -v vyra_relay_data:/data -v "$PWD":/backup alpine \
  tar czf /backup/pre-upgrade-$(date +%F).tar.gz -C /data .
docker compose start relay

# 2. Get the new code.
git fetch --all && git checkout <new-tag-or-branch>

# 3. Rebuild and restart. Only the changed images rebuild.
docker compose --profile core --profile cv up -d --build

# 4. Watch it come up, and check the migrations ran.
docker compose logs -f --tail=100 relay
curl -fsS http://localhost:8020/flags
```

Database migrations run automatically at startup and are additive; existing
events, snapshots and accounts stay. If a release changes a required variable,
the relay refuses to start and says which one, which is the safe failure: it
stops instead of running misconfigured.

**Rolling back:** check out the previous version and rebuild using the same
profiles you normally run. For the example stack above, that is:

```bash
docker compose --profile core --profile cv up -d --build
```

If you run the `llm` profile too, include it. If the new version migrated the
database in a way the old one cannot read, restore the pre-upgrade backup from
step 1.

---

## 10. Day-two checks

| Question | Command or screen |
| --- | --- |
| Is everything up? | `docker compose ps`, `curl -fsS http://localhost:8020/flags` |
| Are detections arriving? | Timeline, last hour |
| Is a camera dead? | Control → Cameras: the tile goes black; `docker compose logs engine` |
| Is the disk filling? | `docker system df`, `df -h` |
| Are backups running? | the file dated today exists outside the box |
| Did a restore ever work? | §8, once, on a spare machine |

Logs rotate with the Docker daemon's defaults. On a long-lived box, set
`log-opts` in `/etc/docker/daemon.json` (`max-size`, `max-file`) or the relay's
logs will fill the disk.
