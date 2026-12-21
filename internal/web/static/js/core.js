import { t } from "./i18n.js";
import { DEFAULT_PAGE_SIZE, PAGE_SIZE_OPTIONS, runtime } from "./state.js";

export const $ = (id) => document.getElementById(id);

export function clearEl(node) {
  while (node && node.firstChild) node.removeChild(node.firstChild);
}

export function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined && text !== null) node.textContent = String(text);
  return node;
}

export function appendEmptyRow(tbody, colSpan, message) {
  const tr = el("tr");
  const td = el("td", "muted", message || t("no_items"));
  td.colSpan = colSpan;
  tr.appendChild(td);
  tbody.appendChild(tr);
}

export function showError(msg) {
  const elNode = $("banner-error");
  if (!elNode) return;
  if (!msg) {
    elNode.classList.add("hidden");
    elNode.textContent = "";
    return;
  }
  elNode.textContent = msg;
  elNode.classList.remove("hidden");
}

export function showToast(msg, kind = "ok") {
  const container = $("toast-container");
  if (!container || !msg) return;
  const node = el("div", `toast toast-${kind}`, msg);
  container.appendChild(node);
  setTimeout(() => {
    if (node.parentNode) node.parentNode.removeChild(node);
  }, 3200);
}

export function getCookie(name) {
  const prefix = name + "=";
  const parts = document.cookie ? document.cookie.split(";") : [];
  for (let i = 0; i < parts.length; i++) {
    const part = parts[i].trim();
    if (part.startsWith(prefix)) {
      return decodeURIComponent(part.slice(prefix.length));
    }
  }
  return "";
}

export function updateTokenModalCommands() {
  const domWS = ($("ws-name")?.textContent || "").trim();
  const queryWS = new URLSearchParams(window.location.search).get("ws") || "";
  const rawWS = domWS && domWS !== "loading..." && domWS !== "-" ? domWS : queryWS.trim();
  const cleanWS = rawWS.replace(/^@/, "");
  const wsArg = cleanWS && /^[a-zA-Z0-9._-]+$/.test(cleanWS)
    ? `@${cleanWS}`
    : "<workspace>";
  const loginEl = $("token-cmd-login");
  const revealEl = $("token-cmd-reveal");
  if (loginEl) loginEl.textContent = `xtwin web login-url -w ${wsArg}`;
  if (revealEl) revealEl.textContent = `xtwin web token --reveal -w ${wsArg}`;
}

export function copyCommandText(text) {
  const val = String(text || "").trim();
  if (!val) return;
  if (navigator.clipboard && navigator.clipboard.writeText) {
    navigator.clipboard.writeText(val).then(() => showToast(t("copied"), "ok")).catch(() => {});
  }
}

export function openTokenModal() {
  updateTokenModalCommands();
  $("token-input").value = sessionStorage.getItem("xtwin_web_token") || "";
  $("token-modal").classList.remove("hidden");
  $("token-input").focus();
}

export function closeTokenModal() {
  $("token-modal").classList.add("hidden");
}

export async function api(path, opts = {}) {
  const headers = Object.assign({ "Content-Type": "application/json" }, opts.headers || {});
  const token = sessionStorage.getItem("xtwin_web_token") || "";
  if (token) {
    headers["Authorization"] = "Bearer " + token;
  } else {
    const method = String(opts.method || "GET").toUpperCase();
    if (!["GET", "HEAD", "OPTIONS"].includes(method)) {
      const csrf = getCookie("xtwin_csrf");
      if (csrf) headers["X-XTwin-CSRF"] = csrf;
    }
  }

  let resp;
  try {
    resp = await fetch(path, Object.assign({}, opts, { headers, credentials: "same-origin" }));
  } catch (_) {
    throw new Error(t("err_network"));
  }
  const data = await resp.json().catch(() => ({ ok: false, error: `HTTP ${resp.status}` }));
  if (resp.status === 401) {
    openTokenModal();
    throw new Error(data.error || "Unauthorized (set XTWIN_WEB_TOKEN)");
  }
  if (!resp.ok || data.ok === false) {
    const err = new Error(data.error || `HTTP ${resp.status}`);
    err.status = resp.status;
    err.data = data;
    throw err;
  }
  return data;
}

export function pillClass(status) {
  const s = String(status || "").toLowerCase();
  if (["healthy", "safe", "passed", "ok", "approved", "resolved_by_owner", "succeeded", "published", "active", "promoted", "done", "closed", "consumed", "allow"].includes(s)) return "pill pill-ok";
  if (["warning", "attention_required", "pending", "pending_approval", "pending_review", "deferred", "uncertain", "unknown", "running", "draft", "stale", "awaiting_answer", "in_progress", "observe_shadow"].includes(s)) return "pill pill-warn";
  if (["danger", "high_risk", "critical", "high", "rejected", "denied", "blocked", "error", "dropped", "expired_note", "broken_wikilink", "failed", "dead_letter", "cancelled", "ignore"].includes(s)) return "pill pill-danger";
  return "pill";
}

export function isSafeDeepLink(raw) {
  const s = String(raw || "").trim();
  return s.startsWith("https://") || s.startsWith("http://") || s.startsWith("obsidian://");
}

export function formatLocalTime(iso) {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  const pad = (n) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

export function shortAgentLabel(raw) {
  const s = String(raw || "").trim();
  if (!s) return "-";
  if (/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(s)) {
    return s.slice(0, 8);
  }
  return s;
}

export function renderPager(containerEl, opts) {
  clearEl(containerEl);
  const total = Number(opts.total || 0);
  const pageSize = Number(opts.pageSize || DEFAULT_PAGE_SIZE);
  const pageCount = Math.max(1, Math.ceil(total / pageSize));
  const page = Math.min(Math.max(1, Number(opts.page || 1)), pageCount);
  if (total === 0) return;

  const from = (page - 1) * pageSize + 1;
  const to = Math.min(total, page * pageSize);
  const wrap = el("div", "pager");
  wrap.appendChild(
    el("span", "", t("pager_summary", { from, to, total, plus: opts.truncated ? "+" : "" }))
  );

  const controls = el("div", "pager-controls");
  const sizeOptions = opts.pageSizeOptions || PAGE_SIZE_OPTIONS;
  const sizeSel = el("select", "select select-sm");
  sizeOptions.forEach((n) => {
    const o = el("option", "", `${t("pager_per_page")} ${n}`);
    o.value = String(n);
    if (n === pageSize) o.selected = true;
    sizeSel.appendChild(o);
  });
  sizeSel.onchange = () => opts.onPageSizeChange(Number(sizeSel.value));
  controls.appendChild(sizeSel);

  const prevBtn = el("button", "btn btn-ghost btn-xs", t("pager_prev"));
  prevBtn.type = "button";
  prevBtn.disabled = page <= 1;
  prevBtn.onclick = () => opts.onPageChange(page - 1);
  controls.appendChild(prevBtn);

  controls.appendChild(el("span", "mono", `${page} / ${pageCount}`));

  const nextBtn = el("button", "btn btn-ghost btn-xs", t("pager_next"));
  nextBtn.type = "button";
  nextBtn.disabled = page >= pageCount;
  nextBtn.onclick = () => opts.onPageChange(page + 1);
  controls.appendChild(nextBtn);

  wrap.appendChild(controls);
  containerEl.appendChild(wrap);
}

export function openConfirmModal(title, message, onConfirm) {
  $("confirm-title").textContent = title || t("confirm_default_title");
  $("confirm-message").textContent = message || "";
  runtime.confirmCallback = onConfirm;
  $("confirm-modal").classList.remove("hidden");
  $("confirm-ok").focus();
}

export function closeConfirmModal() {
  runtime.confirmCallback = null;
  $("confirm-modal").classList.add("hidden");
}

export function openReconcileModal(eff) {
  runtime.reconcilingEffectId = eff.id;
  $("reconcile-target").textContent = `${eff.id} · ${eff.effect_kind} (${eff.status})`;
  $("reconcile-to").value = "succeeded";
  $("reconcile-evidence").value = "";
  $("reconcile-modal").classList.remove("hidden");
  $("reconcile-evidence").focus();
}

export function closeReconcileModal() {
  runtime.reconcilingEffectId = "";
  $("reconcile-modal").classList.add("hidden");
}

export function openDetailModal({ title, status, detail, hint } = {}) {
  const titleEl = $("detail-modal-title");
  const statusEl = $("detail-modal-status");
  const bodyEl = $("detail-modal-body");
  const hintEl = $("detail-modal-hint");
  const copyBtn = $("detail-modal-copy");

  const safeTitle = String(title || "");
  const safeStatus = String(status || "");
  const safeDetail = String(detail || "");
  const safeHint = String(hint || "");

  if (titleEl) titleEl.textContent = safeTitle;
  if (statusEl) {
    statusEl.textContent = safeStatus;
    statusEl.className = pillClass(safeStatus);
    statusEl.classList.toggle("hidden", !safeStatus);
  }
  if (bodyEl) bodyEl.textContent = safeDetail || "-";
  if (hintEl) {
    if (safeHint) {
      hintEl.textContent = `Hint: ${safeHint}`;
      hintEl.classList.remove("hidden");
    } else {
      hintEl.textContent = "";
      hintEl.classList.add("hidden");
    }
  }
  if (copyBtn) {
    copyBtn.dataset.copyText = [
      safeTitle,
      safeStatus ? `[${safeStatus}]` : "",
      safeDetail,
      safeHint ? `Hint: ${safeHint}` : "",
    ]
      .filter(Boolean)
      .join("\n\n");
  }
  $("detail-modal").classList.remove("hidden");
  const closeBtn = $("detail-modal-close");
  if (closeBtn) closeBtn.focus();
}

export function closeDetailModal() {
  $("detail-modal").classList.add("hidden");
}

export function parseApprovalPayload(apr) {
  const out = {
    externalId: "",
    sourceUrl: "",
    sourceChatId: "",
    sourceKind: "",
    hasReplyTarget: true,
    deliveryTarget: "",
    question: "",
    draftReply: null,
    options: [],
    allowSimilarEligible: false,
    riskLevel: "",
  };
  if (!apr || !apr.payload_json) return out;
  try {
    const parsed = JSON.parse(apr.payload_json);
    if (!parsed || typeof parsed !== "object") return out;
    const meta = parsed.metadata && typeof parsed.metadata === "object" ? parsed.metadata : {};
    if (meta.external_id) {
      out.externalId = String(meta.external_id);
    }
    if (meta.allow_similar_eligible === "true") {
      out.allowSimilarEligible = true;
    }
    if (meta.risk_level) {
      out.riskLevel = String(meta.risk_level);
    }
    if (parsed.source_url && isSafeDeepLink(parsed.source_url)) {
      out.sourceUrl = String(parsed.source_url).trim();
    }
    if (parsed.source_chat_id) {
      out.sourceChatId = String(parsed.source_chat_id).trim();
    }
    if (parsed.source_kind) {
      out.sourceKind = String(parsed.source_kind).trim();
    }
    const isComment =
      out.sourceKind === "doc_comment" ||
      out.sourceKind === "comment_mention" ||
      (Boolean(parsed.file_token) && Boolean(parsed.comment_id));
    if (meta.has_external_reply_target === "false") {
      out.hasReplyTarget = false;
    } else if (apr.kind === "draft_reply" && !isComment && !out.sourceChatId) {
      out.hasReplyTarget = false;
    }
    if (meta.delivery_target) {
      out.deliveryTarget = String(meta.delivery_target).trim();
    } else if (isComment) {
      out.deliveryTarget = out.sourceUrl ? `文档评论 (${out.sourceUrl})` : "文档评论";
    } else if (out.sourceChatId) {
      const srcCh = String(meta.source_channel || apr.channel || "").trim();
      out.deliveryTarget = srcCh && srcCh.toLowerCase() !== "multica" ? `${srcCh} / ${out.sourceChatId}` : out.sourceChatId;
    }
    if (parsed.question) {
      out.question = String(parsed.question);
    }
    if (typeof parsed.draft_reply === "string") {
      out.draftReply = parsed.draft_reply;
    }
    if (Array.isArray(parsed.options)) {
      out.options = parsed.options.map((v) => String(v)).filter((v) => v.trim() !== "");
    }
  } catch (_) {
    // Ignore malformed payload_json.
  }
  return out;
}

export function isActivelyEditingDraft() {
  const active = document.activeElement;
  return !!(
    active &&
    ((active.classList && active.classList.contains("draft-editor")) ||
      (active.dataset && active.dataset.draftSlot === "true"))
  );
}
