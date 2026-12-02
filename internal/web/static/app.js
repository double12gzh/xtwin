(() => {
  const I18N = {
    zh: {
      nav_chat: "对话与总览",
      nav_approvals: "审批队列",
      nav_reliability: "可靠性 / Outbox",
      nav_knowledge: "知识库 / KB",
      nav_usage: "Token 预算",
      nav_security: "安全审计",
      nav_doctor: "健康与巡检",
      nav_audit: "审计日志",
      btn_token: "令牌",
      btn_refresh: "刷新",
      btn_send: "发送",
      btn_cancel: "取消",
      btn_save: "保存并刷新",
      label_gate: "闸门",
      label_executor: "执行器",
      kpi_agents: "智能体角色",
      kpi_pending: "待处理审批",
      kpi_plugins: "插件 / MCP",
      kpi_budget: "本月已用 / 上限",
      chat_title: "实时微内核对话",
      chat_empty: "输入消息或点击上方斜杠命令（如 /status、/help、/remember）测试完整微内核链路。",
      usage_spend: "本月花费 (USD)",
      usage_projected: "月底线性预测",
      usage_tokens: "总 Token (缓存命中)",
      usage_hardstop: "预算硬熔断",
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
      kb_drafts_title: "知识草稿队列 (Drafts)",
      kb_disabled_notice: "当前工作区未启用知识库（可在 config.yaml 设置 knowledge.enabled: true）。",
      token_modal_title: "Web 控制台访问令牌",
      token_modal_desc: "当服务端配置了 XTWIN_WEB_TOKEN 时，请输入 Bearer Token（仅保存在当前标签页 sessionStorage）。",
      no_items: "暂无记录",
      pause: "暂停",
      resume: "恢复",
      dry_run: "演练 (Dry-Run)",
    },
    en: {
      nav_chat: "Overview & Chat",
      nav_approvals: "Approvals",
      nav_reliability: "Reliability / Outbox",
      nav_knowledge: "Knowledge Base",
      nav_usage: "Token Budget",
      nav_security: "Security Audit",
      nav_doctor: "Doctor & Jobs",
      nav_audit: "Audit Trail",
      btn_token: "Token",
      btn_refresh: "Refresh",
      btn_send: "Send",
      btn_cancel: "Cancel",
      btn_save: "Save & Reload",
      label_gate: "Gate",
      label_executor: "Executor",
      kpi_agents: "Agents",
      kpi_pending: "Pending Approvals",
      kpi_plugins: "Plugins / MCP",
      kpi_budget: "Monthly Spend / Cap",
      chat_title: "Live Microkernel Chat",
      chat_empty: "Send a message or click a slash command chip (/status, /help, /remember) to run the full pipeline.",
      usage_spend: "Monthly Spend (USD)",
      usage_projected: "Linear Month-End Forecast",
      usage_tokens: "Total Tokens (Cache Read)",
      usage_hardstop: "Hard Stop",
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
      kb_drafts_title: "Knowledge Draft Queue",
      kb_disabled_notice: "Knowledge engine is disabled in this workspace (set knowledge.enabled: true in config.yaml).",
      token_modal_title: "Web Console Access Token",
      token_modal_desc: "Enter the XTWIN_WEB_TOKEN Bearer secret when enabled (stored only in sessionStorage).",
      no_items: "No records found",
      pause: "Pause",
      resume: "Resume",
      dry_run: "Dry-Run",
    },
  };

  let lang = localStorage.getItem("xtwin_lang") || "zh";
  let activeTab = "chat";
  let currentPaused = false;
  let defaultPluginsDir = "";
  let realtimeEnabled = false;
  let sseSource = null;
  let sseFetchAbort = null;
  let sseRefreshTimer = null;
  let reconcilingEffectId = "";

  const $ = (id) => document.getElementById(id);

  function t(key) {
    return (I18N[lang] && I18N[lang][key]) || key;
  }

  function applyI18n() {
    document.querySelectorAll("[data-i18n]").forEach((el) => {
      el.textContent = t(el.dataset.i18n);
    });
    const activeNav = document.querySelector(".nav-item.active [data-i18n]");
    if (activeNav) $("page-title").textContent = activeNav.textContent;
    $("btn-pause").textContent = currentPaused ? t("resume") : t("pause");
  }

  function showError(msg) {
    const el = $("banner-error");
    if (!msg) {
      el.classList.add("hidden");
      el.textContent = "";
      return;
    }
    el.textContent = msg;
    el.classList.remove("hidden");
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

  function pillClass(state) {
    const s = String(state || "").toLowerCase();
    if (["healthy", "safe", "passed", "ok", "approved", "resolved_by_owner", "succeeded", "published", "promoted"].includes(s)) return "pill pill-ok";
    if (["warning", "attention_required", "pending", "pending_approval", "pending_review", "deferred", "uncertain", "unknown", "running", "draft", "stale"].includes(s)) return "pill pill-warn";
    if (["danger", "high_risk", "critical", "high", "rejected", "denied", "blocked", "error", "dropped", "expired_note", "broken_wikilink"].includes(s)) return "pill pill-danger";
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

  function clearEl(el) {
    while (el.firstChild) el.removeChild(el.firstChild);
  }

  function el(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  }

  async function loadOverview() {
    const data = await api("/api/overview");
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
    } else if (realtimeEnabled) {
      realtimeEnabled = false;
      closeRealtimeStream();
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
        $("chat-input").value = cmd;
        $("chat-input").focus();
      };
      chips.appendChild(b);
    });
    agents.forEach((a) => {
      if (!a.route_prefix) return;
      const b = el("button", "chip", `${a.route_prefix} (${a.name})`);
      b.type = "button";
      b.onclick = () => {
        $("chat-input").value = a.route_prefix + " ";
        $("chat-input").focus();
      };
      chips.appendChild(b);
    });
  }

  async function loadUsage() {
    const monthVal = $("usage-month").value;
    const qs = monthVal ? `?month=${encodeURIComponent(monthVal)}` : "";
    const data = await api("/api/usage" + qs);
    const s = data.summary || {};
    if (!$("usage-month").value && s.month) $("usage-month").value = s.month;

    const spendStr = `$${Number(s.total_cost_usd || 0).toFixed(4)}`;
    const limitStr = s.monthly_limit_usd > 0 ? `$${Number(s.monthly_limit_usd).toFixed(2)}` : "∞";
    $("kpi-budget").textContent = `${spendStr} / ${limitStr}`;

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
      const tr = el("tr");
      const td = el("td", "muted", t("no_items"));
      td.colSpan = 6;
      tr.appendChild(td);
      tbody.appendChild(tr);
      return;
    }
    rows.forEach((r) => {
      const tr = el("tr");
      [r.agent_name, r.calls, r.prompt_tokens, r.cache_read_tokens, r.completion_tokens, `$${Number(r.cost_usd || 0).toFixed(4)}`].forEach((v) => {
        tr.appendChild(el("td", "mono", v));
      });
      tbody.appendChild(tr);
    });
  }

  async function loadApprovals() {
    const status = $("approval-filter").value;
    const qs = status ? `?status=${encodeURIComponent(status)}` : "";
    const data = await api("/api/approvals" + qs);
    const list = $("approvals-list");
    clearEl(list);
    const items = Array.isArray(data.items) ? data.items : [];
    if (!items.length) {
      list.appendChild(el("div", "muted", t("no_items")));
      return;
    }
    items.forEach((apr) => {
      const box = el("div", "approval-item");
      const left = el("div");
      const head = el("div", "row-gap");
      head.appendChild(el("span", "mono", apr.id));
      head.appendChild(el("span", pillClass(apr.status), apr.status));
      head.appendChild(el("span", "pill", apr.target_agent || "-"));
      left.appendChild(head);
      left.appendChild(el("div", "", apr.subject || "(no subject)"));
      left.appendChild(el("div", "muted mono", `${apr.kind} · ${formatLocalTime(apr.created_at)}`));
      let draftEditor = null;
      let optionSelect = null;
      let origDraft = "";
      if (apr.status === "pending" && apr.payload_json) {
        try {
          const parsed = JSON.parse(apr.payload_json);
          if (parsed && parsed.question) {
            left.appendChild(el("div", "muted", parsed.question));
          }
          if (parsed && Array.isArray(parsed.options) && parsed.options.length > 0) {
            optionSelect = el("select", "input");
            parsed.options.forEach((opt) => {
              const o = el("option", "", String(opt));
              o.value = String(opt);
              optionSelect.appendChild(o);
            });
            left.appendChild(optionSelect);
          }
          if (apr.kind === "draft_reply" && parsed && typeof parsed.draft_reply === "string") {
            origDraft = parsed.draft_reply;
            draftEditor = el("textarea", "input", "");
            draftEditor.rows = 3;
            draftEditor.value = origDraft;
            left.appendChild(draftEditor);
          }
        } catch (_) {
          // Ignore malformed payload_json in UI list rendering.
        }
      }
      box.appendChild(left);

      if (apr.status === "pending") {
        const actions = el("div", "row-gap");
        const specs =
          apr.kind === "draft_reply"
            ? [
                { act: "send_draft_reply", label: "Send Reply", cls: "btn btn-ok btn-sm" },
                { act: "convert_draft_to_task", label: "Convert to Task", cls: "btn btn-secondary btn-sm" },
                { act: "ignore_draft", label: "Ignore", cls: "btn btn-danger btn-sm" },
              ]
            : [
                { act: "approve", label: "Approve", cls: "btn btn-ok btn-sm" },
                { act: "defer", label: "Defer", cls: "btn btn-secondary btn-sm" },
                { act: "reject", label: "Reject", cls: "btn btn-danger btn-sm" },
              ];
        specs.forEach((spec) => {
          const btn = el("button", spec.cls, spec.label);
          btn.onclick = async () => {
            btn.disabled = true;
            try {
              showError("");
              const body = { action: spec.act };
              if (spec.act === "send_draft_reply" && draftEditor && draftEditor.value !== origDraft) {
                body.edited_draft_reply = draftEditor.value;
              }
              if (optionSelect && optionSelect.value) {
                body.selected_option = optionSelect.value;
              }
              await api(`/api/approvals/${encodeURIComponent(apr.id)}/decide`, {
                method: "POST",
                body: JSON.stringify(body),
              });
              await Promise.all([loadApprovals(), loadOverview(), loadAudit()]);
            } catch (e) {
              btn.disabled = false;
              showError(e.message);
            }
          };
          actions.appendChild(btn);
        });
        box.appendChild(actions);
      } else if (apr.decided_by) {
        box.appendChild(el("span", "muted mono", `${apr.decided_by}`));
      }
      list.appendChild(box);
    });
  }

  async function loadDoctorAndJobs() {
    const [doc, jobsRes] = await Promise.all([api("/api/doctor"), api("/api/jobs")]);
    const overall = $("doctor-overall");
    overall.textContent = doc.overall_state || "-";
    overall.className = pillClass(doc.overall_state);

    const grid = $("doctor-grid");
    clearEl(grid);
    (doc.checks || []).forEach((c) => {
      const card = el("div", "health-card");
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
    const jobs = Array.isArray(jobsRes.jobs) ? jobsRes.jobs : [];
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

  function appendEmptyRow(tbody, colSpan, message) {
    const tr = el("tr");
    const td = el("td", "muted", message || t("no_items"));
    td.colSpan = colSpan;
    tr.appendChild(td);
    tbody.appendChild(tr);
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

  async function loadReliability() {
    const status = $("effect-filter").value || "uncertain";
    const [effRes, defRes] = await Promise.all([
      api(`/api/v1/effects?status=${encodeURIComponent(status)}&limit=50`),
      api("/api/v1/deferred?limit=50"),
    ]);

    const effBody = $("effects-body");
    clearEl(effBody);
    const effects = Array.isArray(effRes.items) ? effRes.items : [];
    if (!effects.length) {
      appendEmptyRow(effBody, 6);
    } else {
      effects.forEach((eff) => {
        const tr = el("tr");
        tr.appendChild(el("td", "mono", eff.id));
        tr.appendChild(el("td", "mono", eff.effect_kind || "-"));
        const stTd = el("td");
        stTd.appendChild(el("span", pillClass(eff.status), eff.status || "-"));
        tr.appendChild(stTd);
        tr.appendChild(el("td", "mono", `${eff.attempt_count || 0}/${eff.max_attempts || 0}`));
        tr.appendChild(el("td", "mono muted", formatLocalTime(eff.updated_at || eff.created_at)));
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

    const defBody = $("deferred-body");
    clearEl(defBody);
    const deferred = Array.isArray(defRes.items) ? defRes.items : [];
    if (!deferred.length) {
      appendEmptyRow(defBody, 6);
    } else {
      deferred.forEach((item) => {
        const tr = el("tr");
        tr.appendChild(el("td", "mono", item.id));
        tr.appendChild(el("td", "mono", item.source || "-"));
        tr.appendChild(el("td", "mono", item.external_event_id || "-"));
        tr.appendChild(el("td", "", item.defer_reason || "-"));
        tr.appendChild(el("td", "mono", item.attempts || 0));
        tr.appendChild(el("td", "mono muted", formatLocalTime(item.expires_at)));
        defBody.appendChild(tr);
      });
    }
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
    } catch (e) {
      showError(e.message);
    } finally {
      dryBtn.disabled = false;
      runBtn.disabled = false;
    }
  }

  function setKnowledgeDisabledUI(disabled) {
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

  async function loadKnowledge() {
    const status = $("kb-draft-filter").value;
    const qs = status ? `?status=${encodeURIComponent(status)}&limit=50` : "?limit=50";
    const tbody = $("kb-drafts-body");
    try {
      const data = await api("/api/v1/kb/drafts" + qs);
      setKnowledgeDisabledUI(false);
      clearEl(tbody);
      const items = Array.isArray(data.items) ? data.items : [];
      if (!items.length) {
        appendEmptyRow(tbody, 6);
        return;
      }
      items.forEach((d) => {
        const tr = el("tr");
        tr.appendChild(el("td", "mono", d.id));
        tr.appendChild(el("td", "mono", d.vault_id || "-"));
        tr.appendChild(el("td", "mono", `${d.draft_rel_path || "-"} -> ${d.target_rel_path || "-"}`));
        const stTd = el("td");
        stTd.appendChild(el("span", pillClass(d.status), d.status || "-"));
        tr.appendChild(stTd);
        tr.appendChild(el("td", "mono", d.approval_id || "-"));
        tr.appendChild(el("td", "mono muted", d.created_by || "-"));
        tbody.appendChild(tr);
      });
    } catch (e) {
      if (isKnowledgeDisabledError(e)) {
        setKnowledgeDisabledUI(true);
        clearEl(tbody);
        appendEmptyRow(tbody, 6, t("kb_disabled_notice"));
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
          const sevTd = el("td");
          sevTd.appendChild(el("span", pillClass(iss.severity), iss.severity || "-"));
          tr.appendChild(sevTd);
          tr.appendChild(el("td", "mono", iss.kind || "-"));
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

  async function loadAudit() {
    const data = await api("/api/audit?limit=40");
    const tbody = $("audit-body");
    clearEl(tbody);
    const items = Array.isArray(data.items) ? data.items : [];
    if (!items.length) {
      const tr = el("tr");
      const td = el("td", "muted", t("no_items"));
      td.colSpan = 7;
      tr.appendChild(td);
      tbody.appendChild(tr);
      return;
    }
    items.forEach((a) => {
      const tr = el("tr");
      tr.appendChild(el("td", "mono muted", formatLocalTime(a.created_at)));
      tr.appendChild(el("td", "mono", a.actor || "-"));
      tr.appendChild(el("td", "mono", a.action || "-"));
      tr.appendChild(el("td", "mono", a.target || "-"));
      const stTd = el("td");
      stTd.appendChild(el("span", pillClass(a.status), a.status || "-"));
      tr.appendChild(stTd);
      tr.appendChild(el("td", "", a.summary || ""));
      tr.appendChild(el("td", "mono muted", a.duration_ms || 0));
      tbody.appendChild(tr);
    });
  }

  function appendChatMsg(role, text, meta) {
    const feed = $("chat-feed");
    const empty = feed.querySelector(".chat-empty");
    if (empty) empty.remove();
    const div = el("div", role === "user" ? "msg msg-user" : "msg msg-bot", text);
    if (meta) div.appendChild(el("div", "msg-meta", meta));
    feed.appendChild(div);
    feed.scrollTop = feed.scrollHeight;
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
        const res = await fetch("/api/v1/events/stream", {
          headers: { Authorization: "Bearer " + token, Accept: "text/event-stream" },
          credentials: "same-origin",
          signal: controller.signal,
        });
        if (res.status === 401 || res.status === 403 || res.status === 501 || !res.ok || !res.body) {
          return;
        }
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
            if (frame.indexOf("data:") !== -1) {
              scheduleRealtimeRefresh();
            }
          }
        }
      } catch (_err) {
        if (controller.signal.aborted) return;
      }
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
    const es = new EventSource("/api/v1/events/stream");
    es.addEventListener("xtwin_change", () => scheduleRealtimeRefresh());
    es.onmessage = () => scheduleRealtimeRefresh();
    sseSource = es;
  }

  window.addEventListener("beforeunload", closeRealtimeStream);

  async function refreshAll() {
    showError("");
    try {
      await Promise.all([loadOverview(), loadUsage()]);
      if (activeTab === "approvals") await loadApprovals();
      if (activeTab === "reliability") await loadReliability();
      if (activeTab === "knowledge") await loadKnowledge();
      if (activeTab === "doctor") await loadDoctorAndJobs();
      if (activeTab === "audit") await loadAudit();
    } catch (e) {
      showError(e.message);
    }
  }

  function switchTab(tab) {
    activeTab = tab;
    document.querySelectorAll(".nav-item").forEach((b) => {
      b.classList.toggle("active", b.dataset.tab === tab);
    });
    document.querySelectorAll(".panel").forEach((p) => {
      p.classList.toggle("active", p.id === "tab-" + tab);
    });
    applyI18n();
    if (tab === "approvals") loadApprovals().catch((e) => showError(e.message));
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

  // Wire UI listeners
  $("nav").addEventListener("click", (ev) => {
    const btn = ev.target.closest(".nav-item");
    if (btn && btn.dataset.tab) switchTab(btn.dataset.tab);
  });

  $("btn-refresh").onclick = () => refreshAll();
  $("btn-lang").onclick = () => {
    lang = lang === "zh" ? "en" : "zh";
    localStorage.setItem("xtwin_lang", lang);
    applyI18n();
  };
  $("btn-token").onclick = () => openTokenModal();
  $("token-cancel").onclick = () => closeTokenModal();
  $("token-save").onclick = () => {
    const val = $("token-input").value.trim();
    if (val) sessionStorage.setItem("xtwin_web_token", val);
    else sessionStorage.removeItem("xtwin_web_token");
    closeRealtimeStream();
    closeTokenModal();
    refreshAll();
  };

  $("top-channels").onclick = () => switchTab("doctor");

  $("executor-select").onchange = async (ev) => {
    try {
      showError("");
      await api("/api/gate", { method: "POST", body: JSON.stringify({ executor_type: ev.target.value }) });
      await loadOverview();
      if (activeTab === "audit") await loadAudit();
    } catch (e) {
      showError(e.message);
    }
  };

  $("gate-select").onchange = async (ev) => {
    try {
      showError("");
      await api("/api/gate", { method: "POST", body: JSON.stringify({ mode: ev.target.value }) });
      await loadOverview();
    } catch (e) {
      showError(e.message);
    }
  };

  $("btn-pause").onclick = async () => {
    try {
      showError("");
      await api("/api/gate", { method: "POST", body: JSON.stringify({ paused: !currentPaused }) });
      await loadOverview();
    } catch (e) {
      showError(e.message);
    }
  };

  $("approval-filter").onchange = () => loadApprovals().catch((e) => showError(e.message));
  $("effect-filter").onchange = () => loadReliability().catch((e) => showError(e.message));
  $("deferred-dryrun").onclick = () => runDeferredReplay(true);
  $("deferred-replay").onclick = () => runDeferredReplay(false);
  $("reconcile-cancel").onclick = () => closeReconcileModal();
  $("reconcile-save").onclick = async () => {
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
    try {
      showError("");
      await api(`/api/v1/effects/${encodeURIComponent(id)}/reconcile`, {
        method: "POST",
        body: JSON.stringify({ to, evidence }),
      });
      closeReconcileModal();
      await Promise.all([loadReliability(), loadAudit()]);
    } catch (e) {
      showError(e.message);
    } finally {
      saveBtn.disabled = false;
    }
  };
  $("kb-search-form").onsubmit = (ev) => runKBSearch(ev);
  $("kb-sync-btn").onclick = () => runKBSync();
  $("kb-lint-btn").onclick = () => runKBLint();
  $("kb-draft-filter").onchange = () => loadKnowledge().catch((e) => showError(e.message));
  $("usage-month").onchange = () => loadUsage().catch((e) => showError(e.message));

  $("chat-form").onsubmit = async (ev) => {
    ev.preventDefault();
    const input = $("chat-input");
    const text = input.value.trim();
    if (!text) return;
    input.value = "";
    appendChatMsg("user", text);
    const sendBtn = $("chat-send");
    sendBtn.disabled = true;
    try {
      showError("");
      const data = await api("/api/chat", { method: "POST", body: JSON.stringify({ text }) });
      const r = data.result || {};
      const routeAgent = (r.route && r.route.agent_name) || r.status || "kernel";
      const meta = `agent=${routeAgent} · status=${r.status} · ${r.duration_ms || 0}ms · ${r.request_id || ""}`;
      appendChatMsg("bot", r.reply || JSON.stringify(r), meta);
      await loadUsage();
    } catch (e) {
      appendChatMsg("bot", `Error: ${e.message}`, "blocked / failed");
    } finally {
      sendBtn.disabled = false;
      input.focus();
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
          const sevTd = el("td");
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

  applyI18n();
  refreshAll();
})();
