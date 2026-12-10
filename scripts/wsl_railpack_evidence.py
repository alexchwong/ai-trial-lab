"""Collect bounded phase and WSL guest disk observations for the Railpack diagnostic."""
import datetime
import json
import os
import re
import subprocess
import threading
import time

GUEST_DISK = """
import json
import os
import subprocess

root = subprocess.check_output(["docker", "info", "--format", "{{.DockerRootDir}}"], text=True).strip()
device, source, filesystem = subprocess.check_output(
    ["findmnt", "-n", "-o", "MAJ:MIN,SOURCE,FSTYPE", "-T", root], text=True).split()
space = os.statvfs(root)
writes = None
with open("/proc/diskstats") as stats:
    for line in stats:
        fields = line.split()
        if ":".join(fields[:2]) == device:
            writes = int(fields[9]) * 512
            break
print(json.dumps({"guest_device": device, "guest_backing": source, "filesystem": filesystem,
                  "free_bytes": space.f_bavail * space.f_frsize, "guest_write_bytes_total": writes}))
"""


def run_diagnostic(directory, acquire):
    started = time.monotonic()
    lock = threading.Lock()
    stop = threading.Event()
    samples = 0
    baseline = None
    approved_at = None

    def mark(event, **fields):
        nonlocal approved_at
        now = time.monotonic()
        if event == "build_approval":
            approved_at = now
        record = {"event": event, "elapsed_seconds": round(now - started, 3),
                  "utc": datetime.datetime.now(datetime.timezone.utc).isoformat(), **fields}
        if approved_at is not None:
            record["since_build_approval_seconds"] = round(now - approved_at, 3)
        line = json.dumps(record, separators=(",", ":"))
        with lock:
            with (directory / "railpack-phases.jsonl").open("a", encoding="utf-8") as stream:
                stream.write(line + "\n")
            print("ATL_RAILPACK_PHASE " + line, flush=True)

    def disk_sample():
        nonlocal samples, baseline
        if samples >= 245:
            return
        samples += 1
        data = {"guest_write_bytes_delta": None, "scope": "Docker data filesystem guest device"}
        try:
            reply = subprocess.run(
                ["wsl.exe", "-d", os.environ["ATL_WINDOWS_DIAGNOSTIC_DISTRO"], "--exec",
                 "/usr/bin/python3", "-I", "-c", GUEST_DISK],
                capture_output=True, check=True, timeout=12, encoding="utf-8")
            observed = json.loads(reply.stdout)
            if not re.fullmatch(r"[a-zA-Z0-9/_:.+-]+", observed["guest_backing"]):
                observed["guest_backing"] = "unavailable"
            data.update(observed)
            written = observed["guest_write_bytes_total"]
            if written is not None:
                if baseline is None:
                    baseline = observed["guest_device"], written
                if baseline[0] == observed["guest_device"] and written >= baseline[1]:
                    data["guest_write_bytes_delta"] = written - baseline[1]
        except (OSError, ValueError, subprocess.SubprocessError):
            data["counter"] = "unavailable"
        mark("guest_disk", **data)

    def sample_until_done():
        while not stop.wait(30):
            disk_sample()

    disk_sample()
    sampler = threading.Thread(target=sample_until_done, daemon=True)
    sampler.start()
    try:
        acquire(mark)
    except BaseException:
        mark("diagnostic_terminal", result="failed")
        raise
    finally:
        stop.set()
        sampler.join()
        disk_sample()
