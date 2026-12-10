"""Read only the bound disposable WSL lab's SQLite integrity and storage status."""
import datetime
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import time

GUEST_CHECK = """
from contextlib import closing
import json
import os
from pathlib import Path
import shutil
import sqlite3
import subprocess

result = {"integrity": "unavailable", "sqlite_error": None,
          "guest_database_free_bytes": None, "guest_docker_free_bytes": None}
bound = Path(os.environ["ATL_TEST_ROOT"]).resolve(strict=True)
home = Path(os.environ["AILAB_HOME"]).resolve(strict=True)
db = home / "config" / "atl.db"
if os.environ.get("ATL_TEST_ENGINE") != "disposable" or home != bound / "lab":
    raise SystemExit("not a bound disposable lab")
if not db.is_file():
    result["integrity"] = "missing"
elif not db.resolve(strict=True).is_relative_to(home):
    raise SystemExit("database is outside the bound lab")
else:
    try:
        with closing(sqlite3.connect(db.as_uri() + "?mode=ro", uri=True, timeout=1)) as connection:
            connection.execute("PRAGMA query_only=ON")
            rows = connection.execute("PRAGMA quick_check").fetchall()
            result["integrity"] = "ok" if rows == [("ok",)] else "corrupt"
    except sqlite3.Error as exc:
        code = getattr(exc, "sqlite_errorcode", 0)
        result["sqlite_error"] = getattr(exc, "sqlite_errorname", None)
        result["integrity"] = {
            sqlite3.SQLITE_CORRUPT: "corrupt", sqlite3.SQLITE_NOTADB: "corrupt",
            sqlite3.SQLITE_BUSY: "busy", sqlite3.SQLITE_LOCKED: "busy",
            sqlite3.SQLITE_CANTOPEN: "cannot_open",
        }.get(code & 255, "error")
try:
    result["guest_database_free_bytes"] = shutil.disk_usage(db.parent).free
except OSError:
    pass
try:
    docker = ["/usr/bin/python3", "-I", script, "docker"] if (script := os.environ.get("ATL_TEST_WSL_DOCKER_PATH")) else ["docker"]
    engine = subprocess.check_output([*docker, "info", "--format", "{{.ID}}|{{.DockerRootDir}}"],
                                     timeout=5, stderr=subprocess.DEVNULL, text=True)
    identity, root = engine.strip().split("|", 1)
    if identity == os.environ["ATL_TEST_ENGINE_ID"] and root.startswith("/"):
        result["guest_docker_free_bytes"] = shutil.disk_usage(root).free
except (OSError, ValueError, subprocess.SubprocessError):
    pass
print(json.dumps(result))
"""


def host_backing_volume(distro):
    import winreg

    try:
        with winreg.OpenKey(winreg.HKEY_CURRENT_USER, r"Software\Microsoft\Windows\CurrentVersion\Lxss") as lxss:
            registrations = winreg.QueryInfoKey(lxss)[0]
            for index in range(registrations):
                with winreg.OpenKey(lxss, winreg.EnumKey(lxss, index)) as entry:
                    try:
                        name = winreg.QueryValueEx(entry, "DistributionName")[0]
                    except FileNotFoundError:
                        continue
                    if name != distro:
                        continue
                    base = Path(winreg.QueryValueEx(entry, "BasePath")[0])
                    try:
                        vhd = winreg.QueryValueEx(entry, "VhdFileName")[0]
                    except FileNotFoundError:
                        vhd = "ext4.vhdx"
                    disk = base / vhd
                    if disk.is_file():
                        return disk.drive.removeprefix("\\\\?\\"), shutil.disk_usage(disk.parent).free
    except OSError:
        pass
    return None, None


def checkpoint(distro, stage, first_error=None):
    if os.name != "nt" or os.environ.get("RUNNER_ENVIRONMENT") != "github-hosted":
        raise RuntimeError("SQLite diagnostics require a disposable hosted Windows runner")
    volume, free = host_backing_volume(distro)
    record = {
        "stage": stage, "utc": datetime.datetime.now(datetime.timezone.utc).isoformat(),
        "monotonic_seconds": round(time.monotonic(), 3), "distro": distro,
        "host_backing_volume": volume, "host_free_bytes": free,
        "integrity": "unavailable", "guest_database_free_bytes": None, "guest_docker_free_bytes": None,
    }
    if first_error:
        record["first_application_error"] = first_error
    try:
        reply = subprocess.run(
            ["wsl.exe", "-d", distro, "--exec", "/usr/bin/python3", "-I", "-"],
            input=GUEST_CHECK, timeout=20, capture_output=True, text=True, encoding="utf-8", check=True,
        )
        record.update(json.loads(reply.stdout))
    except (OSError, ValueError, subprocess.SubprocessError):
        pass
    line = json.dumps(record, separators=(",", ":"))
    with (Path(os.environ["ATL_WINDOWS_TEST_EVIDENCE"]) / "sqlite-checkpoints.jsonl").open("a", encoding="utf-8") as output:
        print(line, file=output)
    print("ATL_SQLITE_CHECKPOINT " + line, flush=True)
    return record["integrity"]


if __name__ == "__main__":
    distro, stage = sys.argv[1:]
    sys.exit(checkpoint(distro, stage) != "ok")
