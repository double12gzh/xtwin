import {
  $,
  api,
  clearEl,
  el,
  formatLocalTime,
  isActivelyEditingDraft,
  openConfirmModal,
  parseApprovalPayload,
  pillClass,
  renderPager,
  shortAgentLabel,
  showError,
  showToast,
} from "../core.js";
import { t } from "../i18n.js";
import { draftEditMode, draftEdits, runtime, state } from "../state.js";
import { renderApprovalDetailCard, renderNonApprovalDetailCard } from "../ui-approval-detail.js";
import { XTwinUI } from "../ui-editor.js";

export function filterMasterItems(items, query, checkCategory) {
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

export async function runBulkIgnore(ids, itemsLookup, onDone) {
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

export function updateHealthyFold(totalAttention) {
  const pill = $("healthy-state-pill");
  const textEl = $("healthy-summary-text");
  if (!pill || !textEl) return;
  const ov = runtime.latestOverview || {};
  const agents = Array.isArray(ov.agents) ? ov.agents.length : 0;
  const mode = (ov.gate && ov.gate.mode) || "AUTO";
  const execType = ov.executor_type || "echo";
  const paused = !!(ov.gate && ov.gate.paused);
  const sseLabel = runtime.realtimeEnabled ? "SSE: live" : "SSE: stand-by";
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
  textEl.textContent = `Gate=${mode} · Executor=${execType} · Agents=${agents} · Budget=${runtime.latestBudgetText} · ${sseLabel}`;
}

function updateInboxBulkBar(pageItems, rerender) {
  const bulkBar = $("inbox-bulk-bar");
  const pendingPageIds = pageItems
    .filter((it) => it.category === "approval" && it.approval && it.approval.status === "pending")
    .map((it) => it.id);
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
    rerender();
  };
  const count = state.inbox.bulkSelected.size;
  $("inbox-selected-count").textContent = count > 0 ? t("selected_count", { n: count }) : "";
  $("inbox-bulk-ignore").disabled = count === 0;
}

export function createInboxView(hooks) {
  const { inspectWhy, refreshAll, runDeferredReplay } = hooks;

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
            updateInboxBulkBar(pageItems, renderInboxView);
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

    updateInboxBulkBar(pageItems, renderInboxView);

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
    if (isActivelyEditingDraft() && runtime.activeTab === "inbox") return;
    clearEl(detailEl);
    const selected = filtered.find((it) => it.id === state.inbox.selectedId);
    if (!selected) {
      XTwinUI.EditorPool.release("inbox-draft");
      detailEl.appendChild(el("div", "detail-empty", filtered.length ? t("select_item_hint") : t("inbox_all_clear")));
    } else if (selected.category === "approval" && selected.approval) {
      detailEl.appendChild(
        renderApprovalDetailCard(selected.approval, selected.attention, "inbox-draft", {
          inspectWhy,
          refreshAll,
          rerenderViews: hooks.rerenderMasterViews,
        })
      );
    } else {
      XTwinUI.EditorPool.release("inbox-draft");
      detailEl.appendChild(
        renderNonApprovalDetailCard(selected, {
          inspectWhy,
          runDeferredReplay,
          loadAttentionInbox,
        })
      );
    }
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

  return { loadAttentionInbox, renderInboxView };
}
