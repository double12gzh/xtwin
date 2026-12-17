# Orchestrator Sync, Confined Remote Nodes & MCP Bridge

## 1. Declarative SSOT External Orchestrator Sync (`xtwin sync`)

Reconcile `sync/orchestrator-sync.yaml` (skills, agents, projects, squads, labels, autopilots) one-way to the orchestrator named by the manifest's **required** `target_plugin`. That plugin must be mounted on the plugin host and implement `sdk.SyncTarget`. There is no implicit fallback, and the sync target is independent of `executor.type`.

```bash
WS=~/.xtwin/xtwin-workspace-<name>

# Local SSOT checks, then compare every declared field against live remote state or a snapshot file
xtwin sync verify-drift --workspace "$WS"
xtwin sync verify-drift --workspace "$WS" --live
xtwin sync verify-drift --workspace "$WS" --snapshot /tmp/remote-snapshot.json

# Render the plan (includes `unsupported` declared fields the target cannot write)
xtwin sync plan --workspace "$WS"

# `apply` defaults to --dry-run=true; pass --apply to mutate the remote orchestrator
xtwin sync apply --workspace "$WS" --dry-run
xtwin sync apply --workspace "$WS" --apply
xtwin sync apply --workspace "$WS" --apply --skip-unsupported
```

Optional overrides: `--file <path/to/orchestrator-sync.yaml>`, `--workspace-id <id>`, `--profile <name>`.

Rules agents must respect:
- Only declared fields are written. Omitted fields (for example a model chosen in the orchestrator UI) are never cleared.
- Agents support optional `description`, `visibility` (`private|workspace`), `runtime_provider`, `previous_names` (in-place rename), and `conversation_starters` (plain string or `{label, prompt}`).
- The agent persona is SOUL (fragments expanded) + `---` + MEMORY, the same as the runtime persona.
- Top-level `external_skills` declares shared-library skill names expected to already exist remotely (never uploaded; bound by ID to agents; missing referenced ones fail with `remote_missing_external_skill`). Top-level `managed_only_skills` audits all non-archived remote agents (managed and unmanaged) and reports `remote_unauthorized_skill_binding` when a restricted skill is attached without manifest declaration.
- `skill_assignment` / `member_reconcile` default to `additive`: missing entries are attached and nothing is removed. Use `exact` to replace with the declared set.
- Projects support optional `description`, `icon`, `status`, `lead`, and `previous_titles` (in-place rename).
- Squads need `leader` and support optional `description` and `previous_names` (in-place rename). `playbook_file` becomes the squad instructions. `member_roles` only changes roles that are explicitly declared.
- An autopilot `playbook_file` supersedes `description` as the run prompt; `issue_title_template` sets the generated issue title template; `subscriber_policy: creator` and `subscribers` reconcile subscribers additively.
- Top-level `archived_agents` asserts retired remote agents are archived (`remote_unarchived_agent` if still active; never auto-archives). Remote objects are never deleted; extras are reported as `remote_unmanaged_*` (allowlist via `unmanaged_allowlist`), and archived matches are reported as `remote_archived_*` and never recreated.
- `apply` fails closed (`ok:false`, no writes) on declared fields the target cannot write, unless the remote value is readable and equal or `--skip-unsupported` is passed. Report skipped fields to the operator.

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
