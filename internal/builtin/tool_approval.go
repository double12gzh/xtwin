package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// ErrToolApprovalRequired indicates a guarded tool call was intercepted pending human approval.
var ErrToolApprovalRequired = guard.ErrToolApprovalRequired

// ToolApprovalRequiredError describes an intercepted tool invocation that requires human approval.
type ToolApprovalRequiredError = guard.ToolApprovalRequiredError

var _ guard.ToolApprovalResumer = (*OpenAIExecutor)(nil)

type toolApprovalContinuation struct {
	Request            sdk.DispatchRequest `json:"request"`
	Messages           []chatMessage       `json:"messages"`
	PendingToolCall    openAIToolCall      `json:"pending_tool_call"`
	RemainingToolCalls []openAIToolCall    `json:"remaining_tool_calls,omitempty"`
	Round              int                 `json:"round"`
	ToolsUsed          []string            `json:"tools_used,omitempty"`
	ToolCount          int                 `json:"tool_count"`
	InstructionsHash   string              `json:"instructions_hash,omitempty"`
	LastID             string              `json:"last_id,omitempty"`
	Model              string              `json:"model,omitempty"`
	Provider           string              `json:"provider,omitempty"`
	Usage              *sdk.UsageMetrics   `json:"usage,omitempty"`
}

func (o *OpenAIExecutor) resolveRequireApprovalTools(ctx context.Context, agentName string) []string {
	var merged []string
	seen := make(map[string]struct{})
	add := func(pat string) {
		clean := strings.TrimSpace(pat)
		if clean == "" {
			return
		}
		if _, dup := seen[clean]; dup {
			return
		}
		seen[clean] = struct{}{}
		merged = append(merged, clean)
	}
	if ctxPatterns, ok := guard.RequireApprovalToolsFromContext(ctx); ok {
		for _, pat := range ctxPatterns {
			add(pat)
		}
	}
	if o != nil && o.fullCfg != nil {
		for _, pat := range o.fullCfg.EffectiveRequireApprovalTools(agentName) {
			add(pat)
		}
	} else if o != nil {
		for _, pat := range o.cfg.RequireApprovalTools {
			add(pat)
		}
	}
	return merged
}

func sanitizeContinuationRequest(req sdk.DispatchRequest) sdk.DispatchRequest {
	if len(req.Metadata) == 0 {
		return req
	}
	cpMeta := make(map[string]string, len(req.Metadata))
	for k, v := range req.Metadata {
		if k == config.MetaKeyOutboxAuthToken || k == config.MetaKeyWorkerBinDir || k == guard.MetaTrustedControlPlane {
			continue
		}
		cpMeta[k] = v
	}
	req.Metadata = cpMeta
	return req
}

func formatToolCallOutput(callRes sdk.ToolCallResult, callErr error) string {
	toolOut := callRes.Content
	if callErr != nil {
		toolOut = "tool error: " + logger.RedactSecrets(callErr.Error())
	} else if callRes.IsError {
		toolOut = "tool returned error: " + logger.RedactSecrets(toolOut)
	}
	if len(toolOut) > maxToolOutputLen {
		toolOut = truncateUTF8Bytes(toolOut, maxToolOutputLen, "\n...[truncated]")
	}
	return toolOut
}

func (o *OpenAIExecutor) buildPendingToolApprovalResult(
	req sdk.DispatchRequest,
	msgs []chatMessage,
	tc openAIToolCall,
	remaining []openAIToolCall,
	round int,
	toolsUsed []string,
	toolCount int,
	instructionsHash string,
	lastID string,
	winning resolvedProvider,
	totalUsage *sdk.UsageMetrics,
	aprErr *guard.ToolApprovalRequiredError,
	start time.Time,
) (sdk.DispatchResult, *guard.ToolApprovalRequiredError) {
	cont := toolApprovalContinuation{
		Request:            sanitizeContinuationRequest(req),
		Messages:           append([]chatMessage(nil), msgs...),
		PendingToolCall:    tc,
		RemainingToolCalls: append([]openAIToolCall(nil), remaining...),
		Round:              round,
		ToolsUsed:          append([]string(nil), toolsUsed...),
		ToolCount:          toolCount,
		InstructionsHash:   instructionsHash,
		LastID:             lastID,
		Model:              winning.Model,
		Provider:           winning.Name,
		Usage:              totalUsage,
	}
	contRaw, _ := json.Marshal(cont)
	contJSON := string(contRaw)

	redactedArgs := logger.RedactSecrets(strings.TrimSpace(tc.Function.Arguments))
	if len(redactedArgs) > 240 {
		redactedArgs = truncateUTF8Bytes(redactedArgs, 240, "...")
	}
	meta := map[string]string{
		guard.MetaKeyToolApprovalRequired:      guard.MetaFlagTrue,
		guard.MetaKeyToolTargetFingerprint:     aprErr.TargetFingerprint,
		store.ApprovalMetaToolName:             aprErr.ToolName,
		store.ApprovalMetaToolArgsJSON:         aprErr.ArgsJSON,
		store.ApprovalMetaToolCallID:           tc.ID,
		store.ApprovalMetaToolChannel:          req.Channel,
		store.ApprovalMetaToolThreadID:         req.ThreadID,
		store.ApprovalMetaToolExecutor:         o.Name(),
		store.ApprovalMetaToolContinuationJSON: contJSON,
		"model":                                winning.Model,
		"provider":                             winning.Name,
	}
	res := sdk.DispatchResult{
		Executor:   o.Name(),
		AgentName:  req.AgentName,
		ExternalID: lastID,
		Attention: &sdk.Attention{
			Kind:     sdk.AttentionKindApproval,
			Question: fmt.Sprintf("Approve sensitive tool call %q for agent %q?", aprErr.ToolName, req.AgentName),
			Detail:   fmt.Sprintf("Tool: %s\nArgs: %s", aprErr.ToolName, redactedArgs),
			Urgency:  "high",
		},
		Metadata:   meta,
		Usage:      totalUsage,
		DurationMS: time.Since(start).Milliseconds(),
	}

	outErr := &guard.ToolApprovalRequiredError{
		ToolName:          aprErr.ToolName,
		ArgsJSON:          aprErr.ArgsJSON,
		TargetFingerprint: aprErr.TargetFingerprint,
		AgentName:         guard.NonEmpty(aprErr.AgentName, req.AgentName),
		Channel:           guard.NonEmpty(aprErr.Channel, req.Channel),
		ThreadID:          guard.NonEmpty(aprErr.ThreadID, req.ThreadID),
		ToolCallID:        tc.ID,
		Executor:          o.Name(),
		ContinuationJSON:  contJSON,
		Usage:             totalUsage,
		ExternalID:        lastID,
	}
	return res, outErr
}

// ResumeApprovedTool executes a single human-approved tool invocation using a scoped
// guard.ToolApprovalGrant and resumes the suspended OpenAIExecutor conversation when
// a continuation snapshot is present.
func (o *OpenAIExecutor) ResumeApprovedTool(ctx context.Context, resumeReq guard.ToolApprovalResumeRequest) (guard.ToolApprovalResumeResult, error) {
	if o == nil {
		return guard.ToolApprovalResumeResult{}, errcode.ErrExecutorFailed.WithMsg("openai executor is nil")
	}
	toolName := strings.TrimSpace(resumeReq.ToolName)
	if toolName == "" {
		return guard.ToolApprovalResumeResult{}, errcode.ErrParamMissing.WithMsg("tool_name is required for tool_approval resume")
	}
	agentName := strings.TrimSpace(resumeReq.AgentName)
	expectedFP := guard.ComputeToolApprovalFingerprint(agentName, resumeReq.Channel, resumeReq.ThreadID, toolName, resumeReq.ArgsJSON)
	if fp := strings.TrimSpace(resumeReq.TargetFingerprint); fp != "" && !guard.ConstantTimeEqualHex(fp, expectedFP) {
		return guard.ToolApprovalResumeResult{}, errcode.ErrFingerprintMismatch.WithMsg("tool_approval target fingerprint mismatch")
	}
	if o.tools == nil {
		return guard.ToolApprovalResumeResult{}, errcode.ErrExecutorFailed.WithMsg("no tool provider configured on openai executor")
	}

	var (
		cont    toolApprovalContinuation
		hasCont bool
	)
	if rawCont := strings.TrimSpace(resumeReq.ContinuationJSON); rawCont != "" {
		if err := json.Unmarshal([]byte(rawCont), &cont); err != nil {
			return guard.ToolApprovalResumeResult{}, errcode.ErrStoreCorrupt.WithMsg("invalid tool_approval continuation snapshot").Wrap(err)
		}
		hasCont = true
	}

	dispReq := cont.Request
	if !hasCont {
		dispReq = sdk.DispatchRequest{
			RequestID: resumeReq.RequestID,
			AgentName: agentName,
			Channel:   resumeReq.Channel,
			ThreadID:  resumeReq.ThreadID,
		}
	} else {
		if dispReq.AgentName == "" {
			dispReq.AgentName = agentName
		}
		if dispReq.Channel == "" {
			dispReq.Channel = resumeReq.Channel
		}
		if dispReq.ThreadID == "" {
			dispReq.ThreadID = resumeReq.ThreadID
		}
	}

	approvalPatterns := o.resolveRequireApprovalTools(ctx, dispReq.AgentName)
	scopeMeta := guard.ToolApprovalScopeMeta{
		AgentName: dispReq.AgentName,
		Channel:   dispReq.Channel,
		ThreadID:  dispReq.ThreadID,
	}
	scopedTools := ScopeToolProviderWithApproval(o.tools, dispReq.ToolsAllowlist, approvalPatterns, scopeMeta)

	baseCtx := sdk.WithAgentName(ctx, dispReq.AgentName)
	grantCtx := guard.WithToolApprovalGrant(baseCtx, guard.ToolApprovalGrant{
		ApprovalID:        resumeReq.ApprovalID,
		ToolName:          toolName,
		ArgsJSON:          resumeReq.ArgsJSON,
		TargetFingerprint: expectedFP,
		AgentName:         dispReq.AgentName,
		Channel:           dispReq.Channel,
		ThreadID:          dispReq.ThreadID,
	})

	// Execute the approved tool exactly once under the single-tool grant.
	callRes, callErr := scopedTools.CallTool(grantCtx, toolName, resumeReq.ArgsJSON)
	if callErr != nil {
		return guard.ToolApprovalResumeResult{}, callErr
	}
	toolOut := formatToolCallOutput(callRes, nil)

	if !hasCont {
		return guard.ToolApprovalResumeResult{
			ToolName:    toolName,
			ToolOutput:  toolOut,
			ToolIsError: callRes.IsError,
			Dispatch: sdk.DispatchResult{
				Executor:  o.Name(),
				AgentName: dispReq.AgentName,
				Output:    toolOut,
			},
		}, nil
	}

	// Resume without carrying the single-tool grant so subsequent tool calls remain gated.
	start := time.Now()
	msgs := append([]chatMessage(nil), cont.Messages...)
	callID := guard.NonEmpty(cont.PendingToolCall.ID, resumeReq.ToolCallID)
	msgs = append(msgs, chatMessage{
		Role:       "tool",
		Name:       guard.NonEmpty(cont.PendingToolCall.Function.Name, toolName),
		ToolCallID: callID,
		Content:    toolOut,
	})
	toolsUsed := append([]string(nil), cont.ToolsUsed...)
	toolsUsed = append(toolsUsed, toolName)
	toolCount := cont.ToolCount + 1

	for idx, remTC := range cont.RemainingToolCalls {
		toolCount++
		sdk.ReportProgress(baseCtx, fmt.Sprintf("Round %d: running tool %s", cont.Round+1, remTC.Function.Name))
		remRes, remErr := scopedTools.CallTool(baseCtx, remTC.Function.Name, remTC.Function.Arguments)
		var nextAprErr *guard.ToolApprovalRequiredError
		if errors.As(remErr, &nextAprErr) {
			nextUsage := cont.Usage
			if nextUsage == nil {
				nextUsage = &sdk.UsageMetrics{Model: cont.Model, Provider: cont.Provider}
			}
			nextDisp, fullNextErr := o.buildPendingToolApprovalResult(
				dispReq,
				msgs,
				remTC,
				cont.RemainingToolCalls[idx+1:],
				cont.Round,
				toolsUsed,
				toolCount-1,
				cont.InstructionsHash,
				cont.LastID,
				resolvedProvider{Name: cont.Provider, Model: cont.Model},
				nextUsage,
				nextAprErr,
				start,
			)
			return guard.ToolApprovalResumeResult{
				ToolName:             toolName,
				ToolOutput:           toolOut,
				ToolIsError:          callRes.IsError,
				Resumed:              false,
				Dispatch:             nextDisp,
				NextApprovalRequired: pendingTargetFromError(fullNextErr, nextDisp.Metadata),
			}, nil
		}
		toolsUsed = append(toolsUsed, remTC.Function.Name)
		msgs = append(msgs, chatMessage{
			Role:       "tool",
			Name:       remTC.Function.Name,
			ToolCallID: remTC.ID,
			Content:    formatToolCallOutput(remRes, remErr),
		})
	}

	providers := o.resolveProviderChain(dispReq)
	primary := providers[0]
	if primary.Model == "" {
		return guard.ToolApprovalResumeResult{
			ToolName:          toolName,
			ToolOutput:        toolOut,
			ToolIsError:       callRes.IsError,
			Resumed:           false,
			ContinuationError: "executor.model is empty; returning tool output directly",
			Dispatch: sdk.DispatchResult{
				Executor:  o.Name(),
				AgentName: dispReq.AgentName,
				Output:    toolOut,
			},
		}, nil
	}

	toolSpecs := discoverToolSpecs(baseCtx, scopedTools, dispReq.Tools, dispReq.ToolsAllowlist)
	sessions := o.getSessionStore()
	sessionKey := ""
	if sessions != nil {
		sessionKey = BuildOpenAISessionKey(dispReq)
	}
	if sessionKey != "" {
		unlock := o.lockSessionKey(sessionKey)
		defer unlock()
	}

	totalUsage := &sdk.UsageMetrics{
		Model:    guard.NonEmpty(cont.Model, primary.Model),
		Provider: guard.NonEmpty(cont.Provider, primary.Name),
	}
	instructionsHash := guard.NonEmpty(cont.InstructionsHash, resolveInstructionsHash(baseCtx, dispReq))
	activeIdx := 0
	for i, p := range providers {
		if cont.Provider != "" && p.Name == cont.Provider {
			activeIdx = i
			break
		}
	}

	resumedDisp, loopErr := o.runToolLoop(
		baseCtx,
		dispReq,
		providers,
		activeIdx,
		providers[activeIdx],
		scopedTools,
		toolSpecs,
		sessions,
		sessionKey,
		preparedSessionState{},
		instructionsHash,
		msgs,
		cont.Round+1,
		toolsUsed,
		toolCount,
		totalUsage,
		start,
	)
	if loopErr != nil {
		var nextAprErr *guard.ToolApprovalRequiredError
		if errors.As(loopErr, &nextAprErr) {
			return guard.ToolApprovalResumeResult{
				ToolName:             toolName,
				ToolOutput:           toolOut,
				ToolIsError:          callRes.IsError,
				Resumed:              false,
				Dispatch:             resumedDisp,
				NextApprovalRequired: pendingTargetFromError(nextAprErr, resumedDisp.Metadata),
			}, nil
		}
		logger.Warn(ctx, "openai continuation failed after approved tool execution; returning tool output",
			zap.String("approval_id", resumeReq.ApprovalID),
			zap.String("tool", toolName),
			zap.String("error", logger.RedactSecrets(loopErr.Error())),
		)
		return guard.ToolApprovalResumeResult{
			ToolName:          toolName,
			ToolOutput:        toolOut,
			ToolIsError:       callRes.IsError,
			Resumed:           false,
			ContinuationError: logger.RedactSecrets(loopErr.Error()),
			Dispatch: sdk.DispatchResult{
				Executor:   o.Name(),
				AgentName:  dispReq.AgentName,
				Output:     toolOut,
				Usage:      totalUsage,
				DurationMS: time.Since(start).Milliseconds(),
			},
		}, nil
	}

	return guard.ToolApprovalResumeResult{
		ToolName:    toolName,
		ToolOutput:  toolOut,
		ToolIsError: callRes.IsError,
		Resumed:     true,
		Dispatch:    resumedDisp,
	}, nil
}

func pendingTargetFromError(err *guard.ToolApprovalRequiredError, meta map[string]string) *guard.ToolApprovalPendingTarget {
	if err == nil {
		return nil
	}
	return &guard.ToolApprovalPendingTarget{
		ToolName:          err.ToolName,
		ArgsJSON:          err.ArgsJSON,
		TargetFingerprint: err.TargetFingerprint,
		ToolCallID:        err.ToolCallID,
		ContinuationJSON:  err.ContinuationJSON,
		Metadata:          meta,
	}
}
