"""Load the real PPE checkpoint and run one inference on a known image.

Used by CI to prove that the model the product ships with loads and detects in
the same worker image the deployment runs, without needing the whole stack, a
camera or a WebSocket server.

    uv run python ppe_smoke.py fixtures/ppe_public_domain.jpg \
        --expect-label "NO-Safety Vest" --min-confidence 0.35

Prints one JSON object with the model's class names, the detections, and how
long loading and inference took. Exits non-zero when the model fails to load,
when inference errors, when fewer detections come back than --min-detections
asks for, or when none of the --expect-label classes is among them: a silent
model failure must not be able to pass as success.

Images passed with --report-only are run and reported but never asserted on.
That is how the demo image is recorded: it currently returns nothing, and a
job that pretended otherwise would be lying.
"""

import argparse
import contextlib
import json
import os
import sys
import time


@contextlib.contextmanager
def _log_to_stderr():
    """worker_ppe prints progress to stdout; keep stdout for the JSON report."""
    real_stdout = sys.stdout
    sys.stdout = sys.stderr
    try:
        yield
    finally:
        sys.stdout = real_stdout


def _first_frame(result):
    """The worker returns {"output": [{"id": job, "output": [frame]}]}, but
    accept a flat frame too so this stays useful if that shape changes."""
    for entry in result.get("output") or []:
        if not isinstance(entry, dict):
            continue
        nested = entry.get("output")
        if isinstance(nested, list):
            if nested:
                return nested[0]
            continue
        return entry
    return {}


def run_one(worker, image):
    started = time.time()
    result = worker({"inputs": [{"id": "smoke", "filepath": image}], "media_id": "smoke"})
    elapsed = round(time.time() - started, 1)
    frame = _first_frame(result)
    detections = frame.get("detections") or []
    top = sorted(
        (
            {"label": d.get("label"), "confidence": round(float(d.get("confidence") or 0), 3)}
            for d in detections
        ),
        key=lambda item: -item["confidence"],
    )
    return {
        "image": image,
        "infer_seconds": elapsed,
        "detection_count": len(detections),
        "labels": sorted({str(item["label"]) for item in top}),
        "top": top[:5],
        "error": frame.get("error"),
    }


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "image",
        nargs="?",
        default=os.getenv("PPE_SMOKE_IMAGE", "/assets/no_hardhat.jpeg"),
        help="image to run inference on",
    )
    parser.add_argument(
        "--min-detections",
        type=int,
        default=1,
        help="fail when fewer detections than this come back (default: 1)",
    )
    parser.add_argument(
        "--expect-label",
        action="append",
        default=[],
        help="class name that must appear among the detections (repeatable, any one matches)",
    )
    parser.add_argument(
        "--min-confidence",
        type=float,
        default=0.35,
        help="confidence a matching --expect-label detection needs (default: 0.35)",
    )
    parser.add_argument(
        "--report-only",
        action="append",
        default=[],
        help="extra image to run and report without asserting on it (repeatable)",
    )
    args = parser.parse_args()

    if not os.path.exists(args.image):
        print(json.dumps({"ok": False, "error": f"image not found: {args.image}"}))
        return 2

    started = time.time()
    with _log_to_stderr():
        import worker_ppe  # imported after argv parsing so a missing dep reads cleanly

        worker = worker_ppe.load_ai_model()
        load_seconds = round(time.time() - started, 1)

        main_run = run_one(worker, args.image)
        extra_runs = [run_one(worker, path) for path in args.report_only if os.path.exists(path)]

    matched = [
        item
        for item in main_run["top"]
        if item["confidence"] >= args.min_confidence
        and (not args.expect_label or item["label"] in args.expect_label)
    ]
    failures = []
    if main_run["error"]:
        failures.append(f"inference error: {main_run['error']}")
    if main_run["detection_count"] < args.min_detections:
        failures.append(
            f"{main_run['detection_count']} detections, expected at least {args.min_detections}"
        )
    if args.expect_label and not matched:
        failures.append(
            "none of %s came back at or above confidence %s (got %s)"
            % (args.expect_label, args.min_confidence, main_run["labels"] or "nothing")
        )

    classes = getattr(worker_ppe, "CLASS_NAMES", {}) or {}
    report = {
        "ok": not failures,
        "model": os.getenv("PPE_MODEL_ID", "hf://Hexmon/vyra-yolo-ppe-detection/best.pt"),
        "classes": sorted(set(map(str, classes.values()))),
        "load_seconds": load_seconds,
        "expected": {
            "min_detections": args.min_detections,
            "labels": args.expect_label,
            "min_confidence": args.min_confidence,
        },
        "failures": failures,
        **main_run,
        "reported_only": extra_runs,
    }
    print(json.dumps(report))
    return 0 if report["ok"] else 1


if __name__ == "__main__":
    sys.exit(main())
