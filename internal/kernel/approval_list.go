package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

const (
	approvalListFetchLimit  = 500
	approvalTextPageSize    = 10
	approvalKindBucketKB    = "kb"
	approvalFilterStatusAll = "all"
	approvalsBackPrefix     = "approvals:"
	approvalFilterUsage     = "usage: /approvals [pending|approved|rejected|deferred|expired|uncertain|resolved|all] [draft|task|kb|kb_promote|kb_graduate|tool|decision] [page]"
)

// ApprovalListFilter represents normalized filtering and pagination options for IM approval listings.
type ApprovalListFilter struct {
	Status string // store.ApprovalPending by default; "" means all statuses
	Kind   string // "" means all kinds; "kb" matches kb_promote + kb_graduate; otherwise canonical kind
	Page   int    // 1-based page number, default 1
}

// ParseApprovalListFilter parses order-independent status, kind, and page tokens for `/approvals` and `/digest`.
func ParseApprovalListFilter(raw string) (ApprovalListFilter, error) {
	filter := ApprovalListFilter{
		Status: store.ApprovalPending,
		Page:   1,
	}
	for _, field := range strings.Fields(strings.TrimSpace(raw)) {
		tok := strings.ToLower(strings.TrimSpace(field))
		if tok == "" {
			continue
		}
		if page, ok := parseApprovalPageToken(tok); ok {
			filter.Page = page
			continue
		}
		if status, ok := parseApprovalStatusToken(tok); ok {
			filter.Status = status
			continue
		}
		if kind, ok := parseApprovalKindToken(tok); ok {
			filter.Kind = kind
			continue
		}
		return ApprovalListFilter{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown approval filter %q (%s)", field, approvalFilterUsage))
	}
	return filter, nil
}

func parseApprovalPageToken(tok string) (int, bool) {
	candidate := tok
	if strings.HasPrefix(candidate, "p") && len(candidate) > 1 {
		candidate = candidate[1:]
	}
	n, err := strconv.Atoi(candidate)
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

func parseApprovalStatusToken(tok string) (string, bool) {
	switch tok {
	case store.ApprovalPending:
		return store.ApprovalPending, true
	case store.ApprovalApproved:
		return store.ApprovalApproved, true
	case store.ApprovalRejected:
		return store.ApprovalRejected, true
	case store.ApprovalDeferred:
		return store.ApprovalDeferred, true
	case store.ApprovalExpired:
		return store.ApprovalExpired, true
	case store.ApprovalUncertain:
		return store.ApprovalUncertain, true
	case "resolved", store.ApprovalResolvedByOwner:
		return store.ApprovalResolvedByOwner, true
	case approvalFilterStatusAll:
		return "", true
	default:
		return "", false
	}
}

func parseApprovalKindToken(tok string) (string, bool) {
	switch tok {
	case "draft", store.ApprovalKindDraftReply, "reply":
		return store.ApprovalKindDraftReply, true
	case "task", store.ApprovalKindTaskDispatch:
		return store.ApprovalKindTaskDispatch, true
	case approvalKindBucketKB:
		return approvalKindBucketKB, true
	case store.ApprovalKindKBPromote, "promote":
		return store.ApprovalKindKBPromote, true
	case store.ApprovalKindKBGraduate, "graduate":
		return store.ApprovalKindKBGraduate, true
	case "tool", store.ApprovalKindToolApproval:
		return store.ApprovalKindToolApproval, true
	case "decision", store.ApprovalKindDecisionGate:
		return store.ApprovalKindDecisionGate, true
	default:
		return "", false
	}
}

func normalizeApprovalKind(kind string) string {
	norm := strings.ToLower(strings.TrimSpace(kind))
	if norm == "" {
		return "unknown"
	}
	return norm
}

func matchesApprovalKindFilter(aprKind, filterKind string) bool {
	fk := strings.ToLower(strings.TrimSpace(filterKind))
	if fk == "" {
		return true
	}
	ak := normalizeApprovalKind(aprKind)
	if fk == approvalKindBucketKB {
		return ak == store.ApprovalKindKBPromote || ak == store.ApprovalKindKBGraduate
	}
	return ak == fk
}

func filterApprovalsByKind(approvals []store.Approval, filterKind string) []store.Approval {
	if strings.TrimSpace(filterKind) == "" {
		return approvals
	}
	out := make([]store.Approval, 0, len(approvals))
	for _, apr := range approvals {
		if matchesApprovalKindFilter(apr.Kind, filterKind) {
			out = append(out, apr)
		}
	}
	return out
}

func formatApprovalKindCounts(approvals []store.Approval, alwaysIncludeCore bool) string {
	counts := make(map[string]int)
	for _, apr := range approvals {
		counts[normalizeApprovalKind(apr.Kind)]++
	}
	parts := make([]string, 0, len(counts)+2)
	seen := make(map[string]struct{}, 2)
	if alwaysIncludeCore {
		parts = append(parts,
			fmt.Sprintf("%s=%d", store.ApprovalKindDraftReply, counts[store.ApprovalKindDraftReply]),
			fmt.Sprintf("%s=%d", store.ApprovalKindTaskDispatch, counts[store.ApprovalKindTaskDispatch]),
		)
		seen[store.ApprovalKindDraftReply] = struct{}{}
		seen[store.ApprovalKindTaskDispatch] = struct{}{}
	}
	extras := make([]string, 0, len(counts))
	for kind, n := range counts {
		if n <= 0 {
			continue
		}
		if _, ok := seen[kind]; ok {
			continue
		}
		extras = append(extras, kind)
	}
	sort.Strings(extras)
	for _, kind := range extras {
		parts = append(parts, fmt.Sprintf("%s=%d", kind, counts[kind]))
	}
	return strings.Join(parts, ", ")
}

func approvalStatusLabel(status string) string {
	s := strings.TrimSpace(status)
	if s == "" {
		return approvalFilterStatusAll
	}
	return s
}

func encodeApprovalsFilter(status, kind string) string {
	s := strings.TrimSpace(status)
	if s == "" {
		s = approvalFilterStatusAll
	}
	return s + "|" + strings.TrimSpace(kind)
}

func decodeApprovalsFilter(raw string) (status, kind string) {
	parts := strings.SplitN(strings.TrimSpace(raw), "|", 2)
	s := strings.TrimSpace(parts[0])
	if s == "" {
		status = store.ApprovalPending
	} else if !strings.EqualFold(s, approvalFilterStatusAll) {
		status = s
	}
	if len(parts) > 1 {
		kind = strings.TrimSpace(parts[1])
	}
	return status, kind
}

func isDefaultApprovalFilter(filter ApprovalListFilter) bool {
	return filter.Status == store.ApprovalPending && strings.TrimSpace(filter.Kind) == "" && filter.Page <= 1
}

func formatApprovalListCommand(filter ApprovalListFilter, page int) string {
	parts := []string{"/approvals"}
	if filter.Status != store.ApprovalPending {
		parts = append(parts, approvalStatusLabel(filter.Status))
	}
	if kind := strings.TrimSpace(filter.Kind); kind != "" {
		parts = append(parts, kind)
	}
	if page > 1 {
		parts = append(parts, strconv.Itoa(page))
	}
	return strings.Join(parts, " ")
}

func normalizeApprovalPage(requested, totalItems, pageSize int) (page, totalPages, startIdx, endIdx int) {
	if pageSize < 1 {
		pageSize = approvalTextPageSize
	}
	totalPages = (totalItems + pageSize - 1) / pageSize
	if totalPages < 1 {
		totalPages = 1
	}
	page = requested
	if page < 1 {
		page = 1
	}
	if page > totalPages {
		page = totalPages
	}
	startIdx = (page - 1) * pageSize
	endIdx = startIdx + pageSize
	if startIdx > totalItems {
		startIdx = totalItems
	}
	if endIdx > totalItems {
		endIdx = totalItems
	}
	return page, totalPages, startIdx, endIdx
}

// BuildApprovalListText formats a deterministic 0-Token paginated plain-text approval list.
func BuildApprovalListText(ctx context.Context, replyPrefix string, st store.ApprovalStore, filter ApprovalListFilter, pageSize int) (string, int, error) {
	pfx := strings.TrimSpace(replyPrefix)
	if pfx == "" {
		pfx = guard.DefaultReplyPrefix
	}
	statusLabel := approvalStatusLabel(filter.Status)
	if st == nil {
		return fmt.Sprintf("%s approvals (%s): 0 item(s)", pfx, statusLabel), 0, nil
	}
	allForStatus, err := st.ListApprovals(ctx, filter.Status, approvalListFetchLimit)
	if err != nil {
		return "", 0, err
	}
	filtered := filterApprovalsByKind(allForStatus, filter.Kind)
	page, totalPages, startIdx, endIdx := normalizeApprovalPage(filter.Page, len(filtered), pageSize)

	counts := formatApprovalKindCounts(allForStatus, false)
	header := fmt.Sprintf("%s approvals (%s): %d item(s)", pfx, statusLabel, len(filtered))
	if filter.Kind != "" {
		header += fmt.Sprintf(" [filter=%s, total=%d]", filter.Kind, len(allForStatus))
	}
	if counts != "" {
		header += fmt.Sprintf(" (%s)", counts)
	}
	if totalPages > 1 || page > 1 {
		header += fmt.Sprintf(" — page %d/%d", page, totalPages)
	}
	if len(filtered) == 0 {
		return header + "\nNo matching approvals.", 0, nil
	}

	slice := filtered[startIdx:endIdx]
	lines := make([]string, 0, len(slice)+2)
	lines = append(lines, header)
	for _, apr := range slice {
		statusPart := ""
		if filter.Status != store.ApprovalPending {
			statusPart = " [" + apr.Status + "]"
		}
		lines = append(lines, fmt.Sprintf("- [%s]%s (%s -> %s) %s",
			apr.ID, statusPart, apr.Kind, guard.NonEmpty(apr.TargetAgent, "-"), guard.TruncateRunes(apr.Subject, 80)))
	}
	hints := make([]string, 0, 2)
	if page < totalPages {
		hints = append(hints, fmt.Sprintf("Next page: `%s`", formatApprovalListCommand(filter, page+1)))
	} else if page > 1 {
		hints = append(hints, fmt.Sprintf("Prev page: `%s`", formatApprovalListCommand(filter, page-1)))
	}
	hints = append(hints, fmt.Sprintf("Details: `/show %s`", slice[0].ID))
	lines = append(lines, strings.Join(hints, " | "))
	return strings.Join(lines, "\n"), len(filtered), nil
}

// FormatApprovalDetailMarkdown builds shared kind-aware markdown detail lines for `/show` and preview cards.
func FormatApprovalDetailMarkdown(apr store.Approval, payload ApprovalPayload) []string {
	mdLines := []string{
		fmt.Sprintf("**Approval**: `%s` (`%s`)", apr.ID, apr.Kind),
		fmt.Sprintf("**Target Agent**: `%s` | **Status**: `%s`", apr.TargetAgent, apr.Status),
	}
	if created := strings.TrimSpace(apr.CreatedAt); created != "" {
		metaLine := fmt.Sprintf("**Created**: `%s`", created)
		if exp := strings.TrimSpace(apr.ExpiresAt); exp != "" {
			metaLine += fmt.Sprintf(" | **Expires**: `%s`", exp)
		}
		mdLines = append(mdLines, metaLine)
	}
	if !strings.EqualFold(strings.TrimSpace(apr.Status), store.ApprovalPending) {
		decidedBy := strings.TrimSpace(apr.DecidedBy)
		decidedAt := strings.TrimSpace(apr.DecidedAt)
		if decidedBy != "" || decidedAt != "" {
			mdLines = append(mdLines, fmt.Sprintf("**Decided**: `%s` @ `%s`", guard.NonEmpty(decidedBy, "-"), guard.NonEmpty(decidedAt, "-")))
		}
	}
	mdLines = append(mdLines, fmt.Sprintf("**Subject**: %s", apr.Subject))

	kind := normalizeApprovalKind(apr.Kind)
	switch kind {
	case store.ApprovalKindDraftReply:
		mdLines = appendDraftApprovalDetail(mdLines, apr, payload)
	case store.ApprovalKindKBPromote, store.ApprovalKindKBGraduate:
		mdLines = appendKBApprovalDetail(mdLines, payload)
	case store.ApprovalKindTaskDispatch:
		mdLines = appendTaskApprovalDetail(mdLines, payload)
	case store.ApprovalKindToolApproval:
		mdLines = appendToolApprovalDetail(mdLines, payload)
	case store.ApprovalKindDecisionGate:
		mdLines = appendDecisionApprovalDetail(mdLines, payload)
	default:
		if strings.TrimSpace(payload.Prompt) != "" {
			mdLines = append(mdLines, "", "**Payload**:", guard.TruncateRunes(payload.Prompt, 600))
		}
	}
	return mdLines
}

func appendDraftApprovalDetail(mdLines []string, apr store.Approval, payload ApprovalPayload) []string {
	if strings.TrimSpace(payload.OriginalText) != "" {
		mdLines = append(mdLines, "", "**Original Message**:", "> "+guard.TruncateRunes(payload.OriginalText, 400))
	}
	hasTarget := hasExternalReplyTarget(payload)
	if hasTarget {
		if dt := formatDraftDeliveryTarget(apr.Channel, payload); dt != "" {
			mdLines = append(mdLines, fmt.Sprintf("**将发送到**: `%s`", dt))
		}
	} else {
		mdLines = append(mdLines, "**投递目标**: 仅确认结单（无外部会话，不重发消息）")
	}
	if strings.TrimSpace(payload.DraftReply) != "" {
		heading := "**Report Summary**:"
		if hasTarget {
			heading = "**Draft Reply**:"
		}
		mdLines = append(mdLines, "", heading, guard.TruncateRunes(payload.DraftReply, 1000))
	}
	return mdLines
}

func appendKBApprovalDetail(mdLines []string, payload ApprovalPayload) []string {
	metaFields := []struct {
		key   string
		label string
	}{
		{key: store.ApprovalMetaDraftID, label: "Draft ID"},
		{key: store.ApprovalMetaDraftRelPath, label: "Draft Path"},
		{key: store.ApprovalMetaNoteRelPath, label: "Note Path"},
		{key: store.ApprovalMetaTargetRelPath, label: "Target Path"},
		{key: store.ApprovalMetaPackSlug, label: "Pack Slug"},
		{key: store.ApprovalMetaVaultID, label: "Vault"},
	}
	for _, f := range metaFields {
		if payload.Metadata == nil {
			break
		}
		if v := strings.TrimSpace(payload.Metadata[f.key]); v != "" {
			mdLines = append(mdLines, fmt.Sprintf("**%s**: `%s`", f.label, v))
		}
	}
	if strings.TrimSpace(payload.Prompt) != "" {
		mdLines = append(mdLines, "", "**Summary**:", guard.TruncateRunes(payload.Prompt, 800))
	}
	return mdLines
}

func appendTaskApprovalDetail(mdLines []string, payload ApprovalPayload) []string {
	if tid := strings.TrimSpace(payload.TaskID); tid != "" {
		mdLines = append(mdLines, fmt.Sprintf("**Task ID**: `%s`", tid))
	}
	repo := strings.TrimSpace(payload.Repo)
	branch := strings.TrimSpace(payload.Branch)
	if repo != "" || branch != "" {
		line := fmt.Sprintf("**Repo**: `%s`", guard.NonEmpty(repo, "-"))
		if branch != "" {
			line += fmt.Sprintf(" | **Branch**: `%s`", branch)
		}
		mdLines = append(mdLines, line)
	}
	if strings.TrimSpace(payload.Prompt) != "" {
		mdLines = append(mdLines, "", "**Payload**:", guard.TruncateRunes(payload.Prompt, 800))
	}
	return mdLines
}

func appendToolApprovalDetail(mdLines []string, payload ApprovalPayload) []string {
	if payload.Metadata != nil {
		if toolName := strings.TrimSpace(payload.Metadata[store.ApprovalMetaToolName]); toolName != "" {
			mdLines = append(mdLines, fmt.Sprintf("**Tool**: `%s`", toolName))
		}
		if toolArgs := strings.TrimSpace(payload.Metadata[store.ApprovalMetaToolArgsJSON]); toolArgs != "" {
			mdLines = append(mdLines, "", "**Arguments**:", "```json", guard.TruncateRunes(toolArgs, 600), "```")
		}
	}
	if strings.TrimSpace(payload.Prompt) != "" {
		mdLines = append(mdLines, "", "**Payload**:", guard.TruncateRunes(payload.Prompt, 400))
	}
	return mdLines
}

func appendDecisionApprovalDetail(mdLines []string, payload ApprovalPayload) []string {
	if q := strings.TrimSpace(payload.Question); q != "" {
		mdLines = append(mdLines, "", "**Question**:", guard.TruncateRunes(q, 500))
	}
	if len(payload.Options) > 0 {
		mdLines = append(mdLines, fmt.Sprintf("**Options**: %s", strings.Join(payload.Options, " | ")))
	}
	if strings.TrimSpace(payload.OriginalText) != "" {
		mdLines = append(mdLines, "", "**Original Message**:", "> "+guard.TruncateRunes(payload.OriginalText, 400))
	}
	if strings.TrimSpace(payload.DraftReply) != "" {
		mdLines = append(mdLines, "", "**Draft Reply**:", guard.TruncateRunes(payload.DraftReply, 800))
	}
	return mdLines
}

// FormatApprovalDetailText formats a plain-text detail response for `/show <APR-ID>` / `/approval <APR-ID>`.
func FormatApprovalDetailText(replyPrefix string, apr store.Approval) string {
	pfx := strings.TrimSpace(replyPrefix)
	if pfx == "" {
		pfx = guard.DefaultReplyPrefix
	}
	var payload ApprovalPayload
	if strings.TrimSpace(apr.PayloadJSON) != "" {
		_ = json.Unmarshal([]byte(apr.PayloadJSON), &payload)
	}
	lines := make([]string, 0, 12)
	lines = append(lines, fmt.Sprintf("%s Approval Detail", pfx))
	lines = append(lines, FormatApprovalDetailMarkdown(apr, payload)...)
	if strings.EqualFold(strings.TrimSpace(apr.Status), store.ApprovalPending) {
		hint := fmt.Sprintf("Actions: `/approve %s` · `/reject %s`", apr.ID, apr.ID)
		if strings.EqualFold(strings.TrimSpace(apr.Kind), store.ApprovalKindDraftReply) {
			hint += fmt.Sprintf(" · `/reply %s <text>`", apr.ID)
		}
		lines = append(lines, "", hint)
	}
	return strings.Join(lines, "\n")
}
