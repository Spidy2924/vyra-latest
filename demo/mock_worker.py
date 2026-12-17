"""Pipeline smoke test: a stand-in for worker_ppe that runs no model at all.

It speaks the same engine protocol as the real workers: register, receive frame
jobs, return detections, and hand back a snapshot file. Instead of inference it
draws one fixed box on each frame it is given.

Use it to check the plumbing end to end (relay -> adapter -> engine -> worker ->
event -> snapshot -> timeline) without downloading torch or the PPE checkpoint:

    docker compose ... run --rm -e WORKER_TYPE=ppe_detection \
        demo-mock-worker

or locally:

    WORKER_TYPE=ppe_detection MAX_LATENCY_MS=500 MAX_BATCH_SIZE=4 \
    BACKEND_WS_URL=ws://127.0.0.1:5000/ws WORKER_SECRET=change-me \
    uv run --no-sync python demo/mock_worker.py

It is not a substitute for the real worker: the boxes are made up.
"""

import asyncio
import json
import os
import tempfile
import time

import websockets
from cbor2 import dumps, loads
from PIL import Image, ImageDraw

BACKEND_WS_URL = os.getenv("BACKEND_WS_URL", "ws://localhost:5000/ws")
WORKER_SECRET = os.getenv("WORKER_SECRET", "change-me")
WORKER_TYPE = os.getenv("WORKER_TYPE", "ppe_detection")
MAX_LATENCY_MS = int(os.getenv("MAX_LATENCY_MS", "500"))
MAX_BATCH_SIZE = int(os.getenv("MAX_BATCH_SIZE", "4"))
SNAPSHOT_DIR = os.getenv("SNAPSHOT_DIR", "/tmp/mock-snapshots")

# Where the fake person sits in the frame, in fractions of width/height.
BOX = (0.30, 0.20, 0.70, 0.92)


def _fake_frame(item_id, filepath):
    """Draw a box on the frame and describe it as a person without a hardhat."""
    os.makedirs(SNAPSHOT_DIR, exist_ok=True)
    width = height = 0
    snapshot_path = None
    try:
        with Image.open(filepath) as img:
            img = img.convert("RGB")
            width, height = img.size
            draw = ImageDraw.Draw(img)
            x1, y1, x2, y2 = (
                int(BOX[0] * width),
                int(BOX[1] * height),
                int(BOX[2] * width),
                int(BOX[3] * height),
            )
            draw.rectangle([x1, y1, x2, y2], outline=(0, 200, 255), width=4)
            draw.text((x1 + 6, y1 + 6), "Person (mock)", fill=(0, 200, 255))
            snapshot_path = os.path.join(SNAPSHOT_DIR, f"mock-{item_id}.jpg")
            img.save(snapshot_path, "JPEG", quality=88)
    except Exception as exc:  # keep the pipeline moving even if the frame is odd
        print(f"[mock] could not read {filepath}: {exc}")

    person_box = {"x_min": BOX[0], "y_min": BOX[1], "x_max": BOX[2], "y_max": BOX[3]}
    detections = [
        {
            "label": "Person",
            "class_id": 11,
            "confidence": 0.91,
            "box": person_box,
            "track_id": 1,
            "global_person_id": "unknown:mock-1",
            "person_name": "",
        },
        {
            "label": "NO-Hardhat",
            "class_id": 8,
            "confidence": 0.77,
            "box": {"x_min": BOX[0] + 0.02, "y_min": BOX[1], "x_max": BOX[2] - 0.02, "y_max": BOX[1] + 0.14},
            "track_id": 1,
            "is_violation": True,
        },
    ]
    result = {
        "id": item_id,
        "image_width": width,
        "image_height": height,
        "detections": detections,
        "snapshot_path": snapshot_path,
        "has_violations": True,
        "violation_count": 1,
        "violation_labels": ["NO-Hardhat"],
        "event_kind": "ppe_violation",
        "activity_brief": "Person detected without a hardhat (mock worker)",
        "severity": "medium",
        "agent_type": "ppe",
        "is_violation": True,
    }
    print(f"[mock] frame {item_id}: {len(result['detections'])} detection(s), snapshot={bool(result['snapshot_path'])}")
    return result


def handle_batch(batch):
    """The engine sends {inputs: [job, ...]}; each job is {id, inputs: [frame, ...]}."""
    jobs = batch.get("inputs") or []
    outputs = []
    for job in jobs:
        frames = []
        for item in job.get("inputs") or []:
            item_id = str(item.get("id", ""))
            filepath = item.get("filepath")
            if isinstance(filepath, dict):
                filepath = None
            if not filepath or not os.path.exists(filepath):
                # Say it out loud. This branch is invisible otherwise: the error
                # only travels inside the reply, and the reply's detections are
                # empty, so the relay sees a pointless event and the worker log
                # shows a suspiciously instant reply.
                print(f"[mock] no frame at {filepath!r} ({type(filepath).__name__}); replying with no detections")
                frames.append({"id": item_id, "detections": [], "error": f"no frame at {filepath}"})
                continue
            frames.append(_fake_frame(item_id, filepath))
        print(f"[mock] job {job.get('id')}: {len(frames)} frame(s)")
        outputs.append({"id": job.get("id"), "output": frames})
    return {"output": outputs}


async def main():
    delay = 1.0
    while True:
        try:
            async with websockets.connect(BACKEND_WS_URL, max_size=64 * 1024 * 1024) as ws:
                print(f"[mock] connected to {BACKEND_WS_URL} as {WORKER_TYPE}")
                delay = 1.0
                await ws.send(
                    dumps(
                        {
                            "type": "i_am_worker",
                            "worker_config": {
                                "worker_type": WORKER_TYPE,
                                "max_latency_ms": MAX_LATENCY_MS,
                                "max_batch_size": MAX_BATCH_SIZE,
                            },
                            "worker_secret": WORKER_SECRET,
                        }
                    )
                )
                async for message in ws:
                    started = time.time()
                    batch = loads(message)
                    result = handle_batch(batch)
                    await ws.send(dumps({"type": "worker_output", **result}))
                    print(f"[mock] replied in {(time.time() - started) * 1000:.0f} ms")
        except Exception as exc:
            print(f"[mock] {type(exc).__name__}: {exc}; retrying in {delay:.0f}s")
            await asyncio.sleep(delay)
            delay = min(delay * 2, 30.0)


if __name__ == "__main__":
    try:
        asyncio.run(main())
    except KeyboardInterrupt:
        pass
