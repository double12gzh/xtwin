package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/double12gzh/xtwin/internal/scheduler"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func (s *Server) handleJobsList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.opts.Scheduler == nil {
		writeJSON(ctx, w, http.StatusOK, map[string]any{"enabled": false, "jobs": []any{}})
		return
	}
	jobs := s.opts.Scheduler.List()
	cfg := s.currentConfig()
	enabled := cfg != nil && cfg.Scheduler.Enabled
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"enabled": enabled,
		"jobs":    jobs,
	})
}

func (s *Server) handleJobRun(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.opts.Scheduler == nil {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrConfigInvalid.WithMsg("scheduler is not initialized"))
		return
	}
	name := strings.TrimSpace(r.PathValue("name"))
	var req struct {
		DryRun bool `json:"dry_run"`
	}
	_ = decodeJSONBody(r, &req)
	res, err := s.opts.Scheduler.RunOnce(ctx, name, req.DryRun)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{"result": res})
}

func (s *Server) handleEffectsList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	limit := parseLimit(r.URL.Query().Get("limit"), 50, 200)
	items, err := s.opts.Store.ListEffects(ctx, status, limit)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	if items == nil {
		items = []store.Effect{}
	}
	outStatus := strings.ToLower(status)
	if outStatus == "" {
		outStatus = store.EffectFilterAll
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"status":    outStatus,
		"count":     len(items),
		"limit":     limit,
		"truncated": len(items) == limit,
		"items":     items,
	})
}

func (s *Server) handleEffectReconcile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	effectID := strings.TrimSpace(r.PathValue("id"))
	var req struct {
		To       string `json:"to"`
		Evidence string `json:"evidence"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}
	actor := s.principalFromRequest(r)

	eff, err := s.opts.Store.ReconcileEffect(ctx, effectID, req.To, req.Evidence, actor)
	if err != nil {
		statusCode := httpStatusForError(err)
		toNorm := strings.ToLower(strings.TrimSpace(req.To))
		if (toNorm == store.EffectStatusSucceeded || toNorm == store.EffectStatusDropped) &&
			strings.TrimSpace(req.Evidence) != "" &&
			errors.Is(err, errcode.ErrParamInvalid) {
			statusCode = http.StatusConflict
		}
		writeFail(ctx, w, statusCode, err)
		return
	}

	_ = s.opts.Store.RecordAudit(ctx, store.AuditEntry{
		RequestID: logger.RequestIDFromContext(ctx),
		Actor:     eff.ReconciledBy,
		Action:    "effect.reconcile",
		Target:    eff.ID,
		Status:    "ok",
		Summary:   fmt.Sprintf("reconciled effect %s to %s: %s", eff.ID, eff.Status, logger.RedactSecrets(eff.ReconcileEvidence)),
	})

	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"effect": eff,
	})
}

func (s *Server) handleDeferredList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	status := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status")))
	if status == "" {
		status = store.DeferredStatusPending
	}
	limit := parseLimit(r.URL.Query().Get("limit"), 50, 200)
	var (
		items []store.DeferredEvent
		err   error
	)
	switch status {
	case store.DeferredStatusPending:
		items, err = s.opts.Store.ListPendingDeferredEvents(ctx, limit)
	case store.DeferredStatusDeadLetter:
		items, err = s.opts.Store.ListDeadLetterDeferredEvents(ctx, limit)
	default:
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported deferred status %q", status)))
		return
	}
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	if items == nil {
		items = []store.DeferredEvent{}
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"status":    status,
		"count":     len(items),
		"limit":     limit,
		"truncated": len(items) == limit,
		"items":     items,
	})
}

func (s *Server) handleDeferredReplay(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req struct {
		DryRun bool `json:"dry_run"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}

	var (
		res sdk.JobResult
		err error
	)
	if s.opts.Scheduler != nil {
		res, err = s.opts.Scheduler.RunOnce(ctx, scheduler.JobDeferredReplayer, req.DryRun)
	} else {
		job := scheduler.NewDeferredReplayerJob(s.currentConfig(), s.opts.Store, s.currentHost(), func(runCtx context.Context, ev sdk.Event) error {
			_, handleErr := s.opts.Engine.HandleEvent(runCtx, ev)
			return handleErr
		})
		res, err = job.Run(ctx, req.DryRun)
		if res.JobName == "" {
			res.JobName = scheduler.JobDeferredReplayer
		}
	}
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}

	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"dry_run":  req.DryRun,
		"checked":  res.Checked,
		"replayed": res.Changed,
		"result":   res,
	})
}

func (s *Server) handleScheduledActionsList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	status := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status")))
	switch status {
	case "", store.ScheduledActionStatusPending, store.ScheduledActionStatusConsumed,
		store.ScheduledActionStatusCancelled, store.ScheduledActionStatusFailed, store.ScheduledActionStatusExpired:
	default:
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported scheduled action status %q", status)))
		return
	}
	limit := parseLimit(r.URL.Query().Get("limit"), 50, 200)
	items, err := s.opts.Store.ListScheduledActions(ctx, status, limit)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	if items == nil {
		items = []store.ScheduledAction{}
	}
	outStatus := status
	if outStatus == "" {
		outStatus = store.EffectFilterAll
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"status":    outStatus,
		"count":     len(items),
		"limit":     limit,
		"truncated": len(items) == limit,
		"items":     items,
	})
}

func (s *Server) handleScheduledActionCancel(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamMissing.WithMsg("scheduled action id is required"))
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}
	actor := s.principalFromRequest(r)
	act, err := s.opts.Store.CancelScheduledAction(ctx, id, actor)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	summary := fmt.Sprintf("cancelled scheduled action %s (%s) via web console", act.ID, act.TargetAgent)
	if reason := strings.TrimSpace(req.Reason); reason != "" {
		summary = fmt.Sprintf("%s: %s", summary, logger.RedactSecrets(reason))
	}
	_ = s.opts.Store.RecordAudit(ctx, store.AuditEntry{
		RequestID: logger.RequestIDFromContext(ctx),
		Actor:     actor,
		Action:    "scheduled_action.cancel",
		Target:    act.ID,
		Status:    "ok",
		Summary:   summary,
	})
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"action": act,
	})
}
