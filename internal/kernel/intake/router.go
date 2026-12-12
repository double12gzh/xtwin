// Package intake implements XTwin's inbound event intake pipeline: deterministic layered routing,
// Stage-1 admission filtering, group directory caching, Stage-2 intent classification,
// storm coalescing, vision OCR enrichment, and followup watermark tracking.
package intake

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// DeclarativeProvider is an optional interface implemented by PluginResolver to contribute
// L1 declarative pack routes, SOUL.md personas, and SKILL.md prompt instructions.
type DeclarativeProvider interface {
	DeclarativeAgents() map[string]config.AgentConfig
	SystemPromptAddendum(agentName string) string
}

// RouteMode enumerates deterministic router classifications.
const (
	RouteModeIgnore  = "ignore"
	RouteModeControl = "control"
	RouteModeDirect  = "direct"
	RouteModeDefault = "default"

	// MatchedLayerMentionAlias identifies Layer-3 @MentionAliases matches.
	MatchedLayerMentionAlias = "mention_alias"
)

// Control actions handled deterministically at zero token cost.
const (
	ActionStatus       = "status"
	ActionHelp         = "help"
	ActionDigest       = "digest"
	ControlDigest      = ActionDigest
	ActionMenu         = "menu"
	ControlMenu        = ActionMenu
	ActionGateSet      = "gate_set"
	ActionEngineSet    = "engine_set"
	ActionRadarSet     = "radar_set"
	ActionPause        = "pause"
	ActionResume       = "resume"
	ActionReset        = "reset"
	ActionRemember     = "remember"
	ActionEditDraft    = "edit_draft"
	ActionApprove      = "approve_cmd"
	ActionReject       = "reject_cmd"
	ActionReply        = "reply_cmd"
	ActionUnsubscribe  = "unsubscribe"
	ActionStop         = "stop"
	ActionAbort        = "abort"
	ActionInvalid      = "invalid"
	ActionNoRouteMatch = "no_route_match"
)

// RouteResult is the deterministic output of Router.RouteEvent / Router.Parse.
type RouteResult struct {
	Mode             string `json:"mode"`
	Action           string `json:"action,omitempty"`
	Arg              string `json:"arg,omitempty"`
	GateMode         string `json:"gate_mode,omitempty"`
	ExecutorType     string `json:"executor_type,omitempty"`
	RadarMode        string `json:"radar_mode,omitempty"`
	Prefix           string `json:"prefix,omitempty"`
	AgentName        string `json:"agent_name,omitempty"`
	Label            string `json:"label,omitempty"`
	Body             string `json:"body,omitempty"`
	Cleaned          string `json:"cleaned,omitempty"`
	MatchedLayer     string `json:"matched_layer,omitempty"`
	BlockedExclusive bool   `json:"blocked_exclusive,omitempty"`
	Intent           string `json:"intent,omitempty"`
	StopBoundary     string `json:"stop_boundary,omitempty"`
	ReadOnly         bool   `json:"read_only,omitempty"`
	PolicyDowngraded bool   `json:"policy_downgraded,omitempty"`
	PolicyReason     string `json:"policy_reason,omitempty"`
	ResolvedEnv      string `json:"resolved_env,omitempty"`
	AutoReply        *bool  `json:"auto_reply,omitempty"`
}

// DispatchMetadata materializes deterministic route policy fields into dispatch metadata.
func (r RouteResult) DispatchMetadata() map[string]string {
	out := make(map[string]string)
	if r.Intent != "" {
		out[guard.MetaKeyIntent] = r.Intent
	}
	if r.StopBoundary != "" {
		out[guard.MetaKeyStopBoundary] = r.StopBoundary
		out[guard.MetaKeyAutoFixStopBoundary] = r.StopBoundary
	}
	if r.ReadOnly {
		out[guard.MetaKeyReadOnly] = guard.MetaFlagTrue
	}
	if r.PolicyDowngraded {
		out[guard.MetaKeyCodeFixDowngraded] = guard.MetaFlagTrue
	}
	if r.PolicyReason != "" {
		out[guard.MetaKeyCodeFixPolicyReason] = r.PolicyReason
	}
	if r.ResolvedEnv != "" {
		out[guard.MetaKeyResolvedEnv] = r.ResolvedEnv
	}
	if r.AutoReply != nil {
		if *r.AutoReply {
			out[guard.MetaKeyAutoReply] = guard.MetaFlagTrue
		} else {
			out[guard.MetaKeyAutoReply] = guard.MetaFlagFalse
		}
	}
	return out
}

// RouteMatch aliases RouteResult for event-aware layered routing.
type RouteMatch = RouteResult

type prefixRoute struct {
	AgentName string
	Label     string
}

type compiledAgentMatcher struct {
	AgentName              string
	Label                  string
	MentionPatterns        []*regexp.Regexp
	MatchChannels          map[string]struct{}
	MatchThreads           map[string]struct{}
	MatchThreadNames       []string
	MatchThreadNameRegexes []*regexp.Regexp
	MatchKeywords          []*regexp.Regexp
	ExclusiveThread        bool
}

type routerTable struct {
	defaultAgent             string
	coordinatorPrefix        string
	dropUnmatchedGroupEvents bool
	routes                   map[string]prefixRoute
	agents                   map[string]prefixRoute
	agentsLower              map[string]prefixRoute
	agentConfigs             map[string]config.AgentConfig
	ownerSet                 map[string]struct{}
	ownerIDs                 []string
	matchers                 []compiledAgentMatcher
}

// Router classifies incoming events deterministically across 6 priority layers
// with Last-Known-Good (LKG) atomic reload safety and a persistent group directory cache.
type Router struct {
	mu               sync.Mutex
	baseCfg          *config.Config
	dataDir          string
	extraAgents      map[string]config.AgentConfig
	dirCache         atomic.Pointer[DirectoryCache]
	table            atomic.Pointer[routerTable]
	followups        *FollowupWatermarkTracker
	policyMu         sync.RWMutex
	dispatchPolicies []sdk.DispatchPolicy
}

var (
	reStatus      = regexp.MustCompile(`(?i)^/status$`)
	reHelp        = regexp.MustCompile(`(?i)^/help$`)
	reDigest      = regexp.MustCompile(`(?i)^/digest$`)
	reMenu        = regexp.MustCompile(`(?i)^/menu(?:\s+(\S+))?$`)
	reGate        = regexp.MustCompile(`(?i)^/gate(?:\s+(\S+))?$`)
	reEngine      = regexp.MustCompile(`(?i)^/(?:engine|executor)(?:\s+(\S+))?$`)
	reRadar       = regexp.MustCompile(`(?i)^/radar(?:\s+(\S+))?$`)
	rePause       = regexp.MustCompile(`(?i)^/pause$`)
	reResume      = regexp.MustCompile(`(?i)^/resume$`)
	reReset       = regexp.MustCompile(`(?i)^/(?:reset|new)$`)
	reRemember    = regexp.MustCompile(`(?is)^/remember(?:\s+(.*))?$`)
	reEditDraft   = regexp.MustCompile(`(?is)^/edit(?:\s+(\S+)(?:\s+(.*))?)?$`)
	reApprove     = regexp.MustCompile(`(?is)^/approve(?:\s+(\S+)(?:\s+(.*))?)?$`)
	reReject      = regexp.MustCompile(`(?is)^/reject(?:\s+(\S+)(?:\s+(.*))?)?$`)
	reReply       = regexp.MustCompile(`(?is)^/reply(?:\s+(.*))?$`)
	reUnsubscribe = regexp.MustCompile(`(?i)^/unsubscribe(?:\s+(\S+))?$`)
	reStop        = regexp.MustCompile(`(?i)^/stop(?:\s+(\S+))?$`)
	reAbort       = regexp.MustCompile(`(?i)^/abort(?:\s+(\S+))?$`)
	// ReApprovalID matches approval IDs such as APR-123 or WS-APR-123 in control and quote commands.
	ReApprovalID   = regexp.MustCompile(`(?i)\b((?:[A-Z0-9]+-)?APR-[A-Z0-9_-]+)\b`)
	reDMQuoteReply = regexp.MustCompile(`(?is)^(?:回复|reply)\s*[:：]\s*(.+)$`)
	rePrefix       = regexp.MustCompile(`(?s)^(/[a-zA-Z][a-zA-Z0-9_-]*)(?:\s+(.*))?$`)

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
	if cfg == nil {
		cfg = &config.Config{}
	}
	r := &Router{
		baseCfg:     cfg,
		dataDir:     strings.TrimSpace(cfg.Workspace.DataDir),
		extraAgents: make(map[string]config.AgentConfig),
		followups:   NewFollowupWatermarkTracker(),
	}
	r.dirCache.Store(NewDirectoryCache(cfg.Workspace.DataDir))
	tbl, err := buildRouterTable(cfg, nil, false)
	if err != nil {
		tbl = &routerTable{
			defaultAgent: cfg.Roles.Default,
			routes:       make(map[string]prefixRoute),
			agents:       make(map[string]prefixRoute),
			agentsLower:  make(map[string]prefixRoute),
			ownerSet:     make(map[string]struct{}),
		}
	}
	r.table.Store(tbl)
	return r
}

// Config returns the Router's active base Config under its internal lock.
func (r *Router) Config() *config.Config {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.baseCfg
}

// DirectoryCache returns the Router's persistent group directory cache.
func (r *Router) DirectoryCache() *DirectoryCache {
	if r == nil {
		return nil
	}
	return r.dirCache.Load()
}

func (r *Router) currentTable() *routerTable {
	if r == nil {
		return &routerTable{}
	}
	if tbl := r.table.Load(); tbl != nil {
		return tbl
	}
	return &routerTable{}
}

// ValidateRouterConfig compiles and validates routing rules for cfg and optional decl
// without mutating any live Router instance.
func ValidateRouterConfig(cfg *config.Config, decl DeclarativeProvider) error {
	if cfg == nil {
		return errcode.ErrConfigInvalid.WithMsg("config is nil")
	}
	var extra map[string]config.AgentConfig
	if decl != nil {
		extra = decl.DeclarativeAgents()
	}
	_, err := buildRouterTable(cfg, extra, true)
	return err
}

// Reload atomically compiles and swaps in an updated routing table from cfg and optional decl.
// If any MatchKeywords regex or route constraint is invalid, the Last-Known-Good table is retained
// and ErrConfigInvalid is returned.
func (r *Router) Reload(cfg *config.Config, decl DeclarativeProvider) error {
	if r == nil {
		return errcode.ErrInternal.WithMsg("router is nil")
	}
	if cfg == nil {
		return errcode.ErrConfigInvalid.WithMsg("config is nil")
	}
	var extra map[string]config.AgentConfig
	if decl != nil {
		extra = decl.DeclarativeAgents()
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	nextTbl, err := buildRouterTable(cfg, extra, true)
	if err != nil {
		return err
	}
	r.baseCfg = cfg
	r.extraAgents = make(map[string]config.AgentConfig, len(extra))
	for k, v := range extra {
		r.extraAgents[k] = v
	}
	newDir := strings.TrimSpace(cfg.Workspace.DataDir)
	if newDir != "" && (r.dirCache.Load() == nil || newDir != r.dataDir) {
		r.dirCache.Store(NewDirectoryCache(newDir))
		r.dataDir = newDir
	}
	r.table.Store(nextTbl)
	return nil
}

// RegisterAgents dynamically merges additional agents/routes (e.g. from L1 declarative plugin packs)
// without overriding explicit routes already configured in config.yaml.
func (r *Router) RegisterAgents(extra map[string]config.AgentConfig) {
	if r == nil || len(extra) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.extraAgents == nil {
		r.extraAgents = make(map[string]config.AgentConfig, len(extra))
	}
	for k, v := range extra {
		r.extraAgents[k] = v
	}
	base := r.baseCfg
	if base == nil {
		base = &config.Config{}
	}
	if tbl, err := buildRouterTable(base, r.extraAgents, false); err == nil {
		r.table.Store(tbl)
	}
}

func buildRouterTable(cfg *config.Config, extra map[string]config.AgentConfig, strictRegex bool) (*routerTable, error) {
	if strictRegex {
		for pIdx, pm := range cfg.Plugins {
			for i, kw := range pm.MatchKeywords {
				if trimmed := strings.TrimSpace(kw); trimmed != "" {
					if _, err := regexp.Compile(trimmed); err != nil {
						return nil, errcode.ErrConfigInvalid.
							WithMsg(fmt.Sprintf("plugins[%d].match_keywords[%d] invalid RE2 regex %q: %v", pIdx, i, kw, err)).
							Wrap(err)
					}
				}
			}
		}
	}

	routes := make(map[string]prefixRoute, len(cfg.Agents)+len(extra))
	agents := make(map[string]prefixRoute, len(cfg.Agents)+len(extra)+1)
	agentsLower := make(map[string]prefixRoute, len(cfg.Agents)+len(extra)+1)
	agentConfigs := make(map[string]config.AgentConfig, len(cfg.Agents)+len(extra)+1)
	matchers := make([]compiledAgentMatcher, 0, len(cfg.Agents)+len(extra))

	addAgent := func(name string, agent cfgAgentSource) error {
		trimmedName := strings.TrimSpace(name)
		if trimmedName == "" {
			return nil
		}
		lowerName := strings.ToLower(trimmedName)
		if agent.isExtra {
			if existingPR, exists := agentsLower[lowerName]; exists {
				if pfx := normalizePrefix(agent.cfg.RoutePrefix); pfx != "" {
					if _, pfxExists := routes[pfx]; !pfxExists {
						routes[pfx] = existingPR
					}
				}
				cm, err := compileAgentMatcher(existingPR.AgentName, existingPR.Label, agent.cfg, strictRegex)
				if err != nil {
					return err
				}
				if cm.hasRules() {
					matchers = append(matchers, cm)
				}
				return nil
			}
		}

		label := guard.NonEmpty(agent.cfg.RouteLabel, trimmedName)
		pr := prefixRoute{AgentName: trimmedName, Label: label}
		agents[trimmedName] = pr
		agentsLower[lowerName] = pr
		agentConfigs[lowerName] = agent.cfg

		if pfx := normalizePrefix(agent.cfg.RoutePrefix); pfx != "" {
			if !agent.isExtra {
				routes[pfx] = pr
			} else if _, exists := routes[pfx]; !exists {
				routes[pfx] = pr
			}
		}

		cm, err := compileAgentMatcher(trimmedName, label, agent.cfg, strictRegex)
		if err != nil {
			return err
		}
		if cm.hasRules() {
			matchers = append(matchers, cm)
		}
		return nil
	}

	baseNames := make([]string, 0, len(cfg.Agents))
	for name := range cfg.Agents {
		baseNames = append(baseNames, name)
	}
	sort.Strings(baseNames)
	for _, name := range baseNames {
		if err := addAgent(name, cfgAgentSource{cfg: cfg.Agents[name], isExtra: false}); err != nil {
			return nil, err
		}
	}

	extraNames := make([]string, 0, len(extra))
	for name := range extra {
		extraNames = append(extraNames, name)
	}
	sort.Strings(extraNames)
	for _, name := range extraNames {
		if err := addAgent(name, cfgAgentSource{cfg: extra[name], isExtra: true}); err != nil {
			return nil, err
		}
	}

	if def := strings.TrimSpace(cfg.Roles.Default); def != "" {
		if _, exists := agentsLower[strings.ToLower(def)]; !exists {
			pr := prefixRoute{AgentName: def, Label: def}
			agents[def] = pr
			agentsLower[strings.ToLower(def)] = pr
		}
	}
	owners := make(map[string]struct{}, len(cfg.Gate.OwnerIDs))
	ownerIDs := make([]string, 0, len(cfg.Gate.OwnerIDs))
	for _, id := range cfg.Gate.OwnerIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			if _, dup := owners[trimmed]; !dup {
				owners[trimmed] = struct{}{}
				ownerIDs = append(ownerIDs, trimmed)
			}
		}
	}
	coordPrefix := ""
	if cfg.Roles.Coordinator != "" {
		if coord, ok := cfg.Agents[cfg.Roles.Coordinator]; ok {
			coordPrefix = normalizePrefix(coord.RoutePrefix)
		}
	}

	return &routerTable{
		defaultAgent:             cfg.Roles.Default,
		coordinatorPrefix:        coordPrefix,
		dropUnmatchedGroupEvents: cfg.Router.DropUnmatchedGroupEvents,
		routes:                   routes,
		agents:                   agents,
		agentsLower:              agentsLower,
		agentConfigs:             agentConfigs,
		ownerSet:                 owners,
		ownerIDs:                 ownerIDs,
		matchers:                 matchers,
	}, nil
}

type cfgAgentSource struct {
	cfg     config.AgentConfig
	isExtra bool
}

func normalizePrefix(raw string) string {
	pfx := strings.ToLower(strings.TrimSpace(raw))
	if pfx == "" {
		return ""
	}
	if !strings.HasPrefix(pfx, "/") {
		pfx = "/" + pfx
	}
	return pfx
}

func (m compiledAgentMatcher) hasRules() bool {
	return len(m.MentionPatterns) > 0 ||
		len(m.MatchThreads) > 0 ||
		len(m.MatchThreadNames) > 0 ||
		len(m.MatchThreadNameRegexes) > 0 ||
		len(m.MatchKeywords) > 0
}

func (m compiledAgentMatcher) allowsChannel(channel string) bool {
	if len(m.MatchChannels) == 0 {
		return true
	}
	_, ok := m.MatchChannels[strings.ToLower(strings.TrimSpace(channel))]
	return ok
}

func (m compiledAgentMatcher) hasThreadConstraint() bool {
	return len(m.MatchThreads) > 0 || len(m.MatchThreadNames) > 0 || len(m.MatchThreadNameRegexes) > 0
}

func (m compiledAgentMatcher) matchesThreadTitle(title string) bool {
	if strings.TrimSpace(title) == "" {
		return false
	}
	for _, pat := range m.MatchThreadNames {
		if MatchesThreadName(title, pat) {
			return true
		}
	}
	for _, re := range m.MatchThreadNameRegexes {
		if re.MatchString(title) {
			return true
		}
	}
	return false
}

func (m compiledAgentMatcher) matchesKeyword(utterance string) bool {
	for _, re := range m.MatchKeywords {
		if re.MatchString(utterance) {
			return true
		}
	}
	return false
}

func compileAgentMatcher(agentName, label string, cfg config.AgentConfig, strictRegex bool) (compiledAgentMatcher, error) {
	out := compiledAgentMatcher{
		AgentName:       agentName,
		Label:           label,
		ExclusiveThread: cfg.ExclusiveThread,
	}
	if len(cfg.MatchChannels) > 0 {
		out.MatchChannels = make(map[string]struct{}, len(cfg.MatchChannels))
		for _, ch := range cfg.MatchChannels {
			if t := strings.ToLower(strings.TrimSpace(ch)); t != "" {
				out.MatchChannels[t] = struct{}{}
			}
		}
	}
	if len(cfg.MatchThreads) > 0 {
		out.MatchThreads = make(map[string]struct{}, len(cfg.MatchThreads))
		for _, tid := range cfg.MatchThreads {
			if t := strings.TrimSpace(tid); t != "" {
				out.MatchThreads[t] = struct{}{}
			}
		}
	}
	for i, tn := range cfg.MatchThreadNames {
		t := strings.TrimSpace(tn)
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, "re:") {
			pat := strings.TrimSpace(strings.TrimPrefix(t, "re:"))
			re, err := regexp.Compile(pat)
			if err != nil {
				if strictRegex {
					return compiledAgentMatcher{}, errcode.ErrConfigInvalid.
						WithMsg(fmt.Sprintf("agents.%s.match_thread_names[%d] invalid RE2 regex %q: %v", agentName, i, pat, err)).
						Wrap(err)
				}
				continue
			}
			out.MatchThreadNameRegexes = append(out.MatchThreadNameRegexes, re)
			continue
		}
		out.MatchThreadNames = append(out.MatchThreadNames, t)
	}
	for _, alias := range cfg.MentionAliases {
		cleanAlias := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(alias), "@"))
		if cleanAlias == "" {
			continue
		}
		pat := `(?i)(?:^|[\s([{"'，。！？、])@` + regexp.QuoteMeta(cleanAlias) + `(?:$|[\s)\]}"'，。！？、,:;!?])`
		if re, err := regexp.Compile(pat); err == nil {
			out.MentionPatterns = append(out.MentionPatterns, re)
		}
	}
	for i, kw := range cfg.MatchKeywords {
		trimmed := strings.TrimSpace(kw)
		if trimmed == "" {
			continue
		}
		re, err := regexp.Compile(trimmed)
		if err != nil {
			if strictRegex {
				return compiledAgentMatcher{}, errcode.ErrConfigInvalid.
					WithMsg(fmt.Sprintf("agents.%s.match_keywords[%d] invalid RE2 regex %q: %v", agentName, i, kw, err)).
					Wrap(err)
			}
			continue
		}
		out.MatchKeywords = append(out.MatchKeywords, re)
	}
	return out, nil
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
	tbl := r.currentTable()
	if pr, exists := tbl.agents[trimmed]; exists {
		return pr.AgentName, pr.Label, true
	}
	if pr, exists := tbl.agentsLower[strings.ToLower(trimmed)]; exists {
		return pr.AgentName, pr.Label, true
	}
	return "", "", false
}

// ResolveAgentAlias resolves either a canonical XTwin agent name or an external tracker alias
// (orchestrator_target.agent, orchestrator_target.role_key, or route_label) to the canonical
// XTwin agent key and display label.
func (r *Router) ResolveAgentAlias(name string) (canonicalName, label string, ok bool) {
	if r == nil {
		return "", "", false
	}
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", "", false
	}
	if canonical, lbl, found := r.ResolveAgent(trimmed); found {
		return canonical, lbl, true
	}
	tbl := r.currentTable()
	if len(tbl.agentConfigs) == 0 {
		return "", "", false
	}
	keys := make([]string, 0, len(tbl.agentConfigs))
	for k := range tbl.agentConfigs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		cfg := tbl.agentConfigs[k]
		if strings.EqualFold(strings.TrimSpace(cfg.OrchestratorTarget["agent"]), trimmed) ||
			strings.EqualFold(strings.TrimSpace(cfg.OrchestratorTarget["role_key"]), trimmed) ||
			strings.EqualFold(strings.TrimSpace(cfg.RouteLabel), trimmed) {
			if pr, exists := tbl.agents[k]; exists {
				return pr.AgentName, pr.Label, true
			}
			if pr, exists := tbl.agentsLower[strings.ToLower(k)]; exists {
				return pr.AgentName, pr.Label, true
			}
			return k, strings.TrimSpace(guard.NonEmpty(cfg.RouteLabel, k)), true
		}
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

// AgentConfig returns the compiled AgentConfig for agentName (case-insensitive).
func (r *Router) AgentConfig(agentName string) (config.AgentConfig, bool) {
	if r == nil {
		return config.AgentConfig{}, false
	}
	trimmed := strings.ToLower(strings.TrimSpace(agentName))
	if trimmed == "" {
		return config.AgentConfig{}, false
	}
	tbl := r.currentTable()
	cfg, ok := tbl.agentConfigs[trimmed]
	return cfg, ok
}

// AgentAutoReplyPolicy returns the per-route auto_reply setting and whether it was explicitly configured.
func (r *Router) AgentAutoReplyPolicy(agentName string) (allowed bool, explicit bool) {
	agentCfg, ok := r.AgentConfig(agentName)
	if !ok {
		return true, false
	}
	return agentCfg.AutoReplyOverride()
}

// SetDispatchPolicies attaches optional pluggable DispatchPolicy extensions evaluated during routing.
func (r *Router) SetDispatchPolicies(policies ...sdk.DispatchPolicy) {
	if r == nil {
		return
	}
	clean := make([]sdk.DispatchPolicy, 0, len(policies))
	for _, p := range policies {
		if p != nil {
			clean = append(clean, p)
		}
	}
	r.policyMu.Lock()
	r.dispatchPolicies = clean
	r.policyMu.Unlock()
}

// DispatchPolicies returns a snapshot of the Router's active DispatchPolicy extensions.
func (r *Router) DispatchPolicies() []sdk.DispatchPolicy {
	if r == nil {
		return nil
	}
	r.policyMu.RLock()
	defer r.policyMu.RUnlock()
	if len(r.dispatchPolicies) == 0 {
		return nil
	}
	out := make([]sdk.DispatchPolicy, len(r.dispatchPolicies))
	copy(out, r.dispatchPolicies)
	return out
}

// EvaluateDispatchPolicies evaluates all mounted DispatchPolicy extensions for req and merges
// their verdicts deterministically (stopping immediately on a Block decision).
func (r *Router) EvaluateDispatchPolicies(ctx context.Context, req sdk.DispatchPolicyRequest) (sdk.DispatchPolicyDecision, bool) {
	return mergeDispatchPolicyDecisions(r.DispatchPolicies(), func(pol sdk.DispatchPolicy) (sdk.DispatchPolicyDecision, error) {
		return pol.EvaluatePolicy(ctx, req)
	})
}

// EvaluateSyncDispatchPolicies evaluates mounted SyncDispatchPolicy extensions synchronously
// for context-free routing and admission checks.
func (r *Router) EvaluateSyncDispatchPolicies(req sdk.DispatchPolicyRequest) (sdk.DispatchPolicyDecision, bool) {
	return mergeDispatchPolicyDecisions(r.DispatchPolicies(), func(pol sdk.DispatchPolicy) (sdk.DispatchPolicyDecision, error) {
		sp, ok := pol.(sdk.SyncDispatchPolicy)
		if !ok {
			return sdk.DispatchPolicyDecision{}, nil
		}
		return sp.EvaluatePolicySync(req)
	})
}

func mergeDispatchPolicyDecisions(
	policies []sdk.DispatchPolicy,
	eval func(sdk.DispatchPolicy) (sdk.DispatchPolicyDecision, error),
) (sdk.DispatchPolicyDecision, bool) {
	if len(policies) == 0 {
		return sdk.DispatchPolicyDecision{}, false
	}
	var merged sdk.DispatchPolicyDecision
	var anyHandled bool
	for _, pol := range policies {
		dec, err := eval(pol)
		if err != nil {
			continue
		}
		if dec.Handled {
			anyHandled = true
			merged.Handled = true
		}
		if dec.EffectiveIntent != "" {
			merged.EffectiveIntent = dec.EffectiveIntent
		}
		if dec.RouteAction != "" {
			merged.RouteAction = dec.RouteAction
		}
		if dec.StopBoundary != "" || (dec.PolicyDowngraded != nil && *dec.PolicyDowngraded) {
			merged.StopBoundary = dec.StopBoundary
		}
		if dec.ReadOnly != nil {
			v := *dec.ReadOnly
			merged.ReadOnly = &v
		}
		if dec.PolicyDowngraded != nil {
			v := *dec.PolicyDowngraded
			merged.PolicyDowngraded = &v
		}
		if dec.PolicyReason != "" {
			merged.PolicyReason = dec.PolicyReason
		}
		if dec.AuditAction != "" {
			merged.AuditAction = dec.AuditAction
			merged.AuditStatus = dec.AuditStatus
			merged.AuditReason = dec.AuditReason
		}
		if dec.MutatedText != "" {
			merged.MutatedText = dec.MutatedText
		}
		if len(dec.MetaSet) > 0 {
			if merged.MetaSet == nil {
				merged.MetaSet = make(map[string]string, len(dec.MetaSet))
			}
			for k, v := range dec.MetaSet {
				merged.MetaSet[k] = v
			}
		}
		if len(dec.MetaDelete) > 0 {
			merged.MetaDelete = append(merged.MetaDelete, dec.MetaDelete...)
		}
		if len(dec.DecisionOptions) > 0 {
			merged.DecisionOptions = append([]string(nil), dec.DecisionOptions...)
		}
		if len(dec.DraftOptions) > 0 {
			merged.DraftOptions = append([]string(nil), dec.DraftOptions...)
		}
		if dec.Block {
			merged.Block = true
			merged.BlockCode = dec.BlockCode
			merged.BlockReason = dec.BlockReason
			return merged, true
		}
	}
	return merged, anyHandled
}

// ApplyDispatchPolicies evaluates mounted DispatchPolicy extensions for route/meta at stage
// and applies any returned route/metadata mutations.
func (r *Router) ApplyDispatchPolicies(
	ctx context.Context,
	ev sdk.Event,
	route *RouteResult,
	meta map[string]string,
	stage sdk.DispatchPolicyStage,
	utterance string,
	requestedIntent string,
) (sdk.DispatchPolicyDecision, bool) {
	if r == nil {
		return sdk.DispatchPolicyDecision{}, false
	}
	dec, handled := r.EvaluateDispatchPolicies(ctx, buildDispatchPolicyRequest(ev, route, meta, stage, utterance, requestedIntent))
	if !handled {
		return dec, false
	}
	applyDispatchPolicyDecision(route, meta, dec)
	return dec, true
}

// ApplySyncDispatchPolicies evaluates mounted SyncDispatchPolicy extensions synchronously
// without requiring a Context and applies any returned route/metadata mutations.
func (r *Router) ApplySyncDispatchPolicies(
	ev sdk.Event,
	route *RouteResult,
	meta map[string]string,
	stage sdk.DispatchPolicyStage,
	utterance string,
	requestedIntent string,
) (sdk.DispatchPolicyDecision, bool) {
	if r == nil {
		return sdk.DispatchPolicyDecision{}, false
	}
	dec, handled := r.EvaluateSyncDispatchPolicies(buildDispatchPolicyRequest(ev, route, meta, stage, utterance, requestedIntent))
	if !handled {
		return dec, false
	}
	applyDispatchPolicyDecision(route, meta, dec)
	return dec, true
}

func buildDispatchPolicyRequest(
	ev sdk.Event,
	route *RouteResult,
	meta map[string]string,
	stage sdk.DispatchPolicyStage,
	utterance string,
	requestedIntent string,
) sdk.DispatchPolicyRequest {
	agentName := ""
	routeIntent := ""
	routeAction := ""
	wasDowngraded := false
	if route != nil {
		agentName = route.AgentName
		routeIntent = route.Intent
		routeAction = route.Action
		wasDowngraded = route.PolicyDowngraded
	}
	return sdk.DispatchPolicyRequest{
		Stage:            stage,
		Event:            ev,
		Text:             utterance,
		AgentName:        agentName,
		RouteIntent:      routeIntent,
		RouteAction:      routeAction,
		RequestedIntent:  requestedIntent,
		PolicyDowngraded: wasDowngraded,
		Metadata:         meta,
	}
}

func applyDispatchPolicyDecision(route *RouteResult, meta map[string]string, dec sdk.DispatchPolicyDecision) {
	if route != nil {
		if dec.EffectiveIntent != "" {
			route.Intent = dec.EffectiveIntent
		}
		if dec.StopBoundary != "" || (dec.PolicyDowngraded != nil && *dec.PolicyDowngraded) {
			route.StopBoundary = dec.StopBoundary
		}
		if dec.ReadOnly != nil {
			route.ReadOnly = *dec.ReadOnly
		}
		if dec.PolicyDowngraded != nil {
			route.PolicyDowngraded = *dec.PolicyDowngraded
		}
		if dec.PolicyReason != "" {
			route.PolicyReason = dec.PolicyReason
		}
		if dec.RouteAction != "" && strings.TrimSpace(route.Action) == "" {
			route.Action = dec.RouteAction
		}
	}
	if meta != nil {
		for k, v := range dec.MetaSet {
			meta[k] = v
		}
		for _, k := range dec.MetaDelete {
			delete(meta, k)
		}
	}
}

// RouteMandateFingerprint computes the live Mandate fingerprint for agentName.
func (r *Router) RouteMandateFingerprint(agentName string, gate store.GateState) (string, bool) {
	if r == nil {
		return "", false
	}
	r.mu.Lock()
	cfg := r.baseCfg
	r.mu.Unlock()
	mandate, ok := guard.BuildRouteMandate(cfg, agentName, gate)
	if !ok {
		return "", false
	}
	return guard.ComputeRouteMandateFingerprint(mandate), true
}

// VerifyPreSendMandate re-verifies live Mandate state and recorded fingerprint prior to outbound delivery.
func (r *Router) VerifyPreSendMandate(agentName string, gate store.GateState, recordedFingerprint string, requireAutoReply bool) (guard.MandateVerificationResult, error) {
	var cfg *config.Config
	if r != nil {
		r.mu.Lock()
		cfg = r.baseCfg
		r.mu.Unlock()
	}
	return guard.RevalidatePreSendMandate(cfg, agentName, gate, recordedFingerprint, requireAutoReply)
}

// FollowupWatermarks returns the Router's thread-safe unread_followup_ids watermark tracker.
func (r *Router) FollowupWatermarks() *FollowupWatermarkTracker {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.followups == nil {
		r.followups = NewFollowupWatermarkTracker()
	}
	return r.followups
}

// IsOwnerAllowed returns true when no owner whitelist is configured or actorID is explicitly allowed.
func (r *Router) IsOwnerAllowed(actorID string) bool {
	tbl := r.currentTable()
	if len(tbl.ownerSet) == 0 {
		return true
	}
	_, ok := tbl.ownerSet[strings.TrimSpace(actorID)]
	return ok
}

// Parse deterministically classifies an incoming text payload (delegating to RouteEvent).
func (r *Router) Parse(rawText string) RouteResult {
	return r.routeEvent(sdk.Event{Text: rawText}, false)
}

// RouteEvent deterministically classifies an incoming sdk.Event across 6 strict priority layers:
//  1. Built-in Control Slash Commands (/status, /help, /digest, /pause, /resume, /gate, /engine, /executor, /radar, /remember, /reset)
//  2. Explicit /prefix route command
//  3. @MentionAliases in the user's new utterance (excluding quoted_text)
//  4. MatchThreads / MatchThreadNames binding (honoring ExclusiveThread + MatchKeywords)
//  5. MatchKeywords RE2 regex match in the user's new utterance (excluding quoted_text)
//  6. Roles.Default fallback
func (r *Router) RouteEvent(ev sdk.Event) RouteMatch {
	return r.routeEvent(ev, true)
}

// RouteEventReadOnly classifies ev across the 6 priority layers without mutating the directory cache.
func (r *Router) RouteEventReadOnly(ev sdk.Event) RouteMatch {
	return r.routeEvent(ev, false)
}

func (r *Router) routeEvent(ev sdk.Event, observeDirectory bool) RouteMatch {
	var threadTitle string
	if dc := r.DirectoryCache(); dc != nil {
		if observeDirectory {
			threadTitle = dc.ObserveEvent(ev)
		} else {
			threadTitle = dc.ResolveEventTitle(ev)
		}
	} else {
		threadTitle = guard.ExtractEventThreadTitle(ev)
	}

	if ev.Metadata != nil {
		if menuTok := guard.NonEmpty(ev.Metadata[sdk.MetaKeyMenuIntentID], ev.Metadata[sdk.MetaKeyIntentID]); menuTok != "" {
			return RouteResult{
				Mode:         RouteModeControl,
				Action:       ActionMenu,
				Arg:          menuTok,
				Body:         menuTok,
				Cleaned:      strings.TrimSpace(ev.Text),
				MatchedLayer: RouteModeControl,
			}
		}
	}

	cleaned := strings.TrimSpace(ev.Text)
	if cleaned == "" {
		return RouteResult{Mode: RouteModeIgnore, Action: "empty_message"}
	}

	utteranceRaw, quotedRaw := guard.SplitQuotedUtterance(ev)
	utterance := strings.TrimSpace(utteranceRaw)
	if utterance == "" {
		utterance = cleaned
	}

	tbl := r.currentTable()

	// Layer 1: Built-in control slash commands (evaluated on user's new utterance).
	if ctrl, ok := parseControlWithTable(utterance); ok {
		ctrl.Cleaned = cleaned
		ctrl.MatchedLayer = RouteModeControl
		return ctrl
	}

	// Layer 1b: DM quote quick-approval / quick-rejection / quick-reply against an approval notice.
	if quickCtrl, ok := parseDMQuoteQuickApproval(ev, utterance, quotedRaw); ok {
		quickCtrl.Cleaned = cleaned
		quickCtrl.MatchedLayer = RouteModeControl
		return quickCtrl
	}

	// Layer 2: Explicit /prefix route command (plus coordinator /pm <control> aliases).
	if m := rePrefix.FindStringSubmatch(utterance); len(m) > 0 {
		pfx := strings.ToLower(m[1])
		body := strings.TrimSpace(m[2])
		if body != "" && (pfx == tbl.coordinatorPrefix || pfx == "/pm") {
			if ctrl, ok := parseControlWithTable("/" + body); ok {
				ctrl.Cleaned = cleaned
				ctrl.MatchedLayer = RouteModeControl
				return ctrl
			}
		}
		if route, ok := tbl.routes[pfx]; ok {
			return r.finalizeAgentRoute(ev, utterance, RouteResult{
				Mode:         RouteModeDirect,
				Prefix:       pfx,
				AgentName:    route.AgentName,
				Label:        route.Label,
				Body:         body,
				Cleaned:      cleaned,
				MatchedLayer: "prefix",
			})
		}
	}

	if ev.Kind == "trigger" && ev.Metadata != nil {
		if whTarget := strings.TrimSpace(ev.Metadata["webhook_target_agent"]); whTarget != "" {
			if resolvedName, resolvedLabel, ok := r.ResolveAgent(whTarget); ok {
				return r.finalizeAgentRoute(ev, utterance, RouteResult{
					Mode:         RouteModeDirect,
					AgentName:    resolvedName,
					Label:        resolvedLabel,
					Body:         utterance,
					Cleaned:      cleaned,
					MatchedLayer: "webhook_target",
				})
			}
		}
	}

	mentionedNames := ""
	if ev.Metadata != nil {
		mentionedNames = strings.TrimSpace(ev.Metadata[sdk.MetaKeyMentionedNames])
	}

	// Layer 3: @MentionAliases match against new utterance or adapter-preserved message mentions (never quoted_text), respecting MatchChannels.
	for _, matcher := range tbl.matchers {
		if len(matcher.MentionPatterns) == 0 || !matcher.allowsChannel(ev.Channel) {
			continue
		}
		for _, re := range matcher.MentionPatterns {
			if re.MatchString(utterance) || (mentionedNames != "" && re.MatchString(mentionedNames)) {
				return r.finalizeAgentRoute(ev, utterance, RouteResult{
					Mode:         RouteModeDirect,
					AgentName:    matcher.AgentName,
					Label:        matcher.Label,
					Body:         utterance,
					Cleaned:      cleaned,
					MatchedLayer: MatchedLayerMentionAlias,
				})
			}
		}
	}

	// Layer 4: MatchThreads / MatchThreadNames binding (exact threadID matchers evaluated before title matchers).
	// Evaluate all thread-bound specialists before applying ExclusiveThread blocking so multiple specialists
	// sharing an exclusive room never prematurely block each other's keywords.
	var blockedExclusive *compiledAgentMatcher
	for pass := 0; pass < 2; pass++ {
		for i := range tbl.matchers {
			matcher := &tbl.matchers[i]
			if !matcher.hasThreadConstraint() || !matcher.allowsChannel(ev.Channel) {
				continue
			}
			var matched bool
			if pass == 0 {
				if tid := strings.TrimSpace(ev.ThreadID); tid != "" && len(matcher.MatchThreads) > 0 {
					_, matched = matcher.MatchThreads[tid]
				}
			} else if threadTitle != "" && (len(matcher.MatchThreadNames) > 0 || len(matcher.MatchThreadNameRegexes) > 0) {
				matched = matcher.matchesThreadTitle(threadTitle)
			}
			if !matched {
				continue
			}
			if len(matcher.MatchKeywords) == 0 || matcher.matchesKeyword(utterance) {
				return r.finalizeAgentRoute(ev, utterance, RouteResult{
					Mode:         RouteModeDirect,
					AgentName:    matcher.AgentName,
					Label:        matcher.Label,
					Body:         utterance,
					Cleaned:      cleaned,
					MatchedLayer: "thread_binding",
				})
			}
			if matcher.ExclusiveThread && blockedExclusive == nil {
				blockedExclusive = matcher
			}
		}
	}
	if blockedExclusive != nil {
		return RouteResult{
			Mode:             RouteModeIgnore,
			Action:           "exclusive_thread_filtered",
			AgentName:        blockedExclusive.AgentName,
			Label:            blockedExclusive.Label,
			Cleaned:          cleaned,
			MatchedLayer:     "exclusive_thread",
			BlockedExclusive: true,
		}
	}

	// Layer 5: Global MatchKeywords regex match against new utterance (excluding quoted_text).
	for _, matcher := range tbl.matchers {
		if len(matcher.MatchKeywords) == 0 || matcher.hasThreadConstraint() || !matcher.allowsChannel(ev.Channel) {
			continue
		}
		if matcher.matchesKeyword(utterance) {
			return r.finalizeAgentRoute(ev, utterance, RouteResult{
				Mode:         RouteModeDirect,
				AgentName:    matcher.AgentName,
				Label:        matcher.Label,
				Body:         utterance,
				Cleaned:      cleaned,
				MatchedLayer: "keyword",
			})
		}
	}

	// Layer 6: Roles.Default fallback (guarded against unmatched group events when configured).
	if tbl.dropUnmatchedGroupEvents && guard.IsGroupEvent(ev) {
		return RouteResult{
			Mode:         RouteModeIgnore,
			Action:       ActionNoRouteMatch,
			Cleaned:      cleaned,
			MatchedLayer: ActionNoRouteMatch,
		}
	}
	return r.finalizeAgentRoute(ev, utterance, RouteResult{
		Mode:         RouteModeDefault,
		AgentName:    tbl.defaultAgent,
		Label:        tbl.defaultAgent,
		Body:         utterance,
		Cleaned:      cleaned,
		MatchedLayer: RouteModeDefault,
	})
}

func (r *Router) resolveThreadTitle(ev sdk.Event) string {
	if r != nil {
		if dc := r.DirectoryCache(); dc != nil {
			return dc.ResolveEventTitle(ev)
		}
	}
	return guard.ExtractEventThreadTitle(ev)
}

func (r *Router) finalizeAgentRoute(ev sdk.Event, utterance string, res RouteResult) RouteResult {
	if agentCfg, ok := r.AgentConfig(res.AgentName); ok {
		if agentCfg.AutoReply != nil {
			v := *agentCfg.AutoReply
			res.AutoReply = &v
		}
		if resolvedEnv := agentCfg.ResolveThreadEnv(ev.ThreadID, r.resolveThreadTitle(ev)); resolvedEnv != "" {
			res.ResolvedEnv = resolvedEnv
		}
	}
	r.ApplySyncDispatchPolicies(ev, &res, nil, sdk.DispatchPolicyStageRoute, utterance, "")
	return res
}

func parseControlWithTable(cleaned string) (RouteResult, bool) {
	if reStatus.MatchString(cleaned) {
		return RouteResult{Mode: RouteModeControl, Action: ActionStatus, Cleaned: cleaned}, true
	}
	if reHelp.MatchString(cleaned) {
		return RouteResult{Mode: RouteModeControl, Action: ActionHelp, Cleaned: cleaned}, true
	}
	if reDigest.MatchString(cleaned) {
		return RouteResult{Mode: RouteModeControl, Action: ActionDigest, Cleaned: cleaned}, true
	}
	if m := reMenu.FindStringSubmatch(cleaned); len(m) > 0 {
		arg := strings.TrimSpace(m[1])
		return RouteResult{Mode: RouteModeControl, Action: ActionMenu, Arg: arg, Body: arg, Cleaned: cleaned}, true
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
	if m := reEditDraft.FindStringSubmatch(cleaned); len(m) > 0 {
		return RouteResult{
			Mode:    RouteModeControl,
			Action:  ActionEditDraft,
			Arg:     strings.TrimSpace(m[1]),
			Body:    strings.TrimSpace(m[2]),
			Cleaned: cleaned,
		}, true
	}
	if m := reApprove.FindStringSubmatch(cleaned); len(m) > 0 {
		return RouteResult{
			Mode:    RouteModeControl,
			Action:  ActionApprove,
			Arg:     strings.TrimSpace(m[1]),
			Body:    strings.TrimSpace(m[2]),
			Cleaned: cleaned,
		}, true
	}
	if m := reReject.FindStringSubmatch(cleaned); len(m) > 0 {
		return RouteResult{
			Mode:    RouteModeControl,
			Action:  ActionReject,
			Arg:     strings.TrimSpace(m[1]),
			Body:    strings.TrimSpace(m[2]),
			Cleaned: cleaned,
		}, true
	}
	if m := reReply.FindStringSubmatch(cleaned); len(m) > 0 {
		return RouteResult{
			Mode:    RouteModeControl,
			Action:  ActionReply,
			Body:    strings.TrimSpace(m[1]),
			Cleaned: cleaned,
		}, true
	}
	if m := reUnsubscribe.FindStringSubmatch(cleaned); len(m) > 0 {
		return RouteResult{
			Mode:    RouteModeControl,
			Action:  ActionUnsubscribe,
			Arg:     strings.TrimSpace(m[1]),
			Cleaned: cleaned,
		}, true
	}
	if m := reStop.FindStringSubmatch(cleaned); len(m) > 0 {
		return RouteResult{
			Mode:    RouteModeControl,
			Action:  ActionStop,
			Arg:     strings.TrimSpace(m[1]),
			Cleaned: cleaned,
		}, true
	}
	if m := reAbort.FindStringSubmatch(cleaned); len(m) > 0 {
		return RouteResult{
			Mode:    RouteModeControl,
			Action:  ActionAbort,
			Arg:     strings.TrimSpace(m[1]),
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

// IsDirectMessageEvent reports whether ev originates from a 1:1 direct message surface.
func IsDirectMessageEvent(ev sdk.Event) bool {
	return isDirectMessageEvent(ev)
}

func isDirectMessageEvent(ev sdk.Event) bool {
	if strings.HasPrefix(strings.TrimSpace(ev.ThreadID), "dm:") {
		return true
	}
	if ev.Metadata != nil && strings.EqualFold(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeDirect) {
		return true
	}
	return false
}

func parseDMQuoteQuickApproval(ev sdk.Event, utterance, quoted string) (RouteResult, bool) {
	if !isDirectMessageEvent(ev) {
		return RouteResult{}, false
	}
	aprID := ""
	if ev.Metadata != nil {
		aprID = strings.TrimSpace(ev.Metadata[sdk.MetaKeyApprovalID])
	}
	if aprID == "" && strings.TrimSpace(quoted) != "" {
		if m := ReApprovalID.FindStringSubmatch(quoted); len(m) > 1 {
			aprID = strings.TrimSpace(m[1])
		}
	}
	if aprID == "" {
		return RouteResult{}, false
	}

	if m := reDMQuoteReply.FindStringSubmatch(strings.TrimSpace(utterance)); len(m) > 1 {
		body := strings.TrimSpace(m[1])
		if body != "" {
			return RouteResult{
				Mode:   RouteModeControl,
				Action: ActionReply,
				Arg:    aprID,
				Body:   body,
			}, true
		}
	}

	norm := NormalizeAckText(strings.TrimSpace(utterance))
	if norm == "ye"+"s" {
		return RouteResult{
			Mode:   RouteModeControl,
			Action: ActionApprove,
			Arg:    aprID,
		}, true
	}
	switch norm {
	case "approve", "approved", "ok", "okay", "yep", "lgtm", "send",
		"通过", "同意", "确认", "批准", "放行", "发送", "发", "好", "好的", "可以", "✅", "👍":
		return RouteResult{
			Mode:   RouteModeControl,
			Action: ActionApprove,
			Arg:    aprID,
		}, true
	case sdk.ApprovalActionReject, "rejected", "no", "deny", "ignore", "cancel",
		"拒绝", "驳回", "忽略", "取消", "不发", "❌", "👎":
		return RouteResult{
			Mode:   RouteModeControl,
			Action: ActionReject,
			Arg:    aprID,
		}, true
	default:
		return RouteResult{}, false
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
