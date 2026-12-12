package guard

import (
	"strings"

	"github.com/double12gzh/xtwin/pkg/sdk"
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
		src := strings.ToLower(strings.TrimSpace(ev.Metadata[sdk.MetaKeySourceKind]))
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
