package kernel

import (
	"sort"
	"strings"

	"github.com/double12gzh/xtwin/internal/config"
)

func (e *Engine) resolveKnownAgent(name string) (string, string, bool) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", "", false
	}
	if e.cfg != nil {
		if ag, exists := e.cfg.Agents[trimmed]; exists {
			return trimmed, nonEmpty(strings.TrimSpace(ag.RouteLabel), trimmed), true
		}
		keys := make([]string, 0, len(e.cfg.Agents))
		for k := range e.cfg.Agents {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if strings.EqualFold(k, trimmed) {
				ag := e.cfg.Agents[k]
				return k, nonEmpty(strings.TrimSpace(ag.RouteLabel), k), true
			}
		}
	}
	if e.router != nil {
		if resolved, label, exists := e.router.ResolveAgent(trimmed); exists {
			return resolved, label, true
		}
	}
	if dp, isDP := e.plugins.(DeclarativeProvider); isDP && dp != nil {
		decl := dp.DeclarativeAgents()
		if ag, exists := decl[trimmed]; exists {
			return trimmed, nonEmpty(strings.TrimSpace(ag.RouteLabel), trimmed), true
		}
		keys := make([]string, 0, len(decl))
		for k := range decl {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if strings.EqualFold(k, trimmed) {
				ag := decl[k]
				return k, nonEmpty(strings.TrimSpace(ag.RouteLabel), k), true
			}
		}
	}
	return "", "", false
}

func (e *Engine) resolveAgentAdmissionMode(agentName string) string {
	if e != nil {
		canonical, _, ok := e.resolveKnownAgent(agentName)
		if !ok {
			canonical = strings.TrimSpace(agentName)
		}
		if reg := e.Menu().RegistryIfInitialized(); reg != nil {
			if override := reg.AgentAdmissionMode(canonical); override != "" {
				return override
			}
			if trimmed := strings.TrimSpace(agentName); trimmed != "" && trimmed != canonical {
				if override := reg.AgentAdmissionMode(trimmed); override != "" {
					return override
				}
			}
		}
	}
	var dp DeclarativeProvider
	if d, ok := e.plugins.(DeclarativeProvider); ok {
		dp = d
	}
	return resolveAgentAdmissionMode(e.cfg, dp, agentName)
}

func (e *Engine) lookupAgentConfig(name string) (string, config.AgentConfig) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || e == nil {
		return name, config.AgentConfig{}
	}
	if e.cfg != nil {
		if ag, ok := e.cfg.Agents[name]; ok {
			return name, ag
		}
		if ag, ok := e.cfg.Agents[trimmed]; ok {
			return trimmed, ag
		}
		keys := make([]string, 0, len(e.cfg.Agents))
		for k := range e.cfg.Agents {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if strings.EqualFold(strings.TrimSpace(k), trimmed) {
				return k, e.cfg.Agents[k]
			}
		}
	}
	if dp, isDP := e.plugins.(DeclarativeProvider); isDP && dp != nil {
		decl := dp.DeclarativeAgents()
		if ag, ok := decl[trimmed]; ok {
			return trimmed, ag
		}
		keys := make([]string, 0, len(decl))
		for k := range decl {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if strings.EqualFold(strings.TrimSpace(k), trimmed) {
				return k, decl[k]
			}
		}
	}
	return trimmed, config.AgentConfig{}
}

func (e *Engine) resolveExecutorName(agentName, gateExecutor string) string {
	_, agentCfg := e.lookupAgentConfig(agentName)
	if ex := strings.ToLower(strings.TrimSpace(agentCfg.Executor)); ex != "" {
		return ex
	}
	return nonEmpty(gateExecutor, nonEmpty(e.cfg.Executor.Type, "echo"))
}
