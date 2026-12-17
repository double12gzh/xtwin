package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestLoadSoloWorkspaceConfig(t *testing.T) {
	ws := t.TempDir()
	cfgYAML := `version: "1"
preset: solo
workspace:
  name: personal-twin
  task_id_prefix: me
roles:
  default: buddy
agents:
  buddy:
    description: My buddy
    soul_file: ./agents/buddy/SOUL.md
    route_prefix: /buddy
executor:
  type: echo
  timeout: 15s
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "agents", "buddy"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "agents", "buddy", "SOUL.md"), []byte("Be helpful."), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.Workspace.TaskIDPrefix != "ME" {
		t.Fatalf("expected upper-cased prefix ME, got %q", cfg.Workspace.TaskIDPrefix)
	}
	if cfg.Gate.Mode != GateAuto {
		t.Fatalf("expected solo default gate AUTO, got %q", cfg.Gate.Mode)
	}
	if cfg.Executor.TimeoutDuration().Seconds() != 15 {
		t.Fatalf("expected 15s timeout, got %v", cfg.Executor.TimeoutDuration())
	}
	if soul := cfg.ReadAgentSoul("buddy"); soul != "Be helpful." {
		t.Fatalf("unexpected soul: %q", soul)
	}
	if cfg.Admission.Enabled {
		t.Fatal("expected admission.enabled=false for solo legacy config")
	}
	if !cfg.Admission.PureAckEnabled() || cfg.Admission.MinLengthValue() != 2 || cfg.Admission.MaxInlineChars != 16384 {
		t.Fatalf("unexpected admission defaults: %+v", cfg.Admission)
	}
	if cfg.Outbox.DedupTTLDuration() != 24*time.Hour || cfg.Outbox.DeferredTTLDuration() != 24*time.Hour ||
		cfg.Outbox.DeferredMaxItems != 200 || cfg.Outbox.RetentionDays != 30 {
		t.Fatalf("unexpected outbox defaults: %+v", cfg.Outbox)
	}
	if cfg.Agents["buddy"].AdmissionMode != AdmissionModeAuto {
		t.Fatalf("expected default admission_mode=auto, got %q", cfg.Agents["buddy"].AdmissionMode)
	}
	if !cfg.Executor.ShouldStripThinkTags() {
		t.Fatal("expected strip_think_tags default to be true")
	}
	if cfg.Knowledge.Enabled || cfg.Knowledge.Embedding.Enabled {
		t.Fatalf("expected knowledge & embedding disabled by default: %+v", cfg.Knowledge)
	}
	if !cfg.Knowledge.Inject.IsEnabled() || cfg.Knowledge.Inject.TopK != 3 || cfg.Knowledge.Inject.MaxChars != 2400 {
		t.Fatalf("unexpected knowledge.inject defaults: %+v", cfg.Knowledge.Inject)
	}
}

func TestLoadExplicitFalseAndRFC004Schemas(t *testing.T) {
	ws := t.TempDir()
	cfgYAML := `version: "1"
preset: team
roles:
  default: triage
agents:
  triage:
    description: Triage
    admission_mode: observe
executor:
  type: openai
  strip_think_tags: false
admission:
  enabled: true
  filter_pure_ack: false
  min_length: 4
  max_inline_chars: 4096
  ignore_patterns:
    - "^\\[bot\\]"
outbox:
  dedup_ttl: "12h"
  deferred_ttl: "48h"
  deferred_max_items: 500
  retention_days: 14
repos:
  gl:
    forge: gitlab
    owner: acme
    block_quick_actions: false
  gh:
    forge: github
    owner: acme
knowledge:
  enabled: true
  vaults:
    - mode: local
      root_path: ./my-vault
      obsidian_vault_name: TeamKB
    - id: mirror
      mode: git
      git_remote_url: https://git.example.com/org/kb.git
  inject:
    enabled: false
    top_k: 5
    max_chars: 3200
    include_curated_drafts: true
  embedding:
    enabled: true
    base_url: https://api.openai.com/v1
    timeout: 8s
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.Executor.ShouldStripThinkTags() {
		t.Fatal("expected explicit strip_think_tags=false to be preserved")
	}
	if cfg.Admission.PureAckEnabled() {
		t.Fatal("expected explicit admission.filter_pure_ack=false to be preserved")
	}
	if cfg.Admission.MinLengthValue() != 4 {
		t.Fatalf("expected explicit admission.min_length=4, got %d", cfg.Admission.MinLengthValue())
	}
	if cfg.Agents["triage"].AdmissionMode != AdmissionModeObserve {
		t.Fatalf("expected admission_mode=observe, got %q", cfg.Agents["triage"].AdmissionMode)
	}
	if cfg.Repos["gl"].ShouldBlockQuickActions() {
		t.Fatal("expected explicit repos.gl.block_quick_actions=false to be preserved")
	}
	if !cfg.Repos["gh"].ShouldBlockQuickActions() {
		t.Fatal("expected omitted repos.gh.block_quick_actions to default to true")
	}
	if cfg.Outbox.DedupTTLDuration() != 12*time.Hour || cfg.Outbox.DeferredTTLDuration() != 48*time.Hour ||
		cfg.Outbox.DeferredMaxItems != 500 || cfg.Outbox.RetentionDays != 14 {
		t.Fatalf("unexpected custom outbox settings: %+v", cfg.Outbox)
	}
	if cfg.Knowledge.Inject.IsEnabled() {
		t.Fatal("expected explicit knowledge.inject.enabled=false to be preserved")
	}
	if len(cfg.Knowledge.Vaults) != 2 {
		t.Fatalf("expected 2 vaults, got %d", len(cfg.Knowledge.Vaults))
	}
	v0, v1 := cfg.Knowledge.Vaults[0], cfg.Knowledge.Vaults[1]
	if v0.ID != "default" || v0.DraftsDir != "00-Drafts" || v0.PublishedDir != "01-Notes" || v0.RootPath != filepath.Join(ws, "my-vault") {
		t.Fatalf("unexpected local vault defaults: %+v", v0)
	}
	if v1.ID != "mirror" || v1.GitDefaultBranch != "main" || v1.GitWriteStrategy != GitWritePRBranch {
		t.Fatalf("unexpected git vault defaults: %+v", v1)
	}
	if cfg.Knowledge.Embedding.TimeoutDuration() != 8*time.Second || cfg.Knowledge.Embedding.Model != "text-embedding-3-small" {
		t.Fatalf("unexpected embedding settings: %+v", cfg.Knowledge.Embedding)
	}
}

func TestLoadRejectsInvalidRFC004Config(t *testing.T) {
	cases := []struct {
		name string
		yaml string
	}{
		{
			name: "invalid_admission_mode",
			yaml: `version: "1"
roles: { default: assistant }
agents:
  assistant:
    admission_mode: shadow
`,
		},
		{
			name: "invalid_ignore_pattern_regex",
			yaml: `version: "1"
roles: { default: assistant }
agents: { assistant: {} }
admission:
  enabled: true
  ignore_patterns: ["[unclosed"]
`,
		},
		{
			name: "negative_min_length",
			yaml: `version: "1"
roles: { default: assistant }
agents: { assistant: {} }
admission:
  min_length: -1
`,
		},
		{
			name: "invalid_outbox_dedup_ttl",
			yaml: `version: "1"
roles: { default: assistant }
agents: { assistant: {} }
outbox:
  dedup_ttl: "not-a-duration"
`,
		},
		{
			name: "non_positive_outbox_deferred_ttl",
			yaml: `version: "1"
roles: { default: assistant }
agents: { assistant: {} }
outbox:
  deferred_ttl: "-5s"
`,
		},
		{
			name: "unsupported_repo_forge",
			yaml: `version: "1"
roles: { default: assistant }
agents: { assistant: {} }
repos:
  r1:
    forge: bitbucket
`,
		},
		{
			name: "knowledge_enabled_without_vaults",
			yaml: `version: "1"
roles: { default: assistant }
agents: { assistant: {} }
knowledge:
  enabled: true
`,
		},
		{
			name: "knowledge_duplicate_vault_ids",
			yaml: `version: "1"
roles: { default: assistant }
agents: { assistant: {} }
knowledge:
  enabled: true
  vaults:
    - id: dup
      mode: local
    - id: dup
      mode: local
`,
		},
		{
			name: "knowledge_git_missing_remote",
			yaml: `version: "1"
roles: { default: assistant }
agents: { assistant: {} }
knowledge:
  enabled: true
  vaults:
    - id: kb
      mode: git
`,
		},
		{
			name: "knowledge_invalid_write_strategy",
			yaml: `version: "1"
roles: { default: assistant }
agents: { assistant: {} }
knowledge:
  enabled: true
  vaults:
    - id: kb
      mode: git
      git_remote_url: https://git.example.com/kb.git
      git_write_strategy: force_push
`,
		},
		{
			name: "knowledge_invalid_embedding_timeout",
			yaml: `version: "1"
roles: { default: assistant }
agents: { assistant: {} }
knowledge:
  embedding:
    timeout: "0s"
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(tc.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(ws, "")
			if !errors.Is(err, errcode.ErrConfigInvalid) {
				t.Fatalf("expected ErrConfigInvalid for %s, got %v", tc.name, err)
			}
		})
	}
}

func TestLoadRejectsInvalidGateMode(t *testing.T) {
	ws := t.TempDir()
	cfgYAML := `version: "1"
gate:
  mode: INVALID_MODE
roles:
  default: assistant
agents:
  assistant:
    description: test
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(ws, ""); err == nil {
		t.Fatal("expected invalid gate.mode to fail validation")
	}
}

func TestLoadAdmissionMinLengthZeroPreserved(t *testing.T) {
	if got := (AdmissionConfig{}).MinLengthValue(); got != 2 {
		t.Fatalf("expected zero-value AdmissionConfig.MinLengthValue()=2, got %d", got)
	}

	wsZero := t.TempDir()
	zeroYAML := `version: "1"
roles:
  default: assistant
agents:
  assistant: {}
admission:
  enabled: true
  min_length: 0
`
	if err := os.WriteFile(filepath.Join(wsZero, "config.yaml"), []byte(zeroYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgZero, err := Load(wsZero, "")
	if err != nil {
		t.Fatalf("Load with min_length=0 failed: %v", err)
	}
	if cfgZero.Admission.MinLength == nil || *cfgZero.Admission.MinLength != 0 || cfgZero.Admission.MinLengthValue() != 0 {
		t.Fatalf("expected explicit admission.min_length=0 to be preserved, got ptr=%v val=%d", cfgZero.Admission.MinLength, cfgZero.Admission.MinLengthValue())
	}

	wsOmitted := t.TempDir()
	omittedYAML := `version: "1"
roles:
  default: assistant
agents:
  assistant: {}
admission:
  enabled: true
`
	if err := os.WriteFile(filepath.Join(wsOmitted, "config.yaml"), []byte(omittedYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgOmitted, err := Load(wsOmitted, "")
	if err != nil {
		t.Fatalf("Load with omitted min_length failed: %v", err)
	}
	if cfgOmitted.Admission.MinLength == nil || *cfgOmitted.Admission.MinLength != 2 || cfgOmitted.Admission.MinLengthValue() != 2 {
		t.Fatalf("expected omitted admission.min_length to default to 2, got ptr=%v val=%d", cfgOmitted.Admission.MinLength, cfgOmitted.Admission.MinLengthValue())
	}
}

func TestDingTalkMaxCommandAgeConfig(t *testing.T) {
	if got := (DingTalkChannelConfig{}).MaxCommandAgeDuration(); got != 90*time.Second {
		t.Fatalf("expected zero-value MaxCommandAgeDuration()=90s, got %v", got)
	}

	wsDefault := t.TempDir()
	defaultYAML := `version: "1"
roles:
  default: assistant
agents:
  assistant: {}
channels:
  dingtalk:
    enabled: true
`
	if err := os.WriteFile(filepath.Join(wsDefault, "config.yaml"), []byte(defaultYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgDefault, err := Load(wsDefault, "")
	if err != nil {
		t.Fatalf("Load default dingtalk config failed: %v", err)
	}
	if cfgDefault.Channels.DingTalk == nil || cfgDefault.Channels.DingTalk.MaxCommandAge != "90s" ||
		cfgDefault.Channels.DingTalk.MaxCommandAgeDuration() != 90*time.Second {
		t.Fatalf("expected default max_command_age=90s, got %+v", cfgDefault.Channels.DingTalk)
	}

	wsCustom := t.TempDir()
	customYAML := `version: "1"
roles:
  default: assistant
agents:
  assistant: {}
channels:
  dingtalk:
    enabled: true
    max_command_age: 5s
`
	if err := os.WriteFile(filepath.Join(wsCustom, "config.yaml"), []byte(customYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgCustom, err := Load(wsCustom, "")
	if err != nil {
		t.Fatalf("Load custom dingtalk config failed: %v", err)
	}
	if cfgCustom.Channels.DingTalk.MaxCommandAge != "5s" ||
		cfgCustom.Channels.DingTalk.MaxCommandAgeDuration() != 5*time.Second {
		t.Fatalf("expected custom max_command_age=5s, got %+v", cfgCustom.Channels.DingTalk)
	}

	for _, tc := range []struct {
		name string
		val  string
	}{
		{name: "invalid_string", val: "not-a-duration"},
		{name: "zero", val: "0s"},
		{name: "negative", val: "-5s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			badYAML := `version: "1"
roles:
  default: assistant
agents:
  assistant: {}
channels:
  dingtalk:
    enabled: true
    max_command_age: "` + tc.val + `"
`
			if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(badYAML), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(ws, "")
			if !errors.Is(err, errcode.ErrConfigInvalid) {
				t.Fatalf("expected ErrConfigInvalid for %s (%q), got %v", tc.name, tc.val, err)
			}
		})
	}
}

func TestWebExpectedHostsConfig(t *testing.T) {
	ws := t.TempDir()
	cfgYAML := `version: "1"
roles:
  default: assistant
agents:
  assistant: {}
web:
  enabled: true
  expected_hosts:
    - " Console.Internal.Test "
    - ""
    - "console.internal.test:8443"
    - "[::1]:8080"
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load with web.expected_hosts failed: %v", err)
	}
	want := []string{"console.internal.test", "console.internal.test:8443", "[::1]:8080"}
	if len(cfg.Web.ExpectedHosts) != len(want) {
		t.Fatalf("expected %d normalized hosts, got %#v", len(want), cfg.Web.ExpectedHosts)
	}
	for i := range want {
		if cfg.Web.ExpectedHosts[i] != want[i] {
			t.Fatalf("expected host[%d]=%q, got %q", i, want[i], cfg.Web.ExpectedHosts[i])
		}
	}

	for _, badHost := range []string{"https://console.internal.test", "console.internal.test/path", "user@console.internal.test"} {
		badWS := t.TempDir()
		badYAML := `version: "1"
roles:
  default: assistant
agents:
  assistant: {}
web:
  enabled: true
  expected_hosts:
    - "` + badHost + `"
`
		if err := os.WriteFile(filepath.Join(badWS, "config.yaml"), []byte(badYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(badWS, ""); !errors.Is(err, errcode.ErrConfigInvalid) {
			t.Fatalf("expected ErrConfigInvalid for malformed expected_host %q, got %v", badHost, err)
		}
	}
}

func TestPresetsLoadAndUncommentedRFC004(t *testing.T) {
	presetsRoot := filepath.Join("..", "..", "presets")

	for _, tc := range []struct {
		name     string
		wantGate string
	}{
		{name: "solo", wantGate: GateAuto},
		{name: "team", wantGate: GateAllManual},
		{name: "rd-team", wantGate: GateAllManual},
	} {
		t.Run("preset_"+tc.name, func(t *testing.T) {
			cfg, err := Load(filepath.Join(presetsRoot, tc.name), "")
			if err != nil {
				t.Fatalf("Load preset %s failed: %v", tc.name, err)
			}
			if cfg.Gate.Mode != tc.wantGate {
				t.Fatalf("preset %s gate mode = %q, want %q", tc.name, cfg.Gate.Mode, tc.wantGate)
			}
			if cfg.Admission.Enabled {
				t.Fatalf("preset %s expected admission.enabled=false by default", tc.name)
			}
			if cfg.Knowledge.Enabled {
				t.Fatalf("preset %s expected knowledge.enabled=false by default", tc.name)
			}
		})
	}

	uncommentRFC004 := func(raw string) string {
		lines := strings.Split(raw, "\n")
		out := make([]string, 0, len(lines))
		inRFC004Block := false
		for _, line := range lines {
			switch {
			case strings.HasPrefix(line, "    # admission_mode:"):
				inRFC004Block = false
				out = append(out, "    "+strings.TrimPrefix(line, "    # "))
			case strings.HasPrefix(line, "    # block_quick_actions:"):
				inRFC004Block = false
				out = append(out, "    "+strings.TrimPrefix(line, "    # "))
			case line == "# admission:" || line == "# outbox:" || line == "# knowledge:":
				inRFC004Block = true
				out = append(out, strings.TrimPrefix(line, "# "))
			case inRFC004Block && strings.HasPrefix(line, "#   "):
				trimmed := strings.TrimPrefix(line, "# ")
				// Keep nested Mode B git comments commented so mode: local stays valid.
				if strings.HasPrefix(trimmed, "      # ") {
					out = append(out, line)
				} else {
					out = append(out, trimmed)
				}
			default:
				inRFC004Block = false
				out = append(out, line)
			}
		}
		return strings.Join(out, "\n")
	}

	for _, name := range []string{"team", "rd-team"} {
		t.Run("uncommented_"+name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(presetsRoot, name, "config.yaml"))
			if err != nil {
				t.Fatalf("read preset %s: %v", name, err)
			}
			ws := t.TempDir()
			if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(uncommentRFC004(string(raw))), 0o600); err != nil {
				t.Fatalf("write temp config for %s: %v", name, err)
			}
			cfg, err := Load(ws, "")
			if err != nil {
				t.Fatalf("Load uncommented preset %s failed: %v", name, err)
			}
			if !cfg.Admission.Enabled || !cfg.Admission.PureAckEnabled() || cfg.Admission.MinLengthValue() != 2 ||
				cfg.Admission.MaxInlineChars != 16384 || len(cfg.Admission.IgnorePatterns) != 2 {
				t.Fatalf("unexpected uncommented admission config in %s: %+v", name, cfg.Admission)
			}
			if cfg.Agents["triage"].AdmissionMode != AdmissionModeObserve {
				t.Fatalf("expected triage admission_mode=observe in %s, got %q", name, cfg.Agents["triage"].AdmissionMode)
			}
			if cfg.Outbox.DedupTTLDuration() != 24*time.Hour || cfg.Outbox.DeferredTTLDuration() != 24*time.Hour ||
				cfg.Outbox.DeferredMaxItems != 200 || cfg.Outbox.RetentionDays != 30 {
				t.Fatalf("unexpected uncommented outbox config in %s: %+v", name, cfg.Outbox)
			}
			wantDraftsDir := "00-" + "Drafts"
			wantPublishedDir := "01-" + "Notes"
			if !cfg.Knowledge.Enabled || len(cfg.Knowledge.Vaults) != 1 || cfg.Knowledge.Vaults[0].Mode != VaultModeLocal ||
				cfg.Knowledge.Vaults[0].DraftsDir != wantDraftsDir || cfg.Knowledge.Vaults[0].PublishedDir != wantPublishedDir ||
				!cfg.Knowledge.Inject.IsEnabled() || cfg.Knowledge.Inject.TopK != 3 || cfg.Knowledge.Inject.MaxChars != 2400 {
				t.Fatalf("unexpected uncommented knowledge config in %s: %+v", name, cfg.Knowledge)
			}
			if name == "rd-team" {
				repoCfg, ok := cfg.Repos["backend-service"]
				if !ok || !repoCfg.ShouldBlockQuickActions() {
					t.Fatalf("expected backend-service with block_quick_actions=true in rd-team, got %+v (ok=%v)", repoCfg, ok)
				}
			}
		})
	}
}

func TestValidateRejectsUnknownRenderMode(t *testing.T) {
	cfg := &Config{
		Gate:     GateConfig{Mode: GateAuto},
		Roles:    RolesConfig{Default: "assistant"},
		Agents:   map[string]AgentConfig{"assistant": {}},
		Executor: ExecutorConfig{RenderMode: "html"},
	}
	if err := cfg.Validate(); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for unknown render_mode, got %v", err)
	}
	cfg.Executor.RenderMode = "compact"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected compact render_mode to validate, got %v", err)
	}
}

func TestEnvOverridesBeatYAMLForSecretBearingFields(t *testing.T) {
	ws := t.TempDir()
	cfgYAML := `version: "1"
preset: solo
workspace:
  name: envtest
roles:
  default: buddy
agents:
  buddy: {}
executor:
  type: echo
channels:
  feishu:
    enabled: true
    app_id: yaml-app
    default_chat_id: yaml-chat
trackers:
  feishu_base:
    enabled: true
    base_token: yaml-token
    table_id: yaml-table
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FEISHU_APP_ID", "env-app")
	t.Setenv("FEISHU_DEFAULT_CHAT_ID", "env-chat")
	t.Setenv("FEISHU_DEFAULT_BASE_TOKEN", "env-token")

	cfg, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.Channels.Feishu == nil {
		t.Fatal("expected feishu channel config")
	}
	if cfg.Channels.Feishu.AppID != "env-app" {
		t.Fatalf("expected env FEISHU_APP_ID to win, got %q", cfg.Channels.Feishu.AppID)
	}
	if cfg.Channels.Feishu.DefaultChatID != "env-chat" {
		t.Fatalf("expected env FEISHU_DEFAULT_CHAT_ID to win, got %q", cfg.Channels.Feishu.DefaultChatID)
	}
	if cfg.Trackers.FeishuBase == nil || cfg.Trackers.FeishuBase.BaseToken != "env-token" {
		t.Fatalf("expected env FEISHU_DEFAULT_BASE_TOKEN to win, got %#v", cfg.Trackers.FeishuBase)
	}
	if cfg.Trackers.FeishuBase.TableID != "yaml-table" {
		t.Fatalf("expected YAML table_id preserved when env is unset, got %q", cfg.Trackers.FeishuBase.TableID)
	}
}

func TestPolicyGuardConfigFieldsAndValidation(t *testing.T) {
	ws := t.TempDir()
	cfgYAML := `version: "1"
preset: team
gate:
  mode: AUTO
  allowed_ops_envs:
    - dev
    - staging
    - prod
    - production
roles:
  default: dev-bot
agents:
  dev-bot:
    code_fix_allowlist:
      - u_alice
      - u_bob
    auto_reply: false
    allowed_ops_envs:
      - dev
      - uat
      - prod
  faq-bot:
    auto_reply: true
scheduler:
  sla_reminder_intervals:
    - 30m
    - 8m
    - 8m
executor:
  type: echo
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	devBot := cfg.Agents["dev-bot"]
	if len(devBot.CodeFixAllowlist) != 2 || devBot.CodeFixAllowlist[0] != "u_alice" {
		t.Fatalf("unexpected code_fix_allowlist: %+v", devBot.CodeFixAllowlist)
	}
	if devBot.IsAutoReplyEnabled() {
		t.Fatal("expected dev-bot auto_reply=false")
	}
	if allowed, explicit := devBot.AutoReplyOverride(); !explicit || allowed {
		t.Fatalf("expected explicit false auto_reply override, got allowed=%v explicit=%v", allowed, explicit)
	}
	if !cfg.Agents["faq-bot"].IsAutoReplyEnabled() {
		t.Fatal("expected faq-bot auto_reply=true")
	}

	// Global allowed_ops_envs must strip prod/production even if configured.
	globalEnvs := cfg.Gate.EffectiveAllowedOpsEnvs()
	if len(globalEnvs) != 2 || globalEnvs[0] != "dev" || globalEnvs[1] != "staging" {
		t.Fatalf("expected prod/production stripped from global allowed_ops_envs, got %+v", globalEnvs)
	}
	// Agent override must strip prod and fall back to default [dev test uat] when empty.
	agentEnvs := devBot.EffectiveAllowedOpsEnvs(cfg.Gate)
	if len(agentEnvs) != 2 || agentEnvs[0] != "dev" || agentEnvs[1] != "uat" {
		t.Fatalf("expected agent allowed_ops_envs=[dev uat] with prod stripped, got %+v", agentEnvs)
	}
	defaultEnvs := (GateConfig{}).EffectiveAllowedOpsEnvs()
	if len(defaultEnvs) != 3 || defaultEnvs[0] != "dev" || defaultEnvs[1] != "test" || defaultEnvs[2] != "uat" {
		t.Fatalf("expected default allowed_ops_envs=[dev test uat], got %+v", defaultEnvs)
	}

	// SLA reminder intervals should be sorted and deduplicated.
	sla := cfg.Scheduler.EffectiveSLAReminderIntervals()
	if len(sla) != 2 || sla[0] != 8*time.Minute || sla[1] != 30*time.Minute {
		t.Fatalf("expected sorted deduplicated SLA intervals [8m 30m], got %+v", sla)
	}
	defaultSLA := (SchedulerConfig{}).EffectiveSLAReminderIntervals()
	if len(defaultSLA) != 2 || defaultSLA[0] != 8*time.Minute || defaultSLA[1] != 30*time.Minute {
		t.Fatalf("expected default SLA intervals [8m 30m], got %+v", defaultSLA)
	}

	// Invalid SLA reminder duration must fail validation.
	cfg.Scheduler.SLAReminderIntervals = []string{"-5m"}
	if err := cfg.Validate(); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for negative sla_reminder_intervals, got %v", err)
	}

	// Explicit sla_reminder_enabled: false disables SLA intervals even when unset or populated.
	disabled := false
	if got := (SchedulerConfig{SLAReminderEnabled: &disabled}).EffectiveSLAReminderIntervals(); len(got) != 0 {
		t.Fatalf("expected nil/empty SLA intervals when sla_reminder_enabled=false, got %+v", got)
	}
	if got := (SchedulerConfig{SLAReminderEnabled: &disabled, SLAReminderIntervals: []string{"8m", "30m"}}).EffectiveSLAReminderIntervals(); len(got) != 0 {
		t.Fatalf("expected nil/empty SLA intervals when sla_reminder_enabled=false with configured list, got %+v", got)
	}
}

func TestLoadExpandsYAMLStringEnvPlaceholdersSafely(t *testing.T) {
	ws := t.TempDir()
	t.Setenv("TEST_THREAD_ID", "cid_expanded_123")
	t.Setenv("TEST_NODE_HOST", "build-node-1.internal.example")

	cfgYAML := `version: "1"
preset: team
workspace:
  name: env-expand-ws
gate:
  mode: ALL_MANUAL
roles:
  default: triage
agents:
  triage:
    route_prefix: /triage
    match_threads:
      - "${TEST_THREAD_ID}"
      - "${UNSET_PLACEHOLDER_VAR}"
remote_nodes:
  build-node-1:
    host: "${TEST_NODE_HOST}"
    user: deploy
    allowed_repo_roots:
      - /srv/repos
executor:
  type: echo
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	threads := cfg.Agents["triage"].MatchThreads
	if len(threads) != 2 || threads[0] != "cid_expanded_123" || threads[1] != "${UNSET_PLACEHOLDER_VAR}" {
		t.Fatalf("unexpected expanded match_threads: %#v", threads)
	}
	if cfg.RemoteNodes["build-node-1"].Host != "build-node-1.internal.example" {
		t.Fatalf("expected remote_nodes.build-node-1.host expanded, got %q", cfg.RemoteNodes["build-node-1"].Host)
	}
}

func TestAgentConfigResolveThreadEnvDeterminism(t *testing.T) {
	ag := AgentConfig{
		GroupEnvMap: map[string]string{
			"cid_exact_test": "uat",
			"Alert":          "test",
			"Prod Alert":     "prod",
			"Staging Room":   "test/dev",
		},
	}
	if got := ag.ResolveThreadEnv("cid_exact_test", "Prod Alert Group"); got != "uat" {
		t.Fatalf("expected exact threadID match to take priority -> 'uat', got %q", got)
	}
	if got := ag.ResolveThreadEnv("cid_other", "Critical Prod Alert Room"); got != "prod" {
		t.Fatalf("expected longest substring match 'Prod Alert' -> 'prod', got %q", got)
	}
	if got := ag.ResolveThreadEnv("cid_other", "Staging Room Ops"); got != "test/dev" {
		t.Fatalf("expected substring match 'Staging Room' -> 'test/dev', got %q", got)
	}
	if got := ag.ResolveThreadEnv("cid_other", "General Chat"); got != "" {
		t.Fatalf("expected empty env for unmatched room, got %q", got)
	}
}

func TestResolveRelPathTildeAndUnsetPlaceholderFallback(t *testing.T) {
	ws := t.TempDir()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	cfgYAML := `version: "1"
preset: solo
agents:
  assistant:
    route_prefix: /ask
knowledge:
  enabled: true
  vaults:
    - id: default
      mode: local
      root_path: "${XTWIN_TEST_VAULT_PATH}"
    - id: home-kb
      mode: local
      root_path: "~/Documents/example-kb"
executor:
  type: echo
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Unset ${XTWIN_TEST_VAULT_PATH} falls back to <ws>/vault; ~/Documents/example-kb expands home.
	t.Setenv("XTWIN_TEST_VAULT_PATH", "")
	cfgFallback, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load fallback failed: %v", err)
	}
	wantFallback := filepath.Join(ws, "vault")
	if got := cfgFallback.Knowledge.Vaults[0].RootPath; got != wantFallback {
		t.Fatalf("expected unset placeholder to fall back to %q, got %q", wantFallback, got)
	}
	wantHome := filepath.Join(home, "Documents", "example-kb")
	if got := cfgFallback.Knowledge.Vaults[1].RootPath; got != wantHome {
		t.Fatalf("expected ~/Documents/example-kb -> %q, got %q", wantHome, got)
	}

	// 2. Set env var with tilde expands cleanly as well.
	t.Setenv("XTWIN_TEST_VAULT_PATH", "~/custom-vault")
	cfgSet, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load with env failed: %v", err)
	}
	wantCustom := filepath.Join(home, "custom-vault")
	if got := cfgSet.Knowledge.Vaults[0].RootPath; got != wantCustom {
		t.Fatalf("expected expanded env ~/custom-vault -> %q, got %q", wantCustom, got)
	}
}

func TestKnowledgeVaultPublishedDirsDedupAndTrim(t *testing.T) {
	ws := t.TempDir()
	cfgYAML := `version: "1"
preset: solo
agents:
  assistant:
    route_prefix: /ask
knowledge:
  enabled: true
  vaults:
    - id: default
      mode: local
      root_path: ./vault
      drafts_dir: 00-Knowledge-Drafts
      published_dir: 01-Project-Knowledge
      published_dirs:
        - " 01-Project-Knowledge "
        - "02-Runbooks"
        - ""
        - "02-Runbooks"
        - "03-Architecture"
executor:
  type: echo
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	got := cfg.Knowledge.Vaults[0].PublishedDirs
	want := []string{"01-Project-Knowledge", "02-Runbooks", "03-Architecture"}
	if len(got) != len(want) {
		t.Fatalf("expected published_dirs %v, got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("expected published_dirs[%d]=%q, got %q (all=%v)", i, want[i], got[i], got)
		}
	}
}

func TestAdmissionThreadBatchConfigDefaultsAndValidation(t *testing.T) {
	if got := (AdmissionConfig{}).ThreadBatchWindowDuration(); got != 0 {
		t.Fatalf("expected zero default thread_batch_window, got %s", got)
	}
	if got := (AdmissionConfig{}).ThreadBatchMaxMessagesValue(); got != defaultThreadBatchMaxMessages {
		t.Fatalf("expected default thread_batch_max_messages=%d, got %d", defaultThreadBatchMaxMessages, got)
	}

	for _, disabled := range []string{"0", "0s", "off", "false", "disabled", "none"} {
		cfg := AdmissionConfig{ThreadBatchWindow: disabled}
		if got := cfg.ThreadBatchWindowDuration(); got != 0 {
			t.Fatalf("expected disabled token %q to resolve to 0, got %s", disabled, got)
		}
	}

	cfg := &Config{
		Gate:     GateConfig{Mode: GateAuto},
		Roles:    RolesConfig{Default: "assistant"},
		Agents:   map[string]AgentConfig{"assistant": {}},
		Executor: ExecutorConfig{RenderMode: "markdown"},
		Admission: AdmissionConfig{
			ThreadBatchWindow:      "1500ms",
			ThreadBatchMaxMessages: 5,
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected valid thread batch config, got %v", err)
	}
	if got := cfg.Admission.ThreadBatchWindowDuration(); got != 1500*time.Millisecond {
		t.Fatalf("expected 1500ms, got %s", got)
	}
	if got := cfg.Admission.ThreadBatchMaxMessagesValue(); got != 5 {
		t.Fatalf("expected 5, got %d", got)
	}

	badDur := *cfg
	badDur.Admission.ThreadBatchWindow = "not-a-duration"
	if err := badDur.Validate(); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for invalid thread_batch_window, got %v", err)
	}

	negDur := *cfg
	negDur.Admission.ThreadBatchWindow = "-1s"
	if err := negDur.Validate(); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for negative thread_batch_window, got %v", err)
	}

	negMax := *cfg
	negMax.Admission.ThreadBatchMaxMessages = -2
	if err := negMax.Validate(); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for negative thread_batch_max_messages, got %v", err)
	}
}

func TestSecurityConfigDefaultsAndEnvOverride(t *testing.T) {
	ws := t.TempDir()
	cfgYAML := `version: "1"
preset: solo
agents:
  assistant:
    route_prefix: /ask
security:
  enforce_on_load: true
  lockfile_path: ./custom.lock.json
executor:
  type: echo
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if !cfg.Security.EnforceOnLoad {
		t.Fatal("expected security.enforce_on_load=true")
	}
	wantLock := filepath.Join(ws, "custom.lock.json")
	if cfg.Security.LockfilePath != wantLock {
		t.Fatalf("expected lockfile_path %q, got %q", wantLock, cfg.Security.LockfilePath)
	}

	// Default solo config leaves enforce_on_load=false unless env overrides it.
	ws2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws2, "config.yaml"), []byte("version: \"1\"\npreset: solo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg2, err := Load(ws2, "")
	if err != nil {
		t.Fatalf("Load default failed: %v", err)
	}
	if cfg2.Security.EnforceOnLoad {
		t.Fatal("expected default security.enforce_on_load=false")
	}

	t.Setenv("XTWIN_SECURITY_ENFORCE_ON_LOAD", "true")
	cfg3, err := Load(ws2, "")
	if err != nil {
		t.Fatalf("Load with env override failed: %v", err)
	}
	if !cfg3.Security.EnforceOnLoad {
		t.Fatal("expected XTWIN_SECURITY_ENFORCE_ON_LOAD=true to enable enforce_on_load")
	}
}

func TestHumanExpressSlotConfigDefaultsAndValidation(t *testing.T) {
	adm := AdmissionConfig{}
	if got := adm.WorkWorkersValue(); got != DefaultWorkWorkers {
		t.Fatalf("expected default WorkWorkersValue=%d, got %d", DefaultWorkWorkers, got)
	}
	if !adm.HumanExpressSlotEnabled() {
		t.Fatal("expected AdmissionConfig.HumanExpressSlotEnabled to default to true")
	}
	if got := adm.HumanExpressSlotsValue(); got != DefaultHumanExpressSlots {
		t.Fatalf("expected default HumanExpressSlotsValue=%d, got %d", DefaultHumanExpressSlots, got)
	}

	ag := AgentConfig{}
	if got := ag.EffectiveMaxConcurrent(); got != DefaultAgentMaxConcurrent {
		t.Fatalf("expected default EffectiveMaxConcurrent=%d, got %d", DefaultAgentMaxConcurrent, got)
	}
	if !ag.HumanExpressSlotEnabled() {
		t.Fatal("expected AgentConfig.HumanExpressSlotEnabled to default to true")
	}
	if got := ag.EffectiveHumanExpressSlots(true); got != DefaultHumanExpressSlots {
		t.Fatalf("expected EffectiveHumanExpressSlots(true)=%d, got %d", DefaultHumanExpressSlots, got)
	}
	if got := ag.EffectiveHumanExpressSlots(false); got != 0 {
		t.Fatalf("expected EffectiveHumanExpressSlots(false)=0 when unset, got %d", got)
	}
	if got := ag.EffectiveMaxConcurrentWithExpress(); got != DefaultAgentMaxConcurrent+DefaultHumanExpressSlots {
		t.Fatalf("expected EffectiveMaxConcurrentWithExpress=%d, got %d", DefaultAgentMaxConcurrent+DefaultHumanExpressSlots, got)
	}

	agDisabled := AgentConfig{MaxConcurrent: 2, HumanExpressSlot: boolPtr(false)}
	if got := agDisabled.EffectiveHumanExpressSlots(true); got != 0 {
		t.Fatalf("expected per-agent false override to yield 0 express slots, got %d", got)
	}
	agEnabled := AgentConfig{MaxConcurrent: 2, HumanExpressSlot: boolPtr(true)}
	if got := agEnabled.EffectiveHumanExpressSlots(false); got != DefaultHumanExpressSlots {
		t.Fatalf("expected per-agent true override to yield %d express slots, got %d", DefaultHumanExpressSlots, got)
	}

	cfg := &Config{
		Gate:     GateConfig{Mode: GateAuto},
		Roles:    RolesConfig{Default: "assistant"},
		Agents:   map[string]AgentConfig{"assistant": agDisabled},
		Executor: ExecutorConfig{RenderMode: "markdown"},
		Admission: AdmissionConfig{
			WorkWorkers:      6,
			HumanExpressSlot: boolPtr(false),
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected valid express slot config, got %v", err)
	}
	if cfg.Admission.WorkWorkersValue() != 6 || cfg.Admission.HumanExpressSlotsValue() != 0 {
		t.Fatalf("unexpected resolved admission work settings: workers=%d express=%d", cfg.Admission.WorkWorkersValue(), cfg.Admission.HumanExpressSlotsValue())
	}

	badWorkers := *cfg
	badWorkers.Admission.WorkWorkers = -1
	if err := badWorkers.Validate(); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for negative admission.work_workers, got %v", err)
	}

	base := context.Background()
	if HasHumanPriority(base) || IsHumanPriority(base) {
		t.Fatal("expected bare context to have HasHumanPriority=false and IsHumanPriority=false")
	}
	intCtx := sdk.WithInteractiveExecution(base, true)
	if !IsHumanPriority(intCtx) {
		t.Fatal("expected interactive execution context to inherit IsHumanPriority=true")
	}
	overrideFalse := WithHumanPriority(intCtx, false)
	if !HasHumanPriority(overrideFalse) || IsHumanPriority(overrideFalse) {
		t.Fatal("expected explicit WithHumanPriority(false) to override interactive flag")
	}
	overrideTrue := WithHumanPriority(sdk.WithInteractiveExecution(base, false), true)
	if !HasHumanPriority(overrideTrue) || !IsHumanPriority(overrideTrue) {
		t.Fatal("expected explicit WithHumanPriority(true) to override non-interactive flag")
	}
}

func TestServeConfigDrainTimeoutDefaultsAndValidation(t *testing.T) {
	if got := (ServeConfig{}).DrainTimeoutDuration(); got != DefaultServeDrainTimeout {
		t.Fatalf("expected default ServeConfig.DrainTimeoutDuration()=%s, got %s", DefaultServeDrainTimeout, got)
	}
	if got := (ServeConfig{DrainTimeout: "45s"}).DrainTimeoutDuration(); got != 45*time.Second {
		t.Fatalf("expected parsed ServeConfig.DrainTimeoutDuration()=45s, got %s", got)
	}

	valid := &Config{
		Gate:     GateConfig{Mode: GateAuto},
		Roles:    RolesConfig{Default: "assistant"},
		Agents:   map[string]AgentConfig{"assistant": {}},
		Executor: ExecutorConfig{RenderMode: "markdown"},
		Serve:    ServeConfig{DrainTimeout: "30s"},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("expected valid serve.drain_timeout, got %v", err)
	}

	for _, bad := range []string{"not-a-duration", "0s", "-5s"} {
		cfg := *valid
		cfg.Serve.DrainTimeout = bad
		if err := cfg.Validate(); !errors.Is(err, errcode.ErrConfigInvalid) {
			t.Fatalf("expected ErrConfigInvalid for serve.drain_timeout=%q, got %v", bad, err)
		}
	}
}

func TestACPExecutorConfigDefaultsEnvOverrideAndValidation(t *testing.T) {
	ws := t.TempDir()
	acpRepo := filepath.Join(ws, "repos", "app")
	if err := os.MkdirAll(acpRepo, 0o750); err != nil {
		t.Fatal(err)
	}
	cfgYAML := `version: "1"
preset: solo
agents:
  coder:
    route_prefix: /code
    executor: acp
executors:
  acp:
    enabled: true
    cli_bin: custom-acp
    args: ["--acp"]
    dialect: claude
    cwd: ./repos/app
    timeout: 5m
    session_ttl: 12h
    approval_mode: read_only
    tools: ["read", "search"]
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACP_CLI_COMMAND", "/usr/local/bin/acp-override")
	cfg, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.Executors.ACP == nil || !cfg.Executors.ACP.Enabled {
		t.Fatalf("expected executors.acp enabled, got %+v", cfg.Executors.ACP)
	}
	if cfg.Executors.ACP.CLIBin != "/usr/local/bin/acp-override" {
		t.Fatalf("expected ACP_CLI_COMMAND override, got %q", cfg.Executors.ACP.CLIBin)
	}
	if cfg.Executors.ACP.CWD != acpRepo {
		t.Fatalf("expected resolved CWD %q, got %q", acpRepo, cfg.Executors.ACP.CWD)
	}
	if cfg.Executors.ACP.TimeoutDuration() != 5*time.Minute {
		t.Fatalf("expected 5m timeout, got %s", cfg.Executors.ACP.TimeoutDuration())
	}
	if cfg.Executors.ACP.SessionTTLDuration() != 12*time.Hour {
		t.Fatalf("expected 12h session_ttl, got %s", cfg.Executors.ACP.SessionTTLDuration())
	}
	if cfg.EventTimeoutDuration() != 5*time.Minute {
		t.Fatalf("expected EventTimeoutDuration=5m, got %s", cfg.EventTimeoutDuration())
	}
	roots := cfg.CodeRoots()
	if len(roots) != 1 || roots[0] != acpRepo {
		t.Fatalf("expected CodeRoots to include %q, got %v", acpRepo, roots)
	}

	// Default solo config leaves Executors.ACP nil and default executor as echo.
	wsSolo := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsSolo, "config.yaml"), []byte("version: \"1\"\npreset: solo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	soloCfg, err := Load(wsSolo, "")
	if err != nil {
		t.Fatalf("Load solo failed: %v", err)
	}
	if soloCfg.Executors.ACP != nil || soloCfg.Executor.Type != "echo" {
		t.Fatalf("expected untouched solo defaults, got type=%q acp=%+v", soloCfg.Executor.Type, soloCfg.Executors.ACP)
	}

	// Invalid duration & approval mode should fail validation cleanly.
	badTimeout := *cfg
	badACP := *cfg.Executors.ACP
	badACP.Timeout = "not-a-duration"
	badTimeout.Executors.ACP = &badACP
	if err := badTimeout.Validate(); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for invalid acp timeout, got %v", err)
	}

	badMode := *cfg
	badACP2 := *cfg.Executors.ACP
	badACP2.ApprovalMode = "bogus-mode"
	badMode.Executors.ACP = &badACP2
	if err := badMode.Validate(); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for invalid acp approval_mode, got %v", err)
	}
}

func TestExecutorFallbacksConfigAndValidation(t *testing.T) {
	ws := t.TempDir()
	cfgYAML := `version: "1"
preset: solo
executor:
  type: openai
  model: gpt-4o
  base_url: https://primary.example.com/v1
  api_key_env: PRIMARY_API_KEY
  timeout: 15s
  failure_threshold: 2
  cooldown: 45s
  fallbacks:
    - name: deepseek
      base_url: https://api.deepseek.com/v1
      api_key_env: DEEPSEEK_API_KEY
      model: deepseek-chat
      timeout: 25s
      failure_threshold: 4
      cooldown: 60s
    - model: gpt-4o-mini
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.Executor.EffectiveFailureThreshold() != 2 || cfg.Executor.CooldownDuration() != 45*time.Second {
		t.Fatalf("unexpected primary circuit settings: thresh=%d cooldown=%s",
			cfg.Executor.EffectiveFailureThreshold(), cfg.Executor.CooldownDuration())
	}
	if len(cfg.Executor.Fallbacks) != 2 {
		t.Fatalf("expected 2 fallbacks, got %d", len(cfg.Executor.Fallbacks))
	}
	fb0 := cfg.Executor.Fallbacks[0]
	if fb0.Name != "deepseek" || fb0.Model != "deepseek-chat" ||
		fb0.TimeoutDuration(cfg.Executor.TimeoutDuration()) != 25*time.Second ||
		fb0.EffectiveFailureThreshold(cfg.Executor.EffectiveFailureThreshold()) != 4 ||
		fb0.CooldownDuration(cfg.Executor.CooldownDuration()) != 60*time.Second {
		t.Fatalf("unexpected fallback[0]: %+v", fb0)
	}
	fb1 := cfg.Executor.Fallbacks[1]
	if fb1.TimeoutDuration(cfg.Executor.TimeoutDuration()) != 15*time.Second ||
		fb1.EffectiveFailureThreshold(cfg.Executor.EffectiveFailureThreshold()) != 2 ||
		fb1.CooldownDuration(cfg.Executor.CooldownDuration()) != 45*time.Second {
		t.Fatalf("expected fallback[1] to inherit primary defaults, got %+v", fb1)
	}

	// Validation error cases.
	badCases := []struct {
		name   string
		mutate func(c *Config)
	}{
		{
			name: "empty fallback model and base_url",
			mutate: func(c *Config) {
				c.Executor.Fallbacks = []ExecutorFallbackConfig{{Name: "empty"}}
			},
		},
		{
			name: "invalid fallback base_url",
			mutate: func(c *Config) {
				c.Executor.Fallbacks = []ExecutorFallbackConfig{{Model: "m1", BaseURL: "ftp://bad.example.com"}}
			},
		},
		{
			name: "invalid fallback api_key_env",
			mutate: func(c *Config) {
				c.Executor.Fallbacks = []ExecutorFallbackConfig{{Model: "m1", APIKeyEnv: "BAD KEY=1"}}
			},
		},
		{
			name: "invalid fallback timeout",
			mutate: func(c *Config) {
				c.Executor.Fallbacks = []ExecutorFallbackConfig{{Model: "m1", Timeout: "-5s"}}
			},
		},
		{
			name: "negative fallback failure_threshold",
			mutate: func(c *Config) {
				c.Executor.Fallbacks = []ExecutorFallbackConfig{{Model: "m1", FailureThreshold: -1}}
			},
		},
		{
			name: "invalid fallback cooldown",
			mutate: func(c *Config) {
				c.Executor.Fallbacks = []ExecutorFallbackConfig{{Model: "m1", Cooldown: "not-a-duration"}}
			},
		},
		{
			name: "negative primary failure_threshold",
			mutate: func(c *Config) {
				c.Executor.FailureThreshold = -2
			},
		},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			cloned := *cfg
			cloned.Executor.Fallbacks = append([]ExecutorFallbackConfig(nil), cfg.Executor.Fallbacks...)
			tc.mutate(&cloned)
			if err := cloned.Validate(); !errors.Is(err, errcode.ErrConfigInvalid) {
				t.Fatalf("expected ErrConfigInvalid for %s, got %v", tc.name, err)
			}
		})
	}
}

func TestOpsPolicyConfigurableVocabularyAndPresetEnablement(t *testing.T) {
	// Default IsProductionOpsEnv checks only safe ASCII defaults, not hardcoded localized terms.
	for _, asciiProd := range []string{"prod", "production", "prd", "prod-us-east", "k8s_prd"} {
		if !IsProductionOpsEnv(asciiProd) {
			t.Fatalf("expected ASCII prod env %q detected", asciiProd)
		}
	}
	if IsProductionOpsEnv("生产环境") || IsProductionOpsEnv("线上") {
		t.Fatal("expected IsProductionOpsEnv default to contain zero hardcoded localized keywords")
	}
	if !IsProductionOpsEnvWithKeywords("生产环境", []string{"生产", "线上"}) {
		t.Fatal("expected IsProductionOpsEnvWithKeywords to match configured keyword")
	}

	presetsRoot := filepath.Join("..", "..", "presets")
	soloCfg, err := Load(filepath.Join(presetsRoot, "solo"), "")
	if err != nil {
		t.Fatalf("load solo preset: %v", err)
	}
	if soloCfg.IsRDPolicyEnabled() {
		t.Fatal("expected solo preset to have IsRDPolicyEnabled=false")
	}

	teamCfg, err := Load(filepath.Join(presetsRoot, "team"), "")
	if err != nil {
		t.Fatalf("load team preset: %v", err)
	}
	if teamCfg.IsRDPolicyEnabled() {
		t.Fatal("expected generic team preset to have IsRDPolicyEnabled=false by default")
	}

	rdCfg, err := Load(filepath.Join(presetsRoot, "rd-team"), "")
	if err != nil {
		t.Fatalf("load rd-team preset: %v", err)
	}
	if !rdCfg.IsRDPolicyEnabled() || !rdCfg.OpsPolicy.Enabled {
		t.Fatalf("expected rd-team preset to enable ops_policy, got %+v", rdCfg.OpsPolicy)
	}
	if len(rdCfg.OpsPolicy.ProdEnvKeywords) == 0 || len(rdCfg.OpsPolicy.DecisionOptions) != 2 {
		t.Fatalf("expected rd-team ops_policy vocabularies configured, got %+v", rdCfg.OpsPolicy)
	}
	if !rdCfg.Router.DropUnmatchedGroupEvents || !rdCfg.Router.DropUnmatchedDMEvents {
		t.Fatalf("expected rd-team preset to enable drop_unmatched_group_events & drop_unmatched_dm_events, got %+v", rdCfg.Router)
	}
	rdSLA := rdCfg.Scheduler.EffectiveSLAReminderIntervals()
	if len(rdSLA) != 2 || rdSLA[0] != 30*time.Minute || rdSLA[1] != 2*time.Hour {
		t.Fatalf("expected rd-team sla_reminder_intervals [30m 2h], got %+v", rdSLA)
	}
}

func TestExecutorNodeHostValidation(t *testing.T) {
	baseCfg := func(nodeHost string, nodes map[string]RemoteNodeConfig) *Config {
		return &Config{
			Gate: GateConfig{Mode: GateAuto},
			Roles: RolesConfig{
				Default: "coder",
			},
			Agents: map[string]AgentConfig{
				"coder": {Description: "Coder"},
			},
			Executor: ExecutorConfig{
				Type:     "cli",
				Command:  []string{"echo", "hi"},
				NodeHost: nodeHost,
			},
			RemoteNodes: nodes,
		}
	}

	valid := baseCfg("local", map[string]RemoteNodeConfig{
		"local": {UnixSocket: "/tmp/xtwin-node.sock"},
	})
	if err := valid.Validate(); err != nil {
		t.Fatalf("expected valid executor.node_host to pass Validate(), got %v", err)
	}

	missingNodes := baseCfg("local", nil)
	if err := missingNodes.Validate(); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid when executor.node_host missing from remote_nodes, got %v", err)
	}

	unknownNode := baseCfg("other-node", map[string]RemoteNodeConfig{
		"local": {UnixSocket: "/tmp/xtwin-node.sock"},
	})
	if err := unknownNode.Validate(); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for unknown executor.node_host, got %v", err)
	}
}

func TestLoadLocalOverlayYAMLAndEnvOverrides(t *testing.T) {
	ws := t.TempDir()
	baseYAML := `version: "1"
preset: team
roles:
  default: triage
agents:
  triage:
    description: Triage
    route_prefix: /triage
    auto_reply: false
executor:
  type: echo
  render_mode: markdown
executors:
  multica:
    enabled: false
    cli_bin: multica
    workspace_slug: demo
channels:
  dingtalk:
    enabled: false
    cli_bin: dws
    listen_kind: at-me
  dingtalk_broadcast:
    enabled: false
web:
  enabled: false
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(baseYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("TEST_LOCAL_WEB_ADDR", "127.0.0.1:8090")
	localYAML := `executor:
  type: multica
executors:
  multica:
    enabled: true
channels:
  dingtalk:
    enabled: true
web:
  enabled: true
  addr: "${TEST_LOCAL_WEB_ADDR}"
`
	if err := os.WriteFile(filepath.Join(ws, "config.local.yaml"), []byte(localYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load with config.local.yaml failed: %v", err)
	}
	if cfg.Executor.Type != "multica" || cfg.Executor.RenderMode != "markdown" {
		t.Fatalf("unexpected executor after overlay merge: %+v", cfg.Executor)
	}
	if cfg.Executors.Multica == nil || !cfg.Executors.Multica.Enabled || cfg.Executors.Multica.WorkspaceSlug != "demo" {
		t.Fatalf("unexpected multica config after overlay merge: %+v", cfg.Executors.Multica)
	}
	if cfg.Channels.DingTalk == nil || !cfg.Channels.DingTalk.Enabled || cfg.Channels.DingTalk.CLIBin != "dws" || cfg.Channels.DingTalk.ListenKind != "at-me" {
		t.Fatalf("unexpected dingtalk config after overlay merge: %+v", cfg.Channels.DingTalk)
	}
	if !cfg.Web.Enabled || cfg.Web.Addr != "127.0.0.1:8090" {
		t.Fatalf("unexpected web config after overlay merge: %+v", cfg.Web)
	}
	if cfg.Agents["triage"].IsAutoReplyEnabled() {
		t.Fatal("expected base agents.triage.auto_reply=false preserved")
	}

	// Comment-only config.local.yaml is ignored cleanly.
	if err := os.WriteFile(filepath.Join(ws, "config.local.yaml"), []byte("# comment only\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgEmptyOverlay, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load with comment-only config.local.yaml failed: %v", err)
	}
	if cfgEmptyOverlay.Executor.Type != "echo" || cfgEmptyOverlay.Web.Enabled {
		t.Fatalf("expected base config values with empty overlay, got exec=%s web=%v", cfgEmptyOverlay.Executor.Type, cfgEmptyOverlay.Web.Enabled)
	}

	// Env overrides for dingtalk/broadcast/web work cleanly.
	t.Setenv("XTWIN_CHANNEL_DINGTALK_ENABLED", "true")
	t.Setenv("XTWIN_CHANNEL_DINGTALK_BROADCAST_ENABLED", "true")
	t.Setenv("XTWIN_WEB_ENABLED", "true")
	t.Setenv("XTWIN_WEB_ADDR", "127.0.0.1:9099")
	cfgEnv, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load with channel/web env overrides failed: %v", err)
	}
	if !cfgEnv.Channels.DingTalk.Enabled || !cfgEnv.Channels.DingTalkBroadcast.Enabled || !cfgEnv.Web.Enabled || cfgEnv.Web.Addr != "127.0.0.1:9099" {
		t.Fatalf("env overrides not applied: dt=%v dtb=%v web=%+v", cfgEnv.Channels.DingTalk.Enabled, cfgEnv.Channels.DingTalkBroadcast.Enabled, cfgEnv.Web)
	}

	// Symlinked config.local.yaml must be rejected.
	_ = os.Remove(filepath.Join(ws, "config.local.yaml"))
	targetDummy := filepath.Join(ws, "dummy.yaml")
	if err := os.WriteFile(targetDummy, []byte("web:\n  enabled: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetDummy, filepath.Join(ws, "config.local.yaml")); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(ws, ""); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for symlinked config.local.yaml, got %v", err)
	}
}

func TestLoadIsolatedDoesNotMutateOrBleedEnv(t *testing.T) {
	ws := t.TempDir()
	cfgYAML := `version: "1"
preset: solo
agents:
  assistant:
    route_prefix: /ask
roles:
  default: assistant
executor:
  type: echo
web:
  enabled: false
  addr: 127.0.0.1:8080
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("XTWIN_WEB_ENABLED=true\nXTWIN_WEB_ADDR=127.0.0.1:8888\nXTWIN_SECRET_ISOLATED_TEST=peer-only\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Process env has another workspace's settings; LoadIsolated must ignore it and not overwrite it.
	t.Setenv("XTWIN_WEB_ADDR", "127.0.0.1:9999")

	cfg, err := LoadIsolated(ws, "")
	if err != nil {
		t.Fatalf("LoadIsolated failed: %v", err)
	}
	if !cfg.Web.Enabled || cfg.Web.Addr != "127.0.0.1:8888" {
		t.Fatalf("expected peer .env values, got web=%+v", cfg.Web)
	}
	if _, leaked := os.LookupEnv("XTWIN_SECRET_ISOLATED_TEST"); leaked {
		t.Fatal("LoadIsolated leaked .env key into process environment")
	}
	if got := os.Getenv("XTWIN_WEB_ADDR"); got != "127.0.0.1:9999" {
		t.Fatalf("LoadIsolated mutated existing process env: %q", got)
	}
}

func TestWebPublicURLAndExpectedHostsEnvOverridesAndSessionKeyDefault(t *testing.T) {
	ws := t.TempDir()
	cfgYAML := `version: "1"
preset: solo
agents:
  assistant:
    route_prefix: /ask
roles:
  default: assistant
executor:
  type: echo
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XTWIN_WEB_PUBLIC_URL", "https://xtwin.example.com")
	t.Setenv("XTWIN_WEB_EXPECTED_HOSTS", "Console.Example.COM, api.internal:8443 ")

	cfg, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.Web.SessionKeyEnv != DefaultWebSessionKeyEnv {
		t.Fatalf("expected default Web.SessionKeyEnv=%q, got %q", DefaultWebSessionKeyEnv, cfg.Web.SessionKeyEnv)
	}
	if cfg.Web.PublicURL != "https://xtwin.example.com" {
		t.Fatalf("expected Web.PublicURL override, got %q", cfg.Web.PublicURL)
	}
	wantHosts := []string{"console.example.com", "api.internal:8443"}
	if len(cfg.Web.ExpectedHosts) != len(wantHosts) {
		t.Fatalf("expected %d ExpectedHosts, got %#v", len(wantHosts), cfg.Web.ExpectedHosts)
	}
	for i, want := range wantHosts {
		if cfg.Web.ExpectedHosts[i] != want {
			t.Fatalf("ExpectedHosts[%d] = %q, want %q", i, cfg.Web.ExpectedHosts[i], want)
		}
	}
}

func TestAgentAutoAckConfigParsing(t *testing.T) {
	ws := t.TempDir()
	cfgYAML := `version: "1"
preset: team
roles:
  default: triage
agents:
  triage:
    auto_ack: true
    auto_ack_text: "Received, checking now."
  silent:
    auto_ack: false
executor:
  type: echo
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if !cfg.Agents["triage"].IsAutoAckEnabled() {
		t.Fatal("expected triage auto_ack=true")
	}
	if got := cfg.Agents["triage"].EffectiveAutoAckText(); got != "Received, checking now." {
		t.Fatalf("unexpected auto_ack_text: %q", got)
	}
	if cfg.Agents["silent"].IsAutoAckEnabled() {
		t.Fatal("expected silent auto_ack=false")
	}
	if got := (AgentConfig{}).EffectiveAutoAckText(); got != defaultAgentAutoAckText {
		t.Fatalf("expected default auto_ack_text %q, got %q", defaultAgentAutoAckText, got)
	}
}

func TestDingTalkBroadcastServiceAndTagResolution(t *testing.T) {
	ws := t.TempDir()
	cfgYAML := `version: "1"
preset: team
roles:
  default: ops
agents:
  ops: {}
executor:
  type: echo
channels:
  dingtalk_broadcast:
    enabled: true
    targets:
      grp_b:
        group_name: Group B
        conversation_id: cid_b
        services: [api-gateway, worker-svc]
        tags: [prod-notify]
        delivery_mode: card
      grp_a:
        group_name: Group A
        conversation_id: cid_a
        services: [api-gateway]
        tags: [qa-notify, prod-notify]
        delivery_mode: webhook
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	bc := cfg.Channels.DingTalkBroadcast
	if bc == nil {
		t.Fatal("expected dingtalk_broadcast config")
	}
	bySvc := bc.ResolveTargetsByService("API-GATEWAY")
	if len(bySvc) != 2 || bySvc[0] != "grp_a" || bySvc[1] != "grp_b" {
		t.Fatalf("unexpected ResolveTargetsByService: %#v", bySvc)
	}
	byTag := bc.ResolveTargetsByTag("qa-notify")
	if len(byTag) != 1 || byTag[0] != "grp_a" {
		t.Fatalf("unexpected ResolveTargetsByTag: %#v", byTag)
	}
	if bc.Targets["grp_b"].DeliveryMode != "card" {
		t.Fatalf("expected delivery_mode=card, got %q", bc.Targets["grp_b"].DeliveryMode)
	}
}

func TestAgentDecisionTargetsConfigRoundTrip(t *testing.T) {
	ws := t.TempDir()
	cfgYAML := `version: "1"
roles:
  default: triage
agents:
  triage:
    decision_code_target: coder
    decision_triage_target: triage
  coder: {}
executor:
  type: echo
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	ag := cfg.Agents["triage"]
	if ag.DecisionCodeTarget != "coder" || ag.DecisionTriageTarget != "triage" {
		t.Fatalf("unexpected decision targets: %+v", ag)
	}
}

func TestLoadConfinedIncludesPrecedenceAndGuards(t *testing.T) {
	ws := t.TempDir()
	confDir := filepath.Join(ws, "config.d")
	if err := os.MkdirAll(confDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(confDir, "01-agents.yaml"), []byte(`agents:
  triage:
    description: From include 01
    auto_reply: false
  worker:
    description: Worker from include 01
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(confDir, "02-repos.yaml"), []byte(`agents:
  triage:
    description: Overridden by include 02
repos:
  acme-api:
    forge: github
    owner: acme
    repo: acme-api
    default_branch: main
    allowed_bases: [main]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(`version: "1"
preset: team
includes:
  - config.d/*.yaml
workspace:
  name: acme-hub
roles:
  default: triage
agents:
  triage:
    auto_reply: true
executor:
  type: echo
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "config.local.yaml"), []byte(`agents:
  triage:
    description: Local overlay wins
`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if len(cfg.IncludedFiles) != 2 {
		t.Fatalf("expected 2 included files, got %v", cfg.IncludedFiles)
	}
	if cfg.Agents["worker"].Description != "Worker from include 01" {
		t.Fatalf("expected worker agent loaded from include, got %+v", cfg.Agents["worker"])
	}
	if cfg.Agents["triage"].Description != "Local overlay wins" || !cfg.Agents["triage"].IsAutoReplyEnabled() {
		t.Fatalf("unexpected triage precedence: %+v", cfg.Agents["triage"])
	}
	if _, ok := cfg.Repos["acme-api"]; !ok {
		t.Fatalf("expected acme-api repo loaded from include")
	}

	// Reject path traversal outside workspace root.
	badDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(badDir, "config.yaml"), []byte(`version: "1"
includes:
  - ../escape.yaml
roles:
  default: a
agents:
  a: {}
executor:
  type: echo
`), 0o600)
	if _, err := Load(badDir, ""); err == nil {
		t.Fatal("expected traversal include to fail")
	}

	// Reject nested includes.
	nestDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(nestDir, "config.d"), 0o750)
	_ = os.WriteFile(filepath.Join(nestDir, "config.d", "child.yaml"), []byte("includes:\n  - other.yaml\n"), 0o600)
	_ = os.WriteFile(filepath.Join(nestDir, "config.yaml"), []byte(`version: "1"
includes:
  - config.d/child.yaml
roles:
  default: a
agents:
  a: {}
executor:
  type: echo
`), 0o600)
	if _, err := Load(nestDir, ""); err == nil {
		t.Fatal("expected nested includes to fail")
	}

	// Reject symlinked included file.
	symDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(symDir, "config.d"), 0o750)
	realTarget := filepath.Join(t.TempDir(), "outside.yaml")
	_ = os.WriteFile(realTarget, []byte("agents:\n  b: {}\n"), 0o600)
	if err := os.Symlink(realTarget, filepath.Join(symDir, "config.d", "sym.yaml")); err == nil {
		_ = os.WriteFile(filepath.Join(symDir, "config.yaml"), []byte(`version: "1"
includes:
  - config.d/*.yaml
roles:
  default: a
agents:
  a: {}
executor:
  type: echo
`), 0o600)
		if _, err := Load(symDir, ""); err == nil {
			t.Fatal("expected symlinked include to fail")
		}
	}
}

func TestRemoteNodeSSHExecValidation(t *testing.T) {
	baseYAML := `version: "1"
preset: team
roles:
  default: triage
agents:
  triage:
    description: Triage
executor:
  type: echo
`
	t.Run("valid_ssh_exec_without_allowed_root", func(t *testing.T) {
		ws := t.TempDir()
		cfgYAML := baseYAML + `remote_nodes:
  ops-gpu:
    transport: ssh_exec
    host: acme-gpu-1
    user: deploy
    allowed_commands:
      - sample-ctl
      - /usr/local/bin/health-ctl
`
		if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(ws, "")
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		rn := cfg.RemoteNodes["ops-gpu"]
		if rn.EffectiveTransport() != RemoteNodeTransportSSHExec {
			t.Fatalf("expected ssh_exec transport, got %q", rn.EffectiveTransport())
		}
		if len(rn.AllowedCommands) != 2 {
			t.Fatalf("expected 2 allowed_commands, got %+v", rn.AllowedCommands)
		}
	})

	t.Run("rejects_ssh_exec_empty_allowed_commands", func(t *testing.T) {
		ws := t.TempDir()
		cfgYAML := baseYAML + `remote_nodes:
  ops-gpu:
    transport: ssh_exec
    host: acme-gpu-1
`
		if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(ws, ""); err == nil {
			t.Fatal("expected ssh_exec without allowed_commands to fail")
		}
	})

	t.Run("rejects_ssh_exec_with_unix_socket", func(t *testing.T) {
		ws := t.TempDir()
		cfgYAML := baseYAML + `remote_nodes:
  ops-gpu:
    transport: ssh_exec
    host: acme-gpu-1
    unix_socket: /tmp/node.sock
    allowed_commands:
      - sample-ctl
`
		if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(ws, ""); err == nil {
			t.Fatal("expected ssh_exec with unix_socket to fail")
		}
	})

	t.Run("rejects_unknown_transport", func(t *testing.T) {
		ws := t.TempDir()
		cfgYAML := baseYAML + `remote_nodes:
  ops-gpu:
    transport: bogus
    host: acme-gpu-1
    allowed_root: /srv/work
`
		if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(ws, ""); err == nil {
			t.Fatal("expected unknown transport to fail")
		}
	})
}

func TestCapabilitiesConfigAndLocalOverlayMerge(t *testing.T) {
	baseYAML := `version: "1"
preset: solo
agents:
  assistant:
    route_prefix: /ask
roles:
  default: assistant
executor:
  type: echo
`

	t.Run("local_overlay_adds_and_normalizes_dismissed", func(t *testing.T) {
		ws := t.TempDir()
		if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(baseYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		localYAML := `capabilities:
  dismissed:
    - " Channel.Telegram "
    - channel.feishu
    - channel.telegram
    - ""
`
		if err := os.WriteFile(filepath.Join(ws, "config.local.yaml"), []byte(localYAML), 0o600); err != nil {
			t.Fatal(err)
		}

		cfg, err := Load(ws, "")
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		want := []string{"channel.telegram", "channel.feishu"}
		if len(cfg.Capabilities.Dismissed) != len(want) ||
			cfg.Capabilities.Dismissed[0] != want[0] ||
			cfg.Capabilities.Dismissed[1] != want[1] {
			t.Fatalf("expected normalized dismissed=%v, got %v", want, cfg.Capabilities.Dismissed)
		}
		if !cfg.Capabilities.IsDismissed("CHANNEL.TELEGRAM") || !cfg.Capabilities.IsDismissed(" channel.feishu ") {
			t.Fatalf("expected IsDismissed to match case-insensitively: %+v", cfg.Capabilities)
		}
		if cfg.Capabilities.IsDismissed("channel.dingtalk") || cfg.Capabilities.IsDismissed("") {
			t.Fatalf("unexpected IsDismissed true for non-dismissed or empty ID")
		}
	})

	t.Run("local_overlay_overrides_base_dismissed_and_can_clear", func(t *testing.T) {
		ws := t.TempDir()
		withBaseCap := baseYAML + `capabilities:
  dismissed:
    - channel.feishu
    - executor.orca
`
		if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(withBaseCap), 0o600); err != nil {
			t.Fatal(err)
		}

		// Without overlay, base dismissed list is preserved.
		cfgBase, err := Load(ws, "")
		if err != nil {
			t.Fatalf("Load base failed: %v", err)
		}
		if !cfgBase.Capabilities.IsDismissed("channel.feishu") || !cfgBase.Capabilities.IsDismissed("executor.orca") {
			t.Fatalf("expected base dismissed entries preserved, got %v", cfgBase.Capabilities.Dismissed)
		}

		// Local overlay replaces dismissed list cleanly.
		localReplace := `capabilities:
  dismissed:
    - channel.dingtalk
`
		if err := os.WriteFile(filepath.Join(ws, "config.local.yaml"), []byte(localReplace), 0o600); err != nil {
			t.Fatal(err)
		}
		cfgReplace, err := Load(ws, "")
		if err != nil {
			t.Fatalf("Load replace overlay failed: %v", err)
		}
		if len(cfgReplace.Capabilities.Dismissed) != 1 || cfgReplace.Capabilities.Dismissed[0] != "channel.dingtalk" {
			t.Fatalf("expected overlay dismissed=[channel.dingtalk], got %v", cfgReplace.Capabilities.Dismissed)
		}

		// Local overlay with empty dismissed slice clears base dismissals cleanly.
		localClear := `capabilities:
  dismissed: []
`
		if err := os.WriteFile(filepath.Join(ws, "config.local.yaml"), []byte(localClear), 0o600); err != nil {
			t.Fatal(err)
		}
		cfgCleared, err := Load(ws, "")
		if err != nil {
			t.Fatalf("Load clear overlay failed: %v", err)
		}
		if len(cfgCleared.Capabilities.Dismissed) != 0 {
			t.Fatalf("expected cleared dismissed list, got %v", cfgCleared.Capabilities.Dismissed)
		}
	})

	t.Run("base_preserved_when_overlay_touches_other_fields", func(t *testing.T) {
		ws := t.TempDir()
		withBaseCap := baseYAML + `capabilities:
  dismissed:
    - knowledge.embeddings
`
		if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(withBaseCap), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "config.local.yaml"), []byte("web:\n  enabled: true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(ws, "")
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		if !cfg.Web.Enabled || !cfg.Capabilities.IsDismissed("knowledge.embeddings") {
			t.Fatalf("expected both overlay web.enabled and base capabilities.dismissed preserved: web=%v caps=%+v", cfg.Web.Enabled, cfg.Capabilities)
		}
	})
}
