package sdk

import (
	"context"
	"strings"
)

type activeAgentKey struct{}

// WithAgentName returns a derived context carrying the currently executing agent's name.
func WithAgentName(ctx context.Context, agentName string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(agentName)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, activeAgentKey{}, trimmed)
}

// AgentNameFromContext extracts the currently executing agent's name from ctx (or "" if unset).
func AgentNameFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(activeAgentKey{}).(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}
