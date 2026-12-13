#!/usr/bin/env node
// Drives headless Chrome over CDP (zero npm deps) to capture timed Web Console frames
// and emit an ffmpeg concat manifest for GIF generation.

import fs from "node:fs";
import path from "node:path";

const [, , cdpPort, loginUrl, targetLang, framesDir] = process.argv;
if (!cdpPort || !loginUrl || !targetLang || !framesDir) {
  console.error("usage: record-web-demo.mjs <cdpPort> <loginUrl> <en|zh> <framesDir>");
  process.exit(1);
}

fs.mkdirSync(framesDir, { recursive: true });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

async function getPageTargetWsUrl() {
  const base = `http://127.0.0.1:${cdpPort}`;
  for (let i = 0; i < 40; i++) {
    try {
      const res = await fetch(`${base}/json/list`);
      if (res.ok) {
        const targets = await res.json();
        const page = targets.find((t) => t.type === "page" && t.webSocketDebuggerUrl);
        if (page) return page.webSocketDebuggerUrl;
      }
    } catch (_) {
      // Chrome CDP still starting up.
    }
    await sleep(200);
  }
  throw new Error(`CDP target not ready on port ${cdpPort}`);
}

class CDPClient {
  constructor(ws) {
    this.ws = ws;
    this.nextId = 1;
    this.pending = new Map();
    ws.addEventListener("message", (ev) => {
      const msg = JSON.parse(String(ev.data));
      if (msg.id && this.pending.has(msg.id)) {
        const { resolve, reject } = this.pending.get(msg.id);
        this.pending.delete(msg.id);
        if (msg.error) {
          reject(new Error(`${msg.error.code}: ${msg.error.message}`));
        } else {
          resolve(msg.result);
        }
      }
    });
  }

  send(method, params = {}) {
    const id = this.nextId++;
    return new Promise((resolve, reject) => {
      this.pending.set(id, { resolve, reject });
      this.ws.send(JSON.stringify({ id, method, params }));
    });
  }

  async evalJS(expression) {
    const res = await this.send("Runtime.evaluate", {
      expression,
      awaitPromise: true,
      returnByValue: true,
    });
    if (res.exceptionDetails) {
      throw new Error(`JS error: ${JSON.stringify(res.exceptionDetails)}`);
    }
    return res.result?.value;
  }

  async waitFor(fnExpr, timeoutMs = 10000) {
    const deadline = Date.now() + timeoutMs;
    while (Date.now() < deadline) {
      const ok = await this.evalJS(`Boolean((${fnExpr})())`);
      if (ok) return;
      await sleep(150);
    }
    throw new Error(`Timed out waiting for: ${fnExpr}`);
  }

  async shot(filename) {
    const { data } = await this.send("Page.captureScreenshot", { format: "png" });
    const fullPath = path.join(framesDir, filename);
    fs.writeFileSync(fullPath, Buffer.from(data, "base64"));
    return fullPath;
  }
}

const wsUrl = await getPageTargetWsUrl();
const ws = new WebSocket(wsUrl);
await new Promise((resolve, reject) => {
  ws.addEventListener("open", resolve, { once: true });
  ws.addEventListener("error", reject, { once: true });
});

const client = new CDPClient(ws);

try {
  await client.send("Page.enable");
  await client.send("Runtime.enable");
  await client.send("Emulation.setDeviceMetricsOverride", {
    width: 1280,
    height: 740,
    deviceScaleFactor: 1,
    mobile: false,
  });

  await client.send("Page.navigate", { url: loginUrl });
  try {
    await client.waitFor(`() => {
      const ws = document.getElementById("ws-name");
      return document.readyState === "complete" && ws && ws.textContent.trim() !== "" && ws.textContent.trim() !== "loading...";
    }`, 15000);
  } catch (err) {
    const diag = await client.evalJS(`JSON.stringify({
      href: location.href,
      readyState: document.readyState,
      ws: document.getElementById("ws-name")?.textContent || "",
      body: (document.body?.innerText || "").slice(0, 300)
    })`);
    throw new Error(`${err.message}\nLoad state: ${diag}`);
  }

  // Ensure target UI language (zh or en).
  const currentLang = await client.evalJS(`localStorage.getItem("xtwin_lang") || "zh"`);
  if (currentLang !== targetLang) {
    await client.evalJS(`document.getElementById("btn-lang").click()`);
    await sleep(300);
  }
  await sleep(300);

  const manifest = [];
  const addFrame = async (file, durationSec) => {
    await client.shot(file);
    manifest.push({ file, durationSec });
  };

  // Scene 1: Attention Inbox (Master-Detail)
  await client.evalJS(`(() => {
    const row = document.querySelector("#inbox-list > div");
    if (row && !row.classList.contains("active")) row.click();
  })()`);
  await sleep(300);
  await addFrame("01-inbox.png", 2.2);

  // Scene 2: Approval Queue + Detail
  await client.evalJS(`document.querySelector('[data-tab="approvals"]').click()`);
  await client.waitFor(`() => document.querySelectorAll("#approvals-list > div").length > 0`);
  await client.evalJS(`(() => {
    const rows = Array.from(document.querySelectorAll("#approvals-list > div"));
    const target = rows.find((r) => r.textContent.includes("APR-2041")) || rows[0];
    if (target) target.click();
  })()`);
  await sleep(350);
  await addFrame("02-approvals.png", 2.4);

  // Scene 3: Live Chat (/triage -> real backend response)
  await client.evalJS(`document.querySelector('[data-tab="chat"]').click()`);
  await client.waitFor(`() => Boolean(document.querySelector("#chat-editor-host textarea.xce-textarea"))`);
  await sleep(250);
  await addFrame("03-chat-ready.png", 0.6);

  await client.evalJS(`(() => {
    const ta = document.querySelector("#chat-editor-host textarea.xce-textarea");
    ta.focus();
    ta.value = "/triage Check auth-service release blocker";
    ta.dispatchEvent(new Event("input", { bubbles: true }));
  })()`);
  await sleep(200);
  await addFrame("04-chat-typed.png", 0.7);

  await client.evalJS(`document.getElementById("chat-send").click()`);
  try {
    await client.waitFor(`() => {
      const feed = document.getElementById("chat-feed");
      if (!feed) return false;
      const progress = feed.querySelector(".msg-progress");
      const bot = feed.querySelector(".msg-bot");
      return Boolean(bot && !progress && bot.textContent.includes("Triage PR #142"));
    }`, 12000);
  } catch (err) {
    const diag = await client.evalJS(`JSON.stringify({
      feed: document.getElementById("chat-feed")?.innerText || "",
      banner: document.getElementById("banner-error")?.innerText || "",
      composer: document.querySelector("#chat-editor-host textarea.xce-textarea")?.value || ""
    })`);
    throw new Error(`${err.message}\nDOM state: ${diag}`);
  }
  await sleep(300);
  await addFrame("05-chat-reply.png", 2.6);

  // Scene 4: Token Usage & Budget
  await client.evalJS(`document.querySelector('[data-tab="usage"]').click()`);
  await client.waitFor(`() => document.querySelectorAll("#usage-agent-body tr").length > 0`);
  await sleep(350);
  await addFrame("06-usage.png", 2.4);

  // Scene 5: Causal Trace (Why)
  await client.evalJS(`document.querySelector('[data-tab="why"]').click()`);
  await client.waitFor(`() => Boolean(document.getElementById("why-ref-input"))`);
  await client.evalJS(`(() => {
    const inp = document.getElementById("why-ref-input");
    inp.value = "req-demo-42";
    inp.dispatchEvent(new Event("input", { bubbles: true }));
    document.getElementById("why-run-btn").click();
  })()`);
  await client.waitFor(`() => {
    const tl = document.getElementById("why-timeline");
    return tl && tl.children.length >= 2;
  }`, 10000);
  await sleep(350);
  await addFrame("07-why.png", 2.8);

  const lines = [];
  for (const item of manifest) {
    lines.push(`file '${item.file}'`);
    lines.push(`duration ${item.durationSec}`);
  }
  // Repeat last file without duration per ffmpeg concat demuxer spec.
  lines.push(`file '${manifest[manifest.length - 1].file}'`);
  fs.writeFileSync(path.join(framesDir, "frames.txt"), lines.join("\n") + "\n", "utf8");
} finally {
  ws.close();
}
