package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

// LoadDotEnv parses a simple KEY=VALUE .env file without overwriting existing env vars.
// It deliberately exports parsed keys into the process environment because executors and
// CLI adapters resolve credentials by env-var name at dispatch time; real environment
// variables always win over .env entries.
func LoadDotEnv(path string) map[string]string {
	loaded := parseDotEnvFile(path)
	for k, v := range loaded {
		if _, exists := os.LookupEnv(k); !exists {
			_ = os.Setenv(k, v)
		}
	}
	return loaded
}

func parseDotEnvFile(path string) map[string]string {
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
	}
	return loaded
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
	if v := strings.TrimSpace(getenv("XTWIN_WEB_PUBLIC_URL")); v != "" {
		cfg.Web.PublicURL = v
	}
	if v := strings.TrimSpace(getenv("XTWIN_WEB_EXPECTED_HOSTS")); v != "" {
		hosts := ParseCSV(v)
		cleaned := make([]string, 0, len(hosts))
		for _, h := range hosts {
			if lowered := strings.ToLower(strings.TrimSpace(h)); lowered != "" {
				cleaned = append(cleaned, lowered)
			}
		}
		cfg.Web.ExpectedHosts = cleaned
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
		if v := strings.TrimSpace(getenv(prefix + "TRANSPORT")); v != "" {
			rn.Transport = v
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

func mergeIncludedYAML(baseDoc *yaml.Node, wsRoot, cfgDir string) ([]string, error) {
	if baseDoc == nil || baseDoc.Kind == 0 || len(baseDoc.Content) == 0 {
		return nil, nil
	}
	patterns, err := extractTopLevelIncludes(baseDoc)
	if err != nil {
		return nil, err
	}
	if len(patterns) == 0 {
		return nil, nil
	}
	absWSRoot, err := filepath.Abs(wsRoot)
	if err != nil {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("failed resolving workspace root %s: %v", wsRoot, err)).Wrap(err)
	}

	resolvedPaths, err := resolveConfinedIncludePaths(patterns, absWSRoot, cfgDir)
	if err != nil {
		return nil, err
	}
	if len(resolvedPaths) == 0 {
		return nil, nil
	}

	var merged yaml.Node
	for _, incPath := range resolvedPaths {
		incDoc, readErr := readRegularYAMLNode(incPath, "included config")
		if readErr != nil {
			return nil, readErr
		}
		if hasTopLevelYAMLKey(&incDoc, "includes") {
			return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("nested includes are disallowed in %s", incPath))
		}
		if incDoc.Kind == 0 || len(incDoc.Content) == 0 {
			continue
		}
		if merged.Kind == 0 || len(merged.Content) == 0 {
			merged = incDoc
			continue
		}
		mergeYAMLNodes(&merged, &incDoc)
	}
	if merged.Kind != 0 && len(merged.Content) > 0 {
		mergeYAMLNodes(&merged, baseDoc)
		*baseDoc = merged
	}
	return resolvedPaths, nil
}

func extractTopLevelIncludes(doc *yaml.Node) ([]string, error) {
	if doc == nil || len(doc.Content) == 0 {
		return nil, nil
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, nil
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value != "includes" {
			continue
		}
		val := root.Content[i+1]
		if val.Kind == yaml.ScalarNode && (val.Tag == "!!null" || strings.TrimSpace(val.Value) == "") {
			return nil, nil
		}
		if val.Kind != yaml.SequenceNode {
			return nil, errcode.ErrConfigInvalid.WithMsg("config.yaml includes must be a YAML list of relative file or glob paths")
		}
		out := make([]string, 0, len(val.Content))
		for _, item := range val.Content {
			if item.Kind != yaml.ScalarNode {
				return nil, errcode.ErrConfigInvalid.WithMsg("config.yaml includes entries must be strings")
			}
			out = append(out, item.Value)
		}
		return out, nil
	}
	return nil, nil
}

func hasTopLevelYAMLKey(doc *yaml.Node, key string) bool {
	if doc == nil || len(doc.Content) == 0 {
		return false
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == key {
			return true
		}
	}
	return false
}

func resolveConfinedIncludePaths(patterns []string, absWSRoot, cfgDir string) ([]string, error) {
	seen := make(map[string]struct{})
	var out []string
	for _, rawPat := range patterns {
		pat := strings.TrimSpace(rawPat)
		if pat == "" || filepath.IsAbs(pat) || strings.ContainsAny(pat, "\x00\r\n") {
			return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid includes entry %q: must be a non-empty relative path inside workspace", rawPat))
		}
		for _, seg := range strings.Split(filepath.ToSlash(pat), "/") {
			if seg == ".." {
				return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("includes entry %q escapes workspace root", rawPat))
			}
		}
		joined := filepath.Join(cfgDir, filepath.FromSlash(pat))
		var candidates []string
		if strings.ContainsAny(pat, "*?[") {
			if strings.Contains(pat, "**") {
				return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("includes glob %q must be single-level (no **)", rawPat))
			}
			matches, gErr := filepath.Glob(joined)
			if gErr != nil {
				return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid includes glob %q: %v", rawPat, gErr)).Wrap(gErr)
			}
			sort.Strings(matches)
			candidates = matches
		} else {
			if _, statErr := os.Lstat(joined); statErr != nil {
				if os.IsNotExist(statErr) {
					return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("included config file not found: %s", joined))
				}
				return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("failed inspecting included config %s: %v", joined, statErr)).Wrap(statErr)
			}
			candidates = []string{joined}
		}
		for _, cand := range candidates {
			absCand, absErr := filepath.Abs(cand)
			if absErr != nil {
				return nil, errcode.ErrConfigInvalid.Wrap(absErr)
			}
			if err := verifyConfinedRegularFile(absWSRoot, absCand); err != nil {
				return nil, err
			}
			if _, dup := seen[absCand]; dup {
				continue
			}
			seen[absCand] = struct{}{}
			out = append(out, absCand)
		}
	}
	return out, nil
}

func verifyConfinedRegularFile(absWSRoot, absFile string) error {
	rel, err := filepath.Rel(absWSRoot, absFile)
	if err != nil || rel == ".." || rel == "." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("included config %s escapes workspace root %s", absFile, absWSRoot))
	}
	cur := absWSRoot
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for idx, seg := range parts {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		fi, lErr := os.Lstat(cur)
		if lErr != nil {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("failed inspecting included config %s: %v", cur, lErr)).Wrap(lErr)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("included config path %s must not contain symlinks", cur))
		}
		if idx == len(parts)-1 && !fi.Mode().IsRegular() {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("included config %s must be a regular file", cur))
		}
	}
	return nil
}

func readRegularYAMLNode(path, label string) (yaml.Node, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return yaml.Node{}, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("failed inspecting %s %s: %v", label, path, err)).Wrap(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return yaml.Node{}, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("%s %s must be a regular non-symlink file", label, path))
	}
	raw, readErr := os.ReadFile(path) // #nosec G304 -- Lstat-verified regular file within workspace root
	if readErr != nil {
		return yaml.Node{}, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("failed reading %s %s: %v", label, path, readErr)).Wrap(readErr)
	}
	var doc yaml.Node
	if yamlErr := yaml.Unmarshal(raw, &doc); yamlErr != nil {
		return yaml.Node{}, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid YAML in %s: %v", path, yamlErr)).Wrap(yamlErr)
	}
	return doc, nil
}

func mergeLocalOverlayYAML(baseDoc *yaml.Node, dir string) error {
	if baseDoc == nil || strings.TrimSpace(dir) == "" {
		return nil
	}
	for _, name := range []string{"config.local.yaml", "config.local.yml"} {
		overlayPath := filepath.Join(dir, name)
		if _, err := os.Lstat(overlayPath); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("failed inspecting %s: %v", overlayPath, err)).Wrap(err)
		}
		overlayDoc, err := readRegularYAMLNode(overlayPath, "local overlay")
		if err != nil {
			return err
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
