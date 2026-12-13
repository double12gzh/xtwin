import { $, clearEl, el, getCookie, openTokenModal, showError, showToast } from "../core.js";
import { t } from "../i18n.js";
import { XTwinUI } from "../ui-editor.js";

export function mountChatComposer() {
  const host = $("chat-editor-host");
  if (!host) return null;
  return XTwinUI.mountCodeEditor(host, {
    slotKey: "chat-composer",
    lang: "markdown",
    compact: true,
    fill: false,
    showGutter: false,
    showStatusBar: false,
    wrap: true,
    indentOnTab: false,
    submitOnEnter: true,
    isDraft: false,
    placeholder: t("ph_chat_input"),
    onSubmit: () => $("chat-form").requestSubmit(),
  });
}

function setChatMsgContent(div, role, text, meta, attention, isProgress) {
  clearEl(div);
  if (role === "user") {
    div.textContent = text;
  } else if (isProgress) {
    div.appendChild(el("div", "msg-progress", text));
  } else {
    const previewHost = el("div");
    XTwinUI.mountMarkdownPreview(previewHost, text, { fill: false, showHeader: false });
    div.appendChild(previewHost);
  }
  if (attention && attention.question) {
    const attBox = el("div", "attention-inline");
    attBox.appendChild(el("div", "attention-question", attention.question));
    if (attention.detail) attBox.appendChild(el("div", "attention-detail", attention.detail));
    if (Array.isArray(attention.options) && attention.options.length > 0) {
      const optRow = el("div", "chip-row");
      attention.options.forEach((opt) => {
        const b = el("button", "chip", String(opt));
        b.type = "button";
        b.onclick = () => {
          const ce = mountChatComposer();
          if (ce) {
            ce.setValue(String(opt));
            ce.focus();
          }
        };
        optRow.appendChild(b);
      });
      attBox.appendChild(optRow);
    }
    div.appendChild(attBox);
  }
  if (meta || role === "bot") {
    const foot = el("div", "msg-footer");
    foot.appendChild(el("div", "msg-meta", meta || ""));
    if (role === "bot" && !isProgress && text && navigator.clipboard) {
      const copyBtn = el("button", "btn btn-ghost btn-xs", t("btn_copy"));
      copyBtn.type = "button";
      copyBtn.onclick = async () => {
        try {
          await navigator.clipboard.writeText(text);
          showToast(t("copied"), "ok");
        } catch (_) {
          // Clipboard permission denied.
        }
      };
      foot.appendChild(copyBtn);
    }
    div.appendChild(foot);
  }
}

function createChatMsgNode(role, text, meta, attention, isProgress) {
  const feed = $("chat-feed");
  const empty = feed.querySelector(".chat-empty");
  if (empty) empty.remove();
  const div = el("div", role === "user" ? "msg msg-user" : "msg msg-bot");
  setChatMsgContent(div, role, text, meta, attention, isProgress);
  feed.appendChild(div);
  feed.scrollTop = feed.scrollHeight;
  return div;
}

export function initChatView(hooks) {
  const { loadUsage, loadAttentionInbox } = hooks;

  const resizeHandle = $("chat-resize-handle");
  const composerHost = $("chat-editor-host");
  if (resizeHandle && composerHost) {
    let dragging = false;
    let startY = 0;
    let startH = 0;
    const clampHeight = (h) => {
      const chatCard = composerHost.closest(".chat-card");
      const maxH = Math.max(180, Math.min(420, Math.floor((chatCard?.clientHeight || 600) * 0.6)));
      return Math.max(58, Math.min(maxH, Math.round(h)));
    };
    resizeHandle.addEventListener("pointerdown", (ev) => {
      dragging = true;
      startY = ev.clientY;
      startH = composerHost.getBoundingClientRect().height;
      resizeHandle.classList.add("dragging");
      if (resizeHandle.setPointerCapture) {
        try { resizeHandle.setPointerCapture(ev.pointerId); } catch (_) {}
      }
      ev.preventDefault();
    });
    resizeHandle.addEventListener("pointermove", (ev) => {
      if (!dragging) return;
      const deltaY = startY - ev.clientY;
      composerHost.style.setProperty("--chat-composer-height", `${clampHeight(startH + deltaY)}px`);
    });
    const endDrag = (ev) => {
      if (!dragging) return;
      dragging = false;
      resizeHandle.classList.remove("dragging");
      if (ev && ev.pointerId !== undefined && resizeHandle.releasePointerCapture) {
        try { resizeHandle.releasePointerCapture(ev.pointerId); } catch (_) {}
      }
    };
    resizeHandle.addEventListener("pointerup", endDrag);
    resizeHandle.addEventListener("pointercancel", endDrag);
    resizeHandle.addEventListener("dblclick", () => {
      composerHost.style.removeProperty("--chat-composer-height");
    });
    resizeHandle.addEventListener("keydown", (ev) => {
      if (ev.key === "ArrowUp" || ev.key === "ArrowDown") {
        ev.preventDefault();
        const curH = composerHost.getBoundingClientRect().height;
        const delta = ev.key === "ArrowUp" ? 20 : -20;
        composerHost.style.setProperty("--chat-composer-height", `${clampHeight(curH + delta)}px`);
      }
    });
  }

  $("chat-clear").onclick = () => {
    const feed = $("chat-feed");
    clearEl(feed);
    feed.appendChild(el("div", "chat-empty muted", t("chat_empty")));
  };

  $("chat-form").onsubmit = async (ev) => {
    ev.preventDefault();
    const ce = mountChatComposer();
    const text = ce ? ce.getValue().trim() : "";
    if (!text) return;
    if (ce) ce.setValue("");
    createChatMsgNode("user", text);
    const botBubble = createChatMsgNode("bot", t("chat_streaming"), "", null, true);
    const sendBtn = $("chat-send");
    sendBtn.disabled = true;
    try {
      showError("");
      const headers = { "Content-Type": "application/json", Accept: "text/event-stream, application/json" };
      const token = sessionStorage.getItem("xtwin_web_token") || "";
      if (token) {
        headers["Authorization"] = "Bearer " + token;
      } else {
        const csrf = getCookie("xtwin_csrf");
        if (csrf) headers["X-XTwin-CSRF"] = csrf;
      }

      let resp;
      try {
        resp = await fetch("/api/chat", {
          method: "POST",
          headers,
          credentials: "same-origin",
          body: JSON.stringify({ text, stream: true }),
        });
      } catch (_) {
        throw new Error(t("err_network"));
      }

      if (resp.status === 401) {
        openTokenModal();
        throw new Error("Unauthorized (set XTWIN_WEB_TOKEN)");
      }
      const ctype = (resp.headers.get("Content-Type") || "").toLowerCase();
      if (!ctype.includes("text/event-stream")) {
        const data = await resp.json().catch(() => ({ ok: false, error: `HTTP ${resp.status}` }));
        if (!resp.ok || data.ok === false) throw new Error(data.error || `HTTP ${resp.status}`);
        const r = data.result || {};
        const routeAgent = (r.route && r.route.agent_name) || r.status || "kernel";
        const meta = `agent=${routeAgent} · status=${r.status} · ${r.duration_ms || 0}ms · ${r.request_id || ""}`;
        const att = r.attention || (r.dispatch && r.dispatch.attention) || null;
        setChatMsgContent(botBubble, "bot", r.reply || JSON.stringify(r), meta, att, false);
      } else {
        const reader = resp.body.getReader();
        const decoder = new TextDecoder();
        let buf = "";
        let finalSet = false;
        const progressLines = [];
        while (true) {
          const { value, done } = await reader.read();
          if (done) break;
          buf += decoder.decode(value, { stream: true });
          const frames = buf.split("\n\n");
          buf = frames.pop() || "";
          for (let i = 0; i < frames.length; i++) {
            const frame = frames[i];
            if (!frame.trim() || frame.startsWith(":")) continue;
            let evName = "message";
            let dataStr = "";
            frame.split("\n").forEach((ln) => {
              if (ln.startsWith("event:")) evName = ln.slice(6).trim();
              else if (ln.startsWith("data:")) dataStr += (dataStr ? "\n" : "") + ln.slice(5).trim();
            });
            if (!dataStr) continue;
            let payload = null;
            try { payload = JSON.parse(dataStr); } catch (_) { continue; }
            if (evName === "progress") {
              if (payload.status) progressLines.push(payload.status);
              setChatMsgContent(botBubble, "bot", progressLines.join("\n") || t("chat_streaming"), "", null, true);
              $("chat-feed").scrollTop = $("chat-feed").scrollHeight;
            } else if (evName === "error") {
              finalSet = true;
              setChatMsgContent(botBubble, "bot", `Error: ${payload.error || "failed"}`, "blocked / failed", null, false);
            } else if (evName === "result") {
              finalSet = true;
              const r = payload.result || {};
              const routeAgent = (r.route && r.route.agent_name) || r.status || "kernel";
              const meta = `agent=${routeAgent} · status=${r.status} · ${r.duration_ms || 0}ms · ${r.request_id || ""}`;
              const att = r.attention || (r.dispatch && r.dispatch.attention) || null;
              setChatMsgContent(botBubble, "bot", r.reply || JSON.stringify(r), meta, att, false);
            }
          }
        }
        if (!finalSet) {
          setChatMsgContent(botBubble, "bot", progressLines.join("\n") || "done", "", null, false);
        }
      }
      await Promise.all([loadUsage(), loadAttentionInbox()]);
    } catch (e) {
      setChatMsgContent(botBubble, "bot", `Error: ${e.message}`, "blocked / failed", null, false);
    } finally {
      sendBtn.disabled = false;
      const composer = mountChatComposer();
      if (composer) composer.focus();
      $("chat-feed").scrollTop = $("chat-feed").scrollHeight;
    }
  };
}
