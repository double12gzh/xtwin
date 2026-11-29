// Package kernel implements XTwin's zero-business-coupling microkernel:
// dynamic config-driven routing, untrusted input fencing, approval gates, and hook/executor orchestration.
package kernel

import (
	"regexp"
	"strings"
	"sync"

	"github.com/double12gzh/xtwin/internal/config"
)

// RouteMode enumerates deterministic router classifications.
const (
	RouteModeIgnore  = "ignore"
	RouteModeControl = "control"
	RouteModeDirect  = "direct"
	RouteModeDefault = "default"
)

// Control actions handled deterministically at zero token cost.
const (
	ActionStatus  = "status"
	ActionHelp    = "help"
	ActionGateSet = "gate_set"
	ActionPause   = "pause"
	ActionResume  = "resume"
	ActionInvalid = "invalid"
)

// RouteResult is the deterministic output of Router.Parse.
type RouteResult struct {
	Mode      string `json:"mode"`
	Action    string `json:"action,omitempty"`
	Arg       string `json:"arg,omitempty"`
	GateMode  string `json:"gate_mode,omitempty"`
	Prefix    string `json:"prefix,omitempty"`
	AgentName string `json:"agent_name,omitempty"`
	Label     string `json:"label,omitempty"`
	Body      string `json:"body,omitempty"`
	Cleaned   string `json:"cleaned,omitempty"`
}

type prefixRoute struct {
	AgentName string
	Label     string
}

// Router parses incoming event text deterministically using workspace-configured agent routes.
type Router struct {
	defaultAgent string
	routes       map[string]prefixRoute
	ownerSet     map[string]struct{}
}

var (
	reStatus = regexp.MustCompile(`(?i)^/status$`)
	reHelp   = regexp.MustCompile(`(?i)^/help$`)
	reGate   = regexp.MustCompile(`(?i)^/gate(?:\s+(\S+))?$`)
	rePause  = regexp.MustCompile(`(?i)^/pause$`)
	reResume = regexp.MustCompile(`(?i)^/resume$`)
	rePrefix = regexp.MustCompile(`(?s)^(/[a-zA-Z][a-zA-Z0-9_-]*)(?:\s+(.*))?$`)

	gateAliases = map[string]string{
		"auto":          config.GateAuto,
		"off":           config.GateAuto,
		"auto_low":      config.GateAutoLowRisk,
		"auto_low_risk": config.GateAutoLowRisk,
		"low":           config.GateAutoLowRisk,
		"all_manual":    config.GateAllManual,
		"manual":        config.GateAllManual,
		"on":            config.GateAllManual,
	}
)

// NewRouter builds a dynamic Router directly from workspace configuration.
func NewRouter(cfg *config.Config) *Router {
	routes := make(map[string]prefixRoute, len(cfg.Agents))
	for name, agent := range cfg.Agents {
		pfx := strings.ToLower(strings.TrimSpace(agent.RoutePrefix))
		if pfx == "" {
			continue
		}
		if !strings.HasPrefix(pfx, "/") {
			pfx = "/" + pfx
		}
		label := strings.TrimSpace(agent.RouteLabel)
		if label == "" {
			label = name
		}
		routes[pfx] = prefixRoute{AgentName: name, Label: label}
	}
	owners := make(map[string]struct{}, len(cfg.Gate.OwnerIDs))
	for _, id := range cfg.Gate.OwnerIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			owners[trimmed] = struct{}{}
		}
	}
	return &Router{
		defaultAgent: cfg.Roles.Default,
		routes:       routes,
		ownerSet:     owners,
	}
}

// RegisterAgents dynamically merges additional agents/routes (e.g. from L1 declarative plugin packs)
// without overriding explicit routes already configured in config.yaml.
func (r *Router) RegisterAgents(extra map[string]config.AgentConfig) {
	for name, agent := range extra {
		pfx := strings.ToLower(strings.TrimSpace(agent.RoutePrefix))
		if pfx == "" {
			continue
		}
		if !strings.HasPrefix(pfx, "/") {
			pfx = "/" + pfx
		}
		if _, exists := r.routes[pfx]; exists {
			continue
		}
		label := strings.TrimSpace(agent.RouteLabel)
		if label == "" {
			label = name
		}
		r.routes[pfx] = prefixRoute{AgentName: name, Label: label}
	}
}

// IsOwnerAllowed returns true when no owner whitelist is configured or actorID is explicitly allowed.
func (r *Router) IsOwnerAllowed(actorID string) bool {
	if len(r.ownerSet) == 0 {
		return true
	}
	_, ok := r.ownerSet[strings.TrimSpace(actorID)]
	return ok
}

// Parse deterministically classifies an incoming text payload.
func (r *Router) Parse(rawText string) RouteResult {
	cleaned := strings.TrimSpace(rawText)
	if cleaned == "" {
		return RouteResult{Mode: RouteModeIgnore, Action: "empty_message"}
	}
	if reStatus.MatchString(cleaned) {
		return RouteResult{Mode: RouteModeControl, Action: ActionStatus, Cleaned: cleaned}
	}
	if reHelp.MatchString(cleaned) {
		return RouteResult{Mode: RouteModeControl, Action: ActionHelp, Cleaned: cleaned}
	}
	if rePause.MatchString(cleaned) {
		return RouteResult{Mode: RouteModeControl, Action: ActionPause, Cleaned: cleaned}
	}
	if reResume.MatchString(cleaned) {
		return RouteResult{Mode: RouteModeControl, Action: ActionResume, Cleaned: cleaned}
	}
	if m := reGate.FindStringSubmatch(cleaned); len(m) > 0 {
		sub := strings.ToLower(strings.TrimSpace(m[1]))
		if sub == "" || sub == ActionStatus || sub == "get" {
			return RouteResult{Mode: RouteModeControl, Action: ActionStatus, Cleaned: cleaned}
		}
		if resolved, ok := gateAliases[sub]; ok {
			return RouteResult{Mode: RouteModeControl, Action: ActionGateSet, GateMode: resolved, Cleaned: cleaned}
		}
		return RouteResult{Mode: RouteModeControl, Action: ActionInvalid, Arg: sub, Cleaned: cleaned}
	}
	if m := rePrefix.FindStringSubmatch(cleaned); len(m) > 0 {
		pfx := strings.ToLower(m[1])
		if route, ok := r.routes[pfx]; ok {
			body := strings.TrimSpace(m[2])
			return RouteResult{
				Mode:      RouteModeDirect,
				Prefix:    pfx,
				AgentName: route.AgentName,
				Label:     route.Label,
				Body:      body,
				Cleaned:   cleaned,
			}
		}
	}
	return RouteResult{
		Mode:      RouteModeDefault,
		AgentName: r.defaultAgent,
		Label:     r.defaultAgent,
		Body:      cleaned,
		Cleaned:   cleaned,
	}
}

// IdempotencyCache is a concurrency-safe bounded FIFO deduplication cache.
type IdempotencyCache struct {
	mu      sync.Mutex
	maxSize int
	order   []string
	seen    map[string]struct{}
}

// NewIdempotencyCache creates a bounded deduplication cache.
func NewIdempotencyCache(maxSize int) *IdempotencyCache {
	if maxSize <= 0 {
		maxSize = 2000
	}
	return &IdempotencyCache{
		maxSize: maxSize,
		order:   make([]string, 0, maxSize),
		seen:    make(map[string]struct{}, maxSize),
	}
}

// HasOrAdd returns true if key was already seen; otherwise records key and returns false.
func (c *IdempotencyCache) HasOrAdd(key string) bool {
	if key == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.seen[key]; ok {
		return true
	}
	c.seen[key] = struct{}{}
	c.order = append(c.order, key)
	if len(c.order) > c.maxSize {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.seen, oldest)
	}
	return false
}
