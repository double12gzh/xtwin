package web

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// PrincipalWebActConfirm identifies an operator confirming via a signed two-step /act/{token} link.
	PrincipalWebActConfirm = "web:act_confirm"

	maxActFormBytes = 64 * 1024
	actSigDomain    = "act-v1:"
	actCSRFDomain   = "act-csrf:"
)

type actTokenClaims struct {
	ApprovalID  string `json:"aid"`
	Fingerprint string `json:"fp"`
	ExpUnix     int64  `json:"exp"`
}

type actConfirmViewData struct {
	WorkspaceName  string
	TokenPath      string
	CSRFToken      string
	Approval       store.Approval
	ShortFP        string
	IsPending      bool
	IsDraftReply   bool
	HasReplyTarget bool
	DeliveryTarget string
	DraftReply     string
	OriginalText   string
	Prompt         string
	Question       string
	Options        []string
	Outcome        *sdk.ActionOutcome
	ErrorMsg       string
}

var actConfirmTmpl = template.Must(template.New("act_confirm").Parse(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <title>XTwin Action Confirmation | {{.Approval.ID}}</title>
  <style>
    body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif; background: #0f172a; color: #e2e8f0; margin: 0; padding: 24px; }
    .card { max-width: 640px; margin: 24px auto; background: #1e293b; border: 1px solid #334155; border-radius: 12px; padding: 24px; }
    h1 { font-size: 18px; margin: 0 0 12px; color: #f8fafc; }
    .meta { font-size: 13px; color: #94a3b8; margin-bottom: 16px; line-height: 1.6; }
    .mono { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; background: #0f172a; padding: 2px 6px; border-radius: 4px; }
    .badge { display: inline-block; padding: 2px 8px; border-radius: 999px; font-size: 12px; background: #334155; color: #f8fafc; }
    .section { margin: 16px 0; }
    .label { font-size: 13px; font-weight: 600; color: #cbd5e1; margin-bottom: 6px; display: block; }
    pre, textarea { width: 100%; box-sizing: border-box; background: #0f172a; color: #f8fafc; border: 1px solid #475569; border-radius: 8px; padding: 12px; font-size: 14px; font-family: inherit; white-space: pre-wrap; word-break: break-word; }
    textarea { min-height: 120px; resize: vertical; }
    .options { display: flex; flex-direction: column; gap: 8px; margin: 8px 0 16px; }
    .actions { display: flex; flex-wrap: wrap; gap: 10px; margin-top: 20px; }
    button { cursor: pointer; border: 0; border-radius: 8px; padding: 10px 18px; font-size: 14px; font-weight: 600; }
    .btn-primary { background: #2563eb; color: #ffffff; }
    .btn-secondary { background: #475569; color: #f8fafc; }
    .btn-danger { background: #dc2626; color: #ffffff; }
    .outcome { background: #064e3b; border: 1px solid #059669; border-radius: 8px; padding: 14px; margin-top: 12px; }
    .err { background: #7f1d1d; border: 1px solid #dc2626; border-radius: 8px; padding: 12px; margin-bottom: 16px; }
  </style>
</head>
<body>
  <div class="card">
    <h1>{{.WorkspaceName}} · Action Confirmation</h1>
    <div class="meta">
      ID: <span class="mono">{{.Approval.ID}}</span> ·
      Kind: <span class="mono">{{.Approval.Kind}}</span> ·
      Agent: <span class="mono">{{.Approval.TargetAgent}}</span> ·
      Status: <span class="badge">{{.Approval.Status}}</span>
      {{if .ShortFP}} · Fingerprint: <span class="mono">{{.ShortFP}}</span>{{end}}
    </div>

    {{if .ErrorMsg}}
      <div class="err">{{.ErrorMsg}}</div>
    {{end}}

    <div class="section">
      <span class="label">Subject</span>
      <div>{{.Approval.Subject}}</div>
    </div>

    {{if .Outcome}}
      <div class="outcome">
        <strong>{{.Outcome.Title}}</strong> ({{.Outcome.Status}})
        <pre>{{.Outcome.Body}}</pre>
      </div>
    {{else if .IsPending}}
      {{if .OriginalText}}
      <div class="section">
        <span class="label">Original Context</span>
        <pre>{{.OriginalText}}</pre>
      </div>
      {{end}}

      {{if and .Prompt (not .IsDraftReply)}}
      <div class="section">
        <span class="label">Pending Action Payload</span>
        <pre>{{.Prompt}}</pre>
      </div>
      {{end}}

      <form method="POST" action="{{.TokenPath}}">
        <input type="hidden" name="csrf_token" value="{{.CSRFToken}}" />

        {{if .Question}}
        <div class="section">
          <span class="label">{{.Question}}</span>
          {{if .Options}}
          <div class="options">
            {{range $idx, $opt := .Options}}
            <label>
              <input type="radio" name="selected_option" value="{{$opt}}" {{if eq $idx 0}}checked{{end}} />
              {{$opt}}
            </label>
            {{end}}
          </div>
          {{end}}
        </div>
        {{else if .Options}}
        <div class="section">
          <span class="label">Select Option</span>
          <div class="options">
            {{range $idx, $opt := .Options}}
            <label>
              <input type="radio" name="selected_option" value="{{$opt}}" {{if eq $idx 0}}checked{{end}} />
              {{$opt}}
            </label>
            {{end}}
          </div>
        </div>
        {{end}}

        {{if .IsDraftReply}}
          {{if .HasReplyTarget}}
          {{if .DeliveryTarget}}
          <div class="section">
            <span class="label">将发送到</span>
            <div><span class="mono">{{.DeliveryTarget}}</span></div>
          </div>
          {{end}}
          <div class="section">
            <label class="label" for="edited_draft_reply">Proposed Reply (editable before sending)</label>
            <textarea id="edited_draft_reply" name="edited_draft_reply">{{.DraftReply}}</textarea>
          </div>
          <div class="actions">
            <button class="btn-primary" type="submit" name="action" value="send_draft_reply">Confirm &amp; Send Reply</button>
            <button class="btn-secondary" type="submit" name="action" value="convert_draft_to_task">Convert to Task</button>
            <button class="btn-danger" type="submit" name="action" value="ignore_draft">Ignore</button>
          </div>
          {{else}}
          <div class="section">
            <span class="label">投递目标</span>
            <div>仅确认结单（无外部会话，不重发消息）</div>
          </div>
          {{if .DraftReply}}
          <div class="section">
            <span class="label">Report Summary</span>
            <pre>{{.DraftReply}}</pre>
          </div>
          {{end}}
          <div class="actions">
            <button class="btn-primary" type="submit" name="action" value="ack_close">Confirm &amp; Close</button>
            <button class="btn-secondary" type="submit" name="action" value="convert_draft_to_task">Convert to Task</button>
            <button class="btn-danger" type="submit" name="action" value="ignore_draft">Ignore</button>
          </div>
          {{end}}
        {{else}}
        <div class="actions">
          <button class="btn-primary" type="submit" name="action" value="approve">Confirm &amp; Approve</button>
          <button class="btn-secondary" type="submit" name="action" value="defer">Defer</button>
          <button class="btn-danger" type="submit" name="action" value="reject">Reject</button>
        </div>
        {{end}}
      </form>
    {{else}}
      <div class="section">
        This approval has already been decided ({{.Approval.Status}}{{if .Approval.DecidedBy}} by {{.Approval.DecidedBy}}{{end}}).
      </div>
    {{end}}
  </div>
</body>
</html>
`))

// MintActionConfirmPath creates a compact HMAC-SHA256 signed URL path (`/act/{token}`)
// binding `(approval_id, target_fingerprint, exp_unix)` with default TTL 24h when ttl == 0.
func (s *Server) MintActionConfirmPath(apr store.Approval, ttl time.Duration) string {
	return kernel.MintActionConfirmPathWithKey(s.sessionKey, apr, ttl)
}

// MintActionConfirmURL creates a full clickable confirmation URL (`<public_url_or_addr>/act/{token}`)
// binding `(approval_id, target_fingerprint, exp_unix)` with default TTL 24h when ttl == 0.
func (s *Server) MintActionConfirmURL(apr store.Approval, ttl time.Duration) string {
	var pubURL string
	if cfg := s.currentConfig(); cfg != nil {
		pubURL = cfg.Web.PublicURL
	}
	return kernel.ResolveActionConfirmBaseURL(pubURL, s.addr) + s.MintActionConfirmPath(apr, ttl)
}

// MintWorkspaceActionConfirmURL mints a signed `/act/{token}` URL from an existing `<DataDir>/.web-session-key`
// when Web Console or `web.public_url` is configured on cfg, sharing the exact same HMAC format as Server.
func MintWorkspaceActionConfirmURL(cfg *config.Config, apr store.Approval, ttl time.Duration) string {
	if cfg == nil || (!cfg.Web.Enabled && strings.TrimSpace(cfg.Web.PublicURL) == "") {
		return ""
	}
	envKey, ok, err := resolveSessionKeyFromEnv(cfg, "")
	if err != nil {
		return ""
	}
	if ok && len(envKey) > 0 {
		return kernel.ResolveActionConfirmBaseURL(cfg.Web.PublicURL, cfg.Web.Addr) + kernel.MintActionConfirmPathWithKey(envKey, apr, ttl)
	}
	dataDir := strings.TrimSpace(cfg.Workspace.DataDir)
	if dataDir == "" {
		return ""
	}
	key, ok, err := readDataSecretFile(filepath.Join(dataDir, webSessionKeyFilename), 32, false, false)
	if err != nil || !ok || len(key) == 0 {
		return ""
	}
	return kernel.ResolveActionConfirmBaseURL(cfg.Web.PublicURL, cfg.Web.Addr) + kernel.MintActionConfirmPathWithKey(key, apr, ttl)
}

func (s *Server) computeActHMAC(material string) string {
	mac := hmac.New(sha256.New, s.sessionKey)
	_, _ = mac.Write([]byte(material))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Server) computeActCSRF(rawToken string) string {
	return s.computeActHMAC(actCSRFDomain + rawToken)
}

func (s *Server) verifyActToken(rawToken string) (actTokenClaims, error) {
	payloadB64, sigB64, ok := strings.Cut(strings.TrimSpace(rawToken), ".")
	if !ok || payloadB64 == "" || sigB64 == "" {
		return actTokenClaims{}, errcode.ErrUnauthorized.WithMsg("malformed confirmation token")
	}
	expectedSig := s.computeActHMAC(actSigDomain + payloadB64)
	if subtle.ConstantTimeCompare([]byte(sigB64), []byte(expectedSig)) != 1 {
		return actTokenClaims{}, errcode.ErrUnauthorized.WithMsg("invalid confirmation token signature")
	}
	rawJSON, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return actTokenClaims{}, errcode.ErrUnauthorized.WithMsg("corrupted confirmation token")
	}
	var claims actTokenClaims
	if err := json.Unmarshal(rawJSON, &claims); err != nil || strings.TrimSpace(claims.ApprovalID) == "" {
		return actTokenClaims{}, errcode.ErrUnauthorized.WithMsg("invalid confirmation token claims")
	}
	if time.Now().UTC().Unix() > claims.ExpUnix {
		return actTokenClaims{}, errcode.ErrUnauthorized.WithMsg("confirmation link has expired")
	}
	return claims, nil
}

// handleActionConfirmGet renders a strictly read-only confirmation page safe against IM link-preview crawlers.
func (s *Server) handleActionConfirmGet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rawToken := strings.TrimSpace(r.PathValue("token"))
	claims, err := s.verifyActToken(rawToken)
	if err != nil {
		writeFail(ctx, w, http.StatusUnauthorized, err)
		return
	}
	apr, err := s.opts.Store.GetApproval(ctx, claims.ApprovalID)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	if !constantTimeEqualString(apr.TargetFingerprint, claims.Fingerprint) {
		writeFail(ctx, w, http.StatusConflict, errcode.ErrFingerprintMismatch.WithMsg("approval target fingerprint has drifted"))
		return
	}
	s.renderActConfirmHTML(w, http.StatusOK, rawToken, apr, nil, "")
}

// handleActionConfirmPost verifies HMAC token, expiry, target fingerprint, and CSRF token before executing HandleAction.
func (s *Server) handleActionConfirmPost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rawToken := strings.TrimSpace(r.PathValue("token"))
	claims, err := s.verifyActToken(rawToken)
	if err != nil {
		writeFail(ctx, w, http.StatusUnauthorized, err)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxActFormBytes)
	if parseErr := r.ParseForm(); parseErr != nil {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamInvalid.WithMsg("invalid confirmation form payload"))
		return
	}

	gotCSRF := strings.TrimSpace(r.PostFormValue("csrf_token"))
	wantCSRF := s.computeActCSRF(rawToken)
	if gotCSRF == "" || subtle.ConstantTimeCompare([]byte(gotCSRF), []byte(wantCSRF)) != 1 {
		writeFail(ctx, w, http.StatusForbidden, errcode.ErrUnauthorized.WithMsg("invalid or missing confirmation CSRF token"))
		return
	}

	apr, err := s.opts.Store.GetApproval(ctx, claims.ApprovalID)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	if !constantTimeEqualString(apr.TargetFingerprint, claims.Fingerprint) {
		writeFail(ctx, w, http.StatusConflict, errcode.ErrFingerprintMismatch.WithMsg("approval target fingerprint has drifted"))
		return
	}

	action := strings.TrimSpace(r.PostFormValue("action"))
	if action == "" {
		action = "approve"
	}
	editedDraft := ""
	if strings.EqualFold(apr.Kind, store.ApprovalKindDraftReply) && strings.EqualFold(action, "send_draft_reply") {
		if vals, hasField := r.PostForm["edited_draft_reply"]; hasField {
			submitted := ""
			if len(vals) > 0 {
				submitted = vals[0]
			}
			if strings.TrimSpace(submitted) == "" {
				s.renderActConfirmHTML(w, http.StatusBadRequest, rawToken, apr, nil, "proposed reply cannot be empty")
				return
			}
			var storedPayload store.ApprovalPayload
			if decodeErr := json.Unmarshal([]byte(apr.PayloadJSON), &storedPayload); decodeErr != nil {
				writeFail(ctx, w, http.StatusInternalServerError, errcode.ErrStoreCorrupt.WithMsg(
					fmt.Sprintf("approval %s carries corrupt payload json", apr.ID),
				))
				return
			}
			orig := firstNonEmptyStr(storedPayload.DraftReply, storedPayload.Prompt)
			if strings.TrimSpace(submitted) != orig {
				editedDraft = submitted
			}
		}
	}
	selectedOption := strings.TrimSpace(r.PostFormValue("selected_option"))

	meta := map[string]string{
		guard.MetaTrustedControlPlane: "true",
	}
	if claims.Fingerprint != "" {
		meta["expected_fingerprint"] = claims.Fingerprint
	}

	outcome, actErr := s.opts.Engine.HandleAction(kernel.WithTrustedControlPlane(ctx), sdk.ActionEvent{
		ApprovalID:       claims.ApprovalID,
		Action:           action,
		ActorID:          PrincipalWebActConfirm,
		Channel:          "web",
		EditedDraftReply: editedDraft,
		SelectedOption:   selectedOption,
		Metadata:         meta,
	})
	updatedApr, getErr := s.opts.Store.GetApproval(ctx, claims.ApprovalID)
	if getErr != nil {
		updatedApr = apr
	}
	if actErr != nil {
		s.renderActConfirmHTML(w, httpStatusForError(actErr), rawToken, updatedApr, nil, actErr.Error())
		return
	}
	s.renderActConfirmHTML(w, http.StatusOK, rawToken, updatedApr, &outcome, "")
}

func (s *Server) renderActConfirmHTML(w http.ResponseWriter, status int, rawToken string, apr store.Approval, outcome *sdk.ActionOutcome, errMsg string) {
	var payload store.ApprovalPayload
	payloadCorrupt := false
	if decodeErr := json.Unmarshal([]byte(apr.PayloadJSON), &payload); decodeErr != nil {
		payloadCorrupt = true
		status = http.StatusInternalServerError
		errMsg = "approval payload is corrupt; refusing to render confirmation actions"
	}

	shortFP := apr.TargetFingerprint
	if len(shortFP) > 12 {
		shortFP = shortFP[:12]
	}
	wsName := "XTwin"
	if cfg := s.currentConfig(); cfg != nil && strings.TrimSpace(cfg.Identity.DisplayName) != "" {
		wsName = cfg.Identity.DisplayName
	}

	isDraft := strings.EqualFold(apr.Kind, store.ApprovalKindDraftReply)
	hasReplyTarget := false
	deliveryTarget := ""
	if isDraft {
		isComment := strings.EqualFold(strings.TrimSpace(payload.SourceKind), sdk.SourceKindDocComment) ||
			strings.EqualFold(strings.TrimSpace(payload.SourceKind), sdk.SourceKindCommentMention) ||
			(strings.TrimSpace(payload.FileToken) != "" && strings.TrimSpace(payload.CommentID) != "")
		chatID := strings.TrimSpace(payload.SourceChatID)
		hasReplyTarget = isComment || chatID != ""
		if isComment {
			if srcURL := strings.TrimSpace(payload.SourceURL); srcURL != "" {
				deliveryTarget = fmt.Sprintf("文档评论 (%s)", srcURL)
			} else if ft := strings.TrimSpace(payload.FileToken); ft != "" {
				deliveryTarget = fmt.Sprintf("文档评论 (%s)", ft)
			} else {
				deliveryTarget = "文档评论"
			}
		} else if chatID != "" {
			srcCh := strings.TrimSpace(payload.Metadata["source_channel"])
			if srcCh == "" {
				srcCh = strings.TrimSpace(apr.Channel)
			}
			if srcCh != "" && !strings.EqualFold(srcCh, "multica") {
				deliveryTarget = srcCh + " / " + chatID
			} else {
				deliveryTarget = chatID
			}
		}
	}

	data := actConfirmViewData{
		WorkspaceName:  wsName,
		TokenPath:      "/act/" + rawToken,
		CSRFToken:      s.computeActCSRF(rawToken),
		Approval:       apr,
		ShortFP:        shortFP,
		IsPending:      apr.Status == store.ApprovalPending && !payloadCorrupt,
		IsDraftReply:   isDraft,
		HasReplyTarget: hasReplyTarget,
		DeliveryTarget: deliveryTarget,
		DraftReply:     firstNonEmptyStr(payload.DraftReply, payload.Prompt),
		OriginalText:   payload.OriginalText,
		Prompt:         payload.Prompt,
		Question:       payload.Question,
		Options:        payload.Options,
		Outcome:        outcome,
		ErrorMsg:       errMsg,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = actConfirmTmpl.Execute(w, data)
}

func constantTimeEqualString(a, b string) bool {
	ha := sha256.Sum256([]byte(strings.TrimSpace(a)))
	hb := sha256.Sum256([]byte(strings.TrimSpace(b)))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

func firstNonEmptyStr(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return strings.TrimSpace(b)
}
