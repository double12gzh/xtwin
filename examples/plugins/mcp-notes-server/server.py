#!/usr/bin/env python3
"""Zero-dependency stdlib Python MCP stdio server example for XTwin.

Exposes two tools:
- `add_note(title, content)`: stores a note in a local JSON file (default: /tmp/xtwin_notes.json)
- `list_notes()`: returns all saved notes

Configure in your workspace config.yaml:
  mcp_servers:
    - name: notes
      transport: stdio
      command: ["python3", "/abs/path/to/examples/plugins/mcp-notes-server/server.py"]
"""

import json
import os
import sys
from pathlib import Path

NOTES_FILE = Path(os.environ.get("XTWIN_NOTES_FILE", "/tmp/xtwin_notes.json"))


def load_notes() -> list[dict]:
    if not NOTES_FILE.exists():
        return []
    try:
        return json.loads(NOTES_FILE.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        return []


def save_notes(notes: list[dict]) -> None:
    NOTES_FILE.parent.mkdir(parents=True, exist_ok=True)
    NOTES_FILE.write_text(json.dumps(notes, ensure_ascii=False, indent=2), encoding="utf-8")


TOOLS = [
    {
        "name": "add_note",
        "description": "Save a short personal or team note to local storage.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "title": {"type": "string", "description": "Short note title"},
                "content": {"type": "string", "description": "Note body text"},
            },
            "required": ["title", "content"],
        },
    },
    {
        "name": "list_notes",
        "description": "List all saved notes from local storage.",
        "inputSchema": {
            "type": "object",
            "properties": {},
        },
    },
]


def handle_request(req: dict) -> dict | None:
    rid = req.get("id")
    method = req.get("method", "")
    params = req.get("params") or {}

    # Notifications carry no id and expect no response.
    if rid is None:
        return None

    if method == "initialize":
        result = {
            "protocolVersion": "2024-11-05",
            "capabilities": {"tools": {}},
            "serverInfo": {"name": "xtwin-mcp-notes", "version": "0.1.0"},
        }
    elif method == "tools/list":
        result = {"tools": TOOLS}
    elif method == "tools/call":
        name = params.get("name")
        args = params.get("arguments") or {}
        if name == "add_note":
            notes = load_notes()
            entry = {
                "id": len(notes) + 1,
                "title": str(args.get("title", "")).strip(),
                "content": str(args.get("content", "")).strip(),
            }
            notes.append(entry)
            save_notes(notes)
            result = {
                "content": [{"type": "text", "text": json.dumps({"saved": entry, "total": len(notes)}, ensure_ascii=False)}]
            }
        elif name == "list_notes":
            notes = load_notes()
            result = {
                "content": [{"type": "text", "text": json.dumps({"count": len(notes), "notes": notes}, ensure_ascii=False)}]
            }
        else:
            return {
                "jsonrpc": "2.0",
                "id": rid,
                "error": {"code": -32601, "message": f"unknown tool: {name}"},
            }
    else:
        return {
            "jsonrpc": "2.0",
            "id": rid,
            "error": {"code": -32601, "message": f"method not found: {method}"},
        }

    return {"jsonrpc": "2.0", "id": rid, "result": result}


def main() -> None:
    for line in sys.stdin:
        raw = line.strip()
        if not raw:
            continue
        try:
            req = json.loads(raw)
        except json.JSONDecodeError:
            continue
        resp = handle_request(req)
        if resp is not None:
            sys.stdout.write(json.dumps(resp, ensure_ascii=False) + "\n")
            sys.stdout.flush()


if __name__ == "__main__":
    main()
