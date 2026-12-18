package dingtalk

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestWebhookHMACSigningAndVerification(t *testing.T) {
	now := time.UnixMilli(1700000123456).UTC()
	secret := "SEC_test_signing_key_with_special+chars="
	baseURL := "https://webhook.example.test/robot/send?access_token=tok-123"

	signedURL, err := SignWebhookURL(baseURL, secret, now)
	if err != nil {
		t.Fatalf("SignWebhookURL failed: %v", err)
	}
	parsed, err := url.Parse(signedURL)
	if err != nil {
		t.Fatalf("parse signedURL failed: %v", err)
	}
	q := parsed.Query()
	if q.Get("access_token") != "tok-123" {
		t.Fatalf("expected existing access_token preserved, got %q", q.Get("access_token"))
	}
	if q.Get("timestamp") != "1700000123456" {
		t.Fatalf("unexpected timestamp param: %q", q.Get("timestamp"))
	}
	wantSign := ComputeWebhookSign("1700000123456", secret)
	if q.Get("sign") != wantSign {
		t.Fatalf("sign mismatch: got %q, want %q", q.Get("sign"), wantSign)
	}

	if !VerifyWebhookSignature("1700000123456", q.Get("sign"), secret) {
		t.Fatal("expected VerifyWebhookSignature to accept valid signature")
	}
	if !VerifyWebhookSignedURL(signedURL, secret, now.Add(2*time.Minute), 5*time.Minute) {
		t.Fatal("expected VerifyWebhookSignedURL to succeed within maxSkew")
	}
	if VerifyWebhookSignedURL(signedURL, secret, now.Add(10*time.Minute), 5*time.Minute) {
		t.Fatal("expected VerifyWebhookSignedURL to reject stale timestamp beyond maxSkew")
	}
	if VerifyWebhookSignature("1700000123457", q.Get("sign"), secret) {
		t.Fatal("expected tampered timestamp to fail verification")
	}
	if VerifyWebhookSignature("1700000123456", q.Get("sign"), "wrong-secret") {
		t.Fatal("expected wrong secret to fail verification")
	}
	if VerifyWebhookSignature("1700000123456", q.Get("sign"), "") {
		t.Fatal("expected empty secret to fail verification")
	}

	if _, err := SignWebhookURL("ftp://invalid.example.test/hook", secret, now); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for non-http scheme, got %v", err)
	}
}

func TestWebhookSenderEnvResolutionAndDelivery(t *testing.T) {
	const testSecret = "SEC_env_webhook_secret_99"
	var (
		mu          sync.Mutex
		gotQueries  []url.Values
		gotPayloads []WebhookMarkdownPayload
		respStatus  = http.StatusOK
		respBody    = `{"errcode":0,"errmsg":"ok"}`
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload WebhookMarkdownPayload
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		gotQueries = append(gotQueries, r.URL.Query())
		gotPayloads = append(gotPayloads, payload)
		st := respStatus
		body := respBody
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(st)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	t.Setenv("TEST_DT_GRP_WEBHOOK_URL", srv.URL+"/robot/send?access_token=secret_tok_abc")
	t.Setenv("TEST_DT_GRP_WEBHOOK_SECRET", testSecret)

	cfg := config.DingTalkBroadcastConfig{
		Enabled: true,
		Targets: map[string]config.DingTalkWebhookTargetConfig{
			"grp_sre": {
				GroupName:      "SRE 告警群",
				ConversationID: "cid_sre_1",
				WebhookURLEnv:  "TEST_DT_GRP_WEBHOOK_URL",
				SecretEnv:      "TEST_DT_GRP_WEBHOOK_SECRET",
			},
		},
	}

	sender := NewWebhookSender(cfg)
	fixedNow := time.UnixMilli(1700000555000).UTC()
	sender.nowFn = func() time.Time { return fixedNow }

	err := sender.SendMarkdown(context.Background(), "grp_sre", "Release Summary", "Line one\nLine two", []string{"u_oncall"})
	if err != nil {
		t.Fatalf("SendMarkdown failed: %v", err)
	}

	mu.Lock()
	if len(gotQueries) != 1 || len(gotPayloads) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 webhook call, got queries=%d payloads=%d", len(gotQueries), len(gotPayloads))
	}
	q := gotQueries[0]
	pl := gotPayloads[0]
	mu.Unlock()

	if !VerifyWebhookSignature(q.Get("timestamp"), q.Get("sign"), testSecret) {
		t.Fatalf("server received invalid HMAC signature: ts=%q sign=%q", q.Get("timestamp"), q.Get("sign"))
	}
	if pl.MsgType != "markdown" || pl.Markdown.Title != "Release Summary" {
		t.Fatalf("unexpected markdown payload: %+v", pl)
	}
	if !strings.Contains(pl.Markdown.Text, "@u_oncall") || !strings.Contains(pl.Markdown.Text, "Line one  \nLine two") {
		t.Fatalf("expected normalized markdown with @mention and hard line break, got %q", pl.Markdown.Text)
	}
	if pl.At == nil || len(pl.At.AtUserIDs) != 1 || pl.At.AtUserIDs[0] != "u_oncall" || pl.At.IsAtAll {
		t.Fatalf("unexpected At block: %+v", pl.At)
	}

	// Definite remote business rejection -> *WebhookRejectedError.
	mu.Lock()
	respBody = `{"errcode":310000,"errmsg":"sign not match"}`
	mu.Unlock()
	rejErr := sender.SendMarkdown(context.Background(), "grp_sre", "Title", "Body", nil)
	var rej *WebhookRejectedError
	if !errors.As(rejErr, &rej) || rej.ErrCode != 310000 {
		t.Fatalf("expected *WebhookRejectedError(310000), got %v", rejErr)
	}

	// 5xx upstream failure -> non-rejected ambiguous error (triggers Unknown state on card).
	mu.Lock()
	respStatus = http.StatusBadGateway
	respBody = `{"errcode":0,"errmsg":"bad gateway"}`
	mu.Unlock()
	ambErr := sender.SendMarkdown(context.Background(), "grp_sre", "Title", "Body", nil)
	if ambErr == nil || errors.As(ambErr, &rej) {
		t.Fatalf("expected ambiguous error (not *WebhookRejectedError) on 502, got %v", ambErr)
	}
}

type fakeWebhookDeliverer struct {
	mu    sync.Mutex
	calls []string
	fn    func(ctx context.Context, targetID, title, text string, atUserIDs []string) error
}

func (f *fakeWebhookDeliverer) SendMarkdown(ctx context.Context, targetID, title, text string, atUserIDs []string) error {
	f.mu.Lock()
	f.calls = append(f.calls, targetID)
	f.mu.Unlock()
	if f.fn != nil {
		return f.fn(ctx, targetID, title, text, atUserIDs)
	}
	return nil
}

func TestBroadcastCardPerItemConfirmationAndA2UIRendering(t *testing.T) {
	now := time.Unix(1700001000, 0).UTC()
	card, err := NewBroadcastCard(BroadcastCardSpec{
		CardKey:   "bcast-incident-42",
		Title:     "支付网关 502 恢复摘要",
		Summary:   "## 根因\n上游连接池耗尽\n## 处置\n已扩容至 12 副本",
		OwnerID:   "owner-1",
		ExpiresAt: now.Add(30 * time.Minute),
		Targets: []BroadcastTargetSpec{
			{TargetID: "grp_rd", GroupName: "sre研发", ConversationID: "cid_rd", Route: "sre"},
			{TargetID: "grp_ops", GroupName: "运维值班", ConversationID: "cid_ops"},
			{TargetID: "grp_ambig", GroupName: "产品同步", ConversationID: "cid_pm"},
		},
	})
	if err != nil {
		t.Fatalf("NewBroadcastCard failed: %v", err)
	}

	// Initial A2UI createSurface rendering.
	initMsgs := card.BuildA2UIMessages(true)
	if len(initMsgs) != 3 {
		t.Fatalf("expected 3 initial A2UI messages (createSurface, updateDataModel, updateComponents), got %d", len(initMsgs))
	}
	encoded, err := card.EncodeA2UIMessages(true)
	if err != nil || !strings.Contains(encoded, "待本人确认") || !strings.Contains(encoded, "📤 同步研发群") {
		t.Fatalf("unexpected initial encoded card: err=%v json=%s", err, encoded)
	}

	snap := card.Snapshot()
	rdTok := snap.Targets[0].ActionToken
	opsTok := snap.Targets[1].ActionToken
	ambigTok := snap.Targets[2].ActionToken

	var failOps atomic.Bool
	failOps.Store(true)
	deliverer := &fakeWebhookDeliverer{
		fn: func(_ context.Context, targetID, _, _ string, _ []string) error {
			if targetID == "grp_ops" && failOps.Load() {
				return &WebhookRejectedError{ErrCode: 310000, ErrMsg: "keywords mismatch"}
			}
			if targetID == "grp_ambig" {
				return errors.New("context deadline exceeded")
			}
			return nil
		},
	}

	// 1. Non-owner rejected.
	if _, err := card.ConfirmTarget(context.Background(), "other-user", "grp_rd", rdTok, snap.Revision, deliverer, now); !errors.Is(err, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for non-owner, got %v", err)
	}
	// 2. Wrong token rejected.
	if _, err := card.ConfirmTarget(context.Background(), "owner-1", "grp_rd", "wrong-token", snap.Revision, deliverer, now); !errors.Is(err, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for wrong token, got %v", err)
	}
	// 3. Stale revision rejected.
	if _, err := card.ConfirmTarget(context.Background(), "owner-1", "grp_rd", rdTok, snap.Revision+99, deliverer, now); !errors.Is(err, errcode.ErrFingerprintMismatch) {
		t.Fatalf("expected ErrFingerprintMismatch for stale revision, got %v", err)
	}

	// 4. Confirm first item -> succeeds independently (1/3).
	res1, err := card.ConfirmTarget(context.Background(), "owner-1", "grp_rd", rdTok, snap.Revision, deliverer, now.Add(time.Second))
	if err != nil || res1.State != BroadcastStateSucceeded || res1.SentCount != 1 || res1.TotalCount != 3 || res1.AllSent {
		t.Fatalf("expected grp_rd succeeded (1/3), got res=%+v err=%v", res1, err)
	}

	// 5. Duplicate confirm on grp_rd blocked without invoking deliverer again.
	if _, err := card.ConfirmTarget(context.Background(), "owner-1", "grp_rd", rdTok, res1.Revision, deliverer, now.Add(2*time.Second)); !errors.Is(err, errcode.ErrSlotLocked) {
		t.Fatalf("expected ErrSlotLocked on duplicate confirm, got %v", err)
	}

	// 6. Confirm grp_ops with remote rejection -> transitions to retryable Failed state, then retry succeeds!
	resFail, err := card.ConfirmTarget(context.Background(), "owner-1", "grp_ops", opsTok, res1.Revision, deliverer, now.Add(3*time.Second))
	if err == nil || resFail.State != BroadcastStateFailed || resFail.SentCount != 1 {
		t.Fatalf("expected grp_ops failed state on rejection, got res=%+v err=%v", resFail, err)
	}
	deltaFail, _ := card.EncodeA2UIMessages(false)
	if !strings.Contains(deltaFail, "🔁 重试运维值班群") || !strings.Contains(deltaFail, "✅ 已同步研发群") || !strings.Contains(deltaFail, "已同步 1/3") {
		t.Fatalf("expected partial confirmation delta card labels, got %s", deltaFail)
	}

	failOps.Store(false)
	resRetry, err := card.ConfirmTarget(context.Background(), "owner-1", "grp_ops", opsTok, resFail.Revision, deliverer, now.Add(4*time.Second))
	if err != nil || resRetry.State != BroadcastStateSucceeded || resRetry.SentCount != 2 {
		t.Fatalf("expected grp_ops retry to succeed (2/3), got res=%+v err=%v", resRetry, err)
	}

	// 7. Ambiguous transport error on grp_ambig -> locked in Unknown state (⏳ 待核对), blocks blind retry.
	resUnknown, err := card.ConfirmTarget(context.Background(), "owner-1", "grp_ambig", ambigTok, resRetry.Revision, deliverer, now.Add(5*time.Second))
	if err == nil || resUnknown.State != BroadcastStateUnknown {
		t.Fatalf("expected grp_ambig unknown state on transport error, got res=%+v err=%v", resUnknown, err)
	}
	if _, err := card.ConfirmTarget(context.Background(), "owner-1", "grp_ambig", ambigTok, resUnknown.Revision, deliverer, now.Add(6*time.Second)); !errors.Is(err, errcode.ErrSlotLocked) {
		t.Fatalf("expected unknown state to block blind retry, got %v", err)
	}
	deltaUnknown, _ := card.EncodeA2UIMessages(false)
	if !strings.Contains(deltaUnknown, "⏳ 待核对产品同步群") {
		t.Fatalf("expected locked pending-check label in delta card, got %s", deltaUnknown)
	}

	// 8. Dismiss marks card dismissed and removes pending action buttons.
	if err := card.Dismiss("owner-1", snap.DismissToken, resUnknown.Revision); err != nil {
		t.Fatalf("Dismiss failed: %v", err)
	}
	deltaDismissed, _ := card.EncodeA2UIMessages(false)
	if !strings.Contains(deltaDismissed, "已暂缓同步") {
		t.Fatalf("expected dismissed badge in delta card, got %s", deltaDismissed)
	}
}

func TestBroadcastCardExpirationAndConcurrency(t *testing.T) {
	now := time.Unix(1700002000, 0).UTC()
	card, err := NewBroadcastCard(BroadcastCardSpec{
		CardKey:   "bcast-race-1",
		Title:     "Concurrency Check",
		Summary:   "Test summary",
		OwnerID:   "owner-1",
		ExpiresAt: now.Add(5 * time.Minute),
		Targets: []BroadcastTargetSpec{
			{TargetID: "t1", GroupName: "群一"},
			{TargetID: "t2", GroupName: "群二"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	snap := card.Snapshot()
	var sendCalls atomic.Int32
	deliverer := &fakeWebhookDeliverer{
		fn: func(_ context.Context, _ string, _ string, _ string, _ []string) error {
			sendCalls.Add(1)
			time.Sleep(5 * time.Millisecond)
			return nil
		},
	}

	// Race 12 concurrent confirmations against t1 -> only 1 must actually execute.
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = card.ConfirmTarget(context.Background(), "owner-1", "t1", snap.Targets[0].ActionToken, snap.Revision, deliverer, now)
		}()
	}
	wg.Wait()
	if sendCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 delivery for concurrent confirms on t1, got %d", sendCalls.Load())
	}

	// Refresh after ExpiresAt marks remaining ready target t2 as expired.
	ref := card.Refresh(now.Add(10 * time.Minute))
	if ref.SentCount != 1 || ref.TotalCount != 2 {
		t.Fatalf("unexpected refresh summary: %+v", ref)
	}
	afterSnap := card.Snapshot()
	if afterSnap.Targets[1].State != BroadcastStateExpired {
		t.Fatalf("expected t2 expired after Refresh past ExpiresAt, got %q", afterSnap.Targets[1].State)
	}
	if _, err := card.ConfirmTarget(context.Background(), "owner-1", "t2", afterSnap.Targets[1].ActionToken, afterSnap.Revision, deliverer, now.Add(11*time.Minute)); !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked confirming expired card, got %v", err)
	}
}

func TestBuildWebhookMarkdownPayloadWithOptionsAndSendMarkdownWithOptions(t *testing.T) {
	// 1. IsAtAll=true without @所有人 in text prepends @所有人 and sets At.IsAtAll=true.
	p1 := BuildWebhookMarkdownPayloadWithOptions("Notice", "Deploy complete", WebhookMarkdownOptions{
		IsAtAll: true,
	})
	if !strings.HasPrefix(p1.Markdown.Text, "@所有人\n\n") {
		t.Fatalf("expected @所有人 prefix when missing, got %q", p1.Markdown.Text)
	}
	if p1.At == nil || !p1.At.IsAtAll || len(p1.At.AtUserIDs) != 0 {
		t.Fatalf("unexpected At config for IsAtAll-only: %+v", p1.At)
	}

	// 2. IsAtAll=true with existing @所有人 in text does not duplicate @所有人.
	p2 := BuildWebhookMarkdownPayloadWithOptions("Notice", "@所有人\n\nDeploy complete", WebhookMarkdownOptions{
		IsAtAll: true,
	})
	if strings.Count(p2.Markdown.Text, "@所有人") != 1 {
		t.Fatalf("expected single @所有人 in text, got %q", p2.Markdown.Text)
	}
	if p2.At == nil || !p2.At.IsAtAll {
		t.Fatalf("expected At.IsAtAll=true, got %+v", p2.At)
	}

	// 3. Combined IsAtAll=true + AtUserIDs preserves both and sends over WebhookSender.
	p3 := BuildWebhookMarkdownPayloadWithOptions("Notice", "Deploy complete", WebhookMarkdownOptions{
		AtUserIDs: []string{"u_oncall", "u_lead", "u_oncall"},
		IsAtAll:   true,
	})
	if !strings.HasPrefix(p3.Markdown.Text, "@所有人 @u_oncall @u_lead\n\n") {
		t.Fatalf("expected @所有人 and deduplicated user mentions prefix, got %q", p3.Markdown.Text)
	}
	if p3.At == nil || !p3.At.IsAtAll || len(p3.At.AtUserIDs) != 2 || p3.At.AtUserIDs[0] != "u_oncall" || p3.At.AtUserIDs[1] != "u_lead" {
		t.Fatalf("unexpected combined At config: %+v", p3.At)
	}

	var gotPayload WebhookMarkdownPayload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotPayload)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()

	t.Setenv("TEST_DT_OPTS_URL", srv.URL+"/robot/send?access_token=tok_opts")
	t.Setenv("TEST_DT_OPTS_SECRET", "SEC_opts_secret")

	sender := NewWebhookSender(config.DingTalkBroadcastConfig{
		Enabled: true,
		Targets: map[string]config.DingTalkWebhookTargetConfig{
			"grp_ops": {
				GroupName:      "Ops Room",
				ConversationID: "cid_ops_1",
				WebhookURLEnv:  "TEST_DT_OPTS_URL",
				SecretEnv:      "TEST_DT_OPTS_SECRET",
			},
		},
	})
	if err := sender.SendMarkdownWithOptions(context.Background(), "grp_ops", "Notice", "Check logs", WebhookMarkdownOptions{
		AtUserIDs: []string{"u_oncall"},
		IsAtAll:   true,
	}); err != nil {
		t.Fatalf("SendMarkdownWithOptions failed: %v", err)
	}
	if gotPayload.At == nil || !gotPayload.At.IsAtAll || len(gotPayload.At.AtUserIDs) != 1 || gotPayload.At.AtUserIDs[0] != "u_oncall" {
		t.Fatalf("unexpected delivered webhook At block: %+v", gotPayload.At)
	}
	if !strings.HasPrefix(gotPayload.Markdown.Text, "@所有人 @u_oncall\n\n") {
		t.Fatalf("unexpected delivered markdown text: %q", gotPayload.Markdown.Text)
	}
}
