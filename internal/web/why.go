package web

import (
	"net/http"
	"strings"

	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func (s *Server) handleWhyTrace(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ref := strings.TrimSpace(r.PathValue("ref"))
	if ref == "" {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamMissing.WithMsg("causal ref is required"))
		return
	}
	trace, err := s.opts.Store.TraceWhy(ctx, ref)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"ref":             trace.Ref,
		"request_ids":     trace.RequestIDs,
		"tasks":           trace.Tasks,
		"approvals":       trace.Approvals,
		"effects":         trace.Effects,
		"kb_hits":         trace.KBHits,
		"usage":           trace.Usage,
		"inbound_dedup":   trace.InboundDedup,
		"deferred_events": trace.DeferredEvents,
		"audits":          trace.Audits,
		"timeline":        trace.Timeline,
		"summary":         trace.Summary,
	})
}

func (s *Server) handleRouteDryRun(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req struct {
		Channel        string `json:"channel"`
		ThreadID       string `json:"thread_id"`
		ThreadName     string `json:"thread_name"`
		ChatType       string `json:"chat_type"`
		ActorID        string `json:"actor_id"`
		Text           string `json:"text"`
		QuotedText     string `json:"quoted_text"`
		LiveClassifier bool   `json:"live_classifier"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}

	meta := map[string]string{}
	if strings.TrimSpace(req.ChatType) != "" {
		meta[sdk.MetaKeyChatType] = strings.TrimSpace(req.ChatType)
	}
	if strings.TrimSpace(req.ThreadName) != "" {
		meta[sdk.MetaKeyThreadName] = strings.TrimSpace(req.ThreadName)
	}
	if strings.TrimSpace(req.QuotedText) != "" {
		meta[sdk.MetaKeyQuotedText] = req.QuotedText
	}
	ev := sdk.Event{
		Channel:  strings.TrimSpace(req.Channel),
		ThreadID: strings.TrimSpace(req.ThreadID),
		ActorID:  strings.TrimSpace(req.ActorID),
		Text:     req.Text,
		Metadata: meta,
	}

	cfg := s.currentConfig()
	cfgCopy := *cfg
	var classifier intake.IntentClassifier
	if req.LiveClassifier && cfgCopy.Admission.Classifier.Enabled {
		classifier = intake.NewHTTPIntentClassifier(cfgCopy.Admission.Classifier)
	}
	res, err := intake.EvaluateRouteDryRun(ctx, cfgCopy, s.opts.Engine.Router(), s.currentHost(), classifier, ev)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	payload := map[string]any{
		"allowed":            res.Allowed,
		"decision":           res.Decision,
		"matched_layer":      res.MatchedLayer,
		"matched_rule":       res.MatchedRule,
		"reason":             res.Reason,
		"target_agent":       res.TargetAgent,
		"mode":               res.Mode,
		"admission_mode":     res.AdmissionMode,
		"observe_shadow":     res.ObserveShadow,
		"owner_allowed":      res.OwnerAllowed,
		"explicit_addressed": res.ExplicitAddressed,
		"route":              res.Route,
		"latency_us":         res.LatencyUS,
	}
	if res.Stage2Intent != nil {
		payload["stage2_intent"] = res.Stage2Intent
	}
	writeJSON(ctx, w, http.StatusOK, payload)
}
