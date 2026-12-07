#!/usr/bin/env bash
# Linux launcher check (progress spec v1.0 §4.6, A11). Launches the packaged
# "Start AI Lab.desktop" the way GNOME Files does (GLib GDesktopAppInfo from
# the entry's file name, so %k is its real path) from a relocated folder
# whose name has spaces, shell metacharacters, quotes and a percent sign,
# with a stand-in ailab that records its argv. Needs python3 with GObject
# introspection (python3-gi). `gio launch` is not used: it loads the entry
# without a file name, so %k is empty and the launcher refuses to guess.
#
# This proves the Exec line and its argv on this desktop stack. It is not a
# substitute for double-clicking the extracted launcher in a file manager,
# which also involves the desktop's trust prompt ("Allow Launching").
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
PY="${PYTHON:-python3}"
if ! "$PY" -I -c "import gi; gi.require_version('Gio','2.0'); from gi.repository import Gio" 2>/dev/null; then
  echo "BLOCKED: $PY has no GObject introspection (install python3-gi); launcher not checked" >&2
  exit 2
fi
base="$(mktemp -d)"
trap 'rm -rf "$base"' EXIT
dir="$base/AI Lab \$(touch PWNED); x & 'q' %k 100% \"dq\" \`bt\`"
mkdir -p "$dir"
cp "$ROOT/packaging/linux/Start AI Lab.desktop" "$dir/"
chmod +x "$dir/Start AI Lab.desktop"
cat > "$dir/ailab" <<'EOF'
#!/bin/sh
printf '%s\n' "$0" "$@" > "$ATL_LAUNCH_OUT"
EOF
chmod +x "$dir/ailab"
export ATL_LAUNCH_OUT="$base/argv.out"
(cd / && "$PY" -I - "$dir/Start AI Lab.desktop" <<'EOF'
import sys, gi
gi.require_version('Gio', '2.0')
from gi.repository import Gio
info = Gio.DesktopAppInfo.new_from_filename(sys.argv[1])
if info is None:
    sys.exit("FAIL: GLib rejected the desktop entry")
info.launch([], None)
EOF
)
for _ in $(seq 50); do [ -s "$ATL_LAUNCH_OUT" ] && break; sleep 0.1; done
want="$(printf '%s\n%s' "$dir/ailab" start)"
got="$(cat "$ATL_LAUNCH_OUT" 2>/dev/null || true)"
if [ "$got" != "$want" ]; then
  echo "FAIL: launcher ran: $got" >&2
  exit 1
fi
if find "$base" / -maxdepth 1 -name PWNED 2>/dev/null | grep -q .; then
  echo "FAIL: the folder name was executed" >&2
  exit 1
fi
echo "PASS: GLib launch ran <relocated folder>/ailab start with the exact argv"
