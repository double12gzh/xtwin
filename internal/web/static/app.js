import {
  $,
  api,
  clearEl,
  closeConfirmModal,
  closeDetailModal,
  closeReconcileModal,
  closeTokenModal,
  copyCommandText,
  el,
  formatLocalTime,
  openConfirmModal,
  openTokenModal,
  showError,
  showToast,
} from "./js/core.js";
import { createCapabilitiesView } from "./js/capabilities.js";
import { createIncidentsBanner } from "./js/incidents.js";
import { applyI18n, getLang, setLang, t } from "./js/i18n.js";
import { createPWAController } from "./js/pwa.js";
import { VALID_TABS, runtime } from "./js/state.js";
import { XTwinUI } from "./js/ui-editor.js";
import { createApprovalsView } from "./js/views/approvals.js";
import { createAuditWhyRouteView } from "./js/views/audit.js";
import { initChatView, mountChatComposer } from "./js/views/chat.js";
import { createInboxView, updateHealthyFold } from "./js/views/inbox.js";
import { createKnowledgeView } from "./js/views/knowledge.js";
import { createOpsView } from "./js/views/ops.js";
import { createReliabilityView } from "./js/views/reliability.js";
import { createTasksView } from "./js/views/tasks.js";

let sseSource = null;
let sseFetchAbort = null;
let sseRefreshTimer = null;
const sseRecentEvents = [];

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
  if (pwaController) pwaController.handleSSEEvent(parsed);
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
  while (!controller.signal.aborted && runtime.realtimeEnabled) {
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
  if (!runtime.realtimeEnabled) return;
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

function activeEditorSlotsForTab(tab) {
  if (tab === "inbox") return ["inbox-draft"];
  if (tab === "approvals") return ["approvals-draft"];
  if (tab === "chat") return ["chat-composer"];
  return [];
}

// Late-bound controller references for view hooks
let views = null;
let pwaController = null;

function scheduleRealtimeRefresh() {
  if (sseRefreshTimer) return;
  sseRefreshTimer = setTimeout(() => {
    sseRefreshTimer = null;
    refreshAll();
  }, 250);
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
      const alias = w.alias || w.name || "";
      const label = `${dot} ${alias}${w.web_addr ? ` (${w.web_addr})` : ""}`;
      const opt = el("option", "", label);
      opt.value = w.web_url;
      opt.dataset.alias = alias;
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
  runtime.latestOverview = data;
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
    runtime.currentPaused = !!data.gate.paused;
    $("btn-pause").textContent = runtime.currentPaused ? t("resume") : t("pause");
    $("btn-pause").className = runtime.currentPaused ? "btn btn-ok btn-sm" : "btn btn-secondary btn-sm";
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
  if (pwaController) pwaController.syncPendingApprovals(data.pending_approvals || 0);

  runtime.defaultPluginsDir = data.plugins_dir || "";
  if (data.realtime_events) {
    runtime.realtimeEnabled = true;
    ensureRealtimeStream();
  } else {
    runtime.realtimeEnabled = false;
    closeRealtimeStream();
    updateSSEBadge("stand-by", "SSE: stand-by");
  }
  if (!$("sec-path").value && runtime.defaultPluginsDir) {
    $("sec-path").placeholder = runtime.defaultPluginsDir;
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
  renderOverviewKPIDetail();
}

function renderOverviewKPIDetail() {
  const panel = $("inbox-kpi-detail");
  const mode = runtime.activeKPIDetail || "";
  document.querySelectorAll(".kpi-action-card[data-kpi-action]").forEach((card) => {
    const isActive = mode !== "" && card.dataset.kpiAction === mode;
    card.classList.toggle("active", isActive);
    card.setAttribute("aria-pressed", isActive ? "true" : "false");
  });
  if (!panel) return;
  clearEl(panel);
  if (mode !== "agents" && mode !== "plugins") {
    panel.classList.add("hidden");
    return;
  }

  const data = runtime.latestOverview || {};
  const head = el("div", "kpi-detail-head");
  const titleKey = mode === "agents" ? "kpi_detail_agents" : "kpi_detail_plugins";
  head.appendChild(el("div", "kpi-detail-title", t(titleKey)));

  const actions = el("div", "row-gap");
  if (mode === "plugins") {
    const manageBtn = el("button", "btn btn-ghost btn-sm", t("kpi_detail_manage_caps"));
    manageBtn.type = "button";
    manageBtn.onclick = () => switchTab("capabilities");
    actions.appendChild(manageBtn);
  }
  const closeBtn = el("button", "btn btn-ghost btn-sm", t("btn_close"));
  closeBtn.type = "button";
  closeBtn.onclick = () => {
    runtime.activeKPIDetail = "";
    renderOverviewKPIDetail();
  };
  actions.appendChild(closeBtn);
  head.appendChild(actions);
  panel.appendChild(head);

  if (mode === "agents") {
    const agents = Array.isArray(data.agents) ? data.agents : [];
    if (agents.length === 0) {
      panel.appendChild(el("div", "muted small", t("kpi_detail_empty")));
    } else {
      const list = el("div", "kpi-detail-list");
      agents.forEach((a) => {
        const item = el("div", "kpi-detail-item");
        const itemHead = el("div", "kpi-detail-item-head");
        itemHead.appendChild(el("span", "kpi-detail-name", a.name || "-"));
        const badges = el("div", "row-gap");
        if (a.is_default) {
          badges.appendChild(el("span", "pill pill-accent", t("kpi_detail_default_agent")));
        }
        if (a.route_prefix) {
          const chip = el("button", "chip", a.route_prefix);
          chip.type = "button";
          chip.onclick = () => {
            switchTab("chat");
            const ce = mountChatComposer();
            if (ce) {
              ce.setValue(`${a.route_prefix} `);
              ce.focus();
            }
          };
          badges.appendChild(chip);
        }
        itemHead.appendChild(badges);
        item.appendChild(itemHead);
        if (a.description) {
          item.appendChild(el("div", "kpi-detail-desc", a.description));
        }
        list.appendChild(item);
      });
      panel.appendChild(list);
    }
  } else {
    const plugins = Array.isArray(data.plugins) ? data.plugins : [];
    const mcps = Array.isArray(data.mcp_servers) ? data.mcp_servers : [];
    if (plugins.length === 0 && mcps.length === 0) {
      panel.appendChild(el("div", "muted small", t("kpi_detail_empty")));
    } else {
      const list = el("div", "kpi-detail-list");
      plugins.forEach((p) => {
        const item = el("div", "kpi-detail-item");
        const itemHead = el("div", "kpi-detail-item-head");
        itemHead.appendChild(el("span", "kpi-detail-name", p.name || "-"));
        const badges = el("div", "row-gap");
        if (p.kind) badges.appendChild(el("span", "pill", p.kind));
        if (p.transport) badges.appendChild(el("span", "pill", p.transport));
        itemHead.appendChild(badges);
        item.appendChild(itemHead);
        if (p.description) {
          item.appendChild(el("div", "kpi-detail-desc", p.description));
        }
        list.appendChild(item);
      });
      mcps.forEach((m) => {
        const item = el("div", "kpi-detail-item");
        const itemHead = el("div", "kpi-detail-item-head");
        itemHead.appendChild(el("span", "kpi-detail-name", m.name || "-"));
        const badges = el("div", "row-gap");
        badges.appendChild(el("span", "pill pill-accent", "mcp"));
        if (m.transport) badges.appendChild(el("span", "pill", m.transport));
        itemHead.appendChild(badges);
        item.appendChild(itemHead);
        list.appendChild(item);
      });
      panel.appendChild(list);
    }
  }
  panel.classList.remove("hidden");
}

async function refreshAll(manual = false) {
  if (runtime.isRefreshing) return;
  runtime.isRefreshing = true;
  const btn = $("btn-refresh");
  if (btn) {
    btn.disabled = true;
    btn.textContent = t("btn_refreshing");
  }
  showError("");
  try {
    await Promise.all([
      loadOverview(),
      loadHostWorkspaces(),
      views.ops.loadUsage(),
      views.inbox.loadAttentionInbox(),
      views.capabilities.loadCapabilities(),
      views.incidents.loadIncidents(),
    ]);
    const tab = runtime.activeTab;
    if (tab === "tasks") await views.tasks.loadTasksAndScheduled();
    if (tab === "approvals") await views.approvals.loadApprovals();
    if (tab === "why") await views.audit.loadAudit();
    if (tab === "reliability") await views.reliability.loadReliability();
    if (tab === "knowledge") await views.knowledge.loadKnowledge();
    if (tab === "doctor") await views.ops.loadDoctorAndJobs();
    if (tab === "audit") await views.audit.loadAudit();
    if (manual) showToast(t("toast_refreshed"), "ok");
  } catch (e) {
    showError(e.message);
  } finally {
    runtime.isRefreshing = false;
    if (btn) {
      btn.disabled = false;
      btn.textContent = t("btn_refresh");
    }
  }
}

function switchTab(tab, updateHash = true) {
  if (!VALID_TABS.has(tab)) tab = "inbox";
  runtime.activeTab = tab;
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
  applyI18n(runtime.currentPaused);
  if (tab === "inbox") views.inbox.loadAttentionInbox().catch((e) => showError(e.message));
  if (tab === "chat") mountChatComposer();
  if (tab === "tasks") views.tasks.loadTasksAndScheduled().catch((e) => showError(e.message));
  if (tab === "capabilities") views.capabilities.loadCapabilities().catch((e) => showError(e.message));
  if (tab === "approvals") views.approvals.loadApprovals().catch((e) => showError(e.message));
  if (tab === "why") views.audit.loadAudit().catch((e) => showError(e.message));
  if (tab === "reliability") views.reliability.loadReliability().catch((e) => showError(e.message));
  if (tab === "knowledge") views.knowledge.loadKnowledge().catch((e) => showError(e.message));
  if (tab === "usage") views.ops.loadUsage().catch((e) => showError(e.message));
  if (tab === "doctor") views.ops.loadDoctorAndJobs().catch((e) => showError(e.message));
  if (tab === "audit") views.audit.loadAudit().catch((e) => showError(e.message));
}

function initModalsAndChrome() {
  function submitTokenModal() {
    const val = $("token-input").value.trim();
    if (val) sessionStorage.setItem("xtwin_web_token", val);
    else sessionStorage.removeItem("xtwin_web_token");
    closeRealtimeStream();
    closeTokenModal();
    refreshAll();
  }

  window.addEventListener("keydown", (ev) => {
    if (ev.key === "Escape") {
      if (!$("detail-modal").classList.contains("hidden")) closeDetailModal();
      else if (!$("confirm-modal").classList.contains("hidden")) closeConfirmModal();
      else if (!$("reconcile-modal").classList.contains("hidden")) closeReconcileModal();
      else if (!$("token-modal").classList.contains("hidden")) closeTokenModal();
      else if ($("cap-drawer-backdrop") && !$("cap-drawer-backdrop").classList.contains("hidden")) views.capabilities.closeDrawer();
    }
  });
  ["detail-modal", "confirm-modal", "reconcile-modal", "token-modal"].forEach((id) => {
    const backdrop = $(id);
    if (!backdrop) return;
    backdrop.addEventListener("click", (ev) => {
      if (ev.target !== backdrop) return;
      if (id === "detail-modal") closeDetailModal();
      if (id === "confirm-modal") closeConfirmModal();
      if (id === "reconcile-modal") closeReconcileModal();
      if (id === "token-modal") closeTokenModal();
    });
  });

  const detailCloseBtn = $("detail-modal-close");
  if (detailCloseBtn) detailCloseBtn.onclick = () => closeDetailModal();
  const detailCopyBtn = $("detail-modal-copy");
  if (detailCopyBtn) {
    detailCopyBtn.onclick = () => {
      const txt = detailCopyBtn.dataset.copyText || "";
      if (txt && navigator.clipboard && navigator.clipboard.writeText) {
        navigator.clipboard.writeText(txt).then(() => showToast(t("copied"), "ok")).catch(() => {});
      }
    };
  }

  $("token-input").addEventListener("keydown", (ev) => {
    if (ev.key === "Enter") {
      ev.preventDefault();
      submitTokenModal();
    }
  });

  $("nav").addEventListener("click", (ev) => {
    const btn = ev.target.closest(".nav-item");
    if (btn && btn.dataset.tab) switchTab(btn.dataset.tab);
  });

  window.addEventListener("hashchange", () => {
    const hashTab = location.hash.replace(/^#/, "");
    if (VALID_TABS.has(hashTab) && hashTab !== runtime.activeTab) {
      switchTab(hashTab, false);
    }
  });

  window.addEventListener("beforeunload", closeRealtimeStream);

  $("inbox-goto-chat").onclick = () => switchTab("chat");
  $("inbox-goto-route").onclick = () => switchTab("route");
  $("btn-refresh").onclick = () => refreshAll(true);
  $("btn-lang").onclick = () => {
    setLang(getLang() === "zh" ? "en" : "zh");
    applyI18n(runtime.currentPaused);
    mountChatComposer();
    views.inbox.renderInboxView();
    views.approvals.renderApprovalsView();
    views.tasks.renderTasksTable();
    views.tasks.renderScheduledTable();
    views.reliability.renderEffectsTable();
    views.reliability.renderDeferredTable();
    views.knowledge.renderKBNotesTable();
    views.knowledge.renderKBDraftsTable();
    views.ops.renderDoctorAndJobs();
    views.audit.renderAuditTable();
    views.capabilities.renderCapabilitiesView();
    if (pwaController) pwaController.renderNotifyButton();
    views.incidents.renderIncidentsBanner();
    renderOverviewKPIDetail();
  };

  document.querySelectorAll(".kpi-action-card[data-kpi-action]").forEach((card) => {
    card.onclick = () => {
      const action = card.dataset.kpiAction || "";
      if (action === "approvals") {
        switchTab("approvals");
        return;
      }
      if (action === "usage") {
        switchTab("usage");
        return;
      }
      if (action === "agents" || action === "plugins") {
        runtime.activeKPIDetail = runtime.activeKPIDetail === action ? "" : action;
        renderOverviewKPIDetail();
      }
    };
  });
  $("btn-token").onclick = () => openTokenModal();
  $("token-cancel").onclick = () => closeTokenModal();
  $("token-save").onclick = submitTokenModal;
  const copyLoginCmdBtn = $("token-copy-login");
  if (copyLoginCmdBtn) {
    copyLoginCmdBtn.onclick = () => copyCommandText($("token-cmd-login")?.textContent);
  }
  const copyRevealCmdBtn = $("token-copy-reveal");
  if (copyRevealCmdBtn) {
    copyRevealCmdBtn.onclick = () => copyCommandText($("token-cmd-reveal")?.textContent);
  }

  $("confirm-cancel").onclick = () => closeConfirmModal();
  $("confirm-ok").onclick = () => {
    const cb = runtime.confirmCallback;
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
        const selectedOpt = peerSelect.options[peerSelect.selectedIndex];
        const targetAlias = (selectedOpt && selectedOpt.dataset && selectedOpt.dataset.alias) || "";
        let openUrl = targetUrl;
        try {
          const parsed = new URL(targetUrl);
          if (targetAlias) parsed.searchParams.set("ws", targetAlias);
          openUrl = parsed.toString();
        } catch (_) {
          // Keep raw targetUrl if URL construction fails.
        }
        window.open(openUrl, "_blank", "noopener,noreferrer");
      }
      if (curUrl) peerSelect.value = curUrl;
    };
  }

  $("executor-select").onchange = async (ev) => {
    try {
      showError("");
      await api("/api/gate", { method: "POST", body: JSON.stringify({ executor_type: ev.target.value }) });
      await loadOverview();
      if (runtime.activeTab === "audit") await views.audit.loadAudit();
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
    const nextPaused = !runtime.currentPaused;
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
}

// Instantiate modular views with clean dependency injection
const auditView = createAuditWhyRouteView({ switchTab });
const opsView = createOpsView();
const reliabilityView = createReliabilityView({ inspectWhy: auditView.inspectWhy, refreshAll });
const knowledgeView = createKnowledgeView();

let inboxView = null;
let approvalsView = null;
const rerenderMasterViews = () => {
  if (inboxView) inboxView.renderInboxView();
  if (approvalsView) approvalsView.renderApprovalsView();
};

inboxView = createInboxView({
  inspectWhy: auditView.inspectWhy,
  refreshAll,
  runDeferredReplay: reliabilityView.runDeferredReplay,
  rerenderMasterViews,
});
approvalsView = createApprovalsView({
  inspectWhy: auditView.inspectWhy,
  refreshAll,
  rerenderMasterViews,
});
const tasksView = createTasksView({
  inspectWhy: auditView.inspectWhy,
  loadAttentionInbox: inboxView.loadAttentionInbox,
});
const capabilitiesView = createCapabilitiesView({
  switchTab,
  refreshAll,
});
const incidentsBanner = createIncidentsBanner({
  switchTab,
  refreshAll,
});

views = {
  inbox: inboxView,
  approvals: approvalsView,
  tasks: tasksView,
  capabilities: capabilitiesView,
  incidents: incidentsBanner,
  knowledge: knowledgeView,
  reliability: reliabilityView,
  audit: auditView,
  ops: opsView,
};

initChatView({
  loadUsage: opsView.loadUsage,
  loadAttentionInbox: inboxView.loadAttentionInbox,
});
pwaController = createPWAController({ switchTab });
pwaController.init();
initModalsAndChrome();

// Boot: restore URL hash tab, suspend inactive editors, and load data.
const initialHash = location.hash.replace(/^#/, "");
if (VALID_TABS.has(initialHash)) {
  runtime.activeTab = initialHash;
  document.querySelectorAll(".nav-item").forEach((b) => {
    b.classList.toggle("active", b.dataset.tab === initialHash);
  });
  document.querySelectorAll(".panel").forEach((p) => {
    p.classList.toggle("active", p.id === "tab-" + initialHash);
  });
}
applyI18n(runtime.currentPaused);
mountChatComposer();
XTwinUI.EditorPool.suspendExcept(activeEditorSlotsForTab(runtime.activeTab));
refreshAll();
