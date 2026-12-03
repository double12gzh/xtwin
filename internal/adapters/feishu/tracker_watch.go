package feishu

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	fieldKeyTaskID    = "task_id"
	fieldKeyStatus    = "status"
	fieldKeyRecordID  = "record_id"
	fieldKeySourceRef = "source_ref"
	fieldKeyPRURL     = "pr_url"
	fieldKeyHead      = "head"
	fieldKeyTitle     = "title"
	fieldKeyURL       = "url"
)

// PollRecords implements sdk.WatchableTracker by reading normalized rows from a Feishu Base table.
func (b *BaseTracker) PollRecords(ctx context.Context, limit int) ([]sdk.TrackerRecord, error) {
	if strings.TrimSpace(b.cfg.BaseToken) == "" || strings.TrimSpace(b.cfg.TableID) == "" {
		return nil, errcode.ErrConfigInvalid.WithMsg("feishu_base tracker requires base_token and table_id")
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	res, err := runLarkJSON(b.withFallbackLimiter(ctx), b.bin, b.execFn, []string{
		"base", "+record-list", "--as", "user",
		"--base-token", b.cfg.BaseToken,
		"--table-id", b.cfg.TableID,
		"--limit", strconv.Itoa(limit),
		"--format", "json",
	}, "")
	if err != nil {
		return nil, err
	}
	data := res
	if inner, ok := res["data"].(map[string]any); ok && inner != nil {
		data = inner
	}
	rows := normalizeBaseMatrix(data)
	titleKeys := b.prependMappedKeys(fieldKeyTitle, "title", "Title", "需求标题", "标题", "任务标题", "名称")
	statusKeys := b.prependMappedKeys(fieldKeyStatus, "status", "Status", "状态", "总状态")
	urlKeys := b.prependMappedKeys(fieldKeyURL, "url", "doc_url", "PRD", "文档链接", "需求文档")

	out := make([]sdk.TrackerRecord, 0, len(rows))
	for _, row := range rows {
		recID := extractScalar(row[fieldKeyRecordID])
		if recID == "" || len(row) <= 1 {
			continue
		}
		out = append(out, sdk.TrackerRecord{
			RecordID: recID,
			Title:    extractRowField(row, titleKeys...),
			Status:   extractRowField(row, statusKeys...),
			URL:      extractRowField(row, urlKeys...),
			Fields:   row,
			Hash:     hashRow(row),
		})
	}
	return out, nil
}

// mapStatus translates a canonical English kernel status via config.yaml status_mapping when provided.
func (b *BaseTracker) mapStatus(canonical string) string {
	if b.cfg.StatusMapping != nil {
		if mapped, ok := b.cfg.StatusMapping[canonical]; ok && strings.TrimSpace(mapped) != "" {
			return mapped
		}
	}
	return canonical
}

func (b *BaseTracker) prependMappedKeys(canonical string, defaults ...string) []string {
	mapped := ""
	if b.cfg.FieldMapping != nil {
		mapped = strings.TrimSpace(b.cfg.FieldMapping[canonical])
	}
	if mapped == "" {
		return defaults
	}
	keys := make([]string, 0, len(defaults)+1)
	keys = append(keys, mapped)
	for _, k := range defaults {
		if k != mapped {
			keys = append(keys, k)
		}
	}
	return keys
}

func (b *BaseTracker) isSelectField(canonicalKey, mappedCol string) bool {
	for _, sf := range b.cfg.SelectFields {
		trimmed := strings.TrimSpace(sf)
		if trimmed == "" {
			continue
		}
		if strings.EqualFold(trimmed, canonicalKey) || strings.EqualFold(trimmed, mappedCol) {
			return true
		}
	}
	return false
}

func (b *BaseTracker) formatCellValue(canonicalKey, mappedCol string, val any) (any, bool) {
	if val == nil {
		return nil, false
	}
	if b.isSelectField(canonicalKey, mappedCol) {
		switch x := val.(type) {
		case string:
			s := strings.TrimSpace(x)
			if s == "" {
				return nil, false
			}
			return []string{s}, true
		case []string:
			items := make([]string, 0, len(x))
			for _, item := range x {
				if s := strings.TrimSpace(item); s != "" {
					items = append(items, s)
				}
			}
			if len(items) == 0 {
				return nil, false
			}
			return items, true
		case []any:
			items := make([]string, 0, len(x))
			for _, item := range x {
				if s := extractScalar(item); s != "" {
					items = append(items, s)
				}
			}
			if len(items) == 0 {
				return nil, false
			}
			return items, true
		default:
			s := strings.TrimSpace(fmt.Sprintf("%v", val))
			if s == "" {
				return nil, false
			}
			return []string{s}, true
		}
	}
	if s, ok := val.(string); ok {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			return nil, false
		}
		return trimmed, true
	}
	return val, true
}

func (b *BaseTracker) buildSyncPayload(taskID, status, recordID string, fields map[string]any) map[string]any {
	if len(b.cfg.FieldMapping) == 0 {
		payload := make(map[string]any, len(fields)+2)
		for k, v := range fields {
			if k == fieldKeyRecordID || k == fieldKeySourceRef {
				continue
			}
			if formatted, ok := b.formatCellValue(k, k, v); ok {
				payload[k] = formatted
			}
		}
		if strings.TrimSpace(taskID) != "" {
			payload[fieldKeyTaskID] = strings.TrimSpace(taskID)
		}
		if strings.TrimSpace(status) != "" {
			if formatted, ok := b.formatCellValue(fieldKeyStatus, fieldKeyStatus, b.mapStatus(status)); ok {
				payload[fieldKeyStatus] = formatted
			}
		}
		return payload
	}

	colToCanonical := make(map[string]string, len(b.cfg.FieldMapping))
	for canonical, col := range b.cfg.FieldMapping {
		if trimmed := strings.TrimSpace(col); trimmed != "" {
			colToCanonical[trimmed] = canonical
		}
	}
	payload := make(map[string]any, len(fields)+2)

	// Map status column only when explicitly configured in field_mapping.
	if strings.TrimSpace(status) != "" {
		if statusCol := strings.TrimSpace(b.cfg.FieldMapping[fieldKeyStatus]); statusCol != "" {
			if formatted, ok := b.formatCellValue(fieldKeyStatus, statusCol, b.mapStatus(status)); ok {
				payload[statusCol] = formatted
			}
		}
	}

	// Map task_id column: write on create (no recordID) or when explicitly supplied in fields.
	if taskCol := strings.TrimSpace(b.cfg.FieldMapping[fieldKeyTaskID]); taskCol != "" {
		if explicit, ok := fields[taskCol]; ok {
			if formatted, ok2 := b.formatCellValue(fieldKeyTaskID, taskCol, explicit); ok2 {
				payload[taskCol] = formatted
			}
		} else if explicit, ok := fields[fieldKeyTaskID]; ok {
			if formatted, ok2 := b.formatCellValue(fieldKeyTaskID, taskCol, explicit); ok2 {
				payload[taskCol] = formatted
			}
		} else if recordID == "" && strings.TrimSpace(taskID) != "" {
			if formatted, ok2 := b.formatCellValue(fieldKeyTaskID, taskCol, strings.TrimSpace(taskID)); ok2 {
				payload[taskCol] = formatted
			}
		}
	}

	// Map pr_url column (combining optional head branch name when provided).
	if prCol := strings.TrimSpace(b.cfg.FieldMapping[fieldKeyPRURL]); prCol != "" {
		if explicit, ok := fields[prCol]; ok {
			if formatted, ok2 := b.formatCellValue(fieldKeyPRURL, prCol, explicit); ok2 {
				payload[prCol] = formatted
			}
		} else if prURL := extractScalar(fields[fieldKeyPRURL]); prURL != "" {
			val := prURL
			if head := extractScalar(fields[fieldKeyHead]); head != "" && !strings.Contains(prURL, head) {
				val = head + "\n" + prURL
			}
			if formatted, ok2 := b.formatCellValue(fieldKeyPRURL, prCol, val); ok2 {
				payload[prCol] = formatted
			}
		}
	}

	// Pass 1: apply explicit mapped column names deterministically before canonical keys.
	for k, v := range fields {
		switch k {
		case fieldKeyRecordID, fieldKeySourceRef, fieldKeyHead, fieldKeyTaskID, fieldKeyStatus, fieldKeyPRURL:
			continue
		}
		if canonical, ok := colToCanonical[k]; ok {
			if _, exists := payload[k]; exists {
				continue
			}
			if formatted, ok2 := b.formatCellValue(canonical, k, v); ok2 {
				payload[k] = formatted
			}
		}
	}

	// Pass 2: apply canonical keys via field_mapping without overwriting explicit column values.
	for k, v := range fields {
		switch k {
		case fieldKeyRecordID, fieldKeySourceRef, fieldKeyHead, fieldKeyTaskID, fieldKeyStatus, fieldKeyPRURL:
			continue
		}
		if mapped, ok := b.cfg.FieldMapping[k]; ok && strings.TrimSpace(mapped) != "" {
			col := strings.TrimSpace(mapped)
			if _, exists := payload[col]; exists {
				continue
			}
			if formatted, ok2 := b.formatCellValue(k, col, v); ok2 {
				payload[col] = formatted
			}
		}
	}
	return payload
}

func (b *BaseTracker) findRecordID(ctx context.Context, taskID, prURL string) (string, error) {
	records, err := b.PollRecords(ctx, 200)
	if err != nil {
		return "", err
	}
	taskKeys := b.prependMappedKeys(fieldKeyTaskID, "task_id", "TaskID", "关联工单", "工单号", "任务ID")
	for _, rec := range records {
		if cell := extractRowField(rec.Fields, taskKeys...); cell != "" && matchesTaskIDToken(cell, taskID) {
			return rec.RecordID, nil
		}
	}
	if trimmedURL := strings.TrimSpace(prURL); trimmedURL != "" {
		prKeys := b.prependMappedKeys(fieldKeyPRURL, "pr_url", "分支与PR", "PR")
		for _, rec := range records {
			if cell := extractRowField(rec.Fields, prKeys...); cell != "" && strings.Contains(cell, trimmedURL) {
				return rec.RecordID, nil
			}
		}
	}
	return "", nil
}

func extractRecordID(fields map[string]any) string {
	if fields == nil {
		return ""
	}
	if id := extractScalar(fields[fieldKeyRecordID]); id != "" {
		return id
	}
	return extractScalar(fields[fieldKeySourceRef])
}

// matchesTaskIDToken reports whether needle appears in haystack as a standalone identifier token
// (so "RD-001" matches "RD-001 / issue:..." but does not match "RD-0010" or "ARD-001").
func matchesTaskIDToken(haystack, needle string) bool {
	h := strings.ToLower(strings.TrimSpace(haystack))
	n := strings.ToLower(strings.TrimSpace(needle))
	if h == "" || n == "" {
		return false
	}
	for offset := 0; offset <= len(h)-len(n); {
		idx := strings.Index(h[offset:], n)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(n)
		leftOK := start == 0 || !isASCIITaskIDByte(h[start-1])
		rightOK := end == len(h) || !isASCIITaskIDByte(h[end])
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
	return false
}

func isASCIITaskIDByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '-' || b == '_'
}

func normalizeBaseMatrix(raw map[string]any) []map[string]any {
	recIDs, _ := raw["record_id_list"].([]any)
	fields, _ := raw["fields"].([]any)
	rowsRaw, _ := raw["data"].([]any)
	rows := make([]map[string]any, 0, len(rowsRaw))
	for i, r := range rowsRaw {
		recID := ""
		if i < len(recIDs) {
			recID = fmt.Sprintf("%v", recIDs[i])
		}
		obj := map[string]any{fieldKeyRecordID: recID}
		switch row := r.(type) {
		case []any:
			for j, col := range fields {
				if j < len(row) && !isEmptyCellValue(row[j]) {
					obj[fmt.Sprintf("%v", col)] = row[j]
				}
			}
		case map[string]any:
			for k, v := range row {
				if k == fieldKeyRecordID || !isEmptyCellValue(v) {
					obj[k] = v
				}
			}
		}
		rows = append(rows, obj)
	}
	return rows
}

func isEmptyCellValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(x) == ""
	case []any:
		for _, item := range x {
			if !isEmptyCellValue(item) {
				return false
			}
		}
		return true
	case []string:
		for _, item := range x {
			if strings.TrimSpace(item) != "" {
				return false
			}
		}
		return true
	case map[string]any:
		return len(x) == 0
	default:
		return false
	}
}

func extractRowField(row map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := row[k]; ok {
			if s := extractScalar(v); s != "" {
				return s
			}
		}
	}
	return ""
}

func extractScalar(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(x)
	case []any:
		parts := make([]string, 0, len(x))
		for _, item := range x {
			if s := extractScalar(item); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, ", ")
	case map[string]any:
		for _, k := range []string{"text", "name", "link", "url", "value"} {
			if sub, ok := x[k]; ok {
				if s := extractScalar(sub); s != "" {
					return s
				}
			}
		}
		b, _ := json.Marshal(x)
		return string(b)
	default:
		return strings.TrimSpace(fmt.Sprintf("%v", x))
	}
}

func hashRow(row map[string]any) string {
	b, _ := json.Marshal(row)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}
