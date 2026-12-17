package mcp

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// CompositeToolProvider combines multiple sdk.ToolProvider implementations into a single unified ToolProvider.
// It tolerates partial provider discovery failures, deduplicates tools by QualifiedName, and routes CallTool calls.
type CompositeToolProvider struct {
	mu        sync.RWMutex
	providers []sdk.ToolProvider
	bindings  map[string]sdk.ToolProvider
}

// NewCompositeToolProvider constructs a CompositeToolProvider from one or more ToolProviders, ignoring nil entries.
func NewCompositeToolProvider(providers ...sdk.ToolProvider) *CompositeToolProvider {
	filtered := make([]sdk.ToolProvider, 0, len(providers))
	for _, p := range providers {
		if p != nil {
			filtered = append(filtered, p)
		}
	}
	return &CompositeToolProvider{
		providers: filtered,
		bindings:  make(map[string]sdk.ToolProvider),
	}
}

// ListTools aggregates tools across all sub-providers, tolerates partial provider failures,
// deduplicates by QualifiedName (first provider wins), and returns tools sorted by QualifiedName.
func (c *CompositeToolProvider) ListTools(ctx context.Context) ([]sdk.ToolDefinition, error) {
	if c == nil || len(c.providers) == 0 {
		return nil, nil
	}
	tools, _, firstErr := c.discover(ctx)
	if len(tools) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return tools, nil
}

// CallTool dispatches qualifiedName to its owning sub-provider, lazily refreshing bindings on cache miss.
func (c *CompositeToolProvider) CallTool(ctx context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	if c == nil || len(c.providers) == 0 {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown tool %q", qualifiedName))
	}

	target, ok := c.lookupBinding(qualifiedName)
	if !ok {
		tools, bindings, firstErr := c.discover(ctx)
		if bound, found := bindings[qualifiedName]; found {
			target = bound
			ok = true
		} else if len(tools) == 0 && firstErr != nil {
			return sdk.ToolCallResult{}, firstErr
		}
	}
	if !ok || target == nil {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown tool %q", qualifiedName))
	}
	return target.CallTool(ctx, qualifiedName, argsJSON)
}

// Health collects health reports concurrently from all sub-providers while preserving provider order.
func (c *CompositeToolProvider) Health(ctx context.Context) []sdk.HealthReport {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	providers := append([]sdk.ToolProvider(nil), c.providers...)
	c.mu.RUnlock()
	if len(providers) == 0 {
		return nil
	}

	buckets := make([][]sdk.HealthReport, len(providers))
	var wg sync.WaitGroup
	for i, p := range providers {
		if p == nil {
			continue
		}
		wg.Add(1)
		go func(idx int, prov sdk.ToolProvider) {
			defer wg.Done()
			buckets[idx] = prov.Health(ctx)
		}(i, p)
	}
	wg.Wait()

	var total int
	for _, b := range buckets {
		total += len(b)
	}
	reports := make([]sdk.HealthReport, 0, total)
	for _, b := range buckets {
		if len(b) > 0 {
			reports = append(reports, b...)
		}
	}
	return reports
}

// Close closes all sub-providers and returns the first error encountered, if any.
func (c *CompositeToolProvider) Close() error {
	if c == nil || len(c.providers) == 0 {
		return nil
	}
	var firstErr error
	for _, p := range c.providers {
		if err := p.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (c *CompositeToolProvider) discover(ctx context.Context) ([]sdk.ToolDefinition, map[string]sdk.ToolProvider, error) {
	c.mu.RLock()
	providers := append([]sdk.ToolProvider(nil), c.providers...)
	c.mu.RUnlock()

	var (
		allTools []sdk.ToolDefinition
		firstErr error
	)
	newBindings := make(map[string]sdk.ToolProvider)
	seen := make(map[string]struct{})

	for idx, p := range providers {
		if p == nil {
			continue
		}
		listed, err := p.ListTools(ctx)
		if err != nil {
			logger.Warn(ctx, "composite sub-provider tool discovery failed",
				zap.Int("provider_index", idx),
				zap.String("error", logger.RedactSecrets(err.Error())),
			)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		for _, td := range listed {
			if _, dup := seen[td.QualifiedName]; dup {
				continue
			}
			seen[td.QualifiedName] = struct{}{}
			newBindings[td.QualifiedName] = p
			allTools = append(allTools, td)
		}
	}

	sort.Slice(allTools, func(i, j int) bool {
		return allTools[i].QualifiedName < allTools[j].QualifiedName
	})

	c.mu.Lock()
	c.bindings = newBindings
	c.mu.Unlock()

	return allTools, newBindings, firstErr
}

func (c *CompositeToolProvider) lookupBinding(qualifiedName string) (sdk.ToolProvider, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	p, ok := c.bindings[qualifiedName]
	return p, ok
}
