# `stdio-tracker` (L2 `stdio` JSON-RPC 2.0 `WatchableTracker` Example)

This zero-dependency Python 3 plugin demonstrates XTwin's L2 `stdio` JSON-RPC 2.0 protocol for `kind: tracker` with `watchable: true`.

## Files

- `plugin.yaml` — Declares `kind: tracker`, `transport: stdio`, `watchable: true`, and `command: ["python3", "tracker.py"]`.
- `tracker.py` — Implements `plugin.health`, `tracker.sync_task`, and `tracker.poll_records` against a JSON ledger file (`XTWIN_TRACKER_LEDGER` or `./ledger.json`).

## Usage

Copy `examples/plugins/stdio-tracker/` into `<workspace>/plugins/stdio-tracker/`, then verify with:

```bash
xtwin security scan ./plugins/stdio-tracker
xtwin plugin list --workspace ./my-twin
xtwin doctor --workspace ./my-twin
```
