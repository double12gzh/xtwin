package guard

import (
	"context"
	"fmt"
	"strings"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// MetaKeyToolApprovalRequired marks DispatchResult metadata when a guarded tool call was intercepted.
	MetaKeyToolApprovalRequired = "tool_approval_required"
	// MetaKeyToolTargetFingerprint carries the deterministic target_fingerprint of an intercepted tool call.
	MetaKeyToolTargetFingerprint = "tool_target_fingerprint"
)

// ErrToolApprovalRequired indicates a guarded tool invocation was intercepted pending human approval.
var ErrToolApprovalRequired = errcode.New(2006, "tool_approval_required", "tool execution requires human approval")

// ToolApprovalRequiredError describes an intercepted tool invocation that requires operator approval
// before side effects may execute.
type ToolApprovalRequiredError struct {
	ToolName          string
	ArgsJSON          string
	TargetFingerprint string
	AgentName         string
	Channel           string
	ThreadID          string
	ToolCallID        string
	Executor          string
	ContinuationJSON  string
	Usage             *sdk.UsageMetrics
	ExternalID        string
}

// Error implements the error interface.
func (e *ToolApprovalRequiredError) Error() string {
	if e == nil || strings.TrimSpace(e.ToolName) == "" {
		return ErrToolApprovalRequired.Error()
	}
	return fmt.Sprintf("tool %q requires human approval", e.ToolName)
}

// Unwrap allows errors.Is(err, ErrToolApprovalRequired) to match.
func (e *ToolApprovalRequiredError) Unwrap() error {
	return ErrToolApprovalRequired
}

// ToolApprovalScopeMeta carries dispatch context used to compute deterministic tool_approval fingerprints.
type ToolApprovalScopeMeta struct {
	AgentName string
	Channel   string
	ThreadID  string
}

// ToolApprovalGrant authorizes one specific guarded tool invocation after human approval.
type ToolApprovalGrant struct {
	ApprovalID        string
	ToolName          string
	ArgsJSON          string
	TargetFingerprint string
	AgentName         string
	Channel           string
	ThreadID          string
}

// ToolApprovalResumeRequest carries the approved tool call and optional conversation snapshot
// needed to execute the guarded tool once and resume completion.
type ToolApprovalResumeRequest struct {
	ApprovalID        string
	TargetFingerprint string
	AgentName         string
	Channel           string
	ThreadID          string
	ToolName          string
	ArgsJSON          string
	ToolCallID        string
	ContinuationJSON  string
	ActorID           string
	RequestID         string
}

// ToolApprovalResumeResult reports the outcome of executing an approved tool call
// and any resumed executor turn.
type ToolApprovalResumeResult struct {
	ToolName             string                     `json:"tool_name"`
	ToolOutput           string                     `json:"tool_output"`
	ToolIsError          bool                       `json:"tool_is_error,omitempty"`
	Resumed              bool                       `json:"resumed,omitempty"`
	ContinuationError    string                     `json:"continuation_error,omitempty"`
	Dispatch             sdk.DispatchResult         `json:"dispatch"`
	NextApprovalRequired *ToolApprovalPendingTarget `json:"next_approval_required,omitempty"`
}

// ToolApprovalPendingTarget describes a subsequent guarded tool call encountered while resuming.
type ToolApprovalPendingTarget struct {
	ToolName          string            `json:"tool_name"`
	ArgsJSON          string            `json:"args_json"`
	TargetFingerprint string            `json:"target_fingerprint"`
	ToolCallID        string            `json:"tool_call_id,omitempty"`
	ContinuationJSON  string            `json:"continuation_json,omitempty"`
	Metadata          map[string]string `json:"metadata,omitempty"`
}

// ToolApprovalResumer is an optional Executor extension capable of executing a single
// approved tool call and resuming any suspended multi-turn conversation.
type ToolApprovalResumer interface {
	ResumeApprovedTool(ctx context.Context, req ToolApprovalResumeRequest) (ToolApprovalResumeResult, error)
}

type (
	toolApprovalGrantKey       struct{}
	requireApprovalToolsCtxKey struct{}
)

// WithToolApprovalGrant attaches an approved single-tool execution grant to ctx.
func WithToolApprovalGrant(ctx context.Context, grant ToolApprovalGrant) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, toolApprovalGrantKey{}, grant)
}

// ToolApprovalGrantFromContext retrieves any single-tool execution grant attached to ctx.
func ToolApprovalGrantFromContext(ctx context.Context) (ToolApprovalGrant, bool) {
	if ctx == nil {
		return ToolApprovalGrant{}, false
	}
	grant, ok := ctx.Value(toolApprovalGrantKey{}).(ToolApprovalGrant)
	return grant, ok
}

// WithRequireApprovalTools attaches effective require_approval_tools patterns to ctx.
func WithRequireApprovalTools(ctx context.Context, patterns []string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	cp := make([]string, 0, len(patterns))
	for _, pat := range patterns {
		if clean := strings.TrimSpace(pat); clean != "" {
			cp = append(cp, clean)
		}
	}
	return context.WithValue(ctx, requireApprovalToolsCtxKey{}, cp)
}

// RequireApprovalToolsFromContext retrieves any require_approval_tools patterns attached to ctx.
func RequireApprovalToolsFromContext(ctx context.Context) ([]string, bool) {
	if ctx == nil {
		return nil, false
	}
	patterns, ok := ctx.Value(requireApprovalToolsCtxKey{}).([]string)
	return patterns, ok
}

// ComputeToolApprovalFingerprint returns the canonical 32-char lowercase hex target fingerprint
// for a tool_approval request over agent, channel, thread, toolName, and argsJSON.
func ComputeToolApprovalFingerprint(agentName, channel, threadID, toolName, argsJSON string) string {
	return store.ComputeToolApprovalTargetFingerprint(agentName, channel, threadID, toolName, argsJSON)
}

// IsToolApprovalGrantValid reports whether grant authorizes calling (qualifiedName, argsJSON)
// within scopeMeta.
func IsToolApprovalGrantValid(grant ToolApprovalGrant, scopeMeta ToolApprovalScopeMeta, qualifiedName, argsJSON string) bool {
	if strings.TrimSpace(grant.ApprovalID) == "" {
		return false
	}
	if strings.TrimSpace(grant.ToolName) != strings.TrimSpace(qualifiedName) {
		return false
	}
	if store.CanonicalToolArgsJSON(grant.ArgsJSON) != store.CanonicalToolArgsJSON(argsJSON) {
		return false
	}
	if strings.TrimSpace(grant.TargetFingerprint) != "" {
		agent := NonEmpty(strings.TrimSpace(scopeMeta.AgentName), strings.TrimSpace(grant.AgentName))
		channel := NonEmpty(strings.TrimSpace(scopeMeta.Channel), strings.TrimSpace(grant.Channel))
		threadID := NonEmpty(strings.TrimSpace(scopeMeta.ThreadID), strings.TrimSpace(grant.ThreadID))
		expectedFP := ComputeToolApprovalFingerprint(agent, channel, threadID, qualifiedName, argsJSON)
		if !ConstantTimeEqualHex(grant.TargetFingerprint, expectedFP) {
			return false
		}
	}
	return true
}
