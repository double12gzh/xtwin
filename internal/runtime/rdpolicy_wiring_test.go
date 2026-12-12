package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/double12gzh/xtwin/internal/adapters/rdpolicy"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type captureExec struct {
	mu      sync.Mutex
	calls   int
	lastReq sdk.DispatchRequest
}

func (c *captureExec) Name() string { return "capture" }
func (c *captureExec) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	c.mu.Lock()
	c.calls++
	c.lastReq = req
	c.mu.Unlock()
	return sdk.DispatchResult{
		Executor:  "capture",
		AgentName: req.AgentName,
		Output:    "ok:" + req.AgentName,
	}, nil
}
func (c *captureExec) Health(context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "capture", Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}

type captureCardChannel struct {
	name  string
	mu    sync.Mutex
	cards []sdk.ApprovalCard
}

func (c *captureCardChannel) Name() string { return c.name }
func (c *captureCardChannel) Send(context.Context, string, string, map[string]string) error {
	return nil
}
func (c *captureCardChannel) Health(context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: c.name, Kind: string(sdk.PluginKindChannel), State: sdk.HealthHealthy}
}
func (c *captureCardChannel) SendApprovalCard(_ context.Context, _ string, card sdk.ApprovalCard) (string, error) {
	c.mu.Lock()
	c.cards = append(c.cards, card)
	c.mu.Unlock()
	return "card-1", nil
}
func (c *captureCardChannel) UpdateCallbackCard(context.Context, string, sdk.ActionOutcome, string) error {
	return nil
}

type staticClassifier struct {
	verdict intake.IntentClassification
}

func (s staticClassifier) Enabled() bool      { return true }
func (s staticClassifier) Threshold() float64 { return 0.75 }
func (s staticClassifier) Classify(context.Context, string, bool) intake.IntentClassification {
	return s.verdict
}

func TestSoloModeRunsCleanlyWithoutRDPolicy(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	rawPreset, err := os.ReadFile(filepath.Join("..", "..", "presets", "solo", "config.yaml"))
	if err != nil {
		t.Fatalf("read solo preset: %v", err)
	}
	// Configure an L3 test executor while keeping preset: solo and zero ops_policy.
	cfgText := strings.ReplaceAll(string(rawPreset), "type: echo", "type: capture")
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}

	exec := &captureExec{}
	reg := sdk.NewRegistry()
	if err := reg.RegisterExecutor(exec); err != nil {
		t.Fatal(err)
	}

	rt, err := Bootstrap(ctx, Options{
		WorkspaceDir: ws,
		SkipLogger:   true,
		Registry:     reg,
	})
	if err != nil {
		t.Fatalf("Bootstrap solo failed: %v", err)
	}
	defer func() { _ = rt.Close() }()

	if len(rt.Host.DispatchPolicies()) != 0 {
		t.Fatalf("expected 0 DispatchPolicies in solo mode, got %+v", rt.Host.DispatchPolicies())
	}
	if len(rt.Host.ApprovalHandlers()) != 0 {
		t.Fatalf("expected 0 ApprovalHandlers in solo mode, got %+v", rt.Host.ApprovalHandlers())
	}

	eng := rt.NewEngine()
	// Phrases that would trigger R&D code_fix downgrade or ops_env block in rd-team pass straight
	// through in solo mode without R&D hardcoding.
	res1, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "solo-ev-1",
		Channel:  "feishu",
		ActorID:  "user-1",
		ThreadID: "oc_solo_1",
		Kind:     "message",
		Text:     "/ask please fix the code and open a PR, also deploy to prod",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || res1.Status != "ok" {
		t.Fatalf("expected solo mode to dispatch cleanly without R&D policy blocks, got res=%+v err=%v", res1, err)
	}
	if res1.Route.PolicyDowngraded || res1.Route.ReadOnly || res1.Route.StopBoundary != "" {
		t.Fatalf("expected zero R&D route mutations in solo mode, got %+v", res1.Route)
	}

	// Standard draft_reply approval works cleanly without rdpolicy, while R&D-only convert_draft_to_task is absent.
	apr, err := eng.RequestApproval(ctx, store.ApprovalKindDraftReply, "assistant", "Draft test", kernel.ApprovalPayload{
		DraftReply: "hello",
	}, "cli", "t-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, convErr := eng.HandleAction(kernel.WithTrustedControlPlane(ctx), sdk.ActionEvent{
		ApprovalID: apr.ID,
		Action:     rdpolicy.ActionConvertDraftToTask,
		ActorID:    "cli-operator",
		Channel:    "cli",
		Metadata:   map[string]string{guard.MetaTrustedControlPlane: "true"},
	}); !errors.Is(convErr, errcode.ErrParamInvalid) {
		t.Fatalf("expected R&D convert_draft_to_task rejected when rdpolicy is unmounted, got %v", convErr)
	}
}

func TestRDTeamModeWiresRDPolicyAndEnforcesAllGuards(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfgYAML := `version: "1"
preset: team
workspace:
  name: rd-team-test
  task_id_prefix: RD
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
identity:
  display_name: RD-XTwin
  reply_prefix: "[RD-XTwin]"
gate:
  mode: AUTO
  owner_ids:
    - ou_owner
  owner_dm_thread_id: dm_owner
  allowed_ops_envs:
    - dev
    - test
    - uat
ops_policy:
  enabled: true
  prod_env_keywords:
    - prod
    - production
    - prd
    - 生产
    - 生产环境
    - 线上
    - 线上环境
  decision_options:
    - "[放行建单排障]"
    - "[忽略]"
roles:
  default: triage
  coordinator: pm
agents:
  triage:
    route_prefix: /triage
  pm:
    route_prefix: /pm
  dev-bot:
    route_prefix: /dev
    code_fix_allowlist:
      - ou_allowed
  ops-bot:
    route_prefix: /ops
executor:
  type: capture
  render_mode: markdown
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	exec := &captureExec{}
	ch := &captureCardChannel{name: "feishu"}
	reg := sdk.NewRegistry()
	if err := reg.RegisterExecutor(exec); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterChannel(ch); err != nil {
		t.Fatal(err)
	}

	rt, err := Bootstrap(ctx, Options{
		WorkspaceDir: ws,
		SkipLogger:   true,
		Registry:     reg,
	})
	if err != nil {
		t.Fatalf("Bootstrap rd-team failed: %v", err)
	}
	defer func() { _ = rt.Close() }()

	if len(rt.Host.DispatchPolicies()) != 1 || rt.Host.DispatchPolicies()[0].Name() != rdpolicy.PolicyName {
		t.Fatalf("expected rdpolicy DispatchPolicy mounted, got %+v", rt.Host.DispatchPolicies())
	}
	if len(rt.Host.ApprovalHandlers()) != 1 || rt.Host.ApprovalHandlers()[0].Name() != rdpolicy.HandlerName {
		t.Fatalf("expected rdpolicy ApprovalHandler mounted, got %+v", rt.Host.ApprovalHandlers())
	}

	eng := rt.NewEngine()
	if _, err := rt.Store.SetRadarMode(ctx, store.RadarModeAutoLowRisk, "ou_owner"); err != nil {
		t.Fatal(err)
	}

	// 1. code_fix downgrade for unauthorized group actor, draft_mr for allowlisted actor.
	unauthRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "rd-ev-cf-unauth",
		Channel:  "feishu",
		ActorID:  "ou_stranger",
		ThreadID: "oc_dev_1",
		Kind:     "message",
		Text:     "/dev 请修改代码并提个 MR 修复超时问题",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || !unauthRes.Route.PolicyDowngraded || !unauthRes.Route.ReadOnly || unauthRes.Route.Intent != guard.IntentTriage {
		t.Fatalf("expected unauthorized code_fix downgraded to read-only triage, got res=%+v err=%v", unauthRes, err)
	}
	allowRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "rd-ev-cf-allow",
		Channel:  "feishu",
		ActorID:  "ou_allowed",
		ThreadID: "oc_dev_1",
		Kind:     "message",
		Text:     "/dev fix timeout bug and open a PR",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || allowRes.Route.PolicyDowngraded || allowRes.Route.StopBoundary != guard.StopBoundaryDraftMR {
		t.Fatalf("expected allowlisted code_fix with draft_mr, got res=%+v err=%v", allowRes, err)
	}

	// 2. Prod env guard blocks localized and ASCII prod keywords, allows dev.
	if _, prodErr := eng.HandleEvent(ctx, sdk.Event{
		ID:       "rd-ev-prod-cn",
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "oc_ops_1",
		Kind:     "message",
		Text:     "/ops 发布 order-api 到生产环境",
	}); !errors.Is(prodErr, errcode.ErrGateBlocked) {
		t.Fatalf("expected configured prod keyword blocked, got %v", prodErr)
	}
	devRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "rd-ev-dev-ok",
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "oc_ops_1",
		Kind:     "message",
		Text:     "/ops deploy order-api --env dev",
	})
	if err != nil || devRes.Status != "ok" {
		t.Fatalf("expected dev ops deploy allowed, got res=%+v err=%v", devRes, err)
	}

	// 3. Decision gate renders configured R&D decision buttons and executes owner_decision_note on approval.
	eng.SetIntentClassifier(staticClassifier{
		verdict: intake.IntentClassification{
			Intent:         guard.IntentDecision,
			Confidence:     0.95,
			Reason:         "canary traffic bump needs owner sign-off",
			EvidenceStatus: intake.EvidenceSufficient,
		},
	})
	decRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "rd-ev-dec",
		Channel:  "feishu",
		ActorID:  "ou_stranger",
		ThreadID: "oc_ops_1",
		Kind:     "message",
		Text:     "can we bump canary traffic to 50%?",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || decRes.Approval == nil {
		t.Fatalf("expected decision approval created, got res=%+v err=%v", decRes, err)
	}
	ch.mu.Lock()
	if len(ch.cards) != 1 || len(ch.cards[0].Options) != 2 || ch.cards[0].Options[0] != rdpolicy.OptionDecisionDispatch {
		t.Fatalf("expected R&D decision options on DM card, got %+v", ch.cards)
	}
	ch.mu.Unlock()

	approveOut, err := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID:     decRes.Approval.ID,
		Action:         sdk.ApprovalActionApprove,
		ActorID:        "ou_owner",
		Channel:        "feishu",
		SelectedOption: rdpolicy.OptionDecisionDispatch,
		Metadata:       map[string]string{"owner_decision_note": "approved for 50% canary"},
	})
	if err != nil || approveOut.Status != store.ApprovalApproved {
		t.Fatalf("expected decision dispatch approval to succeed, got out=%+v err=%v", approveOut, err)
	}
	exec.mu.Lock()
	lastMeta := exec.lastReq.Metadata
	lastUntrusted := exec.lastReq.UntrustedContent
	exec.mu.Unlock()
	if lastMeta["owner_decision_note"] != "approved for 50% canary" || !strings.Contains(lastUntrusted, "approved for 50% canary") {
		t.Fatalf("expected owner_decision_note injected into downstream dispatch, got meta=%#v untrusted=%q", lastMeta, lastUntrusted)
	}
}
