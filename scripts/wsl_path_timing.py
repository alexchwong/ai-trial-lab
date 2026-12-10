"""Compare Docker CLI latency with and without mounted Windows drives on PATH."""
import json
import os
import re
import shutil
from pathlib import Path
from statistics import median
import subprocess
import time


def main():
    entries = os.environ["PATH"].split(os.pathsep)
    linux = [entry for entry in entries if not re.match(r"^/mnt/[a-zA-Z](?:/|$)", entry)]
    if len(linux) == len(entries):
        raise RuntimeError("Expected inherited Windows drive entries on the existing route")
    paths = {"normal": os.environ["PATH"], "linux_only": os.pathsep.join(linux)}
    binaries = {Path(shutil.which("docker", path=path)).resolve() for path in paths.values()}
    if len(binaries) != 1:
        raise RuntimeError(f"Different Docker binaries selected: {binaries}")
    print(f"Using {binaries.pop()}. Removed {len(entries)-len(linux)} mounted drive PATH entries.")
    for arg in ("--version", "ps"):
        samples = {name: [] for name in paths}
        for i in range(9):  # Discard warm-up, alternate which PATH goes first.
            observed = {}
            for name in (reversed(paths) if i % 2 else paths):
                env = dict(os.environ, PATH=paths[name], DOCKER_HOST="unix:///var/run/docker.sock")
                start = time.perf_counter()
                observed[name] = subprocess.check_output(["docker", arg], env=env, timeout=20)
                if i:
                    samples[name].append(round(1000 * (time.perf_counter() - start), 2))
            if observed["normal"] != observed["linux_only"]:
                raise RuntimeError(f"docker {arg} output differed")
        if arg == "--version":
            print(observed["normal"].decode().strip())
        print("ATL_WSL_PATH", arg, json.dumps({k: {"median_ms": median(v), "samples_ms": v}
                                               for k, v in samples.items()}), flush=True)


if __name__ == "__main__":
    main()
