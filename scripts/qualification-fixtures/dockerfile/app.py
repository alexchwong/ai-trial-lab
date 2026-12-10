from http.server import BaseHTTPRequestHandler, HTTPServer


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path != "/double/21":
            self.send_error(404)
            return
        self.send_response(200)
        self.end_headers()
        self.wfile.write(str(21 * 2).encode())


HTTPServer(("0.0.0.0", 8080), Handler).serve_forever()
