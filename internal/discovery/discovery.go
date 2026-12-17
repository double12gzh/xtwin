// Package discovery provides read-only multi-workspace discovery, conflict detection,
// loopback health probing, and isolated deep status aggregation across XTwin instances.
package discovery

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/service"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

const (
	defaultWebProbeTimeout = 400 * time.Millisecond
	xtwinDotDirName        = ".xtwin"
	registryFilename       = "workspaces.yaml"
	releaseManifestName    = ".xtwin-release-manifest.json"
	serviceLabelPrefix     = "io.xtwin."
	channelFeishu          = "feishu"
	channelTelegram        = "telegram"
	channelDingTalk        = "dingtalk"
	channelDingTalkBcast   = "dingtalk_broadcast"
	stateHealthy           = "healthy"
	stateWarning           = "warning"
	stateDanger            = "danger"
)

// Options controls host workspace discovery behavior.
type Options struct {
	HomeDir       string
	GOOS          string
	CurrentBinary string
	ProbeWeb      bool
	Deep          bool
	WebTimeout    time.Duration
	StatusFunc    func(ctx context.Context, spec service.Spec) map[string]any
	HTTPClient    *http.Client
}

// ServiceInfo captures OS daemon state for a discovered workspace.
type ServiceInfo struct {
	Installed       bool   `json:"installed"`
	Running         bool   `json:"running"`
	PID             int    `json:"pid,omitempty"`
	ManuallyStopped bool   `json:"manually_stopped"`
	ServiceFile     string `json:"service_file,omitempty"`
	BinaryPath      string `json:"binary_path,omitempty"`
	BinaryStale     bool   `json:"binary_stale"`
	Detail          string `json:"detail,omitempty"`
}

// WebInfo captures Web Console configuration and loopback probe status.
type WebInfo struct {
	Enabled   bool   `json:"enabled"`
	Addr      string `json:"addr,omitempty"`
	URL       string `json:"url,omitempty"`
	HealthzOK bool   `json:"healthz_ok"`
}

// DeepSummary summarizes isolated read-only SQLite store state for a workspace.
type DeepSummary struct {
	GatePaused       bool    `json:"gate_paused"`
	PendingApprovals int     `json:"pending_approvals"`
	UncertainEffects int64   `json:"uncertain_effects"`
	DeferredEvents   int64   `json:"deferred_events"`
	KBNotes          int64   `json:"kb_notes"`
	MonthSpendUSD    float64 `json:"month_spend_usd"`
	AttentionTotal   int     `json:"attention_total"`
	Error            string  `json:"error,omitempty"`
}

// WorkspaceInfo describes one discovered XTwin workspace and its runtime state.
type WorkspaceInfo struct {
	Alias        string       `json:"alias"`
	Name         string       `json:"name"`
	ServiceLabel string       `json:"service_label,omitempty"`
	Preset       string       `json:"preset,omitempty"`
	RuntimeDir   string       `json:"runtime_dir"`
	SourceDir    string       `json:"source_dir,omitempty"`
	Executor     string       `json:"executor,omitempty"`
	Channels     []string     `json:"channels,omitempty"`
	GateMode     string       `json:"gate_mode,omitempty"`
	OverallState string       `json:"overall_state"`
	Service      ServiceInfo  `json:"service"`
	Web          WebInfo      `json:"web"`
	Deep         *DeepSummary `json:"deep,omitempty"`
	LoadError    string       `json:"load_error,omitempty"`
}

// Conflict reports a host-level resource collision between two or more workspaces.
type Conflict struct {
	Kind       string   `json:"kind"`
	Value      string   `json:"value"`
	Workspaces []string `json:"workspaces"`
	Detail     string   `json:"detail"`
}

// Report aggregates all discovered workspaces and host-level conflicts.
type Report struct {
	HomeDir        string          `json:"home_dir,omitempty"`
	CurrentBinary  string          `json:"current_binary,omitempty"`
	Count          int             `json:"count"`
	RunningCount   int             `json:"running_count"`
	HealthyCount   int             `json:"healthy_count"`
	AttentionTotal int             `json:"attention_total"`
	Workspaces     []WorkspaceInfo `json:"workspaces"`
	Conflicts      []Conflict      `json:"conflicts"`
}

type registryFile struct {
	DefaultWorkspace string          `yaml:"default_workspace,omitempty"`
	Workspaces       []registryEntry `yaml:"workspaces,omitempty"`
}

type registryEntry struct {
	Alias      string `yaml:"alias,omitempty"`
	RuntimeDir string `yaml:"runtime_dir,omitempty"`
	SourceDir  string `yaml:"source_dir,omitempty"`
}

type candidateSeed struct {
	Alias       string
	RuntimeDir  string
	SourceDir   string
	LabelHint   string
	ServiceFile string
	BinaryPath  string
}

type partialManifest struct {
	WorkspaceName string `json:"workspace_name"`
	SourceRoot    string `json:"source_root"`
}

// Discover scans OS service definitions, ~/.xtwin workspace directories, and optional ~/.xtwin/workspaces.yaml,
// returning deduplicated isolated workspace metadata, live service/loopback probes, and collision diagnostics.
func Discover(ctx context.Context, opts Options) (*Report, error) {
	home := strings.TrimSpace(opts.HomeDir)
	if home == "" {
		resolvedHome, err := os.UserHomeDir()
		if err != nil {
			return nil, errcode.ErrInternal.WithMsg("failed resolving home directory").Wrap(err)
		}
		home = resolvedHome
	}
	goos := strings.TrimSpace(opts.GOOS)
	if goos == "" {
		goos = runtime.GOOS
	}
	curBin := strings.TrimSpace(opts.CurrentBinary)
	if curBin == "" {
		if exe, err := os.Executable(); err == nil {
			curBin = exe
		}
	}
	statusFn := opts.StatusFunc
	if statusFn == nil {
		statusFn = service.Status
	}
	timeout := opts.WebTimeout
	if timeout <= 0 {
		timeout = defaultWebProbeTimeout
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: timeout}
	}

	seeds := collectSeeds(home, goos)
	workspaces := make([]WorkspaceInfo, 0, len(seeds))
	runningCount := 0
	healthyCount := 0
	attentionTotal := 0

	for _, seed := range seeds {
		info := buildWorkspaceInfo(ctx, seed, home, goos, curBin, opts, statusFn, httpClient)
		if info.Service.Running {
			runningCount++
		}
		if info.OverallState == stateHealthy {
			healthyCount++
		}
		if info.Deep != nil {
			attentionTotal += info.Deep.AttentionTotal
		}
		workspaces = append(workspaces, info)
	}

	sort.Slice(workspaces, func(i, j int) bool {
		if workspaces[i].Alias != workspaces[j].Alias {
			return workspaces[i].Alias < workspaces[j].Alias
		}
		return workspaces[i].RuntimeDir < workspaces[j].RuntimeDir
	})

	conflicts := detectConflicts(workspaces)
	return &Report{
		HomeDir:        home,
		CurrentBinary:  curBin,
		Count:          len(workspaces),
		RunningCount:   runningCount,
		HealthyCount:   healthyCount,
		AttentionTotal: attentionTotal,
		Workspaces:     workspaces,
		Conflicts:      conflicts,
	}, nil
}

// ResolveAlias resolves a workspace selector (with or without leading '@') against discovered
// workspace Alias, ServiceLabel, Name, or RuntimeDir basename.
func ResolveAlias(ctx context.Context, rawRef string, opts Options) (WorkspaceInfo, error) {
	needle := strings.TrimPrefix(strings.TrimSpace(rawRef), "@")
	if needle == "" {
		return WorkspaceInfo{}, errcode.ErrParamMissing.WithMsg("workspace alias must not be empty")
	}

	rep, err := Discover(ctx, opts)
	if err != nil {
		return WorkspaceInfo{}, err
	}

	var matches []WorkspaceInfo
	for _, ws := range rep.Workspaces {
		base := filepath.Base(ws.RuntimeDir)
		trimmedLabel := strings.TrimPrefix(ws.ServiceLabel, serviceLabelPrefix)
		if strings.EqualFold(ws.Alias, needle) ||
			(ws.ServiceLabel != "" && strings.EqualFold(ws.ServiceLabel, needle)) ||
			(trimmedLabel != "" && strings.EqualFold(trimmedLabel, needle)) ||
			(ws.Name != "" && strings.EqualFold(ws.Name, needle)) ||
			strings.EqualFold(base, needle) {
			matches = append(matches, ws)
		}
	}

	if len(matches) == 0 {
		aliases := make([]string, 0, len(rep.Workspaces))
		for _, ws := range rep.Workspaces {
			if ws.Alias != "" {
				aliases = append(aliases, "@"+ws.Alias)
			}
		}
		hint := "run 'xtwin workspace list' to inspect available workspaces"
		if len(aliases) > 0 {
			hint = fmt.Sprintf("available workspaces: %s", strings.Join(aliases, ", "))
		}
		return WorkspaceInfo{}, errcode.ErrConfigNotFound.
			WithMsg(fmt.Sprintf("workspace alias %q did not match any discovered workspace", rawRef)).
			WithHint(hint)
	}
	if len(matches) > 1 {
		names := make([]string, 0, len(matches))
		for _, m := range matches {
			names = append(names, m.RuntimeDir)
		}
		return WorkspaceInfo{}, errcode.ErrParamInvalid.
			WithMsg(fmt.Sprintf("workspace alias %q is ambiguous (%s)", rawRef, strings.Join(names, ", "))).
			WithHint("pass explicit --workspace <dir> or configure distinct aliases in ~/.xtwin/workspaces.yaml")
	}
	return matches[0], nil
}

func collectSeeds(home, goos string) []candidateSeed {
	byDir := make(map[string]*candidateSeed)
	upsert := func(s candidateSeed) {
		norm := canonicalPath(s.RuntimeDir)
		if norm == "" {
			return
		}
		s.RuntimeDir = norm
		cur, exists := byDir[norm]
		if !exists {
			cp := s
			byDir[norm] = &cp
			return
		}
		if cur.Alias == "" && s.Alias != "" {
			cur.Alias = s.Alias
		}
		if cur.SourceDir == "" && s.SourceDir != "" {
			cur.SourceDir = canonicalPath(s.SourceDir)
		}
		if cur.LabelHint == "" && s.LabelHint != "" {
			cur.LabelHint = s.LabelHint
		}
		if cur.ServiceFile == "" && s.ServiceFile != "" {
			cur.ServiceFile = s.ServiceFile
		}
		if cur.BinaryPath == "" && s.BinaryPath != "" {
			cur.BinaryPath = s.BinaryPath
		}
	}

	// 1. OS daemon service files.
	switch goos {
	case "darwin":
		pattern := filepath.Join(home, "Library", "LaunchAgents", serviceLabelPrefix+"*.plist")
		matches, _ := filepath.Glob(pattern)
		for _, plistPath := range matches {
			if seed, ok := parseDarwinPlistSeed(plistPath); ok {
				upsert(seed)
			}
		}
	case "linux":
		pattern := filepath.Join(home, ".config", "systemd", "user", serviceLabelPrefix+"*.service")
		matches, _ := filepath.Glob(pattern)
		for _, unitPath := range matches {
			if seed, ok := parseSystemdUnitSeed(unitPath); ok {
				upsert(seed)
			}
		}
	}

	// 2. ~/.xtwin/*/config.yaml or config.yml
	dotRoot := filepath.Join(home, xtwinDotDirName)
	if entries, err := os.ReadDir(dotRoot); err == nil {
		for _, ent := range entries {
			if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
				continue
			}
			wsDir := filepath.Join(dotRoot, ent.Name())
			if hasConfigFile(wsDir) {
				upsert(candidateSeed{RuntimeDir: wsDir})
			}
		}
	}

	// 3. Optional ~/.xtwin/workspaces.yaml registry.
	regPath := filepath.Join(dotRoot, registryFilename)
	for _, entry := range readRegistryEntries(regPath) {
		runtimeDir := expandHome(entry.RuntimeDir, home)
		if runtimeDir == "" {
			continue
		}
		sourceDir := expandHome(entry.SourceDir, home)
		upsert(candidateSeed{
			Alias:      strings.TrimSpace(entry.Alias),
			RuntimeDir: runtimeDir,
			SourceDir:  sourceDir,
		})
	}

	out := make([]candidateSeed, 0, len(byDir))
	for _, s := range byDir {
		out = append(out, *s)
	}
	return out
}

func buildWorkspaceInfo(
	ctx context.Context,
	seed candidateSeed,
	home, goos, curBin string,
	opts Options,
	statusFn func(ctx context.Context, spec service.Spec) map[string]any,
	httpClient *http.Client,
) WorkspaceInfo {
	info := WorkspaceInfo{
		Alias:      strings.TrimSpace(seed.Alias),
		RuntimeDir: seed.RuntimeDir,
		SourceDir:  canonicalPath(seed.SourceDir),
		Service: ServiceInfo{
			ServiceFile: seed.ServiceFile,
			BinaryPath:  seed.BinaryPath,
		},
	}

	if info.SourceDir == "" {
		info.SourceDir = readManifestSourceRoot(filepath.Join(seed.RuntimeDir, releaseManifestName))
	}

	cfg, err := config.LoadIsolated(seed.RuntimeDir, "")
	if err != nil {
		info.LoadError = err.Error()
		info.Name = filepath.Base(seed.RuntimeDir)
		info.ServiceLabel = seed.LabelHint
		if info.Alias == "" {
			info.Alias = deriveAlias(seed.LabelHint, info.Name, seed.RuntimeDir)
		}
		info.OverallState = stateDanger
		return info
	}

	info.Name = cfg.Workspace.Name
	info.ServiceLabel = cfg.Workspace.ServiceLabel
	if info.ServiceLabel == "" {
		info.ServiceLabel = seed.LabelHint
	}
	info.Preset = cfg.Preset
	info.Executor = cfg.Executor.Type
	info.Channels = enabledChannels(cfg)
	info.GateMode = cfg.Gate.Mode
	if info.Alias == "" {
		info.Alias = deriveAlias(info.ServiceLabel, info.Name, seed.RuntimeDir)
	}

	binForSpec := seed.BinaryPath
	if binForSpec == "" {
		binForSpec = curBin
	}
	if binForSpec == "" {
		binForSpec = "xtwin"
	}
	if spec, specErr := service.BuildSpecWithHome(goos, info.ServiceLabel, binForSpec, seed.RuntimeDir, cfg.Workspace.LogDir, home); specErr == nil {
		st := statusFn(ctx, spec)
		info.Service.Installed, _ = st["installed"].(bool)
		info.Service.Running, _ = st["running"].(bool)
		info.Service.ManuallyStopped, _ = st["manually_stopped"].(bool)
		if sf, _ := st["service_file"].(string); sf != "" {
			info.Service.ServiceFile = sf
		}
		if detail, _ := st["detail"].(string); detail != "" {
			info.Service.Detail = detail
		}
		switch rawPID := st["pid"].(type) {
		case int:
			info.Service.PID = rawPID
		case int64:
			info.Service.PID = int(rawPID)
		case float64:
			info.Service.PID = int(rawPID)
		}
		if info.Service.BinaryPath == "" && info.Service.Installed {
			info.Service.BinaryPath = binForSpec
		}
		if info.Service.BinaryPath != "" && curBin != "" {
			info.Service.BinaryStale = !sameBinaryPath(info.Service.BinaryPath, curBin)
		}
	}

	info.Web.Enabled = cfg.Web.Enabled
	info.Web.Addr = strings.TrimSpace(cfg.Web.Addr)
	if info.Web.Enabled && info.Web.Addr != "" {
		info.Web.URL = normalizeLoopbackWebURL(info.Web.Addr)
		if opts.ProbeWeb && info.Web.URL != "" {
			info.Web.HealthzOK = probeLoopbackHealthz(ctx, httpClient, info.Web.URL)
		}
	}

	if opts.Deep {
		info.Deep = inspectDeepSQLite(ctx, cfg)
	}

	info.OverallState = computeOverallState(info, opts)
	return info
}

func computeOverallState(info WorkspaceInfo, opts Options) string {
	if info.LoadError != "" {
		return stateDanger
	}
	if info.Service.Installed && !info.Service.Running && !info.Service.ManuallyStopped {
		return stateDanger
	}
	if opts.ProbeWeb && info.Web.Enabled && info.Service.Running && !info.Web.HealthzOK {
		return stateDanger
	}
	if info.Deep != nil && info.Deep.Error != "" {
		return stateDanger
	}
	if info.Service.ManuallyStopped || !info.Service.Installed || info.Service.BinaryStale {
		return stateWarning
	}
	if info.Deep != nil && (info.Deep.AttentionTotal > 0 || info.Deep.GatePaused) {
		return stateWarning
	}
	return stateHealthy
}

func inspectDeepSQLite(ctx context.Context, cfg *config.Config) *DeepSummary {
	if cfg == nil {
		return nil
	}
	driver := strings.ToLower(strings.TrimSpace(cfg.Store.Driver))
	if driver != "" && driver != "sqlite" {
		return nil
	}
	dbPath := filepath.Join(cfg.Workspace.DataDir, "xtwin.db")
	if _, err := os.Stat(dbPath); err != nil {
		if os.IsNotExist(err) {
			return &DeepSummary{}
		}
		return &DeepSummary{Error: err.Error()}
	}

	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		return &DeepSummary{Error: err.Error()}
	}
	defer func() { _ = st.Close() }()

	summary := &DeepSummary{}
	if gs, gErr := st.GetGateState(ctx); gErr == nil {
		summary.GatePaused = gs.Paused
	}
	if approvals, aErr := st.ListApprovals(ctx, store.ApprovalPending, 500); aErr == nil {
		summary.PendingApprovals = len(approvals)
	}
	if metrics, mErr := st.ReadWebMetrics(ctx); mErr == nil {
		summary.UncertainEffects = metrics.OutboxUnknownCount
		summary.DeferredEvents = metrics.DeferredPending
		summary.KBNotes = metrics.KBNotesTotal
	}
	ym := time.Now().UTC().Format("2006-01")
	if usage, uErr := st.MonthlyUsageSummary(ctx, ym, cfg.Budget.MonthlyLimitUSD, cfg.Budget.WarnPercent); uErr == nil {
		summary.MonthSpendUSD = usage.TotalCostUSD
	}
	summary.AttentionTotal = summary.PendingApprovals + int(summary.UncertainEffects) + int(summary.DeferredEvents)
	return summary
}

func detectConflicts(workspaces []WorkspaceInfo) []Conflict {
	byPort := make(map[string][]string)
	byLabel := make(map[string][]string)
	byAlias := make(map[string][]string)

	for _, ws := range workspaces {
		id := ws.Alias
		if id == "" {
			id = ws.RuntimeDir
		}
		if ws.Web.Enabled && ws.Web.Addr != "" {
			key := strings.ToLower(strings.TrimSpace(ws.Web.Addr))
			byPort[key] = append(byPort[key], id)
		}
		if ws.ServiceLabel != "" {
			key := strings.ToLower(strings.TrimSpace(ws.ServiceLabel))
			byLabel[key] = append(byLabel[key], id)
		}
		if ws.Alias != "" {
			key := strings.ToLower(strings.TrimSpace(ws.Alias))
			byAlias[key] = append(byAlias[key], ws.RuntimeDir)
		}
	}

	conflicts := make([]Conflict, 0)
	appendGrouped := func(kind string, groups map[string][]string, detailFmt string) {
		keys := make([]string, 0, len(groups))
		for k, members := range groups {
			if len(members) > 1 {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			members := append([]string(nil), groups[k]...)
			sort.Strings(members)
			conflicts = append(conflicts, Conflict{
				Kind:       kind,
				Value:      k,
				Workspaces: members,
				Detail:     fmt.Sprintf(detailFmt, k, strings.Join(members, ", ")),
			})
		}
	}

	appendGrouped("port_collision", byPort, "multiple workspaces bind web.addr %s: %s")
	appendGrouped("service_label_collision", byLabel, "multiple workspaces share service_label %s: %s")
	appendGrouped("alias_collision", byAlias, "multiple workspaces resolve to alias %s: %s")
	return conflicts
}

func enabledChannels(cfg *config.Config) []string {
	var out []string
	if cfg.Channels.Feishu != nil && cfg.Channels.Feishu.Enabled {
		out = append(out, channelFeishu)
	}
	if cfg.Channels.Telegram != nil && cfg.Channels.Telegram.Enabled {
		out = append(out, channelTelegram)
	}
	if cfg.Channels.DingTalk != nil && cfg.Channels.DingTalk.Enabled {
		out = append(out, channelDingTalk)
	}
	if cfg.Channels.DingTalkBroadcast != nil && cfg.Channels.DingTalkBroadcast.Enabled {
		out = append(out, channelDingTalkBcast)
	}
	return out
}

func deriveAlias(label, name, runtimeDir string) string {
	base := filepath.Base(runtimeDir)
	if strings.HasPrefix(base, "xtwin-workspace-") && len(base) > len("xtwin-workspace-") {
		return strings.TrimPrefix(base, "xtwin-workspace-")
	}
	if trimmed := strings.TrimPrefix(strings.TrimSpace(label), serviceLabelPrefix); trimmed != "" && trimmed != "xtwin-workspace" {
		return trimmed
	}
	if trimmed := strings.TrimSpace(name); trimmed != "" {
		return trimmed
	}
	return base
}

func hasConfigFile(dir string) bool {
	for _, candidate := range []string{"config.yaml", "config.yml"} {
		if fi, err := os.Stat(filepath.Join(dir, candidate)); err == nil && !fi.IsDir() {
			return true
		}
	}
	return false
}

func readRegistryEntries(path string) []registryEntry {
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- verified non-symlink user registry path
	if err != nil {
		return nil
	}
	var rf registryFile
	if err := yaml.Unmarshal(raw, &rf); err != nil {
		return nil
	}
	return rf.Workspaces
}

func readManifestSourceRoot(manifestPath string) string {
	fi, err := os.Lstat(manifestPath)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return ""
	}
	raw, err := os.ReadFile(manifestPath) // #nosec G304 -- verified non-symlink manifest path
	if err != nil {
		return ""
	}
	var m partialManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	return canonicalPath(m.SourceRoot)
}

func parseDarwinPlistSeed(plistPath string) (candidateSeed, bool) {
	raw, err := os.ReadFile(plistPath) // #nosec G304 -- globbed LaunchAgent plist file
	if err != nil {
		return candidateSeed{}, false
	}
	label, progArgs := extractPlistLabelAndArgs(raw)
	wsDir, binPath := extractWorkspaceFlagFromArgs(progArgs)
	if wsDir == "" {
		return candidateSeed{}, false
	}
	return candidateSeed{
		RuntimeDir:  wsDir,
		LabelHint:   label,
		ServiceFile: plistPath,
		BinaryPath:  binPath,
	}, true
}

func extractPlistLabelAndArgs(raw []byte) (string, []string) {
	dec := xml.NewDecoder(strings.NewReader(string(raw)))
	var (
		inTopDict bool
		depth     int
		curKey    string
		inArgs    bool
		label     string
		args      []string
	)
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "dict":
				depth++
				if depth == 1 {
					inTopDict = true
				}
			case "key":
				if inTopDict && depth == 1 && !inArgs {
					var k string
					if dec.DecodeElement(&k, &t) == nil {
						curKey = k
					}
				}
			case "array":
				if inTopDict && depth == 1 && curKey == "ProgramArguments" {
					inArgs = true
				}
			case "string":
				if inTopDict && depth == 1 {
					var s string
					if dec.DecodeElement(&s, &t) == nil {
						if inArgs {
							args = append(args, s)
						} else if curKey == "Label" {
							label = strings.TrimSpace(s)
							curKey = ""
						}
					}
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "dict":
				if depth == 1 {
					inTopDict = false
				}
				depth--
			case "array":
				if inArgs {
					inArgs = false
					curKey = ""
				}
			}
		}
	}
	return label, args
}

func parseSystemdUnitSeed(unitPath string) (candidateSeed, bool) {
	raw, err := os.ReadFile(unitPath) // #nosec G304 -- globbed systemd user unit file
	if err != nil {
		return candidateSeed{}, false
	}
	label := strings.TrimSuffix(filepath.Base(unitPath), ".service")
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "ExecStart=") {
			continue
		}
		cmdLine := strings.TrimSpace(strings.TrimPrefix(trimmed, "ExecStart="))
		args := splitShellFields(cmdLine)
		wsDir, binPath := extractWorkspaceFlagFromArgs(args)
		if wsDir == "" {
			return candidateSeed{}, false
		}
		return candidateSeed{
			RuntimeDir:  wsDir,
			LabelHint:   label,
			ServiceFile: unitPath,
			BinaryPath:  binPath,
		}, true
	}
	return candidateSeed{}, false
}

func extractWorkspaceFlagFromArgs(args []string) (workspaceDir, binaryPath string) {
	if len(args) > 0 {
		binaryPath = strings.TrimSpace(args[0])
	}
	for i := 0; i < len(args); i++ {
		arg := strings.TrimSpace(args[i])
		switch {
		case arg == "--workspace" || arg == "-w":
			if i+1 < len(args) {
				workspaceDir = strings.TrimSpace(args[i+1])
			}
			return workspaceDir, binaryPath
		case strings.HasPrefix(arg, "--workspace="):
			workspaceDir = strings.TrimSpace(strings.TrimPrefix(arg, "--workspace="))
			return workspaceDir, binaryPath
		}
	}
	return "", binaryPath
}

func splitShellFields(s string) []string {
	var (
		out     []string
		cur     strings.Builder
		quote   rune
		escaped bool
		hasTok  bool
	)
	flush := func() {
		if hasTok || cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
			hasTok = false
		}
	}
	for _, r := range s {
		switch {
		case escaped:
			cur.WriteRune(r)
			escaped = false
			hasTok = true
		case r == '\\' && quote != '\'':
			escaped = true
			hasTok = true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
			hasTok = true
		case r == '"' || r == '\'':
			quote = r
			hasTok = true
		case r == ' ' || r == '\t':
			flush()
		default:
			cur.WriteRune(r)
			hasTok = true
		}
	}
	flush()
	return out
}

func normalizeLoopbackWebURL(addr string) string {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return ""
	}
	if !strings.Contains(trimmed, "://") {
		trimmed = "http://" + trimmed
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	host := u.Hostname()
	if !isLoopbackHost(host) {
		return ""
	}
	if host == "0.0.0.0" {
		if port := u.Port(); port != "" {
			u.Host = net.JoinHostPort("127.0.0.1", port)
		} else {
			u.Host = "127.0.0.1"
		}
	}
	u.Path = ""
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/")
}

func isLoopbackHost(host string) bool {
	trimmed := strings.TrimSpace(strings.ToLower(host))
	if trimmed == "localhost" || trimmed == "0.0.0.0" {
		return true
	}
	ip := net.ParseIP(trimmed)
	return ip != nil && ip.IsLoopback()
}

func probeLoopbackHealthz(ctx context.Context, client *http.Client, baseURL string) bool {
	u, err := url.Parse(baseURL + "/healthz")
	if err != nil || !isLoopbackHost(u.Hostname()) {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), http.NoBody)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func sameBinaryPath(a, b string) bool {
	ca := filepath.Clean(strings.TrimSpace(a))
	cb := filepath.Clean(strings.TrimSpace(b))
	if ca == cb {
		return true
	}
	fiA, errA := os.Stat(ca)
	fiB, errB := os.Stat(cb)
	if errA == nil && errB == nil {
		return os.SameFile(fiA, fiB)
	}
	return false
}

func canonicalPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return filepath.Clean(trimmed)
	}
	if realPath, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(realPath)
	}
	return filepath.Clean(abs)
}

func expandHome(raw, home string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if trimmed == "~" {
		return home
	}
	if strings.HasPrefix(trimmed, "~/") {
		return canonicalPath(filepath.Join(home, trimmed[2:]))
	}
	return canonicalPath(trimmed)
}
