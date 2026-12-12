package render

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

const (
	keyKind        = "kind"
	keyTargetAgent = "target_agent"
	keySeverity    = "severity"
	keyTarget      = "target"
	keySourceURL   = "source_url"
	keyExternalID  = "external_id"
	keyPrompt      = "prompt"
	keyModel       = "model"
)

func renderApprovalList(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	items := sliceVal(obj, "items")
	count := intVal(obj, "count")
	if count == 0 {
		count = len(items)
	}

	pendingCnt := 0
	for _, it := range items {
		if strings.EqualFold(strings.TrimSpace(strVal(it, keyStatus)), keyPending) {
			pendingCnt++
		}
	}

	b.WriteString(st.bold("XTwin Approvals"))
	b.WriteString("  ")
	fmt.Fprintf(&b, "%d item(s)", count)
	if pendingCnt > 0 {
		b.WriteString(" · ")
		b.WriteString(st.yellow(fmt.Sprintf("%d pending", pendingCnt)))
	}
	b.WriteString("\n\n")

	if len(items) == 0 {
		b.WriteString(st.dim("No approvals found."))
		b.WriteByte('\n')
	} else {
		rows := make([][]string, 0, len(items))
		for _, it := range items {
			rows = append(rows, []string{
				st.bold(fallbackDash(strVal(it, "id"))),
				st.stateText(fallbackDash(strVal(it, keyStatus))),
				fallbackDash(strVal(it, keyKind)),
				shortAgentID(strVal(it, keyTargetAgent)),
				fallbackDash(strVal(it, keyChannel)),
				fallbackDash(truncateWidth(strVal(it, "subject"), 52)),
				st.dim(shortTimestamp(strVal(it, keyUpdatedAt))),
			})
		}
		b.WriteString(renderTable([]string{"ID", "STATUS", "KIND", "AGENT", "CHANNEL", "SUBJECT", "UPDATED"}, rows, st))
	}

	if detail {
		for _, it := range items {
			fmt.Fprintf(&b, "\n%s %s\n", st.bold("["+fallbackDash(strVal(it, "id"))+"]"), strVal(it, "subject"))
			writeDetailKV(&b, keyStatus, st.stateText(strVal(it, keyStatus)), st)
			writeDetailKV(&b, keyKind, strVal(it, keyKind), st)
			writeDetailKV(&b, keyTargetAgent, strVal(it, keyTargetAgent), st)
			writeDetailKV(&b, keyChannel, strVal(it, keyChannel), st)
			writeDetailKV(&b, "thread_id", strVal(it, "thread_id"), st)
			writeDetailKV(&b, "decided_by", strVal(it, "decided_by"), st)
			writeDetailKV(&b, "decided_at", shortTimestampOrEmpty(strVal(it, "decided_at")), st)
			writeDetailKV(&b, keyRequestID, strVal(it, keyRequestID), st)
			writeDetailKV(&b, "expires_at", shortTimestampOrEmpty(strVal(it, "expires_at")), st)
			writeDetailKV(&b, keyCreatedAt, shortTimestampOrEmpty(strVal(it, keyCreatedAt)), st)
			if pMap := parseApprovalPayloadMap(strVal(it, "payload_json")); pMap != nil {
				if meta := mapVal(pMap, "metadata"); meta != nil {
					writeDetailKV(&b, keyExternalID, strVal(meta, keyExternalID), st)
				}
				writeDetailKV(&b, "task_id", strVal(pMap, "task_id"), st)
				writeDetailKV(&b, keySourceURL, strVal(pMap, keySourceURL), st)
				writeDetailKV(&b, "question", strVal(pMap, "question"), st)
				if opts := strSliceVal(pMap, "options"); len(opts) > 0 {
					writeDetailKV(&b, "options", strings.Join(opts, " | "), st)
				}
				if draft := strings.TrimSpace(strVal(pMap, "draft_reply")); draft != "" {
					writeDetailKV(&b, "draft_reply", fmt.Sprintf("%s (%d chars)", truncateWidth(draft, 240), len([]rune(draft))), st)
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

func renderTaskList(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	items := sliceVal(obj, "tasks")
	count := intVal(obj, "count")
	if count == 0 {
		count = len(items)
	}

	b.WriteString(st.bold("XTwin Tasks"))
	b.WriteString("  ")
	fmt.Fprintf(&b, "%d task(s)\n\n", count)

	if len(items) == 0 {
		b.WriteString(st.dim("No tasks found."))
		b.WriteByte('\n')
	} else {
		rows := make([][]string, 0, len(items))
		for _, it := range items {
			repoPR := formatTaskRepoPR(it)
			rows = append(rows, []string{
				st.bold(fallbackDash(strVal(it, "id"))),
				st.stateText(fallbackDash(strVal(it, keyStatus))),
				shortAgentID(strVal(it, "agent_name")),
				fallbackDash(truncateWidth(repoPR, 28)),
				fallbackDash(truncateWidth(strVal(it, keyTitle), 52)),
				st.dim(shortTimestamp(strVal(it, keyUpdatedAt))),
			})
		}
		b.WriteString(renderTable([]string{"ID", "STATUS", "AGENT", "REPO/PR", "TITLE", "UPDATED"}, rows, st))
	}

	if detail {
		for _, it := range items {
			fmt.Fprintf(&b, "\n%s %s\n", st.bold("["+fallbackDash(strVal(it, "id"))+"]"), strVal(it, keyTitle))
			writeDetailKV(&b, keyStatus, st.stateText(strVal(it, keyStatus)), st)
			writeDetailKV(&b, "agent_name", strVal(it, "agent_name"), st)
			writeDetailKV(&b, keyExternalID, strVal(it, keyExternalID), st)
			writeDetailKV(&b, keyChannel, strVal(it, keyChannel), st)
			writeDetailKV(&b, "repo", strVal(it, "repo"), st)
			writeDetailKV(&b, "pr_url", strVal(it, "pr_url"), st)
			writeDetailKV(&b, "worktree", strVal(it, "worktree"), st)
			writeDetailKV(&b, "source_ref", strVal(it, "source_ref"), st)
			writeDetailKV(&b, "coder_agent", strVal(it, "coder_agent"), st)
			writeDetailKV(&b, "reviewed_by", strVal(it, "reviewed_by"), st)
			writeDetailKV(&b, "review_verdict", strVal(it, "review_verdict"), st)
			writeDetailKV(&b, keyRequestID, strVal(it, keyRequestID), st)
			writeDetailKV(&b, "deadline_at", shortTimestampOrEmpty(strVal(it, "deadline_at")), st)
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

func renderAuditList(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	items := sliceVal(obj, "items")
	count := intVal(obj, "count")
	if count == 0 {
		count = len(items)
	}

	b.WriteString(st.bold("XTwin Audit Trail"))
	b.WriteString("  ")
	fmt.Fprintf(&b, "%d record(s)\n\n", count)

	if len(items) == 0 {
		b.WriteString(st.dim("No audit records found."))
		b.WriteByte('\n')
	} else {
		rows := make([][]string, 0, len(items))
		for _, it := range items {
			rows = append(rows, []string{
				st.dim(shortTimestamp(strVal(it, keyCreatedAt))),
				fallbackDash(truncateWidth(strVal(it, "actor"), 18)),
				fallbackDash(truncateWidth(strVal(it, "action"), 28)),
				fallbackDash(truncateWidth(strVal(it, keyTarget), 20)),
				st.stateText(fallbackDash(strVal(it, keyStatus))),
				strconv.Itoa(intVal(it, "duration_ms")),
				fallbackDash(truncateWidth(strVal(it, keySummary), 56)),
			})
		}
		b.WriteString(renderTable([]string{"TIME", "ACTOR", "ACTION", "TARGET", "STATUS", "MS", "SUMMARY"}, rows, st))
	}

	if detail {
		for _, it := range items {
			fmt.Fprintf(&b, "\n%s %s (%s)\n",
				st.bold("#"+strconv.Itoa(intVal(it, "id"))),
				strVal(it, "action"),
				shortTimestamp(strVal(it, keyCreatedAt)),
			)
			writeDetailKV(&b, "actor", strVal(it, "actor"), st)
			writeDetailKV(&b, keyTarget, strVal(it, keyTarget), st)
			writeDetailKV(&b, keyStatus, st.stateText(strVal(it, keyStatus)), st)
			writeDetailKV(&b, keyRequestID, strVal(it, keyRequestID), st)
			writeDetailKV(&b, "duration_ms", strconv.Itoa(intVal(it, "duration_ms")), st)
			writeDetailKV(&b, keySummary, strVal(it, keySummary), st)
		}
		writeDetailFooterRequestID(&b, obj, st)
	} else {
		b.WriteByte('\n')
		b.WriteString(st.dim(detailTip))
		b.WriteByte('\n')
	}

	return b.String()
}

func renderUsageSummary(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	ws := fallbackDash(strVal(obj, "workspace"))
	hardStop := boolVal(obj, "hard_stop")
	sum := mapVal(obj, keySummary)
	month := fallbackDash(strVal(sum, "month"))
	risk := fallbackDash(strVal(sum, "risk_level"))

	b.WriteString(st.bold("XTwin Token Usage"))
	b.WriteString(" · ")
	b.WriteString(st.bold(ws))
	fmt.Fprintf(&b, " (%s) [", month)
	b.WriteString(st.stateText(risk))
	b.WriteString("]\n\n")

	totalCost := floatVal(sum, "total_cost_usd")
	limitUSD := floatVal(sum, "monthly_limit_usd")
	projected := floatVal(sum, "projected_month_usd")
	usedPct := floatVal(sum, "used_percent")
	calls := intVal(sum, "calls")
	totalTok := intVal(sum, "total_tokens")
	promptTok := intVal(sum, "prompt_tokens")
	compTok := intVal(sum, "completion_tokens")
	cacheRead := intVal(sum, "cache_read_tokens")
	cacheCreate := intVal(sum, "cache_creation_tokens")

	limitStr := "unbounded"
	if limitUSD > 0 {
		limitStr = fmt.Sprintf("$%.2f", limitUSD)
	}
	hardStopStr := "OFF"
	if hardStop {
		hardStopStr = st.red("ON")
	}

	writeKV(&b, "spend", fmt.Sprintf("$%.4f / %s  (projected: $%.4f, hard_stop: %s)", totalCost, limitStr, projected, hardStopStr), st)
	writeKV(&b, "tokens", fmt.Sprintf("%d total (prompt=%d, cache_read=%d, completion=%d, calls=%d)", totalTok, promptTok, cacheRead, compTok, calls), st)
	if limitUSD > 0 {
		writeKV(&b, "budget_bar", renderProgressBar(usedPct, 24, risk, st), st)
	}
	if detail {
		writeKV(&b, "cache_creation", strconv.Itoa(cacheCreate), st)
		if warnPct := floatVal(sum, "warn_percent"); warnPct > 0 {
			writeKV(&b, "warn_percent", fmt.Sprintf("%.1f%%", warnPct), st)
		}
	}

	b.WriteByte('\n')
	byAgent := sliceVal(sum, "by_agent")
	if len(byAgent) == 0 {
		b.WriteString(st.dim("No local LLM token usage recorded for this month."))
		b.WriteByte('\n')
	} else {
		rows := make([][]string, 0, len(byAgent))
		for _, a := range byAgent {
			rows = append(rows, []string{
				st.bold(fallbackDash(strVal(a, "agent_name"))),
				strconv.Itoa(intVal(a, "calls")),
				strconv.Itoa(intVal(a, "prompt_tokens")),
				strconv.Itoa(intVal(a, "cache_read_tokens")),
				strconv.Itoa(intVal(a, "completion_tokens")),
				strconv.Itoa(intVal(a, "total_tokens")),
				fmt.Sprintf("$%.4f", floatVal(a, "cost_usd")),
			})
		}
		b.WriteString(renderTable([]string{"AGENT", "CALLS", "PROMPT", "CACHE_READ", "COMPLETION", "TOTAL", "COST_USD"}, rows, st))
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

func renderWhyTrace(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	ref := fallbackDash(strVal(obj, "ref"))
	sum := mapVal(obj, keySummary)

	b.WriteString(st.bold("XTwin Why Trace"))
	b.WriteString(" · ")
	b.WriteString(st.bold(ref))
	b.WriteByte('\n')

	summaryParts := []string{
		fmt.Sprintf("tasks=%d", intVal(sum, "task_count")),
		fmt.Sprintf("approvals=%d", intVal(sum, "approval_count")),
		fmt.Sprintf("effects=%d", intVal(sum, "effect_count")),
		fmt.Sprintf("kb_hits=%d", intVal(sum, "kb_hit_count")),
		fmt.Sprintf("audits=%d", intVal(sum, "audit_count")),
		fmt.Sprintf("tokens=%d ($%.4f)", intVal(sum, "total_tokens"), floatVal(sum, "total_cost_usd")),
	}
	if req := strVal(sum, "primary_request_id"); req != "" {
		summaryParts = append([]string{"req=" + req}, summaryParts...)
	}
	b.WriteString(st.dim(strings.Join(summaryParts, " · ")))
	b.WriteString("\n\n")

	timeline := sliceVal(obj, "timeline")
	if len(timeline) == 0 {
		b.WriteString(st.dim("No causal timeline events matched this reference."))
		b.WriteByte('\n')
	} else {
		for i, step := range timeline {
			marker := "●"
			rail := "│"
			if i == len(timeline)-1 {
				rail = "└"
			}
			line := fmt.Sprintf("%s %s  [%s]  %s",
				marker,
				st.dim(shortTimestamp(strVal(step, "timestamp"))),
				st.bold(fallbackDash(strVal(step, keyKind))),
				fallbackDash(strVal(step, "action")),
			)
			if status := strVal(step, keyStatus); status != "" {
				line += " [" + st.stateText(status) + "]"
			}
			if refID := strVal(step, "ref_id"); refID != "" {
				line += " " + st.dim(refID)
			}
			if actor := strVal(step, "actor"); actor != "" {
				line += " (" + actor + ")"
			}
			b.WriteString(line)
			b.WriteByte('\n')

			summaryText := strings.TrimSpace(strVal(step, keySummary))
			if !detail {
				summaryText = truncateWidth(summaryText, 96)
			}
			if summaryText != "" {
				for _, sline := range strings.Split(summaryText, "\n") {
					fmt.Fprintf(&b, "%s   %s\n", st.dim(rail), sline)
				}
			}
			if detail {
				if stepReq := strVal(step, keyRequestID); stepReq != "" {
					fmt.Fprintf(&b, "%s   %s %s\n", st.dim(rail), st.dim("request_id:"), stepReq)
				}
			}
		}
	}

	if detail {
		if reqIDs := strSliceVal(obj, "request_ids"); len(reqIDs) > 0 {
			fmt.Fprintf(&b, "\n%s %s\n", st.dim("request_ids:"), strings.Join(reqIDs, ", "))
		}
		writeDetailFooterRequestID(&b, obj, st)
	} else {
		b.WriteByte('\n')
		b.WriteString(st.dim(detailTip))
		b.WriteByte('\n')
	}

	return b.String()
}

func renderSecurityScan(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	rep := mapVal(obj, "report")
	if rep == nil {
		return renderGenericObject(obj, "xtwin security scan", detail, st)
	}
	stats := mapVal(rep, "stats")
	targetPath := fallbackDash(strVal(rep, "target_path"))
	verdict := fallbackDash(strVal(rep, "verdict"))
	riskScore := intVal(rep, "risk_score")
	maxSev := fallbackDash(strVal(rep, "max_severity"))

	b.WriteString(st.bold("XTwin Security Scan"))
	b.WriteString(" · ")
	b.WriteString(targetPath)
	b.WriteString(" [")
	b.WriteString(st.stateText(verdict))
	fmt.Fprintf(&b, "]  score=%d/100  max=%s\n", riskScore, st.stateText(maxSev))

	fmt.Fprintf(&b, "%s\n", st.dim(fmt.Sprintf(
		"files_scanned=%d · skipped=%d · raw_findings=%d · redlines=%d · denoised=%d",
		intVal(stats, "files_scanned"),
		intVal(stats, "files_skipped"),
		intVal(stats, "raw_findings"),
		intVal(stats, "redline_hits"),
		intVal(stats, "denoised_hits"),
	)))

	if hint := strings.TrimSpace(strVal(obj, keyActionHnt)); hint != "" {
		b.WriteByte('\n')
		b.WriteString(st.yellow("Action Hint: " + hint))
		b.WriteByte('\n')
	}

	if llm := mapVal(rep, "llm_review"); llm != nil && boolVal(llm, "enabled") {
		b.WriteByte('\n')
		b.WriteString(st.bold("Stage 3 LLM Review:"))
		b.WriteByte('\n')
		writeKV(&b, keyModel, strVal(llm, keyModel), st)
		writeKV(&b, "consistency", st.stateText(strVal(llm, "consistency")), st)
		writeKV(&b, keySummary, strVal(llm, keySummary), st)
		writeKV(&b, "recommendation", strVal(llm, "recommendation"), st)
		writeKV(&b, keyError, st.red(strVal(llm, keyError)), st)
	}

	b.WriteByte('\n')
	allFindings := sliceVal(rep, "findings")
	visible := make([]map[string]any, 0, len(allFindings))
	hiddenDenoised := 0
	for _, f := range allFindings {
		if !detail && boolVal(f, "denoised") {
			hiddenDenoised++
			continue
		}
		visible = append(visible, f)
	}
	if !detail && len(visible) == 0 && len(allFindings) > 0 {
		visible = allFindings
		hiddenDenoised = 0
	}

	switch {
	case len(allFindings) == 0:
		b.WriteString(st.green("✔ Clean — zero security findings."))
		b.WriteByte('\n')
	case detail:
		for _, f := range visible {
			rule := fallbackDash(strVal(f, "rule_id"))
			sev := fallbackDash(strVal(f, keySeverity))
			loc := fmt.Sprintf("%s:%d", fallbackDash(strVal(f, "file")), intVal(f, "line"))
			tag := ""
			if boolVal(f, "redline") {
				tag += " " + st.red("[REDLINE]")
			}
			if boolVal(f, "denoised") {
				tag += " " + st.dim("[denoised]")
			}
			fmt.Fprintf(&b, "%s [%s]%s  %s (%s)\n", st.bold(rule), st.stateText(sev), tag, loc, fallbackDash(strVal(f, "file_role")))
			writeDetailKV(&b, "category", strVal(f, "category"), st)
			writeDetailKV(&b, "orig_severity", strVal(f, "original_severity"), st)
			writeDetailKV(&b, keyMessage, strVal(f, keyMessage), st)
			writeDetailKV(&b, "denoise_reason", strVal(f, "denoise_reason"), st)
			writeDetailKV(&b, "snippet", strVal(f, "snippet"), st)
			b.WriteByte('\n')
		}
		if scannedAt := strVal(rep, "scanned_at"); scannedAt != "" {
			writeDetailKV(&b, "scanned_at", shortTimestamp(scannedAt), st)
		}
		writeDetailFooterRequestID(&b, obj, st)
	default:
		rows := make([][]string, 0, len(visible))
		for _, f := range visible {
			sev := st.stateText(fallbackDash(strVal(f, keySeverity)))
			if boolVal(f, "redline") {
				sev += " " + st.red("[REDLINE]")
			}
			loc := fmt.Sprintf("%s:%d", fallbackDash(strVal(f, "file")), intVal(f, "line"))
			rows = append(rows, []string{
				st.bold(fallbackDash(strVal(f, "rule_id"))),
				sev,
				truncateWidth(loc, 38),
				st.dim(fallbackDash(strVal(f, "file_role"))),
				fallbackDash(truncateWidth(strVal(f, keyMessage), 52)),
			})
		}
		b.WriteString(renderTable([]string{"RULE", "SEVERITY", "LOCATION", "ROLE", "MESSAGE"}, rows, st))
		if hiddenDenoised > 0 {
			b.WriteByte('\n')
			b.WriteString(st.dim(fmt.Sprintf("%d denoised finding(s) hidden (pass --detail to inspect)", hiddenDenoised)))
			b.WriteByte('\n')
		}
	}

	if !detail {
		b.WriteByte('\n')
		b.WriteString(st.dim(detailTip))
		b.WriteByte('\n')
	}
	return b.String()
}

func renderKBSearch(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	query := strVal(obj, "query")
	total := intVal(obj, "total")
	vectorMode := "off"
	if boolVal(obj, "vector_used") {
		vectorMode = "used"
	} else if boolVal(obj, "vector_fallback") {
		vectorMode = "fallback"
	}

	b.WriteString(st.bold("XTwin Knowledge Search"))
	fmt.Fprintf(&b, " · %q  (%d hit(s), vector=%s)\n\n", query, total, vectorMode)

	hits := sliceVal(obj, "hits")
	if len(hits) == 0 {
		b.WriteString(st.dim("No matching knowledge notes found."))
		b.WriteByte('\n')
	} else {
		for i, h := range hits {
			title := fallbackDash(strVal(h, keyTitle))
			status := fallbackDash(strVal(h, keyStatus))
			score := floatVal(h, "score")
			fmt.Fprintf(&b, "%d. %s [%s] %s\n", i+1, st.bold(title), st.stateText(status), st.dim(fmt.Sprintf("(score=%.3f)", score)))
			vaultPath := strings.TrimPrefix(strVal(h, keyVaultID)+"/"+strVal(h, keyRelPath), "/")
			fmt.Fprintf(&b, "   %s\n", st.dim(vaultPath))

			if banner := strings.TrimSpace(strVal(h, "draft_banner")); banner != "" {
				fmt.Fprintf(&b, "   %s\n", st.yellow(banner))
			}
			if drift := strings.TrimSpace(strVal(h, "code_drift_banner")); drift != "" {
				fmt.Fprintf(&b, "   %s\n", st.yellow(drift))
			}

			preview := strings.TrimSpace(strVal(h, "snippet"))
			if preview == "" {
				preview = strings.TrimSpace(strVal(h, keySummary))
			}
			if !detail {
				preview = truncateWidth(preview, 96)
			}
			if preview != "" {
				fmt.Fprintf(&b, "   %s\n", preview)
			}

			if detail {
				writeDetailKV(&b, "note_id", strVal(h, "note_id"), st)
				writeDetailKV(&b, "curation_tier", strVal(h, "curation_tier"), st)
				if tags := strSliceVal(h, "tags"); len(tags) > 0 {
					writeDetailKV(&b, "tags", strings.Join(tags, ", "), st)
				}
				writeDetailKV(&b, "deep_link", strVal(h, "deep_link"), st)
				if refs := strSliceVal(h, "missing_code_refs"); len(refs) > 0 {
					writeDetailKV(&b, "missing_code_refs", strings.Join(refs, ", "), st)
				}
				fmt.Fprintf(&b, "   %s fts=%.3f exact=%.3f vector=%.3f\n",
					st.dim("scores:"), floatVal(h, "fts_score"), floatVal(h, "exact_score"), floatVal(h, "vector_score"))
			}
			if i < len(hits)-1 {
				b.WriteByte('\n')
			}
		}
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

func renderKBLint(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	vaultCount := intVal(obj, "vault_count")
	scanned := intVal(obj, "scanned")
	issueCount := intVal(obj, "issue_count")
	durationMS := intVal(obj, "duration_ms")
	sum := mapVal(obj, keySummary)

	b.WriteString(st.bold("XTwin Knowledge Lint"))
	b.WriteString("  ")
	fmt.Fprintf(&b, "%d vault(s) · %d note(s) · %d issue(s) · %dms\n", vaultCount, scanned, issueCount, durationMS)
	if sum != nil {
		b.WriteString(st.dim(fmt.Sprintf(
			"broken_wikilinks=%d · invalid_frontmatter=%d · expired_notes=%d · zombie_notes=%d",
			intVal(sum, "broken_wikilinks"),
			intVal(sum, "invalid_frontmatter"),
			intVal(sum, "expired_notes"),
			intVal(sum, "zombie_notes"),
		)))
		b.WriteByte('\n')
	}
	b.WriteByte('\n')

	issues := sliceVal(obj, "issues")
	switch {
	case len(issues) == 0:
		b.WriteString(st.green("✔ Healthy — zero knowledge vault lint issues."))
		b.WriteByte('\n')
	case detail:
		for _, iss := range issues {
			sev := fallbackDash(strVal(iss, keySeverity))
			kind := fallbackDash(strVal(iss, keyKind))
			loc := strings.TrimPrefix(strVal(iss, keyVaultID)+"/"+strVal(iss, keyRelPath), "/")
			fmt.Fprintf(&b, "%s [%s] %s · %s\n", stateIcon(sev, st), st.stateText(sev), st.bold(kind), loc)
			writeDetailKV(&b, keyTarget, strVal(iss, keyTarget), st)
			writeDetailKV(&b, "raw_link", strVal(iss, "raw_link"), st)
			writeDetailKV(&b, "valid_until", strVal(iss, "valid_until"), st)
			writeDetailKV(&b, "last_updated", strVal(iss, "last_updated"), st)
			writeDetailKV(&b, keyMessage, strVal(iss, keyMessage), st)
			if hint := strings.TrimSpace(strVal(iss, "hint")); hint != "" {
				fmt.Fprintf(&b, "  %s\n", st.yellow("Hint: "+hint))
			}
			b.WriteByte('\n')
		}
	default:
		rows := make([][]string, 0, len(issues))
		for _, iss := range issues {
			loc := strings.TrimPrefix(strVal(iss, keyVaultID)+"/"+strVal(iss, keyRelPath), "/")
			rows = append(rows, []string{
				st.stateText(fallbackDash(strVal(iss, keySeverity))),
				st.bold(fallbackDash(strVal(iss, keyKind))),
				truncateWidth(loc, 38),
				fallbackDash(truncateWidth(strVal(iss, keyMessage), 56)),
			})
		}
		b.WriteString(renderTable([]string{"SEVERITY", "KIND", "LOCATION", "MESSAGE"}, rows, st))
	}

	if warns := strSliceVal(obj, "remote_warnings"); len(warns) > 0 {
		b.WriteByte('\n')
		b.WriteString(st.yellow("Remote Drift Warnings:"))
		b.WriteByte('\n')
		for _, w := range warns {
			fmt.Fprintf(&b, "  - %s\n", w)
		}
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

func formatTaskRepoPR(task map[string]any) string {
	repo := strings.TrimSpace(strVal(task, "repo"))
	prNum := intVal(task, "pr_number")
	switch {
	case repo != "" && prNum > 0:
		return fmt.Sprintf("%s #%d", repo, prNum)
	case prNum > 0:
		return fmt.Sprintf("#%d", prNum)
	default:
		return repo
	}
}

func parseApprovalPayloadMap(raw string) map[string]any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil
	}
	return out
}

func shortTimestampOrEmpty(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	return shortTimestamp(raw)
}

func writeDetailFooterRequestID(b *strings.Builder, obj map[string]any, st styler) {
	if reqID := strVal(obj, keyRequestID); reqID != "" {
		fmt.Fprintf(b, "\n%s %s\n", st.dim(keyRequestID+":"), reqID)
	}
}
