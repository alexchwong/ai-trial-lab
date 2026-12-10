"""Emit bounded, credential-free phase timings for hosted WSL qualification."""
from datetime import datetime, timezone
import json
import time


def start_phase(phase, cycle=0):
    started = time.monotonic_ns()

    def emit(event):
        record = {"event": event, "phase": phase, "cycle": cycle,
                  "elapsed_ms": (time.monotonic_ns() - started) // 1_000_000,
                  "utc": datetime.now(timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")}
        print("ATL_WSL_TIMING " + json.dumps(record, separators=(",", ":")), flush=True)

    emit("start")
    return lambda: emit("finish")
