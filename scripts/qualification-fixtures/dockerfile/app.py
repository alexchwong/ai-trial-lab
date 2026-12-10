from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path


STATE = Path("/state/fixture")


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/double/21":
            data = str(21 * 2).encode()
        elif self.path == "/fixture" and STATE.is_file():
            data = STATE.read_bytes()
        else:
            self.send_error(404)
            return
        self.send_response(200)
        self.end_headers()
        self.wfile.write(data)

    def do_PUT(self):
        length = int(self.headers.get("Content-Length", "0"))
        if self.path != "/fixture" or not 0 < length <= 64:
            self.send_error(400)
            return
        STATE.write_bytes(self.rfile.read(length))
        self.send_response(204)
        self.end_headers()


HTTPServer(("0.0.0.0", 8080), Handler).serve_forever()
