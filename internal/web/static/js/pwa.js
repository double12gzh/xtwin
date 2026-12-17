import { $, showToast } from "./core.js";
import { t } from "./i18n.js";
import { VALID_TABS } from "./state.js";

const ALERTS_OPT_IN_KEY = "xtwin_desktop_alerts_enabled";
const DEDUP_TTL_MS = 5 * 60 * 1000;
const MAX_DEDUP_ENTRIES = 256;
const SSE_COUNT_SUPPRESS_MS = 5000;

const APPROVAL_NOTIFY_EVENTS = new Set([
  "approval.created",
  "approval.reopened",
]);

const CRITICAL_INCIDENT_EVENTS = new Set([
  "incident.created",
  "incident.critical",
  "budget.exceeded",
  "channel.auth_expired",
]);

function notificationsSupported() {
  return typeof window !== "undefined" && typeof Notification !== "undefined";
}

function serviceWorkerSupported() {
  return typeof navigator !== "undefined" && "serviceWorker" in navigator;
}

function readOptIn() {
  try {
    return localStorage.getItem(ALERTS_OPT_IN_KEY) === "1";
  } catch (_) {
    return false;
  }
}

function writeOptIn(enabled) {
  try {
    localStorage.setItem(ALERTS_OPT_IN_KEY, enabled ? "1" : "0");
  } catch (_) {
    // Ignore storage failures in restricted browsing modes.
  }
}

function sanitizeTab(raw, fallback = "approvals") {
  const tab = String(raw || "").trim().toLowerCase();
  return VALID_TABS.has(tab) ? tab : fallback;
}

export function createPWAController({ switchTab } = {}) {
  let swRegistration = null;
  let swMessageBound = false;
  let lastKnownPendingCount = null;
  let lastApprovalNotifyAt = 0;
  const recentNotifications = new Map();

  function canNotifyNow() {
    return (
      notificationsSupported() &&
      Notification.permission === "granted" &&
      readOptIn()
    );
  }

  function claimDedupKey(key) {
    const now = Date.now();
    const prev = recentNotifications.get(key);
    if (prev && now - prev < DEDUP_TTL_MS) {
      return false;
    }
    if (recentNotifications.size >= MAX_DEDUP_ENTRIES) {
      for (const [k, ts] of recentNotifications.entries()) {
        if (now - ts >= DEDUP_TTL_MS) recentNotifications.delete(k);
      }
      if (recentNotifications.size >= MAX_DEDUP_ENTRIES) {
        const oldestKey = recentNotifications.keys().next().value;
        if (oldestKey !== undefined) recentNotifications.delete(oldestKey);
      }
    }
    recentNotifications.set(key, now);
    return true;
  }

  function navigateToTab(tab) {
    const safeTab = sanitizeTab(tab, "approvals");
    if (typeof switchTab === "function") {
      switchTab(safeTab);
    }
  }

  function dispatchBrowserNotification({ title, body, tag, tab, targetId }) {
    if (!canNotifyNow()) return false;
    const safeTab = sanitizeTab(tab, "approvals");
    const options = {
      body: String(body || ""),
      icon: "/favicon.svg",
      badge: "/favicon.svg",
      tag: String(tag || `xtwin-${safeTab}`),
      data: {
        tab: safeTab,
        targetId: String(targetId || ""),
      },
    };

    if (swRegistration && typeof swRegistration.showNotification === "function") {
      swRegistration.showNotification(title, options).catch(() => {
        showWindowNotification(title, options, safeTab);
      });
      return true;
    }
    return showWindowNotification(title, options, safeTab);
  }

  function showWindowNotification(title, options, safeTab) {
    try {
      const notif = new Notification(title, options);
      notif.onclick = () => {
        try {
          window.focus();
        } catch (_) {
          // Ignore focus restrictions.
        }
        navigateToTab(safeTab);
        notif.close();
      };
      return true;
    } catch (_) {
      return false;
    }
  }

  function renderNotifyButton() {
    const btn = $("btn-notify");
    if (!btn) return;

    if (!notificationsSupported()) {
      btn.disabled = true;
      btn.className = "btn btn-ghost btn-sm";
      btn.dataset.i18n = "btn_alerts_unsupported";
      btn.textContent = t("btn_alerts_unsupported");
      btn.title = t("alerts_tooltip_unsupported");
      btn.setAttribute("aria-pressed", "false");
      return;
    }

    btn.disabled = false;
    const perm = Notification.permission;
    const enabled = perm === "granted" && readOptIn();

    if (enabled) {
      btn.className = "btn btn-ok btn-sm";
      btn.dataset.i18n = "btn_alerts_on";
      btn.textContent = t("btn_alerts_on");
      btn.title = t("alerts_tooltip_on");
      btn.setAttribute("aria-pressed", "true");
    } else if (perm === "denied") {
      btn.className = "btn btn-ghost btn-sm";
      btn.dataset.i18n = "btn_alerts_blocked";
      btn.textContent = t("btn_alerts_blocked");
      btn.title = t("alerts_tooltip_blocked");
      btn.setAttribute("aria-pressed", "false");
    } else {
      btn.className = "btn btn-ghost btn-sm";
      btn.dataset.i18n = "btn_alerts_enable";
      btn.textContent = t("btn_alerts_enable");
      btn.title = t("alerts_tooltip_enable");
      btn.setAttribute("aria-pressed", "false");
    }
  }

  async function toggleNotifications() {
    if (!notificationsSupported()) {
      renderNotifyButton();
      return;
    }
    if (Notification.permission === "denied") {
      renderNotifyButton();
      showToast(t("toast_alerts_blocked"), "warn");
      return;
    }
    if (Notification.permission === "granted" && readOptIn()) {
      writeOptIn(false);
      renderNotifyButton();
      showToast(t("toast_alerts_disabled"), "ok");
      return;
    }
    let perm = Notification.permission;
    if (perm !== "granted") {
      try {
        perm = await Notification.requestPermission();
      } catch (_) {
        perm = Notification.permission;
      }
    }
    if (perm === "granted") {
      writeOptIn(true);
      renderNotifyButton();
      showToast(t("toast_alerts_enabled"), "ok");
    } else {
      writeOptIn(false);
      renderNotifyButton();
      if (perm === "denied") {
        showToast(t("toast_alerts_blocked"), "warn");
      }
    }
  }

  function registerServiceWorker() {
    if (!serviceWorkerSupported()) return;
    if (!swMessageBound) {
      swMessageBound = true;
      navigator.serviceWorker.addEventListener("message", (event) => {
        const msg = event && event.data;
        if (msg && msg.type === "xtwin:focus-tab") {
          navigateToTab(msg.tab);
        }
      });
    }
    navigator.serviceWorker
      .register("/sw.js", { scope: "/", updateViaCache: "none" })
      .then((reg) => {
        swRegistration = reg;
      })
      .catch(() => {
        // Graceful no-op on non-secure origins or browsers blocking SW registration.
      });
  }

  function handleSSEEvent(parsed) {
    if (!parsed || typeof parsed !== "object") return false;
    const eventName = String(parsed.event || "").trim().toLowerCase();
    const target = String(parsed.target || "").trim();
    const actor = String(parsed.actor || "").trim() || "system";
    const severity = String(parsed.severity || parsed.level || "").trim().toLowerCase();

    if (APPROVAL_NOTIFY_EVENTS.has(eventName)) {
      const dedupKey = `approval:${target || "pending"}`;
      if (!claimDedupKey(dedupKey)) return false;
      lastApprovalNotifyAt = Date.now();
      return dispatchBrowserNotification({
        title: t("notify_approval_title"),
        body: t("notify_approval_body", { id: target || "-", actor }),
        tag: `xtwin-approval-${target || "pending"}`,
        tab: "approvals",
        targetId: target,
      });
    }

    if (
      CRITICAL_INCIDENT_EVENTS.has(eventName) ||
      eventName.startsWith("incident.") ||
      severity === "critical"
    ) {
      const dedupKey = `incident:${eventName}:${target || "global"}`;
      if (!claimDedupKey(dedupKey)) return false;
      const summary = String(parsed.summary || parsed.message || target || eventName).trim();
      return dispatchBrowserNotification({
        title: t("notify_incident_title"),
        body: t("notify_incident_body", { summary }),
        tag: `xtwin-incident-${target || eventName}`,
        tab: sanitizeTab(parsed.tab, "inbox"),
        targetId: target,
      });
    }
    return false;
  }

  function notifyIncident(incident) {
    if (!incident || typeof incident !== "object") return false;
    const severity = String(incident.severity || incident.level || "").trim().toLowerCase();
    if (severity !== "critical" && severity !== "danger" && severity !== "error") {
      return false;
    }
    const id = String(incident.id || incident.code || incident.kind || "").trim();
    const summary = String(incident.title || incident.summary || incident.message || id).trim();
    if (!summary) return false;
    const dedupKey = `incident:${id || summary}`;
    if (!claimDedupKey(dedupKey)) return false;
    return dispatchBrowserNotification({
      title: t("notify_incident_title"),
      body: t("notify_incident_body", { summary }),
      tag: `xtwin-incident-${id || "critical"}`,
      tab: sanitizeTab(incident.tab, "inbox"),
      targetId: id,
    });
  }

  function syncPendingApprovals(pendingCount) {
    const count = Math.max(0, Number(pendingCount || 0));
    if (lastKnownPendingCount === null) {
      lastKnownPendingCount = count;
      return false;
    }
    const increased = count > lastKnownPendingCount;
    lastKnownPendingCount = count;
    if (!increased || Date.now() - lastApprovalNotifyAt < SSE_COUNT_SUPPRESS_MS) {
      return false;
    }
    const dedupKey = `approval-count:${count}`;
    if (!claimDedupKey(dedupKey)) return false;
    return dispatchBrowserNotification({
      title: t("notify_approval_title"),
      body: t("notify_approval_count_body", { n: count }),
      tag: "xtwin-approval-pending",
      tab: "approvals",
      targetId: "",
    });
  }

  function init() {
    registerServiceWorker();
    const btn = $("btn-notify");
    if (btn) {
      btn.onclick = () => {
        toggleNotifications();
      };
    }
    renderNotifyButton();
  }

  return {
    init,
    renderNotifyButton,
    handleSSEEvent,
    notifyIncident,
    syncPendingApprovals,
  };
}
