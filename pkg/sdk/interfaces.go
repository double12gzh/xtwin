package sdk

import "context"

// Executor runs a dispatched prompt against an AI model, CLI agent, or orchestration backend.
type Executor interface {
	Name() string
	Execute(ctx context.Context, req DispatchRequest) (DispatchResult, error)
	Health(ctx context.Context) HealthReport
}

// Hook intercepts microkernel pipeline stages for security, compliance, or telemetry.
type Hook interface {
	Name() string
	Stages() []HookStage
	Evaluate(ctx context.Context, stage HookStage, payload HookPayload) (HookDecision, error)
	Health(ctx context.Context) HealthReport
}

// Channel connects an external messaging surface (Feishu, Slack, Telegram, CLI, Web) to XTwin.
type Channel interface {
	Name() string
	Send(ctx context.Context, threadID, text string, meta map[string]string) error
	Health(ctx context.Context) HealthReport
}

// Tracker synchronizes XTwin tasks with an external ledger (Feishu Base, Linear, Jira, Notion).
type Tracker interface {
	Name() string
	SyncTask(ctx context.Context, taskID, status string, fields map[string]any) error
	Health(ctx context.Context) HealthReport
}
