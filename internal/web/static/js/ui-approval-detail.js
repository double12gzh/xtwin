import {
  api,
  el,
  formatLocalTime,
  isSafeDeepLink,
  openConfirmModal,
  openReconcileModal,
  parseApprovalPayload,
  pillClass,
  shortAgentLabel,
  showError,
  showToast,
} from "./core.js";
import { t } from "./i18n.js";
import { draftEditMode, draftEdits, state } from "./state.js";
import { XTwinUI } from "./ui-editor.js";

// Build unified action bar following pkg/sdk/approval_card.go (buildApprovalCardActions):
// - When options[] exist (e.g. ["📤 发送", "🛠️ 转交修复"]), render them directly as buttons
//   (`action: "approve"`, `selected_option: opt`) plus reject/ignore — NO redundant <select>.
// - When options[] are empty, render kind-specific actions (Send Reply / Convert to Task / Ignore or Approve / Defer / Reject).
function buildApprovalActionSpecs(apr, options, payload) {
  if (options.length > 0) {
    const specs = options.map((opt, idx) => ({
      act: "approve",
      selectedOption: opt,
      label: opt,
      cls: idx === 0 ? "btn btn-ok btn-sm" : "btn btn-secondary btn-sm",
      confirm: false,
    }));
    if (apr.kind === "draft_reply") {
      specs.push({ act: "ignore_draft", label: t("act_ignore"), cls: "btn btn-danger btn-sm", confirm: true });
    } else {
      specs.push({ act: "reject", label: t("act_reject"), cls: "btn btn-danger btn-sm", confirm: true });
    }
    return specs;
  }

  if (apr.kind === "draft_reply") {
    const primary = payload && !payload.hasReplyTarget
      ? { act: "ack_close", label: "✅ 确认结单", cls: "btn btn-ok btn-sm", confirm: false }
      : { act: "send_draft_reply", label: t("act_send_reply"), cls: "btn btn-ok btn-sm", confirm: false };
    return [
      primary,
      { act: "convert_draft_to_task", label: t("act_convert_task"), cls: "btn btn-secondary btn-sm", confirm: false },
      { act: "ignore_draft", label: t("act_ignore"), cls: "btn btn-danger btn-sm", confirm: true },
    ];
  }

  const specs = [{ act: "approve", label: t("act_approve"), cls: "btn btn-ok btn-sm", confirm: false }];
  if (payload && payload.allowSimilarEligible && (apr.kind === "task_dispatch" || apr.kind === "tool_approval")) {
    specs.push({ act: "approve", allowSimilar: true, label: t("act_approve_similar"), cls: "btn btn-secondary btn-sm", confirm: false });
  }
  specs.push(
    { act: "defer", label: t("act_defer"), cls: "btn btn-secondary btn-sm", confirm: false },
    { act: "reject", label: t("act_reject"), cls: "btn btn-danger btn-sm", confirm: true }
  );
  return specs;
}

export function renderApprovalDetailCard(apr, attentionMeta, slotKey, hooks) {
  const { inspectWhy, refreshAll, rerenderViews } = hooks;
  const card = el("div", "detail-card");
  const payload = parseApprovalPayload(apr);
  const att = attentionMeta || {};
  const options = (att.options && att.options.length) ? att.options : payload.options;

  const head = el("div", "detail-head");
  const headLeft = el("div", "row-gap");
  headLeft.appendChild(el("span", "pill pill-accent", apr.kind || "approval"));
  headLeft.appendChild(el("span", "mono", apr.id));
  headLeft.appendChild(el("span", pillClass(apr.status), apr.status || "-"));
  if (payload.externalId) headLeft.appendChild(el("span", "pill pill-accent", payload.externalId));
  head.appendChild(headLeft);

  const headRight = el("div", "row-gap");
  if (payload.sourceUrl) {
    const srcLink = el("a", "btn btn-ghost btn-xs", t("open_source"));
    srcLink.href = payload.sourceUrl;
    srcLink.target = "_blank";
    srcLink.rel = "noopener noreferrer";
    headRight.appendChild(srcLink);
  }
  if (att.action_url && isSafeDeepLink(att.action_url)) {
    const confirmLink = el("a", "btn btn-ghost btn-xs", t("confirm_page"));
    confirmLink.href = att.action_url;
    confirmLink.target = "_blank";
    confirmLink.rel = "noopener noreferrer";
    confirmLink.title = t("confirm_page_hint");
    headRight.appendChild(confirmLink);
  }
  const whyBtn = el("button", "btn btn-ghost btn-xs", t("why_btn"));
  whyBtn.type = "button";
  whyBtn.onclick = () => inspectWhy(apr.id);
  headRight.appendChild(whyBtn);
  head.appendChild(headRight);
  card.appendChild(head);

  card.appendChild(el("div", "detail-title", apr.subject || att.question || "(no subject)"));

  const meta = el("div", "detail-meta-bar");
  if (apr.target_agent) {
    const agentPill = el("span", "pill", shortAgentLabel(apr.target_agent));
    agentPill.title = apr.target_agent;
    meta.appendChild(agentPill);
  }
  if (apr.channel) meta.appendChild(el("span", "pill", apr.channel));
  if (apr.created_at) meta.appendChild(el("span", "mono", formatLocalTime(apr.created_at)));
  if (apr.decided_by) meta.appendChild(el("span", "mono", `by ${apr.decided_by}`));
  if (apr.kind === "draft_reply") {
    const targetText = payload.hasReplyTarget && payload.deliveryTarget
      ? `将发送到: ${payload.deliveryTarget}`
      : "投递目标: 仅确认结单（无外部会话，不重发消息）";
    meta.appendChild(el("span", payload.hasReplyTarget ? "pill pill-accent" : "pill", targetText));
  }
  card.appendChild(meta);

  if (payload.question && payload.question !== apr.subject) {
    card.appendChild(el("div", "attention-question", payload.question));
  }

  // Draft Reply Section (shared XTwinUI Markdown Preview + Pooled VS Code Editor)
  const hasDraft = payload.draftReply !== null;
  if (hasDraft) {
    const origDraft = payload.draftReply;
    const currentDraft = draftEdits.has(apr.id) ? draftEdits.get(apr.id) : origDraft;
    const dirty = currentDraft !== origDraft;
    const inEdit = apr.status === "pending" && draftEditMode.has(apr.id);

    const toolbar = el("div", "draft-toolbar");
    const leftTool = el("div", "row-gap");
    leftTool.appendChild(el("span", "card-title", t("draft_title")));
    const charsPill = el("span", "pill", t("draft_chars", { n: currentDraft.length }));
    leftTool.appendChild(charsPill);
    const dirtyPill = el("span", dirty ? "pill pill-warn" : "pill pill-warn hidden", t("draft_unsaved"));
    leftTool.appendChild(dirtyPill);
    toolbar.appendChild(leftTool);

    const rightTool = el("div", "row-gap");
    if (dirty && apr.status === "pending") {
      const resetBtn = el("button", "btn btn-ghost btn-xs", t("draft_reset"));
      resetBtn.type = "button";
      resetBtn.onclick = () => {
        draftEdits.delete(apr.id);
        rerenderViews();
      };
      rightTool.appendChild(resetBtn);
    }
    if (apr.status === "pending") {
      const seg = el("div", "segmented");
      const prevBtn = el("button", inEdit ? "" : "active", t("draft_preview"));
      prevBtn.type = "button";
      prevBtn.onclick = () => {
        draftEditMode.delete(apr.id);
        XTwinUI.EditorPool.release(slotKey);
        rerenderViews();
      };
      const editBtn = el("button", inEdit ? "active" : "", t("draft_edit"));
      editBtn.type = "button";
      editBtn.onclick = () => {
        draftEditMode.add(apr.id);
        rerenderViews();
      };
      seg.appendChild(prevBtn);
      seg.appendChild(editBtn);
      rightTool.appendChild(seg);
    }
    toolbar.appendChild(rightTool);
    card.appendChild(toolbar);

    const bodySlot = el("div", "detail-body");
    if (inEdit) {
      const editorInst = XTwinUI.mountCodeEditor(bodySlot, {
        slotKey,
        lang: "markdown",
        value: currentDraft,
        fill: true,
        compact: false,
        showStatusBar: true,
        wrap: true,
        indentOnTab: true,
        submitOnEnter: false,
        isDraft: true,
        onChange: (nextVal) => {
          draftEdits.set(apr.id, nextVal);
          charsPill.textContent = t("draft_chars", { n: nextVal.length });
          dirtyPill.classList.toggle("hidden", nextVal === origDraft);
        },
      });
      if (editorInst && editorInst.getValue() !== currentDraft) {
        editorInst.setValue(currentDraft);
      }
    } else {
      XTwinUI.EditorPool.release(slotKey);
      XTwinUI.mountMarkdownPreview(bodySlot, currentDraft, { fill: true, showHeader: false });
    }
    card.appendChild(bodySlot);
  } else {
    XTwinUI.EditorPool.release(slotKey);
    if (att.detail && att.detail !== apr.subject) {
      const bodySlot = el("div", "detail-body");
      bodySlot.appendChild(el("div", "attention-detail", att.detail));
      card.appendChild(bodySlot);
    }
  }

  if (apr.status === "pending") {
    const footer = el("div", "detail-actions");
    const btns = el("div", "row-gap");
    const specs = buildApprovalActionSpecs(apr, options, payload);

    const execDecide = async (spec, btn) => {
      btn.disabled = true;
      try {
        showError("");
        const body = { action: spec.act };
        if (spec.allowSimilar) {
          body.allow_similar = true;
        }
        const editedVal = draftEdits.get(apr.id);
        if (hasDraft && editedVal !== undefined && editedVal !== payload.draftReply) {
          body.edited_draft_reply = editedVal;
        }
        if (spec.selectedOption) {
          body.selected_option = spec.selectedOption;
        }
        await api(`/api/approvals/${encodeURIComponent(apr.id)}/decide`, {
          method: "POST",
          body: JSON.stringify(body),
        });
        draftEdits.delete(apr.id);
        draftEditMode.delete(apr.id);
        state.inbox.bulkSelected.delete(apr.id);
        state.approvals.bulkSelected.delete(apr.id);
        showToast(`${apr.id} · ${spec.label}`, "ok");
        await refreshAll();
      } catch (e) {
        btn.disabled = false;
        showError(e.message);
      }
    };

    specs.forEach((spec) => {
      const btn = el("button", spec.cls, spec.label);
      btn.type = "button";
      btn.onclick = () => {
        if (spec.confirm) {
          openConfirmModal(
            t("confirm_reject_title"),
            t("confirm_reject_msg", { id: apr.id, action: spec.label }),
            () => execDecide(spec, btn)
          );
        } else {
          execDecide(spec, btn);
        }
      };
      btns.appendChild(btn);
    });
    footer.appendChild(btns);
    card.appendChild(footer);
  }
  return card;
}

export function renderNonApprovalDetailCard(item, hooks) {
  const { inspectWhy, runDeferredReplay, loadAttentionInbox } = hooks;
  const att = item.attention || {};
  const card = el("div", "detail-card");
  const head = el("div", "detail-head");
  const left = el("div", "row-gap");
  left.appendChild(el("span", "pill pill-accent", String(item.category || "item").toUpperCase()));
  left.appendChild(el("span", "mono", item.id));
  left.appendChild(el("span", pillClass(item.status), item.status || "-"));
  head.appendChild(left);

  if (item.why_ref) {
    const whyBtn = el("button", "btn btn-ghost btn-xs", t("why_btn"));
    whyBtn.type = "button";
    whyBtn.onclick = () => inspectWhy(item.why_ref);
    head.appendChild(whyBtn);
  }
  card.appendChild(head);

  card.appendChild(el("div", "detail-title", att.question || item.title || item.id));

  const meta = el("div", "detail-meta-bar");
  if (item.agent_name) meta.appendChild(el("span", "pill", shortAgentLabel(item.agent_name)));
  if (item.channel) meta.appendChild(el("span", "pill", item.channel));
  if (item.created_at) meta.appendChild(el("span", "mono", formatLocalTime(item.created_at)));
  card.appendChild(meta);

  if (att.detail) {
    const bodySlot = el("div", "detail-body");
    bodySlot.appendChild(el("div", "attention-detail", att.detail));
    card.appendChild(bodySlot);
  }

  if (item.category === "effect" && item.effect) {
    const footer = el("div", "detail-actions");
    const btn = el("button", "btn btn-secondary btn-sm", t("reconcile_btn"));
    btn.type = "button";
    btn.onclick = () => openReconcileModal(item.effect);
    footer.appendChild(btn);
    card.appendChild(footer);
  } else if (item.category === "deferred") {
    const footer = el("div", "detail-actions");
    const btns = el("div", "row-gap");
    const dryBtn = el("button", "btn btn-secondary btn-sm", t("dry_run"));
    dryBtn.type = "button";
    dryBtn.onclick = async () => {
      await runDeferredReplay(true);
      await loadAttentionInbox();
    };
    const repBtn = el("button", "btn btn-primary btn-sm", t("rel_replay_now"));
    repBtn.type = "button";
    repBtn.onclick = () => {
      openConfirmModal(t("confirm_replay_title"), t("confirm_replay_msg"), async () => {
        await runDeferredReplay(false);
        await loadAttentionInbox();
      });
    };
    btns.appendChild(dryBtn);
    btns.appendChild(repBtn);
    footer.appendChild(btns);
    card.appendChild(footer);
  }
  return card;
}
