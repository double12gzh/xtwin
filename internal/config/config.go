// Package config loads a workspace's config.yaml and .env secrets with zero hardcoded tenant defaults.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// Gate mode constants.
const (
	GateAuto        = "AUTO"
	GateAutoLowRisk = "AUTO_LOW_RISK"
	GateAllManual   = "ALL_MANUAL"
)

// Preset constants.
const (
	PresetSolo = "solo"
	PresetTeam = "team"
)

// WorkspaceConfig defines paths and naming for a single XTwin workspace.
type WorkspaceConfig struct {
	Name         string `json:"name" yaml:"name"`
	TaskIDPrefix string `json:"task_id_prefix" yaml:"task_id_prefix"`
	DataDir      string `json:"data_dir" yaml:"data_dir"`
	LogDir       string `json:"log_dir" yaml:"log_dir"`
	PluginsDir   string `json:"plugins_dir" yaml:"plugins_dir"`
}

// IdentityConfig defines user-visible presentation metadata for the twin.
type IdentityConfig struct {
	DisplayName string `json:"display_name" yaml:"display_name"`
	ReplyPrefix string `json:"reply_prefix" yaml:"reply_prefix"`
}

// GateConfig configures deterministic human-in-the-loop safety gates.
type GateConfig struct {
	Mode     string   `json:"mode" yaml:"mode"`
	Paused   bool     `json:"paused" yaml:"paused"`
	OwnerIDs []string `json:"owner_ids,omitempty" yaml:"owner_ids,omitempty"`
}

// RolesConfig binds canonical framework roles to named agents in Agents.
type RolesConfig struct {
	Default     string `json:"default" yaml:"default"`
	Coordinator string `json:"coordinator,omitempty" yaml:"coordinator,omitempty"`
}

// AgentConfig defines one specialist or personal twin persona.
type AgentConfig struct {
	Description string            `json:"description,omitempty" yaml:"description,omitempty"`
	SoulFile    string            `json:"soul_file,omitempty" yaml:"soul_file,omitempty"`
	MemoryFile  string            `json:"memory_file,omitempty" yaml:"memory_file,omitempty"`
	RoutePrefix string            `json:"route_prefix,omitempty" yaml:"route_prefix,omitempty"`
	RouteLabel  string            `json:"route_label,omitempty" yaml:"route_label,omitempty"`
	Env         map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
}

// ExecutorConfig configures the active execution backend.
type ExecutorConfig struct {
	Type       string            `json:"type" yaml:"type"`
	Model      string            `json:"model,omitempty" yaml:"model,omitempty"`
	BaseURL    string            `json:"base_url,omitempty" yaml:"base_url,omitempty"`
	APIKeyEnv  string            `json:"api_key_env,omitempty" yaml:"api_key_env,omitempty"`
	Command    []string          `json:"command,omitempty" yaml:"command,omitempty"`
	Timeout    string            `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	RenderMode string            `json:"render_mode,omitempty" yaml:"render_mode,omitempty"`
	Env        map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
}

// TimeoutDuration parses ExecutorConfig.Timeout with a safe 60s fallback.
func (e ExecutorConfig) TimeoutDuration() time.Duration {
	if strings.TrimSpace(e.Timeout) != "" {
		if d, err := time.ParseDuration(strings.TrimSpace(e.Timeout)); err == nil && d > 0 {
			return d
		}
	}
	return 60 * time.Second
}

// MCPServerConfig declares a Model Context Protocol tool server attached to the workspace.
type MCPServerConfig struct {
	Name      string            `json:"name" yaml:"name"`
	Transport string            `json:"transport" yaml:"transport"` // stdio | http
	Command   []string          `json:"command,omitempty" yaml:"command,omitempty"`
	URL       string            `json:"url,omitempty" yaml:"url,omitempty"`
	Env       map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
}

// Config is the resolved runtime configuration for an XTwin workspace.
type Config struct {
	Version       string                 `json:"version" yaml:"version"`
	Preset        string                 `json:"preset" yaml:"preset"`
	Workspace     WorkspaceConfig        `json:"workspace" yaml:"workspace"`
	Identity      IdentityConfig         `json:"identity" yaml:"identity"`
	Gate          GateConfig             `json:"gate" yaml:"gate"`
	Roles         RolesConfig            `json:"roles" yaml:"roles"`
	Agents        map[string]AgentConfig `json:"agents" yaml:"agents"`
	Executor      ExecutorConfig         `json:"executor" yaml:"executor"`
	Plugins       []sdk.PluginManifest   `json:"plugins,omitempty" yaml:"plugins,omitempty"`
	MCPServers    []MCPServerConfig      `json:"mcp_servers,omitempty" yaml:"mcp_servers,omitempty"`
	WorkspaceRoot string                 `json:"workspace_root" yaml:"-"`
	ConfigPath    string                 `json:"config_path" yaml:"-"`
}

// Load resolves workspaceRoot/configPath, loads .env without overwriting existing process env vars,
// parses YAML, applies sane defaults, and validates required invariants.
func Load(workspaceDir, explicitConfigPath string) (*Config, error) {
	cfgPath, wsRoot, err := resolvePaths(workspaceDir, explicitConfigPath)
	if err != nil {
		return nil, err
	}

	LoadDotEnv(filepath.Join(wsRoot, ".env"))

	raw, err := os.ReadFile(cfgPath) // #nosec G304 -- user-selected workspace config file
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errcode.ErrConfigNotFound.WithMsg(fmt.Sprintf("config file not found: %s", cfgPath)).Wrap(err)
		}
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("failed to read config: %v", err)).Wrap(err)
	}

	var cfg Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid YAML in %s: %v", cfgPath, err)).Wrap(err)
	}

	cfg.WorkspaceRoot = wsRoot
	cfg.ConfigPath = cfgPath
	applyDefaults(&cfg)
	applyEnvOverrides(&cfg)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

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

func applyDefaults(cfg *Config) {
	if cfg.Version == "" {
		cfg.Version = "1"
	}
	if cfg.Preset == "" {
		cfg.Preset = PresetSolo
	}
	if cfg.Workspace.Name == "" {
		cfg.Workspace.Name = filepath.Base(cfg.WorkspaceRoot)
	}
	if cfg.Workspace.TaskIDPrefix == "" {
		cfg.Workspace.TaskIDPrefix = "T"
	}
	cfg.Workspace.TaskIDPrefix = strings.ToUpper(strings.TrimSpace(cfg.Workspace.TaskIDPrefix))
	cfg.Workspace.DataDir = resolveRelPath(cfg.WorkspaceRoot, cfg.Workspace.DataDir, "data")
	cfg.Workspace.LogDir = resolveRelPath(cfg.WorkspaceRoot, cfg.Workspace.LogDir, "logs")
	cfg.Workspace.PluginsDir = resolveRelPath(cfg.WorkspaceRoot, cfg.Workspace.PluginsDir, "plugins")

	if cfg.Identity.DisplayName == "" {
		cfg.Identity.DisplayName = "XTwin"
	}
	if cfg.Identity.ReplyPrefix == "" {
		cfg.Identity.ReplyPrefix = fmt.Sprintf("[%s]", cfg.Identity.DisplayName)
	}

	if cfg.Gate.Mode == "" {
		if cfg.Preset == PresetTeam {
			cfg.Gate.Mode = GateAllManual
		} else {
			cfg.Gate.Mode = GateAuto
		}
	}
	cfg.Gate.Mode = strings.ToUpper(strings.TrimSpace(cfg.Gate.Mode))

	if cfg.Executor.Type == "" {
		cfg.Executor.Type = "echo"
	}
	cfg.Executor.Type = strings.ToLower(strings.TrimSpace(cfg.Executor.Type))
	if cfg.Executor.RenderMode == "" {
		cfg.Executor.RenderMode = "markdown"
	}

	if cfg.Agents == nil {
		cfg.Agents = map[string]AgentConfig{
			"assistant": {
				Description: "Default XTwin assistant",
				RoutePrefix: "/ask",
				RouteLabel:  "General Assistant",
			},
		}
	}
	for name, agent := range cfg.Agents {
		if agent.SoulFile != "" {
			agent.SoulFile = resolveRelPath(cfg.WorkspaceRoot, agent.SoulFile, "")
		}
		if agent.MemoryFile != "" {
			agent.MemoryFile = resolveRelPath(cfg.WorkspaceRoot, agent.MemoryFile, "")
		}
		cfg.Agents[name] = agent
	}
	if cfg.Roles.Default == "" {
		for name := range cfg.Agents {
			cfg.Roles.Default = name
			break
		}
	}
}

func applyEnvOverrides(cfg *Config) {
	if owners := strings.TrimSpace(os.Getenv("XTWIN_OWNER_IDS")); owners != "" {
		cfg.Gate.OwnerIDs = ParseCSV(owners)
	}
	if mode := strings.TrimSpace(os.Getenv("XTWIN_GATE_MODE")); mode != "" {
		cfg.Gate.Mode = strings.ToUpper(mode)
	}
	if execType := strings.TrimSpace(os.Getenv("XTWIN_EXECUTOR_TYPE")); execType != "" {
		cfg.Executor.Type = strings.ToLower(execType)
	}
}

// Validate checks critical configuration invariants.
func (c *Config) Validate() error {
	switch c.Gate.Mode {
	case GateAuto, GateAutoLowRisk, GateAllManual:
	default:
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("unsupported gate.mode %q (expected AUTO, AUTO_LOW_RISK, or ALL_MANUAL)", c.Gate.Mode))
	}
	if len(c.Agents) == 0 {
		return errcode.ErrConfigInvalid.WithMsg("at least one agent must be configured under agents")
	}
	if _, ok := c.Agents[c.Roles.Default]; !ok {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("roles.default %q does not exist in agents", c.Roles.Default))
	}
	return nil
}

// ReadAgentSoul loads an agent's SOUL.md (and optional MEMORY.md) if present.
func (c *Config) ReadAgentSoul(agentName string) string {
	agent, ok := c.Agents[agentName]
	if !ok {
		return ""
	}
	var parts []string
	if agent.SoulFile != "" {
		if b, err := os.ReadFile(agent.SoulFile); err == nil { // #nosec G304 -- workspace-scoped agent persona file
			if s := strings.TrimSpace(string(b)); s != "" {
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

// LoadDotEnv parses a simple KEY=VALUE .env file without overwriting existing env vars.
func LoadDotEnv(path string) map[string]string {
	loaded := make(map[string]string)
	raw, err := os.ReadFile(path) // #nosec G304 -- explicit workspace .env file
	if err != nil {
		return loaded
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if k == "" {
			continue
		}
		loaded[k] = v
		if _, exists := os.LookupEnv(k); !exists {
			_ = os.Setenv(k, v)
		}
	}
	return loaded
}

// ParseCSV splits a comma- or whitespace-separated list into trimmed non-empty tokens.
func ParseCSV(raw string) []string {
	cleaned := strings.ReplaceAll(raw, ",", " ")
	fields := strings.Fields(cleaned)
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if t := strings.TrimSpace(f); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func resolveRelPath(root, configured, fallbackRel string) string {
	val := strings.TrimSpace(configured)
	if val == "" {
		if fallbackRel == "" {
			return ""
		}
		val = fallbackRel
	}
	if filepath.IsAbs(val) {
		return filepath.Clean(val)
	}
	return filepath.Join(root, val)
}
