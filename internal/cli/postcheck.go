package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/logfilter"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
)

const (
	postCheckDefaultWindowMin = 10
	postCheckDefaultMaxLogs   = 5
	postCheckProbeTimeout     = 45 * time.Second
	jsonLiteralFalse          = "false"
	cardStatusFinish          = "finish"
	cardStatusError           = "error"
)

func (a *app) newJobPostCheckCmd() *cobra.Command {
	var (
		filterLogs    bool
		logsFile      string
		whitelistPath string
		probeCmd      string
		probeFile     string
		service       string
		env           string
		windowMinutes int
		restartThresh int
		errorThresh   int
		maxLogs       int
		waitReady     time.Duration
		pollInterval  time.Duration
		probeTimeout  time.Duration
		cardCorrKey   string
		cardChannel   string
	)
	cmd := &cobra.Command{
		Use:   "post-check",
		Short: "Run 0-Token post-release log filtering or pluggable probe polling with optional card session closure",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			var policy *logfilter.Policy
			if wp := strings.TrimSpace(whitelistPath); wp != "" {
				var err error
				policy, err = logfilter.LoadPolicy(wp)
				if err != nil {
					return errcode.ErrParamInvalid.WithMsg(err.Error())
				}
			}
			flt, err := logfilter.New(policy)
			if err != nil {
				return errcode.ErrParamInvalid.WithMsg(err.Error())
			}

			if filterLogs {
				return runPostCheckFilterLogs(ctx, cmd.InOrStdin(), logsFile, flt, maxLogs)
			}

			if strings.TrimSpace(probeCmd) == "" && strings.TrimSpace(probeFile) == "" {
				return errcode.ErrParamMissing.WithMsg("provide --filter-logs, --probe-cmd, or --probe-file")
			}

			probeFn := buildPostCheckProbeFunc(probeCmd, probeFile, probeTimeout)
			rep, runErr := logfilter.RunPostCheck(ctx, logfilter.PostCheckSpec{
				Service:          service,
				Env:              env,
				WindowMinutes:    windowMinutes,
				RestartThreshold: restartThresh,
				ErrorThreshold:   errorThresh,
				MaxLogSamples:    maxLogs,
				WaitReady:        waitReady,
				PollInterval:     pollInterval,
				Filter:           flt,
				ProbeFunc:        probeFn,
			})
			if runErr != nil {
				return errcode.ErrExecutorFailed.WithMsg(logger.RedactSecrets(runErr.Error()))
			}

			var cardUpdated bool
			if strings.TrimSpace(cardCorrKey) != "" {
				cardUpdated = a.maybeRecordPostCheckCardSession(ctx, cardChannel, cardCorrKey, rep)
			}

			payload := map[string]any{
				"report": rep,
			}
			if strings.TrimSpace(cardCorrKey) != "" {
				payload["card_session_updated"] = cardUpdated
			}
			return response.OK(ctx, payload)
		},
	}

	cmd.Flags().BoolVar(&filterLogs, "filter-logs", false, "Filter and deduplicate raw log entries from --logs-file or stdin")
	cmd.Flags().StringVar(&logsFile, "logs-file", "", "Optional JSON file containing log entries (array or {logs/items/entries/matched_logs: [...]}); defaults to stdin")
	cmd.Flags().StringVar(&whitelistPath, "whitelist", "", "Optional YAML/JSON file with log_noise_patterns, log_noise_regexes, and waiting_fatal_reasons")
	cmd.Flags().StringVar(&probeCmd, "probe-cmd", "", "Shell command emitting ProbeObservation JSON on stdout")
	cmd.Flags().StringVar(&probeFile, "probe-file", "", "Local ProbeObservation JSON file for offline evaluation")
	cmd.Flags().StringVar(&service, "service", "", "Optional service name attached to the post-check report")
	cmd.Flags().StringVar(&env, "env", "", "Optional target environment attached to the post-check report")
	cmd.Flags().IntVar(&windowMinutes, "window-minutes", postCheckDefaultWindowMin, "Observation window in minutes")
	cmd.Flags().IntVar(&restartThresh, "restart-threshold", 1, "Minimum restart count treated as anomaly")
	cmd.Flags().IntVar(&errorThresh, "error-threshold", 1, "Minimum distinct non-noise error log patterns treated as anomaly")
	cmd.Flags().IntVar(&maxLogs, "max-logs", postCheckDefaultMaxLogs, "Maximum deduplicated error log samples returned")
	cmd.Flags().DurationVar(&waitReady, "wait-ready", 0, "Optional readiness grace timeout when only transient not-ready pods exist")
	cmd.Flags().DurationVar(&pollInterval, "poll-interval", 15*time.Second, "Polling interval while waiting for transient not-ready pods")
	cmd.Flags().DurationVar(&probeTimeout, "probe-timeout", postCheckProbeTimeout, "Per-probe command timeout")
	cmd.Flags().StringVar(&cardCorrKey, "card-correlation-key", "", "Optional card_sessions correlation_key to update with terminal post-check status")
	cmd.Flags().StringVar(&cardChannel, "channel", "dingtalk", "Channel name for --card-correlation-key updates")
	return cmd
}

type filterLogVerdict struct {
	Line    string `json:"line"`
	IsNoise bool   `json:"is_noise"`
}

func runPostCheckFilterLogs(ctx context.Context, stdin io.Reader, logsFile string, flt *logfilter.Filter, maxLogs int) error {
	var raw []byte
	var err error
	if p := strings.TrimSpace(logsFile); p != "" {
		raw, err = os.ReadFile(filepath.Clean(p)) // #nosec G304 -- user-supplied logs file path
	} else {
		raw, err = io.ReadAll(io.LimitReader(stdin, 8<<20))
	}
	if err != nil {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("failed reading logs input: %v", err))
	}

	entries, err := parseRawLogEntriesPayload(raw)
	if err != nil {
		return errcode.ErrParamInvalid.WithMsg(err.Error())
	}

	verdicts := make([]filterLogVerdict, 0, len(entries))
	for _, e := range entries {
		verdicts = append(verdicts, filterLogVerdict{
			Line:    e.Message,
			IsNoise: flt.IsNoise(e.Message),
		})
	}
	filtered := flt.FilterEntries(entries, maxLogs)
	return response.OK(ctx, map[string]any{
		"allowlist_count": flt.PatternCount(),
		"input_count":     len(entries),
		"filtered_count":  len(filtered),
		"entries":         filtered,
		"verdicts":        verdicts,
	})
}

func parseRawLogEntriesPayload(raw []byte) ([]logfilter.Entry, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return []logfilter.Entry{}, nil
	}

	var rawList []json.RawMessage
	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(trimmed, &rawList); err != nil {
			return nil, fmt.Errorf("invalid logs JSON array: %w", err)
		}
	case '{':
		var env map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &env); err != nil {
			return nil, fmt.Errorf("invalid logs JSON object: %w", err)
		}
		if errField, hasErr := env["error"]; hasErr && len(bytes.TrimSpace(errField)) > 0 && string(bytes.TrimSpace(errField)) != "null" && string(bytes.TrimSpace(errField)) != `""` {
			return nil, fmt.Errorf("log query payload reported error: %s", string(errField))
		}
		if okField, hasOK := env["ok"]; hasOK && string(bytes.TrimSpace(okField)) == jsonLiteralFalse {
			return nil, fmt.Errorf("log query payload reported ok=false")
		}
		if succField, hasSucc := env["success"]; hasSucc && string(bytes.TrimSpace(succField)) == jsonLiteralFalse {
			return nil, fmt.Errorf("log query payload reported success=false")
		}
		var listRaw json.RawMessage
		var ctxExpanded bool
		if ce, hasCE := env["context_expanded"]; hasCE {
			_ = json.Unmarshal(ce, &ctxExpanded)
		}
		if ctxExpanded {
			if ml, ok := env["matched_logs"]; ok {
				listRaw = ml
			}
		}
		if len(listRaw) == 0 {
			for _, key := range []string{"logs", "items", "entries", "raw_logs"} {
				if v, ok := env[key]; ok {
					listRaw = v
					break
				}
			}
		}
		if len(listRaw) == 0 {
			return nil, fmt.Errorf("log payload missing logs/items/entries list")
		}
		if err := json.Unmarshal(listRaw, &rawList); err != nil {
			return nil, fmt.Errorf("invalid logs list inside payload: %w", err)
		}
	default:
		// Plain line-delimited fallback.
		lines := strings.Split(string(trimmed), "\n")
		out := make([]logfilter.Entry, 0, len(lines))
		for _, l := range lines {
			out = append(out, logfilter.Entry{Message: l})
		}
		return out, nil
	}

	entries := make([]logfilter.Entry, 0, len(rawList))
	for _, item := range rawList {
		t := bytes.TrimSpace(item)
		if len(t) == 0 {
			continue
		}
		if t[0] == '"' {
			var s string
			if err := json.Unmarshal(t, &s); err != nil {
				return nil, fmt.Errorf("invalid string log entry: %w", err)
			}
			entries = append(entries, logfilter.Entry{Message: s})
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal(t, &obj); err != nil {
			return nil, fmt.Errorf("invalid object log entry: %w", err)
		}
		msg := firstStringFromMap(obj, "line", "message", "content")
		ts := firstStringFromMap(obj, "timestamp", "time")
		pod := firstStringFromMap(obj, "pod", "namespace")
		entries = append(entries, logfilter.Entry{Time: ts, Pod: pod, Message: msg})
	}
	return entries, nil
}

func firstStringFromMap(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			if s, isStr := v.(string); isStr && s != "" {
				return s
			}
		}
	}
	return ""
}

func buildPostCheckProbeFunc(probeCmd, probeFile string, timeout time.Duration) func(ctx context.Context) (logfilter.ProbeObservation, error) {
	if pf := strings.TrimSpace(probeFile); pf != "" {
		return func(_ context.Context) (logfilter.ProbeObservation, error) {
			raw, err := os.ReadFile(filepath.Clean(pf)) // #nosec G304 -- user-supplied probe file path
			if err != nil {
				return logfilter.ProbeObservation{}, err
			}
			var obs logfilter.ProbeObservation
			if err := json.Unmarshal(raw, &obs); err != nil {
				return logfilter.ProbeObservation{}, fmt.Errorf("invalid probe JSON: %w", err)
			}
			return obs, nil
		}
	}

	return func(ctx context.Context) (logfilter.ProbeObservation, error) {
		callCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		c := exec.CommandContext(callCtx, "sh", "-c", probeCmd) // #nosec G204 -- explicit operator-supplied --probe-cmd
		var stdout, stderr bytes.Buffer
		c.Stdout = &stdout
		c.Stderr = &stderr
		if err := c.Run(); err != nil {
			detail := strings.TrimSpace(stderr.String())
			if detail == "" {
				detail = strings.TrimSpace(stdout.String())
			}
			return logfilter.ProbeObservation{}, fmt.Errorf("probe-cmd failed: %w (%s)", err, logger.RedactSecrets(detail))
		}
		var obs logfilter.ProbeObservation
		if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &obs); err != nil {
			return logfilter.ProbeObservation{}, fmt.Errorf("invalid probe-cmd JSON output: %w", err)
		}
		return obs, nil
	}
}

func (a *app) maybeRecordPostCheckCardSession(ctx context.Context, channel, corrKey string, rep logfilter.PostCheckReport) bool {
	deps, err := a.loadRuntime(ctx)
	if err != nil {
		return false
	}
	defer deps.close()
	cardStore, ok := deps.store.(store.CardSessionStore)
	if !ok || store.IsNil(cardStore) {
		return false
	}
	status := cardStatusError
	if rep.Healthy {
		status = cardStatusFinish
	}
	metaBytes, _ := json.Marshal(map[string]any{
		"post_check_status": rep.Status,
		"healthy":           rep.Healthy,
		"checked_at":        rep.CheckedAt,
		"anomalies":         rep.Anomalies,
	})
	_, updated, err := cardStore.UpdateCardSessionStatus(ctx, channel, corrKey, status, "", string(metaBytes))
	return err == nil && updated
}
