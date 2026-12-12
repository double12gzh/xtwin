package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/double12gzh/xtwin/internal/adapters/executil"
)

const (
	permOutcomeSelected  = "selected"
	permOutcomeCancelled = "cancelled"

	permOptionAllowOnce    = "allow_once"
	permOptionAllowAlways  = "allow_always"
	permOptionRejectOnce   = "reject_once"
	permOptionRejectAlways = "reject_always"
)

type permissionRequestParams struct {
	SessionID      string             `json:"sessionId,omitempty"`
	SessionIDSnake string             `json:"session_id,omitempty"`
	ToolCall       permissionToolCall `json:"toolCall"`
	Options        []permissionOption `json:"options,omitempty"`
}

type permissionToolCall struct {
	ToolCallID    string          `json:"toolCallId,omitempty"`
	ToolCallSnake string          `json:"tool_call_id,omitempty"`
	Title         string          `json:"title,omitempty"`
	Name          string          `json:"name,omitempty"`
	ToolName      string          `json:"toolName,omitempty"`
	Kind          string          `json:"kind,omitempty"`
	RawInput      json.RawMessage `json:"rawInput,omitempty"`
}

func (t permissionToolCall) resolvedID() string {
	return executil.FirstNonEmpty(t.ToolCallID, t.ToolCallSnake)
}

func (t permissionToolCall) resolvedName() string {
	return executil.FirstNonEmpty(t.ToolName, t.Name, t.Title, t.Kind, t.resolvedID(), "unknown_tool")
}

type permissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name,omitempty"`
	Kind     string `json:"kind,omitempty"`
}

type permissionResponseResult struct {
	Outcome permissionOutcome `json:"outcome"`
}

type permissionOutcome struct {
	Outcome  string `json:"outcome"`
	OptionID string `json:"optionId,omitempty"`
}

// PermissionRequestContext describes a single ACP session/request_permission call
// evaluated by XTwin's permission policy or an optional custom PermissionDecider.
type PermissionRequestContext struct {
	SessionID string
	ToolCall  permissionToolCall
	Options   []permissionOption
	ReadOnly  bool
	ToolName  string
	ToolKind  string
}

// PermissionDecision captures whether a tool permission request is approved or denied.
type PermissionDecision struct {
	Allow    bool
	OptionID string
	Reason   string
	ToolName string
	ToolKind string
}

// PermissionDenial records a denied ACP permission request for audit and result metadata.
type PermissionDenial struct {
	ToolCallID string `json:"tool_call_id,omitempty"`
	ToolName   string `json:"tool_name"`
	ToolKind   string `json:"tool_kind,omitempty"`
	Reason     string `json:"reason"`
}

// PermissionDecider can override default permission policy decisions (for interactive gates or tests).
// Returning handled=false falls back to XTwin's built-in policy evaluator.
type PermissionDecider func(ctx context.Context, req PermissionRequestContext) (dec PermissionDecision, handled bool)

type permissionPolicy struct {
	readOnly       bool
	approvalMode   string
	toolsAllowlist []string
	excludeTools   []string
	toolBoundary   []string
	decider        PermissionDecider
}

func (p permissionPolicy) evaluate(ctx context.Context, req permissionRequestParams) PermissionDecision {
	toolName := req.ToolCall.resolvedName()
	toolKind := strings.ToLower(strings.TrimSpace(req.ToolCall.Kind))

	if p.decider != nil {
		dec, handled := p.decider(ctx, PermissionRequestContext{
			SessionID: executil.FirstNonEmpty(req.SessionID, req.SessionIDSnake),
			ToolCall:  req.ToolCall,
			Options:   req.Options,
			ReadOnly:  p.readOnly,
			ToolName:  toolName,
			ToolKind:  toolKind,
		})
		if handled {
			if dec.ToolName == "" {
				dec.ToolName = toolName
			}
			if dec.ToolKind == "" {
				dec.ToolKind = toolKind
			}
			if dec.Allow && dec.OptionID == "" {
				dec.OptionID = selectAllowOptionID(req.Options)
			}
			if !dec.Allow && dec.OptionID == "" {
				dec.OptionID = selectRejectOptionID(req.Options)
			}
			return dec
		}
	}

	mode := strings.ToLower(strings.TrimSpace(p.approvalMode))
	switch mode {
	case "deny", "deny_all", "deny-all":
		return denyPermission(req.Options, toolName, toolKind, "approval_mode=deny_all blocks tool permission requests")
	case "interactive", "always-ask":
		return denyPermission(req.Options, toolName, toolKind, fmt.Sprintf("approval_mode=%s requires interactive approval", mode))
	}

	if matchesToolPattern(p.excludeTools, toolName, toolKind) {
		return denyPermission(req.Options, toolName, toolKind, fmt.Sprintf("tool %q is blocked by exclude_tools", toolName))
	}

	if p.toolBoundary != nil && !matchesToolPattern(p.toolBoundary, toolName, toolKind) {
		return denyPermission(req.Options, toolName, toolKind, fmt.Sprintf("tool %q exceeds configured tool_boundary", toolName))
	}

	if len(p.toolsAllowlist) > 0 && !matchesToolPattern(p.toolsAllowlist, toolName, toolKind) {
		return denyPermission(req.Options, toolName, toolKind, fmt.Sprintf("tool %q is outside tools_allowlist", toolName))
	}

	effectiveReadOnly := p.readOnly || mode == "read_only" || mode == "read-only"
	if effectiveReadOnly && !isReadOnlyToolPermission(toolKind, toolName) {
		return denyPermission(req.Options, toolName, toolKind, fmt.Sprintf("mutating tool %q (kind=%q) is forbidden in read-only mode", toolName, toolKind))
	}

	allowOpt := selectAllowOptionID(req.Options)
	if allowOpt == "" {
		return denyPermission(req.Options, toolName, toolKind, "no allow option offered in ACP permission request")
	}
	return PermissionDecision{
		Allow:    true,
		OptionID: allowOpt,
		ToolName: toolName,
		ToolKind: toolKind,
	}
}

func denyPermission(options []permissionOption, toolName, toolKind, reason string) PermissionDecision {
	return PermissionDecision{
		Allow:    false,
		OptionID: selectRejectOptionID(options),
		Reason:   reason,
		ToolName: toolName,
		ToolKind: toolKind,
	}
}

func (d PermissionDecision) toRPCResult() permissionResponseResult {
	if d.Allow && d.OptionID != "" {
		return permissionResponseResult{
			Outcome: permissionOutcome{
				Outcome:  permOutcomeSelected,
				OptionID: d.OptionID,
			},
		}
	}
	if d.OptionID != "" {
		return permissionResponseResult{
			Outcome: permissionOutcome{
				Outcome:  permOutcomeSelected,
				OptionID: d.OptionID,
			},
		}
	}
	return permissionResponseResult{
		Outcome: permissionOutcome{
			Outcome: permOutcomeCancelled,
		},
	}
}

func selectAllowOptionID(options []permissionOption) string {
	for _, opt := range options {
		if strings.EqualFold(strings.TrimSpace(opt.Kind), permOptionAllowOnce) && opt.OptionID != "" {
			return opt.OptionID
		}
	}
	for _, opt := range options {
		if strings.EqualFold(strings.TrimSpace(opt.Kind), permOptionAllowAlways) && opt.OptionID != "" {
			return opt.OptionID
		}
	}
	for _, opt := range options {
		if strings.Contains(strings.ToLower(opt.OptionID), "allow") && opt.OptionID != "" {
			return opt.OptionID
		}
	}
	return ""
}

func selectRejectOptionID(options []permissionOption) string {
	for _, opt := range options {
		if strings.EqualFold(strings.TrimSpace(opt.Kind), permOptionRejectOnce) && opt.OptionID != "" {
			return opt.OptionID
		}
	}
	for _, opt := range options {
		if strings.EqualFold(strings.TrimSpace(opt.Kind), permOptionRejectAlways) && opt.OptionID != "" {
			return opt.OptionID
		}
	}
	for _, opt := range options {
		low := strings.ToLower(opt.OptionID)
		if (strings.Contains(low, "reject") || strings.Contains(low, "deny")) && opt.OptionID != "" {
			return opt.OptionID
		}
	}
	return ""
}

var readOnlyToolKinds = map[string]struct{}{
	"read":   {},
	"search": {},
	"think":  {},
	"fetch":  {},
}

var readOnlyToolNames = map[string]struct{}{
	"read":         {},
	"read_file":    {},
	"view":         {},
	"cat":          {},
	"search":       {},
	"grep":         {},
	"find":         {},
	"glob":         {},
	"ls":           {},
	"list":         {},
	"list_dir":     {},
	"think":        {},
	"fetch":        {},
	"web_fetch":    {},
	"web_search":   {},
	"git_status":   {},
	"git_diff":     {},
	"git_log":      {},
	"inspect":      {},
	"read_symbols": {},
}

var mutatingToolKeywords = []string{
	"write",
	"edit",
	"patch",
	"delete",
	"remove",
	"unlink",
	"mkdir",
	"rmdir",
	"move",
	"rename",
	"bash",
	"shell",
	"exec",
	"execute",
	"terminal",
	"command",
	"run_",
	"create_",
	"apply_",
	"rm ",
	"mv ",
	"cp ",
}

func isReadOnlyToolPermission(toolKind, toolName string) bool {
	if isMutatingToolName(toolName) {
		return false
	}
	if _, ok := readOnlyToolKinds[toolKind]; ok {
		return true
	}
	lowerName := strings.ToLower(strings.TrimSpace(toolName))
	if _, ok := readOnlyToolNames[lowerName]; ok {
		return true
	}
	return false
}

func isMutatingToolName(toolName string) bool {
	lower := strings.ToLower(strings.TrimSpace(toolName))
	if lower == "" {
		return true
	}
	for _, kw := range mutatingToolKeywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func matchesToolPattern(patterns []string, toolName, toolKind string) bool {
	if len(patterns) == 0 {
		return false
	}
	lowerName := strings.ToLower(strings.TrimSpace(toolName))
	lowerKind := strings.ToLower(strings.TrimSpace(toolKind))
	for _, rawPat := range patterns {
		pat := strings.ToLower(strings.TrimSpace(rawPat))
		if pat == "" {
			continue
		}
		if pat == "*" {
			return true
		}
		if strings.HasSuffix(pat, "__*") && len(pat) > len("__*") {
			prefix := strings.TrimSuffix(pat, "*")
			if strings.HasPrefix(lowerName, prefix) {
				return true
			}
			continue
		}
		if lowerName == pat || (lowerKind != "" && lowerKind == pat) {
			return true
		}
		// Match leading verb/tool identifier when title is descriptive (e.g. "Read main.go" matches "read").
		if strings.HasPrefix(lowerName, pat+" ") || strings.HasPrefix(lowerName, pat+":") {
			return true
		}
	}
	return false
}
