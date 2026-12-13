# XTwin 非侵入式插件开发指南

XTwin 的设计目标是让高级用户与企业团队**无需修改或 Fork XTwin 核心代码**，即可扩展平台的各个层面。

```mermaid
flowchart TD
    N["选择扩展层级"]
    L1["L1：声明式技能包（零代码）"]
    L2["L2：MCP / Webhook / stdio RPC"]
    L3["L3：Go pkg/sdk 定制二进制"]
    N --> L1
    N --> L2
    N --> L3
```

---

## Tier L1 · 声明式人设与技能包（零代码）

只需在 `<workspace>/plugins/<pack-name>/` 目录下放入 `plugin.yaml`、可选的 `SOUL.md` 以及一个或多个 `SKILL.md` 指令文件即可。

示例（`examples/plugins/daily-brief-pack/plugin.yaml`）：

```yaml
api_version: xtwin.io/v1alpha1
name: daily-brief
version: 0.1.0
kind: pack
transport: declarative
description: "Structured morning standup and daily brief specialist"
agent_name: brief
route_prefix: /brief
route_label: "Daily Brief"
soul_file: SOUL.md
skill_files:
  - SKILL.md
attach_to:
  - assistant
```

XTwin 自动加载 L1 技能包的方式如下：

- **路径穿越防护**：`soul_file` 与 `skill_files` 被严格限制在技能包目录内部。
- **热注册路由**：若配置了 `agent_name` 与 `route_prefix`，XTwin 会在路由器中动态注册 `/brief`，无需修改 `config.yaml`。
- **提示词注入**：`SKILL.md` 内容会自动追加到目标 Agent（以及 `attach_to` 中列出的所有 Agent）的系统提示词末尾。

验证已加载的技能包：

```bash
xtwin plugin list --workspace ./my-twin
```

---

## Tier L2 · 语言无关协议插件与原生 MCP

### 方式 2A：原生 MCP 服务器（`stdio` 与 Streamable HTTP / SSE）

在 `config.yaml` 中声明任意社区或自定义 MCP 服务器：

```yaml
mcp_servers:
  - name: notes
    transport: stdio
    command: ["python3", "./examples/plugins/mcp-notes-server/server.py"]
  - name: internal-search
    transport: http
    url: http://127.0.0.1:8090/mcp
```

XTwin 会自动完成以下工作：

1. 在执行 `xtwin doctor` 时探测 MCP 健康状态。
2. 暴露 `xtwin mcp list` 与 `xtwin mcp call --tool <server>__<tool> --args '{...}'`。
3. 将发现的工具注入 `executor.type: openai`，并运行有界多轮 Tool Calling（最多 8 轮）。

### 方式 2B：HTTP Webhook 治理钩子

实现一个接收携带 `sdk.HookPayload` JSON 的 `POST` 请求、并返回 `sdk.HookDecision` JSON 的 HTTP 服务：

```json
{
  "allow": false,
  "deny_reason": "blocked destructive shell command"
}
```

支持的生命周期阶段：`before_route`、`before_dispatch`、`after_result`、`on_audit`。

清单文件（`plugins/webhook-guard/plugin.yaml`）：

```yaml
api_version: xtwin.io/v1alpha1
name: webhook-guard
version: 0.1.0
kind: hook
transport: webhook
endpoint: http://127.0.0.1:8787/hook
hooks:
  - before_dispatch
timeout: 3s
fail_open: false
```

完整可运行的 Python 参考实现请参见 [`examples/plugins/webhook-guard/`](../../examples/plugins/webhook-guard/)。

### 方式 2C：`stdio` JSON-RPC 2.0 插件

对于无需管理端口、按需拉起的进程外 Hook、Executor、Channel、Tracker、Forge 或 Job，可设置 `transport: stdio` 与 `command: [...]`（相对路径命令或参数将基于插件目录解析）：

```yaml
api_version: xtwin.io/v1alpha1
name: policy-check
version: 0.1.0
kind: hook
transport: stdio
command: ["python3", "main.py"]
hooks:
  - before_dispatch
timeout: 5s
```

XTwin 会向 `stdin` 写入单行换行分隔的 JSON-RPC 2.0 请求，并从 `stdout` 读取单行 JSON-RPC 2.0 响应。

### 方式 2D：面向 `Channel`、`Tracker`、`Forge` 与 `Job` 的 L2 `stdio` 与 `webhook` 协议规范

`kind: channel`、`kind: tracker`、`kind: forge` 和 `kind: job` 在 `transport: stdio`（换行分隔的 stdin/stdout）与 `transport: webhook`（携带 `Content-Type: application/json` 与 `X-Request-Id` 的 `POST <endpoint>`）两种传输方式下共享统一的 JSON-RPC 2.0 方法契约。

#### 通用 JSON-RPC 2.0 信封与健康探针

请求：
```json
{"jsonrpc":"2.0","id":"req-42","method":"<method>","params":{...}}
```
成功 / 错误响应：
```json
{"jsonrpc":"2.0","id":"req-42","result":{...}}
{"jsonrpc":"2.0","id":"req-42","error":{"code":-32000,"message":"detail"}}
```

- **健康检查（`xtwin doctor` 与 `xtwin plugin check`）**：
  - `stdio`：调用 `plugin.health`（`params: {}`）。返回 `{"state":"healthy|warning|danger|unknown","detail":"...","action_hint":"..."}`。若返回 `-32601`（method not found）且可执行文件存在，则回退视为 `healthy`。
  - `webhook`：向 `GET <origin>/health`（由 `endpoint` 推导）发起请求。返回 HTTP 2xx 及可选的 `sdk.HealthReport` JSON 即可上报细粒度的 `state`/`detail`/`action_hint`。

#### 1. `kind: channel`（`sdk.Channel`、`sdk.CapabilityChannel`，可选 `ServeableChannel` / `InteractiveChannel`）

清单选项（`plugin.yaml` 或等效环境变量 `XTWIN_CHANNEL_*`）：

```yaml
api_version: xtwin.io/v1alpha1
name: custom-im
version: 0.1.0
kind: channel
transport: webhook # or stdio
endpoint: http://127.0.0.1:8788/channel
capabilities:
  - inbound_listen
  - interactive_cards
listen_mode: poll # poll (default) | webhook | sse | stream (stdio)
poll_interval: 2s
# For listen_mode: webhook push bridge:
# listen_addr: 127.0.0.1:9091
# inbound_path: /events
# webhook_secret: shared-token
# For listen_mode: sse:
# stream_url: http://127.0.0.1:8788/events
```

`capabilities` 既支持能力名称列表（`inbound_listen`、`owner_dm`、`stream_status`、`interactive_cards`、`menu_card_context`、`card_ref`、`progress_cards`、`event_enrichment`、`attachments`、`comment_replies`、`thread_activity`），也支持与 `sdk.ChannelCapabilities` 对应的布尔映射（如 `supports_inbound_listen: true` 等）。

| 方法 / 端点 | 参数 / 负载 | 返回结果 |
|---|---|---|
| `channel.send` | `{"thread_id":"...","text":"...","meta":{...}}` | `{"ok":true}` |
| `channel.poll`（`listen_mode: poll`） | `{"cursor":"...","limit":50}` | `{"events":[<sdk.Event>...],"next_cursor":"..."}` |
| `channel.listen`（`stdio`，`listen_mode: stream`） | 向 `stdin` 写入一次 `{}` | 在 `stdout` 持续输出 NDJSON `<sdk.Event>` 或 `{"jsonrpc":"2.0","method":"channel.event","params":<sdk.Event>}` 行 |
| `POST <inbound_path>`（`webhook`，`listen_mode: webhook`） | `<sdk.Event>` 或 `{"events":[<sdk.Event>...]}`（可选 `X-XTwin-Token`） | HTTP `202` `{"ok":true,"accepted":N}` |
| `GET <stream_url>`（`webhook`，`listen_mode: sse`） | `Accept: text/event-stream` | `data: <sdk.Event>` SSE 帧 |
| `channel.send_approval_card`（若支持 `interactive_cards`） | `{"thread_id":"...","card":<sdk.ApprovalCard>}` | `{"external_ref":"..."}` |
| `channel.update_callback_card`（若支持 `interactive_cards`） | `{"callback_token":"...","outcome":<sdk.ActionOutcome>,"operator_id":"..."}` | `{"ok":true}` |

#### 2. `kind: tracker`（`sdk.Tracker`，可选 `sdk.WatchableTracker`）

设置 `watchable: true`（或 `capabilities: [watchable]` / `XTWIN_TRACKER_WATCHABLE=true`）即可接入 `TrackerWatcherJob`：

| 方法 | 参数 | 返回结果 |
|---|---|---|
| `tracker.sync_task` | `{"task_id":"T-1","status":"in_progress","fields":{...}}` | `{"ok":true}` |
| `tracker.poll_records`（当 `watchable: true` 时） | `{"limit":50}` | `{"records":[<sdk.TrackerRecord>...]}` |

完整可运行的 Python 参考实现请参见 [`examples/plugins/stdio-tracker/`](../../examples/plugins/stdio-tracker/)。

#### 3. `kind: forge`（`sdk.Forge`，可选 `sdk.IssueForge`）

设置 `issue_forge: true`（或 `XTWIN_FORGE_ISSUES=true`）可同时暴露 `sdk.IssueForge` 操作：

| 方法 | 参数 | 返回结果 |
|---|---|---|
| `forge.list_prs` | `{"owner":"...","repo":"...","state":"open","limit":20}` | `{"prs":[<sdk.PRSummary>...]}` |
| `forge.get_pr` | `{"owner":"...","repo":"...","number":42}` | `<sdk.PRSummary>` |
| `forge.create_pr` | `<sdk.CreatePRRequest>` | `<sdk.PRSummary>` |
| `forge.list_comments` | `{"owner":"...","repo":"...","number":42}` | `{"comments":[<sdk.PRComment>...]}` |
| `forge.get_issue`（若启用 `issue_forge`） | `{"owner":"...","repo":"...","number":10}` | `<sdk.IssueSummary>` |
| `forge.link_issue`（若启用 `issue_forge`） | `<sdk.LinkIssueRequest>` | `{"ok":true}` |
| `forge.close_issue`（若启用 `issue_forge`） | `<sdk.CloseIssueRequest>` | `<sdk.IssueSummary>` |

#### 4. `kind: job`（`sdk.Job`）

在 `plugin.yaml` 中声明 `interval: 5m`（或设置 `XTWIN_JOB_INTERVAL=5m`；默认为 `5m`，设为 `0s` 表示仅通过 `xtwin job run <name>` 手动触发）。挂载后的 L2 定时任务会自动注册到 `scheduler.Runner`，并由 `xtwin doctor` 探测状态：

| 方法 | 参数 | 返回结果 |
|---|---|---|
| `job.run` | `{"dry_run":false}` | `<sdk.JobResult>`（`checked`、`changed`、`summary`，以及可选的 `next_cursor_time`、`next_cursor_id`、`alerts`） |

---

## Tier L3 · 编译期 Go SDK 组合（`xcaddy` 风格）

对于零开销的进程内集成（自定义企业 IM 渠道、私有 Tracker、内部执行器或合规审计钩子），可新建一个轻量级 Go 模块，引入 `github.com/double12gzh/xtwin/pkg/sdk` 与 `github.com/double12gzh/xtwin/pkg/app`：

```go
package main

import (
	"os"

	"github.com/double12gzh/xtwin/pkg/app"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func main() {
	sdk.MustRegisterHook(myComplianceHook{})
	sdk.MustRegisterExecutor(myInternalExecutor{})
	sdk.MustRegisterChannel(myOpsChannel{})
	os.Exit(app.Run())
}
```

使用 `CGO_ENABLED=0 go build` 即可干净地编译你的定制发行版。完整可运行模块请参见 [`examples/plugins/sdk-custom-build/`](../../examples/plugins/sdk-custom-build/)。

### 渠道能力族（`pkg/sdk`）

每个 L3 渠道只需实现包含 3 个方法的 `sdk.Channel` 基础接口（`Name`、`Send`、`Health`）。更丰富的能力可通过 `sdk.CapabilityChannel`（`ChannelCapabilities() sdk.ChannelCapabilities`）声明，并归类为以下四个正交能力族（同时完全向后兼容所有历史可选接口接缝）：

- **消息收发与投递（`sdk.MessagingChannel`）**：组合 `ServeableChannel`（`Listen`）与 `OwnerDMChannel`（`OwnerDMThreadID`、`DefaultThreadID`），以及可选的 `StreamStatusChannel`（`IsStreamConnected`）。
- **交互式卡片与动作生命周期（`sdk.InteractiveCardChannel`）**：组合 `InteractiveChannel`（`SendApprovalCard`、`UpdateCallbackCard`）、`MenuCardContextChannel`（`MenuCardContext`）与 `CardRefChannel`（`ResolveCallbackRef`），以及可选的 `ProgressChannel`（`StartProgress`、`FinishProgress`）和 `sdk.BuildApprovalCardView`。
- **媒体与上下文增强（`sdk.MediaEnrichmentChannel`）**：组合 `EventEnricher`（`EnrichEvent`）与 `AttachmentDownloader`（`DownloadAttachment`）。
- **会话上下文与评论（`sdk.ThreadContextChannel`）**：组合 `ThreadActivityReader`（`HasActorActivitySince`）与 `CommentReplyChannel`（`ReplyComment`）。

微内核与 `xtwin doctor` 会通过 `sdk.ResolveChannelCapabilities(ch)` 检测能力：若实现了 `CapabilityChannel.ChannelCapabilities()` 则直接读取，否则对传统 L2/L3 渠道按可选接口保守推断。

---

## 安装前安全验证

在启用任何第三方插件或技能包之前，请务必先执行安全审计：

```bash
xtwin security scan ./plugins/some-community-pack
xtwin security scan ./plugins/some-community-pack --with-llm --workspace ./my-twin
```

阶段 1 会检查供应链与未审工件守卫（`SC01`/`SC02` 供应链风险、`SC03` 超大或不可读文件、`SC04` 未检查的二进制工件、`SC05` 排除的载荷目录如 `bin`/`dist`/`vendor`/`node_modules`/`.venv`）、权限提升（`PE01`）、凭证外泄（`EX01`）、提示词注入（`PI01`）以及反弹 Shell / 动态执行（`CM01`）。阶段 2 会对文档或测试中的非红线提及进行降噪，同时严格保留所有红线告警与未审工件发现项（`SC03`–`SC05`）。
