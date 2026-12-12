package kernel

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	piadapter "github.com/double12gzh/xtwin/internal/adapters/pi"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type sessionGuardStubRunner struct {
	mu      sync.Mutex
	calls   []piadapter.RunSpec
	streams []string
}

func (r *sessionGuardStubRunner) Run(_ context.Context, spec piadapter.RunSpec, consume func(stdout io.Reader) error) (string, error) {
	r.mu.Lock()
	idx := len(r.calls)
	r.calls = append(r.calls, spec)
	var stream string
	if idx < len(r.streams) {
		stream = r.streams[idx]
	}
	r.mu.Unlock()
	if err := consume(strings.NewReader(stream)); err != nil {
		return "", err
	}
	return "", nil
}

func makePiJSONLStream(sessionID, wsDir, reply string) string {
	return strings.Join([]string{
		`{"type":"session","version":3,"id":"` + sessionID + `","cwd":"` + wsDir + `"}`,
		`{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"` + reply + `"}]}}`,
		`{"type":"agent_settled","aborted":false}`,
	}, "\n") + "\n"
}

func TestEngineSessionHotInvalidationOnSoulAndSkillChange(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", config.GateAuto, "pi")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	soulPath := filepath.Join(wsDir, "agents", "dev", "SOUL.md")
	if err := os.MkdirAll(filepath.Dir(soulPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(soulPath, []byte("You are Dev v1.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runner := &sessionGuardStubRunner{
		streams: []string{
			makePiJSONLStream("sess-1", wsDir, "turn-1"),
			makePiJSONLStream("sess-1", wsDir, "turn-2"),
			makePiJSONLStream("sess-2", wsDir, "turn-3"),
			makePiJSONLStream("sess-2", wsDir, "turn-4"),
			makePiJSONLStream("sess-3", wsDir, "turn-5"),
		},
	}
	piExec := piadapter.New(config.PiExecutorConfig{
		Enabled:    true,
		CLIBin:     "pi",
		SessionDir: filepath.Join(wsDir, "data", "pi-sessions"),
	}, wsDir, st)
	piExec.SetRunner(runner)

	cfg := &config.Config{
		WorkspaceRoot: wsDir,
		Identity:      config.IdentityConfig{ReplyPrefix: "[XTwin]"},
		Gate:          config.GateConfig{Mode: config.GateAuto, OwnerIDs: []string{"owner-1"}},
		Roles:         config.RolesConfig{Default: "dev"},
		Agents: map[string]config.AgentConfig{
			"dev": {
				RoutePrefix: "/dev",
				Executor:    "pi",
				SoulFile:    soulPath,
				CWD:         wsDir,
			},
		},
		Executor: config.ExecutorConfig{Type: "pi", RenderMode: "markdown"},
	}

	resolver := &declarativeFakeResolver{
		fakeResolver: &fakeResolver{
			executors: map[string]sdk.Executor{"pi": piExec},
		},
		addenda: map[string]string{
			"dev": "## Plugin Skill (repo-check)\nRun targeted unit tests.",
		},
	}
	eng := NewEngine(cfg, st, resolver)

	// Turn 1: initial SOUL.md + SKILL.md establishes sess-1.
	res1, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "evt-1", Channel: "feishu", ThreadID: "th-sg-1", ActorID: "owner-1", Text: "check 1",
	})
	if err != nil || res1.Dispatch == nil || res1.Dispatch.ExternalID != "sess-1" {
		t.Fatalf("Turn 1 failed: res=%+v err=%v", res1, err)
	}
	if slices.Contains(runner.calls[0].Args, "--session-id") {
		t.Fatalf("Turn 1 should not resume an existing session: %v", runner.calls[0].Args)
	}

	// Turn 2: unchanged SOUL.md + SKILL.md reuses sess-1.
	res2, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "evt-2", Channel: "feishu", ThreadID: "th-sg-1", ActorID: "owner-1", Text: "check 2",
	})
	if err != nil || res2.Dispatch == nil || res2.Dispatch.ExternalID != "sess-1" {
		t.Fatalf("Turn 2 failed: res=%+v err=%v", res2, err)
	}
	if !slices.Contains(runner.calls[1].Args, "--session-id") || !slices.Contains(runner.calls[1].Args, "sess-1") {
		t.Fatalf("Turn 2 expected --session-id sess-1, got %v", runner.calls[1].Args)
	}

	// Modify SOUL.md -> Turn 3 must invalidate sess-1, rotate to sess-2, and record audit.
	if err := os.WriteFile(soulPath, []byte("You are Dev v2.\nAlways explain root cause.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res3, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "evt-3", Channel: "feishu", ThreadID: "th-sg-1", ActorID: "owner-1", Text: "check 3",
	})
	if err != nil || res3.Dispatch == nil || res3.Dispatch.ExternalID != "sess-2" {
		t.Fatalf("Turn 3 failed: res=%+v err=%v", res3, err)
	}
	if slices.Contains(runner.calls[2].Args, "sess-1") {
		t.Fatalf("Turn 3 must discard stale sess-1 after SOUL.md edit, got %v", runner.calls[2].Args)
	}
	if res3.Dispatch.Metadata["session_rotated"] != "true" || res3.Dispatch.Metadata["previous_session_id"] != "sess-1" {
		t.Fatalf("Turn 3 missing rotation metadata: %+v", res3.Dispatch.Metadata)
	}

	// Turn 4: unchanged SOUL.md v2 reuses sess-2.
	res4, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "evt-4", Channel: "feishu", ThreadID: "th-sg-1", ActorID: "owner-1", Text: "check 4",
	})
	if err != nil || res4.Dispatch == nil || res4.Dispatch.ExternalID != "sess-2" {
		t.Fatalf("Turn 4 failed: res=%+v err=%v", res4, err)
	}
	if !slices.Contains(runner.calls[3].Args, "--session-id") || !slices.Contains(runner.calls[3].Args, "sess-2") {
		t.Fatalf("Turn 4 expected --session-id sess-2, got %v", runner.calls[3].Args)
	}

	// Modify SKILL.md addendum -> Turn 5 must invalidate sess-2, rotate to sess-3, and record audit.
	resolver.addenda["dev"] = "## Plugin Skill (repo-check)\nRun targeted unit tests AND race detector."
	res5, err := eng.HandleEvent(ctx, sdk.Event{
		ID: "evt-5", Channel: "feishu", ThreadID: "th-sg-1", ActorID: "owner-1", Text: "check 5",
	})
	if err != nil || res5.Dispatch == nil || res5.Dispatch.ExternalID != "sess-3" {
		t.Fatalf("Turn 5 failed: res=%+v err=%v", res5, err)
	}
	if slices.Contains(runner.calls[4].Args, "sess-2") {
		t.Fatalf("Turn 5 must discard stale sess-2 after SKILL.md change, got %v", runner.calls[4].Args)
	}

	audits, err := st.QueryAudits(ctx, store.AuditFilter{Action: "session.rotate", Limit: 10})
	if err != nil || len(audits) != 2 {
		t.Fatalf("expected 2 session.rotate audit entries (SOUL.md + SKILL.md), got %+v err=%v", audits, err)
	}
}
