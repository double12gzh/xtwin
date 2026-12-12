import {
  $,
  api,
  appendEmptyRow,
  clearEl,
  closeReconcileModal,
  el,
  formatLocalTime,
  openConfirmModal,
  openReconcileModal,
  pillClass,
  renderPager,
  showError,
  showToast,
} from "../core.js";
import { t } from "../i18n.js";
import { runtime, state } from "../state.js";

export function createReliabilityView(hooks) {
  const { inspectWhy, refreshAll } = hooks;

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

  function submitReconcileModal() {
    const id = runtime.reconcilingEffectId;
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
  $("reconcile-evidence").addEventListener("keydown", (ev) => {
    if (ev.key === "Enter") {
      ev.preventDefault();
      submitReconcileModal();
    }
  });

  return { loadReliability, renderEffectsTable, renderDeferredTable, runDeferredReplay };
}
