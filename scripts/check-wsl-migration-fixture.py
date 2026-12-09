#!/usr/bin/env python3
"""Reuse the native populated-v2 acceptance fixture inside disposable WSL."""
import json
import os
from pathlib import Path
import runpy
import sys

scripts = Path(__file__).resolve().parent
sys.path.insert(0, str(scripts))
native = runpy.run_path(str(scripts / "check-lifecycle-candidate.py"))
from atl_test_engine import preflight

action, binary = sys.argv[1:]
root = preflight(os.environ, "resume" if action == "seed" else "checkpoint")
program = Path(binary)
manifest = json.loads((program.parent.parent / "MANIFEST.json").read_text())
if not manifest["target"].startswith("windows-"):
    raise SystemExit("expected a verified Windows supervisor generation")
manifest["target"] = "linux-" + manifest["target"].split("-", 1)[1]
db = Path(os.environ["AILAB_HOME"]) / "config" / "atl.db"
receipt = root / ".wsldata-receipt.json"
if action == "seed":
    evidence = native["seed_legacy_app"](root, os.environ, program, manifest, db)
    evidence["content"] = evidence["content"].decode()
    with receipt.open("x") as file:
        json.dump(evidence, file)
elif action == "verify":
    evidence = json.loads(receipt.read_text())
    evidence["content"] = evidence["content"].encode()
    native["verify_legacy_app"](os.environ, db, evidence, read_data=True)
    preflight(os.environ, "checkpoint")
else:
    raise SystemExit("unknown WSL migration fixture action")
