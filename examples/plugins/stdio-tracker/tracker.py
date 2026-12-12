#!/usr/bin/env python3
"""Zero-dependency example XTwin L2 stdio JSON-RPC 2.0 WatchableTracker plugin.

Reads one newline-delimited JSON-RPC 2.0 request from stdin and writes one
JSON-RPC 2.0 response line to stdout.
"""

import hashlib
import json
import os
import sys


def ledger_path() -> str:
    return os.environ.get("XTWIN_TRACKER_LEDGER") or os.path.join(
        os.path.dirname(os.path.abspath(__file__)), "ledger.json"
    )


def load_ledger(path: str) -> dict:
    if not os.path.exists(path):
        return {}
    with open(path, "r", encoding="utf-8") as fh:
        data = json.load(fh)
        return data if isinstance(data, dict) else {}


def save_ledger(path: str, data: dict) -> None:
    parent = os.path.dirname(os.path.abspath(path))
    if parent:
        os.makedirs(parent, exist_ok=True)
    tmp_path = f"{path}.tmp"
    with open(tmp_path, "w", encoding="utf-8") as fh:
        json.dump(data, fh, indent=2, sort_keys=True)
    os.replace(tmp_path, path)


def handle_request(req: dict) -> dict:
    req_id = req.get("id", "1")
    method = req.get("method", "")
    params = req.get("params") or {}

    if method == "plugin.health":
        path = ledger_path()
        return {
            "jsonrpc": "2.0",
            "id": req_id,
            "result": {
                "state": "healthy",
                "detail": f"stdio-tracker ledger ready ({os.path.basename(path)})",
            },
        }

    if method == "tracker.sync_task":
        task_id = str(params.get("task_id") or "").strip()
        status = str(params.get("status") or "").strip()
        fields = params.get("fields")
        if not isinstance(fields, dict):
            fields = {}
        if not task_id:
            return {
                "jsonrpc": "2.0",
                "id": req_id,
                "error": {"code": -32602, "message": "task_id is required"},
            }
        path = ledger_path()
        ledger = load_ledger(path)
        title = str(fields.get("title") or task_id)
        payload_hash = hashlib.sha256(
            json.dumps({"status": status, "fields": fields}, sort_keys=True).encode("utf-8")
        ).hexdigest()[:16]
        ledger[task_id] = {
            "record_id": task_id,
            "title": title,
            "status": status,
            "task_id": task_id,
            "fields": fields,
            "hash": payload_hash,
        }
        save_ledger(path, ledger)
        return {
            "jsonrpc": "2.0",
            "id": req_id,
            "result": {"ok": True, "task_id": task_id, "status": status},
        }

    if method == "tracker.poll_records":
        limit = int(params.get("limit") or 50)
        ledger = load_ledger(ledger_path())
        records = [ledger[k] for k in sorted(ledger.keys())][: max(0, limit)]
        return {
            "jsonrpc": "2.0",
            "id": req_id,
            "result": {"records": records},
        }

    return {
        "jsonrpc": "2.0",
        "id": req_id,
        "error": {"code": -32601, "message": f"method not found: {method}"},
    }


def main() -> int:
    raw = sys.stdin.readline()
    if not raw:
        resp = {
            "jsonrpc": "2.0",
            "id": "",
            "error": {"code": -32700, "message": "empty stdin"},
        }
    else:
        try:
            req = json.loads(raw)
        except json.JSONDecodeError as exc:
            resp = {
                "jsonrpc": "2.0",
                "id": "",
                "error": {"code": -32700, "message": f"invalid JSON: {exc}"},
            }
        else:
            resp = handle_request(req)
    sys.stdout.write(json.dumps(resp, ensure_ascii=False) + "\n")
    sys.stdout.flush()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
