package kernel

import "github.com/double12gzh/xtwin/pkg/sdk"

// BuiltinToolProvider composes Engine's built-in resource__read_chunk, task__handback_followup,
// and task__handoff providers with optional extra providers (e.g. KB + MCP).
func (e *Engine) BuiltinToolProvider(extra ...sdk.ToolProvider) sdk.ToolProvider {
	all := make([]sdk.ToolProvider, 0, len(extra)+4)
	if e != nil {
		if e.tools.resource != nil {
			all = append(all, e.tools.resource)
		}
		if e.tools.tasks != nil {
			all = append(all, e.tools.tasks)
		}
		if e.tools.handoffs != nil {
			all = append(all, e.tools.handoffs)
		}
		if e.tools.skillRefs != nil {
			all = append(all, e.tools.skillRefs)
		}
	}
	all = append(all, extra...)
	return ComposeToolProviders(all...)
}

// ResourceToolProvider returns the built-in resource__read_chunk ToolProvider when DataDir is configured.
func (e *Engine) ResourceToolProvider() sdk.ToolProvider {
	if e == nil || e.tools.resource == nil {
		return nil
	}
	return e.tools.resource
}
