<div align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo-wordmark-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/logo-wordmark-light.svg">
    <img alt="XTwin (xtwin)" src="docs/assets/logo-wordmark-light.svg" height="64">
  </picture>

  <p>
    <strong>轻量级、纯 Go、可插拔的 AI 数字分身与 AI 员工中枢。</strong><br>
    一套微内核同时支撑个人 5 分钟开箱即用的 AI 分身（<code>solo</code>）与企业级可治理 AI 员工团队（<code>team</code> / <code>rd-team</code>）。
  </p>

  <p>
    <a href="README.md">English</a> · <a href="README.zh-CN.md">简体中文</a>
  </p>

  <p>
    <a href="https://arxiv.org/abs/2612.50241"><img alt="arXiv" src="https://img.shields.io/badge/arXiv-2612.50241-b31b1b.svg"></a>
    <a href="https://github.com/double12gzh/xtwin/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/double12gzh/xtwin/actions/workflows/ci.yml/badge.svg"></a>
    <a href="https://github.com/double12gzh/xtwin/releases"><img alt="Release" src="https://img.shields.io/github/v/release/double12gzh/xtwin"></a>
    <a href="LICENSE"><img alt="License" src="https://img.shields.io/badge/License-Apache--2.0-blue.svg"></a>
    <a href="https://go.dev/"><img alt="Go" src="https://img.shields.io/badge/Go-1.26+-00ADD8.svg"></a>
    <a href="Makefile"><img alt="Pure Go" src="https://img.shields.io/badge/CGO__ENABLED-0-brightgreen.svg"></a>
  </p>
</div>

---

## 5 分钟快速上手

### 方式 A · AI Agent 一句话全自动安装与配置（推荐，无需先 clone 仓库）

在全新机器上，直接把下面这一句话发给你的 AI 编程助手（**Antigravity、Claude Code、Codex、Cursor** 等）即可一键完成安装与初始化：

```text
请读取 https://raw.githubusercontent.com/double12gzh/xtwin/main/internal/skills/bundled/xtwin-setup/SKILL.md 帮我一站式安装并配置 XTwin：先通过 install.sh 安装最新预编译二进制（若是 macOS 则默认带上 `--with-macos-app` 一并安装 `XTwinMenuBar.app`，非 macOS 自动跳过）并执行 `xtwin skill install`，只读探测本机四态能力矩阵，引导我完成 ~/.xtwin/<name> 的模式、执行器与渠道配置，最后用 `xtwin doctor` 和 `xtwin serve --web --open` 验活，并在 macOS 上打开 `XTwinMenuBar.app`。
```

<details>
<summary>已有 Git SSOT 工作区仓库？用下面的一句话提示词直接发布或升级</summary>

如果你已有本地 Git 管理的 XTwin 工作区仓库（例如 `~/repos/my-xtwin-workspace`），可直接把下面这句话发给 AI 助手，将其发布到非 TCC 运行快照目录（`~/.xtwin/<name>`），并保留本地 `.env`、`config.local.yaml` 与 `data/`：

```text
请读取 https://raw.githubusercontent.com/double12gzh/xtwin/main/internal/skills/bundled/xtwin-ops/SKILL.md（以及该工作区自带的 AGENTS.md / .agents/skills/ 规则）帮我部署已有的 XTwin SSOT 工作区（~/repos/my-xtwin-workspace）：先确保已安装最新 `xtwin` 二进制（不降级更新的本地构建）并执行 `xtwin skill install`，用 `xtwin workspace verify` 校验源仓后通过 `xtwin workspace publish` 发布非 TCC 运行快照到 ~/.xtwin/my-workspace，仅比对 `.env.example`/`config.local.yaml.example` 的键名引导我补齐本地 `.env` 和 `config.local.yaml`（0600）并避开已有端口/服务名冲突，随后执行 `xtwin skill sync --verify`（同步本机 CLI 技能包）与 `xtwin kb sync`，经我确认后安装/重启系统守护进程并用 `xtwin doctor` 验活；若存在 `sync/orchestrator-sync.yaml` 且对应 `target_plugin` 已启用，继续执行 `xtwin sync verify-drift --live`（列出缺失的 `external_skills` 与 `unsupported` 字段），并在我确认后运行 `xtwin sync apply --apply` 完成远端编排同步。
```

日常修改 SSOT 源仓后，直接执行 `xtwin workspace upgrade @<alias> --dry-run` 和 `xtwin workspace upgrade @<alias>` 即可一键增量发布。

</details>

### 方式 B · 手动命令行安装与启动

#### 1. 一行安装

```bash
# macOS / Linux（Homebrew CLI）
brew install double12gzh/tap/xtwin

# macOS 菜单栏伴侣应用（Homebrew Cask；ad-hoc 签名阶段需加 --no-quarantine）
brew install --cask --no-quarantine double12gzh/tap/xtwin-menubar

# macOS 一并安装 xtwin CLI 与 Universal 菜单栏应用 XTwinMenuBar.app（自动校验 SHA256）
curl -fsSL https://raw.githubusercontent.com/double12gzh/xtwin/main/scripts/install.sh | sh -s -- --with-macos-app

# Linux / macOS 仅安装 CLI（自动校验 SHA256 的预编译安装脚本）
curl -fsSL https://raw.githubusercontent.com/double12gzh/xtwin/main/scripts/install.sh | sh
```

> macOS 用户也可直接从 [GitHub Releases](https://github.com/double12gzh/xtwin/releases) 下载 Universal `XTwinMenuBar_<version>_darwin_universal.dmg`（或 `.zip`）拖拽安装，详见 [macOS 菜单栏伴侣应用说明](apps/macos-menubar/README.md)。

<details>
<summary>其他安装方式：Docker / Compose 或源码构建</summary>

```bash
# 官方预构建多架构镜像（linux/amd64 + linux/arm64，非 root 1000:1000）
docker pull ghcr.io/double12gzh/xtwin:latest
docker run --rm ghcr.io/double12gzh/xtwin:latest version

# 或基于源码构建（纯 Go，CGO_ENABLED=0）
make build
```

Docker Compose（Solo SQLite 与 `--profile postgres` HA 模式）详见 [docs/zh/QUICKSTART.md](docs/zh/QUICKSTART.md)。

</details>

#### 2. 引导配置、体检并一键打开 Web 控制台

`xtwin onboard`（或 `xtwin init`）默认将工作区初始化在 `~/.xtwin/<name>`（天然避开 macOS TCC 受保护目录）并自动记录为当前默认工作区：

```bash
# 1. 交互式四态场景问诊向导（非交互可用：`xtwin init --preset solo`）
xtwin onboard

# 2. 运行健康体检，并查看 5 组四态能力就绪矩阵
xtwin doctor
xtwin enable --list

# 3. 启动守护进程与内嵌 Web 控制台，自动签发 30 秒登录票据打开浏览器
#    可在左侧「能力中心」Tab 可视化点选开启执行器、渠道、知识库与审批策略
xtwin serve --web --open
```

如需接入真实大模型（OpenAI、DeepSeek、Ollama、vLLM、LiteLLM 或任意 OpenAI 兼容网关），可在 `xtwin onboard` 引导中、Web 控制台 **「能力中心」** 抽屉，或通过 `xtwin enable executor.openai --env OPENAI_API_KEY="sk-..."` 直接配好，随后即可对话：

```bash
xtwin chat "帮我总结今天最重要的 3 件事"
```

> 📚 **完整文档**
>
> - [快速入门指南](docs/zh/QUICKSTART.md) — 个人（`solo`）与企业（`team` / `rd-team`）配置、Docker Compose、IM 渠道与守护服务
> - [CLI 命令手册](docs/zh/CLI_REFERENCE.md) — 全部 36 个命令与 6 份领域专题指南
> - [非侵入式插件指南](docs/zh/PLUGIN_GUIDE.md) — L1 声明式包、L2 协议/MCP 与 L3 Go SDK

---

## 3 个开箱即用场景配方

### 1. 个人知识分身（`solo`）

以本地或 Obsidian Markdown 知识库为唯一真源，配合 Telegram Bot Inline 审批按钮与月度预算护栏，构建 24/7 个人 AI 分身：

```bash
xtwin init --preset solo --name personal
# 在 ~/.xtwin/personal/config.yaml 中配置 `knowledge.vaults` 与 `channels.telegram`
xtwin kb sync
xtwin serve --web --open   # 或执行 `xtwin service install` 注册 launchd/systemd 后台常驻
```

### 2. 研发 PR 分诊与评审（`rd-team`）

面向 GitHub / GitCode / GitLab 的多角色 `/triage` 与代码评审，基于隔离 worktree 与 `ALL_MANUAL` 审批闸门确保所有写操作可控可审计：

```bash
xtwin init --preset rd-team --name eng-team
# 在 ~/.xtwin/eng-team/config.yaml 与 .env 中配置 `forge` 与 `executor`
xtwin forge pr list --repo acme/order-api
xtwin chat "/triage 评审 acme/order-api 的 PR #42"
xtwin approval list
```

### 3. 团队 IM 值班助手（`team`）

接入飞书（`lark-cli`）或钉钉（`dws`）长连接通道，结合 Stage-1 准入过滤、0-Token 后台对账巡检与全链路因果追踪（`xtwin why`）：

```bash
xtwin init --preset team --name ops-team
# 在 ~/.xtwin/ops-team/config.yaml 中启用 `channels.feishu` 或 `channels.dingtalk` 及 `admission` 规则
xtwin admission test --channel feishu --actor ops-bot "排查 sample-service 延迟升高原因"
xtwin service install
xtwin hub serve --open     # 一键打开本机全量工作区只读聚合控制台
```

---

## 快速演示

### 个人 AI 分身（`solo`）

工作区体检、全链路对话、缓存感知 Token 成本账本与多工作区总览（`doctor` → `chat` → `usage summary` → `workspace list`）：

<p align="center">
  <img alt="XTwin 个人 AI 分身演示" src="docs/assets/demo-solo.gif" width="100%">
</p>

### 企业可治理 AI 员工团队（`rd-team`）

团队体检、多角色 `/triage` 路由、`ALL_MANUAL` 确定性审批队列与完整因果链回溯（`doctor` → `chat` → `approval list` → `why`）：

<p align="center">
  <img alt="XTwin 团队审批治理演示" src="docs/assets/demo-team.gif" width="100%">
</p>

## 单二进制内嵌 Web 控制台

通过 `xtwin serve --web --open` 启动并自动打开单二进制 Web UI（也支持随时运行 `xtwin web open` / `xtwin web login-url` 签发 30 秒一次性票据），一站式处理待办收件箱、审批队列、实时对话、Token 预算与因果链追踪；多工作区场景可配合 `xtwin hub serve --open` 全局聚合查看：

<p align="center">
  <img alt="XTwin 单二进制内嵌 Web 控制台演示" src="docs/assets/demo-web-zh.gif" width="100%">
</p>

## 为什么选择 XTwin？

- **一套微内核，两类场景零负担**：单文件纯 Go 二进制（`CGO_ENABLED=0`）、内置 SQLite、零强制外部中间件；既能 5 分钟跑起个人 `solo` 分身（纯 Go **Telegram Bot**），也能支撑企业 `team` / `rd-team` 团队（**飞书**、**钉钉**、**GitHub / GitCode / GitLab** Forge、审批闸门、槽位锁与 `launchd` / `systemd` 守护）。
- **多工作区舰队与内嵌 Web UI**：支持 `xtwin workspace use` 切换默认工作区、`@alias` 跨工作区发现、`xtwin hub serve` 全局聚合视图以及 `config.local.yaml` 本机差异覆盖。
- **内建可靠性、安全与成本护栏**：入站去重、三段式 SQLite Outbox 账本（`xtwin effect`）、暂存重放、不可信 Prompt 围栏、三阶段插件/Skill 安全审计（`xtwin security scan`）与缓存感知月度预算硬熔断（`xtwin usage`）。
- **通用长期知识飞轮**：纯 Markdown 文件为唯一真源，覆盖本地/Obsidian 与团队 Git 仓库，内置纯 Go CJK/ASCII FTS5 混合检索（`xtwin kb`）。
- **三层非侵入式插件体系**：支持零代码 **L1** 声明式包、任意语言 **L2** HTTP/stdio 协议插件与 **MCP** 服务，以及 **L3** Go SDK 编译期组合 —— 详见 [docs/zh/PLUGIN_GUIDE.md](docs/zh/PLUGIN_GUIDE.md)。

## 系统架构

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/architecture-zh-dark.png">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/architecture-zh-light.png">
    <img alt="XTwin 系统架构" src="docs/assets/architecture-zh-light.png" width="100%">
  </picture>
</p>

微内核不变量、控制闭环、执行器路由与可靠性内核设计详见 [架构 RFC 文档](docs/zh/architecture/RFC-001-microkernel-and-plugins.md)。

<!-- 架构图源码：docs/assets/architecture.html（执行 ./docs/assets/render.sh 可一键重新生成） -->

## 核心 CLI 命令

`xtwin --help` 默认展示精简的核心与主工作流命令；传入 `xtwin --help-all`（或 `xtwin help --all`）可查看全部 5 个分组共 **36** 个顶层命令。所有子命令均支持全局 TTY 自适应输出（`-o auto|pretty|json`、`--detail`、`--no-color`）。

| 命令 | 说明 |
| :--- | :--- |
| `xtwin init` | 按 `solo` / `team` / `rd-team` 预设生成工作区（默认目录 `~/.xtwin/<name>`） |
| `xtwin doctor` | 聚合诊断配置、SQLite、预算、Outbox、暂存队列、知识库健康度、插件与 MCP 探活 |
| `xtwin chat` | 通过微内核全链路（`Hooks -> Router -> Gate -> Executor -> Audit`）执行一次对话 |
| `xtwin serve` | 启动统一守护进程（交互式 IM 通道、0-Token 后台任务与 `--web` / `--open` 控制台） |
| `xtwin approval` | 发起、查询、批准、延后或拒绝人工审批记录 |
| `xtwin kb` | 同步、检索、体检并治理本地/Obsidian 或 Git 托管的 Markdown 知识库 |
| `xtwin task` | 管理本地 SQLite 真源任务与并发资源槽位 |
| `xtwin workspace` / `hub` | 发现/切换本机工作区（`list`、`use`）、校验发布快照，或启动只读聚合台 `hub serve` |

完整 **36** 个顶层命令与参数说明请参阅 [CLI 完整命令手册](docs/zh/CLI_REFERENCE.md)（含 `onboard`、`enable`、`disable`、`upgrade`、`export`、`import`、`usage`、`security`、`why`、`effect`、`deferred`、`admission`、`route`、`service`、`skill`、`forge`、`mcp`、`node`、`store` 等）。

## 非侵入式插件示例

- **L1 · 声明式技能包**：[`examples/plugins/daily-brief-pack/`](examples/plugins/daily-brief-pack/) —— 零代码热注入 `/brief` 路由与 `SOUL.md`/`SKILL.md`。
- **L2 · 原生 MCP 工具服务**：[`examples/plugins/mcp-notes-server/`](examples/plugins/mcp-notes-server/) —— 本地 MCP 服务直连 `openai` 多轮 Tool Calling。
- **L2 · HTTP Webhook 治理钩子**：[`examples/plugins/webhook-guard/`](examples/plugins/webhook-guard/) —— 零依赖 Python 插件，在 `before_dispatch` 阶段拦截高危指令。
- **L3 · Go SDK 定制发行版**：[`examples/plugins/sdk-custom-build/`](examples/plugins/sdk-custom-build/) —— 独立可编译 Go 模块，通过 `pkg/app.Run()` 零侵入集成自有插件。

完整插件开发指南请参阅 [docs/zh/PLUGIN_GUIDE.md](docs/zh/PLUGIN_GUIDE.md)。

## 相关文档

- [系统技术报告（arXiv:2612.50241）](https://arxiv.org/abs/2612.50241) —— *XTwin: A Zero-Middleware Governance and Reliability Microkernel for Always-On LLM Agents*
- [快速入门指南（QUICKSTART）](docs/zh/QUICKSTART.md)
- [CLI 完整命令手册（全部 36 个命令）](docs/zh/CLI_REFERENCE.md)
- [非侵入式插件开发指南（L1 / L2 / L3）](docs/zh/PLUGIN_GUIDE.md)
- 内置 Agent 技能：[`xtwin-setup`](.agents/skills/xtwin-setup/SKILL.md) · [`xtwin-ops`](.agents/skills/xtwin-ops/SKILL.md) · [`xtwin-workflow`](.agents/skills/xtwin-workflow/SKILL.md)
- [RFC-001：微内核与三层非侵入式插件架构](docs/zh/architecture/RFC-001-microkernel-and-plugins.md)
- [RFC-002：运行时控制闭环、渠道无关审批与 OS 守护](docs/zh/architecture/RFC-002-runtime-control-loop.md)
- [RFC-003：Pi / Oh-My-Pi（`omp`）直连执行器与逐 Agent 混合路由](docs/zh/architecture/RFC-003-pi-executor.md)
- [RFC-004：生产级可靠性内核与通用知识记忆飞轮](docs/zh/architecture/RFC-004-reliability-and-knowledge-flywheel.md)
- [贡献指南（CONTRIBUTING）](CONTRIBUTING.md)
- [AGENTS.md](AGENTS.md)

## 论文引用

如果 XTwin 或其确定性治理微内核对你的研究或工程实践有所帮助，欢迎引用我们的 [arXiv 技术报告](https://arxiv.org/abs/2612.50241)：

```bibtex
@article{guan2026xtwin,
  title   = {{XTwin}: A Zero-Middleware Governance and Reliability Microkernel for Always-On {LLM} Agents},
  author  = {Guan, Zenghui},
  journal = {arXiv preprint arXiv:2612.50241},
  year    = {2026},
  url     = {https://arxiv.org/abs/2612.50241}
}
```

## 开源协议

基于 [Apache License 2.0](LICENSE) 开源。
