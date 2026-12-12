package guard

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// Policy guard metadata keys, stop boundaries, and deterministic audit reason codes.
const (
	// ReasonCodeFixUnauthorizedDowngraded indicates an unauthorized code_fix request was downgraded to triage.
	ReasonCodeFixUnauthorizedDowngraded = "code_fix_unauthorized_downgraded_to_triage"
	// ReasonCodeFixAuthorized indicates a code_fix request passed actor authorization.
	ReasonCodeFixAuthorized = "code_fix_authorized"

	// ReasonOpsProdForbidden indicates an automated ops mutation targeted production and was blocked.
	ReasonOpsProdForbidden = "ops_prod_mutation_forbidden"
	// ReasonOpsEnvNotAllowlist indicates an ops mutation targeted an environment outside allowed_ops_envs.
	ReasonOpsEnvNotAllowlist = "ops_env_not_allowlisted"
	// ReasonAutoReplyDisabled indicates automatic reply is disabled by route or metadata policy.
	ReasonAutoReplyDisabled = "route_auto_reply_disabled"
	// ReasonAutoReplyObserve indicates the target route is in observe admission mode.
	ReasonAutoReplyObserve = "route_observe_only"
	// ReasonAutoReplyPaused indicates the workspace gate is currently paused.
	ReasonAutoReplyPaused = "workspace_paused"
	// ReasonAutoReplyDecision indicates decision intent requires manual owner review.
	ReasonAutoReplyDecision = "decision_requires_manual_review"
	// ReasonMandateMissingRoute indicates the target route name is empty during mandate verification.
	ReasonMandateMissingRoute = "mandate_missing_route"
	// ReasonMandateRouteMissing indicates the target route is missing or disabled in live config.
	ReasonMandateRouteMissing = "mandate_route_missing"
	// ReasonMandatePaused indicates the workspace is paused during pre-send mandate verification.
	ReasonMandatePaused = "mandate_workspace_paused"
	// ReasonMandateObserveOnly indicates the route switched out of auto admission mode.
	ReasonMandateObserveOnly = "mandate_route_observe_only"
	// ReasonMandateAutoReplyOff indicates route auto_reply is disabled during mandate verification.
	ReasonMandateAutoReplyOff = "mandate_auto_reply_disabled"
	// ReasonMandateDrift indicates the live route mandate fingerprint drifted from the recorded one.
	ReasonMandateDrift = "mandate_fingerprint_drift"
	// ReasonMandateAllowlistRemoved indicates the requester or actor was removed from the allowlist or owner list.
	ReasonMandateAllowlistRemoved = "mandate_allowlist_removed"
	// ReasonMandateModeDowngraded indicates the target route admission mode was downgraded (e.g. auto -> observe).
	ReasonMandateModeDowngraded = "mandate_mode_downgraded"
	// ReasonMandateGateTightened indicates the workspace gate mode became stricter after mandate capture.
	ReasonMandateGateTightened = "mandate_gate_tightened"
	// ReasonMandatePrivilegeDowngraded indicates tool or execution privileges were narrowed after mandate capture.
	ReasonMandatePrivilegeDowngraded = "mandate_privilege_downgraded"

	// StopBoundaryDraftMR restricts code_fix execution to producing a draft merge/pull request.
	StopBoundaryDraftMR = "draft_mr"
	// StopBoundaryReadOnly restricts execution to read-only inspection.
	StopBoundaryReadOnly = "read_only"
	opsEnvProd           = "prod"

	// MetaKeyStopBoundary stores the effective execution stop boundary in dispatch metadata.
	MetaKeyStopBoundary = "stop_boundary"
	// MetaKeyAutoFixStopBoundary stores the auto-fix stop boundary in dispatch metadata.
	MetaKeyAutoFixStopBoundary = "auto_fix_stop_boundary"
	// MetaKeyCodeFixDowngraded indicates whether a code_fix request was downgraded to triage.
	MetaKeyCodeFixDowngraded = "code_fix_downgraded"
	// MetaKeyCodeFixPolicyReason records the code_fix policy decision reason code.
	MetaKeyCodeFixPolicyReason = "code_fix_policy_reason"
	// MetaKeyReadOnly marks dispatch metadata as read-only.
	MetaKeyReadOnly = "read_only"
	// MetaKeyAutoReply records whether automatic outbound reply is allowed.
	MetaKeyAutoReply = "auto_reply"
	// MetaKeyMandateFingerprint stores the computed route mandate fingerprint.
	MetaKeyMandateFingerprint = "mandate_fingerprint"

	oncePerThresholdCooldown = 3650 * 24 * time.Hour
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
	reOpsEnvKV        = regexp.MustCompile(`(?i)(?:--env|-e|\benv(?:ironment)?|\btarget_env|\bdeploy_env)\s*(?:[:=：\s]+)\s*["']?([A-Za-z0-9_.-]+|生产环境|生产|线上环境|线上)["']?`)
	reOpsEnvPrep      = regexp.MustCompile(`(?i)(?:\b(?:to|in|into|onto)\s+|到|在)(prod(?:uction)?|prd|uat|staging|stage|dev|test|qa|pre|gray|canary|生产环境|生产|线上环境|线上)(?:$|[\s,.;:!?，。！？])`)
	reOpsDirectProd   = regexp.MustCompile(`(?i)(?:^|[\s,;:([{"'，。！？])(?:prod|production|prd|生产环境|生产|线上环境|线上)(?:$|[\s)\]}"',.;:!?，。！？])`)
)

// CodeFixPolicyDecision captures the deterministic authorization result for a code_fix request.
type CodeFixPolicyDecision struct {
	RequestedIntent string `json:"requested_intent"`
	EffectiveIntent string `json:"effective_intent"`
	Authorized      bool   `json:"authorized"`
	Downgraded      bool   `json:"downgraded"`
	ReadOnly        bool   `json:"read_only"`
	StopBoundary    string `json:"stop_boundary,omitempty"`
	ReasonCode      string `json:"reason_code"`
	AuditReason     string `json:"audit_reason"`
	ActorID         string `json:"actor_id,omitempty"`
	AgentName       string `json:"agent_name,omitempty"`
}

// DetectCodeFixRequest reports whether an event explicitly requests code modification or MR/PR creation.
func DetectCodeFixRequest(utterance string, meta map[string]string) bool {
	if meta != nil && strings.EqualFold(strings.TrimSpace(meta["intent"]), IntentCodeFix) {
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
) CodeFixPolicyDecision {
	effReq := strings.ToLower(strings.TrimSpace(requestedIntent))
	if effReq == "" && ev.Metadata != nil {
		effReq = strings.ToLower(strings.TrimSpace(ev.Metadata["intent"]))
	}
	if effReq == "" {
		utterance, _ := SplitQuotedUtterance(ev)
		if DetectCodeFixRequest(utterance, ev.Metadata) {
			effReq = IntentCodeFix
		}
	}

	if effReq != IntentCodeFix {
		return CodeFixPolicyDecision{
			RequestedIntent: effReq,
			EffectiveIntent: effReq,
			Authorized:      true,
			ActorID:         strings.TrimSpace(ev.ActorID),
			AgentName:       strings.TrimSpace(agentName),
		}
	}

	authorized := IsActorAllowedForCodeFix(ev, agentCfg.CodeFixAllowlist, ownerIDs)
	if authorized {
		return CodeFixPolicyDecision{
			RequestedIntent: IntentCodeFix,
			EffectiveIntent: IntentCodeFix,
			Authorized:      true,
			Downgraded:      false,
			ReadOnly:        false,
			StopBoundary:    StopBoundaryDraftMR,
			ReasonCode:      ReasonCodeFixAuthorized,
			AuditReason:     fmt.Sprintf("actor %q authorized for code_fix on route %q (stop_boundary=%s)", strings.TrimSpace(ev.ActorID), strings.TrimSpace(agentName), StopBoundaryDraftMR),
			ActorID:         strings.TrimSpace(ev.ActorID),
			AgentName:       strings.TrimSpace(agentName),
		}
	}

	return CodeFixPolicyDecision{
		RequestedIntent: IntentCodeFix,
		EffectiveIntent: IntentTriage,
		Authorized:      false,
		Downgraded:      true,
		ReadOnly:        true,
		StopBoundary:    "",
		ReasonCode:      ReasonCodeFixUnauthorizedDowngraded,
		AuditReason:     fmt.Sprintf("actor %q not in route %q code_fix_allowlist; downgraded to read-only %s", strings.TrimSpace(ev.ActorID), strings.TrimSpace(agentName), IntentTriage),
		ActorID:         strings.TrimSpace(ev.ActorID),
		AgentName:       strings.TrimSpace(agentName),
	}
}

// IsActorAllowedForCodeFix reports whether ev's actor is authorized to perform code_fix
// given route allowlist and configured ownerIDs.
func IsActorAllowedForCodeFix(ev sdk.Event, allowlist, ownerIDs []string) bool {
	candidates := collectStableActorIDs(ev)
	isExternal := isExternalGroupOrChannelActor(ev)
	if !isExternal && len(candidates) == 0 {
		return true
	}
	if !isExternal && len(allowlist) == 0 && len(ownerIDs) == 0 {
		return true
	}
	if len(candidates) == 0 {
		return false
	}
	if matchesAnyExactID(candidates, ownerIDs) {
		return true
	}
	if matchesAnyExactID(candidates, allowlist) {
		return true
	}
	return false
}

func isExternalGroupOrChannelActor(ev sdk.Event) bool {
	if IsGroupEvent(ev) {
		return true
	}
	if ev.Metadata != nil {
		src := strings.ToLower(strings.TrimSpace(ev.Metadata["source_kind"]))
		if src == sdk.SourceKindIMGroup || src == sdk.SourceKindDocComment || src == sdk.SourceKindCommentMention {
			return true
		}
	}
	ch := strings.ToLower(strings.TrimSpace(ev.Channel))
	return ch != "" && ch != ControlChannelCLI
}

func collectStableActorIDs(ev sdk.Event) []string {
	var out []string
	seen := make(map[string]struct{}, 3)
	add := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		if _, ok := seen[trimmed]; ok {
			return
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	add(ev.ActorID)
	if ev.Metadata != nil {
		add(ev.Metadata["sender_user_id"])
		add(ev.Metadata["sender_open_dingtalk_id"])
	}
	return out
}

func matchesAnyExactID(candidates, allowed []string) bool {
	if len(candidates) == 0 || len(allowed) == 0 {
		return false
	}
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, id := range allowed {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			allowedSet[trimmed] = struct{}{}
		}
	}
	for _, cand := range candidates {
		if _, ok := allowedSet[cand]; ok {
			return true
		}
	}
	return false
}

// OpsGuardDecision captures the deterministic environment check result for an ops/deploy request.
type OpsGuardDecision struct {
	Allowed     bool     `json:"allowed"`
	Rejected    bool     `json:"rejected,omitempty"`
	IsOpsAction bool     `json:"is_ops_action"`
	IsProd      bool     `json:"is_prod,omitempty"`
	TargetEnv   string   `json:"target_env,omitempty"`
	AllowedEnvs []string `json:"allowed_envs,omitempty"`
	ReasonCode  string   `json:"reason_code,omitempty"`
	Reason      string   `json:"reason,omitempty"`
	Err         error    `json:"-"`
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
// event metadata, or ops mutation text.
func ExtractOpsEnvFromEvent(ev sdk.Event, requestedEnv string) string {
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
	utterance, _ := SplitQuotedUtterance(ev)
	if !IsOpsMutationRequest(utterance, ev.Metadata) {
		return ""
	}
	if m := reOpsEnvKV.FindStringSubmatch(utterance); len(m) > 1 {
		return strings.ToLower(strings.TrimSpace(m[1]))
	}
	if m := reOpsEnvPrep.FindStringSubmatch(utterance); len(m) > 1 {
		return strings.ToLower(strings.TrimSpace(m[1]))
	}
	if reOpsDirectProd.MatchString(utterance) {
		return opsEnvProd
	}
	return ""
}

// EvaluateOpsEnvGuard deterministically enforces allowed_ops_envs (defaulting to ["dev", "test", "uat"])
// and unconditionally rejects prod/production automated ops mutations.
func EvaluateOpsEnvGuard(cfg *config.Config, agentName string, ev sdk.Event, requestedEnv string) OpsGuardDecision {
	var globalGate config.GateConfig
	var agentCfg config.AgentConfig
	if cfg != nil {
		globalGate = cfg.Gate
		if ag, ok := LookupAgentConfigCaseInsensitive(cfg.Agents, agentName); ok {
			agentCfg = ag
		}
	}
	allowedEnvs := agentCfg.EffectiveAllowedOpsEnvs(globalGate)
	utterance, _ := SplitQuotedUtterance(ev)
	isOps := IsOpsMutationRequest(utterance, ev.Metadata) || strings.TrimSpace(requestedEnv) != ""
	targetEnv := ExtractOpsEnvFromEvent(ev, requestedEnv)
	if isOps && targetEnv == "" {
		targetEnv = strings.ToLower(strings.TrimSpace(agentCfg.ResolveThreadEnv(ev.ThreadID, ExtractEventThreadTitle(ev))))
	}

	if isProdTargetEnv(targetEnv) {
		msg := fmt.Sprintf("automated ops mutation rejected for production environment %q (allowed_ops_envs: %s)", targetEnv, strings.Join(allowedEnvs, ", "))
		return OpsGuardDecision{
			Allowed:     false,
			Rejected:    true,
			IsOpsAction: isOps,
			IsProd:      true,
			TargetEnv:   targetEnv,
			AllowedEnvs: allowedEnvs,
			ReasonCode:  ReasonOpsProdForbidden,
			Reason:      msg,
			Err:         errcode.ErrGateBlocked.WithMsg(msg),
		}
	}

	if !isOps || targetEnv == "" {
		return OpsGuardDecision{
			Allowed:     true,
			IsOpsAction: isOps,
			TargetEnv:   targetEnv,
			AllowedEnvs: allowedEnvs,
		}
	}

	if matchesAllowedOpsEnv(targetEnv, allowedEnvs) {
		return OpsGuardDecision{
			Allowed:     true,
			IsOpsAction: true,
			TargetEnv:   targetEnv,
			AllowedEnvs: allowedEnvs,
		}
	}

	msg := fmt.Sprintf("ops environment %q is not in allowed_ops_envs (%s)", targetEnv, strings.Join(allowedEnvs, ", "))
	return OpsGuardDecision{
		Allowed:     false,
		Rejected:    true,
		IsOpsAction: true,
		TargetEnv:   targetEnv,
		AllowedEnvs: allowedEnvs,
		ReasonCode:  ReasonOpsEnvNotAllowlist,
		Reason:      msg,
		Err:         errcode.ErrGateBlocked.WithMsg(msg),
	}
}

func isProdTargetEnv(targetEnv string) bool {
	if config.IsProductionOpsEnv(targetEnv) {
		return true
	}
	for _, seg := range strings.Split(targetEnv, "/") {
		if config.IsProductionOpsEnv(seg) {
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

// AutoReplyPolicyDecision summarizes whether automatic outbound reply is allowed for a route.
type AutoReplyPolicyDecision struct {
	Allowed         bool   `json:"allowed"`
	Explicit        bool   `json:"explicit"`
	RequiresDMDraft bool   `json:"requires_dm_draft,omitempty"`
	ReasonCode      string `json:"reason_code,omitempty"`
	Reason          string `json:"reason,omitempty"`
}

// EvaluateAutoReplyPolicy evaluates per-route AgentConfig.AutoReply along with admission_mode,
// workspace pause state, and decision/manual intent flags.
func EvaluateAutoReplyPolicy(
	cfg *config.Config,
	agentName string,
	gate store.GateState,
	meta map[string]string,
) AutoReplyPolicyDecision {
	if gate.Paused {
		return AutoReplyPolicyDecision{
			Allowed:         false,
			RequiresDMDraft: true,
			ReasonCode:      ReasonAutoReplyPaused,
			Reason:          "workspace is paused",
		}
	}

	var agentCfg config.AgentConfig
	if cfg != nil {
		if ag, ok := LookupAgentConfigCaseInsensitive(cfg.Agents, agentName); ok {
			agentCfg = ag
		}
	}
	if strings.EqualFold(strings.TrimSpace(agentCfg.AdmissionMode), config.AdmissionModeObserve) {
		return AutoReplyPolicyDecision{
			Allowed:         false,
			RequiresDMDraft: true,
			ReasonCode:      ReasonAutoReplyObserve,
			Reason:          fmt.Sprintf("route %q is in observe mode", strings.TrimSpace(agentName)),
		}
	}

	allowed, explicit := agentCfg.AutoReplyOverride()
	if explicit && !allowed {
		return AutoReplyPolicyDecision{
			Allowed:         false,
			Explicit:        true,
			RequiresDMDraft: true,
			ReasonCode:      ReasonAutoReplyDisabled,
			Reason:          fmt.Sprintf("per-route auto_reply is disabled on %q", strings.TrimSpace(agentName)),
		}
	}

	if meta != nil {
		if strings.EqualFold(strings.TrimSpace(meta["intent"]), IntentDecision) {
			return AutoReplyPolicyDecision{
				Allowed:         false,
				Explicit:        explicit,
				RequiresDMDraft: true,
				ReasonCode:      ReasonAutoReplyDecision,
				Reason:          "decision intent requires manual owner review",
			}
		}
		if ar := strings.ToLower(strings.TrimSpace(meta["auto_reply_allowed"])); ar == "0" || ar == MetaFlagFalse || ar == "no" {
			return AutoReplyPolicyDecision{
				Allowed:         false,
				Explicit:        explicit,
				RequiresDMDraft: true,
				ReasonCode:      ReasonAutoReplyDisabled,
				Reason:          "metadata auto_reply_allowed disabled automatic reply",
			}
		}
	}

	return AutoReplyPolicyDecision{
		Allowed:  true,
		Explicit: explicit,
	}
}

// RouteMandate captures the structural authorization policy snapshot for a route at ingress/draft creation.
type RouteMandate struct {
	AgentName        string   `json:"agent_name"`
	Enabled          bool     `json:"enabled"`
	AdmissionMode    string   `json:"admission_mode"`
	AutoReply        *bool    `json:"auto_reply,omitempty"`
	CodeFixAllowlist []string `json:"code_fix_allowlist,omitempty"`
	AllowedOpsEnvs   []string `json:"allowed_ops_envs,omitempty"`
	GateMode         string   `json:"gate_mode,omitempty"`
	RadarMode        string   `json:"radar_mode,omitempty"`
}

// MandateVerificationResult holds the outcome of pre-send Mandate fingerprint re-verification.
type MandateVerificationResult struct {
	OK                  bool   `json:"ok"`
	AgentName           string `json:"agent_name"`
	ReasonCode          string `json:"reason_code,omitempty"`
	Reason              string `json:"reason,omitempty"`
	RecordedFingerprint string `json:"recorded_fingerprint,omitempty"`
	CurrentFingerprint  string `json:"current_fingerprint,omitempty"`
}

// BuildRouteMandate constructs a normalized RouteMandate snapshot from live Config and GateState.
func BuildRouteMandate(cfg *config.Config, agentName string, gate store.GateState) (RouteMandate, bool) {
	trimmed := strings.TrimSpace(agentName)
	if cfg == nil || trimmed == "" {
		return RouteMandate{AgentName: trimmed, Enabled: false}, false
	}
	canonicalName, agentCfg, ok := LookupAgentConfigNamedCaseInsensitive(cfg.Agents, trimmed)
	if !ok {
		return RouteMandate{AgentName: trimmed, Enabled: false}, false
	}
	admMode := strings.ToLower(strings.TrimSpace(agentCfg.AdmissionMode))
	if admMode == "" {
		admMode = config.AdmissionModeAuto
	}
	allowlist := normalizeSortedUnique(agentCfg.CodeFixAllowlist, false)
	opsEnvs := agentCfg.EffectiveAllowedOpsEnvs(cfg.Gate)
	sort.Strings(opsEnvs)

	var arCopy *bool
	if agentCfg.AutoReply != nil {
		v := *agentCfg.AutoReply
		arCopy = &v
	}
	return RouteMandate{
		AgentName:        canonicalName,
		Enabled:          true,
		AdmissionMode:    admMode,
		AutoReply:        arCopy,
		CodeFixAllowlist: allowlist,
		AllowedOpsEnvs:   opsEnvs,
		GateMode:         strings.ToUpper(strings.TrimSpace(gate.Mode)),
		RadarMode:        strings.ToUpper(strings.TrimSpace(gate.RadarMode)),
	}, true
}

// ComputeRouteMandateFingerprint computes a deterministic 32-char lowercase hex SHA-256 digest
// over the canonical structural fields of RouteMandate.
func ComputeRouteMandateFingerprint(m RouteMandate) string {
	norm := m
	norm.AgentName = strings.TrimSpace(m.AgentName)
	norm.AdmissionMode = strings.ToLower(strings.TrimSpace(m.AdmissionMode))
	if norm.AdmissionMode == "" {
		norm.AdmissionMode = config.AdmissionModeAuto
	}
	norm.CodeFixAllowlist = normalizeSortedUnique(m.CodeFixAllowlist, false)
	norm.AllowedOpsEnvs = normalizeSortedUnique(m.AllowedOpsEnvs, true)
	norm.GateMode = strings.ToUpper(strings.TrimSpace(m.GateMode))
	norm.RadarMode = strings.ToUpper(strings.TrimSpace(m.RadarMode))

	raw, _ := json.Marshal(norm)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

// RevalidatePreSendMandate re-verifies a route's live Mandate state and recorded fingerprint
// immediately before performing an outbound reply or external side effect.
func RevalidatePreSendMandate(
	cfg *config.Config,
	agentName string,
	gate store.GateState,
	recordedFingerprint string,
	requireAutoReply bool,
) (MandateVerificationResult, error) {
	trimmedAgent := strings.TrimSpace(agentName)
	recFP := strings.ToLower(strings.TrimSpace(recordedFingerprint))
	if trimmedAgent == "" {
		msg := "missing target route/agent name for mandate verification"
		return MandateVerificationResult{
			OK:                  false,
			ReasonCode:          ReasonMandateMissingRoute,
			Reason:              msg,
			RecordedFingerprint: recFP,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}
	if gate.Paused {
		msg := fmt.Sprintf("workspace paused; mandate verification blocked outbound send for %q", trimmedAgent)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           trimmedAgent,
			ReasonCode:          ReasonMandatePaused,
			Reason:              msg,
			RecordedFingerprint: recFP,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}

	mandate, found := BuildRouteMandate(cfg, trimmedAgent, gate)
	if !found || !mandate.Enabled {
		msg := fmt.Sprintf("route %q is missing or disabled in live config", trimmedAgent)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           trimmedAgent,
			ReasonCode:          ReasonMandateRouteMissing,
			Reason:              msg,
			RecordedFingerprint: recFP,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}

	currentFP := ComputeRouteMandateFingerprint(mandate)
	if mandate.AdmissionMode != config.AdmissionModeAuto {
		msg := fmt.Sprintf("route %q switched to %s mode; automated outbound send blocked", mandate.AgentName, mandate.AdmissionMode)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           mandate.AgentName,
			ReasonCode:          ReasonMandateObserveOnly,
			Reason:              msg,
			RecordedFingerprint: recFP,
			CurrentFingerprint:  currentFP,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}
	if requireAutoReply && mandate.AutoReply != nil && !*mandate.AutoReply {
		msg := fmt.Sprintf("route %q auto_reply is disabled", mandate.AgentName)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           mandate.AgentName,
			ReasonCode:          ReasonMandateAutoReplyOff,
			Reason:              msg,
			RecordedFingerprint: recFP,
			CurrentFingerprint:  currentFP,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}
	if recFP != "" && !ConstantTimeEqualHex(recFP, currentFP) {
		msg := fmt.Sprintf("route %q mandate fingerprint drifted (recorded=%s current=%s); manual review required", mandate.AgentName, recFP, currentFP)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           mandate.AgentName,
			ReasonCode:          ReasonMandateDrift,
			Reason:              msg,
			RecordedFingerprint: recFP,
			CurrentFingerprint:  currentFP,
		}, errcode.ErrFingerprintMismatch.WithMsg(msg)
	}

	return MandateVerificationResult{
		OK:                  true,
		AgentName:           mandate.AgentName,
		RecordedFingerprint: recFP,
		CurrentFingerprint:  currentFP,
	}, nil
}

// MandateBasis captures the immutable authorization policy snapshot at task/approval acceptance time.
type MandateBasis struct {
	PolicyVersion     string   `json:"policy_version"`
	Fingerprint       string   `json:"fingerprint"`
	AgentName         string   `json:"agent_name"`
	ActorID           string   `json:"actor_id,omitempty"`
	Channel           string   `json:"channel,omitempty"`
	ThreadID          string   `json:"thread_id,omitempty"`
	AdmissionMode     string   `json:"admission_mode"`
	GateMode          string   `json:"gate_mode,omitempty"`
	RadarMode         string   `json:"radar_mode,omitempty"`
	AutoReply         *bool    `json:"auto_reply,omitempty"`
	ReadOnly          bool     `json:"read_only,omitempty"`
	StopBoundary      string   `json:"stop_boundary,omitempty"`
	CodeFixAuthorized bool     `json:"code_fix_authorized,omitempty"`
	CodeFixAllowlist  []string `json:"code_fix_allowlist,omitempty"`
	OwnerIDs          []string `json:"owner_ids,omitempty"`
	AllowedOpsEnvs    []string `json:"allowed_ops_envs,omitempty"`
	ToolsAllowlist    []string `json:"tools_allowlist,omitempty"`
	CapturedAt        string   `json:"captured_at"`
}

type policyVersionAgentSpec struct {
	Name             string   `json:"name"`
	AdmissionMode    string   `json:"admission_mode"`
	AutoReply        *bool    `json:"auto_reply,omitempty"`
	CodeFixAllowlist []string `json:"code_fix_allowlist,omitempty"`
	AllowedOpsEnvs   []string `json:"allowed_ops_envs,omitempty"`
	Tools            []string `json:"tools,omitempty"`
	Executor         string   `json:"executor,omitempty"`
	IsolateWorktree  bool     `json:"isolate_worktree,omitempty"`
	MatchChannels    []string `json:"match_channels,omitempty"`
	MatchThreads     []string `json:"match_threads,omitempty"`
}

type policyVersionPayload struct {
	GateMode             string                   `json:"gate_mode"`
	RadarMode            string                   `json:"radar_mode"`
	ExecutorType         string                   `json:"executor_type,omitempty"`
	OwnerIDs             []string                 `json:"owner_ids,omitempty"`
	GlobalAllowedOpsEnvs []string                 `json:"global_allowed_ops_envs,omitempty"`
	Agents               []policyVersionAgentSpec `json:"agents,omitempty"`
}

// ComputePolicyVersion computes a deterministic short SHA-256 policy version identifier ("pol-<16hex>")
// over the workspace's active gate, owner, allowlist, and agent authorization settings.
func ComputePolicyVersion(cfg *config.Config, gate store.GateState) string {
	payload := policyVersionPayload{
		GateMode:     strings.ToUpper(strings.TrimSpace(gate.Mode)),
		RadarMode:    strings.ToUpper(strings.TrimSpace(gate.RadarMode)),
		ExecutorType: strings.ToLower(strings.TrimSpace(gate.ExecutorType)),
	}
	if cfg != nil {
		if payload.GateMode == "" {
			payload.GateMode = strings.ToUpper(strings.TrimSpace(cfg.Gate.Mode))
		}
		if payload.ExecutorType == "" {
			payload.ExecutorType = strings.ToLower(strings.TrimSpace(cfg.Executor.Type))
		}
		payload.OwnerIDs = normalizeSortedUnique(cfg.Gate.OwnerIDs, false)
		payload.GlobalAllowedOpsEnvs = normalizeSortedUnique(cfg.Gate.EffectiveAllowedOpsEnvs(), true)

		if len(cfg.Agents) > 0 {
			keys := make([]string, 0, len(cfg.Agents))
			for k := range cfg.Agents {
				keys = append(keys, k)
			}
			sort.Slice(keys, func(i, j int) bool {
				li, lj := strings.ToLower(strings.TrimSpace(keys[i])), strings.ToLower(strings.TrimSpace(keys[j]))
				if li == lj {
					return keys[i] < keys[j]
				}
				return li < lj
			})
			for _, k := range keys {
				ag := cfg.Agents[k]
				adm := strings.ToLower(strings.TrimSpace(ag.AdmissionMode))
				if adm == "" {
					adm = config.AdmissionModeAuto
				}
				var arCopy *bool
				if ag.AutoReply != nil {
					v := *ag.AutoReply
					arCopy = &v
				}
				payload.Agents = append(payload.Agents, policyVersionAgentSpec{
					Name:             strings.ToLower(strings.TrimSpace(k)),
					AdmissionMode:    adm,
					AutoReply:        arCopy,
					CodeFixAllowlist: normalizeSortedUnique(ag.CodeFixAllowlist, false),
					AllowedOpsEnvs:   normalizeSortedUnique(ag.EffectiveAllowedOpsEnvs(cfg.Gate), true),
					Tools:            normalizeSortedUnique(ag.Tools, true),
					Executor:         strings.ToLower(strings.TrimSpace(ag.Executor)),
					IsolateWorktree:  ag.IsolateWorktree,
					MatchChannels:    normalizeSortedUnique(ag.MatchChannels, true),
					MatchThreads:     normalizeSortedUnique(ag.MatchThreads, false),
				})
			}
		}
	}
	if payload.GateMode == "" {
		payload.GateMode = config.GateAuto
	}
	if payload.RadarMode == "" {
		payload.RadarMode = store.RadarModeDMDraft
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return "pol-" + hex.EncodeToString(sum[:8])
}

// BuildMandateBasis captures an immutable MandateBasis authorization snapshot for a task or approval.
func BuildMandateBasis(
	cfg *config.Config,
	agentName string,
	gate store.GateState,
	actorID, channel, threadID string,
	readOnly bool,
	stopBoundary string,
	codeFixAuthorized bool,
	capturedAt time.Time,
) MandateBasis {
	if capturedAt.IsZero() {
		capturedAt = time.Now().UTC()
	} else {
		capturedAt = capturedAt.UTC()
	}
	policyVer := ComputePolicyVersion(cfg, gate)
	mandate, found := BuildRouteMandate(cfg, agentName, gate)
	fp := ""
	if found {
		fp = ComputeRouteMandateFingerprint(mandate)
	}
	var tools []string
	var owners []string
	if cfg != nil {
		owners = normalizeSortedUnique(cfg.Gate.OwnerIDs, false)
		if _, agCfg, ok := LookupAgentConfigNamedCaseInsensitive(cfg.Agents, agentName); ok {
			tools = normalizeSortedUnique(agCfg.Tools, true)
		}
	}
	admMode := mandate.AdmissionMode
	if admMode == "" {
		admMode = config.AdmissionModeAuto
	}
	gateMode := mandate.GateMode
	if gateMode == "" {
		gateMode = strings.ToUpper(strings.TrimSpace(gate.Mode))
	}
	radarMode := mandate.RadarMode
	if radarMode == "" {
		radarMode = strings.ToUpper(strings.TrimSpace(gate.RadarMode))
	}
	return MandateBasis{
		PolicyVersion:     policyVer,
		Fingerprint:       fp,
		AgentName:         NonEmpty(mandate.AgentName, strings.TrimSpace(agentName)),
		ActorID:           strings.TrimSpace(actorID),
		Channel:           strings.TrimSpace(channel),
		ThreadID:          strings.TrimSpace(threadID),
		AdmissionMode:     admMode,
		GateMode:          gateMode,
		RadarMode:         radarMode,
		AutoReply:         mandate.AutoReply,
		ReadOnly:          readOnly,
		StopBoundary:      strings.TrimSpace(stopBoundary),
		CodeFixAuthorized: codeFixAuthorized,
		CodeFixAllowlist:  mandate.CodeFixAllowlist,
		OwnerIDs:          owners,
		AllowedOpsEnvs:    mandate.AllowedOpsEnvs,
		ToolsAllowlist:    tools,
		CapturedAt:        store.FormatTimestampFlexible(capturedAt),
	}
}

// MarshalMandateBasis serializes a MandateBasis snapshot to canonical JSON.
func MarshalMandateBasis(b MandateBasis) string {
	raw, err := json.Marshal(b)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// ParseMandateBasis parses a persisted MandateBasis JSON snapshot.
func ParseMandateBasis(raw string) (MandateBasis, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return MandateBasis{}, false
	}
	var b MandateBasis
	if err := json.Unmarshal([]byte(trimmed), &b); err != nil {
		return MandateBasis{}, false
	}
	return b, true
}

func gateModeStrictnessRank(mode string) int {
	switch strings.ToUpper(strings.TrimSpace(mode)) {
	case config.GateAuto:
		return 1
	case config.GateAutoLowRisk:
		return 2
	case config.GateAllManual:
		return 3
	default:
		return 0
	}
}

func actorInAnyExactList(actor string, lists ...[]string) bool {
	trimmed := strings.TrimSpace(actor)
	if trimmed == "" {
		return false
	}
	for _, list := range lists {
		if matchesAnyExactID([]string{trimmed}, list) {
			return true
		}
	}
	return false
}

// RevalidateMandateBasis verifies whether an ended task's captured MandateBasis still holds
// under live config and gate policy before allowing silent subscription resume.
func RevalidateMandateBasis(
	cfg *config.Config,
	gate store.GateState,
	basis MandateBasis,
	ev sdk.Event,
) (MandateVerificationResult, error) {
	trimmedAgent := strings.TrimSpace(basis.AgentName)
	if trimmedAgent == "" {
		msg := "missing target route/agent name for mandate revalidation"
		return MandateVerificationResult{
			OK:                  false,
			ReasonCode:          ReasonMandateMissingRoute,
			Reason:              msg,
			RecordedFingerprint: basis.Fingerprint,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}
	if gate.Paused {
		msg := fmt.Sprintf("workspace paused; mandate revalidation blocked resume for %q", trimmedAgent)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           trimmedAgent,
			ReasonCode:          ReasonMandatePaused,
			Reason:              msg,
			RecordedFingerprint: basis.Fingerprint,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}

	mandate, found := BuildRouteMandate(cfg, trimmedAgent, gate)
	if !found || !mandate.Enabled {
		msg := fmt.Sprintf("route %q is missing or disabled in live config", trimmedAgent)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           trimmedAgent,
			ReasonCode:          ReasonMandateRouteMissing,
			Reason:              msg,
			RecordedFingerprint: basis.Fingerprint,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}

	currentFP := ComputeRouteMandateFingerprint(mandate)
	basisAdm := strings.ToLower(strings.TrimSpace(basis.AdmissionMode))
	if mandate.AdmissionMode == config.AdmissionModeObserve ||
		(basisAdm == config.AdmissionModeAuto && mandate.AdmissionMode != config.AdmissionModeAuto) {
		msg := fmt.Sprintf("route %q admission mode downgraded to %s; silent resume refused", mandate.AgentName, mandate.AdmissionMode)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           mandate.AgentName,
			ReasonCode:          ReasonMandateModeDowngraded,
			Reason:              msg,
			RecordedFingerprint: basis.Fingerprint,
			CurrentFingerprint:  currentFP,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}
	if (basis.AutoReply == nil || *basis.AutoReply) && mandate.AutoReply != nil && !*mandate.AutoReply {
		msg := fmt.Sprintf("route %q auto_reply was disabled; silent resume refused", mandate.AgentName)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           mandate.AgentName,
			ReasonCode:          ReasonMandateAutoReplyOff,
			Reason:              msg,
			RecordedFingerprint: basis.Fingerprint,
			CurrentFingerprint:  currentFP,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}
	if basisRank, liveRank := gateModeStrictnessRank(basis.GateMode), gateModeStrictnessRank(mandate.GateMode); basisRank > 0 && liveRank > basisRank {
		msg := fmt.Sprintf("workspace gate tightened from %s to %s; silent resume refused", basis.GateMode, mandate.GateMode)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           mandate.AgentName,
			ReasonCode:          ReasonMandateGateTightened,
			Reason:              msg,
			RecordedFingerprint: basis.Fingerprint,
			CurrentFingerprint:  currentFP,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}

	var (
		liveAgentCfg config.AgentConfig
		liveOwners   []string
	)
	if cfg != nil {
		_, liveAgentCfg, _ = LookupAgentConfigNamedCaseInsensitive(cfg.Agents, mandate.AgentName)
		liveOwners = cfg.Gate.OwnerIDs
	}

	reqActor := strings.TrimSpace(basis.ActorID)
	currActor := strings.TrimSpace(ev.ActorID)
	effChannel := NonEmpty(strings.TrimSpace(ev.Channel), strings.TrimSpace(basis.Channel))
	effThread := NonEmpty(strings.TrimSpace(ev.ThreadID), strings.TrimSpace(basis.ThreadID))

	if basis.CodeFixAuthorized || strings.EqualFold(strings.TrimSpace(basis.StopBoundary), StopBoundaryDraftMR) {
		if reqActor != "" {
			reqEv := sdk.Event{Channel: effChannel, ThreadID: effThread, ActorID: reqActor}
			if !IsActorAllowedForCodeFix(reqEv, liveAgentCfg.CodeFixAllowlist, liveOwners) {
				msg := fmt.Sprintf("requester %q is no longer in allowlist/owners for %q; silent resume refused", reqActor, mandate.AgentName)
				return MandateVerificationResult{
					OK:                  false,
					AgentName:           mandate.AgentName,
					ReasonCode:          ReasonMandateAllowlistRemoved,
					Reason:              msg,
					RecordedFingerprint: basis.Fingerprint,
					CurrentFingerprint:  currentFP,
				}, errcode.ErrGateBlocked.WithMsg(msg)
			}
		}
		if currActor != "" && !IsActorAllowedForCodeFix(ev, liveAgentCfg.CodeFixAllowlist, liveOwners) {
			msg := fmt.Sprintf("actor %q is not in allowlist/owners for %q; silent resume refused", currActor, mandate.AgentName)
			return MandateVerificationResult{
				OK:                  false,
				AgentName:           mandate.AgentName,
				ReasonCode:          ReasonMandateAllowlistRemoved,
				Reason:              msg,
				RecordedFingerprint: basis.Fingerprint,
				CurrentFingerprint:  currentFP,
			}, errcode.ErrGateBlocked.WithMsg(msg)
		}
	}

	if reqActor != "" && actorInAnyExactList(reqActor, basis.CodeFixAllowlist, basis.OwnerIDs) &&
		!actorInAnyExactList(reqActor, liveAgentCfg.CodeFixAllowlist, liveOwners) {
		msg := fmt.Sprintf("requester %q was removed from allowlist/owners for %q; silent resume refused", reqActor, mandate.AgentName)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           mandate.AgentName,
			ReasonCode:          ReasonMandateAllowlistRemoved,
			Reason:              msg,
			RecordedFingerprint: basis.Fingerprint,
			CurrentFingerprint:  currentFP,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}
	if currActor != "" && actorInAnyExactList(currActor, basis.CodeFixAllowlist, basis.OwnerIDs) &&
		!actorInAnyExactList(currActor, liveAgentCfg.CodeFixAllowlist, liveOwners) {
		msg := fmt.Sprintf("actor %q was removed from allowlist/owners for %q; silent resume refused", currActor, mandate.AgentName)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           mandate.AgentName,
			ReasonCode:          ReasonMandateAllowlistRemoved,
			Reason:              msg,
			RecordedFingerprint: basis.Fingerprint,
			CurrentFingerprint:  currentFP,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}

	if len(basis.ToolsAllowlist) > 0 && len(liveAgentCfg.Tools) > 0 {
		liveTools := make(map[string]struct{}, len(liveAgentCfg.Tools))
		for _, tool := range normalizeSortedUnique(liveAgentCfg.Tools, true) {
			liveTools[tool] = struct{}{}
		}
		for _, origTool := range basis.ToolsAllowlist {
			if _, ok := liveTools[strings.ToLower(strings.TrimSpace(origTool))]; !ok {
				msg := fmt.Sprintf("tool %q removed from route %q allowlist; silent resume refused", origTool, mandate.AgentName)
				return MandateVerificationResult{
					OK:                  false,
					AgentName:           mandate.AgentName,
					ReasonCode:          ReasonMandatePrivilegeDowngraded,
					Reason:              msg,
					RecordedFingerprint: basis.Fingerprint,
					CurrentFingerprint:  currentFP,
				}, errcode.ErrGateBlocked.WithMsg(msg)
			}
		}
	}

	if basis.Fingerprint != "" && !ConstantTimeEqualHex(basis.Fingerprint, currentFP) {
		msg := fmt.Sprintf("route %q mandate fingerprint drifted (recorded=%s current=%s); silent resume refused", mandate.AgentName, basis.Fingerprint, currentFP)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           mandate.AgentName,
			ReasonCode:          ReasonMandateDrift,
			Reason:              msg,
			RecordedFingerprint: basis.Fingerprint,
			CurrentFingerprint:  currentFP,
		}, errcode.ErrFingerprintMismatch.WithMsg(msg)
	}

	return MandateVerificationResult{
		OK:                  true,
		AgentName:           mandate.AgentName,
		RecordedFingerprint: basis.Fingerprint,
		CurrentFingerprint:  currentFP,
	}, nil
}

// LookupAgentConfigCaseInsensitive finds an AgentConfig in agents by case-insensitive name or orchestrator target.
func LookupAgentConfigCaseInsensitive(agents map[string]config.AgentConfig, name string) (config.AgentConfig, bool) {
	_, ag, ok := LookupAgentConfigNamedCaseInsensitive(agents, name)
	return ag, ok
}

// LookupAgentConfigNamedCaseInsensitive finds an AgentConfig and its canonical key in agents by case-insensitive name or orchestrator target.
func LookupAgentConfigNamedCaseInsensitive(agents map[string]config.AgentConfig, name string) (string, config.AgentConfig, bool) {
	trimmed := strings.TrimSpace(name)
	if len(agents) == 0 || trimmed == "" {
		return "", config.AgentConfig{}, false
	}
	if ag, ok := agents[trimmed]; ok {
		return trimmed, ag, true
	}
	keys := make([]string, 0, len(agents))
	for k := range agents {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if strings.EqualFold(strings.TrimSpace(k), trimmed) {
			return k, agents[k], true
		}
	}
	for _, k := range keys {
		ag := agents[k]
		if strings.EqualFold(strings.TrimSpace(ag.OrchestratorTarget["agent"]), trimmed) ||
			strings.EqualFold(strings.TrimSpace(ag.OrchestratorTarget["role_key"]), trimmed) {
			return k, ag, true
		}
	}
	return "", config.AgentConfig{}, false
}

func normalizeSortedUnique(items []string, lower bool) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		t := strings.TrimSpace(item)
		if lower {
			t = strings.ToLower(t)
		}
		if t == "" {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// SLAThresholdAlert represents a single once-per-threshold SLA escalation alert for an external task.
type SLAThresholdAlert struct {
	TaskID         string          `json:"task_id"`
	ExternalID     string          `json:"external_id,omitempty"`
	AgentName      string          `json:"agent_name"`
	Channel        string          `json:"channel,omitempty"`
	Status         string          `json:"status"`
	Threshold      time.Duration   `json:"threshold"`
	ThresholdLabel string          `json:"threshold_label"`
	Elapsed        time.Duration   `json:"elapsed"`
	AlertKey       string          `json:"alert_key"`
	Severity       sdk.HealthState `json:"severity"`
	DMThreadID     string          `json:"dm_thread_id,omitempty"`
	Message        string          `json:"message"`
}

// SLAEvalResult summarizes one SLA evaluation pass across long-running external tasks.
type SLAEvalResult struct {
	Checked               int                 `json:"checked"`
	Alerts                []SLAThresholdAlert `json:"alerts,omitempty"`
	SkippedAlreadyAlerted int                 `json:"skipped_already_alerted"`
	Errors                []string            `json:"errors,omitempty"`
}

// SLAEvaluator evaluates long-running external tasks against configured SLA reminder thresholds
// (defaulting to 8m and 30m) and guarantees idempotent once-per-threshold delivery.
type SLAEvaluator struct {
	cfg             *config.Config
	cooldowns       store.AlertCooldownStore
	includeInternal bool

	mu   sync.Mutex
	sent map[string]struct{}
}

// NewSLAEvaluator constructs an SLAEvaluator backed by optional persistent AlertCooldownStore
// plus an in-memory once-per-threshold guard.
func NewSLAEvaluator(cfg *config.Config, cooldowns store.AlertCooldownStore) *SLAEvaluator {
	if store.IsNil(cooldowns) {
		cooldowns = nil
	}
	return &SLAEvaluator{
		cfg:       cfg,
		cooldowns: cooldowns,
		sent:      make(map[string]struct{}),
	}
}

// EvaluateTasks inspects tasks at reference time `now`, emitting at most one alert per
// crossed SLA threshold (e.g. 8m, 30m) for each long-running external task.
func (s *SLAEvaluator) EvaluateTasks(
	ctx context.Context,
	tasks []store.Task,
	now time.Time,
	sendFn func(context.Context, SLAThresholdAlert) error,
) (SLAEvalResult, error) {
	if s == nil {
		return SLAEvalResult{}, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	intervals := s.effectiveIntervals()
	if len(intervals) == 0 {
		return SLAEvalResult{}, nil
	}

	var res SLAEvalResult
	for _, task := range tasks {
		if IsTerminalStage2TaskStatus(task.Status) {
			continue
		}
		if !s.includeInternal && !isExternalSLATask(task) {
			continue
		}
		createdAt, err := ParseTaskCreatedAt(task.CreatedAt)
		if err != nil {
			continue
		}
		res.Checked++
		elapsed := now.Sub(createdAt)
		if task.PauseAccumulatedMS > 0 {
			elapsed -= time.Duration(task.PauseAccumulatedMS) * time.Millisecond
		}
		if strings.TrimSpace(task.PausedAt) != "" {
			if pausedAt, pErr := store.ParseTimestampFlexible(task.PausedAt); pErr == nil && now.After(pausedAt) {
				elapsed -= now.Sub(pausedAt)
			}
		}
		if elapsed < 0 {
			elapsed = 0
		}
		if elapsed < intervals[0] {
			continue
		}

		// Pick the highest crossed threshold so a task discovered at >=30m escalates directly
		// instead of spamming multiple staggered reminders at once.
		topIdx := -1
		for i, th := range intervals {
			if elapsed >= th {
				topIdx = i
			}
		}
		if topIdx < 0 {
			continue
		}
		topTh := intervals[topIdx]
		label := formatSLAThresholdLabel(topTh)
		alertKey := slaThresholdAlertKey(task.ID, label)

		alreadySent, checkErr := s.hasAlreadyAlerted(ctx, alertKey)
		if checkErr != nil {
			res.Errors = append(res.Errors, logger.RedactSecrets(checkErr.Error()))
			continue
		}
		if alreadySent {
			res.SkippedAlreadyAlerted++
			continue
		}

		sev := sdk.HealthWarning
		if topIdx == len(intervals)-1 && len(intervals) > 1 {
			sev = sdk.HealthDanger
		}
		alert := SLAThresholdAlert{
			TaskID:         task.ID,
			ExternalID:     task.ExternalID,
			AgentName:      task.AgentName,
			Channel:        task.Channel,
			Status:         task.Status,
			Threshold:      topTh,
			ThresholdLabel: label,
			Elapsed:        elapsed,
			AlertKey:       alertKey,
			Severity:       sev,
			Message:        s.formatOwnerSLAAlertMessage(task, label, elapsed, sev),
		}

		if sendFn != nil {
			if sendErr := sendFn(ctx, alert); sendErr != nil {
				redacted := logger.RedactSecrets(sendErr.Error())
				logger.Warn(ctx, "failed delivering SLA owner DM alert",
					zap.String("task_id", task.ID),
					zap.String("threshold", label),
					zap.String("error", redacted),
				)
				res.Errors = append(res.Errors, redacted)
				continue
			}
		}

		for i := 0; i <= topIdx; i++ {
			k := slaThresholdAlertKey(task.ID, formatSLAThresholdLabel(intervals[i]))
			s.markAlerted(ctx, k, fmt.Sprintf("task=%s status=%s elapsed=%s", task.ID, task.Status, elapsed.Truncate(time.Second)))
		}
		res.Alerts = append(res.Alerts, alert)
	}
	return res, nil
}

func (s *SLAEvaluator) effectiveIntervals() []time.Duration {
	if s.cfg != nil {
		return s.cfg.Scheduler.EffectiveSLAReminderIntervals()
	}
	return []time.Duration{8 * time.Minute, 30 * time.Minute}
}

func (s *SLAEvaluator) hasAlreadyAlerted(ctx context.Context, alertKey string) (bool, error) {
	s.mu.Lock()
	_, memSent := s.sent[alertKey]
	s.mu.Unlock()
	if memSent {
		return true, nil
	}
	if s.cooldowns != nil {
		should, err := s.cooldowns.ShouldSendAlert(ctx, alertKey, oncePerThresholdCooldown)
		if err != nil {
			return false, err
		}
		if !should {
			s.mu.Lock()
			s.sent[alertKey] = struct{}{}
			s.mu.Unlock()
			return true, nil
		}
	}
	return false, nil
}

func (s *SLAEvaluator) markAlerted(ctx context.Context, alertKey, summary string) {
	s.mu.Lock()
	s.sent[alertKey] = struct{}{}
	s.mu.Unlock()
	if s.cooldowns != nil {
		if err := s.cooldowns.MarkAlertSent(ctx, alertKey, summary); err != nil {
			logger.Warn(ctx, "failed recording SLA threshold alert cooldown",
				zap.String("alert_key", alertKey),
				zap.String("error", logger.RedactSecrets(err.Error())),
			)
		}
	}
}

func (s *SLAEvaluator) formatOwnerSLAAlertMessage(task store.Task, label string, elapsed time.Duration, sev sdk.HealthState) string {
	prefix := DefaultReplyPrefix
	if s.cfg != nil && strings.TrimSpace(s.cfg.Identity.ReplyPrefix) != "" {
		prefix = strings.TrimSpace(s.cfg.Identity.ReplyPrefix)
	}
	header := "SLA Reminder"
	if sev == sdk.HealthDanger {
		header = "SLA Escalation"
	}
	return fmt.Sprintf(
		"%s %s (%s): task %s (%s, channel=%s, status=%s) has been running for %s without completion.",
		prefix,
		header,
		label,
		task.ID,
		NonEmpty(task.AgentName, "-"),
		NonEmpty(task.Channel, "external"),
		NonEmpty(task.Status, "open"),
		elapsed.Truncate(time.Second),
	)
}

func isExternalSLATask(task store.Task) bool {
	if strings.TrimSpace(task.ExternalID) != "" || strings.TrimSpace(task.SourceRef) != "" {
		return true
	}
	ch := strings.ToLower(strings.TrimSpace(task.Channel))
	return ch != "" && ch != ControlChannelCLI
}

// ParseTaskCreatedAt parses a task's RFC3339Nano or RFC3339 created_at timestamp string.
func ParseTaskCreatedAt(raw string) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, errcode.ErrParamMissing.WithMsg("empty task created_at")
	}
	if t, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, trimmed)
}

func slaThresholdAlertKey(taskID, thresholdLabel string) string {
	return "sla:" + strings.TrimSpace(taskID) + ":" + strings.TrimSpace(thresholdLabel)
}

func formatSLAThresholdLabel(d time.Duration) string {
	if d >= time.Minute && d%time.Minute == 0 {
		return fmt.Sprintf("%dm", int64(d/time.Minute))
	}
	return d.String()
}
