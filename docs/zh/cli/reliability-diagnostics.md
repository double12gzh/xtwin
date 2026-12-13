# 可靠性、诊断与路由

> 返回 [CLI 命令总览](../CLI_REFERENCE.md)

用于工作区健康检查、按时间线因果链追溯、审计日志查询、Outbox 副作用对账、暂存事件重放、离线准入/路由评测以及 SQLite 备份与恢复的命令。

| 命令 | 摘要 |
| :--- | :--- |
| [`xtwin doctor`](#xtwin-doctor) | 运行可执行的健康度、预算、Outbox 与同步新鲜度诊断 |
| [`xtwin why`](#xtwin-why) | 跨 `request_id`、任务、审批与副作用追溯因果时间线 |
| [`xtwin audit`](#xtwin-audit) | 查询不可变的本地写入与执行审计日志 |
| [`xtwin effect`](#xtwin-effect) | 列出 Outbox 副作用并对 `running`/`unknown` 记录进行人工对账 |
| [`xtwin deferred`](#xtwin-deferred) | 查看并重放因故障暂存的入站事件 |
| [`xtwin admission`](#xtwin-admission) | 离线预览第 1 阶段噪声过滤与路由结果（零 Token 消耗） |
| [`xtwin route`](#xtwin-route) | 评测路由准确率（`eval`）并导出黄金测试样本（`capture`） |
| [`xtwin store`](#xtwin-store) | 创建在线 SQLite 备份（`backup`）并恢复快照（`restore`） |

---

## `xtwin doctor`

对配置、`SOUL.md` Prompt 预算、SQLite 完整性、同步游标、Outbox 不确定副作用、暂存队列、月度预算、Executor、Forge Token 及 MCP 服务器运行可执行的健康度与新鲜度诊断。若任一检查项报告 `danger`，退出码为 `1`（`ErrDoctorFailed`）。

```bash
xtwin doctor -w @solo
xtwin doctor --detail -w @rd
```

---

## `xtwin why`

针对任意 `request_id`、`task_id`、`approval_id`、`effect_id` 或 `deferred_id` 追溯按时间排序的因果链，关联任务、审批、Outbox 副作用、知识库命中、Token 用量与审计条目。

```text
xtwin why <ref> [flags]
```

```bash
xtwin why req-demo-42 -w @rd
xtwin why APR-2041 --detail -w @rd
```

---

## `xtwin audit`

查询不可变的本地写入与执行审计记录。

### `xtwin audit list`

```text
xtwin audit list [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--limit` | `int` | `20` | 返回的最大审计记录数 |
| `--actor` | `string` | — | 按精确操作者筛选审计记录 |
| `--action` | `string` | — | 按精确动作筛选审计记录 |
| `--target` | `string` | — | 按精确目标 ID 筛选审计记录 |
| `--filter-request-id` | `string` | — | 按精确 `request_id` 筛选审计记录 |
| `--query` | `string` | — | 在摘要、目标、动作、操作者及 `request_id` 中执行大小写不敏感的子串搜索 |

```bash
xtwin audit list --limit 30 -w @rd
xtwin audit list --query "PR #142" -w @rd
```

---

## `xtwin effect`

查看并人工对账三段式 SQLite Outbox 副作用账本条目。

### `xtwin effect list`

```text
xtwin effect list [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--status` | `string` | `"all"` | 筛选状态：`all \| uncertain \| pending \| running \| succeeded \| unknown \| dropped` |
| `--limit` | `int` | `50` | 返回的最大 Outbox 副作用条数 |

### `xtwin effect reconcile`

在核实外部系统状态后，人工裁决处于 `running` 或 `unknown` 状态的 Outbox 副作用，并记录非空核验证据。

```text
xtwin effect reconcile <effect-id> [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--to` | `string` | — | 目标终态：`succeeded \| dropped` |
| `--evidence` | `string` | — | 非空对账核验证据 |
| `--actor` | `string` | `"cli-operator"` | 记录在副作用与审计日志上的操作者 `ActorID` |

```bash
xtwin effect list --status uncertain -w @rd
xtwin effect reconcile EFF-9012 --to succeeded \
  --evidence "PR #142 comment verified on GitHub" -w @rd
```

---

## `xtwin deferred`

查看并重放在远端依赖不可达期间被暂存的入站事件。

### `xtwin deferred list`

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--status` | `string` | `"pending"` | 按状态筛选：`pending \| dead_letter` |
| `--limit` | `int` | `50` | 返回的最大暂存事件数 |

### `xtwin deferred replay`

探测依赖健康状况并按 FIFO 顺序重放待处理的暂存事件。

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--dry-run` | `bool` | `false` | 预览待重放的暂存事件，不实际重放也不修改状态 |

```bash
xtwin deferred list -w @rd
xtwin deferred replay --dry-run -w @rd
xtwin deferred replay -w @rd
```

---

## `xtwin admission`

以零 Token 消耗、零数据库写入的方式离线检查与测试第 1 阶段准入过滤及确定性路由。

### `xtwin admission test`

```text
xtwin admission test <text> [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--channel` | `string` | `"cli"` | 用于离线路由/准入预览的来源渠道标签 |
| `--actor` | `string` | `"cli-user"` | 依据 `gate.owner_ids` 校验的操作者 ID |

```bash
xtwin admission test "/triage check build status" \
  --channel dingtalk --actor user-123 -w @rd
```

---

## `xtwin route`

无副作用地离线评测分层路由与准入规则，并从真实日志捕获黄金测试样本。

### `xtwin route eval`

运行 JSON 路由与准入评测套件，并报告 Precision、Recall、F1 及 p50/p95 延迟。

```text
xtwin route eval [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--cases` | `string` | — | 包含路由评测用例的 JSON 样本文件路径 |
| `--live-classifier` | `bool` | `false` | 对模糊群聊消息调用已配置的第 2 阶段 `IntentClassifier` |

### `xtwin route eval capture`

导出脱敏后的 `observe_shadow`、审批覆盖与因果追踪样本，作为 `route eval` 的黄金测试集。

```text
xtwin route eval capture [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--source` | `string` | `"all"` | 样本来源：`all \| observe_shadow \| approvals \| overrides \| trace` |
| `--ref` | `string` | — | 可选因果追踪引用 ID |
| `--limit` | `int` | `50` | 每个来源检查的最大记录数 |
| `--out` | `string` | — | 可选导出脱敏黄金 JSON 测试集的输出路径 |

```bash
xtwin route eval --cases ./eval-cases.json -w @rd
xtwin route eval capture --source observe_shadow --out ./golden.json -w @rd
```

---

## `xtwin store`

创建在线 SQLite 备份并执行带完整性校验的原子恢复。支持持久参数 `--actor string`（默认 `"cli-operator"`）。

### `xtwin store backup`

创建在线 `VACUUM INTO` SQLite 备份（`0600` 权限，经过完整性校验）并清理旧快照。

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--dir` | `string` | `<data_dir>/backups` | 备份文件的目标目录 |
| `--keep` | `int` | `14` | 保留的 `xtwin-backup-*.db` 文件最大数量 |

### `xtwin store restore <backup-file>`

校验并将 SQLite 备份文件原子恢复到工作区存储。若完整性校验失败，退出状态码为 **`3`**（`ErrStoreCorrupt`）。

```bash
xtwin store backup -w @solo
xtwin store restore ~/my-twin/data/backups/xtwin-backup-20261213.db -w @solo
```
