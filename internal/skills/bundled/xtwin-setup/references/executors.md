# Executor Selection & Configuration Reference

Use Step 1 probe results to recommend the simplest executor that actually works on the user's machine.

## Selection Matrix

| Executor `type` | External CLI Needed | Best For | Fallback When Missing |
| :--- | :--- | :--- | :--- |
| `openai` | None | `solo` personal assistant, OpenAI / DeepSeek / Ollama / vLLM / LiteLLM gateways, MCP tool calling | Works locally with Ollama (`http://localhost:11434/v1`) or any API key |
| `acp` | `claude` / `codex` / `gemini` | `rd-team` or `solo` coding workflows using standard ACP CLIs | Fall back to `pi`, `cli`, or `openai` |
| `pi` | `omp` or `pi` | `rd-team` long coding sessions with SQLite session resume & cost metrics | Fall back to `acp`, `cli`, or `openai` |
| `cli` | Any local CLI command | Custom script or single-turn CLI invocation via stdin prompt | Fall back to `openai` or `echo` |
| `multica` / `orca` | `multica` or `orca` | Users already running Multica or Orca orchestrators | Keep `enabled: false`; do not require unless user asks |
| `echo` | None | Offline dry-run smoke verification without API credentials | Upgrade to `openai` when ready |

---

## Verified YAML Templates

### 1. Built-in `openai` (Zero External Dependencies)

Works with OpenAI, DeepSeek, Ollama, vLLM, or LiteLLM:

```yaml
executor:
  type: openai
  model: gpt-4o-mini          # Or deepseek-chat / qwen2.5:14b (Ollama)
  base_url: https://api.openai.com/v1
  api_key_env: OPENAI_API_KEY # Keep actual secret in .env
  timeout: 60s
  render_mode: markdown
  strip_think_tags: true
```

For local **Ollama** (no paid API key required):
```yaml
executor:
  type: openai
  model: qwen2.5:14b
  base_url: http://127.0.0.1:11434/v1
  api_key_env: OLLAMA_API_KEY # Put OLLAMA_API_KEY=ollama in .env
  timeout: 120s
```

### 2. Generic `acp`

```yaml
executor:
  type: acp
  render_mode: markdown

executors:
  acp:
    enabled: true
    cli_bin: claude          # claude | codex | gemini
    dialect: auto            # auto | generic | claude | codex | gemini
    session_ttl: 24h
    timeout: 10m
    approval_mode: read_only # auto | read_only | deny_all | interactive | write
```

### 3. Headless `pi` / `omp` Coding Executor

```yaml
executor:
  type: pi
  render_mode: markdown

executors:
  pi:
    enabled: true
    cli_bin: omp             # omp | pi
    dialect: auto            # auto | pi | omp
    mode: json
    session_ttl: 24h
    timeout: 10m
    approval_mode: yolo      # Guarded upstream by XTwin gate
```

### 4. Generic `cli` Stdin Wrapper

```yaml
executor:
  type: cli
  command: ["claude", "-p"]
  timeout: 180s
  render_mode: markdown
```

### 5. Optional Orchestrators (`multica` / `orca`)

Keep both disabled unless the binary is present and the user explicitly chooses to connect them:

```yaml
executors:
  multica:
    enabled: false
  orca:
    enabled: false
```

If enabling `multica`, verify `multica --version` succeeds first, then ask for `workspace_slug` (and `profile` if needed).
If enabling `orca`, verify `orca --version` succeeds first, then configure `executors.orca.cli_bin` and `sender`.

---

## Model Runtime, Catalog & Cost Probes

After configuring an `openai` or `pi`/`omp` executor, verify model health, pricing, and capability tiers:

```bash
# Inspect Pi/OMP runtime model configs, fallback cycles, and high-error telemetry
xtwin doctor models --workspace <dir>

# Reconcile upstream /v1/models or pricing feed against local budget.pricing
xtwin usage catalog --workspace <dir>

# Estimate capability probe cost first, then run live T0-T4 probes and Pareto recommendations
xtwin usage probe --workspace <dir> --dry-run
xtwin usage probe --workspace <dir> > /tmp/probe.json
xtwin usage recommend --workspace <dir> --probe-report /tmp/probe.json
```
