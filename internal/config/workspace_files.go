package config

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

func resolvePaths(workspaceDir, explicitConfigPath string) (cfgPath, wsRoot string, err error) {
	if explicit := strings.TrimSpace(explicitConfigPath); explicit != "" {
		absCfg, absErr := filepath.Abs(explicit)
		if absErr != nil {
			return "", "", errcode.ErrParamInvalid.Wrap(absErr)
		}
		if ws := strings.TrimSpace(workspaceDir); ws != "" {
			absWS, wsErr := filepath.Abs(ws)
			if wsErr != nil {
				return "", "", errcode.ErrParamInvalid.Wrap(wsErr)
			}
			return absCfg, absWS, nil
		}
		return absCfg, filepath.Dir(absCfg), nil
	}

	ws := strings.TrimSpace(workspaceDir)
	if ws == "" {
		ws = strings.TrimSpace(os.Getenv("XTWIN_WORKSPACE"))
	}
	if ws == "" {
		wd, wdErr := os.Getwd()
		if wdErr != nil {
			return "", "", errcode.ErrInternal.Wrap(wdErr)
		}
		ws = wd
	}
	absWS, absErr := filepath.Abs(ws)
	if absErr != nil {
		return "", "", errcode.ErrParamInvalid.Wrap(absErr)
	}
	for _, candidate := range []string{"config.yaml", "config.yml", filepath.Join("config", "config.yaml")} {
		p := filepath.Join(absWS, candidate)
		if info, statErr := os.Stat(p); statErr == nil && !info.IsDir() {
			return p, absWS, nil
		}
	}
	return filepath.Join(absWS, "config.yaml"), absWS, nil
}

func resolveRelPath(root, configured, fallbackRel string) string {
	val := strings.TrimSpace(configured)
	if val == "" || (strings.HasPrefix(val, "${") && strings.HasSuffix(val, "}")) {
		if fallbackRel == "" {
			return ""
		}
		val = fallbackRel
	}
	if val == "~" || strings.HasPrefix(val, "~/") {
		if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
			if val == "~" {
				return filepath.Clean(home)
			}
			return filepath.Clean(filepath.Join(home, strings.TrimPrefix(val, "~/")))
		}
	}
	if filepath.IsAbs(val) {
		return filepath.Clean(val)
	}
	return filepath.Join(root, val)
}

// ReadAgentSoul loads an agent's SOUL.md (and optional MEMORY.md) if present, expanding confined {{fragment:<name>}} directives.
func (c *Config) ReadAgentSoul(agentName string) string {
	agent, ok := c.Agents[agentName]
	if !ok {
		return ""
	}
	fragDirs := make([]string, 0, 2)
	if strings.TrimSpace(c.WorkspaceRoot) != "" {
		fragDirs = append(fragDirs, filepath.Join(c.WorkspaceRoot, "agents", "fragments"))
	} else if strings.TrimSpace(agent.SoulFile) != "" {
		fragDirs = append(fragDirs, filepath.Join(filepath.Dir(filepath.Dir(agent.SoulFile)), "fragments"))
	}

	var parts []string
	if agent.SoulFile != "" {
		if b, err := os.ReadFile(agent.SoulFile); err == nil { // #nosec G304 -- workspace-scoped agent persona file
			if s := strings.TrimSpace(string(b)); s != "" {
				if expanded, expErr := ExpandPromptFragments(s, fragDirs...); expErr == nil {
					s = expanded
				}
				parts = append(parts, s)
			}
		}
	}
	if agent.MemoryFile != "" {
		if b, err := os.ReadFile(agent.MemoryFile); err == nil { // #nosec G304 -- workspace-scoped agent memory file
			if s := strings.TrimSpace(string(b)); s != "" {
				parts = append(parts, s)
			}
		}
	}
	return strings.Join(parts, "\n\n---\n\n")
}

// CodeRoots returns deduplicated existing directory paths from configured repository paths and agent CWDs.
func (c *Config) CodeRoots() []string {
	if c == nil {
		return nil
	}
	var raw []string
	repoKeys := make([]string, 0, len(c.Repos))
	for k := range c.Repos {
		repoKeys = append(repoKeys, k)
	}
	for _, k := range repoKeys {
		if p := strings.TrimSpace(c.Repos[k].Path); p != "" {
			raw = append(raw, resolveRelPath(c.WorkspaceRoot, p, ""))
		}
	}
	for _, ag := range c.Agents {
		if p := strings.TrimSpace(ag.CWD); p != "" {
			raw = append(raw, resolveRelPath(c.WorkspaceRoot, p, ""))
		}
	}
	if c.Executors.Pi != nil {
		if p := strings.TrimSpace(c.Executors.Pi.CWD); p != "" {
			raw = append(raw, resolveRelPath(c.WorkspaceRoot, p, ""))
		}
	}
	if c.Executors.ACP != nil {
		if p := strings.TrimSpace(c.Executors.ACP.CWD); p != "" {
			raw = append(raw, resolveRelPath(c.WorkspaceRoot, p, ""))
		}
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, cand := range raw {
		if cand == "" {
			continue
		}
		abs, err := filepath.Abs(cand)
		if err != nil {
			continue
		}
		info, statErr := os.Stat(abs)
		if statErr != nil || !info.IsDir() {
			continue
		}
		if _, dup := seen[abs]; dup {
			continue
		}
		seen[abs] = struct{}{}
		out = append(out, abs)
	}
	return out
}
