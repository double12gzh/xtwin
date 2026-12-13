(() => {
  const I18N = {
    zh: {
      hub_title: "XTwin 多工作区总控视图",
      hub_sub: "只读聚合 · 物理强隔离 · 30s 一次性票据直达单区控制台",
      auto_refresh: "15s 自动刷新",
      btn_token: "令牌",
      btn_refresh: "刷新",
      btn_cancel: "取消",
      btn_save: "保存并刷新",
      btn_copy: "复制",
      btn_copied: "已复制",
      kpi_total: "发现工作区",
      kpi_running: "运行中进程",
      kpi_healthy: "完全健康",
      kpi_attention: "待人工决策总计",
      kpi_conflicts: "资源冲突",
      token_title: "登录 Hub 总控台",
      token_desc: "Hub 默认开启访问保护。可通过以下任一方式完成认证：",
      token_opt_login_title: "方式 1：生成 30 秒一次性免密链接",
      token_opt_recommended: "推荐",
      token_opt_login_desc: "在本机终端运行以下命令，打开输出的链接即可自动登录：",
      token_opt_bearer_title: "方式 2：粘贴 Hub Bearer Token",
      token_opt_bearer_desc: "运行下方命令查看令牌（或读取 ~/.xtwin/.hub-token / XTWIN_HUB_TOKEN，仅保存在当前标签页 sessionStorage）：",
      open_console: "票据免密打开控制台",
      console_disabled: "Web 未启用",
      k_label: "服务标签",
      k_runtime: "运行快照",
      k_source: "SSOT 源码",
      k_exec: "执行器 / 通道",
      k_gate: "安全闸门",
      k_web: "Web 地址",
      d_approvals: "待审批",
      d_effects: "不确定",
      d_deferred: "延迟",
      d_kb: "KB 笔记",
      d_spend: "本月花费",
      stale_bin: "二进制需重启",
      empty_ws: "未发现 XTwin 工作区。",
      empty_filter: "当前筛选条件下无匹配工作区（点击「发现工作区」显示全部）。",
      tile_jump_hint: "点击免密跳转控制台",
      err_network: "无法连接到本地 Hub 服务，请确认 xtwin hub serve 或 xtwin hub service 正在运行。",
    },
    en: {
      hub_title: "XTwin Multi-Workspace Hub",
      hub_sub: "Read-Only Aggregation · Strict Physical Isolation · 30s Single-Use Ticket Launch",
      auto_refresh: "Auto-refresh 15s",
      btn_token: "Token",
      btn_refresh: "Refresh",
      btn_cancel: "Cancel",
      btn_save: "Save & Refresh",
      btn_copy: "Copy",
      btn_copied: "Copied",
      kpi_total: "Workspaces",
      kpi_running: "Running Daemons",
      kpi_healthy: "Healthy",
      kpi_attention: "Total Attention",
      kpi_conflicts: "Conflicts",
      token_title: "Sign in to Hub Console",
      token_desc: "Hub APIs are protected by default. Sign in using either option:",
      token_opt_login_title: "Option 1: Mint a 30s single-use login URL",
      token_opt_recommended: "Recommended",
      token_opt_login_desc: "Run this command in your terminal and open the printed URL:",
      token_opt_bearer_title: "Option 2: Paste Hub Bearer Token",
      token_opt_bearer_desc: "Reveal the token via CLI (or read ~/.xtwin/.hub-token / XTWIN_HUB_TOKEN; stored only in sessionStorage):",
      open_console: "Open Console (30s Ticket)",
      console_disabled: "Web Disabled",
      k_label: "Service Label",
      k_runtime: "Runtime Dir",
      k_source: "Source Dir",
      k_exec: "Executor / Channels",
      k_gate: "Gate",
      k_web: "Web Addr",
      d_approvals: "Approvals",
      d_effects: "Uncertain",
      d_deferred: "Deferred",
      d_kb: "KB Notes",
      d_spend: "Month USD",
      stale_bin: "Binary Stale",
      empty_ws: "No XTwin workspaces discovered.",
      empty_filter: "No workspaces match the active filter (click Workspaces to show all).",
      tile_jump_hint: "Click to open in Web Console",
      err_network: "Cannot reach the local Hub service. Verify 'xtwin hub serve' or 'xtwin hub service' is running.",
    },
  };

  let lang = localStorage.getItem("xtwin_lang") || "zh";
  let timerId = null;
  let latestData = null;
  let activeFilter = "all";
  const $ = (id) => document.getElementById(id);

  function t(key) {
    return (I18N[lang] && I18N[lang][key]) || key;
  }

  function el(tag, cls, text) {
    const node = document.createElement(tag);
    if (cls) node.className = cls;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  }

  function clearEl(node) {
    while (node.firstChild) node.removeChild(node.firstChild);
  }

  function applyI18n() {
    document.querySelectorAll("[data-i18n]").forEach((n) => {
      n.textContent = t(n.dataset.i18n);
    });
  }

  function getCookie(name) {
    const prefix = name + "=";
    const parts = document.cookie ? document.cookie.split(";") : [];
    for (let i = 0; i < parts.length; i++) {
      const part = parts[i].trim();
      if (part.startsWith(prefix)) return decodeURIComponent(part.slice(prefix.length));
    }
    return "";
  }

  async function api(path, opts = {}) {
    const headers = Object.assign({ "Content-Type": "application/json" }, opts.headers || {});
    const token = sessionStorage.getItem("xtwin_hub_token") || "";
    if (token) headers.Authorization = `Bearer ${token}`;
    const csrf = getCookie("xtwin_hub_csrf");
    if (csrf && opts.method && opts.method !== "GET") {
      headers["X-XTwin-CSRF"] = csrf;
    }
    let resp;
    try {
      resp = await fetch(path, Object.assign({}, opts, { headers }));
    } catch (_) {
      throw new Error(t("err_network"));
    }
    const data = await resp.json().catch(() => ({}));
    if (!resp.ok || data.ok === false) {
      if (resp.status === 401) $("token-modal").classList.remove("hidden");
      throw new Error(data.error || `HTTP ${resp.status}`);
    }
    return data;
  }

  function showError(msg) {
    const b = $("banner-error");
    if (!msg) {
      b.classList.add("hidden");
      b.textContent = "";
      return;
    }
    b.textContent = msg;
    b.classList.remove("hidden");
  }

  function statePillClass(state) {
    if (state === "healthy") return "pill pill-ok";
    if (state === "warning") return "pill pill-warn";
    return "pill pill-danger";
  }

  function appendKV(list, key, val) {
    list.appendChild(el("div", "kv-k", key));
    list.appendChild(el("div", "kv-v", val || "-"));
  }

  async function openWorkspaceConsole(alias, btn, tab = "") {
    if (btn) btn.disabled = true;
    try {
      showError("");
      const data = await api(`/api/v1/hub/workspaces/${encodeURIComponent(alias)}/login-ticket`, {
        method: "POST",
        body: JSON.stringify(tab ? { tab } : {}),
      });
      if (data.login_url && /^https?:\/\//i.test(data.login_url)) {
        window.open(data.login_url, "_blank", "noopener,noreferrer");
      }
    } catch (e) {
      showError(e.message);
    } finally {
      if (btn) btn.disabled = false;
    }
  }

  function matchesFilter(ws, conflicts) {
    if (activeFilter === "all") return true;
    if (activeFilter === "running") return Boolean(ws.service && ws.service.running);
    if (activeFilter === "healthy") return ws.overall_state === "healthy";
    if (activeFilter === "attention") {
      const deep = ws.deep || {};
      return ((deep.pending_approvals || 0) + (deep.uncertain_effects || 0) + (deep.deferred_events || 0)) > 0;
    }
    if (activeFilter === "conflicts") {
      const alias = String(ws.alias || "").toLowerCase();
      const name = String(ws.name || "").toLowerCase();
      return conflicts.some((c) => {
        if (Array.isArray(c.workspaces) && c.workspaces.some((w) => {
          const lw = String(w || "").toLowerCase();
          return lw === alias || lw === name;
        })) {
          return true;
        }
        const detail = String(c.detail || "").toLowerCase();
        return (alias && detail.includes(alias)) || (name && detail.includes(name));
      });
    }
    return true;
  }

  function renderWorkspaces(data) {
    if (!data) return;
    latestData = data;
    $("kpi-total").textContent = String(data.count || 0);
    $("kpi-running").textContent = String(data.running_count || 0);
    $("kpi-healthy").textContent = String(data.healthy_count || 0);
    $("kpi-attention").textContent = String(data.attention_total || 0);
    const conflicts = Array.isArray(data.conflicts) ? data.conflicts : [];
    $("kpi-conflicts").textContent = String(conflicts.length);

    const confBanner = $("banner-conflicts");
    if (conflicts.length > 0) {
      confBanner.textContent = conflicts.map((c) => c.detail).join(" | ");
      confBanner.classList.remove("hidden");
    } else {
      confBanner.classList.add("hidden");
      confBanner.textContent = "";
    }

    const grid = $("ws-grid");
    clearEl(grid);
    const allList = Array.isArray(data.workspaces) ? data.workspaces : [];
    if (!allList.length) {
      grid.appendChild(el("div", "muted", t("empty_ws")));
      return;
    }
    const list = allList.filter((ws) => matchesFilter(ws, conflicts));
    if (!list.length) {
      grid.appendChild(el("div", "muted", t("empty_filter")));
      return;
    }

    list.forEach((ws) => {
      const card = el("article", "ws-card");
      const head = el("div", "ws-card-head");
      const titleBox = el("div", "ws-name");
      titleBox.appendChild(el("span", "", `@${ws.alias}`));
      if (ws.preset) titleBox.appendChild(el("span", "pill", ws.preset));
      if (ws.service && ws.service.binary_stale) {
        titleBox.appendChild(el("span", "pill pill-warn", t("stale_bin")));
      }
      head.appendChild(titleBox);

      const pills = el("div", "ws-pills");
      pills.appendChild(el("span", statePillClass(ws.overall_state), ws.overall_state || "unknown"));
      const svc = ws.service || {};
      const svcText = svc.running ? `PID ${svc.pid || "running"}` : (svc.manually_stopped ? "stopped" : "down");
      pills.appendChild(el("span", svc.running ? "pill pill-ok" : "pill pill-warn", svcText));
      head.appendChild(pills);
      card.appendChild(head);

      const kv = el("div", "kv-list");
      appendKV(kv, t("k_label"), ws.service_label || ws.name);
      appendKV(kv, t("k_runtime"), ws.runtime_dir);
      appendKV(kv, t("k_source"), ws.source_dir || "-");
      const ch = Array.isArray(ws.channels) && ws.channels.length ? ws.channels.join(", ") : "none";
      appendKV(kv, t("k_exec"), `${ws.executor || "-"} · ${ch}`);
      const deep = ws.deep || null;
      const gateStr = deep && deep.gate_paused ? `${ws.gate_mode || "-"} (PAUSED)` : (ws.gate_mode || "-");
      appendKV(kv, t("k_gate"), gateStr);
      const web = ws.web || {};
      const webStr = web.enabled ? `${web.addr} (${web.healthz_ok ? "healthz ok" : "unreachable"})` : "disabled";
      appendKV(kv, t("k_web"), webStr);
      card.appendChild(kv);

      if (deep) {
        const drow = el("div", "deep-row");
        const webReady = Boolean(web.enabled && web.url);
        [
          [deep.pending_approvals || 0, t("d_approvals"), "approvals"],
          [deep.uncertain_effects || 0, t("d_effects"), "reliability"],
          [deep.deferred_events || 0, t("d_deferred"), "reliability"],
          [deep.kb_notes || 0, t("d_kb"), "knowledge"],
          [`$${Number(deep.month_spend_usd || 0).toFixed(2)}`, t("d_spend"), "usage"],
        ].forEach(([num, lbl, targetTab]) => {
          if (webReady) {
            const box = el("button", "deep-tile");
            box.type = "button";
            box.title = `${t("tile_jump_hint")} (#${targetTab})`;
            box.appendChild(el("div", "deep-num", num));
            box.appendChild(el("div", "deep-lbl", lbl));
            box.onclick = () => openWorkspaceConsole(ws.alias, box, targetTab);
            drow.appendChild(box);
          } else {
            const box = el("div", "deep-tile deep-tile-disabled");
            box.appendChild(el("div", "deep-num", num));
            box.appendChild(el("div", "deep-lbl", lbl));
            drow.appendChild(box);
          }
        });
        card.appendChild(drow);
      }

      if (ws.load_error) {
        card.appendChild(el("div", "banner banner-danger", ws.load_error));
      }

      const foot = el("div", "ws-foot");
      foot.appendChild(el("span", "muted mono", svc.detail || ""));
      if (web.enabled && web.url) {
        const openBtn = el("button", "btn btn-primary btn-sm", t("open_console"));
        openBtn.onclick = () => openWorkspaceConsole(ws.alias, openBtn);
        foot.appendChild(openBtn);
      } else {
        const disBtn = el("button", "btn btn-ghost btn-sm", t("console_disabled"));
        disBtn.disabled = true;
        foot.appendChild(disBtn);
      }
      card.appendChild(foot);
      grid.appendChild(card);
    });
  }

  async function refresh() {
    try {
      showError("");
      const data = await api("/api/v1/hub/workspaces");
      renderWorkspaces(data);
    } catch (e) {
      showError(e.message);
    }
  }

  function updateAutoRefresh() {
    if (timerId) {
      clearInterval(timerId);
      timerId = null;
    }
    if ($("auto-refresh").checked) {
      timerId = setInterval(() => refresh(), 15000);
    }
  }

  $("btn-lang").onclick = () => {
    lang = lang === "zh" ? "en" : "zh";
    localStorage.setItem("xtwin_lang", lang);
    document.querySelectorAll(".kpi-card[data-filter]").forEach((card) => {
    card.onclick = () => {
      const f = card.dataset.filter || "all";
      activeFilter = (f !== "all" && activeFilter === f) ? "all" : f;
      document.querySelectorAll(".kpi-card[data-filter]").forEach((n) => {
        n.classList.toggle("kpi-card-active", (n.dataset.filter || "all") === activeFilter);
      });
      if (latestData) renderWorkspaces(latestData);
      if (activeFilter === "conflicts") {
        const confBanner = $("banner-conflicts");
        if (confBanner && !confBanner.classList.contains("hidden") && confBanner.scrollIntoView) {
          confBanner.scrollIntoView({ behavior: "smooth", block: "nearest" });
        }
      }
    };
  });

  applyI18n();
    refresh();
  };
  $("btn-refresh").onclick = () => refresh();
  $("auto-refresh").onchange = () => updateAutoRefresh();
  $("btn-token").onclick = () => {
    $("token-input").value = sessionStorage.getItem("xtwin_hub_token") || "";
    $("token-modal").classList.remove("hidden");
  };
  $("token-cancel").onclick = () => $("token-modal").classList.add("hidden");
  $("token-modal").addEventListener("click", (ev) => {
    if (ev.target === $("token-modal")) $("token-modal").classList.add("hidden");
  });
  window.addEventListener("keydown", (ev) => {
    if (ev.key === "Escape") $("token-modal").classList.add("hidden");
  });
  const saveHubToken = () => {
    const val = $("token-input").value.trim();
    if (val) sessionStorage.setItem("xtwin_hub_token", val);
    else sessionStorage.removeItem("xtwin_hub_token");
    $("token-modal").classList.add("hidden");
    refresh();
  };
  $("token-input").addEventListener("keydown", (ev) => {
    if (ev.key === "Enter") {
      ev.preventDefault();
      saveHubToken();
    }
  });
  $("token-save").onclick = saveHubToken;
  const copyCmd = (btnId, cmdId) => {
    const btn = $(btnId);
    const cmd = $(cmdId);
    if (!btn || !cmd) return;
    btn.onclick = () => {
      const txt = (cmd.textContent || "").trim();
      if (!txt || !navigator.clipboard || !navigator.clipboard.writeText) return;
      navigator.clipboard.writeText(txt).then(() => {
        btn.textContent = t("btn_copied");
        setTimeout(() => { btn.textContent = t("btn_copy"); }, 1500);
      }).catch(() => {});
    };
  };
  copyCmd("token-copy-login", "token-cmd-login");
  copyCmd("token-copy-reveal", "token-cmd-reveal");

  document.querySelectorAll(".kpi-card[data-filter]").forEach((card) => {
    card.onclick = () => {
      const f = card.dataset.filter || "all";
      activeFilter = (f !== "all" && activeFilter === f) ? "all" : f;
      document.querySelectorAll(".kpi-card[data-filter]").forEach((n) => {
        n.classList.toggle("kpi-card-active", (n.dataset.filter || "all") === activeFilter);
      });
      if (latestData) renderWorkspaces(latestData);
      if (activeFilter === "conflicts") {
        const confBanner = $("banner-conflicts");
        if (confBanner && !confBanner.classList.contains("hidden") && confBanner.scrollIntoView) {
          confBanner.scrollIntoView({ behavior: "smooth", block: "nearest" });
        }
      }
    };
  });

  applyI18n();
  refresh();
  updateAutoRefresh();
})();
