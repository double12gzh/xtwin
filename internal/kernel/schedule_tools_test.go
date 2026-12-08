package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/tools"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestBuiltinScheduleToolsLifecycle(t *testing.T) {
	ctx := context.Background()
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
	eng := NewEngine(cfg, st, nil)
	tp := eng.BuiltinToolProvider()
	if tp == nil {
		t.Fatal("expected non-nil BuiltinToolProvider")
	}

	toolDefs, err := tp.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	expected := map[string]bool{
		tools.ToolNameScheduleList:   false,
		tools.ToolNameScheduleGet:    false,
		tools.ToolNameScheduleCreate: false,
		tools.ToolNameScheduleCancel: false,
	}
	for _, td := range toolDefs {
		if _, ok := expected[td.QualifiedName]; ok {
			expected[td.QualifiedName] = true
			if td.Server != tools.ToolServerSchedule {
				t.Fatalf("expected server=%q for %s, got %q", tools.ToolServerSchedule, td.QualifiedName, td.Server)
			}
		}
	}
	for name, seen := range expected {
		if !seen {
			t.Fatalf("expected %s in BuiltinToolProvider, got %+v", name, toolDefs)
		}
	}

	// 1. schedule__create rejects expires_at <= at.
	_, badExpErr := tp.CallTool(ctx, tools.ToolNameScheduleCreate, `{"at":"+30m","expires_at":"+10m","prompt":"Should reject"}`)
	if !errors.Is(badExpErr, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid when expires_at <= at, got %v", badExpErr)
	}

	// 2. schedule__create succeeds with valid at, expires_at, and post_check_delay_sec.
	agentCtx := sdk.WithAgentName(ctx, "ops")
	createRes, err := tp.CallTool(agentCtx, tools.ToolNameScheduleCreate, `{
		"at": "+15m",
		"expires_at": "+1h",
		"prompt": "Check release health",
		"post_check_delay_sec": 120,
		"channel": "dingtalk",
		"thread_id": "cid_ops"
	}`)
	if err != nil {
		t.Fatalf("schedule__create failed: %v", err)
	}
	var createOut struct {
		Action store.ScheduledAction `json:"action"`
	}
	if err := json.Unmarshal([]byte(createRes.Content), &createOut); err != nil {
		t.Fatalf("unmarshal schedule__create output: %v", err)
	}
	if !strings.HasPrefix(createOut.Action.ID, "SCH-") || createOut.Action.Status != store.ScheduledActionStatusPending || createOut.Action.ExpiresAt == "" {
		t.Fatalf("unexpected created scheduled action: %+v", createOut.Action)
	}

	// 3. schedule__list returns created pending action.
	listRes, err := tp.CallTool(ctx, tools.ToolNameScheduleList, `{"status":"pending","limit":10}`)
	if err != nil {
		t.Fatalf("schedule__list failed: %v", err)
	}
	var listOut struct {
		Count int                     `json:"count"`
		Items []store.ScheduledAction `json:"items"`
	}
	if err := json.Unmarshal([]byte(listRes.Content), &listOut); err != nil {
		t.Fatal(err)
	}
	if listOut.Count != 1 || listOut.Items[0].ID != createOut.Action.ID {
		t.Fatalf("unexpected schedule__list output: %+v", listOut)
	}

	// 4. schedule__get fetches action by ID.
	getRes, err := tp.CallTool(ctx, tools.ToolNameScheduleGet, `{"id":"`+createOut.Action.ID+`"}`)
	if err != nil || !strings.Contains(getRes.Content, createOut.Action.ID) {
		t.Fatalf("schedule__get failed: res=%+v err=%v", getRes, err)
	}

	// 5. schedule__cancel transitions pending action to cancelled.
	cancelRes, err := tp.CallTool(agentCtx, tools.ToolNameScheduleCancel, `{"id":"`+createOut.Action.ID+`"}`)
	if err != nil {
		t.Fatalf("schedule__cancel failed: %v", err)
	}
	var cancelOut struct {
		Action store.ScheduledAction `json:"action"`
	}
	if err := json.Unmarshal([]byte(cancelRes.Content), &cancelOut); err != nil {
		t.Fatal(err)
	}
	if cancelOut.Action.Status != store.ScheduledActionStatusCancelled {
		t.Fatalf("expected cancelled status, got %+v", cancelOut.Action)
	}

	// Cancelling again fails cleanly.
	if _, err := tp.CallTool(agentCtx, tools.ToolNameScheduleCancel, `{"id":"`+createOut.Action.ID+`"}`); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid on duplicate cancel, got %v", err)
	}
}
