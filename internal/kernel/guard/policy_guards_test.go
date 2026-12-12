package guard_test

import (
	"context"
	"errors"
	"testing"

	"github.com/double12gzh/xtwin/internal/adapters/rdpolicy"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestCodeFixAllowlistDowngradeAndDraftMRBoundary(t *testing.T) {
	cfg := &config.Config{
		Gate:  config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"ou_owner"}},
		Roles: config.RolesConfig{Default: "dev-bot"},
		Agents: map[string]config.AgentConfig{
			"dev-bot": {
				RoutePrefix:      "/dev",
				CodeFixAllowlist: []string{"ou_allowed"},
			},
		},
	}
	router := intake.NewRouter(cfg)
	router.SetDispatchPolicies(rdpolicy.NewPolicy(cfg))

	// 1. External group actor NOT in code_fix_allowlist requesting code_fix -> downgraded to read-only triage.
	unauthEv := sdk.Event{
		Channel:  "dingtalk",
		ActorID:  "ou_stranger",
		ThreadID: "cid_grp_1",
		Text:     "/dev 请修改代码并提个 MR 修复超时问题",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeGroup,
		},
	}
	resUnauth := router.RouteEvent(unauthEv)
	if resUnauth.Intent != guard.IntentTriage || !resUnauth.ReadOnly || !resUnauth.PolicyDowngraded {
		t.Fatalf("expected unauthorized code_fix downgraded to read-only triage, got %+v", resUnauth)
	}
	if resUnauth.StopBoundary != "" {
		t.Fatalf("expected empty stop_boundary on downgraded route, got %q", resUnauth.StopBoundary)
	}
	if resUnauth.PolicyReason != guard.ReasonCodeFixUnauthorizedDowngraded {
		t.Fatalf("expected reason %q, got %q", guard.ReasonCodeFixUnauthorizedDowngraded, resUnauth.PolicyReason)
	}
	metaUnauth := resUnauth.DispatchMetadata()
	if metaUnauth[guard.MetaKeyIntent] != guard.IntentTriage || metaUnauth[guard.MetaKeyReadOnly] != "true" || metaUnauth[guard.MetaKeyStopBoundary] != "" {
		t.Fatalf("unexpected downgraded dispatch metadata: %+v", metaUnauth)
	}

	// 2. Allowlisted external group actor -> authorized with forced stop_boundary="draft_mr".
	allowEv := sdk.Event{
		Channel:  "dingtalk",
		ActorID:  "ou_allowed",
		ThreadID: "cid_grp_1",
		Text:     "/dev fix the timeout bug and open a PR",
		Metadata: map[string]string{
			sdk.MetaKeyChatType: sdk.ChatTypeGroup,
		},
	}
	resAllow := router.RouteEvent(allowEv)
	if resAllow.Intent != guard.IntentCodeFix || resAllow.ReadOnly || resAllow.PolicyDowngraded {
		t.Fatalf("expected allowlisted actor authorized for code_fix, got %+v", resAllow)
	}
	if resAllow.StopBoundary != guard.StopBoundaryDraftMR {
		t.Fatalf("expected stop_boundary=%q, got %q", guard.StopBoundaryDraftMR, resAllow.StopBoundary)
	}
	metaAllow := resAllow.DispatchMetadata()
	if metaAllow[guard.MetaKeyStopBoundary] != guard.StopBoundaryDraftMR || metaAllow[guard.MetaKeyAutoFixStopBoundary] != guard.StopBoundaryDraftMR {
		t.Fatalf("expected stop_boundary=draft_mr in dispatch metadata, got %+v", metaAllow)
	}

	// 3. Stage-2 intent=code_fix applied via ApplyCodeFixPolicy for owner IDs.
	ownerEv := sdk.Event{
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "oc_grp_2",
		Text:     "adjust timeout constant to 10s",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup},
	}
	route := router.RouteEvent(ownerEv)
	dispatchMeta := map[string]string{}
	dec, handled := router.ApplyDispatchPolicies(context.Background(), ownerEv, &route, dispatchMeta, sdk.DispatchPolicyStagePostClassify, ownerEv.Text, guard.IntentCodeFix)
	if !handled || dec.StopBoundary != guard.StopBoundaryDraftMR || dispatchMeta[guard.MetaKeyStopBoundary] != guard.StopBoundaryDraftMR {
		t.Fatalf("expected configured owner authorized with stop_boundary=draft_mr, got dec=%+v meta=%+v", dec, dispatchMeta)
	}
}

func TestOpsEnvironmentGuardRejectsProdHardCheck(t *testing.T) {
	cfg := &config.Config{
		Gate: config.GateConfig{
			Mode:           config.GateAuto,
			AllowedOpsEnvs: []string{"dev", "test", "uat", "prod"}, // even if misconfigured, prod MUST be blocked
		},
		OpsPolicy: config.OpsPolicyConfig{
			Enabled:         true,
			ProdEnvKeywords: []string{"prod", "production", "prd", "生产", "生产环境", "线上", "线上环境"},
		},
		Roles: config.RolesConfig{Default: "ops-bot"},
		Agents: map[string]config.AgentConfig{
			"ops-bot": {RoutePrefix: "/ops"},
		},
	}
	router := intake.NewRouter(cfg)
	router.SetDispatchPolicies(rdpolicy.NewPolicy(cfg))
	adm, err := intake.NewAdmissionFilter(config.AdmissionConfig{Enabled: true}, router)
	if err != nil {
		t.Fatalf("NewAdmissionFilter: %v", err)
	}

	// 1. Hard rejection for prod / production automated mutations.
	for _, tc := range []struct {
		name string
		ev   sdk.Event
		env  string
	}{
		{
			name: "deploy_to_prod_text",
			ev:   sdk.Event{Channel: "dingtalk", ActorID: "u_1", Text: "/ops deploy order-api to prod"},
		},
		{
			name: "rollback_production_flag",
			ev:   sdk.Event{Channel: "dingtalk", ActorID: "u_1", Text: "rollback billing-gateway --env production"},
		},
		{
			name: "chinese_prod_release",
			ev:   sdk.Event{Channel: "dingtalk", ActorID: "u_1", Text: "发布 order-api 到生产环境"},
		},
		{
			name: "explicit_prod_metadata",
			ev:   sdk.Event{Channel: "dingtalk", ActorID: "u_1", Text: "restart service", Metadata: map[string]string{"ops_action": "restart", "target_env": "prod-us-east"}},
		},
		{
			name: "explicit_requested_env_production",
			ev:   sdk.Event{Channel: "dingtalk", ActorID: "u_1", Text: "deploy"},
			env:  "production",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dec := adm.EvaluateOpsEnv(tc.ev, tc.env)
			if dec.Allowed || !dec.Rejected || !dec.IsProd || dec.ReasonCode != guard.ReasonOpsProdForbidden {
				t.Fatalf("expected prod hard rejection, got %+v", dec)
			}
			if !errors.Is(dec.Err, errcode.ErrGateBlocked) {
				t.Fatalf("expected ErrGateBlocked, got %v", dec.Err)
			}
		})
	}

	// 2. Non-allowlisted non-prod env (staging when only dev/test/uat allowed) is rejected.
	stagingDec := adm.EvaluateOpsEnv(sdk.Event{Text: "/ops deploy order-api --env staging"}, "")
	if stagingDec.Allowed || !stagingDec.Rejected || stagingDec.ReasonCode != guard.ReasonOpsEnvNotAllowlist {
		t.Fatalf("expected staging rejected against [dev test uat], got %+v", stagingDec)
	}

	// 3. Allowed dev / test / uat mutations succeed.
	for _, env := range []string{"dev", "test", "uat"} {
		okDec := adm.EvaluateOpsEnv(sdk.Event{Text: "/ops deploy order-api --env " + env}, "")
		if !okDec.Allowed || okDec.Rejected {
			t.Fatalf("expected env %q allowed, got %+v", env, okDec)
		}
	}

	// 4. Incident triage reports mentioning prod ("timeout on prod", "CrashLoop after deploy") are NOT ops mutations.
	incidentDec := adm.EvaluateOpsEnv(sdk.Event{Text: "upstream database timeout on prod"}, "")
	if !incidentDec.Allowed || incidentDec.Rejected {
		t.Fatalf("expected incident report mentioning prod not to be blocked as ops mutation, got %+v", incidentDec)
	}
}

func TestEvaluateOpsEnvGuardGroupEnvMapAndCompoundEnvs(t *testing.T) {
	cfg := &config.Config{
		Gate: config.GateConfig{
			Mode:           config.GateAuto,
			AllowedOpsEnvs: []string{"dev", "test", "uat"},
		},
		Agents: map[string]config.AgentConfig{
			"ops-bot": {
				RoutePrefix: "/ops",
				GroupEnvMap: map[string]string{
					"Staging Alert Group": "test/dev",
					"Prod Alert Group":    "prod",
				},
			},
		},
	}

	// 1. Ops mutation inside group mapped to "prod" without --env must be deterministically rejected.
	prodOps := rdpolicy.EvaluateOpsEnvGuard(cfg, "ops-bot", sdk.Event{
		Text: "please restart worker pod",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:   sdk.ChatTypeGroup,
			sdk.MetaKeyThreadName: "Prod Alert Group",
		},
	}, "")
	if !prodOps.Rejected || !prodOps.IsProd || prodOps.ReasonCode != guard.ReasonOpsProdForbidden {
		t.Fatalf("expected prod group_env_map to block ops mutation, got %+v", prodOps)
	}

	// 2. Non-ops read-only troubleshooting message in "prod" group must NOT be blocked by EvaluateOpsEnvGuard.
	prodReadOnly := rdpolicy.EvaluateOpsEnvGuard(cfg, "ops-bot", sdk.Event{
		Text: "worker returned 502 error on trace_id=abc",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:   sdk.ChatTypeGroup,
			sdk.MetaKeyThreadName: "Prod Alert Group",
		},
	}, "")
	if prodReadOnly.Rejected || !prodReadOnly.Allowed {
		t.Fatalf("expected read-only triage in prod group to be allowed, got %+v", prodReadOnly)
	}

	// 3. Compound allowed label "test/dev" satisfies allowed_ops_envs=["dev","test","uat"].
	stagingOps := rdpolicy.EvaluateOpsEnvGuard(cfg, "ops-bot", sdk.Event{
		Text: "deploy gateway fix",
		Metadata: map[string]string{
			sdk.MetaKeyChatType:   sdk.ChatTypeGroup,
			sdk.MetaKeyThreadName: "Staging Alert Group",
		},
	}, "")
	if stagingOps.Rejected || !stagingOps.Allowed || stagingOps.TargetEnv != "test/dev" {
		t.Fatalf("expected compound 'test/dev' group_env_map to be allowed, got %+v", stagingOps)
	}
}
