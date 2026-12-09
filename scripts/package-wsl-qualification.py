#!/usr/bin/env python3
"""Export only allowlisted, redacted Windows qualification records."""
import json
from pathlib import Path
import re
import sys
import zipfile

NAMES = {
    "host.txt", "host-error.txt", "error.txt", "collection-error.txt", "cleanup-error.txt",
    "github-run.txt", "lifecycle.txt", "launcher.log", "launcher.log.1", "launcher.log.2",
    "packages.json", "bootstrap-summary.json", "activation.json", "result.json",
}
SENSITIVE = re.compile(
    r"authorization|password|passwd|api[_ -]?key|secret|bearer|csrf|cookie|"
    r"(?:access|auth|refresh)[_ -]?token|challenge|"
    r"\b(?:sk-or-v1-|sk-ant-|gh[pousr]_|github_pat_)\S+|private key", re.I,
)


def redact(text):
    return "\n".join(
        "[redacted sensitive line]" if SENSITIVE.search(line) else re.sub(
            r'(?i)(https?://[^\s?#"<>]+)[?#][^\s"<>]+', r'\1?[redacted]', re.sub(
                r'(?i)[A-Z]:[\\/]+Users[\\/]+[^\\/\s"]+|/home/[^/\s"]+',
                "[user-profile]", line,
            ),
        )
        for line in text.splitlines()
    ) + "\n"


def main():
    source, output, commit, stage, exit_status = sys.argv[1:]
    evidence = Path(source)
    with zipfile.ZipFile(output, "w", zipfile.ZIP_DEFLATED) as bundle:
        bundle.writestr("qualification.json", json.dumps({
            "commit": commit, "stage": stage, "exit_code": int(exit_status),
            "scope": "automated scenarios; see per-route records and unified checklist",
        }, indent=2))
        for path in sorted(evidence.rglob("*")):
            if path.name not in NAMES or not path.is_file() or path.is_symlink():
                continue
            raw = path.read_bytes()
            encoding = "utf-16" if raw.startswith((b"\xff\xfe", b"\xfe\xff")) else "utf-8-sig"
            bundle.writestr(path.relative_to(evidence).as_posix(), redact(raw.decode(encoding, errors="replace")))


if __name__ == "__main__":
    main()
