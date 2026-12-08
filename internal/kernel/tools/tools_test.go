package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestResourceToolProviderAndCompose(t *testing.T) {
	ctx := context.Background()

	emptyProv := NewResourceToolProvider("")
	if defs, err := emptyProv.ListTools(ctx); err != nil || len(defs) != 0 {
		t.Fatalf("expected empty ListTools for blank dataDir, got defs=%+v err=%v", defs, err)
	}
	if _, err := emptyProv.CallTool(ctx, ToolNameResourceReadChunk, `{"resource_id":"abc"}`); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for blank dataDir, got %v", err)
	}

	dataDir := t.TempDir()
	resDir := filepath.Join(dataDir, "resources")
	if err := os.MkdirAll(resDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(resDir, "sample.txt"), []byte("0123456789你好世界ABCD"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(resDir, "sym.txt")); err != nil {
		t.Fatal(err)
	}

	tp := NewResourceToolProvider(dataDir)
	defs, err := tp.ListTools(ctx)
	if err != nil || len(defs) != 1 || defs[0].QualifiedName != ToolNameResourceReadChunk {
		t.Fatalf("unexpected ListTools: defs=%+v err=%v", defs, err)
	}
	if tp.Health(ctx) != nil {
		t.Fatalf("expected nil Health for ResourceToolProvider")
	}
	if err := tp.Close(); err != nil {
		t.Fatalf("unexpected Close err: %v", err)
	}

	res1, err := tp.CallTool(ctx, ToolNameResourceReadChunk, `{"resource_id":"sample","offset_chars":0,"limit_chars":10}`)
	if err != nil {
		t.Fatalf("page 1 failed: %v", err)
	}
	var out1 resourceReadChunkOutput
	if err := json.Unmarshal([]byte(res1.Content), &out1); err != nil {
		t.Fatal(err)
	}
	if out1.Content != "0123456789" || out1.NextOffset != 10 || out1.TotalChars != 18 || out1.EOF {
		t.Fatalf("unexpected page 1 output: %+v", out1)
	}

	res2, err := tp.CallTool(ctx, ToolNameResourceReadChunk, `{"resource_id":"sample.txt","offset_chars":10,"limit_chars":20}`)
	if err != nil {
		t.Fatalf("page 2 failed: %v", err)
	}
	var out2 resourceReadChunkOutput
	if err := json.Unmarshal([]byte(res2.Content), &out2); err != nil {
		t.Fatal(err)
	}
	if out2.Content != "你好世界ABCD" || out2.NextOffset != 18 || !out2.EOF {
		t.Fatalf("unexpected page 2 output: %+v", out2)
	}

	if _, err := tp.CallTool(ctx, ToolNameResourceReadChunk, `{"resource_id":"../outside"}`); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for traversal, got %v", err)
	}
	if _, err := tp.CallTool(ctx, ToolNameResourceReadChunk, `{"resource_id":"missing"}`); !errors.Is(err, errcode.ErrTaskNotFound) {
		t.Fatalf("expected ErrTaskNotFound for missing resource, got %v", err)
	}
	if _, err := tp.CallTool(ctx, ToolNameResourceReadChunk, `{"resource_id":"sym"}`); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for symlink, got %v", err)
	}

	// Concurrent reads under -race.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, callErr := tp.CallTool(ctx, ToolNameResourceReadChunk, `{"resource_id":"sample","offset_chars":0,"limit_chars":5}`); callErr != nil {
				t.Errorf("concurrent CallTool failed: %v", callErr)
			}
		}()
	}
	wg.Wait()

	if ComposeToolProviders(nil, nil) != nil {
		t.Fatal("expected nil when composing only nil providers")
	}
	if single := ComposeToolProviders(nil, tp); single != tp {
		t.Fatal("expected single provider passthrough")
	}
	composed := ComposeToolProviders(tp, NewResourceToolProvider(dataDir))
	cDefs, err := composed.ListTools(ctx)
	if err != nil || len(cDefs) != 1 {
		t.Fatalf("expected deduplicated tool list, got defs=%+v err=%v", cDefs, err)
	}
	if _, err := composed.CallTool(ctx, ToolNameResourceReadChunk, `{"resource_id":"sample","limit_chars":4}`); err != nil {
		t.Fatalf("composed CallTool failed: %v", err)
	}
	_ = composed.Health(ctx)
	if err := composed.Close(); err != nil {
		t.Fatalf("composed Close failed: %v", err)
	}
}

func TestScheduleToolProviderLifecycle(t *testing.T) {
	ctx := context.Background()
	if NewScheduleToolProvider(nil, nil, nil, nil) != nil {
		t.Fatal("expected nil ScheduleToolProvider when store is nil")
	}

	st, err := store.Open(ctx, t.TempDir(), "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	cfg := &config.Config{
		Version:  "1",
		Preset:   config.PresetSolo,
		Gate:     config.GateConfig{Mode: config.GateAuto},
		Roles:    config.RolesConfig{Default: "ops"},
		Agents:   map[string]config.AgentConfig{"ops": {RoutePrefix: "/ops"}},
		Executor: config.ExecutorConfig{Type: "echo"},
	}
	router := intake.NewRouter(cfg)
	stp := NewScheduleToolProvider(st, st, router, cfg)
	if stp == nil {
		t.Fatal("expected non-nil ScheduleToolProvider")
	}
	defs, err := stp.ListTools(ctx)
	if err != nil || len(defs) != 4 {
		t.Fatalf("expected 4 schedule tools, got defs=%+v err=%v", defs, err)
	}
	if reps := stp.Health(ctx); len(reps) != 1 || reps[0].State != sdk.HealthHealthy {
		t.Fatalf("unexpected Health reports: %+v", reps)
	}
	if err := stp.Close(); err != nil {
		t.Fatalf("unexpected Close error: %v", err)
	}

	if _, err := stp.CallTool(ctx, ToolNameScheduleCreate, `{"at":"+15m","prompt":"hi","target_agent":"unknown"}`); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for unknown target_agent, got %v", err)
	}

	agentCtx := sdk.WithAgentName(ctx, "ops")
	createRes, err := stp.CallTool(agentCtx, ToolNameScheduleCreate, `{"at":"+15m","expires_at":"+1h","prompt":"Verify rollout","channel":"cli","thread_id":"t-1"}`)
	if err != nil {
		t.Fatalf("schedule__create failed: %v", err)
	}
	var created struct {
		Action store.ScheduledAction `json:"action"`
	}
	if err := json.Unmarshal([]byte(createRes.Content), &created); err != nil {
		t.Fatal(err)
	}
	if created.Action.TargetAgent != "ops" || created.Action.Status != store.ScheduledActionStatusPending {
		t.Fatalf("unexpected created action: %+v", created.Action)
	}

	listRes, err := stp.CallTool(ctx, ToolNameScheduleList, `{"status":"pending"}`)
	if err != nil {
		t.Fatalf("schedule__list failed: %v", err)
	}
	var listed struct {
		Count int                     `json:"count"`
		Items []store.ScheduledAction `json:"items"`
	}
	if err := json.Unmarshal([]byte(listRes.Content), &listed); err != nil {
		t.Fatal(err)
	}
	if listed.Count != 1 || listed.Items[0].ID != created.Action.ID {
		t.Fatalf("unexpected list result: %+v", listed)
	}

	getRes, err := stp.CallTool(ctx, ToolNameScheduleGet, `{"id":"`+created.Action.ID+`"}`)
	if err != nil {
		t.Fatalf("schedule__get failed: %v", err)
	}
	var got struct {
		Action store.ScheduledAction `json:"action"`
	}
	if err := json.Unmarshal([]byte(getRes.Content), &got); err != nil {
		t.Fatal(err)
	}
	if got.Action.ID != created.Action.ID {
		t.Fatalf("unexpected get result: %+v", got)
	}

	if _, err := stp.CallTool(agentCtx, ToolNameScheduleCancel, `{"id":"`+created.Action.ID+`"}`); err != nil {
		t.Fatalf("schedule__cancel failed: %v", err)
	}
	if _, err := stp.CallTool(agentCtx, ToolNameScheduleCancel, `{"id":"`+created.Action.ID+`"}`); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid on duplicate cancel, got %v", err)
	}
}

func TestTaskSearchToolProvider(t *testing.T) {
	ctx := context.Background()
	if NewTaskSearchToolProvider(nil) != nil {
		t.Fatal("expected nil TaskSearchToolProvider when store is nil")
	}

	st, err := store.Open(ctx, t.TempDir(), "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	task, err := st.CreateTask(ctx, "Investigate HTTP-502 gateway timeout", "sre", store.TaskStatusOpen, "cli", "", "req-tools-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordAudit(ctx, store.AuditEntry{
		RequestID: "req-tools-1",
		Actor:     "sre",
		Action:    "executor.run",
		Target:    task.ID,
		Status:    "error",
		Summary:   "upstream HTTP-502 failed with secret sk-proj-secret1234567890abcdef",
	}); err != nil {
		t.Fatal(err)
	}

	tsp := NewTaskSearchToolProvider(st)
	defs, err := tsp.ListTools(ctx)
	if err != nil || len(defs) != 1 || defs[0].QualifiedName != ToolNameTaskSearch {
		t.Fatalf("unexpected ListTools: defs=%+v err=%v", defs, err)
	}
	if tsp.Health(ctx) != nil {
		t.Fatal("expected nil Health for TaskSearchToolProvider")
	}
	if err := tsp.Close(); err != nil {
		t.Fatalf("unexpected Close err: %v", err)
	}

	res, err := tsp.CallTool(ctx, ToolNameTaskSearch, `{"query":"HTTP-502","scope":"all","limit":5}`)
	if err != nil {
		t.Fatalf("task__search failed: %v", err)
	}
	var out TaskSearchOutput
	if err := json.Unmarshal([]byte(res.Content), &out); err != nil {
		t.Fatal(err)
	}
	if out.Total != 2 || len(out.Tasks) != 1 || len(out.Audits) != 1 {
		t.Fatalf("unexpected TaskSearchOutput: %+v", out)
	}
	if out.Audits[0].Audit.Summary == "" || out.Audits[0].Audit.Summary == "upstream HTTP-502 failed with secret sk-proj-secret1234567890abcdef" {
		t.Fatalf("expected secret redaction in audit summary, got %q", out.Audits[0].Audit.Summary)
	}

	if _, err := tsp.CallTool(ctx, ToolNameTaskSearch, `{"q":"HTTP-502","scope":"audits"}`); err != nil {
		t.Fatalf("task__search audits scope failed: %v", err)
	}
	if _, err := tsp.CallTool(ctx, ToolNameTaskSearch, `{"query":"HTTP-502","scope":"bogus"}`); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for invalid scope, got %v", err)
	}
	if _, err := tsp.CallTool(ctx, ToolNameTaskSearch, `{}`); !errors.Is(err, errcode.ErrParamMissing) {
		t.Fatalf("expected ErrParamMissing for empty query, got %v", err)
	}
}
