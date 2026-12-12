package guard

import (
	"sort"
	"strings"

	"github.com/double12gzh/xtwin/internal/config"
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
	// MetaKeyIntent stores the classified Stage-2 intent in dispatch or event metadata.
	MetaKeyIntent = "intent"
	// MetaKeyResolvedEnv stores the resolved target environment in dispatch metadata.
	MetaKeyResolvedEnv = "resolved_env"
	// MetaKeyForceNewTask marks dispatch/admission metadata to start a fresh task rather than reusing an active one.
	MetaKeyForceNewTask = "force_new_task"
	// MetaKeyAwaitingClueResumed marks dispatch metadata resumed from an awaiting-clue reply.
	MetaKeyAwaitingClueResumed = "awaiting_clue_resumed"
)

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
