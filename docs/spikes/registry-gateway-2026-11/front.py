# Fake private registry for the gateway spike: Basic auth (u:p) in front of an
# open registry backend; every method proxied (push works with auth, pull too).
# usage: front.py <listen-ip> <port> <backend host:port>
import base64
import http.server
import sys
import urllib.error
import urllib.request

LISTEN, PORT, BACKEND = sys.argv[1], int(sys.argv[2]), sys.argv[3]
OK = "Basic " + base64.b64encode(b"u:p").decode()


class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def go(self, body):
        if self.headers.get("Authorization") != OK:
            self.send_response(401)
            self.send_header("WWW-Authenticate", 'Basic realm="private"')
            self.send_header("Content-Length", "0")
            self.end_headers()
            return
        n = int(self.headers.get("Content-Length") or 0)
        data = self.rfile.read(n) if n else None
        keep = ("accept", "range", "content-type", "content-length")
        req = urllib.request.Request("http://" + BACKEND + self.path, data=data, method=self.command,
                                     headers={k: v for k, v in self.headers.items() if k.lower() in keep})
        try:
            r = urllib.request.urlopen(req)
        except urllib.error.HTTPError as e:
            r = e
        self.send_response(r.status)
        for k, v in r.headers.items():
            if k.lower() == "location" and v.startswith("http://" + BACKEND):
                v = v[len("http://" + BACKEND):]  # keep upload URLs on the front
            if k.lower() not in ("transfer-encoding", "connection"):
                self.send_header(k, v)
        self.end_headers()
        if body:
            self.wfile.write(r.read())

    def do_GET(self):
        self.go(True)

    def do_HEAD(self):
        self.go(False)

    def do_POST(self):
        self.go(True)

    def do_PUT(self):
        self.go(True)

    def do_PATCH(self):
        self.go(True)


http.server.ThreadingHTTPServer((LISTEN, PORT), H).serve_forever()
