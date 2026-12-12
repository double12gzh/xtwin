package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type capturePromptExecutor struct {
	name string
}

func (e capturePromptExecutor) Name() string { return e.name }
func (e capturePromptExecutor) Capabilities() sdk.ExecutorCapabilities {
	return sdk.ExecutorCapabilities{
		SupportsSystemPrompt: true,
	}
}
func (e capturePromptExecutor) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	return sdk.DispatchResult{
		Executor:  e.name,
		AgentName: req.AgentName,
		Output:    "agent=" + req.AgentName + "|prompt=" + req.SystemPrompt + "|hash=" + req.Metadata[sdk.MetaKeyInstructionsHash],
		Metadata: map[string]string{
			"instructions_hash": req.Metadata[sdk.MetaKeyInstructionsHash],
		},
	}, nil
}
func (e capturePromptExecutor) Health(context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: e.name, Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}

type liveStreamServeChannel struct {
	name        string
	listenCalls atomic.Int32
	started     chan struct{}
	emitCh      chan sdk.Event
	mu          sync.Mutex
	sent        []string
	replyCh     chan string
}

func newLiveStreamServeChannel(name string) *liveStreamServeChannel {
	return &liveStreamServeChannel{
		name:    name,
		started: make(chan struct{}),
		emitCh:  make(chan sdk.Event, 16),
		replyCh: make(chan string, 16),
	}
}

func (c *liveStreamServeChannel) Name() string { return c.name }
func (c *liveStreamServeChannel) Health(context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: c.name, Kind: string(sdk.PluginKindChannel), State: sdk.HealthHealthy}
}
func (c *liveStreamServeChannel) Send(_ context.Context, threadID, text string, _ map[string]string) error {
	c.mu.Lock()
	c.sent = append(c.sent, threadID+":"+text)
	c.mu.Unlock()
	c.replyCh <- text
	return nil
}
func (c *liveStreamServeChannel) Listen(ctx context.Context, emit func(context.Context, sdk.Event)) error {
	if c.listenCalls.Add(1) == 1 {
		close(c.started)
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev := <-c.emitCh:
			emit(ctx, ev)
		}
	}
}

func writeHotReloadPack(t *testing.T, pluginsDir, name, agentName, routePrefix, soulText, skillText string) string {
	t.Helper()
	packDir := filepath.Join(pluginsDir, name)
	if err := os.MkdirAll(packDir, 0o750); err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	sb.WriteString("api_version: xtwin.io/v1alpha1\n")
	sb.WriteString("name: " + name + "\n")
	sb.WriteString("version: 0.1.0\n")
	sb.WriteString("kind: pack\n")
	sb.WriteString("transport: declarative\n")
	if agentName != "" {
		sb.WriteString("agent_name: " + agentName + "\n")
	}
	if routePrefix != "" {
		sb.WriteString("route_prefix: " + routePrefix + "\n")
	}
	sb.WriteString("attach_to:\n  - \"*\"\n")
	if err := os.WriteFile(filepath.Join(packDir, "plugin.yaml"), []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if soulText != "" {
		if err := os.WriteFile(filepath.Join(packDir, "SOUL.md"), []byte(soulText), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if skillText != "" {
		if err := os.WriteFile(filepath.Join(packDir, "SKILL.md"), []byte(skillText), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return packDir
}

func writeHotReloadWorkspace(t *testing.T, ws, soulBody, extraAgentsYAML, extraRootYAML string) {
	t.Helper()
	agentsDir := filepath.Join(ws, "agents", "assistant")
	if err := os.MkdirAll(agentsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentsDir, "SOUL.md"), []byte(soulBody), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgYAML := `version: "1"
preset: solo
workspace:
  name: hot-reload-ws
  task_id_prefix: HR
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
identity:
  display_name: XTwin
  reply_prefix: "[XTwin]"
gate:
  mode: AUTO
  owner_ids:
    - owner-1
roles:
  default: assistant
agents:
  assistant:
    route_prefix: /ask
    soul_file: ./agents/assistant/SOUL.md
` + extraAgentsYAML + `executor:
  type: capture-exec
  render_mode: markdown
` + extraRootYAML
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
}

func lockWorkspacePlugin(t *testing.T, cfg *config.Config, packDir string) {
	t.Helper()
	manifests, err := pluginhost.DiscoverManifests(cfg)
	if err != nil {
		t.Fatal(err)
	}
	plugins := make(map[string]pluginhost.LockedPlugin)
	for _, m := range manifests {
		if filepath.Dir(m.SourcePath) == packDir {
			dig, dErr := pluginhost.ComputePluginDigest(m, cfg)
			if dErr != nil {
				t.Fatal(dErr)
			}
			plugins[dig.Name] = pluginhost.LockedPlugin{
				Name:        dig.Name,
				Version:     dig.Version,
				Kind:        dig.Kind,
				Transport:   dig.Transport,
				SourceType:  dig.SourceType,
				SourceRel:   dig.SourceRel,
				SHA256:      dig.SHA256,
				Files:       dig.Files,
				AuditStatus: pluginhost.AuditStatusPassed,
				AuditedAt:   "2026-12-12T00:00:00Z",
			}
		}
	}
	if len(plugins) == 0 {
		t.Fatalf("manifest not found in %s", packDir)
	}
	raw, err := json.MarshalIndent(pluginhost.Lockfile{
		SchemaVersion: pluginhost.LockfileSchemaVersion,
		GeneratedAt:   "2026-12-12T00:00:00Z",
		Plugins:       plugins,
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pluginhost.ResolveLockfilePathForWrite(cfg), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReloadPreservesServeableChannelAndUpdatesPromptsAndRoutes(t *testing.T) {
	ws := t.TempDir()
	pluginsDir := filepath.Join(ws, "plugins")
	writeHotReloadPack(t, pluginsDir, "ops-pack", "ops", "/ops", "OPS-SOUL-V1", "SKILL-V1")
	writeHotReloadWorkspace(t, ws, "AGENT-SOUL-V1", "", "")

	ch := newLiveStreamServeChannel("live-im")
	reg := sdk.NewRegistry()
	if err := reg.RegisterExecutor(capturePromptExecutor{name: "capture-exec"}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterChannel(ch); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	rt, err := Bootstrap(ctx, Options{
		WorkspaceDir: ws,
		SkipLogger:   true,
		Registry:     reg,
	})
	if err != nil {
		t.Fatalf("Bootstrap failed: %v", err)
	}
	defer func() { _ = rt.Close() }()

	serveCtx, cancel := context.WithCancel(ctx)
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- rt.Serve(serveCtx, ServeOptions{
			DrainTimeout: time.Second,
		})
	}()
	defer func() {
		cancel()
		if sErr := <-serveErrCh; sErr != nil {
			t.Errorf("Serve returned unexpected error: %v", sErr)
		}
	}()

	select {
	case <-ch.started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for channel listener")
	}

	// 1. Dispatch before reload.
	ch.emitCh <- sdk.Event{
		ID:       "hr-ev-1",
		Channel:  "live-im",
		ActorID:  "owner-1",
		ThreadID: "th-1",
		Kind:     "message",
		Text:     "/ask hello v1",
	}
	var replyV1 string
	select {
	case replyV1 = <-ch.replyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for v1 reply")
	}
	if !strings.Contains(replyV1, "AGENT-SOUL-V1") || !strings.Contains(replyV1, "SKILL-V1") {
		t.Fatalf("expected v1 SOUL and SKILL in reply, got %q", replyV1)
	}

	// 2. Update workspace SOUL.md, L1 pack SKILL.md, and add new route/agent on disk.
	writeHotReloadPack(t, pluginsDir, "ops-pack", "ops", "/ops2", "OPS-SOUL-V2", "SKILL-V2")
	writeHotReloadWorkspace(t, ws, "AGENT-SOUL-V2", `  reviewer:
    route_prefix: /rev
    soul_file: ./agents/assistant/SOUL.md
`, "")

	res, err := rt.Reload(ctx)
	if err != nil {
		t.Fatalf("Reload failed: %v", err)
	}
	if res.PreservedChannels != 1 {
		t.Fatalf("expected PreservedChannels=1, got %d", res.PreservedChannels)
	}
	if ch.listenCalls.Load() != 1 {
		t.Fatalf("expected active ServeableChannel listener not to restart (listenCalls=1), got %d", ch.listenCalls.Load())
	}

	// 3. Emit on new routes over the same live channel connection.
	ch.emitCh <- sdk.Event{
		ID:       "hr-ev-2",
		Channel:  "live-im",
		ActorID:  "owner-1",
		ThreadID: "th-1",
		Kind:     "message",
		Text:     "/rev check v2",
	}
	var replyV2 string
	select {
	case replyV2 = <-ch.replyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for v2 /rev reply")
	}
	if !strings.Contains(replyV2, "agent=reviewer") || !strings.Contains(replyV2, "AGENT-SOUL-V2") || !strings.Contains(replyV2, "SKILL-V2") {
		t.Fatalf("expected updated route, SOUL-V2, and SKILL-V2, got %q", replyV2)
	}

	ch.emitCh <- sdk.Event{
		ID:       "hr-ev-3",
		Channel:  "live-im",
		ActorID:  "owner-1",
		ThreadID: "th-1",
		Kind:     "message",
		Text:     "/ops2 triage",
	}
	var replyOps string
	select {
	case replyOps = <-ch.replyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for /ops2 reply")
	}
	if !strings.Contains(replyOps, "agent=ops") || !strings.Contains(replyOps, "OPS-SOUL-V2") || !strings.Contains(replyOps, "SKILL-V2") {
		t.Fatalf("expected L1 pack route /ops2 with OPS-SOUL-V2 & SKILL-V2, got %q", replyOps)
	}
}

func TestReloadVerificationRollbackOnInvalidConfigAndTamperedPlugin(t *testing.T) {
	ws := t.TempDir()
	pluginsDir := filepath.Join(ws, "plugins")
	packDir := writeHotReloadPack(t, pluginsDir, "locked-pack", "locked", "/locked", "LOCKED-SOUL-V1", "LOCKED-SKILL-V1")
	securityYAML := `security:
  enforce_on_load: true
`
	writeHotReloadWorkspace(t, ws, "BASE-SOUL-V1", "", securityYAML)

	// Load config once to compute lockfile for locked-pack.
	initCfg, err := config.Load(ws, "")
	if err != nil {
		t.Fatalf("config.Load failed: %v", err)
	}
	lockWorkspacePlugin(t, initCfg, packDir)

	reg := sdk.NewRegistry()
	if err := reg.RegisterExecutor(capturePromptExecutor{name: "capture-exec"}); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	rt, err := Bootstrap(ctx, Options{
		WorkspaceDir: ws,
		SkipLogger:   true,
		Registry:     reg,
	})
	if err != nil {
		t.Fatalf("Bootstrap failed: %v", err)
	}
	defer func() { _ = rt.Close() }()

	eng := rt.NewEngine()
	if r := eng.RouteEvent(sdk.Event{Text: "/locked ping"}); r.AgentName != "locked" {
		t.Fatalf("expected initial /locked route to locked, got %+v", r)
	}

	// 1. Tamper with locked plugin SKILL.md -> Reload must reject with ErrSecurityHighRisk and keep V1 snapshot.
	if err := os.WriteFile(filepath.Join(packDir, "SKILL.md"), []byte("TAMPERED-SKILL"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, tamperErr := rt.Reload(ctx)
	if !errors.Is(tamperErr, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk on tampered plugin reload, got %v", tamperErr)
	}
	res, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "keep-v1-after-tamper",
		Channel:  "cli",
		ActorID:  "owner-1",
		ThreadID: "t-1",
		Kind:     "message",
		Text:     "/locked still v1",
	})
	if err != nil {
		t.Fatalf("HandleEvent after failed tamper reload failed: %v", err)
	}
	if !strings.Contains(res.Reply, "LOCKED-SKILL-V1") || strings.Contains(res.Reply, "TAMPERED-SKILL") {
		t.Fatalf("expected prior L1 snapshot retained after tamper failure, got %q", res.Reply)
	}

	// Restore valid locked SKILL.md.
	if err := os.WriteFile(filepath.Join(packDir, "SKILL.md"), []byte("LOCKED-SKILL-V1"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Invalid config.yaml (invalid RE2 regex in match_keywords) -> Reload rejects & keeps prior snapshot.
	writeHotReloadWorkspace(t, ws, "BASE-SOUL-BROKEN", `  broken:
    route_prefix: /broken
    match_keywords:
      - "[unclosed("
`, securityYAML)
	_, cfgErr := rt.Reload(ctx)
	if !errors.Is(cfgErr, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid on invalid config reload, got %v", cfgErr)
	}
	if r := eng.RouteEvent(sdk.Event{Text: "/broken test"}); r.Mode == "direct" && r.AgentName == "broken" {
		t.Fatalf("expected invalid config route /broken NOT to be installed, got %+v", r)
	}

	// 3. Broken SOUL.md fragment directive -> Reload rejects & keeps prior snapshot.
	writeHotReloadWorkspace(t, ws, "Hello {{fragment:does_not_exist}}", "", securityYAML)
	_, fragErr := rt.Reload(ctx)
	if !errors.Is(fragErr, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid on missing SOUL fragment, got %v", fragErr)
	}
	res2, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "keep-v1-after-frag",
		Channel:  "cli",
		ActorID:  "owner-1",
		ThreadID: "t-1",
		Kind:     "message",
		Text:     "/ask still valid",
	})
	if err != nil {
		t.Fatalf("HandleEvent after fragment rollback failed: %v", err)
	}
	if !strings.Contains(res2.Reply, "BASE-SOUL-V1") {
		t.Fatalf("expected BASE-SOUL-V1 retained after broken SOUL fragment reload, got %q", res2.Reply)
	}
}

func TestReloadNotifiesPolicyChangedOnPolicyDelta(t *testing.T) {
	ws := t.TempDir()
	writeHotReloadWorkspace(t, ws, "POLICY-SOUL", "", "")

	reg := sdk.NewRegistry()
	if err := reg.RegisterExecutor(capturePromptExecutor{name: "capture-exec"}); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	rt, err := Bootstrap(ctx, Options{
		WorkspaceDir: ws,
		SkipLogger:   true,
		Registry:     reg,
	})
	if err != nil {
		t.Fatalf("Bootstrap failed: %v", err)
	}
	defer func() { _ = rt.Close() }()

	eng := rt.NewEngine()
	oldVer := eng.CurrentPolicyVersion(ctx)
	task, err := rt.Store.CreateTask(ctx, "active work", "assistant", store.TaskStatusInProgress, "cli", "ext-1", "req-pol-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Store.UpdateTask(ctx, task.ID, store.TaskPatch{PolicyVersion: oldVer}); err != nil {
		t.Fatal(err)
	}

	// Non-policy change (SOUL.md edit only) -> PolicyChanged must be false.
	writeHotReloadWorkspace(t, ws, "POLICY-SOUL-V2", "", "")
	nonPolRes, err := rt.Reload(ctx)
	if err != nil {
		t.Fatalf("non-policy Reload failed: %v", err)
	}
	if nonPolRes.PolicyChanged {
		t.Fatalf("expected PolicyChanged=false when only SOUL.md changed, got %+v", nonPolRes)
	}

	// Policy change (owner_ids updated) -> NotifyPolicyChanged fires and updates active task notice.
	cfgYAML := `version: "1"
preset: solo
workspace:
  name: hot-reload-ws
  task_id_prefix: HR
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
identity:
  display_name: XTwin
  reply_prefix: "[XTwin]"
gate:
  mode: AUTO
  owner_ids:
    - owner-1
    - owner-2
roles:
  default: assistant
agents:
  assistant:
    route_prefix: /ask
    soul_file: ./agents/assistant/SOUL.md
executor:
  type: capture-exec
  render_mode: markdown
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	polRes, err := rt.Reload(ctx)
	if err != nil {
		t.Fatalf("policy Reload failed: %v", err)
	}
	if !polRes.PolicyChanged || polRes.PreviousPolicyVersion == polRes.PolicyVersion || polRes.AffectedTasks != 1 {
		t.Fatalf("expected PolicyChanged=true and AffectedTasks=1, got %+v", polRes)
	}
	notices := eng.PolicyChangeNotices()
	if len(notices) != 1 || notices[0].TaskID != task.ID || notices[0].CurrentPolicyVersion != polRes.PolicyVersion {
		t.Fatalf("expected incremental policy-changed notice for %s, got %+v", task.ID, notices)
	}
}

func TestReloadConcurrencyStressRace(t *testing.T) {
	ws := t.TempDir()
	pluginsDir := filepath.Join(ws, "plugins")
	writeHotReloadPack(t, pluginsDir, "stress-pack", "stress", "/stress", "STRESS-SOUL-0", "STRESS-SKILL-0")
	writeHotReloadWorkspace(t, ws, "STRESS-AGENT-0", "", "")

	reg := sdk.NewRegistry()
	if err := reg.RegisterExecutor(capturePromptExecutor{name: "capture-exec"}); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	rt, err := Bootstrap(ctx, Options{
		WorkspaceDir: ws,
		SkipLogger:   true,
		Registry:     reg,
	})
	if err != nil {
		t.Fatalf("Bootstrap failed: %v", err)
	}
	defer func() { _ = rt.Close() }()

	eng := rt.NewEngine()
	var (
		wg         sync.WaitGroup
		stopWorker atomic.Bool
		evSeq      atomic.Int64
	)

	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for !stopWorker.Load() {
				n := evSeq.Add(1)
				text := "/ask ping"
				if n%2 == 0 {
					text = "/stress ping"
				}
				res, hErr := eng.HandleEvent(ctx, sdk.Event{
					ID:       "stress-" + time.Now().Format("150405.000000000") + "-" + string(rune('a'+workerID)),
					Channel:  "cli",
					ActorID:  "owner-1",
					ThreadID: "th-stress",
					Kind:     "message",
					Text:     text,
				})
				if hErr != nil {
					t.Errorf("concurrent HandleEvent failed: %v", hErr)
					return
				}
				if !strings.Contains(res.Reply, "STRESS-SKILL-") {
					t.Errorf("expected valid active SKILL content in reply, got %q", res.Reply)
					return
				}
				_ = rt.CurrentConfig()
				_ = rt.CurrentHost()
				_, _ = eng.PreviewAdmission(sdk.Event{Channel: "cli", ActorID: "owner-1", Text: text})
			}
		}(w)
	}

	for iter := 1; iter <= 10; iter++ {
		if iter%3 == 0 {
			// Inject invalid config temporarily to verify failed reloads never corrupt active readers.
			if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte("invalid: [yaml"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, rErr := rt.Reload(ctx); rErr == nil {
				t.Fatalf("expected invalid YAML reload error at iter %d", iter)
			}
		} else {
			tag := "V" + string(rune('0'+iter))
			writeHotReloadPack(t, pluginsDir, "stress-pack", "stress", "/stress", "STRESS-SOUL-"+tag, "STRESS-SKILL-"+tag)
			writeHotReloadWorkspace(t, ws, "STRESS-AGENT-"+tag, "", "")
			if _, rErr := rt.Reload(ctx); rErr != nil {
				t.Fatalf("valid reload failed at iter %d: %v", iter, rErr)
			}
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Final valid reload to deterministic final version.
	writeHotReloadPack(t, pluginsDir, "stress-pack", "stress", "/stress", "STRESS-SOUL-FINAL", "STRESS-SKILL-FINAL")
	writeHotReloadWorkspace(t, ws, "STRESS-AGENT-FINAL", "", "")
	if _, err := rt.Reload(ctx); err != nil {
		t.Fatalf("final reload failed: %v", err)
	}

	stopWorker.Store(true)
	wg.Wait()

	finalRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "stress-final-check",
		Channel:  "cli",
		ActorID:  "owner-1",
		ThreadID: "th-stress",
		Kind:     "message",
		Text:     "/stress check final",
	})
	if err != nil {
		t.Fatalf("final HandleEvent failed: %v", err)
	}
	if !strings.Contains(finalRes.Reply, "STRESS-SOUL-FINAL") || !strings.Contains(finalRes.Reply, "STRESS-SKILL-FINAL") {
		t.Fatalf("expected final SOUL and SKILL after stress reloads, got %q", finalRes.Reply)
	}
}
