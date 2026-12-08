package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/tools"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestBuiltinToolProviderTaskSearch(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	t1, err := st.CreateTask(ctx, "Resolve HTTP-502 upstream gateway timeout", "sre", store.TaskStatusOpen, "cli", "", "req-ts-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateTaskStatus(ctx, t1.ID, store.TaskStatusMerged, "edge-proxy", 12, "https://forge.example/pr/12", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordAudit(ctx, store.AuditEntry{
		RequestID: "req-ts-1",
		Actor:     "sre",
		Action:    "executor.run",
		Target:    t1.ID,
		Status:    "error",
		Summary:   "upstream HTTP-502 retry_budget exhausted with token sk-proj-secret1234567890abcdef",
	}); err != nil {
		t.Fatal(err)
	}

	eng := NewEngine(&config.Config{}, st, nil)
	tp := eng.BuiltinToolProvider()
	if tp == nil {
		t.Fatal("expected non-nil BuiltinToolProvider")
	}
	defs, err := tp.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	found := false
	for _, d := range defs {
		if d.QualifiedName == tools.ToolNameTaskSearch {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected %s in BuiltinToolProvider tools: %+v", tools.ToolNameTaskSearch, defs)
	}

	res, err := tp.CallTool(ctx, tools.ToolNameTaskSearch, `{"query":"HTTP-502","scope":"all","limit":5}`)
	if err != nil {
		t.Fatalf("CallTool(%s) failed: %v", tools.ToolNameTaskSearch, err)
	}
	var out tools.TaskSearchOutput
	if err := json.Unmarshal([]byte(res.Content), &out); err != nil {
		t.Fatalf("decode task__search output failed: %v", err)
	}
	if len(out.Tasks) != 1 || out.Tasks[0].Task.ID != t1.ID || len(out.Audits) != 1 || out.Total != 2 {
		t.Fatalf("unexpected task__search output: %+v", out)
	}
	if out.Audits[0].Audit.Summary == "" || out.Audits[0].Audit.Summary == "sk-proj-secret1234567890abcdef" {
		t.Fatalf("expected redacted audit summary, got %q", out.Audits[0].Audit.Summary)
	}

	// Scope=tasks returns only tasks.
	tasksOnly, err := tp.CallTool(ctx, tools.ToolNameTaskSearch, `{"q":"edge-proxy","scope":"tasks"}`)
	if err != nil {
		t.Fatalf("CallTool(tasks) failed: %v", err)
	}
	var tasksOut tools.TaskSearchOutput
	if err := json.Unmarshal([]byte(tasksOnly.Content), &tasksOut); err != nil {
		t.Fatal(err)
	}
	if len(tasksOut.Tasks) != 1 || len(tasksOut.Audits) != 0 {
		t.Fatalf("expected tasks-only output, got %+v", tasksOut)
	}

	// Punctuation-only query returns empty matches cleanly.
	punctRes, err := tp.CallTool(ctx, tools.ToolNameTaskSearch, `{"query":"--- / : * () ???"}`)
	if err != nil {
		t.Fatalf("expected no error on punctuation query, got %v", err)
	}
	var punctOut tools.TaskSearchOutput
	if err := json.Unmarshal([]byte(punctRes.Content), &punctOut); err != nil {
		t.Fatal(err)
	}
	if punctOut.Total != 0 {
		t.Fatalf("expected 0 matches on punctuation query, got %+v", punctOut)
	}

	// Invalid scope rejected cleanly.
	if _, err := tp.CallTool(ctx, tools.ToolNameTaskSearch, `{"query":"HTTP-502","scope":"invalid"}`); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for invalid scope, got %v", err)
	}
	// Missing query rejected cleanly.
	if _, err := tp.CallTool(ctx, tools.ToolNameTaskSearch, `{}`); !errors.Is(err, errcode.ErrParamMissing) {
		t.Fatalf("expected ErrParamMissing for empty query, got %v", err)
	}
}
