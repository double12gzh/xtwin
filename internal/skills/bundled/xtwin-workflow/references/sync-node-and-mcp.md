# Orchestrator Sync, Confined Remote Nodes & MCP Bridge

## 1. Declarative SSOT External Orchestrator Sync (`xtwin sync`)

Synchronize `sync/orchestrator-sync.yaml` (agents, autopilots, schedules) to a configured `SyncableOrchestrator` (such as Multica):

```bash
WS=~/.xtwin/xtwin-workspace-<name>

# Check SSOT consistency against a local snapshot file or live remote orchestrator
xtwin sync verify-drift --workspace "$WS"
xtwin sync verify-drift --workspace "$WS" --live
xtwin sync verify-drift --workspace "$WS" --snapshot /tmp/remote-snapshot.json

# Render declarative sync plan with zero remote mutations
xtwin sync plan --workspace "$WS"

# Apply sync (`apply` defaults to --dry-run=true; pass --apply to mutate remote orchestrator)
xtwin sync apply --workspace "$WS" --dry-run
xtwin sync apply --workspace "$WS" --apply
```

Optional overrides: `--file <path/to/orchestrator-sync.yaml>`, `--workspace-id <id>`, `--profile <name>`.

---

## 2. Confined Remote Nodes (`xtwin node`)

### Client Subcommands (for configured `remote_nodes:` via `node_rpc` or allowlisted `ssh_exec`)

```bash
# List configured remote nodes and test connectivity
xtwin node list --workspace "$WS"
xtwin node ping --workspace "$WS" build-host --timeout 15s

# Browse and read bounded slices inside confined remote roots (node_rpc)
xtwin node ls --workspace "$WS" build-host
xtwin node read --workspace "$WS" build-host path/to/file.log --offset 0 --max-bytes 65536

# Execute an allowlisted command on ssh_exec or node_rpc remote nodes
xtwin node exec --workspace "$WS" build-host --timeout 30s -- git status -sb
# For node_rpc working dir or non-zero exit capture:
xtwin node exec --workspace "$WS" build-host --cwd /srv/repos/sample-service --allow-nonzero -- make test
```

### Controlled Node Host Mode (run on the remote machine)

```bash
# Serve NDJSON-RPC 2.0 over stdio or a 0600 Unix domain socket with strict confinement
xtwin node --stdio \
  --allowed-repo-roots /srv/repos \
  --allowed-worktree-roots /srv/worktrees \
  --allowed-task-commands git,go,make \
  --readonly

xtwin node --unix-socket /tmp/xtwin-node.sock --allowed-root /srv/repos
```

---

## 3. Built-In & Configured MCP Tools (`xtwin mcp`)

```bash
# List all discovered builtin providers and configured workspace MCP server tools
xtwin mcp list --workspace "$WS"
xtwin mcp list --workspace "$WS" --tools "kb__*,resource__read_chunk"

# Invoke a qualified tool (<server>__<tool>) directly for verification
xtwin mcp call --workspace "$WS" --tool kb__search --args '{"query":"deployment checklist","top_k":5}'

# Serve XTwin's builtin MCP bridge over stdio JSON-RPC 2.0 (for external MCP clients)
xtwin mcp serve --workspace "$WS" --stdio --tools "kb__*,task__*"
```
