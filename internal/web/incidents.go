package web

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/internal/adapters/feishu"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/scheduler"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// Incident codes returned by GET /api/v1/incidents.
	IncidentCodeBudgetExceeded     = "budget_exceeded"
	IncidentCodeBudgetWarning      = "budget_warning"
	IncidentCodeOutboxFailures     = "outbox_failures"
	IncidentCodeChannelAuthExpired = "channel_auth_expired"
	IncidentCodeChannelUnhealthy   = "channel_unhealthy"

	// Incident severities.
	IncidentSeverityDanger  = "danger"
	IncidentSeverityWarning = "warning"

	// Action IDs accepted by POST /api/v1/incidents/actions.
	IncidentActionReplayOutbox        = "replay_outbox"
	IncidentActionBumpBudget20Pct     = "bump_budget_20pct"
	IncidentActionSwitchFallbackModel = "switch_fallback_model"

	incidentConfirmSigDomain     = "incident-confirm-v1:"
	incidentConfirmTTL           = 5 * time.Minute
	incidentDefaultBudgetWarnPct = 80.0
	incidentBudgetBumpMultiplier = 1.20
	incidentOutboxStallThreshold = 5 * time.Minute
	incidentChannelProbeTimeout  = 2 * time.Second
	incidentDefaultAlertCooldown = 1 * time.Hour
	incidentMaxRootCauseRunes    = 180
	incidentMaxRootCauseSamples  = 3
	incidentListLimit            = 200
)

// IncidentAction describes one audited self-healing action offered for an incident.
type IncidentAction struct {
	ID              string `json:"id"`
	Label           string `json:"label"`
	Description     string `json:"description,omitempty"`
	RequiresConfirm bool   `json:"requires_confirm,omitempty"`
	Danger          bool   `json:"danger,omitempty"`
	TargetModel     string `json:"target_model,omitempty"`
}

// Incident describes one deduplicated, human-readable runtime/store/config incident.
type Incident struct {
	ID              string           `json:"id"`
	Code            string           `json:"code"`
	Severity        string           `json:"severity"`
	Category        string           `json:"category"`
	Title           string           `json:"title"`
	Summary         string           `json:"summary"`
	Guidance        string           `json:"guidance,omitempty"`
	Source          string           `json:"source,omitempty"`
	Count           int              `json:"count,omitempty"`
	CooldownKey     string           `json:"cooldown_key,omitempty"`
	OwnerDMEligible bool             `json:"owner_dm_eligible"`
	DetectedAt      string           `json:"detected_at"`
	Details         map[string]any   `json:"details,omitempty"`
	Actions         []IncidentAction `json:"actions,omitempty"`
}

type incidentActionRequest struct {
	Action       string `json:"action"`
	IncidentID   string `json:"incident_id,omitempty"`
	TargetModel  string `json:"target_model,omitempty"`
	Confirmed    bool   `json:"confirmed,omitempty"`
	ConfirmToken string `json:"confirm_token,omitempty"`
}

type incidentConfirmClaims struct {
	Action      string `json:"act"`
	Fingerprint string `json:"fp"`
	ExpUnix     int64  `json:"exp"`
}

type feishuHealthSnapshotter interface {
	HealthSnapshot() feishu.StreamHealthSnapshot
}

func (s *Server) handleIncidentsList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	baseCfg := s.currentConfig()
	if baseCfg == nil {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrConfigInvalid.WithMsg("workspace config is not initialized"))
		return
	}

	now := time.Now().UTC()
	effCfg := s.effectiveCapabilitiesConfig(baseCfg)
	incidents := s.collectIncidents(ctx, effCfg, now)

	dangerCount := 0
	warningCount := 0
	for _, inc := range incidents {
		if inc.Severity == IncidentSeverityDanger {
			dangerCount++
		} else {
			warningCount++
		}
	}

	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"count": len(incidents),
		"counts": map[string]int{
			"total":   len(incidents),
			"danger":  dangerCount,
			"warning": warningCount,
		},
		"incidents":  incidents,
		"checked_at": now.Format(time.RFC3339),
	})
}

func (s *Server) collectIncidents(ctx context.Context, effCfg *config.Config, now time.Time) []Incident {
	collected := make([]Incident, 0, 4)

	if budgetInc, ok := s.detectBudgetIncident(ctx, effCfg, now); ok {
		collected = append(collected, budgetInc)
	}
	if outboxInc, ok := s.detectOutboxIncident(ctx, now); ok {
		collected = append(collected, outboxInc)
	}
	collected = append(collected, s.detectChannelIncidents(ctx, now)...)

	// Deduplicate by incident ID and annotate Owner DM cooldown eligibility (read-only).
	seen := make(map[string]struct{}, len(collected))
	out := make([]Incident, 0, len(collected))
	cooldown := incidentDefaultAlertCooldown
	if effCfg != nil {
		cooldown = config.ParseDurationOr(effCfg.Scheduler.AlertCooldown, incidentDefaultAlertCooldown)
	}
	var cooldownStore store.AlertCooldownStore
	if cs, ok := s.opts.Store.(store.AlertCooldownStore); ok && !store.IsNil(cs) {
		cooldownStore = cs
	}

	for _, inc := range collected {
		if _, dup := seen[inc.ID]; dup {
			continue
		}
		seen[inc.ID] = struct{}{}
		inc.Summary = logger.RedactSecrets(inc.Summary)
		inc.Guidance = logger.RedactSecrets(inc.Guidance)
		inc.OwnerDMEligible = true
		if cooldownStore != nil && strings.TrimSpace(inc.CooldownKey) != "" {
			if should, err := cooldownStore.ShouldSendAlert(ctx, inc.CooldownKey, cooldown); err == nil {
				inc.OwnerDMEligible = should
			}
		}
		out = append(out, inc)
	}

	sort.SliceStable(out, func(i, j int) bool {
		ri := incidentSeverityRank(out[i].Severity)
		rj := incidentSeverityRank(out[j].Severity)
		if ri != rj {
			return ri > rj
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func incidentSeverityRank(sev string) int {
	if sev == IncidentSeverityDanger {
		return 2
	}
	return 1
}

func (s *Server) detectBudgetIncident(ctx context.Context, effCfg *config.Config, now time.Time) (Incident, bool) {
	if effCfg == nil || effCfg.Budget.MonthlyLimitUSD <= 0 {
		return Incident{}, false
	}
	warnPct := effCfg.Budget.WarnPercent
	if warnPct <= 0 {
		warnPct = incidentDefaultBudgetWarnPct
	}
	sum, err := s.opts.Store.MonthlyUsageSummary(ctx, "", effCfg.Budget.MonthlyLimitUSD, warnPct)
	if err != nil {
		return Incident{}, false
	}

	limit := effCfg.Budget.MonthlyLimitUSD
	exceeded := sum.TotalCostUSD >= limit || sum.RiskLevel == store.BudgetRiskDanger
	warning := !exceeded && (sum.UsedPercent >= warnPct || sum.RiskLevel == store.BudgetRiskWarning)
	if !exceeded && !warning {
		return Incident{}, false
	}

	nextLimit := roundUSD(limit * incidentBudgetBumpMultiplier)
	actions := []IncidentAction{
		{
			ID:              IncidentActionBumpBudget20Pct,
			Label:           "Bump Budget +20%",
			Description:     fmt.Sprintf("Raise monthly_limit_usd from $%.2f to $%.2f in config.local.yaml", limit, nextLimit),
			RequiresConfirm: true,
			Danger:          false,
		},
	}
	if fb, hasFB := resolveDefaultFallbackModel(effCfg); hasFB {
		actions = append(actions, IncidentAction{
			ID:          IncidentActionSwitchFallbackModel,
			Label:       fmt.Sprintf("Switch to %s", fb.Model),
			Description: fmt.Sprintf("Switch active executor model overlay to fallback %s in config.local.yaml", fb.Model),
			TargetModel: fb.Model,
		})
	}

	details := map[string]any{
		"month":               sum.Month,
		"total_cost_usd":      roundUSD(sum.TotalCostUSD),
		"monthly_limit_usd":   roundUSD(limit),
		"proposed_limit_usd":  nextLimit,
		"used_percent":        math.Round(sum.UsedPercent*10) / 10,
		"projected_month_usd": roundUSD(sum.ProjectedMonthUSD),
		"hard_stop":           effCfg.Budget.HardStop,
		"current_model":       strings.TrimSpace(effCfg.Executor.Model),
	}

	if exceeded {
		hardStopNote := ""
		if effCfg.Budget.HardStop {
			hardStopNote = " (hard-stop circuit breaker active)"
		}
		return Incident{
			ID:          "budget:exceeded",
			Code:        IncidentCodeBudgetExceeded,
			Severity:    IncidentSeverityDanger,
			Category:    "budget",
			Title:       "Monthly token budget limit exceeded",
			Summary:     fmt.Sprintf("Monthly spend $%.2f reached limit $%.2f (%.1f%%)%s.", sum.TotalCostUSD, limit, sum.UsedPercent, hardStopNote),
			Guidance:    "Temporarily raise the monthly budget limit by 20% or switch to a configured fallback economy model.",
			Source:      "budget",
			CooldownKey: "incident:budget_exceeded:" + sum.Month,
			DetectedAt:  now.Format(time.RFC3339),
			Details:     details,
			Actions:     actions,
		}, true
	}

	return Incident{
		ID:          "budget:warning",
		Code:        IncidentCodeBudgetWarning,
		Severity:    IncidentSeverityWarning,
		Category:    "budget",
		Title:       "Monthly token budget approaching limit",
		Summary:     fmt.Sprintf("Monthly spend $%.2f is at %.1f%% of the $%.2f limit (projected $%.2f).", sum.TotalCostUSD, sum.UsedPercent, limit, sum.ProjectedMonthUSD),
		Guidance:    "Consider raising the monthly limit by 20% or switching to a lower-cost fallback model before hard-stop triggers.",
		Source:      "budget",
		CooldownKey: "incident:budget_warning:" + sum.Month,
		DetectedAt:  now.Format(time.RFC3339),
		Details:     details,
		Actions:     actions,
	}, true
}

func (s *Server) detectOutboxIncident(ctx context.Context, now time.Time) (Incident, bool) {
	uncertainEffects, err := s.opts.Store.ListEffects(ctx, store.EffectFilterUncertain, incidentListLimit)
	if err != nil {
		return Incident{}, false
	}
	deadDeferred, _ := s.opts.Store.ListDeadLetterDeferredEvents(ctx, incidentListLimit)
	pendingDeferred, _ := s.opts.Store.ListPendingDeferredEvents(ctx, incidentListLimit)

	failCount := len(uncertainEffects) + len(deadDeferred)
	if failCount == 0 {
		return Incident{}, false
	}

	severity := IncidentSeverityWarning
	unknownCount := 0
	stalledRunning := 0
	causes := make([]string, 0, incidentMaxRootCauseSamples)
	seenCause := make(map[string]struct{})
	addCause := func(raw string) {
		if len(causes) >= incidentMaxRootCauseSamples {
			return
		}
		clean := truncateSnippet(logger.RedactSecrets(strings.TrimSpace(raw)), incidentMaxRootCauseRunes)
		if clean == "" {
			return
		}
		if _, dup := seenCause[clean]; dup {
			return
		}
		seenCause[clean] = struct{}{}
		causes = append(causes, clean)
	}

	for _, eff := range uncertainEffects {
		if eff.Status == store.EffectStatusUnknown {
			unknownCount++
			severity = IncidentSeverityDanger
		} else if eff.Status == store.EffectStatusRunning {
			if ts, parseErr := time.Parse(time.RFC3339, strings.TrimSpace(eff.UpdatedAt)); parseErr == nil && now.Sub(ts.UTC()) >= incidentOutboxStallThreshold {
				stalledRunning++
				severity = IncidentSeverityDanger
			}
		}
		rootCause := extractEffectRootCause(eff)
		addCause(fmt.Sprintf("%s (%s): %s", eff.EffectKind, eff.Status, rootCause))
	}
	for _, df := range deadDeferred {
		severity = IncidentSeverityDanger
		reason := strings.TrimSpace(df.DeferReason)
		if reason == "" {
			reason = "exceeded max replay attempts"
		}
		addCause(fmt.Sprintf("%s dead-letter: %s", df.Source, reason))
	}

	summary := fmt.Sprintf("%d failed/stuck outbox item(s) detected", failCount)
	if len(causes) > 0 {
		summary += " — " + strings.Join(causes, "; ")
	}

	return Incident{
		ID:          "outbox:failures",
		Code:        IncidentCodeOutboxFailures,
		Severity:    severity,
		Category:    "outbox",
		Title:       "Outbox delivery failures require attention",
		Summary:     summary,
		Guidance:    "Replay failed/stuck outbox effects to reconcile uncertain entries for safe retry and drain pending deferred deliveries.",
		Source:      "outbox",
		Count:       failCount,
		CooldownKey: "incident:outbox_failures",
		DetectedAt:  now.Format(time.RFC3339),
		Details: map[string]any{
			"failure_count":        failCount,
			"uncertain_effects":    len(uncertainEffects),
			"unknown_effects":      unknownCount,
			"stalled_running":      stalledRunning,
			"dead_letter_deferred": len(deadDeferred),
			"pending_deferred":     len(pendingDeferred),
			"root_causes":          causes,
		},
		Actions: []IncidentAction{
			{
				ID:          IncidentActionReplayOutbox,
				Label:       "Replay Failed Outbox",
				Description: "Reconcile stuck/failed outbox effects for retry and replay pending deferred events.",
			},
		},
	}, true
}

func extractEffectRootCause(eff store.Effect) string {
	raw := strings.TrimSpace(eff.ResultJSON)
	if raw != "" {
		var parsed map[string]any
		if json.Unmarshal([]byte(raw), &parsed) == nil {
			for _, key := range []string{"error", "err", "message", "msg", "reason", "detail"} {
				if v, ok := parsed[key].(string); ok && strings.TrimSpace(v) != "" {
					return strings.TrimSpace(v)
				}
			}
		}
		return raw
	}
	if strings.TrimSpace(eff.ReconcileEvidence) != "" {
		return strings.TrimSpace(eff.ReconcileEvidence)
	}
	return fmt.Sprintf("attempt %d/%d stuck in %s", eff.AttemptCount, eff.MaxAttempts, eff.Status)
}

func (s *Server) detectChannelIncidents(ctx context.Context, now time.Time) []Incident {
	host := s.currentHost()
	if host == nil {
		return nil
	}
	channels := host.Channels()
	if len(channels) == 0 {
		return nil
	}
	sort.Slice(channels, func(i, j int) bool {
		return channels[i].Name() < channels[j].Name()
	})

	out := make([]Incident, 0, len(channels))
	for _, ch := range channels {
		chName := strings.TrimSpace(ch.Name())
		if chName == "" {
			continue
		}

		// Prefer zero-subprocess in-memory stream health snapshot when available (e.g. Feishu lark-cli monitor).
		if snapProvider, ok := ch.(feishuHealthSnapshotter); ok {
			snap := snapProvider.HealthSnapshot()
			if snap.AuthExpired {
				detail := strings.TrimSpace(snap.LastError)
				if detail == "" {
					detail = "Feishu stream reported expired or invalid credentials."
				}
				guidance := strings.TrimSpace(snap.ActionHint)
				if guidance == "" {
					guidance = "Run 'lark-cli auth login --recommend' to refresh Feishu authorization, then let the stream reconnect."
				}
				out = append(out, Incident{
					ID:          "channel:" + chName,
					Code:        IncidentCodeChannelAuthExpired,
					Severity:    IncidentSeverityDanger,
					Category:    "channel",
					Title:       fmt.Sprintf("%s authorization expired", displayChannelName(chName)),
					Summary:     detail,
					Guidance:    guidance,
					Source:      chName,
					CooldownKey: "incident:channel_auth_expired:" + chName,
					DetectedAt:  now.Format(time.RFC3339),
					Details: map[string]any{
						"channel":        chName,
						"connected":      snap.Connected,
						"auth_expired":   true,
						"active_streams": snap.ActiveStreams,
						"rotation_count": snap.RotationCount,
					},
				})
				continue
			}
			if snap.State == sdk.HealthDanger || snap.State == sdk.HealthWarning {
				detail := strings.TrimSpace(snap.LastError)
				if detail == "" {
					detail = fmt.Sprintf("%s event stream is unhealthy.", displayChannelName(chName))
				}
				guidance := strings.TrimSpace(snap.ActionHint)
				if guidance == "" {
					guidance = fmt.Sprintf("Inspect %s stream logs and verify connectivity or credentials via Doctor.", displayChannelName(chName))
				}
				out = append(out, Incident{
					ID:          "channel:" + chName,
					Code:        IncidentCodeChannelUnhealthy,
					Severity:    incidentSeverityFromHealth(snap.State),
					Category:    "channel",
					Title:       fmt.Sprintf("%s stream unhealthy", displayChannelName(chName)),
					Summary:     detail,
					Guidance:    guidance,
					Source:      chName,
					CooldownKey: "incident:channel_unhealthy:" + chName,
					DetectedAt:  now.Format(time.RFC3339),
					Details: map[string]any{
						"channel":        chName,
						"connected":      snap.Connected,
						"auth_expired":   false,
						"active_streams": snap.ActiveStreams,
						"rotation_count": snap.RotationCount,
					},
				})
				continue
			}
		}

		// Fallback to bounded channel Health(ctx) probe for all other channel adapters (DingTalk, Telegram, L2/L3).
		probeCtx, cancel := context.WithTimeout(ctx, incidentChannelProbeTimeout)
		rep := ch.Health(probeCtx)
		cancel()

		if rep.State != sdk.HealthDanger && rep.State != sdk.HealthWarning {
			continue
		}
		detail := logger.RedactSecrets(strings.TrimSpace(rep.Detail))
		if detail == "" {
			detail = fmt.Sprintf("%s reported %s health state.", displayChannelName(chName), rep.State)
		}
		hint := logger.RedactSecrets(strings.TrimSpace(rep.ActionHint))
		if isChannelAuthExpired(rep.Detail, rep.ActionHint) {
			if hint == "" {
				hint = fmt.Sprintf("Re-authorize the %s channel credentials and verify health in Doctor.", displayChannelName(chName))
			}
			out = append(out, Incident{
				ID:          "channel:" + chName,
				Code:        IncidentCodeChannelAuthExpired,
				Severity:    IncidentSeverityDanger,
				Category:    "channel",
				Title:       fmt.Sprintf("%s authorization expired", displayChannelName(chName)),
				Summary:     detail,
				Guidance:    hint,
				Source:      chName,
				CooldownKey: "incident:channel_auth_expired:" + chName,
				DetectedAt:  now.Format(time.RFC3339),
				Details: map[string]any{
					"channel":      chName,
					"health_state": string(rep.State),
					"auth_expired": true,
				},
			})
			continue
		}

		if hint == "" {
			hint = fmt.Sprintf("Check %s connectivity and configuration in Doctor or Capabilities.", displayChannelName(chName))
		}
		out = append(out, Incident{
			ID:          "channel:" + chName,
			Code:        IncidentCodeChannelUnhealthy,
			Severity:    incidentSeverityFromHealth(rep.State),
			Category:    "channel",
			Title:       fmt.Sprintf("%s stream unhealthy", displayChannelName(chName)),
			Summary:     detail,
			Guidance:    hint,
			Source:      chName,
			CooldownKey: "incident:channel_unhealthy:" + chName,
			DetectedAt:  now.Format(time.RFC3339),
			Details: map[string]any{
				"channel":      chName,
				"health_state": string(rep.State),
				"auth_expired": false,
			},
		})
	}
	return out
}

func isChannelAuthExpired(detail, hint string) bool {
	if feishu.IsAuthExpiredError(detail) {
		return true
	}
	combined := strings.ToLower(detail + " " + hint)
	for _, marker := range []string{
		"not authenticated",
		"auth login",
		"token expired",
		"oauth expired",
		"oauth revoked",
		"refresh_token expired",
		"invalid token",
		"unauthorized",
	} {
		if strings.Contains(combined, marker) {
			return true
		}
	}
	return false
}

func incidentSeverityFromHealth(st sdk.HealthState) string {
	if st == sdk.HealthDanger {
		return IncidentSeverityDanger
	}
	return IncidentSeverityWarning
}

func displayChannelName(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "feishu":
		return "Feishu"
	case "dingtalk":
		return "DingTalk"
	case "telegram":
		return "Telegram"
	default:
		if name == "" {
			return "Channel"
		}
		return strings.ToUpper(name[:1]) + name[1:]
	}
}

func (s *Server) handleIncidentAction(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	baseCfg := s.currentConfig()
	if baseCfg == nil {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrConfigInvalid.WithMsg("workspace config is not initialized"))
		return
	}

	var req incidentActionRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}

	action := strings.ToLower(strings.TrimSpace(req.Action))
	actor := s.principalFromRequest(r)

	switch action {
	case IncidentActionReplayOutbox:
		s.executeIncidentReplayOutbox(ctx, w, actor)
	case IncidentActionBumpBudget20Pct:
		s.executeIncidentBumpBudget(ctx, w, baseCfg, actor, req)
	case IncidentActionSwitchFallbackModel:
		s.executeIncidentSwitchFallbackModel(ctx, w, baseCfg, actor, req)
	default:
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported incident action %q", req.Action)))
	}
}

func (s *Server) executeIncidentReplayOutbox(ctx context.Context, w http.ResponseWriter, actor string) {
	uncertain, err := s.opts.Store.ListEffects(ctx, store.EffectFilterUncertain, incidentListLimit)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}

	reconciledIDs := make([]string, 0, len(uncertain))
	skipped := 0
	for _, eff := range uncertain {
		if _, recErr := s.opts.Store.ReconcileEffect(
			ctx,
			eff.ID,
			store.EffectStatusDropped,
			"reconciled for retry via incident action replay_outbox",
			actor,
		); recErr != nil {
			skipped++
			continue
		}
		reconciledIDs = append(reconciledIDs, eff.ID)
	}

	replayedDeferred := 0
	pendingDeferred, defErr := s.opts.Store.ListPendingDeferredEvents(ctx, incidentListLimit)
	if defErr == nil && len(pendingDeferred) > 0 {
		var jobRes sdk.JobResult
		if s.opts.Scheduler != nil {
			jobRes, _ = s.opts.Scheduler.RunOnce(ctx, scheduler.JobDeferredReplayer, false)
		} else {
			job := scheduler.NewDeferredReplayerJob(s.currentConfig(), s.opts.Store, s.currentHost(), func(runCtx context.Context, ev sdk.Event) error {
				_, handleErr := s.opts.Engine.HandleEvent(runCtx, ev)
				return handleErr
			})
			jobRes, _ = job.Run(ctx, false)
		}
		replayedDeferred = jobRes.Changed
	}

	summary := fmt.Sprintf("reconciled %d stuck/failed outbox effect(s) for retry and replayed %d deferred event(s)", len(reconciledIDs), replayedDeferred)
	_ = s.opts.Store.RecordAudit(ctx, store.AuditEntry{
		RequestID: logger.RequestIDFromContext(ctx),
		Actor:     actor,
		Action:    "incident.replay_outbox",
		Target:    "outbox",
		Status:    "ok",
		Summary:   summary,
	})

	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"action":             IncidentActionReplayOutbox,
		"status":             "ok",
		"reconciled_effects": len(reconciledIDs),
		"skipped_effects":    skipped,
		"replayed_deferred":  replayedDeferred,
		"effect_ids":         reconciledIDs,
		"summary":            summary,
	})
}

func (s *Server) executeIncidentBumpBudget(ctx context.Context, w http.ResponseWriter, baseCfg *config.Config, actor string, req incidentActionRequest) {
	s.capWriteMu.Lock()
	defer s.capWriteMu.Unlock()

	_, overlayDir, err := resolveWorkspacePathsForWrite(baseCfg)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	effCfg := s.effectiveCapabilitiesConfig(baseCfg)
	oldLimit := effCfg.Budget.MonthlyLimitUSD
	if oldLimit <= 0 {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrConfigInvalid.WithMsg("budget.monthly_limit_usd is not configured; set a monthly budget first"))
		return
	}
	newLimit := roundUSD(oldLimit * incidentBudgetBumpMultiplier)
	if newLimit <= oldLimit {
		newLimit = roundUSD(oldLimit + 0.01)
	}

	fp := computeIncidentConfirmFingerprint(IncidentActionBumpBudget20Pct, fmt.Sprintf("%.2f->%.2f", oldLimit, newLimit))
	if tok := strings.TrimSpace(req.ConfirmToken); tok != "" {
		if verifyErr := s.verifyIncidentConfirmToken(tok, IncidentActionBumpBudget20Pct, fp); verifyErr != nil {
			writeFail(ctx, w, httpStatusForError(verifyErr), verifyErr)
			return
		}
	} else if !req.Confirmed {
		exp := time.Now().UTC().Add(incidentConfirmTTL)
		token := s.mintIncidentConfirmToken(IncidentActionBumpBudget20Pct, fp, exp)
		reason := fmt.Sprintf("raising monthly_limit_usd by 20%% ($%.2f -> $%.2f) requires explicit operator confirmation", oldLimit, newLimit)
		s.writeConfirmationRequired(ctx, w, reason, token, exp)
		return
	}

	overlayPath := filepath.Join(overlayDir, localOverlayFilename)
	if overlayErr := updateLocalOverlayYAML(overlayPath, func(root *yaml.Node) error {
		budgetNode := yamlEnsureMapping(root, "budget")
		yamlSetFloat(budgetNode, "monthly_limit_usd", newLimit)
		return nil
	}); overlayErr != nil {
		writeFail(ctx, w, httpStatusForError(overlayErr), overlayErr)
		return
	}

	summary := fmt.Sprintf("raised budget.monthly_limit_usd by 20%% ($%.2f -> $%.2f) in %s", oldLimit, newLimit, localOverlayFilename)
	_ = s.opts.Store.RecordAudit(ctx, store.AuditEntry{
		RequestID: logger.RequestIDFromContext(ctx),
		Actor:     actor,
		Action:    "incident.bump_budget_20pct",
		Target:    "budget",
		Status:    "ok",
		Summary:   summary,
	})

	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"action":             IncidentActionBumpBudget20Pct,
		"status":             "ok",
		"previous_limit_usd": oldLimit,
		"new_limit_usd":      newLimit,
		"applied_files":      []string{localOverlayFilename},
		"reload_required":    true,
		"summary":            summary,
	})
}

func (s *Server) executeIncidentSwitchFallbackModel(ctx context.Context, w http.ResponseWriter, baseCfg *config.Config, actor string, req incidentActionRequest) {
	s.capWriteMu.Lock()
	defer s.capWriteMu.Unlock()

	_, overlayDir, err := resolveWorkspacePathsForWrite(baseCfg)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	effCfg := s.effectiveCapabilitiesConfig(baseCfg)
	selected, resolveErr := resolveValidatedFallbackModel(effCfg, req.TargetModel)
	if resolveErr != nil {
		writeFail(ctx, w, httpStatusForError(resolveErr), resolveErr)
		return
	}

	prevModel := strings.TrimSpace(effCfg.Executor.Model)
	overlayPath := filepath.Join(overlayDir, localOverlayFilename)
	if overlayErr := updateLocalOverlayYAML(overlayPath, func(root *yaml.Node) error {
		execNode := yamlEnsureMapping(root, "executor")
		yamlSetString(execNode, capKeyModel, strings.TrimSpace(selected.Model))
		if baseURL := strings.TrimSpace(selected.BaseURL); baseURL != "" {
			yamlSetString(execNode, capKeyBaseURL, baseURL)
		}
		if apiKeyEnv := strings.TrimSpace(selected.APIKeyEnv); apiKeyEnv != "" {
			yamlSetString(execNode, capKeyAPIKeyEnv, apiKeyEnv)
		}
		return nil
	}); overlayErr != nil {
		writeFail(ctx, w, httpStatusForError(overlayErr), overlayErr)
		return
	}

	summary := fmt.Sprintf("switched executor.model (%s -> %s) in %s", firstNonEmptyStr(prevModel, "default"), selected.Model, localOverlayFilename)
	_ = s.opts.Store.RecordAudit(ctx, store.AuditEntry{
		RequestID: logger.RequestIDFromContext(ctx),
		Actor:     actor,
		Action:    "incident.switch_fallback_model",
		Target:    "executor",
		Status:    "ok",
		Summary:   summary,
	})

	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"action":          IncidentActionSwitchFallbackModel,
		"status":          "ok",
		"previous_model":  prevModel,
		"new_model":       selected.Model,
		"applied_files":   []string{localOverlayFilename},
		"reload_required": true,
		"summary":         summary,
	})
}

func resolveDefaultFallbackModel(cfg *config.Config) (config.ExecutorFallbackConfig, bool) {
	if cfg == nil || len(cfg.Executor.Fallbacks) == 0 {
		return config.ExecutorFallbackConfig{}, false
	}
	current := strings.TrimSpace(cfg.Executor.Model)
	for _, fb := range cfg.Executor.Fallbacks {
		m := strings.TrimSpace(fb.Model)
		if m != "" && !strings.EqualFold(m, current) {
			return fb, true
		}
	}
	return config.ExecutorFallbackConfig{}, false
}

func resolveValidatedFallbackModel(cfg *config.Config, requested string) (config.ExecutorFallbackConfig, error) {
	if cfg == nil || len(cfg.Executor.Fallbacks) == 0 {
		return config.ExecutorFallbackConfig{}, errcode.ErrConfigInvalid.WithMsg("no fallback model configured under executor.fallbacks")
	}
	want := strings.TrimSpace(requested)
	if want == "" {
		if fb, ok := resolveDefaultFallbackModel(cfg); ok {
			return fb, nil
		}
		for _, fb := range cfg.Executor.Fallbacks {
			if strings.TrimSpace(fb.Model) != "" {
				return fb, nil
			}
		}
		return config.ExecutorFallbackConfig{}, errcode.ErrConfigInvalid.WithMsg("no valid fallback model configured under executor.fallbacks")
	}
	for _, fb := range cfg.Executor.Fallbacks {
		if strings.TrimSpace(fb.Model) == "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(fb.Model), want) || strings.EqualFold(strings.TrimSpace(fb.Name), want) {
			return fb, nil
		}
	}
	return config.ExecutorFallbackConfig{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("model %q is not in configured executor.fallbacks", want))
}

func computeIncidentConfirmFingerprint(action, detail string) string {
	h := sha256.Sum256([]byte(action + "|" + detail))
	return hex.EncodeToString(h[:16])
}

func (s *Server) mintIncidentConfirmToken(action, fingerprint string, exp time.Time) string {
	claims := incidentConfirmClaims{
		Action:      action,
		Fingerprint: fingerprint,
		ExpUnix:     exp.UTC().Unix(),
	}
	raw, _ := json.Marshal(claims)
	payloadB64 := base64.RawURLEncoding.EncodeToString(raw)
	sig := s.computeIncidentConfirmHMAC(incidentConfirmSigDomain + payloadB64)
	return payloadB64 + "." + sig
}

func (s *Server) computeIncidentConfirmHMAC(material string) string {
	mac := hmac.New(sha256.New, s.sessionKey)
	_, _ = mac.Write([]byte(material))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Server) verifyIncidentConfirmToken(rawToken, wantAction, wantFP string) error {
	payloadB64, sigB64, ok := strings.Cut(strings.TrimSpace(rawToken), ".")
	if !ok || payloadB64 == "" || sigB64 == "" {
		return errcode.ErrUnauthorized.WithMsg("malformed confirmation token")
	}
	expectedSig := s.computeIncidentConfirmHMAC(incidentConfirmSigDomain + payloadB64)
	if subtle.ConstantTimeCompare([]byte(sigB64), []byte(expectedSig)) != 1 {
		return errcode.ErrUnauthorized.WithMsg("invalid confirmation token signature")
	}
	rawJSON, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return errcode.ErrUnauthorized.WithMsg("corrupted confirmation token")
	}
	var claims incidentConfirmClaims
	if err := json.Unmarshal(rawJSON, &claims); err != nil {
		return errcode.ErrUnauthorized.WithMsg("invalid confirmation token claims")
	}
	if time.Now().UTC().Unix() > claims.ExpUnix {
		return errcode.ErrUnauthorized.WithMsg("confirmation token has expired")
	}
	if !strings.EqualFold(claims.Action, wantAction) {
		return errcode.ErrFingerprintMismatch.WithMsg("confirmation token does not match requested action")
	}
	if !constantTimeEqualString(claims.Fingerprint, wantFP) {
		return errcode.ErrFingerprintMismatch.WithMsg("confirmation token fingerprint does not match current parameters")
	}
	return nil
}

func roundUSD(v float64) float64 {
	return math.Round(v*100) / 100
}

func truncateSnippet(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}

// FormatOwnerDMIncidentSummary renders a concise, secret-redacted Owner DM incident digest.
func FormatOwnerDMIncidentSummary(workspace string, incidents []Incident) string {
	if len(incidents) == 0 {
		return ""
	}
	ws := strings.TrimSpace(workspace)
	if ws == "" {
		ws = "default"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[XTwin Incident Alert · %s] %d active incident(s)\n", ws, len(incidents))
	for i, inc := range incidents {
		sev := strings.ToUpper(strings.TrimSpace(inc.Severity))
		if sev == "" {
			sev = "WARNING"
		}
		fmt.Fprintf(&b, "\n%d. [%s] %s\n   %s", i+1, sev, logger.RedactSecrets(inc.Title), logger.RedactSecrets(inc.Summary))
		if g := strings.TrimSpace(inc.Guidance); g != "" {
			fmt.Fprintf(&b, "\n   Guidance: %s", logger.RedactSecrets(g))
		}
		if len(inc.Actions) > 0 {
			labels := make([]string, 0, len(inc.Actions))
			for _, act := range inc.Actions {
				if lbl := strings.TrimSpace(act.Label); lbl != "" {
					labels = append(labels, lbl)
				}
			}
			if len(labels) > 0 {
				fmt.Fprintf(&b, "\n   Console Actions: %s", strings.Join(labels, " | "))
			}
		}
	}
	return b.String()
}

// DispatchIncidentOwnerDMs filters incidents against alert_cooldowns, formats a single redacted
// Owner DM digest, invokes sendFn, and marks delivered incident keys in alert_cooldowns.
func DispatchIncidentOwnerDMs(
	ctx context.Context,
	workspace string,
	incidents []Incident,
	cooldownStore store.AlertCooldownStore,
	cooldown time.Duration,
	sendFn func(ctx context.Context, text string) error,
) ([]Incident, string, error) {
	if len(incidents) == 0 || sendFn == nil {
		return nil, "", nil
	}
	if cooldown <= 0 {
		cooldown = incidentDefaultAlertCooldown
	}

	eligible := make([]Incident, 0, len(incidents))
	for _, inc := range incidents {
		key := strings.TrimSpace(inc.CooldownKey)
		if key == "" {
			key = "incident:" + inc.ID
		}
		if !store.IsNil(cooldownStore) {
			should, err := cooldownStore.ShouldSendAlert(ctx, key, cooldown)
			if err != nil {
				return nil, "", err
			}
			if !should {
				continue
			}
		}
		eligible = append(eligible, inc)
	}
	if len(eligible) == 0 {
		return nil, "", nil
	}

	msg := FormatOwnerDMIncidentSummary(workspace, eligible)
	if err := sendFn(ctx, msg); err != nil {
		return nil, "", err
	}

	if !store.IsNil(cooldownStore) {
		for _, inc := range eligible {
			key := strings.TrimSpace(inc.CooldownKey)
			if key == "" {
				key = "incident:" + inc.ID
			}
			_ = cooldownStore.MarkAlertSent(ctx, key, logger.RedactSecrets(inc.Title))
		}
	}
	return eligible, msg, nil
}
