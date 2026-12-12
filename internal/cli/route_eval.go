package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// RouteEvalCase defines one zero-side-effect routing & admission benchmark case.
type RouteEvalCase struct {
	ID              string `json:"id"`
	Channel         string `json:"channel,omitempty"`
	ThreadID        string `json:"thread_id,omitempty"`
	ThreadName      string `json:"thread_name,omitempty"`
	ChatType        string `json:"chat_type,omitempty"`
	ActorID         string `json:"actor_id,omitempty"`
	Text            string `json:"text"`
	QuotedText      string `json:"quoted_text,omitempty"`
	ExpectedAllowed *bool  `json:"expected_allowed,omitempty"`
	ExpectedAgent   string `json:"expected_agent,omitempty"`
	ExpectedMode    string `json:"expected_mode,omitempty"`
}

// RouteEvalClassMetrics reports Precision, Recall, and F1 for an agent or admission decision bucket.
type RouteEvalClassMetrics struct {
	TP        int     `json:"tp"`
	FP        int     `json:"fp"`
	FN        int     `json:"fn"`
	Precision float64 `json:"precision"`
	Recall    float64 `json:"recall"`
	F1        float64 `json:"f1"`
}

// RouteEvalCaseOutcome records the actual vs expected verdict for a single RouteEvalCase.
type RouteEvalCaseOutcome struct {
	ID           string                   `json:"id"`
	Pass         bool                     `json:"pass"`
	Mismatches   []string                 `json:"mismatches,omitempty"`
	Allowed      bool                     `json:"allowed"`
	Decision     string                   `json:"decision"`
	TargetAgent  string                   `json:"target_agent"`
	Mode         string                   `json:"mode"`
	MatchedLayer string                   `json:"matched_layer,omitempty"`
	MatchedRule  string                   `json:"matched_rule,omitempty"`
	LatencyUS    int64                    `json:"latency_us"`
	Result       intake.RouteDryRunResult `json:"result"`
}

func (a *app) newRouteCmd() *cobra.Command {
	routeCmd := &cobra.Command{
		Use:   "route",
		Short: "Evaluate layered routing and admission rules offline with zero side effects",
	}

	var (
		casesFile      string
		liveClassifier bool
	)
	evalCmd := &cobra.Command{
		Use:   "eval",
		Short: "Run a JSON routing & admission evaluation suite and report Precision, Recall, F1, and p50/p95 latency",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if strings.TrimSpace(casesFile) == "" {
				return errcode.ErrParamMissing.WithMsg("--cases <file.json> is required")
			}

			cases, err := loadRouteEvalCases(casesFile)
			if err != nil {
				return err
			}
			if len(cases) == 0 {
				return errcode.ErrParamInvalid.WithMsg("route evaluation fixture contains zero cases")
			}

			cfg, err := config.Load(a.workspaceDir, a.configPath)
			if err != nil {
				return err
			}
			// Zero-side-effect router setup: do NOT open workspace store or write DirectoryCache files.
			cfgCopy := *cfg
			cfgCopy.Workspace.DataDir = ""
			host, err := pluginhost.LoadWithContext(ctx, &cfgCopy, nil)
			if err != nil {
				return err
			}
			router := intake.NewRouter(&cfgCopy)
			if host != nil {
				router.RegisterAgents(host.DeclarativeAgents())
			}

			var classifier intake.IntentClassifier
			if liveClassifier && cfgCopy.Admission.Classifier.Enabled {
				classifier = intake.NewHTTPIntentClassifier(cfgCopy.Admission.Classifier)
			}

			outcomes := make([]RouteEvalCaseOutcome, 0, len(cases))
			latencies := make([]int64, 0, len(cases))
			passedCount := 0

			agentLabels := make(map[string]struct{})
			decisionLabels := map[string]struct{}{
				intake.AdmissionDecisionAllow:  {},
				intake.AdmissionDecisionIgnore: {},
			}
			type labelPair struct {
				expected string
				actual   string
			}
			var agentPairs []labelPair
			var decisionPairs []labelPair

			for idx, tc := range cases {
				caseID := strings.TrimSpace(tc.ID)
				if caseID == "" {
					caseID = fmt.Sprintf("case-%d", idx+1)
				}
				meta := map[string]string{}
				if strings.TrimSpace(tc.ChatType) != "" {
					meta[sdk.MetaKeyChatType] = strings.TrimSpace(tc.ChatType)
				}
				if strings.TrimSpace(tc.ThreadName) != "" {
					meta[sdk.MetaKeyThreadName] = strings.TrimSpace(tc.ThreadName)
				}
				if strings.TrimSpace(tc.QuotedText) != "" {
					meta[sdk.MetaKeyQuotedText] = tc.QuotedText
				}
				ev := sdk.Event{
					ID:       caseID,
					Channel:  strings.TrimSpace(tc.Channel),
					ThreadID: strings.TrimSpace(tc.ThreadID),
					ActorID:  strings.TrimSpace(tc.ActorID),
					Text:     tc.Text,
					Metadata: meta,
				}
				res, dryErr := intake.EvaluateRouteDryRun(ctx, cfgCopy, router, host, classifier, ev)
				if dryErr != nil {
					return dryErr
				}

				var mismatches []string
				if tc.ExpectedAllowed != nil {
					if res.Allowed != *tc.ExpectedAllowed {
						mismatches = append(mismatches, fmt.Sprintf("allowed: expected %v, got %v (%s)", *tc.ExpectedAllowed, res.Allowed, res.Decision))
					}
					expDec := intake.AdmissionDecisionIgnore
					if *tc.ExpectedAllowed {
						expDec = intake.AdmissionDecisionAllow
					}
					actDec := intake.AdmissionDecisionIgnore
					if res.Allowed {
						actDec = intake.AdmissionDecisionAllow
					}
					decisionPairs = append(decisionPairs, labelPair{expected: expDec, actual: actDec})
				}

				expAgent := strings.TrimSpace(tc.ExpectedAgent)
				actAgent := strings.TrimSpace(res.TargetAgent)
				if expAgent != "" || (tc.ExpectedAllowed != nil && !*tc.ExpectedAllowed) {
					if expAgent != "" && !strings.EqualFold(expAgent, actAgent) {
						mismatches = append(mismatches, fmt.Sprintf("agent: expected %q, got %q", expAgent, actAgent))
					}
					if expAgent != "" {
						agentLabels[expAgent] = struct{}{}
					}
					if actAgent != "" {
						agentLabels[actAgent] = struct{}{}
					}
					agentPairs = append(agentPairs, labelPair{expected: expAgent, actual: actAgent})
				}

				if expMode := strings.TrimSpace(tc.ExpectedMode); expMode != "" && !strings.EqualFold(expMode, res.Mode) {
					mismatches = append(mismatches, fmt.Sprintf("mode: expected %q, got %q", expMode, res.Mode))
				}

				pass := len(mismatches) == 0
				if pass {
					passedCount++
				}
				latencies = append(latencies, res.LatencyUS)
				outcomes = append(outcomes, RouteEvalCaseOutcome{
					ID:           caseID,
					Pass:         pass,
					Mismatches:   mismatches,
					Allowed:      res.Allowed,
					Decision:     res.Decision,
					TargetAgent:  res.TargetAgent,
					Mode:         res.Mode,
					MatchedLayer: res.MatchedLayer,
					MatchedRule:  res.MatchedRule,
					LatencyUS:    res.LatencyUS,
					Result:       res,
				})
			}

			perAgent := computeClassMetrics(agentLabels, func() [][2]string {
				out := make([][2]string, len(agentPairs))
				for i, p := range agentPairs {
					out[i] = [2]string{p.expected, p.actual}
				}
				return out
			}())
			perDecision := computeClassMetrics(decisionLabels, func() [][2]string {
				out := make([][2]string, len(decisionPairs))
				for i, p := range decisionPairs {
					out[i] = [2]string{p.expected, p.actual}
				}
				return out
			}())

			p50, p95 := computeLatencyPercentilesInt64(latencies)
			passRate := roundFloat4(float64(passedCount) / float64(len(cases)))

			return response.OK(ctx, map[string]any{
				"total":           len(cases),
				"passed":          passedCount,
				"failed":          len(cases) - passedCount,
				"pass_rate":       passRate,
				"live_classifier": liveClassifier,
				"latency_p50_us":  p50,
				"latency_p95_us":  p95,
				"per_agent":       perAgent,
				"per_decision":    perDecision,
				"cases":           outcomes,
			})
		},
	}
	evalCmd.Flags().StringVar(&casesFile, "cases", "", "Path to JSON fixture file containing routing evaluation cases")
	evalCmd.Flags().BoolVar(&liveClassifier, "live-classifier", false, "Invoke configured Stage-2 IntentClassifier for ambiguous group messages")

	evalCmd.AddCommand(a.newRouteEvalCaptureCmd())
	routeCmd.AddCommand(evalCmd)
	return routeCmd
}

const (
	captureSourceAll           = "all"
	captureSourceObserveShadow = "observe_shadow"
	captureSourceApprovals     = "approvals"
	captureSourceOverrides     = "overrides"
	captureSourceTrace         = "trace"
	auditActionRouteOverride   = "event.route_override"
)

var (
	reEmailPII = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	reURLQuery = regexp.MustCompile(`(https?://[^\s?]+)\?\S+`)
)

func (a *app) newRouteEvalCaptureCmd() *cobra.Command {
	var (
		source  string
		ref     string
		outPath string
		limit   int
	)
	cmd := &cobra.Command{
		Use:   "capture",
		Short: "Export redacted observe_shadow, approval-override, and causal-trace samples as route eval golden fixtures",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			src := strings.ToLower(strings.TrimSpace(source))
			trimmedRef := strings.TrimSpace(ref)
			if trimmedRef != "" && src == "" {
				src = captureSourceTrace
			}
			if src == "" {
				src = captureSourceAll
			}
			switch src {
			case captureSourceAll, captureSourceObserveShadow, captureSourceApprovals, captureSourceOverrides, captureSourceTrace:
			default:
				return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported capture source %q", source))
			}
			if src == captureSourceTrace && trimmedRef == "" {
				return errcode.ErrParamMissing.WithMsg("--ref is required when --source=trace")
			}
			if limit <= 0 {
				limit = 50
			}
			if limit > 500 {
				limit = 500
			}

			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			cases, err := captureRouteEvalCases(ctx, deps.store, deps.cfg, src, trimmedRef, limit)
			if err != nil {
				return err
			}

			cleanOut := strings.TrimSpace(outPath)
			if cleanOut != "" {
				if writeErr := writeRouteEvalFixture(cleanOut, cases); writeErr != nil {
					return writeErr
				}
			}

			return response.OK(ctx, map[string]any{
				"source": src,
				"ref":    trimmedRef,
				"count":  len(cases),
				"out":    cleanOut,
				"cases":  cases,
			})
		},
	}
	cmd.Flags().StringVar(&source, "source", captureSourceAll, "Capture source: all | observe_shadow | approvals | overrides | trace")
	cmd.Flags().StringVar(&ref, "ref", "", "Optional causal trace reference ID (request_id, task_id, approval_id, effect_id)")
	cmd.Flags().StringVar(&outPath, "out", "", "Optional path to write the redacted golden JSON fixture")
	cmd.Flags().IntVar(&limit, "limit", 50, "Maximum records to inspect per source")
	return cmd
}

func captureRouteEvalCases(
	ctx context.Context,
	st store.Repository,
	cfg *config.Config,
	source, ref string,
	limit int,
) ([]RouteEvalCase, error) {
	if store.IsNil(st) {
		return nil, errcode.ErrConfigInvalid.WithMsg("store is required for route eval capture")
	}

	var collected []RouteEvalCase
	if ref != "" {
		trace, err := st.TraceWhy(ctx, ref)
		if err != nil {
			return nil, err
		}
		collected = append(collected, extractCasesFromWhyTrace(trace, cfg)...)
		return dedupeAndRedactRouteEvalCases(collected), nil
	}

	if source == captureSourceAll || source == captureSourceObserveShadow {
		audits, err := st.QueryAudits(ctx, store.AuditFilter{
			Action: intake.AuditActionObserveShadow,
			Limit:  limit,
		})
		if err != nil {
			return nil, err
		}
		for _, au := range audits {
			if tc, ok := captureCaseFromObserveShadow(ctx, st, cfg, au); ok {
				collected = append(collected, tc)
			}
		}
	}

	if source == captureSourceAll || source == captureSourceApprovals || source == captureSourceOverrides {
		approvals, err := st.ListApprovals(ctx, "", limit)
		if err != nil {
			return nil, err
		}
		for _, apr := range approvals {
			if source == captureSourceOverrides &&
				apr.Status != store.ApprovalRejected &&
				apr.Status != store.ApprovalApproved &&
				apr.Status != store.ApprovalResolvedByOwner {
				continue
			}
			if tc, ok := captureCaseFromApproval(apr); ok {
				collected = append(collected, tc)
			}
		}

		overrideAudits, err := st.QueryAudits(ctx, store.AuditFilter{
			Action: auditActionRouteOverride,
			Limit:  limit,
		})
		if err != nil {
			return nil, err
		}
		for _, au := range overrideAudits {
			if au.Status != "ok" {
				continue
			}
			if tc, ok := captureCaseFromRouteOverride(ctx, st, cfg, au); ok {
				collected = append(collected, tc)
			}
		}
	}

	return dedupeAndRedactRouteEvalCases(collected), nil
}

func extractCasesFromWhyTrace(trace store.WhyTrace, cfg *config.Config) []RouteEvalCase {
	out := make([]RouteEvalCase, 0, len(trace.DeferredEvents)+len(trace.Approvals)+len(trace.Audits)+len(trace.Tasks))
	seenReq := make(map[string]struct{})

	approvalByReq := make(map[string]store.Approval, len(trace.Approvals))
	for _, apr := range trace.Approvals {
		if apr.RequestID != "" {
			approvalByReq[apr.RequestID] = apr
		}
		if tc, ok := captureCaseFromApproval(apr); ok {
			tc.ID = fmt.Sprintf("trace-%s-%s", trace.Ref, apr.ID)
			out = append(out, tc)
			if apr.RequestID != "" {
				seenReq[apr.RequestID] = struct{}{}
			}
		}
	}

	taskByReq := make(map[string]store.Task, len(trace.Tasks))
	for _, tk := range trace.Tasks {
		if tk.RequestID != "" {
			taskByReq[tk.RequestID] = tk
		}
	}

	for _, df := range trace.DeferredEvents {
		var ev sdk.Event
		if json.Unmarshal([]byte(df.EventJSON), &ev) != nil || strings.TrimSpace(ev.Text) == "" {
			continue
		}
		tc := eventToRouteEvalCase(fmt.Sprintf("trace-%s-%s", trace.Ref, df.ID), ev)
		if apr, ok := approvalByReq[ev.RequestID]; ok {
			applyApprovalExpectation(&tc, apr)
		} else if tk, ok := taskByReq[ev.RequestID]; ok {
			tc.ExpectedAllowed = boolPtr(true)
			tc.ExpectedAgent = tk.AgentName
		}
		out = append(out, tc)
		if ev.RequestID != "" {
			seenReq[ev.RequestID] = struct{}{}
		}
	}

	for _, au := range trace.Audits {
		if au.RequestID != "" {
			if _, already := seenReq[au.RequestID]; already {
				continue
			}
		}
		switch au.Action {
		case intake.AuditActionObserveShadow:
			fields := parseKVSummary(au.Summary)
			agent := firstNonEmpty(fields["agent"], au.Target)
			ch := firstNonEmpty(fields["channel"], "cli")
			txt := firstNonEmpty(synthesizeAgentProbeText(cfg, agent, ""), au.Summary)
			out = append(out, RouteEvalCase{
				ID:              fmt.Sprintf("trace-%s-audit-%d", trace.Ref, au.ID),
				Channel:         ch,
				ActorID:         au.Actor,
				Text:            txt,
				ExpectedAllowed: boolPtr(true),
				ExpectedAgent:   agent,
			})
			if au.RequestID != "" {
				seenReq[au.RequestID] = struct{}{}
			}
		case auditActionRouteOverride:
			if au.Status == "ok" {
				out = append(out, RouteEvalCase{
					ID:              fmt.Sprintf("trace-%s-override-%d", trace.Ref, au.ID),
					ActorID:         au.Actor,
					Text:            firstNonEmpty(synthesizeAgentProbeText(cfg, au.Target, ""), au.Summary),
					ExpectedAllowed: boolPtr(true),
					ExpectedAgent:   au.Target,
				})
				if au.RequestID != "" {
					seenReq[au.RequestID] = struct{}{}
				}
			}
		case intake.AuditActionAdmissionIgnored:
			out = append(out, RouteEvalCase{
				ID:              fmt.Sprintf("trace-%s-ignored-%d", trace.Ref, au.ID),
				Channel:         au.Target,
				ActorID:         au.Actor,
				Text:            "ok",
				ExpectedAllowed: boolPtr(false),
				ExpectedMode:    intake.RouteModeIgnore,
			})
		}
	}

	for _, tk := range trace.Tasks {
		if tk.RequestID != "" {
			if _, already := seenReq[tk.RequestID]; already {
				continue
			}
		}
		if strings.TrimSpace(tk.Title) == "" {
			continue
		}
		out = append(out, RouteEvalCase{
			ID:              fmt.Sprintf("trace-%s-%s", trace.Ref, tk.ID),
			Channel:         tk.Channel,
			Text:            synthesizeAgentProbeText(cfg, tk.AgentName, tk.Title),
			ExpectedAllowed: boolPtr(true),
			ExpectedAgent:   tk.AgentName,
		})
	}
	return out
}

func captureCaseFromObserveShadow(ctx context.Context, st store.Repository, cfg *config.Config, au store.AuditEntry) (RouteEvalCase, bool) {
	fields := parseKVSummary(au.Summary)
	agent := firstNonEmpty(fields["agent"], au.Target)
	ch := firstNonEmpty(fields["channel"], "cli")
	if au.RequestID != "" {
		if trace, err := st.TraceWhy(ctx, au.RequestID); err == nil {
			for _, df := range trace.DeferredEvents {
				var ev sdk.Event
				if json.Unmarshal([]byte(df.EventJSON), &ev) == nil && strings.TrimSpace(ev.Text) != "" {
					tc := eventToRouteEvalCase(fmt.Sprintf("shadow-%s", au.RequestID), ev)
					tc.ExpectedAllowed = boolPtr(true)
					tc.ExpectedAgent = agent
					return tc, true
				}
			}
			for _, apr := range trace.Approvals {
				if tc, ok := captureCaseFromApproval(apr); ok {
					tc.ID = fmt.Sprintf("shadow-%s", au.RequestID)
					tc.ExpectedAllowed = boolPtr(true)
					tc.ExpectedAgent = agent
					return tc, true
				}
			}
		}
		if pending, listErr := st.ListPendingDeferredEvents(ctx, 100); listErr == nil {
			for _, df := range pending {
				var ev sdk.Event
				if json.Unmarshal([]byte(df.EventJSON), &ev) == nil &&
					ev.RequestID == au.RequestID &&
					strings.TrimSpace(ev.Text) != "" {
					tc := eventToRouteEvalCase(fmt.Sprintf("shadow-%s", au.RequestID), ev)
					tc.ExpectedAllowed = boolPtr(true)
					tc.ExpectedAgent = agent
					return tc, true
				}
			}
		}
	}
	probe := synthesizeAgentProbeText(cfg, agent, "")
	if probe == "" {
		return RouteEvalCase{}, false
	}
	return RouteEvalCase{
		ID:              fmt.Sprintf("shadow-%d", au.ID),
		Channel:         ch,
		ActorID:         au.Actor,
		Text:            probe,
		ExpectedAllowed: boolPtr(true),
		ExpectedAgent:   agent,
	}, true
}

func captureCaseFromApproval(apr store.Approval) (RouteEvalCase, bool) {
	var payload store.ApprovalPayload
	if raw := strings.TrimSpace(apr.PayloadJSON); raw != "" {
		_ = json.Unmarshal([]byte(raw), &payload)
	}
	text := firstNonEmpty(payload.OriginalText, payload.Prompt, apr.Subject)
	if strings.TrimSpace(text) == "" {
		return RouteEvalCase{}, false
	}
	tc := RouteEvalCase{
		ID:       fmt.Sprintf("apr-%s", apr.ID),
		Channel:  strings.TrimSpace(apr.Channel),
		ThreadID: firstNonEmpty(payload.SourceChatID, apr.ThreadID),
		Text:     text,
	}
	if payload.Metadata != nil {
		tc.ChatType = strings.TrimSpace(payload.Metadata[sdk.MetaKeyChatType])
		tc.ThreadName = strings.TrimSpace(payload.Metadata[sdk.MetaKeyThreadName])
		tc.QuotedText = strings.TrimSpace(payload.Metadata[sdk.MetaKeyQuotedText])
		tc.ActorID = strings.TrimSpace(payload.Metadata[sdk.MetaKeyActorID])
	}
	applyApprovalExpectation(&tc, apr)
	return tc, true
}

func captureCaseFromRouteOverride(ctx context.Context, st store.Repository, cfg *config.Config, au store.AuditEntry) (RouteEvalCase, bool) {
	targetAgent := strings.TrimSpace(au.Target)
	if targetAgent == "" {
		return RouteEvalCase{}, false
	}
	if au.RequestID != "" {
		if trace, err := st.TraceWhy(ctx, au.RequestID); err == nil {
			for _, df := range trace.DeferredEvents {
				var ev sdk.Event
				if json.Unmarshal([]byte(df.EventJSON), &ev) == nil && strings.TrimSpace(ev.Text) != "" {
					tc := eventToRouteEvalCase(fmt.Sprintf("override-%d", au.ID), ev)
					tc.ExpectedAllowed = boolPtr(true)
					tc.ExpectedAgent = targetAgent
					return tc, true
				}
			}
			for _, apr := range trace.Approvals {
				if tc, ok := captureCaseFromApproval(apr); ok {
					tc.ID = fmt.Sprintf("override-%d", au.ID)
					tc.ExpectedAllowed = boolPtr(true)
					tc.ExpectedAgent = targetAgent
					return tc, true
				}
			}
		}
	}
	probe := synthesizeAgentProbeText(cfg, targetAgent, "")
	if probe == "" {
		return RouteEvalCase{}, false
	}
	return RouteEvalCase{
		ID:              fmt.Sprintf("override-%d", au.ID),
		ActorID:         au.Actor,
		Text:            probe,
		ExpectedAllowed: boolPtr(true),
		ExpectedAgent:   targetAgent,
	}, true
}

func applyApprovalExpectation(tc *RouteEvalCase, apr store.Approval) {
	if tc == nil {
		return
	}
	switch apr.Status {
	case store.ApprovalRejected:
		tc.ExpectedAllowed = boolPtr(false)
		tc.ExpectedAgent = ""
		tc.ExpectedMode = intake.RouteModeIgnore
	default:
		tc.ExpectedAllowed = boolPtr(true)
		tc.ExpectedAgent = strings.TrimSpace(apr.TargetAgent)
	}
}

func eventToRouteEvalCase(id string, ev sdk.Event) RouteEvalCase {
	tc := RouteEvalCase{
		ID:       id,
		Channel:  strings.TrimSpace(ev.Channel),
		ThreadID: strings.TrimSpace(ev.ThreadID),
		ActorID:  strings.TrimSpace(ev.ActorID),
		Text:     ev.Text,
	}
	if ev.Metadata != nil {
		tc.ChatType = strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType])
		tc.ThreadName = strings.TrimSpace(ev.Metadata[sdk.MetaKeyThreadName])
		tc.QuotedText = strings.TrimSpace(ev.Metadata[sdk.MetaKeyQuotedText])
	}
	return tc
}

func synthesizeAgentProbeText(cfg *config.Config, agentName, fallback string) string {
	if cfg != nil {
		if ag, ok := cfg.Agents[strings.TrimSpace(agentName)]; ok {
			if pfx := strings.TrimSpace(ag.RoutePrefix); pfx != "" {
				if strings.TrimSpace(fallback) != "" {
					return pfx + " " + strings.TrimSpace(fallback)
				}
				return pfx + " check status"
			}
			if len(ag.MentionAliases) > 0 && strings.TrimSpace(ag.MentionAliases[0]) != "" {
				alias := strings.TrimSpace(ag.MentionAliases[0])
				if strings.TrimSpace(fallback) != "" {
					return "@" + alias + " " + strings.TrimSpace(fallback)
				}
				return "@" + alias + " check status"
			}
		}
	}
	return strings.TrimSpace(fallback)
}

func parseKVSummary(summary string) map[string]string {
	out := make(map[string]string)
	for _, tok := range strings.Fields(summary) {
		k, v, ok := strings.Cut(tok, "=")
		if ok && k != "" {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return out
}

func dedupeAndRedactRouteEvalCases(in []RouteEvalCase) []RouteEvalCase {
	out := make([]RouteEvalCase, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, raw := range in {
		c := redactRouteEvalCase(raw)
		if strings.TrimSpace(c.Text) == "" {
			continue
		}
		key := strings.Join([]string{c.Channel, c.ChatType, c.Text, c.ExpectedAgent}, "\x00")
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, c)
	}
	return out
}

func redactRouteEvalCase(tc RouteEvalCase) RouteEvalCase {
	tc.Text = redactEvalText(tc.Text)
	tc.QuotedText = redactEvalText(tc.QuotedText)
	tc.ThreadName = redactEvalText(tc.ThreadName)
	if a := strings.TrimSpace(tc.ActorID); a != "" {
		tc.ActorID = "actor-" + shortHashHex8(a)
	}
	if th := strings.TrimSpace(tc.ThreadID); th != "" {
		tc.ThreadID = "thread-" + shortHashHex8(th)
	}
	return tc
}

func redactEvalText(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = logger.RedactSecrets(s)
	s = reEmailPII.ReplaceAllString(s, "[redacted-email]")
	s = reURLQuery.ReplaceAllString(s, "$1?[redacted]")
	return s
}

func shortHashHex8(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:4])
}

func writeRouteEvalFixture(outPath string, cases []RouteEvalCase) error {
	clean := filepath.Clean(outPath)
	if info, err := os.Lstat(clean); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("refusing to write fixture through symlink %q", clean))
	}
	dir := filepath.Dir(clean)
	if dir != "" && dir != "." {
		if mkErr := os.MkdirAll(dir, 0o750); mkErr != nil {
			return errcode.ErrInternal.WithMsg(fmt.Sprintf("failed creating fixture directory: %v", mkErr)).Wrap(mkErr)
		}
	}
	raw, err := json.MarshalIndent(cases, "", "  ")
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	raw = append(raw, '\n')
	if wErr := os.WriteFile(clean, raw, 0o600); wErr != nil {
		return errcode.ErrInternal.WithMsg(fmt.Sprintf("failed writing fixture %q: %v", clean, wErr)).Wrap(wErr)
	}
	return nil
}

func boolPtr(v bool) *bool { return &v }

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func loadRouteEvalCases(filePath string) ([]RouteEvalCase, error) {
	raw, err := os.ReadFile(filePath) // #nosec G304 -- explicit operator-supplied evaluation fixture path
	if err != nil {
		return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("failed to read cases file %q: %v", filePath, err)).Wrap(err)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errcode.ErrParamInvalid.WithMsg("cases JSON file is empty")
	}
	if trimmed[0] == '[' {
		var cases []RouteEvalCase
		if uErr := json.Unmarshal(trimmed, &cases); uErr != nil {
			return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid cases JSON array: %v", uErr)).Wrap(uErr)
		}
		return cases, nil
	}
	var wrapper struct {
		Cases []RouteEvalCase `json:"cases"`
	}
	if uErr := json.Unmarshal(trimmed, &wrapper); uErr != nil {
		return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid cases JSON object: %v", uErr)).Wrap(uErr)
	}
	return wrapper.Cases, nil
}

func computeClassMetrics(labels map[string]struct{}, pairs [][2]string) map[string]RouteEvalClassMetrics {
	out := make(map[string]RouteEvalClassMetrics, len(labels))
	keys := make([]string, 0, len(labels))
	for k := range labels {
		if k != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, label := range keys {
		var tp, fp, fn int
		for _, p := range pairs {
			expMatch := strings.EqualFold(p[0], label)
			actMatch := strings.EqualFold(p[1], label)
			switch {
			case expMatch && actMatch:
				tp++
			case !expMatch && actMatch:
				fp++
			case expMatch && !actMatch:
				fn++
			}
		}
		var prec, rec, f1 float64
		if tp+fp > 0 {
			prec = float64(tp) / float64(tp+fp)
		}
		if tp+fn > 0 {
			rec = float64(tp) / float64(tp+fn)
		}
		if prec+rec > 0 {
			f1 = 2 * prec * rec / (prec + rec)
		}
		out[label] = RouteEvalClassMetrics{
			TP:        tp,
			FP:        fp,
			FN:        fn,
			Precision: roundFloat4(prec),
			Recall:    roundFloat4(rec),
			F1:        roundFloat4(f1),
		}
	}
	return out
}

func computeLatencyPercentilesInt64(samples []int64) (p50, p95 int64) {
	if len(samples) == 0 {
		return 0, 0
	}
	sorted := append([]int64(nil), samples...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	idx50 := int(math.Ceil(0.50*float64(len(sorted)))) - 1
	if idx50 < 0 {
		idx50 = 0
	}
	idx95 := int(math.Ceil(0.95*float64(len(sorted)))) - 1
	if idx95 < 0 {
		idx95 = 0
	}
	if idx95 >= len(sorted) {
		idx95 = len(sorted) - 1
	}
	return sorted[idx50], sorted[idx95]
}

func roundFloat4(v float64) float64 {
	return math.Round(v*10_000) / 10_000
}
