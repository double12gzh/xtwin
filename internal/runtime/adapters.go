package runtime

import (
	"io"
	"path/filepath"
	"strings"

	acpadapter "github.com/double12gzh/xtwin/internal/adapters/acp"
	"github.com/double12gzh/xtwin/internal/adapters/dingtalk"
	"github.com/double12gzh/xtwin/internal/adapters/feishu"
	"github.com/double12gzh/xtwin/internal/adapters/forge"
	"github.com/double12gzh/xtwin/internal/adapters/multica"
	"github.com/double12gzh/xtwin/internal/adapters/orca"
	piadapter "github.com/double12gzh/xtwin/internal/adapters/pi"
	"github.com/double12gzh/xtwin/internal/adapters/rdpolicy"
	"github.com/double12gzh/xtwin/internal/adapters/telegram"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const adapterPluginSource = "adapter"

// MountConfiguredAdapters mounts enabled executor, channel, tracker, and forge adapters onto host.
func MountConfiguredAdapters(cfg *config.Config, st store.Repository, host *pluginhost.Host) {
	_ = mountConfiguredAdaptersWithClosers(cfg, st, host, execrt.DefaultSubprocessBudget())
}

func mountConfiguredAdaptersWithClosers(cfg *config.Config, st store.Repository, host *pluginhost.Host, budget *execrt.SubprocessBudget) []io.Closer {
	return mountConfiguredAdaptersWithPreserved(cfg, st, host, nil, budget)
}

func mountConfiguredAdaptersWithPreserved(cfg *config.Config, st store.Repository, host *pluginhost.Host, preserved map[string]sdk.ServeableChannel, budget *execrt.SubprocessBudget) []io.Closer {
	if cfg == nil || host == nil {
		return nil
	}
	if budget == nil {
		budget = execrt.DefaultSubprocessBudget()
	}
	var closers []io.Closer
	if cfg.Executors.Multica != nil && (cfg.Executors.Multica.Enabled || cfg.Executor.Type == "multica" || cfg.HasAgentUsingExecutor("multica")) {
		mc := multica.New(*cfg.Executors.Multica)
		mc.SetSubprocessLimiter(budget.Acquire)
		host.MountExecutor(mc, adapterPluginSource)
		host.MountTracker(mc, adapterPluginSource)
	}
	if cfg.Executors.Orca != nil && (cfg.Executors.Orca.Enabled || cfg.Executor.Type == "orca" || cfg.HasAgentUsingExecutor("orca")) {
		host.MountExecutor(orca.New(*cfg.Executors.Orca), adapterPluginSource)
	}
	if piCfg, mountPi := ResolvePiMountConfig(cfg); mountPi {
		piExec := piadapter.New(piCfg, cfg.WorkspaceRoot, st)
		piExec.SetCallerTokenMinter(execrt.NewCallerTokenMinter(cfg.Workspace.DataDir))
		host.MountExecutor(piExec, adapterPluginSource)
		closers = append(closers, piExec)
	}
	if acpCfg, mountACP := ResolveACPMountConfig(cfg); mountACP {
		acpExec := acpadapter.New(acpCfg, cfg.WorkspaceRoot, st)
		acpExec.SetCallerTokenMinter(execrt.NewCallerTokenMinter(cfg.Workspace.DataDir))
		host.MountExecutor(acpExec, adapterPluginSource)
	}
	if cfg.Channels.Feishu != nil && cfg.Channels.Feishu.Enabled {
		if existing, ok := preserved["feishu"]; ok {
			if fc, isFeishu := existing.(*feishu.Channel); isFeishu {
				fc.SetOwnerIDs(cfg.Gate.OwnerIDs)
			}
			host.MountChannel(existing, adapterPluginSource)
		} else {
			fc := feishu.NewChannel(*cfg.Channels.Feishu)
			fc.SetReplyPrefix(cfg.Identity.ReplyPrefix)
			fc.SetOwnerIDs(cfg.Gate.OwnerIDs)
			fc.SetSubprocessLimiter(budget.Acquire)
			host.MountChannel(fc, adapterPluginSource)
		}
	}
	if cfg.Channels.Telegram != nil && cfg.Channels.Telegram.Enabled {
		if existing, ok := preserved["telegram"]; ok {
			if tc, isTelegram := existing.(*telegram.Channel); isTelegram {
				tc.SetOwnerIDs(cfg.Gate.OwnerIDs)
			}
			host.MountChannel(existing, adapterPluginSource)
		} else {
			tc := telegram.NewChannel(*cfg.Channels.Telegram)
			tc.SetOwnerIDs(cfg.Gate.OwnerIDs)
			host.MountChannel(tc, adapterPluginSource)
		}
	}
	if cfg.Channels.DingTalk != nil && cfg.Channels.DingTalk.Enabled {
		if existing, ok := preserved["dingtalk"]; ok {
			if dc, isDingTalk := existing.(*dingtalk.Channel); isDingTalk {
				dc.SetOwnerIDs(cfg.Gate.OwnerIDs)
				dc.SetAgents(cfg.Agents)
			}
			host.MountChannel(existing, adapterPluginSource)
		} else {
			dc := dingtalk.NewChannel(*cfg.Channels.DingTalk)
			dc.SetReplyPrefix(cfg.Identity.ReplyPrefix)
			dc.SetOwnerIDs(cfg.Gate.OwnerIDs)
			dc.SetAgents(cfg.Agents)
			if ownerDM := strings.TrimSpace(cfg.Gate.OwnerDMThreadID); ownerDM != "" && !strings.HasPrefix(strings.ToLower(ownerDM), "dm:") {
				dc.SetOwnerDMConversationID(ownerDM)
			}
			dc.SetSubprocessLimiter(budget.Acquire)
			if st != nil {
				dc.SetAuditStore(st)
			}
			if dataDir := strings.TrimSpace(cfg.Workspace.DataDir); dataDir != "" {
				dc.SetCardPoolPath(filepath.Join(dataDir, "dingtalk_cards.json"))
				dc.SetPollStatePath(filepath.Join(dataDir, "dingtalk_poll_state.json"))
			}
			host.MountChannel(dc, adapterPluginSource)
		}
	}
	if cfg.Trackers.FeishuBase != nil && cfg.Trackers.FeishuBase.Enabled {
		bt := feishu.NewBaseTracker(*cfg.Trackers.FeishuBase)
		bt.SetSubprocessLimiter(budget.Acquire)
		host.MountTracker(bt, adapterPluginSource)
	}
	seenForges := make(map[string]struct{})
	for _, repo := range cfg.Repos {
		key := strings.ToLower(strings.TrimSpace(repo.Forge))
		if key == "" {
			key = forge.KindGitHub
		}
		if _, ok := seenForges[key]; ok {
			continue
		}
		if fg, err := forge.ForRepo(repo); err == nil {
			host.MountForge(fg, adapterPluginSource)
			seenForges[key] = struct{}{}
		}
	}
	if cfg.IsRDPolicyEnabled() {
		host.MountDispatchPolicy(rdpolicy.NewPolicy(cfg), adapterPluginSource)
		host.MountApprovalHandler(rdpolicy.NewApprovalHandler(), adapterPluginSource)
	}
	return closers
}

// ResolvePiMountConfig determines whether the pi/omp executor adapter should be mounted and returns its effective config.
func ResolvePiMountConfig(cfg *config.Config) (config.PiExecutorConfig, bool) {
	if cfg == nil {
		return config.PiExecutorConfig{}, false
	}
	wantsPi := cfg.Executor.Type == "pi" || cfg.HasAgentUsingExecutor("pi")
	if cfg.Executors.Pi != nil {
		if cfg.Executors.Pi.Enabled || wantsPi {
			return *cfg.Executors.Pi, true
		}
		return config.PiExecutorConfig{}, false
	}
	if wantsPi {
		return config.PiExecutorConfig{Enabled: true}, true
	}
	return config.PiExecutorConfig{}, false
}

// ResolveACPMountConfig determines whether the ACP executor adapter should be mounted and returns its effective config.
func ResolveACPMountConfig(cfg *config.Config) (config.ACPExecutorConfig, bool) {
	if cfg == nil {
		return config.ACPExecutorConfig{}, false
	}
	wantsACP := cfg.Executor.Type == "acp" || cfg.HasAgentUsingExecutor("acp")
	if cfg.Executors.ACP != nil {
		if cfg.Executors.ACP.Enabled || wantsACP {
			return *cfg.Executors.ACP, true
		}
		return config.ACPExecutorConfig{}, false
	}
	if wantsACP {
		return config.ACPExecutorConfig{Enabled: true}, true
	}
	return config.ACPExecutorConfig{}, false
}
