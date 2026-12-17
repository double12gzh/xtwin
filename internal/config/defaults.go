package config

import (
	"fmt"
	"path/filepath"
	"strings"
)

const (
	defaultVaultID      = "default"
	defaultMainBranch   = "main"
	defaultExecutorType = "echo"
	defaultRenderMode   = "markdown"
)

func boolPtr(v bool) *bool {
	return &v
}

func intPtr(v int) *int {
	return &v
}

func dedupTrimmedStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		clean := strings.TrimSpace(item)
		if clean == "" {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out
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
	if cfg.Workspace.ServiceLabel == "" {
		safeName := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(cfg.Workspace.Name), " ", "-"))
		if safeName == "" {
			safeName = defaultVaultID
		}
		cfg.Workspace.ServiceLabel = "io.xtwin." + safeName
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
		cfg.Executor.Type = defaultExecutorType
	}
	cfg.Executor.Type = strings.ToLower(strings.TrimSpace(cfg.Executor.Type))
	if cfg.Executor.RenderMode == "" {
		cfg.Executor.RenderMode = defaultRenderMode
	}
	if cfg.Executor.StripThinkTags == nil {
		cfg.Executor.StripThinkTags = boolPtr(true)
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
		if agent.CWD != "" {
			agent.CWD = resolveRelPath(cfg.WorkspaceRoot, agent.CWD, "")
		}
		if agent.Executor != "" {
			agent.Executor = strings.ToLower(strings.TrimSpace(agent.Executor))
		}
		agent.AdmissionMode = strings.ToLower(strings.TrimSpace(agent.AdmissionMode))
		if agent.AdmissionMode == "" {
			agent.AdmissionMode = AdmissionModeAuto
		}
		cfg.Agents[name] = agent
	}
	if cfg.Executors.Pi != nil {
		if cfg.Executors.Pi.CWD != "" {
			cfg.Executors.Pi.CWD = resolveRelPath(cfg.WorkspaceRoot, cfg.Executors.Pi.CWD, "")
		}
		if cfg.Executors.Pi.SessionDir != "" {
			cfg.Executors.Pi.SessionDir = resolveRelPath(cfg.WorkspaceRoot, cfg.Executors.Pi.SessionDir, "")
		} else {
			cfg.Executors.Pi.SessionDir = filepath.Join(cfg.Workspace.DataDir, "pi-sessions")
		}
	}
	if cfg.Executors.ACP != nil && cfg.Executors.ACP.CWD != "" {
		cfg.Executors.ACP.CWD = resolveRelPath(cfg.WorkspaceRoot, cfg.Executors.ACP.CWD, "")
	}
	if cfg.Roles.Default == "" {
		for name := range cfg.Agents {
			cfg.Roles.Default = name
			break
		}
	}
	if cfg.Budget.MonthlyLimitUSD > 0 && cfg.Budget.WarnPercent <= 0 {
		cfg.Budget.WarnPercent = 80
	}
	if cfg.Web.Enabled && strings.TrimSpace(cfg.Web.Addr) == "" {
		cfg.Web.Addr = "127.0.0.1:8080"
	}
	if strings.TrimSpace(cfg.Web.AuthTokenEnv) == "" {
		cfg.Web.AuthTokenEnv = DefaultWebAuthTokenEnv
	}
	if strings.TrimSpace(cfg.Web.SessionKeyEnv) == "" {
		cfg.Web.SessionKeyEnv = DefaultWebSessionKeyEnv
	}
	if len(cfg.Web.ExpectedHosts) > 0 {
		cleaned := make([]string, 0, len(cfg.Web.ExpectedHosts))
		for _, h := range cfg.Web.ExpectedHosts {
			if trimmed := strings.ToLower(strings.TrimSpace(h)); trimmed != "" {
				cleaned = append(cleaned, trimmed)
			}
		}
		cfg.Web.ExpectedHosts = cleaned
	}

	if strings.TrimSpace(cfg.Security.LockfilePath) != "" {
		cfg.Security.LockfilePath = resolveRelPath(cfg.WorkspaceRoot, cfg.Security.LockfilePath, "")
	}
	if len(cfg.Capabilities.Dismissed) > 0 {
		seen := make(map[string]struct{}, len(cfg.Capabilities.Dismissed))
		cleaned := make([]string, 0, len(cfg.Capabilities.Dismissed))
		for _, raw := range cfg.Capabilities.Dismissed {
			norm := strings.ToLower(strings.TrimSpace(raw))
			if norm == "" {
				continue
			}
			if _, dup := seen[norm]; dup {
				continue
			}
			seen[norm] = struct{}{}
			cleaned = append(cleaned, norm)
		}
		cfg.Capabilities.Dismissed = cleaned
	}

	applyReliabilityAndKnowledgeDefaults(cfg)
}

func applyReliabilityAndKnowledgeDefaults(cfg *Config) {
	if cfg.Admission.FilterPureAck == nil {
		cfg.Admission.FilterPureAck = boolPtr(true)
	}
	if cfg.Admission.MinLength == nil {
		cfg.Admission.MinLength = intPtr(defaultAdmissionMinLength)
	}
	if cfg.Admission.MaxInlineChars == 0 {
		cfg.Admission.MaxInlineChars = 16384
	}
	if !cfg.Vision.Enabled && cfg.Admission.Vision != nil {
		cfg.Vision = *cfg.Admission.Vision
	}

	if strings.TrimSpace(cfg.Outbox.DedupTTL) == "" {
		cfg.Outbox.DedupTTL = "24h"
	}
	if strings.TrimSpace(cfg.Outbox.DeferredTTL) == "" {
		cfg.Outbox.DeferredTTL = "24h"
	}
	if cfg.Outbox.DeferredMaxItems == 0 {
		cfg.Outbox.DeferredMaxItems = 200
	}
	if cfg.Outbox.RetentionDays == 0 {
		cfg.Outbox.RetentionDays = 30
	}

	if cfg.Knowledge.Inject.Enabled == nil {
		cfg.Knowledge.Inject.Enabled = boolPtr(true)
	}
	if cfg.Knowledge.Inject.TopK == 0 {
		cfg.Knowledge.Inject.TopK = 3
	}
	if cfg.Knowledge.Inject.MaxChars == 0 {
		cfg.Knowledge.Inject.MaxChars = 2400
	}
	if strings.TrimSpace(cfg.Knowledge.Embedding.APIKeyEnv) == "" {
		cfg.Knowledge.Embedding.APIKeyEnv = "OPENAI_API_KEY"
	}
	if strings.TrimSpace(cfg.Knowledge.Embedding.Model) == "" {
		cfg.Knowledge.Embedding.Model = "text-embedding-3-small"
	}
	if strings.TrimSpace(cfg.Knowledge.Embedding.Timeout) == "" {
		cfg.Knowledge.Embedding.Timeout = "5s"
	}

	for i := range cfg.Knowledge.Vaults {
		v := &cfg.Knowledge.Vaults[i]
		v.ID = strings.TrimSpace(v.ID)
		if v.ID == "" && i == 0 {
			v.ID = defaultVaultID
		}
		v.Mode = strings.ToLower(strings.TrimSpace(v.Mode))
		if v.Mode == "" {
			v.Mode = VaultModeLocal
		}
		if v.Mode == VaultModeLocal {
			v.RootPath = resolveRelPath(cfg.WorkspaceRoot, v.RootPath, "vault")
		} else if strings.TrimSpace(v.RootPath) != "" {
			v.RootPath = resolveRelPath(cfg.WorkspaceRoot, v.RootPath, "")
		}
		if strings.TrimSpace(v.DraftsDir) == "" {
			v.DraftsDir = "00-Drafts"
		}
		if strings.TrimSpace(v.PublishedDir) == "" {
			v.PublishedDir = "01-Notes"
		}
		v.PublishedDirs = dedupTrimmedStrings(v.PublishedDirs)
		if strings.TrimSpace(v.GitDefaultBranch) == "" {
			v.GitDefaultBranch = defaultMainBranch
		}
		v.GitWriteStrategy = strings.ToLower(strings.TrimSpace(v.GitWriteStrategy))
		if v.GitWriteStrategy == "" {
			v.GitWriteStrategy = GitWritePRBranch
		}
	}

	for name, repo := range cfg.Repos {
		if repo.BlockQuickActions == nil {
			repo.BlockQuickActions = boolPtr(true)
		}
		cfg.Repos[name] = repo
	}

	if cfg.Channels.DingTalk != nil && strings.TrimSpace(cfg.Channels.DingTalk.MaxCommandAge) == "" {
		cfg.Channels.DingTalk.MaxCommandAge = "90s"
	}

	cfg.Store.Driver = strings.ToLower(strings.TrimSpace(cfg.Store.Driver))
	if cfg.Store.Driver == "" {
		cfg.Store.Driver = StoreDriverSQLite
	}
	if strings.TrimSpace(cfg.Store.DSNEnv) == "" {
		cfg.Store.DSNEnv = DefaultPostgresDSNEnv
	}
	if cfg.Store.MaxOpenConns == 0 {
		cfg.Store.MaxOpenConns = 25
	}
	if cfg.Store.MaxIdleConns == 0 {
		cfg.Store.MaxIdleConns = 5
	}
	if strings.TrimSpace(cfg.Store.NotifyChannel) == "" {
		cfg.Store.NotifyChannel = DefaultPostgresNotifyChannel
	}

	applyNotificationDefaults(cfg)
}

func applyNotificationDefaults(cfg *Config) {
	if strings.TrimSpace(cfg.Notifications.QuietHours.Timezone) == "" {
		cfg.Notifications.QuietHours.Timezone = DefaultQuietHoursTimezone
	}
	if cfg.Notifications.QuietHours.BypassHighRisk == nil {
		cfg.Notifications.QuietHours.BypassHighRisk = boolPtr(true)
	}
	if strings.TrimSpace(cfg.Notifications.ValueDigest.Schedule) == "" {
		cfg.Notifications.ValueDigest.Schedule = ValueDigestScheduleWeekly
	} else {
		cfg.Notifications.ValueDigest.Schedule = strings.ToLower(strings.TrimSpace(cfg.Notifications.ValueDigest.Schedule))
	}
	if cfg.Notifications.ValueDigest.Hour == nil {
		cfg.Notifications.ValueDigest.Hour = intPtr(DefaultValueDigestHour)
	}
	if strings.TrimSpace(cfg.Notifications.ValueDigest.Weekday) == "" {
		cfg.Notifications.ValueDigest.Weekday = DefaultValueDigestWeekday
	} else {
		cfg.Notifications.ValueDigest.Weekday = strings.ToLower(strings.TrimSpace(cfg.Notifications.ValueDigest.Weekday))
	}
}
