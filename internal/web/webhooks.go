package web

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	maxWebhookBodyBytes = 256 * 1024
	headerHubSig256     = "X-Hub-Signature-256"
	headerGitLabToken   = "X-Gitlab-Token"        //nolint:gosec // G101: HTTP header name, not a credential
	headerGitCodeToken  = "X-Gitcode-Token"       //nolint:gosec // G101: HTTP header name, not a credential
	headerXTwinToken    = "X-XTwin-Webhook-Token" //nolint:gosec // G101: HTTP header name, not a credential
)

func (s *Server) handleWebhookIngress(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sourceName := strings.TrimSpace(r.PathValue("source"))
	srcCfg, found := s.lookupWebhookSource(sourceName)
	if !found {
		writeFail(ctx, w, http.StatusNotFound, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("webhook source %q is not configured", sourceName)))
		return
	}

	secretEnv := strings.TrimSpace(srcCfg.SecretEnv)
	secret := ""
	if secretEnv != "" {
		secret = strings.TrimSpace(os.Getenv(secretEnv))
	}
	if secret == "" {
		writeFail(ctx, w, http.StatusUnauthorized, errcode.ErrUnauthorized.WithMsg(fmt.Sprintf("webhook secret env %q is not set", secretEnv)))
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxWebhookBodyBytes)
	rawBody, readErr := io.ReadAll(r.Body)
	if readErr != nil {
		var maxErr *http.MaxBytesError
		if errors.As(readErr, &maxErr) {
			writeFail(ctx, w, http.StatusRequestEntityTooLarge, errcode.ErrParamInvalid.WithMsg("webhook payload exceeds 256 KiB limit"))
			return
		}
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamInvalid.WithMsg("failed reading webhook request body").Wrap(readErr))
		return
	}

	if !VerifyWebhookSignature(secret, rawBody, r.Header) {
		writeFail(ctx, w, http.StatusUnauthorized, errcode.ErrUnauthorized.WithMsg("invalid or missing webhook signature"))
		return
	}

	cfg := s.currentConfig()
	ev, err := NormalizeWebhookPayload(sourceName, srcCfg, rawBody, r.Header, cfg)
	if err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}
	ev.RequestID = logger.RequestIDFromContext(ctx)

	defaultRole := ""
	if cfg != nil {
		defaultRole = cfg.Roles.Default
	}
	targetAgent := firstNonEmptyStr(srcCfg.TargetAgent, defaultRole)
	if strings.EqualFold(strings.TrimSpace(srcCfg.AdmissionMode), config.AdmissionModeObserve) {
		if s.opts.Engine != nil {
			s.opts.Engine.RecordObserveShadow()
		}
		_ = s.opts.Store.RecordAudit(ctx, store.AuditEntry{
			RequestID: ev.RequestID,
			Actor:     ev.ActorID,
			Action:    "event.observe_shadow",
			Target:    targetAgent,
			Status:    "observe_shadow",
			Summary:   fmt.Sprintf("webhook=%s channel=%s reason=webhook.admission_mode=observe", sourceName, ev.Channel),
		})
		writeJSON(ctx, w, http.StatusAccepted, map[string]any{
			"status":       "observe_shadow",
			"source":       sourceName,
			"event_id":     ev.ID,
			"target_agent": targetAgent,
		})
		return
	}

	if s.opts.Dispatcher != nil {
		if subErr := s.opts.Dispatcher.Submit(ctx, nil, ev); subErr != nil {
			writeFail(ctx, w, httpStatusForError(subErr), subErr)
			return
		}
		writeJSON(ctx, w, http.StatusAccepted, map[string]any{
			"status":       "queued",
			"source":       sourceName,
			"event_id":     ev.ID,
			"target_agent": targetAgent,
		})
		return
	}

	res, handleErr := s.opts.Engine.HandleEvent(ctx, ev)
	if handleErr != nil {
		writeFail(ctx, w, httpStatusForError(handleErr), handleErr)
		return
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"status":       res.Status,
		"source":       sourceName,
		"event_id":     ev.ID,
		"target_agent": res.Route.AgentName,
		"result":       res,
	})
}

func (s *Server) lookupWebhookSource(name string) (config.WebhookSourceConfig, bool) {
	cfgSnapshot := s.currentConfig()
	if cfgSnapshot == nil || len(cfgSnapshot.Web.Webhooks) == 0 || name == "" {
		return config.WebhookSourceConfig{}, false
	}
	if cfg, ok := cfgSnapshot.Web.Webhooks[name]; ok {
		return cfg, true
	}
	for k, cfg := range cfgSnapshot.Web.Webhooks {
		if strings.EqualFold(strings.TrimSpace(k), name) {
			return cfg, true
		}
	}
	return config.WebhookSourceConfig{}, false
}

// VerifyWebhookSignature validates X-Hub-Signature-256 HMAC-SHA256, X-Gitlab-Token, X-Gitcode-Token,
// or X-XTwin-Webhook-Token using constant-time comparison.
func VerifyWebhookSignature(secret string, body []byte, h http.Header) bool {
	if secret == "" || h == nil {
		return false
	}
	if hubSig := strings.TrimSpace(h.Get(headerHubSig256)); hubSig != "" {
		const pfx = "sha256="
		if !strings.HasPrefix(strings.ToLower(hubSig), pfx) {
			return false
		}
		gotHex := strings.ToLower(strings.TrimSpace(hubSig[len(pfx):]))
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write(body)
		wantHex := hex.EncodeToString(mac.Sum(nil))
		return len(gotHex) == len(wantHex) && subtle.ConstantTimeCompare([]byte(gotHex), []byte(wantHex)) == 1
	}
	for _, hdrName := range []string{headerGitLabToken, headerGitCodeToken, headerXTwinToken} {
		if tok := strings.TrimSpace(h.Get(hdrName)); tok != "" {
			gotHash := sha256.Sum256([]byte(tok))
			wantHash := sha256.Sum256([]byte(secret))
			return subtle.ConstantTimeCompare(gotHash[:], wantHash[:]) == 1
		}
	}
	return false
}

// NormalizeWebhookPayload converts GitHub, GitLab/GitCode, or generic JSON alert payloads into sdk.Event.
func NormalizeWebhookPayload(source string, srcCfg config.WebhookSourceConfig, rawBody []byte, h http.Header, cfg *config.Config) (sdk.Event, error) {
	var payload map[string]any
	if err := json.Unmarshal(rawBody, &payload); err != nil || payload == nil {
		return sdk.Event{}, errcode.ErrParamInvalid.WithMsg("webhook body must be a valid JSON object")
	}

	ghEvent := strings.ToLower(strings.TrimSpace(h.Get("X-GitHub-Event")))
	glEvent := strings.ToLower(strings.TrimSpace(firstNonEmptyStr(h.Get("X-Gitlab-Event"), h.Get("X-Gitcode-Event"))))
	objKind := scalarStr(payload["object_kind"])

	var (
		summary string
		evID    string
		actor   string
		srcURL  string
		evType  string
	)

	switch {
	case ghEvent != "" || payload["pull_request"] != nil || payload["workflow_run"] != nil || (payload["issue"] != nil && payload["repository"] != nil):
		evID = firstNonEmptyStr(h.Get("X-GitHub-Delivery"), scalarStr(payload["delivery_id"]))
		summary, actor, srcURL, evType = summarizeGitHubWebhook(ghEvent, payload)
	case objKind != "" || glEvent != "":
		evID = firstNonEmptyStr(h.Get("X-Gitlab-Event-UUID"), scalarStr(payload["checkout_sha"]))
		summary, actor, srcURL, evType = summarizeGitLabWebhook(objKind, glEvent, payload)
	default:
		evID = firstNonEmptyStr(scalarStr(payload["id"]), scalarStr(payload["event_id"]))
		summary, actor, srcURL, evType = summarizeGenericAlertWebhook(source, payload)
	}

	if evID == "" {
		sum := sha256.Sum256(rawBody)
		evID = fmt.Sprintf("wh:%s:%s", source, hex.EncodeToString(sum[:8]))
	}
	if actor == "" {
		actor = "webhook:" + source
	}
	chLabel := strings.TrimSpace(srcCfg.ChannelLabel)
	if chLabel == "" {
		chLabel = "webhook"
	}

	meta := map[string]string{
		"webhook_source": source,
		"webhook_type":   evType,
	}
	if srcURL != "" {
		meta[sdk.MetaKeySourceURL] = srcURL
	}

	text := summary
	if target := strings.TrimSpace(srcCfg.TargetAgent); target != "" {
		meta["webhook_target_agent"] = target
		if pfx := lookupAgentRoutePrefix(cfg, target); pfx != "" && !strings.HasPrefix(strings.ToLower(text), strings.ToLower(pfx)+" ") {
			text = pfx + " " + text
		}
	}

	return sdk.Event{
		ID:               evID,
		Channel:          chLabel,
		ActorID:          actor,
		ThreadID:         "webhook:" + source,
		Kind:             "trigger",
		Text:             text,
		UntrustedPayload: string(rawBody),
		Metadata:         meta,
		Timestamp:        time.Now().UTC(),
	}, nil
}

func summarizeGitHubWebhook(ghEvent string, p map[string]any) (summary, actor, srcURL, evType string) {
	repoMap, _ := p["repository"].(map[string]any)
	repoName := firstNonEmptyStr(scalarStr(repoMap["full_name"]), scalarStr(repoMap["name"]))
	senderMap, _ := p["sender"].(map[string]any)
	actor = scalarStr(senderMap["login"])
	action := scalarStr(p["action"])

	switch {
	case ghEvent == "pull_request" || p["pull_request"] != nil:
		evType = "github.pull_request"
		pr, _ := p["pull_request"].(map[string]any)
		num := scalarStr(pr["number"])
		title := scalarStr(pr["title"])
		srcURL = scalarStr(pr["html_url"])
		summary = fmt.Sprintf("[GitHub PR #%s %s] %s (%s)", nonEmptyVal(num, "?"), nonEmptyVal(action, "updated"), nonEmptyVal(title, "PR event"), nonEmptyVal(repoName, "repo"))
	case ghEvent == "issues" || p["issue"] != nil:
		evType = "github.issues"
		iss, _ := p["issue"].(map[string]any)
		num := scalarStr(iss["number"])
		title := scalarStr(iss["title"])
		srcURL = scalarStr(iss["html_url"])
		summary = fmt.Sprintf("[GitHub Issue #%s %s] %s (%s)", nonEmptyVal(num, "?"), nonEmptyVal(action, "updated"), nonEmptyVal(title, "Issue event"), nonEmptyVal(repoName, "repo"))
	case ghEvent == "workflow_run" || p["workflow_run"] != nil:
		evType = "github.workflow_run"
		wf, _ := p["workflow_run"].(map[string]any)
		name := scalarStr(wf["name"])
		conclusion := firstNonEmptyStr(scalarStr(wf["conclusion"]), scalarStr(wf["status"]))
		srcURL = scalarStr(wf["html_url"])
		summary = fmt.Sprintf("[GitHub Workflow %s] %s (%s)", nonEmptyVal(conclusion, nonEmptyVal(action, "event")), nonEmptyVal(name, "workflow"), nonEmptyVal(repoName, "repo"))
	default:
		evType = "github." + nonEmptyVal(ghEvent, "event")
		summary = fmt.Sprintf("[GitHub %s] %s %s", nonEmptyVal(ghEvent, "event"), nonEmptyVal(repoName, "repo"), action)
	}
	return strings.TrimSpace(summary), actor, srcURL, evType
}

func summarizeGitLabWebhook(objKind, glHeader string, p map[string]any) (summary, actor, srcURL, evType string) {
	proj, _ := p["project"].(map[string]any)
	repoName := firstNonEmptyStr(scalarStr(proj["path_with_namespace"]), scalarStr(proj["name"]))
	userMap, _ := p["user"].(map[string]any)
	actor = firstNonEmptyStr(scalarStr(userMap["username"]), scalarStr(p["user_username"]))
	attrs, _ := p["object_attributes"].(map[string]any)
	kind := strings.ToLower(nonEmptyVal(objKind, glHeader))
	srcURL = scalarStr(attrs["url"])

	switch {
	case strings.Contains(kind, "merge_request"):
		evType = "gitlab.merge_request"
		iid := scalarStr(attrs["iid"])
		title := scalarStr(attrs["title"])
		state := firstNonEmptyStr(scalarStr(attrs["action"]), scalarStr(attrs["state"]))
		summary = fmt.Sprintf("[Merge Request !%s %s] %s (%s)", nonEmptyVal(iid, "?"), nonEmptyVal(state, "updated"), nonEmptyVal(title, "MR event"), nonEmptyVal(repoName, "repo"))
	case strings.Contains(kind, "pipeline"):
		evType = "gitlab.pipeline"
		id := scalarStr(attrs["id"])
		status := scalarStr(attrs["status"])
		summary = fmt.Sprintf("[Pipeline #%s %s] %s", nonEmptyVal(id, "?"), nonEmptyVal(status, "event"), nonEmptyVal(repoName, "repo"))
	case strings.Contains(kind, "issue"):
		evType = "gitlab.issue"
		iid := scalarStr(attrs["iid"])
		title := scalarStr(attrs["title"])
		state := firstNonEmptyStr(scalarStr(attrs["action"]), scalarStr(attrs["state"]))
		summary = fmt.Sprintf("[Issue #%s %s] %s (%s)", nonEmptyVal(iid, "?"), nonEmptyVal(state, "updated"), nonEmptyVal(title, "Issue event"), nonEmptyVal(repoName, "repo"))
	default:
		evType = "gitlab." + nonEmptyVal(kind, "event")
		summary = fmt.Sprintf("[Forge %s] %s", nonEmptyVal(kind, "event"), nonEmptyVal(repoName, "repo"))
	}
	return strings.TrimSpace(summary), actor, srcURL, evType
}

func summarizeGenericAlertWebhook(source string, p map[string]any) (summary, actor, srcURL, evType string) {
	evType = "alert.generic"
	title := firstNonEmptyStr(
		scalarStr(p["title"]),
		firstNonEmptyStr(scalarStr(p["alertname"]), firstNonEmptyStr(scalarStr(p["summary"]), scalarStr(p["message"]))),
	)
	sev := scalarStr(p["severity"])
	svc := scalarStr(p["service"])
	srcURL = firstNonEmptyStr(scalarStr(p["url"]), scalarStr(p["generatorURL"]))
	actor = scalarStr(p["actor"])
	parts := []string{fmt.Sprintf("[Webhook %s]", source)}
	if sev != "" {
		parts = append(parts, "severity="+sev)
	}
	if svc != "" {
		parts = append(parts, "service="+svc)
	}
	if title != "" {
		parts = append(parts, title)
	} else {
		parts = append(parts, "alert event")
	}
	return strings.Join(parts, " "), actor, srcURL, evType
}

func lookupAgentRoutePrefix(cfg *config.Config, target string) string {
	if cfg == nil {
		return ""
	}
	if ag, ok := cfg.Agents[target]; ok && strings.TrimSpace(ag.RoutePrefix) != "" {
		return normalizeRoutePfx(ag.RoutePrefix)
	}
	for k, ag := range cfg.Agents {
		if strings.EqualFold(strings.TrimSpace(k), target) && strings.TrimSpace(ag.RoutePrefix) != "" {
			return normalizeRoutePfx(ag.RoutePrefix)
		}
	}
	return ""
}

func normalizeRoutePfx(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if !strings.HasPrefix(s, "/") {
		return "/" + s
	}
	return s
}

func scalarStr(v any) string {
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val)
	case float64:
		return fmt.Sprintf("%.0f", val)
	case json.Number:
		return strings.TrimSpace(val.String())
	case int:
		return fmt.Sprintf("%d", val)
	case int64:
		return fmt.Sprintf("%d", val)
	default:
		return ""
	}
}

func nonEmptyVal(a, fallback string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return fallback
}
