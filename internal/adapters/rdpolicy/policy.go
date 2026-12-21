// Package rdpolicy implements XTwin's R&D-specific dispatch policies and approval workflows
// (code_fix allowlist/downgrade, production ops environment guardrails, decision-gate options,
// and draft-to-task / handoff approval handlers) outside the microkernel.
package rdpolicy

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// PolicyName is the canonical DispatchPolicy name for R&D team workflows.
	PolicyName = "rdpolicy"

	opsEnvProd = "prod"

	metaKeyDecisionGate       = "decision_gate"
	metaKeyDecisionDownstream = "decision_downstream_intent"
	metaKeyOwnerDecisionNote  = "owner_decision_note"
)

var (
	reCodeFixRequest = regexp.MustCompile(`(?i)(?:` +
		`\bcode_fix\b|\bdraft_mr\b|` +
		`\b(?:open|create|submit|raise|make)\s+(?:a\s+)?(?:draft\s+)?(?:pr|mr|pull\s+request|merge\s+request)\b|` +
		`\b(?:fix|patch|modify|update)\s+(?:the\s+)?(?:code|bug|config)\b.*\b(?:pr|mr|pull\s+request|merge\s+request)\b|` +
		`(?:提|创建|发起|提交)(?:一个|个)?\s*(?:draft\s*)?(?:pr|mr)|` +
		`(?:修改|改一下|改下|修复|重构)(?:一下|下)?代码` +
		`)`)

	reOpsMutationVerb = regexp.MustCompile(`(?i)(?:^|\s)(?:/?(?:deploy|rollback|restart|scale|migrate|release|promote|undeploy)\b|部署|发布|回滚|重启|扩容|缩容|下线|切流|变更)`)
	reOpsPastSymptom  = regexp.MustCompile(`(?i)\b(?:after|since|before|during)\s+(?:the\s+)?(?:deploy|deployment|release|rollback|restart)\b`)
	reOpsEnvKV        = regexp.MustCompile(`(?i)(?:--env|-e|\benv(?:ironment)?|\btarget_env|\bdeploy_env)\s*(?:[:=：\s]+)\s*["']?([^\s"']+)["']?`)
	reOpsEnvPrep      = regexp.MustCompile(`(?i)(?:\b(?:to|in|into|onto)\s+|到|在)([^\s,.;:!?，。！？]+)`)
	reOpsKnownEnv     = regexp.MustCompile(`(?i)^(prod(?:uction)?|prd|uat|staging|stage|dev|test|qa|pre|gray|canary)$`)
)

// Policy implements sdk.DispatchPolicy for R&D engineering guardrails.
type Policy struct {
	mu  sync.RWMutex
	cfg *config.Config
}

// NewPolicy constructs an R&D DispatchPolicy backed by cfg.
func NewPolicy(cfg *config.Config) *Policy {
	return &Policy{cfg: cfg}
}

// Name returns PolicyName.
func (p *Policy) Name() string {
	return PolicyName
}

// SetConfig updates the policy's active workspace config snapshot.
func (p *Policy) SetConfig(cfg *config.Config) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.cfg = cfg
	p.mu.Unlock()
}

func (p *Policy) currentConfig() *config.Config {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	cfg := p.cfg
	p.mu.RUnlock()
	return cfg
}

// EvaluatePolicy evaluates R&D-specific rules for the requested pipeline stage.
func (p *Policy) EvaluatePolicy(_ context.Context, req sdk.DispatchPolicyRequest) (sdk.DispatchPolicyDecision, error) {
	return p.EvaluatePolicySync(req)
}

// EvaluatePolicySync synchronously evaluates R&D-specific rules without requiring a Context.
func (p *Policy) EvaluatePolicySync(req sdk.DispatchPolicyRequest) (sdk.DispatchPolicyDecision, error) {
	cfg := p.currentConfig()
	switch req.Stage {
	case sdk.DispatchPolicyStageRoute:
		return p.evaluateRouteStage(cfg, req), nil
	case sdk.DispatchPolicyStagePostClassify:
		return p.evaluatePostClassifyStage(cfg, req), nil
	case sdk.DispatchPolicyStageOpsGuard:
		return p.evaluateOpsGuardStage(cfg, req), nil
	case sdk.DispatchPolicyStageDecisionGate:
		return p.evaluateDecisionGateStage(cfg), nil
	case sdk.DispatchPolicyStageDraftOptions:
		return p.evaluateDraftOptionsStage(req), nil
	case sdk.DispatchPolicyStageApprovalDispatch:
		return p.evaluateApprovalDispatchStage(req), nil
	default:
		return sdk.DispatchPolicyDecision{}, nil
	}
}

func (p *Policy) evaluateRouteStage(cfg *config.Config, req sdk.DispatchPolicyRequest) sdk.DispatchPolicyDecision {
	ev := req.Event
	ev.Metadata = mergeReadMetadata(ev.Metadata, req.Metadata)
	utterance := strings.TrimSpace(req.Text)
	if utterance == "" {
		utterance, _ = guard.SplitQuotedUtterance(ev)
	}
	if !DetectCodeFixRequest(utterance, ev.Metadata) {
		return sdk.DispatchPolicyDecision{}
	}
	agentCfg, ownerIDs := lookupAgentAndOwners(cfg, req.AgentName)
	dec := EvaluateCodeFixPolicy(ev, req.AgentName, agentCfg, ownerIDs, guard.IntentCodeFix)
	return codeFixDecisionToPolicyDecision(dec, false)
}

func (p *Policy) evaluatePostClassifyStage(cfg *config.Config, req sdk.DispatchPolicyRequest) sdk.DispatchPolicyDecision {
	ev := req.Event
	ev.Text = guard.NonEmpty(req.Text, ev.Text)
	ev.Metadata = mergeReadMetadata(ev.Metadata, req.Metadata)

	reqIntent := strings.TrimSpace(req.RequestedIntent)
	if reqIntent == "" && req.PolicyDowngraded && strings.TrimSpace(req.OverrideAgent) != "" {
		reqIntent = guard.IntentCodeFix
	}
	agentCfg, ownerIDs := lookupAgentAndOwners(cfg, req.AgentName)
	dec := EvaluateCodeFixPolicy(ev, req.AgentName, agentCfg, ownerIDs, reqIntent)
	out := codeFixDecisionToPolicyDecision(dec, true)
	if dec.Downgraded {
		out.AuditAction = "event.code_fix_downgrade"
		out.AuditStatus = "downgraded"
		out.AuditReason = guard.NonEmpty(dec.AuditReason, guard.ReasonCodeFixUnauthorizedDowngraded)
	} else if req.PolicyDowngraded && strings.TrimSpace(req.OverrideAgent) == "" {
		downgraded := true
		readOnly := true
		out.Handled = true
		out.PolicyDowngraded = &downgraded
		out.ReadOnly = &readOnly
		out.PolicyReason = guard.ReasonCodeFixUnauthorizedDowngraded
		out.AuditAction = "event.code_fix_downgrade"
		out.AuditStatus = "downgraded"
		out.AuditReason = guard.ReasonCodeFixUnauthorizedDowngraded
		if out.MetaSet == nil {
			out.MetaSet = make(map[string]string, 3)
		}
		out.MetaSet[guard.MetaKeyCodeFixDowngraded] = guard.MetaFlagTrue
		out.MetaSet[guard.MetaKeyReadOnly] = guard.MetaFlagTrue
		out.MetaSet[guard.MetaKeyCodeFixPolicyReason] = guard.ReasonCodeFixUnauthorizedDowngraded
		out.MetaDelete = append(out.MetaDelete, guard.MetaKeyStopBoundary, guard.MetaKeyAutoFixStopBoundary)
	}
	return out
}

func (p *Policy) evaluateOpsGuardStage(cfg *config.Config, req sdk.DispatchPolicyRequest) sdk.DispatchPolicyDecision {
	ev := req.Event
	ev.Text = guard.NonEmpty(req.Text, ev.Text)
	ev.Metadata = mergeReadMetadata(ev.Metadata, req.Metadata)
	dec := EvaluateOpsEnvGuard(cfg, req.AgentName, ev, req.RequestedEnv)
	if !dec.Rejected {
		return sdk.DispatchPolicyDecision{Handled: true}
	}
	return sdk.DispatchPolicyDecision{
		Handled:     true,
		Block:       true,
		BlockCode:   dec.ReasonCode,
		BlockReason: dec.Reason,
		AuditAction: "event.ops_env_blocked",
		AuditStatus: "gate_blocked",
		AuditReason: dec.Reason,
	}
}

func (p *Policy) evaluateDecisionGateStage(cfg *config.Config) sdk.DispatchPolicyDecision {
	opts := []string{OptionDecisionDispatch, OptionDecisionIgnore}
	if cfg != nil && len(cfg.OpsPolicy.DecisionOptions) > 0 {
		custom := make([]string, 0, len(cfg.OpsPolicy.DecisionOptions))
		for _, raw := range cfg.OpsPolicy.DecisionOptions {
			if clean := strings.TrimSpace(raw); clean != "" {
				custom = append(custom, clean)
			}
		}
		if len(custom) > 0 {
			opts = custom
		}
	}
	return sdk.DispatchPolicyDecision{
		Handled:         true,
		DecisionOptions: opts,
		MetaSet: map[string]string{
			metaKeyDecisionGate:       guard.MetaFlagTrue,
			metaKeyDecisionDownstream: guard.IntentTriage,
		},
	}
}

func (p *Policy) evaluateDraftOptionsStage(req sdk.DispatchPolicyRequest) sdk.DispatchPolicyDecision {
	hasExt := req.HasExternalRef
	if !hasExt && req.Metadata != nil {
		hasExt = strings.TrimSpace(req.Metadata[sdk.MetaKeyTaskID]) != "" ||
			strings.TrimSpace(req.Metadata[sdk.MetaKeyExternalID]) != "" ||
			strings.TrimSpace(req.Metadata[sdk.MetaKeyHandoffTarget]) != ""
	}
	if !hasExt {
		return sdk.DispatchPolicyDecision{}
	}
	primaryOpt := sdk.ApprovalOptionSendReply
	if req.Metadata != nil && strings.EqualFold(strings.TrimSpace(req.Metadata[sdk.MetaKeyHasExternalReplyTarget]), "false") {
		primaryOpt = sdk.ApprovalOptionAckClose
	}
	return sdk.DispatchPolicyDecision{
		Handled:      true,
		DraftOptions: []string{primaryOpt, sdk.ApprovalOptionHandoffFix},
	}
}

func (p *Policy) evaluateApprovalDispatchStage(req sdk.DispatchPolicyRequest) sdk.DispatchPolicyDecision {
	if req.Metadata == nil || req.Metadata[metaKeyDecisionGate] != guard.MetaFlagTrue {
		return sdk.DispatchPolicyDecision{}
	}
	metaSet := map[string]string{
		"approved_by_owner": guard.MetaFlagTrue,
		"decision_approved": guard.MetaFlagTrue,
	}
	curIntent := strings.TrimSpace(req.Metadata["intent"])
	if curIntent == "" || curIntent == guard.IntentDecision {
		metaSet["intent"] = guard.NonEmpty(req.Metadata[metaKeyDecisionDownstream], guard.IntentTriage)
	}
	untrusted := req.Text
	var actNote string
	if req.ActionMetadata != nil {
		actNote = strings.TrimSpace(req.ActionMetadata[metaKeyOwnerDecisionNote])
	}
	if actNote == "" {
		actNote = strings.TrimSpace(req.EditedDraftReply)
	}
	if actNote == "" && req.ActionMetadata != nil {
		actNote = strings.TrimSpace(req.ActionMetadata[sdk.MetaKeyContextValue])
	}
	if actNote != "" {
		metaSet[metaKeyOwnerDecisionNote] = actNote
		if untrusted != "" {
			untrusted = untrusted + "\n\n[Owner Decision Note]\n" + actNote
		} else {
			untrusted = actNote
		}
	}
	return sdk.DispatchPolicyDecision{
		Handled:     true,
		MutatedText: untrusted,
		MetaSet:     metaSet,
	}
}

func codeFixDecisionToPolicyDecision(dec guard.CodeFixPolicyDecision, includeMeta bool) sdk.DispatchPolicyDecision {
	if dec.RequestedIntent != guard.IntentCodeFix {
		return sdk.DispatchPolicyDecision{EffectiveIntent: dec.EffectiveIntent}
	}
	readOnly := dec.ReadOnly
	downgraded := dec.Downgraded
	out := sdk.DispatchPolicyDecision{
		Handled:          true,
		EffectiveIntent:  dec.EffectiveIntent,
		StopBoundary:     dec.StopBoundary,
		ReadOnly:         &readOnly,
		PolicyDowngraded: &downgraded,
		PolicyReason:     dec.ReasonCode,
	}
	if dec.Downgraded {
		out.RouteAction = guard.IntentTriage
	}
	if includeMeta {
		metaSet := map[string]string{
			"intent":                         dec.EffectiveIntent,
			guard.MetaKeyCodeFixPolicyReason: dec.ReasonCode,
		}
		var metaDel []string
		if dec.Downgraded {
			metaSet[guard.MetaKeyCodeFixDowngraded] = guard.MetaFlagTrue
			metaSet[guard.MetaKeyReadOnly] = guard.MetaFlagTrue
			metaDel = []string{guard.MetaKeyStopBoundary, guard.MetaKeyAutoFixStopBoundary}
		} else if dec.StopBoundary != "" {
			metaSet[guard.MetaKeyStopBoundary] = dec.StopBoundary
			metaSet[guard.MetaKeyAutoFixStopBoundary] = dec.StopBoundary
			metaDel = []string{guard.MetaKeyReadOnly, guard.MetaKeyCodeFixDowngraded}
		}
		out.MetaSet = metaSet
		out.MetaDelete = metaDel
	}
	return out
}

func lookupAgentAndOwners(cfg *config.Config, agentName string) (config.AgentConfig, []string) {
	if cfg == nil {
		return config.AgentConfig{}, nil
	}
	ag, _ := guard.LookupAgentConfigCaseInsensitive(cfg.Agents, agentName)
	return ag, cfg.Gate.OwnerIDs
}

func mergeReadMetadata(base, overlay map[string]string) map[string]string {
	if len(base) == 0 && len(overlay) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(overlay))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overlay {
		out[k] = v
	}
	return out
}

// DetectCodeFixRequest reports whether an event explicitly requests code modification or MR/PR creation.
func DetectCodeFixRequest(utterance string, meta map[string]string) bool {
	if meta != nil && strings.EqualFold(strings.TrimSpace(meta["intent"]), guard.IntentCodeFix) {
		return true
	}
	return reCodeFixRequest.MatchString(strings.TrimSpace(utterance))
}

// EvaluateCodeFixPolicy enforces per-route code_fix_allowlist and configured owner IDs.
// External group/channel actors outside the allowlist are deterministically downgraded to read-only triage;
// allowlisted actors receive stop_boundary="draft_mr".
func EvaluateCodeFixPolicy(
	ev sdk.Event,
	agentName string,
	agentCfg config.AgentConfig,
	ownerIDs []string,
	requestedIntent string,
) guard.CodeFixPolicyDecision {
	effReq := strings.ToLower(strings.TrimSpace(requestedIntent))
	if effReq == "" && ev.Metadata != nil {
		effReq = strings.ToLower(strings.TrimSpace(ev.Metadata["intent"]))
	}
	if effReq == "" {
		utterance, _ := guard.SplitQuotedUtterance(ev)
		if DetectCodeFixRequest(utterance, ev.Metadata) {
			effReq = guard.IntentCodeFix
		}
	}

	if effReq != guard.IntentCodeFix {
		return guard.CodeFixPolicyDecision{
			RequestedIntent: effReq,
			EffectiveIntent: effReq,
			Authorized:      true,
			ActorID:         strings.TrimSpace(ev.ActorID),
			AgentName:       strings.TrimSpace(agentName),
		}
	}

	if guard.IsActorAllowedForCodeFix(ev, agentCfg.CodeFixAllowlist, ownerIDs) {
		return guard.CodeFixPolicyDecision{
			RequestedIntent: guard.IntentCodeFix,
			EffectiveIntent: guard.IntentCodeFix,
			Authorized:      true,
			Downgraded:      false,
			ReadOnly:        false,
			StopBoundary:    guard.StopBoundaryDraftMR,
			ReasonCode:      guard.ReasonCodeFixAuthorized,
			AuditReason:     fmt.Sprintf("actor %q authorized for code_fix on route %q (stop_boundary=%s)", strings.TrimSpace(ev.ActorID), strings.TrimSpace(agentName), guard.StopBoundaryDraftMR),
			ActorID:         strings.TrimSpace(ev.ActorID),
			AgentName:       strings.TrimSpace(agentName),
		}
	}

	return guard.CodeFixPolicyDecision{
		RequestedIntent: guard.IntentCodeFix,
		EffectiveIntent: guard.IntentTriage,
		Authorized:      false,
		Downgraded:      true,
		ReadOnly:        true,
		StopBoundary:    "",
		ReasonCode:      guard.ReasonCodeFixUnauthorizedDowngraded,
		AuditReason:     fmt.Sprintf("actor %q not in route %q code_fix_allowlist; downgraded to read-only %s", strings.TrimSpace(ev.ActorID), strings.TrimSpace(agentName), guard.IntentTriage),
		ActorID:         strings.TrimSpace(ev.ActorID),
		AgentName:       strings.TrimSpace(agentName),
	}
}

// IsOpsMutationRequest reports whether utterance or metadata represents an automated ops/deploy mutation.
func IsOpsMutationRequest(utterance string, meta map[string]string) bool {
	if meta != nil {
		if act := strings.ToLower(strings.TrimSpace(meta["ops_action"])); act != "" {
			return true
		}
		if kind := strings.ToLower(strings.TrimSpace(meta["ops_kind"])); kind != "" {
			return true
		}
	}
	trimmed := strings.TrimSpace(utterance)
	if trimmed == "" || reOpsPastSymptom.MatchString(trimmed) {
		return false
	}
	return reOpsMutationVerb.MatchString(trimmed)
}

// ExtractOpsEnvFromEvent extracts the requested target environment from explicit parameter,
// event metadata, or ops mutation text against configured prodKeywords.
func ExtractOpsEnvFromEvent(ev sdk.Event, requestedEnv string, prodKeywords []string) string {
	if env := strings.ToLower(strings.TrimSpace(requestedEnv)); env != "" {
		return env
	}
	if ev.Metadata != nil {
		for _, k := range []string{"env", "target_env", "deploy_env", "ops_env", "environment"} {
			if v := strings.ToLower(strings.TrimSpace(ev.Metadata[k])); v != "" {
				return v
			}
		}
	}
	utterance, _ := guard.SplitQuotedUtterance(ev)
	if !IsOpsMutationRequest(utterance, ev.Metadata) {
		return ""
	}
	if m := reOpsEnvKV.FindStringSubmatch(utterance); len(m) > 1 {
		return strings.ToLower(strings.TrimSpace(m[1]))
	}
	if m := reOpsEnvPrep.FindStringSubmatch(utterance); len(m) > 1 {
		cand := strings.ToLower(strings.TrimSpace(m[1]))
		if reOpsKnownEnv.MatchString(cand) || config.IsProductionOpsEnvWithKeywords(cand, prodKeywords) {
			return cand
		}
	}
	if matchesProdKeywordInText(utterance, prodKeywords) {
		return opsEnvProd
	}
	return ""
}

func matchesProdKeywordInText(utterance string, prodKeywords []string) bool {
	low := strings.ToLower(utterance)
	for _, raw := range prodKeywords {
		kw := strings.ToLower(strings.TrimSpace(raw))
		if kw == "" {
			continue
		}
		if isASCIIToken(kw) {
			pat := `(?i)(?:^|[\s,;:([{"'，。！？])` + regexp.QuoteMeta(kw) + `(?:$|[\s)\]}"',.;:!?，。！？])`
			if ok, _ := regexp.MatchString(pat, utterance); ok {
				return true
			}
			continue
		}
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func isASCIIToken(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] > 127 {
			return false
		}
	}
	return true
}

// EvaluateOpsEnvGuard deterministically enforces allowed_ops_envs (defaulting to ["dev", "test", "uat"])
// and unconditionally rejects production automated ops mutations using configurable prod_env_keywords.
func EvaluateOpsEnvGuard(cfg *config.Config, agentName string, ev sdk.Event, requestedEnv string) guard.OpsGuardDecision {
	var globalGate config.GateConfig
	var agentCfg config.AgentConfig
	prodKeywords := config.DefaultProdEnvKeywords()
	if cfg != nil {
		globalGate = cfg.Gate
		prodKeywords = cfg.EffectiveProdEnvKeywords()
		if ag, ok := guard.LookupAgentConfigCaseInsensitive(cfg.Agents, agentName); ok {
			agentCfg = ag
		}
	}
	allowedEnvs := agentCfg.EffectiveAllowedOpsEnvsWithKeywords(globalGate, prodKeywords)
	utterance, _ := guard.SplitQuotedUtterance(ev)
	isOps := IsOpsMutationRequest(utterance, ev.Metadata) || strings.TrimSpace(requestedEnv) != ""
	targetEnv := ExtractOpsEnvFromEvent(ev, requestedEnv, prodKeywords)
	if isOps && targetEnv == "" {
		targetEnv = strings.ToLower(strings.TrimSpace(agentCfg.ResolveThreadEnv(ev.ThreadID, guard.ExtractEventThreadTitle(ev))))
	}

	if isProdTargetEnv(targetEnv, prodKeywords) {
		msg := fmt.Sprintf("automated ops mutation rejected for production environment %q (allowed_ops_envs: %s)", targetEnv, strings.Join(allowedEnvs, ", "))
		return guard.OpsGuardDecision{
			Allowed:     false,
			Rejected:    true,
			IsOpsAction: isOps,
			IsProd:      true,
			TargetEnv:   targetEnv,
			AllowedEnvs: allowedEnvs,
			ReasonCode:  guard.ReasonOpsProdForbidden,
			Reason:      msg,
			Err:         errcode.ErrGateBlocked.WithMsg(msg),
		}
	}

	if !isOps || targetEnv == "" {
		return guard.OpsGuardDecision{
			Allowed:     true,
			IsOpsAction: isOps,
			TargetEnv:   targetEnv,
			AllowedEnvs: allowedEnvs,
		}
	}

	if matchesAllowedOpsEnv(targetEnv, allowedEnvs) {
		return guard.OpsGuardDecision{
			Allowed:     true,
			IsOpsAction: true,
			TargetEnv:   targetEnv,
			AllowedEnvs: allowedEnvs,
		}
	}

	msg := fmt.Sprintf("ops environment %q is not in allowed_ops_envs (%s)", targetEnv, strings.Join(allowedEnvs, ", "))
	return guard.OpsGuardDecision{
		Allowed:     false,
		Rejected:    true,
		IsOpsAction: true,
		TargetEnv:   targetEnv,
		AllowedEnvs: allowedEnvs,
		ReasonCode:  guard.ReasonOpsEnvNotAllowlist,
		Reason:      msg,
		Err:         errcode.ErrGateBlocked.WithMsg(msg),
	}
}

func isProdTargetEnv(targetEnv string, prodKeywords []string) bool {
	if config.IsProductionOpsEnvWithKeywords(targetEnv, prodKeywords) {
		return true
	}
	for _, seg := range strings.Split(targetEnv, "/") {
		if config.IsProductionOpsEnvWithKeywords(seg, prodKeywords) {
			return true
		}
	}
	return false
}

func matchesAllowedOpsEnv(targetEnv string, allowedEnvs []string) bool {
	if targetEnv == "" || len(allowedEnvs) == 0 {
		return false
	}
	for _, env := range allowedEnvs {
		if strings.EqualFold(env, targetEnv) {
			return true
		}
	}
	if !strings.Contains(targetEnv, "/") {
		return false
	}
	var segments int
	for _, rawSeg := range strings.Split(targetEnv, "/") {
		seg := strings.TrimSpace(rawSeg)
		if seg == "" {
			continue
		}
		segments++
		matched := false
		for _, env := range allowedEnvs {
			if strings.EqualFold(env, seg) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return segments > 0
}
