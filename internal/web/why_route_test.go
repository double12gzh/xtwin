package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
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

func TestWebAttentionInboxAndStrictCSPConsoleViews(t *testing.T) {
	srv, st, _, _ := setupTestServer(t, "127.0.0.1:0", "XTWIN_TEST_WEB_TOKEN")
	token := ReadWorkspaceAuthToken(srv.opts.Config)
	ctx := logger.WithRequestID(context.Background(), "req-web-inbox-1")

	// 1. Seed one pending approval with structured question/options, one uncertain effect,
	//    one pending deferred event, one blocked task, and one failed scheduled action.
	apr, err := st.CreateApproval(ctx, store.Approval{
		Kind:        store.ApprovalKindTaskDispatch,
		TargetAgent: "assistant",
		Subject:     "Approve canary rollout",
		PayloadJSON: `{"question":"Proceed with canary 10%?","options":["Yes 10%","Hold"],"prompt":"Deploy v1.2"}`,
		Channel:     "feishu",
		RequestID:   "req-web-inbox-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	eff, _, err := st.ReserveEffect(ctx, "forge.open_pr", "idem-inbox-1", `{}`, 3, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.EnqueueDeferredEvent(ctx, "feishu", "ev-inbox-1", `{"id":"ev-inbox-1","text":"/ask check"}`, "upstream timeout", time.Hour, 50); err != nil {
		t.Fatal(err)
	}
	blockedTask, err := st.CreateTask(ctx, "Awaiting DB migration lock", "assistant", "blocked", "feishu", "", "req-web-inbox-1")
	if err != nil {
		t.Fatal(err)
	}
	sa, err := st.CreateScheduledAction(ctx, store.ScheduledAction{
		TargetAgent: "assistant",
		Prompt:      "Follow up failed deploy",
		RunAt:       time.Now().UTC().Add(time.Minute).Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.MarkScheduledActionFailed(ctx, sa.ID); err != nil {
		t.Fatal(err)
	}

	// 2. Verify GET /api/v1/attention returns prioritized items with structured Attention metadata.
	attReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/v1/attention", nil)
	attReq.Header.Set("Authorization", "Bearer "+token)
	attRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(attRec, attReq)
	if attRec.Code != http.StatusOK {
		t.Fatalf("expected 200 from /api/v1/attention, got %d body=%s", attRec.Code, attRec.Body.String())
	}
	var attResp struct {
		OK     bool           `json:"ok"`
		Count  int            `json:"count"`
		Counts map[string]int `json:"counts"`
		Items  []struct {
			ID        string         `json:"id"`
			Category  string         `json:"category"`
			Priority  int            `json:"priority"`
			WhyRef    string         `json:"why_ref"`
			Attention *sdk.Attention `json:"attention"`
		} `json:"items"`
	}
	if err := json.Unmarshal(attRec.Body.Bytes(), &attResp); err != nil || !attResp.OK || attResp.Count != 5 {
		t.Fatalf("unexpected /api/v1/attention payload: %+v err=%v body=%s", attResp, err, attRec.Body.String())
	}
	if attResp.Items[0].ID != apr.ID || attResp.Items[0].Category != "approval" {
		t.Fatalf("expected approval first in attention inbox, got %+v", attResp.Items[0])
	}
	if attResp.Items[0].Attention == nil || attResp.Items[0].Attention.Question != "Proceed with canary 10%?" || len(attResp.Items[0].Attention.Options) != 2 {
		t.Fatalf("expected structured Attention on approval inbox item, got %+v", attResp.Items[0].Attention)
	}
	if attResp.Items[1].ID != eff.ID || attResp.Items[1].Category != "effect" {
		t.Fatalf("expected uncertain effect second in attention inbox, got %+v", attResp.Items[1])
	}
	if attResp.Counts["tasks"] != 1 || attResp.Counts["scheduled_failed"] != 1 || blockedTask.ID == "" {
		t.Fatalf("unexpected attention counts: %+v", attResp.Counts)
	}

	// 3. Verify strict CSP compliance on index.html (zero inline scripts/styles/event handlers) and new views.
	htmlRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(htmlRec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/", nil))
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("GET / failed: status=%d", htmlRec.Code)
	}
	html := htmlRec.Body.String()
	lowerHTML := strings.ToLower(html)
	if regexp.MustCompile(`\son[a-z]+\s*=`).MatchString(lowerHTML) {
		t.Fatalf("index.html must not contain inline on* event handlers under strict CSP")
	}
	if strings.Contains(lowerHTML, "<style") || regexp.MustCompile(`\sstyle\s*=`).MatchString(lowerHTML) {
		t.Fatalf("index.html must not contain inline styles under strict CSP")
	}
	scriptTags := regexp.MustCompile(`(?is)<script\b[^>]*>.*?</script>`).FindAllString(html, -1)
	if len(scriptTags) != 1 || !strings.Contains(scriptTags[0], `src="/app.js"`) {
		t.Fatalf("index.html must load only external /app.js with zero inline script code, got %v", scriptTags)
	}
	for _, want := range []string{
		`data-tab="inbox"`, `id="tab-inbox"`, `id="inbox-healthy-fold"`, `id="inbox-sse-fold"`,
		`data-tab="tasks"`, `id="tab-tasks"`,
		`data-tab="why"`, `id="tab-why"`,
		`data-tab="route"`, `id="tab-route"`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("index.html missing %q", want)
		}
	}

	// 4. Verify app.js wires all surfaced backend APIs.
	jsRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(jsRec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/app.js", nil))
	if jsRec.Code != http.StatusOK {
		t.Fatalf("GET /app.js failed: status=%d", jsRec.Code)
	}
	js := jsRec.Body.String()
	for _, want := range []string{
		"/api/v1/attention",
		"/api/v1/why/",
		"/api/v1/tasks",
		"/api/v1/scheduled-actions",
		"/api/v1/route/dry-run",
		"/api/v1/events/stream",
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("app.js missing endpoint wiring %q", want)
		}
	}
}
