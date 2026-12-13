import { clearEl, el } from "./core.js";
import { t } from "./i18n.js";
import { appendTokens, mountMarkdownPreview, tokenizeLine } from "./ui-markdown.js";

const MAX_LIVE_EDITORS = 3;
const MAX_HIGHLIGHT_CHARS = 60000;
const MAX_HIGHLIGHT_LINES = 1500;

const editorInstances = new Map();

function createPooledEditorInstance(slotKey, initialOpts) {
  let opts = Object.assign({
    lang: "markdown",
    value: "",
    placeholder: "",
    compact: false,
    fill: false,
    showGutter: true,
    showStatusBar: true,
    wrap: true,
    indentOnTab: true,
    submitOnEnter: false,
    isDraft: false,
    onChange: null,
    onSubmit: null,
  }, initialOpts || {});

  const root = el("div", "xce-editor");
  const body = el("div", "xce-body");
  const gutter = el("div", "xce-gutter");
  const stage = el("div", "xce-stage");
  const highlight = el("div", "xce-highlight");
  const textarea = el("textarea", "xce-textarea");
  textarea.spellcheck = false;
  textarea.autocomplete = "off";
  textarea.dataset.slotKey = slotKey;

  stage.appendChild(highlight);
  stage.appendChild(textarea);
  body.appendChild(gutter);
  body.appendChild(stage);
  root.appendChild(body);

  const statusBar = el("div", "xce-statusbar");
  const posSpan = el("span", "", "Ln 1, Col 1");
  const metaRight = el("div", "row-gap");
  const linesSpan = el("span", "", "");
  const langSpan = el("span", "", String(opts.lang || "markdown"));
  const wrapBtn = el("button", "xce-status-btn", t("editor_wrap"));
  wrapBtn.type = "button";
  metaRight.appendChild(linesSpan);
  metaRight.appendChild(langSpan);
  metaRight.appendChild(wrapBtn);
  statusBar.appendChild(posSpan);
  statusBar.appendChild(metaRight);
  root.appendChild(statusBar);

  let suspended = false;
  let rafRenderPending = false;
  let rafScrollPending = false;
  let lastRenderedText = null;
  let lastRenderedLang = null;
  let lastActiveLine = -1;

  const applyClasses = () => {
    let cls = "xce-editor";
    if (opts.fill) cls += " xce-editor-fill";
    if (opts.compact) cls += " xce-editor-compact";
    cls += opts.wrap ? " xce-wrap" : " xce-nowrap";
    root.className = cls;
    gutter.classList.toggle("hidden", opts.showGutter === false);
    statusBar.classList.toggle("hidden", opts.showStatusBar === false);
    wrapBtn.textContent = opts.wrap ? t("editor_wrap") : t("editor_nowrap");
    langSpan.textContent = String(opts.lang || "markdown");
    textarea.placeholder = opts.placeholder || "";
    textarea.dataset.draftSlot = opts.isDraft ? "true" : "false";
  };

  const getCursorInfo = () => {
    const val = textarea.value || "";
    const pos = typeof textarea.selectionStart === "number" ? textarea.selectionStart : 0;
    const before = val.slice(0, pos);
    const linesBefore = before.split("\n");
    return { ln: linesBefore.length, col: linesBefore[linesBefore.length - 1].length + 1 };
  };

  const syncScroll = () => {
    if (rafScrollPending) return;
    rafScrollPending = true;
    requestAnimationFrame(() => {
      rafScrollPending = false;
      if (opts.showGutter !== false) gutter.scrollTop = textarea.scrollTop;
      highlight.scrollTop = textarea.scrollTop;
      highlight.scrollLeft = textarea.scrollLeft;
    });
  };

  const renderView = (force = false) => {
    if (suspended) return;
    const val = textarea.value || "";
    const lines = val.split("\n");
    const { ln, col } = getCursorInfo();
    const showGutter = opts.showGutter !== false;
    posSpan.textContent = t("editor_ln_col", { ln, col });

    const tooLarge = val.length > MAX_HIGHLIGHT_CHARS || lines.length > MAX_HIGHLIGHT_LINES;
    if (tooLarge) {
      textarea.classList.add("xce-plain-fallback");
      clearEl(highlight);
      clearEl(gutter);
      if (showGutter) {
        const cap = Math.min(lines.length, 300);
        for (let i = 1; i <= cap; i++) gutter.appendChild(el("div", "xce-ln", i));
      }
      linesSpan.textContent = `${t("editor_lines", { n: lines.length })} · ${t("editor_plain_mode")}`;
      lastRenderedText = val;
      lastActiveLine = ln;
      return;
    }

    textarea.classList.remove("xce-plain-fallback");
    linesSpan.textContent = t("editor_lines", { n: lines.length });

    if (force || lastRenderedText !== val || lastRenderedLang !== opts.lang) {
      const fragHL = document.createDocumentFragment();
      const fragGutter = showGutter ? document.createDocumentFragment() : null;
      const pState = { inFence: false, fenceLang: "" };
      for (let i = 0; i < lines.length; i++) {
        const lineNo = i + 1;
        if (fragGutter) {
          fragGutter.appendChild(el("div", lineNo === ln ? "xce-ln xce-ln-active" : "xce-ln", lineNo));
        }
        const hlLine = el("div", lineNo === ln ? "xce-hl-line xce-hl-line-active" : "xce-hl-line");
        appendTokens(hlLine, tokenizeLine(lines[i], opts.lang, pState));
        fragHL.appendChild(hlLine);
      }
      clearEl(gutter);
      if (fragGutter) gutter.appendChild(fragGutter);
      clearEl(highlight);
      highlight.appendChild(fragHL);
      lastRenderedText = val;
      lastRenderedLang = opts.lang;
      lastActiveLine = ln;
    } else if (lastActiveLine !== ln) {
      if (showGutter) {
        const prevG = gutter.children[lastActiveLine - 1];
        if (prevG) prevG.classList.remove("xce-ln-active");
        const nextG = gutter.children[ln - 1];
        if (nextG) nextG.classList.add("xce-ln-active");
      }
      const prevH = highlight.children[lastActiveLine - 1];
      if (prevH) prevH.classList.remove("xce-hl-line-active");
      const nextH = highlight.children[ln - 1];
      if (nextH) nextH.classList.add("xce-hl-line-active");
      lastActiveLine = ln;
    }
    syncScroll();
  };

  const scheduleRender = () => {
    if (rafRenderPending || suspended) return;
    rafRenderPending = true;
    requestAnimationFrame(() => {
      rafRenderPending = false;
      renderView(false);
    });
  };

  wrapBtn.onclick = () => {
    opts.wrap = !opts.wrap;
    applyClasses();
    syncScroll();
  };

  const instance = {
    root,
    textarea,
    lastUsedAt: Date.now(),
    destroyed: false,
    configure(nextOpts) {
      const nextVal = nextOpts && nextOpts.value !== undefined ? String(nextOpts.value) : null;
      opts = Object.assign(opts, nextOpts || {});
      applyClasses();
      if (nextVal !== null && textarea.value !== nextVal && document.activeElement !== textarea) {
        textarea.value = nextVal;
        renderView(true);
      } else {
        renderView(false);
      }
    },
    getValue() {
      return textarea.value || "";
    },
    setValue(v) {
      const s = String(v || "");
      if (textarea.value !== s) {
        textarea.value = s;
        renderView(true);
        if (typeof opts.onChange === "function") opts.onChange(s);
      }
    },
    focus() {
      textarea.focus();
    },
    suspend() {
      if (suspended) return;
      suspended = true;
      clearEl(highlight);
      clearEl(gutter);
      lastRenderedText = null;
    },
    resume() {
      if (!suspended) {
        if (lastRenderedText === null) renderView(true);
        return;
      }
      suspended = false;
      renderView(true);
    },
    destroy() {
      this.destroyed = true;
      this.suspend();
      if (root.parentNode) root.parentNode.removeChild(root);
    },
  };

  textarea.addEventListener("input", () => {
    instance.lastUsedAt = Date.now();
    scheduleRender();
    if (typeof opts.onChange === "function") opts.onChange(textarea.value);
  });
  textarea.addEventListener("scroll", syncScroll);
  textarea.addEventListener("click", scheduleRender);
  textarea.addEventListener("keyup", scheduleRender);
  textarea.addEventListener("keydown", (ev) => {
    if (ev.key === "Enter" && !ev.shiftKey && opts.submitOnEnter) {
      ev.preventDefault();
      if (typeof opts.onSubmit === "function") opts.onSubmit(textarea.value);
      return;
    }
    if (ev.key === "Tab" && opts.indentOnTab !== false) {
      ev.preventDefault();
      const start = textarea.selectionStart;
      const end = textarea.selectionEnd;
      const val = textarea.value;
      if (!ev.shiftKey) {
        textarea.value = val.slice(0, start) + "  " + val.slice(end);
        textarea.selectionStart = textarea.selectionEnd = start + 2;
      } else {
        const lineStart = val.lastIndexOf("\n", start - 1) + 1;
        if (val.startsWith("  ", lineStart)) {
          textarea.value = val.slice(0, lineStart) + val.slice(lineStart + 2);
          textarea.selectionStart = textarea.selectionEnd = Math.max(lineStart, start - 2);
        }
      }
      scheduleRender();
      if (typeof opts.onChange === "function") opts.onChange(textarea.value);
    }
  });

  applyClasses();
  textarea.value = String(opts.value || "");
  renderView(true);
  return instance;
}

export const EditorPool = {
  release(slotKey) {
    const inst = editorInstances.get(slotKey);
    if (!inst) return;
    inst.destroy();
    editorInstances.delete(slotKey);
  },
  suspendExcept(activeKeys) {
    const keep = new Set(activeKeys || []);
    editorInstances.forEach((inst, key) => {
      if (!keep.has(key)) inst.suspend();
      else inst.resume();
    });
  },
  evictOldest(exceptKey) {
    let oldestKey = null;
    let oldestAt = Infinity;
    editorInstances.forEach((inst, key) => {
      if (key === exceptKey) return;
      if (document.activeElement === inst.textarea) return;
      if (inst.lastUsedAt < oldestAt) {
        oldestAt = inst.lastUsedAt;
        oldestKey = key;
      }
    });
    if (oldestKey) this.release(oldestKey);
  },
};

export function mountCodeEditor(hostEl, opts = {}) {
  if (!hostEl) return null;
  const slotKey = String(opts.slotKey || "default");
  let inst = editorInstances.get(slotKey);
  if (inst && inst.destroyed) {
    editorInstances.delete(slotKey);
    inst = null;
  }

  if (!inst) {
    if (editorInstances.size >= MAX_LIVE_EDITORS) {
      EditorPool.evictOldest(slotKey);
    }
    inst = createPooledEditorInstance(slotKey, opts);
    editorInstances.set(slotKey, inst);
  } else {
    inst.configure(opts);
  }

  inst.lastUsedAt = Date.now();
  if (inst.root.parentNode !== hostEl) {
    clearEl(hostEl);
    hostEl.appendChild(inst.root);
  }
  inst.resume();
  return inst;
}

export const XTwinUI = {
  mountMarkdownPreview,
  mountCodeEditor,
  EditorPool,
};
