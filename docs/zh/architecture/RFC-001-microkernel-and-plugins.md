# RFC-001: XTwin 微内核与非侵入式插件架构

- **Status**: Accepted（v0.1 基线）
- **License**: Apache-2.0
- **Language / Runtime**: Pure Go（`CGO_ENABLED=0`），内置嵌入式 SQLite（`modernc.org/sqlite`）

## 1. 问题陈述

现有的开源 AI 平台往往走向两个极端：
1. **网关 / 治理平台**：专注于管理 LLM 凭证、预算和日志，但无法编排数字分身或人机协同（Human-in-the-loop）的团队工作流。
2. **Coding Agent 与工作流编排工具**：专注于执行提示词，但缺少 IM 原生协作中枢、确定性审批闸门、持久化任务/锁状态以及轻量级插件扩展能力。

**XTwin** 通过单个纯 Go 微内核弥合这一鸿沟，同时服务两类场景：
- **轻量 / 个人用户（`solo` 预设）**：5 分钟快速搭建，仅需简洁的 `config.yaml` 与内置 SQLite，零强制重型中间件。
- **企业 / 进阶用户（`team` 预设 + 插件）**：多 Agent 路由、审批闸门、并发槽位锁（Slot Lock）、不可变写入审计日志、同步新鲜度监控，以及**无需修改 XTwin 源码的非侵入式扩展能力**。

## 2. 核心架构原则

1. **零租户硬编码**：二进制文件不包含任何公司、代码仓库、个人身份或特定 SaaS 的默认配置。每个租户或个人都是一个自包含的工作区（`config.yaml` + `.env` + `agents/` + `plugins/`）。
2. **本地存储为唯一真源**：任务、闸门模式、并发锁、审计条目以及复合同步游标（`cursor_time`、`cursor_id`）均优先持久化在本地；外部渠道和 Tracker 仅作为下游投影。
3. **严格的不可信输入围栏隔离**：所有外部载荷均通过动态计算的 Markdown 反引号围栏（或经过净化的紧凑标记）包裹在 `PromptPayload.UntrustedContent` 中，与受信任的系统指令严格隔离。
4. **可操作诊断与敏感信息脱敏**：所有运维健康检查均将故障映射为结构化的 `{category, title, action_hint, detail}` 诊断项，并自动完成密钥脱敏。

## 3. 微内核处理管线

```mermaid
flowchart TD
    E["入站事件 (Channel / CLI / Trigger)"]
    D["幂等去重 + X-Request-Id"]
    H1["Hook: before_route"]
    R["动态配置路由 + Owner 白名单"]
    G["审批闸门 (AUTO / AUTO_LOW_RISK / ALL_MANUAL)"]
    H2["Hook: before_dispatch"]
    X["Executor (echo / openai / cli / plugin)"]
    H3["Hook: after_result"]
    A["SQLite 审计日志 + Hook: on_audit"]
    E --> D --> H1 --> R --> G --> H2 --> X --> H3 --> A
```

## 4. 三层非侵入式插件模型

鉴于 Go 原生 `plugin`（`.so`）包存在跨操作系统不兼容与 Go 版本强绑定问题，XTwin 明确禁止使用该机制，转而定义三层渐进式扩展体系：

| 层级 | 机制 | 目标受众 | 核心特性 |
|---|---|---|---|
| **L1 · 声明式** | `plugins/<name>/plugin.yaml` + `SOUL.md` / `SKILL.md` | 轻量与中级用户 | 零代码、目录自动发现，支持人设/路由/模板扩展包 |
| **L2 · 进程外协议** | 工具采用 MCP（`stdio` / Streamable HTTP）；Hook/Executor/Channel/Tracker 采用 **HTTP Webhook** 与 **`stdio` JSON-RPC 2.0** | 企业与多语言团队（Python/Node/Go/Java/Rust） | 进程隔离、语言无关、崩溃隔离、`X-Request-Id` 透传、可配置 `fail_open` |
| **L3 · Go SDK 组合** | `pkg/sdk` 接口 + 编译期注册表（`RegisterExecutor`、`RegisterHook`、`RegisterChannel`、`RegisterTracker`） | 供应商与深度定制构建者 | `xcaddy` 风格的单二进制编译组合，无需 fork 上游仓库 |

## 5. 标准扩展点（`pkg/sdk`）

1. `Channel` — 消息收发与交互式卡片界面（CLI、Feishu、DingTalk、Slack、Telegram、Web）
2. `Executor` — AI 执行后端（`echo`、OpenAI 兼容 HTTP API、本地 CLI Runner、Multica、Orca、自定义运行时）
3. `Tracker` — 任务台账与知识库（本地 SQLite、Feishu Base、Linear、Jira、Notion）
4. `Hook` — 生命周期治理拦截器（`before_route`、`before_dispatch`、`after_result`、`on_audit`）
5. `MCP` — 在工作区配置中声明的原生 Model Context Protocol 工具服务器
