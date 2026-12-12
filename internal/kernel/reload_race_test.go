package kernel

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type raceTestDeclarativePlugins struct {
	exec   sdk.Executor
	agents map[string]config.AgentConfig
	prompt string
}

func (p *raceTestDeclarativePlugins) ResolveExecutor(name string) (sdk.Executor, bool) {
	if p.exec != nil && strings.EqualFold(name, p.exec.Name()) {
		return p.exec, true
	}
	return nil, false
}

func (p *raceTestDeclarativePlugins) EvaluateHooks(_ context.Context, _ sdk.HookStage, _ sdk.HookPayload) (sdk.HookDecision, error) {
	return sdk.HookDecision{Allow: true}, nil
}

func (p *raceTestDeclarativePlugins) DeclarativeAgents() map[string]config.AgentConfig {
	return p.agents
}

func (p *raceTestDeclarativePlugins) SystemPromptAddendum(string) string {
	return p.prompt
}

type racePromptEchoExecutor struct{}

func (racePromptEchoExecutor) Name() string { return "race-exec" }
func (racePromptEchoExecutor) Capabilities() sdk.ExecutorCapabilities {
	return sdk.ExecutorCapabilities{SupportsSystemPrompt: true}
}
func (racePromptEchoExecutor) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	return sdk.DispatchResult{
		Executor:  "race-exec",
		AgentName: req.AgentName,
		Output:    req.AgentName + ":" + req.SystemPrompt,
	}, nil
}
func (racePromptEchoExecutor) Health(context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "race-exec", Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}

func TestEngineReloadRuntimeConcurrencyRace(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	soulPath := filepath.Join(ws, "SOUL.md")
	if err := os.WriteFile(soulPath, []byte("KERNEL-SOUL-V0"), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(ws, "data"), "KR", config.GateAuto, "race-exec")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	mkCfg := func(routePrefix string, ownerExtra string) *config.Config {
		owners := []string{"owner-1"}
		if ownerExtra != "" {
			owners = append(owners, ownerExtra)
		}
		return &config.Config{
			Version:       "1",
			Preset:        config.PresetSolo,
			WorkspaceRoot: ws,
			Workspace:     config.WorkspaceConfig{Name: "kr", DataDir: filepath.Join(ws, "data")},
			Identity:      config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
			Gate:          config.GateConfig{Mode: config.GateAuto, OwnerIDs: owners},
			Roles:         config.RolesConfig{Default: "assistant"},
			Agents: map[string]config.AgentConfig{
				"assistant": {RoutePrefix: routePrefix, SoulFile: soulPath},
			},
			Executor: config.ExecutorConfig{Type: "race-exec", RenderMode: "markdown"},
		}
	}

	pluginsV0 := &raceTestDeclarativePlugins{
		exec: racePromptEchoExecutor{},
		agents: map[string]config.AgentConfig{
			"packagent": {RoutePrefix: "/pack"},
		},
		prompt: "SKILL-V0",
	}

	eng := NewEngine(mkCfg("/ask", ""), st, pluginsV0)

	var (
		wg      sync.WaitGroup
		stop    atomic.Bool
		counter atomic.Int64
	)
	stopWorkers := sync.OnceFunc(func() {
		stop.Store(true)
		wg.Wait()
	})
	defer stopWorkers()

	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for !stop.Load() {
				seq := counter.Add(1)
				ev := sdk.Event{
					ID:       fmt.Sprintf("kr-%d-%d", id, seq),
					Channel:  "cli",
					ActorID:  "owner-1",
					ThreadID: fmt.Sprintf("th-%d", id),
					Kind:     "message",
					Text:     "/pack hello",
				}
				if seq%3 == 0 {
					ev.Text = "/status"
				}
				res, hErr := eng.HandleEvent(ctx, ev)
				if hErr != nil {
					t.Errorf("HandleEvent failed under reload: %v", hErr)
					return
				}
				if ev.Text == "/pack hello" && !strings.Contains(res.Reply, "SKILL-") {
					t.Errorf("expected active SKILL addendum in reply, got %q", res.Reply)
					return
				}
				_ = eng.RouteEvent(ev)
				_, _ = eng.PreviewAdmission(ev)
				_ = eng.CurrentPolicyVersion(ctx)
				_ = eng.Radar().IsConfiguredOwner("owner-1")
				_, _ = eng.Menu().HandleHelpCard(ctx, ev, intake.RouteResult{Mode: intake.RouteModeControl, Action: intake.ActionHelp}, eng.now())
			}
		}(i)
	}

	for i := 1; i <= 12; i++ {
		souls := map[string]string{"assistant": fmt.Sprintf("KERNEL-SOUL-V%d", i)}
		// Mix valid reloads with an invalid regex reload that must roll back cleanly.
		if i%4 == 0 {
			badCfg := mkCfg("/ask", "")
			badCfg.Agents["bad"] = config.AgentConfig{
				RoutePrefix:   "/bad",
				MatchKeywords: []string{"[invalid("},
			}
			if _, rErr := eng.ReloadRuntimeWithSouls(ctx, badCfg, pluginsV0, nil, nil, souls, "bad_regex"); rErr == nil {
				t.Fatalf("expected ReloadRuntimeWithSouls to fail on invalid regex")
			}
			continue
		}
		pluginsNext := &raceTestDeclarativePlugins{
			exec: racePromptEchoExecutor{},
			agents: map[string]config.AgentConfig{
				"packagent": {RoutePrefix: "/pack"},
			},
			prompt: fmt.Sprintf("SKILL-V%d", i),
		}
		ownerExtra := ""
		if i%2 == 0 {
			ownerExtra = fmt.Sprintf("owner-%d", i)
		}
		if _, rErr := eng.ReloadRuntimeWithSouls(ctx, mkCfg("/ask", ownerExtra), pluginsNext, nil, nil, souls, "stress"); rErr != nil {
			t.Fatalf("ReloadRuntimeWithSouls(%d) failed: %v", i, rErr)
		}
	}

	finalPlugins := &raceTestDeclarativePlugins{
		exec: racePromptEchoExecutor{},
		agents: map[string]config.AgentConfig{
			"packagent": {RoutePrefix: "/pack"},
		},
		prompt: "SKILL-V12",
	}
	if _, rErr := eng.ReloadRuntimeWithSouls(ctx, mkCfg("/ask", ""), finalPlugins, nil, nil, map[string]string{"assistant": "KERNEL-SOUL-V12"}, "final"); rErr != nil {
		t.Fatalf("final ReloadRuntimeWithSouls failed: %v", rErr)
	}

	stopWorkers()

	finalRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "kr-final-ask",
		Channel:  "cli",
		ActorID:  "owner-1",
		ThreadID: "th-final-ask",
		Kind:     "message",
		Text:     "/ask final",
	})
	if err != nil {
		t.Fatalf("final /ask HandleEvent failed: %v", err)
	}
	if !strings.Contains(finalRes.Reply, "KERNEL-SOUL-V12") || !strings.Contains(finalRes.Reply, "SKILL-V12") {
		t.Fatalf("expected final SOUL-V12 and SKILL-V12, got %q", finalRes.Reply)
	}

	packRes, err := eng.HandleEvent(ctx, sdk.Event{
		ID:       "kr-final-pack",
		Channel:  "cli",
		ActorID:  "owner-1",
		ThreadID: "th-final-pack",
		Kind:     "message",
		Text:     "/pack final",
	})
	if err != nil {
		t.Fatalf("final /pack HandleEvent failed: %v", err)
	}
	if !strings.Contains(packRes.Reply, "packagent:SKILL-V12") {
		t.Fatalf("expected final packagent:SKILL-V12, got %q", packRes.Reply)
	}
}
