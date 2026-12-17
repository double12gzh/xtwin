import {
  $,
  api,
  clearEl,
  el,
  openConfirmModal,
  pillClass,
  showError,
  showToast,
} from "./core.js";
import { t } from "./i18n.js";
import { state } from "./state.js";

const DISMISSED_STORAGE_KEY = "xtwin_dismissed_incidents";

function loadDismissedSet() {
  try {
    const raw = sessionStorage.getItem(DISMISSED_STORAGE_KEY);
    if (!raw) return new Set();
    const parsed = JSON.parse(raw);
    return Array.isArray(parsed) ? new Set(parsed.map(String)) : new Set();
  } catch (_) {
    return new Set();
  }
}

function saveDismissedSet(set) {
  try {
    sessionStorage.setItem(DISMISSED_STORAGE_KEY, JSON.stringify(Array.from(set)));
  } catch (_) {
    // Ignore storage quota or private-mode failures.
  }
}

function incidentFingerprint(inc) {
  return [
    inc.id || "",
    inc.code || "",
    inc.severity || "",
    String(inc.count || 0),
    inc.summary || "",
  ].join("|");
}

function localizedIncidentTitle(inc) {
  switch (inc.code) {
    case "budget_exceeded":
      return t("inc_title_budget_exceeded");
    case "budget_warning":
      return t("inc_title_budget_warning");
    case "outbox_failures":
      return t("inc_title_outbox_failures", { count: inc.count || 0 });
    case "channel_auth_expired":
      return t("inc_title_channel_auth_expired", { channel: inc.source || "channel" });
    case "channel_unhealthy":
      return t("inc_title_channel_unhealthy", { channel: inc.source || "channel" });
    default:
      return inc.title || inc.code || t("inc_default_title");
  }
}

function localizedActionLabel(act) {
  switch (act.id) {
    case "replay_outbox":
      return t("inc_act_replay_outbox");
    case "bump_budget_20pct":
      return t("inc_act_bump_budget_20pct");
    case "switch_fallback_model":
      return t("inc_act_switch_fallback_model", { model: act.target_model || "fallback" });
    default:
      return act.label || act.id;
  }
}

function localizedSeverity(sev) {
  return sev === "danger" ? t("inc_sev_danger") : t("inc_sev_warning");
}

export function createIncidentsBanner({ switchTab, refreshAll } = {}) {
  let activeIncidents = [];
  const dismissed = loadDismissedSet();
  const busyActions = new Set();

  async function executeAction(inc, act, opts = {}) {
    const busyKey = `${inc.id}:${act.id}`;
    if (busyActions.has(busyKey)) return;
    busyActions.add(busyKey);
    renderIncidentsBanner();
    showError("");

    const payload = {
      action: act.id,
      incident_id: inc.id,
    };
    if (act.target_model) payload.target_model = act.target_model;
    if (opts.confirmToken) payload.confirm_token = opts.confirmToken;
    if (opts.confirmed) payload.confirmed = true;

    try {
      const res = await api("/api/v1/incidents/actions", {
        method: "POST",
        body: JSON.stringify(payload),
      });

      if (res.reload_required && state.capabilities) {
        state.capabilities.reloadRequired = true;
        if (Array.isArray(res.applied_files)) {
          state.capabilities.lastAppliedFiles = res.applied_files;
        }
      }

      if (act.id === "replay_outbox") {
        showToast(
          t("inc_toast_replay_done", {
            effects: res.reconciled_effects || 0,
            deferred: res.replayed_deferred || 0,
          }),
          "ok"
        );
      } else if (act.id === "bump_budget_20pct") {
        showToast(
          t("inc_toast_budget_bumped", {
            prev: Number(res.previous_limit_usd || 0).toFixed(2),
            next: Number(res.new_limit_usd || 0).toFixed(2),
          }),
          "ok"
        );
      } else if (act.id === "switch_fallback_model") {
        showToast(
          t("inc_toast_model_switched", { model: res.new_model || act.target_model || "" }),
          "ok"
        );
      } else {
        showToast(res.summary || t("toast_updated"), "ok");
      }

      busyActions.delete(busyKey);
      await loadIncidents();
      if (typeof refreshAll === "function") {
        await refreshAll();
      }
    } catch (e) {
      busyActions.delete(busyKey);
      renderIncidentsBanner();
      if (e && e.data && e.data.confirmation_required && e.data.confirm_token && !opts.confirmToken) {
        const confirmMsg = e.data.error || t("inc_confirm_budget_msg");
        openConfirmModal(t("inc_confirm_budget_title"), confirmMsg, () => {
          executeAction(inc, act, {
            confirmToken: e.data.confirm_token,
            confirmed: true,
          });
        });
        return;
      }
      showError((e && e.message) || String(e));
    }
  }

  function renderIncidentsBanner() {
    const container = $("incident-banners");
    if (!container) return;
    clearEl(container);

    const visible = activeIncidents.filter((inc) => !dismissed.has(incidentFingerprint(inc)));
    if (visible.length === 0) {
      container.classList.add("hidden");
      return;
    }

    visible.forEach((inc) => {
      const sevClass = inc.severity === "danger" ? "incident-banner-danger" : "incident-banner-warning";
      const row = el("div", `incident-banner ${sevClass}`);
      row.setAttribute("role", "alert");
      row.dataset.incidentId = inc.id || "";
      row.dataset.incidentCode = inc.code || "";

      const body = el("div", "incident-banner-body");
      const head = el("div", "incident-banner-head");
      head.appendChild(el("span", pillClass(inc.severity || "warning"), localizedSeverity(inc.severity)));
      head.appendChild(el("span", "incident-banner-title", localizedIncidentTitle(inc)));
      if (inc.source) {
        head.appendChild(el("span", "pill mono", inc.source));
      }
      body.appendChild(head);

      if (inc.summary) {
        body.appendChild(el("div", "incident-banner-summary", inc.summary));
      }
      if (inc.guidance) {
        body.appendChild(el("div", "incident-banner-guidance", inc.guidance));
      }
      row.appendChild(body);

      const actionsWrap = el("div", "incident-banner-actions");
      const actions = Array.isArray(inc.actions) ? inc.actions : [];
      actions.forEach((act) => {
        const busyKey = `${inc.id}:${act.id}`;
        const isBusy = busyActions.has(busyKey);
        const btnClass = act.requires_confirm ? "btn btn-secondary btn-xs" : "btn btn-primary btn-xs";
        const btn = el("button", btnClass, isBusy ? t("inc_act_running") : localizedActionLabel(act));
        btn.type = "button";
        btn.disabled = isBusy;
        if (act.description) btn.title = act.description;
        btn.addEventListener("click", () => {
          executeAction(inc, act);
        });
        actionsWrap.appendChild(btn);
      });

      if (typeof switchTab === "function") {
        let targetTab = "";
        if (inc.category === "channel") targetTab = "doctor";
        else if (inc.category === "outbox") targetTab = "reliability";
        else if (inc.category === "budget") targetTab = "usage";

        if (targetTab) {
          const inspectBtn = el("button", "btn btn-ghost btn-xs", t("inc_btn_inspect"));
          inspectBtn.type = "button";
          inspectBtn.addEventListener("click", () => switchTab(targetTab));
          actionsWrap.appendChild(inspectBtn);
        }
      }

      const dismissBtn = el("button", "btn btn-ghost btn-xs incident-btn-dismiss", t("inc_btn_dismiss"));
      dismissBtn.type = "button";
      dismissBtn.setAttribute("aria-label", t("inc_btn_dismiss"));
      dismissBtn.addEventListener("click", () => {
        dismissed.add(incidentFingerprint(inc));
        saveDismissedSet(dismissed);
        renderIncidentsBanner();
      });
      actionsWrap.appendChild(dismissBtn);

      row.appendChild(actionsWrap);
      container.appendChild(row);
    });

    container.classList.remove("hidden");
  }

  async function loadIncidents() {
    try {
      const data = await api("/api/v1/incidents");
      activeIncidents = Array.isArray(data.incidents) ? data.incidents : [];
      renderIncidentsBanner();
      return data;
    } catch (_) {
      // Keep banner silent on transient/unauthenticated fetch errors; main shell handles 401.
      return null;
    }
  }

  return {
    loadIncidents,
    renderIncidentsBanner,
  };
}
