"""Read-only paired measurements on a newly provisioned hosted WSL engine."""
import json
import os
from pathlib import Path
import shutil
from statistics import median
import subprocess
import sys
import tempfile
import time


def output(*args):
    return subprocess.check_output(args, timeout=45).strip()


def measure():
    source = Path(__file__).resolve().with_name("atl_test_engine.py")
    # Start a fresh interpreter for each observation to include script loading.
    inventory = ("import json,os,runpy,sys; "
                 "m=runpy.run_path(sys.argv[1]); "
                 "print(json.dumps(m['inventory'](os.environ),sort_keys=True))")
    os.environ["DOCKER_HOST"] = "unix:///var/run/docker.sock"
    api = output("docker", "version", "--format", "{{.Server.APIVersion}}").decode()
    print("Docker client/server and storage:", output("docker", "version", "--format",
          "{{.Client.Version}}/{{.Server.Version}}").decode(), output("docker", "info",
          "--format", "{{.Driver}} {{.DockerRootDir}}").decode(), flush=True)
    with tempfile.TemporaryDirectory() as tmp:
        local = Path(tmp) / source.name
        shutil.copyfile(source, local)
        for file in (source, local):
            print(str(file), output("findmnt", "-T", str(file), "-no", "FSTYPE,TARGET").decode())
        cases = {
            "checkout_inventory": [sys.executable, "-I", "-c", inventory, str(source)],
            "guest_inventory": [sys.executable, "-I", "-c", inventory, str(local)],
            "docker_cli": ["docker", "ps", "-aq", "--no-trunc"],
            "direct_socket": ["curl", "-qfsS", "--noproxy", "*", "--unix-socket", "/var/run/docker.sock",
                              f"http://localhost/v{api}/containers/json?all=1"],
        }
        samples = {name: [] for name in cases}
        for index in range(7):
            observed = {}
            for name in (list(reversed(cases)) if index % 2 else cases):
                start = time.perf_counter()
                observed[name] = output(*cases[name])
                ms = round((time.perf_counter() - start) * 1000, 2)
                if index:
                    samples[name].append(ms)
            assert observed["checkout_inventory"] == observed["guest_inventory"]
            assert sorted(observed["docker_cli"].decode().splitlines()) == sorted(
                item["Id"] for item in json.loads(observed["direct_socket"]))
        print("ATL_WSL_PROBE", json.dumps({k: {"samples_ms": s, "median_ms": median(s)}
                                           for k, s in samples.items()}), flush=True)


if __name__ == "__main__":
    measure()
