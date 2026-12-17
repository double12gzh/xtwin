package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestWebApprovalRulesLifecycleAndRiskGuard(t *testing.T) {
	ctx := context.Background()
	t.Setenv("TEST_WEB_ALLOW_TOKEN", "tok-allow-123")
	srv, st, eng, _ := setupTestServer(t, "127.0.0.1:0", "TEST_WEB_ALLOW_TOKEN")

	authHeader := "Bearer tok-allow-123"

	// 1. Create a low-risk approval and approve with allow_similar: true.
	lowApr, err := eng.RequestApproval(ctx, store.ApprovalKindTaskDispatch, "assistant", "Check service status", kernel.ApprovalPayload{
		Prompt: "check service health",
	}, "web", "th-1")
	if err != nil {
		t.Fatalf("RequestApproval(low) failed: %v", err)
	}

	reqDecide := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/approvals/"+lowApr.ID+"/decide",
		bytes.NewBufferString(`{"action":"approve","allow_similar":true}`))
	reqDecide.Header.Set("Authorization", authHeader)
	reqDecide.Header.Set("Content-Type", "application/json")
	recDecide := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recDecide, reqDecide)
	if recDecide.Code != http.StatusOK {
		t.Fatalf("expected 200 for low-risk approve+allow_similar, got %d body=%s", recDecide.Code, recDecide.Body.String())
	}

	// 2. GET /api/v1/approval-rules returns the created active rule.
	reqList := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/v1/approval-rules", nil)
	reqList.Header.Set("Authorization", authHeader)
	recList := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recList, reqList)
	if recList.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/approval-rules failed: %d body=%s", recList.Code, recList.Body.String())
	}
	var listResp struct {
		OK    bool                      `json:"ok"`
		Count int                       `json:"count"`
		Items []store.ApprovalAllowRule `json:"items"`
	}
	if err := json.Unmarshal(recList.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list response failed: %v", err)
	}
	if !listResp.OK || listResp.Count != 1 || len(listResp.Items) != 1 {
		t.Fatalf("expected 1 active rule, got %+v body=%s", listResp, recList.Body.String())
	}
	ruleID := listResp.Items[0].ID
	if listResp.Items[0].SourceApprovalID != lowApr.ID || listResp.Items[0].MaxRisk != sdk.ApprovalRiskLow {
		t.Fatalf("unexpected rule payload: %+v", listResp.Items[0])
	}

	// 3. High-risk deploy approval MUST reject allow_similar: true with 409 and leave approval pending.
	highApr, err := eng.RequestApproval(ctx, store.ApprovalKindTaskDispatch, "assistant", "Deploy service to production", kernel.ApprovalPayload{
		Prompt:   "deploy production release",
		Metadata: map[string]string{sdk.MetaKeyRiskLevel: sdk.ApprovalRiskHigh},
	}, "web", "th-2")
	if err != nil {
		t.Fatalf("RequestApproval(high) failed: %v", err)
	}
	reqHigh := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/approvals/"+highApr.ID+"/decide",
		bytes.NewBufferString(`{"action":"approve","allow_similar":true}`))
	reqHigh.Header.Set("Authorization", authHeader)
	reqHigh.Header.Set("Content-Type", "application/json")
	recHigh := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recHigh, reqHigh)
	if recHigh.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for high-risk allow_similar, got %d body=%s", recHigh.Code, recHigh.Body.String())
	}
	highGot, _ := st.GetApproval(ctx, highApr.ID)
	if highGot.Status != store.ApprovalPending {
		t.Fatalf("high-risk approval must remain pending after rejected allow_similar, got %+v", highGot)
	}

	// 4. Draft reply broadcast MUST reject allow_similar: true.
	draftApr, err := eng.RequestApproval(ctx, store.ApprovalKindDraftReply, "assistant", "Group broadcast", kernel.ApprovalPayload{
		DraftReply: "Hello everyone",
	}, "web", "th-3")
	if err != nil {
		t.Fatalf("RequestApproval(draft) failed: %v", err)
	}
	reqDraft := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/approvals/"+draftApr.ID+"/decide",
		bytes.NewBufferString(`{"action":"send_draft_reply","allow_similar":true}`))
	reqDraft.Header.Set("Authorization", authHeader)
	reqDraft.Header.Set("Content-Type", "application/json")
	recDraft := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recDraft, reqDraft)
	if recDraft.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for draft_reply allow_similar, got %d body=%s", recDraft.Code, recDraft.Body.String())
	}

	// 5. DELETE /api/v1/approval-rules/{id} revokes the rule and writes an audit_logs entry.
	reqDel := httptest.NewRequest(http.MethodDelete, "http://127.0.0.1/api/v1/approval-rules/"+ruleID, nil)
	reqDel.Header.Set("Authorization", authHeader)
	recDel := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recDel, reqDel)
	if recDel.Code != http.StatusOK {
		t.Fatalf("DELETE /api/v1/approval-rules/%s failed: %d body=%s", ruleID, recDel.Code, recDel.Body.String())
	}

	// Active list is now empty, and revoke audit log was recorded.
	reqList2 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/v1/approval-rules", nil)
	reqList2.Header.Set("Authorization", authHeader)
	recList2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recList2, reqList2)
	var listResp2 struct {
		Count int `json:"count"`
	}
	_ = json.Unmarshal(recList2.Body.Bytes(), &listResp2)
	if listResp2.Count != 0 {
		t.Fatalf("expected 0 active rules after revoke, got %d body=%s", listResp2.Count, recList2.Body.String())
	}
	audits, _ := st.QueryAudits(ctx, store.AuditFilter{Action: "approval.allow_rule_revoke", Target: ruleID, Limit: 5})
	if len(audits) != 1 {
		t.Fatalf("expected approval.allow_rule_revoke audit log for %s, got %+v", ruleID, audits)
	}

	// 6. Deleting an unknown rule returns 404.
	reqMissing := httptest.NewRequest(http.MethodDelete, "http://127.0.0.1/api/v1/approval-rules/ALR-missing", nil)
	reqMissing.Header.Set("Authorization", authHeader)
	recMissing := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recMissing, reqMissing)
	if recMissing.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown rule id, got %d body=%s", recMissing.Code, recMissing.Body.String())
	}
}

func TestWebApprovalsUICollapsibleRulesSectionCSP(t *testing.T) {
	t.Setenv("TEST_WEB_UI_TOKEN", "tok-ui-123")
	srv, _, _, _ := setupTestServer(t, "127.0.0.1:0", "TEST_WEB_UI_TOKEN")

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / failed: %d", rec.Code)
	}
	html := rec.Body.String()
	if !strings.Contains(html, `id="approvals-rules-fold"`) || !strings.Contains(html, `data-i18n="approval_rules_title"`) {
		t.Fatalf("expected collapsible Auto-Allow Rules section in index.html")
	}
	if strings.Contains(html, "onclick=") {
		t.Fatalf("index.html must remain strictly CSP-clean with zero inline onclick handlers")
	}
}
