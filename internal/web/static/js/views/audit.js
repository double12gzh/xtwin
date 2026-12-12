import {
  $,
  api,
  appendEmptyRow,
  clearEl,
  el,
  formatLocalTime,
  pillClass,
  renderPager,
  showError,
} from "../core.js";
import { t } from "../i18n.js";
import { state } from "../state.js";

export function createAuditWhyRouteView(hooks) {
  const { switchTab } = hooks;
  let auditSummaryBoxes = [];
  let auditResizeTimer = null;

  function syncAuditClamp() {
    auditSummaryBoxes.forEach((box) => {
      const isExpanded = box.classList.contains("expanded");
      const overflows = !isExpanded && box.clientHeight > 0 && box.scrollHeight > box.clientHeight + 1;
      if (isExpanded || overflows) {
        box.classList.add("is-clamped");
        box.title = t("click_to_expand");
        box.onclick = () => box.classList.toggle("expanded");
      } else {
        box.classList.remove("is-clamped");
        box.removeAttribute("title");
        box.onclick = null;
      }
    });
  }

  window.addEventListener("resize", () => {
    if (auditResizeTimer) clearTimeout(auditResizeTimer);
    auditResizeTimer = setTimeout(syncAuditClamp, 120);
  });

  function inspectWhy(ref) {
    const target = String(ref || "").trim();
    if (!target) return;
    $("why-ref-input").value = target;
    switchTab("why");
    runWhyLookup(target).catch((e) => showError(e.message));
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

  function renderAuditTable() {
    $("audit-total-pill").textContent = String(state.audit.total || 0);
    const tbody = $("audit-body");
    clearEl(tbody);
    auditSummaryBoxes = [];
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
        auditSummaryBoxes.push(sumBox);
        sumTd.appendChild(sumBox);
        tr.appendChild(sumTd);
        tr.appendChild(el("td", "mono muted col-nowrap", a.duration_ms || 0));
        tbody.appendChild(tr);
      });
      requestAnimationFrame(syncAuditClamp);
    }

    renderPager($("audit-pager"), {
      total: state.audit.total,
      page: state.audit.page,
      pageSize: state.audit.pageSize,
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

  $("why-form").onsubmit = (ev) => {
    ev.preventDefault();
    runWhyLookup();
  };
  $("route-dryrun-form").onsubmit = (ev) => runRouteDryRun(ev);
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

  return { inspectWhy, loadAudit, renderAuditTable };
}
