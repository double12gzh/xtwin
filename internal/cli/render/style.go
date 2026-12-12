package render

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/double12gzh/xtwin/internal/store"
)

const (
	dashPlaceholder = "-"

	stateHealthy  = "healthy"
	stateWarning  = "warning"
	stateWarn     = "warn"
	stateDanger   = "danger"
	stateError    = "error"
	stateCritical = "critical"
	stateOK       = "ok"
	stateFailed   = "failed"
	stateStopped  = "stopped"
	stateRunning  = "running"

	keyRequestID = "request_id"
	keyActionHnt = "action_hint"
	keyDetail    = "detail"
	keyError     = "error"
	keyStatus    = "status"
	keyCreatedAt = "created_at"
	keyUpdatedAt = "updated_at"
	keySummary   = "summary"
	keyTitle     = "title"
	keyChannel   = "channel"
	keyVaultID   = "vault_id"
	keyRelPath   = "rel_path"
	keyMessage   = "message"
	keyPending   = "pending"

	detailTip = "Tip: pass --detail for full paths & metadata, or -o json for raw JSON"
)

type styler struct {
	color bool
}

func (s styler) wrap(code, text string) string {
	if !s.color || text == "" {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

func (s styler) bold(text string) string   { return s.wrap("1", text) }
func (s styler) dim(text string) string    { return s.wrap("2", text) }
func (s styler) red(text string) string    { return s.wrap("31", text) }
func (s styler) green(text string) string  { return s.wrap("32", text) }
func (s styler) yellow(text string) string { return s.wrap("33", text) }

func (s styler) stateText(state string) string {
	lower := strings.ToLower(strings.TrimSpace(state))
	switch {
	case lower == stateHealthy || lower == stateOK || lower == stateRunning ||
		lower == "succeeded" || lower == "active" || lower == "published" ||
		lower == "approved" || lower == "done" || lower == "true" ||
		lower == "safe" || lower == "passed" || lower == "allow" ||
		lower == "resolved_by_owner" || lower == "low" ||
		lower == "up_to_date" || lower == "installed" || lower == "updated" || lower == "pass":
		return s.green(state)
	case strings.Contains(lower, "stale") || lower == stateWarning || lower == stateWarn ||
		strings.Contains(lower, keyPending) || lower == stateStopped ||
		lower == "deferred" || lower == "uncertain" || lower == "medium" ||
		lower == "in_progress" || lower == "draft" || lower == "closed" ||
		lower == "outdated" || lower == "missing" || lower == "symlink" || lower == "partial":
		return s.yellow(state)
	case lower == stateDanger || lower == stateError || lower == stateFailed ||
		lower == stateCritical || lower == "blocked" || lower == "denied" ||
		strings.Contains(lower, "unhealthy") || lower == "false" ||
		lower == "high_risk" || lower == "high" || lower == "rejected" ||
		store.IsCancelledStatus(lower) || lower == "dropped" || lower == "dead_letter" || lower == "fail":
		return s.red(state)
	default:
		return state
	}
}

func stripANSI(s string) string {
	if !strings.ContainsRune(s, '\x1b') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	inEscape := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !inEscape {
			if ch == '\x1b' {
				inEscape = true
				continue
			}
			b.WriteByte(ch)
			continue
		}
		if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') {
			inEscape = false
		}
	}
	return b.String()
}

func displayWidth(s string) int {
	clean := stripANSI(s)
	width := 0
	for _, r := range clean {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			width++
		case unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r):
			// Zero-width combining/formatting marks.
		case isWideRune(r):
			width += 2
		default:
			width++
		}
	}
	return width
}

func isWideRune(r rune) bool {
	if r < 0x1100 {
		return false
	}
	return (r >= 0x1100 && r <= 0x115F) ||
		r == 0x2329 || r == 0x232A ||
		(r >= 0x2E80 && r <= 0x303E) ||
		(r >= 0x3040 && r <= 0x3247) ||
		(r >= 0x3250 && r <= 0x4DBF) ||
		(r >= 0x4E00 && r <= 0xA4CF) ||
		(r >= 0xAC00 && r <= 0xD7A3) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0xFE10 && r <= 0xFE19) ||
		(r >= 0xFE30 && r <= 0xFE6B) ||
		(r >= 0xFF01 && r <= 0xFF60) ||
		(r >= 0xFFE0 && r <= 0xFFE6) ||
		(r >= 0x1F300 && r <= 0x1FAFF) ||
		(r >= 0x20000 && r <= 0x3FFFD)
}

func padRight(s string, targetWidth int) string {
	w := displayWidth(s)
	if w >= targetWidth {
		return s
	}
	return s + strings.Repeat(" ", targetWidth-w)
}

func truncateWidth(s string, maxWidth int) string {
	collapsed := strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if maxWidth <= 0 || displayWidth(collapsed) <= maxWidth {
		return collapsed
	}
	if maxWidth <= 1 {
		return "…"
	}
	var b strings.Builder
	cur := 0
	for _, r := range collapsed {
		rw := 1
		if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
			rw = 0
		} else if isWideRune(r) {
			rw = 2
		}
		if cur+rw > maxWidth-1 {
			break
		}
		b.WriteRune(r)
		cur += rw
	}
	b.WriteRune('…')
	return b.String()
}

func renderTable(headers []string, rows [][]string, st styler) string {
	if len(headers) == 0 {
		return ""
	}
	widths := make([]int, len(headers))
	for i, h := range headers {
		widths[i] = displayWidth(h)
	}
	for _, row := range rows {
		for i := 0; i < len(headers) && i < len(row); i++ {
			w := displayWidth(row[i])
			if w > widths[i] {
				widths[i] = w
			}
		}
	}

	var b strings.Builder
	for i, h := range headers {
		cell := st.bold(st.dim(h))
		if i < len(headers)-1 {
			b.WriteString(padRight(cell, widths[i]))
			b.WriteString("  ")
		} else {
			b.WriteString(cell)
		}
	}
	b.WriteByte('\n')

	for _, row := range rows {
		for i := range headers {
			val := ""
			if i < len(row) {
				val = row[i]
			}
			if i < len(headers)-1 {
				b.WriteString(padRight(val, widths[i]))
				b.WriteString("  ")
			} else {
				b.WriteString(val)
			}
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func normalizeObject(payload any) (map[string]any, bool) {
	if payload == nil {
		return nil, false
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil || out == nil {
		return nil, false
	}
	return out, true
}

func strVal(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, exists := m[key]
	if !exists || v == nil {
		return ""
	}
	switch tv := v.(type) {
	case string:
		return tv
	case json.Number:
		return tv.String()
	case bool:
		return strconv.FormatBool(tv)
	case float64:
		return strconv.FormatFloat(tv, 'f', -1, 64)
	case int:
		return strconv.Itoa(tv)
	default:
		return fmt.Sprintf("%v", tv)
	}
}

func intVal(m map[string]any, key string) int {
	if m == nil {
		return 0
	}
	v, exists := m[key]
	if !exists || v == nil {
		return 0
	}
	switch tv := v.(type) {
	case json.Number:
		n, err := tv.Int64()
		if err == nil {
			return int(n)
		}
		f, fErr := tv.Float64()
		if fErr == nil {
			return int(f)
		}
		return 0
	case float64:
		return int(tv)
	case int:
		return tv
	case int64:
		return int(tv)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(tv))
		return n
	default:
		return 0
	}
}

func floatVal(m map[string]any, key string) float64 {
	if m == nil {
		return 0
	}
	v, exists := m[key]
	if !exists || v == nil {
		return 0
	}
	switch tv := v.(type) {
	case json.Number:
		f, _ := tv.Float64()
		return f
	case float64:
		return tv
	case int:
		return float64(tv)
	case int64:
		return float64(tv)
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(tv), 64)
		return f
	default:
		return 0
	}
}

func boolVal(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	v, exists := m[key]
	if !exists || v == nil {
		return false
	}
	switch tv := v.(type) {
	case bool:
		return tv
	case string:
		b, _ := strconv.ParseBool(strings.TrimSpace(tv))
		return b
	default:
		return false
	}
}

func mapVal(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	sub, _ := m[key].(map[string]any)
	return sub
}

func sliceVal(m map[string]any, key string) []map[string]any {
	if m == nil {
		return nil
	}
	raw, ok := m[key].([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if obj, isMap := item.(map[string]any); isMap {
			out = append(out, obj)
		}
	}
	return out
}

func strSliceVal(m map[string]any, key string) []string {
	if m == nil {
		return nil
	}
	raw, ok := m[key].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

func fallbackDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return dashPlaceholder
	}
	return s
}

func shortTimestamp(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return dashPlaceholder
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
		if ts, err := time.Parse(layout, s); err == nil {
			return ts.Local().Format("2006-01-02 15:04:05")
		}
	}
	return s
}

func shortAgentID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return dashPlaceholder
	}
	if len(s) == 36 && s[8] == '-' && s[13] == '-' && s[18] == '-' && s[23] == '-' {
		return s[:8]
	}
	return s
}

func renderProgressBar(pct float64, width int, risk string, st styler) string {
	if width <= 0 {
		width = 24
	}
	clamped := pct
	if clamped < 0 {
		clamped = 0
	}
	if clamped > 100 {
		clamped = 100
	}
	filled := int(math.Round((clamped / 100.0) * float64(width)))
	if filled > width {
		filled = width
	}
	if filled < 0 {
		filled = 0
	}
	bar := "[" + strings.Repeat("█", filled) + strings.Repeat("░", width-filled) + "]"
	label := fmt.Sprintf(" %5.1f%%", pct)
	switch strings.ToLower(strings.TrimSpace(risk)) {
	case stateDanger, stateError, "high_risk", stateCritical:
		return st.red(bar) + label
	case stateWarning, stateWarn:
		return st.yellow(bar) + label
	default:
		return st.green(bar) + label
	}
}
