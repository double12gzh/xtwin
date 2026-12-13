#!/usr/bin/env bash
set -euo pipefail

# Reproducibly renders docs/assets/demo-web.gif (EN) and docs/assets/demo-web-zh.gif (ZH)
# inside an isolated temporary HOME sandbox against the compiled xtwin binary.
# Never reads or exposes real host workspaces, LaunchAgents, or user paths.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
XTWIN_BIN="${XTWIN_BIN:-$REPO_ROOT/bin/xtwin}"

CHROME="${CHROME_BIN:-}"
if [[ -z "$CHROME" ]]; then
  for candidate in \
    "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" \
    "google-chrome" \
    "chromium" \
    "chromium-browser"; do
    if command -v "$candidate" >/dev/null 2>&1 || [[ -x "$candidate" ]]; then
      CHROME="$candidate"
      break
    fi
  done
fi

if [[ -z "$CHROME" ]]; then
  echo "error: Chrome/Chromium not found; set CHROME_BIN" >&2
  exit 1
fi
for bin in node ffmpeg sqlite3; do
  if ! command -v "$bin" >/dev/null 2>&1; then
    echo "error: $bin is required" >&2
    exit 1
  fi
done
if [[ ! -x "$XTWIN_BIN" ]]; then
  echo "building xtwin binary..."
  (cd "$REPO_ROOT" && make build)
fi

SANDBOX_HOME="$(mktemp -d /tmp/xtwin-web-demo-XXXXXX)"
SERVE_PID=""
CHROME_PID=""

cleanup() {
  if [[ -n "$CHROME_PID" ]] && kill -0 "$CHROME_PID" 2>/dev/null; then
    kill "$CHROME_PID" 2>/dev/null || true
    wait "$CHROME_PID" 2>/dev/null || true
  fi
  if [[ -n "$SERVE_PID" ]] && kill -0 "$SERVE_PID" 2>/dev/null; then
    kill "$SERVE_PID" 2>/dev/null || true
    wait "$SERVE_PID" 2>/dev/null || true
  fi
  rm -rf "$SANDBOX_HOME"
}
trap cleanup EXIT INT TERM

mkdir -p "$SANDBOX_HOME/bin" "$SANDBOX_HOME/.xtwin"
ln -sf "$XTWIN_BIN" "$SANDBOX_HOME/bin/xtwin"

cat <<'EOF' > "$SANDBOX_HOME/bin/mock-llm"
#!/usr/bin/env bash
set -euo pipefail
PROMPT="$(cat)"
if [[ "$PROMPT" == *"auth-service"* || "$PROMPT" == *"blocker"* ]]; then
  cat <<'OUT'
**Triage PR #142 (`acme/auth-service`)**
- Root cause: JWT refresh race under concurrent logins; unit tests passing.
- Gate policy: `ALL_MANUAL` — merge queued for owner approval (`lead-alice`).
OUT
else
  echo "Completed via local XTwin agent runner."
fi
EOF
chmod +x "$SANDBOX_HOME/bin/mock-llm"

export HOME="$SANDBOX_HOME"
export PATH="$SANDBOX_HOME/bin:$PATH"
unset XTWIN_WORKSPACE XTWIN_FORMAT NO_COLOR XTWIN_WEB_TOKEN

WEB_PORT="${XTWIN_DEMO_WEB_PORT:-18182}"
CDP_PORT="${XTWIN_DEMO_CDP_PORT:-19222}"
RD_DIR="$SANDBOX_HOME/.xtwin/acme-rd"

xtwin init --preset rd-team --dir "$RD_DIR" >/dev/null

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
    - web:console
    - web:loopback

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
  addr: 127.0.0.1:${WEB_PORT}

budget:
  monthly_limit_usd: 50.0
  warn_percent: 80
  hard_stop: true
  pricing:
    claude-sonnet-4:
      input_per_1m: 3.00
      output_per_1m: 15.00
      cache_read_per_1m: 0.30
    default:
      input_per_1m: 1.00
      output_per_1m: 3.00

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
  - alias: rd
    runtime_dir: $RD_DIR
EOF

xtwin doctor -w "$RD_DIR" >/dev/null

MONTH_YM="$(date -u +%Y-%m)"
TS_1="${MONTH_YM}-10T09:15:00Z"
TS_2="${MONTH_YM}-11T14:30:00Z"
TS_3="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

sqlite3 "$RD_DIR/data/xtwin.db" <<SQL
INSERT INTO usage_logs (request_id, actor, agent_name, executor, model, prompt_tokens, completion_tokens, cache_read_tokens, cache_creation_tokens, total_tokens, cost_usd, created_at)
VALUES
  ('req-demo-40', 'dev-bob',    'triage',      'openai', 'claude-sonnet-4', 32400, 6200,  21800, 1400, 38600, 4.1850, '$TS_1'),
  ('req-demo-41', 'lead-alice', 'backend-dev', 'openai', 'claude-sonnet-4', 58200, 14900, 39600, 2200, 73100, 8.9400, '$TS_2'),
  ('req-demo-42', 'dev-bob',    'qa',          'openai', 'claude-sonnet-4', 24800, 5100,  16200, 900,  29900, 3.2100, '$TS_3');

INSERT INTO tasks (id, title, agent_name, status, channel, external_id, request_id, repo, pr_number, pr_url, created_at, updated_at)
VALUES
  ('RD-142', 'Fix JWT refresh race on concurrent logins', 'backend-dev', 'pending_approval', 'feishu', 'pr-142', 'req-demo-42', 'acme/auth-service', 142, 'https://github.com/acme/auth-service/pull/142', '$TS_2', '$TS_3');

INSERT INTO approvals (id, kind, status, target_agent, subject, payload_json, target_fingerprint, channel, thread_id, decided_by, decided_at, request_id, created_at, updated_at)
VALUES
  ('APR-2041', 'task_dispatch', 'pending',  'backend-dev', 'Merge PR #142: fix JWT refresh race',  '{"task_id":"RD-142","prompt":"Merge PR #142 after QA green"}', 'fp-demo-142', 'feishu', 'oc_rd_release', '', '', 'req-demo-42', '$TS_2', '$TS_3'),
  ('APR-2038', 'tool_approval', 'approved', 'qa',          'Run staging DB check for billing-api', '{"task_id":"RD-139"}', 'fp-demo-139', 'cli', '', 'lead-alice', '$TS_2', 'req-demo-39', '$TS_1', '$TS_2');

INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, request_id, created_at, updated_at)
VALUES
  ('EFF-9012', 'forge.pr_comment', 'pr-comment:142:triage', 'succeeded', 3, 1, '{"repo":"acme/auth-service","pr":142}', '{"comment_id":"c-881"}', 'req-demo-42', '$TS_2', '$TS_3');

INSERT INTO audit_logs (request_id, actor, action, target, status, summary, duration_ms, created_at)
VALUES
  ('req-demo-42', 'feishu:dev-bob',  'intake.route',     'triage',   'ok',      'Routed /triage PR #142 inspection to triage -> backend-dev', 12, '$TS_2'),
  ('req-demo-42', 'gate:ALL_MANUAL', 'approval.request', 'APR-2041', 'pending', 'Paused PR #142 merge behind ALL_MANUAL owner gate', 8, '$TS_3');
SQL

"$SANDBOX_HOME/bin/xtwin" serve -w "$RD_DIR" --web --web-addr "127.0.0.1:${WEB_PORT}" >"$SANDBOX_HOME/serve.log" 2>&1 &
SERVE_PID=$!

for _ in $(seq 1 50); do
  if curl -sf "http://127.0.0.1:${WEB_PORT}/healthz" >/dev/null 2>&1; then
    break
  fi
  sleep 0.2
done
if ! curl -sf "http://127.0.0.1:${WEB_PORT}/healthz" >/dev/null 2>&1; then
  echo "error: xtwin serve failed to become healthy" >&2
  cat "$SANDBOX_HOME/serve.log" >&2 || true
  exit 1
fi

record_lang() {
  local lang="$1"
  local out_gif="$2"
  local frames_dir="$SANDBOX_HOME/frames-$lang"

  local login_json
  login_json="$(xtwin web login-url -w "$RD_DIR" --addr "127.0.0.1:${WEB_PORT}" -o json)"
  local login_url
  login_url="$(node -e 'const d = JSON.parse(process.argv[1]); process.stdout.write(d.login_url);' "$login_json")"

  "$CHROME" \
    --headless=new \
    --disable-gpu \
    --disable-extensions \
    --disable-background-networking \
    --no-first-run \
    --no-default-browser-check \
    --user-data-dir="$SANDBOX_HOME/chrome-$lang" \
    --remote-debugging-port="$CDP_PORT" \
    --window-size=1300,780 \
    about:blank >/dev/null 2>&1 &
  CHROME_PID=$!

  node "$SCRIPT_DIR/record-web-demo.mjs" "$CDP_PORT" "$login_url" "$lang" "$frames_dir"

  kill "$CHROME_PID" 2>/dev/null || true
  wait "$CHROME_PID" 2>/dev/null || true
  CHROME_PID=""

  ffmpeg -y -v error -f concat -safe 0 -i "$frames_dir/frames.txt" \
    -vf "fps=5,palettegen=stats_mode=diff:max_colors=128" "$frames_dir/palette.png"
  ffmpeg -y -v error -f concat -safe 0 -i "$frames_dir/frames.txt" \
    -i "$frames_dir/palette.png" \
    -lavfi "fps=5,paletteuse=dither=bayer:bayer_scale=3" -loop 0 "$out_gif"
}

record_lang en "$SCRIPT_DIR/demo-web.gif"
record_lang zh "$SCRIPT_DIR/demo-web-zh.gif"

ls -lh "$SCRIPT_DIR/demo-web.gif" "$SCRIPT_DIR/demo-web-zh.gif"
