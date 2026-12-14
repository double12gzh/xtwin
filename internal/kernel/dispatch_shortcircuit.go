package kernel

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// classifyAmbiguousIntent implements Stage 4b: the optional Stage-2 lightweight intent gate for
// ambiguous non-command group messages (Fail-Open). Off-topic chatter (`ignore`) and incomplete
// reports (`missing_clue`) short-circuit before spamming operators with manual approvals.
func (e *Engine) classifyAmbiguousIntent(ctx context.Context, p *dispatchPipeline) *stageExit {
	ev, text, meta, route, start := p.ev, p.text, p.meta, p.route, p.start

	if meta[guard.MetaKeyAwaitingClueResumed] == guard.MetaFlagTrue || meta[intake.MetaKeySubscribedFollowup] == guard.MetaFlagTrue {
		return nil
	}

	cls := e.intentClassifier()
	if cls == nil || !cls.Enabled() ||
		!strings.EqualFold(strings.TrimSpace(meta[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) ||
		route.Prefix != "" {
		return nil
	}
	evForRoute := ev
	evForRoute.Text = text
	evForRoute.Metadata = meta
	utteranceOnly, quoted := guard.SplitQuotedUtterance(evForRoute)
	if quoted == "" {
		quoted = strings.TrimSpace(meta[sdk.MetaKeyQuotedText])
	}
	contextWindow := strings.TrimSpace(meta[sdk.MetaKeyContextWindow])
	ocrSnippet := strings.TrimSpace(meta[guard.MetaVisionOCRText])

	bodySignals := intake.ExtractClassifierFaultSignals(utteranceOnly, meta, false)
	if payload := strings.TrimSpace(ev.UntrustedPayload); payload != "" {
		bodySignals = appendUniqueStrings(bodySignals, intake.ExtractClassifierFaultSignals(payload, nil, false)...)
	}
	quotedSignals := intake.ExtractClassifierFaultSignals(quoted, nil, true)
	ocrSignals := intake.ExtractClassifierFaultSignals(ocrSnippet, nil, true)
	allSignals := appendUniqueStrings(appendUniqueStrings(bodySignals, quotedSignals...), ocrSignals...)

	hasClue := strings.TrimSpace(ev.UntrustedPayload) != "" ||
		len(ev.Attachments) > 0 ||
		ocrSnippet != "" ||
		len(bodySignals) > 0 ||
		len(quotedSignals) > 0

	targetRepoHint, configuredRepos := e.boundTargetRepoHints(route, meta)
	activeTasks := e.activeOpenTaskSummaries(ctx, ev, route)

	clsInput := intake.IntentClassifyInput{
		Channel:          ev.Channel,
		ThreadID:         ev.ThreadID,
		AgentName:        route.AgentName,
		Utterance:        utteranceOnly,
		QuotedText:       quoted,
		ContextWindow:    contextWindow,
		VisionOCRText:    ocrSnippet,
		UntrustedPayload: ev.UntrustedPayload,
		FaultSignals:     allSignals,
		ActiveTasks:      activeTasks,
		TargetRepoHint:   targetRepoHint,
		ConfiguredRepos:  configuredRepos,
		HasClue:          hasClue,
	}

	var verdict intake.IntentClassification
	if sc, ok := cls.(intake.StructuredIntentClassifier); ok {
		verdict = sc.ClassifyWithInput(ctx, clsInput)
	} else {
		verdict = cls.Classify(ctx, intake.FormatClassifierPromptPayload(clsInput), hasClue)
	}
	if verdict.FellOpen {
		return nil
	}
	if verdict.Intent == intake.IntentIgnore {
		durationMS := time.Since(start).Milliseconds()
		e.recordAdmissionDropMetric("stage2_ignore")
		e.recordAudit(ctx, ev.ActorID, "event.admission_stage2", guard.NonEmpty(ev.Channel, "cli"), "admission_stage2_ignore",
			fmt.Sprintf("intent=ignore confidence=%.2f", verdict.Confidence), durationMS)
		route.Action = "admission_stage2_ignore"
		p.route = route
		return &stageExit{
			result: HandleResult{
				RequestID:           ev.RequestID,
				Status:              "ignored",
				Route:               route,
				SuppressSourceReply: true,
				GateState:           &p.gate,
				DurationMS:          durationMS,
			},
		}
	}

	isMissingClue := verdict.Intent == intake.IntentMissingClue ||
		(verdict.EvidenceStatus == intake.EvidenceMissingKeyClue &&
			verdict.Intent != intake.IntentHelpOrStatus &&
			verdict.Intent != guard.IntentDecision)
	if isMissingClue {
		return e.handleMissingClueGate(ctx, p, verdict, utteranceOnly, quoted)
	}

	meta[guard.MetaKeyIntent] = verdict.Intent
	if verdict.EvidenceStatus != "" {
		meta["evidence_status"] = verdict.EvidenceStatus
	}
	if verdict.TargetRepoHint != "" {
		meta["target_repo_hint"] = verdict.TargetRepoHint
	}
	if len(verdict.MissingClues) > 0 {
		meta["missing_clues"] = strings.Join(verdict.MissingClues, ", ")
	}
	p.meta = meta

	switch verdict.Intent {
	case intake.IntentHelpOrStatus:
		return e.handleHelpOrStatusShortCircuit(ctx, p, verdict)
	case guard.IntentDecision:
		return e.handleDecisionShortCircuit(ctx, p, verdict)
	case intake.IntentKBQA:
		return e.handleKBQAShortCircuit(ctx, p, verdict, quoted)
	default:
		return nil
	}
}

func (e *Engine) handleHelpOrStatusShortCircuit(ctx context.Context, p *dispatchPipeline, verdict intake.IntentClassification) *stageExit {
	ev, meta, route, start := p.ev, p.meta, p.route, p.start
	replyText := e.buildHelpOrStatusReply(ctx, ev, route, p.gate)
	if e.shouldGateShortCircuitReply(ev, route, p.gate, meta) {
		return e.deliverShortCircuitDMDraft(ctx, ev, route, p.gate, replyText, meta, "help_or_status_dm_draft", start)
	}
	if exit := e.verifyPreSendMandateStage(ctx, ev, route, p.gate, meta, e.isExternalAutoReply(ev), start); exit != nil {
		return exit
	}
	durationMS := time.Since(start).Milliseconds()
	e.recordAudit(ctx, ev.ActorID, "event.admission_stage2", route.AgentName, defaultShortCircuitStatus,
		fmt.Sprintf("intent=help_or_status confidence=%.2f", verdict.Confidence), durationMS)
	return &stageExit{
		result: HandleResult{
			RequestID:  ev.RequestID,
			Status:     defaultShortCircuitStatus,
			Route:      route,
			Reply:      replyText,
			GateState:  &p.gate,
			DurationMS: durationMS,
		},
	}
}

func (e *Engine) buildHelpOrStatusReply(ctx context.Context, ev sdk.Event, route intake.RouteResult, gate store.GateState) string {
	prefix := ""
	display := guard.NonEmpty(route.Label, route.AgentName)
	cfg := e.currentConfig()
	if e != nil && cfg != nil {
		prefix = strings.TrimSpace(cfg.Identity.ReplyPrefix)
		if display == "" {
			display = guard.NonEmpty(cfg.Identity.DisplayName, "XTwin")
		}
	}
	var lines []string
	header := fmt.Sprintf("Assistant: %s (route=%s)", guard.NonEmpty(display, "assistant"), guard.NonEmpty(route.AgentName, "-"))
	if prefix != "" {
		header = prefix + " " + header
	}
	lines = append(lines, header)

	activeExec := strings.TrimSpace(gate.ExecutorType)
	if activeExec == "" && e != nil && cfg != nil {
		activeExec = strings.TrimSpace(cfg.Executor.Type)
	}
	resolvedExec := guard.NonEmpty(activeExec, "echo")
	radarMode := guard.NonEmpty(gate.RadarMode, store.RadarModeDMDraft)
	statusLine := fmt.Sprintf("- Service Status: gate=%s paused=%v radar=%s executor=%s",
		guard.NonEmpty(gate.Mode, "AUTO"), gate.Paused, radarMode, resolvedExec)
	if plugins := e.currentPlugins(); plugins != nil {
		if ex, ok := plugins.ResolveExecutor(resolvedExec); ok {
			caps := sdk.ResolveExecutorCapabilities(ex)
			if enabled := caps.EnabledNames(); len(enabled) > 0 {
				statusLine += fmt.Sprintf(" capabilities=[%s]", strings.Join(enabled, ","))
			}
		}
	}
	lines = append(lines, statusLine)

	if e != nil && cfg != nil {
		_, agentCfg := e.lookupAgentConfig(route.AgentName)
		var bindings []string
		if tid := strings.TrimSpace(ev.ThreadID); tid != "" {
			if title := strings.TrimSpace(metaOrCachedThreadTitle(e, ev)); title != "" {
				bindings = append(bindings, fmt.Sprintf("current=%s (%s)", tid, title))
			} else {
				bindings = append(bindings, fmt.Sprintf("current=%s", tid))
			}
		}
		if len(agentCfg.MatchThreads) > 0 {
			bindings = append(bindings, "match_threads="+strings.Join(agentCfg.MatchThreads, ","))
		}
		if len(agentCfg.MatchThreadNames) > 0 {
			bindings = append(bindings, "match_thread_names="+strings.Join(agentCfg.MatchThreadNames, ","))
		}
		if route.MatchedLayer != "" {
			bindings = append(bindings, "matched_layer="+route.MatchedLayer)
		}
		if len(bindings) > 0 {
			lines = append(lines, "- Thread Bindings: "+strings.Join(bindings, " | "))
		}

		var caps []string
		if len(cfg.Agents) > 0 {
			agentKeys := make([]string, 0, len(cfg.Agents))
			for k := range cfg.Agents {
				agentKeys = append(agentKeys, k)
			}
			sort.Strings(agentKeys)
			for _, k := range agentKeys {
				ag := cfg.Agents[k]
				entry := k
				if pfx := strings.TrimSpace(ag.RoutePrefix); pfx != "" {
					entry += "(" + pfx + ")"
				}
				caps = append(caps, entry)
			}
		}
		if len(caps) > 0 {
			lines = append(lines, "- Active Capabilities: "+strings.Join(caps, ", "))
		}
		if len(cfg.Repos) > 0 {
			repoKeys := make([]string, 0, len(cfg.Repos))
			for k := range cfg.Repos {
				repoKeys = append(repoKeys, k)
			}
			sort.Strings(repoKeys)
			var repoDescs []string
			for _, rk := range repoKeys {
				rc := cfg.Repos[rk]
				desc := rk
				if strings.TrimSpace(rc.DefaultBranch) != "" {
					desc += "@" + strings.TrimSpace(rc.DefaultBranch)
				}
				repoDescs = append(repoDescs, desc)
			}
			lines = append(lines, "- Bound Repositories: "+strings.Join(repoDescs, ", "))
		}
		lines = append(lines, fmt.Sprintf("- Knowledge Base: enabled=%v", cfg.Knowledge.Enabled))
	}

	if activeTasks := e.activeOpenTaskSummaries(ctx, ev, route); len(activeTasks) > 0 {
		lines = append(lines, fmt.Sprintf("- Active Tasks (%d): %s", len(activeTasks), strings.Join(activeTasks, "; ")))
	}
	lines = append(lines, "- Commands: /status, /help, /menu, /digest")
	return strings.Join(lines, "\n")
}

func metaOrCachedThreadTitle(e *Engine, ev sdk.Event) string {
	if ev.Metadata != nil {
		if t := strings.TrimSpace(ev.Metadata[sdk.MetaKeyThreadName]); t != "" {
			return t
		}
	}
	if e != nil && e.router != nil {
		if dc := e.router.DirectoryCache(); dc != nil {
			return dc.LookupTitle(ev.Channel, ev.ThreadID)
		}
	}
	return ""
}

func (e *Engine) handleDecisionShortCircuit(ctx context.Context, p *dispatchPipeline, verdict intake.IntentClassification) *stageExit {
	ev, meta, route, start := p.ev, p.meta, p.route, p.start
	if e.store == nil {
		durationMS := time.Since(start).Milliseconds()
		return &stageExit{
			result: HandleResult{
				RequestID:           ev.RequestID,
				Status:              metricStatusGateBlocked,
				Route:               route,
				SuppressSourceReply: true,
				GateState:           &p.gate,
				DurationMS:          durationMS,
			},
		}
	}

	_, sourceKind := isRadarInterceptSource(ev)
	dmThread := e.Radar().ResolveOwnerDMThread(ctx, ev.Channel)
	subject := guard.TruncateRunes(guard.NonEmpty(route.Body, ev.Text), 120)
	if subject == "" {
		subject = fmt.Sprintf("Decision required for %s", guard.NonEmpty(ev.ThreadID, ev.Channel))
	}
	question := guard.NonEmpty(strings.TrimSpace(verdict.Reason), "Owner decision required before dispatching downstream triage.")
	prompt := composeUntrustedWithQuoted(ev.UntrustedPayload, route.Body, meta[sdk.MetaKeyQuotedText], meta[sdk.MetaKeyContextWindow])

	decisionMeta := cloneMap(meta)
	decisionMeta[guard.MetaKeyIntent] = guard.IntentDecision
	if sourceKind != "" {
		decisionMeta[sdk.MetaKeySourceKind] = sourceKind
	}
	if strings.TrimSpace(ev.ThreadID) != "" {
		decisionMeta[sdk.MetaKeySourceChatID] = ev.ThreadID
	}
	if msgID := strings.TrimSpace(meta[sdk.MetaKeyMessageID]); msgID != "" {
		decisionMeta["source_message_id"] = msgID
	}
	if strings.TrimSpace(verdict.Reason) != "" {
		decisionMeta["llm_reason"] = strings.TrimSpace(verdict.Reason)
	}

	decisionOptions := []string{"Approve", "Ignore"}
	if polDec, handled := e.evaluateDispatchPolicies(ctx, sdk.DispatchPolicyRequest{
		Stage:     sdk.DispatchPolicyStageDecisionGate,
		Event:     ev,
		Text:      guard.NonEmpty(route.Body, ev.Text),
		AgentName: route.AgentName,
		Reason:    strings.TrimSpace(verdict.Reason),
		Metadata:  decisionMeta,
	}); handled {
		for k, v := range polDec.MetaSet {
			decisionMeta[k] = v
		}
		if len(polDec.DecisionOptions) > 0 {
			decisionOptions = append([]string(nil), polDec.DecisionOptions...)
		}
	}

	_, agCfg := e.lookupAgentConfig(route.AgentName)
	useTypedDecisionGate := strings.TrimSpace(agCfg.DecisionCodeTarget) != "" || strings.TrimSpace(agCfg.DecisionTriageTarget) != ""
	aprKind := store.ApprovalKindTaskDispatch
	codeTarget := ""
	triageTarget := ""
	if useTypedDecisionGate {
		aprKind = store.ApprovalKindDecisionGate
		codeTarget = guard.NonEmpty(strings.TrimSpace(agCfg.DecisionCodeTarget), route.AgentName)
		triageTarget = guard.NonEmpty(strings.TrimSpace(agCfg.DecisionTriageTarget), route.AgentName)
		decisionOptions = nil
	}

	payload := ApprovalPayload{
		SourceKind:          sourceKind,
		SourceChatID:        ev.ThreadID,
		SourceMessageID:     meta[sdk.MetaKeyMessageID],
		FileToken:           meta["file_token"],
		FileType:            meta["file_type"],
		CommentID:           meta["comment_id"],
		SourceURL:           meta[sdk.MetaKeySourceURL],
		OriginalText:        ev.Text,
		Prompt:              prompt,
		Question:            question,
		Options:             decisionOptions,
		DecisionCodeAgent:   codeTarget,
		DecisionTriageAgent: triageTarget,
		Metadata:            decisionMeta,
	}

	apr, err := e.RequestApproval(ctx, aprKind, route.AgentName, subject, payload, ev.Channel, dmThread)
	if err != nil {
		return &stageExit{err: err}
	}

	summaryLines := []string{
		fmt.Sprintf("Source: `%s` (actor `%s`, agent `%s`)", guard.NonEmpty(ev.ThreadID, guard.NonEmpty(sourceKind, ev.Channel)), guard.NonEmpty(ev.ActorID, "-"), guard.NonEmpty(route.AgentName, "-")),
		"Policy: 0-token gate (no external ticket created or agent woken without owner approval).",
		"",
		"**Request**:",
		guard.TruncateRunes(guard.NonEmpty(route.Body, ev.Text), 600),
		"",
		fmt.Sprintf("Reply `/approve %s <note>` (or quote-reply) to inject `owner_decision_note` into downstream dispatch.", apr.ID),
	}
	e.deliverDecisionDMCard(ctx, &apr, payload, strings.Join(summaryLines, "\n"), dmThread)

	durationMS := time.Since(start).Milliseconds()
	e.recordAudit(ctx, ev.ActorID, "event.decision_gate", apr.ID, metricStatusPendingApproval,
		fmt.Sprintf("decision card %s pushed to owner dm=%s (0 executor calls)", apr.ID, guard.NonEmpty(dmThread, "-")), durationMS)

	return &stageExit{
		result: HandleResult{
			RequestID:           ev.RequestID,
			Status:              metricStatusPendingApproval,
			Route:               route,
			Reply:               "",
			SuppressSourceReply: true,
			GateState:           &p.gate,
			Approval:            &apr,
			DurationMS:          durationMS,
		},
	}
}

func (e *Engine) deliverDecisionDMCard(ctx context.Context, apr *store.Approval, payload ApprovalPayload, summary, dmThread string) {
	if e == nil || apr == nil || strings.TrimSpace(dmThread) == "" {
		return
	}
	ch := e.Radar().ResolveChannelWithContext(ctx, apr.Channel)
	if ch == nil {
		return
	}
	confirmURL := e.MintActionConfirmURL(*apr)
	cardMeta := map[string]string{
		"decision_gate":         guard.MetaFlagTrue,
		sdk.MetaKeySourceKind:   payload.SourceKind,
		sdk.MetaKeySourceChatID: payload.SourceChatID,
		"original_text":         payload.OriginalText,
		"question":              payload.Question,
	}
	if strings.EqualFold(strings.TrimSpace(apr.Kind), store.ApprovalKindDecisionGate) && strings.TrimSpace(payload.DraftReply) == "" {
		cardMeta["has_draft_reply"] = "false"
	}
	if payload.SourceURL != "" {
		cardMeta[sdk.MetaKeySourceURL] = payload.SourceURL
	}
	if confirmURL != "" {
		cardMeta[sdk.MetaKeyConfirmURL] = confirmURL
	}

	if ic, ok := channelAsInteractive(ch); ok {
		ref, err := e.sendApprovalCardWithOutbox(ctx, ic, dmThread, sdk.ApprovalCard{
			ApprovalID: apr.ID,
			Kind:       apr.Kind,
			Title:      fmt.Sprintf("Decision Gate | %s", apr.ID),
			Subject:    apr.Subject,
			AgentName:  apr.TargetAgent,
			Summary:    guard.TruncateRunes(summary, 1000),
			Question:   payload.Question,
			Options:    payload.Options,
			Metadata:   cardMeta,
		})
		if err != nil {
			logger.Warn(ctx, "failed sending owner decision approval card",
				zap.String("approval_id", apr.ID),
				zap.String("channel", ic.Name()),
				zap.String("error", logger.RedactSecrets(err.Error())),
			)
			return
		}
		if ref != "" {
			_ = e.store.SetApprovalExternalRef(ctx, apr.ID, ref)
			apr.ExternalRef = ref
		}
		return
	}

	replyPrefix := ""
	if cfg := e.currentConfig(); cfg != nil {
		replyPrefix = cfg.Identity.ReplyPrefix
	}
	lines := []string{
		fmt.Sprintf("%s Decision Gate | %s", replyPrefix, apr.ID),
		summary,
	}
	if confirmURL != "" {
		lines = append(lines, "", "Confirm in Browser: "+confirmURL)
	}
	lines = append(lines, "", fmt.Sprintf("Actions: /approve %s [owner_decision_note] | /reject %s", apr.ID, apr.ID))
	body := strings.Join(lines, "\n")

	if e.outbox != nil {
		idemKey := "decision_card:" + apr.ID
		effPayload := map[string]string{
			sdk.MetaKeyApprovalID: apr.ID,
			"channel":             ch.Name(),
			"thread_id":           dmThread,
		}
		_, sendErr := e.outbox.Run(ctx, "channel.send_decision_notice", idemKey, effPayload, func(runCtx context.Context) (string, error) {
			if err := ch.Send(runCtx, dmThread, body, nil); err != nil {
				return "", err
			}
			return outboxSentOKJSON, nil
		})
		if sendErr != nil {
			logger.Warn(ctx, "failed sending plain owner decision notice",
				zap.String("approval_id", apr.ID),
				zap.String("channel", ch.Name()),
				zap.String("error", logger.RedactSecrets(sendErr.Error())),
			)
		}
		return
	}
	if sendErr := ch.Send(ctx, dmThread, body, nil); sendErr != nil {
		logger.Warn(ctx, "failed sending plain owner decision notice",
			zap.String("approval_id", apr.ID),
			zap.String("channel", ch.Name()),
			zap.String("error", logger.RedactSecrets(sendErr.Error())),
		)
	}
}

var reKBHitStart = regexp.MustCompile(`^(?:\[⚠️|\[\d+\])`)

func (e *Engine) handleKBQAShortCircuit(ctx context.Context, p *dispatchPipeline, verdict intake.IntentClassification, quoted string) *stageExit {
	ev, meta, route, start := p.ev, p.meta, p.route, p.start
	kr := e.knowledgeRetriever()
	cfg := e.currentConfig()
	if kr != nil && cfg != nil && cfg.Knowledge.Enabled {
		topK := cfg.Knowledge.Inject.TopK
		if topK <= 0 {
			topK = 3
		}
		maxChars := cfg.Knowledge.Inject.MaxChars
		if maxChars <= 0 {
			maxChars = 2400
		}
		fallbackUntrusted := composeUntrustedWithQuoted(ev.UntrustedPayload, route.Body, quoted, meta[sdk.MetaKeyContextWindow])
		kbQuery := buildKBRetrievalQuery(route.Body, quoted, meta[guard.MetaVisionOCRText], fallbackUntrusted)
		rawHits, kbErr := kr.RetrieveForDispatch(ctx, kbQuery, topK, maxChars, false)
		if kbErr != nil {
			logger.Warn(ctx, "kb_qa knowledge lookup failed; escalating to triage",
				zap.String("error", logger.RedactSecrets(kbErr.Error())),
			)
		} else if cleanHits := filterCleanPublishedKBHits(rawHits); cleanHits != "" {
			meta["kb_published_hit"] = guard.MetaFlagTrue
			replyDraft := buildKBQAReply(cfg.Identity.ReplyPrefix, cleanHits)
			if e.shouldGateShortCircuitReply(ev, route, p.gate, meta) {
				return e.deliverShortCircuitDMDraft(ctx, ev, route, p.gate, replyDraft, meta, "kb_qa_hit_dm_draft", start)
			}
			if exit := e.verifyPreSendMandateStage(ctx, ev, route, p.gate, meta, e.isExternalAutoReply(ev), start); exit != nil {
				return exit
			}
			durationMS := time.Since(start).Milliseconds()
			e.recordAudit(ctx, ev.ActorID, "event.kb_qa_hit", route.AgentName, "ok",
				fmt.Sprintf("intent=kb_qa confidence=%.2f zero_executor=true", verdict.Confidence), durationMS)
			return &stageExit{
				result: HandleResult{
					RequestID:  ev.RequestID,
					Status:     "ok",
					Route:      route,
					Reply:      replyDraft,
					GateState:  &p.gate,
					DurationMS: durationMS,
				},
			}
		}
	}

	// KB miss (or only code_drift / draft notes found): automatically escalate to triage dispatch.
	meta[guard.MetaKeyIntent] = guard.IntentTriage
	meta["kb_qa_escalated"] = guard.MetaFlagTrue
	p.meta = meta
	e.recordAudit(ctx, ev.ActorID, "event.kb_qa_escalated", route.AgentName, "escalated",
		"kb_qa miss or code_drift; escalating to triage", time.Since(start).Milliseconds())
	return nil
}

func filterCleanPublishedKBHits(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	paragraphs := strings.Split(trimmed, "\n\n")
	var (
		blocks []string
		cur    []string
	)
	for _, para := range paragraphs {
		p := strings.TrimSpace(para)
		if p == "" {
			continue
		}
		if reKBHitStart.MatchString(p) && len(cur) > 0 {
			blocks = append(blocks, strings.Join(cur, "\n\n"))
			cur = []string{p}
		} else {
			cur = append(cur, p)
		}
	}
	if len(cur) > 0 {
		blocks = append(blocks, strings.Join(cur, "\n\n"))
	}

	kept := make([]string, 0, len(blocks))
	for _, blk := range blocks {
		low := strings.ToLower(blk)
		if strings.Contains(blk, "[⚠️ Referenced code paths changed") ||
			strings.Contains(low, "code_drift") ||
			strings.Contains(blk, "[Draft - 待人工核验]") ||
			strings.Contains(low, "status: draft") ||
			strings.Contains(low, "status: archived") ||
			strings.Contains(low, "status: superseded") {
			continue
		}
		kept = append(kept, blk)
	}
	return strings.TrimSpace(strings.Join(kept, "\n\n"))
}

func buildKBQAReply(replyPrefix, cleanHits string) string {
	pfx := strings.TrimSpace(replyPrefix)
	body := "根据已发布知识库：\n\n" + strings.TrimSpace(cleanHits)
	if pfx == "" {
		return body
	}
	return pfx + " " + body
}

func (e *Engine) shouldGateShortCircuitReply(ev sdk.Event, route intake.RouteResult, gate store.GateState, meta map[string]string) bool {
	if meta != nil && strings.EqualFold(strings.TrimSpace(meta["auto_reply"]), "false") {
		return true
	}
	if e.Radar().ShouldInterceptIntoDMDraft(ev, route, gate, meta) {
		return true
	}
	if gate.Mode == config.GateAllManual && !e.Radar().IsConfiguredOwner(ev.ActorID) {
		return true
	}
	return false
}

func (e *Engine) deliverShortCircuitDMDraft(
	ctx context.Context,
	ev sdk.Event,
	route intake.RouteResult,
	gate store.GateState,
	draftReply string,
	meta map[string]string,
	auditReason string,
	start time.Time,
) *stageExit {
	if e.store == nil {
		durationMS := time.Since(start).Milliseconds()
		return &stageExit{
			result: HandleResult{
				RequestID:           ev.RequestID,
				Status:              metricStatusGateBlocked,
				Route:               route,
				SuppressSourceReply: true,
				GateState:           &gate,
				DurationMS:          durationMS,
			},
		}
	}
	res, err := e.Radar().InterceptRadarDMDraft(ctx, ev, route, gate, sdk.DispatchResult{
		Executor:  "kernel_gate",
		AgentName: route.AgentName,
		Output:    draftReply,
		Metadata:  meta,
	}, draftReply, meta, start)
	if err != nil {
		return &stageExit{err: err}
	}
	e.recordAudit(ctx, ev.ActorID, "event.admission_stage2", route.AgentName, metricStatusPendingApproval, auditReason, time.Since(start).Milliseconds())
	return &stageExit{result: res}
}

// queueAllManualApproval implements the ALL_MANUAL gate: non-owner channel actors get their
// dispatch queued as a pending human approval instead of executing.
func (e *Engine) queueAllManualApproval(ctx context.Context, p *dispatchPipeline) *stageExit {
	ev, meta, route, start := p.ev, p.meta, p.route, p.start
	gate := p.gate

	if gate.Mode != config.GateAllManual || e.Radar().IsConfiguredOwner(ev.ActorID) {
		return nil
	}
	subject := guard.TruncateRunes(guard.NonEmpty(route.Body, ev.Text), 120)
	prompt := composeUntrustedWithQuoted(ev.UntrustedPayload, route.Body, meta[sdk.MetaKeyQuotedText], meta[sdk.MetaKeyContextWindow])
	apr, aprErr := e.RequestApproval(ctx, store.ApprovalKindTaskDispatch, route.AgentName, subject, ApprovalPayload{
		Prompt:   prompt,
		Metadata: meta,
	}, ev.Channel, ev.ThreadID)
	replyPrefix := ""
	if cfg := e.currentConfig(); cfg != nil {
		replyPrefix = cfg.Identity.ReplyPrefix
	}
	if aprErr != nil {
		e.recordAudit(ctx, ev.ActorID, "event.dispatch", route.AgentName, "blocked", "manual approval required", time.Since(start).Milliseconds())
		return &stageExit{
			result: HandleResult{
				RequestID:           ev.RequestID,
				Status:              metricStatusGateBlocked,
				Route:               route,
				Reply:               fmt.Sprintf("%s Execution gated by ALL_MANUAL policy; operator approval required.", replyPrefix),
				SuppressSourceReply: true,
				GateState:           &gate,
				DurationMS:          time.Since(start).Milliseconds(),
			},
			err: errcode.ErrGateBlocked.WithMsg("manual approval required by ALL_MANUAL gate"),
		}
	}
	e.deliverApprovalCard(ctx, apr, ev, prompt)
	e.recordAudit(ctx, ev.ActorID, "event.dispatch", route.AgentName, metricStatusPendingApproval, fmt.Sprintf("queued approval %s (%s)", apr.ID, apr.Subject), time.Since(start).Milliseconds())
	return &stageExit{
		result: HandleResult{
			RequestID:           ev.RequestID,
			Status:              metricStatusPendingApproval,
			Route:               route,
			Reply:               fmt.Sprintf("%s Queued approval %s for %s; operator confirmation required.", replyPrefix, apr.ID, route.AgentName),
			SuppressSourceReply: true,
			GateState:           &gate,
			Approval:            &apr,
			DurationMS:          time.Since(start).Milliseconds(),
		},
		err: errcode.ErrGateBlocked.WithMsg(fmt.Sprintf("manual approval required (%s queued)", apr.ID)),
	}
}
