package kernel

import (
	"context"

	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// ApprovalHandlerProvider is an optional interface implemented by PluginResolver
// to expose mounted sdk.ApprovalHandler extensions.
type ApprovalHandlerProvider interface {
	ApprovalHandlers() []sdk.ApprovalHandler
}

// DispatchPolicyProvider is an optional interface implemented by PluginResolver
// to expose mounted sdk.DispatchPolicy extensions.
type DispatchPolicyProvider interface {
	DispatchPolicies() []sdk.DispatchPolicy
}

// ExecutorProvider is an optional interface implemented by PluginResolver
// to expose mounted sdk.Executor extensions in deterministic order.
type ExecutorProvider interface {
	Executors() []sdk.Executor
}

// EventHandler is the narrow microkernel ingress role interface for handling inbound events.
type EventHandler interface {
	HandleEvent(ctx context.Context, ev sdk.Event) (HandleResult, error)
}

// ApprovalCoordinator is the narrow role interface for requesting, minting confirmation URLs,
// and deciding human-in-the-loop approvals.
type ApprovalCoordinator interface {
	sdk.ActionDecider
	RequestApproval(ctx context.Context, kind, targetAgent, subject string, payload ApprovalPayload, channel, threadID string) (store.Approval, error)
	MintActionConfirmURL(apr store.Approval) string
}

// ControlPlaneEngine is the minimal capability contract consumed by external control surfaces
// (such as the embedded Web Console and CLI) without coupling to Engine internals.
type ControlPlaneEngine interface {
	EventHandler
	ApprovalCoordinator
	Router() *intake.Router
	MetricsSnapshot() EngineMetricsSnapshot
	RecordObserveShadow()
}

var (
	_ sdk.ActionDecider   = (*Engine)(nil)
	_ EventHandler        = (*Engine)(nil)
	_ ApprovalCoordinator = (*Engine)(nil)
	_ ControlPlaneEngine  = (*Engine)(nil)
)
