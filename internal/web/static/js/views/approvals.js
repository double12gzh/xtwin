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
} from "../core.js";
import { t } from "../i18n.js";
import { runtime, state } from "../state.js";
import { renderApprovalDetailCard } from "../ui-approval-detail.js";
import { XTwinUI } from "../ui-editor.js";
import { filterMasterItems, runBulkIgnore } from "./inbox.js";

function updateApprovalsBulkBar(pageItems, rerender) {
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
    rerender();
  };
  const count = state.approvals.bulkSelected.size;
  $("approvals-selected-count").textContent = count > 0 ? t("selected_count", { n: count }) : "";
  $("approvals-bulk-ignore").disabled = count === 0;
}

export function createApprovalsView(hooks) {
  const { inspectWhy, refreshAll } = hooks;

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
            updateApprovalsBulkBar(pageItems, renderApprovalsView);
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

    updateApprovalsBulkBar(pageItems, renderApprovalsView);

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
    if (isActivelyEditingDraft() && runtime.activeTab === "approvals") return;
    clearEl(detailEl);
    const selected = matched.find((apr) => apr.id === state.approvals.selectedId);
    if (!selected) {
      XTwinUI.EditorPool.release("approvals-draft");
      detailEl.appendChild(el("div", "detail-empty", matched.length ? t("select_item_hint") : t("no_items")));
    } else {
      detailEl.appendChild(
        renderApprovalDetailCard(selected, null, "approvals-draft", {
          inspectWhy,
          refreshAll,
          rerenderViews: hooks.rerenderMasterViews,
        })
      );
    }
  }

  async function loadApprovals() {
    const status = $("approval-filter").value;
    const qs = status ? `?status=${encodeURIComponent(status)}&limit=200` : "?limit=200";
    const data = await api("/api/approvals" + qs);
    state.approvals.items = Array.isArray(data.items) ? data.items : [];
    state.approvals.truncated = !!data.truncated;
    renderApprovalsView();
  }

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

  return { loadApprovals, renderApprovalsView };
}
