# 后台任务、Task、Forge 与知识库

> 返回 [CLI 命令总览](../CLI_REFERENCE.md)

用于管理 0-Token 后台任务与单次定时调度动作、SQLite 任务与并发槽位锁、统一 GitHub/GitCode/GitLab Forge 操作以及 Markdown/Obsidian/Git 知识飞轮的命令。

| 命令 | 摘要 |
| :--- | :--- |
| [`xtwin job`](#xtwin-job) | 列出/运行 0-Token 后台任务，以及调度/取消未来动作 |
| [`xtwin task`](#xtwin-task) | 管理本地任务、并发槽位锁及评审裁决 |
| [`xtwin forge`](#xtwin-forge) | 校验分支命名并列出、创建或查看 PR/MR |
| [`xtwin kb`](#xtwin-kb) | 同步、混合检索、体检、起草、晋升、归档及毕业知识库笔记 |

---

## `xtwin job`

查看并触发 0-Token 后台任务（`forge_pr_reconciler`、`tracker_watcher`、`health_watchdog`、`deferred_replayer`、`data_retention_pruner`、`kb_vault_sync` 以及 SDK 注册的任务），并管理单次定时调度动作。

### `xtwin job list` & `run`

- `xtwin job list`：列出所有已注册的 0-Token 后台任务及执行间隔。
- `xtwin job run <job_name> [--dry-run]`：立即执行指定任务（`--dry-run` 仅预览，不修改状态也不发送通知）。

### `xtwin job schedule`, `scheduled`, & `cancel`

调度单次未来 Agent 动作（可选延迟只读事后核验），或查看/取消待执行的调度。

```text
xtwin job schedule [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--at` | `string` | — | 执行时间：`+15m`、`+2h`、`HH:MM` 或 RFC3339 |
| `--prompt` | `string` | — | 在 `run_at` 时刻派发的指令 Prompt |
| `--agent` | `string` | default role | 目标 Agent 名称 |
| `--kind` | `string` | `"agent_dispatch"` | 调度动作类型 |
| `--channel` | `string` | — | 可选用于回复或卡片更新的渠道名称 |
| `--thread` | `string` | — | 可选渠道会话/线程 ID |
| `--expires-at` | `string` | — | 可选过期时间围栏（`+1h`、`HH:MM` 或 RFC3339；必须晚于 `--at`） |
| `--post-check-after` | `string` | — | 可选延迟事后核验时间（例如 `5m`） |
| `--card-ref` | `string` | — | 可选在事后核验时翻转状态的进度/交互卡片引用 |
| `--actor` | `string` | `"cli-operator"` | 记录在审计日志中的操作者 ID |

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

管理 SQLite 真源任务、独占资源并发锁以及三态独立评审裁决。

### `xtwin task create`, `list`, & `update`

- `xtwin task list [--limit 50]`：列出已跟踪的工作区任务。
- `xtwin task create`：使用 `workspace.task_id_prefix` 创建任务。
  - `--title`、`--agent`（默认 `roles.default`）、`--repo`、`--status`（`"open"`）、`--worktree`、`--external-id`、`--source-ref`
- `xtwin task update [task_id]`：更新已有任务（`--id`、`--status open|pending_approval|in_progress|pr_open|merged|closed`、`--repo`、`--pr-number`、`--pr-url`、`--worktree`、`--external-id`、`--source-ref`、`--head`、`--progress`、`--sync-tracker`）。

### `xtwin task slot-acquire` & `slot-release`

获取或释放独占资源锁（发生锁冲突或持有者不匹配时退出码为 **`2`**）。

- `xtwin task slot-acquire --resource <res> --holder <id> [--agent <a>] [--stage work]`
- `xtwin task slot-release --resource <res> --holder <id>`

### `xtwin task review-inspect` & `review`

无需检出即可检查 bare/普通 Git diff 范围，并通过 Outbox 记录三态评审裁决（`APPROVE | REQUEST_CHANGES | BLOCKED`）。

- `xtwin task review-inspect`：`--repo`、`--path`、`--base`、`--head`（`"HEAD"`）、`--max-bytes`
- `xtwin task review`：`--task-id`、`--reviewer`、`--verdict`（`APPROVE | REQUEST_CHANGES | BLOCKED`）、`--commit-sha`、`--summary`、`--to-agent`、`--idempotency-key`

```bash
xtwin task create --title "Fix JWT refresh race" --repo auth -w @rd
xtwin task list -w @rd
xtwin task review-inspect --repo auth --base main --head HEAD -w @rd
```

---

## `xtwin forge`

面向 `repos:` 下配置的 GitHub、GitCode 与 GitLab 仓库的统一 Git Forge CLI。

### `xtwin forge check-branch`

依据仓库配置的 `branch_prefix` 与 `issue_prefix` 规范校验分支名：

```text
xtwin forge check-branch --repo <key|short> --branch <name>
```

### `xtwin forge pr list | create | inspect`

- `xtwin forge pr list --repo <key> [--state open|closed|all] [--limit 20]`
- `xtwin forge pr inspect --repo <key> --url <pr-url>`：在查看外部 PR/MR URL 前校验同源凭据。
- `xtwin forge pr create`：
  - `--repo`、`--title`、`--body`、`--head`、`--base`、`--draft`、`--context`
  - `--head-sha`、`--linked-issue`、`--task-id`、`--worktree`、`--source-ref`、`--sync-tracker`

```bash
xtwin forge check-branch --repo auth --branch agent/RD-142-jwt-fix -w @rd
xtwin forge pr list --repo auth --state open -w @rd
```

---

## `xtwin kb`

同步、混合检索、体检、整理与治理工作区的 Markdown/Obsidian/Git 知识库 Vault。

### 索引、目录与检索

- `xtwin kb sync [--vault <id>] [--rebuild]`：增量索引已配置的 Vault（`--rebuild` 强制全量重建索引）。
- `xtwin kb index [--vault <id>] [--actor cli-operator]`：生成或更新已发布活跃笔记的紧凑 `_index.md` 目录。
- `xtwin kb search [query...]`：执行三路混合检索（`FTS5` + 精确匹配 + 可选语义检索）。
  - 参数：`--top-k int`（`5`）、`--vault string`、`--tags strings`、`--include-drafts`

### 审计与生命周期治理

- `xtwin kb lint`：审计 Vault 中的断链 `[[wikilinks]]`、无效 frontmatter、过期笔记及零命中僵尸笔记。
  - 参数：`--stale-days int`（`90`）、`--vault string`、`--remote-drift`
- `xtwin kb drafts [--status pending_review|promoted|rejected|superseded] [--vault <id>] [--limit 50]`
- `xtwin kb draft-from-task <task-id> [--summary "..."] [--vault <id>]`：从已解决任务提炼经密钥脱敏的草稿，不自动发布。
- `xtwin kb promote <draft-id>`：批准并将待审核草稿原子晋升至 `published_dir`（同时重写全局 `[[wikilinks]]`）。
  - 参数：`--actor`（`"cli-operator"`）、`--target`、`--expected-fingerprint`、`--overwrite`
- `xtwin kb supersede <old-rel-path> --by <new-rel-path> [--vault <id>] [--actor ...]`
- `xtwin kb archive <rel-path> [--vault <id>] [--actor ...]`
- `xtwin kb graduate [--min-hits 3] [--note <rel-path>] [--vault <id>] [--actor ...]`：将符合“三次复用规则”的已发布笔记加入队列，等待人工批准毕业为 L1 `SKILL.md` 技能包。

```bash
xtwin kb sync -w @solo
xtwin kb search "SQLite WAL" --top-k 5 -w @solo
xtwin kb lint --stale-days 90 -w @solo
xtwin kb drafts --status pending_review -w @solo
```
