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

	// 3. /healthz 60s cached probe + HTTP p50/p95 latency metrics in /metrics and /api/overview!
	hzReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/healthz", nil)
	hzRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(hzRec, hzReq)
	if hzRec.Code != http.StatusOK || !strings.Contains(hzRec.Body.String(), `"ok"`) {
		t.Fatalf("expected 200 ok from /healthz, got %d body=%s", hzRec.Code, hzRec.Body.String())
	}

	// Close underlying store: within 60s TTL, cached /healthz probe still returns 200; after TTL expiry, returns 503 degraded with zero PII!
	_ = st.Close()
	hzCachedRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(hzCachedRec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/healthz", nil))
	if hzCachedRec.Code != http.StatusOK {
		t.Fatalf("expected cached 200 within 60s TTL, got %d", hzCachedRec.Code)
	}
	srv.expireHealthCacheForTest()
	hzDegRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(hzDegRec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/healthz", nil))
	if hzDegRec.Code != http.StatusServiceUnavailable || !strings.Contains(hzDegRec.Body.String(), `"degraded"`) {
		t.Fatalf("expected 503 degraded after TTL expiry when store closed, got %d body=%s", hzDegRec.Code, hzDegRec.Body.String())
	}

	// Re-open fresh server to verify latency p50/p95 in /api/overview and /metrics.
	srv2, _, _, _ := setupTestServer(t, "127.0.0.1:0", "XTWIN_TEST_WEB_TOKEN")
	tok2 := ReadWorkspaceAuthToken(srv2.opts.Config)
	srv2.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://127.0.0.1/healthz", nil))

	ovReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/overview", nil)
	ovReq.Header.Set("Authorization", "Bearer "+tok2)
	ovRec := httptest.NewRecorder()
	srv2.Handler().ServeHTTP(ovRec, ovReq)
	if ovRec.Code != http.StatusOK ||
		!strings.Contains(ovRec.Body.String(), `"http_request_duration_p50_ms"`) ||
		!strings.Contains(ovRec.Body.String(), `"http_request_duration_p95_ms"`) {
		t.Fatalf("expected latency p50/p95 in /api/overview, got %d body=%s", ovRec.Code, ovRec.Body.String())
	}

	metReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/metrics", nil)
	metReq.Header.Set("Authorization", "Bearer "+tok2)
	metRec := httptest.NewRecorder()
	srv2.Handler().ServeHTTP(metRec, metReq)
	if metRec.Code != http.StatusOK ||
		!strings.Contains(metRec.Body.String(), "http_request_duration_p50_ms") ||
		!strings.Contains(metRec.Body.String(), "http_request_duration_p95_ms") {
		t.Fatalf("expected latency p50/p95 in /metrics, got %d body=%s", metRec.Code, metRec.Body.String())
	}

	// 4. Client-aborted /healthz request must NOT poison the 60s health cache for subsequent callers!
	srv2.expireHealthCacheForTest()
	abortCtx, abortCancel := context.WithCancel(context.Background())
	abortCancel()
	abortReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/healthz", nil).WithContext(abortCtx)
	srv2.Handler().ServeHTTP(httptest.NewRecorder(), abortReq)

	followRec := httptest.NewRecorder()
	srv2.Handler().ServeHTTP(followRec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/healthz", nil))
	if followRec.Code != http.StatusOK || !strings.Contains(followRec.Body.String(), `"ok"`) {
		t.Fatalf("expected healthy 200 after client-aborted /healthz (no cache poisoning), got %d body=%s", followRec.Code, followRec.Body.String())
	}
}
