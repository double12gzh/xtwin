package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func runAdmissionCLIForTest(t *testing.T, args ...string) (string, error) {
	t.Helper()
	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w

	var buf bytes.Buffer
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(&buf, r)
		close(done)
	}()

	cmd := NewRootCmd()
	cmd.SetArgs(args)
	execErr := cmd.Execute()

	_ = w.Close()
	os.Stdout = origStdout
	<-done
	_ = r.Close()
	return buf.String(), execErr
}

func queryCLIScalarInt(t *testing.T, dbPath, query string) int {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatalf("queryCLIScalarInt(%q): %v", query, err)
	}
	return n
}

func decodeCLIJSON(t *testing.T, out string) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal([]byte(out), &obj); err != nil {
		t.Fatalf("invalid JSON output: %v\nout=%s", err, out)
	}
	return obj
}

func TestAdmissionTestCLIValidationAndOfflineGuarantees(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "adm-offline")
	if out, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v\nout=%s", err, out)
	}

	// 1. Empty or missing text returns ErrParamMissing (code 1001).
	for _, args := range [][]string{
		{"admission", "test", "-w", ws},
		{"admission", "test", "-w", ws, ""},
		{"admission", "test", "-w", ws, "   \t "},
	} {
		if _, err := runCLIForTest(t, args...); !errors.Is(err, errcode.ErrParamMissing) {
			t.Fatalf("expected ErrParamMissing for args=%v, got %v", args, err)
		}
	}

	// Remove logs/ if created by init, and ensure data/xtwin.db doesn't exist yet.
	_ = os.RemoveAll(filepath.Join(ws, "logs"))
	dbPath := filepath.Join(ws, "data", "xtwin.db")
	if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
		t.Fatalf("expected no SQLite DB after init, got stat err=%v", err)
	}

	// 2. Solo default (admission.enabled: false) passes "ok" and creates zero DB / log / archive side effects.
	out, err := runCLIForTest(t, "admission", "test", "-w", ws, "ok")
	if err != nil {
		t.Fatalf("admission test failed on solo default: %v\nout=%s", err, out)
	}
	obj := decodeCLIJSON(t, out)
	if obj["ok"] != true || obj["decision"] != "allow" || obj["admission_enabled"] != false || obj["target_agent"] != "assistant" || obj["matched_rule"] != "" {
		t.Fatalf("unexpected solo default output: %#v", obj)
	}
	if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
		t.Fatalf("admission test created SQLite DB unexpectedly: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(ws, "logs")); !os.IsNotExist(err) {
		t.Fatalf("admission test created logs dir unexpectedly: err=%v", err)
	}
}

func TestAdmissionTestCLIRulesObserveL1AndZeroDBMutations(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "adm-rules")
	if out, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v\nout=%s", err, out)
	}

	aiCalls := 0
	aiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		aiCalls++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer aiSrv.Close()

	cfgBody := fmt.Sprintf(`version: "1"
preset: solo
workspace:
  name: adm-rules
  task_id_prefix: A
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
gate:
  mode: AUTO
  owner_ids:
    - owner-1
roles:
  default: assistant
agents:
  assistant:
    description: Default assistant
    soul_file: ./agents/assistant/SOUL.md
    route_prefix: /ask
    admission_mode: auto
  shadow:
    description: Shadow observer
    soul_file: ./agents/assistant/SOUL.md
    route_prefix: /shadow
    admission_mode: observe
admission:
  enabled: true
  filter_pure_ack: true
  min_length: 4
  max_inline_chars: 16384
  ignore_patterns:
    - "(?i)^\\[通知\\]"
    - "(?i)^FYI:"
executor:
  type: openai
  model: gpt-4o-mini
  base_url: %s/v1
  timeout: 2s
`, aiSrv.URL)
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	// Add an L1 declarative pack route.
	packDir := filepath.Join(ws, "plugins", "brief")
	if err := os.MkdirAll(packDir, 0o750); err != nil {
		t.Fatal(err)
	}
	packYAML := `name: brief
version: "1.0.0"
kind: pack
transport: declarative
agent_name: briefer
route_prefix: /brief
route_label: Briefer
`
	if err := os.WriteFile(filepath.Join(packDir, "plugin.yaml"), []byte(packYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed DB via `doctor` and record table counts before running `admission test`.
	if out, err := runCLIForTest(t, "doctor", "-w", ws); err != nil {
		t.Fatalf("doctor failed: %v\nout=%s", err, out)
	}
	dbPath := filepath.Join(ws, "data", "xtwin.db")
	auditBefore := queryCLIScalarInt(t, dbPath, `SELECT COUNT(*) FROM audit_logs`)
	dedupBefore := queryCLIScalarInt(t, dbPath, `SELECT COUNT(*) FROM inbound_dedup`)
	effectsBefore := queryCLIScalarInt(t, dbPath, `SELECT COUNT(*) FROM effects`)
	deferredBefore := queryCLIScalarInt(t, dbPath, `SELECT COUNT(*) FROM deferred_events`)

	// 1. Pure ack CN/EN dropped.
	for _, msg := range []string{"ok", "收到"} {
		out, err := runCLIForTest(t, "admission", "test", "-w", ws, msg)
		if err != nil {
			t.Fatalf("admission test(%q) failed: %v\nout=%s", msg, err, out)
		}
		obj := decodeCLIJSON(t, out)
		if obj["decision"] != "ignored" || obj["matched_rule"] != "pure_ack" || obj["target_agent"] != "" || obj["observe_shadow"] != false || obj["truncated"] != false || obj["admission_enabled"] != true {
			t.Fatalf("unexpected pure_ack response for %q: %#v", msg, obj)
		}
	}

	// 2. Min length drop.
	out, err := runCLIForTest(t, "admission", "test", "-w", ws, "ab")
	if err != nil {
		t.Fatal(err)
	}
	if obj := decodeCLIJSON(t, out); obj["decision"] != "ignored" || obj["matched_rule"] != "min_length" {
		t.Fatalf("unexpected min_length response: %#v", obj)
	}

	// 3. Ignore pattern drop.
	out, err = runCLIForTest(t, "admission", "test", "-w", ws, "[通知] tonight maintenance")
	if err != nil {
		t.Fatal(err)
	}
	if obj := decodeCLIJSON(t, out); obj["decision"] != "ignored" || obj["matched_rule"] != "ignore_patterns[0]" {
		t.Fatalf("unexpected ignore_pattern response: %#v", obj)
	}

	// 4. Control command and direct route prefix bypass.
	out, err = runCLIForTest(t, "admission", "test", "-w", ws, "/status")
	if err != nil {
		t.Fatal(err)
	}
	if obj := decodeCLIJSON(t, out); obj["decision"] != "control" || obj["observe_shadow"] != false {
		t.Fatalf("unexpected control response: %#v", obj)
	}
	if routeObj, _ := decodeCLIJSON(t, out)["route"].(map[string]any); routeObj["mode"] != "control" || routeObj["action"] != "status" {
		t.Fatalf("unexpected control route field: %#v", routeObj)
	}

	out, err = runCLIForTest(t, "admission", "test", "-w", ws, "/ask ok")
	if err != nil {
		t.Fatal(err)
	}
	if obj := decodeCLIJSON(t, out); obj["decision"] != "allow" || obj["target_agent"] != "assistant" || obj["admission_mode"] != "auto" || obj["observe_shadow"] != false {
		t.Fatalf("unexpected direct bypass response: %#v", obj)
	}

	// 5. Observe shadow mode + flags (--channel, --actor, --request-id).
	out, err = runCLIForTest(t, "admission", "test", "-w", ws, "--channel", "feishu", "--actor", "owner-1", "--request-id", "req-adm-1", "/shadow investigate latency")
	if err != nil {
		t.Fatal(err)
	}
	obsObj := decodeCLIJSON(t, out)
	if obsObj["decision"] != "observe_shadow" || obsObj["target_agent"] != "shadow" || obsObj["admission_mode"] != "observe" || obsObj["observe_shadow"] != true || obsObj["channel"] != "feishu" || obsObj["actor"] != "owner-1" || obsObj["owner_allowed"] != true || obsObj["request_id"] != "req-adm-1" {
		t.Fatalf("unexpected observe response: %#v", obsObj)
	}

	// 6. L1 declarative pack route offline.
	out, err = runCLIForTest(t, "admission", "test", "-w", ws, "/brief today")
	if err != nil {
		t.Fatal(err)
	}
	if obj := decodeCLIJSON(t, out); obj["decision"] != "allow" || obj["target_agent"] != "briefer" {
		t.Fatalf("unexpected L1 pack route response: %#v", obj)
	}

	// 7. Oversized UTF-8 truncation with zero archive file creation.
	big := strings.Repeat("日志异常排查：", 3000)
	out, err = runAdmissionCLIForTest(t, "admission", "test", "-w", ws, big)
	if err != nil {
		t.Fatal(err)
	}
	if obj := decodeCLIJSON(t, out); obj["ok"] != true || obj["truncated"] != true || obj["matched_rule"] != "max_inline_chars" {
		t.Fatalf("unexpected oversized response: %#v", obj)
	}
	if _, statErr := os.Stat(filepath.Join(ws, "data", "resources")); !os.IsNotExist(statErr) {
		t.Fatalf("expected zero archive writes during admission test, got statErr=%v", statErr)
	}

	// 8. Verify 0 LLM HTTP requests and 0 SQLite table mutations.
	if aiCalls != 0 {
		t.Fatalf("expected 0 OpenAI requests, got %d", aiCalls)
	}
	if queryCLIScalarInt(t, dbPath, `SELECT COUNT(*) FROM audit_logs`) != auditBefore ||
		queryCLIScalarInt(t, dbPath, `SELECT COUNT(*) FROM inbound_dedup`) != dedupBefore ||
		queryCLIScalarInt(t, dbPath, `SELECT COUNT(*) FROM effects`) != effectsBefore ||
		queryCLIScalarInt(t, dbPath, `SELECT COUNT(*) FROM deferred_events`) != deferredBefore {
		t.Fatalf("expected zero SQLite mutations during offline admission test")
	}

	// 9. Invalid admission_mode and non-RE2 ignore_pattern return ErrConfigInvalid (1004).
	badModeCfg := strings.Replace(cfgBody, "admission_mode: observe", "admission_mode: bogus", 1)
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(badModeCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLIForTest(t, "admission", "test", "-w", ws, "hello world"); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for bad admission_mode, got %v", err)
	}

	badRegexCfg := strings.Replace(cfgBody, `"(?i)^FYI:"`, `"(?=lookahead)"`, 1)
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(badRegexCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLIForTest(t, "admission", "test", "-w", ws, "hello world"); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for non-RE2 ignore_pattern, got %v", err)
	}
}

func TestServeSkipsProgressCardForAdmissionIgnoreAndObserve(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetSolo,
		Workspace: config.WorkspaceConfig{
			Name:         "test-serve-admission",
			TaskIDPrefix: "S",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {RoutePrefix: "/ask", AdmissionMode: config.AdmissionModeAuto},
			"shadow":    {RoutePrefix: "/shadow", AdmissionMode: config.AdmissionModeObserve},
		},
		Admission: config.AdmissionConfig{Enabled: true},
		Executor:  config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfg, st, host)

	pc := &mockServeProgressChannel{name: "feishu"}
	// Pure ack ignored by Stage-1 -> zero StartProgress calls.
	handleServeChannelEvent(ctx, 5*time.Second, eng, pc, sdk.Event{ID: "srv-ack", Channel: "feishu", ActorID: "u1", Text: "收到"})
	// Observe shadow agent -> zero StartProgress calls and zero replies.
	handleServeChannelEvent(ctx, 5*time.Second, eng, pc, sdk.Event{ID: "srv-obs", Channel: "feishu", ActorID: "u1", Text: "/shadow check 503"})
	if pc.startCalls != 0 || pc.finishCalls != 0 || len(pc.sentTexts) != 0 {
		t.Fatalf("expected 0 progress/reply calls for ignored & observe events, got start=%d finish=%d sent=%v", pc.startCalls, pc.finishCalls, pc.sentTexts)
	}

	// Normal event -> StartProgress and FinishProgress called once.
	handleServeChannelEvent(ctx, 5*time.Second, eng, pc, sdk.Event{ID: "srv-ok", Channel: "feishu", ActorID: "u1", Text: "/ask check 503"})
	if pc.startCalls != 1 || pc.finishCalls != 1 {
		t.Fatalf("expected 1 progress lifecycle for normal event, got start=%d finish=%d", pc.startCalls, pc.finishCalls)
	}
}

type staticDecisionClassifier struct{}

func (staticDecisionClassifier) Enabled() bool      { return true }
func (staticDecisionClassifier) Threshold() float64 { return 0.75 }
func (staticDecisionClassifier) Classify(_ context.Context, _ string, _ bool) intake.IntentClassification {
	return intake.IntentClassification{Intent: guard.IntentDecision, Confidence: 0.95}
}

func TestServeDoesNotLeakDraftReplyIntoPublicGroupProgressCard(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "test-serve-decision-leak",
			TaskIDPrefix: "L",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"ou_owner"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// RadarMode=AUTO_LOW_RISK allows public group progress card to start, while Stage-2 `decision` intercepts into DM draft!
	if _, err := st.SetRadarMode(ctx, store.RadarModeAutoLowRisk, "ou_owner"); err != nil {
		t.Fatal(err)
	}

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfg, st, host)
	eng.SetIntentClassifier(staticDecisionClassifier{})

	pc := &mockServeProgressChannel{name: "feishu"}
	handleServeChannelEvent(ctx, 5*time.Second, eng, pc, sdk.Event{
		ID:       "srv-dec-1",
		Channel:  "feishu",
		ActorID:  "ou_colleague",
		ThreadID: "oc_public_group",
		Kind:     "message",
		Text:     "please approve SECRET_CANARY_BYPASS_TOKEN_99",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
			"message_id":            "om_pub_1",
		},
	})
	if strings.Contains(pc.lastFinishRes.Output, "SECRET_CANARY_BYPASS_TOKEN_99") || strings.Contains(pc.lastFinishRes.Output, "Echo (assistant)") {
		t.Fatalf("leaked private DM draft reply onto public group progress card: %q", pc.lastFinishRes.Output)
	}
}

type staticVerdictClassifier struct {
	verdict intake.IntentClassification
}

func (c staticVerdictClassifier) Enabled() bool      { return true }
func (c staticVerdictClassifier) Threshold() float64 { return 0.75 }
func (c staticVerdictClassifier) Classify(_ context.Context, _ string, _ bool) intake.IntentClassification {
	return c.verdict
}

func TestServeDefersProgressCardPastStage2IgnoreAndMissingClue(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Version: "1",
		Preset:  config.PresetTeam,
		Workspace: config.WorkspaceConfig{
			Name:         "test-serve-stage2-progress",
			TaskIDPrefix: "P",
			DataDir:      filepath.Join(ws, "data"),
			LogDir:       filepath.Join(ws, "logs"),
		},
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"ou_owner"}},
		Roles:    config.RolesConfig{Default: "assistant"},
		Agents:   map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor: config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	// AUTO_LOW_RISK enables group progress cards for normal dispatches, so Stage-2 ignore/missing_clue
	// must defer StartProgress until after Stage-2 admits execution.
	if _, err := st.SetRadarMode(ctx, store.RadarModeAutoLowRisk, "ou_owner"); err != nil {
		t.Fatal(err)
	}

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfg, st, host)

	pc := &mockServeProgressChannel{name: "feishu"}

	// 1. Stage-2 IntentIgnore must leave zero progress cards and zero group replies.
	eng.SetIntentClassifier(staticVerdictClassifier{
		verdict: intake.IntentClassification{
			Intent:         intake.IntentIgnore,
			Confidence:     0.95,
			EvidenceStatus: intake.EvidenceSufficient,
		},
	})
	handleServeChannelEvent(ctx, 5*time.Second, eng, pc, sdk.Event{
		ID:       "srv-s2-ignore",
		Channel:  "feishu",
		ActorID:  "ou_colleague",
		ThreadID: "oc_grp_s2",
		Kind:     "message",
		Text:     "lunch is ready in the kitchen",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
		},
	})
	if pc.startCalls != 0 || pc.finishCalls != 0 || len(pc.sentTexts) != 0 {
		t.Fatalf("expected 0 progress/reply calls for Stage-2 IntentIgnore, got start=%d finish=%d sent=%v", pc.startCalls, pc.finishCalls, pc.sentTexts)
	}

	// 2. Stage-2 missing_key_clue under ALL_MANUAL must leave zero progress cards and zero group replies.
	if _, err := st.SetGateMode(ctx, config.GateAllManual, "ou_owner"); err != nil {
		t.Fatal(err)
	}
	eng.SetIntentClassifier(staticVerdictClassifier{
		verdict: intake.IntentClassification{
			Intent:         guard.IntentTriage,
			Confidence:     0.92,
			EvidenceStatus: intake.EvidenceMissingKeyClue,
			MissingClues:   []string{"stacktrace"},
		},
	})
	handleServeChannelEvent(ctx, 5*time.Second, eng, pc, sdk.Event{
		ID:       "srv-s2-missing-clue",
		Channel:  "feishu",
		ActorID:  "ou_colleague",
		ThreadID: "oc_grp_s2",
		Kind:     "message",
		Text:     "order-api is broken",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
		},
	})
	if pc.startCalls != 0 || pc.finishCalls != 0 {
		t.Fatalf("expected 0 progress calls for Stage-2 missing_key_clue under ALL_MANUAL, got start=%d finish=%d", pc.startCalls, pc.finishCalls)
	}
	if len(pc.sentThreads) != 1 || pc.sentThreads[0] != "ou_owner" {
		t.Fatalf("expected missing_key_clue under ALL_MANUAL to send only owner DM draft (not group), got threads=%v texts=%v", pc.sentThreads, pc.sentTexts)
	}

	// 3. Stage-2 help_or_status & decision short-circuits must also leave zero orphan progress cards.
	eng.SetIntentClassifier(staticVerdictClassifier{
		verdict: intake.IntentClassification{
			Intent:         intake.IntentHelpOrStatus,
			Confidence:     0.96,
			EvidenceStatus: intake.EvidenceSufficient,
		},
	})
	handleServeChannelEvent(ctx, 5*time.Second, eng, pc, sdk.Event{
		ID:       "srv-s2-help",
		Channel:  "feishu",
		ActorID:  "ou_colleague",
		ThreadID: "oc_grp_s2",
		Kind:     "message",
		Text:     "what can you do?",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
		},
	})
	if pc.startCalls != 0 || pc.finishCalls != 0 {
		t.Fatalf("expected 0 progress calls for Stage-2 help_or_status, got start=%d finish=%d", pc.startCalls, pc.finishCalls)
	}

	// 4. Sufficient Stage-2 triage under AUTO triggers StartProgress and FinishProgress once.
	if _, err := st.SetGateMode(ctx, config.GateAuto, "ou_owner"); err != nil {
		t.Fatal(err)
	}
	eng.SetIntentClassifier(staticVerdictClassifier{
		verdict: intake.IntentClassification{
			Intent:         guard.IntentTriage,
			Confidence:     0.96,
			EvidenceStatus: intake.EvidenceSufficient,
		},
	})
	handleServeChannelEvent(ctx, 5*time.Second, eng, pc, sdk.Event{
		ID:       "srv-s2-triage-ok",
		Channel:  "feishu",
		ActorID:  "ou_colleague",
		ThreadID: "oc_grp_s2",
		Kind:     "message",
		Text:     "order-api returned HTTP 502 on trace_id=tr_12345",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
		},
	})
	if pc.startCalls != 1 || pc.finishCalls != 1 {
		t.Fatalf("expected 1 progress lifecycle for admitted Stage-2 triage, got start=%d finish=%d", pc.startCalls, pc.finishCalls)
	}
}
