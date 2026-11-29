#!/usr/bin/env python3
"""Zero-dependency example XTwin L2 HTTP Webhook Hook plugin.

Run:
    python3 examples/plugins/webhook-guard/server.py

Copy plugin.yaml into <your-workspace>/plugins/webhook-guard/plugin.yaml to activate
without modifying a single line of XTwin source code.
"""

from http.server import BaseHTTPRequestHandler, HTTPServer
import json

FORBIDDEN_TERMS = ("drop table", "rm -rf /", "exfiltrate")


class GuardHandler(BaseHTTPRequestHandler):
    def do_GET(self) -> None:
        if self.path == "/health":
            self._send_json(200, {"state": "healthy", "detail": "webhook-guard ready"})
            return
        self._send_json(404, {"error": "not found"})

    def do_POST(self) -> None:
        length = int(self.headers.get("Content-Length", "0"))
        body = self.rfile.read(length) if length > 0 else b"{}"
        try:
            payload = json.loads(body.decode("utf-8"))
        except json.JSONDecodeError:
            self._send_json(400, {"allow": False, "deny_reason": "invalid JSON payload"})
            return

        text = str(payload.get("text") or "").lower()
        for term in FORBIDDEN_TERMS:
            if term in text:
                self._send_json(
                    200,
                    {
                        "allow": False,
                        "deny_reason": f"blocked by webhook-guard policy: matched '{term}'",
                    },
                )
                return

        self._send_json(
            200,
            {
                "allow": True,
                "extra_meta": {"checked_by": "webhook-guard"},
            },
        )

    def _send_json(self, status: int, data: dict) -> None:
        raw = json.dumps(data, ensure_ascii=False).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json; charset=utf-8")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)


if __name__ == "__main__":
    server = HTTPServer(("127.0.0.1", 8787), GuardHandler)
    print("webhook-guard listening on http://127.0.0.1:8787")
    server.serve_forever()
