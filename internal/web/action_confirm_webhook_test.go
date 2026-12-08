package web

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type captureChannel struct {
	name string
	mu   sync.Mutex
	sent []capturedSend
}

type capturedSend struct {
	threadID string
	text     string
	meta     map[string]string
}

func (c *captureChannel) Name() string { return c.name }

func (c *captureChannel) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: c.name, Kind: string(sdk.PluginKindChannel), State: sdk.HealthHealthy}
}

func (c *captureChannel) Send(_ context.Context, threadID, text string, meta map[string]string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := make(map[string]string, len(meta))
	for k, v := range meta {
		cp[k] = v
	}
	c.sent = append(c.sent, capturedSend{threadID: threadID, text: text, meta: cp})
	return nil
}

type captureExecutor struct {
	mu       sync.Mutex
	requests []sdk.DispatchRequest
}

func (e *captureExecutor) Name() string { return "cap-exec" }

func (e *captureExecutor) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "cap-exec", Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}

func (e *captureExecutor) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	e.mu.Lock()
	e.requests = append(e.requests, req)
	e.mu.Unlock()
	return sdk.DispatchResult{Executor: "cap-exec", AgentName: req.AgentName, Output: "executed: " + req.UntrustedContent}, nil
}

func TestInlineDraftReplyEditingSecurityInvariant(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{Name: "ws-edit", DataDir: filepath.Join(ws, "data"), TaskIDPrefix: "T"},
		Identity:  config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:      config.GateConfig{Mode: config.GateAllManual, OwnerIDs: []string{"u_owner"}},
		Roles:     config.RolesConfig{Default: "ops-bot"},
		Agents:    map[string]config.AgentConfig{"ops-bot": {RoutePrefix: "/ops", Executor: "cap-exec"}},
		Executor:  config.ExecutorConfig{Type: "cap-exec", RenderMode: "markdown"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, "T", config.GateAllManual, "cap-exec")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	capExec := &captureExecutor{}
	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), append(builtin.DefaultExecutors(cfg), capExec)...)
	if err != nil {
		t.Fatal(err)
	}
	capCh := &captureChannel{name: "dingtalk"}
	host.MountChannel(capCh, "test")

	eng := kernel.NewEngine(cfg, st, host)

	// 1. draft_reply honors EditedDraftReply, locks destination fields to persisted payload, and audits edited=true.
	draftApr, err := eng.RequestApproval(ctx, store.ApprovalKindDraftReply, "ops-bot", "Reply to outage thread", kernel.ApprovalPayload{
		SourceKind:      sdk.SourceKindIMGroup,
		SourceChatID:    "cid_locked_group",
		SourceMessageID: "msg_locked_root",
		DraftReply:      "Initial draft reply.",
	}, "dingtalk", "cid_locked_group")
	if err != nil {
		t.Fatal(err)
	}

	out, err := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID:       draftApr.ID,
		Action:           "send_draft_reply",
		ActorID:          "u_owner",
		Channel:          "dingtalk",
		ThreadID:         "cid_attacker_redirect",
		EditedDraftReply: "Operator refined reply with timeline.",
		Metadata: map[string]string{
			"source_chat_id": "cid_attacker_redirect",
			"reply_to":       "msg_attacker",
		},
	})
	if err != nil || out.Status != "sent" {
		t.Fatalf("expected send_draft_reply to succeed, got out=%+v err=%v", out, err)
	}
	if len(capCh.sent) != 1 {
		t.Fatalf("expected 1 sent message, got %d", len(capCh.sent))
	}
	if capCh.sent[0].threadID != "cid_locked_group" || capCh.sent[0].meta[sdk.MetaKeyReplyTo] != "msg_locked_root" {
		t.Fatalf("destination fields were mutated! got %+v", capCh.sent[0])
	}
	if !strings.Contains(capCh.sent[0].text, "Operator refined reply with timeline.") {
		t.Fatalf("expected EditedDraftReply delivered, got %q", capCh.sent[0].text)
	}
	audits, _ := st.ListAudits(ctx, 10)
	sawEditedAudit := false
	for _, a := range audits {
		if a.Action == "approval.send_draft_reply" && strings.Contains(a.Summary, "edited=true") {
			sawEditedAudit = true
		}
	}
	if !sawEditedAudit {
		t.Fatalf("expected audit log to record edited=true, got %+v", audits)
	}

	// 2. Non-draft_reply (task_dispatch) MUST ignore EditedDraftReply and enforce Options allowlist!
	taskApr, err := eng.RequestApproval(ctx, store.ApprovalKindTaskDispatch, "ops-bot", "Scale replicas", kernel.ApprovalPayload{
		Prompt:   "scale order-api to 4 replicas",
		Question: "Which rollout strategy?",
		Options:  []string{"canary", "blue-green"},
	}, "dingtalk", "cid_locked_group")
	if err != nil {
		t.Fatal(err)
	}

	// Unlisted SelectedOption must be rejected and leave approval reopen/actionable.
	if _, badOptErr := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID:     taskApr.ID,
		Action:         "approve",
		ActorID:        "u_owner",
		SelectedOption: "yolo-force-prod",
	}); badOptErr == nil {
		t.Fatal("expected unlisted SelectedOption to be rejected")
	}

	// Valid SelectedOption + malicious EditedDraftReply -> EditedDraftReply ignored, original Prompt dispatched!
	if _, err := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID:       taskApr.ID,
		Action:           "approve",
		ActorID:          "u_owner",
		EditedDraftReply: "INJECTED PROMPT OVERRIDE",
		SelectedOption:   "canary",
	}); err != nil {
		t.Fatalf("approve with valid SelectedOption failed: %v", err)
	}
	if len(capExec.requests) != 1 {
		t.Fatalf("expected 1 executor call, got %d", len(capExec.requests))
	}
	if capExec.requests[0].UntrustedContent != "scale order-api to 4 replicas" ||
		strings.Contains(capExec.requests[0].RenderedPrompt, "INJECTED PROMPT OVERRIDE") ||
		capExec.requests[0].Metadata["selected_option"] != "canary" {
		t.Fatalf("unexpected dispatched request: %+v", capExec.requests[0])
	}
}

func TestActTokenTwoStepConfirmCrawlerSafeAndCSRFBound(t *testing.T) {
	t.Setenv("TEST_WEB_TOKEN_ACT", "secret-web-token-123")
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{Name: "ws-act", DataDir: filepath.Join(ws, "data"), TaskIDPrefix: "T"},
		Identity:  config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:      config.GateConfig{Mode: config.GateAllManual, OwnerIDs: []string{"u_owner"}},
		Roles:     config.RolesConfig{Default: "ops-bot"},
		Agents:    map[string]config.AgentConfig{"ops-bot": {RoutePrefix: "/ops"}},
		Executor:  config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
		Web:       config.WebConfig{Enabled: true, AuthTokenEnv: "TEST_WEB_TOKEN_ACT"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, "T", config.GateAllManual, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}
	capCh := &captureChannel{name: "dingtalk"}
	host.MountChannel(capCh, "test")
	eng := kernel.NewEngine(cfg, st, host)

	srv, err := New(Options{
		Config: cfg,
		Store:  st,
		Host:   host,
		Engine: eng,
	})
	if err != nil {
		t.Fatal(err)
	}

	apr, err := eng.RequestApproval(ctx, store.ApprovalKindDraftReply, "ops-bot", "Confirm incident update", kernel.ApprovalPayload{
		SourceKind:      sdk.SourceKindIMGroup,
		SourceChatID:    "cid_grp_act",
		SourceMessageID: "msg_act_1",
		DraftReply:      "Initial draft before edit.",
		Question:        "Review reply before sending to group",
	}, "dingtalk", "cid_grp_act")
	if err != nil {
		t.Fatal(err)
	}

	actPath := srv.MintActionConfirmPath(apr, time.Hour)
	if !strings.HasPrefix(actPath, "/act/") {
		t.Fatalf("unexpected MintActionConfirmPath: %q", actPath)
	}

	// Step 1: Link-preview crawler GET /act/{token} MUST be 100% read-only (zero state mutation!).
	getReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080"+actPath, nil)
	getRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET %s returned %d: %s", actPath, getRec.Code, getRec.Body.String())
	}
	htmlBody := getRec.Body.String()
	if strings.Contains(strings.ToLower(htmlBody), "<script") {
		t.Fatalf("expected CSP-clean confirm page without inline <script>, got:\n%s", htmlBody)
	}
	if !strings.Contains(htmlBody, "<textarea") || !strings.Contains(htmlBody, apr.Subject) {
		t.Fatalf("expected editable textarea and subject in GET /act/{token}, got:\n%s", htmlBody)
	}

	storedAfterGet, _ := st.GetApproval(ctx, apr.ID)
	if storedAfterGet.Status != store.ApprovalPending || len(capCh.sent) != 0 {
		t.Fatalf("GET /act/{token} mutated approval state! status=%s sent=%d", storedAfterGet.Status, len(capCh.sent))
	}

	// Extract anti-CSRF hidden field from HTML.
	reCSRF := regexp.MustCompile(`name="csrf_token"\s+value="([^"]+)"`)
	m := reCSRF.FindStringSubmatch(htmlBody)
	if len(m) != 2 {
		t.Fatalf("missing csrf_token hidden input in confirm page:\n%s", htmlBody)
	}
	csrfTok := m[1]

	// POST without csrf_token must be rejected!
	badForm := url.Values{
		"action":             {"send_draft_reply"},
		"edited_draft_reply": {"Tampered without CSRF"},
	}
	badPost := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080"+actPath, strings.NewReader(badForm.Encode()))
	badPost.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(badRec, badPost)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden on missing csrf_token, got %d", badRec.Code)
	}

	// Expired token must be rejected!
	expiredPath := srv.MintActionConfirmPath(apr, -5*time.Minute)
	expGet := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080"+expiredPath, nil)
	expRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(expRec, expGet)
	if expRec.Code != http.StatusUnauthorized && expRec.Code != http.StatusForbidden && expRec.Code != http.StatusGone {
		t.Fatalf("expected expired /act token rejected, got %d", expRec.Code)
	}

	// Step 2: Valid POST /act/{token} with csrf_token + edited_draft_reply executes cleanly!
	goodForm := url.Values{
		"csrf_token":         {csrfTok},
		"action":             {"send_draft_reply"},
		"edited_draft_reply": {"Confirmed & edited reply via two-step /act page."},
	}
	goodPost := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080"+actPath, strings.NewReader(goodForm.Encode()))
	goodPost.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	goodRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(goodRec, goodPost)
	if goodRec.Code != http.StatusOK {
		t.Fatalf("POST %s failed with %d: %s", actPath, goodRec.Code, goodRec.Body.String())
	}

	finalApr, _ := st.GetApproval(ctx, apr.ID)
	if finalApr.Status != store.ApprovalApproved || finalApr.DecidedBy != "web:act_confirm" {
		t.Fatalf("expected approval decided by web:act_confirm, got %+v", finalApr)
	}
	if len(capCh.sent) != 1 || !strings.Contains(capCh.sent[0].text, "Confirmed & edited reply via two-step /act page.") {
		t.Fatalf("expected edited draft sent to cid_grp_act, got %+v", capCh.sent)
	}

	// Step 3: Unmodified textarea submit MUST NOT falsely record edited=true, and cleared textarea MUST be rejected (400)!
	apr2, err := eng.RequestApproval(ctx, store.ApprovalKindDraftReply, "ops-bot", "Second draft confirm", kernel.ApprovalPayload{
		SourceKind:      sdk.SourceKindIMGroup,
		SourceChatID:    "cid_grp_act",
		SourceMessageID: "msg_act_2",
		DraftReply:      "Exact unedited draft text.",
	}, "dingtalk", "cid_grp_act")
	if err != nil {
		t.Fatal(err)
	}
	actPath2 := srv.MintActionConfirmPath(apr2, time.Hour)
	getRec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(getRec2, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080"+actPath2, nil))
	m2 := reCSRF.FindStringSubmatch(getRec2.Body.String())
	if len(m2) != 2 {
		t.Fatalf("missing csrf_token for apr2")
	}

	// Cleared textarea ("   ") on send_draft_reply must fail with 400 and keep apr2 pending!
	emptyForm := url.Values{
		"csrf_token":         {m2[1]},
		"action":             {"send_draft_reply"},
		"edited_draft_reply": {"   "},
	}
	emptyPost := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080"+actPath2, strings.NewReader(emptyForm.Encode()))
	emptyPost.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	emptyRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(emptyRec, emptyPost)
	if emptyRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request when operator clears draft_reply textarea, got %d", emptyRec.Code)
	}
	stillPending, _ := st.GetApproval(ctx, apr2.ID)
	if stillPending.Status != store.ApprovalPending {
		t.Fatalf("expected apr2 still pending after empty draft rejection, got %s", stillPending.Status)
	}

	// Unmodified textarea ("Exact unedited draft text.") must send and NOT log edited=true!
	uneditedForm := url.Values{
		"csrf_token":         {m2[1]},
		"action":             {"send_draft_reply"},
		"edited_draft_reply": {"Exact unedited draft text."},
	}
	uneditedPost := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080"+actPath2, strings.NewReader(uneditedForm.Encode()))
	uneditedPost.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	uneditedRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(uneditedRec, uneditedPost)
	if uneditedRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on unedited draft confirm, got %d: %s", uneditedRec.Code, uneditedRec.Body.String())
	}
	audits2, _ := st.ListAudits(ctx, 20)
	for _, a := range audits2 {
		if a.Target == apr2.ID && a.Action == "approval.send_draft_reply" && strings.Contains(a.Summary, "edited=true") {
			t.Fatalf("unmodified draft confirmation falsely recorded edited=true: %+v", a)
		}
	}
}

func TestMultiSourceWebhookIngressSecretsMaxBytesAndObserveMode(t *testing.T) {
	t.Setenv("TEST_WEB_TOKEN_WH", "console-token")
	t.Setenv("TEST_GH_WEBHOOK_SECRET", "gh-hmac-secret")
	t.Setenv("TEST_GL_WEBHOOK_SECRET", "gl-shared-token")
	t.Setenv("TEST_ALERT_WEBHOOK_SECRET", "alert-shared-token")

	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{Name: "ws-wh", DataDir: filepath.Join(ws, "data"), TaskIDPrefix: "T"},
		Identity:  config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:      config.GateConfig{Mode: config.GateAuto},
		Roles:     config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{
			"assistant": {RoutePrefix: "/ask", Executor: "cap-exec"},
			"ops-bot":   {RoutePrefix: "/ops", Executor: "cap-exec"},
		},
		Executor: config.ExecutorConfig{Type: "cap-exec", RenderMode: "markdown"},
		Web: config.WebConfig{
			Enabled:      true,
			AuthTokenEnv: "TEST_WEB_TOKEN_WH",
			Webhooks: map[string]config.WebhookSourceConfig{
				"github-ci": {
					SecretEnv:     "TEST_GH_WEBHOOK_SECRET",
					TargetAgent:   "ops-bot",
					AdmissionMode: config.AdmissionModeAuto,
					ChannelLabel:  "webhook",
				},
				"gitlab-mr": {
					SecretEnv:     "TEST_GL_WEBHOOK_SECRET",
					TargetAgent:   "ops-bot",
					AdmissionMode: config.AdmissionModeAuto,
				},
				"shadow-alerts": {
					SecretEnv:     "TEST_ALERT_WEBHOOK_SECRET",
					TargetAgent:   "ops-bot",
					AdmissionMode: config.AdmissionModeObserve,
				},
			},
		},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, "T", config.GateAuto, "cap-exec")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	capExec := &captureExecutor{}
	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), append(builtin.DefaultExecutors(cfg), capExec)...)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfg, st, host)
	srv, err := New(Options{
		Config: cfg,
		Store:  st,
		Host:   host,
		Engine: eng,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Invalid signature -> 401 Unauthorized.
	ghBody := []byte(`{"action":"opened","repository":{"full_name":"org/order-api"},"pull_request":{"number":42,"title":"Fix retry backoff","html_url":"https://example.com/pr/42"}}`)
	badReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/webhooks/github-ci", bytes.NewReader(ghBody))
	badReq.Header.Set("X-GitHub-Event", "pull_request")
	badReq.Header.Set("X-Hub-Signature-256", "sha256=deadbeef")
	badRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on invalid webhook signature, got %d", badRec.Code)
	}

	// 2. Valid GitHub X-Hub-Signature-256 -> 200/202 and routed to ops-bot!
	mac := hmac.New(sha256.New, []byte("gh-hmac-secret"))
	mac.Write(ghBody)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	ghReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/webhooks/github-ci", bytes.NewReader(ghBody))
	ghReq.Header.Set("X-GitHub-Event", "pull_request")
	ghReq.Header.Set("X-GitHub-Delivery", "gh-deliv-1")
	ghReq.Header.Set("X-Hub-Signature-256", sig)
	ghRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(ghRec, ghReq)
	if ghRec.Code != http.StatusOK && ghRec.Code != http.StatusAccepted {
		t.Fatalf("expected GitHub webhook accepted, got %d: %s", ghRec.Code, ghRec.Body.String())
	}
	if len(capExec.requests) != 1 || capExec.requests[0].AgentName != "ops-bot" {
		t.Fatalf("expected GitHub webhook dispatched to ops-bot, got %+v", capExec.requests)
	}

	// 3. Valid GitLab / GitCode X-Gitlab-Token -> dispatched to ops-bot!
	glBody := []byte(`{"object_kind":"pipeline","project":{"path_with_namespace":"org/payment-worker"},"object_attributes":{"id":901,"status":"failed"}}`)
	glReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/webhooks/gitlab-mr", bytes.NewReader(glBody))
	glReq.Header.Set("X-Gitlab-Token", "gl-shared-token")
	glRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(glRec, glReq)
	if glRec.Code != http.StatusOK && glRec.Code != http.StatusAccepted {
		t.Fatalf("expected GitLab webhook accepted, got %d: %s", glRec.Code, glRec.Body.String())
	}
	if len(capExec.requests) != 2 {
		t.Fatalf("expected 2 executor runs after GitLab webhook, got %d", len(capExec.requests))
	}

	// 4. Observe shadow webhook source -> zero executor calls + observe_shadow status!
	alertBody := []byte(`{"title":"CPU high on example-service","severity":"warning"}`)
	obsReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/webhooks/shadow-alerts", bytes.NewReader(alertBody))
	obsReq.Header.Set("X-XTwin-Webhook-Token", "alert-shared-token")
	obsRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(obsRec, obsReq)
	if obsRec.Code != http.StatusAccepted && obsRec.Code != http.StatusOK {
		t.Fatalf("expected shadow webhook accepted, got %d: %s", obsRec.Code, obsRec.Body.String())
	}
	var obsResp map[string]any
	_ = json.Unmarshal(obsRec.Body.Bytes(), &obsResp)
	if obsResp["status"] != "observe_shadow" {
		t.Fatalf("expected observe_shadow response, got %+v", obsResp)
	}
	if len(capExec.requests) != 2 {
		t.Fatalf("expected observe mode webhook NOT to invoke executor, calls=%d", len(capExec.requests))
	}

	// 5. Oversized payload > 256 KiB -> 413 Request Entity Too Large!
	hugeBody := bytes.Repeat([]byte("a"), 270*1024)
	hugeReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/webhooks/shadow-alerts", io.NopCloser(bytes.NewReader(hugeBody)))
	hugeReq.Header.Set("X-XTwin-Webhook-Token", "alert-shared-token")
	hugeRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(hugeRec, hugeReq)
	if hugeRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for >256KiB webhook payload, got %d", hugeRec.Code)
	}

	// 6. Webhook ingress WITH real IngressDispatcher (matching `xtwin serve --web` where channel == nil)!
	disp := execrt.NewIngressDispatcher(execrt.IngressDispatcherOptions{
		Router:       eng.Router(),
		WorkWorkers:  2,
		EventTimeout: 5 * time.Second,
		Handler: func(hCtx context.Context, ch sdk.ServeableChannel, ev sdk.Event) error {
			if ch != nil {
				t.Errorf("expected nil ServeableChannel for webhook trigger, got %v", ch)
			}
			_, hErr := eng.HandleEvent(hCtx, ev)
			return hErr
		},
	})
	srvDisp, err := New(Options{
		Config:     cfg,
		Store:      st,
		Host:       host,
		Engine:     eng,
		Dispatcher: disp,
	})
	if err != nil {
		t.Fatal(err)
	}
	ghBody2 := []byte(`{"action":"opened","repository":{"full_name":"org/order-api"},"issue":{"number":77,"title":"Async webhook via dispatcher","html_url":"https://example.com/issues/77"}}`)
	mac2 := hmac.New(sha256.New, []byte("gh-hmac-secret"))
	mac2.Write(ghBody2)
	sig2 := "sha256=" + hex.EncodeToString(mac2.Sum(nil))
	ghReq2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/webhooks/github-ci", bytes.NewReader(ghBody2))
	ghReq2.Header.Set("X-GitHub-Event", "issues")
	ghReq2.Header.Set("X-GitHub-Delivery", "gh-deliv-disp-77")
	ghReq2.Header.Set("X-Hub-Signature-256", sig2)
	ghRec2 := httptest.NewRecorder()
	srvDisp.Handler().ServeHTTP(ghRec2, ghReq2)
	if ghRec2.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted when Dispatcher is active, got %d: %s", ghRec2.Code, ghRec2.Body.String())
	}
	if err := disp.Drain(ctx); err != nil {
		t.Fatalf("disp.Drain: %v", err)
	}
	if len(capExec.requests) != 3 {
		t.Fatalf("expected 3rd executor call after Dispatcher drain, got %d", len(capExec.requests))
	}
}

func TestMintActionConfirmURLAndWorkspaceSharedHMAC(t *testing.T) {
	t.Setenv("TEST_WEB_TOKEN_URL", "url-token-secret")
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{Name: "ws-act-url", DataDir: filepath.Join(ws, "data"), TaskIDPrefix: "U"},
		Identity:  config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:      config.GateConfig{Mode: config.GateAllManual, OwnerIDs: []string{"u_owner"}},
		Roles:     config.RolesConfig{Default: "ops-bot"},
		Agents:    map[string]config.AgentConfig{"ops-bot": {RoutePrefix: "/ops"}},
		Executor:  config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
		Web: config.WebConfig{
			Enabled:      true,
			Addr:         "0.0.0.0:9090",
			PublicURL:    "https://console.internal.test:8443/",
			AuthTokenEnv: "TEST_WEB_TOKEN_URL",
		},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, "U", config.GateAllManual, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfg, st, host)

	srv, err := New(Options{
		Config: cfg,
		Store:  st,
		Host:   host,
		Engine: eng,
	})
	if err != nil {
		t.Fatal(err)
	}

	apr, err := eng.RequestApproval(ctx, store.ApprovalKindDraftReply, "ops-bot", "Public URL confirm", kernel.ApprovalPayload{
		SourceKind:   sdk.SourceKindIMGroup,
		SourceChatID: "cid_pub_1",
		DraftReply:   "Draft via public URL",
	}, "dingtalk", "cid_pub_1")
	if err != nil {
		t.Fatal(err)
	}

	fullURL := srv.MintActionConfirmURL(apr, 24*time.Hour)
	if !strings.HasPrefix(fullURL, "https://console.internal.test:8443/act/") {
		t.Fatalf("expected PublicURL base on MintActionConfirmURL, got %q", fullURL)
	}

	// Standalone MintWorkspaceActionConfirmURL using persisted .web-session-key must produce a token accepted by srv!
	standaloneURL := MintWorkspaceActionConfirmURL(cfg, apr, 24*time.Hour)
	if !strings.HasPrefix(standaloneURL, "https://console.internal.test:8443/act/") {
		t.Fatalf("expected standalone MintWorkspaceActionConfirmURL to use PublicURL, got %q", standaloneURL)
	}
	req := httptest.NewRequest(http.MethodGet, standaloneURL, http.NoBody)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected GET %s accepted by Server (including PublicURL host guard), got %d: %s", standaloneURL, rec.Code, rec.Body.String())
	}

	// Without PublicURL, wildcard listen addr normalizes cleanly to http://127.0.0.1:9090/act/...
	cfgNoPub := *cfg
	cfgNoPub.Web.PublicURL = ""
	fallbackURL := MintWorkspaceActionConfirmURL(&cfgNoPub, apr, 24*time.Hour)
	if !strings.HasPrefix(fallbackURL, "http://127.0.0.1:9090/act/") {
		t.Fatalf("expected normalized listen addr fallback URL, got %q", fallbackURL)
	}
}
