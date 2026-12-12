package sdk

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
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

type interactiveExecContextKey struct{}

// WithInteractiveExecution marks ctx as an interactive (high-priority) or background execution path
// for OS child subprocess budget scheduling.
func WithInteractiveExecution(ctx context.Context, interactive bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, interactiveExecContextKey{}, interactive)
}

// HasInteractiveExecution reports whether WithInteractiveExecution was explicitly attached to ctx.
func HasInteractiveExecution(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	_, ok := ctx.Value(interactiveExecContextKey{}).(bool)
	return ok
}

// IsInteractiveExecution reports whether ctx is marked as an interactive execution path.
func IsInteractiveExecution(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(interactiveExecContextKey{}).(bool)
	return v
}

// SubprocessAcquireFunc acquires one OS child subprocess slot (honoring interactive priority)
// and returns an idempotent release function.
type SubprocessAcquireFunc func(ctx context.Context, interactive bool) (release func(), err error)

type subprocessLimiterContextKey struct{}

// WithSubprocessLimiter returns a derived context carrying fn for child OS process throttling.
func WithSubprocessLimiter(ctx context.Context, fn SubprocessAcquireFunc) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, subprocessLimiterContextKey{}, fn)
}

// SubprocessLimiterFromContext extracts the SubprocessAcquireFunc attached to ctx, or nil if unset.
func SubprocessLimiterFromContext(ctx context.Context) SubprocessAcquireFunc {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(subprocessLimiterContextKey{}).(SubprocessAcquireFunc)
	return fn
}

// AcquireSubprocess acquires one OS child subprocess slot from the limiter attached to ctx
// using IsInteractiveExecution(ctx). When no limiter is attached, it returns a no-op release function.
func AcquireSubprocess(ctx context.Context) (func(), error) {
	noop := func() {}
	if ctx == nil {
		return noop, nil
	}
	fn := SubprocessLimiterFromContext(ctx)
	if fn == nil {
		return noop, nil
	}
	rel, err := fn(ctx, IsInteractiveExecution(ctx))
	if err != nil {
		return nil, err
	}
	if rel == nil {
		return noop, nil
	}
	return sync.OnceFunc(rel), nil
}

type instructionsHashContextKey struct{}

// NormalizeInstructions canonicalizes system instructions by normalizing line endings
// and trimming surrounding whitespace before computing a session invalidation hash.
func NormalizeInstructions(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.TrimSpace(s)
}

// ComputeInstructionsHash returns the deterministic lowercase SHA-256 hex digest
// of normalized system instructions.
func ComputeInstructionsHash(systemPrompt string) string {
	norm := NormalizeInstructions(systemPrompt)
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:])
}

// WithInstructionsHash returns a derived context carrying the normalized system instructions hash.
func WithInstructionsHash(ctx context.Context, hash string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(hash)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, instructionsHashContextKey{}, trimmed)
}

// InstructionsHashFromContext extracts the normalized system instructions hash from ctx, or "" if unset.
func InstructionsHashFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(instructionsHashContextKey{}).(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}
