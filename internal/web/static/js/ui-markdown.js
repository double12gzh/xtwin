import { clearEl, el, isSafeDeepLink, showToast } from "./core.js";
import { t } from "./i18n.js";

const TRAILING_URL_PUNCT = /[）)，。；、】」》〉"'`.,;:!?]+$/;

export function tokenizeCodeText(line, langName) {
  const out = [];
  const l = String(langName || "").toLowerCase();
  const text = String(line || "");
  if (!text) return out;

  if ((l === "py" || l === "python" || l === "sh" || l === "bash" || l === "zsh" || l === "yaml" || l === "yml") && /^\s*#/.test(text)) {
    return [{ cls: "tok-comment", text }];
  }
  if ((l === "js" || l === "ts" || l === "go" || l === "c" || l === "cpp" || l === "java" || l === "rust") && /^\s*\/\//.test(text)) {
    return [{ cls: "tok-comment", text }];
  }

  const tokenRe = /("(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|#[^\n]*$|\/\/[^\n]*$|\b(?:def|class|return|import|from|as|if|elif|else|for|while|try|except|finally|with|raise|pass|break|continue|async|await|func|package|type|struct|interface|var|const|let|function|export|true|false|null|None|True|False|and|or|not|in|is)\b|\b\d+(?:\.\d+)?\b)/g;
  let last = 0;
  let m;
  while ((m = tokenRe.exec(text)) !== null) {
    if (m.index > last) out.push({ cls: "", text: text.slice(last, m.index) });
    const tok = m[0];
    if (tok.startsWith('"') || tok.startsWith("'")) {
      const rest = text.slice(m.index + tok.length).trimStart();
      out.push({ cls: rest.startsWith(":") ? "tok-key" : "tok-str", text: tok });
    } else if (tok.startsWith("#") || tok.startsWith("//")) {
      out.push({ cls: "tok-comment", text: tok });
    } else if (/^\d/.test(tok)) {
      out.push({ cls: "tok-num", text: tok });
    } else {
      out.push({ cls: "tok-kw", text: tok });
    }
    last = m.index + tok.length;
  }
  if (last < text.length) out.push({ cls: "", text: text.slice(last) });
  return out;
}

function tokenizeMarkdownInline(line) {
  const out = [];
  const s = String(line || "");
  const re = /(`[^`]+`|\*\*[^*]+\*\*|\*[^*\s][^*]*\*|\[[^\]]+\]\([^)]+\)|https?:\/\/[^\s)<>]+)/g;
  let last = 0;
  let m;
  while ((m = re.exec(s)) !== null) {
    if (m.index > last) out.push({ cls: "", text: s.slice(last, m.index) });
    const tok = m[0];
    if (tok.startsWith("`")) out.push({ cls: "tok-code", text: tok });
    else if (tok.startsWith("**")) out.push({ cls: "tok-bold", text: tok });
    else if (tok.startsWith("*")) out.push({ cls: "tok-italic", text: tok });
    else out.push({ cls: "tok-link", text: tok });
    last = m.index + tok.length;
  }
  if (last < s.length) out.push({ cls: "", text: s.slice(last) });
  return out;
}

export function tokenizeLine(line, langName, parserState) {
  const l = String(langName || "markdown").toLowerCase();
  const text = String(line || "");
  if (l !== "markdown" && l !== "md") {
    return tokenizeCodeText(text, l);
  }

  const fenceMatch = /^\s*(```+|~~~+)\s*([a-zA-Z0-9_-]*)/.exec(text);
  if (fenceMatch) {
    if (parserState.inFence) {
      parserState.inFence = false;
      parserState.fenceLang = "";
    } else {
      parserState.inFence = true;
      parserState.fenceLang = fenceMatch[2] || "";
    }
    return [{ cls: "tok-comment", text }];
  }
  if (parserState.inFence) {
    return tokenizeCodeText(text, parserState.fenceLang);
  }
  if (/^\s*#{1,6}\s+/.test(text)) {
    return [{ cls: "tok-h", text }];
  }
  if (/^\s*([-*_])(\s*\1){2,}\s*$/.test(text)) {
    return [{ cls: "tok-hr", text }];
  }
  if (/^\s*>/.test(text)) {
    return [{ cls: "tok-quote", text }];
  }
  const listPrefix = /^(\s*(?:[-*+]|\d+\.)\s+(?:\[[ xX]\]\s+)?)(.*)$/.exec(text);
  if (listPrefix) {
    return [{ cls: "tok-list", text: listPrefix[1] }].concat(tokenizeMarkdownInline(listPrefix[2]));
  }
  return tokenizeMarkdownInline(text);
}

export function appendTokens(parent, tokens) {
  if (!tokens.length) {
    parent.appendChild(document.createTextNode("\n"));
    return;
  }
  for (let i = 0; i < tokens.length; i++) {
    const tk = tokens[i];
    if (tk.cls) parent.appendChild(el("span", tk.cls, tk.text));
    else parent.appendChild(document.createTextNode(tk.text));
  }
}

function findClosingDelimRespectingCode(text, delim, startIdx) {
  let i = startIdx;
  while (i <= text.length - delim.length) {
    if (text[i] === "`") {
      let ticks = 1;
      while (i + ticks < text.length && text[i + ticks] === "`") ticks++;
      const closeCode = text.indexOf("`".repeat(ticks), i + ticks);
      if (closeCode !== -1) {
        i = closeCode + ticks;
        continue;
      }
    }
    if (text.startsWith(delim, i) && i > startIdx) {
      return i;
    }
    i++;
  }
  return -1;
}

function findClosingSingleStar(text, startIdx) {
  let i = startIdx;
  while (i < text.length) {
    if (text[i] === "`") {
      let ticks = 1;
      while (i + ticks < text.length && text[i + ticks] === "`") ticks++;
      const closeCode = text.indexOf("`".repeat(ticks), i + ticks);
      if (closeCode !== -1) {
        i = closeCode + ticks;
        continue;
      }
    }
    if (text[i] === "*" && text[i + 1] !== "*" && text[i - 1] !== " ") {
      return i;
    }
    i++;
  }
  return -1;
}

export function appendInlineMarkdown(parent, rawText, depth = 0) {
  const text = String(rawText || "");
  if (!text) return;
  if (depth > 8) {
    parent.appendChild(document.createTextNode(text));
    return;
  }

  let i = 0;
  let buf = "";
  const flushBuf = () => {
    if (buf) {
      parent.appendChild(document.createTextNode(buf));
      buf = "";
    }
  };

  while (i < text.length) {
    const ch = text[i];

    // 1. Inline code span (`...` or ``...``) — highest priority
    if (ch === "`") {
      let tickCount = 1;
      while (i + tickCount < text.length && text[i + tickCount] === "`") tickCount++;
      const closer = "`".repeat(tickCount);
      const closeIdx = text.indexOf(closer, i + tickCount);
      if (closeIdx !== -1) {
        flushBuf();
        parent.appendChild(el("code", "md-inline-code", text.slice(i + tickCount, closeIdx)));
        i = closeIdx + tickCount;
        continue;
      }
    }

    // 2. Bold (**...** or __...__)
    if ((ch === "*" && text[i + 1] === "*") || (ch === "_" && text[i + 1] === "_")) {
      const delim = text.slice(i, i + 2);
      const closeIdx = findClosingDelimRespectingCode(text, delim, i + 2);
      if (closeIdx !== -1) {
        flushBuf();
        const strong = el("strong");
        appendInlineMarkdown(strong, text.slice(i + 2, closeIdx), depth + 1);
        parent.appendChild(strong);
        i = closeIdx + 2;
        continue;
      }
    }

    // 3. Strikethrough (~~...~~)
    if (ch === "~" && text[i + 1] === "~") {
      const closeIdx = findClosingDelimRespectingCode(text, "~~", i + 2);
      if (closeIdx !== -1) {
        flushBuf();
        const del = el("del");
        appendInlineMarkdown(del, text.slice(i + 2, closeIdx), depth + 1);
        parent.appendChild(del);
        i = closeIdx + 2;
        continue;
      }
    }

    // 4. Italic (*...*)
    if (ch === "*" && text[i + 1] !== "*" && text[i + 1] !== " ") {
      const closeIdx = findClosingSingleStar(text, i + 1);
      if (closeIdx !== -1) {
        flushBuf();
        const emEl = el("em");
        appendInlineMarkdown(emEl, text.slice(i + 1, closeIdx), depth + 1);
        parent.appendChild(emEl);
        i = closeIdx + 1;
        continue;
      }
    }

    // 5. Markdown link [label](url)
    if (ch === "[") {
      const closeBr = text.indexOf("]", i + 1);
      if (closeBr !== -1 && text[closeBr + 1] === "(") {
        const closePar = text.indexOf(")", closeBr + 2);
        if (closePar !== -1) {
          const label = text.slice(i + 1, closeBr);
          const url = text.slice(closeBr + 2, closePar).trim();
          if (isSafeDeepLink(url)) {
            flushBuf();
            const a = el("a");
            a.href = url;
            a.target = "_blank";
            a.rel = "noopener noreferrer";
            appendInlineMarkdown(a, label, depth + 1);
            parent.appendChild(a);
            i = closePar + 1;
            continue;
          }
        }
      }
    }

    // 6. Bare http(s):// URL (strip trailing CJK/ASCII closing punctuation)
    if (text.startsWith("https://", i) || text.startsWith("http://", i)) {
      const rest = text.slice(i);
      const urlMatch = /^(https?:\/\/[^\s<>]+)/.exec(rest);
      if (urlMatch) {
        const trimmedUrl = urlMatch[1].replace(TRAILING_URL_PUNCT, "");
        if (isSafeDeepLink(trimmedUrl)) {
          flushBuf();
          const a = el("a", "", trimmedUrl);
          a.href = trimmedUrl;
          a.target = "_blank";
          a.rel = "noopener noreferrer";
          parent.appendChild(a);
          i += trimmedUrl.length;
          continue;
        }
      }
    }

    buf += ch;
    i++;
  }
  flushBuf();
}

function splitTableRow(line) {
  let s = line.trim();
  if (s.startsWith("|")) s = s.slice(1);
  if (s.endsWith("|")) s = s.slice(0, -1);
  return s.split("|").map((c) => c.trim());
}

function isTableDelimiterLine(line) {
  const s = line.trim();
  if (!s.includes("|") && !s.includes("-")) return false;
  const cells = splitTableRow(s);
  return cells.length >= 1 && cells.every((c) => /^:?-{2,}:?$/.test(c));
}

export function renderMarkdownBlockElement(text) {
  const container = el("div", "md-preview");
  const lines = String(text || "").replace(/\r\n/g, "\n").split("\n");
  const listStack = [];

  const flushLists = (targetIndent = -1) => {
    while (listStack.length > 0 && listStack[listStack.length - 1].indent >= targetIndent) {
      listStack.pop();
    }
  };

  const appendToContainer = (node) => {
    flushLists(0);
    container.appendChild(node);
  };

  let i = 0;
  while (i < lines.length) {
    const line = lines[i];
    const trimmed = line.trim();

    // 1. Fenced code block (``` or ~~~)
    const fenceStart = /^\s*(```+|~~~+)\s*([a-zA-Z0-9_-]*)/.exec(line);
    if (fenceStart) {
      flushLists(0);
      const fenceChar = fenceStart[1][0];
      const fenceLen = fenceStart[1].length;
      const langName = fenceStart[2] || "text";
      const codeLines = [];
      i++;
      while (i < lines.length) {
        const endRe = new RegExp(`^\\s*${fenceChar}{${fenceLen},}\\s*$`);
        if (endRe.test(lines[i])) {
          i++;
          break;
        }
        codeLines.push(lines[i]);
        i++;
      }
      const block = el("div", "md-code-block");
      const head = el("div", "md-code-head");
      head.appendChild(el("span", "", langName));
      if (navigator.clipboard) {
        const cpBtn = el("button", "btn btn-ghost btn-xs", t("btn_copy"));
        cpBtn.type = "button";
        const rawCode = codeLines.join("\n");
        cpBtn.onclick = async () => {
          try {
            await navigator.clipboard.writeText(rawCode);
            showToast(t("copied"), "ok");
          } catch (_) {
            // Clipboard unavailable.
          }
        };
        head.appendChild(cpBtn);
      }
      block.appendChild(head);
      const body = el("div", "md-code-body");
      const gutter = el("div", "md-code-gutter");
      const codeContainer = el("div", "md-code-lines");
      for (let ln = 0; ln < codeLines.length; ln++) {
        gutter.appendChild(el("div", "", ln + 1));
        const lnDiv = el("div", "xce-hl-line");
        appendTokens(lnDiv, tokenizeCodeText(codeLines[ln], langName));
        codeContainer.appendChild(lnDiv);
      }
      body.appendChild(gutter);
      body.appendChild(codeContainer);
      block.appendChild(body);
      container.appendChild(block);
      continue;
    }

    // 2. Blank line
    if (!trimmed) {
      flushLists(0);
      i++;
      continue;
    }

    // 3. Horizontal rule
    if (/^\s*([-*_])(\s*\1){2,}\s*$/.test(line)) {
      appendToContainer(el("hr", "md-hr"));
      i++;
      continue;
    }

    // 4. Headings
    const hMatch = /^(#{1,6})\s+(.*)$/.exec(trimmed);
    if (hMatch) {
      const tag = "h" + hMatch[1].length;
      const h = el(tag);
      appendInlineMarkdown(h, hMatch[2].replace(/\s+#+\s*$/, ""));
      appendToContainer(h);
      i++;
      continue;
    }

    // 5. GFM Table
    if (trimmed.includes("|") && i + 1 < lines.length && isTableDelimiterLine(lines[i + 1])) {
      flushLists(0);
      const headers = splitTableRow(line);
      const delimCells = splitTableRow(lines[i + 1]);
      const aligns = delimCells.map((c) => {
        if (c.startsWith(":") && c.endsWith(":")) return "md-align-center";
        if (c.endsWith(":")) return "md-align-right";
        return "";
      });
      const wrap = el("div", "md-table-wrap");
      const tbl = el("table", "md-table");
      const thead = el("thead");
      const htr = el("tr");
      headers.forEach((hText, colIdx) => {
        const th = el("th", aligns[colIdx] || "");
        appendInlineMarkdown(th, hText);
        htr.appendChild(th);
      });
      thead.appendChild(htr);
      tbl.appendChild(thead);

      const tbody = el("tbody");
      i += 2;
      while (i < lines.length) {
        const rowLine = lines[i].trim();
        if (!rowLine || !rowLine.includes("|")) break;
        const cells = splitTableRow(rowLine);
        const tr = el("tr");
        for (let colIdx = 0; colIdx < headers.length; colIdx++) {
          const td = el("td", aligns[colIdx] || "");
          appendInlineMarkdown(td, cells[colIdx] || "");
          tr.appendChild(td);
        }
        tbody.appendChild(tr);
        i++;
      }
      tbl.appendChild(tbody);
      wrap.appendChild(tbl);
      container.appendChild(wrap);
      continue;
    }

    // 6. Blockquote
    if (/^\s*>\s?/.test(line)) {
      flushLists(0);
      const quoteLines = [];
      while (i < lines.length && /^\s*>\s?/.test(lines[i])) {
        quoteLines.push(lines[i].replace(/^\s*>\s?/, ""));
        i++;
      }
      const bq = el("blockquote", "md-quote");
      const inner = renderMarkdownBlockElement(quoteLines.join("\n"));
      while (inner.firstChild) bq.appendChild(inner.firstChild);
      container.appendChild(bq);
      continue;
    }

    // 7. Nested Bullet / Ordered / Task List
    const listMatch = /^(\s*)([-*+]|\d+\.)\s+(.*)$/.exec(line);
    if (listMatch) {
      const rawIndent = listMatch[1].replace(/\t/g, "  ").length;
      const marker = listMatch[2];
      const tag = marker.endsWith(".") ? "ol" : "ul";
      let itemText = listMatch[3];

      while (listStack.length > 0 && rawIndent < listStack[listStack.length - 1].indent) {
        listStack.pop();
      }
      if (
        listStack.length > 0 &&
        rawIndent === listStack[listStack.length - 1].indent &&
        listStack[listStack.length - 1].tag !== tag
      ) {
        listStack.pop();
      }
      if (listStack.length === 0 || rawIndent > listStack[listStack.length - 1].indent) {
        const newList = el(tag);
        if (listStack.length === 0) {
          container.appendChild(newList);
        } else {
          const parentLi = listStack[listStack.length - 1].lastLi;
          if (parentLi) parentLi.appendChild(newList);
          else container.appendChild(newList);
        }
        listStack.push({ indent: rawIndent, tag, listEl: newList, lastLi: null });
      }

      const cur = listStack[listStack.length - 1];
      const li = el("li");
      const taskMatch = /^\[([ xX])\]\s+(.*)$/.exec(itemText);
      if (taskMatch) {
        const cb = el("input", "md-task-box");
        cb.type = "checkbox";
        cb.checked = taskMatch[1].toLowerCase() === "x";
        cb.disabled = true;
        li.appendChild(cb);
        itemText = taskMatch[2];
      }
      appendInlineMarkdown(li, itemText);
      cur.listEl.appendChild(li);
      cur.lastLi = li;
      i++;
      continue;
    }

    // 8. Paragraph
    flushLists(0);
    const paraLines = [line];
    i++;
    while (i < lines.length) {
      const nextLine = lines[i];
      const nextTrim = nextLine.trim();
      if (
        !nextTrim ||
        /^\s*(```+|~~~+)/.test(nextLine) ||
        /^(#{1,6})\s+/.test(nextTrim) ||
        /^\s*([-*_])(\s*\1){2,}\s*$/.test(nextLine) ||
        /^\s*>\s?/.test(nextLine) ||
        /^(\s*)([-*+]|\d+\.)\s+/.test(nextLine) ||
        (nextTrim.includes("|") && i + 1 < lines.length && isTableDelimiterLine(lines[i + 1]))
      ) {
        break;
      }
      paraLines.push(nextLine);
      i++;
    }
    const p = el("p");
    appendInlineMarkdown(p, paraLines.join(" "));
    container.appendChild(p);
  }
  flushLists(0);
  return container;
}

export function mountMarkdownPreview(hostEl, text, opts = {}) {
  if (!hostEl) return null;
  clearEl(hostEl);
  const box = el("div", opts.fill ? "md-preview-box md-preview-box-fill" : "md-preview-box");
  if (opts.showHeader) {
    const bar = el("div", "md-preview-bar");
    bar.appendChild(el("span", "mono", opts.headerLabel || "Markdown"));
    if (navigator.clipboard) {
      const cpBtn = el("button", "btn btn-ghost btn-xs", t("btn_copy"));
      cpBtn.type = "button";
      cpBtn.onclick = async () => {
        try {
          await navigator.clipboard.writeText(String(text || ""));
          showToast(t("copied"), "ok");
        } catch (_) {
          // Clipboard denied.
        }
      };
      bar.appendChild(cpBtn);
    }
    box.appendChild(bar);
  }
  box.appendChild(renderMarkdownBlockElement(text));
  hostEl.appendChild(box);
  return box;
}
