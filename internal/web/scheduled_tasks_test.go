package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
)

func TestWebAPIScheduledActionsListCancelAndTasks(t *testing.T) {
	t.Setenv("TEST_WEB_SCHED_TOKEN", "sched-web-secret")
	srv, st, _, _ := setupTestServer(t, "127.0.0.1:0", "TEST_WEB_SCHED_TOKEN")
	h := srv.Handler()
	ctx := context.Background()

	// Unauthenticated requests to new v1 endpoints must be rejected with 401.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/scheduled-actions"},
		{http.MethodPost, "/api/v1/scheduled-actions/SCH-1/cancel"},
		{http.MethodGet, "/api/v1/tasks"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(tc.method, "http://127.0.0.1"+tc.path, http.NoBody))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without token: expected 401, got %d", tc.method, tc.path, rec.Code)
		}
	}

	authReq := func(method, path string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, "http://127.0.0.1"+path, rdr)
		req.Header.Set("Authorization", "Bearer sched-web-secret")
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}

	now := time.Now().UTC().Truncate(time.Second)
	actPending, err := st.CreateScheduledAction(ctx, store.ScheduledAction{
		Kind:              "agent_dispatch",
		TargetAgent:       "assistant",
		Channel:           "web",
		ThreadID:          "thr-1",
		Prompt:            "Verify rollout status",
		RunAt:             now.Add(15 * time.Minute).Format(time.RFC3339),
		ExpiresAt:         now.Add(1 * time.Hour).Format(time.RFC3339),
		PostCheckDelaySec: 60,
		CreatedBy:         "ops",
	})
	if err != nil {
		t.Fatal(err)
	}
	actOther, err := st.CreateScheduledAction(ctx, store.ScheduledAction{
		Kind:        "agent_dispatch",
		TargetAgent: "assistant",
		Prompt:      "Already due",
		RunAt:       now.Add(-1 * time.Minute).Format(time.RFC3339),
		CreatedBy:   "ops",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClaimDueScheduledActions(ctx, now, 10); err != nil {
		t.Fatal(err)
	}

	// 1. GET /api/v1/scheduled-actions (all & filtered by status).
	rrAll := authReq(http.MethodGet, "/api/v1/scheduled-actions", nil)
	if rrAll.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/scheduled-actions failed: %d %s", rrAll.Code, rrAll.Body.String())
	}
	var listResp struct {
		OK        bool                    `json:"ok"`
		Code      int                     `json:"code"`
		RequestID string                  `json:"request_id"`
		Status    string                  `json:"status"`
		Count     int                     `json:"count"`
		Items     []store.ScheduledAction `json:"items"`
	}
	if err := json.Unmarshal(rrAll.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal scheduled-actions response: %v", err)
	}
	if !listResp.OK || listResp.Code != 0 || listResp.RequestID == "" || listResp.Count != 2 {
		t.Fatalf("unexpected scheduled-actions response: %+v", listResp)
	}

	rrPending := authReq(http.MethodGet, "/api/v1/scheduled-actions?status=pending&limit=10", nil)
	if rrPending.Code != http.StatusOK || !strings.Contains(rrPending.Body.String(), actPending.ID) || strings.Contains(rrPending.Body.String(), actOther.ID) {
		t.Fatalf("unexpected filtered scheduled-actions response: %d %s", rrPending.Code, rrPending.Body.String())
	}

	if rrBadStatus := authReq(http.MethodGet, "/api/v1/scheduled-actions?status=bogus", nil); rrBadStatus.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid status filter, got %d", rrBadStatus.Code)
	}

	// 2. POST /api/v1/scheduled-actions/{id}/cancel cancels pending action and rejects non-pending.
	rrCancel := authReq(http.MethodPost, "/api/v1/scheduled-actions/"+actPending.ID+"/cancel", map[string]any{"reason": "superseded"})
	if rrCancel.Code != http.StatusOK {
		t.Fatalf("POST cancel failed: %d %s", rrCancel.Code, rrCancel.Body.String())
	}
	var cancelResp struct {
		OK     bool                  `json:"ok"`
		Action store.ScheduledAction `json:"action"`
	}
	if err := json.Unmarshal(rrCancel.Body.Bytes(), &cancelResp); err != nil || !cancelResp.OK || cancelResp.Action.Status != store.ScheduledActionStatusCancelled {
		t.Fatalf("unexpected cancel response: %+v body=%s err=%v", cancelResp, rrCancel.Body.String(), err)
	}
	if rrCancelAgain := authReq(http.MethodPost, "/api/v1/scheduled-actions/"+actPending.ID+"/cancel", nil); rrCancelAgain.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 cancelling already-cancelled action, got %d %s", rrCancelAgain.Code, rrCancelAgain.Body.String())
	}

	// 3. GET /api/v1/tasks lists tasks and filters by status.
	tOpen, err := st.CreateTask(ctx, "Open task", "assistant", store.TaskStatusOpen, "web", "", "req-t1")
	if err != nil {
		t.Fatal(err)
	}
	tMerged, err := st.CreateTask(ctx, "Merged task", "assistant", store.TaskStatusMerged, "web", "", "req-t2")
	if err != nil {
		t.Fatal(err)
	}
	rrTasks := authReq(http.MethodGet, "/api/v1/tasks", nil)
	if rrTasks.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/tasks failed: %d %s", rrTasks.Code, rrTasks.Body.String())
	}
	var tasksResp struct {
		OK        bool         `json:"ok"`
		Code      int          `json:"code"`
		RequestID string       `json:"request_id"`
		Count     int          `json:"count"`
		Items     []store.Task `json:"items"`
	}
	if err := json.Unmarshal(rrTasks.Body.Bytes(), &tasksResp); err != nil {
		t.Fatal(err)
	}
	if !tasksResp.OK || tasksResp.Code != 0 || tasksResp.RequestID == "" || tasksResp.Count != 2 {
		t.Fatalf("unexpected tasks response: %+v", tasksResp)
	}

	rrTasksOpen := authReq(http.MethodGet, "/api/v1/tasks?status=open&limit=10", nil)
	if rrTasksOpen.Code != http.StatusOK || !strings.Contains(rrTasksOpen.Body.String(), tOpen.ID) || strings.Contains(rrTasksOpen.Body.String(), tMerged.ID) {
		t.Fatalf("unexpected filtered tasks response: %d %s", rrTasksOpen.Code, rrTasksOpen.Body.String())
	}
}
