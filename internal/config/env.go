package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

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

func applyEnvOverridesWithLookup(cfg *Config, lookup func(string) (string, bool)) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	getenv := func(key string) string {
		v, _ := lookup(key)
		return v
	}
	if owners := strings.TrimSpace(getenv("XTWIN_OWNER_IDS")); owners != "" {
		cfg.Gate.OwnerIDs = ParseCSV(owners)
	}
	if dmThread := strings.TrimSpace(getenv("XTWIN_OWNER_DM_THREAD_ID")); dmThread != "" {
		cfg.Gate.OwnerDMThreadID = dmThread
	}
	if mode := strings.TrimSpace(getenv("XTWIN_GATE_MODE")); mode != "" {
		cfg.Gate.Mode = strings.ToUpper(mode)
	}
	if execType := strings.TrimSpace(getenv("XTWIN_EXECUTOR_TYPE")); execType != "" {
		cfg.Executor.Type = strings.ToLower(execType)
	}
	if storeDriver := strings.TrimSpace(getenv("XTWIN_STORE_DRIVER")); storeDriver != "" {
		cfg.Store.Driver = strings.ToLower(storeDriver)
	}
	if rawEnforce := strings.TrimSpace(getenv("XTWIN_SECURITY_ENFORCE_ON_LOAD")); rawEnforce != "" {
		if b, err := strconv.ParseBool(rawEnforce); err == nil {
			cfg.Security.EnforceOnLoad = b
		}
	}
	if cfg.Channels.Feishu != nil {
		if v := strings.TrimSpace(getenv("FEISHU_APP_ID")); v != "" {
			cfg.Channels.Feishu.AppID = v
		}
		if v := strings.TrimSpace(getenv("FEISHU_BOT_OPEN_ID")); v != "" {
			cfg.Channels.Feishu.BotOpenID = v
		}
		if v := strings.TrimSpace(getenv("FEISHU_TENANT_DOMAIN")); v != "" {
			cfg.Channels.Feishu.TenantDomain = v
		}
		if v := strings.TrimSpace(getenv("FEISHU_DEFAULT_CHAT_ID")); v != "" {
			cfg.Channels.Feishu.DefaultChatID = v
		} else if v := strings.TrimSpace(getenv("FEISHU_GROUP_CHAT_ID")); v != "" && cfg.Channels.Feishu.DefaultChatID == "" {
			cfg.Channels.Feishu.DefaultChatID = v
		}
		if v := strings.TrimSpace(getenv("LARK_CLI_COMMAND")); v != "" {
			cfg.Channels.Feishu.CLIBin = v
		}
	}
	if cfg.Channels.Telegram != nil {
		if v := strings.TrimSpace(getenv("TELEGRAM_DEFAULT_CHAT_ID")); v != "" {
			cfg.Channels.Telegram.DefaultChatID = v
		}
		if v := strings.TrimSpace(getenv("TELEGRAM_API_BASE")); v != "" {
			cfg.Channels.Telegram.APIBase = v
		}
	}
	if cfg.Channels.DingTalk != nil {
		if v := strings.TrimSpace(getenv("XTWIN_CHANNEL_DINGTALK_ENABLED")); v != "" {
			if b, err := strconv.ParseBool(v); err == nil {
				cfg.Channels.DingTalk.Enabled = b
			}
		}
		if v := strings.TrimSpace(getenv("DWS_CLI_COMMAND")); v != "" {
			cfg.Channels.DingTalk.CLIBin = v
		}
		if v := strings.TrimSpace(getenv("DWS_PROFILE")); v != "" {
			cfg.Channels.DingTalk.Profile = v
		}
		if v := strings.TrimSpace(getenv("DINGTALK_DEFAULT_CHAT_ID")); v != "" {
			cfg.Channels.DingTalk.DefaultChatID = v
		}
	}
	if cfg.Channels.DingTalkBroadcast != nil {
		if v := strings.TrimSpace(getenv("XTWIN_CHANNEL_DINGTALK_BROADCAST_ENABLED")); v != "" {
			if b, err := strconv.ParseBool(v); err == nil {
				cfg.Channels.DingTalkBroadcast.Enabled = b
			}
		}
	}
	if v := strings.TrimSpace(getenv("XTWIN_WEB_ENABLED")); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			cfg.Web.Enabled = b
		}
	}
	if v := strings.TrimSpace(getenv("XTWIN_WEB_ADDR")); v != "" {
		cfg.Web.Addr = v
	}
	if cfg.Web.Enabled && strings.TrimSpace(cfg.Web.Addr) == "" {
		cfg.Web.Addr = "127.0.0.1:8080"
	}
	if cfg.Trackers.FeishuBase != nil {
		if v := strings.TrimSpace(getenv("FEISHU_DEFAULT_BASE_TOKEN")); v != "" {
			cfg.Trackers.FeishuBase.BaseToken = v
		}
		if v := strings.TrimSpace(getenv("FEISHU_DEFAULT_TABLE_ID")); v != "" {
			cfg.Trackers.FeishuBase.TableID = v
		}
	}
	if cfg.Executors.Multica != nil {
		if v := strings.TrimSpace(getenv("MULTICA_PROFILE")); v != "" {
			cfg.Executors.Multica.Profile = v
		}
		if v := strings.TrimSpace(getenv("MULTICA_WORKSPACE_ID")); v != "" {
			cfg.Executors.Multica.WorkspaceID = v
		}
		if v := strings.TrimSpace(getenv("MULTICA_WORKSPACE_SLUG")); v != "" {
			cfg.Executors.Multica.WorkspaceSlug = v
		}
		if v := strings.TrimSpace(getenv("MULTICA_CLI_COMMAND")); v != "" {
			cfg.Executors.Multica.CLIBin = v
		}
	}
	for name, rn := range cfg.RemoteNodes {
		prefix := "XTWIN_NODE_" + strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(name), "-", "_")) + "_"
		if v := strings.TrimSpace(getenv(prefix + "HOST")); v != "" {
			rn.Host = v
		}
		if v := strings.TrimSpace(getenv(prefix + "USER")); v != "" {
			rn.User = v
		}
		if v := strings.TrimSpace(getenv(prefix + "PORT")); v != "" {
			if p, err := strconv.Atoi(v); err == nil && p > 0 && p <= 65535 {
				rn.Port = p
			}
		}
		if v := strings.TrimSpace(getenv(prefix + "XTWIN_BIN")); v != "" {
			rn.XTwinBin = v
		}
		if v := strings.TrimSpace(getenv(prefix + "UNIX_SOCKET")); v != "" {
			rn.UnixSocket = v
		}
		if v := strings.TrimSpace(getenv(prefix + "ALLOWED_REPO_ROOTS")); v != "" {
			rn.AllowedRepoRoots = ParseCSV(v)
		}
		if v := strings.TrimSpace(getenv(prefix + "ALLOWED_WORKTREE_ROOTS")); v != "" {
			rn.AllowedWorktreeRoots = ParseCSV(v)
		}
		cfg.RemoteNodes[name] = rn
	}
	if cfg.Executors.Pi != nil {
		if v := strings.TrimSpace(getenv("PI_CLI_COMMAND")); v != "" {
			cfg.Executors.Pi.CLIBin = v
		}
	}
	if cfg.Executors.ACP != nil {
		if v := strings.TrimSpace(getenv("ACP_CLI_COMMAND")); v != "" {
			cfg.Executors.ACP.CLIBin = v
		}
	}
	for name, repo := range cfg.Repos {
		if repo.Path != "" {
			repo.Path = resolveRelPath(cfg.WorkspaceRoot, repo.Path, "")
		}
		if repo.Repo == "" {
			repo.Repo = name
		}
		if repo.DefaultBranch == "" && len(repo.AllowedBases) == 0 {
			repo.DefaultBranch = defaultMainBranch
		}
		repo.Forge = strings.ToLower(strings.TrimSpace(repo.Forge))
		if repo.Forge == "" {
			repo.Forge = ForgeGitHub
		}
		cfg.Repos[name] = repo
	}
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

var reYAMLEnvPlaceholder = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expandYAMLStringEnvPlaceholders expands ${VAR_NAME} placeholders inside YAML string scalar values
// when the corresponding environment variable is set and non-empty (leaving unset placeholders intact
// for offline verification and preventing YAML structural injection).
func expandYAMLStringEnvPlaceholdersWithLookup(node *yaml.Node, lookup func(string) (string, bool)) {
	if node == nil {
		return
	}
	if lookup == nil {
		lookup = os.LookupEnv
	}
	switch node.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, child := range node.Content {
			expandYAMLStringEnvPlaceholdersWithLookup(child, lookup)
		}
	case yaml.MappingNode:
		for i := 1; i < len(node.Content); i += 2 {
			expandYAMLStringEnvPlaceholdersWithLookup(node.Content[i], lookup)
		}
	case yaml.ScalarNode:
		if (node.Tag == "!!str" || node.Tag == "") && strings.Contains(node.Value, "${") {
			node.Value = reYAMLEnvPlaceholder.ReplaceAllStringFunc(node.Value, func(match string) string {
				name := match[2 : len(match)-1]
				if val, ok := lookup(name); ok && strings.TrimSpace(val) != "" {
					return val
				}
				return match
			})
		}
	}
}

func mergeLocalOverlayYAML(baseDoc *yaml.Node, dir string) error {
	if baseDoc == nil || strings.TrimSpace(dir) == "" {
		return nil
	}
	for _, name := range []string{"config.local.yaml", "config.local.yml"} {
		overlayPath := filepath.Join(dir, name)
		fi, err := os.Lstat(overlayPath)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("failed inspecting %s: %v", overlayPath, err)).Wrap(err)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("local overlay %s must be a regular non-symlink file", overlayPath))
		}
		raw, readErr := os.ReadFile(overlayPath) // #nosec G304 -- Lstat-verified regular file beside config.yaml
		if readErr != nil {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("failed reading %s: %v", overlayPath, readErr)).Wrap(readErr)
		}
		var overlayDoc yaml.Node
		if yamlErr := yaml.Unmarshal(raw, &overlayDoc); yamlErr != nil {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid YAML in %s: %v", overlayPath, yamlErr)).Wrap(yamlErr)
		}
		if overlayDoc.Kind == 0 || len(overlayDoc.Content) == 0 {
			return nil
		}
		if baseDoc.Kind == 0 || len(baseDoc.Content) == 0 {
			*baseDoc = overlayDoc
			return nil
		}
		mergeYAMLNodes(baseDoc, &overlayDoc)
		return nil
	}
	return nil
}

func mergeYAMLNodes(base, overlay *yaml.Node) {
	if base == nil || overlay == nil {
		return
	}
	if base.Kind == yaml.AliasNode && base.Alias != nil {
		base = base.Alias
	}
	if overlay.Kind == yaml.AliasNode && overlay.Alias != nil {
		overlay = overlay.Alias
	}
	if base.Kind == yaml.DocumentNode && overlay.Kind == yaml.DocumentNode {
		if len(base.Content) == 0 || len(overlay.Content) == 0 {
			return
		}
		if base.Content[0].Kind != yaml.MappingNode && overlay.Content[0].Kind == yaml.MappingNode {
			*base.Content[0] = *overlay.Content[0]
			return
		}
		mergeYAMLNodes(base.Content[0], overlay.Content[0])
		return
	}
	if base.Kind != yaml.MappingNode || overlay.Kind != yaml.MappingNode {
		*base = *overlay
		return
	}
	indexByKey := make(map[string]int, len(base.Content)/2)
	for i := 0; i+1 < len(base.Content); i += 2 {
		indexByKey[base.Content[i].Value] = i + 1
	}
	for j := 0; j+1 < len(overlay.Content); j += 2 {
		kNode := overlay.Content[j]
		vNode := overlay.Content[j+1]
		if vIdx, exists := indexByKey[kNode.Value]; exists {
			baseVal := base.Content[vIdx]
			if baseVal.Kind == yaml.MappingNode && vNode.Kind == yaml.MappingNode {
				mergeYAMLNodes(baseVal, vNode)
			} else {
				base.Content[vIdx] = vNode
			}
			continue
		}
		indexByKey[kNode.Value] = len(base.Content) + 1
		base.Content = append(base.Content, kNode, vNode)
	}
}
