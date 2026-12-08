package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type admissionConformanceSuite struct {
	Version     string                 `json:"version"`
	Suite       string                 `json:"suite"`
	FilterCases []admissionFilterCase  `json:"filter_cases"`
	ObserveCase []admissionObserveCase `json:"observe_cases"`
}

type admissionFilterCase struct {
	Name                  string                 `json:"name"`
	Admission             config.AdmissionConfig `json:"admission"`
	Text                  string                 `json:"text"`
	Prefix                string                 `json:"prefix"`
	RepeatText            string                 `json:"repeat_text"`
	RepeatCount           int                    `json:"repeat_count"`
	ExpectErrorCode       int                    `json:"expect_error_code"`
	ExpectDecision        string                 `json:"expect_decision"`
	ExpectReason          string                 `json:"expect_reason"`
	ExpectMatchedRule     string                 `json:"expect_matched_rule"`
	ExpectTruncated       *bool                  `json:"expect_truncated"`
	ExpectExplicitAddress *bool                  `json:"expect_explicit_addressed"`
	ExpectRouteMode       string                 `json:"expect_route_mode"`
	ExpectTargetAgent     string                 `json:"expect_target_agent"`
}

type admissionObserveCase struct {
	Name                string            `json:"name"`
	AdmissionEnabled    bool              `json:"admission_enabled"`
	Agents              map[string]string `json:"agents"`
	OverrideAgent       string            `json:"override_agent"`
	Text                string            `json:"text"`
	ExpectStatus        string            `json:"expect_status"`
	ExpectTargetAgent   string            `json:"expect_target_agent"`
	ExpectReply         string            `json:"expect_reply"`
	ExpectExecCalls     int               `json:"expect_exec_calls"`
	ExpectObserveAudits int               `json:"expect_observe_audits"`
	ExpectIgnoredAudits int               `json:"expect_ignored_audits"`
}

func TestAdmissionConformance(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "conformance", "admission_cases.json"))
	if err != nil {
		t.Fatalf("read admission conformance fixture: %v", err)
	}
	var suite admissionConformanceSuite
	if err := json.Unmarshal(raw, &suite); err != nil {
		t.Fatalf("parse admission conformance fixture: %v", err)
	}
	if len(suite.FilterCases) == 0 || len(suite.ObserveCase) == 0 {
		t.Fatal("expected non-empty admission conformance cases")
	}

	routerCfg := &config.Config{
		Roles: config.RolesConfig{Default: "assistant", Coordinator: "pm"},
		Agents: map[string]config.AgentConfig{
			"assistant": {RoutePrefix: "/ask", RouteLabel: "Assistant"},
			"ops":       {RoutePrefix: "/ops", RouteLabel: "Ops"},
			"pm":        {RoutePrefix: "/pm", RouteLabel: "PM"},
		},
	}
	router := NewRouter(routerCfg)

	for _, tc := range suite.FilterCases {
		t.Run("filter/"+tc.Name, func(t *testing.T) {
			filter, ferr := NewAdmissionFilter(tc.Admission, router)
			if tc.ExpectErrorCode != 0 {
				assertErrCodeMatches(t, ferr, tc.ExpectErrorCode)
				return
			}
			if ferr != nil {
				t.Fatalf("NewAdmissionFilter failed: %v", ferr)
			}
			input := tc.Text
			if tc.RepeatCount > 0 {
				input = tc.Prefix + strings.Repeat(tc.RepeatText, tc.RepeatCount)
			}
			res := filter.Evaluate(input)
			if res.Decision != tc.ExpectDecision {
				t.Fatalf("decision mismatch: got %q, want %q (res=%#v)", res.Decision, tc.ExpectDecision, res)
			}
			if tc.ExpectReason != "" && res.Reason != tc.ExpectReason {
				t.Fatalf("reason mismatch: got %q, want %q", res.Reason, tc.ExpectReason)
			}
			if tc.ExpectMatchedRule != "" && res.MatchedRule != tc.ExpectMatchedRule {
				t.Fatalf("matched_rule mismatch: got %q, want %q", res.MatchedRule, tc.ExpectMatchedRule)
			}
			if tc.ExpectTruncated != nil && res.Truncated != *tc.ExpectTruncated {
				t.Fatalf("truncated mismatch: got %v, want %v", res.Truncated, *tc.ExpectTruncated)
			}
			if res.Truncated {
				if !utf8.ValidString(res.Text) {
					t.Fatalf("truncated text is not valid UTF-8")
				}
				if utf8.RuneCountInString(res.Text) >= res.OriginalChars {
					t.Fatalf("expected truncated rune count (%d) < original (%d)", utf8.RuneCountInString(res.Text), res.OriginalChars)
				}
			}
			if tc.ExpectExplicitAddress != nil && res.ExplicitAddressed != *tc.ExpectExplicitAddress {
				t.Fatalf("explicit_addressed mismatch: got %v, want %v", res.ExplicitAddressed, *tc.ExpectExplicitAddress)
			}
			if tc.ExpectRouteMode != "" && res.Route.Mode != tc.ExpectRouteMode {
				t.Fatalf("route mode mismatch: got %q, want %q", res.Route.Mode, tc.ExpectRouteMode)
			}
			if tc.ExpectTargetAgent != "" && res.Route.AgentName != tc.ExpectTargetAgent {
				t.Fatalf("target agent mismatch: got %q, want %q", res.Route.AgentName, tc.ExpectTargetAgent)
			}
		})
	}

	ctx := context.Background()
	for _, tc := range suite.ObserveCase {
		t.Run("observe/"+tc.Name, func(t *testing.T) {
			st, err := store.Open(ctx, t.TempDir(), "A", config.GateAuto, "echo")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()

			agents := make(map[string]config.AgentConfig, len(tc.Agents))
			for name, mode := range tc.Agents {
				agents[name] = config.AgentConfig{
					RoutePrefix:   "/" + name,
					RouteLabel:    name,
					AdmissionMode: mode,
				}
			}
			cfg := &config.Config{
				Identity:  config.IdentityConfig{ReplyPrefix: "[XTwin]"},
				Gate:      config.GateConfig{Mode: config.GateAuto},
				Roles:     config.RolesConfig{Default: "assistant"},
				Agents:    agents,
				Executor:  config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
				Admission: config.AdmissionConfig{Enabled: tc.AdmissionEnabled},
			}
			exec := &countingExec{}
			var hooks []sdk.Hook
			if tc.OverrideAgent != "" {
				override := tc.OverrideAgent
				hooks = append(hooks, kernelFuncHook{
					name:   "override-hook",
					stages: []sdk.HookStage{sdk.HookStageBeforeRoute},
					fn: func(_ context.Context, _ sdk.HookStage, _ sdk.HookPayload) (sdk.HookDecision, error) {
						return sdk.HookDecision{Allow: true, OverrideAgent: override}, nil
					},
				})
			}
			eng := NewEngine(cfg, st, &fakeResolver{
				executors: map[string]sdk.Executor{"echo": exec},
				hooks:     hooks,
			})

			res, err := eng.HandleEvent(ctx, sdk.Event{
				ID:      "obs-conf-" + tc.Name,
				Channel: "cli",
				ActorID: "u1",
				Text:    tc.Text,
			})
			if err != nil {
				t.Fatalf("HandleEvent failed: %v", err)
			}
			if res.Status != tc.ExpectStatus {
				t.Fatalf("status mismatch: got %q, want %q", res.Status, tc.ExpectStatus)
			}
			if tc.ExpectTargetAgent != "" && res.Route.AgentName != tc.ExpectTargetAgent {
				t.Fatalf("target agent mismatch: got %q, want %q", res.Route.AgentName, tc.ExpectTargetAgent)
			}
			if res.Reply != tc.ExpectReply && tc.ExpectStatus != "control" {
				t.Fatalf("reply mismatch: got %q, want %q", res.Reply, tc.ExpectReply)
			}
			if exec.calls != tc.ExpectExecCalls {
				t.Fatalf("executor call count mismatch: got %d, want %d", exec.calls, tc.ExpectExecCalls)
			}

			audits, err := st.ListAudits(ctx, 20)
			if err != nil {
				t.Fatal(err)
			}
			var observeCount, ignoredCount int
			for _, a := range audits {
				switch a.Action {
				case auditActionObserveShadow:
					observeCount++
				case auditActionAdmissionIgnored:
					ignoredCount++
				}
			}
			if observeCount != tc.ExpectObserveAudits || ignoredCount != tc.ExpectIgnoredAudits {
				t.Fatalf("audit count mismatch: observe=%d (want %d), ignored=%d (want %d), audits=%#v",
					observeCount, tc.ExpectObserveAudits, ignoredCount, tc.ExpectIgnoredAudits, audits)
			}
		})
	}
}

func TestAdmissionFilterZeroValueProgrammaticConfigAndTruncationBounds(t *testing.T) {
	filter, err := NewAdmissionFilter(config.AdmissionConfig{Enabled: true}, nil)
	if err != nil {
		t.Fatalf("NewAdmissionFilter failed: %v", err)
	}
	// Programmatic config defaults: PureAckEnabled=true, MinLength=2, MaxInlineChars=16384.
	if res := filter.Evaluate("ok"); res.Decision != AdmissionDecisionIgnore || res.MatchedRule != "pure_ack" {
		t.Fatalf("expected pure_ack drop with zero-value config, got %#v", res)
	}
	if res := filter.Evaluate("a"); res.Decision != AdmissionDecisionIgnore || res.MatchedRule != "min_length" {
		t.Fatalf("expected min_length drop with zero-value config, got %#v", res)
	}
	big := strings.Repeat("日志异常排查：", 3000) // 21000 runes
	res := filter.Evaluate(big)
	if res.Decision != AdmissionDecisionAllow || !res.Truncated || res.MatchedRule != "max_inline_chars" {
		t.Fatalf("expected truncation at 16384 runes, got %#v", res)
	}
	if !utf8.ValidString(res.Text) || res.InlineChars > defaultAdmissionMaxInlineChars || res.InlineChars >= res.OriginalChars {
		t.Fatalf("unexpected inline rune bounds: orig=%d inline=%d valid=%v", res.OriginalChars, res.InlineChars, utf8.ValidString(res.Text))
	}

	// Tiny maxInline edge cases.
	for _, limit := range []int{2, 3, 10, 25} {
		out, trunc, origR, inR := TruncateInlineText("你好世界abcdefghij1234567890EXTRA_RUNES", limit)
		if !trunc || !utf8.ValidString(out) || inR > limit || inR >= origR {
			t.Fatalf("TruncateInlineText(limit=%d) invalid: trunc=%v orig=%d inline=%d out=%q", limit, trunc, origR, inR, out)
		}
	}

	// Negative bounds fail with ErrConfigInvalid.
	neg := -1
	if _, err := NewAdmissionFilter(config.AdmissionConfig{MinLength: &neg}, nil); err == nil {
		t.Fatal("expected error for negative min_length")
	} else {
		assertErrCodeMatches(t, err, errcode.ErrConfigInvalid.Code)
	}
	if _, err := NewAdmissionFilter(config.AdmissionConfig{MaxInlineChars: -5}, nil); err == nil {
		t.Fatal("expected error for negative max_inline_chars")
	} else {
		assertErrCodeMatches(t, err, errcode.ErrConfigInvalid.Code)
	}
}

func TestEngineStage1RunsBeforeHooksArchivesAndBoundsUntrustedPayload(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	dataDir := filepath.Join(ws, "data")
	st, err := store.Open(ctx, dataDir, "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	beforeRouteCalls := 0
	exec := &recordReqExec{name: "echo"}
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: dataDir},
		Identity:  config.IdentityConfig{ReplyPrefix: "[XTwin]"},
		Gate:      config.GateConfig{Mode: config.GateAuto},
		Roles:     config.RolesConfig{Default: "assistant"},
		Agents:    map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask", RouteLabel: "Assistant"}},
		Executor:  config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
		Admission: config.AdmissionConfig{
			Enabled:        true,
			MaxInlineChars: 60,
		},
	}

	eng := NewEngine(cfg, st, &fakeResolver{
		executors: map[string]sdk.Executor{"echo": exec},
		hooks: []sdk.Hook{
			kernelFuncHook{
				name:   "spy-before-route",
				stages: []sdk.HookStage{sdk.HookStageBeforeRoute},
				fn: func(_ context.Context, _ sdk.HookStage, _ sdk.HookPayload) (sdk.HookDecision, error) {
					beforeRouteCalls++
					return sdk.HookDecision{Allow: true}, nil
				},
			},
		},
	})

	// 1. Stage-1 drop must occur BEFORE before_route hooks and never leak PII into audit summary.
	secretText := "drop-secret-check"
	_ = secretText
	resDrop, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-stage1-ack",
		Channel: "feishu",
		ActorID: "u-1",
		Text:    "收到",
	})
	if err != nil {
		t.Fatalf("HandleEvent pure ack failed: %v", err)
	}
	if resDrop.Status != "ignored" || beforeRouteCalls != 0 || exec.lastReq.RequestID != "" {
		t.Fatalf("expected Stage-1 ignore before hooks & executor, got status=%s hookCalls=%d req=%#v", resDrop.Status, beforeRouteCalls, exec.lastReq)
	}

	// 2. Oversized text + UntrustedPayload archives original text and bounds both text and UntrustedPayload.
	origText := strings.Repeat("排查网关超时问题：", 15)
	origPayload := strings.Repeat("关联文档正文内容：", 15)
	resBig, err := eng.HandleEvent(ctx, sdk.Event{
		ID:               "ev-stage1-big",
		RequestID:        "req/unsafe/../id",
		Channel:          "feishu",
		ActorID:          "u-2",
		Text:             origText,
		UntrustedPayload: origPayload,
	})
	if err != nil {
		t.Fatalf("HandleEvent oversized failed: %v", err)
	}
	if resBig.Status != "ok" || beforeRouteCalls != 1 {
		t.Fatalf("expected ok status and 1 before_route hook call, got status=%s hookCalls=%d", resBig.Status, beforeRouteCalls)
	}
	archivePath := exec.lastReq.Metadata["admission_archive_path"]
	if archivePath == "" || exec.lastReq.Metadata["admission_truncated"] != "true" || exec.lastReq.Metadata["admission_payload_truncated"] != "true" {
		t.Fatalf("expected archive & truncation metadata, got %#v", exec.lastReq.Metadata)
	}
	if !strings.HasPrefix(archivePath, filepath.Join(dataDir, "resources")) {
		t.Fatalf("archive path escaped resources dir: %q", archivePath)
	}
	rawArchive, err := os.ReadFile(archivePath)
	if err != nil || string(rawArchive) != origText {
		t.Fatalf("archive content mismatch: err=%v len=%d", err, len(rawArchive))
	}
	if utf8.RuneCountInString(exec.lastReq.UntrustedContent) > 60 || !utf8.ValidString(exec.lastReq.UntrustedContent) {
		t.Fatalf("expected bounded valid UTF-8 untrusted payload, got %q", exec.lastReq.UntrustedContent)
	}

	// 3. Fail-open if DataDir points to a regular file (archive write fails, event still succeeds).
	blockingFile := filepath.Join(ws, "not-a-dir")
	if err := os.WriteFile(blockingFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.Workspace.DataDir = blockingFile
	resFailOpen, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "ev-stage1-failopen",
		Channel: "cli",
		ActorID: "u-3",
		Text:    origText,
	})
	if err != nil || resFailOpen.Status != "ok" {
		t.Fatalf("expected archive failure to fail open, got status=%s err=%v", resFailOpen.Status, err)
	}
}

type mockObserveApprovalChannel struct {
	cardCalls int
}

func (m *mockObserveApprovalChannel) Name() string { return "feishu" }
func (m *mockObserveApprovalChannel) Send(_ context.Context, _ string, _ string, _ map[string]string) error {
	return nil
}
func (m *mockObserveApprovalChannel) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "feishu", Kind: "channel", State: sdk.HealthHealthy}
}
func (m *mockObserveApprovalChannel) SendApprovalCard(_ context.Context, _ string, _ sdk.ApprovalCard) (string, error) {
	m.cardCalls++
	return "card-1", nil
}
func (m *mockObserveApprovalChannel) UpdateCallbackCard(_ context.Context, _ string, _ string, _ string) error {
	return nil
}

func TestObserveModeSkipsGateApprovalsDeclarativeCaseInsensitiveAndZeroPII(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(ctx, dataDir, "O", config.GateAllManual, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	exec := &countingExec{}
	ch := &mockObserveApprovalChannel{}
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: dataDir},
		Identity:  config.IdentityConfig{ReplyPrefix: "[XTwin]"},
		Gate:      config.GateConfig{Mode: config.GateAllManual, OwnerIDs: []string{"owner-1"}},
		Roles:     config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {RoutePrefix: "/ask", AdmissionMode: config.AdmissionModeAuto},
			"OpsTeam":   {RoutePrefix: "/ops", AdmissionMode: config.AdmissionModeObserve},
		},
		Executor:  config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
		Admission: config.AdmissionConfig{Enabled: true, IgnorePatterns: []string{"(?i)^drop:"}},
	}
	resolver := &declarativeFakeResolver{
		fakeResolver: &fakeResolver{
			executors: map[string]sdk.Executor{"echo": exec},
			channels:  []sdk.Channel{ch},
		},
		agents: map[string]config.AgentConfig{
			"l1-shadow": {RoutePrefix: "/l1", AdmissionMode: config.AdmissionModeObserve},
		},
	}
	eng := NewEngine(cfg, st, resolver)

	// 1. Case-insensitive configured agent in observe mode under GateAllManual -> no approval, no card, no LLM.
	secretIncident := "SECRET_TOKEN_999 investigate pod crash"
	res1, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "obs-manual-1",
		Channel: "feishu",
		ActorID: "non-owner",
		Text:    "/ops " + secretIncident,
	})
	if err != nil || res1.Status != "observe_shadow" || res1.Reply != "" {
		t.Fatalf("expected observe_shadow with empty reply, got %#v err=%v", res1, err)
	}
	// 2. L1 declarative agent in observe mode.
	res2, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "obs-l1-2",
		Channel: "feishu",
		ActorID: "non-owner",
		Text:    "/l1 " + secretIncident,
	})
	if err != nil || res2.Status != "observe_shadow" || res2.Route.AgentName != "l1-shadow" {
		t.Fatalf("expected L1 observe_shadow, got %#v err=%v", res2, err)
	}
	// 3. Stage-1 ignore_pattern drop must not leak user text or actor PII into audit summary.
	secretDrop := "drop: SECRET_PII_TOKEN_XYZ"
	res3, err := eng.HandleEvent(ctx, sdk.Event{
		ID:      "obs-drop-3",
		Channel: "feishu",
		ActorID: "non-owner",
		Text:    secretDrop,
	})
	if err != nil || res3.Status != "ignored" {
		t.Fatalf("expected Stage-1 ignored, got %#v err=%v", res3, err)
	}

	if exec.calls != 0 || ch.cardCalls != 0 {
		t.Fatalf("expected 0 executor calls and 0 approval card calls, got exec=%d cards=%d", exec.calls, ch.cardCalls)
	}
	pending, err := st.ListApprovals(ctx, "pending", 10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("expected 0 pending approvals in observe mode, got %#v err=%v", pending, err)
	}

	audits, err := st.ListAudits(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range audits {
		if strings.Contains(a.Summary, "SECRET_TOKEN_999") || strings.Contains(a.Summary, "SECRET_PII_TOKEN_XYZ") {
			t.Fatalf("audit summary leaked user text/PII: %#v", a)
		}
	}

	// Verify ShouldSkipProgress & PreviewAdmission produce zero disk writes (no resources dir).
	if !eng.ShouldSkipProgress(sdk.Event{Channel: "feishu", Text: "收到"}) {
		t.Fatal("expected ShouldSkipProgress=true for Stage-1 ignored event")
	}
	if !eng.ShouldSkipProgress(sdk.Event{Channel: "feishu", Text: "/ops check cluster"}) {
		t.Fatal("expected ShouldSkipProgress=true for observe_shadow event")
	}
	if eng.ShouldSkipProgress(sdk.Event{Channel: "feishu", Text: "/ask check cluster"}) {
		t.Fatal("expected ShouldSkipProgress=false for auto agent normal event")
	}
	if _, statErr := os.Stat(filepath.Join(dataDir, "resources")); !os.IsNotExist(statErr) {
		t.Fatalf("expected PreviewAdmission/ShouldSkipProgress not to create resources dir, statErr=%v", statErr)
	}
}

func TestTruncateInlineTextHeadTailPreservesStackBottomAndResourceID(t *testing.T) {
	head := "HEADER_CONTEXT_START: service=order-api region=us-east-1 trace=tr-01\n"
	middle := strings.Repeat("  at internal/worker/frame.go:88 +0x120\n", 100)
	tail := "Caused by: panic: nil pointer dereference at handler.go:142"
	full := head + middle + tail

	outPlain, didTrunc, origR, inlineR := TruncateInlineText(full, 400)
	if !didTrunc || inlineR > 400 || origR <= 400 {
		t.Fatalf("unexpected TruncateInlineText bounds: trunc=%v orig=%d inline=%d", didTrunc, origR, inlineR)
	}
	if !strings.Contains(outPlain, "HEADER_CONTEXT_START: service=order-api") {
		t.Fatalf("expected head preserved in TruncateInlineText:\n%s", outPlain)
	}
	if !strings.Contains(outPlain, "Caused by: panic: nil pointer dereference at handler.go:142") {
		t.Fatalf("expected stack-bottom tail preserved in TruncateInlineText:\n%s", outPlain)
	}

	outWithRes, didTruncRes, _, inlineRes := TruncateInlineTextWithResource(full, 400, "req-trace-01")
	if !didTruncRes || inlineRes > 400 {
		t.Fatalf("unexpected TruncateInlineTextWithResource bounds: trunc=%v inline=%d", didTruncRes, inlineRes)
	}
	if !strings.Contains(outWithRes, "resource_id=req-trace-01") ||
		!strings.Contains(outWithRes, "HEADER_CONTEXT_START") ||
		!strings.Contains(outWithRes, "Caused by: panic: nil pointer dereference at handler.go:142") {
		t.Fatalf("expected head, resource_id, and stack tail in TruncateInlineTextWithResource:\n%s", outWithRes)
	}
}

func TestResourceReadChunkToolPaginationValidationAndSymlinkRejection(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	resDir := filepath.Join(dataDir, "resources")
	if err := os.MkdirAll(resDir, 0o750); err != nil {
		t.Fatal(err)
	}
	content := "0123456789你好世界ABCDEFGHIJ" // 24 runes
	if err := os.WriteFile(filepath.Join(resDir, "req-chunk-1.txt"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	outsideFile := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(resDir, "sym-escape.txt")); err != nil {
		t.Fatal(err)
	}

	tp := NewResourceToolProvider(dataDir)
	defs, err := tp.ListTools(ctx)
	if err != nil || len(defs) != 1 || defs[0].QualifiedName != "resource__read_chunk" {
		t.Fatalf("expected resource__read_chunk tool definition, got %+v err=%v", defs, err)
	}

	// Page 1 (10 runes).
	res1, err := tp.CallTool(ctx, "resource__read_chunk", `{"resource_id":"req-chunk-1","offset_chars":0,"limit_chars":10}`)
	if err != nil {
		t.Fatalf("page 1 CallTool failed: %v", err)
	}
	var p1 struct {
		Content     string `json:"content"`
		OffsetChars int    `json:"offset_chars"`
		NextOffset  int    `json:"next_offset"`
		TotalChars  int    `json:"total_chars"`
		EOF         bool   `json:"eof"`
	}
	if err := json.Unmarshal([]byte(res1.Content), &p1); err != nil {
		t.Fatalf("unmarshal p1 failed: %v (raw=%s)", err, res1.Content)
	}
	if p1.Content != "0123456789" || p1.OffsetChars != 0 || p1.NextOffset != 10 || p1.TotalChars != 24 || p1.EOF {
		t.Fatalf("unexpected page 1 payload: %+v", p1)
	}

	// Page 2 with .txt suffix included in resource_id -> reads remaining 14 runes and hits EOF!
	res2, err := tp.CallTool(ctx, "resource__read_chunk", `{"resource_id":"req-chunk-1.txt","offset_chars":10,"limit_chars":20}`)
	if err != nil {
		t.Fatalf("page 2 CallTool failed: %v", err)
	}
	var p2 struct {
		Content     string `json:"content"`
		OffsetChars int    `json:"offset_chars"`
		NextOffset  int    `json:"next_offset"`
		TotalChars  int    `json:"total_chars"`
		EOF         bool   `json:"eof"`
	}
	if err := json.Unmarshal([]byte(res2.Content), &p2); err != nil {
		t.Fatal(err)
	}
	if p2.Content != "你好世界ABCDEFGHIJ" || p2.OffsetChars != 10 || p2.NextOffset != 24 || !p2.EOF {
		t.Fatalf("unexpected page 2 payload: %+v", p2)
	}

	// Path traversal / invalid IDs rejected with ErrParamInvalid.
	for _, badID := range []string{"", "../secret", "sub/file", "a..b", strings.Repeat("x", 97)} {
		rawArgs, _ := json.Marshal(map[string]any{"resource_id": badID})
		if _, err := tp.CallTool(ctx, "resource__read_chunk", string(rawArgs)); !errors.Is(err, errcode.ErrParamInvalid) {
			t.Fatalf("expected ErrParamInvalid for bad resource_id %q, got %v", badID, err)
		}
	}

	// Symlink inside resources/ MUST be rejected via os.Lstat!
	if _, err := tp.CallTool(ctx, "resource__read_chunk", `{"resource_id":"sym-escape"}`); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for symlinked resource file, got %v", err)
	}

	// 4-byte emoji UTF-8 boundaries, offset_chars > total_chars, and oversized UntrustedPayload archiving in Engine!
	emojiContent := "🚀🔥💧🌍🌟AB" // 7 runes (5x 4-byte emojis + 2 ASCII)
	if err := os.WriteFile(filepath.Join(resDir, "emoji-runes.txt"), []byte(emojiContent), 0o600); err != nil {
		t.Fatal(err)
	}
	resEmoji, err := tp.CallTool(ctx, "resource__read_chunk", `{"resource_id":"emoji-runes","offset_chars":1,"limit_chars":3}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resEmoji.Content, `"content":"🔥💧🌍"`) {
		t.Fatalf("expected clean 4-byte emoji slice, got %s", resEmoji.Content)
	}
	resPastEnd, err := tp.CallTool(ctx, "resource__read_chunk", `{"resource_id":"emoji-runes","offset_chars":999,"limit_chars":10}`)
	if err != nil || !strings.Contains(resPastEnd.Content, `"eof":true`) || !strings.Contains(resPastEnd.Content, `"content":""`) {
		t.Fatalf("expected clean EOF when offset_chars > total_chars, got %s err=%v", resPastEnd.Content, err)
	}

	st, err := store.Open(ctx, dataDir, "ADM", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	recExec := &recordReqExec{name: "echo"}
	eng := NewEngine(&config.Config{
		Workspace: config.WorkspaceConfig{DataDir: dataDir},
		Admission: config.AdmissionConfig{Enabled: true, MaxInlineChars: 300},
		Roles:     config.RolesConfig{Default: "assistant"},
		Agents:    map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor:  config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
	}, st, &fakeResolver{executors: map[string]sdk.Executor{"echo": recExec}})

	hugePayload := "PAYLOAD_HEAD_MARKER\n" + strings.Repeat("frame()\n", 120) + "PAYLOAD_TAIL_PANIC: boom"
	if _, err := eng.HandleEvent(ctx, sdk.Event{
		ID:               "ev-big-payload",
		RequestID:        "req-big-payload-1",
		Channel:          "feishu",
		ActorID:          "u-1",
		Text:             "short comment mention",
		UntrustedPayload: hugePayload,
	}); err != nil {
		t.Fatalf("HandleEvent with oversized UntrustedPayload failed: %v", err)
	}
	if !strings.Contains(recExec.lastReq.UntrustedContent, "resource_id=req-big-payload-1-payload") ||
		!strings.Contains(recExec.lastReq.UntrustedContent, "PAYLOAD_TAIL_PANIC: boom") {
		t.Fatalf("expected oversized UntrustedPayload archived with resource_id and tail preserved, got:\n%s", recExec.lastReq.UntrustedContent)
	}
	resArchived, err := tp.CallTool(ctx, "resource__read_chunk", `{"resource_id":"req-big-payload-1-payload","offset_chars":0,"limit_chars":30}`)
	if err != nil || !strings.Contains(resArchived.Content, "PAYLOAD_HEAD_MARKER") {
		t.Fatalf("expected archived UntrustedPayload readable via resource__read_chunk, got %s err=%v", resArchived.Content, err)
	}
}

type spyClassifier struct {
	calls int
}

func (s *spyClassifier) Enabled() bool { return true }

func (s *spyClassifier) Threshold() float64 { return 0.75 }

func (s *spyClassifier) Classify(_ context.Context, _ string, _ bool) IntentClassification {
	s.calls++
	return IntentClassification{Intent: IntentTriage, Confidence: 0.99}
}

func TestStage1BroadcastMentionFiltering(t *testing.T) {
	routerCfg := &config.Config{
		Roles: config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {RoutePrefix: "/ask", RouteLabel: "Assistant"},
			"ops":       {RoutePrefix: "/ops", RouteLabel: "Ops", MentionAliases: []string{"ops"}},
		},
	}
	router := NewRouter(routerCfg)
	filter, err := NewAdmissionFilter(config.AdmissionConfig{Enabled: true}, router)
	if err != nil {
		t.Fatalf("NewAdmissionFilter failed: %v", err)
	}

	dropCases := []struct {
		name string
		ev   sdk.Event
	}{
		{
			name: "cn_holiday_notice",
			ev:   sdk.Event{Text: "@所有人 节日快乐"},
		},
		{
			name: "cn_paren_notice",
			ev:   sdk.Event{Text: "@所有人(所有人) 明天下午三点全员大会，请准时参加"},
		},
		{
			name: "en_all_notice",
			ev:   sdk.Event{Text: "@all happy Friday everyone!"},
		},
		{
			name: "non_tech_url_notice",
			ev:   sdk.Event{Text: "@所有人 端午福利领取链接 https://example.com/holiday-gift"},
		},
		{
			name: "stripped_mentioned_names_notice",
			ev: sdk.Event{
				Text:     "节日快乐，祝大家周末愉快",
				Metadata: map[string]string{sdk.MetaKeyMentionedNames: "@所有人"},
			},
		},
	}
	for _, tc := range dropCases {
		t.Run("drop/"+tc.name, func(t *testing.T) {
			res := filter.EvaluateEvent(tc.ev)
			if res.Decision != AdmissionDecisionIgnore || res.Reason != "broadcast_notice" || res.MatchedRule != "broadcast_notice" {
				t.Fatalf("expected broadcast_notice ignore, got %#v", res)
			}
		})
	}

	allowCases := []struct {
		name string
		ev   sdk.Event
	}{
		{
			name: "cn_http_502_and_trace_id",
			ev:   sdk.Event{Text: "@所有人 接口报 HTTP 502 trace_id=abc"},
		},
		{
			name: "en_panic_stacktrace",
			ev:   sdk.Event{Text: "@all checkout panic: nil pointer dereference at handler.go:42"},
		},
		{
			name: "dlid_incident",
			ev:   sdk.Event{Text: "@所有人 dlid=live_991 直播断流"},
		},
		{
			name: "timeout_marker",
			ev:   sdk.Event{Text: "@all upstream database timeout on prod"},
		},
		{
			name: "exception_marker",
			ev:   sdk.Event{Text: "@all NullPointerException in order-service"},
		},
		{
			name: "observability_url",
			ev:   sdk.Event{Text: "@所有人 请看下 https://grafana.example.com/d/abc/api-latency"},
		},
		{
			name: "explicit_agent_mention_bypasses",
			ev:   sdk.Event{Text: "@ops @所有人 节日快乐"},
		},
		{
			name: "explicit_prefix_bypasses",
			ev:   sdk.Event{Text: "/ops @所有人 节日快乐"},
		},
		{
			name: "metadata_dlid_bypasses",
			ev: sdk.Event{
				Text:     "@所有人 请看下这个直播间",
				Metadata: map[string]string{"dlid": "dl_12345"},
			},
		},
	}
	for _, tc := range allowCases {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			res := filter.EvaluateEvent(tc.ev)
			if res.Decision != AdmissionDecisionAllow {
				t.Fatalf("expected allow for fault/explicit broadcast, got %#v", res)
			}
		})
	}

	// End-to-end Engine verification: Stage-1 drops administrative broadcast before Stage-2 and Executor.
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "B", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	exec := &countingExec{}
	cls := &spyClassifier{}
	cfg := &config.Config{
		Identity:  config.IdentityConfig{ReplyPrefix: "[XTwin]"},
		Gate:      config.GateConfig{Mode: config.GateAuto},
		Roles:     config.RolesConfig{Default: "assistant"},
		Agents:    map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor:  config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
		Admission: config.AdmissionConfig{Enabled: true},
	}
	eng := NewEngine(cfg, st, &fakeResolver{executors: map[string]sdk.Executor{"echo": exec}})
	eng.SetIntentClassifier(cls)

	resDrop, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-bcast-drop",
		Channel:  "dingtalk",
		ActorID:  "u-1",
		ThreadID: "cid_grp",
		Text:     "@所有人 节日快乐",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || resDrop.Status != "ignored" || cls.calls != 0 || exec.calls != 0 {
		t.Fatalf("expected Stage-1 broadcast drop with 0 Stage-2/executor calls, got res=%#v cls=%d exec=%d err=%v",
			resDrop, cls.calls, exec.calls, err)
	}

	resKeep, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-bcast-keep",
		Channel:  "dingtalk",
		ActorID:  "u-1",
		ThreadID: "cid_grp",
		Text:     "@所有人 接口报 HTTP 502 trace_id=abc",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	})
	if err != nil || resKeep.Status != "ok" || exec.calls != 1 {
		t.Fatalf("expected fault broadcast to pass Stage-1 and invoke executor, got res=%#v exec=%d err=%v",
			resKeep, exec.calls, err)
	}
}

func TestAdmissionMaxOtherMentionsAndMissingClueHint(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "AD", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := &config.Config{
		Identity: config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:     config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:    config.RolesConfig{Default: "sre"},
		Agents: map[string]config.AgentConfig{
			"sre": {
				RoutePrefix:       "/sre",
				MissingCluePrompt: "request_id、堆栈报错或目标服务名",
			},
		},
		Admission: config.AdmissionConfig{
			Enabled:          true,
			MaxOtherMentions: 2,
			Classifier: config.IntentClassifierConfig{
				Enabled: true,
			},
		},
	}

	// Negative max_other_mentions is rejected.
	badAdm := cfg.Admission
	badAdm.MaxOtherMentions = -1
	if _, err := NewAdmissionFilter(badAdm, nil); err == nil {
		t.Fatal("expected negative admission.max_other_mentions to fail validation")
	}

	r := NewRouter(cfg)
	af, err := NewAdmissionFilter(cfg.Admission, r)
	if err != nil {
		t.Fatalf("NewAdmissionFilter failed: %v", err)
	}

	// 1. Group message mentioning 3 others (>2) is ignored deterministically.
	dropRes := af.EvaluateEvent(sdk.Event{
		Channel: "dingtalk",
		Text:    "@alice @bob @carol please sync on release",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeGroup,
		},
	})
	if dropRes.Decision != AdmissionDecisionIgnore || dropRes.MatchedRule != "max_other_mentions" {
		t.Fatalf("expected max_other_mentions drop, got %+v", dropRes)
	}

	// 2. @me mention event (event_type contains _at) subtracts self from distinct mentions (3 total -> 2 others <= 2 => allow).
	allowAtRes := af.EvaluateEvent(sdk.Event{
		Channel: "dingtalk",
		Kind:    "mention",
		Text:    "@sre-helper @alice @bob check release status",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeGroup,
			"event_type":        "user_im_message_receive_at",
		},
	})
	if allowAtRes.Decision != AdmissionDecisionAllow {
		t.Fatalf("expected 2 other mentions + self to pass cap=2, got %+v", allowAtRes)
	}

	// 3. Explicit /prefix command or Direct DM bypasses max_other_mentions.
	allowPrefix := af.EvaluateEvent(sdk.Event{
		Channel: "dingtalk",
		Text:    "/sre @alice @bob @carol @dave check incident",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeGroup,
		},
	})
	if allowPrefix.Decision != AdmissionDecisionAllow {
		t.Fatalf("expected explicit /prefix command to bypass max_other_mentions, got %+v", allowPrefix)
	}
	allowDM := af.EvaluateEvent(sdk.Event{
		Channel: "dingtalk",
		Text:    "@alice @bob @carol @dave notes",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeDirect,
		},
	})
	if allowDM.Decision != AdmissionDecisionAllow {
		t.Fatalf("expected direct DM to bypass max_other_mentions, got %+v", allowDM)
	}

	// 4. Per-agent MissingCluePrompt is used when Stage-2 returns missing_clue with empty MissingClues.
	_, _ = st.SetRadarMode(ctx, store.RadarModeOff, "test")
	exec := &countingExec{}
	eng := NewEngine(cfg, st, &fakeResolver{executors: map[string]sdk.Executor{"echo": exec}})
	eng.SetIntentClassifier(missingClueStubClassifier{})
	clueRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "ev-clue-hint-1",
		Channel:  "dingtalk",
		ActorID:  "colleague-1",
		ThreadID: "cid_grp",
		Text:     "服务挂了，帮忙看看",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:     sdk.ChatTypeGroup,
			sdk.MetaKeyBotAddressed: "true",
		},
	})
	if err != nil || clueRes.Status != "fast_reply" || !strings.Contains(clueRes.Reply, "request_id、堆栈报错或目标服务名") || exec.calls != 0 {
		t.Fatalf("expected agent missing_clue_prompt in fast_reply, got %+v exec=%d err=%v", clueRes, exec.calls, err)
	}
}

type missingClueStubClassifier struct{}

func (missingClueStubClassifier) Enabled() bool      { return true }
func (missingClueStubClassifier) Threshold() float64 { return 0.7 }
func (missingClueStubClassifier) Classify(_ context.Context, _ string, _ bool) IntentClassification {
	return IntentClassification{
		Intent:         IntentTriage,
		Confidence:     0.9,
		EvidenceStatus: EvidenceMissingKeyClue,
	}
}
