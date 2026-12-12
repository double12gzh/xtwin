package kernel

import (
	"github.com/double12gzh/xtwin/internal/kernel/tools"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// BuiltinToolProvider composes Engine's built-in resource__read_chunk, task__handback_followup,
// task__handoff, task__search, and schedule__* providers with optional extra providers (e.g. KB + MCP).
func (e *Engine) BuiltinToolProvider(extra ...sdk.ToolProvider) sdk.ToolProvider {
	all := make([]sdk.ToolProvider, 0, len(extra)+6)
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
		if searchStore, ok := e.store.(store.TaskAuditSearchStore); ok && !store.IsNil(searchStore) {
			if tsp := tools.NewTaskSearchToolProvider(searchStore); tsp != nil {
				all = append(all, tsp)
			}
		}
		if schedStore, ok := e.store.(store.ScheduledActionStore); ok && !store.IsNil(schedStore) {
			if stp := tools.NewScheduleToolProvider(schedStore, e.store, e.router, e.currentConfig()); stp != nil {
				all = append(all, stp)
			}
		}
	}
	all = append(all, extra...)
	return tools.ComposeToolProviders(all...)
}

// ResourceToolProvider returns the built-in resource__read_chunk ToolProvider when DataDir is configured.
func (e *Engine) ResourceToolProvider() sdk.ToolProvider {
	if e == nil || e.tools.resource == nil {
		return nil
	}
	return e.tools.resource
}
