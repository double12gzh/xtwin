package pluginhost

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// PluginInfo summarizes one loaded plugin across L1, L2, and L3 tiers.
type PluginInfo struct {
	Name        string              `json:"name"`
	Version     string              `json:"version"`
	Kind        sdk.PluginKind      `json:"kind"`
	Transport   sdk.PluginTransport `json:"transport"`
	Description string              `json:"description,omitempty"`
	Source      string              `json:"source"`
	Hooks       []sdk.HookStage     `json:"hooks,omitempty"`
}

// Host manages unified discovery, invocation, and health probing across L1, L2, and L3 plugins.
type Host struct {
	executors map[string]sdk.Executor
	hooks     []sdk.Hook
	infos     []PluginInfo
}

// Load discovers workspace manifests (L1/L2), mounts config inline plugins, and merges L3 SDK registrations.
func Load(cfg *config.Config, reg *sdk.Registry, builtins ...sdk.Executor) (*Host, error) {
	h := &Host{
		executors: make(map[string]sdk.Executor),
	}

	// 1. Register built-in zero-dependency executors.
	for _, ex := range builtins {
		if ex == nil {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(ex.Name()))
		h.executors[key] = ex
		h.infos = append(h.infos, PluginInfo{
			Name:      key,
			Version:   "builtin",
			Kind:      sdk.PluginKindExecutor,
			Transport: sdk.TransportBuiltin,
			Source:    "builtin",
		})
	}

	// 2. Merge L3 compile-time Go SDK registry plugins.
	if reg != nil {
		for _, ex := range reg.Executors() {
			key := strings.ToLower(strings.TrimSpace(ex.Name()))
			h.executors[key] = ex
			h.infos = append(h.infos, PluginInfo{
				Name:      key,
				Version:   "sdk",
				Kind:      sdk.PluginKindExecutor,
				Transport: sdk.TransportBuiltin,
				Source:    "pkg/sdk",
			})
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
	}

	// 3. Discover L1/L2 manifests in workspace plugins directory + inline config.yaml entries.
	manifests, err := discoverManifests(cfg.Workspace.PluginsDir)
	if err != nil {
		return nil, err
	}
	for _, inline := range cfg.Plugins {
		if inline.SourcePath == "" {
			inline.SourcePath = cfg.ConfigPath
		}
		manifests = append(manifests, inline)
	}

	for _, m := range manifests {
		if err := h.mountManifest(m); err != nil {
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

func (h *Host) mountManifest(m sdk.PluginManifest) error {
	name := strings.ToLower(strings.TrimSpace(m.Name))
	if name == "" {
		return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("plugin manifest %s missing name", m.SourcePath))
	}
	m.Name = name
	if m.Version == "" {
		m.Version = "0.0.0"
	}

	switch m.Transport {
	case sdk.TransportDeclarative, "":
		h.infos = append(h.infos, PluginInfo{
			Name:        m.Name,
			Version:     m.Version,
			Kind:        m.Kind,
			Transport:   sdk.TransportDeclarative,
			Description: m.Description,
			Source:      m.SourcePath,
		})
		return nil

	case sdk.TransportWebhook:
		if strings.TrimSpace(m.Endpoint) == "" {
			return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("webhook plugin %q missing endpoint", m.Name))
		}
		wp := newWebhookPlugin(m)
		if m.Kind == sdk.PluginKindHook {
			h.hooks = append(h.hooks, wp)
		} else if m.Kind == sdk.PluginKindExecutor {
			h.executors[m.Name] = wp
		}
		h.infos = append(h.infos, PluginInfo{
			Name:        m.Name,
			Version:     m.Version,
			Kind:        m.Kind,
			Transport:   m.Transport,
			Description: m.Description,
			Source:      m.SourcePath,
			Hooks:       m.Hooks,
		})
		return nil

	case sdk.TransportStdio:
		if len(m.Command) == 0 {
			return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("stdio plugin %q missing command", m.Name))
		}
		sp := newStdioPlugin(m)
		if m.Kind == sdk.PluginKindHook {
			h.hooks = append(h.hooks, sp)
		} else if m.Kind == sdk.PluginKindExecutor {
			h.executors[m.Name] = sp
		}
		h.infos = append(h.infos, PluginInfo{
			Name:        m.Name,
			Version:     m.Version,
			Kind:        m.Kind,
			Transport:   m.Transport,
			Description: m.Description,
			Source:      m.SourcePath,
			Hooks:       m.Hooks,
		})
		return nil

	default:
		return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("unsupported plugin transport %q for %q", m.Transport, m.Name))
	}
}

// ResolveExecutor finds an Executor across built-ins, L2 protocol plugins, and L3 SDK plugins.
func (h *Host) ResolveExecutor(name string) (sdk.Executor, bool) {
	ex, ok := h.executors[strings.ToLower(strings.TrimSpace(name))]
	return ex, ok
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
	}
	return combined, nil
}

// List returns metadata for all discovered and mounted plugins.
func (h *Host) List() []PluginInfo {
	out := make([]PluginInfo, len(h.infos))
	copy(out, h.infos)
	return out
}

// HealthReports probes health for all mounted external hooks and active executors.
func (h *Host) HealthReports(ctx context.Context) []sdk.HealthReport {
	reports := make([]sdk.HealthReport, 0, len(h.hooks)+len(h.executors))
	for _, hk := range h.hooks {
		reports = append(reports, hk.Health(ctx))
	}
	names := make([]string, 0, len(h.executors))
	for name := range h.executors {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		reports = append(reports, h.executors[name].Health(ctx))
	}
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
