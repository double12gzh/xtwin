---
layout: home

hero:
  name: XTwin
  text: AI Twin & Digital Workforce Hub
  tagline: Lightweight, pure-Go, pluggable microkernel for 5-minute personal AI twins (solo) and governed enterprise AI teams (team / rd-team).
  image:
    src: /logo-icon.svg
    alt: XTwin
  actions:
    - theme: brand
      text: 5-Minute Quickstart
      link: /QUICKSTART
    - theme: alt
      text: CLI Reference (36 Commands)
      link: /CLI_REFERENCE
    - theme: alt
      text: Technical Report (arXiv)
      link: https://arxiv.org/abs/2612.50241
    - theme: alt
      text: GitHub
      link: https://github.com/double12gzh/xtwin

features:
  - title: One Microkernel, Two Worlds
    details: Launch a 24/7 personal AI twin (solo) with Telegram inline approvals in 5 minutes, or run a governed multi-agent enterprise workforce (team / rd-team) with Feishu, DingTalk, and Git Forges.
  - title: Multi-Workspace Fleet & Web UI
    details: Manage isolated workspaces via @alias, monitor the entire fleet from read-only xtwin hub serve, and operate live chat, approvals, and causal traces via single-binary xtwin serve --web.
  - title: Reliability, Security & Cost Guardrails
    details: Persistent inbound deduplication, 3-phase SQLite Outbox ledger, deferred replay, prompt fencing, 3-stage plugin security scans, and cache-aware monthly budget circuit breaking.
  - title: Knowledge & Memory Flywheel
    details: Markdown files stay the single source of truth across local/Obsidian vaults and Git repositories, powered by pure-Go CJK/ASCII FTS5 hybrid search and approval-gated promotion.
  - title: 3-Tier Non-Invasive Plugins
    details: Extend with L1 declarative packs (zero code), L2 HTTP Webhook / stdio JSON-RPC / MCP servers, or L3 Go SDK compile-time composition without forking upstream XTwin.
  - title: Pure-Go Single Binary
    details: Built with CGO_ENABLED=0, embedded SQLite (plus optional PostgreSQL HA), OS daemon supervision (launchd / systemd), and zero mandatory external queues or runtimes.
---

<div class="xtwin-home-section">
  <h2>Architecture</h2>
  <img class="light-only" src="./assets/architecture-light.png" alt="XTwin Architecture (Light)" />
  <img class="dark-only" src="./assets/architecture-dark.png" alt="XTwin Architecture (Dark)" />
</div>

<div class="xtwin-home-section">
  <h2>Quick Demos</h2>
  <div class="xtwin-demo-grid">
    <div class="xtwin-demo-card">
      <h3>Personal AI Twin (<code>solo</code>)</h3>
      <p>Workspace health check, full-pipeline chat, cache-aware token budget tracking, and multi-workspace discovery (<code>doctor</code> → <code>chat</code> → <code>usage summary</code> → <code>workspace list</code>).</p>
      <img src="./assets/demo-solo.gif" alt="XTwin Personal AI Twin Demo" />
    </div>
    <div class="xtwin-demo-card">
      <h3>Governed AI Workforce (<code>rd-team</code>)</h3>
      <p>Team diagnostics, multi-agent <code>/triage</code> routing, deterministic <code>ALL_MANUAL</code> approval queue, and end-to-end causal tracing (<code>doctor</code> → <code>chat</code> → <code>approval list</code> → <code>why</code>).</p>
      <img src="./assets/demo-team.gif" alt="XTwin Governed AI Workforce Demo" />
    </div>
    <div class="xtwin-demo-card">
      <h3>Embedded Web Console</h3>
      <p>Start the single-binary Web UI with <code>xtwin serve --web</code> and sign in via 30s single-use tickets (<code>xtwin web login-url</code>) to manage Inbox, Approvals, Live Chat, Budget, and Why Traces.</p>
      <img src="./assets/demo-web.gif" alt="XTwin Embedded Web Console Demo" />
    </div>
  </div>
</div>

<div class="xtwin-home-section">

## Citation

If you find XTwin or its microkernel governance primitives useful in your research or engineering systems, please cite our [technical report (arXiv:2612.50241)](https://arxiv.org/abs/2612.50241):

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
