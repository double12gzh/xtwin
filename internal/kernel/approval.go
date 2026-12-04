package kernel

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"
	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// ApprovalKindKBPromote identifies human-in-the-loop approvals for promoting a knowledge draft.
	ApprovalKindKBPromote = store.ApprovalKindKBPromote
	// ApprovalKindKBGraduate identifies human-in-the-loop approvals for graduating a knowledge note to an L1 SKILL.md pack.
	ApprovalKindKBGraduate = store.ApprovalKindKBGraduate

	// MetaTrustedControlPlane marks an internal authenticated control-plane action (Web/CLI)
	// when paired with an unforgeable trustedControlPlaneKey in context.Context.
	MetaTrustedControlPlane = "trusted_control_plane"

	defaultApprovalKind      = store.ApprovalKindTaskDispatch
	approvalKeyPrefix        = "approval:"
	metaExpectedFingerprint  = "expected_fingerprint"
	metaAllowOverwrite       = "allow_overwrite"
	approvalAuditDenied      = "denied"
	approvalAuditError       = "error"
	controlChannelWeb        = "web"
	controlChannelCLI        = "cli"
	actionSendDraftReply     = "send_draft_reply"
	actionConvertDraftToTask = "convert_draft_to_task"
	actTokenSigDomain        = "act-v1:"
	webSessionKeyFile        = ".web-session-key"

	// DefaultActionConfirmTTL is the default 24-hour expiration window for signed `/act/{token}` links.
	DefaultActionConfirmTTL = 24 * time.Hour
)

// ActionConfirmURLMinter mints a signed two-step `/act/{token}` confirmation URL for apr.
type ActionConfirmURLMinter func(apr store.Approval, ttl time.Duration) string

type actConfirmClaims struct {
	ApprovalID  string `json:"aid"`
	Fingerprint string `json:"fp"`
	ExpUnix     int64  `json:"exp"`
}

// MintActionConfirmPathWithKey builds a compact HMAC-SHA256 signed `/act/{token}` path
// binding `(approval_id, target_fingerprint, exp_unix)` using sessionKey.
func MintActionConfirmPathWithKey(sessionKey []byte, apr store.Approval, ttl time.Duration) string {
	if ttl == 0 {
		ttl = DefaultActionConfirmTTL
	}
	claims := actConfirmClaims{
		ApprovalID:  strings.TrimSpace(apr.ID),
		Fingerprint: strings.TrimSpace(apr.TargetFingerprint),
		ExpUnix:     time.Now().UTC().Add(ttl).Unix(),
	}
	rawJSON, _ := json.Marshal(claims)
	payloadB64 := base64.RawURLEncoding.EncodeToString(rawJSON)
	mac := hmac.New(sha256.New, sessionKey)
	_, _ = mac.Write([]byte(actTokenSigDomain + payloadB64))
	sigB64 := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return "/act/" + payloadB64 + "." + sigB64
}

// ResolveActionConfirmBaseURL resolves `publicURL` when set or normalizes `listenAddr` into `http://<host>:<port>`.
func ResolveActionConfirmBaseURL(publicURL, listenAddr string) string {
	if pub := strings.TrimSpace(publicURL); pub != "" {
		if u, err := url.Parse(pub); err == nil && (u.Scheme == "http" || u.Scheme == "https") && strings.TrimSpace(u.Host) != "" {
			return strings.TrimRight(pub, "/")
		}
	}
	raw := strings.TrimSpace(listenAddr)
	if raw == "" {
		raw = "127.0.0.1:8080"
	}
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		if u, err := url.Parse(raw); err == nil && strings.TrimSpace(u.Host) != "" {
			return strings.TrimRight(raw, "/")
		}
	}
	if host, port, err := net.SplitHostPort(raw); err == nil {
		host = strings.Trim(strings.TrimSpace(host), "[]")
		if host == "" || host == "0.0.0.0" || host == "::" {
			host = "127.0.0.1"
		}
		port = strings.TrimSpace(port)
		if port == "" || port == "0" {
			port = "8080"
		}
		return "http://" + net.JoinHostPort(host, port)
	}
	h := strings.Trim(strings.TrimSpace(raw), "[]")
	if h == "" || h == "0.0.0.0" || h == "::" {
		h = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(h, "8080")
}

// SetActionConfirmURLMinter attaches a live `/act/{token}` URL minter (e.g. from the embedded Web Console Server).
func (e *Engine) SetActionConfirmURLMinter(fn ActionConfirmURLMinter) {
	if e == nil {
		return
	}
	e.actConfirmMu.Lock()
	e.actConfirmMinter = fn
	e.actConfirmMu.Unlock()
}

// MintActionConfirmURL returns a signed `/act/{token}` confirmation URL (24h TTL) when a Web Console minter
// is wired or when Web Console / PublicURL is configured and `<DataDir>/.web-session-key` exists on disk.
func (e *Engine) MintActionConfirmURL(apr store.Approval) string {
	if e == nil || strings.TrimSpace(apr.ID) == "" {
		return ""
	}
	e.actConfirmMu.RLock()
	fn := e.actConfirmMinter
	e.actConfirmMu.RUnlock()
	if fn != nil {
		return strings.TrimSpace(fn(apr, DefaultActionConfirmTTL))
	}
	if e.cfg == nil || (!e.cfg.Web.Enabled && strings.TrimSpace(e.cfg.Web.PublicURL) == "") {
		return ""
	}
	dataDir := strings.TrimSpace(e.cfg.Workspace.DataDir)
	if dataDir == "" {
		return ""
	}
	key, ok := readRegularSessionKey(filepath.Join(dataDir, webSessionKeyFile))
	if !ok {
		return ""
	}
	return ResolveActionConfirmBaseURL(e.cfg.Web.PublicURL, e.cfg.Web.Addr) + MintActionConfirmPathWithKey(key, apr, DefaultActionConfirmTTL)
}

func readRegularSessionKey(targetPath string) ([]byte, bool) {
	lstatInfo, err := os.Lstat(targetPath)
	if err != nil || !lstatInfo.Mode().IsRegular() {
		return nil, false
	}
	f, err := os.Open(targetPath) // #nosec G304 -- joined from workspace DataDir and verified regular file via Lstat
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	fstatInfo, err := f.Stat()
	if err != nil || !fstatInfo.Mode().IsRegular() || !os.SameFile(lstatInfo, fstatInfo) {
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, 64))
	if err != nil || len(raw) != 32 {
		return nil, false
	}
	return raw, true
}

type trustedControlPlaneKey struct{}

// WithTrustedControlPlane marks ctx as originating from an authenticated internal control plane
// (such as Bearer/Cookie-authenticated Web API or local operator CLI). External channel payloads
// cannot construct this context capability.
func WithTrustedControlPlane(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, trustedControlPlaneKey{}, true)
}

// IsTrustedControlPlane reports whether ctx carries the internal control-plane capability.
func IsTrustedControlPlane(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	ok, _ := ctx.Value(trustedControlPlaneKey{}).(bool)
	return ok
}

// ApprovalPayload is the standard JSON body stored inside Approval.PayloadJSON.
type ApprovalPayload = store.ApprovalPayload

// ComputeTargetFingerprint computes a deterministic 32-char lowercase hex SHA-256 digest
// over the canonical approval target fields (excluding volatile metadata like request_id).
func ComputeTargetFingerprint(kind, targetAgent string, payload ApprovalPayload) string {
	return store.ComputeApprovalTargetFingerprint(kind, targetAgent, payload)
}

func constantTimeEqualHex(a, b string) bool {
	ta := strings.TrimSpace(a)
	tb := strings.TrimSpace(b)
	if len(ta) != len(tb) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(ta), []byte(tb)) == 1
}

func validateSelectedOption(selected string, allowed []string) (string, bool) {
	sel := strings.TrimSpace(selected)
	if sel == "" {
		return "", true
	}
	if len(allowed) == 0 {
		return sel, true
	}
	for _, opt := range allowed {
		clean := strings.TrimSpace(opt)
		if clean != "" && strings.EqualFold(clean, sel) {
			return clean, true
		}
	}
	return "", false
}

// RequestApproval creates a pending human-in-the-loop approval record and records an audit entry.
func (e *Engine) RequestApproval(ctx context.Context, kind, targetAgent, subject string, payload ApprovalPayload, channel, threadID string) (store.Approval, error) {
	ctx, reqID := logger.EnsureRequestID(ctx, "apr")
	if strings.TrimSpace(targetAgent) == "" {
		targetAgent = nonEmpty(e.cfg.Roles.Coordinator, e.cfg.Roles.Default)
	}
	effKind := nonEmpty(kind, defaultApprovalKind)
	fp := ComputeTargetFingerprint(effKind, targetAgent, payload)
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return store.Approval{}, errcode.ErrInternal.Wrap(err)
	}
	apr, err := e.store.CreateApproval(ctx, store.Approval{
		Kind:              effKind,
		TargetAgent:       targetAgent,
		Subject:           strings.TrimSpace(subject),
		PayloadJSON:       string(rawPayload),
		TargetFingerprint: fp,
		Channel:           channel,
		ThreadID:          threadID,
		RequestID:         reqID,
	})
	if err != nil {
		return store.Approval{}, err
	}
	e.InvalidateMenuCache()
	e.recordAudit(ctx, "system", "approval.request", apr.ID, store.ApprovalPending, apr.Subject, 0)
	return apr, nil
}

// HandleAction processes any channel-agnostic approval decision (Feishu card button, Slack button, or CLI)
// with atomic SQLite idempotency so duplicate clicks never double-dispatch.
func (e *Engine) HandleAction(ctx context.Context, act sdk.ActionEvent) (sdk.ActionOutcome, error) {
	start := time.Now()
	ctx, _ = logger.EnsureRequestID(ctx, "act")
	ctx = e.withSubprocessContext(ctx, true)

	if !e.isAuthorizedApprover(ctx, act) {
		e.recordAudit(ctx, act.ActorID, "approval."+act.Action, act.ApprovalID, approvalAuditDenied, "unauthorized operator", time.Since(start).Milliseconds())
		return sdk.ActionOutcome{}, errcode.ErrUnauthorized
	}

	action := strings.ToLower(strings.TrimSpace(act.Action))
	var targetStatus string
	switch action {
	case "approve", "approve_task", actionSendDraftReply, actionConvertDraftToTask:
		targetStatus = store.ApprovalApproved
	case "defer", "defer_task":
		targetStatus = store.ApprovalDeferred
	case "reject", "cancel", "cancel_task", "ignore_draft":
		targetStatus = store.ApprovalRejected
	default:
		return sdk.ActionOutcome{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported approval action %q", act.Action))
	}

	current, getErr := e.store.GetApproval(ctx, act.ApprovalID)
	if getErr != nil {
		return sdk.ActionOutcome{}, getErr
	}
	if current.Status == store.ApprovalUncertain {
		return sdk.ActionOutcome{}, errcode.ErrEffectUncertain.WithMsg(
			fmt.Sprintf("approval %s outcome is uncertain; reconcile outbox effect before acting", current.ID),
		)
	}
	if current.Status == store.ApprovalPending {
		if targetStatus == store.ApprovalApproved && action != actionConvertDraftToTask {
			if err := e.verifyApprovalExecutionAllowed(ctx, current, act.ActorID, start); err != nil {
				return sdk.ActionOutcome{}, err
			}
		}
		if err := e.verifyPendingApprovalFingerprint(ctx, current, act, start); err != nil {
			return sdk.ActionOutcome{}, err
		}
		var pendingPayload ApprovalPayload
		if decodeErr := json.Unmarshal([]byte(current.PayloadJSON), &pendingPayload); decodeErr != nil {
			return sdk.ActionOutcome{}, errcode.ErrStoreCorrupt.WithMsg(
				fmt.Sprintf("approval %s carries corrupt payload json: %v", current.ID, decodeErr),
			)
		}
		if strings.TrimSpace(act.SelectedOption) == "" && act.Metadata != nil {
			if mSel := strings.TrimSpace(act.Metadata[sdk.MetaKeySelectedOption]); mSel != "" {
				act.SelectedOption = mSel
			} else if rawIdx := strings.TrimSpace(act.Metadata[sdk.MetaKeySelectedOptionIndex]); rawIdx != "" {
				idx, idxErr := strconv.Atoi(rawIdx)
				if idxErr != nil || idx < 0 || idx >= len(pendingPayload.Options) {
					return sdk.ActionOutcome{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("selected_option_index %q is out of range", rawIdx))
				}
				act.SelectedOption = strings.TrimSpace(pendingPayload.Options[idx])
			}
		}
		if targetStatus == store.ApprovalApproved && strings.TrimSpace(act.SelectedOption) != "" {
			if _, ok := validateSelectedOption(act.SelectedOption, pendingPayload.Options); !ok {
				return sdk.ActionOutcome{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("selected_option %q is not in allowed options", act.SelectedOption))
			}
		}
		if strings.EqualFold(current.Kind, ApprovalKindKBPromote) && targetStatus == store.ApprovalApproved {
			promoter := e.getKBPromoter()
			if promoter == nil {
				return sdk.ActionOutcome{}, errcode.ErrConfigInvalid.WithMsg("knowledge engine is disabled or kb_promote handler is not configured")
			}
			var pendingPayload ApprovalPayload
			if decodeErr := json.Unmarshal([]byte(current.PayloadJSON), &pendingPayload); decodeErr != nil {
				return sdk.ActionOutcome{}, errcode.ErrStoreCorrupt.WithMsg(
					fmt.Sprintf("approval %s carries corrupt payload json: %v", current.ID, decodeErr),
				)
			}
			allowOverwrite := act.Metadata != nil && act.Metadata[metaAllowOverwrite] == metaFlagTrue
			promoteReq := buildKBPromoteRequest(current, pendingPayload, act.ActorID, allowOverwrite)
			if verifyErr := promoter.VerifyDraft(ctx, promoteReq); verifyErr != nil {
				if errors.Is(verifyErr, errcode.ErrFingerprintMismatch) {
					e.recordAudit(ctx, act.ActorID, "approval.fingerprint_mismatch", current.ID, approvalAuditDenied, logger.RedactSecrets(verifyErr.Error()), time.Since(start).Milliseconds())
				}
				return sdk.ActionOutcome{}, verifyErr
			}
		}
		if strings.EqualFold(current.Kind, ApprovalKindKBGraduate) && targetStatus == store.ApprovalApproved {
			var pendingPayload ApprovalPayload
			if decodeErr := json.Unmarshal([]byte(current.PayloadJSON), &pendingPayload); decodeErr != nil {
				return sdk.ActionOutcome{}, errcode.ErrStoreCorrupt.WithMsg(
					fmt.Sprintf("approval %s carries corrupt payload json: %v", current.ID, decodeErr),
				)
			}
			allowOverwrite := act.Metadata != nil && act.Metadata[metaAllowOverwrite] == metaFlagTrue
			gradReq := e.buildKBGraduateRequest(current, pendingPayload, act.ActorID, allowOverwrite)
			if verifyErr := e.verifyKBGraduate(ctx, gradReq); verifyErr != nil {
				if errors.Is(verifyErr, errcode.ErrFingerprintMismatch) {
					e.recordAudit(ctx, act.ActorID, "approval.fingerprint_mismatch", current.ID, approvalAuditDenied, logger.RedactSecrets(verifyErr.Error()), time.Since(start).Milliseconds())
				}
				return sdk.ActionOutcome{}, verifyErr
			}
		}
	}

	apr, transitioned, err := e.store.TransitionApproval(ctx, act.ApprovalID, targetStatus, act.ActorID)
	if err != nil {
		return sdk.ActionOutcome{}, err
	}
	if !transitioned {
		return sdk.ActionOutcome{
			ApprovalID: apr.ID,
			Status:     "already_decided",
			Title:      fmt.Sprintf("Already Decided | %s", apr.ID),
			Theme:      "grey",
			Body:       fmt.Sprintf("Approval **%s** was already `%s` by `%s` (idempotent skip).", apr.ID, apr.Status, apr.DecidedBy),
		}, nil
	}
	e.InvalidateMenuCache()
	defer e.InvalidateMenuCache()

	var payload ApprovalPayload
	if decodeErr := json.Unmarshal([]byte(apr.PayloadJSON), &payload); decodeErr != nil {
		return sdk.ActionOutcome{}, errcode.ErrStoreCorrupt.WithMsg(
			fmt.Sprintf("approval %s carries corrupt payload json: %v", apr.ID, decodeErr),
		)
	}

	switch action {
	case actionSendDraftReply:
		return e.executeDraftReply(ctx, apr, payload, act, start)
	case actionConvertDraftToTask:
		return e.executeConvertDraftToTask(ctx, apr, payload, act, start)
	case "ignore_draft":
		e.recordAudit(ctx, act.ActorID, "approval.ignore_draft", apr.ID, "ok", apr.Subject, time.Since(start).Milliseconds())
		return sdk.ActionOutcome{
			ApprovalID: apr.ID,
			Status:     "ignored",
			Title:      fmt.Sprintf("Ignored | %s", apr.ID),
			Theme:      "grey",
			Body:       fmt.Sprintf("Draft **%s** (%s) marked ignored by `%s`; no external reply was sent.", apr.ID, apr.Subject, act.ActorID),
		}, nil
	}

	switch targetStatus {
	case store.ApprovalDeferred:
		e.recordAudit(ctx, act.ActorID, "approval.defer", apr.ID, "ok", apr.Subject, time.Since(start).Milliseconds())
		return sdk.ActionOutcome{
			ApprovalID: apr.ID,
			Status:     store.ApprovalDeferred,
			Title:      fmt.Sprintf("Deferred | %s", apr.ID),
			Theme:      "grey",
			Body:       fmt.Sprintf("Approval **%s** (%s) has been deferred by `%s`.", apr.ID, apr.Subject, act.ActorID),
		}, nil

	case store.ApprovalRejected:
		if strings.EqualFold(apr.Kind, ApprovalKindKBPromote) {
			draftID := nonEmpty(payload.Metadata[store.ApprovalMetaDraftID], payload.TaskID)
			if draftID != "" {
				if _, updErr := e.store.UpdateKBDraft(ctx, draftID, store.KBDraftStatusRejected, "", apr.ID, act.ActorID); updErr != nil {
					logger.Warn(ctx, "failed updating rejected kb draft status",
						zap.String("approval_id", apr.ID),
						zap.String("draft_id", draftID),
						zap.String("error", logger.RedactSecrets(updErr.Error())),
					)
				}
			}
		} else if payload.TaskID != "" {
			_ = e.store.UpdateTaskStatus(ctx, payload.TaskID, store.TaskStatusClosed, "", 0, "", "")
		}
		e.recordAudit(ctx, act.ActorID, "approval.reject", apr.ID, "ok", apr.Subject, time.Since(start).Milliseconds())
		return sdk.ActionOutcome{
			ApprovalID: apr.ID,
			Status:     store.ApprovalRejected,
			Title:      fmt.Sprintf("Rejected | %s", apr.ID),
			Theme:      "red",
			Body:       fmt.Sprintf("Approval **%s** (%s) was rejected by `%s`.", apr.ID, apr.Subject, act.ActorID),
		}, nil

	default:
		if strings.EqualFold(apr.Kind, ApprovalKindKBPromote) {
			return e.executeKBPromote(ctx, apr, payload, act, start)
		}
		if strings.EqualFold(apr.Kind, ApprovalKindKBGraduate) {
			return e.executeKBGraduate(ctx, apr, payload, act, start)
		}
		if strings.EqualFold(apr.Kind, store.ApprovalKindDraftReply) {
			return e.executeDraftReply(ctx, apr, payload, act, start)
		}
		return e.executeApprovedAction(ctx, apr, payload, act, start)
	}
}

func (e *Engine) isAuthorizedApprover(ctx context.Context, act sdk.ActionEvent) bool {
	if e.hasConfiguredOwners() && e.router.IsOwnerAllowed(act.ActorID) {
		return true
	}
	if !IsTrustedControlPlane(ctx) {
		return false
	}
	if act.Metadata == nil || act.Metadata[MetaTrustedControlPlane] != metaFlagTrue {
		return false
	}
	if strings.TrimSpace(act.ActorID) == "" {
		return false
	}
	return act.Channel == controlChannelWeb || act.Channel == controlChannelCLI
}

func (e *Engine) resolveChannel(preferred string) sdk.Channel {
	cp, ok := e.plugins.(ChannelProvider)
	if !ok || cp == nil {
		return nil
	}
	channels := cp.Channels()
	for _, ch := range channels {
		if preferred != "" && ch.Name() == preferred {
			return ch
		}
	}
	if len(channels) > 0 {
		return channels[0]
	}
	return nil
}

func (e *Engine) verifyApprovalExecutionAllowed(ctx context.Context, apr store.Approval, actorID string, start time.Time) error {
	if e.store != nil {
		gs, gsErr := e.store.GetGateState(ctx)
		if gsErr != nil {
			return gsErr
		}
		if gs.Paused {
			e.recordAudit(ctx, actorID, "approval.gate_blocked", apr.ID, approvalAuditDenied, "workspace gate is paused", time.Since(start).Milliseconds())
			return errcode.ErrGateBlocked.WithMsg("workspace gate is paused; resume before executing approvals")
		}
	}
	if e.resolveAgentAdmissionMode(apr.TargetAgent) == config.AdmissionModeObserve {
		e.recordAudit(ctx, actorID, "approval.gate_blocked", apr.ID, approvalAuditDenied, "agent admission_mode is observe", time.Since(start).Milliseconds())
		return errcode.ErrGateBlocked.WithMsg(fmt.Sprintf("agent %q is in observe mode; switch admission_mode to active before executing approvals", apr.TargetAgent))
	}
	return nil
}

func (e *Engine) executeDraftReply(ctx context.Context, apr store.Approval, payload ApprovalPayload, act sdk.ActionEvent, start time.Time) (sdk.ActionOutcome, error) {
	if err := e.verifyApprovalExecutionAllowed(ctx, apr, act.ActorID, start); err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}
	draftBody := strings.TrimSpace(nonEmpty(payload.DraftReply, payload.Prompt))
	if draftBody == "" && strings.TrimSpace(act.SelectedOption) != "" {
		draftBody = strings.TrimSpace(act.SelectedOption)
	}
	edited := false
	if strings.EqualFold(apr.Kind, store.ApprovalKindDraftReply) && strings.TrimSpace(act.EditedDraftReply) != "" {
		editedBody := strings.TrimSpace(act.EditedDraftReply)
		if editedBody != draftBody {
			edited = true
			draftBody = editedBody
		}
	}
	if draftBody == "" {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("draft %q has empty draft_reply", apr.ID))
	}
	finalText := draftBody
	if prefix := strings.TrimSpace(e.cfg.Identity.ReplyPrefix); prefix != "" && !strings.HasPrefix(finalText, prefix) {
		finalText = prefix + "\n" + finalText
	}

	ch := e.resolveChannel(nonEmpty(apr.Channel, act.Channel))
	if ch == nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, errcode.ErrExecutorFailed.WithMsg("no channel mounted to deliver draft reply")
	}

	isComment := payload.SourceKind == sdk.SourceKindDocComment ||
		payload.SourceKind == sdk.SourceKindCommentMention ||
		(strings.TrimSpace(payload.FileToken) != "" && strings.TrimSpace(payload.CommentID) != "")

	var (
		crc          sdk.CommentReplyChannel
		targetThread string
	)
	if isComment {
		var ok bool
		crc, ok = ch.(sdk.CommentReplyChannel)
		if !ok {
			_ = e.store.ReopenApproval(ctx, apr.ID)
			return sdk.ActionOutcome{}, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("channel %q does not support comment replies", ch.Name()))
		}
	} else {
		targetThread = nonEmpty(payload.SourceChatID, apr.ThreadID)
		if strings.TrimSpace(targetThread) == "" {
			_ = e.store.ReopenApproval(ctx, apr.ID)
			return sdk.ActionOutcome{}, errcode.ErrParamMissing.WithMsg("draft reply requires source_chat_id or thread_id")
		}
	}

	var (
		deliveryErr error
		outEffID    string
	)
	deliver := func(runCtx context.Context) error {
		if isComment {
			return crc.ReplyComment(runCtx, payload.FileToken, nonEmpty(payload.FileType, "docx"), payload.CommentID, finalText)
		}
		meta := map[string]string{}
		if strings.TrimSpace(payload.SourceMessageID) != "" {
			meta[sdk.MetaKeyReplyTo] = strings.TrimSpace(payload.SourceMessageID)
		}
		return ch.Send(runCtx, targetThread, finalText, meta)
	}

	if e.outbox != nil {
		idemKey := approvalKeyPrefix + apr.ID + ":" + apr.TargetFingerprint
		effPayload := map[string]string{
			sdk.MetaKeyApprovalID: apr.ID,
			"channel":             ch.Name(),
			"target_fingerprint":  apr.TargetFingerprint,
			"is_comment":          strconv.FormatBool(isComment),
		}
		var out EffectOutcome
		out, deliveryErr = e.outbox.RunWithOptions(ctx, "approval.send_draft_reply", idemKey, effPayload, EffectRunOptions{
			MaxAttempts:       3,
			AllowRetryDropped: true,
		}, func(runCtx context.Context) (string, error) {
			if err := deliver(runCtx); err != nil {
				return "", err
			}
			return outboxSentOKJSON, nil
		})
		outEffID = out.Effect.ID
	} else {
		deliveryErr = deliver(ctx)
	}

	if deliveryErr != nil {
		if errors.Is(deliveryErr, errcode.ErrEffectUncertain) {
			_, _ = e.store.MarkApprovalUncertain(ctx, apr.ID, act.ActorID, outEffID)
		} else {
			_ = e.store.ReopenApproval(ctx, apr.ID)
		}
		e.recordAudit(ctx, act.ActorID, "approval.send_draft_reply", apr.ID, approvalAuditError, logger.RedactSecrets(deliveryErr.Error()), time.Since(start).Milliseconds())
		if e.outbox != nil {
			return sdk.ActionOutcome{}, deliveryErr
		}
		return sdk.ActionOutcome{}, errcode.ErrExecutorFailed.WithMsg(logger.RedactSecrets(deliveryErr.Error())).Wrap(deliveryErr)
	}

	auditSummary := fmt.Sprintf("delivered reply via %s", ch.Name())
	if edited {
		auditSummary = fmt.Sprintf("delivered reply via %s (edited=true)", ch.Name())
	}
	e.recordAudit(ctx, act.ActorID, "approval.send_draft_reply", apr.ID, "ok", auditSummary, time.Since(start).Milliseconds())
	var bodyLines []string
	bodyLines = append(bodyLines, fmt.Sprintf("Draft **%s** reply sent via `%s` by `%s`.", apr.ID, ch.Name(), act.ActorID))
	if strings.TrimSpace(payload.SourceURL) != "" {
		bodyLines = append(bodyLines, fmt.Sprintf("- **Source**: %s", payload.SourceURL))
	}
	bodyLines = append(bodyLines, "", "**Delivered Reply**:", draftBody)
	return sdk.ActionOutcome{
		ApprovalID: apr.ID,
		Status:     "sent",
		Title:      fmt.Sprintf("Reply Sent | %s", apr.ID),
		Theme:      "green",
		Body:       strings.Join(bodyLines, "\n"),
	}, nil
}

func (e *Engine) executeConvertDraftToTask(ctx context.Context, apr store.Approval, payload ApprovalPayload, act sdk.ActionEvent, start time.Time) (sdk.ActionOutcome, error) {
	title := truncateRunes(nonEmpty(payload.OriginalText, apr.Subject), 72)
	if title == "" {
		title = fmt.Sprintf("Task from %s", apr.ID)
	}
	agent := nonEmpty(apr.TargetAgent, nonEmpty(e.cfg.Roles.Coordinator, e.cfg.Roles.Default))
	reqID := logger.RequestIDFromContext(ctx)

	task, err := e.store.CreateTask(ctx, title, agent, store.TaskStatusPending, apr.Channel, "", reqID)
	if err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}

	promptParts := []string{fmt.Sprintf("[Converted from draft %s]", apr.ID)}
	if strings.TrimSpace(payload.OriginalText) != "" {
		promptParts = append(promptParts, "Original request:\n"+payload.OriginalText)
	} else if strings.TrimSpace(apr.Subject) != "" {
		promptParts = append(promptParts, "Subject:\n"+apr.Subject)
	}
	if strings.TrimSpace(payload.SourceURL) != "" {
		promptParts = append(promptParts, "Source URL: "+payload.SourceURL)
	}
	if strings.TrimSpace(payload.DraftReply) != "" {
		promptParts = append(promptParts, "Draft analysis:\n"+payload.DraftReply)
	}
	followPrompt := strings.Join(promptParts, "\n\n")
	followMeta := cloneMap(payload.Metadata)
	followMeta["source_draft_id"] = apr.ID
	if payload.SourceURL != "" {
		followMeta[sdk.MetaKeySourceURL] = payload.SourceURL
	}
	followThread := nonEmpty(act.ActorID, apr.ThreadID)

	followApr, aprErr := e.RequestApproval(ctx, defaultApprovalKind, agent, task.Title, ApprovalPayload{
		TaskID:   task.ID,
		Prompt:   followPrompt,
		Metadata: followMeta,
	}, apr.Channel, followThread)
	if aprErr == nil {
		if confirmURL := e.MintActionConfirmURL(followApr); confirmURL != "" {
			followMeta[sdk.MetaKeyConfirmURL] = confirmURL
		}
		if ch := e.resolveChannel(nonEmpty(apr.Channel, act.Channel)); ch != nil {
			if ic, ok := ch.(sdk.InteractiveChannel); ok {
				if ref, sendErr := e.sendApprovalCardWithOutbox(ctx, ic, followThread, sdk.ApprovalCard{
					ApprovalID: followApr.ID,
					Kind:       followApr.Kind,
					Subject:    followApr.Subject,
					AgentName:  followApr.TargetAgent,
					Summary:    truncateRunes(followPrompt, 400),
					Metadata:   followMeta,
				}); sendErr == nil && ref != "" {
					_ = e.store.SetApprovalExternalRef(ctx, followApr.ID, ref)
				}
			}
		}
	}

	summary := fmt.Sprintf("converted to task %s", task.ID)
	if aprErr == nil {
		summary = fmt.Sprintf("converted to task %s (approval %s)", task.ID, followApr.ID)
	}
	e.recordAudit(ctx, act.ActorID, "approval.convert_draft_to_task", apr.ID, "ok", summary, time.Since(start).Milliseconds())

	body := fmt.Sprintf("Converted draft **%s** into task **%s** (`pending_approval`) assigned to `%s`.", apr.ID, task.ID, agent)
	if aprErr == nil {
		body += fmt.Sprintf("\n- **Follow-up Approval**: `%s` (confirmation card sent to operator)", followApr.ID)
	}
	return sdk.ActionOutcome{
		ApprovalID: apr.ID,
		Status:     "converted",
		Title:      fmt.Sprintf("Converted to Task %s | %s", task.ID, apr.ID),
		Theme:      "orange",
		Body:       body,
	}, nil
}

func (e *Engine) executeApprovedAction(ctx context.Context, apr store.Approval, payload ApprovalPayload, act sdk.ActionEvent, start time.Time) (sdk.ActionOutcome, error) {
	if err := e.verifyApprovalExecutionAllowed(ctx, apr, act.ActorID, start); err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}
	if err := e.checkBudget(ctx, act.ActorID, apr.TargetAgent, start); err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}

	var gateExec string
	if gs, gsErr := e.store.GetGateState(ctx); gsErr == nil {
		gateExec = gs.ExecutorType
	}
	execName := e.resolveExecutorName(apr.TargetAgent, gateExec)
	if e.plugins == nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, errcode.ErrExecutorFailed.WithMsg("executor plugin host is not configured")
	}
	execImpl, ok := e.plugins.ResolveExecutor(execName)
	if !ok {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("executor %q is not registered", execName))
	}

	meta := cloneMap(payload.Metadata)
	delete(meta, MetaTrustedControlPlane)
	meta[sdk.MetaKeyApprovalID] = apr.ID
	meta["approved_by"] = act.ActorID
	meta["request_id"] = logger.RequestIDFromContext(ctx)
	if payload.TaskID != "" {
		meta["task_id"] = payload.TaskID
	}
	if apr.Subject != "" {
		meta["title"] = apr.Subject
	}
	if sel, ok := validateSelectedOption(act.SelectedOption, payload.Options); ok && sel != "" {
		meta[sdk.MetaKeySelectedOption] = sel
	} else if !ok {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("selected_option %q is not in allowed options", act.SelectedOption))
	}

	untrusted := nonEmpty(payload.Prompt, apr.Subject)
	if e.plugins != nil {
		dec, err := e.plugins.EvaluateHooks(ctx, sdk.HookStageBeforeDispatch, sdk.HookPayload{
			Stage:     sdk.HookStageBeforeDispatch,
			RequestID: meta["request_id"],
			Channel:   apr.Channel,
			ActorID:   act.ActorID,
			AgentName: apr.TargetAgent,
			Text:      untrusted,
			Metadata:  meta,
		})
		if err != nil {
			_ = e.store.ReopenApproval(ctx, apr.ID)
			return sdk.ActionOutcome{}, err
		}
		if !dec.Allow {
			reason := nonEmpty(dec.DenyReason, "blocked by hook after approval")
			_ = e.store.ReopenApproval(ctx, apr.ID)
			e.recordAudit(ctx, act.ActorID, "approval.dispatch", apr.ID, "denied", reason, time.Since(start).Milliseconds())
			return sdk.ActionOutcome{}, errcode.ErrHookDenied.WithMsg(reason)
		}
		if dec.MutatedText != "" {
			untrusted = dec.MutatedText
		}
		mergeMap(meta, dec.ExtraMeta)
	}

	instruction := fmt.Sprintf("Approved by operator %q (%s). Execute assigned work for agent %q following SOUL.md boundaries.", act.ActorID, apr.ID, apr.TargetAgent)
	prompt := PromptPayload{
		SourceLabel:      nonEmpty(apr.Channel, "approval"),
		UntrustedContent: untrusted,
		Instruction:      instruction,
		Meta:             meta,
	}
	canonicalAgent, agentCfg := e.lookupAgentConfig(apr.TargetAgent)
	sysPrompt := e.cfg.ReadAgentSoul(canonicalAgent)
	if dp, ok := e.plugins.(DeclarativeProvider); ok && dp != nil {
		if add := strings.TrimSpace(dp.SystemPromptAddendum(canonicalAgent)); add != "" {
			if sysPrompt != "" {
				sysPrompt += "\n\n---\n\n" + add
			} else {
				sysPrompt = add
			}
		}
	}

	resolvedCWD, releaseWT, wtErr := e.prepareAgentIsolatedWorktree(ctx, apr.TargetAgent, agentCfg, apr.Subject, apr.Channel, meta["request_id"], meta)
	if wtErr != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		e.recordAudit(ctx, act.ActorID, "approval.worktree", apr.ID, approvalAuditError, logger.RedactSecrets(wtErr.Error()), time.Since(start).Milliseconds())
		return sdk.ActionOutcome{}, wtErr
	}
	defer releaseWT()

	dispReq := sdk.DispatchRequest{
		RequestID:        meta["request_id"],
		AgentName:        apr.TargetAgent,
		Channel:          apr.Channel,
		ThreadID:         apr.ThreadID,
		CWD:              resolvedCWD,
		Model:            agentCfg.Model,
		ToolsAllowlist:   agentCfg.Tools,
		SystemPrompt:     sysPrompt,
		Instruction:      instruction,
		UntrustedContent: untrusted,
		RenderedPrompt:   prompt.Render(e.cfg.Executor.RenderMode),
		RenderMode:       e.cfg.Executor.RenderMode,
		Metadata:         meta,
	}

	var dispRes sdk.DispatchResult
	if e.outbox != nil {
		effKind := "approval." + nonEmpty(apr.Kind, defaultApprovalKind)
		idemKey := approvalKeyPrefix + apr.ID + ":" + apr.TargetFingerprint
		effPayload := map[string]string{
			sdk.MetaKeyApprovalID: apr.ID,
			"kind":                apr.Kind,
			"target_agent":        apr.TargetAgent,
			"executor":            execImpl.Name(),
			"target_fingerprint":  apr.TargetFingerprint,
		}
		out, execErr := e.outbox.RunWithOptions(ctx, effKind, idemKey, effPayload, EffectRunOptions{
			MaxAttempts:       3,
			AllowRetryDropped: true,
		}, func(runCtx context.Context) (string, error) {
			res, callErr := e.executeWithSubprocessBudget(runCtx, execImpl, dispReq, true)
			if callErr != nil {
				return "", callErr
			}
			dispRes = res
			raw, mErr := json.Marshal(res)
			if mErr == nil {
				return string(raw), nil
			}
			fallback, _ := json.Marshal(map[string]string{"executor": res.Executor})
			return string(fallback), nil
		})
		if execErr != nil {
			if errors.Is(execErr, errcode.ErrEffectUncertain) {
				_, _ = e.store.MarkApprovalUncertain(ctx, apr.ID, act.ActorID, out.Effect.ID)
			} else {
				_ = e.store.ReopenApproval(ctx, apr.ID)
			}
			e.recordAudit(ctx, act.ActorID, "approval.dispatch", apr.ID, approvalAuditError, logger.RedactSecrets(execErr.Error()), time.Since(start).Milliseconds())
			return sdk.ActionOutcome{}, execErr
		}
		if out.Cached {
			if out.ResultJSON != "" {
				if decodeErr := json.Unmarshal([]byte(out.ResultJSON), &dispRes); decodeErr != nil {
					_, _ = e.store.MarkApprovalUncertain(ctx, apr.ID, act.ActorID, out.Effect.ID)
					return sdk.ActionOutcome{}, errcode.ErrStoreCorrupt.WithMsg(
						fmt.Sprintf("cached effect result for approval %s is corrupt: %v", apr.ID, decodeErr),
					)
				}
			}
			if dispRes.Executor == "" {
				dispRes.Executor = execImpl.Name()
			}
		} else {
			e.recordUsage(ctx, act.ActorID, apr.TargetAgent, dispRes)
		}
	} else {
		var execErr error
		dispRes, execErr = e.executeWithSubprocessBudget(ctx, execImpl, dispReq, true)
		if execErr != nil {
			_ = e.store.ReopenApproval(ctx, apr.ID)
			e.recordAudit(ctx, act.ActorID, "approval.dispatch", apr.ID, approvalAuditError, logger.RedactSecrets(execErr.Error()), time.Since(start).Milliseconds())
			return sdk.ActionOutcome{}, errcode.ErrExecutorFailed.WithMsg(logger.RedactSecrets(execErr.Error())).Wrap(execErr)
		}
		e.recordUsage(ctx, act.ActorID, apr.TargetAgent, dispRes)
	}

	if payload.TaskID != "" {
		_ = e.store.UpdateTaskStatus(ctx, payload.TaskID, store.TaskStatusInProgress, "", 0, "", "")
	}

	e.recordAudit(ctx, act.ActorID, "approval.approve", apr.ID, "ok", fmt.Sprintf("dispatched via %s to %s", dispRes.Executor, apr.TargetAgent), time.Since(start).Milliseconds())
	refLine := ""
	if dispRes.ExternalID != "" {
		refLine = fmt.Sprintf("\n- **Ref**: `%s`", dispRes.ExternalID)
	}
	return sdk.ActionOutcome{
		ApprovalID: apr.ID,
		Status:     store.ApprovalApproved,
		Title:      fmt.Sprintf("Approved & Dispatched | %s", apr.ID),
		Theme:      "green",
		Body:       fmt.Sprintf("Approval **%s** (%s) approved by `%s` and dispatched via `%s` to `%s`.%s", apr.ID, apr.Subject, act.ActorID, dispRes.Executor, apr.TargetAgent, refLine),
	}, nil
}

func (e *Engine) verifyPendingApprovalFingerprint(ctx context.Context, current store.Approval, act sdk.ActionEvent, start time.Time) error {
	storedFP := strings.TrimSpace(current.TargetFingerprint)
	if storedFP == "" {
		e.recordAudit(ctx, act.ActorID, "approval.fingerprint_mismatch", current.ID, approvalAuditDenied, "missing stored target_fingerprint", time.Since(start).Milliseconds())
		return errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("approval %s target fingerprint is missing", current.ID))
	}
	var storedPayload ApprovalPayload
	if err := json.Unmarshal([]byte(current.PayloadJSON), &storedPayload); err != nil {
		e.recordAudit(ctx, act.ActorID, "approval.fingerprint_mismatch", current.ID, approvalAuditDenied, "invalid stored payload_json", time.Since(start).Milliseconds())
		return errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("approval %s payload could not be verified", current.ID))
	}
	recomputed := ComputeTargetFingerprint(current.Kind, current.TargetAgent, storedPayload)
	if !constantTimeEqualHex(storedFP, recomputed) {
		e.recordAudit(ctx, act.ActorID, "approval.fingerprint_mismatch", current.ID, approvalAuditDenied,
			fmt.Sprintf("stored=%s recomputed=%s", storedFP, recomputed), time.Since(start).Milliseconds())
		return errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("approval %s target fingerprint mismatch", current.ID))
	}
	if act.Metadata != nil {
		if expectedFP := strings.TrimSpace(act.Metadata[metaExpectedFingerprint]); expectedFP != "" && !constantTimeEqualHex(expectedFP, storedFP) {
			e.recordAudit(ctx, act.ActorID, "approval.fingerprint_mismatch", current.ID, approvalAuditDenied,
				fmt.Sprintf("expected=%s actual=%s", expectedFP, storedFP), time.Since(start).Milliseconds())
			return errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("approval %s target fingerprint mismatch", current.ID))
		}
	}
	return nil
}

func buildKBPromoteRequest(apr store.Approval, payload ApprovalPayload, actorID string, allowOverwrite bool) KBPromoteRequest {
	return KBPromoteRequest{
		ApprovalID:        apr.ID,
		TargetFingerprint: apr.TargetFingerprint,
		ActorID:           strings.TrimSpace(actorID),
		VaultID:           nonEmpty(payload.Metadata[store.ApprovalMetaVaultID], nonEmpty(payload.Repo, apr.TargetAgent)),
		DraftID:           nonEmpty(payload.Metadata[store.ApprovalMetaDraftID], payload.TaskID),
		DraftRelPath:      strings.TrimSpace(payload.Metadata[store.ApprovalMetaDraftRelPath]),
		TargetRelPath:     strings.TrimSpace(payload.Metadata[store.ApprovalMetaTargetRelPath]),
		DraftSHA256:       strings.TrimSpace(payload.Metadata[store.ApprovalMetaDraftSHA256]),
		Prompt:            payload.Prompt,
		AllowOverwrite:    allowOverwrite,
	}
}

func (e *Engine) executeKBPromote(ctx context.Context, apr store.Approval, payload ApprovalPayload, act sdk.ActionEvent, start time.Time) (sdk.ActionOutcome, error) {
	if err := e.verifyApprovalExecutionAllowed(ctx, apr, act.ActorID, start); err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}
	promoter := e.getKBPromoter()
	if promoter == nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, errcode.ErrConfigInvalid.WithMsg("knowledge engine is disabled or kb_promote handler is not configured")
	}

	allowOverwrite := act.Metadata != nil && act.Metadata[metaAllowOverwrite] == metaFlagTrue
	req := buildKBPromoteRequest(apr, payload, act.ActorID, allowOverwrite)

	var promoteRes KBPromoteResult
	if e.outbox != nil {
		idemKey := approvalKeyPrefix + apr.ID + ":" + apr.TargetFingerprint
		effPayload := map[string]string{
			sdk.MetaKeyApprovalID:           apr.ID,
			"kind":                          apr.Kind,
			store.ApprovalMetaVaultID:       req.VaultID,
			store.ApprovalMetaDraftID:       req.DraftID,
			store.ApprovalMetaDraftRelPath:  req.DraftRelPath,
			store.ApprovalMetaTargetRelPath: req.TargetRelPath,
			"target_fingerprint":            apr.TargetFingerprint,
		}
		out, execErr := e.outbox.RunWithOptions(ctx, "approval.kb_promote", idemKey, effPayload, EffectRunOptions{
			MaxAttempts:       3,
			AllowRetryDropped: true,
		}, func(runCtx context.Context) (string, error) {
			res, callErr := promoter.Promote(runCtx, req)
			if callErr != nil {
				return "", callErr
			}
			promoteRes = res
			raw, mErr := json.Marshal(res)
			if mErr == nil {
				return string(raw), nil
			}
			fallback, _ := json.Marshal(map[string]string{
				"draft_id":        res.DraftID,
				"target_rel_path": res.TargetRelPath,
			})
			return string(fallback), nil
		})
		if execErr != nil {
			if errors.Is(execErr, errcode.ErrEffectUncertain) {
				_, _ = e.store.MarkApprovalUncertain(ctx, apr.ID, act.ActorID, out.Effect.ID)
			} else {
				_ = e.store.ReopenApproval(ctx, apr.ID)
			}
			e.recordAudit(ctx, act.ActorID, "approval.kb_promote", apr.ID, approvalAuditError, logger.RedactSecrets(execErr.Error()), time.Since(start).Milliseconds())
			return sdk.ActionOutcome{}, execErr
		}
		if out.Cached && out.ResultJSON != "" {
			if decodeErr := json.Unmarshal([]byte(out.ResultJSON), &promoteRes); decodeErr != nil {
				_, _ = e.store.MarkApprovalUncertain(ctx, apr.ID, act.ActorID, out.Effect.ID)
				return sdk.ActionOutcome{}, errcode.ErrStoreCorrupt.WithMsg(
					fmt.Sprintf("cached effect result for approval %s is corrupt: %v", apr.ID, decodeErr),
				)
			}
		}
	} else {
		var execErr error
		promoteRes, execErr = promoter.Promote(ctx, req)
		if execErr != nil {
			if errors.Is(execErr, errcode.ErrEffectUncertain) {
				_, _ = e.store.MarkApprovalUncertain(ctx, apr.ID, act.ActorID, "")
			} else {
				_ = e.store.ReopenApproval(ctx, apr.ID)
			}
			e.recordAudit(ctx, act.ActorID, "approval.kb_promote", apr.ID, approvalAuditError, logger.RedactSecrets(execErr.Error()), time.Since(start).Milliseconds())
			return sdk.ActionOutcome{}, execErr
		}
	}

	e.recordAudit(
		ctx,
		act.ActorID,
		"approval.approve",
		apr.ID,
		"ok",
		fmt.Sprintf("promoted draft %s to %s (%d links rewritten)", nonEmpty(promoteRes.DraftID, req.DraftID), nonEmpty(promoteRes.TargetRelPath, req.TargetRelPath), promoteRes.RewrittenFiles),
		time.Since(start).Milliseconds(),
	)
	return sdk.ActionOutcome{
		ApprovalID: apr.ID,
		Status:     store.ApprovalApproved,
		Title:      fmt.Sprintf("KB Draft Promoted | %s", apr.ID),
		Theme:      "green",
		Body: fmt.Sprintf(
			"KB draft **%s** (`%s`) promoted to `%s` in vault `%s` by `%s` (%d file(s) wikilinks updated).",
			nonEmpty(promoteRes.DraftID, req.DraftID),
			nonEmpty(promoteRes.DraftRelPath, req.DraftRelPath),
			nonEmpty(promoteRes.TargetRelPath, req.TargetRelPath),
			nonEmpty(promoteRes.VaultID, req.VaultID),
			act.ActorID,
			promoteRes.RewrittenFiles,
		),
	}, nil
}

var reKernelPackSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,62}$`)

func (e *Engine) buildKBGraduateRequest(apr store.Approval, payload ApprovalPayload, actorID string, allowOverwrite bool) KBGraduateRequest {
	pluginsDir := ""
	if e != nil && e.cfg != nil {
		pluginsDir = strings.TrimSpace(e.cfg.Workspace.PluginsDir)
	}
	return KBGraduateRequest{
		ApprovalID:     apr.ID,
		ActorID:        strings.TrimSpace(actorID),
		VaultID:        nonEmpty(payload.Metadata[store.ApprovalMetaVaultID], nonEmpty(payload.Repo, apr.TargetAgent)),
		NoteID:         strings.TrimSpace(payload.Metadata[store.ApprovalMetaNoteID]),
		RelPath:        strings.TrimSpace(payload.Metadata[store.ApprovalMetaNoteRelPath]),
		NoteSHA256:     strings.TrimSpace(payload.Metadata[store.ApprovalMetaNoteSHA256]),
		PackSlug:       strings.TrimSpace(payload.Metadata[store.ApprovalMetaPackSlug]),
		PluginsDir:     pluginsDir,
		Prompt:         payload.Prompt,
		AllowOverwrite: allowOverwrite,
	}
}

func (e *Engine) verifyKBGraduate(ctx context.Context, req KBGraduateRequest) error {
	if g := e.getKBGraduator(); g != nil {
		return g.VerifyGraduation(ctx, req)
	}
	_, err := validateKernelPackDir(req.PluginsDir, req.PackSlug, req.AllowOverwrite, false)
	if err != nil {
		return err
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return errcode.ErrParamMissing.WithMsg("kb_graduate approval payload is missing note content")
	}
	if req.NoteSHA256 != "" {
		sum := sha256.Sum256([]byte(req.Prompt))
		actual := hex.EncodeToString(sum[:])
		if !constantTimeEqualHex(req.NoteSHA256, actual) {
			return errcode.ErrFingerprintMismatch.WithMsg("kb_graduate payload content sha256 mismatch")
		}
	}
	return nil
}

func (e *Engine) executeKBGraduate(ctx context.Context, apr store.Approval, payload ApprovalPayload, act sdk.ActionEvent, start time.Time) (sdk.ActionOutcome, error) {
	if err := e.verifyApprovalExecutionAllowed(ctx, apr, act.ActorID, start); err != nil {
		_ = e.store.ReopenApproval(ctx, apr.ID)
		return sdk.ActionOutcome{}, err
	}
	allowOverwrite := act.Metadata != nil && act.Metadata[metaAllowOverwrite] == metaFlagTrue
	req := e.buildKBGraduateRequest(apr, payload, act.ActorID, allowOverwrite)

	runGrad := func(runCtx context.Context) (KBGraduateResult, error) {
		if g := e.getKBGraduator(); g != nil {
			return g.Graduate(runCtx, req)
		}
		return writeFallbackGraduatedPack(req, apr.Subject)
	}

	var gradRes KBGraduateResult
	if e.outbox != nil {
		idemKey := approvalKeyPrefix + apr.ID + ":" + apr.TargetFingerprint
		effPayload := map[string]string{
			sdk.MetaKeyApprovalID:         apr.ID,
			"kind":                        apr.Kind,
			store.ApprovalMetaVaultID:     req.VaultID,
			store.ApprovalMetaNoteID:      req.NoteID,
			store.ApprovalMetaNoteRelPath: req.RelPath,
			store.ApprovalMetaPackSlug:    req.PackSlug,
			"target_fingerprint":          apr.TargetFingerprint,
		}
		out, execErr := e.outbox.RunWithOptions(ctx, "approval.kb_graduate", idemKey, effPayload, EffectRunOptions{
			MaxAttempts:       3,
			AllowRetryDropped: true,
		}, func(runCtx context.Context) (string, error) {
			res, callErr := runGrad(runCtx)
			if callErr != nil {
				return "", callErr
			}
			gradRes = res
			raw, mErr := json.Marshal(res)
			if mErr == nil {
				return string(raw), nil
			}
			fallback, _ := json.Marshal(map[string]string{"pack_slug": res.PackSlug, "pack_dir": res.PackDir})
			return string(fallback), nil
		})
		if execErr != nil {
			if errors.Is(execErr, errcode.ErrEffectUncertain) {
				_, _ = e.store.MarkApprovalUncertain(ctx, apr.ID, act.ActorID, out.Effect.ID)
			} else {
				_ = e.store.ReopenApproval(ctx, apr.ID)
			}
			e.recordAudit(ctx, act.ActorID, "kb.graduate", apr.ID, approvalAuditError, logger.RedactSecrets(execErr.Error()), time.Since(start).Milliseconds())
			return sdk.ActionOutcome{}, execErr
		}
		if out.Cached && out.ResultJSON != "" {
			if decodeErr := json.Unmarshal([]byte(out.ResultJSON), &gradRes); decodeErr != nil {
				_, _ = e.store.MarkApprovalUncertain(ctx, apr.ID, act.ActorID, out.Effect.ID)
				return sdk.ActionOutcome{}, errcode.ErrStoreCorrupt.WithMsg(
					fmt.Sprintf("cached effect result for approval %s is corrupt: %v", apr.ID, decodeErr),
				)
			}
		}
	} else {
		var execErr error
		gradRes, execErr = runGrad(ctx)
		if execErr != nil {
			_ = e.store.ReopenApproval(ctx, apr.ID)
			e.recordAudit(ctx, act.ActorID, "kb.graduate", apr.ID, approvalAuditError, logger.RedactSecrets(execErr.Error()), time.Since(start).Milliseconds())
			return sdk.ActionOutcome{}, execErr
		}
	}

	summary := fmt.Sprintf("graduated note %s to L1 skill pack %s", nonEmpty(gradRes.RelPath, req.NoteID), nonEmpty(gradRes.PackSlug, req.PackSlug))
	e.recordAudit(ctx, act.ActorID, "kb.graduate", apr.ID, "ok", summary, time.Since(start).Milliseconds())
	return sdk.ActionOutcome{
		ApprovalID: apr.ID,
		Status:     store.ApprovalApproved,
		Title:      fmt.Sprintf("KB Skill Graduated | %s", apr.ID),
		Theme:      "green",
		Body: fmt.Sprintf(
			"Knowledge note `%s` graduated to L1 declarative pack `%s` (`%s`) by `%s`.",
			nonEmpty(gradRes.RelPath, req.NoteID),
			nonEmpty(gradRes.PackSlug, req.PackSlug),
			gradRes.PackDir,
			act.ActorID,
		),
	}, nil
}

func validateKernelPackDir(pluginsDir, packSlug string, allowOverwrite, createDirs bool) (string, error) {
	slug := strings.TrimSpace(packSlug)
	if !reKernelPackSlug.MatchString(slug) {
		return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("invalid L1 skill pack slug %q", slug))
	}
	rawPlugins := strings.TrimSpace(pluginsDir)
	if rawPlugins == "" {
		return "", errcode.ErrConfigInvalid.WithMsg("workspace.plugins_dir is required for L1 skill graduation")
	}
	absPlugins, err := filepath.Abs(rawPlugins)
	if err != nil {
		return "", errcode.ErrConfigInvalid.Wrap(err)
	}
	if info, lstatErr := os.Lstat(absPlugins); lstatErr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", errcode.ErrPluginInvalid.WithMsg("workspace plugins_dir must be a real directory, not a symlink")
		}
	} else if errors.Is(lstatErr, os.ErrNotExist) {
		if pInfo, pErr := os.Lstat(filepath.Dir(absPlugins)); pErr == nil && pInfo.Mode()&os.ModeSymlink != 0 {
			return "", errcode.ErrPluginInvalid.WithMsg("workspace plugins_dir parent must not be a symlink")
		}
		if createDirs {
			if mkErr := os.MkdirAll(absPlugins, 0o750); mkErr != nil {
				return "", errcode.ErrInternal.Wrap(mkErr)
			}
		}
	} else {
		return "", errcode.ErrInternal.Wrap(lstatErr)
	}

	packDir := filepath.Clean(filepath.Join(absPlugins, slug))
	rel, relErr := filepath.Rel(absPlugins, packDir)
	if relErr != nil || rel != slug || strings.Contains(rel, "..") || strings.ContainsRune(rel, filepath.Separator) {
		return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("pack_slug %q escapes plugins_dir", slug))
	}
	if pInfo, lstatErr := os.Lstat(packDir); lstatErr == nil {
		if pInfo.Mode()&os.ModeSymlink != 0 || !pInfo.IsDir() {
			return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("target pack directory %q must not be a symlink", slug))
		}
	} else if errors.Is(lstatErr, os.ErrNotExist) {
		if createDirs {
			if mkErr := os.Mkdir(packDir, 0o750); mkErr != nil {
				return "", errcode.ErrInternal.Wrap(mkErr)
			}
		}
	} else {
		return "", errcode.ErrInternal.Wrap(lstatErr)
	}

	for _, fileName := range []string{"plugin.yaml", "SKILL.md"} {
		fp := filepath.Join(packDir, fileName)
		if fInfo, fErr := os.Lstat(fp); fErr == nil {
			if fInfo.Mode()&os.ModeSymlink != 0 || fInfo.IsDir() {
				return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("pack file %q must be a regular file", fileName))
			}
			if !allowOverwrite {
				return "", errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("L1 skill pack %q already exists (%s)", slug, fileName))
			}
		} else if !errors.Is(fErr, os.ErrNotExist) {
			return "", errcode.ErrInternal.Wrap(fErr)
		}
	}
	return packDir, nil
}

func writeFallbackGraduatedPack(req KBGraduateRequest, fallbackTitle string) (KBGraduateResult, error) {
	if req.NoteSHA256 != "" {
		sum := sha256.Sum256([]byte(req.Prompt))
		if !constantTimeEqualHex(req.NoteSHA256, hex.EncodeToString(sum[:])) {
			return KBGraduateResult{}, errcode.ErrFingerprintMismatch.WithMsg("kb_graduate payload content sha256 mismatch")
		}
	}
	packDir, err := validateKernelPackDir(req.PluginsDir, req.PackSlug, req.AllowOverwrite, true)
	if err != nil {
		return KBGraduateResult{}, err
	}
	manifest := sdk.PluginManifest{
		APIVersion:  "xtwin.io/v1alpha1",
		Name:        req.PackSlug,
		Version:     "0.1.0",
		Kind:        sdk.PluginKindPack,
		Transport:   sdk.TransportDeclarative,
		Description: logger.RedactSecrets(nonEmpty(fallbackTitle, fmt.Sprintf("Graduated skill pack %s", req.PackSlug))),
		SkillFiles:  []string{"SKILL.md"},
		AttachTo:    []string{"*"},
	}
	var mfBuf bytes.Buffer
	enc := yaml.NewEncoder(&mfBuf)
	enc.SetIndent(2)
	if encErr := enc.Encode(manifest); encErr != nil {
		_ = enc.Close()
		return KBGraduateResult{}, errcode.ErrInternal.Wrap(encErr)
	}
	_ = enc.Close()

	manifestPath := filepath.Join(packDir, "plugin.yaml")
	skillPath := filepath.Join(packDir, "SKILL.md")
	skillContent := strings.TrimSpace(logger.RedactSecrets(req.Prompt)) + "\n"
	if err := os.WriteFile(manifestPath, mfBuf.Bytes(), 0o600); err != nil {
		return KBGraduateResult{}, errcode.ErrInternal.Wrap(err)
	}
	if err := os.WriteFile(skillPath, []byte(skillContent), 0o600); err != nil {
		return KBGraduateResult{}, errcode.ErrInternal.Wrap(err)
	}
	return KBGraduateResult{
		VaultID:      req.VaultID,
		NoteID:       req.NoteID,
		RelPath:      req.RelPath,
		PackSlug:     req.PackSlug,
		PackDir:      packDir,
		ManifestPath: manifestPath,
		SkillPath:    skillPath,
	}, nil
}
