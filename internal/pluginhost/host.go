package pluginhost

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"go.uber.org/zap"
	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// PluginInfo summarizes one loaded plugin across L1, L2, and L3 tiers.
type PluginInfo struct {
	Name                string                    `json:"name"`
	Version             string                    `json:"version"`
	Kind                sdk.PluginKind            `json:"kind"`
	Transport           sdk.PluginTransport       `json:"transport"`
	Description         string                    `json:"description,omitempty"`
	Source              string                    `json:"source"`
	Hooks               []sdk.HookStage           `json:"hooks,omitempty"`
	SHA256              string                    `json:"sha256,omitempty"`
	AuditStatus         string                    `json:"audit_status,omitempty"`
	Capabilities        *sdk.ExecutorCapabilities `json:"capabilities,omitempty"`
	ChannelCapabilities *sdk.ChannelCapabilities  `json:"channel_capabilities,omitempty"`
}

// Host manages unified discovery, invocation, and health probing across L1, L2, and L3 plugins.
type Host struct {
	executors        map[string]sdk.Executor
	hooks            []sdk.Hook
	channels         map[string]sdk.Channel
	trackers         map[string]sdk.Tracker
	forges           map[string]sdk.Forge
	jobs             map[string]sdk.Job
	approvalHandlers []sdk.ApprovalHandler
	dispatchPolicies []sdk.DispatchPolicy
	packs            []DeclarativePack
	infos            []PluginInfo
}

// Load discovers workspace manifests (L1/L2), mounts config inline plugins, and merges L3 SDK registrations.
func Load(cfg *config.Config, reg *sdk.Registry, builtins ...sdk.Executor) (*Host, error) {
	return LoadWithContext(context.Background(), cfg, reg, builtins...)
}

// LoadWithContext discovers workspace manifests (L1/L2), enforces optional lockfile/load gates using ctx,
// mounts config inline plugins, and merges L3 SDK registrations.
func LoadWithContext(ctx context.Context, cfg *config.Config, reg *sdk.Registry, builtins ...sdk.Executor) (*Host, error) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	h := &Host{
		executors: make(map[string]sdk.Executor),
		channels:  make(map[string]sdk.Channel),
		trackers:  make(map[string]sdk.Tracker),
		forges:    make(map[string]sdk.Forge),
		jobs:      make(map[string]sdk.Job),
	}

	// 1. Register built-in zero-dependency executors.
	for _, ex := range builtins {
		h.MountExecutor(ex, "builtin")
	}

	// 2. Merge L3 compile-time Go SDK registry plugins.
	if reg != nil {
		for _, ex := range reg.Executors() {
			h.MountExecutor(ex, "pkg/sdk")
		}
		for _, hk := range reg.Hooks() {
			h.hooks = append(h.hooks, hk)
			h.infos = append(h.infos, PluginInfo{
				Name:      hk.Name(),
				Version:   "sdk",
				Kind:      sdk.PluginKindHook,
				Transport: sdk.TransportBuiltin,
				Source:    "pkg/sdk",
				Hooks:     hk.Stages(),
			})
		}
		for _, ch := range reg.Channels() {
			h.MountChannel(ch, "pkg/sdk")
		}
		for _, tr := range reg.Trackers() {
			h.MountTracker(tr, "pkg/sdk")
		}
		for _, fg := range reg.Forges() {
			h.MountForge(fg, "pkg/sdk")
		}
		for _, jb := range reg.Jobs() {
			h.MountJob(jb, "pkg/sdk")
		}
		for _, ah := range reg.ApprovalHandlers() {
			h.MountApprovalHandler(ah, "pkg/sdk")
		}
		for _, dp := range reg.DispatchPolicies() {
			h.MountDispatchPolicy(dp, "pkg/sdk")
		}
	}

	// 3. Discover L1/L2 manifests in workspace plugins directory + inline config.yaml entries.
	manifests, err := DiscoverManifests(cfg)
	if err != nil {
		return nil, err
	}

	// 4. Read optional plugins.lock.json and enforce load-time security gate when enabled.
	lockPath := ResolveLockfilePathForRead(cfg)
	lf, lockExists, lockErr := ReadLockfile(lockPath)
	if lockErr != nil {
		return nil, lockErr
	}
	if cfg.Security.EnforceOnLoad {
		if gateErr := enforceLoadSecurityGate(ctx, cfg, manifests, lf, lockExists); gateErr != nil {
			return nil, gateErr
		}
	} else if lockExists {
		violations, _, inspectErr := inspectPluginsAgainstLockfile(ctx, cfg, manifests, lf, true)
		if inspectErr == nil && len(violations) > 0 {
			logger.Warn(ctx, "plugin lockfile drift detected while security.enforce_on_load is disabled",
				zap.String("lockfile", lockPath),
				zap.Int("violation_count", len(violations)),
				zap.String("first_plugin", violations[0].Plugin),
				zap.String("first_reason", violations[0].Reason),
			)
		}
	}

	wsRoot := cfg.WorkspaceRoot
	for _, m := range manifests {
		name := strings.ToLower(strings.TrimSpace(m.Name))
		var lockedMeta *LockedPlugin
		if lockExists {
			if lp, ok := lf.Plugins[name]; ok {
				cp := lp
				lockedMeta = &cp
			}
		}
		if err := h.mountManifest(m, wsRoot, lockedMeta); err != nil {
			return nil, err
		}
	}

	sort.Slice(h.infos, func(i, j int) bool {
		if h.infos[i].Kind != h.infos[j].Kind {
			return h.infos[i].Kind < h.infos[j].Kind
		}
		return h.infos[i].Name < h.infos[j].Name
	})
	return h, nil
}

func discoverManifests(pluginsDir string) ([]sdk.PluginManifest, error) {
	if strings.TrimSpace(pluginsDir) == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(pluginsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, errcode.ErrPluginInvalid.Wrap(err)
	}

	manifests := make([]sdk.PluginManifest, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		manifestPath := filepath.Join(pluginsDir, entry.Name(), "plugin.yaml")
		raw, readErr := os.ReadFile(manifestPath) // #nosec G304 -- scoped inside workspace plugins directory
		if readErr != nil {
			if os.IsNotExist(readErr) {
				continue
			}
			return nil, errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("failed reading %s", manifestPath)).Wrap(readErr)
		}
		var m sdk.PluginManifest
		if err := yaml.Unmarshal(raw, &m); err != nil {
			return nil, errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("invalid YAML in %s: %v", manifestPath, err)).Wrap(err)
		}
		m.SourcePath = manifestPath
		manifests = append(manifests, m)
	}
	return manifests, nil
}

func (h *Host) mountManifest(m sdk.PluginManifest, wsRoot string, locked *LockedPlugin) error {
	name := strings.ToLower(strings.TrimSpace(m.Name))
	if name == "" {
		return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("plugin manifest %s missing name", m.SourcePath))
	}
	m.Name = name
	if m.Version == "" {
		m.Version = "0.0.0"
	}

	var lockedSHA, lockedAudit string
	if locked != nil {
		lockedSHA = locked.SHA256
		lockedAudit = locked.AuditStatus
	}

	switch m.Transport {
	case sdk.TransportDeclarative, "":
		pack, err := loadDeclarativePack(m, wsRoot)
		if err != nil {
			return err
		}
		pack.SHA256 = lockedSHA
		pack.AuditStatus = lockedAudit
		h.packs = append(h.packs, pack)
		kind := m.Kind
		if kind == "" {
			kind = sdk.PluginKindPack
		}
		h.infos = append(h.infos, PluginInfo{
			Name:        m.Name,
			Version:     m.Version,
			Kind:        kind,
			Transport:   sdk.TransportDeclarative,
			Description: m.Description,
			Source:      m.SourcePath,
			SHA256:      lockedSHA,
			AuditStatus: lockedAudit,
		})
		return nil

	case sdk.TransportWebhook:
		if strings.TrimSpace(m.Endpoint) == "" {
			return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("webhook plugin %q missing endpoint", m.Name))
		}
		return h.mountL2Plugin(m, lockedSHA, lockedAudit, newWebhookPlugin(m))

	case sdk.TransportStdio:
		if len(m.Command) == 0 {
			return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("stdio plugin %q missing command", m.Name))
		}
		return h.mountL2Plugin(m, lockedSHA, lockedAudit, newStdioPlugin(m))

	default:
		return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("unsupported plugin transport %q for %q", m.Transport, m.Name))
	}
}

// MountExecutor registers an Executor implementation on h.
func (h *Host) MountExecutor(ex sdk.Executor, source string) {
	if ex == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(ex.Name()))
	if key == "" {
		return
	}
	h.executors[key] = ex
	caps := sdk.ResolveExecutorCapabilities(ex)
	h.upsertInfo(PluginInfo{
		Name:         key,
		Version:      source,
		Kind:         sdk.PluginKindExecutor,
		Transport:    sdk.TransportBuiltin,
		Source:       source,
		Capabilities: &caps,
	})
}

// MountChannel registers a Channel implementation on h.
func (h *Host) MountChannel(ch sdk.Channel, source string) {
	if ch == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(ch.Name()))
	if key == "" {
		return
	}
	h.channels[key] = ch
	caps := sdk.ResolveChannelCapabilities(ch)
	h.upsertInfo(PluginInfo{
		Name:                key,
		Version:             source,
		Kind:                sdk.PluginKindChannel,
		Transport:           sdk.TransportBuiltin,
		Source:              source,
		ChannelCapabilities: &caps,
	})
}

// MountTracker registers a Tracker implementation on h.
func (h *Host) MountTracker(tr sdk.Tracker, source string) {
	if tr == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(tr.Name()))
	if key == "" {
		return
	}
	h.trackers[key] = tr
	h.upsertInfo(PluginInfo{
		Name:      key,
		Version:   source,
		Kind:      sdk.PluginKindTracker,
		Transport: sdk.TransportBuiltin,
		Source:    source,
	})
}

// MountForge registers a Forge implementation on h.
func (h *Host) MountForge(fg sdk.Forge, source string) {
	if fg == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(fg.Name()))
	if key == "" {
		return
	}
	h.forges[key] = fg
	h.upsertInfo(PluginInfo{
		Name:      key,
		Version:   source,
		Kind:      sdk.PluginKindForge,
		Transport: sdk.TransportBuiltin,
		Source:    source,
	})
}

// MountJob registers a Job implementation on h.
func (h *Host) MountJob(jb sdk.Job, source string) {
	if jb == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(jb.Name()))
	if key == "" {
		return
	}
	h.jobs[key] = jb
	h.upsertInfo(PluginInfo{
		Name:      key,
		Version:   source,
		Kind:      sdk.PluginKindJob,
		Transport: sdk.TransportBuiltin,
		Source:    source,
	})
}

// MountApprovalHandler registers an ApprovalHandler extension on h.
func (h *Host) MountApprovalHandler(ah sdk.ApprovalHandler, source string) {
	if h == nil || ah == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(ah.Name()))
	if key == "" {
		return
	}
	h.approvalHandlers = append(h.approvalHandlers, ah)
	h.upsertInfo(PluginInfo{
		Name:      key,
		Version:   source,
		Kind:      sdk.PluginKindApprovalHandler,
		Transport: sdk.TransportBuiltin,
		Source:    source,
	})
}

// MountDispatchPolicy registers a DispatchPolicy extension on h.
func (h *Host) MountDispatchPolicy(dp sdk.DispatchPolicy, source string) {
	if h == nil || dp == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(dp.Name()))
	if key == "" {
		return
	}
	h.dispatchPolicies = append(h.dispatchPolicies, dp)
	h.upsertInfo(PluginInfo{
		Name:      key,
		Version:   source,
		Kind:      sdk.PluginKindDispatchPolicy,
		Transport: sdk.TransportBuiltin,
		Source:    source,
	})
}

// ApprovalHandlers returns all mounted ApprovalHandler extensions.
func (h *Host) ApprovalHandlers() []sdk.ApprovalHandler {
	if h == nil || len(h.approvalHandlers) == 0 {
		return nil
	}
	out := make([]sdk.ApprovalHandler, len(h.approvalHandlers))
	copy(out, h.approvalHandlers)
	return out
}

// DispatchPolicies returns all mounted DispatchPolicy extensions.
func (h *Host) DispatchPolicies() []sdk.DispatchPolicy {
	if h == nil || len(h.dispatchPolicies) == 0 {
		return nil
	}
	out := make([]sdk.DispatchPolicy, len(h.dispatchPolicies))
	copy(out, h.dispatchPolicies)
	return out
}

func (h *Host) mountL2Plugin(m sdk.PluginManifest, lockedSHA, lockedAudit string, client l2Client) error {
	opts, err := resolveL2ManifestOptions(m)
	if err != nil {
		return err
	}
	var (
		execCaps    *sdk.ExecutorCapabilities
		channelCaps *sdk.ChannelCapabilities
	)
	switch m.Kind {
	case sdk.PluginKindHook:
		h.hooks = append(h.hooks, client)
	case sdk.PluginKindExecutor:
		h.executors[m.Name] = client
		caps := sdk.ResolveExecutorCapabilities(client)
		execCaps = &caps
	case sdk.PluginKindChannel:
		ch := newL2Channel(client, opts)
		h.channels[m.Name] = ch
		caps := sdk.ResolveChannelCapabilities(ch)
		channelCaps = &caps
	case sdk.PluginKindTracker:
		h.trackers[m.Name] = newL2Tracker(client, opts)
	case sdk.PluginKindForge:
		h.forges[m.Name] = newL2Forge(client, opts)
	case sdk.PluginKindJob:
		h.jobs[m.Name] = newL2Job(client, opts)
	default:
		return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("unsupported L2 plugin kind %q for %q", m.Kind, m.Name))
	}
	h.infos = append(h.infos, PluginInfo{
		Name:                m.Name,
		Version:             m.Version,
		Kind:                m.Kind,
		Transport:           m.Transport,
		Description:         m.Description,
		Source:              m.SourcePath,
		Hooks:               m.Hooks,
		SHA256:              lockedSHA,
		AuditStatus:         lockedAudit,
		Capabilities:        execCaps,
		ChannelCapabilities: channelCaps,
	})
	return nil
}

func (h *Host) upsertInfo(info PluginInfo) {
	for i := range h.infos {
		if h.infos[i].Kind == info.Kind && h.infos[i].Name == info.Name {
			h.infos[i] = info
			return
		}
	}
	h.infos = append(h.infos, info)
}

// Executors returns all mounted Executors sorted deterministically by name.
func (h *Host) Executors() []sdk.Executor {
	if h == nil || len(h.executors) == 0 {
		return nil
	}
	names := make([]string, 0, len(h.executors))
	for name := range h.executors {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]sdk.Executor, 0, len(names))
	for _, name := range names {
		out = append(out, h.executors[name])
	}
	return out
}

// Channels returns all mounted Channels sorted by name.
func (h *Host) Channels() []sdk.Channel {
	names := make([]string, 0, len(h.channels))
	for name := range h.channels {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]sdk.Channel, 0, len(names))
	for _, name := range names {
		out = append(out, h.channels[name])
	}
	return out
}

// Trackers returns all mounted Trackers sorted by name.
func (h *Host) Trackers() []sdk.Tracker {
	names := make([]string, 0, len(h.trackers))
	for name := range h.trackers {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]sdk.Tracker, 0, len(names))
	for _, name := range names {
		out = append(out, h.trackers[name])
	}
	return out
}

// Jobs returns all mounted Jobs sorted by name.
func (h *Host) Jobs() []sdk.Job {
	names := make([]string, 0, len(h.jobs))
	for name := range h.jobs {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]sdk.Job, 0, len(names))
	for _, name := range names {
		out = append(out, h.jobs[name])
	}
	return out
}

// ResolveExecutor finds an Executor across built-ins, L2 protocol plugins, and L3 SDK plugins.
func (h *Host) ResolveExecutor(name string) (sdk.Executor, bool) {
	ex, ok := h.executors[strings.ToLower(strings.TrimSpace(name))]
	return ex, ok
}

// ResolveForge finds a Forge implementation by name.
func (h *Host) ResolveForge(name string) (sdk.Forge, bool) {
	fg, ok := h.forges[strings.ToLower(strings.TrimSpace(name))]
	return fg, ok
}

// EvaluateHooks executes all registered hooks subscribed to stage in deterministic order.
func (h *Host) EvaluateHooks(ctx context.Context, stage sdk.HookStage, payload sdk.HookPayload) (sdk.HookDecision, error) {
	combined := sdk.HookDecision{
		Allow:     true,
		ExtraMeta: make(map[string]string),
	}
	current := payload
	for _, hk := range h.hooks {
		if !hookSubscribes(hk, stage) {
			continue
		}
		dec, err := hk.Evaluate(ctx, stage, current)
		if err != nil {
			return sdk.HookDecision{}, err
		}
		if !dec.Allow {
			return dec, nil
		}
		if dec.MutatedText != "" {
			combined.MutatedText = dec.MutatedText
			current.Text = dec.MutatedText
			current.Output = dec.MutatedText
		}
		for k, v := range dec.ExtraMeta {
			combined.ExtraMeta[k] = v
		}
		if override := strings.TrimSpace(dec.OverrideAgent); override != "" {
			combined.OverrideAgent = override
			current.AgentName = override
		}
		if dec.ShortCircuit {
			combined.ShortCircuit = true
			combined.ShortCircuitStatus = strings.TrimSpace(dec.ShortCircuitStatus)
			combined.ShortCircuitReply = dec.ShortCircuitReply
			return combined, nil
		}
	}
	return combined, nil
}

// List returns metadata for all discovered and mounted plugins.
func (h *Host) List() []PluginInfo {
	out := make([]PluginInfo, len(h.infos))
	copy(out, h.infos)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// HealthReports probes health concurrently for all mounted hooks, channels, trackers, forges, executors, and jobs.
func (h *Host) HealthReports(ctx context.Context) []sdk.HealthReport {
	return h.healthReportsFiltered(ctx, "")
}

// HealthReportsExcludingKind probes health concurrently for all mounted plugins except those matching exclude.
func (h *Host) HealthReportsExcludingKind(ctx context.Context, exclude sdk.PluginKind) []sdk.HealthReport {
	return h.healthReportsFiltered(ctx, exclude)
}

func (h *Host) healthReportsFiltered(ctx context.Context, exclude sdk.PluginKind) []sdk.HealthReport {
	if h == nil {
		return nil
	}
	probes := make([]func(context.Context) sdk.HealthReport, 0, len(h.hooks)+len(h.channels)+len(h.trackers)+len(h.forges)+len(h.executors)+len(h.jobs))

	if exclude != sdk.PluginKindHook {
		for _, hk := range h.hooks {
			hook := hk
			probes = append(probes, hook.Health)
		}
	}
	if exclude != sdk.PluginKindChannel {
		for _, ch := range h.Channels() {
			channel := ch
			probes = append(probes, channel.Health)
		}
	}
	if exclude != sdk.PluginKindTracker {
		trNames := make([]string, 0, len(h.trackers))
		for name := range h.trackers {
			trNames = append(trNames, name)
		}
		sort.Strings(trNames)
		for _, name := range trNames {
			tr := h.trackers[name]
			probes = append(probes, tr.Health)
		}
	}
	if exclude != sdk.PluginKindForge {
		fgNames := make([]string, 0, len(h.forges))
		for name := range h.forges {
			fgNames = append(fgNames, name)
		}
		sort.Strings(fgNames)
		for _, name := range fgNames {
			fg := h.forges[name]
			probes = append(probes, fg.Health)
		}
	}
	if exclude != sdk.PluginKindExecutor {
		exNames := make([]string, 0, len(h.executors))
		for name := range h.executors {
			exNames = append(exNames, name)
		}
		sort.Strings(exNames)
		for _, name := range exNames {
			ex := h.executors[name]
			probes = append(probes, ex.Health)
		}
	}
	if exclude != sdk.PluginKindJob {
		jbNames := make([]string, 0, len(h.jobs))
		for name := range h.jobs {
			jbNames = append(jbNames, name)
		}
		sort.Strings(jbNames)
		for _, name := range jbNames {
			if hp, ok := h.jobs[name].(interface {
				Health(context.Context) sdk.HealthReport
			}); ok {
				jobProbe := hp
				probes = append(probes, jobProbe.Health)
			}
		}
	}

	reports := make([]sdk.HealthReport, len(probes))
	var wg sync.WaitGroup
	for i, fn := range probes {
		wg.Add(1)
		go func(idx int, probe func(context.Context) sdk.HealthReport) {
			defer wg.Done()
			reports[idx] = probe(ctx)
		}(i, fn)
	}
	wg.Wait()
	return reports
}

func hookSubscribes(h sdk.Hook, stage sdk.HookStage) bool {
	for _, s := range h.Stages() {
		if s == stage {
			return true
		}
	}
	return false
}
