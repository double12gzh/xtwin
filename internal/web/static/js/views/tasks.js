import {
  $,
  api,
  appendEmptyRow,
  clearEl,
  el,
  formatLocalTime,
  isSafeDeepLink,
  openConfirmModal,
  pillClass,
  renderPager,
  shortAgentLabel,
  showError,
  showToast,
} from "../core.js";
import { t } from "../i18n.js";
import { state } from "../state.js";

export function createTasksView(hooks) {
  const { inspectWhy, loadAttentionInbox } = hooks;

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

  return { loadTasksAndScheduled, renderTasksTable, renderScheduledTable };
}
