# 扩展与远程节点

> 返回 [CLI 命令总览](../CLI_REFERENCE.md)

用于查看、健康检查与完整性锁定 L1/L2/L3 插件、调用或托管 MCP 工具，以及运行 XTwin 受限远程节点 Agent 的命令。

| 命令 | 摘要 |
| :--- | :--- |
| [`xtwin plugin`](#xtwin-plugin) | 列出、探测、完整性锁定、校验并回滚 L1/L2/L3 插件 |
| [`xtwin mcp`](#xtwin-mcp) | 列出、测试调用及桥接内置与工作区 MCP 工具 |
| [`xtwin sync`](#xtwin-sync) | 将声明字段同步到外部编排器并校验漂移 |
| [`xtwin node`](#xtwin-node) | 运行受限的 `stdio` 或 Unix Socket 远程节点 RPC 宿主 |

---

## `xtwin plugin`

查看、健康检查、完整性锁定并回滚 L1 声明式包、L2 协议插件及 L3 Go SDK 插件。

### 子命令

- `xtwin plugin list`：列出所有内置、SDK、声明式与协议插件。
- `xtwin plugin check`：对已挂载插件运行健康探测。
- `xtwin plugin lock`：审计插件与 L1 技能包，记录 `plugins.lock.json` 并保存原子回滚快照。
  - `--lockfile string`：覆盖 `plugins.lock.json` 路径
  - `--keep int`（`10`）：保留的回滚快照最大数量
  - `--no-snapshot`：仅更新 `plugins.lock.json`，不写入回滚快照
  - `--skip-audit`：跳过静态安全扫描，以 `audit_status=unaudited` 记录摘要
- `xtwin plugin verify [--lockfile <path>]`：对照 `plugins.lock.json` 校验工作区插件与 L1 技能包。
- `xtwin plugin rollback`：从之前的快照原子恢复 `plugins/` 与 `plugins.lock.json`。
  - `--previous`：回滚到当前激活快照的前一个快照
  - `--snapshot string`：恢复指定的快照 ID
  - `--lockfile string`：覆盖 `plugins.lock.json` 路径

```bash
xtwin plugin list -w @solo
xtwin plugin check -w @solo
xtwin plugin lock -w @solo
xtwin plugin verify -w @solo
```

---

## `xtwin mcp`

查看、测试调用并桥接由 XTwin 内置 Provider（`kb__*`、`resource__*`）及已配置的外部 MCP 服务器暴露的工具。

### `xtwin mcp list`

列出所有已发现的内置与已配置 MCP 服务器工具。

```text
xtwin mcp list [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--tools` | `string` | — | 可选逗号分隔的工具白名单（例如 `resource__read_chunk,kb__*`） |

### `xtwin mcp call`

直接调用限定名称的工具（`<server>__<tool>`）以进行测试。

```text
xtwin mcp call [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--tool` | `string` | — | 限定工具名称（`<server>__<tool>`） |
| `--args` | `string` | `"{}"` | 工具参数的 JSON 对象 |

### `xtwin mcp serve`

通过 `stdio` JSON-RPC 2.0 运行 XTwin 内置 MCP 桥接服务。

```text
xtwin mcp serve [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--stdio` | `bool` | `false` | 通过标准输入/输出（stdin/stdout）提供 JSON-RPC 2.0 MCP 协议服务 |
| `--tools` | `string` | `XTWIN_MCP_TOOLS` | 可选逗号分隔的工具白名单 |

```bash
xtwin mcp list -w @solo
xtwin mcp call --tool kb__search --args '{"query":"WAL"}' -w @solo
```

---

## `xtwin sync`

将 `sync/orchestrator-sync.yaml` 单向同步到清单中**必填**的 `target_plugin` 所指的编排器。目标通过插件宿主解析，必须已挂载（如 `executors.multica.enabled: true`）且实现 `sdk.SyncTarget`，否则命令以明确错误退出。不存在隐式回退目标。同步目标与 `executor.type` 相互独立。

```text
xtwin sync plan          [--file <manifest>] [--workspace-id <id>] [--profile <name>]
xtwin sync apply         [--apply] [--dry-run] [--skip-unsupported] [--file ...] [--workspace-id ...] [--profile ...]
xtwin sync verify-drift  [--live] [--snapshot <file.json>] [--file ...] [--workspace-id ...] [--profile ...]
```

| 参数 | 默认值 | 说明 |
| :--- | :--- | :--- |
| `--apply` | `false` | 真正写入远端编排器（未指定时 `apply` 只做预演） |
| `--dry-run` | `true` | 仅做本地预检与计划，不读写远端 |
| `--skip-unsupported` | `false` | 只写入受支持字段，不支持的声明字段列入 `skipped`，不判失败 |
| `--live` | `false` | `verify-drift`：采集远端实时快照并逐字段比对所有声明字段 |
| `--snapshot` | — | `verify-drift`：与 JSON 格式的 `RemoteSyncSnapshot` 文件比对 |
| `--workspace-id`、`--profile` | — | 远端作用域覆盖（目标需实现 `sdk.SyncScopeOverrider`） |

**语义**

- **只写声明字段**：只写清单中出现的字段，未声明的字段（例如在编排器 UI 中设置的 agent `model`）不会被清空或覆盖。
- **Agent**：支持可选 `description`、`visibility`（`private|workspace`）、`runtime_provider`（创建/更新时按 provider 匹配在线 runtime）、`previous_names`（原地改名并上报 `remote_agent_name_drift`）、`model`、`thinking_level`、`max_concurrent_tasks`、`skills`、`custom_args` 与 `conversation_starters`（每项支持纯提示词字符串或 `{label, prompt}` 对象）。
- **人设**：agent 指令 = SOUL（展开 <code v-pre>{{fragment:...}}</code>）+ `\n\n---\n\n` + MEMORY（`memory_file` 存在且非空时），与运行时人设完全一致。
- **技能**：只同步 `skills_dir` 下含 `SKILL.md` 的目录，且该目录没有 `plugin.yaml`，或其 `kind` 为 `pack`/`skill`。hook 与 executor 插件会被跳过。会上传 `references/`、`scripts/`、`assets/`、`config/` 下的附属文件。远端存在但不在 `skills_dir` 中的技能视为共享库，不会上报。
- **外部共享技能与受控高危技能护栏**：顶层 `external_skills` 声明预期已存在于远端共享库的技能名（不上传；被引用但远端缺失时上报 `remote_missing_external_skill`，存在时自动解析 ID 用于 agent 技能绑定）。顶层 `managed_only_skills` 声明仅允许清单中显式绑定的 agent 持有的本地/外部高危技能；任意未归档远端 agent（无论是否受管）未经声明持有时，均在 `verify-drift --live` 中以 `remote_unauthorized_skill_binding` 失败关闭上报（不会自动从非受管 agent 上剥离）。
- **项目**：支持可选 `description`、`icon`、`status`、`lead`（agent role key）与 `previous_titles`（原地改名并上报 `remote_project_title_drift`）。
- **小队**：`leader`（必填，agent role key），可选 `description`、`previous_names`（原地改名并上报 `remote_squad_name_drift`）、`handoff_mode`（`leader|direct`）、`playbook_file`（其内容即小队指令）、`members`、`member_roles`（`{role_key: role}`）。只有 `member_roles` 显式声明时才修改成员角色。
- **Autopilot**：声明 `playbook_file` 时，其内容即运行提示词，`description` 仅作为本地文档保留。可选 `issue_title_template` 指定创建议题的标题模板；`timezone` 默认为 `UTC`。可选 `subscriber_policy`（`creator`）与 `subscribers`（追加并集）用于对齐订阅者（`remote_autopilot_subscribers_drift`）。
- **模式**：`skill_assignment` 与 `member_reconcile` 取值为 `additive`（默认：只补齐缺失项，从不移除）或 `exact`（替换为声明集合）。
- **退役断言与从不删除**：顶层 `archived_agents` 断言已退役的远端 agent 处于归档状态（若仍活跃则上报 `remote_unarchived_agent`，从不自动归档，且不会产生 `remote_unmanaged_agent` 噪音）。清单之外的远端 agent、项目、小队、标签与 autopilot 会以 `remote_unmanaged_*` 上报，除非列入 `unmanaged_allowlist`（`agents`、`projects`、`squads`、`labels`、`autopilot_title_prefixes`）。匹配到的远端对象若已归档，则上报 `remote_archived_*`，且不会重新创建。
- **不支持的字段**：每个目标都声明自己可写、可读的字段。`plan` 会列出目标无法写入的声明字段。`apply` 遇到这些字段时失败关闭（`ok:false`，不做任何写入），除非远端值可读且已相等，或传入了 `--skip-unsupported`。Multica 的 `workspace_settings.*` 可读但不可写。
- **元数据**：`agents[].team`、`squads[].team` 与 `projects[].agents` 是本地分组与校验用的元数据，按设计不参与同步。

```bash
xtwin sync verify-drift --workspace "$WS" --live
xtwin sync plan --workspace "$WS"
xtwin sync apply --workspace "$WS" --apply
```

---

## `xtwin node`

通过 NDJSON-RPC 2.0 运行 XTwin 受限远程节点 Agent（`--stdio` 用于 SSH 传输，或 `--unix-socket <path>` 支持后台脱离任务保留）。所有文件、Git 与任务操作均严格限制在显式白名单根目录内，并强制符号链接边界约束。

```text
xtwin node [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--stdio` | `bool` | `false` | 通过标准输入/输出（stdin/stdout）提供 NDJSON-RPC 2.0 服务 |
| `--unix-socket` | `string` | — | 通过本地 `0600` 权限的 Unix 域套接字提供 NDJSON-RPC 2.0 服务 |
| `--allowed-repo-roots` | `strings` | — | 用于检查与基础仓库的只读受限仓库根目录 |
| `--allowed-worktree-roots` | `strings` | — | 用于 worktree 与托管任务的可写受限 worktree 根目录 |
| `--allowed-root` | `string` | — | 旧版 `fs.*`、`git.*`、`node.task_*` 单一受限目录根路径 |
| `--allowed-task-commands` | `strings` | — | 可选 `node.task_start` 可执行文件白名单 |
| `--readonly` | `bool` | `false` | 拦截变更类 Git 与后台脱离任务操作 |

```bash
xtwin node --stdio \
  --allowed-repo-roots /srv/repos \
  --readonly
```
