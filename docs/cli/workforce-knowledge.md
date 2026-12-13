# Background Jobs, Tasks, Forge & Knowledge

> Back to [CLI Reference Index](../CLI_REFERENCE.md)

Commands for 0-Token background jobs and one-shot scheduled actions, SQLite tasks and concurrency slots, unified GitHub/GitCode/GitLab Forge operations, and the Markdown/Obsidian/Git knowledge flywheel.

| Command | Summary |
| :--- | :--- |
| [`xtwin job`](#xtwin-job) | List/run 0-Token background jobs and schedule/cancel future actions |
| [`xtwin task`](#xtwin-task) | Manage local tasks, concurrency slot locks, and review verdicts |
| [`xtwin forge`](#xtwin-forge) | Validate branches and list, create, or inspect PRs/MRs |
| [`xtwin kb`](#xtwin-kb) | Sync, hybrid-search, lint, draft, promote, archive, and graduate KB notes |

---

## `xtwin job`

Inspect and trigger 0-Token background jobs (`forge_pr_reconciler`, `tracker_watcher`, `health_watchdog`, `deferred_replayer`, `data_retention_pruner`, `kb_vault_sync`, plus SDK jobs) and manage one-shot scheduled actions.

### `xtwin job list` & `run`

- `xtwin job list`: List all registered 0-Token background jobs and intervals.
- `xtwin job run <job_name> [--dry-run]`: Execute one job immediately (`--dry-run` previews without mutating state or sending notifications).

### `xtwin job schedule`, `scheduled`, & `cancel`

Schedule a one-shot future agent action (with optional delayed read-only post-verification) or inspect/cancel pending schedules.

```text
xtwin job schedule [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--at` | `string` | — | Execution time: `+15m`, `+2h`, `HH:MM`, or RFC3339 |
| `--prompt` | `string` | — | Instruction prompt to dispatch at `run_at` |
| `--agent` | `string` | default role | Target agent name |
| `--kind` | `string` | `"agent_dispatch"` | Scheduled action kind |
| `--channel` | `string` | — | Optional channel name for replies or card updates |
| `--thread` | `string` | — | Optional channel thread/chat ID |
| `--expires-at` | `string` | — | Optional expiration fence (`+1h`, `HH:MM`, or RFC3339; must follow `--at`) |
| `--post-check-after` | `string` | — | Optional delayed post-verification delay (e.g. `5m`) |
| `--card-ref` | `string` | — | Optional progress/interactive card ref to flip on post-check |
| `--actor` | `string` | `"cli-operator"` | Operator ID recorded in audit logs |

- `xtwin job scheduled [--status pending|consumed|cancelled|failed] [--limit 50]`
- `xtwin job cancel <SCH-ID> [--actor cli-operator]`

```bash
xtwin job list -w @rd
xtwin job run health_watchdog --dry-run -w @rd
xtwin job schedule --at +30m --agent triage \
  --prompt "Verify release CI status" -w @rd
```

---

## `xtwin task`

Manage SQLite source-of-truth tasks, exclusive resource concurrency locks, and three-state independent review verdicts.

### `xtwin task create`, `list`, & `update`

- `xtwin task list [--limit 50]`: List tracked workspace tasks.
- `xtwin task create`: Create a task using `workspace.task_id_prefix`.
  - `--title`, `--agent` (default `roles.default`), `--repo`, `--status` (`"open"`), `--worktree`, `--external-id`, `--source-ref`
- `xtwin task update [task_id]`: Update an existing task (`--id`, `--status open|pending_approval|in_progress|pr_open|merged|closed`, `--repo`, `--pr-number`, `--pr-url`, `--worktree`, `--external-id`, `--source-ref`, `--head`, `--progress`, `--sync-tracker`).

### `xtwin task slot-acquire` & `slot-release`

Acquire or release an exclusive resource lock (exits with code **`2`** on lock conflict or holder mismatch).

- `xtwin task slot-acquire --resource <res> --holder <id> [--agent <a>] [--stage work]`
- `xtwin task slot-release --resource <res> --holder <id>`

### `xtwin task review-inspect` & `review`

Inspect a bare/normal Git diff range without checkout and record a three-state review verdict (`APPROVE | REQUEST_CHANGES | BLOCKED`) via Outbox.

- `xtwin task review-inspect`: `--repo`, `--path`, `--base`, `--head` (`"HEAD"`), `--max-bytes`
- `xtwin task review`: `--task-id`, `--reviewer`, `--verdict` (`APPROVE | REQUEST_CHANGES | BLOCKED`), `--commit-sha`, `--summary`, `--to-agent`, `--idempotency-key`

```bash
xtwin task create --title "Fix JWT refresh race" --repo auth -w @rd
xtwin task list -w @rd
xtwin task review-inspect --repo auth --base main --head HEAD -w @rd
```

---

## `xtwin forge`

Unified Git Forge CLI across GitHub, GitCode, and GitLab repositories configured under `repos:`.

### `xtwin forge check-branch`

Validate a branch name against the repo's configured `branch_prefix` and `issue_prefix` conventions:

```text
xtwin forge check-branch --repo <key|short> --branch <name>
```

### `xtwin forge pr list | create | inspect`

- `xtwin forge pr list --repo <key> [--state open|closed|all] [--limit 20]`
- `xtwin forge pr inspect --repo <key> --url <pr-url>`: Validate same-origin credentials before inspecting an external PR/MR URL.
- `xtwin forge pr create`:
  - `--repo`, `--title`, `--body`, `--head`, `--base`, `--draft`, `--context`
  - `--head-sha`, `--linked-issue`, `--task-id`, `--worktree`, `--source-ref`, `--sync-tracker`

```bash
xtwin forge check-branch --repo auth --branch agent/RD-142-jwt-fix -w @rd
xtwin forge pr list --repo auth --state open -w @rd
```

---

## `xtwin kb`

Synchronize, hybrid-search, lint, curate, and govern workspace Markdown/Obsidian/Git knowledge vaults.

### Indexing, Catalog & Search

- `xtwin kb sync [--vault <id>] [--rebuild]`: Incrementally index configured vaults (`--rebuild` forces full re-index).
- `xtwin kb index [--vault <id>] [--actor cli-operator]`: Generate or update the compact `_index.md` catalog of active published notes.
- `xtwin kb search [query...]`: Execute 3-way hybrid (`FTS5` + exact + optional semantic) search.
  - Flags: `--top-k int` (`5`), `--vault string`, `--tags strings`, `--include-drafts`

### Auditing & Lifecycle Governance

- `xtwin kb lint`: Audit vaults for broken `[[wikilinks]]`, invalid frontmatter, expired notes, and zero-hit zombies.
  - Flags: `--stale-days int` (`90`), `--vault string`, `--remote-drift`
- `xtwin kb drafts [--status pending_review|promoted|rejected|superseded] [--vault <id>] [--limit 50]`
- `xtwin kb draft-from-task <task-id> [--summary "..."] [--vault <id>]`: Curate a secret-redacted draft from a resolved task without auto-publishing.
- `xtwin kb promote <draft-id>`: Approve and atomically promote a pending draft to `published_dir` (rewriting global `[[wikilinks]]`).
  - Flags: `--actor` (`"cli-operator"`), `--target`, `--expected-fingerprint`, `--overwrite`
- `xtwin kb supersede <old-rel-path> --by <new-rel-path> [--vault <id>] [--actor ...]`
- `xtwin kb archive <rel-path> [--vault <id>] [--actor ...]`
- `xtwin kb graduate [--min-hits 3] [--note <rel-path>] [--vault <id>] [--actor ...]`: Queue Rule-of-Three published notes for human-approved graduation to L1 `SKILL.md` packs.

```bash
xtwin kb sync -w @solo
xtwin kb search "SQLite WAL" --top-k 5 -w @solo
xtwin kb lint --stale-days 90 -w @solo
xtwin kb drafts --status pending_review -w @solo
```
