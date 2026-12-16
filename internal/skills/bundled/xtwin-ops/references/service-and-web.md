# OS Daemons (`launchd` / `systemd`), Web Console & Multi-Workspace Ops

## 0. Multi-Workspace Fleet Control & `@alias` Addressing

```bash
# Discover all workspaces, running PIDs, loopback Web /healthz, binary staleness & host conflicts
xtwin workspace list
xtwin workspace list --deep      # + SQLite gate pause, pending approvals, outbox, deferred, KB & spend

# Service-focused fleet view and rolling restarts
xtwin service ps
xtwin service restart --all      # or service stop --all / service start --all

# Target any workspace by @alias across all CLI subcommands
xtwin -w @<alias> doctor
xtwin -w @<alias> web login-url
```

## 1. Managing Per-Workspace Background Services

XTwin binds one OS service unit per workspace (`workspace.service_label`, defaulting to `io.xtwin.<workspace.name>`):

```bash
WS=~/.xtwin/xtwin-workspace-<name>

# Install plist/unit only, or install + load immediately with --load
xtwin service install --load --workspace "$WS"

# Stop cleanly (writes <ws>/.manually-stopped sentinel so watchdog/AutoRun pauses intentionally)
xtwin service stop --workspace "$WS"

# Clear .manually-stopped and start daemon
xtwin service start --workspace "$WS"

# Inspect live PID / loaded / sentinel state
xtwin service status --workspace "$WS"

# Unload and remove ~/Library/LaunchAgents/io.xtwin.<label>.plist (or systemd unit)
xtwin service uninstall --workspace "$WS"
```

### Platform Gotchas

- **macOS `service install` without `--load`**: Installing writes the `.plist` and leaves `loaded: false` unless `--load` is passed or `xtwin service start --workspace "$WS"` runs afterward.
- **Changing `workspace.service_label`**: Stop and `service uninstall` using the *old* workspace/label **before** editing `service_label` or moving `<ws>`, otherwise the old `.plist` stays loaded.
- **Multiple workspaces on one host**:
  1. Distinct `workspace.service_label` (`io.xtwin.<name>`).
  2. Distinct `web.addr` (`127.0.0.1:8080`, `:8081`, `:8090`, ...).
  3. Separate IM bot credentials per independent SQLite workspace.
  4. Separate runtime dirs and writable knowledge vaults.

---

## 2. Embedded Web Console Access & Login

XTwin protects its embedded Web Console and `/api/*` endpoints with a Bearer token (`XTWIN_WEB_TOKEN` in `<ws>/.env`, or an auto-generated secret persisted inside `<ws>/data/`).

```bash
# Preferred: mint a 30-second single-use login URL (does not expose raw Bearer token)
xtwin web login-url --workspace "$WS"

# Custom TTL or explicit base URL
xtwin web login-url --workspace "$WS" --ttl 2m --base-url http://127.0.0.1:8090

# Check whether token is configured (masked by default)
xtwin web token --workspace "$WS"

# Reveal raw Bearer token only when the user explicitly requests it for API calls/login
xtwin web token --reveal --workspace "$WS"
```

### Multi-Workspace Web Overview (Peer Switcher & Read-Only Hub)

- **Single-workspace Peer Switcher**: Each workspace's Web Console automatically shows a non-secret topbar workspace switcher when `web.discover_peers` is enabled (default `true`), jumping between local loopback consoles without sharing tokens or DBs.
- **Standalone Read-Only Hub (`xtwin hub`)**: Aggregates all local workspaces on one read-only screen (`127.0.0.1:8070`) and mints 30s single-use login URLs into individual workspace consoles:

```bash
xtwin hub serve                  # Starts read-only Hub on 127.0.0.1:8070
xtwin hub login-url              # Mint 30s single-use Hub login ticket
xtwin hub token                  # Inspect Hub token (pass --reveal for raw secret)

# Manage background OS daemon for Hub Console (io.xtwin.hub)
xtwin hub service install --load # Install & start Hub launchd/systemd unit (--addr, --allow-non-loopback, --dry-run, --os)
xtwin hub service status         # Inspect Hub daemon PID and state
xtwin hub service restart        # Cleanly restart Hub daemon (also: start, stop, uninstall)
```

### Remote Control via `--server-url`

Supported read/control CLI subcommands can forward requests to a running Web Console API:

```bash
xtwin --server-url http://127.0.0.1:8090 gate status
```
