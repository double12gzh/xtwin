package sdk

import (
	"fmt"
	"path"
	"strings"
)

// Canonical risk level constants for scoped approval allowlist rules.
const (
	ApprovalRiskLow      = "low"
	ApprovalRiskMedium   = "medium"
	ApprovalRiskHigh     = "high"
	ApprovalRiskCritical = "critical"
)

// ApprovalAllowCandidate carries the normalized fields evaluated when deciding
// whether an approval or proposed allowlist rule is eligible for scoped auto-allow.
type ApprovalAllowCandidate struct {
	Kind      string
	AgentName string
	Subject   string
	Prompt    string
	ToolName  string
	RiskLevel string
	Options   []string
	Metadata  map[string]string
}

// ApprovalAllowEligibility reports the strict eligibility verdict and resolved risk tier.
type ApprovalAllowEligibility struct {
	Eligible    bool   `json:"eligible"`
	RiskLevel   string `json:"risk_level"`
	ToolPattern string `json:"tool_pattern,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// NormalizeAllowRuleRisk validates and normalizes a risk tier for allowlist storage.
// Only "low" and "medium" are valid; any other value returns ("", false).
func NormalizeAllowRuleRisk(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ApprovalRiskLow:
		return ApprovalRiskLow, true
	case ApprovalRiskMedium:
		return ApprovalRiskMedium, true
	default:
		return "", false
	}
}

// AllowRuleRiskCovers reports whether a rule's maxRisk permits an action at actionRisk.
// Only low and medium risks are ever covered; high/critical/unknown are always false.
func AllowRuleRiskCovers(maxRisk, actionRisk string) bool {
	maxNorm, okMax := NormalizeAllowRuleRisk(maxRisk)
	actNorm, okAct := NormalizeAllowRuleRisk(actionRisk)
	if !okMax || !okAct {
		return false
	}
	if maxNorm == ApprovalRiskLow {
		return actNorm == ApprovalRiskLow
	}
	return actNorm == ApprovalRiskLow || actNorm == ApprovalRiskMedium
}

// MatchAllowToolPattern matches a concrete toolName against a scoped allowlist toolPattern.
// Matching is case-insensitive and supports glob wildcards (e.g. "node__git_*"), while
// explicitly rejecting bare catch-all patterns such as "*" or "**".
func MatchAllowToolPattern(pattern, toolName string) bool {
	pat := strings.ToLower(strings.TrimSpace(pattern))
	name := strings.ToLower(strings.TrimSpace(toolName))
	if pat == "" || name == "" || isBareWildcardPattern(pat) {
		return false
	}
	if pat == name {
		return true
	}
	if strings.ContainsAny(pat, "*?[") {
		matched, err := path.Match(pat, name)
		return err == nil && matched
	}
	return false
}

func isBareWildcardPattern(pat string) bool {
	trimmed := strings.TrimSpace(pat)
	if trimmed == "" {
		return true
	}
	for _, r := range trimmed {
		if r != '*' && r != '?' && r != ' ' {
			return false
		}
	}
	return true
}

// forbiddenAllowActionKinds lists approval kinds that are NEVER eligible for auto-allow rules.
var forbiddenAllowActionKinds = map[string]string{
	ApprovalKindDraftReply:   "external draft_reply broadcasts are never eligible for auto-allow",
	ApprovalKindDecisionGate: "decision_gate escalations require explicit human choice",
	ApprovalKindKBPromote:    "kb_promote mutations require explicit human review",
	ApprovalKindKBGraduate:   "kb_graduate skill pack promotions require explicit human review",
	"deploy":                 "deploy actions are high-risk and never eligible for auto-allow",
	"release":                "release actions are high-risk and never eligible for auto-allow",
	"rollback":               "rollback actions are high-risk and never eligible for auto-allow",
	"delete":                 "delete actions are destructive and never eligible for auto-allow",
	"gate_change":            "gate_change permission mutations are never eligible for auto-allow",
	"policy_change":          "policy_change permission mutations are never eligible for auto-allow",
	"permission_change":      "permission_change actions are never eligible for auto-allow",
	"broadcast":              "external broadcast actions are never eligible for auto-allow",
	"menu":                   "menu cards are not approval actions",
}

// forbiddenAllowTokens identifies destructive, external-broadcast, permission-mutating,
// release/deploy, or arbitrary shell execution tokens in tool names or subjects.
var forbiddenAllowTokens = []string{
	"deploy",
	"release",
	"rollback",
	"delete",
	"remove",
	"destroy",
	"drop_table",
	"truncate",
	"purge",
	"wipe",
	"kill",
	"terminate",
	"shutdown",
	"reboot",
	"chmod",
	"chown",
	"sudo",
	"grant",
	"revoke",
	"permission",
	"rbac",
	"iam",
	"gate_change",
	"policy_change",
	"broadcast",
	"publish",
	"send_email",
	"send_message",
	"post_message",
	"force_push",
	"git_push",
	"merge_pr",
	"shell",
	"bash",
	"exec_cmd",
	"run_command",
	"eval",
	"credential",
	"rotate_secret",
}

// forbiddenAllowPhrases catches multi-word high-risk/destructive intent phrases in free text.
var forbiddenAllowPhrases = []string{
	"rm -rf",
	"rm -r ",
	"drop table",
	"drop database",
	"truncate table",
	"force push",
	"push --force",
	"git push",
	"git reset --hard",
	"gate change",
	"change gate",
	"pause gate",
	"disable gate",
	"broadcast to",
	"send to all",
	"notify all",
	"migrate down",
	"production deploy",
	"deploy to prod",
	"deploy prod",
	"release to prod",
	"delete user",
	"delete account",
	"grant admin",
	"revoke access",
	"change permission",
	"modify permission",
}

// lowRiskReadTokens identifies read-only / diagnostic tool or task tokens.
var lowRiskReadTokens = []string{
	"read",
	"get",
	"list",
	"search",
	"find",
	"fetch",
	"status",
	"diff",
	"log",
	"logs",
	"inspect",
	"describe",
	"show",
	"check",
	"view",
	"query",
	"stat",
	"cat",
	"head",
	"tail",
	"grep",
	"ping",
	"health",
	"info",
	"count",
	"metrics",
	"trace",
	"summarize",
	"triage",
	"explain",
	"analyze",
	"report",
}

// EvaluateApprovalAllowSimilar enforces the core security invariant for scoped auto-allow rules:
// ONLY low or medium risk actions of allowed kinds (task_dispatch, tool_approval) that are NOT
// high-risk, destructive, external-broadcast, permission-mutating, or release/deploy are eligible.
func EvaluateApprovalAllowSimilar(cand ApprovalAllowCandidate) ApprovalAllowEligibility {
	kind := strings.ToLower(strings.TrimSpace(cand.Kind))
	if kind == "" {
		kind = ApprovalKindTaskDispatch
	}
	if reason, forbidden := forbiddenAllowActionKinds[kind]; forbidden {
		return ApprovalAllowEligibility{
			Eligible:  false,
			RiskLevel: ApprovalRiskHigh,
			Reason:    reason,
		}
	}
	if kind != ApprovalKindTaskDispatch && kind != ApprovalKindToolApproval {
		return ApprovalAllowEligibility{
			Eligible:  false,
			RiskLevel: ApprovalRiskHigh,
			Reason:    fmt.Sprintf("approval kind %q is not eligible for auto-allow", kind),
		}
	}
	if len(cand.Options) > 0 {
		return ApprovalAllowEligibility{
			Eligible:  false,
			RiskLevel: ApprovalRiskHigh,
			Reason:    "multi-option interactive approvals are not eligible for auto-allow",
		}
	}

	explicitRisk := strings.ToLower(strings.TrimSpace(cand.RiskLevel))
	if explicitRisk == "" && cand.Metadata != nil {
		explicitRisk = strings.ToLower(strings.TrimSpace(cand.Metadata[MetaKeyRiskLevel]))
		if explicitRisk == "" {
			explicitRisk = strings.ToLower(strings.TrimSpace(cand.Metadata["risk"]))
		}
	}
	switch explicitRisk {
	case ApprovalRiskHigh, ApprovalRiskCritical, "xhigh", "severe", "danger":
		norm := ApprovalRiskHigh
		if explicitRisk == ApprovalRiskCritical {
			norm = ApprovalRiskCritical
		}
		return ApprovalAllowEligibility{
			Eligible:  false,
			RiskLevel: norm,
			Reason:    fmt.Sprintf("risk level %q is forbidden for auto-allow rules", explicitRisk),
		}
	case "", ApprovalRiskLow, ApprovalRiskMedium:
		// Continue to invariant checks below; explicit low/medium can never bypass forbidden actions.
	default:
		return ApprovalAllowEligibility{
			Eligible:  false,
			RiskLevel: ApprovalRiskHigh,
			Reason:    fmt.Sprintf("unrecognized risk level %q is rejected (fail-closed)", explicitRisk),
		}
	}

	toolName := strings.TrimSpace(cand.ToolName)
	if toolName == "" && cand.Metadata != nil {
		toolName = strings.TrimSpace(cand.Metadata[MetaKeyToolName])
	}

	if kind == ApprovalKindToolApproval {
		if toolName == "" || isBareWildcardPattern(toolName) {
			return ApprovalAllowEligibility{
				Eligible:  false,
				RiskLevel: ApprovalRiskHigh,
				Reason:    "tool_approval requires a concrete scoped tool name or pattern",
			}
		}
		if tok, hit := findForbiddenAllowToken(toolName); hit {
			return ApprovalAllowEligibility{
				Eligible:  false,
				RiskLevel: ApprovalRiskHigh,
				Reason:    fmt.Sprintf("tool %q matches forbidden high-risk capability %q", toolName, tok),
			}
		}
	}

	// Check subject and prompt for destructive / release / deploy / broadcast / permission-mutating intent.
	combinedText := strings.TrimSpace(cand.Subject + " " + cand.Prompt)
	if reason, hit := findForbiddenTextSignal(combinedText); hit {
		return ApprovalAllowEligibility{
			Eligible:  false,
			RiskLevel: ApprovalRiskHigh,
			Reason:    reason,
		}
	}

	// Check intent metadata for high-risk intents.
	if cand.Metadata != nil {
		intent := strings.ToLower(strings.TrimSpace(cand.Metadata["intent"]))
		switch intent {
		case "deploy", "release", "rollback", "delete", "gate_change", "code_fix", "broadcast":
			return ApprovalAllowEligibility{
				Eligible:  false,
				RiskLevel: ApprovalRiskHigh,
				Reason:    fmt.Sprintf("intent %q is not eligible for auto-allow", intent),
			}
		}
	}

	resolvedRisk := explicitRisk
	if resolvedRisk == "" {
		resolvedRisk = inferSafeRiskTier(kind, toolName, combinedText, cand.Metadata)
	}
	if _, ok := NormalizeAllowRuleRisk(resolvedRisk); !ok {
		return ApprovalAllowEligibility{
			Eligible:  false,
			RiskLevel: ApprovalRiskHigh,
			Reason:    "resolved risk tier is not low or medium",
		}
	}

	out := ApprovalAllowEligibility{
		Eligible:  true,
		RiskLevel: resolvedRisk,
	}
	if kind == ApprovalKindToolApproval {
		out.ToolPattern = toolName
	}
	return out
}

// ValidateApprovalAllowRule validates parameters before persisting an approval_allow_rules row.
// Hard-rejects high/critical risk, forbidden action kinds, bare wildcards, or forbidden tool patterns.
func ValidateApprovalAllowRule(agent, actionKind, toolPattern, maxRisk string) error {
	if strings.TrimSpace(agent) == "" {
		return fmt.Errorf("agent is required for approval allow rule")
	}
	kind := strings.ToLower(strings.TrimSpace(actionKind))
	if kind == "" {
		return fmt.Errorf("action_kind is required for approval allow rule")
	}
	if reason, forbidden := forbiddenAllowActionKinds[kind]; forbidden {
		return fmt.Errorf("%s", reason)
	}
	if kind != ApprovalKindTaskDispatch && kind != ApprovalKindToolApproval {
		return fmt.Errorf("action_kind %q is not allowed for auto-allow rules", actionKind)
	}
	if _, ok := NormalizeAllowRuleRisk(maxRisk); !ok {
		return fmt.Errorf("max_risk %q is forbidden; only low or medium is allowed", maxRisk)
	}
	pat := strings.TrimSpace(toolPattern)
	if kind == ApprovalKindToolApproval {
		if pat == "" || isBareWildcardPattern(pat) {
			return fmt.Errorf("tool_pattern must be a non-empty scoped pattern for tool_approval")
		}
		if tok, hit := findForbiddenAllowToken(pat); hit {
			return fmt.Errorf("tool_pattern %q matches forbidden high-risk capability %q", pat, tok)
		}
	} else if pat != "" {
		if isBareWildcardPattern(pat) {
			return fmt.Errorf("bare wildcard tool_pattern %q is forbidden", pat)
		}
		if tok, hit := findForbiddenAllowToken(pat); hit {
			return fmt.Errorf("tool_pattern %q matches forbidden high-risk capability %q", pat, tok)
		}
	}
	return nil
}

func inferSafeRiskTier(kind, toolName, combinedText string, meta map[string]string) string {
	if meta != nil && strings.EqualFold(strings.TrimSpace(meta["read_only"]), "true") {
		return ApprovalRiskLow
	}
	if kind == ApprovalKindToolApproval {
		if containsAnyToken(toolName, lowRiskReadTokens) {
			return ApprovalRiskLow
		}
		return ApprovalRiskMedium
	}
	if containsAnyToken(combinedText, lowRiskReadTokens) {
		return ApprovalRiskLow
	}
	return ApprovalRiskMedium
}

func findForbiddenAllowToken(raw string) (string, bool) {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" {
		return "", false
	}
	tokens := splitIdentifierTokens(lower)
	tokenSet := make(map[string]struct{}, len(tokens))
	for _, tok := range tokens {
		tokenSet[tok] = struct{}{}
	}
	for _, forb := range forbiddenAllowTokens {
		if strings.Contains(forb, "_") {
			if strings.Contains(lower, forb) {
				return forb, true
			}
			continue
		}
		if _, ok := tokenSet[forb]; ok {
			return forb, true
		}
	}
	return "", false
}

func findForbiddenTextSignal(raw string) (string, bool) {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" {
		return "", false
	}
	for _, phrase := range forbiddenAllowPhrases {
		if strings.Contains(lower, phrase) {
			return fmt.Sprintf("action matches forbidden high-risk phrase %q", phrase), true
		}
	}
	if tok, hit := findForbiddenAllowToken(lower); hit {
		return fmt.Sprintf("action matches forbidden high-risk keyword %q", tok), true
	}
	return "", false
}

func containsAnyToken(raw string, candidates []string) bool {
	tokens := splitIdentifierTokens(strings.ToLower(raw))
	if len(tokens) == 0 {
		return false
	}
	set := make(map[string]struct{}, len(tokens))
	for _, tok := range tokens {
		set[tok] = struct{}{}
	}
	for _, c := range candidates {
		if _, ok := set[c]; ok {
			return true
		}
	}
	return false
}

func splitIdentifierTokens(s string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return out
}
