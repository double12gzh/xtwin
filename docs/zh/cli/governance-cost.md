# 治理、审批与成本控制

> 返回 [CLI 命令总览](../CLI_REFERENCE.md)

用于控制审批闸门与紧急暂停、裁决人工介入（HITL）审批、审计 Token 开销与模型探测以及扫描第三方插件/技能的命令。

| 命令 | 摘要 |
| :--- | :--- |
| [`xtwin gate`](#xtwin-gate) | 查看或切换闸门模式（`AUTO \| AUTO_LOW_RISK \| ALL_MANUAL`）及暂停调度 |
| [`xtwin approval`](#xtwin-approval) | 列出、创建、批准、延后、拒绝或裁决审批卡片 |
| [`xtwin usage`](#xtwin-usage) | 查看开销、模拟更低成本模型、对账 `/v1/models` 并执行模型探测 |
| [`xtwin security`](#xtwin-security) | 对插件、技能或代码仓库运行三阶段安全审计流水线 |

---

## `xtwin gate`

查看或控制工作区审批闸门及紧急暂停开关。支持持久参数 `--actor string`（默认 `"cli-operator"`）写入审计日志。

### 子命令

- `xtwin gate status`：显示持久化的闸门模式与暂停状态。
- `xtwin gate set <AUTO|AUTO_LOW_RISK|ALL_MANUAL>`：更新工作区审批闸门模式。
- `xtwin gate pause`：立即暂停当前工作区内的所有派发。
- `xtwin gate resume`：恢复当前工作区内的派发。

```bash
xtwin gate status -w @rd
xtwin gate set AUTO_LOW_RISK --actor lead-alice -w @rd
xtwin gate pause -w @rd
xtwin gate resume -w @rd
```

---

## `xtwin approval`

查看、发起并裁决渠道无关的人工介入审批（`APR-NNN`）。

### `xtwin approval list`

```text
xtwin approval list [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--status` | `string` | — | 按状态筛选：`pending \| approved \| deferred \| rejected \| uncertain \| resolved_by_owner` |
| `--limit` | `int` | `50` | 返回的最大审批数量 |

### `xtwin approval create`

创建待处理审批或 `draft_reply` 请求，并可选择向指定渠道推送交互式卡片。

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--subject` | `string` | **必填** | 人类可读的审批主题 |
| `--kind` | `string` | `"task_dispatch"` | `task_dispatch \| draft_reply \| tool_approval \| kb_promote` |
| `--agent` | `string` | `roles.coordinator` | 目标 Agent 或协调者 |
| `--prompt` | `string` | — | 审批通过后执行的工作 Prompt 或草稿正文 |
| `--task-id` | `string` | — | 可选关联的任务 ID |
| `--channel` | `string` | — | 推送审批卡片的交互式渠道（`feishu`、`telegram`） |
| `--thread` | `string` | — | 推送卡片时的目标 `chat_id` 或 `open_id` |
| `--question` | `string` | — | 可选结构化决策问题 |
| `--options` | `strings` | — | 可选结构化决策选项 |
| `--draft-reply` | `string` | — | `draft_reply` 卡片的拟回复正文 |
| `--source-kind` | `string` | — | 草稿来源类型：`im_group \| doc_comment \| comment_mention` |
| `--source-chat-id` | `string` | — | 草稿回复的来源 IM 会话 ID |
| `--source-message-id` | `string` | — | 用于引用回复的来源 IM 消息 ID |
| `--source-url` | `string` | — | 指向原始文档或话题的可点击链接 |
| `--original-text` | `string` | — | 原问题或提及片段摘录 |
| `--file-token` | `string` | — | 来源飞书云文档/Doc/多维表格的 File Token |
| `--file-type` | `string` | — | 来源飞书文件类型（`docx \| bitable \| sheet`） |
| `--comment-id` | `string` | — | 要回复的来源飞书评论 ID |

### `xtwin approval approve | defer | reject`

```text
xtwin approval approve <APR-NNN> [flags]
xtwin approval defer <APR-NNN> [flags]
xtwin approval reject <APR-NNN> [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--actor` | `string` | `"cli-operator"` | 依据 `gate.owner_ids` 校验的操作者 ID |
| `--expected-fingerprint` | `string` | — | 可选 `target_fingerprint` 漂移防护（不匹配时退出码为 `2`） |

### `xtwin approval decide`

执行任意审批或草稿操作（`approve | defer | reject | send_draft_reply | convert_draft_to_task | ignore_draft`）。

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--action` | `string` | `"approve"` | 要执行的裁决动作 |
| `--actor` | `string` | `"cli-operator"` | 依据 `gate.owner_ids` 校验的操作者 ID |
| `--edit-reply` | `string` | — | 内联编辑后的回复文本（仅对 `draft_reply` 生效） |
| `--selected-option` | `string` | — | 当审批定义了 `--options` 时所选的选项 |
| `--expected-fingerprint` | `string` | — | 可选 `target_fingerprint` 漂移防护 |

```bash
xtwin approval list --status pending -w @rd
xtwin approval approve APR-2041 --actor lead-alice -w @rd
xtwin approval decide APR-2045 --action send_draft_reply \
  --edit-reply "Confirmed, rolling out in v1.4." -w @rd
```

---

## `xtwin usage`

查看 Token 消耗、缓存感知的美元成本归因、模型定价目录对账以及 T0–T4 能力探测。

### `xtwin usage summary` & `recommend`

- `xtwin usage summary [--month YYYY-MM]`：月度 Token 开销、缓存节省金额、按 Agent 归因以及线性月末预测。
- `xtwin usage recommend [--month YYYY-MM]`：基于 `budget.pricing` 模拟各 Agent 的缓存感知成本并推荐更经济的模型。

### `xtwin usage catalog`（别名 `reconcile`）

将线上 `/v1/models` 目录及定价与本地 `budget.pricing` 进行对账。

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--offline` | `bool` | `false` | 跳过线上 `/v1/models` 拉取，仅检查本地 `budget.pricing` |
| `--base-url` | `string` | `executor.base_url` | 覆盖 OpenAI 兼容端点 Base URL |
| `--api-key-env` | `string` | `executor.api_key_env` | 保存 API Key 的环境变量名 |
| `--api-key` | `string` | — | 显式覆盖 API Key（优先推荐使用 `.env` 或 `--api-key-env`） |
| `--timeout` | `duration` | `15s` | `/v1/models` HTTP 请求超时时间 |

### `xtwin usage probe`

执行轻量级 T0–T4 模型能力探测，支持 `--dry-run` 预算预览。

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--models` | `string` | configured models | 逗号分隔的待探测模型 ID 列表 |
| `--tiers` | `string` | `"T0,T1,T2,T3,T4"` | 逗号分隔的能力层级（`T0..T4`） |
| `--cases` | `string` | — | 可选逗号分隔的探测用例 ID，覆盖层级默认用例 |
| `--dry-run` | `bool` | `false` | 估算探测次数与美元成本，不发起网络请求 |
| `--max-usd-budget` | `float` | `1` | 运行实时探测前的美元硬上限（`0` 表示不限制） |
| `--concurrency` | `int` | `3` | 实时探测最大并发请求数 |
| `--timeout` | `duration` | `30s` | 单次探测 HTTP 请求超时时间 |
| `--base-url` / `--api-key-env` / `--api-key` | `string` | — | 覆盖端点与凭据参数 |

```bash
xtwin usage summary -w @solo
xtwin usage recommend -w @solo
xtwin usage catalog --offline -w @solo
xtwin usage probe --dry-run -w @solo
```

---

## `xtwin security`

使用 XTwin 三阶段安全流水线审计插件、技能包与代码仓库。当检测到高风险发现项时，退出状态码为 **`2`**（`ErrSecurityHighRisk`）。

### `xtwin security scan <path>`

```text
xtwin security scan <path> [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--with-llm` | `bool` | `false` | 启用受预算限制的第 3 阶段 LLM 意图审查（最多 6 个文件 / 10k 字符） |
| `--model` | `string` | — | 覆盖第 3 阶段审查使用的模型名称 |
| `--base-url` | `string` | — | 覆盖第 3 阶段审查使用的 OpenAI 兼容端点 Base URL |

```bash
xtwin security scan ./examples/plugins/daily-brief-pack
xtwin security scan ./third-party-pack --with-llm -w @solo
```
