package atl

// Stock Selenium starts a network-facing automation server. This candidate
// uses its packaged Firefox and X tools without starting the Selenium stack.
// Keep the command constant and pass the launch URL separately.
const seleniumBrowserCommand = `
set -eu
firefox_pid=
xvfb_pid=
vnc_pid=
stop_child() {
    for running in $(jobs -pr); do
        if [ "$running" = "$1" ]; then
            kill -TERM "$running" || true
            return 0
        fi
    done
}
cleanup() {
    set +e
    trap - EXIT
    trap '' TERM INT HUP
    if [ -n "$firefox_pid" ]; then
        stop_child "$firefox_pid"
        wait "$firefox_pid" || true
    fi
    for child in "$vnc_pid" "$xvfb_pid"; do
        if [ -n "$child" ]; then
            stop_child "$child"
            wait "$child" || true
        fi
    done
}
trap cleanup EXIT
trap 'exit 143' TERM
trap 'exit 130' INT
trap 'exit 129' HUP
export DISPLAY=:99 XDG_RUNTIME_DIR=/tmp/atl-runtime
mkdir -m 700 "$XDG_RUNTIME_DIR"
Xvfb "$DISPLAY" -screen 0 1024x768x24 -nolisten tcp &
xvfb_pid=$!
for i in $(seq 1 30); do
    if xdpyinfo >/dev/null 2>&1; then
        break
    fi
    sleep 1
done
xdpyinfo >/dev/null
mkdir -p "$HOME/atl-profile"
cat > "$HOME/atl-profile/user.js" <<'PREFS'
user_pref("network.protocol-handler.external-default", false);
user_pref("network.protocol-handler.external.mailto", false);
user_pref("network.protocol-handler.external.tel", false);
user_pref("network.protocol-handler.external.news", false);
user_pref("network.protocol-handler.external.nntp", false);
user_pref("network.protocol-handler.external.snews", false);
PREFS
firefox --no-remote --profile "$HOME/atl-profile" "$ATL_BROWSER_URL" &
firefox_pid=$!
echo "$firefox_pid" > /tmp/atl-firefox.pid
x11vnc -display "$DISPLAY" -rfbport 5900 -rfbportv6 0 -listen 127.0.0.1 -noipv6 -forever -nopw -nosel -noremote &
vnc_pid=$!
# A child exit or TERM triggers cleanup. Firefox sees TERM first and the
# X server stays alive until the Firefox process has finished.
wait -n
`

const seleniumRelay = `
import os, selectors, socket, sys
with socket.create_connection(("127.0.0.1", 5900), timeout=5) as conn:
    conn.settimeout(None)
    with selectors.DefaultSelector() as ready:
        ready.register(conn, selectors.EVENT_READ)
        ready.register(sys.stdin, selectors.EVENT_READ)
        while True:
            for key, _ in ready.select():
                if key.fileobj is conn:
                    data = conn.recv(65536)
                    if not data:
                        sys.exit(0)
                    sys.stdout.buffer.write(data)
                    sys.stdout.buffer.flush()
                else:
                    data = os.read(sys.stdin.fileno(), 65536)
                    if data:
                        conn.sendall(data)
                    else:
                        ready.unregister(sys.stdin)
                        conn.shutdown(socket.SHUT_WR)
`

const seleniumReady = `kill -0 "$(cat /tmp/atl-firefox.pid)" && /usr/bin/python3 -c 'import socket; socket.create_connection(("127.0.0.1", 5900), timeout=2).close()'`
