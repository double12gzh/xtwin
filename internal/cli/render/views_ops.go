package render

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

const (
	keyName        = "name"
	keyDescription = "description"
	keyDigest      = "digest"
	keyAttemptCnt  = "attempt_count"
	keyMaxAttempts = "max_attempts"
)

func renderVersion(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	ver := mapVal(obj, "version")
	verStr := fallbackDash(strVal(ver, "version"))

	b.WriteString(st.bold("XTwin Version"))
	b.WriteString("  ")
	b.WriteString(st.green(verStr))
	b.WriteString("\n\n")

	writeKV(&b, "binary", strVal(obj, "binary"), st)
	writeKV(&b, "version", strVal(ver, "version"), st)
	writeKV(&b, "git_commit", strVal(ver, "git_commit"), st)
	writeKV(&b, "git_tag", strVal(ver, "git_tag"), st)
	writeKV(&b, "platform", strVal(ver, "platform"), st)
	writeKV(&b, "go_version", strVal(ver, "go_version"), st)
	writeKV(&b, "build_time", shortTimestampOrEmpty(strVal(ver, "build_time")), st)
	writeKV(&b, "build_user", strVal(ver, "build_user"), st)

	if detail {
		writeDetailFooterRequestID(&b, obj, st)
	} else {
		b.WriteByte('\n')
		b.WriteString(st.dim(detailTip))
		b.WriteByte('\n')
	}
	return b.String()
}

func renderEffectList(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	items := sliceVal(obj, "items")
	count := intVal(obj, "count")
	if count == 0 {
		count = len(items)
	}
	filterStatus := fallbackDash(strVal(obj, keyStatus))

	b.WriteString(st.bold("XTwin Outbox Effects"))
	b.WriteString("  ")
	fmt.Fprintf(&b, "%d item(s) (filter=%s)\n\n", count, filterStatus)

	if len(items) == 0 {
		b.WriteString(st.dim("No outbox effects matched this filter."))
		b.WriteByte('\n')
	} else {
		rows := make([][]string, 0, len(items))
		for _, it := range items {
			evidence := strings.TrimSpace(strVal(it, "reconcile_evidence"))
			if evidence == "" {
				evidence = strings.TrimSpace(strVal(it, "idempotency_key"))
			}
			rows = append(rows, []string{
				st.bold(fallbackDash(strVal(it, "id"))),
				st.stateText(fallbackDash(strVal(it, keyStatus))),
				fallbackDash(strVal(it, "effect_kind")),
				fmt.Sprintf("%d/%d", intVal(it, keyAttemptCnt), intVal(it, keyMaxAttempts)),
				st.dim(shortTimestamp(strVal(it, keyUpdatedAt))),
				fallbackDash(truncateWidth(evidence, 48)),
			})
		}
		b.WriteString(renderTable([]string{"ID", "STATUS", "KIND", "ATTEMPTS", "UPDATED", "EVIDENCE/KEY"}, rows, st))
	}

	if detail {
		for _, it := range items {
			fmt.Fprintf(&b, "\n%s %s\n", st.bold("["+fallbackDash(strVal(it, "id"))+"]"), strVal(it, "effect_kind"))
			writeDetailKV(&b, keyStatus, st.stateText(strVal(it, keyStatus)), st)
			writeDetailKV(&b, "attempts", fmt.Sprintf("%d / %d", intVal(it, keyAttemptCnt), intVal(it, keyMaxAttempts)), st)
			writeDetailKV(&b, "idempotency_key", strVal(it, "idempotency_key"), st)
			writeDetailKV(&b, "reconciled_by", strVal(it, "reconciled_by"), st)
			writeDetailKV(&b, "reconcile_evidence", strVal(it, "reconcile_evidence"), st)
			writeDetailKV(&b, "prior_dropped_audit", strVal(it, "prior_dropped_audit"), st)
			writeDetailKV(&b, keyRequestID, strVal(it, keyRequestID), st)
			writeDetailKV(&b, keyCreatedAt, shortTimestampOrEmpty(strVal(it, keyCreatedAt)), st)
			writeDetailKV(&b, keyUpdatedAt, shortTimestampOrEmpty(strVal(it, keyUpdatedAt)), st)
		}
		writeDetailFooterRequestID(&b, obj, st)
	} else {
		b.WriteByte('\n')
		b.WriteString(st.dim(detailTip))
		b.WriteByte('\n')
	}
	return b.String()
}

func renderDeferredList(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	items := sliceVal(obj, "items")
	count := intVal(obj, "count")
	if count == 0 {
		count = len(items)
	}
	filterStatus := fallbackDash(strVal(obj, keyStatus))

	b.WriteString(st.bold("XTwin Deferred Events"))
	b.WriteString("  ")
	fmt.Fprintf(&b, "%d item(s) (status=%s)\n\n", count, filterStatus)

	if len(items) == 0 {
		b.WriteString(st.dim("No deferred events matched this status."))
		b.WriteByte('\n')
	} else {
		rows := make([][]string, 0, len(items))
		for _, it := range items {
			rows = append(rows, []string{
				st.bold(fallbackDash(strVal(it, "id"))),
				st.stateText(fallbackDash(strVal(it, keyStatus))),
				fallbackDash(strVal(it, "source")),
				fmt.Sprintf("%d/%d", intVal(it, "attempts"), intVal(it, keyMaxAttempts)),
				st.dim(shortTimestamp(strVal(it, "expires_at"))),
				fallbackDash(truncateWidth(strVal(it, "defer_reason"), 48)),
			})
		}
		b.WriteString(renderTable([]string{"ID", "STATUS", "SOURCE", "ATTEMPTS", "EXPIRES", "REASON"}, rows, st))
	}

	if detail {
		for _, it := range items {
			fmt.Fprintf(&b, "\n%s %s\n", st.bold("["+fallbackDash(strVal(it, "id"))+"]"), strVal(it, "source"))
			writeDetailKV(&b, keyStatus, st.stateText(strVal(it, keyStatus)), st)
			writeDetailKV(&b, keyExternalID, strVal(it, keyExternalID), st)
			writeDetailKV(&b, "attempts", fmt.Sprintf("%d / %d", intVal(it, "attempts"), intVal(it, keyMaxAttempts)), st)
			writeDetailKV(&b, "defer_reason", strVal(it, "defer_reason"), st)
			writeDetailKV(&b, "not_before_at", shortTimestampOrEmpty(strVal(it, "not_before_at")), st)
			writeDetailKV(&b, "replayed_at", shortTimestampOrEmpty(strVal(it, "replayed_at")), st)
			writeDetailKV(&b, "expires_at", shortTimestampOrEmpty(strVal(it, "expires_at")), st)
			writeDetailKV(&b, keyCreatedAt, shortTimestampOrEmpty(strVal(it, keyCreatedAt)), st)
		}
		writeDetailFooterRequestID(&b, obj, st)
	} else {
		b.WriteByte('\n')
		b.WriteString(st.dim(detailTip))
		b.WriteByte('\n')
	}
	return b.String()
}

func renderJobList(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	jobs := sliceVal(obj, "jobs")
	count := intVal(obj, "count")
	if count == 0 {
		count = len(jobs)
	}
	schedLabel := "disabled"
	if boolVal(obj, "scheduler_enabled") {
		schedLabel = st.green("enabled")
	} else {
		schedLabel = st.yellow(schedLabel)
	}

	b.WriteString(st.bold("XTwin Background Jobs"))
	b.WriteString("  ")
	fmt.Fprintf(&b, "%d job(s) (scheduler=%s)\n\n", count, schedLabel)

	if len(jobs) == 0 {
		b.WriteString(st.dim("No background jobs registered."))
		b.WriteByte('\n')
	} else {
		rows := make([][]string, 0, len(jobs))
		for _, j := range jobs {
			rows = append(rows, []string{
				st.bold(fallbackDash(strVal(j, keyName))),
				fallbackDash(strVal(j, "interval")),
				fallbackDash(strVal(j, "cron")),
				fallbackDash(strVal(j, "timezone")),
			})
		}
		b.WriteString(renderTable([]string{"JOB", "INTERVAL", "CRON", "TIMEZONE"}, rows, st))
	}

	if detail {
		writeDetailFooterRequestID(&b, obj, st)
	} else {
		b.WriteByte('\n')
		b.WriteString(st.dim(detailTip))
		b.WriteByte('\n')
	}
	return b.String()
}

func renderJobScheduled(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	items := sliceVal(obj, "items")
	count := intVal(obj, "count")
	if count == 0 {
		count = len(items)
	}

	b.WriteString(st.bold("XTwin Scheduled Actions"))
	b.WriteString("  ")
	fmt.Fprintf(&b, "%d item(s)\n\n", count)

	if len(items) == 0 {
		b.WriteString(st.dim("No scheduled actions found."))
		b.WriteByte('\n')
	} else {
		rows := make([][]string, 0, len(items))
		for _, it := range items {
			rows = append(rows, []string{
				st.bold(fallbackDash(strVal(it, "id"))),
				st.stateText(fallbackDash(strVal(it, keyStatus))),
				shortAgentID(strVal(it, keyTargetAgent)),
				st.dim(shortTimestamp(strVal(it, "run_at"))),
				fallbackDash(strVal(it, "post_check_status")),
				fallbackDash(truncateWidth(strVal(it, keyPrompt), 52)),
			})
		}
		b.WriteString(renderTable([]string{"ID", "STATUS", "AGENT", "RUN_AT", "POST_CHECK", "PROMPT"}, rows, st))
	}

	if detail {
		for _, it := range items {
			fmt.Fprintf(&b, "\n%s %s\n", st.bold("["+fallbackDash(strVal(it, "id"))+"]"), shortTimestamp(strVal(it, "run_at")))
			writeDetailKV(&b, keyStatus, st.stateText(strVal(it, keyStatus)), st)
			writeDetailKV(&b, keyKind, strVal(it, keyKind), st)
			writeDetailKV(&b, keyTargetAgent, strVal(it, keyTargetAgent), st)
			writeDetailKV(&b, keyChannel, strVal(it, keyChannel), st)
			writeDetailKV(&b, "thread_id", strVal(it, "thread_id"), st)
			writeDetailKV(&b, "post_check_status", strVal(it, "post_check_status"), st)
			writeDetailKV(&b, "expires_at", shortTimestampOrEmpty(strVal(it, "expires_at")), st)
			writeDetailKV(&b, "created_by", strVal(it, "created_by"), st)
			writeDetailKV(&b, keyPrompt, strVal(it, keyPrompt), st)
		}
		writeDetailFooterRequestID(&b, obj, st)
	} else {
		b.WriteByte('\n')
		b.WriteString(st.dim(detailTip))
		b.WriteByte('\n')
	}
	return b.String()
}

func renderSkillList(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	items := sliceVal(obj, "skills")
	count := intVal(obj, "count")
	if count == 0 {
		count = len(items)
	}

	b.WriteString(st.bold("XTwin Bundled Skills"))
	b.WriteString("  ")
	fmt.Fprintf(&b, "%d skill(s)\n\n", count)

	if len(items) == 0 {
		b.WriteString(st.dim("No bundled skills found."))
		b.WriteByte('\n')
	} else {
		rows := make([][]string, 0, len(items))
		for _, it := range items {
			rows = append(rows, []string{
				st.bold(fallbackDash(strVal(it, keyName))),
				strconv.Itoa(intVal(it, "files")),
				st.dim(shortDigest(strVal(it, keyDigest))),
				fallbackDash(truncateWidth(strVal(it, keyDescription), 60)),
			})
		}
		b.WriteString(renderTable([]string{"SKILL", "FILES", "DIGEST", "DESCRIPTION"}, rows, st))
	}

	if detail {
		for _, it := range items {
			fmt.Fprintf(&b, "\n%s\n", st.bold("["+fallbackDash(strVal(it, keyName))+"]"))
			writeDetailKV(&b, "files", strconv.Itoa(intVal(it, "files")), st)
			writeDetailKV(&b, keyDigest, strVal(it, keyDigest), st)
			writeDetailKV(&b, keyDescription, strVal(it, keyDescription), st)
		}
		writeDetailFooterRequestID(&b, obj, st)
	} else {
		b.WriteByte('\n')
		b.WriteString(st.dim(detailTip))
		b.WriteByte('\n')
	}
	return b.String()
}

func renderSkillStatus(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	items := sliceVal(obj, "items")
	count := intVal(obj, "count")
	if count == 0 {
		count = len(items)
	}
	targetDir := fallbackDash(strVal(obj, "target_dir"))

	b.WriteString(st.bold("XTwin Skill Status"))
	b.WriteString("  ")
	fmt.Fprintf(&b, "%d skill(s)\n", count)
	fmt.Fprintf(&b, "%s %s\n\n", st.dim("target_dir:"), targetDir)

	if len(items) == 0 {
		b.WriteString(st.dim("No bundled skills checked."))
		b.WriteByte('\n')
	} else {
		rows := make([][]string, 0, len(items))
		for _, it := range items {
			rows = append(rows, []string{
				st.bold(fallbackDash(strVal(it, keyName))),
				st.stateText(fallbackDash(strVal(it, keyStatus))),
				st.dim(shortDigest(strVal(it, "bundled_digest"))),
				truncateWidth(fallbackDash(strVal(it, "path")), 52),
			})
		}
		b.WriteString(renderTable([]string{"SKILL", "STATUS", "DIGEST", "PATH"}, rows, st))
	}

	if detail {
		for _, it := range items {
			fmt.Fprintf(&b, "\n%s\n", st.bold("["+fallbackDash(strVal(it, keyName))+"]"))
			writeDetailKV(&b, keyStatus, st.stateText(strVal(it, keyStatus)), st)
			writeDetailKV(&b, "path", strVal(it, "path"), st)
			writeDetailKV(&b, "bundled_digest", strVal(it, "bundled_digest"), st)
			writeDetailKV(&b, "installed_digest", strVal(it, "installed_digest"), st)
			writeDetailKV(&b, keyDescription, strVal(it, keyDescription), st)
		}
		writeDetailFooterRequestID(&b, obj, st)
	} else {
		b.WriteByte('\n')
		b.WriteString(st.dim(detailTip))
		b.WriteByte('\n')
	}
	return b.String()
}

func renderChannelList(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	items := sliceVal(obj, "channels")
	count := intVal(obj, "count")
	if count == 0 {
		count = len(items)
	}

	b.WriteString(st.bold("XTwin Channels"))
	b.WriteString("  ")
	fmt.Fprintf(&b, "%d channel(s)\n\n", count)

	if len(items) == 0 {
		b.WriteString(st.dim("No messaging channels mounted."))
		b.WriteByte('\n')
	} else {
		rows := make([][]string, 0, len(items))
		var hints []string
		for _, it := range items {
			name := fallbackDash(strVal(it, keyName))
			state := fallbackDash(strVal(it, "state"))
			rows = append(rows, []string{
				st.bold(name),
				st.stateText(state),
				fallbackDash(truncateWidth(strVal(it, keyDetail), 72)),
			})
			if checkSeverityRank(state) < 2 {
				if hint := strings.TrimSpace(strVal(it, keyActionHnt)); hint != "" {
					hints = append(hints, fmt.Sprintf("  - %s: %s", st.bold(name), st.yellow(hint)))
				}
			}
		}
		b.WriteString(renderTable([]string{"CHANNEL", "STATE", "DETAIL"}, rows, st))
		if len(hints) > 0 && !detail {
			b.WriteByte('\n')
			b.WriteString(st.bold("Action Hints:"))
			b.WriteByte('\n')
			for _, h := range hints {
				b.WriteString(h)
				b.WriteByte('\n')
			}
		}
	}

	if detail {
		for _, it := range items {
			fmt.Fprintf(&b, "\n%s [%s]\n", st.bold("["+fallbackDash(strVal(it, keyName))+"]"), st.stateText(fallbackDash(strVal(it, "state"))))
			writeDetailKV(&b, keyDetail, strVal(it, keyDetail), st)
			if hint := strings.TrimSpace(strVal(it, keyActionHnt)); hint != "" {
				fmt.Fprintf(&b, "  %s %s\n", st.yellow("Hint:"), hint)
			}
		}
		writeDetailFooterRequestID(&b, obj, st)
	} else {
		b.WriteByte('\n')
		b.WriteString(st.dim(detailTip))
		b.WriteByte('\n')
	}
	return b.String()
}

func renderPluginList(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	items := sliceVal(obj, "plugins")
	count := intVal(obj, "count")
	if count == 0 {
		count = len(items)
	}

	b.WriteString(st.bold("XTwin Plugins"))
	b.WriteString("  ")
	fmt.Fprintf(&b, "%d plugin(s)\n", count)
	if dir := strings.TrimSpace(strVal(obj, "plugins_dir")); dir != "" {
		fmt.Fprintf(&b, "%s %s\n", st.dim("plugins_dir:"), dir)
	}
	b.WriteByte('\n')

	if len(items) == 0 {
		b.WriteString(st.dim("No plugins mounted."))
		b.WriteByte('\n')
	} else {
		rows := make([][]string, 0, len(items))
		for _, it := range items {
			rows = append(rows, []string{
				st.bold(fallbackDash(strVal(it, keyName))),
				fallbackDash(strVal(it, keyKind)),
				fallbackDash(strVal(it, "transport")),
				fallbackDash(strVal(it, "version")),
				st.stateText(fallbackDash(strVal(it, "audit_status"))),
				truncateWidth(fallbackDash(strVal(it, "source")), 40),
			})
		}
		b.WriteString(renderTable([]string{"NAME", "KIND", "TRANSPORT", "VERSION", "AUDIT", "SOURCE"}, rows, st))
	}

	if detail {
		for _, it := range items {
			fmt.Fprintf(&b, "\n%s %s\n", st.bold("["+fallbackDash(strVal(it, keyName))+"]"), st.dim(strVal(it, keyKind)))
			writeDetailKV(&b, keyDescription, strVal(it, keyDescription), st)
			writeDetailKV(&b, "source", strVal(it, "source"), st)
			if hooks := strSliceVal(it, "hooks"); len(hooks) > 0 {
				writeDetailKV(&b, "hooks", strings.Join(hooks, ", "), st)
			}
			writeDetailKV(&b, "sha256", strVal(it, "sha256"), st)
		}
		writeDetailFooterRequestID(&b, obj, st)
	} else {
		b.WriteByte('\n')
		b.WriteString(st.dim(detailTip))
		b.WriteByte('\n')
	}
	return b.String()
}

func renderMCPList(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	tools := sliceVal(obj, "tools")
	toolCnt := intVal(obj, "tool_count")
	if toolCnt == 0 {
		toolCnt = len(tools)
	}
	serverCnt := intVal(obj, "server_count")

	b.WriteString(st.bold("XTwin MCP Tools"))
	b.WriteString("  ")
	fmt.Fprintf(&b, "%d tool(s) across %d configured server(s)\n\n", toolCnt, serverCnt)

	if len(tools) == 0 {
		b.WriteString(st.dim("No builtin or MCP tools discovered."))
		b.WriteByte('\n')
	} else {
		rows := make([][]string, 0, len(tools))
		for _, it := range tools {
			qname := strVal(it, "qualified_name")
			if qname == "" {
				qname = strVal(it, keyName)
			}
			rows = append(rows, []string{
				st.bold(fallbackDash(qname)),
				fallbackDash(strVal(it, "server")),
				fallbackDash(truncateWidth(strVal(it, keyDescription), 64)),
			})
		}
		b.WriteString(renderTable([]string{"TOOL", "SERVER", "DESCRIPTION"}, rows, st))
	}

	if detail {
		for _, it := range tools {
			qname := strVal(it, "qualified_name")
			if qname == "" {
				qname = strVal(it, keyName)
			}
			fmt.Fprintf(&b, "\n%s (%s)\n", st.bold("["+fallbackDash(qname)+"]"), fallbackDash(strVal(it, "server")))
			writeDetailKV(&b, keyDescription, strVal(it, keyDescription), st)
			if schema := mapVal(it, "input_schema"); schema != nil {
				if props := mapVal(schema, "properties"); len(props) > 0 {
					propKeys := sortedExtraKeys(props, nil)
					writeDetailKV(&b, "params", strings.Join(propKeys, ", "), st)
				}
			}
		}
		writeDetailFooterRequestID(&b, obj, st)
	} else {
		b.WriteByte('\n')
		b.WriteString(st.dim(detailTip))
		b.WriteByte('\n')
	}
	return b.String()
}

func renderRouteEval(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	total := intVal(obj, "total")
	passed := intVal(obj, "passed")
	failed := intVal(obj, "failed")
	passRatePct := floatVal(obj, "pass_rate") * 100.0
	p50 := intVal(obj, "latency_p50_us")
	p95 := intVal(obj, "latency_p95_us")
	liveCls := boolVal(obj, "live_classifier")

	statusText := st.green(fmt.Sprintf("%d/%d passed (%.1f%%)", passed, total, passRatePct))
	if failed > 0 {
		statusText = st.red(fmt.Sprintf("%d/%d passed (%d failed, %.1f%%)", passed, total, failed, passRatePct))
	}

	b.WriteString(st.bold("XTwin Route Eval"))
	b.WriteString("  ")
	b.WriteString(statusText)
	b.WriteByte('\n')
	fmt.Fprintf(&b, "%s\n\n", st.dim(fmt.Sprintf("p50=%dus · p95=%dus · live_classifier=%v", p50, p95, liveCls)))

	cases := sliceVal(obj, "cases")
	switch {
	case len(cases) == 0:
		b.WriteString(st.dim("No evaluation cases executed."))
		b.WriteByte('\n')
	case detail:
		rows := buildRouteEvalCaseRows(cases, st)
		b.WriteString(renderTable([]string{"ID", "PASS", "DECISION", "AGENT", "MODE", "LAT_US", "MISMATCHES"}, rows, st))
		writeRouteEvalMetricsTable(&b, "Per-Agent Metrics", mapVal(obj, "per_agent"), st)
		writeRouteEvalMetricsTable(&b, "Per-Decision Metrics", mapVal(obj, "per_decision"), st)
	case failed == 0:
		fmt.Fprintf(&b, "%s\n", st.green(fmt.Sprintf("✔ All %d routing evaluation cases passed.", total)))
	default:
		failing := make([]map[string]any, 0, failed)
		for _, c := range cases {
			if !boolVal(c, "pass") {
				failing = append(failing, c)
			}
		}
		rows := buildRouteEvalCaseRows(failing, st)
		b.WriteString(renderTable([]string{"ID", "PASS", "DECISION", "AGENT", "MODE", "LAT_US", "MISMATCHES"}, rows, st))
	}

	if detail {
		writeDetailFooterRequestID(&b, obj, st)
	} else {
		b.WriteByte('\n')
		b.WriteString(st.dim(detailTip))
		b.WriteByte('\n')
	}
	return b.String()
}

func buildRouteEvalCaseRows(cases []map[string]any, st styler) [][]string {
	rows := make([][]string, 0, len(cases))
	for _, c := range cases {
		passBadge := st.red("fail")
		if boolVal(c, "pass") {
			passBadge = st.green("pass")
		}
		mismatches := dashPlaceholder
		if mm := strSliceVal(c, "mismatches"); len(mm) > 0 {
			mismatches = truncateWidth(strings.Join(mm, "; "), 56)
		}
		rows = append(rows, []string{
			st.bold(fallbackDash(strVal(c, "id"))),
			passBadge,
			fallbackDash(strVal(c, "decision")),
			fallbackDash(strVal(c, "target_agent")),
			fallbackDash(strVal(c, "mode")),
			strconv.Itoa(intVal(c, "latency_us")),
			mismatches,
		})
	}
	return rows
}

func writeRouteEvalMetricsTable(b *strings.Builder, heading string, bucketMap map[string]any, st styler) {
	if len(bucketMap) == 0 {
		return
	}
	keys := make([]string, 0, len(bucketMap))
	for k := range bucketMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	rows := make([][]string, 0, len(keys))
	for _, k := range keys {
		m := mapVal(bucketMap, k)
		if m == nil {
			continue
		}
		rows = append(rows, []string{
			st.bold(k),
			strconv.Itoa(intVal(m, "tp")),
			strconv.Itoa(intVal(m, "fp")),
			strconv.Itoa(intVal(m, "fn")),
			fmt.Sprintf("%.3f", floatVal(m, "precision")),
			fmt.Sprintf("%.3f", floatVal(m, "recall")),
			fmt.Sprintf("%.3f", floatVal(m, "f1")),
		})
	}
	if len(rows) == 0 {
		return
	}
	b.WriteByte('\n')
	b.WriteString(st.bold(heading))
	b.WriteByte('\n')
	b.WriteString(renderTable([]string{"BUCKET", "TP", "FP", "FN", "PRECISION", "RECALL", "F1"}, rows, st))
}

func shortDigest(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return dashPlaceholder
	}
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
