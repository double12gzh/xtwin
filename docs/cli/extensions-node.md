# Extensions & Remote Node

> Back to [CLI Reference Index](../CLI_REFERENCE.md)

Commands for inspecting, health-checking, and integrity-locking L1/L2/L3 plugins, calling or serving MCP tools, and running XTwin's confined remote-node agent.

| Command | Summary |
| :--- | :--- |
| [`xtwin plugin`](#xtwin-plugin) | List, probe, integrity-lock, verify, and roll back L1/L2/L3 plugins |
| [`xtwin mcp`](#xtwin-mcp) | List, test-invoke, and serve built-in & workspace MCP tools |
| [`xtwin sync`](#xtwin-sync) | Reconcile declared manifest fields to an external orchestrator and verify drift |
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

## `xtwin sync`

One-way sync of `sync/orchestrator-sync.yaml` to the orchestrator named by the manifest's **required** `target_plugin`. The target is resolved through the plugin host. It must be mounted (for example `executors.multica.enabled: true`) and implement `sdk.SyncTarget`, otherwise the command fails with a clear error. There is no implicit fallback target. The sync target is independent of `executor.type`.

```text
xtwin sync plan          [--file <manifest>] [--workspace-id <id>] [--profile <name>]
xtwin sync apply         [--apply] [--dry-run] [--skip-unsupported] [--file ...] [--workspace-id ...] [--profile ...]
xtwin sync verify-drift  [--live] [--snapshot <file.json>] [--file ...] [--workspace-id ...] [--profile ...]
```

| Flag | Default | Description |
| :--- | :--- | :--- |
| `--apply` | `false` | Mutate the remote orchestrator (`apply` is a dry run unless this is set) |
| `--dry-run` | `true` | Local preflight + plan only; no remote reads or writes |
| `--skip-unsupported` | `false` | Apply supported fields and list unsupported declared fields under `skipped` instead of failing |
| `--live` | `false` | `verify-drift`: collect a live remote snapshot and compare every declared field |
| `--snapshot` | — | `verify-drift`: compare against a JSON `RemoteSyncSnapshot` file |
| `--workspace-id`, `--profile` | — | Remote scope overrides (target must implement `sdk.SyncScopeOverrider`) |

**Semantics**

- **Declared-only writes:** only fields present in the manifest are written. An omitted field (for example an agent `model` set in the orchestrator UI) is never cleared or overwritten.
- **Agents:** optional `description`, `visibility` (`private|workspace`), `runtime_provider` (resolves an online runtime matching the provider on create/update), `previous_names` (in-place rename via `remote_agent_name_drift`), `model`, `thinking_level`, `max_concurrent_tasks`, `skills`, `custom_args`, and `conversation_starters` (each entry accepts either a plain prompt string or `{label, prompt}`).
- **Persona:** agent instructions are SOUL (with <code v-pre>{{fragment:...}}</code> expanded) + `\n\n---\n\n` + MEMORY (when `memory_file` exists and is non-empty), identical to the runtime persona.
- **Skills:** only directories under `skills_dir` that contain `SKILL.md` are synced, and only if they have no `plugin.yaml` or a `plugin.yaml` with `kind` `pack`/`skill`. Hook and executor plugins are skipped. Auxiliary files under `references/`, `scripts/`, `assets/` and `config/` are uploaded. Remote skills missing from `skills_dir` are treated as a shared library and never reported.
- **External & managed-only skills:** top-level `external_skills` declares shared-library skill names expected to already exist remotely (never uploaded; missing referenced skills fail with `remote_missing_external_skill`, and IDs are resolved for agent skill binding). Top-level `managed_only_skills` restricts high-risk local or external skills so only manifest agents that explicitly declare them may hold them; any non-archived remote agent (managed or unmanaged) holding one without declaration is reported as `remote_unauthorized_skill_binding` (fail-closed in `verify-drift --live`, never auto-stripped on unmanaged agents).
- **Projects:** optional `description`, `icon`, `status`, `lead` (agent role key), and `previous_titles` (in-place rename via `remote_project_title_drift`).
- **Squads:** `leader` (required agent role key), optional `description`, `previous_names` (in-place rename via `remote_squad_name_drift`), `handoff_mode` (`leader|direct`), `playbook_file` (its content becomes the squad instructions), `members`, `member_roles` (`{role_key: role}`). A member's role is only changed when `member_roles` declares one.
- **Autopilots:** when `playbook_file` is set, its content is the run prompt and `description` is kept as local documentation. Optional `issue_title_template` sets the generated issue title template; `timezone` defaults to `UTC`. Optional `subscriber_policy` (`creator`) and `subscribers` (additive union of user IDs) reconcile autopilot subscribers (`remote_autopilot_subscribers_drift`).
- **Modes:** `skill_assignment` and `member_reconcile` are `additive` (default: attach missing entries, never remove) or `exact` (replace with the declared set).
- **Retired agents & never deletes:** top-level `archived_agents` asserts that retired remote agents are archived (reports `remote_unarchived_agent` if still active; never auto-archives and excludes them from `remote_unmanaged_agent`). Remote agents, projects, squads, labels and autopilots not in the manifest are reported as `remote_unmanaged_*` unless they appear in `unmanaged_allowlist` (`agents`, `projects`, `squads`, `labels`, `autopilot_title_prefixes`). A matching archived remote object is reported as `remote_archived_*` and is never recreated.
- **Unsupported fields:** each target declares the fields it can write and read. `plan` lists declared fields the target cannot write. `apply` fails closed on them (`ok:false`, no writes) unless the remote value is readable and already equal, or `--skip-unsupported` is passed. For Multica, `workspace_settings.*` is readable but not writable.
- **Metadata:** `agents[].team`, `squads[].team` and `projects[].agents` are local grouping and validation metadata. They are not synced, by design.

```bash
xtwin sync verify-drift --workspace "$WS" --live
xtwin sync plan --workspace "$WS"
xtwin sync apply --workspace "$WS" --apply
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
