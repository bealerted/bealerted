"""What is around the programs in the test of the chart: a source of metrics, whose answer to any
query is 1, and a receiver of notifications, which writes one line for each alert."""

import http.server
import json
import time


class Handler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
        if self.path == "/notifications":
            for alert in json.loads(body)["alerts"]:
                print(alert["labels"]["alertname"], alert["status"], flush=True)
        self.answer()

    def do_GET(self):
        self.answer()

    def answer(self):
        result = [{"metric": {}, "value": [time.time(), "1"]}]
        body = json.dumps({"status": "success", "data": {"resultType": "vector", "result": result}}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


http.server.ThreadingHTTPServer(("", 8080), Handler).serve_forever()
