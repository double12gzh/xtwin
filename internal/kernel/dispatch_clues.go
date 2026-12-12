package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func (e *Engine) handleMissingClueGate(
	ctx context.Context,
	p *dispatchPipeline,
	verdict intake.IntentClassification,
	utteranceOnly, quoted string,
) *stageExit {
	ev, meta, route, start := p.ev, p.meta, p.route, p.start
	origIntent := strings.TrimSpace(verdict.Intent)
	if origIntent == "" || origIntent == intake.IntentMissingClue {
		origIntent = guard.IntentTriage
	}
	if clueStore, ok := e.store.(store.AwaitingClueStore); ok && clueStore != nil &&
		strings.TrimSpace(ev.ThreadID) != "" && strings.TrimSpace(ev.ActorID) != "" {
		cluesJSON := "[]"
		if len(verdict.MissingClues) > 0 {
			if raw, mErr := json.Marshal(verdict.MissingClues); mErr == nil {
				cluesJSON = string(raw)
			}
		}
		qSummary := guard.TruncateRunes(guard.NonEmpty(utteranceOnly, guard.NonEmpty(route.Body, ev.Text)), 300)
		if qSummary == "" && quoted != "" {
			qSummary = guard.TruncateRunes(quoted, 300)
		}
		if _, acErr := clueStore.UpsertAwaitingClue(ctx, store.AwaitingClue{
			Channel:          guard.NonEmpty(ev.Channel, "cli"),
			ThreadID:         ev.ThreadID,
			ActorID:          ev.ActorID,
			AgentName:        route.AgentName,
			OriginalIntent:   origIntent,
			OriginalText:     guard.NonEmpty(route.Body, ev.Text),
			QuestionSummary:  qSummary,
			MissingCluesJSON: cluesJSON,
		}); acErr != nil {
			logger.Warn(ctx, "failed persisting awaiting_clue record",
				zap.String("error", logger.RedactSecrets(acErr.Error())),
			)
		}
	}

	meta[guard.MetaKeyIntent] = origIntent
	meta["evidence_status"] = intake.EvidenceMissingKeyClue
	meta["awaiting_clue"] = guard.MetaFlagTrue
	if len(verdict.MissingClues) > 0 {
		meta["missing_clues"] = strings.Join(verdict.MissingClues, ", ")
	}
	if verdict.TargetRepoHint != "" {
		meta["target_repo_hint"] = verdict.TargetRepoHint
	}

	agentHint := ""
	if e.router != nil {
		if agCfg, ok := e.router.AgentConfig(route.AgentName); ok {
			agentHint = strings.TrimSpace(agCfg.MissingCluePrompt)
		}
	}
	replyPrefix := ""
	if cfg := e.currentConfig(); cfg != nil {
		replyPrefix = cfg.Identity.ReplyPrefix
	}
	promptText := buildMissingCluePrompt(replyPrefix, verdict.MissingClues, agentHint)
	if e.shouldGateShortCircuitReply(ev, route, p.gate, meta) {
		return e.deliverShortCircuitDMDraft(ctx, ev, route, p.gate, promptText, meta, "missing_clue_dm_draft", start)
	}
	if exit := e.verifyPreSendMandateStage(ctx, ev, route, p.gate, meta, e.isExternalAutoReply(ev), start); exit != nil {
		return exit
	}

	durationMS := time.Since(start).Milliseconds()
	e.recordAudit(ctx, ev.ActorID, "event.admission_stage2", route.AgentName, defaultShortCircuitStatus,
		fmt.Sprintf("intent=%s evidence_status=missing_key_clue confidence=%.2f", origIntent, verdict.Confidence), durationMS)
	return &stageExit{
		result: HandleResult{
			RequestID:  ev.RequestID,
			Status:     defaultShortCircuitStatus,
			Route:      route,
			Reply:      promptText,
			GateState:  &p.gate,
			DurationMS: durationMS,
		},
	}
}

func buildMissingCluePrompt(replyPrefix string, missingClues []string, agentHint string) string {
	pfx := strings.TrimSpace(replyPrefix)
	clean := make([]string, 0, 3)
	for _, c := range missingClues {
		if t := strings.TrimSpace(c); t != "" {
			clean = append(clean, t)
			if len(clean) >= 3 {
				break
			}
		}
	}
	var msg string
	if len(clean) > 0 {
		msg = fmt.Sprintf("收到，为了准确定位问题，请补充以下关键线索：%s（10分钟内在本群补发报错日志、截图或请求ID将自动续接排查）。", strings.Join(clean, "、"))
	} else if hint := strings.TrimSpace(agentHint); hint != "" {
		msg = fmt.Sprintf("收到，为了准确定位问题，请补充%s（10分钟内在本群补发将自动续接排查）。", hint)
	} else {
		msg = "收到，为了准确定位问题，请补充具体报错日志、截图或请求/任务ID（10分钟内在本群补发将自动续接排查）。"
	}
	if pfx == "" {
		return msg
	}
	return pfx + " " + msg
}

func (e *Engine) tryResumeAwaitingClue(ctx context.Context, p *dispatchPipeline, route intake.RouteResult) (intake.RouteResult, bool) {
	if e == nil || p == nil || e.store == nil {
		return route, false
	}
	clueStore, ok := e.store.(store.AwaitingClueStore)
	if !ok || clueStore == nil {
		return route, false
	}
	ev := p.ev
	if strings.TrimSpace(ev.ThreadID) == "" || strings.TrimSpace(ev.ActorID) == "" {
		return route, false
	}
	if !e.isClueFollowupCandidate(ev, p.text, p.meta) {
		return route, false
	}
	now := time.Now().UTC()
	channel := guard.NonEmpty(ev.Channel, "cli")
	pending, found, err := clueStore.GetPendingAwaitingClue(ctx, channel, ev.ThreadID, ev.ActorID, now)
	if err != nil || !found {
		return route, false
	}
	claimed, ok, claimErr := clueStore.ClaimAwaitingClue(ctx, pending.ID, now)
	if claimErr != nil || !ok {
		return route, false
	}

	mergedText := mergeAwaitingClueText(claimed, p.text, p.meta)
	p.text = mergedText
	p.ev.Text = mergedText
	if strings.TrimSpace(p.ev.UntrustedPayload) != "" {
		orig := strings.TrimSpace(guard.NonEmpty(claimed.QuestionSummary, claimed.OriginalText))
		if orig != "" && !strings.Contains(p.ev.UntrustedPayload, orig) {
			p.ev.UntrustedPayload = "[Pending Question]\n" + orig + "\n\n[Follow-up Clue]\n" + strings.TrimSpace(p.ev.UntrustedPayload)
		}
	}
	if p.meta == nil {
		p.meta = make(map[string]string, 6)
	}
	p.meta[guard.MetaKeyAwaitingClueResumed] = guard.MetaFlagTrue
	p.meta["awaiting_clue_id"] = claimed.ID
	p.meta["evidence_status"] = intake.EvidenceSufficient
	p.meta[guard.MetaKeyIntent] = guard.IntentTriage

	if route.Mode == intake.RouteModeIgnore || route.Mode == intake.RouteModeDefault || strings.TrimSpace(route.AgentName) == "" {
		targetAgent := strings.TrimSpace(claimed.AgentName)
		label := targetAgent
		if targetAgent != "" {
			if resolvedName, resolvedLabel, resolvedOK := e.resolveKnownAgent(targetAgent); resolvedOK {
				targetAgent = resolvedName
				label = resolvedLabel
			}
		} else if cfg := e.currentConfig(); cfg != nil {
			targetAgent = cfg.Roles.Default
			label = targetAgent
		}
		route.Mode = intake.RouteModeDirect
		route.Action = ""
		route.AgentName = targetAgent
		route.Label = label
		route.MatchedLayer = "awaiting_clue_followup"
	}
	route.Body = mergedText

	e.recordAudit(ctx, ev.ActorID, "event.awaiting_clue_resumed", route.AgentName, "resumed",
		fmt.Sprintf("clue_id=%s orig_intent=%s", claimed.ID, guard.NonEmpty(claimed.OriginalIntent, guard.IntentTriage)), 0)
	return route, true
}

func (e *Engine) isClueFollowupCandidate(ev sdk.Event, text string, meta map[string]string) bool {
	if len(ev.Attachments) > 0 || strings.TrimSpace(ev.UntrustedPayload) != "" {
		return true
	}
	if meta != nil && strings.TrimSpace(meta[guard.MetaVisionOCRText]) != "" {
		return true
	}
	utterance, _ := guard.SplitQuotedUtterance(sdk.Event{Text: text, Metadata: meta})
	trimmed := strings.TrimSpace(utterance)
	if trimmed == "" || trimmed == sdk.PlaceholderImageAttachment {
		return false
	}
	if _, isAck := intake.PureAckSet[intake.NormalizeAckText(trimmed)]; isAck {
		return false
	}
	if intake.IsDeferredProvideAck(trimmed) {
		return false
	}
	if len(intake.ExtractClassifierFaultSignals(trimmed, meta, true)) > 0 {
		return true
	}
	if strings.Contains(trimmed, "```") {
		return true
	}
	if strings.Contains(trimmed, "\n") && utf8.RuneCountInString(trimmed) >= 16 {
		return true
	}
	return utf8.RuneCountInString(trimmed) >= 40
}

func mergeAwaitingClueText(clue store.AwaitingClue, followText string, meta map[string]string) string {
	orig := strings.TrimSpace(guard.NonEmpty(clue.QuestionSummary, clue.OriginalText))
	follow := strings.TrimSpace(followText)
	var parts []string
	if orig != "" {
		parts = append(parts, "[Pending Question]\n"+orig)
	}
	if follow != "" && follow != orig {
		parts = append(parts, "[Follow-up Clue]\n"+follow)
	}
	if meta != nil {
		if ocr := strings.TrimSpace(meta[guard.MetaVisionOCRText]); ocr != "" && !strings.Contains(follow, ocr) {
			parts = append(parts, "[Screenshot OCR]\n"+ocr)
		}
	}
	if len(parts) == 0 {
		return follow
	}
	return strings.Join(parts, "\n\n")
}

func (e *Engine) activeOpenTaskSummaries(ctx context.Context, ev sdk.Event, route intake.RouteResult) []string {
	if e == nil || e.store == nil {
		return nil
	}
	qCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()

	tasks, err := e.store.ListTasks(qCtx, 50)
	if err != nil || len(tasks) == 0 {
		return nil
	}
	threadID := strings.TrimSpace(ev.ThreadID)
	agentName := strings.TrimSpace(route.AgentName)

	var threadMatches, routeMatches []string
	for _, t := range tasks {
		if guard.IsTerminalStage2TaskStatus(t.Status) {
			continue
		}
		summary := fmt.Sprintf("%s [%s] (%s): %s", t.ID, t.Status, guard.NonEmpty(t.Repo, t.AgentName), guard.TruncateRunes(t.Title, 80))
		if threadID != "" && (strings.Contains(t.SourceRef, threadID) || strings.EqualFold(strings.TrimSpace(t.ExternalID), threadID)) {
			threadMatches = append(threadMatches, summary)
			continue
		}
		if agentName != "" && strings.EqualFold(strings.TrimSpace(t.AgentName), agentName) {
			routeMatches = append(routeMatches, summary)
		}
	}
	combined := appendUniqueStrings(threadMatches, routeMatches...)
	if len(combined) > 5 {
		combined = combined[:5]
	}
	return combined
}

func (e *Engine) boundTargetRepoHints(route intake.RouteResult, meta map[string]string) (string, []string) {
	var bound string
	if meta != nil {
		bound = strings.TrimSpace(guard.NonEmpty(meta["target_repo"], meta[sdk.MetaKeyOrchestratorTargetPrefix+"repo"]))
	}
	cfg := e.currentConfig()
	if e == nil || cfg == nil {
		return bound, nil
	}
	canonicalAgent, agentCfg := e.lookupAgentConfig(route.AgentName)
	if bound == "" && len(agentCfg.OrchestratorTarget) > 0 {
		bound = strings.TrimSpace(guard.NonEmpty(agentCfg.OrchestratorTarget["repo"], agentCfg.OrchestratorTarget["project"]))
	}
	if len(cfg.Repos) == 0 {
		return bound, nil
	}

	keys := make([]string, 0, len(cfg.Repos))
	for k := range cfg.Repos {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	configured := make([]string, 0, len(keys))
	cleanAgentCWD := ""
	if strings.TrimSpace(agentCfg.CWD) != "" {
		cleanAgentCWD = filepath.Clean(agentCfg.CWD)
	}
	for _, repoID := range keys {
		rc := cfg.Repos[repoID]
		label := repoID
		if strings.TrimSpace(rc.Repo) != "" {
			label = fmt.Sprintf("%s (%s)", repoID, strings.TrimSpace(rc.Repo))
		}
		if len(configured) < 10 {
			configured = append(configured, label)
		}
		if bound == "" {
			devMatch := strings.EqualFold(strings.TrimSpace(rc.DevAgent), canonicalAgent) ||
				strings.EqualFold(strings.TrimSpace(rc.DevAgent), strings.TrimSpace(route.AgentName))
			cwdMatch := cleanAgentCWD != "" && strings.TrimSpace(rc.Path) != "" && cleanAgentCWD == filepath.Clean(rc.Path)
			if devMatch || cwdMatch {
				bound = label
			}
		}
	}
	return bound, configured
}

func appendUniqueStrings(dst []string, items ...string) []string {
	if len(items) == 0 {
		return dst
	}
	seen := make(map[string]struct{}, len(dst)+len(items))
	for _, existing := range dst {
		seen[existing] = struct{}{}
	}
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		dst = append(dst, trimmed)
	}
	return dst
}
