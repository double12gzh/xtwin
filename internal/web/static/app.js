(() => {
  const I18N = {
    zh: {
      nav_group_core: "核心工作流",
      nav_group_knowledge: "知识与策略",
      nav_group_ops: "运维与诊断",
      nav_inbox: "待办收件箱",
      nav_chat: "对话与总览",
      nav_tasks: "任务与定时",
      nav_approvals: "审批队列",
      nav_why: "因果链 (Why)",
      nav_route: "路由沙盒",
      nav_reliability: "可靠性 / Outbox",
      nav_knowledge: "知识库 / KB",
      nav_usage: "Token 预算",
      nav_security: "安全审计",
      nav_doctor: "健康与巡检",
      nav_audit: "审计日志",
      inbox_title: "待人决策收件箱 (Attention Inbox)",
      inbox_open_chat: "打开对话",
      inbox_all_clear: "当前无待人工决策项，所有核心链路健康运行。",
      sse_feed_title: "实时事件流 (SSE /api/v1/events/stream)",
      tasks_title: "任务看板 (Tasks)",
      scheduled_title: "定时调度动作 (Scheduled Actions)",
      why_title: "因果链追踪时间线 (Why Trace)",
      why_trace_btn: "追踪",
      route_title: "路由与准入零副作用沙盒 (Route Dry-Run)",
      btn_token: "令牌",
      btn_refresh: "刷新",
      btn_refreshing: "刷新中...",
      btn_send: "发送",
      btn_cancel: "取消",
      btn_confirm: "确认继续",
      btn_save: "保存并刷新",
      btn_filter: "筛选",
      btn_reset: "重置",
      btn_copy: "复制",
      copied: "已复制",
      label_gate: "闸门",
      label_executor: "执行器",
      label_workspace_switcher: "工作区",
      kpi_agents: "智能体角色",
      kpi_pending: "待处理审批",
      kpi_plugins: "插件 / MCP",
      kpi_budget: "本月已用 / 上限",
      chat_title: "实时微内核对话",
      chat_clear: "清空对话",
      chat_empty: "输入消息或点击上方斜杠命令（如 /status、/help、/remember）测试完整微内核链路。",
      chat_streaming: "正在通过微内核执行...",
      usage_spend: "本月花费 (USD)",
      usage_projected: "月底线性预测",
      usage_tokens: "总 Token (缓存命中)",
      usage_hardstop: "预算硬熔断",
      usage_no_rows: "当前月份暂无本地 LLM 调用记录（若使用 multica / cli 等外部执行器，Token 账单由外部平台统计）。",
      sec_title: "三阶段插件 / Skill 安全审计",
      sec_run: "开始扫描",
      doctor_title: "系统健康体检 (Doctor)",
      jobs_title: "0-Token 后台巡检任务",
      rel_effects_title: "Outbox 外部副作用账本",
      rel_deferred_title: "降级延迟重放队列 (Deferred)",
      rel_replay_now: "立即重放",
      reconcile_btn: "人工核销",
      reconcile_modal_title: "人工核销不确定副作用 (Reconcile)",
      reconcile_to_label: "目标状态",
      reconcile_confirm: "确认核销",
      reconcile_need_evidence: "请填写核验依据（evidence 不能为空）",
      kb_search_title: "知识库检索与巡检",
      kb_sync: "同步索引",
      kb_lint: "健康体检 (Lint)",
      kb_search_btn: "检索",
      kb_notes_title: "已索引知识笔记 (Indexed Notes)",
      kb_drafts_title: "知识草稿队列 (Drafts)",
      kb_disabled_notice: "当前工作区未启用知识库（可在 config.yaml 设置 knowledge.enabled: true）。",
      token_modal_title: "Web 控制台访问令牌",
      token_modal_desc: "当服务端配置了 XTWIN_WEB_TOKEN 时，请输入 Bearer Token（仅保存在当前标签页 sessionStorage）。",
      no_items: "暂无记录",
      select_item_hint: "请在左侧选择一条记录以查看详情与执行操作。",
      select_page: "全选本页",
      selected_count: "已选 {n} 项",
      bulk_ignore: "批量忽略",
      confirm_default_title: "确认操作",
      confirm_pause_title: "确认暂停工作区？",
      confirm_pause_msg: "暂停后，所有工作流调度与主动执行将被挂起，直到你手动恢复。确认暂停吗？",
      confirm_reject_title: "确认拒绝或忽略？",
      confirm_reject_msg: "将对 {id} 执行「{action}」，此操作会结束当前审批等待。",
      confirm_bulk_title: "确认批量忽略？",
      confirm_bulk_msg: "将批量忽略选中的 {n} 条待处理审批（draft_reply 执行忽略，其余执行拒绝），是否继续？",
      confirm_cancel_sa_title: "确认取消定时动作？",
      confirm_cancel_sa_msg: "确定要取消定时调度 {id} 吗？",
      confirm_replay_title: "确认立即重放延迟事件？",
      confirm_replay_msg: "将立即重放 Deferred 队列中的待处理事件并触发实际链路处理。",
      toast_refreshed: "数据已刷新",
      toast_updated: "设置已更新",
      toast_action_done: "操作已完成",
      toast_bulk_done: "批量处理完成：成功 {ok}，失败 {fail}",
      draft_title: "回复草稿",
      draft_preview: "渲染预览",
      draft_edit: "编辑草稿",
      draft_reset: "还原原文",
      draft_unsaved: "未保存修改",
      draft_chars: "{n} 字",
      option_label: "动作选项",
      open_source: "查看原任务/来源",
      confirm_url: "确认链接",
      act_send_reply: "发送回复",
      act_convert_task: "转为任务",
      act_ignore: "忽略",
      act_approve: "批准通过",
      act_defer: "延后处理",
      act_reject: "拒绝",
      pause: "暂停",
      resume: "恢复",
      dry_run: "演练 (Dry-Run)",
      why_btn: "Why?",
      cancel_action: "取消调度",
      cat_all: "全部",
      cat_approvals: "待审批",
      cat_effects: "不确定副作用",
      cat_deferred: "延迟重放",
      cat_tasks: "关注任务",
      cat_scheduled: "失败调度",
      pager_summary: "显示第 {from}-{to} 条，共 {total}{plus} 条",
      pager_prev: "上一页",
      pager_next: "下一页",
      pager_per_page: "每页",
      col_id: "ID",
      col_agent: "智能体",
      col_status: "状态",
      col_title: "标题",
      col_repo_pr: "仓库 / PR",
      col_updated: "更新时间",
      col_trace: "追踪",
      col_run_at: "计划时间",
      col_post_check: "Post-Check",
      col_prompt: "提示词",
      col_action: "操作",
      col_severity: "严重性",
      col_kind: "类型",
      col_path: "路径",
      col_message: "说明",
      col_vault: "知识库",
      col_draft_target: "草稿 -> 目标路径",
      col_approval: "关联审批",
      col_actor: "操作者",
      col_calls: "调用次数",
      col_cost: "费用 (USD)",
      col_attempts: "尝试",
      col_evidence: "操作 / 核验依据",
      col_source: "来源",
      col_event_id: "事件 ID",
      col_reason: "原因",
      col_expires: "过期时间",
      col_time: "时间",
      col_action_name: "动作",
      col_target: "目标",
      col_summary: "摘要",
      ph_search_items: "搜索 ID / 工单号 / 标题 / Agent...",
      ph_chat_input: "/status 或输入问题（Enter 发送，Shift+Enter 换行）...",
      ph_search_tasks: "过滤 ID / 标题 / 仓库...",
      ph_kb_query: "输入关键词搜索知识库（BM25 / 路径 / 语义混合检索）...",
      ph_kb_notes_filter: "过滤标题 / 路径 / 标签...",
      ph_route_text: "输入测试消息文本（如 /ask 总结服务状态、收到谢谢...）",
      ph_search_effects: "过滤 ID / 类型 / 凭证...",
      ph_why_ref: "输入 request_id / task_id / approval_id / effect_id...",
      ph_audit_q: "搜索摘要 / 目标 / 动作 / request_id...",
      ph_audit_actor: "actor",
      ph_audit_action: "action",
      ph_reconcile_evidence: "必填：核验依据（例如外部 PR 链接 / 日志 ID / 人工确认原因）...",
      editor_wrap: "换行",
      editor_nowrap: "不换行",
      editor_plain_mode: "大文档极速模式",
      editor_ln_col: "行 {ln}, 列 {col}",
      editor_lines: "{n} 行",
    },
    en: {
      nav_group_core: "Core Workflow",
      nav_group_knowledge: "Knowledge & Policy",
      nav_group_ops: "Ops & Diagnostics",
      nav_inbox: "Action Inbox",
      nav_chat: "Overview & Chat",
      nav_tasks: "Tasks & Schedule",
      nav_approvals: "Approvals",
      nav_why: "Why Timeline",
      nav_route: "Route Sandbox",
      nav_reliability: "Reliability / Outbox",
      nav_knowledge: "Knowledge Base",
      nav_usage: "Token Budget",
      nav_security: "Security Audit",
      nav_doctor: "Doctor & Jobs",
      nav_audit: "Audit Trail",
      inbox_title: "Attention / Action Inbox",
      inbox_open_chat: "Open Chat",
      inbox_all_clear: "All clear — zero items awaiting human decision.",
      sse_feed_title: "Live Event Stream (SSE /api/v1/events/stream)",
      tasks_title: "Tasks Board",
      scheduled_title: "Scheduled Actions",
      why_title: "Why Causal Timeline",
      why_trace_btn: "Trace",
      route_title: "Route & Admission Sandbox (Dry-Run)",
      btn_token: "Token",
      btn_refresh: "Refresh",
      btn_refreshing: "Refreshing...",
      btn_send: "Send",
      btn_cancel: "Cancel",
      btn_confirm: "Confirm",
      btn_save: "Save & Reload",
      btn_filter: "Filter",
      btn_reset: "Reset",
      btn_copy: "Copy",
      copied: "Copied",
      label_gate: "Gate",
      label_executor: "Executor",
      label_workspace_switcher: "Workspace",
      kpi_agents: "Agents",
      kpi_pending: "Pending Approvals",
      kpi_plugins: "Plugins / MCP",
      kpi_budget: "Monthly Spend / Cap",
      chat_title: "Live Microkernel Chat",
      chat_clear: "Clear",
      chat_empty: "Send a message or click a slash command chip (/status, /help, /remember) to run the full pipeline.",
      chat_streaming: "Executing in microkernel...",
      usage_spend: "Monthly Spend (USD)",
      usage_projected: "Linear Month-End Forecast",
      usage_tokens: "Total Tokens (Cache Read)",
      usage_hardstop: "Hard Stop",
      usage_no_rows: "No local LLM token usage recorded this month (external executors such as multica or cli are billed outside XTwin).",
      sec_title: "3-Stage Plugin / Skill Security Audit",
      sec_run: "Run Scan",
      doctor_title: "Workspace Diagnostics (Doctor)",
      jobs_title: "0-Token Background Jobs",
      rel_effects_title: "Outbox Side-Effect Ledger",
      rel_deferred_title: "Deferred Event Replay Queue",
      rel_replay_now: "Replay Now",
      reconcile_btn: "Reconcile",
      reconcile_modal_title: "Reconcile Uncertain Effect",
      reconcile_to_label: "Target Status",
      reconcile_confirm: "Confirm Reconcile",
      reconcile_need_evidence: "Reconcile evidence is required",
      kb_search_title: "Knowledge Search & Hygiene",
      kb_sync: "Sync Vaults",
      kb_lint: "Run Lint",
      kb_search_btn: "Search",
      kb_notes_title: "Indexed Notes Browser",
      kb_drafts_title: "Knowledge Draft Queue",
      kb_disabled_notice: "Knowledge engine is disabled in this workspace (set knowledge.enabled: true in config.yaml).",
      token_modal_title: "Web Console Access Token",
      token_modal_desc: "Enter the XTWIN_WEB_TOKEN Bearer secret when enabled (stored only in sessionStorage).",
      no_items: "No records found",
      select_item_hint: "Select an item on the left to inspect details and take action.",
      select_page: "Select page",
      selected_count: "{n} selected",
      bulk_ignore: "Bulk Ignore",
      confirm_default_title: "Confirm Action",
      confirm_pause_title: "Pause Workspace?",
      confirm_pause_msg: "While paused, automated dispatch and scheduled runs are held until resumed. Continue?",
      confirm_reject_title: "Confirm Reject / Ignore?",
      confirm_reject_msg: "Perform \"{action}\" on {id}? This resolves the pending approval.",
      confirm_bulk_title: "Confirm Bulk Ignore?",
      confirm_bulk_msg: "Ignore {n} selected pending approval(s)? (draft_reply will be ignored; other approvals will be rejected.)",
      confirm_cancel_sa_title: "Cancel Scheduled Action?",
      confirm_cancel_sa_msg: "Are you sure you want to cancel scheduled action {id}?",
      confirm_replay_title: "Replay Deferred Events Now?",
      confirm_replay_msg: "Replay all pending items in the deferred queue through the ingress pipeline now?",
      toast_refreshed: "Refreshed",
      toast_updated: "Settings updated",
      toast_action_done: "Action completed",
      toast_bulk_done: "Bulk action finished: {ok} ok, {fail} failed",
      draft_title: "Reply Draft",
      draft_preview: "Preview",
      draft_edit: "Edit Draft",
      draft_reset: "Reset",
      draft_unsaved: "Unsaved edits",
      draft_chars: "{n} chars",
      option_label: "Option",
      open_source: "Open Source",
      confirm_url: "Confirm URL",
      act_send_reply: "Send Reply",
      act_convert_task: "Convert to Task",
      act_ignore: "Ignore",
      act_approve: "Approve",
      act_defer: "Defer",
      act_reject: "Reject",
      pause: "Pause",
      resume: "Resume",
      dry_run: "Dry-Run",
      why_btn: "Why?",
      cancel_action: "Cancel",
      cat_all: "All",
      cat_approvals: "Approvals",
      cat_effects: "Effects",
      cat_deferred: "Deferred",
      cat_tasks: "Tasks",
      cat_scheduled: "Failed Jobs",
      pager_summary: "Showing {from}-{to} of {total}{plus}",
      pager_prev: "Prev",
      pager_next: "Next",
      pager_per_page: "Per page",
      col_id: "ID",
      col_agent: "Agent",
      col_status: "Status",
      col_title: "Title",
      col_repo_pr: "Repo / PR",
      col_updated: "Updated",
      col_trace: "Trace",
      col_run_at: "Run At",
      col_post_check: "Post-Check",
      col_prompt: "Prompt",
      col_action: "Action",
      col_severity: "Severity",
      col_kind: "Kind",
      col_path: "Path",
      col_message: "Message",
      col_vault: "Vault",
      col_draft_target: "Draft -> Target",
      col_approval: "Approval",
      col_actor: "Actor",
      col_calls: "Calls",
      col_cost: "Cost (USD)",
      col_attempts: "Attempts",
      col_evidence: "Action / Evidence",
      col_source: "Source",
      col_event_id: "Event ID",
      col_reason: "Reason",
      col_expires: "Expires",
      col_time: "Time",
      col_action_name: "Action",
      col_target: "Target",
      col_summary: "Summary",
      ph_search_items: "Search ID / external ID / title / agent...",
      ph_chat_input: "/status or type a prompt (Enter to send, Shift+Enter for newline)...",
      ph_search_tasks: "Filter ID / title / repo...",
      ph_kb_query: "Search knowledge base (BM25 / path / hybrid semantic)...",
      ph_kb_notes_filter: "Filter title / path / tag...",
      ph_route_text: "Enter sample text (e.g. /ask check status, thanks...)",
      ph_search_effects: "Filter ID / kind / evidence...",
      ph_why_ref: "Enter request_id / task_id / approval_id / effect_id...",
      ph_audit_q: "Search summary / target / action / request_id...",
      ph_audit_actor: "actor",
      ph_audit_action: "action",
      ph_reconcile_evidence: "Required: verification evidence (PR link, log ID, or confirmation note)...",
      editor_wrap: "Wrap",
      editor_nowrap: "No Wrap",
      editor_plain_mode: "Plain mode (large doc)",
      editor_ln_col: "Ln {ln}, Col {col}",
      editor_lines: "{n} lines",
    },
  };

  const VALID_TABS = new Set([
    "inbox", "approvals", "chat", "tasks", "knowledge", "route",
    "usage", "reliability", "why", "doctor", "security", "audit",
  ]);

  let lang = localStorage.getItem("xtwin_lang") || "zh";
  let activeTab = "inbox";
  let currentPaused = false;
  let defaultPluginsDir = "";
  let realtimeEnabled = false;
  let sseSource = null;
  let sseFetchAbort = null;
  let sseRefreshTimer = null;
  let sseRecentEvents = [];
  let reconcilingEffectId = "";
  let latestOverview = null;
  let latestBudgetText = "$0.00";
  let confirmCallback = null;
  let isRefreshing = false;

  // Master-detail, draft edits, pagination & filter state preserved across refreshes.
  const state = {
    inbox: { items: [], counts: {}, truncated: false, selectedId: "", category: "", query: "", page: 1, pageSize: 12, bulkSelected: new Set() },
    approvals: { items: [], truncated: false, selectedId: "", query: "", page: 1, pageSize: 12, bulkSelected: new Set() },
    tasks: { items: [], truncated: false, query: "", page: 1, pageSize: 20 },
    scheduled: { items: [], truncated: false, page: 1, pageSize: 20 },
    effects: { items: [], truncated: false, query: "", page: 1, pageSize: 25 },
    deferred: { items: [], truncated: false, page: 1, pageSize: 25 },
    kbNotes: { items: [], total: 0, page: 1, pageSize: 20, enabled: true },
    kbDrafts: { items: [], truncated: false, page: 1, pageSize: 20 },
    audit: { items: [], total: 0, page: 1, pageSize: 25 },
    doctor: null,
    jobs: [],
  };

  // Preserved user edits across SSE background refreshes.
  const draftEdits = new Map();
  const draftEditMode = new Set();
  const selectedOptionsMap = new Map();

  const $ = (id) => document.getElementById(id);

  function t(key, vars) {
    let str = (I18N[lang] && I18N[lang][key]) || key;
    if (vars && typeof vars === "object") {
      Object.keys(vars).forEach((k) => {
        str = str.replaceAll(`{${k}}`, String(vars[k]));
      });
    }
    return str;
  }

  function applyI18n() {
    document.querySelectorAll("[data-i18n]").forEach((node) => {
      node.textContent = t(node.dataset.i18n);
    });
    document.querySelectorAll("[data-i18n-placeholder]").forEach((node) => {
      node.placeholder = t(node.dataset.i18nPlaceholder);
    });
    const activeNav = document.querySelector(".nav-item.active [data-i18n]");
    if (activeNav) $("page-title").textContent = activeNav.textContent;
    $("btn-pause").textContent = currentPaused ? t("resume") : t("pause");
  }

  function showError(msg) {
    const elNode = $("banner-error");
    if (!msg) {
      elNode.classList.add("hidden");
      elNode.textContent = "";
      return;
    }
    elNode.textContent = msg;
    elNode.classList.remove("hidden");
  }

  function showToast(msg, kind = "ok") {
    const container = $("toast-container");
    if (!container || !msg) return;
    const node = el("div", `toast toast-${kind}`, msg);
    container.appendChild(node);
    setTimeout(() => {
      if (node.parentNode) node.parentNode.removeChild(node);
    }, 3200);
  }

  function getCookie(name) {
    const prefix = name + "=";
    const parts = document.cookie ? document.cookie.split(";") : [];
    for (let i = 0; i < parts.length; i++) {
      const part = parts[i].trim();
      if (part.startsWith(prefix)) {
        return decodeURIComponent(part.slice(prefix.length));
      }
    }
    return "";
  }

  async function api(path, opts = {}) {
    const headers = Object.assign({ "Content-Type": "application/json" }, opts.headers || {});
    const token = sessionStorage.getItem("xtwin_web_token") || "";
    if (token) {
      headers["Authorization"] = "Bearer " + token;
    } else {
      const method = String(opts.method || "GET").toUpperCase();
      if (!["GET", "HEAD", "OPTIONS"].includes(method)) {
        const csrf = getCookie("xtwin_csrf");
        if (csrf) headers["X-XTwin-CSRF"] = csrf;
      }
    }

    const resp = await fetch(path, Object.assign({}, opts, { headers, credentials: "same-origin" }));
    const data = await resp.json().catch(() => ({ ok: false, error: `HTTP ${resp.status}` }));
    if (resp.status === 401) {
      openTokenModal();
      throw new Error(data.error || "Unauthorized (set XTWIN_WEB_TOKEN)");
    }
    if (!resp.ok || data.ok === false) {
      throw new Error(data.error || `HTTP ${resp.status}`);
    }
    return data;
  }

  function pillClass(status) {
    const s = String(status || "").toLowerCase();
    if (["healthy", "safe", "passed", "ok", "approved", "resolved_by_owner", "succeeded", "published", "active", "promoted", "done", "closed", "consumed", "allow"].includes(s)) return "pill pill-ok";
    if (["warning", "attention_required", "pending", "pending_approval", "pending_review", "deferred", "uncertain", "unknown", "running", "draft", "stale", "awaiting_answer", "in_progress", "observe_shadow"].includes(s)) return "pill pill-warn";
    if (["danger", "high_risk", "critical", "high", "rejected", "denied", "blocked", "error", "dropped", "expired_note", "broken_wikilink", "failed", "dead_letter", "cancelled", "ignore"].includes(s)) return "pill pill-danger";
    return "pill";
  }

  function isSafeDeepLink(raw) {
    const s = String(raw || "").trim();
    return s.startsWith("https://") || s.startsWith("http://") || s.startsWith("obsidian://");
  }

  function formatLocalTime(iso) {
    if (!iso) return "";
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return iso;
    const pad = (n) => String(n).padStart(2, "0");
    return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
  }

  function shortAgentLabel(raw) {
    const s = String(raw || "").trim();
    if (!s) return "-";
    if (/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(s)) {
      return s.slice(0, 8);
    }
    return s;
  }

  function clearEl(node) {
    while (node && node.firstChild) node.removeChild(node.firstChild);
  }

  function el(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  }

  function appendEmptyRow(tbody, colSpan, message) {
    const tr = el("tr");
    const td = el("td", "muted", message || t("no_items"));
    td.colSpan = colSpan;
    tr.appendChild(td);
    tbody.appendChild(tr);
  }

  // =========================================================================
  // Shared XTwinUI Component Library:
  //   1) XTwinUI.mountMarkdownPreview(hostEl, text, opts)
  //   2) XTwinUI.mountCodeEditor(hostEl, opts)
  //   3) XTwinUI.EditorPool (bounded LRU + tab suspension + large-doc guard)
  // Zero innerHTML — purely constructed with DOM nodes to preserve strict XSS/CSP safety.
  // =========================================================================
  const MAX_LIVE_EDITORS = 3;
  const MAX_HIGHLIGHT_CHARS = 60000;
  const MAX_HIGHLIGHT_LINES = 1500;
  const TRAILING_URL_PUNCT = /[）)，。；、】」》〉"'`.,;:!?]+$/;

  function tokenizeCodeText(line, langName) {
    const out = [];
    const l = String(langName || "").toLowerCase();
    const text = String(line || "");
    if (!text) return out;

    // Comment lines first for common languages
    if ((l === "py" || l === "python" || l === "sh" || l === "bash" || l === "zsh" || l === "yaml" || l === "yml") && /^\s*#/.test(text)) {
      return [{ cls: "tok-comment", text }];
    }
    if ((l === "js" || l === "ts" || l === "go" || l === "c" || l === "cpp" || l === "java" || l === "rust") && /^\s*\/\//.test(text)) {
      return [{ cls: "tok-comment", text }];
    }

    const tokenRe = /("(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|#[^\n]*$|\/\/[^\n]*$|\b(?:def|class|return|import|from|as|if|elif|else|for|while|try|except|finally|with|raise|pass|break|continue|async|await|func|package|type|struct|interface|var|const|let|function|export|true|false|null|None|True|False|and|or|not|in|is)\b|\b\d+(?:\.\d+)?\b)/g;
    let last = 0;
    let m;
    while ((m = tokenRe.exec(text)) !== null) {
      if (m.index > last) out.push({ cls: "", text: text.slice(last, m.index) });
      const tok = m[0];
      if (tok.startsWith('"') || tok.startsWith("'")) {
        // Distinguish JSON/YAML keys from string values
        const rest = text.slice(m.index + tok.length).trimStart();
        out.push({ cls: rest.startsWith(":") ? "tok-key" : "tok-str", text: tok });
      } else if (tok.startsWith("#") || tok.startsWith("//")) {
        out.push({ cls: "tok-comment", text: tok });
      } else if (/^\d/.test(tok)) {
        out.push({ cls: "tok-num", text: tok });
      } else {
        out.push({ cls: "tok-kw", text: tok });
      }
      last = m.index + tok.length;
    }
    if (last < text.length) out.push({ cls: "", text: text.slice(last) });
    return out;
  }

  function tokenizeMarkdownInline(line) {
    const out = [];
    const s = String(line || "");
    const re = /(`[^`]+`|\*\*[^*]+\*\*|\*[^*\s][^*]*\*|\[[^\]]+\]\([^)]+\)|https?:\/\/[^\s)<>]+)/g;
    let last = 0;
    let m;
    while ((m = re.exec(s)) !== null) {
      if (m.index > last) out.push({ cls: "", text: s.slice(last, m.index) });
      const tok = m[0];
      if (tok.startsWith("`")) out.push({ cls: "tok-code", text: tok });
      else if (tok.startsWith("**")) out.push({ cls: "tok-bold", text: tok });
      else if (tok.startsWith("*")) out.push({ cls: "tok-italic", text: tok });
      else out.push({ cls: "tok-link", text: tok });
      last = m.index + tok.length;
    }
    if (last < s.length) out.push({ cls: "", text: s.slice(last) });
    return out;
  }

  function tokenizeLine(line, langName, parserState) {
    const l = String(langName || "markdown").toLowerCase();
    const text = String(line || "");
    if (l !== "markdown" && l !== "md") {
      return tokenizeCodeText(text, l);
    }

    const fenceMatch = /^\s*(```+|~~~+)\s*([a-zA-Z0-9_-]*)/.exec(text);
    if (fenceMatch) {
      if (parserState.inFence) {
        parserState.inFence = false;
        parserState.fenceLang = "";
      } else {
        parserState.inFence = true;
        parserState.fenceLang = fenceMatch[2] || "";
      }
      return [{ cls: "tok-comment", text }];
    }
    if (parserState.inFence) {
      return tokenizeCodeText(text, parserState.fenceLang);
    }
    if (/^\s*#{1,6}\s+/.test(text)) {
      return [{ cls: "tok-h", text }];
    }
    if (/^\s*([-*_])(\s*\1){2,}\s*$/.test(text)) {
      return [{ cls: "tok-hr", text }];
    }
    if (/^\s*>/.test(text)) {
      return [{ cls: "tok-quote", text }];
    }
    const listPrefix = /^(\s*(?:[-*+]|\d+\.)\s+(?:\[[ xX]\]\s+)?)(.*)$/.exec(text);
    if (listPrefix) {
      return [{ cls: "tok-list", text: listPrefix[1] }].concat(tokenizeMarkdownInline(listPrefix[2]));
    }
    return tokenizeMarkdownInline(text);
  }

  function appendTokens(parent, tokens) {
    if (!tokens.length) {
      parent.appendChild(document.createTextNode("\n"));
      return;
    }
    for (let i = 0; i < tokens.length; i++) {
      const tk = tokens[i];
      if (tk.cls) parent.appendChild(el("span", tk.cls, tk.text));
      else parent.appendChild(document.createTextNode(tk.text));
    }
  }

  // Recursive inline GFM parser with code-span priority so `{**VERSION}` inside backticks is never parsed as bold.
  function appendInlineMarkdown(parent, rawText, depth = 0) {
    const text = String(rawText || "");
    if (!text) return;
    if (depth > 8) {
      parent.appendChild(document.createTextNode(text));
      return;
    }

    let i = 0;
    let buf = "";
    const flushBuf = () => {
      if (buf) {
        parent.appendChild(document.createTextNode(buf));
        buf = "";
      }
    };

    while (i < text.length) {
      const ch = text[i];

      // 1. Inline code span (`...` or ``...``) — highest priority
      if (ch === "`") {
        let tickCount = 1;
        while (i + tickCount < text.length && text[i + tickCount] === "`") tickCount++;
        const closer = "`".repeat(tickCount);
        const closeIdx = text.indexOf(closer, i + tickCount);
        if (closeIdx !== -1) {
          flushBuf();
          const codeContent = text.slice(i + tickCount, closeIdx);
          parent.appendChild(el("code", "md-inline-code", codeContent));
          i = closeIdx + tickCount;
          continue;
        }
      }

      // 2. Bold (**...** or __...__)
      if ((ch === "*" && text[i + 1] === "*") || (ch === "_" && text[i + 1] === "_")) {
        const delim = text.slice(i, i + 2);
        const closeIdx = findClosingDelimRespectingCode(text, delim, i + 2);
        if (closeIdx !== -1) {
          flushBuf();
          const strong = el("strong");
          appendInlineMarkdown(strong, text.slice(i + 2, closeIdx), depth + 1);
          parent.appendChild(strong);
          i = closeIdx + 2;
          continue;
        }
      }

      // 3. Strikethrough (~~...~~)
      if (ch === "~" && text[i + 1] === "~") {
        const closeIdx = findClosingDelimRespectingCode(text, "~~", i + 2);
        if (closeIdx !== -1) {
          flushBuf();
          const del = el("del");
          appendInlineMarkdown(del, text.slice(i + 2, closeIdx), depth + 1);
          parent.appendChild(del);
          i = closeIdx + 2;
          continue;
        }
      }

      // 4. Italic (*...*)
      if (ch === "*" && text[i + 1] !== "*" && text[i + 1] !== " ") {
        const closeIdx = findClosingSingleStar(text, i + 1);
        if (closeIdx !== -1) {
          flushBuf();
          const emEl = el("em");
          appendInlineMarkdown(emEl, text.slice(i + 1, closeIdx), depth + 1);
          parent.appendChild(emEl);
          i = closeIdx + 1;
          continue;
        }
      }

      // 5. Markdown link [label](url)
      if (ch === "[") {
        const closeBr = text.indexOf("]", i + 1);
        if (closeBr !== -1 && text[closeBr + 1] === "(") {
          const closePar = text.indexOf(")", closeBr + 2);
          if (closePar !== -1) {
            const label = text.slice(i + 1, closeBr);
            const url = text.slice(closeBr + 2, closePar).trim();
            if (isSafeDeepLink(url)) {
              flushBuf();
              const a = el("a");
              a.href = url;
              a.target = "_blank";
              a.rel = "noopener noreferrer";
              appendInlineMarkdown(a, label, depth + 1);
              parent.appendChild(a);
              i = closePar + 1;
              continue;
            }
          }
        }
      }

      // 6. Bare http(s):// URL (strip trailing CJK/ASCII closing punctuation)
      if (text.startsWith("https://", i) || text.startsWith("http://", i)) {
        const rest = text.slice(i);
        const urlMatch = /^(https?:\/\/[^\s<>]+)/.exec(rest);
        if (urlMatch) {
          let rawUrl = urlMatch[1];
          const trimmedUrl = rawUrl.replace(TRAILING_URL_PUNCT, "");
          if (isSafeDeepLink(trimmedUrl)) {
            flushBuf();
            const a = el("a", "", trimmedUrl);
            a.href = trimmedUrl;
            a.target = "_blank";
            a.rel = "noopener noreferrer";
            parent.appendChild(a);
            i += trimmedUrl.length;
            continue;
          }
        }
      }

      buf += ch;
      i++;
    }
    flushBuf();
  }

  function findClosingDelimRespectingCode(text, delim, startIdx) {
    let i = startIdx;
    while (i <= text.length - delim.length) {
      if (text[i] === "`") {
        let ticks = 1;
        while (i + ticks < text.length && text[i + ticks] === "`") ticks++;
        const closeCode = text.indexOf("`".repeat(ticks), i + ticks);
        if (closeCode !== -1) {
          i = closeCode + ticks;
          continue;
        }
      }
      if (text.startsWith(delim, i) && i > startIdx) {
        return i;
      }
      i++;
    }
    return -1;
  }

  function findClosingSingleStar(text, startIdx) {
    let i = startIdx;
    while (i < text.length) {
      if (text[i] === "`") {
        let ticks = 1;
        while (i + ticks < text.length && text[i + ticks] === "`") ticks++;
        const closeCode = text.indexOf("`".repeat(ticks), i + ticks);
        if (closeCode !== -1) {
          i = closeCode + ticks;
          continue;
        }
      }
      if (text[i] === "*" && text[i + 1] !== "*" && text[i - 1] !== " ") {
        return i;
      }
      i++;
    }
    return -1;
  }

  function splitTableRow(line) {
    let s = line.trim();
    if (s.startsWith("|")) s = s.slice(1);
    if (s.endsWith("|")) s = s.slice(0, -1);
    return s.split("|").map((c) => c.trim());
  }

  function isTableDelimiterLine(line) {
    const s = line.trim();
    if (!s.includes("|") && !s.includes("-")) return false;
    const cells = splitTableRow(s);
    return cells.length >= 1 && cells.every((c) => /^:?-{2,}:?$/.test(c));
  }

  function renderMarkdownBlockElement(text) {
    const container = el("div", "md-preview");
    const lines = String(text || "").replace(/\r\n/g, "\n").split("\n");
    let listStack = []; // [{ indent, tag, ulOrOl, lastLi }]

    const flushLists = (targetIndent = -1) => {
      while (listStack.length > 0 && listStack[listStack.length - 1].indent >= targetIndent) {
        listStack.pop();
      }
    };

    const appendToContainer = (node) => {
      flushLists(0);
      container.appendChild(node);
    };

    let i = 0;
    while (i < lines.length) {
      const line = lines[i];
      const trimmed = line.trim();

      // 1. Fenced code block (``` or ~~~)
      const fenceStart = /^\s*(```+|~~~+)\s*([a-zA-Z0-9_-]*)/.exec(line);
      if (fenceStart) {
        flushLists(0);
        const fenceChar = fenceStart[1][0];
        const fenceLen = fenceStart[1].length;
        const langName = fenceStart[2] || "text";
        const codeLines = [];
        i++;
        while (i < lines.length) {
          const endRe = new RegExp(`^\\s*${fenceChar}{${fenceLen},}\\s*$`);
          if (endRe.test(lines[i])) {
            i++;
            break;
          }
          codeLines.push(lines[i]);
          i++;
        }
        const block = el("div", "md-code-block");
        const head = el("div", "md-code-head");
        head.appendChild(el("span", "", langName));
        if (navigator.clipboard) {
          const cpBtn = el("button", "btn btn-ghost btn-xs", t("btn_copy"));
          cpBtn.type = "button";
          const rawCode = codeLines.join("\n");
          cpBtn.onclick = async () => {
            try {
              await navigator.clipboard.writeText(rawCode);
              showToast(t("copied"), "ok");
            } catch (_) {
              // Clipboard unavailable.
            }
          };
          head.appendChild(cpBtn);
        }
        block.appendChild(head);
        const body = el("div", "md-code-body");
        const gutter = el("div", "md-code-gutter");
        const codeContainer = el("div", "md-code-lines");
        const pState = { inFence: false, fenceLang: "" };
        for (let ln = 0; ln < codeLines.length; ln++) {
          gutter.appendChild(el("div", "", ln + 1));
          const lnDiv = el("div", "xce-hl-line");
          appendTokens(lnDiv, tokenizeCodeText(codeLines[ln], langName, pState));
          codeContainer.appendChild(lnDiv);
        }
        body.appendChild(gutter);
        body.appendChild(codeContainer);
        block.appendChild(body);
        container.appendChild(block);
        continue;
      }

      // 2. Blank line
      if (!trimmed) {
        flushLists(0);
        i++;
        continue;
      }

      // 3. Horizontal rule (---, ***, ___)
      if (/^\s*([-*_])(\s*\1){2,}\s*$/.test(line)) {
        appendToContainer(el("hr", "md-hr"));
        i++;
        continue;
      }

      // 4. Headings (#..######)
      const hMatch = /^(#{1,6})\s+(.*)$/.exec(trimmed);
      if (hMatch) {
        const tag = "h" + hMatch[1].length;
        const h = el(tag);
        appendInlineMarkdown(h, hMatch[2].replace(/\s+#+\s*$/, ""));
        appendToContainer(h);
        i++;
        continue;
      }

      // 5. GFM Table
      if (trimmed.includes("|") && i + 1 < lines.length && isTableDelimiterLine(lines[i + 1])) {
        flushLists(0);
        const headers = splitTableRow(line);
        const delimCells = splitTableRow(lines[i + 1]);
        const aligns = delimCells.map((c) => {
          if (c.startsWith(":") && c.endsWith(":")) return "md-align-center";
          if (c.endsWith(":")) return "md-align-right";
          return "";
        });
        const wrap = el("div", "md-table-wrap");
        const tbl = el("table", "md-table");
        const thead = el("thead");
        const htr = el("tr");
        headers.forEach((hText, colIdx) => {
          const th = el("th", aligns[colIdx] || "");
          appendInlineMarkdown(th, hText);
          htr.appendChild(th);
        });
        thead.appendChild(htr);
        tbl.appendChild(thead);

        const tbody = el("tbody");
        i += 2;
        while (i < lines.length) {
          const rowLine = lines[i].trim();
          if (!rowLine || !rowLine.includes("|")) break;
          const cells = splitTableRow(rowLine);
          const tr = el("tr");
          for (let colIdx = 0; colIdx < headers.length; colIdx++) {
            const td = el("td", aligns[colIdx] || "");
            appendInlineMarkdown(td, cells[colIdx] || "");
            tr.appendChild(td);
          }
          tbody.appendChild(tr);
          i++;
        }
        tbl.appendChild(tbody);
        wrap.appendChild(tbl);
        container.appendChild(wrap);
        continue;
      }

      // 6. Blockquote (> ...)
      if (/^\s*>\s?/.test(line)) {
        flushLists(0);
        const quoteLines = [];
        while (i < lines.length && /^\s*>\s?/.test(lines[i])) {
          quoteLines.push(lines[i].replace(/^\s*>\s?/, ""));
          i++;
        }
        const bq = el("blockquote", "md-quote");
        const inner = renderMarkdownBlockElement(quoteLines.join("\n"));
        while (inner.firstChild) bq.appendChild(inner.firstChild);
        container.appendChild(bq);
        continue;
      }

      // 7. Nested Bullet / Ordered / Task List
      const listMatch = /^(\s*)([-*+]|\d+\.)\s+(.*)$/.exec(line);
      if (listMatch) {
        const rawIndent = listMatch[1].replace(/\t/g, "  ").length;
        const marker = listMatch[2];
        const tag = marker.endsWith(".") ? "ol" : "ul";
        let itemText = listMatch[3];

        // Pop deeper lists
        while (listStack.length > 0 && rawIndent < listStack[listStack.length - 1].indent) {
          listStack.pop();
        }
        // Replace sibling list if type mismatches at same indent
        if (
          listStack.length > 0 &&
          rawIndent === listStack[listStack.length - 1].indent &&
          listStack[listStack.length - 1].tag !== tag
        ) {
          listStack.pop();
        }
        // Push new list if needed
        if (listStack.length === 0 || rawIndent > listStack[listStack.length - 1].indent) {
          const newList = el(tag);
          if (listStack.length === 0) {
            container.appendChild(newList);
          } else {
            const parentLi = listStack[listStack.length - 1].lastLi;
            if (parentLi) parentLi.appendChild(newList);
            else container.appendChild(newList);
          }
          listStack.push({ indent: rawIndent, tag, listEl: newList, lastLi: null });
        }

        const cur = listStack[listStack.length - 1];
        const li = el("li");
        const taskMatch = /^\[([ xX])\]\s+(.*)$/.exec(itemText);
        if (taskMatch) {
          const cb = el("input", "md-task-box");
          cb.type = "checkbox";
          cb.checked = taskMatch[1].toLowerCase() === "x";
          cb.disabled = true;
          li.appendChild(cb);
          itemText = taskMatch[2];
        }
        appendInlineMarkdown(li, itemText);
        cur.listEl.appendChild(li);
        cur.lastLi = li;
        i++;
        continue;
      }

      // 8. Paragraph (group contiguous plain lines)
      flushLists(0);
      const paraLines = [line];
      i++;
      while (i < lines.length) {
        const nextLine = lines[i];
        const nextTrim = nextLine.trim();
        if (
          !nextTrim ||
          /^\s*(```+|~~~+)/.test(nextLine) ||
          /^(#{1,6})\s+/.test(nextTrim) ||
          /^\s*([-*_])(\s*\1){2,}\s*$/.test(nextLine) ||
          /^\s*>\s?/.test(nextLine) ||
          /^(\s*)([-*+]|\d+\.)\s+/.test(nextLine) ||
          (nextTrim.includes("|") && i + 1 < lines.length && isTableDelimiterLine(lines[i + 1]))
        ) {
          break;
        }
        paraLines.push(nextLine);
        i++;
      }
      const p = el("p");
      appendInlineMarkdown(p, paraLines.join(" "));
      container.appendChild(p);
    }
    flushLists(0);
    return container;
  }

  function renderSafeMarkdown(text) {
    return renderMarkdownBlockElement(text);
  }

  // Shared XTwinUI Namespace: mountMarkdownPreview + mountCodeEditor + EditorPool
  const editorInstances = new Map(); // slotKey -> instance
  const XTwinUI = {
    mountMarkdownPreview(hostEl, text, opts = {}) {
      if (!hostEl) return null;
      clearEl(hostEl);
      const box = el("div", opts.fill ? "md-preview-box md-preview-box-fill" : "md-preview-box");
      if (opts.showHeader) {
        const bar = el("div", "md-preview-bar");
        bar.appendChild(el("span", "mono", opts.headerLabel || "Markdown"));
        if (navigator.clipboard) {
          const cpBtn = el("button", "btn btn-ghost btn-xs", t("btn_copy"));
          cpBtn.type = "button";
          cpBtn.onclick = async () => {
            try {
              await navigator.clipboard.writeText(String(text || ""));
              showToast(t("copied"), "ok");
            } catch (_) {
              // Clipboard denied.
            }
          };
          bar.appendChild(cpBtn);
        }
        box.appendChild(bar);
      }
      box.appendChild(renderMarkdownBlockElement(text));
      hostEl.appendChild(box);
      return box;
    },

    EditorPool: {
      release(slotKey) {
        const inst = editorInstances.get(slotKey);
        if (!inst) return;
        inst.destroy();
        editorInstances.delete(slotKey);
      },
      suspendExcept(activeKeys) {
        const keep = new Set(activeKeys || []);
        editorInstances.forEach((inst, key) => {
          if (!keep.has(key)) {
            inst.suspend();
          } else {
            inst.resume();
          }
        });
      },
      evictOldest(exceptKey) {
        let oldestKey = null;
        let oldestAt = Infinity;
        editorInstances.forEach((inst, key) => {
          if (key === exceptKey) return;
          const active = document.activeElement === inst.textarea;
          if (active) return;
          if (inst.lastUsedAt < oldestAt) {
            oldestAt = inst.lastUsedAt;
            oldestKey = key;
          }
        });
        if (oldestKey) {
          this.release(oldestKey);
        }
      },
    },

    mountCodeEditor(hostEl, opts = {}) {
      if (!hostEl) return null;
      const slotKey = String(opts.slotKey || "default");
      let inst = editorInstances.get(slotKey);
      if (inst && inst.destroyed) {
        editorInstances.delete(slotKey);
        inst = null;
      }

      if (!inst) {
        if (editorInstances.size >= MAX_LIVE_EDITORS) {
          XTwinUI.EditorPool.evictOldest(slotKey);
        }
        inst = createPooledEditorInstance(slotKey, opts);
        editorInstances.set(slotKey, inst);
      } else {
        inst.configure(opts);
      }

      inst.lastUsedAt = Date.now();
      if (inst.root.parentNode !== hostEl) {
        clearEl(hostEl);
        hostEl.appendChild(inst.root);
      }
      inst.resume();
      return inst;
    },
  };

  function createPooledEditorInstance(slotKey, initialOpts) {
    let opts = Object.assign({
      lang: "markdown",
      value: "",
      placeholder: "",
      compact: false,
      fill: false,
      showStatusBar: true,
      wrap: true,
      indentOnTab: true,
      submitOnEnter: false,
      isDraft: false,
      onChange: null,
      onSubmit: null,
    }, initialOpts || {});

    const root = el("div", "xce-editor");
    const body = el("div", "xce-body");
    const gutter = el("div", "xce-gutter");
    const stage = el("div", "xce-stage");
    const highlight = el("div", "xce-highlight");
    const textarea = el("textarea", "xce-textarea");
    textarea.spellcheck = false;
    textarea.autocomplete = "off";
    textarea.dataset.slotKey = slotKey;

    stage.appendChild(highlight);
    stage.appendChild(textarea);
    body.appendChild(gutter);
    body.appendChild(stage);
    root.appendChild(body);

    const statusBar = el("div", "xce-statusbar");
    const posSpan = el("span", "", "Ln 1, Col 1");
    const metaRight = el("div", "row-gap");
    const linesSpan = el("span", "", "");
    const langSpan = el("span", "", String(opts.lang || "markdown"));
    const wrapBtn = el("button", "xce-status-btn", t("editor_wrap"));
    wrapBtn.type = "button";
    metaRight.appendChild(linesSpan);
    metaRight.appendChild(langSpan);
    metaRight.appendChild(wrapBtn);
    statusBar.appendChild(posSpan);
    statusBar.appendChild(metaRight);
    root.appendChild(statusBar);

    let suspended = false;
    let rafRenderPending = false;
    let rafScrollPending = false;
    let lastRenderedText = null;
    let lastRenderedLang = null;
    let lastActiveLine = -1;

    const applyClasses = () => {
      let cls = "xce-editor";
      if (opts.fill) cls += " xce-editor-fill";
      if (opts.compact) cls += " xce-editor-compact";
      cls += opts.wrap ? " xce-wrap" : " xce-nowrap";
      root.className = cls;
      statusBar.classList.toggle("hidden", opts.showStatusBar === false);
      wrapBtn.textContent = opts.wrap ? t("editor_wrap") : t("editor_nowrap");
      langSpan.textContent = String(opts.lang || "markdown");
      textarea.placeholder = opts.placeholder || "";
      textarea.dataset.draftSlot = opts.isDraft ? "true" : "false";
    };

    const getCursorInfo = () => {
      const val = textarea.value || "";
      const pos = typeof textarea.selectionStart === "number" ? textarea.selectionStart : 0;
      const before = val.slice(0, pos);
      const linesBefore = before.split("\n");
      const ln = linesBefore.length;
      const col = linesBefore[linesBefore.length - 1].length + 1;
      return { ln, col };
    };

    const syncScroll = () => {
      if (rafScrollPending) return;
      rafScrollPending = true;
      requestAnimationFrame(() => {
        rafScrollPending = false;
        gutter.scrollTop = textarea.scrollTop;
        highlight.scrollTop = textarea.scrollTop;
        highlight.scrollLeft = textarea.scrollLeft;
      });
    };

    const renderView = (force = false) => {
      if (suspended) return;
      const val = textarea.value || "";
      const lines = val.split("\n");
      const { ln, col } = getCursorInfo();
      posSpan.textContent = t("editor_ln_col", { ln, col });

      const tooLarge = val.length > MAX_HIGHLIGHT_CHARS || lines.length > MAX_HIGHLIGHT_LINES;
      if (tooLarge) {
        textarea.classList.add("xce-plain-fallback");
        clearEl(highlight);
        clearEl(gutter);
        const cap = Math.min(lines.length, 300);
        for (let i = 1; i <= cap; i++) gutter.appendChild(el("div", "xce-ln", i));
        linesSpan.textContent = `${t("editor_lines", { n: lines.length })} · ${t("editor_plain_mode")}`;
        lastRenderedText = val;
        lastActiveLine = ln;
        return;
      }

      textarea.classList.remove("xce-plain-fallback");
      linesSpan.textContent = t("editor_lines", { n: lines.length });

      if (force || lastRenderedText !== val || lastRenderedLang !== opts.lang) {
        const fragHL = document.createDocumentFragment();
        const fragGutter = document.createDocumentFragment();
        const pState = { inFence: false, fenceLang: "" };
        for (let i = 0; i < lines.length; i++) {
          const lineNo = i + 1;
          const gNode = el("div", lineNo === ln ? "xce-ln xce-ln-active" : "xce-ln", lineNo);
          fragGutter.appendChild(gNode);
          const hlLine = el("div", lineNo === ln ? "xce-hl-line xce-hl-line-active" : "xce-hl-line");
          appendTokens(hlLine, tokenizeLine(lines[i], opts.lang, pState));
          fragHL.appendChild(hlLine);
        }
        clearEl(gutter);
        gutter.appendChild(fragGutter);
        clearEl(highlight);
        highlight.appendChild(fragHL);
        lastRenderedText = val;
        lastRenderedLang = opts.lang;
        lastActiveLine = ln;
      } else if (lastActiveLine !== ln) {
        const prevG = gutter.children[lastActiveLine - 1];
        if (prevG) prevG.classList.remove("xce-ln-active");
        const nextG = gutter.children[ln - 1];
        if (nextG) nextG.classList.add("xce-ln-active");
        const prevH = highlight.children[lastActiveLine - 1];
        if (prevH) prevH.classList.remove("xce-hl-line-active");
        const nextH = highlight.children[ln - 1];
        if (nextH) nextH.classList.add("xce-hl-line-active");
        lastActiveLine = ln;
      }
      syncScroll();
    };

    const scheduleRender = () => {
      if (rafRenderPending || suspended) return;
      rafRenderPending = true;
      requestAnimationFrame(() => {
        rafRenderPending = false;
        renderView(false);
      });
    };

    wrapBtn.onclick = () => {
      opts.wrap = !opts.wrap;
      applyClasses();
      syncScroll();
    };

    textarea.addEventListener("input", () => {
      instance.lastUsedAt = Date.now();
      scheduleRender();
      if (typeof opts.onChange === "function") opts.onChange(textarea.value);
    });
    textarea.addEventListener("scroll", syncScroll);
    textarea.addEventListener("click", scheduleRender);
    textarea.addEventListener("keyup", scheduleRender);
    textarea.addEventListener("keydown", (ev) => {
      if (ev.key === "Enter" && !ev.shiftKey && opts.submitOnEnter) {
        ev.preventDefault();
        if (typeof opts.onSubmit === "function") opts.onSubmit(textarea.value);
        return;
      }
      if (ev.key === "Tab" && opts.indentOnTab !== false) {
        ev.preventDefault();
        const start = textarea.selectionStart;
        const end = textarea.selectionEnd;
        const val = textarea.value;
        if (!ev.shiftKey) {
          textarea.value = val.slice(0, start) + "  " + val.slice(end);
          textarea.selectionStart = textarea.selectionEnd = start + 2;
        } else {
          const lineStart = val.lastIndexOf("\n", start - 1) + 1;
          if (val.startsWith("  ", lineStart)) {
            textarea.value = val.slice(0, lineStart) + val.slice(lineStart + 2);
            const nextPos = Math.max(lineStart, start - 2);
            textarea.selectionStart = textarea.selectionEnd = nextPos;
          }
        }
        scheduleRender();
        if (typeof opts.onChange === "function") opts.onChange(textarea.value);
      }
    });

    const instance = {
      root,
      textarea,
      lastUsedAt: Date.now(),
      destroyed: false,
      configure(nextOpts) {
        const nextVal = nextOpts && nextOpts.value !== undefined ? String(nextOpts.value) : null;
        opts = Object.assign(opts, nextOpts || {});
        applyClasses();
        if (nextVal !== null && textarea.value !== nextVal && document.activeElement !== textarea) {
          textarea.value = nextVal;
          renderView(true);
        } else {
          renderView(false);
        }
      },
      getValue() {
        return textarea.value || "";
      },
      setValue(v) {
        const s = String(v || "");
        if (textarea.value !== s) {
          textarea.value = s;
          renderView(true);
          if (typeof opts.onChange === "function") opts.onChange(s);
        }
      },
      focus() {
        textarea.focus();
      },
      suspend() {
        if (suspended) return;
        suspended = true;
        clearEl(highlight);
        clearEl(gutter);
        lastRenderedText = null;
      },
      resume() {
        if (!suspended) {
          if (lastRenderedText === null) renderView(true);
          return;
        }
        suspended = false;
        renderView(true);
      },
      destroy() {
        this.destroyed = true;
        this.suspend();
        if (root.parentNode) root.parentNode.removeChild(root);
      },
    };

    applyClasses();
    textarea.value = String(opts.value || "");
    renderView(true);
    return instance;
  }

  function renderPager(containerEl, opts) {
    clearEl(containerEl);
    const total = Number(opts.total || 0);
    const pageSize = Number(opts.pageSize || 20);
    const pageCount = Math.max(1, Math.ceil(total / pageSize));
    const page = Math.min(Math.max(1, Number(opts.page || 1)), pageCount);
    if (total === 0) return;

    const from = (page - 1) * pageSize + 1;
    const to = Math.min(total, page * pageSize);
    const wrap = el("div", "pager");
    wrap.appendChild(
      el("span", "", t("pager_summary", { from, to, total, plus: opts.truncated ? "+" : "" }))
    );

    const controls = el("div", "pager-controls");
    const sizeOptions = opts.pageSizeOptions || [12, 25, 50];
    const sizeSel = el("select", "select select-sm");
    sizeOptions.forEach((n) => {
      const o = el("option", "", `${t("pager_per_page")} ${n}`);
      o.value = String(n);
      if (n === pageSize) o.selected = true;
      sizeSel.appendChild(o);
    });
    sizeSel.onchange = () => opts.onPageSizeChange(Number(sizeSel.value));
    controls.appendChild(sizeSel);

    const prevBtn = el("button", "btn btn-ghost btn-xs", t("pager_prev"));
    prevBtn.type = "button";
    prevBtn.disabled = page <= 1;
    prevBtn.onclick = () => opts.onPageChange(page - 1);
    controls.appendChild(prevBtn);

    controls.appendChild(el("span", "mono", `${page} / ${pageCount}`));

    const nextBtn = el("button", "btn btn-ghost btn-xs", t("pager_next"));
    nextBtn.type = "button";
    nextBtn.disabled = page >= pageCount;
    nextBtn.onclick = () => opts.onPageChange(page + 1);
    controls.appendChild(nextBtn);

    wrap.appendChild(controls);
    containerEl.appendChild(wrap);
  }

  function openConfirmModal(title, message, onConfirm) {
    $("confirm-title").textContent = title || t("confirm_default_title");
    $("confirm-message").textContent = message || "";
    confirmCallback = onConfirm;
    $("confirm-modal").classList.remove("hidden");
    $("confirm-ok").focus();
  }

  function closeConfirmModal() {
    confirmCallback = null;
    $("confirm-modal").classList.add("hidden");
  }

  function parseApprovalPayload(apr) {
    const out = { externalId: "", sourceUrl: "", question: "", draftReply: null, options: [] };
    if (!apr || !apr.payload_json) return out;
    try {
      const parsed = JSON.parse(apr.payload_json);
      if (!parsed || typeof parsed !== "object") return out;
      if (parsed.metadata && parsed.metadata.external_id) {
        out.externalId = String(parsed.metadata.external_id);
      }
      if (parsed.source_url && isSafeDeepLink(parsed.source_url)) {
        out.sourceUrl = String(parsed.source_url).trim();
      }
      if (parsed.question) {
        out.question = String(parsed.question);
      }
      if (typeof parsed.draft_reply === "string") {
        out.draftReply = parsed.draft_reply;
      }
      if (Array.isArray(parsed.options)) {
        out.options = parsed.options.map((v) => String(v));
      }
    } catch (_) {
      // Ignore malformed payload_json.
    }
    return out;
  }

  function isActivelyEditingDraft() {
    const active = document.activeElement;
    return !!(
      active &&
      ((active.classList && active.classList.contains("draft-editor")) ||
        (active.dataset && active.dataset.draftSlot === "true"))
    );
  }

  function updateSSEBadge(stateName, label) {
    const pill = $("sse-status-pill");
    if (!pill) return;
    pill.textContent = label || `SSE: ${stateName}`;
    pill.className = stateName === "live" ? "pill pill-ok" : stateName === "connecting" ? "pill pill-warn" : "pill";
  }

  function recordSSEEvent(rawData) {
    let parsed = null;
    try {
      parsed = JSON.parse(rawData);
    } catch (_) {
      parsed = { event: "xtwin_change", target: String(rawData || "").trim() };
    }
    const ts = formatLocalTime(parsed.timestamp || new Date().toISOString());
    const summary = `${ts} · ${parsed.event || "change"} · ${parsed.target || "-"} (${parsed.actor || "system"})`;
    sseRecentEvents.unshift(summary);
    if (sseRecentEvents.length > 20) sseRecentEvents.length = 20;
    const lastEl = $("sse-last-event");
    if (lastEl) lastEl.textContent = summary;
    const logEl = $("sse-events-log");
    if (logEl) {
      clearEl(logEl);
      sseRecentEvents.forEach((line) => logEl.appendChild(el("div", "mono muted small", line)));
    }
  }

  function inspectWhy(ref) {
    const target = String(ref || "").trim();
    if (!target) return;
    $("why-ref-input").value = target;
    switchTab("why");
    runWhyLookup(target).catch((e) => showError(e.message));
  }

  function updateHealthyFold(totalAttention) {
    const pill = $("healthy-state-pill");
    const textEl = $("healthy-summary-text");
    const ov = latestOverview || {};
    const agents = Array.isArray(ov.agents) ? ov.agents.length : 0;
    const mode = (ov.gate && ov.gate.mode) || "AUTO";
    const execType = ov.executor_type || "echo";
    const paused = !!(ov.gate && ov.gate.paused);
    const sseLabel = realtimeEnabled ? "SSE: live" : "SSE: stand-by";
    if (totalAttention > 0) {
      pill.textContent = `${totalAttention} attention`;
      pill.className = "pill pill-warn";
    } else if (paused) {
      pill.textContent = "paused";
      pill.className = "pill pill-warn";
    } else {
      pill.textContent = "healthy";
      pill.className = "pill pill-ok";
    }
    textEl.textContent = `Gate=${mode} · Executor=${execType} · Agents=${agents} · Budget=${latestBudgetText} · ${sseLabel}`;
  }

  async function loadHostWorkspaces() {
    const switcher = $("peer-switcher");
    const sel = $("peer-select");
    if (!switcher || !sel) return;
    try {
      const data = await api("/api/v1/host/workspaces");
      if (!data.enabled || !Array.isArray(data.workspaces)) {
        switcher.classList.add("hidden");
        return;
      }
      const navigable = data.workspaces.filter((w) => w.web_url);
      if (navigable.length < 2) {
        switcher.classList.add("hidden");
        return;
      }
      clearEl(sel);
      let currentUrl = "";
      navigable.forEach((w) => {
        const dot = w.healthz_ok ? "●" : (w.running ? "◐" : "○");
        const label = `${dot} ${w.alias || w.name}${w.web_addr ? ` (${w.web_addr})` : ""}`;
        const opt = el("option", "", label);
        opt.value = w.web_url;
        if (w.current) {
          opt.selected = true;
          currentUrl = w.web_url;
        }
        sel.appendChild(opt);
      });
      sel.dataset.currentUrl = currentUrl;
      switcher.classList.remove("hidden");
    } catch (_) {
      switcher.classList.add("hidden");
    }
  }

  async function loadOverview() {
    const data = await api("/api/overview");
    latestOverview = data;
    $("ws-name").textContent = data.workspace || "-";
    $("meta-preset").textContent = data.preset || "-";
    $("meta-version").textContent = (data.version && data.version.version) || "dev";

    const execSel = $("executor-select");
    const availExecs = Array.isArray(data.available_executors) && data.available_executors.length
      ? data.available_executors
      : [data.executor_type || "echo"];
    clearEl(execSel);
    availExecs.forEach((name) => {
      const opt = el("option", "", name);
      opt.value = name;
      execSel.appendChild(opt);
    });
    if (data.executor_type) execSel.value = data.executor_type;

    const chList = Array.isArray(data.channels) && data.channels.length ? data.channels.join(", ") : "web-only";
    $("top-channels-text").textContent = chList;

    if (data.gate) {
      $("gate-select").value = data.gate.mode || "AUTO";
      currentPaused = !!data.gate.paused;
      $("btn-pause").textContent = currentPaused ? t("resume") : t("pause");
      $("btn-pause").className = currentPaused ? "btn btn-ok btn-sm" : "btn btn-secondary btn-sm";
    }

    const agents = Array.isArray(data.agents) ? data.agents : [];
    $("kpi-agents").textContent = String(agents.length);
    $("kpi-pending").textContent = String(data.pending_approvals || 0);
    $("kpi-plugins").textContent = `${data.plugin_count || 0} / ${data.mcp_count || 0}`;

    const badge = $("nav-pending-badge");
    if (data.pending_approvals > 0) {
      badge.textContent = String(data.pending_approvals);
      badge.classList.remove("hidden");
    } else {
      badge.classList.add("hidden");
    }

    defaultPluginsDir = data.plugins_dir || "";
    if (data.realtime_events) {
      realtimeEnabled = true;
      ensureRealtimeStream();
    } else {
      realtimeEnabled = false;
      closeRealtimeStream();
      updateSSEBadge("stand-by", "SSE: stand-by");
    }
    if (!$("sec-path").value && defaultPluginsDir) {
      $("sec-path").placeholder = defaultPluginsDir;
    }

    const secChips = $("sec-chips");
    clearEl(secChips);
    const quickTargets = [];
    if (data.plugins_dir) quickTargets.push({ label: "plugins/", path: data.plugins_dir });
    if (data.agents_dir) quickTargets.push({ label: "agents/ (SOUL & MEMORY)", path: data.agents_dir });
    if (data.workspace_root) quickTargets.push({ label: "workspace", path: data.workspace_root });
    quickTargets.forEach((item) => {
      const b = el("button", "chip", item.label);
      b.type = "button";
      b.onclick = () => {
        $("sec-path").value = item.path;
        $("sec-form").requestSubmit();
      };
      secChips.appendChild(b);
    });

    const chips = $("route-chips");
    clearEl(chips);
    ["/status", "/help", "/remember "].forEach((cmd) => {
      const b = el("button", "chip", cmd.trim());
      b.type = "button";
      b.onclick = () => {
        const ce = mountChatComposer();
        if (ce) {
          ce.setValue(cmd);
          ce.focus();
        }
      };
      chips.appendChild(b);
    });
    agents.forEach((a) => {
      if (!a.route_prefix) return;
      const b = el("button", "chip", `${a.route_prefix} (${a.name})`);
      b.type = "button";
      b.onclick = () => {
        const ce = mountChatComposer();
        if (ce) {
          ce.setValue(a.route_prefix + " ");
          ce.focus();
        }
      };
      chips.appendChild(b);
    });

    const sampleChips = $("route-sample-chips");
    if (sampleChips) {
      clearEl(sampleChips);
      const samples = [
        { label: "pure ack", channel: "feishu", chat_type: "group", text: "收到谢谢" },
        { label: "group /status", channel: "feishu", chat_type: "group", text: "/status" },
      ];
      if (agents.length > 0 && agents[0].route_prefix) {
        samples.unshift({
          label: `group ${agents[0].route_prefix}`,
          channel: "feishu",
          chat_type: "group",
          text: `${agents[0].route_prefix} check service health`,
        });
      }
      samples.forEach((sm) => {
        const b = el("button", "chip", sm.label);
        b.type = "button";
        b.onclick = () => {
          $("route-channel").value = sm.channel;
          $("route-chat-type").value = sm.chat_type;
          $("route-text").value = sm.text;
          $("route-dryrun-form").requestSubmit();
        };
        sampleChips.appendChild(b);
      });
    }
    updateHealthyFold(Number($("inbox-total-pill").textContent || 0));
  }

  // Unified Approval Detail Renderer (shared by Inbox & Approvals)
  function renderApprovalDetailCard(apr, attentionMeta, slotKey = "inbox-draft") {
    const card = el("div", "detail-card");
    const payload = parseApprovalPayload(apr);
    const att = attentionMeta || {};
    const options = (att.options && att.options.length) ? att.options : payload.options;

    const head = el("div", "detail-head");
    const headLeft = el("div", "row-gap");
    headLeft.appendChild(el("span", "pill pill-accent", apr.kind || "approval"));
    headLeft.appendChild(el("span", "mono", apr.id));
    headLeft.appendChild(el("span", pillClass(apr.status), apr.status || "-"));
    if (payload.externalId) headLeft.appendChild(el("span", "pill pill-accent", payload.externalId));
    head.appendChild(headLeft);

    const headRight = el("div", "row-gap");
    if (payload.sourceUrl) {
      const srcLink = el("a", "btn btn-ghost btn-xs", t("open_source"));
      srcLink.href = payload.sourceUrl;
      srcLink.target = "_blank";
      srcLink.rel = "noopener noreferrer";
      headRight.appendChild(srcLink);
    }
    const whyBtn = el("button", "btn btn-ghost btn-xs", t("why_btn"));
    whyBtn.type = "button";
    whyBtn.onclick = () => inspectWhy(apr.id);
    headRight.appendChild(whyBtn);
    head.appendChild(headRight);
    card.appendChild(head);

    card.appendChild(el("div", "detail-title", apr.subject || att.question || "(no subject)"));

    const meta = el("div", "detail-meta-bar");
    if (apr.target_agent) {
      const agentPill = el("span", "pill", shortAgentLabel(apr.target_agent));
      agentPill.title = apr.target_agent;
      meta.appendChild(agentPill);
    }
    if (apr.channel) meta.appendChild(el("span", "pill", apr.channel));
    if (apr.created_at) meta.appendChild(el("span", "mono", formatLocalTime(apr.created_at)));
    if (apr.decided_by) meta.appendChild(el("span", "mono", `by ${apr.decided_by}`));
    card.appendChild(meta);

    if (payload.question && payload.question !== apr.subject) {
      card.appendChild(el("div", "attention-question", payload.question));
    }

    // Draft Reply Section (shared XTwinUI Markdown Preview + Pooled VS Code Editor)
    const hasDraft = payload.draftReply !== null;
    if (hasDraft) {
      const origDraft = payload.draftReply;
      const currentDraft = draftEdits.has(apr.id) ? draftEdits.get(apr.id) : origDraft;
      const dirty = currentDraft !== origDraft;
      const inEdit = apr.status === "pending" && draftEditMode.has(apr.id);

      const toolbar = el("div", "draft-toolbar");
      const leftTool = el("div", "row-gap");
      leftTool.appendChild(el("span", "card-title", t("draft_title")));
      const charsPill = el("span", "pill", t("draft_chars", { n: currentDraft.length }));
      leftTool.appendChild(charsPill);
      const dirtyPill = el("span", dirty ? "pill pill-warn" : "pill pill-warn hidden", t("draft_unsaved"));
      leftTool.appendChild(dirtyPill);
      toolbar.appendChild(leftTool);

      const rightTool = el("div", "row-gap");
      if (dirty && apr.status === "pending") {
        const resetBtn = el("button", "btn btn-ghost btn-xs", t("draft_reset"));
        resetBtn.type = "button";
        resetBtn.onclick = () => {
          draftEdits.delete(apr.id);
          renderInboxView();
          renderApprovalsView();
        };
        rightTool.appendChild(resetBtn);
      }
      if (apr.status === "pending") {
        const seg = el("div", "segmented");
        const prevBtn = el("button", inEdit ? "" : "active", t("draft_preview"));
        prevBtn.type = "button";
        prevBtn.onclick = () => {
          draftEditMode.delete(apr.id);
          XTwinUI.EditorPool.release(slotKey);
          renderInboxView();
          renderApprovalsView();
        };
        const editBtn = el("button", inEdit ? "active" : "", t("draft_edit"));
        editBtn.type = "button";
        editBtn.onclick = () => {
          draftEditMode.add(apr.id);
          renderInboxView();
          renderApprovalsView();
        };
        seg.appendChild(prevBtn);
        seg.appendChild(editBtn);
        rightTool.appendChild(seg);
      }
      toolbar.appendChild(rightTool);
      card.appendChild(toolbar);

      const bodySlot = el("div", "detail-body");
      if (inEdit) {
        const editorInst = XTwinUI.mountCodeEditor(bodySlot, {
          slotKey,
          lang: "markdown",
          value: currentDraft,
          fill: true,
          compact: false,
          showStatusBar: true,
          wrap: true,
          indentOnTab: true,
          submitOnEnter: false,
          isDraft: true,
          onChange: (nextVal) => {
            draftEdits.set(apr.id, nextVal);
            charsPill.textContent = t("draft_chars", { n: nextVal.length });
            dirtyPill.classList.toggle("hidden", nextVal === origDraft);
          },
        });
        if (editorInst && editorInst.getValue() !== currentDraft) {
          editorInst.setValue(currentDraft);
        }
      } else {
        XTwinUI.EditorPool.release(slotKey);
        XTwinUI.mountMarkdownPreview(bodySlot, currentDraft, { fill: true, showHeader: false });
      }
      card.appendChild(bodySlot);
    } else {
      XTwinUI.EditorPool.release(slotKey);
      if (att.detail && att.detail !== apr.subject) {
        const bodySlot = el("div", "detail-body");
        bodySlot.appendChild(el("div", "attention-detail", att.detail));
        card.appendChild(bodySlot);
      }
    }

    // Options selector (if provided) on its own clean row
    let optionSelect = null;
    if (options.length > 0 && apr.status === "pending") {
      const optRow = el("div", "detail-option-row");
      optRow.appendChild(el("span", "muted small", t("option_label")));
      optionSelect = el("select", "select select-sm");
      options.forEach((opt) => {
        const o = el("option", "", opt);
        o.value = opt;
        optionSelect.appendChild(o);
      });
      const savedOpt = selectedOptionsMap.get(apr.id) || att.default || "";
      if (savedOpt && options.includes(savedOpt)) optionSelect.value = savedOpt;
      optionSelect.onchange = () => selectedOptionsMap.set(apr.id, optionSelect.value);
      optRow.appendChild(optionSelect);
      card.appendChild(optRow);
    }

    if (apr.status === "pending") {
      const footer = el("div", "detail-actions");
      const btns = el("div", "row-gap");
      const specs = apr.kind === "draft_reply"
        ? [
            { act: "send_draft_reply", label: t("act_send_reply"), cls: "btn btn-ok btn-sm", confirm: false },
            { act: "convert_draft_to_task", label: t("act_convert_task"), cls: "btn btn-secondary btn-sm", confirm: false },
            { act: "ignore_draft", label: t("act_ignore"), cls: "btn btn-danger btn-sm", confirm: true },
          ]
        : [
            { act: "approve", label: t("act_approve"), cls: "btn btn-ok btn-sm", confirm: false },
            { act: "defer", label: t("act_defer"), cls: "btn btn-secondary btn-sm", confirm: false },
            { act: "reject", label: t("act_reject"), cls: "btn btn-danger btn-sm", confirm: true },
          ];

      const execDecide = async (spec, btn) => {
        btn.disabled = true;
        try {
          showError("");
          const body = { action: spec.act };
          const editedVal = draftEdits.get(apr.id);
          if (spec.act === "send_draft_reply" && hasDraft && editedVal !== undefined && editedVal !== payload.draftReply) {
            body.edited_draft_reply = editedVal;
          }
          if (optionSelect && optionSelect.value) {
            body.selected_option = optionSelect.value;
          }
          await api(`/api/approvals/${encodeURIComponent(apr.id)}/decide`, {
            method: "POST",
            body: JSON.stringify(body),
          });
          draftEdits.delete(apr.id);
          draftEditMode.delete(apr.id);
          selectedOptionsMap.delete(apr.id);
          state.inbox.bulkSelected.delete(apr.id);
          state.approvals.bulkSelected.delete(apr.id);
          showToast(`${apr.id} · ${spec.label}`, "ok");
          await refreshAll();
        } catch (e) {
          btn.disabled = false;
          showError(e.message);
        }
      };

      specs.forEach((spec) => {
        const btn = el("button", spec.cls, spec.label);
        btn.type = "button";
        btn.onclick = () => {
          if (spec.confirm) {
            openConfirmModal(
              t("confirm_reject_title"),
              t("confirm_reject_msg", { id: apr.id, action: spec.label }),
              () => execDecide(spec, btn)
            );
          } else {
            execDecide(spec, btn);
          }
        };
        btns.appendChild(btn);
      });
      footer.appendChild(btns);

      if (att.action_url && isSafeDeepLink(att.action_url)) {
        const link = el("a", "btn btn-ghost btn-sm", t("confirm_url"));
        link.href = att.action_url;
        link.target = "_blank";
        link.rel = "noopener noreferrer";
        footer.appendChild(link);
      }
      card.appendChild(footer);
    }
    return card;
  }

  function renderNonApprovalDetailCard(item) {
    const att = item.attention || {};
    const card = el("div", "detail-card");
    const head = el("div", "detail-head");
    const left = el("div", "row-gap");
    left.appendChild(el("span", "pill pill-accent", String(item.category || "item").toUpperCase()));
    left.appendChild(el("span", "mono", item.id));
    left.appendChild(el("span", pillClass(item.status), item.status || "-"));
    head.appendChild(left);

    if (item.why_ref) {
      const whyBtn = el("button", "btn btn-ghost btn-xs", t("why_btn"));
      whyBtn.type = "button";
      whyBtn.onclick = () => inspectWhy(item.why_ref);
      head.appendChild(whyBtn);
    }
    card.appendChild(head);

    card.appendChild(el("div", "detail-title", att.question || item.title || item.id));

    const meta = el("div", "detail-meta-bar");
    if (item.agent_name) meta.appendChild(el("span", "pill", shortAgentLabel(item.agent_name)));
    if (item.channel) meta.appendChild(el("span", "pill", item.channel));
    if (item.created_at) meta.appendChild(el("span", "mono", formatLocalTime(item.created_at)));
    card.appendChild(meta);

    if (att.detail) {
      const bodySlot = el("div", "detail-body");
      bodySlot.appendChild(el("div", "attention-detail", att.detail));
      card.appendChild(bodySlot);
    }

    if (item.category === "effect" && item.effect) {
      const footer = el("div", "detail-actions");
      const btn = el("button", "btn btn-secondary btn-sm", t("reconcile_btn"));
      btn.type = "button";
      btn.onclick = () => openReconcileModal(item.effect);
      footer.appendChild(btn);
      card.appendChild(footer);
    } else if (item.category === "deferred") {
      const footer = el("div", "detail-actions");
      const btns = el("div", "row-gap");
      const dryBtn = el("button", "btn btn-secondary btn-sm", t("dry_run"));
      dryBtn.type = "button";
      dryBtn.onclick = async () => {
        await runDeferredReplay(true);
        await loadAttentionInbox();
      };
      const repBtn = el("button", "btn btn-primary btn-sm", t("rel_replay_now"));
      repBtn.type = "button";
      repBtn.onclick = () => {
        openConfirmModal(t("confirm_replay_title"), t("confirm_replay_msg"), async () => {
          await runDeferredReplay(false);
          await loadAttentionInbox();
        });
      };
      btns.appendChild(dryBtn);
      btns.appendChild(repBtn);
      footer.appendChild(btns);
      card.appendChild(footer);
    }
    return card;
  }

  function filterMasterItems(items, query, checkCategory) {
    const q = String(query || "").trim().toLowerCase();
    return items.filter((item) => {
      if (checkCategory && item.category !== checkCategory) return false;
      if (!q) return true;
      const apr = item.approval || item;
      const payload = apr && apr.payload_json ? parseApprovalPayload(apr) : { externalId: "" };
      const hay = [
        item.id,
        item.title,
        item.subject,
        item.agent_name,
        item.target_agent,
        item.channel,
        item.kind,
        item.status,
        payload.externalId,
      ].join(" ").toLowerCase();
      return hay.includes(q);
    });
  }

  async function runBulkIgnore(ids, itemsLookup, onDone) {
    if (!ids.length) return;
    let okCount = 0;
    let failCount = 0;
    for (let i = 0; i < ids.length; i++) {
      const id = ids[i];
      const item = itemsLookup.get(id);
      const apr = item && (item.approval || item);
      const action = apr && apr.kind === "draft_reply" ? "ignore_draft" : "reject";
      try {
        await api(`/api/approvals/${encodeURIComponent(id)}/decide`, {
          method: "POST",
          body: JSON.stringify({ action }),
        });
        draftEdits.delete(id);
        draftEditMode.delete(id);
        selectedOptionsMap.delete(id);
        state.inbox.bulkSelected.delete(id);
        state.approvals.bulkSelected.delete(id);
        okCount++;
      } catch (_) {
        failCount++;
      }
    }
    showToast(t("toast_bulk_done", { ok: okCount, fail: failCount }), failCount > 0 ? "warn" : "ok");
    await onDone();
  }

  function renderInboxView() {
    const countsEl = $("inbox-counts");
    clearEl(countsEl);
    const counts = state.inbox.counts || {};
    const cats = [
      ["", t("cat_all"), Number($("inbox-total-pill").textContent || 0)],
      ["approval", t("cat_approvals"), counts.approvals || 0],
      ["effect", t("cat_effects"), counts.uncertain_effects || 0],
      ["deferred", t("cat_deferred"), counts.deferred || 0],
      ["task", t("cat_tasks"), counts.tasks || 0],
      ["scheduled_action", t("cat_scheduled"), counts.scheduled_failed || 0],
    ];
    cats.forEach(([catKey, label, val]) => {
      if (catKey !== "" && val <= 0 && state.inbox.category !== catKey) return;
      const chip = el("button", state.inbox.category === catKey ? "chip active" : "chip", `${label}: ${val}`);
      chip.type = "button";
      chip.onclick = () => {
        state.inbox.category = catKey;
        state.inbox.page = 1;
        renderInboxView();
      };
      countsEl.appendChild(chip);
    });

    const filtered = filterMasterItems(state.inbox.items, state.inbox.query, state.inbox.category);
    const total = filtered.length;
    const pageCount = Math.max(1, Math.ceil(total / state.inbox.pageSize));
    if (state.inbox.page > pageCount) state.inbox.page = pageCount;
    const start = (state.inbox.page - 1) * state.inbox.pageSize;
    const pageItems = filtered.slice(start, start + state.inbox.pageSize);

    // Maintain valid selection.
    if (!filtered.some((it) => it.id === state.inbox.selectedId)) {
      state.inbox.selectedId = pageItems.length ? pageItems[0].id : (filtered.length ? filtered[0].id : "");
    }

    const listEl = $("inbox-list");
    clearEl(listEl);
    if (!filtered.length) {
      listEl.appendChild(el("div", "subcard muted", state.inbox.items.length ? t("no_items") : t("inbox_all_clear")));
    } else {
      pageItems.forEach((item) => {
        const att = item.attention || {};
        const apr = item.approval || null;
        const payload = apr ? parseApprovalPayload(apr) : { externalId: "" };
        const high = att.urgency === "high" || item.priority === 1;
        let cls = "list-row";
        if (high) cls += " urgent";
        else cls += " warn-stripe";
        if (item.id === state.inbox.selectedId) cls += " selected";

        const row = el("div", cls);
        row.onclick = () => {
          state.inbox.selectedId = item.id;
          renderInboxView();
        };

        const top = el("div", "list-row-top");
        const leftTags = el("div", "row-gap");
        if (item.category === "approval" && apr && apr.status === "pending") {
          const cb = el("input", "list-row-check");
          cb.type = "checkbox";
          cb.checked = state.inbox.bulkSelected.has(item.id);
          cb.onclick = (ev) => ev.stopPropagation();
          cb.onchange = () => {
            if (cb.checked) state.inbox.bulkSelected.add(item.id);
            else state.inbox.bulkSelected.delete(item.id);
            updateInboxBulkBar(pageItems);
          };
          leftTags.appendChild(cb);
        }
        leftTags.appendChild(el("span", "pill pill-accent", String(item.category || "item").toUpperCase()));
        leftTags.appendChild(el("span", "mono small", item.id));
        if (payload.externalId) leftTags.appendChild(el("span", "pill", payload.externalId));
        top.appendChild(leftTags);
        top.appendChild(el("span", pillClass(item.status), item.status || "-"));
        row.appendChild(top);

        row.appendChild(el("div", "list-row-title", item.title || att.question || item.id));

        const meta = el("div", "list-row-meta");
        const metaLeft = el("div", "row-gap");
        if (item.agent_name) {
          const ag = el("span", "mono", shortAgentLabel(item.agent_name));
          ag.title = item.agent_name;
          metaLeft.appendChild(ag);
        }
        if (item.channel) metaLeft.appendChild(el("span", "", item.channel));
        meta.appendChild(metaLeft);
        meta.appendChild(el("span", "mono", formatLocalTime(item.created_at)));
        row.appendChild(meta);

        listEl.appendChild(row);
      });
    }

    updateInboxBulkBar(pageItems);

    renderPager($("inbox-pager"), {
      total,
      page: state.inbox.page,
      pageSize: state.inbox.pageSize,
      truncated: state.inbox.truncated,
      onPageChange: (p) => {
        state.inbox.page = p;
        renderInboxView();
      },
      onPageSizeChange: (sz) => {
        state.inbox.pageSize = sz;
        state.inbox.page = 1;
        renderInboxView();
      },
    });

    const detailEl = $("inbox-detail");
    if (isActivelyEditingDraft() && activeTab === "inbox") return;
    clearEl(detailEl);
    const selected = filtered.find((it) => it.id === state.inbox.selectedId);
    if (!selected) {
      XTwinUI.EditorPool.release("inbox-draft");
      detailEl.appendChild(el("div", "detail-empty", filtered.length ? t("select_item_hint") : t("inbox_all_clear")));
    } else if (selected.category === "approval" && selected.approval) {
      detailEl.appendChild(renderApprovalDetailCard(selected.approval, selected.attention, "inbox-draft"));
    } else {
      XTwinUI.EditorPool.release("inbox-draft");
      detailEl.appendChild(renderNonApprovalDetailCard(selected));
    }
  }

  function updateInboxBulkBar(pageItems) {
    const bulkBar = $("inbox-bulk-bar");
    const pendingPageIds = pageItems.filter((it) => it.category === "approval" && it.approval && it.approval.status === "pending").map((it) => it.id);
    if (!pendingPageIds.length && state.inbox.bulkSelected.size === 0) {
      bulkBar.classList.add("hidden");
      return;
    }
    bulkBar.classList.remove("hidden");
    const selAll = $("inbox-select-page");
    selAll.checked = pendingPageIds.length > 0 && pendingPageIds.every((id) => state.inbox.bulkSelected.has(id));
    selAll.onchange = () => {
      pendingPageIds.forEach((id) => {
        if (selAll.checked) state.inbox.bulkSelected.add(id);
        else state.inbox.bulkSelected.delete(id);
      });
      renderInboxView();
    };
    const count = state.inbox.bulkSelected.size;
    $("inbox-selected-count").textContent = count > 0 ? t("selected_count", { n: count }) : "";
    $("inbox-bulk-ignore").disabled = count === 0;
  }

  async function loadAttentionInbox() {
    const data = await api("/api/v1/attention?limit=200");
    state.inbox.items = Array.isArray(data.items) ? data.items : [];
    state.inbox.counts = data.counts || {};
    state.inbox.truncated = state.inbox.items.length >= Number(data.limit || 200);
    const total = Number(data.count || state.inbox.items.length || 0);

    $("inbox-total-pill").textContent = String(total);
    $("inbox-total-pill").className = total > 0 ? "pill pill-warn" : "pill pill-ok";
    const navBadge = $("nav-inbox-badge");
    if (total > 0) {
      navBadge.textContent = String(total);
      navBadge.classList.remove("hidden");
    } else {
      navBadge.classList.add("hidden");
    }

    renderInboxView();
    updateHealthyFold(total);
  }

  function renderApprovalsView() {
    const kindFilter = ($("approval-kind-filter") && $("approval-kind-filter").value) || "";
    const filtered = state.approvals.items.filter((apr) => {
      if (kindFilter && apr.kind !== kindFilter) return false;
      return true;
    });
    const matched = filterMasterItems(filtered, state.approvals.query, "");
    $("approvals-count-pill").textContent = String(matched.length);

    const total = matched.length;
    const pageCount = Math.max(1, Math.ceil(total / state.approvals.pageSize));
    if (state.approvals.page > pageCount) state.approvals.page = pageCount;
    const start = (state.approvals.page - 1) * state.approvals.pageSize;
    const pageItems = matched.slice(start, start + state.approvals.pageSize);

    if (!matched.some((apr) => apr.id === state.approvals.selectedId)) {
      state.approvals.selectedId = pageItems.length ? pageItems[0].id : (matched.length ? matched[0].id : "");
    }

    const listEl = $("approvals-list");
    clearEl(listEl);
    if (!matched.length) {
      listEl.appendChild(el("div", "subcard muted", t("no_items")));
    } else {
      pageItems.forEach((apr) => {
        const payload = parseApprovalPayload(apr);
        let cls = "list-row";
        if (apr.status === "pending") cls += " warn-stripe";
        if (apr.id === state.approvals.selectedId) cls += " selected";

        const row = el("div", cls);
        row.onclick = () => {
          state.approvals.selectedId = apr.id;
          renderApprovalsView();
        };

        const top = el("div", "list-row-top");
        const leftTags = el("div", "row-gap");
        if (apr.status === "pending") {
          const cb = el("input", "list-row-check");
          cb.type = "checkbox";
          cb.checked = state.approvals.bulkSelected.has(apr.id);
          cb.onclick = (ev) => ev.stopPropagation();
          cb.onchange = () => {
            if (cb.checked) state.approvals.bulkSelected.add(apr.id);
            else state.approvals.bulkSelected.delete(apr.id);
            updateApprovalsBulkBar(pageItems);
          };
          leftTags.appendChild(cb);
        }
        leftTags.appendChild(el("span", "pill pill-accent", apr.kind || "approval"));
        leftTags.appendChild(el("span", "mono small", apr.id));
        if (payload.externalId) leftTags.appendChild(el("span", "pill", payload.externalId));
        top.appendChild(leftTags);
        top.appendChild(el("span", pillClass(apr.status), apr.status || "-"));
        row.appendChild(top);

        row.appendChild(el("div", "list-row-title", apr.subject || "(no subject)"));

        const meta = el("div", "list-row-meta");
        const metaLeft = el("div", "row-gap");
        if (apr.target_agent) {
          const ag = el("span", "mono", shortAgentLabel(apr.target_agent));
          ag.title = apr.target_agent;
          metaLeft.appendChild(ag);
        }
        if (apr.channel) metaLeft.appendChild(el("span", "", apr.channel));
        meta.appendChild(metaLeft);
        meta.appendChild(el("span", "mono", formatLocalTime(apr.created_at)));
        row.appendChild(meta);

        listEl.appendChild(row);
      });
    }

    updateApprovalsBulkBar(pageItems);

    renderPager($("approvals-pager"), {
      total,
      page: state.approvals.page,
      pageSize: state.approvals.pageSize,
      truncated: state.approvals.truncated,
      onPageChange: (p) => {
        state.approvals.page = p;
        renderApprovalsView();
      },
      onPageSizeChange: (sz) => {
        state.approvals.pageSize = sz;
        state.approvals.page = 1;
        renderApprovalsView();
      },
    });

    const detailEl = $("approvals-detail");
    if (isActivelyEditingDraft() && activeTab === "approvals") return;
    clearEl(detailEl);
    const selected = matched.find((apr) => apr.id === state.approvals.selectedId);
    if (!selected) {
      XTwinUI.EditorPool.release("approvals-draft");
      detailEl.appendChild(el("div", "detail-empty", matched.length ? t("select_item_hint") : t("no_items")));
    } else {
      detailEl.appendChild(renderApprovalDetailCard(selected, null, "approvals-draft"));
    }
  }

  function updateApprovalsBulkBar(pageItems) {
    const bulkBar = $("approvals-bulk-bar");
    const pendingPageIds = pageItems.filter((apr) => apr.status === "pending").map((apr) => apr.id);
    if (!pendingPageIds.length && state.approvals.bulkSelected.size === 0) {
      bulkBar.classList.add("hidden");
      return;
    }
    bulkBar.classList.remove("hidden");
    const selAll = $("approvals-select-page");
    selAll.checked = pendingPageIds.length > 0 && pendingPageIds.every((id) => state.approvals.bulkSelected.has(id));
    selAll.onchange = () => {
      pendingPageIds.forEach((id) => {
        if (selAll.checked) state.approvals.bulkSelected.add(id);
        else state.approvals.bulkSelected.delete(id);
      });
      renderApprovalsView();
    };
    const count = state.approvals.bulkSelected.size;
    $("approvals-selected-count").textContent = count > 0 ? t("selected_count", { n: count }) : "";
    $("approvals-bulk-ignore").disabled = count === 0;
  }

  async function loadApprovals() {
    const status = $("approval-filter").value;
    const qs = status ? `?status=${encodeURIComponent(status)}&limit=200` : "?limit=200";
    const data = await api("/api/approvals" + qs);
    state.approvals.items = Array.isArray(data.items) ? data.items : [];
    state.approvals.truncated = !!data.truncated;
    renderApprovalsView();
  }

  function renderTasksTable() {
    const q = state.tasks.query.trim().toLowerCase();
    const filtered = state.tasks.items.filter((tk) => {
      if (!q) return true;
      return [tk.id, tk.agent_name, tk.status, tk.title, tk.repo, tk.external_id].join(" ").toLowerCase().includes(q);
    });
    $("tasks-count-pill").textContent = String(filtered.length);

    const total = filtered.length;
    const pageCount = Math.max(1, Math.ceil(total / state.tasks.pageSize));
    if (state.tasks.page > pageCount) state.tasks.page = pageCount;
    const start = (state.tasks.page - 1) * state.tasks.pageSize;
    const pageItems = filtered.slice(start, start + state.tasks.pageSize);

    const tBody = $("tasks-body");
    clearEl(tBody);
    if (!pageItems.length) {
      appendEmptyRow(tBody, 7);
    } else {
      pageItems.forEach((tk) => {
        const tr = el("tr");
        tr.appendChild(el("td", "mono col-nowrap", tk.id));
        const agTd = el("td", "mono col-nowrap", shortAgentLabel(tk.agent_name));
        agTd.title = tk.agent_name || "";
        tr.appendChild(agTd);
        const stTd = el("td", "col-nowrap");
        stTd.appendChild(el("span", pillClass(tk.status), tk.status || "-"));
        tr.appendChild(stTd);
        tr.appendChild(el("td", "", tk.title || "-"));
        const prTd = el("td", "mono");
        if (tk.pr_url && isSafeDeepLink(tk.pr_url)) {
          const link = el("a", "kb-link", `${tk.repo || "PR"}#${tk.pr_number || ""}`);
          link.href = tk.pr_url;
          link.target = "_blank";
          link.rel = "noopener noreferrer";
          prTd.appendChild(link);
        } else {
          prTd.textContent = tk.repo || "-";
        }
        tr.appendChild(prTd);
        tr.appendChild(el("td", "mono muted col-nowrap", formatLocalTime(tk.updated_at || tk.created_at)));
        const whyTd = el("td", "col-nowrap");
        const whyBtn = el("button", "btn btn-ghost btn-sm", t("why_btn"));
        whyBtn.type = "button";
        whyBtn.onclick = () => inspectWhy(tk.id);
        whyTd.appendChild(whyBtn);
        tr.appendChild(whyTd);
        tBody.appendChild(tr);
      });
    }

    renderPager($("tasks-pager"), {
      total,
      page: state.tasks.page,
      pageSize: state.tasks.pageSize,
      pageSizeOptions: [20, 50, 100],
      truncated: state.tasks.truncated,
      onPageChange: (p) => {
        state.tasks.page = p;
        renderTasksTable();
      },
      onPageSizeChange: (sz) => {
        state.tasks.pageSize = sz;
        state.tasks.page = 1;
        renderTasksTable();
      },
    });
  }

  function renderScheduledTable() {
    const actions = state.scheduled.items;
    $("scheduled-count-pill").textContent = String(actions.length);
    const total = actions.length;
    const pageCount = Math.max(1, Math.ceil(total / state.scheduled.pageSize));
    if (state.scheduled.page > pageCount) state.scheduled.page = pageCount;
    const start = (state.scheduled.page - 1) * state.scheduled.pageSize;
    const pageItems = actions.slice(start, start + state.scheduled.pageSize);

    const saBody = $("scheduled-body");
    clearEl(saBody);
    if (!pageItems.length) {
      appendEmptyRow(saBody, 7);
    } else {
      pageItems.forEach((sa) => {
        const tr = el("tr");
        tr.appendChild(el("td", "mono col-nowrap", sa.id));
        tr.appendChild(el("td", "mono col-nowrap", shortAgentLabel(sa.target_agent)));
        const stTd = el("td", "col-nowrap");
        stTd.appendChild(el("span", pillClass(sa.status), sa.status || "-"));
        tr.appendChild(stTd);
        tr.appendChild(el("td", "mono muted col-nowrap", formatLocalTime(sa.run_at)));
        tr.appendChild(el("td", "mono col-nowrap", sa.post_check_status || "none"));
        tr.appendChild(el("td", "", sa.prompt || "-"));
        const actTd = el("td", "row-gap col-nowrap");
        if (sa.status === "pending") {
          const cBtn = el("button", "btn btn-danger btn-sm", t("cancel_action"));
          cBtn.type = "button";
          cBtn.onclick = () => {
            openConfirmModal(t("confirm_cancel_sa_title"), t("confirm_cancel_sa_msg", { id: sa.id }), async () => {
              cBtn.disabled = true;
              try {
                showError("");
                await api(`/api/v1/scheduled-actions/${encodeURIComponent(sa.id)}/cancel`, {
                  method: "POST",
                  body: JSON.stringify({ reason: "cancelled via web console" }),
                });
                showToast(t("toast_action_done"), "ok");
                await Promise.all([loadTasksAndScheduled(), loadAttentionInbox()]);
              } catch (e) {
                cBtn.disabled = false;
                showError(e.message);
              }
            });
          };
          actTd.appendChild(cBtn);
        } else {
          actTd.appendChild(el("span", "muted", "-"));
        }
        tr.appendChild(actTd);
        saBody.appendChild(tr);
      });
    }

    renderPager($("scheduled-pager"), {
      total,
      page: state.scheduled.page,
      pageSize: state.scheduled.pageSize,
      pageSizeOptions: [20, 50, 100],
      truncated: state.scheduled.truncated,
      onPageChange: (p) => {
        state.scheduled.page = p;
        renderScheduledTable();
      },
      onPageSizeChange: (sz) => {
        state.scheduled.pageSize = sz;
        state.scheduled.page = 1;
        renderScheduledTable();
      },
    });
  }

  async function loadTasksAndScheduled() {
    const taskStatus = $("tasks-filter").value;
    const saStatus = $("scheduled-filter").value;
    const taskQS = taskStatus ? `?status=${encodeURIComponent(taskStatus)}&limit=200` : "?limit=200";
    const saQS = saStatus ? `?status=${encodeURIComponent(saStatus)}&limit=200` : "?limit=200";

    const [tasksRes, saRes] = await Promise.all([
      api("/api/v1/tasks" + taskQS),
      api("/api/v1/scheduled-actions" + saQS),
    ]);

    state.tasks.items = Array.isArray(tasksRes.items) ? tasksRes.items : [];
    state.tasks.truncated = !!tasksRes.truncated;
    renderTasksTable();

    state.scheduled.items = Array.isArray(saRes.items) ? saRes.items : [];
    state.scheduled.truncated = !!saRes.truncated;
    renderScheduledTable();
  }

  async function runWhyLookup(rawRef) {
    const ref = String(rawRef || $("why-ref-input").value || "").trim();
    if (!ref) return;
    const btn = $("why-run-btn");
    btn.disabled = true;
    try {
      showError("");
      const data = await api(`/api/v1/why/${encodeURIComponent(ref)}`);
      const sum = $("why-summary");
      clearEl(sum);
      sum.classList.remove("hidden");
      const s = data.summary || {};
      sum.appendChild(el("span", "pill pill-accent", `ref: ${data.ref || ref}`));
      if (s.primary_request_id) sum.appendChild(el("span", "pill", `req: ${s.primary_request_id}`));
      sum.appendChild(el("span", "pill", `tasks: ${s.task_count || 0}`));
      sum.appendChild(el("span", "pill", `approvals: ${s.approval_count || 0}`));
      sum.appendChild(el("span", "pill", `effects: ${s.effect_count || 0}`));
      sum.appendChild(el("span", "pill", `kb_hits: ${s.kb_hit_count || 0}`));
      sum.appendChild(el("span", "pill", `tokens: ${s.total_tokens || 0} ($${Number(s.total_cost_usd || 0).toFixed(4)})`));

      const tl = $("why-timeline");
      clearEl(tl);
      const steps = Array.isArray(data.timeline) ? data.timeline : [];
      if (!steps.length) {
        tl.appendChild(el("div", "muted", t("no_items")));
        return;
      }
      steps.forEach((step) => {
        const card = el("div", "why-step");
        const head = el("div", "why-step-head");
        head.appendChild(el("span", "mono muted", formatLocalTime(step.timestamp)));
        head.appendChild(el("span", "pill pill-accent", step.kind || "-"));
        head.appendChild(el("span", "mono", step.action || "-"));
        if (step.status) head.appendChild(el("span", pillClass(step.status), step.status));
        if (step.ref_id) head.appendChild(el("span", "mono muted", step.ref_id));
        if (step.actor) head.appendChild(el("span", "pill", step.actor));
        card.appendChild(head);
        if (step.summary) card.appendChild(el("div", "", step.summary));
        tl.appendChild(card);
      });
    } catch (e) {
      $("why-summary").classList.add("hidden");
      clearEl($("why-timeline"));
      showError(e.message);
    } finally {
      btn.disabled = false;
    }
  }

  async function runRouteDryRun(ev) {
    ev.preventDefault();
    const btn = $("route-dryrun-btn");
    btn.disabled = true;
    try {
      showError("");
      const data = await api("/api/v1/route/dry-run", {
        method: "POST",
        body: JSON.stringify({
          channel: $("route-channel").value.trim(),
          chat_type: $("route-chat-type").value,
          actor_id: $("route-actor").value.trim(),
          thread_id: $("route-thread").value.trim(),
          thread_name: $("route-thread-name").value.trim(),
          text: $("route-text").value,
          quoted_text: $("route-quoted").value,
          live_classifier: $("route-live-cls").checked,
        }),
      });
      const box = $("route-dryrun-result");
      clearEl(box);
      box.classList.remove("hidden");
      const head = el("div", "row-gap");
      head.appendChild(el("span", pillClass(data.allowed ? "allow" : "ignore"), data.decision || (data.allowed ? "allow" : "ignore")));
      if (data.target_agent) head.appendChild(el("span", "pill pill-accent", `agent: ${data.target_agent}`));
      if (data.mode) head.appendChild(el("span", "pill", `mode: ${data.mode}`));
      if (data.observe_shadow) head.appendChild(el("span", "pill pill-warn", "observe_shadow"));
      head.appendChild(el("span", "mono muted", `${data.latency_us || 0} us`));
      box.appendChild(head);

      const grid = el("div", "kv-grid");
      [
        ["matched_layer", data.matched_layer || "-"],
        ["matched_rule", data.matched_rule || "-"],
        ["admission_mode", data.admission_mode || "-"],
        ["owner_allowed", String(!!data.owner_allowed)],
        ["explicit_addressed", String(!!data.explicit_addressed)],
        ["reason", data.reason || "-"],
      ].forEach(([k, v]) => {
        const item = el("div", "kv-item");
        item.appendChild(el("div", "kv-label", k));
        item.appendChild(el("div", "mono", v));
        grid.appendChild(item);
      });
      box.appendChild(grid);
      if (data.stage2_intent) {
        box.appendChild(el("div", "muted mono", `stage2_intent: ${JSON.stringify(data.stage2_intent)}`));
      }
    } catch (e) {
      showError(e.message);
    } finally {
      btn.disabled = false;
    }
  }

  async function loadUsage() {
    const monthVal = $("usage-month").value;
    const qs = monthVal ? `?month=${encodeURIComponent(monthVal)}` : "";
    const data = await api("/api/usage" + qs);
    const s = data.summary || {};
    if (!$("usage-month").value && s.month) $("usage-month").value = s.month;

    const spendStr = `$${Number(s.total_cost_usd || 0).toFixed(4)}`;
    const limitStr = s.monthly_limit_usd > 0 ? `$${Number(s.monthly_limit_usd).toFixed(2)}` : "∞";
    latestBudgetText = `${spendStr} / ${limitStr}`;
    $("kpi-budget").textContent = latestBudgetText;

    $("usage-spend").textContent = spendStr;
    $("usage-projected").textContent = `$${Number(s.projected_month_usd || 0).toFixed(4)}`;
    $("usage-tokens").textContent = `${s.total_tokens || 0} (${s.cache_read_tokens || 0})`;
    $("usage-hardstop").textContent = data.hard_stop ? "ON" : "OFF";

    const risk = $("usage-risk");
    risk.textContent = s.risk_level || "safe";
    risk.className = pillClass(s.risk_level || "safe");

    const pct = Math.min(100, Math.max(0, Number(s.used_percent || 0)));
    $("usage-bar-label").textContent = s.monthly_limit_usd > 0 ? `${pct.toFixed(1)}%` : "Unbounded";
    $("usage-limit-label").textContent = s.monthly_limit_usd > 0 ? `Limit: $${Number(s.monthly_limit_usd).toFixed(2)} USD` : "No monthly limit";
    const fill = $("usage-bar-fill");
    fill.style.width = `${pct}%`;
    fill.style.background = s.risk_level === "danger" ? "var(--danger)" : s.risk_level === "warning" ? "var(--warn)" : "var(--ok)";

    const tbody = $("usage-agent-body");
    clearEl(tbody);
    const rows = Array.isArray(s.by_agent) ? s.by_agent : [];
    if (!rows.length) {
      appendEmptyRow(tbody, 6, t("usage_no_rows"));
      updateHealthyFold(Number($("inbox-total-pill").textContent || 0));
      return;
    }
    rows.forEach((r) => {
      const tr = el("tr");
      [r.agent_name, r.calls, r.prompt_tokens, r.cache_read_tokens, r.completion_tokens, `$${Number(r.cost_usd || 0).toFixed(4)}`].forEach((v) => {
        tr.appendChild(el("td", "mono", v));
      });
      tbody.appendChild(tr);
    });
    updateHealthyFold(Number($("inbox-total-pill").textContent || 0));
  }

  function renderDoctorAndJobs() {
    if (!state.doctor) return;
    const doc = state.doctor;
    const overall = $("doctor-overall");
    overall.textContent = doc.overall_state || "-";
    overall.className = pillClass(doc.overall_state);

    const checks = Array.isArray(doc.checks) ? doc.checks.slice() : [];
    const rankState = (st) => {
      const s = String(st || "").toLowerCase();
      if (["danger", "error", "critical", "failed"].includes(s)) return 0;
      if (["warning", "warn", "stale"].includes(s)) return 1;
      return 2;
    };
    checks.sort((a, b) => rankState(a.state) - rankState(b.state));

    let errCnt = 0;
    let warnCnt = 0;
    let okCnt = 0;
    checks.forEach((c) => {
      const r = rankState(c.state);
      if (r === 0) errCnt++;
      else if (r === 1) warnCnt++;
      else okCnt++;
    });
    const countsEl = $("doctor-counts");
    clearEl(countsEl);
    if (errCnt > 0) countsEl.appendChild(el("span", "pill pill-danger", `error: ${errCnt}`));
    if (warnCnt > 0) countsEl.appendChild(el("span", "pill pill-warn", `warning: ${warnCnt}`));
    countsEl.appendChild(el("span", "pill pill-ok", `ok: ${okCnt}`));

    const grid = $("doctor-grid");
    clearEl(grid);
    checks.forEach((c) => {
      const r = rankState(c.state);
      const cls = r === 0 ? "health-card health-card-danger" : (r === 1 ? "health-card health-card-warn" : "health-card");
      const card = el("div", cls);
      const top = el("div", "health-top");
      top.appendChild(el("span", "health-name", c.name));
      top.appendChild(el("span", pillClass(c.state), c.state));
      card.appendChild(top);
      card.appendChild(el("div", "muted", c.detail || ""));
      if (c.action_hint) card.appendChild(el("div", "health-hint", `Hint: ${c.action_hint}`));
      grid.appendChild(card);
    });

    const jobsList = $("jobs-list");
    clearEl(jobsList);
    const jobs = state.jobs || [];
    if (!jobs.length) {
      jobsList.appendChild(el("div", "muted", t("no_items")));
      return;
    }
    jobs.forEach((j) => {
      const row = el("div", "job-item");
      const left = el("div");
      left.appendChild(el("div", "mono", `${j.name} (every ${j.interval})`));
      const outEl = el("div", "muted mono", "");
      left.appendChild(outEl);
      row.appendChild(left);

      const btn = el("button", "btn btn-secondary btn-sm", t("dry_run"));
      btn.onclick = async () => {
        btn.disabled = true;
        try {
          showError("");
          const res = await api(`/api/jobs/${encodeURIComponent(j.name)}/run`, {
            method: "POST",
            body: JSON.stringify({ dry_run: true }),
          });
          const r = res.result || {};
          outEl.textContent = `checked=${r.checked || 0} changed=${r.changed || 0} · ${r.summary || "ok"}`;
        } catch (e) {
          showError(e.message);
        } finally {
          btn.disabled = false;
        }
      };
      row.appendChild(btn);
      jobsList.appendChild(row);
    });
  }

  async function loadDoctorAndJobs() {
    const [doc, jobsRes] = await Promise.all([api("/api/doctor"), api("/api/jobs")]);
    state.doctor = doc;
    state.jobs = Array.isArray(jobsRes.jobs) ? jobsRes.jobs : [];
    renderDoctorAndJobs();
  }

  function openReconcileModal(eff) {
    reconcilingEffectId = eff.id;
    $("reconcile-target").textContent = `${eff.id} · ${eff.effect_kind} (${eff.status})`;
    $("reconcile-to").value = "succeeded";
    $("reconcile-evidence").value = "";
    $("reconcile-modal").classList.remove("hidden");
    $("reconcile-evidence").focus();
  }

  function closeReconcileModal() {
    reconcilingEffectId = "";
    $("reconcile-modal").classList.add("hidden");
  }

  function renderEffectsTable() {
    const q = state.effects.query.trim().toLowerCase();
    const filtered = state.effects.items.filter((eff) => {
      if (!q) return true;
      return [eff.id, eff.effect_kind, eff.status, eff.reconcile_evidence, eff.reconciled_by].join(" ").toLowerCase().includes(q);
    });
    $("effects-count-pill").textContent = String(filtered.length);

    const total = filtered.length;
    const pageCount = Math.max(1, Math.ceil(total / state.effects.pageSize));
    if (state.effects.page > pageCount) state.effects.page = pageCount;
    const start = (state.effects.page - 1) * state.effects.pageSize;
    const pageItems = filtered.slice(start, start + state.effects.pageSize);

    const effBody = $("effects-body");
    clearEl(effBody);
    if (!pageItems.length) {
      appendEmptyRow(effBody, 6);
    } else {
      pageItems.forEach((eff) => {
        const tr = el("tr");
        const idTd = el("td", "mono col-nowrap");
        const whyBtn = el("button", "btn btn-ghost btn-sm", eff.id);
        whyBtn.type = "button";
        whyBtn.onclick = () => inspectWhy(eff.id);
        idTd.appendChild(whyBtn);
        tr.appendChild(idTd);
        tr.appendChild(el("td", "mono", eff.effect_kind || "-"));
        const stTd = el("td", "col-nowrap");
        stTd.appendChild(el("span", pillClass(eff.status), eff.status || "-"));
        tr.appendChild(stTd);
        tr.appendChild(el("td", "mono col-nowrap", `${eff.attempt_count || 0}/${eff.max_attempts || 0}`));
        tr.appendChild(el("td", "mono muted col-nowrap", formatLocalTime(eff.updated_at || eff.created_at)));
        const actTd = el("td");
        if (eff.status === "unknown" || eff.status === "running") {
          const btn = el("button", "btn btn-secondary btn-sm", t("reconcile_btn"));
          btn.onclick = () => openReconcileModal(eff);
          actTd.appendChild(btn);
        } else if (eff.reconcile_evidence) {
          const who = eff.reconciled_by ? `${eff.reconciled_by}: ` : "";
          actTd.appendChild(el("span", "muted", `${who}${eff.reconcile_evidence}`));
        } else {
          actTd.appendChild(el("span", "muted", "-"));
        }
        tr.appendChild(actTd);
        effBody.appendChild(tr);
      });
    }

    renderPager($("effects-pager"), {
      total,
      page: state.effects.page,
      pageSize: state.effects.pageSize,
      pageSizeOptions: [25, 50, 100],
      truncated: state.effects.truncated,
      onPageChange: (p) => {
        state.effects.page = p;
        renderEffectsTable();
      },
      onPageSizeChange: (sz) => {
        state.effects.pageSize = sz;
        state.effects.page = 1;
        renderEffectsTable();
      },
    });
  }

  function renderDeferredTable() {
    const items = state.deferred.items;
    $("deferred-count-pill").textContent = String(items.length);

    const total = items.length;
    const pageCount = Math.max(1, Math.ceil(total / state.deferred.pageSize));
    if (state.deferred.page > pageCount) state.deferred.page = pageCount;
    const start = (state.deferred.page - 1) * state.deferred.pageSize;
    const pageItems = items.slice(start, start + state.deferred.pageSize);

    const defBody = $("deferred-body");
    clearEl(defBody);
    if (!pageItems.length) {
      appendEmptyRow(defBody, 6);
    } else {
      pageItems.forEach((item) => {
        const tr = el("tr");
        tr.appendChild(el("td", "mono col-nowrap", item.id));
        tr.appendChild(el("td", "mono col-nowrap", item.source || "-"));
        tr.appendChild(el("td", "mono", item.external_event_id || "-"));
        tr.appendChild(el("td", "", item.defer_reason || "-"));
        tr.appendChild(el("td", "mono col-nowrap", item.attempts || 0));
        tr.appendChild(el("td", "mono muted col-nowrap", formatLocalTime(item.expires_at)));
        defBody.appendChild(tr);
      });
    }

    renderPager($("deferred-pager"), {
      total,
      page: state.deferred.page,
      pageSize: state.deferred.pageSize,
      pageSizeOptions: [25, 50, 100],
      truncated: state.deferred.truncated,
      onPageChange: (p) => {
        state.deferred.page = p;
        renderDeferredTable();
      },
      onPageSizeChange: (sz) => {
        state.deferred.pageSize = sz;
        state.deferred.page = 1;
        renderDeferredTable();
      },
    });
  }

  async function loadReliability() {
    const status = $("effect-filter").value || "uncertain";
    const [effRes, defRes] = await Promise.all([
      api(`/api/v1/effects?status=${encodeURIComponent(status)}&limit=200`),
      api("/api/v1/deferred?limit=200"),
    ]);
    state.effects.items = Array.isArray(effRes.items) ? effRes.items : [];
    state.effects.truncated = !!effRes.truncated;
    renderEffectsTable();

    state.deferred.items = Array.isArray(defRes.items) ? defRes.items : [];
    state.deferred.truncated = !!defRes.truncated;
    renderDeferredTable();
  }

  async function runDeferredReplay(dryRun) {
    const dryBtn = $("deferred-dryrun");
    const runBtn = $("deferred-replay");
    dryBtn.disabled = true;
    runBtn.disabled = true;
    try {
      showError("");
      const data = await api("/api/v1/deferred/replay", {
        method: "POST",
        body: JSON.stringify({ dry_run: !!dryRun }),
      });
      const sum = $("deferred-replay-summary");
      clearEl(sum);
      sum.classList.remove("hidden");
      sum.appendChild(el("span", "pill", dryRun ? "dry_run" : "replayed"));
      sum.appendChild(el("span", "pill", `checked: ${data.checked || 0}`));
      sum.appendChild(el("span", "pill pill-ok", `replayed: ${data.replayed || 0}`));
      const detail = (data.result && data.result.summary) || "";
      if (detail) sum.appendChild(el("span", "muted", detail));
      await loadReliability();
      showToast(t("toast_action_done"), "ok");
    } catch (e) {
      showError(e.message);
    } finally {
      dryBtn.disabled = false;
      runBtn.disabled = false;
    }
  }

  function setKnowledgeDisabledUI(disabled) {
    state.kbNotes.enabled = !disabled;
    const notice = $("kb-disabled-notice");
    const form = $("kb-search-form");
    const syncBtn = $("kb-sync-btn");
    const lintBtn = $("kb-lint-btn");
    notice.classList.toggle("hidden", !disabled);
    form.classList.toggle("hidden", disabled);
    syncBtn.disabled = disabled;
    lintBtn.disabled = disabled;
  }

  function isKnowledgeDisabledError(err) {
    const msg = String((err && err.message) || "").toLowerCase();
    return msg.includes("knowledge engine is disabled") || msg.includes("knowledge.enabled");
  }

  function renderKBNotesTable() {
    $("kb-notes-count-pill").textContent = String(state.kbNotes.total || 0);
    const tbody = $("kb-notes-body");
    clearEl(tbody);
    const items = state.kbNotes.items || [];
    if (!items.length) {
      appendEmptyRow(tbody, 5, state.kbNotes.enabled ? t("no_items") : t("kb_disabled_notice"));
    } else {
      items.forEach((n) => {
        const tr = el("tr");
        const titleTd = el("td");
        const titleText = n.title || n.rel_path || n.id;
        if (isSafeDeepLink(n.deep_link)) {
          const link = el("a", "kb-link", titleText);
          link.href = n.deep_link;
          if (n.deep_link.startsWith("http://") || n.deep_link.startsWith("https://")) {
            link.target = "_blank";
            link.rel = "noopener noreferrer";
          }
          titleTd.appendChild(link);
        } else {
          titleTd.appendChild(el("span", "", titleText));
        }
        if (n.summary) {
          titleTd.appendChild(el("div", "muted small", n.summary));
        }
        tr.appendChild(titleTd);
        tr.appendChild(el("td", "mono col-nowrap", n.vault_id || "-"));
        const stTd = el("td", "col-nowrap");
        stTd.appendChild(el("span", pillClass(n.status), n.status || "-"));
        if (n.curation_tier) stTd.appendChild(el("span", "pill", n.curation_tier));
        tr.appendChild(stTd);
        tr.appendChild(el("td", "mono small", n.rel_path || "-"));
        tr.appendChild(el("td", "mono muted col-nowrap", formatLocalTime(n.updated_at)));
        tbody.appendChild(tr);
      });
    }

    renderPager($("kb-notes-pager"), {
      total: state.kbNotes.total,
      page: state.kbNotes.page,
      pageSize: state.kbNotes.pageSize,
      pageSizeOptions: [20, 50, 100],
      onPageChange: (p) => {
        state.kbNotes.page = p;
        loadKBNotes().catch((e) => showError(e.message));
      },
      onPageSizeChange: (sz) => {
        state.kbNotes.pageSize = sz;
        state.kbNotes.page = 1;
        loadKBNotes().catch((e) => showError(e.message));
      },
    });
  }

  function renderKBDraftsTable() {
    const items = state.kbDrafts.items || [];
    $("kb-drafts-count-pill").textContent = String(items.length);
    const total = items.length;
    const pageCount = Math.max(1, Math.ceil(total / state.kbDrafts.pageSize));
    if (state.kbDrafts.page > pageCount) state.kbDrafts.page = pageCount;
    const start = (state.kbDrafts.page - 1) * state.kbDrafts.pageSize;
    const pageItems = items.slice(start, start + state.kbDrafts.pageSize);

    const tbody = $("kb-drafts-body");
    clearEl(tbody);
    if (!pageItems.length) {
      appendEmptyRow(tbody, 6, state.kbNotes.enabled ? t("no_items") : t("kb_disabled_notice"));
    } else {
      pageItems.forEach((d) => {
        const tr = el("tr");
        tr.appendChild(el("td", "mono col-nowrap", d.id));
        tr.appendChild(el("td", "mono col-nowrap", d.vault_id || "-"));
        tr.appendChild(el("td", "mono", `${d.draft_rel_path || "-"} -> ${d.target_rel_path || "-"}`));
        const stTd = el("td", "col-nowrap");
        stTd.appendChild(el("span", pillClass(d.status), d.status || "-"));
        tr.appendChild(stTd);
        tr.appendChild(el("td", "mono col-nowrap", d.approval_id || "-"));
        tr.appendChild(el("td", "mono muted col-nowrap", d.created_by || "-"));
        tbody.appendChild(tr);
      });
    }

    renderPager($("kb-drafts-pager"), {
      total,
      page: state.kbDrafts.page,
      pageSize: state.kbDrafts.pageSize,
      pageSizeOptions: [20, 50, 100],
      truncated: state.kbDrafts.truncated,
      onPageChange: (p) => {
        state.kbDrafts.page = p;
        renderKBDraftsTable();
      },
      onPageSizeChange: (sz) => {
        state.kbDrafts.pageSize = sz;
        state.kbDrafts.page = 1;
        renderKBDraftsTable();
      },
    });
  }

  async function loadKBNotes() {
    const q = ($("kb-notes-search") && $("kb-notes-search").value.trim()) || "";
    const status = ($("kb-notes-status") && $("kb-notes-status").value) || "";
    const offset = (state.kbNotes.page - 1) * state.kbNotes.pageSize;
    const params = new URLSearchParams();
    params.set("limit", String(state.kbNotes.pageSize));
    params.set("offset", String(offset));
    if (q) params.set("q", q);
    if (status) params.set("status", status);
    try {
      const data = await api("/api/v1/kb/notes?" + params.toString());
      setKnowledgeDisabledUI(false);
      state.kbNotes.items = Array.isArray(data.items) ? data.items : [];
      state.kbNotes.total = Number(data.total || 0);
      renderKBNotesTable();
    } catch (e) {
      if (isKnowledgeDisabledError(e)) {
        setKnowledgeDisabledUI(true);
        state.kbNotes.items = [];
        state.kbNotes.total = 0;
        renderKBNotesTable();
        return;
      }
      throw e;
    }
  }

  async function loadKnowledge() {
    const status = $("kb-draft-filter").value;
    const qs = status ? `?status=${encodeURIComponent(status)}&limit=200` : "?limit=200";
    try {
      const [draftsData] = await Promise.all([
        api("/api/v1/kb/drafts" + qs),
        loadKBNotes(),
      ]);
      setKnowledgeDisabledUI(false);
      state.kbDrafts.items = Array.isArray(draftsData.items) ? draftsData.items : [];
      state.kbDrafts.truncated = !!draftsData.truncated;
      renderKBDraftsTable();
    } catch (e) {
      if (isKnowledgeDisabledError(e)) {
        setKnowledgeDisabledUI(true);
        state.kbDrafts.items = [];
        renderKBDraftsTable();
        return;
      }
      throw e;
    }
  }

  async function runKBSearch(ev) {
    ev.preventDefault();
    const q = $("kb-query").value.trim();
    if (!q) return;
    const btn = $("kb-search-btn");
    btn.disabled = true;
    try {
      showError("");
      const data = await api("/api/v1/kb/search", {
        method: "POST",
        body: JSON.stringify({
          query: q,
          top_k: 10,
          include_drafts: $("kb-include-drafts").checked,
        }),
      });
      const list = $("kb-results");
      clearEl(list);
      const hits = Array.isArray(data.hits) ? data.hits : [];
      if (!hits.length) {
        list.appendChild(el("div", "muted", t("no_items")));
        return;
      }
      hits.forEach((h) => {
        const card = el("div", "subcard");
        const head = el("div", "row-gap");
        const titleText = h.title || h.rel_path || h.note_id;
        if (isSafeDeepLink(h.deep_link)) {
          const link = el("a", "kb-link", titleText);
          link.href = h.deep_link;
          if (h.deep_link.startsWith("http://") || h.deep_link.startsWith("https://")) {
            link.target = "_blank";
            link.rel = "noopener noreferrer";
          }
          head.appendChild(link);
        } else {
          head.appendChild(el("span", "card-title", titleText));
        }
        head.appendChild(el("span", pillClass(h.status), h.status || "-"));
        if (h.curation_tier) head.appendChild(el("span", "pill", h.curation_tier));
        head.appendChild(el("span", "pill pill-accent", `score ${Number(h.score || 0).toFixed(4)}`));
        if (h.draft_banner) head.appendChild(el("span", "pill pill-warn", h.draft_banner));
        card.appendChild(head);
        card.appendChild(el("div", "muted mono", `${h.vault_id || "-"} · ${h.rel_path || ""}`));
        const preview = h.summary || h.snippet || "";
        if (preview) card.appendChild(el("div", "", preview));
        list.appendChild(card);
      });
    } catch (e) {
      if (isKnowledgeDisabledError(e)) {
        setKnowledgeDisabledUI(true);
      } else {
        showError(e.message);
      }
    } finally {
      btn.disabled = false;
    }
  }

  async function runKBSync() {
    const btn = $("kb-sync-btn");
    btn.disabled = true;
    try {
      showError("");
      const data = await api("/api/v1/kb/sync", {
        method: "POST",
        body: JSON.stringify({ rebuild: false }),
      });
      const sum = $("kb-op-summary");
      clearEl(sum);
      sum.classList.remove("hidden");
      sum.appendChild(el("span", "pill pill-ok", "sync ok"));
      sum.appendChild(el("span", "pill", `vaults: ${data.vault_count || 0}`));
      sum.appendChild(el("span", "pill", `scanned: ${data.scanned || 0}`));
      sum.appendChild(el("span", "pill", `indexed: ${data.indexed || 0}`));
      sum.appendChild(el("span", "pill", `skipped: ${data.skipped || 0}`));
      sum.appendChild(el("span", "pill", `deleted: ${data.deleted || 0}`));
      sum.appendChild(el("span", "muted mono", `${data.duration_ms || 0}ms`));
      await loadKnowledge();
      showToast("KB sync ok", "ok");
    } catch (e) {
      if (isKnowledgeDisabledError(e)) {
        setKnowledgeDisabledUI(true);
      } else {
        showError(e.message);
      }
    } finally {
      btn.disabled = false;
    }
  }

  async function runKBLint() {
    const btn = $("kb-lint-btn");
    btn.disabled = true;
    try {
      showError("");
      const data = await api("/api/v1/kb/lint");
      const s = data.summary || {};
      const sum = $("kb-op-summary");
      clearEl(sum);
      sum.classList.remove("hidden");
      const totalIssues = data.issue_count || 0;
      sum.appendChild(el("span", totalIssues > 0 ? "pill pill-warn" : "pill pill-ok", `lint issues: ${totalIssues}`));
      sum.appendChild(el("span", "pill", `scanned: ${data.scanned || 0}`));
      sum.appendChild(el("span", "pill", `broken_links: ${s.broken_wikilinks || 0}`));
      sum.appendChild(el("span", "pill", `expired: ${s.expired_notes || 0}`));
      sum.appendChild(el("span", "pill", `stale: ${s.zombie_notes || 0}`));
      sum.appendChild(el("span", "pill", `bad_fm: ${s.invalid_frontmatter || 0}`));

      const wrap = $("kb-lint-wrap");
      const tbody = $("kb-lint-body");
      clearEl(tbody);
      const issues = Array.isArray(data.issues) ? data.issues : [];
      if (!issues.length) {
        wrap.classList.add("hidden");
      } else {
        wrap.classList.remove("hidden");
        issues.forEach((iss) => {
          const tr = el("tr");
          const sevTd = el("td", "col-nowrap");
          sevTd.appendChild(el("span", pillClass(iss.severity), iss.severity || "-"));
          tr.appendChild(sevTd);
          tr.appendChild(el("td", "mono col-nowrap", iss.kind || "-"));
          tr.appendChild(el("td", "mono", `${iss.vault_id || "-"}:${iss.rel_path || ""}`));
          tr.appendChild(el("td", "", iss.message || ""));
          tbody.appendChild(tr);
        });
      }
    } catch (e) {
      if (isKnowledgeDisabledError(e)) {
        setKnowledgeDisabledUI(true);
      } else {
        showError(e.message);
      }
    } finally {
      btn.disabled = false;
    }
  }

  function renderAuditTable() {
    $("audit-total-pill").textContent = String(state.audit.total || 0);
    const tbody = $("audit-body");
    clearEl(tbody);
    const items = state.audit.items || [];
    if (!items.length) {
      appendEmptyRow(tbody, 7);
    } else {
      items.forEach((a) => {
        const tr = el("tr");
        tr.appendChild(el("td", "mono muted col-nowrap", formatLocalTime(a.created_at)));
        tr.appendChild(el("td", "mono col-nowrap", a.actor || "-"));
        tr.appendChild(el("td", "mono col-nowrap", a.action || "-"));
        const tgtTd = el("td", "mono col-nowrap");
        if (a.request_id || a.target) {
          const ref = a.request_id || a.target;
          const btn = el("button", "btn btn-ghost btn-sm", a.target || ref);
          btn.type = "button";
          btn.onclick = () => inspectWhy(ref);
          tgtTd.appendChild(btn);
        } else {
          tgtTd.textContent = "-";
        }
        tr.appendChild(tgtTd);
        const stTd = el("td", "col-nowrap");
        stTd.appendChild(el("span", pillClass(a.status), a.status || "-"));
        tr.appendChild(stTd);

        const sumTd = el("td");
        const sumBox = el("div", "cell-clamp", a.summary || "");
        sumBox.title = a.summary || "";
        sumBox.onclick = () => sumBox.classList.toggle("expanded");
        sumTd.appendChild(sumBox);
        tr.appendChild(sumTd);
        tr.appendChild(el("td", "mono muted col-nowrap", a.duration_ms || 0));
        tbody.appendChild(tr);
      });
    }

    renderPager($("audit-pager"), {
      total: state.audit.total,
      page: state.audit.page,
      pageSize: state.audit.pageSize,
      pageSizeOptions: [25, 50, 100],
      onPageChange: (p) => {
        state.audit.page = p;
        loadAudit().catch((e) => showError(e.message));
      },
      onPageSizeChange: (sz) => {
        state.audit.pageSize = sz;
        state.audit.page = 1;
        loadAudit().catch((e) => showError(e.message));
      },
    });
  }

  async function loadAudit() {
    const params = new URLSearchParams();
    params.set("limit", String(state.audit.pageSize));
    params.set("offset", String((state.audit.page - 1) * state.audit.pageSize));
    const q = ($("audit-q") && $("audit-q").value.trim()) || "";
    const actor = ($("audit-actor") && $("audit-actor").value.trim()) || "";
    const action = ($("audit-action") && $("audit-action").value.trim()) || "";
    const status = ($("audit-status") && $("audit-status").value.trim()) || "";
    if (q) params.set("q", q);
    if (actor) params.set("actor", actor);
    if (action) params.set("action", action);
    if (status) params.set("status", status);

    const data = await api("/api/audit?" + params.toString());
    state.audit.items = Array.isArray(data.items) ? data.items : [];
    state.audit.total = Number(data.total !== undefined ? data.total : state.audit.items.length);

    const quickChips = $("why-quick-chips");
    if (quickChips) {
      clearEl(quickChips);
      const seenRefs = new Set();
      state.audit.items.forEach((a) => {
        if (seenRefs.size < 5 && a.request_id && !seenRefs.has(a.request_id)) {
          seenRefs.add(a.request_id);
          const chip = el("button", "chip", a.request_id);
          chip.type = "button";
          chip.onclick = () => inspectWhy(a.request_id);
          quickChips.appendChild(chip);
        }
      });
    }
    renderAuditTable();
  }

  function createChatMsgNode(role, text, meta, attention, isProgress) {
    const feed = $("chat-feed");
    const empty = feed.querySelector(".chat-empty");
    if (empty) empty.remove();
    const div = el("div", role === "user" ? "msg msg-user" : "msg msg-bot");
    setChatMsgContent(div, role, text, meta, attention, isProgress);
    feed.appendChild(div);
    feed.scrollTop = feed.scrollHeight;
    return div;
  }

  function setChatMsgContent(div, role, text, meta, attention, isProgress) {
    clearEl(div);
    if (role === "user") {
      div.textContent = text;
    } else if (isProgress) {
      div.appendChild(el("div", "msg-progress", text));
    } else {
      const previewHost = el("div");
      XTwinUI.mountMarkdownPreview(previewHost, text, { fill: false, showHeader: false });
      div.appendChild(previewHost);
    }
    if (attention && attention.question) {
      const attBox = el("div", "attention-inline");
      attBox.appendChild(el("div", "attention-question", attention.question));
      if (attention.detail) attBox.appendChild(el("div", "attention-detail", attention.detail));
      if (Array.isArray(attention.options) && attention.options.length > 0) {
        const optRow = el("div", "chip-row");
        attention.options.forEach((opt) => {
          const b = el("button", "chip", String(opt));
          b.type = "button";
          b.onclick = () => {
            const ce = mountChatComposer();
            if (ce) {
              ce.setValue(String(opt));
              ce.focus();
            }
          };
          optRow.appendChild(b);
        });
        attBox.appendChild(optRow);
      }
      div.appendChild(attBox);
    }
    if (meta || role === "bot") {
      const foot = el("div", "msg-footer");
      foot.appendChild(el("div", "msg-meta", meta || ""));
      if (role === "bot" && !isProgress && text && navigator.clipboard) {
        const copyBtn = el("button", "btn btn-ghost btn-xs", t("btn_copy"));
        copyBtn.type = "button";
        copyBtn.onclick = async () => {
          try {
            await navigator.clipboard.writeText(text);
            showToast(t("copied"), "ok");
          } catch (_) {
            // Clipboard permission denied.
          }
        };
        foot.appendChild(copyBtn);
      }
      div.appendChild(foot);
    }
  }

  function scheduleRealtimeRefresh() {
    if (sseRefreshTimer) return;
    sseRefreshTimer = setTimeout(() => {
      sseRefreshTimer = null;
      refreshAll();
    }, 250);
  }

  function closeRealtimeStream() {
    if (sseSource) {
      sseSource.close();
      sseSource = null;
    }
    if (sseFetchAbort) {
      sseFetchAbort.abort();
      sseFetchAbort = null;
    }
  }

  async function runBearerSSELoop(token, controller) {
    let backoffMs = 500;
    while (!controller.signal.aborted && realtimeEnabled) {
      try {
        updateSSEBadge("connecting", "SSE: connecting");
        const res = await fetch("/api/v1/events/stream", {
          headers: { Authorization: "Bearer " + token, Accept: "text/event-stream" },
          credentials: "same-origin",
          signal: controller.signal,
        });
        if (res.status === 401 || res.status === 403 || res.status === 501 || !res.ok || !res.body) {
          updateSSEBadge("stand-by", "SSE: stand-by");
          return;
        }
        updateSSEBadge("live", "SSE: live");
        backoffMs = 500;
        const reader = res.body.getReader();
        const decoder = new TextDecoder();
        let buf = "";
        while (!controller.signal.aborted) {
          const { value, done } = await reader.read();
          if (done) break;
          buf += decoder.decode(value, { stream: true });
          const frames = buf.split("\n\n");
          buf = frames.pop() || "";
          for (let i = 0; i < frames.length; i++) {
            const frame = frames[i];
            const dataIdx = frame.indexOf("data:");
            if (dataIdx !== -1) {
              recordSSEEvent(frame.slice(dataIdx + 5).trim());
              scheduleRealtimeRefresh();
            }
          }
        }
      } catch (_err) {
        if (controller.signal.aborted) return;
      }
      updateSSEBadge("connecting", "SSE: reconnecting");
      await new Promise((resolve) => setTimeout(resolve, backoffMs));
      backoffMs = Math.min(backoffMs * 2, 5000);
    }
  }

  function ensureRealtimeStream() {
    if (!realtimeEnabled) return;
    const token = sessionStorage.getItem("xtwin_web_token") || "";
    if (token) {
      if (sseSource) {
        sseSource.close();
        sseSource = null;
      }
      if (sseFetchAbort) return;
      sseFetchAbort = new AbortController();
      runBearerSSELoop(token, sseFetchAbort);
      return;
    }
    if (sseFetchAbort) {
      sseFetchAbort.abort();
      sseFetchAbort = null;
    }
    if (sseSource || typeof EventSource === "undefined") return;
    updateSSEBadge("connecting", "SSE: connecting");
    const es = new EventSource("/api/v1/events/stream");
    es.onopen = () => updateSSEBadge("live", "SSE: live");
    es.onerror = () => updateSSEBadge("connecting", "SSE: reconnecting");
    es.addEventListener("xtwin_change", (ev) => {
      recordSSEEvent(ev.data);
      scheduleRealtimeRefresh();
    });
    es.onmessage = (ev) => {
      recordSSEEvent(ev.data);
      scheduleRealtimeRefresh();
    };
    sseSource = es;
  }

  window.addEventListener("beforeunload", closeRealtimeStream);

  async function refreshAll(manual = false) {
    if (isRefreshing) return;
    isRefreshing = true;
    const btn = $("btn-refresh");
    if (btn) {
      btn.disabled = true;
      btn.textContent = t("btn_refreshing");
    }
    showError("");
    try {
      await Promise.all([loadOverview(), loadHostWorkspaces(), loadUsage(), loadAttentionInbox()]);
      if (activeTab === "tasks") await loadTasksAndScheduled();
      if (activeTab === "approvals") await loadApprovals();
      if (activeTab === "why") await loadAudit();
      if (activeTab === "reliability") await loadReliability();
      if (activeTab === "knowledge") await loadKnowledge();
      if (activeTab === "doctor") await loadDoctorAndJobs();
      if (activeTab === "audit") await loadAudit();
      if (manual) showToast(t("toast_refreshed"), "ok");
    } catch (e) {
      showError(e.message);
    } finally {
      isRefreshing = false;
      if (btn) {
        btn.disabled = false;
        btn.textContent = t("btn_refresh");
      }
    }
  }

  function activeEditorSlotsForTab(tab) {
    if (tab === "inbox") return ["inbox-draft"];
    if (tab === "approvals") return ["approvals-draft"];
    if (tab === "chat") return ["chat-composer"];
    return [];
  }

  function mountChatComposer() {
    const host = $("chat-editor-host");
    if (!host) return null;
    return XTwinUI.mountCodeEditor(host, {
      slotKey: "chat-composer",
      lang: "markdown",
      compact: true,
      fill: false,
      showStatusBar: false,
      wrap: true,
      indentOnTab: false,
      submitOnEnter: true,
      isDraft: false,
      placeholder: t("ph_chat_input"),
      onSubmit: () => $("chat-form").requestSubmit(),
    });
  }

  function switchTab(tab, updateHash = true) {
    if (!VALID_TABS.has(tab)) tab = "inbox";
    activeTab = tab;
    if (updateHash && location.hash !== "#" + tab) {
      history.replaceState(null, "", "#" + tab);
    }
    document.querySelectorAll(".nav-item").forEach((b) => {
      b.classList.toggle("active", b.dataset.tab === tab);
    });
    document.querySelectorAll(".panel").forEach((p) => {
      p.classList.toggle("active", p.id === "tab-" + tab);
    });
    XTwinUI.EditorPool.suspendExcept(activeEditorSlotsForTab(tab));
    applyI18n();
    if (tab === "inbox") loadAttentionInbox().catch((e) => showError(e.message));
    if (tab === "chat") mountChatComposer();
    if (tab === "tasks") loadTasksAndScheduled().catch((e) => showError(e.message));
    if (tab === "approvals") loadApprovals().catch((e) => showError(e.message));
    if (tab === "why") loadAudit().catch((e) => showError(e.message));
    if (tab === "reliability") loadReliability().catch((e) => showError(e.message));
    if (tab === "knowledge") loadKnowledge().catch((e) => showError(e.message));
    if (tab === "usage") loadUsage().catch((e) => showError(e.message));
    if (tab === "doctor") loadDoctorAndJobs().catch((e) => showError(e.message));
    if (tab === "audit") loadAudit().catch((e) => showError(e.message));
  }

  function openTokenModal() {
    $("token-input").value = sessionStorage.getItem("xtwin_web_token") || "";
    $("token-modal").classList.remove("hidden");
    $("token-input").focus();
  }

  function closeTokenModal() {
    $("token-modal").classList.add("hidden");
  }

  function submitReconcileModal() {
    const id = reconcilingEffectId;
    const to = $("reconcile-to").value;
    const evidence = $("reconcile-evidence").value.trim();
    if (!id) return;
    if (!evidence) {
      showError(t("reconcile_need_evidence"));
      $("reconcile-evidence").focus();
      return;
    }
    const saveBtn = $("reconcile-save");
    saveBtn.disabled = true;
    (async () => {
      try {
        showError("");
        await api(`/api/v1/effects/${encodeURIComponent(id)}/reconcile`, {
          method: "POST",
          body: JSON.stringify({ to, evidence }),
        });
        closeReconcileModal();
        showToast(t("toast_action_done"), "ok");
        await refreshAll();
      } catch (e) {
        showError(e.message);
      } finally {
        saveBtn.disabled = false;
      }
    })();
  }

  function submitTokenModal() {
    const val = $("token-input").value.trim();
    if (val) sessionStorage.setItem("xtwin_web_token", val);
    else sessionStorage.removeItem("xtwin_web_token");
    closeRealtimeStream();
    closeTokenModal();
    refreshAll();
  }

  // Modal keyboard & backdrop ergonomics
  window.addEventListener("keydown", (ev) => {
    if (ev.key === "Escape") {
      if (!$("confirm-modal").classList.contains("hidden")) closeConfirmModal();
      else if (!$("reconcile-modal").classList.contains("hidden")) closeReconcileModal();
      else if (!$("token-modal").classList.contains("hidden")) closeTokenModal();
    }
  });
  ["confirm-modal", "reconcile-modal", "token-modal"].forEach((id) => {
    const backdrop = $(id);
    if (!backdrop) return;
    backdrop.addEventListener("click", (ev) => {
      if (ev.target !== backdrop) return;
      if (id === "confirm-modal") closeConfirmModal();
      if (id === "reconcile-modal") closeReconcileModal();
      if (id === "token-modal") closeTokenModal();
    });
  });

  $("token-input").addEventListener("keydown", (ev) => {
    if (ev.key === "Enter") {
      ev.preventDefault();
      submitTokenModal();
    }
  });
  $("reconcile-evidence").addEventListener("keydown", (ev) => {
    if (ev.key === "Enter") {
      ev.preventDefault();
      submitReconcileModal();
    }
  });

  // Wire UI listeners
  $("nav").addEventListener("click", (ev) => {
    const btn = ev.target.closest(".nav-item");
    if (btn && btn.dataset.tab) switchTab(btn.dataset.tab);
  });

  window.addEventListener("hashchange", () => {
    const hashTab = location.hash.replace(/^#/, "");
    if (VALID_TABS.has(hashTab) && hashTab !== activeTab) {
      switchTab(hashTab, false);
    }
  });

  $("inbox-goto-chat").onclick = () => switchTab("chat");
  $("inbox-goto-route").onclick = () => switchTab("route");
  $("btn-refresh").onclick = () => refreshAll(true);
  $("btn-lang").onclick = () => {
    lang = lang === "zh" ? "en" : "zh";
    localStorage.setItem("xtwin_lang", lang);
    applyI18n();
    mountChatComposer();
    renderInboxView();
    renderApprovalsView();
    renderTasksTable();
    renderScheduledTable();
    renderEffectsTable();
    renderDeferredTable();
    renderKBNotesTable();
    renderKBDraftsTable();
    renderDoctorAndJobs();
    renderAuditTable();
  };
  $("btn-token").onclick = () => openTokenModal();
  $("token-cancel").onclick = () => closeTokenModal();
  $("token-save").onclick = submitTokenModal;

  $("confirm-cancel").onclick = () => closeConfirmModal();
  $("confirm-ok").onclick = () => {
    const cb = confirmCallback;
    closeConfirmModal();
    if (typeof cb === "function") cb();
  };

  $("top-channels").onclick = () => switchTab("doctor");

  const peerSelect = $("peer-select");
  if (peerSelect) {
    peerSelect.onchange = (ev) => {
      const targetUrl = ev.target.value;
      const curUrl = peerSelect.dataset.currentUrl || "";
      if (targetUrl && targetUrl !== curUrl && /^https?:\/\//i.test(targetUrl)) {
        window.open(targetUrl, "_blank", "noopener,noreferrer");
      }
      if (curUrl) peerSelect.value = curUrl;
    };
  }

  $("executor-select").onchange = async (ev) => {
    try {
      showError("");
      await api("/api/gate", { method: "POST", body: JSON.stringify({ executor_type: ev.target.value }) });
      await loadOverview();
      if (activeTab === "audit") await loadAudit();
      showToast(t("toast_updated"), "ok");
    } catch (e) {
      showError(e.message);
    }
  };

  $("gate-select").onchange = async (ev) => {
    try {
      showError("");
      await api("/api/gate", { method: "POST", body: JSON.stringify({ mode: ev.target.value }) });
      await loadOverview();
      showToast(t("toast_updated"), "ok");
    } catch (e) {
      showError(e.message);
    }
  };

  $("btn-pause").onclick = () => {
    const nextPaused = !currentPaused;
    const doToggle = async () => {
      try {
        showError("");
        await api("/api/gate", { method: "POST", body: JSON.stringify({ paused: nextPaused }) });
        await loadOverview();
        showToast(t("toast_updated"), nextPaused ? "warn" : "ok");
      } catch (e) {
        showError(e.message);
      }
    };
    if (nextPaused) {
      openConfirmModal(t("confirm_pause_title"), t("confirm_pause_msg"), doToggle);
    } else {
      doToggle();
    }
  };

  // Master-detail search & bulk actions
  $("inbox-search").addEventListener("input", () => {
    state.inbox.query = $("inbox-search").value;
    state.inbox.page = 1;
    renderInboxView();
  });
  $("inbox-bulk-ignore").onclick = () => {
    const ids = Array.from(state.inbox.bulkSelected);
    if (!ids.length) return;
    const map = new Map(state.inbox.items.map((it) => [it.id, it]));
    openConfirmModal(t("confirm_bulk_title"), t("confirm_bulk_msg", { n: ids.length }), () =>
      runBulkIgnore(ids, map, refreshAll)
    );
  };

  $("approvals-search").addEventListener("input", () => {
    state.approvals.query = $("approvals-search").value;
    state.approvals.page = 1;
    renderApprovalsView();
  });
  $("approval-kind-filter").onchange = () => {
    state.approvals.page = 1;
    renderApprovalsView();
  };
  $("approval-filter").onchange = () => {
    state.approvals.page = 1;
    state.approvals.bulkSelected.clear();
    loadApprovals().catch((e) => showError(e.message));
  };
  $("approvals-bulk-ignore").onclick = () => {
    const ids = Array.from(state.approvals.bulkSelected);
    if (!ids.length) return;
    const map = new Map(state.approvals.items.map((apr) => [apr.id, apr]));
    openConfirmModal(t("confirm_bulk_title"), t("confirm_bulk_msg", { n: ids.length }), () =>
      runBulkIgnore(ids, map, refreshAll)
    );
  };

  $("tasks-search").addEventListener("input", () => {
    state.tasks.query = $("tasks-search").value;
    state.tasks.page = 1;
    renderTasksTable();
  });
  $("tasks-filter").onchange = () => {
    state.tasks.page = 1;
    loadTasksAndScheduled().catch((e) => showError(e.message));
  };
  $("scheduled-filter").onchange = () => {
    state.scheduled.page = 1;
    loadTasksAndScheduled().catch((e) => showError(e.message));
  };

  $("why-form").onsubmit = (ev) => {
    ev.preventDefault();
    runWhyLookup();
  };
  $("route-dryrun-form").onsubmit = (ev) => runRouteDryRun(ev);

  $("effects-search").addEventListener("input", () => {
    state.effects.query = $("effects-search").value;
    state.effects.page = 1;
    renderEffectsTable();
  });
  $("effect-filter").onchange = () => {
    state.effects.page = 1;
    loadReliability().catch((e) => showError(e.message));
  };
  $("deferred-dryrun").onclick = () => runDeferredReplay(true);
  $("deferred-replay").onclick = () => {
    openConfirmModal(t("confirm_replay_title"), t("confirm_replay_msg"), () => runDeferredReplay(false));
  };
  $("reconcile-cancel").onclick = () => closeReconcileModal();
  $("reconcile-save").onclick = submitReconcileModal;

  $("kb-search-form").onsubmit = (ev) => runKBSearch(ev);
  $("kb-sync-btn").onclick = () => runKBSync();
  $("kb-lint-btn").onclick = () => runKBLint();
  $("kb-draft-filter").onchange = () => {
    state.kbDrafts.page = 1;
    loadKnowledge().catch((e) => showError(e.message));
  };
  let kbFilterTimer = null;
  $("kb-notes-search").addEventListener("input", () => {
    clearTimeout(kbFilterTimer);
    kbFilterTimer = setTimeout(() => {
      state.kbNotes.page = 1;
      loadKBNotes().catch((e) => showError(e.message));
    }, 200);
  });
  $("kb-notes-status").onchange = () => {
    state.kbNotes.page = 1;
    loadKBNotes().catch((e) => showError(e.message));
  };

  $("usage-month").onchange = () => loadUsage().catch((e) => showError(e.message));

  $("audit-filter-form").onsubmit = (ev) => {
    ev.preventDefault();
    state.audit.page = 1;
    loadAudit().catch((e) => showError(e.message));
  };
  $("audit-reset-btn").onclick = () => {
    $("audit-q").value = "";
    $("audit-actor").value = "";
    $("audit-action").value = "";
    $("audit-status").value = "";
    state.audit.page = 1;
    loadAudit().catch((e) => showError(e.message));
  };

  $("chat-clear").onclick = () => {
    const feed = $("chat-feed");
    clearEl(feed);
    feed.appendChild(el("div", "chat-empty muted", t("chat_empty")));
  };

  $("chat-form").onsubmit = async (ev) => {
    ev.preventDefault();
    const ce = mountChatComposer();
    const text = ce ? ce.getValue().trim() : "";
    if (!text) return;
    if (ce) ce.setValue("");
    createChatMsgNode("user", text);
    const botBubble = createChatMsgNode("bot", t("chat_streaming"), "", null, true);
    const sendBtn = $("chat-send");
    sendBtn.disabled = true;
    try {
      showError("");
      const headers = { "Content-Type": "application/json", Accept: "text/event-stream, application/json" };
      const token = sessionStorage.getItem("xtwin_web_token") || "";
      if (token) {
        headers["Authorization"] = "Bearer " + token;
      } else {
        const csrf = getCookie("xtwin_csrf");
        if (csrf) headers["X-XTwin-CSRF"] = csrf;
      }

      const resp = await fetch("/api/chat", {
        method: "POST",
        headers,
        credentials: "same-origin",
        body: JSON.stringify({ text, stream: true }),
      });

      if (resp.status === 401) {
        openTokenModal();
        throw new Error("Unauthorized (set XTWIN_WEB_TOKEN)");
      }
      const ctype = (resp.headers.get("Content-Type") || "").toLowerCase();
      if (!ctype.includes("text/event-stream")) {
        const data = await resp.json().catch(() => ({ ok: false, error: `HTTP ${resp.status}` }));
        if (!resp.ok || data.ok === false) throw new Error(data.error || `HTTP ${resp.status}`);
        const r = data.result || {};
        const routeAgent = (r.route && r.route.agent_name) || r.status || "kernel";
        const meta = `agent=${routeAgent} · status=${r.status} · ${r.duration_ms || 0}ms · ${r.request_id || ""}`;
        const att = r.attention || (r.dispatch && r.dispatch.attention) || null;
        setChatMsgContent(botBubble, "bot", r.reply || JSON.stringify(r), meta, att, false);
      } else {
        const reader = resp.body.getReader();
        const decoder = new TextDecoder();
        let buf = "";
        let finalSet = false;
        const progressLines = [];
        while (true) {
          const { value, done } = await reader.read();
          if (done) break;
          buf += decoder.decode(value, { stream: true });
          const frames = buf.split("\n\n");
          buf = frames.pop() || "";
          for (let i = 0; i < frames.length; i++) {
            const frame = frames[i];
            if (!frame.trim() || frame.startsWith(":")) continue;
            let evName = "message";
            let dataStr = "";
            frame.split("\n").forEach((ln) => {
              if (ln.startsWith("event:")) evName = ln.slice(6).trim();
              else if (ln.startsWith("data:")) dataStr += (dataStr ? "\n" : "") + ln.slice(5).trim();
            });
            if (!dataStr) continue;
            let payload = null;
            try { payload = JSON.parse(dataStr); } catch (_) { continue; }
            if (evName === "progress") {
              if (payload.status) progressLines.push(payload.status);
              setChatMsgContent(botBubble, "bot", progressLines.join("\n") || t("chat_streaming"), "", null, true);
              $("chat-feed").scrollTop = $("chat-feed").scrollHeight;
            } else if (evName === "error") {
              finalSet = true;
              setChatMsgContent(botBubble, "bot", `Error: ${payload.error || "failed"}`, "blocked / failed", null, false);
            } else if (evName === "result") {
              finalSet = true;
              const r = payload.result || {};
              const routeAgent = (r.route && r.route.agent_name) || r.status || "kernel";
              const meta = `agent=${routeAgent} · status=${r.status} · ${r.duration_ms || 0}ms · ${r.request_id || ""}`;
              const att = r.attention || (r.dispatch && r.dispatch.attention) || null;
              setChatMsgContent(botBubble, "bot", r.reply || JSON.stringify(r), meta, att, false);
            }
          }
        }
        if (!finalSet) {
          setChatMsgContent(botBubble, "bot", progressLines.join("\n") || "done", "", null, false);
        }
      }
      await Promise.all([loadUsage(), loadAttentionInbox()]);
    } catch (e) {
      setChatMsgContent(botBubble, "bot", `Error: ${e.message}`, "blocked / failed", null, false);
    } finally {
      sendBtn.disabled = false;
      const composer = mountChatComposer();
      if (composer) composer.focus();
      $("chat-feed").scrollTop = $("chat-feed").scrollHeight;
    }
  };

  $("sec-form").onsubmit = async (ev) => {
    ev.preventDefault();
    const btn = $("sec-run");
    btn.disabled = true;
    try {
      showError("");
      const data = await api("/api/security/scan", {
        method: "POST",
        body: JSON.stringify({
          path: $("sec-path").value.trim(),
          with_llm: $("sec-llm").checked,
        }),
      });
      const rep = data.report || {};
      $("sec-result").classList.remove("hidden");

      const sum = $("sec-summary");
      clearEl(sum);
      const scannedCount = (rep.stats && rep.stats.files_scanned) || 0;
      if (scannedCount === 0) {
        sum.appendChild(el("span", "pill", "empty (0 files)"));
      } else {
        sum.appendChild(el("span", pillClass(rep.verdict), `verdict: ${rep.verdict}`));
      }
      sum.appendChild(el("span", "pill", `risk_score: ${rep.risk_score}/100`));
      sum.appendChild(el("span", "pill", `files: ${scannedCount}`));
      sum.appendChild(el("span", "pill", `redlines: ${(rep.stats && rep.stats.redline_hits) || 0}`));
      sum.appendChild(el("span", "pill", `denoised: ${(rep.stats && rep.stats.denoised_hits) || 0}`));
      if (rep.llm_review && rep.llm_review.enabled) {
        const llmText = rep.llm_review.error
          ? `LLM error: ${rep.llm_review.error}`
          : `LLM: ${rep.llm_review.consistency} — ${rep.llm_review.summary || ""}`;
        sum.appendChild(el("div", "muted", llmText));
      }

      const tbody = $("sec-findings-body");
      clearEl(tbody);
      const findings = Array.isArray(rep.findings) ? rep.findings : [];
      if (!findings.length) {
        const tr = el("tr");
        const msg = scannedCount === 0
          ? (lang === "zh" ? "目标目录为空，未发现可扫描文件（可点击上方 agents/ 或输入插件路径）" : "No scannable files found in target directory (try agents/ or a plugin path)")
          : (lang === "zh" ? "扫描完成 — 未检出风险项" : "Clean — zero findings.");
        const td = el("td", "muted", msg);
        td.colSpan = 5;
        tr.appendChild(td);
        tbody.appendChild(tr);
      } else {
        findings.forEach((f) => {
          const tr = el("tr");
          tr.appendChild(el("td", "mono", f.redline ? `${f.rule_id} [REDLINE]` : f.rule_id));
          const sevTd = el("td", "col-nowrap");
          sevTd.appendChild(el("span", pillClass(f.severity), f.denoised ? `${f.severity} (denoised)` : f.severity));
          tr.appendChild(sevTd);
          tr.appendChild(el("td", "mono", `${f.file}:${f.line}`));
          tr.appendChild(el("td", "mono muted", f.file_role));
          tr.appendChild(el("td", "", f.message));
          tbody.appendChild(tr);
        });
      }
    } catch (e) {
      showError(e.message);
    } finally {
      btn.disabled = false;
    }
  };

  // Boot: restore URL hash tab and load initial data.
  const initialHash = location.hash.replace(/^#/, "");
  if (VALID_TABS.has(initialHash)) {
    activeTab = initialHash;
    document.querySelectorAll(".nav-item").forEach((b) => {
      b.classList.toggle("active", b.dataset.tab === initialHash);
    });
    document.querySelectorAll(".panel").forEach((p) => {
      p.classList.toggle("active", p.id === "tab-" + initialHash);
    });
  }
  applyI18n();
  mountChatComposer();
  XTwinUI.EditorPool.suspendExcept(activeEditorSlotsForTab(activeTab));
  refreshAll();
})();
