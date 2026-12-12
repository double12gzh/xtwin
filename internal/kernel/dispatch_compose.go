package kernel

import (
	"context"
	"fmt"
	"strings"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// composeDispatch builds the fenced payload, rendered prompt, agent config, and capability-gated system prompt for the executor.
func (e *Engine) composeDispatch(p *dispatchPipeline, untrusted, knowledgeCtx string, execImpl sdk.Executor) (string, string, config.AgentConfig, string) {
	ev, meta, route := p.ev, p.meta, p.route
	instruction := fmt.Sprintf("Respond concisely as agent %q following your SOUL.md boundaries.", route.AgentName)
	payload := guard.PromptPayload{
		SourceLabel:      guard.NonEmpty(ev.Channel, "cli"),
		UntrustedContent: untrusted,
		KnowledgeContext: knowledgeCtx,
		Instruction:      instruction,
		Meta:             meta,
	}
	renderMode := ""
	if cfg := e.currentConfig(); cfg != nil {
		renderMode = cfg.Executor.RenderMode
	}
	rendered := payload.Render(renderMode)
	canonicalAgent, agentCfg := e.lookupAgentConfig(route.AgentName)
	systemPrompt := e.resolveSystemPromptForExecutor(canonicalAgent, execImpl)
	return rendered, instruction, agentCfg, systemPrompt
}

func (e *Engine) resolveSystemPromptForExecutor(canonicalAgent string, execImpl sdk.Executor) string {
	if capExec, ok := execImpl.(sdk.CapabilityExecutor); ok {
		if !capExec.Capabilities().SupportsSystemPrompt {
			return ""
		}
	}
	snap := e.currentSnapshot()
	var systemPrompt string
	if snap.agentSouls != nil {
		systemPrompt = snap.agentSouls[strings.ToLower(strings.TrimSpace(canonicalAgent))]
	} else if snap.cfg != nil {
		systemPrompt = snap.cfg.ReadAgentSoul(canonicalAgent)
	}
	if dp, ok := snap.plugins.(intake.DeclarativeProvider); ok && dp != nil {
		if addendum := strings.TrimSpace(dp.SystemPromptAddendum(canonicalAgent)); addendum != "" {
			if systemPrompt != "" {
				systemPrompt = systemPrompt + "\n\n---\n\n" + addendum
			} else {
				systemPrompt = addendum
			}
		}
	}
	return systemPrompt
}

func (e *Engine) prepareExecutorCWD(
	ctx context.Context,
	execImpl sdk.Executor,
	agentName string,
	agentCfg config.AgentConfig,
	title, channel, reqID string,
	meta map[string]string,
) (string, func(), error) {
	noop := func() {}
	if capExec, ok := execImpl.(sdk.CapabilityExecutor); ok {
		if !capExec.Capabilities().SupportsCWD {
			return "", noop, nil
		}
	}
	return e.prepareAgentIsolatedWorktree(ctx, agentName, agentCfg, title, channel, reqID, meta)
}

func buildDispatchRequest(
	execImpl sdk.Executor,
	agentCfg config.AgentConfig,
	reqID, agentName, channel, threadID, cwd, systemPrompt, instruction, untrusted, rendered string,
	meta map[string]string,
	renderMode string,
) (sdk.DispatchRequest, string) {
	toolsAllowlist := agentCfg.Tools
	if capExec, ok := execImpl.(sdk.CapabilityExecutor); ok {
		caps := capExec.Capabilities()
		if !caps.SupportsToolsAllowlist {
			toolsAllowlist = nil
		}
		if !caps.SupportsCWD {
			cwd = ""
		}
		if !caps.SupportsSystemPrompt {
			systemPrompt = ""
		}
	}
	reqMeta := applyOrchestratorTargetMeta(meta, agentCfg.OrchestratorTarget)
	instructionsHash := sdk.ComputeInstructionsHash(systemPrompt)
	reqMeta[sdk.MetaKeyInstructionsHash] = instructionsHash
	req := sdk.DispatchRequest{
		RequestID:        reqID,
		AgentName:        agentName,
		Channel:          channel,
		ThreadID:         threadID,
		CWD:              cwd,
		Model:            agentCfg.Model,
		ToolsAllowlist:   toolsAllowlist,
		SystemPrompt:     systemPrompt,
		Instruction:      instruction,
		UntrustedContent: untrusted,
		RenderedPrompt:   rendered,
		RenderMode:       renderMode,
		Metadata:         reqMeta,
	}
	return req, instructionsHash
}
