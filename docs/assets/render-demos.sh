#!/usr/bin/env bash
set -euo pipefail

# Reproducibly renders docs/assets/demo-solo.gif and docs/assets/demo-team.gif
# inside an isolated temporary HOME sandbox with fictional Acme workspaces.
# Never reads or exposes real host workspaces, LaunchAgents, or user paths.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
XTWIN_BIN="${XTWIN_BIN:-$REPO_ROOT/bin/xtwin}"

if ! command -v vhs >/dev/null 2>&1; then
  echo "error: vhs is required (install via: brew install vhs)" >&2
  exit 1
fi
if ! command -v sqlite3 >/dev/null 2>&1; then
  echo "error: sqlite3 is required" >&2
  exit 1
fi
if [[ ! -x "$XTWIN_BIN" ]]; then
  echo "building xtwin binary..."
  (cd "$REPO_ROOT" && make build)
fi

SANDBOX_HOME="$(mktemp -d /tmp/xtwin-demo-XXXXXX)"
cleanup() {
  rm -rf "$SANDBOX_HOME"
}
trap cleanup EXIT

mkdir -p "$SANDBOX_HOME/bin" "$SANDBOX_HOME/.xtwin"
ln -sf "$XTWIN_BIN" "$SANDBOX_HOME/bin/xtwin"

cat <<'EOF' > "$SANDBOX_HOME/bin/mock-llm"
#!/usr/bin/env bash
set -euo pipefail
PROMPT="$(cat)"
if [[ "$PROMPT" == *"priorities"* ]]; then
  echo "Priorities: 1) Review auth-service PR #142, 2) API latency report, 3) Weekly digest."
elif [[ "$PROMPT" == *"auth-service"* || "$PROMPT" == *"blocker"* ]]; then
  echo "Triage PR #142: JWT refresh fix verified; awaiting lead-alice approval to merge."
else
  echo "Completed via local XTwin agent runner."
fi
EOF
chmod +x "$SANDBOX_HOME/bin/mock-llm"

export HOME="$SANDBOX_HOME"
export PATH="$SANDBOX_HOME/bin:$PATH"
unset XTWIN_WORKSPACE XTWIN_FORMAT NO_COLOR

SOLO_DIR="$SANDBOX_HOME/.xtwin/acme-twin"
RD_DIR="$SANDBOX_HOME/.xtwin/acme-rd"

xtwin init --preset solo --dir "$SOLO_DIR" >/dev/null
xtwin init --preset rd-team --dir "$RD_DIR" >/dev/null

cat <<EOF > "$SOLO_DIR/config.yaml"
version: "1"
preset: solo

workspace:
  name: acme-twin
  task_id_prefix: T
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins

identity:
  display_name: Acme Solo Twin
  reply_prefix: "[AcmeTwin]"

gate:
  mode: AUTO
  paused: false

roles:
  default: assistant

agents:
  assistant:
    description: Personal all-around AI twin for daily research, writing, and planning.
    soul_file: ./agents/assistant/SOUL.md
    memory_file: ./agents/assistant/MEMORY.md
    route_prefix: /ask
    route_label: Personal Q&A

executor:
  type: cli
  model: gpt-4o-mini
  command:
    - "$SANDBOX_HOME/bin/mock-llm"
  timeout: 30s
  render_mode: markdown

web:
  addr: 127.0.0.1:18081

budget:
  monthly_limit_usd: 25.0
  warn_percent: 80
  hard_stop: true
  pricing:
    gpt-4o-mini:
      input_per_1m: 0.15
      output_per_1m: 0.60
      cache_read_per_1m: 0.075
      cache_write_per_1m: 0.15
    default:
      input_per_1m: 1.00
      output_per_1m: 3.00
      cache_read_per_1m: 0.25

plugins: []
mcp_servers: []
EOF

cat <<EOF > "$RD_DIR/config.yaml"
version: "1"
preset: team

workspace:
  name: acme-rd
  task_id_prefix: RD
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins

identity:
  display_name: Acme R&D Hub
  reply_prefix: "[AcmeRD]"

gate:
  mode: ALL_MANUAL
  paused: false
  owner_ids:
    - cli-user
    - lead-alice

roles:
  default: triage
  coordinator: pm

agents:
  triage:
    description: Front-desk requirement intake and read-only diagnostics router.
    soul_file: ./agents/triage/SOUL.md
    route_prefix: /triage
    route_label: Triage
  pm:
    description: Multi-repo task coordinator and concurrency slot manager.
    soul_file: ./agents/pm/SOUL.md
    route_prefix: /pm
    route_label: Coordinator
  backend-dev:
    description: Backend service specialist working in isolated git worktrees.
    soul_file: ./agents/backend-dev/SOUL.md
    route_prefix: /api
    route_label: Backend Q&A
  qa:
    description: Independent verification and Pull Request release engineer.
    soul_file: ./agents/qa/SOUL.md
    route_prefix: /qa
    route_label: QA Verification

executor:
  type: cli
  model: claude-sonnet-4
  command:
    - "$SANDBOX_HOME/bin/mock-llm"
  timeout: 30s
  render_mode: markdown

web:
  addr: 127.0.0.1:18082

repos:
  auth-service:
    short: auth
    forge: github
    owner: acme
    repo: auth-service
    default_branch: main
    dev_agent: backend-dev
    branch_prefix: agent
    issue_prefix: RD
    stack: Go + PostgreSQL
EOF

for ag in pm backend-dev qa; do
  mkdir -p "$RD_DIR/agents/$ag"
  printf '# %s Agent\nRole: %s specialist for Acme Engineering.\n' "$ag" "$ag" > "$RD_DIR/agents/$ag/SOUL.md"
done

cat <<'EOF' > "$RD_DIR/.env"
GITHUB_TOKEN=ghp_acme_demo_placeholder
EOF
chmod 600 "$RD_DIR/.env"

cat <<EOF > "$SANDBOX_HOME/.xtwin/workspaces.yaml"
workspaces:
  - alias: solo
    runtime_dir: $SOLO_DIR
  - alias: rd
    runtime_dir: $RD_DIR
EOF

# Bootstrap SQLite databases via doctor before seeding realistic demo rows.
xtwin doctor -w @solo >/dev/null
xtwin doctor -w @rd >/dev/null

MONTH_YM="$(date -u +%Y-%m)"
TS_1="${MONTH_YM}-10T09:15:00Z"
TS_2="${MONTH_YM}-11T14:30:00Z"
TS_3="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

sqlite3 "$SOLO_DIR/data/xtwin.db" <<SQL
INSERT INTO usage_logs (request_id, actor, agent_name, executor, model, prompt_tokens, completion_tokens, cache_read_tokens, cache_creation_tokens, total_tokens, cost_usd, created_at)
VALUES
  ('req-solo-01', 'alice', 'assistant', 'openai', 'gpt-4o-mini', 18400, 3200, 12600, 1200, 21600, 0.8420, '$TS_1'),
  ('req-solo-02', 'alice', 'assistant', 'openai', 'gpt-4o-mini', 24100, 4800, 16800, 900,  28900, 1.1240, '$TS_2'),
  ('req-solo-03', 'alice', 'research',  'openai', 'claude-sonnet', 15200, 3900, 9400,  600,  19100, 1.8950, '$TS_3');
SQL

sqlite3 "$RD_DIR/data/xtwin.db" <<SQL
INSERT INTO tasks (id, title, agent_name, status, channel, external_id, request_id, repo, pr_number, pr_url, created_at, updated_at)
VALUES
  ('RD-142', 'Fix JWT refresh race on concurrent logins', 'backend-dev', 'pending_approval', 'feishu', 'pr-142', 'req-demo-42', 'acme/auth-service', 142, 'https://github.com/acme/auth-service/pull/142', '$TS_2', '$TS_3');

INSERT INTO approvals (id, kind, status, target_agent, subject, payload_json, target_fingerprint, channel, thread_id, decided_by, decided_at, request_id, created_at, updated_at)
VALUES
  ('APR-2041', 'task_dispatch', 'pending',  'backend-dev', 'Merge PR #142: fix JWT refresh race',     '{"task_id":"RD-142","prompt":"Merge PR #142 after QA green"}', 'fp-demo-142', 'feishu', 'oc_rd_release', '', '', 'req-demo-42', '$TS_2', '$TS_3'),
  ('APR-2038', 'tool_approval', 'approved', 'qa',          'Run staging DB check for billing-api',    '{"task_id":"RD-139"}', 'fp-demo-139', 'cli', '', 'lead-alice', '$TS_2', 'req-demo-39', '$TS_1', '$TS_2');

INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, request_id, created_at, updated_at)
VALUES
  ('EFF-9012', 'forge.pr_comment', 'pr-comment:142:triage', 'succeeded', 3, 1, '{"repo":"acme/auth-service","pr":142}', '{"comment_id":"c-881"}', 'req-demo-42', '$TS_2', '$TS_3');

INSERT INTO audit_logs (request_id, actor, action, target, status, summary, duration_ms, created_at)
VALUES
  ('req-demo-42', 'feishu:dev-bob', 'intake.route',     'triage',   'ok',      'Routed /triage PR #142 inspection to triage -> backend-dev', 12, '$TS_2'),
  ('req-demo-42', 'gate:ALL_MANUAL', 'approval.request', 'APR-2041', 'pending', 'Paused PR #142 merge behind ALL_MANUAL owner gate', 8, '$TS_3');
SQL

if [[ "${DRY_RUN:-0}" == "1" ]]; then
  echo "=== DRY RUN: @solo ==="
  xtwin doctor -w @solo
  xtwin chat -w @solo "Summarize today's priorities"
  xtwin usage summary -w @solo
  xtwin workspace list
  echo "=== DRY RUN: @rd ==="
  xtwin doctor -w @rd
  xtwin chat -w @rd "/triage Check auth-service release blocker"
  xtwin approval list -w @rd
  xtwin why req-demo-42 -w @rd
  exit 0
fi

cd "$REPO_ROOT"
echo "Recording docs/assets/demo-solo.gif..."
vhs docs/assets/demo-solo.tape
echo "Recording docs/assets/demo-team.gif..."
vhs docs/assets/demo-team.tape

ls -lh "$SCRIPT_DIR/demo-solo.gif" "$SCRIPT_DIR/demo-team.gif"
