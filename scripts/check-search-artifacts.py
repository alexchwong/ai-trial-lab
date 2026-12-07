#!/usr/bin/env python3
"""Verify the fixed Phase 1 artifact candidates and print a JSON receipt.

This developer check downloads public metadata and the pinned npm archive.
It does not install or execute either artifact.
"""

import base64
import hashlib
import io
import json
from pathlib import Path
import re
import sys
import tarfile
import urllib.parse
import urllib.request

REGISTRY = "https://registry-1.docker.io/v2/searxng/searxng"
IMAGE = "docker.io/searxng/searxng"
IMAGE_TAG = "2026.11.20-cd6d28091"
INDEX = "sha256:b513f1ad02c1b0a985d801190eafc3cbcacdf661de8b1fe7b54fa67bafe97a7e"
MANIFESTS = {
    "amd64": "sha256:84b1aab5651eda0bad6a5912ac44163041ed4b14781e12a37e8b9c38ad525089",
    "arm64": "sha256:a56ba93fde5776983ac68ef5182c3a060e1cd0841e98d82fcebada9b3b8bf924",
}
NPM = "https://registry.npmjs.org"
# Plugin pins come from the shipped infrastructure lock (single source).
INFRA_LOCK = json.loads((Path(__file__).resolve().parent.parent / "internal/installer/infrastructure.lock.json").read_text())
_P = INFRA_LOCK["search_plugin"]
PLUGIN = _P["package"]
PLUGIN_ID = _P["id"]
VERSION = _P["version"]
PLUGIN_URL = _P["tarball"]
INTEGRITY = _P["integrity"]
OCI_ACCEPT = ", ".join((
    "application/vnd.oci.image.index.v1+json",
    "application/vnd.docker.distribution.manifest.list.v2+json",
    "application/vnd.oci.image.manifest.v1+json",
    "application/vnd.docker.distribution.manifest.v2+json",
))
LIMIT = 1024 * 1024
REVIEWED_MANIFEST_KEYS = set(_P["reviewed_manifest_keys"])


class ArtifactRedirect(urllib.request.HTTPRedirectHandler):
    def __init__(self, allowed):
        self.allowed = allowed

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        target = urllib.parse.urlsplit(newurl)
        if self.allowed and target.scheme == "https" and target.hostname and target.username is None:
            return super().redirect_request(req, fp, code, msg, headers, newurl)
        return None


def get(url, *, headers=None, redirect=False):
    req = urllib.request.Request(url)
    for key, value in (headers or {}).items():
        req.add_unredirected_header(key, value)
    opener = urllib.request.build_opener(ArtifactRedirect(redirect))
    with opener.open(req, timeout=25) as response:
        data = response.read(LIMIT + 1)
    if len(data) > LIMIT:
        raise ValueError("artifact response exceeds 1 MiB")
    return data


def checked_sha256(data, digest):
    if "sha256:" + hashlib.sha256(data).hexdigest() != digest:
        raise ValueError("OCI object digest mismatch")
    return json.loads(data)


def check_images():
    token_url = "https://auth.docker.io/token?service=registry.docker.io&scope=repository:searxng/searxng:pull"
    token = json.loads(get(token_url))["token"]
    headers = {"Accept": OCI_ACCEPT, "Authorization": "Bearer " + token}
    index = checked_sha256(get(REGISTRY + "/manifests/" + INDEX, headers=headers), INDEX)
    platforms = {}
    for arch, pin in MANIFESTS.items():
        digests = [entry["digest"] for entry in index["manifests"]
                   if entry["platform"]["os"] == "linux" and entry["platform"]["architecture"] == arch]
        if digests != [pin]:
            raise ValueError(f"unexpected Linux {arch} platform in pinned OCI index")
        manifest = checked_sha256(get(REGISTRY + "/manifests/" + pin, headers=headers), pin)
        config_digest = manifest["config"]["digest"]
        if not re.fullmatch(r"sha256:[0-9a-f]{64}", config_digest):
            raise ValueError("invalid OCI image config digest")
        # Docker Hub can redirect blob requests to its CDN. The registry token
        # stays on the first request, and the returned bytes must match the pin.
        config = checked_sha256(get(REGISTRY + "/blobs/" + config_digest, headers=headers, redirect=True), config_digest)
        if (config.get("os"), config.get("architecture")) != ("linux", arch):
            raise ValueError(f"platform config mismatch for linux/{arch}")
        platforms[f"linux/{arch}"] = {
            "digest": pin,
            "config_digest": config_digest,
            "compressed_layer_bytes": sum(layer["size"] for layer in manifest["layers"]),
            "entrypoint": config["config"]["Entrypoint"],
            "declared_user": config["config"].get("User"),
            "declared_volumes": sorted(config["config"]["Volumes"]),
        }
    return {"repository": IMAGE, "tag": IMAGE_TAG, "index_digest": INDEX, "platforms": platforms}


def inspect_plugin(data):
    observed = "sha512-" + base64.b64encode(hashlib.sha512(data).digest()).decode("ascii")
    if observed != INTEGRITY:
        raise ValueError("npm plugin SHA-512 integrity mismatch")
    files = {}
    metadata = {}
    total_size = 0
    with tarfile.open(fileobj=io.BytesIO(data), mode="r:gz") as archive:
        for entry in archive:
            name = entry.name.removeprefix("package/")
            if (not entry.isfile() or name == entry.name or name in files
                    or any(part in ("", ".", "..") for part in name.split("/")) or "\\" in name):
                raise ValueError("unexpected member in pinned plugin archive")
            total_size += entry.size
            if len(files) >= 64 or total_size > LIMIT:
                raise ValueError("pinned plugin archive exceeds unpacked limits")
            with archive.extractfile(entry) as reader:
                content = reader.read()
            files[name] = hashlib.sha256(content).hexdigest()
            if name in {"package.json", "openclaw.plugin.json"}:
                metadata[name] = json.loads(content)
    package, manifest = metadata["package.json"], metadata["openclaw.plugin.json"]
    if (package.get("name"), package.get("version"), manifest.get("id")) != (PLUGIN, VERSION, PLUGIN_ID):
        raise ValueError("npm name, version or manifest plugin ID mismatch")
    if any(package.get(key) for key in ("dependencies", "optionalDependencies", "bundledDependencies", "bundleDependencies")):
        raise ValueError("pinned plugin unexpectedly requires additional artifacts")
    peers = package.get("peerDependencies", {})
    if peers != {"openclaw": f">={VERSION}"} or package.get("peerDependenciesMeta") != {"openclaw": {"optional": True}}:
        raise ValueError("unexpected OpenClaw peer dependency contract")
    # OpenClaw derives the capability surface an install must accept from this
    # manifest. Consent is granted only for this reviewed, search-only surface.
    surface = sorted(f"{k}: {v}" for k, ids in manifest.get("contracts", {}).items() for v in ids)
    if set(manifest) - REVIEWED_MANIFEST_KEYS or surface != sorted(_P["declared_surface"]):
        raise ValueError("plugin declares capabilities beyond the reviewed search provider")
    if files != _P["archive_files_sha256"] or len(data) != _P["archive_bytes"]:
        raise ValueError("plugin archive differs from the locked file manifest")
    return {"name": PLUGIN, "id": PLUGIN_ID, "version": VERSION, "tarball": PLUGIN_URL,
            "integrity": INTEGRITY, "archive_bytes": len(data), "runtime_dependencies": [],
            "host_peer": peers["openclaw"], "archive_files_sha256": files,
            "declared_surface": {"contracts": surface}}


def main():
    metadata_url = f"{NPM}/{urllib.parse.quote(PLUGIN, safe='@')}/{VERSION}"
    dist = json.loads(get(metadata_url))["dist"]
    if (dist.get("tarball"), dist.get("integrity")) != (PLUGIN_URL, INTEGRITY):
        raise ValueError("npm registry metadata differs from the reviewed artifact identity")
    receipt = {
        "schema": "atl.search-artifact-preflight/1",
        "evidence": "registry identity and archive contents",
        "searxng": check_images(),
        "openclaw_plugin": inspect_plugin(get(PLUGIN_URL)),
    }
    print(json.dumps(receipt, indent=2, sort_keys=True))


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, KeyError, TypeError, tarfile.TarError) as exc:
        # HTTP errors may include URLs with temporary registry signatures.
        print(f"search artifact preflight failed ({type(exc).__name__})", file=sys.stderr)
        if type(exc) is ValueError:
            print(exc, file=sys.stderr)
        sys.exit(1)
