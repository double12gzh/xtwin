# Extensions & Remote Node

> Back to [CLI Reference Index](../CLI_REFERENCE.md)

Commands for inspecting, health-checking, and integrity-locking L1/L2/L3 plugins, calling or serving MCP tools, and running XTwin's confined remote-node agent.

| Command | Summary |
| :--- | :--- |
| [`xtwin plugin`](#xtwin-plugin) | List, probe, integrity-lock, verify, and roll back L1/L2/L3 plugins |
| [`xtwin mcp`](#xtwin-mcp) | List, test-invoke, and serve built-in & workspace MCP tools |
| [`xtwin node`](#xtwin-node) | Run confined `stdio` or Unix-socket remote-node RPC host |

---

## `xtwin plugin`

Inspect, health-check, integrity-lock, and roll back L1 declarative packs, L2 protocol plugins, and L3 Go SDK plugins.

### Subcommands

- `xtwin plugin list`: List all built-in, SDK, declarative, and protocol plugins.
- `xtwin plugin check`: Run health probes against mounted plugins.
- `xtwin plugin lock`: Audit plugins and L1 skill packs, record `plugins.lock.json`, and save an atomic rollback snapshot.
  - `--lockfile string`: Override path to `plugins.lock.json`
  - `--keep int` (`10`): Maximum number of rollback snapshots to retain
  - `--no-snapshot`: Update `plugins.lock.json` without writing a rollback snapshot
  - `--skip-audit`: Record digests with `audit_status=unaudited` without static security scan
- `xtwin plugin verify [--lockfile <path>]`: Verify workspace plugins and L1 skill packs against `plugins.lock.json`.
- `xtwin plugin rollback`: Atomically restore `plugins/` and `plugins.lock.json` from a prior snapshot.
  - `--previous`: Roll back to the snapshot preceding the active snapshot
  - `--snapshot string`: Restore a specific snapshot ID
  - `--lockfile string`: Override path to `plugins.lock.json`

```bash
xtwin plugin list -w @solo
xtwin plugin check -w @solo
xtwin plugin lock -w @solo
xtwin plugin verify -w @solo
```

---

## `xtwin mcp`

Inspect, test-invoke, and bridge tools exposed by XTwin built-in providers (`kb__*`, `resource__*`) and configured external MCP servers.

### `xtwin mcp list`

List all discovered built-in and configured MCP server tools.

```text
xtwin mcp list [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--tools` | `string` | — | Optional comma-separated tool allowlist (e.g. `resource__read_chunk,kb__*`) |

### `xtwin mcp call`

Invoke a qualified tool (`<server>__<tool>`) directly for testing.

```text
xtwin mcp call [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--tool` | `string` | — | Qualified tool name (`<server>__<tool>`) |
| `--args` | `string` | `"{}"` | JSON object of tool arguments |

### `xtwin mcp serve`

Run XTwin's built-in MCP bridge over `stdio` JSON-RPC 2.0.

```text
xtwin mcp serve [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--stdio` | `bool` | `false` | Serve JSON-RPC 2.0 MCP protocol over stdin/stdout |
| `--tools` | `string` | `XTWIN_MCP_TOOLS` | Optional comma-separated tool allowlist |

```bash
xtwin mcp list -w @solo
xtwin mcp call --tool kb__search --args '{"query":"WAL"}' -w @solo
```

---

## `xtwin node`

Run XTwin's confined remote-node agent over NDJSON-RPC 2.0 (`--stdio` for SSH transport or `--unix-socket <path>` with detached task retention). All file, Git, and task operations are strictly confined to explicitly allowlisted roots with symlink containment.

```text
xtwin node [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--stdio` | `bool` | `false` | Serve NDJSON-RPC 2.0 over stdin/stdout |
| `--unix-socket` | `string` | — | Serve NDJSON-RPC 2.0 over a local `0600` Unix domain socket |
| `--allowed-repo-roots` | `strings` | — | Read-only confined repository roots for inspection and base repos |
| `--allowed-worktree-roots` | `strings` | — | Writable confined worktree roots for worktrees and hosted tasks |
| `--allowed-root` | `string` | — | Legacy single confined directory root for `fs.*`, `git.*`, `node.task_*` |
| `--allowed-task-commands` | `strings` | — | Optional executable allowlist for `node.task_start` |
| `--readonly` | `bool` | `false` | Block mutating Git and detached task operations |

```bash
xtwin node --stdio \
  --allowed-repo-roots /srv/repos \
  --readonly
```
