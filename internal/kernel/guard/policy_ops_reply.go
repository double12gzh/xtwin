package guard

import (
	"fmt"
	"strings"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
)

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
		if strings.EqualFold(strings.TrimSpace(meta[MetaKeyIntent]), IntentDecision) {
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
