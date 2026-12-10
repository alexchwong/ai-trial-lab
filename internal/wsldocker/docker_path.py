"""Run Docker and its helpers using only guest Linux PATH entries."""
import os
from pathlib import Path
import re
import sys


def windows_mounts(mountinfo):
    for line in mountinfo.splitlines():
        mount, separator, filesystem = line.partition(" - ")
        if not separator:
            continue
        kind, _, options = filesystem.split(maxsplit=2)
        if kind == "drvfs" or (kind == "9p" and re.search(r"(?:^|,)aname=drvfs(?:[;,]|$)", options)):
            yield re.sub(r"\\([0-7]{3})", lambda match: chr(int(match[1], 8)), mount.split()[4])


def resolve(binary, path, mountinfo):
    mounts = tuple(windows_mounts(mountinfo))

    def guest(entry):
        if not os.path.isabs(entry):
            return False
        # Avoid touching Windows mounts when rejecting inherited PATH entries.
        if any(os.path.commonpath((os.path.normpath(entry), mount)) == mount for mount in mounts):
            return False
        canonical = os.path.realpath(entry)
        return all(os.path.commonpath((canonical, mount)) != mount for mount in mounts)

    directories = [entry for entry in path.split(os.pathsep) if guest(entry)]
    candidates = [binary] if os.path.dirname(binary) else (os.path.join(entry, binary) for entry in directories)
    for candidate in candidates:
        if guest(candidate) and os.path.isfile(candidate) and os.access(candidate, os.X_OK):
            return candidate, os.pathsep.join(directories)
    raise FileNotFoundError(f"install {binary} in the selected WSL distribution and add its Linux directory to PATH")


def main():
    try:
        binary, path = resolve(sys.argv[1], os.environ.get("PATH", ""), Path("/proc/self/mountinfo").read_text())
        os.execve(binary, [binary, *sys.argv[2:]], dict(os.environ, PATH=path))
    except OSError as err:
        sys.exit(f"ATL existing WSL Docker: {err}")


if __name__ == "__main__":
    main()
