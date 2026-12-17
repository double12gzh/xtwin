# Troubleshooting, Tracing & SQLite Store Backup/Restore

## 1. First-Line Diagnostics

```bash
WS=~/.xtwin/xtwin-workspace-<name>

# Full health check (config, souls, prompt budget, SQLite, sync cursors, outbox, channels, KB, TCC paths, fallbacks)
xtwin doctor --workspace "$WS"

# Inspect Pi/OMP runtime model configs, fallback cycles, and high-error telemetry
xtwin doctor models --workspace "$WS"

# Trace full chronological causal chain for any request_id, task_id, approval_id, or effect_id
xtwin why --workspace "$WS" <id>

# Immutable local audit trail
xtwin audit list --workspace "$WS" --limit 20
```

### Daemon Logs

Structured JSON logs are written inside the runtime workspace:
- `<ws>/logs/xtwin.log` (all daemon activity, channel stream status, scheduler ticks)
- `<ws>/logs/xtwin-error.log` (warnings/errors only)

```bash
tail -n 50 "$WS/logs/xtwin.log"
tail -n 50 "$WS/logs/xtwin-error.log"
```

---

## 2. Outbox Effects, Deferred Queue & Offline Route Debugging

```bash
# Reconcile uncertain external side effects (doctor exits 2 when uncertain effects exist)
xtwin effect list --workspace "$WS" --status uncertain
xtwin effect reconcile --workspace "$WS" <effect_id> --to succeeded --evidence "<reason>"   # --to: succeeded | dropped

# Inspect or replay deferred inbound events buffered during pause/backlog
xtwin deferred list --workspace "$WS"
xtwin deferred replay --workspace "$WS"

# Offline zero-side-effect single-message admission & routing check
xtwin admission test --workspace "$WS" "<message>"

# Offline routing benchmark suite & redacted golden fixture capture
xtwin route eval --workspace "$WS" --cases <fixture.json>
xtwin route eval capture --workspace "$WS" --source all --out <fixture.json>
```

---

## 3. Safe SQLite Backup, Restore & Directory Migration

Never copy a live SQLite DB while `xtwin serve` is writing to it unless using online `xtwin store backup`:

```bash
# Online integrity-verified backup (0600, VACUUM INTO)
xtwin store backup --workspace "$WS" --keep 5

# Safe restore (stop daemon first if running)
xtwin service stop --workspace "$WS"
xtwin store restore --workspace "$WS" <backup.db>
xtwin service start --workspace "$WS"
```

When migrating a runtime workspace directory manually:
1. Run `xtwin service stop --workspace "$OLD_WS"` and (if changing `service_label`) `xtwin service uninstall --workspace "$OLD_WS"`.
2. Move/copy `<ws>` (`data/xtwin.db`, `.env`, `config.local.yaml`, `logs/`), preserving `0600` permissions on `.env`, `config.local.yaml`, and `data/xtwin.db`.
3. Remove `<new_ws>/.manually-stopped` if moving to a fresh path, run `xtwin service install --load --workspace "$NEW_WS"` (or `service install` + `service start`), and verify with `xtwin doctor --workspace "$NEW_WS"`.

---

## 4. Secret-Safe Workspace Export & Import

Use `xtwin export` and `xtwin import` to migrate a workspace across machines or share a sanitized template without ever bundling raw `.env` secrets:

```bash
# Full migration archive (online VACUUM INTO SQLite snapshot + config + agents + plugins + .env.keys)
xtwin export --workspace "$WS" --mode full --output ./workspace-full.tar.gz

# Shareable template archive (sanitized config.yaml + SOUL/MEMORY + L1 plugins + .env.keys; excludes data/, logs/, config.local.yaml)
xtwin export --workspace "$WS" --mode template --output ./workspace-template.tar.gz

# Import into ~/.xtwin/<name> (enforces macOS TCC guard, verifies manifest checksums, writes 0600 .env template)
xtwin import ./workspace-full.tar.gz --name my-twin
```
