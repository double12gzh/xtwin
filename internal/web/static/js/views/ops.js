import { $, api, appendEmptyRow, clearEl, el, openDetailModal, pillClass, showError } from "../core.js";
import { getLang, t } from "../i18n.js";
import { runtime, state } from "../state.js";
import { updateHealthyFold } from "./inbox.js";

export function createOpsView() {
  let doctorCardEntries = [];
  let doctorResizeTimer = null;

  function syncDoctorCardOverflow() {
    doctorCardEntries.forEach(({ detailEl, hintEl, moreBtn, detail, hint }) => {
      let overflows = false;
      if (detailEl.clientHeight > 0) {
        overflows =
          detailEl.scrollHeight > detailEl.clientHeight + 1 ||
          (hintEl && hintEl.clientHeight > 0 && hintEl.scrollHeight > hintEl.clientHeight + 1);
      } else {
        overflows = detail.length > 110 || detail.includes("\n") || (hint && hint.length > 50);
      }
      moreBtn.classList.toggle("hidden", !overflows);
    });
  }

  window.addEventListener("resize", () => {
    if (doctorResizeTimer) clearTimeout(doctorResizeTimer);
    doctorResizeTimer = setTimeout(syncDoctorCardOverflow, 120);
  });
  async function loadUsage() {
    const monthVal = $("usage-month").value;
    const qs = monthVal ? `?month=${encodeURIComponent(monthVal)}` : "";
    const data = await api("/api/usage" + qs);
    const s = data.summary || {};
    if (!$("usage-month").value && s.month) $("usage-month").value = s.month;

    const spendStr = `$${Number(s.total_cost_usd || 0).toFixed(4)}`;
    const limitStr = s.monthly_limit_usd > 0 ? `$${Number(s.monthly_limit_usd).toFixed(2)}` : "∞";
    runtime.latestBudgetText = `${spendStr} / ${limitStr}`;
    $("kpi-budget").textContent = runtime.latestBudgetText;

    $("usage-spend").textContent = spendStr;
    $("usage-projected").textContent = `$${Number(s.projected_month_usd || 0).toFixed(4)}`;
    $("usage-tokens").textContent = `${s.total_tokens || 0} (${s.cache_read_tokens || 0})`;
    $("usage-hardstop").textContent = data.hard_stop ? "ON" : "OFF";

    const risk = $("usage-risk");
    risk.textContent = s.risk_level || "safe";
    risk.className = pillClass(s.risk_level || "safe");

    const pct = Math.min(100, Math.max(0, Number(s.used_percent || 0)));
    $("usage-bar-label").textContent = s.monthly_limit_usd > 0 ? `${pct.toFixed(1)}%` : "Unbounded";
    $("usage-limit-label").textContent = s.monthly_limit_usd > 0 ? `Limit: $${Number(s.monthly_limit_usd).toFixed(2)} USD` : "No monthly limit";
    const fill = $("usage-bar-fill");
    fill.style.width = `${pct}%`;
    fill.style.background = s.risk_level === "danger" ? "var(--danger)" : s.risk_level === "warning" ? "var(--warn)" : "var(--ok)";

    const tbody = $("usage-agent-body");
    clearEl(tbody);
    const rows = Array.isArray(s.by_agent) ? s.by_agent : [];
    if (!rows.length) {
      appendEmptyRow(tbody, 6, t("usage_no_rows"));
      updateHealthyFold(Number($("inbox-total-pill").textContent || 0));
      return;
    }
    rows.forEach((r) => {
      const tr = el("tr");
      [r.agent_name, r.calls, r.prompt_tokens, r.cache_read_tokens, r.completion_tokens, `$${Number(r.cost_usd || 0).toFixed(4)}`].forEach((v) => {
        tr.appendChild(el("td", "mono", v));
      });
      tbody.appendChild(tr);
    });
    updateHealthyFold(Number($("inbox-total-pill").textContent || 0));
  }

  function renderDoctorAndJobs() {
    if (!state.doctor) return;
    const doc = state.doctor;
    const overall = $("doctor-overall");
    overall.textContent = doc.overall_state || "-";
    overall.className = pillClass(doc.overall_state);

    const checks = Array.isArray(doc.checks) ? doc.checks.slice() : [];
    const rankState = (st) => {
      const s = String(st || "").toLowerCase();
      if (["danger", "error", "critical", "failed"].includes(s)) return 0;
      if (["warning", "warn", "stale"].includes(s)) return 1;
      return 2;
    };
    checks.sort((a, b) => rankState(a.state) - rankState(b.state));

    let errCnt = 0;
    let warnCnt = 0;
    let okCnt = 0;
    checks.forEach((c) => {
      const r = rankState(c.state);
      if (r === 0) errCnt++;
      else if (r === 1) warnCnt++;
      else okCnt++;
    });
    const countsEl = $("doctor-counts");
    clearEl(countsEl);
    if (errCnt > 0) countsEl.appendChild(el("span", "pill pill-danger", `error: ${errCnt}`));
    if (warnCnt > 0) countsEl.appendChild(el("span", "pill pill-warn", `warning: ${warnCnt}`));
    countsEl.appendChild(el("span", "pill pill-ok", `ok: ${okCnt}`));

    const grid = $("doctor-grid");
    clearEl(grid);
    doctorCardEntries = [];
    checks.forEach((c) => {
      const r = rankState(c.state);
      const cls = r === 0 ? "health-card health-card-danger" : (r === 1 ? "health-card health-card-warn" : "health-card");
      const card = el("div", cls);
      const top = el("div", "health-top");
      const nameEl = el("span", "health-name", c.name);
      nameEl.title = c.name || "";
      top.appendChild(nameEl);
      top.appendChild(el("span", pillClass(c.state), c.state));
      card.appendChild(top);

      const body = el("div", "health-body");
      const detailText = c.detail || "";
      const detailEl = el("div", "health-detail", detailText);
      body.appendChild(detailEl);

      let hintEl = null;
      const hintText = c.action_hint || "";
      if (hintText) {
        hintEl = el("div", "health-hint", `Hint: ${hintText}`);
        body.appendChild(hintEl);
      }
      card.appendChild(body);

      const foot = el("div", "health-foot");
      const moreBtn = el("button", "btn btn-ghost btn-xs hidden", t("btn_details"));
      moreBtn.type = "button";
      moreBtn.onclick = () => {
        openDetailModal({
          title: c.name || "",
          status: c.state || "",
          detail: detailText,
          hint: hintText,
        });
      };
      foot.appendChild(moreBtn);
      card.appendChild(foot);

      doctorCardEntries.push({ detailEl, hintEl, moreBtn, detail: detailText, hint: hintText });
      grid.appendChild(card);
    });
    requestAnimationFrame(syncDoctorCardOverflow);

    const jobsList = $("jobs-list");
    clearEl(jobsList);
    const jobs = state.jobs || [];
    if (!jobs.length) {
      jobsList.appendChild(el("div", "muted", t("no_items")));
      return;
    }
    jobs.forEach((j) => {
      const row = el("div", "job-item");
      const left = el("div");
      left.appendChild(el("div", "mono", `${j.name} (every ${j.interval})`));
      const outEl = el("div", "muted mono", "");
      left.appendChild(outEl);
      row.appendChild(left);

      const btn = el("button", "btn btn-secondary btn-sm", t("dry_run"));
      btn.onclick = async () => {
        btn.disabled = true;
        try {
          showError("");
          const res = await api(`/api/jobs/${encodeURIComponent(j.name)}/run`, {
            method: "POST",
            body: JSON.stringify({ dry_run: true }),
          });
          const r = res.result || {};
          outEl.textContent = `checked=${r.checked || 0} changed=${r.changed || 0} · ${r.summary || "ok"}`;
        } catch (e) {
          showError(e.message);
        } finally {
          btn.disabled = false;
        }
      };
      row.appendChild(btn);
      jobsList.appendChild(row);
    });
  }

  async function loadDoctorAndJobs() {
    const [doc, jobsRes] = await Promise.all([api("/api/doctor"), api("/api/jobs")]);
    state.doctor = doc;
    state.jobs = Array.isArray(jobsRes.jobs) ? jobsRes.jobs : [];
    renderDoctorAndJobs();
  }

  $("usage-month").onchange = () => loadUsage().catch((e) => showError(e.message));

  $("sec-form").onsubmit = async (ev) => {
    ev.preventDefault();
    const btn = $("sec-run");
    btn.disabled = true;
    try {
      showError("");
      const data = await api("/api/security/scan", {
        method: "POST",
        body: JSON.stringify({
          path: $("sec-path").value.trim(),
          with_llm: $("sec-llm").checked,
        }),
      });
      const rep = data.report || {};
      $("sec-result").classList.remove("hidden");

      const sum = $("sec-summary");
      clearEl(sum);
      const scannedCount = (rep.stats && rep.stats.files_scanned) || 0;
      if (scannedCount === 0) {
        sum.appendChild(el("span", "pill", "empty (0 files)"));
      } else {
        sum.appendChild(el("span", pillClass(rep.verdict), `verdict: ${rep.verdict}`));
      }
      sum.appendChild(el("span", "pill", `risk_score: ${rep.risk_score}/100`));
      sum.appendChild(el("span", "pill", `files: ${scannedCount}`));
      sum.appendChild(el("span", "pill", `redlines: ${(rep.stats && rep.stats.redline_hits) || 0}`));
      sum.appendChild(el("span", "pill", `denoised: ${(rep.stats && rep.stats.denoised_hits) || 0}`));
      if (rep.llm_review && rep.llm_review.enabled) {
        const llmText = rep.llm_review.error
          ? `LLM error: ${rep.llm_review.error}`
          : `LLM: ${rep.llm_review.consistency} — ${rep.llm_review.summary || ""}`;
        sum.appendChild(el("div", "muted", llmText));
      }

      const tbody = $("sec-findings-body");
      clearEl(tbody);
      const findings = Array.isArray(rep.findings) ? rep.findings : [];
      if (!findings.length) {
        const tr = el("tr");
        const msg = scannedCount === 0
          ? (getLang() === "zh" ? "目标目录为空，未发现可扫描文件（可点击上方 agents/ 或输入插件路径）" : "No scannable files found in target directory (try agents/ or a plugin path)")
          : (getLang() === "zh" ? "扫描完成 — 未检出风险项" : "Clean — zero findings.");
        const td = el("td", "muted", msg);
        td.colSpan = 5;
        tr.appendChild(td);
        tbody.appendChild(tr);
      } else {
        findings.forEach((f) => {
          const tr = el("tr");
          tr.appendChild(el("td", "mono", f.redline ? `${f.rule_id} [REDLINE]` : f.rule_id));
          const sevTd = el("td", "col-nowrap");
          sevTd.appendChild(el("span", pillClass(f.severity), f.denoised ? `${f.severity} (denoised)` : f.severity));
          tr.appendChild(sevTd);
          tr.appendChild(el("td", "mono", `${f.file}:${f.line}`));
          tr.appendChild(el("td", "mono muted", f.file_role));
          tr.appendChild(el("td", "", f.message));
          tbody.appendChild(tr);
        });
      }
    } catch (e) {
      showError(e.message);
    } finally {
      btn.disabled = false;
    }
  };

  return { loadUsage, loadDoctorAndJobs, renderDoctorAndJobs };
}
