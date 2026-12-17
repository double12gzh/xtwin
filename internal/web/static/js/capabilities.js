import {
  $,
  api,
  clearEl,
  copyCommandText,
  el,
  openConfirmModal,
  showError,
  showToast,
} from "./core.js";
import { t } from "./i18n.js";
import { state } from "./state.js";

const ONBOARDING_DISMISSED_KEY = "xtwin_onboarding_dismissed";

const GROUP_ORDER = ["executors", "channels", "knowledge", "integrations", "governance"];

const CAPABILITY_FIELDS = {
  "executor.openai": {
    secrets: [{ key: "OPENAI_API_KEY", label: "OPENAI_API_KEY" }],
    fields: [
      { key: "base_url", label: "Base URL", placeholder: "https://api.openai.com/v1 (or http://127.0.0.1:11434/v1)" },
      { key: "model", label: "Model", placeholder: "gpt-4.1-mini" },
      { key: "api_key_env", label: "API Key Env Var", placeholder: "OPENAI_API_KEY" },
    ],
  },
  "executor.acp": {
    fields: [
      { key: "cli_bin", label: "CLI Binary", placeholder: "claude / codex / gemini" },
      { key: "dialect", label: "Dialect", type: "select", options: ["auto", "claude", "codex", "gemini", "generic"] },
      { key: "model", label: "Model", placeholder: "optional default model" },
      { key: "cwd", label: "Working Directory", placeholder: "./" },
      { key: "approval_mode", label: "Approval Mode", type: "select", options: ["", "read_only", "write", "interactive", "auto"] },
    ],
  },
  "executor.pi": {
    fields: [
      { key: "cli_bin", label: "CLI Binary", placeholder: "omp / pi" },
      { key: "dialect", label: "Dialect", type: "select", options: ["auto", "omp", "pi"] },
      { key: "model", label: "Model", placeholder: "optional default model" },
      { key: "cwd", label: "Working Directory", placeholder: "./" },
    ],
  },
  "executor.multica": {
    fields: [
      { key: "cli_bin", label: "CLI Binary", placeholder: "multica" },
      { key: "profile", label: "Profile", placeholder: "default" },
      { key: "workspace_slug", label: "Workspace Slug", placeholder: "your-org" },
    ],
  },
  "executor.orca": {
    fields: [
      { key: "cli_bin", label: "CLI Binary", placeholder: "orca" },
      { key: "sender", label: "Sender Name", placeholder: "xtwin" },
    ],
  },
  "executor.cli": {
    fields: [
      { key: "command", label: "Command (space-separated)", placeholder: "/usr/local/bin/my-agent --json" },
      { key: "node_host", label: "Remote Node Host (optional)", placeholder: "" },
    ],
  },
  "channel.web": {
    fields: [
      { key: "addr", label: "Listen Address", placeholder: "127.0.0.1:8080" },
      { key: "public_url", label: "Public URL (optional)", placeholder: "https://xtwin.example.com" },
    ],
  },
  "channel.telegram": {
    secrets: [{ key: "TELEGRAM_BOT_TOKEN", label: "TELEGRAM_BOT_TOKEN" }],
    fields: [
      { key: "bot_username", label: "Bot Username", placeholder: "my_xtwin_bot" },
      { key: "default_chat_id", label: "Default Chat ID", placeholder: "123456789" },
      { key: "token_env", label: "Token Env Var", placeholder: "TELEGRAM_BOT_TOKEN" },
    ],
  },
  "channel.feishu": {
    fields: [
      { key: "cli_bin", label: "CLI Binary", placeholder: "lark-cli" },
      { key: "tenant_domain", label: "Tenant Domain", placeholder: "example.feishu.cn" },
      { key: "default_chat_id", label: "Default Chat ID", placeholder: "oc_demo" },
    ],
  },
  "channel.dingtalk": {
    fields: [
      { key: "cli_bin", label: "CLI Binary", placeholder: "dws" },
      { key: "profile", label: "DWS Profile", placeholder: "default" },
      { key: "listen_kind", label: "Listen Kind", type: "select", options: ["at-me", "all-direct", "all-group", "group"] },
      { key: "default_chat_id", label: "Default Chat ID", placeholder: "cid_demo" },
    ],
  },
  "knowledge.local_vault": {
    fields: [
      { key: "vault_id", label: "Vault ID", placeholder: "local" },
      { key: "root_path", label: "Vault Directory Path", placeholder: "./vault" },
    ],
  },
  "knowledge.git_vault": {
    fields: [
      { key: "vault_id", label: "Vault ID", placeholder: "team" },
      { key: "git_remote_url", label: "Git Remote URL", placeholder: "https://git.example.com/your-org/vault.git" },
      { key: "git_default_branch", label: "Default Branch", placeholder: "main" },
      { key: "root_path", label: "Local Clone Path", placeholder: "./vault-team" },
    ],
  },
  "knowledge.embeddings": {
    secrets: [{ key: "OPENAI_API_KEY", label: "OPENAI_API_KEY" }],
    fields: [
      { key: "base_url", label: "Embedding Base URL", placeholder: "https://api.openai.com/v1" },
      { key: "model", label: "Embedding Model", placeholder: "text-embedding-3-small" },
      { key: "api_key_env", label: "API Key Env Var", placeholder: "OPENAI_API_KEY" },
    ],
  },
  "integration.forge": {
    secrets: [
      { key: "GITHUB_TOKEN", label: "GITHUB_TOKEN" },
      { key: "GITLAB_TOKEN", label: "GITLAB_TOKEN" },
      { key: "GITCODE_TOKEN", label: "GITCODE_TOKEN" },
    ],
    fields: [
      { key: "name", label: "Alias", placeholder: "primary" },
      { key: "forge", label: "Forge Provider", type: "select", options: ["github", "gitlab", "gitcode"] },
      { key: "repo", label: "Repository (owner/repo)", placeholder: "your-org/sample-service" },
      { key: "default_branch", label: "Default Branch", placeholder: "main" },
    ],
  },
  "integration.mcp": {
    fields: [
      { key: "name", label: "Server Name", placeholder: "notes-mcp" },
      { key: "transport", label: "Transport", type: "select", options: ["stdio", "http", "sse"] },
      { key: "command", label: "Command (for stdio)", placeholder: "npx @modelcontextprotocol/server-filesystem@0.6.2 ./docs" },
      { key: "url", label: "URL (for http/sse)", placeholder: "http://127.0.0.1:8787/mcp" },
    ],
  },
  "integration.plugins": {
    fields: [
      { key: "name", label: "Plugin Name", placeholder: "custom-plugin" },
      { key: "kind", label: "Kind", type: "select", options: ["hook", "executor", "channel", "tracker"] },
      { key: "transport", label: "Transport", type: "select", options: ["stdio", "http"] },
      { key: "command", label: "Command (for stdio)", placeholder: "python3 plugins/demo/main.py" },
      { key: "url", label: "URL (for http)", placeholder: "http://127.0.0.1:9090/hook" },
    ],
  },
  "governance.gate": {
    fields: [
      { key: "mode", label: "Approval Mode", type: "select", options: ["ALL_MANUAL", "AUTO_LOW_RISK", "AUTO"] },
      { key: "paused", label: "Paused", type: "checkbox" },
    ],
  },
  "governance.budget": {
    fields: [
      { key: "monthly_limit_usd", label: "Monthly Limit (USD)", type: "number", placeholder: "25" },
      { key: "warn_percent", label: "Warn Threshold (%)", type: "number", placeholder: "80" },
      { key: "hard_stop", label: "Hard Stop Circuit Breaker", type: "checkbox" },
    ],
  },
  "governance.security_scan": {
    fields: [
      { key: "enforce_on_load", label: "Enforce Security Scan on Load", type: "checkbox" },
      { key: "lockfile_path", label: "Lockfile Path (optional)", placeholder: "plugins/xtwin-plugins.lock.json" },
    ],
  },
};

function statePillInfo(capState) {
  switch (capState) {
    case "enabled":
      return { label: t("cap_state_enabled"), cls: "pill pill-ok", cardCls: "cap-card cap-card-enabled" };
    case "ready":
      return { label: t("cap_state_ready"), cls: "pill pill-accent", cardCls: "cap-card" };
    case "missing_prereq":
      return { label: t("cap_state_missing_prereq"), cls: "pill pill-warn", cardCls: "cap-card cap-card-missing" };
    case "explicitly_disabled":
      return { label: t("cap_state_explicitly_disabled"), cls: "pill", cardCls: "cap-card cap-card-dismissed" };
    default:
      return { label: capState || "-", cls: "pill", cardCls: "cap-card" };
  }
}

function groupLabel(group) {
  return t(`cap_group_${group}`);
}

export function createCapabilitiesView({ switchTab, refreshAll }) {
  let drawerFields = {};
  let drawerSecrets = {};

  function getCapabilitiesList() {
    const rep = state.capabilities.report;
    return rep && Array.isArray(rep.capabilities) ? rep.capabilities : [];
  }

  function findCapability(id) {
    return getCapabilitiesList().find((c) => c.id === id) || null;
  }

  function isOnboardingDismissed() {
    try {
      return localStorage.getItem(ONBOARDING_DISMISSED_KEY) === "1";
    } catch (_) {
      return false;
    }
  }

  function setOnboardingDismissed(val) {
    try {
      if (val) localStorage.setItem(ONBOARDING_DISMISSED_KEY, "1");
      else localStorage.removeItem(ONBOARDING_DISMISSED_KEY);
    } catch (_) {
      // Ignore storage quota errors.
    }
  }

  function renderOnboardingBanner() {
    const card = $("onboarding-card");
    if (!card) return;
    const rep = state.capabilities.report;
    const needs = !!(rep && rep.needs_onboarding);
    const show = needs && !isOnboardingDismissed();
    card.classList.toggle("hidden", !show);

    const reopenBtn = $("cap-reopen-onboarding");
    if (reopenBtn) {
      reopenBtn.classList.toggle("hidden", !needs || show);
    }
  }

  function renderReloadBanner() {
    const banner = $("banner-cap-reload");
    if (!banner) return;
    const { reloadRequired, restartRequired, reloadSupported, lastAppliedFiles } = state.capabilities;
    if (!reloadRequired && !restartRequired) {
      banner.classList.add("hidden");
      clearEl(banner);
      return;
    }
    clearEl(banner);
    const filesText = (lastAppliedFiles && lastAppliedFiles.length ? lastAppliedFiles : ["config.local.yaml"]).join(", ");
    banner.className = restartRequired ? "banner banner-warn" : "banner banner-info";

    const msgEl = el(
      "span",
      "",
      restartRequired
        ? t("cap_banner_restart_msg", { files: filesText })
        : t("cap_banner_reload_msg", { files: filesText })
    );
    banner.appendChild(msgEl);

    const actions = el("div", "row-gap");
    if (reloadRequired && reloadSupported && !restartRequired) {
      const reloadBtn = el("button", "btn btn-primary btn-xs", t("cap_banner_reload_btn"));
      reloadBtn.type = "button";
      reloadBtn.onclick = async () => {
        reloadBtn.disabled = true;
        reloadBtn.textContent = t("cap_banner_reloading");
        try {
          await api("/api/v1/runtime/reload", { method: "POST", body: JSON.stringify({}) });
          state.capabilities.reloadRequired = false;
          renderReloadBanner();
          showToast(t("cap_toast_reloaded"), "ok");
          await refreshAll();
        } catch (e) {
          showError(e.message);
          reloadBtn.disabled = false;
          reloadBtn.textContent = t("cap_banner_reload_btn");
        }
      };
      actions.appendChild(reloadBtn);
    } else if (restartRequired) {
      const cmdCode = el("code", "mono small", t("cap_banner_restart_cmd"));
      const copyBtn = el("button", "btn btn-secondary btn-xs", t("btn_copy"));
      copyBtn.type = "button";
      copyBtn.onclick = () => copyCommandText(t("cap_banner_restart_cmd"));
      actions.appendChild(cmdCode);
      actions.appendChild(copyBtn);
    }

    const closeBtn = el("button", "btn btn-ghost btn-xs", "×");
    closeBtn.type = "button";
    closeBtn.onclick = () => {
      state.capabilities.reloadRequired = false;
      state.capabilities.restartRequired = false;
      renderReloadBanner();
    };
    actions.appendChild(closeBtn);
    banner.appendChild(actions);
    banner.classList.remove("hidden");
  }

  function renderFilterPills() {
    const bar = $("cap-state-filters");
    if (!bar) return;
    clearEl(bar);
    const rep = state.capabilities.report;
    const sum = (rep && rep.summary) || { total: 0, enabled: 0, ready: 0, missing_prereq: 0, explicitly_disabled: 0 };
    const filters = [
      { key: "all", label: `${t("cap_filter_all")} (${sum.total || 0})` },
      { key: "enabled", label: `${t("cap_filter_enabled")} (${sum.enabled || 0})` },
      { key: "ready", label: `${t("cap_filter_ready")} (${sum.ready || 0})` },
      { key: "missing_prereq", label: `${t("cap_filter_missing_prereq")} (${sum.missing_prereq || 0})` },
      { key: "explicitly_disabled", label: `${t("cap_filter_explicitly_disabled")} (${sum.explicitly_disabled || 0})` },
    ];
    filters.forEach((f) => {
      const btn = el("button", state.capabilities.stateFilter === f.key ? "chip active" : "chip", f.label);
      btn.type = "button";
      btn.onclick = () => {
        state.capabilities.stateFilter = f.key;
        renderCapabilitiesView();
      };
      bar.appendChild(btn);
    });
  }

  function renderCapabilitiesView() {
    const rep = state.capabilities.report;
    renderOnboardingBanner();
    renderReloadBanner();
    renderFilterPills();

    const sum = (rep && rep.summary) || {};
    if ($("cap-kpi-enabled")) $("cap-kpi-enabled").textContent = String(sum.enabled || 0);
    if ($("cap-kpi-ready")) $("cap-kpi-ready").textContent = String(sum.ready || 0);
    if ($("cap-kpi-missing")) $("cap-kpi-missing").textContent = String(sum.missing_prereq || 0);
    if ($("cap-kpi-dismissed")) $("cap-kpi-dismissed").textContent = String(sum.explicitly_disabled || 0);

    const activeFilter = state.capabilities.stateFilter || "all";
    document.querySelectorAll(".cap-kpi-card[data-cap-filter]").forEach((card) => {
      const matched = card.dataset.capFilter === activeFilter;
      card.classList.toggle("active", matched);
      card.setAttribute("aria-pressed", matched ? "true" : "false");
    });

    const container = $("cap-groups-container");
    if (!container) return;
    clearEl(container);

    if (!rep) {
      container.appendChild(el("div", "card muted", t("no_items")));
      return;
    }

    const q = (state.capabilities.query || "").trim().toLowerCase();
    const stateFilter = state.capabilities.stateFilter || "all";
    const byGroup = rep.by_group || {};
    const groups = Array.isArray(rep.groups) && rep.groups.length ? rep.groups : GROUP_ORDER;
    let totalShown = 0;

    groups.forEach((grp) => {
      const rawItems = Array.isArray(byGroup[grp]) ? byGroup[grp] : [];
      const items = rawItems.filter((item) => {
        if (stateFilter !== "all" && item.state !== stateFilter) return false;
        if (q) {
          const hay = `${item.id} ${item.name} ${item.value_summary || ""} ${item.health_detail || ""}`.toLowerCase();
          if (!hay.includes(q)) return false;
        }
        return true;
      });
      if (items.length === 0) return;
      totalShown += items.length;

      const sec = el("div", "card cap-group-section");
      const head = el("div", "cap-group-head");
      const titleWrap = el("div", "cap-group-title");
      titleWrap.appendChild(el("span", "", groupLabel(grp)));
      titleWrap.appendChild(el("span", "pill", String(items.length)));
      head.appendChild(titleWrap);
      sec.appendChild(head);

      const grid = el("div", "cap-grid");
      items.forEach((item) => {
        grid.appendChild(buildCapabilityCard(item));
      });
      sec.appendChild(grid);
      container.appendChild(sec);
    });

    if (totalShown === 0) {
      container.appendChild(el("div", "card muted", t("no_items")));
    }
  }

  function buildCapabilityCard(item) {
    const info = statePillInfo(item.state);
    const card = el("div", info.cardCls);
    card.dataset.capId = item.id;
    card.onclick = (ev) => {
      if (ev.target.closest("button")) return;
      openDrawer(item.id);
    };

    const head = el("div", "cap-card-head");
    const titleCol = el("div");
    titleCol.appendChild(el("div", "cap-card-title", item.name));
    titleCol.appendChild(el("div", "cap-card-id", item.id));
    head.appendChild(titleCol);
    head.appendChild(el("span", info.cls, info.label));
    card.appendChild(head);

    card.appendChild(el("div", "cap-card-desc", item.value_summary || ""));

    const meta = el("div", "cap-card-meta");
    if (item.state === "enabled" && item.health_detail) {
      meta.appendChild(el("span", item.healthy ? "pill pill-ok" : "pill pill-danger", item.health_detail));
    }
    if (Array.isArray(item.missing_clis) && item.missing_clis.length > 0) {
      meta.appendChild(el("span", "pill pill-warn", `CLI: ${item.missing_clis.join(", ")}`));
    }
    if (Array.isArray(item.missing_env_vars) && item.missing_env_vars.length > 0) {
      meta.appendChild(el("span", "pill pill-warn", `ENV: ${item.missing_env_vars.join(", ")}`));
    }
    if (meta.childNodes.length > 0) {
      card.appendChild(meta);
    }

    const actions = el("div", "cap-card-actions");
    const leftBtns = el("div", "row-gap");
    const rightBtns = el("div", "row-gap");

    if (item.state === "ready") {
      const quickBtn = el("button", "btn btn-primary btn-xs", t("cap_btn_enable_now"));
      quickBtn.type = "button";
      quickBtn.onclick = () => {
        if (item.id === "integration.mcp" || item.id === "executor.cli") {
          openDrawer(item.id);
          return;
        }
        applyCapability(item, "enable", {}, {}, {});
      };
      leftBtns.appendChild(quickBtn);

      const cfgBtn = el("button", "btn btn-ghost btn-xs", t("cap_btn_configure"));
      cfgBtn.type = "button";
      cfgBtn.onclick = () => openDrawer(item.id);
      leftBtns.appendChild(cfgBtn);

      const disBtn = el("button", "btn btn-ghost btn-xs", t("cap_btn_dismiss"));
      disBtn.type = "button";
      disBtn.onclick = () => applyCapability(item, "dismiss", {}, {}, {});
      rightBtns.appendChild(disBtn);
    } else if (item.state === "missing_prereq") {
      const cfgBtn = el("button", "btn btn-secondary btn-xs", t("cap_btn_configure"));
      cfgBtn.type = "button";
      cfgBtn.onclick = () => openDrawer(item.id);
      leftBtns.appendChild(cfgBtn);

      const disBtn = el("button", "btn btn-ghost btn-xs", t("cap_btn_dismiss"));
      disBtn.type = "button";
      disBtn.onclick = () => applyCapability(item, "dismiss", {}, {}, {});
      rightBtns.appendChild(disBtn);
    } else if (item.state === "explicitly_disabled") {
      const restoreBtn = el("button", "btn btn-secondary btn-xs", t("cap_btn_undismiss"));
      restoreBtn.type = "button";
      restoreBtn.onclick = () => applyCapability(item, "undismiss", {}, {}, {});
      leftBtns.appendChild(restoreBtn);
    } else {
      const cfgBtn = el("button", "btn btn-secondary btn-xs", t("cap_btn_configure"));
      cfgBtn.type = "button";
      cfgBtn.onclick = () => openDrawer(item.id);
      leftBtns.appendChild(cfgBtn);
    }

    actions.appendChild(leftBtns);
    actions.appendChild(rightBtns);
    card.appendChild(actions);
    return card;
  }

  function closeDrawer() {
    state.capabilities.selectedId = "";
    drawerFields = {};
    drawerSecrets = {};
    const backdrop = $("cap-drawer-backdrop");
    if (backdrop) backdrop.classList.add("hidden");
  }

  function collectDrawerPayload() {
    const settings = {};
    Object.keys(drawerFields).forEach((k) => {
      const input = drawerFields[k];
      if (!input) return;
      if (input.type === "checkbox") {
        settings[k] = !!input.checked;
      } else if (input.type === "number") {
        const raw = String(input.value || "").trim();
        if (raw !== "") {
          const n = Number(raw);
          if (!Number.isNaN(n)) settings[k] = n;
        }
      } else {
        const val = String(input.value || "").trim();
        if (val !== "") settings[k] = val;
      }
    });

    const secrets = {};
    Object.keys(drawerSecrets).forEach((k) => {
      const input = drawerSecrets[k];
      if (!input) return;
      const val = String(input.value || "").trim();
      if (val !== "") secrets[k] = val;
    });
    return { settings, secrets };
  }

  function openDrawer(capID) {
    const item = findCapability(capID);
    if (!item) return;
    state.capabilities.selectedId = capID;
    drawerFields = {};
    drawerSecrets = {};

    const backdrop = $("cap-drawer-backdrop");
    const titleEl = $("cap-drawer-title");
    const idEl = $("cap-drawer-id");
    const stateEl = $("cap-drawer-state");
    const bodyEl = $("cap-drawer-body");
    const footerEl = $("cap-drawer-footer");
    if (!backdrop || !bodyEl || !footerEl) return;

    const info = statePillInfo(item.state);
    titleEl.textContent = item.name;
    idEl.textContent = `${item.id} · ${item.hot_reloadable ? t("cap_drawer_hot_reload") : t("cap_drawer_restart_needed")}`;
    stateEl.textContent = info.label;
    stateEl.className = info.cls;

    clearEl(bodyEl);
    clearEl(footerEl);

    // Value summary
    bodyEl.appendChild(el("div", "muted", item.value_summary || ""));

    // Health detail if enabled
    if (item.state === "enabled" && item.health_detail) {
      const healthBox = el("div", "subcard");
      healthBox.appendChild(el("div", "kpi-label", t("cap_drawer_health")));
      healthBox.appendChild(el("div", item.healthy ? "mono small" : "mono small", item.health_detail));
      bodyEl.appendChild(healthBox);
    }

    // Install hint & missing CLIs (copyable)
    if (item.install_hint || (item.missing_clis && item.missing_clis.length > 0)) {
      const hintBox = el("div", "cap-hint-box");
      const hintHead = el("div", "cap-field-label");
      hintHead.appendChild(el("span", "", t("cap_drawer_install_hint")));
      const copyHintBtn = el("button", "btn btn-ghost btn-xs", t("btn_copy"));
      copyHintBtn.type = "button";
      copyHintBtn.onclick = () => copyCommandText(item.install_hint || "");
      hintHead.appendChild(copyHintBtn);
      hintBox.appendChild(hintHead);

      if (item.missing_clis && item.missing_clis.length > 0) {
        hintBox.appendChild(el("div", "pill pill-warn", `Missing CLI: ${item.missing_clis.join(", ")}`));
      }
      if (item.install_hint) {
        hintBox.appendChild(el("code", "mono small", item.install_hint));
      }
      bodyEl.appendChild(hintBox);
    }

    const schema = CAPABILITY_FIELDS[item.id] || { fields: [], secrets: [] };
    const currentSettings = (state.capabilities.report && state.capabilities.report.current_settings && state.capabilities.report.current_settings[item.id]) || {};

    // Secret inputs (masked password inputs, saved to .env)
    const secretDefs = Array.isArray(schema.secrets) ? schema.secrets : [];
    if (secretDefs.length > 0) {
      const secBlock = el("div", "stack");
      secBlock.appendChild(el("div", "card-title small", t("cap_drawer_secrets_title")));
      secretDefs.forEach((sd) => {
        const present = !!(item.env_present && item.env_present[sd.key]);
        const field = el("div", "cap-field");
        const labelRow = el("div", "cap-field-label");
        labelRow.appendChild(el("span", "mono", sd.label));
        labelRow.appendChild(
          el("span", present ? "pill pill-ok" : "pill pill-warn", present ? t("cap_drawer_env_configured") : t("cap_drawer_env_missing"))
        );
        field.appendChild(labelRow);

        const inp = el("input", "input input-sm mono");
        inp.type = "password";
        inp.autocomplete = "off";
        inp.setAttribute("data-1p-ignore", "true");
        inp.setAttribute("data-lpignore", "true");
        inp.placeholder = present ? t("cap_drawer_secret_keep_ph") : t("cap_drawer_secret_ph");
        drawerSecrets[sd.key] = inp;
        field.appendChild(inp);
        secBlock.appendChild(field);
      });
      bodyEl.appendChild(secBlock);
    }

    // Settings inputs (saved to config.local.yaml)
    const fieldDefs = Array.isArray(schema.fields) ? schema.fields : [];
    if (fieldDefs.length > 0) {
      const setBlock = el("div", "stack");
      setBlock.appendChild(el("div", "card-title small", t("cap_drawer_settings_title")));
      fieldDefs.forEach((fd) => {
        const curVal = currentSettings[fd.key];
        const field = el("div", "cap-field");
        if (fd.type === "checkbox") {
          const chkLabel = el("label", "checkbox-label");
          const chk = el("input");
          chk.type = "checkbox";
          chk.checked = !!curVal;
          chkLabel.appendChild(chk);
          chkLabel.appendChild(el("span", "", fd.label));
          drawerFields[fd.key] = chk;
          field.appendChild(chkLabel);
        } else if (fd.type === "select") {
          field.appendChild(el("div", "cap-field-label", fd.label));
          const sel = el("select", "select select-sm");
          (fd.options || []).forEach((optVal) => {
            const o = el("option", "", optVal || "(default)");
            o.value = optVal;
            if (curVal !== undefined && String(curVal).toLowerCase() === String(optVal).toLowerCase()) {
              o.selected = true;
            }
            sel.appendChild(o);
          });
          drawerFields[fd.key] = sel;
          field.appendChild(sel);
        } else {
          field.appendChild(el("div", "cap-field-label", fd.label));
          const inp = el("input", "input input-sm mono");
          inp.type = fd.type === "number" ? "number" : "text";
          if (fd.type === "number") inp.step = "any";
          inp.placeholder = fd.placeholder || "";
          if (curVal !== undefined && curVal !== null && curVal !== "") {
            inp.value = String(curVal);
          }
          drawerFields[fd.key] = inp;
          field.appendChild(inp);
        }
        setBlock.appendChild(field);
      });
      bodyEl.appendChild(setBlock);
    }

    // Test Connectivity Result container
    const testResultBox = el("div", "cap-test-result hidden");
    bodyEl.appendChild(testResultBox);

    // Footer buttons
    const leftFooter = el("div", "row-gap");
    const rightFooter = el("div", "row-gap");

    const testBtn = el("button", "btn btn-secondary btn-sm", t("cap_btn_test"));
    testBtn.type = "button";
    testBtn.onclick = async () => {
      testBtn.disabled = true;
      testBtn.textContent = t("cap_btn_testing");
      clearEl(testResultBox);
      testResultBox.classList.add("hidden");
      try {
        const { settings, secrets } = collectDrawerPayload();
        const payload = {
          settings,
          env_values: secrets,
        };
        if (settings.base_url) payload.base_url = settings.base_url;
        if (settings.model) payload.model = settings.model;
        if (settings.cli_bin) payload.cli_bin = settings.cli_bin;
        if (settings.root_path) payload.root_path = settings.root_path;

        const res = await api(`/api/v1/capabilities/${encodeURIComponent(item.id)}/test`, {
          method: "POST",
          body: JSON.stringify(payload),
        });
        testResultBox.className = res.passed ? "cap-test-result test-ok" : "cap-test-result test-fail";
        testResultBox.appendChild(
          el("strong", "", res.passed ? t("cap_drawer_test_passed") : `${t("cap_drawer_test_failed")}: ${res.summary || ""}`)
        );
        (res.checks || []).forEach((chk) => {
          const row = el("div", "cap-check-row");
          row.appendChild(el("span", "", chk.passed ? "✅" : "❌"));
          row.appendChild(el("span", "mono", `${chk.name}: ${chk.detail}`));
          testResultBox.appendChild(row);
        });
        testResultBox.classList.remove("hidden");
      } catch (e) {
        testResultBox.className = "cap-test-result test-fail";
        testResultBox.appendChild(el("div", "", e.message));
        testResultBox.classList.remove("hidden");
      } finally {
        testBtn.disabled = false;
        testBtn.textContent = t("cap_btn_test");
      }
    };
    leftFooter.appendChild(testBtn);

    if (item.state === "enabled") {
      const disableBtn = el("button", "btn btn-danger btn-sm", t("cap_btn_disable"));
      disableBtn.type = "button";
      disableBtn.onclick = () => applyCapability(item, "disable", {}, {}, { closeAfter: true });
      leftFooter.appendChild(disableBtn);
    } else if (item.state === "explicitly_disabled") {
      const restoreBtn = el("button", "btn btn-ghost btn-sm", t("cap_btn_undismiss"));
      restoreBtn.type = "button";
      restoreBtn.onclick = () => applyCapability(item, "undismiss", {}, {}, { closeAfter: true });
      leftFooter.appendChild(restoreBtn);
    } else {
      const dismissBtn = el("button", "btn btn-ghost btn-sm", t("cap_btn_dismiss"));
      dismissBtn.type = "button";
      dismissBtn.onclick = () => applyCapability(item, "dismiss", {}, {}, { closeAfter: true });
      leftFooter.appendChild(dismissBtn);
    }

    const saveBtn = el("button", "btn btn-primary btn-sm", t("cap_btn_save_enable"));
    saveBtn.type = "button";
    saveBtn.onclick = async () => {
      saveBtn.disabled = true;
      saveBtn.textContent = t("cap_btn_saving");
      const { settings, secrets } = collectDrawerPayload();
      try {
        await applyCapability(item, "enable", settings, secrets, { closeAfter: true });
      } finally {
        saveBtn.disabled = false;
        saveBtn.textContent = t("cap_btn_save_enable");
      }
    };
    rightFooter.appendChild(saveBtn);

    footerEl.appendChild(leftFooter);
    footerEl.appendChild(rightFooter);

    backdrop.classList.remove("hidden");
  }

  async function applyCapability(item, action, settings, secrets, opts = {}) {
    showError("");
    const body = { action, settings, secrets };
    if (opts.confirmToken) body.confirm_token = opts.confirmToken;
    if (opts.confirmed) body.confirmed = true;

    try {
      const res = await api(`/api/v1/capabilities/${encodeURIComponent(item.id)}/apply`, {
        method: "POST",
        body: JSON.stringify(body),
      });

      if (res.reload_required) state.capabilities.reloadRequired = true;
      if (res.restart_required) state.capabilities.restartRequired = true;
      if (Array.isArray(res.applied_files)) {
        state.capabilities.lastAppliedFiles = res.applied_files;
      }

      const filesText = (res.applied_files || ["config.local.yaml"]).join(", ");
      if (action === "enable") showToast(t("cap_toast_enabled", { name: item.name, files: filesText }), "ok");
      else if (action === "disable") showToast(t("cap_toast_disabled", { name: item.name }), "warn");
      else if (action === "dismiss") showToast(t("cap_toast_dismissed", { name: item.name }), "ok");
      else showToast(t("cap_toast_undismissed", { name: item.name }), "ok");

      if (opts.closeAfter) closeDrawer();
      await loadCapabilities();
      if (typeof refreshAll === "function") await refreshAll();
    } catch (e) {
      if (e && e.data && e.data.confirmation_required && e.data.confirm_token && !opts.confirmToken) {
        openConfirmModal(t("cap_confirm_gov_title"), e.data.error || e.message, () => {
          applyCapability(item, action, settings, secrets, {
            ...opts,
            confirmToken: e.data.confirm_token,
            confirmed: true,
          });
        });
        return;
      }
      showError(e.message || String(e));
    }
  }

  async function loadCapabilities() {
    const data = await api("/api/v1/capabilities");
    state.capabilities.report = data;
    state.capabilities.reloadSupported = !!data.reload_supported;
    state.capabilities.onboardingChecked = true;
    renderCapabilitiesView();
    return data;
  }

  function wireStaticControls() {
    document.querySelectorAll(".cap-kpi-card[data-cap-filter]").forEach((card) => {
      card.onclick = () => {
        const target = card.dataset.capFilter || "all";
        state.capabilities.stateFilter = state.capabilities.stateFilter === target ? "all" : target;
        renderCapabilitiesView();
      };
    });

    const searchEl = $("cap-search");
    if (searchEl) {
      searchEl.oninput = (ev) => {
        state.capabilities.query = ev.target.value || "";
        renderCapabilitiesView();
      };
    }

    const drawerClose = $("cap-drawer-close");
    if (drawerClose) drawerClose.onclick = () => closeDrawer();
    const drawerBackdrop = $("cap-drawer-backdrop");
    if (drawerBackdrop) {
      drawerBackdrop.addEventListener("click", (ev) => {
        if (ev.target === drawerBackdrop) closeDrawer();
      });
    }

    const skipBtn = $("onboarding-skip");
    if (skipBtn) {
      skipBtn.onclick = () => {
        setOnboardingDismissed(true);
        renderOnboardingBanner();
      };
    }
    const openCapsBtn = $("onboarding-open-caps");
    if (openCapsBtn) {
      openCapsBtn.onclick = () => switchTab("capabilities");
    }
    const reopenBtn = $("cap-reopen-onboarding");
    if (reopenBtn) {
      reopenBtn.onclick = () => {
        setOnboardingDismissed(false);
        renderOnboardingBanner();
      };
    }

    const step1Btn = $("onboarding-step-1-btn");
    if (step1Btn) {
      step1Btn.onclick = async () => {
        switchTab("capabilities");
        if (!state.capabilities.report) await loadCapabilities();
        openDrawer("executor.openai");
      };
    }
    const step2Btn = $("onboarding-step-2-btn");
    if (step2Btn) {
      step2Btn.onclick = async () => {
        state.capabilities.stateFilter = "all";
        state.capabilities.query = "";
        switchTab("capabilities");
        if (!state.capabilities.report) await loadCapabilities();
        const groupsEl = $("cap-groups-container");
        if (groupsEl) groupsEl.scrollIntoView({ behavior: "smooth", block: "start" });
      };
    }
    const step3Btn = $("onboarding-step-3-btn");
    if (step3Btn) {
      step3Btn.onclick = async () => {
        switchTab("capabilities");
        if (!state.capabilities.report) await loadCapabilities();
        openDrawer("knowledge.local_vault");
      };
    }
    const step4Btn = $("onboarding-step-4-btn");
    if (step4Btn) {
      step4Btn.onclick = () => switchTab("doctor");
    }
  }

  wireStaticControls();

  return {
    loadCapabilities,
    renderCapabilitiesView,
    openDrawer,
    closeDrawer,
  };
}
