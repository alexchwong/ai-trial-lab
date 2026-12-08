package atl

// Stock Selenium starts a network-facing automation server. This candidate
// uses its packaged Firefox and X tools without starting the Selenium stack.
// Keep the command constant and pass the launch URL separately.
const seleniumBrowserCommand = `
set -eu
export DISPLAY=:99 XDG_RUNTIME_DIR=/tmp/atl-runtime
mkdir -m 700 "$XDG_RUNTIME_DIR"
Xvfb "$DISPLAY" -screen 0 1024x768x24 -nolisten tcp &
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
echo "$!" > /tmp/atl-firefox.pid
x11vnc -display "$DISPLAY" -rfbport 5900 -rfbportv6 0 -listen 127.0.0.1 -noipv6 -forever -nopw -nosel -noremote &
# Exiting the launch shell stops the container and its relay on any child exit.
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
