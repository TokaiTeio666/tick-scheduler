"""Tiny HTTP callback target used for local smoke tests and fault drills.

GET/POST /ok            -> 200 {"ok":true}
GET/POST /fail          -> 500 {"ok":false}
GET/POST /slow          -> sleeps $SLOW_SECONDS (default 60) then 200
GET/POST /slow-once     -> first $SLOW_ONCE_SLOW_CALLS (default 1) calls sleep
                           $SLOW_SECONDS, later calls return 200 immediately
                           (used to make a timed-out attempt succeed on retry)
GET      /stats         -> counters as JSON
"""
import json
import os
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

COUNTS = {"ok": 0, "fail": 0, "slow": 0, "slow_once": 0}
LOCK = threading.Lock()
SLOW_SECONDS = float(os.environ.get("SLOW_SECONDS", "60"))
SLOW_ONCE_SLOW_CALLS = int(os.environ.get("SLOW_ONCE_SLOW_CALLS", "1"))


class Handler(BaseHTTPRequestHandler):
    def _handle(self):
        path = self.path.split("?")[0].lstrip("/") or "ok"
        length = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(length) if length else b""
        if path == "stats":
            with LOCK:
                payload = json.dumps(COUNTS).encode()
            self._send(200, payload)
            return
        if path == "slow":
            with LOCK:
                COUNTS["slow"] += 1
            time.sleep(SLOW_SECONDS)
            self._send(200, b'{"ok":true,"slow":true}')
            return
        if path == "slow-once":
            with LOCK:
                COUNTS["slow_once"] += 1
                call_no = COUNTS["slow_once"]
            sys.stderr.write("callback slow-once call=%d/%d\n" % (call_no, SLOW_ONCE_SLOW_CALLS))
            sys.stderr.flush()
            if call_no <= SLOW_ONCE_SLOW_CALLS:
                time.sleep(SLOW_SECONDS)
                self._send(200, b'{"ok":true,"slow":true}')
            else:
                with LOCK:
                    COUNTS["ok"] += 1
                self._send(200, b'{"ok":true,"slow":false}')
            return
        name = "fail" if path.startswith("fail") else "ok"
        with LOCK:
            COUNTS[name] += 1
        status = 500 if name == "fail" else 200
        sys.stderr.write("callback %s %s body=%r\n" % (self.command, self.path, body[:200]))
        sys.stderr.flush()
        self._send(status, json.dumps({"ok": status == 200, "path": path}).encode())

    def _send(self, status, payload):
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        try:
            self.wfile.write(payload)
        except Exception:
            pass

    do_GET = _handle
    do_POST = _handle
    do_PUT = _handle

    def log_message(self, fmt, *args):
        pass


if __name__ == "__main__":
    port = int(sys.argv[1]) if len(sys.argv) > 1 else 18080
    srv = ThreadingHTTPServer(("0.0.0.0", port), Handler)
    sys.stderr.write("callback server listening on :%d\n" % port)
    sys.stderr.flush()
    srv.serve_forever()
