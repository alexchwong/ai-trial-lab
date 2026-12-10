"""Root-side WSL generation transaction, sent by the verified Windows launcher."""
import contextlib
import fcntl
import hashlib
import json
import os
import pathlib
import pwd
import re
import shutil
import stat
import subprocess
import sys
import uuid

STATE = pathlib.Path("/var/lib/ailab-bootstrap")
BASE = pathlib.Path("/opt/ailab")
GENERATIONS = BASE / "generations"
LINK = BASE / "current"
JOURNAL = STATE / "update.json"
DIGEST = re.compile(r"[0-9a-f]{64}")
ID = re.compile(r"[0-9a-f]{32}")
JOURNAL_LIMIT = 64 * 1024


def sync_dir(path):
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def trusted_dir(path, create=False):
    if create:
        path.mkdir(mode=0o755, exist_ok=True)
    info = path.lstat()
    if not stat.S_ISDIR(info.st_mode) or info.st_uid or info.st_mode & 0o022:
        raise ValueError(f"unverified installation directory {path}")


def trusted_file(path, mode):
    fd = os.open(path, mode | os.O_NOFOLLOW | os.O_NONBLOCK, 0o644)
    info = os.fstat(fd)
    if not stat.S_ISREG(info.st_mode) or info.st_uid or info.st_mode & 0o022 or info.st_nlink != 1:
        os.close(fd)
        raise ValueError(f"unverified installation file {path}")
    return fd


def unique_keys(pairs):
    data = {}
    for key, value in pairs:
        if key in data:
            raise ValueError(f"duplicate JSON key {key}")
        data[key] = value
    return data


def decode(body):
    return json.loads(body, object_pairs_hook=unique_keys)


def journal_bytes(state):
    data = (json.dumps(state, sort_keys=True, separators=(",", ":")) + "\n").encode()
    if len(data) > JOURNAL_LIMIT:
        raise ValueError("update_recovery_required: activation journal is full; preserve the recorded recovery sets")
    return data


def persist(state):
    data = journal_bytes(state)
    tmp = STATE / (".update-" + uuid.uuid4().hex)
    with tmp.open("xb") as file:
        file.write(data)
        file.flush()
        os.fsync(file.fileno())
    os.replace(tmp, JOURNAL)
    sync_dir(STATE)


def file_digest(file):
    digest = hashlib.sha256()
    for block in iter(lambda: file.read(1024 * 1024), b""):
        digest.update(block)
    return digest.hexdigest()


def verify_tree(directory, digest, source=None):
    """Verify paths from the exact manifest already checked on Windows."""
    trusted_dir(directory)
    origin = source or directory
    body = (origin / "MANIFEST.json").read_bytes()
    if hashlib.sha256(body).hexdigest() != digest:
        raise ValueError("package_integrity_failed: manifest changed")
    files = decode(body)["files"]
    checksums = (origin / "SHA256SUMS").read_bytes()
    expected = {**files, "MANIFEST.json": digest}
    parsed = {}
    for line in checksums.decode().splitlines():
        value, name = line.split("  ", 1)
        if name in parsed:
            raise ValueError("duplicate checksum")
        parsed[name] = value
    if parsed != expected:
        raise ValueError("package_integrity_failed: checksum inventory changed")
    if source is None:
        actual = set()
        for base, dirs, names in os.walk(directory, followlinks=False):
            for entry in dirs + names:
                path = pathlib.Path(base) / entry
                if path.is_symlink():
                    raise ValueError("unexpected link in generation")
            actual.update((pathlib.Path(base) / n).relative_to(directory).as_posix() for n in names)
        if actual != set(files) | {"MANIFEST.json", "SHA256SUMS"}:
            raise ValueError("package_integrity_failed: generation inventory changed")
    for name, desired in files.items():
        path = pathlib.PurePosixPath(name)
        if path.is_absolute() or path.as_posix() != name or ".." in path.parts or not DIGEST.fullmatch(desired):
            raise ValueError("invalid manifest path")
        with os.fdopen(os.open(origin / name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as inp:
            if not stat.S_ISREG(os.fstat(inp.fileno()).st_mode):
                raise ValueError("unexpected package file type")
            if source is not None:
                target = directory / name
                target.parent.mkdir(parents=True, exist_ok=True)
                with target.open("xb") as out:
                    shutil.copyfileobj(inp, out)
                    os.fchmod(out.fileno(), 0o755 if path.parts[0] == "linux" else 0o644)
                    out.flush()
                    os.fsync(out.fileno())
                with target.open("rb") as copied:
                    observed = file_digest(copied)
            else:
                observed = file_digest(inp)
            if observed != desired:
                raise ValueError(f"package_integrity_failed: payload differs for {name}")
    if source is not None:
        for name, data in (("MANIFEST.json", body), ("SHA256SUMS", checksums)):
            with (directory / name).open("xb") as out:
                out.write(data)
                out.flush()
                os.fsync(out.fileno())
        for base, _, _ in os.walk(directory, topdown=False):
            sync_dir(base)


def current_digest():
    try:
        target = LINK.readlink().as_posix()
    except FileNotFoundError:
        return None
    if not target.startswith("generations/") or not DIGEST.fullmatch(target.split("/", 1)[1]):
        raise ValueError("update_recovery_required: unexpected current link")
    return target.split("/", 1)[1]


def select_generation(record):
    temporary = BASE / (".current-" + record["attempt"])
    target = "generations/" + record["digest"]
    if temporary.is_symlink():
        if temporary.readlink().as_posix() != target:
            raise ValueError("update_recovery_required: unexpected activation link")
    else:
        temporary.symlink_to(target)
    os.replace(temporary, LINK)
    sync_dir(BASE)


def legacy_file(path, linked=False):
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as file:
        info = os.fstat(file.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_uid or info.st_mode & 0o022 or (
            info.st_nlink != 1 and not (linked and info.st_nlink == 2)
        ):
            raise ValueError(f"update_recovery_required: unverified legacy file {path.name}")
        return {"identity": [info.st_dev, info.st_ino], "digest": file_digest(file)}


COMPATIBILITY_TARGET = "current/linux/ailab"


def record_legacy(state):
    legacy = BASE / "ailab"
    converted = legacy.is_symlink()
    if converted and legacy.readlink().as_posix() != COMPATIBILITY_TARGET:
        raise ValueError("update_recovery_required: unexpected compatibility link")
    if state.get("legacy"):
        return
    manifest = BASE / "MANIFEST.json"
    try:
        with os.fdopen(trusted_file(manifest, os.O_RDONLY), "rb") as file:
            body = file.read(1048577)
    except FileNotFoundError:
        if not converted and legacy.exists():
            raise ValueError("update_recovery_required: legacy executable has no manifest")
        return
    prior = decode(body)["files"]
    files = {"MANIFEST.json": legacy_file(manifest)}
    if hashlib.sha256(body).hexdigest() != files["MANIFEST.json"]["digest"]:
        raise ValueError("update_recovery_required: legacy manifest changed")
    missing = []
    for name, expected in prior.items():
        if name != "linux/ailab" and not re.fullmatch(r"linux/ailab-helper-linux-(amd64|arm64)", name):
            continue
        flat_name = name.split("/")[-1]
        path = BASE / flat_name
        if converted and flat_name == "ailab":
            if not DIGEST.fullmatch(expected):
                raise ValueError("update_recovery_required: invalid legacy executable digest")
            # Earlier converters copied the executable and installed the link
            # without recording the backup inode in the journal.
            path = BASE / ("legacy-ailab-" + expected)
        try:
            evidence = legacy_file(path)
        except FileNotFoundError:
            missing.append(flat_name)
            continue
        if evidence["digest"] != expected:
            raise ValueError(f"update_recovery_required: legacy {flat_name} differs from its manifest")
        files[flat_name] = evidence
    if "ailab" not in files:
        if not converted and legacy.exists():
            raise ValueError("update_recovery_required: legacy executable ownership is uncertain")
        if "ailab" not in missing:
            missing.append("ailab")
    state["legacy"] = {"files": files, "missing": missing}
    persist(state)


def compatibility_link(state, record):
    legacy = BASE / "ailab"
    target = COMPATIBILITY_TARGET
    if legacy.is_symlink():
        if legacy.readlink().as_posix() != target:
            raise ValueError("update_recovery_required: unexpected compatibility link")
        return
    recovery = state.get("legacy")
    for name, evidence in (recovery or {}).get("files", {}).items():
        if name == "ailab":
            continue
        if name not in {"MANIFEST.json", "ailab-helper-linux-amd64", "ailab-helper-linux-arm64"} or (
            legacy_file(BASE / name) != evidence
        ):
            raise ValueError("update_recovery_required: legacy recovery evidence differs")
    evidence = recovery["files"].get("ailab") if recovery else None
    if evidence:
        if not DIGEST.fullmatch(evidence["digest"]):
            raise ValueError("update_recovery_required: invalid legacy executable digest")
        backup = BASE / ("legacy-ailab-" + evidence["digest"])
        if not backup.exists() and not backup.is_symlink():
            if legacy_file(legacy) != evidence:
                raise ValueError("update_recovery_required: legacy executable changed")
            # Same filesystem. The recorded original inode is retained atomically.
            os.link(legacy, backup, follow_symlinks=False)
            sync_dir(BASE)
        if legacy_file(backup, linked=True) != evidence or (
            not legacy.is_symlink() and legacy_file(legacy, linked=True) != evidence
        ):
            raise ValueError("update_recovery_required: legacy executable recovery evidence differs")
    elif legacy.exists():
        raise ValueError("update_recovery_required: legacy executable was not recorded")
    temporary = BASE / (".compatibility-" + record["attempt"])
    if not temporary.is_symlink():
        temporary.symlink_to(target)
    if temporary.readlink().as_posix() != target:
        raise ValueError("update_recovery_required: unexpected compatibility temporary")
    os.replace(temporary, legacy)
    sync_dir(BASE)


def directory_id(path):
    info = path.lstat()
    if not stat.S_ISDIR(info.st_mode) or info.st_uid or info.st_mode & 0o022:
        raise ValueError(f"unverified generation directory {path}")
    return [info.st_dev, info.st_ino]


def repair_generation(state, pending):
    """Journal before moving the exact damaged inode out of its active path."""
    active = state["active"]
    if not active or pending["digest"] != active["digest"]:
        raise ValueError("update_recovery_required: repair does not match current generation")
    if pending["phase"] != "verified":
        raise ValueError("update_recovery_required: the replacement stage is incomplete")
    stage = BASE / (".staging-" + pending["attempt"])
    damaged = BASE / (".damaged-" + pending["attempt"])
    dest = GENERATIONS / active["digest"]
    retained = {
        "digest": pending["digest"], "attempt": pending["attempt"],
        "identity": pending["repair_identity"],
    }
    # Check capacity before moving either directory, including on recovery.
    repaired = dict(active, identity=pending["stage_identity"])
    next_state = dict(state, active=repaired, pending=None, damaged=[*state.get("damaged", []), retained])
    journal_bytes(next_state)
    if stage.exists() or stage.is_symlink():
        if directory_id(stage) != repaired["identity"]:
            raise ValueError("update_recovery_required: repair stage identity differs")
        verify_tree(stage, active["digest"])
        if not damaged.exists():
            if directory_id(dest) != pending["repair_identity"]:
                raise ValueError("update_recovery_required: damaged generation changed")
            os.rename(dest, damaged)
            sync_dir(BASE)
            sync_dir(GENERATIONS)
        if directory_id(damaged) != pending["repair_identity"] or dest.exists() or dest.is_symlink():
            raise ValueError("update_recovery_required: damaged generation custody differs")
        os.rename(stage, dest)
        sync_dir(GENERATIONS)
        sync_dir(BASE)
    if directory_id(damaged) != pending["repair_identity"]:
        raise ValueError("update_recovery_required: damaged package copy is missing")
    if directory_id(dest) != repaired["identity"]:
        raise ValueError("update_recovery_required: repaired generation identity differs")
    verify_tree(dest, active["digest"])
    persist(next_state)
    return repaired


def finish_prune(journal):
    prune = journal.get("pruning")
    if not prune:
        return
    record = prune["record"]
    if record not in journal["retired"] or record["digest"] in {
        r["digest"] for r in [journal["active"], journal["previous"]] if r
    }:
        raise ValueError("update_recovery_required: pruning record conflicts with active generation")
    src = GENERATIONS / record["digest"]
    target = BASE / (".pruning-" + record["attempt"])
    if src.exists() or src.is_symlink():
        if target.exists() or target.is_symlink() or directory_id(src) != prune["identity"]:
            raise ValueError("update_recovery_required: prune source evidence differs")
        verify_published(src, record)
        os.rename(src, target)
        sync_dir(BASE)
        sync_dir(GENERATIONS)
    if target.exists() or target.is_symlink():
        if directory_id(target) != prune["identity"]:
            raise ValueError("update_recovery_required: interrupted prune evidence differs")
        shutil.rmtree(target)
        sync_dir(BASE)
    journal["retired"].remove(record)
    journal.pop("pruning")
    persist(journal)


def verify_published(path, record, stage_identity=None):
    verify_tree(path, record["digest"])
    identity = directory_id(path)
    if record.get("identity", stage_identity or identity) != identity:
        raise ValueError("update_recovery_required: published directory identity differs")
    return identity


def prune_retired(journal, retain):
    finish_prune(journal)
    preserved = {r["digest"] for r in (journal["active"], journal["previous"]) if r}
    for retired in list(journal["retired"]):
        if retired["digest"] in preserved or retired["digest"] == retain:
            continue
        path = GENERATIONS / retired["digest"]
        if path.exists() or path.is_symlink():
            identity = verify_published(path, retired)
            journal["pruning"] = {"record": retired, "identity": identity}
            persist(journal)
            finish_prune(journal)
        else:
            journal["retired"].remove(retired)
            persist(journal)


def launch_state(journal, candidate):
    active = dict(candidate, phase="launch_attempted")
    active.pop("stage_identity", None)
    retired = [*journal["retired"], journal["previous"]]
    return dict(journal, active=active, pending=None, previous=journal["active"],
                retired=[record for record in retired if record and record["digest"] != candidate["digest"]])


def activate(source, digest, installation, uid, paths, receipt):
    if not DIGEST.fullmatch(digest) or not ID.fullmatch(installation) or uid == 0:
        raise ValueError("invalid activation arguments")
    account = pwd.getpwuid(uid)
    env = {"HOME": paths["home"], "PATH": "/usr/local/bin:/usr/bin:/bin"}
    env.update(paths["overrides"])
    normal = dict(user=uid, group=account.pw_gid, extra_groups=os.getgrouplist(account.pw_name, account.pw_gid), env=env, cwd=account.pw_dir)
    binding = {k: paths[k] for k in ("metadata_root", "instance_lock", "data_root")}
    for value in binding.values():
        if not pathlib.Path(value).is_absolute() or str(pathlib.Path(value).resolve()) != value:
            raise ValueError("WSL lab paths are not canonical")
    lock_path = pathlib.Path(binding["instance_lock"])
    if lock_path != pathlib.Path(binding["metadata_root"]) / "run" / "supervisor.lock":
        raise ValueError("invalid WSL instance lock")
    for path in (STATE, BASE, GENERATIONS):
        trusted_dir(path, create=True)
    with contextlib.ExitStack() as stack:
        lock = stack.enter_context(os.fdopen(trusted_file(STATE / "update.lock", os.O_CREAT | os.O_RDWR), "rb"))
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        try:
            with os.fdopen(trusted_file(JOURNAL, os.O_RDONLY), "rb") as f:
                data = f.read(JOURNAL_LIMIT + 1)
                if len(data) > JOURNAL_LIMIT:
                    raise ValueError("update_recovery_required: oversized activation journal")
                journal = decode(data)
        except FileNotFoundError:
            journal = dict(schema=1, installation=installation, active=None, pending=None, previous=None, retired=[])
            setup_engine = paths.get("setup_engine")
            if setup_engine:
                if not re.fullmatch(r"[a-zA-Z0-9_:-]+", setup_engine):
                    raise ValueError("unverified requested setup engine")
                journal["setup_engine"] = setup_engine
        if journal["schema"] != 1 or journal["installation"] != installation:
            raise ValueError("update_recovery_required: installation ownership differs")
        if paths.get("setup_engine") and paths["setup_engine"] != journal.get("setup_engine"):
            # A restored previous Windows checkpoint can still say setup is
            # pending. Exact Linux readiness has already consumed that authority.
            ready = any(record and record["phase"] == "ready" for record in (journal["active"], journal["previous"]))
            if journal.get("setup_engine") or not ready:
                raise ValueError("update_recovery_required: setup engine differs from the recorded installation")
        for record in [journal["active"], journal["pending"], journal["previous"], *journal["retired"]]:
            if record is not None and (not DIGEST.fullmatch(record["digest"]) or not ID.fullmatch(record["attempt"]) or
                                       record["uid"] != uid or any(record[key] != value for key, value in binding.items())):
                raise ValueError("update_recovery_required: recorded generation binding differs")
        # Make only the admission directory/file under the actual user.
        subprocess.run(["/usr/bin/python3", "-c",
                        "import os,sys; p=sys.argv[1]; os.makedirs(os.path.dirname(p),mode=0o700,exist_ok=True);"
                        "f=os.open(p,os.O_CREAT|os.O_RDWR|os.O_NOFOLLOW|os.O_NONBLOCK,0o600); os.close(f)", str(lock_path)],
                       check=True, **normal)
        instance = stack.enter_context(os.fdopen(os.open(lock_path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb"))
        info = os.fstat(instance.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_uid != uid or info.st_nlink != 1:
            raise ValueError("unverified WSL supervisor lock")
        fcntl.flock(instance, fcntl.LOCK_EX | fcntl.LOCK_NB)
        active = journal["active"]
        pending = journal["pending"]
        on_disk = current_digest()
        if pending and pending.get("repair_identity") and pending["phase"] == "verified":
            if on_disk != pending["digest"] or digest != on_disk:
                raise ValueError("update_recovery_required: retry the exact current package repair")
            return repair_generation(journal, pending)
        if pending:
            stage = BASE / (".staging-" + pending["attempt"])
            dest = GENERATIONS / pending["digest"]
            if on_disk == (active and active["digest"]) and pending["phase"] == "verified" and dest.exists():
                existing = next((r for r in [journal["previous"], *journal["retired"]]
                                 if r and r["digest"] == pending["digest"]), None)
                pending["identity"] = verify_published(dest, existing or pending,
                                                       None if existing else pending.get("stage_identity"))
                if stage.exists():
                    if directory_id(stage) != pending.get("stage_identity"):
                        raise ValueError("update_recovery_required: staging identity differs")
                    shutil.rmtree(stage)
                    sync_dir(BASE)
                record_legacy(journal)
                journal_bytes(launch_state(journal, pending))
                select_generation(pending)
                on_disk = pending["digest"]
            if on_disk == pending["digest"] and not pending.get("repair_identity"):
                pending["identity"] = verify_published(dest, pending, pending.get("stage_identity"))
                record_legacy(journal)
                next_state = launch_state(journal, pending)
                journal_bytes(next_state)
                compatibility_link(journal, pending)
                persist(next_state)
                journal = next_state
                active = journal["active"]
            elif on_disk == (active and active["digest"]):
                if stage.exists():
                    info = stage.lstat()
                    if [info.st_dev, info.st_ino] != pending.get("stage_identity"):
                        raise ValueError("update_recovery_required: inspect the interrupted staging directory")
                    shutil.rmtree(stage)
                    sync_dir(BASE)
                journal["pending"] = None
                persist(journal)
            else:
                raise ValueError("update_recovery_required: current link differs from the journal")
        elif on_disk != (active and active["digest"]):
            raise ValueError("update_recovery_required: current generation differs from the journal")
        repair_identity = None
        if active:
            current_dir = GENERATIONS / active["digest"]
            try:
                identity = verify_published(current_dir, active)
            except (ValueError, OSError):
                if digest != active["digest"]:
                    raise ValueError("update_recovery_required: repair the current manifest before switching")
                repair_identity = directory_id(current_dir)
                if active.get("identity") != repair_identity:
                    raise ValueError("update_recovery_required: damaged directory has no matching publication identity")
            if repair_identity is None:
                if (BASE / "ailab").is_symlink():
                    record_legacy(journal)
                if "identity" not in active:
                    active["identity"] = identity
                    persist(journal)
                if active["phase"] == "launch_attempted" and receipt and receipt.get("observed") and (
                    receipt.get("identity", "").endswith(" " + active["digest"])
                ) and all(
                    receipt.get(k) == active[k] for k in ("digest", "attempt", "metadata_root")
                ) and receipt.get("installation") == installation:
                    active["phase"] = "ready"
                    journal.pop("setup_engine", None)
                    persist(journal)
                if digest == active["digest"]:
                    if active["phase"] == "ready":
                        prune_retired(journal, digest)
                    return active
                if active["phase"] != "ready":
                    raise ValueError("update_recovery_required: reopen the current verified package before switching")
        if repair_identity is None:
            prune_retired(journal, digest)
        dest = GENERATIONS / digest
        reusable = next((r for r in [journal["previous"], *journal["retired"]] if r and r["digest"] == digest), None)
        if repair_identity is None and (dest.exists() or dest.is_symlink()):
            if not reusable:
                raise ValueError("update_recovery_required: target generation already exists")
            verify_published(dest, reusable)
        candidate = dict(digest=digest, attempt=uuid.uuid4().hex, phase="staging", uid=uid, **binding)
        if repair_identity is not None:
            candidate["repair_identity"] = repair_identity
        journal["pending"] = candidate
        # Reserve space for the staging inode and the final record before copying.
        largest_inode = [2**64 - 1, 2**64 - 1]
        journal_bytes(dict(journal, pending=dict(candidate, stage_identity=largest_inode, identity=largest_inode,
                                                 phase="launch_attempted")))
        persist(journal)
        stage = BASE / (".staging-" + candidate["attempt"])
        stage.mkdir(mode=0o755)
        info = stage.lstat()
        candidate["stage_identity"] = [info.st_dev, info.st_ino]
        persist(journal)
        verify_tree(stage, digest, source=source)
        verify_tree(stage, digest)
        candidate_manifest = decode((stage / "MANIFEST.json").read_bytes())
        if active and repair_identity is None:
            prior_manifest = decode((GENERATIONS / active["digest"] / "MANIFEST.json").read_bytes())
            if prior_manifest["safety_disposition"] == "safety_rollout_candidate" and (
                candidate_manifest["safety_disposition"] != "safety_rollout_candidate"
            ):
                raise ValueError("update_recovery_required: candidate cannot open the current lifecycle schema")
        preflight = [str(stage / "linux/ailab"), "preflight"]
        checks_metadata = "linux/dependencies/webspell.json" in candidate_manifest["files"]
        if checks_metadata:
            preflight.append("--check-metadata")
        observed = decode(subprocess.check_output(preflight, **normal))
        if observed["schema"] != "ailab.preflight/1" or observed["build"]["manifest_sha256"] != digest or any(
            observed[k] != v for k, v in binding.items()
        ):
            raise ValueError("verified candidate disagrees with the existing WSL lab paths")
        if checks_metadata and observed.get("metadata_schema") not in (0, 3, 4):
            raise ValueError("update_recovery_required: candidate did not verify current metadata compatibility")
        candidate["phase"] = "verified"
        persist(journal)
        if repair_identity is not None:
            return repair_generation(journal, candidate)
        record_legacy(journal)
        if reusable and dest.exists():
            candidate["identity"] = verify_published(dest, reusable)
            persist(journal)
            shutil.rmtree(stage)
        else:
            candidate["identity"] = candidate["stage_identity"]
            persist(journal)
            os.rename(stage, dest)
            sync_dir(GENERATIONS)
        sync_dir(BASE)
        next_state = launch_state(journal, candidate)
        journal_bytes(next_state)
        select_generation(candidate)
        compatibility_link(journal, candidate)
        candidate.pop("stage_identity")
        candidate["phase"] = "activated"
        persist(journal)
        persist(next_state)
        return next_state["active"]


def main():
    try:
        os.umask(0o022)
        source, digest, installation, uid, paths, receipt = sys.argv[1:]
        print(json.dumps(activate(pathlib.Path(source), digest, installation, int(uid), decode(paths), decode(receipt))))
    except BlockingIOError:
        sys.exit("update_blocked_running: Quit the active supervisor and retry activation.")
    except (OSError, ValueError, KeyError, subprocess.CalledProcessError) as err:
        sys.exit(f"WSL package activation failed: {err}")


if __name__ == "__main__":
    main()
