---
layout: home

hero:
  name: XTwin
  text: AI 数字分身与 AI 员工中枢
  tagline: 轻量级、纯 Go、可插拔的微内核平台：一套内核同时支撑 5 分钟个人 AI 分身（solo）与企业级可治理 AI 员工团队（team / rd-team）。
  image:
    src: /logo-icon.svg
    alt: XTwin
  actions:
    - theme: brand
      text: 5 分钟快速入门
      link: /zh/QUICKSTART
    - theme: alt
      text: CLI 命令手册（36 个命令）
      link: /zh/CLI_REFERENCE
    - theme: alt
      text: 技术报告 (arXiv)
      link: https://arxiv.org/abs/2612.50241
    - theme: alt
      text: GitHub 仓库
      link: https://github.com/double12gzh/xtwin

features:
  - title: 一套微内核，两类场景零负担
    details: 个人模式（solo）5 分钟启动 24/7 AI 分身与 Telegram Inline 审批；企业模式（team / rd-team）内置飞书/钉钉长连接、GitHub/GitCode/GitLab Forge 与多角色路由。
  - title: 多工作区舰队与单二进制 Web 控制台
    details: 通过 @alias 管理多个隔离工作区，配合只读聚合台 xtwin hub serve 与嵌入式单二进制 Web UI（xtwin serve --web），统一处理收件箱、审批与实时对话。
  - title: 内建可靠性、安全与成本护栏
    details: 持久化入站去重、三段式 SQLite Outbox 账本、故障暂存重放、Prompt 围栏隔离、三阶段插件安全扫描以及缓存感知月度预算硬熔断。
  - title: 通用长期知识与记忆飞轮
    details: 以 Markdown 文件为唯一真源，支持本地/Obsidian Vault 与团队 Git 仓库（隔离 worktree PR/MR 回写），内置纯 Go CJK/ASCII FTS5 混合检索与审批晋升。
  - title: 三层非侵入式插件体系
    details: 支持 L1 声明式技能包（零代码热注入）、L2 HTTP Webhook / stdio JSON-RPC / MCP 工具协议扩展，以及 L3 Go SDK 编译期组合（xcaddy 模式）。
  - title: 纯 Go 静态单二进制
    details: CGO_ENABLED=0 零外部运行依赖，内置 SQLite（并可选 PostgreSQL 高可用），支持 launchd / systemd 系统级守护进程托管。
---

<div class="xtwin-home-section">
  <h2>系统架构</h2>
  <img class="light-only" src="../assets/architecture-zh-light.png" alt="XTwin 系统架构（浅色）" />
  <img class="dark-only" src="../assets/architecture-zh-dark.png" alt="XTwin 系统架构（深色）" />
</div>

<div class="xtwin-home-section">
  <h2>快速演示</h2>
  <div class="xtwin-demo-grid">
    <div class="xtwin-demo-card">
      <h3>个人 AI 分身（<code>solo</code>）</h3>
      <p>工作区体检、全链路对话、缓存感知 Token 成本账本与多工作区总览（<code>doctor</code> → <code>chat</code> → <code>usage summary</code> → <code>workspace list</code>）。</p>
      <img src="../assets/demo-solo.gif" alt="XTwin 个人 AI 分身演示" />
    </div>
    <div class="xtwin-demo-card">
      <h3>企业可治理 AI 员工团队（<code>rd-team</code>）</h3>
      <p>团队体检、多角色 <code>/triage</code> 路由、<code>ALL_MANUAL</code> 确定性审批队列与完整因果链回溯（<code>doctor</code> → <code>chat</code> → <code>approval list</code> → <code>why</code>）。</p>
      <img src="../assets/demo-team.gif" alt="XTwin 团队审批治理演示" />
    </div>
    <div class="xtwin-demo-card">
      <h3>单二进制内嵌 Web 控制台</h3>
      <p>通过 <code>xtwin serve --web</code> 启动单二进制 Web UI，并使用 30 秒一次性票据（<code>xtwin web login-url</code>）登录管理待办、审批、实时对话与因果链追踪。</p>
      <img src="../assets/demo-web-zh.gif" alt="XTwin 单二进制内嵌 Web 控制台演示" />
    </div>
  </div>
</div>

<div class="xtwin-home-section">

## 论文引用

如果 XTwin 或其确定性治理微内核对你的研究或工程实践有所帮助，欢迎引用我们的 [arXiv 技术报告（arXiv:2612.50241）](https://arxiv.org/abs/2612.50241)：

```bibtex
@article{guan2026xtwin,
  title   = {{XTwin}: A Zero-Middleware Governance and Reliability Microkernel for Always-On {LLM} Agents},
  author  = {Guan, Zenghui},
  journal = {arXiv preprint arXiv:2612.50241},
  year    = {2026},
  url     = {https://arxiv.org/abs/2612.50241}
}
```

</div>
