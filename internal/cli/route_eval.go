package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/pkg/errcode"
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

	routeCmd.AddCommand(evalCmd)
	return routeCmd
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
