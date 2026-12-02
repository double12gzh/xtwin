package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
)

func TestWebWhyEndpointAndRouteDryRunSandbox(t *testing.T) {
	srv, st, _, _ := setupTestServer(t, "127.0.0.1:0", "XTWIN_TEST_WEB_TOKEN")
	token := ReadWorkspaceAuthToken(srv.opts.Config)

	ctx := logger.WithRequestID(context.Background(), "req-web-why-42")
	task, err := st.CreateTask(ctx, "Check order-api queue depth", "assistant", store.TaskStatusOpen, "feishu", "", "req-web-why-42")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordAudit(ctx, store.AuditEntry{
		Actor:   "ops-user",
		Action:  "task.create",
		Target:  task.ID,
		Status:  "ok",
		Summary: "created queue depth task",
	}); err != nil {
		t.Fatal(err)
	}

	// 1. GET /api/v1/why/{ref} returns 200 with timeline & correlated task; unknown ref returns 404.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/v1/why/"+task.ID, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"req-web-why-42"`) || !strings.Contains(rec.Body.String(), `"timeline"`) {
		t.Fatalf("expected 200 causal trace for %s, got %d body=%s", task.ID, rec.Code, rec.Body.String())
	}

	reqMissing := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/v1/why/T-99999", nil)
	reqMissing.Header.Set("Authorization", "Bearer "+token)
	recMissing := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recMissing, reqMissing)
	if recMissing.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown ref, got %d body=%s", recMissing.Code, recMissing.Body.String())
	}

	// 2. POST /api/v1/route/dry-run evaluates route & admission without mutating tasks or audit_logs!
	auditsBefore, _ := st.ListAudits(context.Background(), 50)
	dryBody := bytes.NewBufferString(`{"channel":"feishu","chat_type":"group","actor_id":"u-test","text":"/ask summarize order-api status"}`)
	dryReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/v1/route/dry-run", dryBody)
	dryReq.Header.Set("Authorization", "Bearer "+token)
	dryReq.Header.Set("Content-Type", "application/json")
	dryRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(dryRec, dryReq)
	if dryRec.Code != http.StatusOK {
		t.Fatalf("expected 200 from /api/v1/route/dry-run, got %d body=%s", dryRec.Code, dryRec.Body.String())
	}
	var dryPayload struct {
		Allowed      bool   `json:"allowed"`
		Decision     string `json:"decision"`
		TargetAgent  string `json:"target_agent"`
		MatchedLayer string `json:"matched_layer"`
		LatencyUS    int64  `json:"latency_us"`
	}
	if err := json.Unmarshal(dryRec.Body.Bytes(), &dryPayload); err != nil || !dryPayload.Allowed || dryPayload.TargetAgent != "assistant" {
		t.Fatalf("unexpected dry-run payload: %+v body=%s err=%v", dryPayload, dryRec.Body.String(), err)
	}
	auditsAfter, _ := st.ListAudits(context.Background(), 50)
	if len(auditsAfter) != len(auditsBefore) {
		t.Fatalf("expected zero audit mutations from route dry-run, before=%d after=%d", len(auditsBefore), len(auditsAfter))
	}
}
