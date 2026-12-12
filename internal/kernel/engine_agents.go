package kernel

import (
	"sort"
	"strings"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
)

func (e *Engine) resolveKnownAgent(name string) (string, string, bool) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", "", false
	}
	cfg := e.currentConfig()
	if cfg != nil {
		if ag, exists := cfg.Agents[trimmed]; exists {
			return trimmed, guard.NonEmpty(strings.TrimSpace(ag.RouteLabel), trimmed), true
		}
		keys := make([]string, 0, len(cfg.Agents))
		for k := range cfg.Agents {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if strings.EqualFold(k, trimmed) {
				ag := cfg.Agents[k]
				return k, guard.NonEmpty(strings.TrimSpace(ag.RouteLabel), k), true
			}
		}
	}
	if e.router != nil {
		if resolved, label, exists := e.router.ResolveAgent(trimmed); exists {
			return resolved, label, true
		}
	}
	if dp, isDP := e.currentPlugins().(intake.DeclarativeProvider); isDP && dp != nil {
		decl := dp.DeclarativeAgents()
		if ag, exists := decl[trimmed]; exists {
			return trimmed, guard.NonEmpty(strings.TrimSpace(ag.RouteLabel), trimmed), true
		}
		keys := make([]string, 0, len(decl))
		for k := range decl {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if strings.EqualFold(k, trimmed) {
				ag := decl[k]
				return k, guard.NonEmpty(strings.TrimSpace(ag.RouteLabel), k), true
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
	var dp intake.DeclarativeProvider
	if d, ok := e.currentPlugins().(intake.DeclarativeProvider); ok {
		dp = d
	}
	return intake.ResolveAgentAdmissionMode(e.currentConfig(), dp, agentName)
}

func (e *Engine) lookupAgentConfig(name string) (string, config.AgentConfig) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || e == nil {
		return name, config.AgentConfig{}
	}
	cfg := e.currentConfig()
	if cfg != nil {
		if ag, ok := cfg.Agents[name]; ok {
			return name, ag
		}
		if ag, ok := cfg.Agents[trimmed]; ok {
			return trimmed, ag
		}
		keys := make([]string, 0, len(cfg.Agents))
		for k := range cfg.Agents {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if strings.EqualFold(strings.TrimSpace(k), trimmed) {
				return k, cfg.Agents[k]
			}
		}
	}
	if dp, isDP := e.currentPlugins().(intake.DeclarativeProvider); isDP && dp != nil {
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
	cfgExecType := ""
	if cfg := e.currentConfig(); cfg != nil {
		cfgExecType = cfg.Executor.Type
	}
	return guard.NonEmpty(gateExecutor, guard.NonEmpty(cfgExecType, "echo"))
}
