// Package kernel implements XTwin's zero-business-coupling microkernel:
// dynamic config-driven routing, untrusted input fencing, approval gates, and hook/executor orchestration.
package kernel

import (
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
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
	ActionStatus    = "status"
	ActionHelp      = "help"
	ActionDigest    = "digest"
	ControlDigest   = ActionDigest
	ActionGateSet   = "gate_set"
	ActionEngineSet = "engine_set"
	ActionRadarSet  = "radar_set"
	ActionPause     = "pause"
	ActionResume    = "resume"
	ActionReset     = "reset"
	ActionRemember  = "remember"
	ActionInvalid   = "invalid"
)

// RouteResult is the deterministic output of Router.Parse.
type RouteResult struct {
	Mode         string `json:"mode"`
	Action       string `json:"action,omitempty"`
	Arg          string `json:"arg,omitempty"`
	GateMode     string `json:"gate_mode,omitempty"`
	ExecutorType string `json:"executor_type,omitempty"`
	RadarMode    string `json:"radar_mode,omitempty"`
	Prefix       string `json:"prefix,omitempty"`
	AgentName    string `json:"agent_name,omitempty"`
	Label        string `json:"label,omitempty"`
	Body         string `json:"body,omitempty"`
	Cleaned      string `json:"cleaned,omitempty"`
}

type prefixRoute struct {
	AgentName string
	Label     string
}

// Router parses incoming event text deterministically using workspace-configured agent routes.
type Router struct {
	defaultAgent      string
	coordinatorPrefix string
	routes            map[string]prefixRoute
	agents            map[string]prefixRoute
	agentsLower       map[string]prefixRoute
	ownerSet          map[string]struct{}
}

var (
	reStatus   = regexp.MustCompile(`(?i)^/status$`)
	reHelp     = regexp.MustCompile(`(?i)^/help$`)
	reDigest   = regexp.MustCompile(`(?i)^/digest$`)
	reGate     = regexp.MustCompile(`(?i)^/gate(?:\s+(\S+))?$`)
	reEngine   = regexp.MustCompile(`(?i)^/engine(?:\s+(\S+))?$`)
	reRadar    = regexp.MustCompile(`(?i)^/radar(?:\s+(\S+))?$`)
	rePause    = regexp.MustCompile(`(?i)^/pause$`)
	reResume   = regexp.MustCompile(`(?i)^/resume$`)
	reReset    = regexp.MustCompile(`(?i)^/(?:reset|new)$`)
	reRemember = regexp.MustCompile(`(?is)^/remember(?:\s+(.*))?$`)
	rePrefix   = regexp.MustCompile(`(?s)^(/[a-zA-Z][a-zA-Z0-9_-]*)(?:\s+(.*))?$`)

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

	radarAliases = map[string]string{
		"off":           store.RadarModeOff,
		"on":            store.RadarModeDMDraft,
		"dm_draft":      store.RadarModeDMDraft,
		"draft":         store.RadarModeDMDraft,
		"auto_low":      store.RadarModeAutoLowRisk,
		"auto_low_risk": store.RadarModeAutoLowRisk,
		"auto_fix_pr":   store.RadarModeAutoLowRisk,
	}
)

// NewRouter builds a dynamic Router directly from workspace configuration.
func NewRouter(cfg *config.Config) *Router {
	routes := make(map[string]prefixRoute, len(cfg.Agents))
	agents := make(map[string]prefixRoute, len(cfg.Agents)+1)
	agentsLower := make(map[string]prefixRoute, len(cfg.Agents)+1)

	agentNames := make([]string, 0, len(cfg.Agents))
	for name := range cfg.Agents {
		agentNames = append(agentNames, name)
	}
	sort.Strings(agentNames)

	for _, name := range agentNames {
		agent := cfg.Agents[name]
		trimmedName := strings.TrimSpace(name)
		if trimmedName == "" {
			continue
		}
		label := strings.TrimSpace(agent.RouteLabel)
		if label == "" {
			label = trimmedName
		}
		pr := prefixRoute{AgentName: trimmedName, Label: label}
		agents[trimmedName] = pr
		agentsLower[strings.ToLower(trimmedName)] = pr

		pfx := strings.ToLower(strings.TrimSpace(agent.RoutePrefix))
		if pfx == "" {
			continue
		}
		if !strings.HasPrefix(pfx, "/") {
			pfx = "/" + pfx
		}
		routes[pfx] = pr
	}
	if def := strings.TrimSpace(cfg.Roles.Default); def != "" {
		if _, exists := agentsLower[strings.ToLower(def)]; !exists {
			pr := prefixRoute{AgentName: def, Label: def}
			agents[def] = pr
			agentsLower[strings.ToLower(def)] = pr
		}
	}
	owners := make(map[string]struct{}, len(cfg.Gate.OwnerIDs))
	for _, id := range cfg.Gate.OwnerIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			owners[trimmed] = struct{}{}
		}
	}
	coordPrefix := ""
	if cfg.Roles.Coordinator != "" {
		if coord, ok := cfg.Agents[cfg.Roles.Coordinator]; ok {
			p := strings.ToLower(strings.TrimSpace(coord.RoutePrefix))
			if p != "" {
				if !strings.HasPrefix(p, "/") {
					p = "/" + p
				}
				coordPrefix = p
			}
		}
	}
	return &Router{
		defaultAgent:      cfg.Roles.Default,
		coordinatorPrefix: coordPrefix,
		routes:            routes,
		agents:            agents,
		agentsLower:       agentsLower,
		ownerSet:          owners,
	}
}

// RegisterAgents dynamically merges additional agents/routes (e.g. from L1 declarative plugin packs)
// without overriding explicit routes already configured in config.yaml.
func (r *Router) RegisterAgents(extra map[string]config.AgentConfig) {
	if r.routes == nil {
		r.routes = make(map[string]prefixRoute)
	}
	if r.agents == nil {
		r.agents = make(map[string]prefixRoute)
	}
	if r.agentsLower == nil {
		r.agentsLower = make(map[string]prefixRoute)
	}
	names := make([]string, 0, len(extra))
	for name := range extra {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		agent := extra[name]
		trimmedName := strings.TrimSpace(name)
		if trimmedName == "" {
			continue
		}
		label := strings.TrimSpace(agent.RouteLabel)
		if label == "" {
			label = trimmedName
		}
		pr := prefixRoute{AgentName: trimmedName, Label: label}
		if _, exists := r.agentsLower[strings.ToLower(trimmedName)]; !exists {
			r.agents[trimmedName] = pr
			r.agentsLower[strings.ToLower(trimmedName)] = pr
		}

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
		r.routes[pfx] = pr
	}
}

// ResolveAgent resolves an agent name (exact match first, then case-insensitive) to its
// canonical configured/declarative agent name and display label.
func (r *Router) ResolveAgent(name string) (agentName, label string, ok bool) {
	if r == nil {
		return "", "", false
	}
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", "", false
	}
	if pr, exists := r.agents[trimmed]; exists {
		return pr.AgentName, pr.Label, true
	}
	if pr, exists := r.agentsLower[strings.ToLower(trimmed)]; exists {
		return pr.AgentName, pr.Label, true
	}
	return "", "", false
}

// HasAgent returns true when name matches any configured or declarative agent.
func (r *Router) HasAgent(name string) bool {
	_, _, ok := r.ResolveAgent(name)
	return ok
}

// AgentLabel returns the display label for a known agent, or the trimmed name when unset.
func (r *Router) AgentLabel(name string) string {
	if _, label, ok := r.ResolveAgent(name); ok {
		return label
	}
	return strings.TrimSpace(name)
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
	if ctrl, ok := r.parseControl(cleaned); ok {
		return ctrl
	}
	if m := rePrefix.FindStringSubmatch(cleaned); len(m) > 0 {
		pfx := strings.ToLower(m[1])
		body := strings.TrimSpace(m[2])
		// Support coordinator-prefixed control aliases (e.g. "/pm status", "/pm gate on", "/pm engine multica")
		// so operators never accidentally dispatch a control check as an agent task.
		if body != "" && (pfx == r.coordinatorPrefix || pfx == "/pm") {
			if ctrl, ok := r.parseControl("/" + body); ok {
				ctrl.Cleaned = cleaned
				return ctrl
			}
		}
		if route, ok := r.routes[pfx]; ok {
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

func (r *Router) parseControl(cleaned string) (RouteResult, bool) {
	if reStatus.MatchString(cleaned) {
		return RouteResult{Mode: RouteModeControl, Action: ActionStatus, Cleaned: cleaned}, true
	}
	if reHelp.MatchString(cleaned) {
		return RouteResult{Mode: RouteModeControl, Action: ActionHelp, Cleaned: cleaned}, true
	}
	if reDigest.MatchString(cleaned) {
		return RouteResult{Mode: RouteModeControl, Action: ActionDigest, Cleaned: cleaned}, true
	}
	if rePause.MatchString(cleaned) {
		return RouteResult{Mode: RouteModeControl, Action: ActionPause, Cleaned: cleaned}, true
	}
	if reResume.MatchString(cleaned) {
		return RouteResult{Mode: RouteModeControl, Action: ActionResume, Cleaned: cleaned}, true
	}
	if reReset.MatchString(cleaned) {
		return RouteResult{Mode: RouteModeControl, Action: ActionReset, Cleaned: cleaned}, true
	}
	if m := reRemember.FindStringSubmatch(cleaned); len(m) > 0 {
		return RouteResult{
			Mode:    RouteModeControl,
			Action:  ActionRemember,
			Body:    strings.TrimSpace(m[1]),
			Cleaned: cleaned,
		}, true
	}
	if m := reGate.FindStringSubmatch(cleaned); len(m) > 0 {
		sub := strings.ToLower(strings.TrimSpace(m[1]))
		if isStatusSubcommand(sub) {
			return RouteResult{Mode: RouteModeControl, Action: ActionStatus, Cleaned: cleaned}, true
		}
		if resolved, ok := gateAliases[sub]; ok {
			return RouteResult{Mode: RouteModeControl, Action: ActionGateSet, GateMode: resolved, Cleaned: cleaned}, true
		}
		return RouteResult{Mode: RouteModeControl, Action: ActionInvalid, Arg: sub, Cleaned: cleaned}, true
	}
	if m := reEngine.FindStringSubmatch(cleaned); len(m) > 0 {
		sub := strings.ToLower(strings.TrimSpace(m[1]))
		if isStatusSubcommand(sub) {
			return RouteResult{Mode: RouteModeControl, Action: ActionStatus, Cleaned: cleaned}, true
		}
		return RouteResult{Mode: RouteModeControl, Action: ActionEngineSet, ExecutorType: sub, Cleaned: cleaned}, true
	}
	if m := reRadar.FindStringSubmatch(cleaned); len(m) > 0 {
		sub := strings.ToLower(strings.TrimSpace(m[1]))
		if isStatusSubcommand(sub) {
			return RouteResult{Mode: RouteModeControl, Action: ActionStatus, Cleaned: cleaned}, true
		}
		if resolved, ok := radarAliases[sub]; ok {
			return RouteResult{Mode: RouteModeControl, Action: ActionRadarSet, RadarMode: resolved, Cleaned: cleaned}, true
		}
		return RouteResult{Mode: RouteModeControl, Action: ActionInvalid, Arg: sub, Cleaned: cleaned}, true
	}
	return RouteResult{}, false
}

func isStatusSubcommand(sub string) bool {
	return sub == "" || sub == ActionStatus || sub == "get"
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

// Has returns true if key was already recorded without mutating the cache.
func (c *IdempotencyCache) Has(key string) bool {
	if key == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.seen[key]
	return ok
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

// Delete removes key from the cache if present.
func (c *IdempotencyCache) Delete(key string) {
	if c == nil || key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.seen[key]; !ok {
		return
	}
	delete(c.seen, key)
	for i, k := range c.order {
		if k == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
}
