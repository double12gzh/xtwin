package render

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

func renderServicePS(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	count := intVal(obj, "count")
	running := intVal(obj, "running_count")
	stale := intVal(obj, "stale_count")
	goos := strVal(obj, "goos")
	conflicts := sliceVal(obj, "conflicts")

	summaryParts := []string{
		fmt.Sprintf("%d/%d running", running, count),
	}
	if stale > 0 {
		summaryParts = append(summaryParts, st.yellow(fmt.Sprintf("%d stale", stale)))
	}
	if len(conflicts) > 0 {
		summaryParts = append(summaryParts, st.red(fmt.Sprintf("%d conflict(s)", len(conflicts))))
	}
	if goos != "" {
		summaryParts = append(summaryParts, st.dim(goos))
	}

	b.WriteString(st.bold("XTwin Services"))
	b.WriteString("  ")
	b.WriteString(strings.Join(summaryParts, " · "))
	b.WriteString("\n\n")

	workspaces := sliceVal(obj, "workspaces")
	if len(workspaces) == 0 {
		b.WriteString(st.dim("No XTwin workspaces discovered on this host."))
		b.WriteByte('\n')
	} else {
		rows := make([][]string, 0, len(workspaces))
		for _, ws := range workspaces {
			svc := mapVal(ws, "service")
			web := mapVal(ws, "web")

			daemonState := formatDaemonState(svc, st)
			pidStr := dashPlaceholder
			if pid := intVal(svc, "pid"); pid > 0 {
				pidStr = strconv.Itoa(pid)
			}
			webStr := formatWebCell(web, st)
			healthStr := st.stateText(fallbackDash(strVal(ws, "overall_state")))
			channels := strSliceVal(ws, "channels")
			chanStr := dashPlaceholder
			if len(channels) > 0 {
				chanStr = strings.Join(channels, ",")
			}

			rows = append(rows, []string{
				st.bold(fallbackDash(strVal(ws, "alias"))),
				daemonState,
				pidStr,
				webStr,
				healthStr,
				fallbackDash(strVal(ws, "executor")),
				chanStr,
				fallbackDash(strVal(ws, "gate_mode")),
			})
		}
		b.WriteString(renderTable([]string{"ALIAS", "STATE", "PID", "WEB", "HEALTH", "EXECUTOR", "CHANNELS", "GATE"}, rows, st))
	}

	writeConflictsSection(&b, conflicts, st)

	if detail {
		b.WriteByte('\n')
		if curBin := strVal(obj, "current_binary"); curBin != "" {
			fmt.Fprintf(&b, "%s %s\n", st.dim("current_binary:"), curBin)
		}
		for _, ws := range workspaces {
			svc := mapVal(ws, "service")
			web := mapVal(ws, "web")
			fmt.Fprintf(&b, "\n%s %s\n", st.bold("["+fallbackDash(strVal(ws, "alias"))+"]"), st.dim(strVal(ws, "preset")))
			writeDetailKV(&b, "runtime_dir", strVal(ws, "runtime_dir"), st)
			writeDetailKV(&b, "source_dir", strVal(ws, "source_dir"), st)
			writeDetailKV(&b, "service_label", strVal(ws, "service_label"), st)
			writeDetailKV(&b, "service_file", strVal(svc, "service_file"), st)
			writeDetailKV(&b, "binary_path", strVal(svc, "binary_path"), st)
			writeDetailKV(&b, "web_url", strVal(web, "url"), st)
			writeDetailKV(&b, keyDetail, strVal(svc, keyDetail), st)
			writeDetailKV(&b, "load_error", strVal(ws, "load_error"), st)
		}
		if reqID := strVal(obj, keyRequestID); reqID != "" {
			fmt.Fprintf(&b, "\n%s %s\n", st.dim("request_id:"), reqID)
		}
	} else {
		b.WriteString("\n")
		b.WriteString(st.dim(detailTip))
		b.WriteByte('\n')
	}

	return b.String()
}

func renderServiceStatus(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	label := fallbackDash(strVal(obj, "label"))
	installed := boolVal(obj, "installed")
	running := boolVal(obj, "running")
	manuallyStopped := boolVal(obj, "manually_stopped")

	var badge string
	switch {
	case running:
		badge = st.green("✔ running")
	case installed && manuallyStopped:
		badge = st.yellow("■ stopped (manual)")
	case installed:
		badge = st.yellow("■ stopped")
	default:
		badge = st.yellow("⚠ not installed")
	}

	b.WriteString(st.bold("XTwin Service Status"))
	b.WriteString("  ")
	b.WriteString(label)
	b.WriteString("  ")
	b.WriteString(badge)
	b.WriteString("\n\n")

	writeKV(&b, "installed", strconv.FormatBool(installed), st)
	writeKV(&b, "running", st.stateText(strconv.FormatBool(running)), st)
	if pid := intVal(obj, "pid"); pid > 0 {
		writeKV(&b, "pid", strconv.Itoa(pid), st)
	}
	writeKV(&b, "binary_path", strVal(obj, "binary_path"), st)
	writeKV(&b, "service_file", strVal(obj, "service_file"), st)
	writeKV(&b, keyDetail, strVal(obj, keyDetail), st)

	if detail {
		writeKV(&b, "goos", strVal(obj, "goos"), st)
		writeKV(&b, "manually_stopped", strconv.FormatBool(manuallyStopped), st)
		writeKV(&b, keyRequestID, strVal(obj, keyRequestID), st)
	} else {
		b.WriteString("\n")
		b.WriteString(st.dim(detailTip))
		b.WriteByte('\n')
	}
	return b.String()
}

func renderDoctor(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	wsName := fallbackDash(strVal(obj, "workspace"))
	overall := fallbackDash(strVal(obj, "overall_state"))

	b.WriteString(st.bold("XTwin Doctor"))
	b.WriteString(" · ")
	b.WriteString(st.bold(wsName))
	b.WriteString(" [")
	b.WriteString(st.stateText(overall))
	b.WriteString("]\n")

	checks := sliceVal(obj, "checks")
	sort.SliceStable(checks, func(i, j int) bool {
		return checkSeverityRank(strVal(checks[i], "state")) < checkSeverityRank(strVal(checks[j], "state"))
	})

	errCnt, warnCnt, okCnt := 0, 0, 0
	for _, c := range checks {
		switch checkSeverityRank(strVal(c, "state")) {
		case 0:
			errCnt++
		case 1:
			warnCnt++
		default:
			okCnt++
		}
	}

	metaParts := []string{
		fmt.Sprintf("preset=%s", fallbackDash(strVal(obj, "preset"))),
		fmt.Sprintf("executor=%s", fallbackDash(strVal(obj, "executor_type"))),
		fmt.Sprintf("gate=%s", fallbackDash(strVal(obj, "gate_mode"))),
		fmt.Sprintf("paused=%v", boolVal(obj, "paused")),
		fmt.Sprintf("plugins=%d", intVal(obj, "plugin_count")),
		fmt.Sprintf("mcp=%d", intVal(obj, "mcp_count")),
	}
	countParts := []string{
		st.green(fmt.Sprintf("%d ok", okCnt)),
	}
	if warnCnt > 0 {
		countParts = append([]string{st.yellow(fmt.Sprintf("%d warning", warnCnt))}, countParts...)
	}
	if errCnt > 0 {
		countParts = append([]string{st.red(fmt.Sprintf("%d error", errCnt))}, countParts...)
	}
	b.WriteString(st.dim(strings.Join(metaParts, " · ")))
	b.WriteString("  (")
	b.WriteString(strings.Join(countParts, ", "))
	b.WriteString(")\n\n")

	if detail {
		for _, c := range checks {
			name := fallbackDash(strVal(c, "name"))
			state := fallbackDash(strVal(c, "state"))
			kind := fallbackDash(strVal(c, "kind"))
			fmt.Fprintf(&b, "%s %s [%s] %s\n", stateIcon(state, st), st.bold(name), st.stateText(state), st.dim("("+kind+")"))
			if det := strings.TrimSpace(strVal(c, keyDetail)); det != "" {
				for _, line := range strings.Split(det, "\n") {
					b.WriteString("    ")
					b.WriteString(line)
					b.WriteByte('\n')
				}
			}
			if hint := strings.TrimSpace(strVal(c, keyActionHnt)); hint != "" {
				b.WriteString("    ")
				b.WriteString(st.yellow("Hint: " + hint))
				b.WriteByte('\n')
			}
		}
		if checkedAt := strVal(obj, "checked_at"); checkedAt != "" {
			fmt.Fprintf(&b, "\n%s %s\n", st.dim("checked_at:"), checkedAt)
		}
		if reqID := strVal(obj, keyRequestID); reqID != "" {
			fmt.Fprintf(&b, "%s %s\n", st.dim("request_id:"), reqID)
		}
		return b.String()
	}

	rows := make([][]string, 0, len(checks))
	var hints []string
	for _, c := range checks {
		name := fallbackDash(strVal(c, "name"))
		state := fallbackDash(strVal(c, "state"))
		kind := fallbackDash(strVal(c, "kind"))
		det := truncateWidth(strVal(c, keyDetail), 72)
		if det == "" {
			det = dashPlaceholder
		}
		rows = append(rows, []string{
			st.bold(name),
			st.stateText(state),
			st.dim(kind),
			det,
		})
		if checkSeverityRank(state) < 2 {
			if hint := strings.TrimSpace(strVal(c, keyActionHnt)); hint != "" {
				hints = append(hints, fmt.Sprintf("  - %s: %s", st.bold(name), st.yellow(hint)))
			}
		}
	}
	b.WriteString(renderTable([]string{"CHECK", "STATE", "KIND", "DETAIL"}, rows, st))

	if len(hints) > 0 {
		b.WriteString("\n")
		b.WriteString(st.bold("Action Hints:"))
		b.WriteByte('\n')
		for _, h := range hints {
			b.WriteString(h)
			b.WriteByte('\n')
		}
	}
	b.WriteString("\n")
	b.WriteString(st.dim(detailTip))
	b.WriteByte('\n')
	return b.String()
}

func renderWorkspaceList(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	count := intVal(obj, "count")
	running := intVal(obj, "running_count")
	healthy := intVal(obj, "healthy_count")
	attention := intVal(obj, "attention_total")
	conflicts := sliceVal(obj, "conflicts")

	b.WriteString(st.bold("XTwin Workspaces"))
	b.WriteString("  ")
	fmt.Fprintf(&b, "%d total · %d running · %d healthy · %d attention", count, running, healthy, attention)
	if len(conflicts) > 0 {
		b.WriteString(" · ")
		b.WriteString(st.red(fmt.Sprintf("%d conflict(s)", len(conflicts))))
	}
	b.WriteString("\n\n")

	workspaces := sliceVal(obj, "workspaces")
	hasDeep := false
	for _, ws := range workspaces {
		if mapVal(ws, "deep") != nil {
			hasDeep = true
			break
		}
	}

	if len(workspaces) == 0 {
		b.WriteString(st.dim("No XTwin workspaces discovered on this host."))
		b.WriteByte('\n')
	} else {
		headers := []string{"ALIAS", "PRESET", "STATE", "DAEMON", "WEB", "EXECUTOR", "CHANNELS", "GATE"}
		if hasDeep {
			headers = append(headers, "ATTENTION", "APPROVALS", "KB", "SPEND")
		}
		rows := make([][]string, 0, len(workspaces))
		for _, ws := range workspaces {
			svc := mapVal(ws, "service")
			web := mapVal(ws, "web")
			channels := strSliceVal(ws, "channels")
			chanStr := dashPlaceholder
			if len(channels) > 0 {
				chanStr = strings.Join(channels, ",")
			}
			row := []string{
				st.bold(fallbackDash(strVal(ws, "alias"))),
				fallbackDash(strVal(ws, "preset")),
				st.stateText(fallbackDash(strVal(ws, "overall_state"))),
				formatDaemonState(svc, st),
				formatWebCell(web, st),
				fallbackDash(strVal(ws, "executor")),
				chanStr,
				fallbackDash(strVal(ws, "gate_mode")),
			}
			if hasDeep {
				deep := mapVal(ws, "deep")
				if deep == nil {
					row = append(row, dashPlaceholder, dashPlaceholder, dashPlaceholder, dashPlaceholder)
				} else {
					att := intVal(deep, "attention_total")
					attStr := strconv.Itoa(att)
					if att > 0 {
						attStr = st.yellow(attStr)
					}
					row = append(row,
						attStr,
						strconv.Itoa(intVal(deep, "pending_approvals")),
						strconv.Itoa(intVal(deep, "kb_notes")),
						fmt.Sprintf("$%.4f", floatVal(deep, "month_spend_usd")),
					)
				}
			}
			rows = append(rows, row)
		}
		b.WriteString(renderTable(headers, rows, st))
	}

	writeConflictsSection(&b, conflicts, st)

	if detail {
		b.WriteByte('\n')
		writeDetailKV(&b, "home_dir", strVal(obj, "home_dir"), st)
		writeDetailKV(&b, "current_binary", strVal(obj, "current_binary"), st)
		for _, ws := range workspaces {
			svc := mapVal(ws, "service")
			web := mapVal(ws, "web")
			fmt.Fprintf(&b, "\n%s %s\n", st.bold("["+fallbackDash(strVal(ws, "alias"))+"]"), st.dim(strVal(ws, "name")))
			writeDetailKV(&b, "runtime_dir", strVal(ws, "runtime_dir"), st)
			writeDetailKV(&b, "source_dir", strVal(ws, "source_dir"), st)
			writeDetailKV(&b, "service_label", strVal(ws, "service_label"), st)
			writeDetailKV(&b, "service_pid", nonZeroIntString(intVal(svc, "pid")), st)
			writeDetailKV(&b, "web_url", strVal(web, "url"), st)
			writeDetailKV(&b, "load_error", strVal(ws, "load_error"), st)
			if deep := mapVal(ws, "deep"); deep != nil {
				writeDetailKV(&b, "deep_summary", fmt.Sprintf(
					"paused=%v pending_approvals=%d uncertain_effects=%d deferred=%d kb_notes=%d spend=$%.4f",
					boolVal(deep, "gate_paused"),
					intVal(deep, "pending_approvals"),
					intVal(deep, "uncertain_effects"),
					intVal(deep, "deferred_events"),
					intVal(deep, "kb_notes"),
					floatVal(deep, "month_spend_usd"),
				), st)
				writeDetailKV(&b, "deep_error", strVal(deep, keyError), st)
			}
		}
		if reqID := strVal(obj, keyRequestID); reqID != "" {
			fmt.Fprintf(&b, "\n%s %s\n", st.dim("request_id:"), reqID)
		}
	} else {
		b.WriteString("\n")
		b.WriteString(st.dim(detailTip))
		b.WriteByte('\n')
	}

	return b.String()
}

func renderFailObject(obj map[string]any, detail bool, st styler) string {
	var b strings.Builder

	code := intVal(obj, "code")
	cat := strVal(obj, "category")
	msg := fallbackDash(strVal(obj, keyError))
	hint := strVal(obj, keyActionHnt)

	header := st.red("✖ Error")
	if code != 0 {
		header += " " + st.bold(fmt.Sprintf("[%d]", code))
	}
	if cat != "" {
		header += " " + st.dim("("+cat+")")
	}
	b.WriteString(header)
	b.WriteByte('\n')
	b.WriteString("  ")
	b.WriteString(msg)
	b.WriteByte('\n')

	if hint != "" {
		b.WriteString("  ")
		b.WriteString(st.yellow("Hint: " + hint))
		b.WriteByte('\n')
	}

	extraKeys := sortedExtraKeys(obj, map[string]bool{
		"ok":         true,
		"code":       true,
		"category":   true,
		keyError:     true,
		keyActionHnt: true,
		keyRequestID: true,
	})
	if len(extraKeys) > 0 {
		b.WriteByte('\n')
		for _, k := range extraKeys {
			writeGenericValue(&b, k, obj[k], 0, detail, st)
		}
	}

	if detail {
		if reqID := strVal(obj, keyRequestID); reqID != "" {
			fmt.Fprintf(&b, "\n%s %s\n", st.dim("request_id:"), reqID)
		}
	}
	return b.String()
}

func renderGenericObject(obj map[string]any, cmdPath string, detail bool, st styler) string {
	var b strings.Builder

	title := "XTwin"
	if strings.TrimSpace(cmdPath) != "" {
		title = cmdPath
	}

	badge := st.green("✔ OK")
	if okVal, hasOK := obj["ok"].(bool); hasOK && !okVal {
		badge = st.red("✖ FAILED")
	}

	b.WriteString(badge)
	b.WriteString("  ")
	b.WriteString(st.bold(title))
	if status := strVal(obj, keyStatus); status != "" {
		b.WriteString("  [")
		b.WriteString(st.stateText(status))
		b.WriteByte(']')
	}
	b.WriteByte('\n')

	skip := map[string]bool{
		"ok":         true,
		"code":       !detail,
		keyRequestID: !detail,
	}
	keys := sortedExtraKeys(obj, skip)
	if len(keys) > 0 {
		b.WriteByte('\n')
		for _, k := range keys {
			writeGenericValue(&b, k, obj[k], 0, detail, st)
		}
	}

	if !detail {
		b.WriteString("\n")
		b.WriteString(st.dim(detailTip))
		b.WriteByte('\n')
	}
	return b.String()
}

func writeGenericValue(b *strings.Builder, key string, val any, indent int, detail bool, st styler) {
	pad := strings.Repeat("  ", indent)
	label := st.dim(key + ":")

	switch tv := val.(type) {
	case nil:
		fmt.Fprintf(b, "%s%s %s\n", pad, label, dashPlaceholder)
	case map[string]any:
		if len(tv) == 0 {
			fmt.Fprintf(b, "%s%s {}\n", pad, label)
			return
		}
		if !detail {
			fmt.Fprintf(b, "%s%s {%d field(s)}\n", pad, label, len(tv))
			return
		}
		fmt.Fprintf(b, "%s%s\n", pad, label)
		for _, subKey := range sortedExtraKeys(tv, nil) {
			writeGenericValue(b, subKey, tv[subKey], indent+1, detail, st)
		}
	case []any:
		if len(tv) == 0 {
			fmt.Fprintf(b, "%s%s []\n", pad, label)
			return
		}
		if strs, allStr := allStrings(tv); allStr && !detail && len(strs) <= 5 {
			fmt.Fprintf(b, "%s%s %s\n", pad, label, strings.Join(strs, ", "))
			return
		}
		if !detail {
			fmt.Fprintf(b, "%s%s %d item(s)\n", pad, label, len(tv))
			return
		}
		fmt.Fprintf(b, "%s%s (%d)\n", pad, label, len(tv))
		for i, item := range tv {
			subPad := strings.Repeat("  ", indent+1)
			if subMap, ok := item.(map[string]any); ok {
				fmt.Fprintf(b, "%s- [%d]\n", subPad, i)
				for _, subKey := range sortedExtraKeys(subMap, nil) {
					writeGenericValue(b, subKey, subMap[subKey], indent+2, detail, st)
				}
			} else {
				fmt.Fprintf(b, "%s- %v\n", subPad, item)
			}
		}
	default:
		s := fmt.Sprintf("%v", tv)
		if !detail && !isNoTruncateKey(key) {
			s = truncateWidth(s, 96)
		}
		if key == keyStatus || key == "overall_state" || key == "state" || key == "ok" {
			s = st.stateText(s)
		}
		fmt.Fprintf(b, "%s%s %s\n", pad, label, fallbackDash(s))
	}
}

func isNoTruncateKey(key string) bool {
	switch key {
	case "login_url", "url", "pr_url", "source_url", "web_url", "token", "masked_token", "path":
		return true
	default:
		return false
	}
}

func renderLoginURL(obj map[string]any, cmdPath string, detail bool, st styler) string {
	var b strings.Builder

	title := "xtwin login-url"
	if strings.TrimSpace(cmdPath) != "" {
		title = cmdPath
	}
	b.WriteString(st.green("✔ OK"))
	b.WriteString("  ")
	b.WriteString(st.bold(title))
	b.WriteString("\n\n")

	if loginURL := strings.TrimSpace(strVal(obj, "login_url")); loginURL != "" {
		b.WriteString(st.dim("login_url: "))
		b.WriteString(loginURL)
		b.WriteByte('\n')
	}
	if exp := strings.TrimSpace(strVal(obj, "expires_at")); exp != "" {
		b.WriteString(st.dim("expires_at: "))
		b.WriteString(exp)
		b.WriteByte('\n')
	}
	if ttl := intVal(obj, "ttl_seconds"); ttl > 0 {
		fmt.Fprintf(&b, "%s %ds\n", st.dim("ttl:"), ttl)
	}
	if detail {
		if path := strings.TrimSpace(strVal(obj, "path")); path != "" {
			b.WriteString(st.dim("path: "))
			b.WriteString(path)
			b.WriteByte('\n')
		}
		if reqID := strings.TrimSpace(strVal(obj, keyRequestID)); reqID != "" {
			b.WriteString(st.dim("request_id: "))
			b.WriteString(reqID)
			b.WriteByte('\n')
		}
	} else {
		b.WriteByte('\n')
		b.WriteString(st.dim(detailTip))
		b.WriteByte('\n')
	}
	return b.String()
}

func allStrings(items []any) ([]string, bool) {
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, ok := item.(string)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

func sortedExtraKeys(m map[string]any, skip map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		if skip != nil && skip[k] {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func formatDaemonState(svc map[string]any, st styler) string {
	if svc == nil {
		return dashPlaceholder
	}
	installed := boolVal(svc, "installed")
	running := boolVal(svc, "running")
	stale := boolVal(svc, "binary_stale")
	manuallyStopped := boolVal(svc, "manually_stopped")

	switch {
	case running && stale:
		return st.yellow("running (stale)")
	case running:
		return st.green(stateRunning)
	case installed && manuallyStopped:
		return st.yellow("stopped (manual)")
	case installed:
		return st.yellow(stateStopped)
	default:
		return st.dim("not installed")
	}
}

func formatWebCell(web map[string]any, st styler) string {
	if web == nil || !boolVal(web, "enabled") {
		return st.dim("disabled")
	}
	addr := fallbackDash(strVal(web, "addr"))
	if boolVal(web, "healthz_ok") {
		return addr + " " + st.green("(ok)")
	}
	return addr + " " + st.yellow("(down)")
}

func writeConflictsSection(b *strings.Builder, conflicts []map[string]any, st styler) {
	if len(conflicts) == 0 {
		return
	}
	b.WriteByte('\n')
	b.WriteString(st.red(st.bold("Conflicts:")))
	b.WriteByte('\n')
	for _, c := range conflicts {
		kind := fallbackDash(strVal(c, "kind"))
		val := fallbackDash(strVal(c, "value"))
		wsList := strings.Join(strSliceVal(c, "workspaces"), ", ")
		det := strVal(c, keyDetail)
		line := fmt.Sprintf("  - %s %s (%s)", kind, val, wsList)
		if det != "" {
			line += " · " + det
		}
		b.WriteString(st.red(line))
		b.WriteByte('\n')
	}
}

func checkSeverityRank(state string) int {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case stateDanger, stateError, stateCritical, stateFailed:
		return 0
	case stateWarning, stateWarn, "stale":
		return 1
	default:
		return 2
	}
}

func stateIcon(state string, st styler) string {
	switch checkSeverityRank(state) {
	case 0:
		return st.red("✖")
	case 1:
		return st.yellow("⚠")
	default:
		return st.green("✔")
	}
}

func writeKV(b *strings.Builder, key, val string, st styler) {
	if strings.TrimSpace(val) == "" {
		return
	}
	fmt.Fprintf(b, "  %-18s %s\n", st.dim(key+":"), val)
}

func writeDetailKV(b *strings.Builder, key, val string, st styler) {
	if strings.TrimSpace(val) == "" {
		return
	}
	fmt.Fprintf(b, "  %s %s\n", st.dim(key+":"), val)
}

func nonZeroIntString(n int) string {
	if n <= 0 {
		return ""
	}
	return strconv.Itoa(n)
}
