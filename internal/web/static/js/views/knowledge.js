import {
  $,
  api,
  appendEmptyRow,
  clearEl,
  el,
  formatLocalTime,
  isSafeDeepLink,
  pillClass,
  renderPager,
  showError,
  showToast,
} from "../core.js";
import { t } from "../i18n.js";
import { state } from "../state.js";

function setKnowledgeDisabledUI(disabled) {
  state.kbNotes.enabled = !disabled;
  $("kb-disabled-notice").classList.toggle("hidden", !disabled);
  $("kb-search-form").classList.toggle("hidden", disabled);
  $("kb-sync-btn").disabled = disabled;
  $("kb-lint-btn").disabled = disabled;
}

function isKnowledgeDisabledError(err) {
  const msg = String((err && err.message) || "").toLowerCase();
  return msg.includes("knowledge engine is disabled") || msg.includes("knowledge.enabled");
}

export function createKnowledgeView() {
  function renderKBNotesTable() {
    $("kb-notes-count-pill").textContent = String(state.kbNotes.total || 0);
    const tbody = $("kb-notes-body");
    clearEl(tbody);
    const items = state.kbNotes.items || [];
    if (!items.length) {
      appendEmptyRow(tbody, 5, state.kbNotes.enabled ? t("no_items") : t("kb_disabled_notice"));
    } else {
      items.forEach((n) => {
        const tr = el("tr");
        const titleTd = el("td");
        const titleText = n.title || n.rel_path || n.id;
        if (isSafeDeepLink(n.deep_link)) {
          const link = el("a", "kb-link", titleText);
          link.href = n.deep_link;
          if (n.deep_link.startsWith("http://") || n.deep_link.startsWith("https://")) {
            link.target = "_blank";
            link.rel = "noopener noreferrer";
          }
          titleTd.appendChild(link);
        } else {
          titleTd.appendChild(el("span", "", titleText));
        }
        if (n.summary) titleTd.appendChild(el("div", "muted small", n.summary));
        tr.appendChild(titleTd);
        tr.appendChild(el("td", "mono col-nowrap", n.vault_id || "-"));
        const stTd = el("td", "col-nowrap");
        stTd.appendChild(el("span", pillClass(n.status), n.status || "-"));
        if (n.curation_tier) stTd.appendChild(el("span", "pill", n.curation_tier));
        tr.appendChild(stTd);
        tr.appendChild(el("td", "mono small", n.rel_path || "-"));
        tr.appendChild(el("td", "mono muted col-nowrap", formatLocalTime(n.updated_at)));
        tbody.appendChild(tr);
      });
    }

    renderPager($("kb-notes-pager"), {
      total: state.kbNotes.total,
      page: state.kbNotes.page,
      pageSize: state.kbNotes.pageSize,
      onPageChange: (p) => {
        state.kbNotes.page = p;
        loadKBNotes().catch((e) => showError(e.message));
      },
      onPageSizeChange: (sz) => {
        state.kbNotes.pageSize = sz;
        state.kbNotes.page = 1;
        loadKBNotes().catch((e) => showError(e.message));
      },
    });
  }

  function renderKBDraftsTable() {
    const items = state.kbDrafts.items || [];
    $("kb-drafts-count-pill").textContent = String(items.length);
    const total = items.length;
    const pageCount = Math.max(1, Math.ceil(total / state.kbDrafts.pageSize));
    if (state.kbDrafts.page > pageCount) state.kbDrafts.page = pageCount;
    const start = (state.kbDrafts.page - 1) * state.kbDrafts.pageSize;
    const pageItems = items.slice(start, start + state.kbDrafts.pageSize);

    const tbody = $("kb-drafts-body");
    clearEl(tbody);
    if (!pageItems.length) {
      appendEmptyRow(tbody, 6, state.kbNotes.enabled ? t("no_items") : t("kb_disabled_notice"));
    } else {
      pageItems.forEach((d) => {
        const tr = el("tr");
        tr.appendChild(el("td", "mono col-nowrap", d.id));
        tr.appendChild(el("td", "mono col-nowrap", d.vault_id || "-"));
        tr.appendChild(el("td", "mono", `${d.draft_rel_path || "-"} -> ${d.target_rel_path || "-"}`));
        const stTd = el("td", "col-nowrap");
        stTd.appendChild(el("span", pillClass(d.status), d.status || "-"));
        tr.appendChild(stTd);
        tr.appendChild(el("td", "mono col-nowrap", d.approval_id || "-"));
        tr.appendChild(el("td", "mono muted col-nowrap", d.created_by || "-"));
        tbody.appendChild(tr);
      });
    }

    renderPager($("kb-drafts-pager"), {
      total,
      page: state.kbDrafts.page,
      pageSize: state.kbDrafts.pageSize,
      truncated: state.kbDrafts.truncated,
      onPageChange: (p) => {
        state.kbDrafts.page = p;
        renderKBDraftsTable();
      },
      onPageSizeChange: (sz) => {
        state.kbDrafts.pageSize = sz;
        state.kbDrafts.page = 1;
        renderKBDraftsTable();
      },
    });
  }

  async function loadKBNotes() {
    const q = ($("kb-notes-search") && $("kb-notes-search").value.trim()) || "";
    const status = ($("kb-notes-status") && $("kb-notes-status").value) || "";
    const offset = (state.kbNotes.page - 1) * state.kbNotes.pageSize;
    const params = new URLSearchParams();
    params.set("limit", String(state.kbNotes.pageSize));
    params.set("offset", String(offset));
    if (q) params.set("q", q);
    if (status) params.set("status", status);
    try {
      const data = await api("/api/v1/kb/notes?" + params.toString());
      setKnowledgeDisabledUI(false);
      state.kbNotes.items = Array.isArray(data.items) ? data.items : [];
      state.kbNotes.total = Number(data.total || 0);
      renderKBNotesTable();
    } catch (e) {
      if (isKnowledgeDisabledError(e)) {
        setKnowledgeDisabledUI(true);
        state.kbNotes.items = [];
        state.kbNotes.total = 0;
        renderKBNotesTable();
        return;
      }
      throw e;
    }
  }

  async function loadKnowledge() {
    const status = $("kb-draft-filter").value;
    const qs = status ? `?status=${encodeURIComponent(status)}&limit=200` : "?limit=200";
    try {
      const [draftsData] = await Promise.all([
        api("/api/v1/kb/drafts" + qs),
        loadKBNotes(),
      ]);
      setKnowledgeDisabledUI(false);
      state.kbDrafts.items = Array.isArray(draftsData.items) ? draftsData.items : [];
      state.kbDrafts.truncated = !!draftsData.truncated;
      renderKBDraftsTable();
    } catch (e) {
      if (isKnowledgeDisabledError(e)) {
        setKnowledgeDisabledUI(true);
        state.kbDrafts.items = [];
        renderKBDraftsTable();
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
      showToast("KB sync ok", "ok");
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
          const sevTd = el("td", "col-nowrap");
          sevTd.appendChild(el("span", pillClass(iss.severity), iss.severity || "-"));
          tr.appendChild(sevTd);
          tr.appendChild(el("td", "mono col-nowrap", iss.kind || "-"));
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

  $("kb-search-form").onsubmit = (ev) => runKBSearch(ev);
  $("kb-sync-btn").onclick = () => runKBSync();
  $("kb-lint-btn").onclick = () => runKBLint();
  $("kb-draft-filter").onchange = () => {
    state.kbDrafts.page = 1;
    loadKnowledge().catch((e) => showError(e.message));
  };
  let kbFilterTimer = null;
  $("kb-notes-search").addEventListener("input", () => {
    clearTimeout(kbFilterTimer);
    kbFilterTimer = setTimeout(() => {
      state.kbNotes.page = 1;
      loadKBNotes().catch((e) => showError(e.message));
    }, 200);
  });
  $("kb-notes-status").onchange = () => {
    state.kbNotes.page = 1;
    loadKBNotes().catch((e) => showError(e.message));
  };

  return { loadKnowledge, renderKBNotesTable, renderKBDraftsTable };
}
