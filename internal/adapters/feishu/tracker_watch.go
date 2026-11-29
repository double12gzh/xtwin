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

// PollRecords implements sdk.WatchableTracker by reading normalized rows from a Feishu Base table.
func (b *BaseTracker) PollRecords(ctx context.Context, limit int) ([]sdk.TrackerRecord, error) {
	if strings.TrimSpace(b.cfg.BaseToken) == "" || strings.TrimSpace(b.cfg.TableID) == "" {
		return nil, errcode.ErrConfigInvalid.WithMsg("feishu_base tracker requires base_token and table_id")
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	res, err := runLarkJSON(ctx, b.bin, b.execFn, []string{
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
	out := make([]sdk.TrackerRecord, 0, len(rows))
	for _, row := range rows {
		recID := extractScalar(row["record_id"])
		if recID == "" {
			continue
		}
		out = append(out, sdk.TrackerRecord{
			RecordID: recID,
			Title:    extractRowField(row, "title", "Title", "需求标题", "标题", "任务标题", "名称"),
			Status:   extractRowField(row, "status", "Status", "状态", "总状态"),
			URL:      extractRowField(row, "url", "doc_url", "PRD", "文档链接"),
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
		obj := map[string]any{"record_id": recID}
		switch row := r.(type) {
		case []any:
			for j, col := range fields {
				if j < len(row) && row[j] != nil && row[j] != "" {
					obj[fmt.Sprintf("%v", col)] = row[j]
				}
			}
		case map[string]any:
			for k, v := range row {
				obj[k] = v
			}
		}
		rows = append(rows, obj)
	}
	return rows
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
