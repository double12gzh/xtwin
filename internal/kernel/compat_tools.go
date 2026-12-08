package kernel

import (
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/tools"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// Re-exported constants from internal/kernel/tools for backward compatibility.
const (
	// ToolNameResourceReadChunk is the built-in read-only tool for inspecting archived oversized logs/payloads.
	ToolNameResourceReadChunk = tools.ToolNameResourceReadChunk

	// ToolNameScheduleList lists one-shot scheduled actions.
	ToolNameScheduleList = tools.ToolNameScheduleList
	// ToolNameScheduleGet fetches a single scheduled action by ID.
	ToolNameScheduleGet = tools.ToolNameScheduleGet
	// ToolNameScheduleCreate schedules a one-shot future agent action.
	ToolNameScheduleCreate = tools.ToolNameScheduleCreate
	// ToolNameScheduleCancel cancels a pending one-shot scheduled action.
	ToolNameScheduleCancel = tools.ToolNameScheduleCancel
	// ToolServerSchedule is the server name exposed by ScheduleToolProvider.
	ToolServerSchedule = tools.ToolServerSchedule

	// ToolNameTaskSearch is the qualified built-in tool name for searching local tasks and audit logs via FTS5 BM25.
	ToolNameTaskSearch = tools.ToolNameTaskSearch

	toolServerSchedule = tools.ToolServerSchedule
)

// ResourceToolProvider exposes read-only UTF-8 rune-paginated access to <DataDir>/resources/<id>.txt.
type ResourceToolProvider = tools.ResourceToolProvider

// ScheduleToolProvider exposes built-in `schedule__*` tools for inspecting, creating, and cancelling scheduled actions.
type ScheduleToolProvider = tools.ScheduleToolProvider

// TaskSearchToolProvider exposes `task__search` over local SQLite FTS5 / PostgreSQL task & audit search.
type TaskSearchToolProvider = tools.TaskSearchToolProvider

// TaskSearchOutput represents the JSON payload returned by `task__search`.
type TaskSearchOutput = tools.TaskSearchOutput

type taskSearchOutput = tools.TaskSearchOutput

// NewResourceToolProvider creates a built-in sdk.ToolProvider backed by <dataDir>/resources.
func NewResourceToolProvider(dataDir string) *ResourceToolProvider {
	return tools.NewResourceToolProvider(dataDir)
}

// ComposeToolProviders merges multiple sdk.ToolProvider instances (e.g. ResourceToolProvider + KB + MCP)
// without introducing a package cycle on internal/mcp.
func ComposeToolProviders(providers ...sdk.ToolProvider) sdk.ToolProvider {
	return tools.ComposeToolProviders(providers...)
}

// NewScheduleToolProvider constructs a ScheduleToolProvider backed by store.ScheduledActionStore.
func NewScheduleToolProvider(sched store.ScheduledActionStore, audits store.AuditStore, router *Router, cfg *config.Config) *ScheduleToolProvider {
	return tools.NewScheduleToolProvider(sched, audits, router, cfg)
}

// NewTaskSearchToolProvider constructs a read-only TaskSearchToolProvider backed by searchStore.
func NewTaskSearchToolProvider(searchStore store.TaskAuditSearchStore) *TaskSearchToolProvider {
	return tools.NewTaskSearchToolProvider(searchStore)
}
