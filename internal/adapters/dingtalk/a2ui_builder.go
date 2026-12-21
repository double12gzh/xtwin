package dingtalk

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	a2uiProtocolVersion    = "v1.0"
	a2uiPublicCatalogURL   = "https://dingtalk.com/card/a2ui/catalogs/public/catalog.json"
	maxSideBySideWidth     = 17
	numActionSlots         = 4
	tileBGDefaultColor     = "common_fg_z1_color"
	tileBorderDefaultColor = "common_line_light_color"
	tileTextDefaultColor   = "common_level1_base_color"
	tileTextSecondaryColor = "common_level2_base_color"
	tileTextPrimaryColor   = "common_link_color"
	tileTextRedColor       = "common_red1_color"
	tileTextOrangeColor    = "common_orange1_color"
	tileTextGreenColor     = "common_green1_color"
)

// CardButtonSpec describes one interactive tile or footer link rendered inside an A2UI v1.0 card.
type CardButtonSpec struct {
	Label          string         `json:"label"`
	Action         string         `json:"action"`
	Primary        bool           `json:"primary,omitempty"`
	CollectInput   bool           `json:"collect_input,omitempty"`
	Badge          string         `json:"badge,omitempty"`
	BadgeTheme     string         `json:"badge_theme,omitempty"`
	PrefixTag      string         `json:"prefix_tag,omitempty"`
	PrefixTagTheme string         `json:"prefix_tag_theme,omitempty"`
	Footer         bool           `json:"footer,omitempty"`
	Context        map[string]any `json:"context,omitempty"`
}

type a2uiFieldSpec struct {
	Label        string
	InitialValue string
	LongText     bool
}

// DisplayWidth measures terminal/button display width (CJK & full-width runes = 2, ASCII = 1).
func DisplayWidth(s string) int {
	width := 0
	for _, r := range s {
		if isWideRune(r) {
			width += 2
		} else {
			width++
		}
	}
	return width
}

func isWideRune(r rune) bool {
	if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hangul, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) {
		return true
	}
	return (r >= 0x1100 && r <= 0x115F) ||
		(r >= 0x2E80 && r <= 0xA4CF) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0xFE10 && r <= 0xFE6F) ||
		(r >= 0xFF01 && r <= 0xFF60) ||
		(r >= 0xFFE0 && r <= 0xFFE6)
}

// LayoutActionButtons builds A2UI Button/Text/Row component definitions and returns (components, rootChildIDs).
// Adjacent buttons with DisplayWidth(label) <= 17 are placed side-by-side in 2-column Rows; wider labels stack single-column.
func LayoutActionButtons(idPrefix string, specs []CardButtonSpec) (components []map[string]any, rootChildren []string) {
	pfx := sanitizeSurfaceID(nonEmpty(idPrefix, "btn"))
	components = make([]map[string]any, 0, len(specs)*2+len(specs)/2)
	rootChildren = make([]string, 0, len(specs))

	var pendingShortBtnID string
	rowIdx := 0

	flushPending := func() {
		if pendingShortBtnID != "" {
			rootChildren = append(rootChildren, pendingShortBtnID)
			pendingShortBtnID = ""
		}
	}

	for i, spec := range specs {
		label := strings.TrimSpace(spec.Label)
		if label == "" {
			continue
		}
		btnID := fmt.Sprintf("%s-b%d", pfx, i+1)
		lblID := fmt.Sprintf("%s-l%d", pfx, i+1)
		actName := nonEmpty(spec.Action, fmt.Sprintf("act_%d", i+1))

		evObj := map[string]any{
			"name": actName,
		}
		if len(spec.Context) > 0 || spec.CollectInput {
			ctxCopy := make(map[string]any, len(spec.Context)+1)
			for k, v := range spec.Context {
				ctxCopy[k] = v
			}
			if spec.CollectInput {
				ctxCopy["value"] = map[string]any{"path": "/value"}
			}
			evObj["context"] = ctxCopy
		}
		textColor := tileTextDefaultColor
		if spec.Primary {
			textColor = tileTextPrimaryColor
		}
		a11y := map[string]any{
			"label":       label,
			"description": label,
		}
		rowChildren := make([]string, 0, 3)
		extraW := 0
		if pTag := strings.TrimSpace(spec.PrefixTag); pTag != "" {
			tagID := fmt.Sprintf("%s-ptag%d", pfx, i+1)
			components = append(components, map[string]any{
				"id":        tagID,
				"component": "Tag",
				"text":      pTag,
				"theme":     nonEmpty(spec.PrefixTagTheme, "gray"),
			})
			rowChildren = append(rowChildren, tagID)
			extraW += DisplayWidth(pTag) + 3
		}
		w := DisplayWidth(label) + extraW
		maxLines := 1
		if w > 42 {
			maxLines = 2
		}
		lblComp := map[string]any{
			"id":            lblID,
			"component":     "Text",
			"text":          label,
			"variant":       "caption",
			"bold":          spec.Primary,
			"maxLine":       maxLines,
			"colorToken":    textColor,
			"accessibility": a11y,
		}
		components = append(components, lblComp)
		rowChildren = append(rowChildren, lblID)
		if bTag := strings.TrimSpace(spec.Badge); bTag != "" {
			badgeID := fmt.Sprintf("%s-badge%d", pfx, i+1)
			components = append(components, map[string]any{
				"id":        badgeID,
				"component": "Tag",
				"text":      bTag,
				"theme":     nonEmpty(spec.BadgeTheme, "blue"),
			})
			rowChildren = append(rowChildren, badgeID)
			extraW += DisplayWidth(bTag) + 3
		}
		btnComp := map[string]any{
			"id":                   btnID,
			"component":            "Row",
			"children":             rowChildren,
			"align":                "center",
			"gap":                  6,
			"padding":              8,
			"cornerRadius":         6,
			"backgroundColorToken": tileBGDefaultColor,
			"borderColorToken":     tileBorderDefaultColor,
			"borderWidth":          0.5,
			"accessibility":        a11y,
			"action": map[string]any{
				"event": evObj,
			},
		}
		components = append(components, btnComp)

		if DisplayWidth(label)+extraW <= maxSideBySideWidth && !spec.CollectInput {
			if pendingShortBtnID == "" {
				pendingShortBtnID = btnID
			} else {
				rowIdx++
				rowID := fmt.Sprintf("%s-row%d", pfx, rowIdx)
				components = append(components, map[string]any{
					"id":           rowID,
					"component":    "ColumnLayout",
					"columns":      2,
					"columnWidths": []int{1, 1},
					"responsive":   false,
					"gap":          8,
					"children":     []string{pendingShortBtnID, btnID},
				})
				rootChildren = append(rootChildren, rowID)
				pendingShortBtnID = ""
			}
		} else {
			flushPending()
			rootChildren = append(rootChildren, btnID)
		}
	}
	flushPending()
	return components, rootChildren
}

// EncodeA2UIMessages serializes an ordered slice of A2UI v1.0 message maps into the
// JSON string array format required by `dws chat message send-a2ui-card --content`.
func EncodeA2UIMessages(msgs []map[string]any) (string, error) {
	encoded := make([]string, 0, len(msgs))
	for _, msg := range msgs {
		b, err := json.Marshal(msg)
		if err != nil {
			return "", errcode.ErrInternal.Wrap(err)
		}
		encoded = append(encoded, string(b))
	}
	outer, err := json.Marshal(encoded)
	if err != nil {
		return "", errcode.ErrInternal.Wrap(err)
	}
	return string(outer), nil
}

// normalizeDingTalkMarkdown preserves intended single-newline breaks in DingTalk's
// Markdown renderer, which otherwise collapses consecutive plain lines into one paragraph.
func normalizeDingTalkMarkdown(raw string) string {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	if len(lines) <= 1 {
		return normalized
	}
	inFence := false
	out := make([]string, len(lines))
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			out[i] = line
			continue
		}
		if inFence || trimmed == "" || i == len(lines)-1 {
			out[i] = line
			continue
		}
		nextTrimmed := strings.TrimSpace(lines[i+1])
		if nextTrimmed == "" ||
			strings.HasPrefix(trimmed, "#") ||
			strings.HasPrefix(trimmed, "- ") ||
			strings.HasPrefix(trimmed, "* ") ||
			strings.HasPrefix(trimmed, "> ") ||
			strings.HasPrefix(trimmed, "|") ||
			strings.HasPrefix(nextTrimmed, "```") ||
			strings.HasPrefix(nextTrimmed, "#") ||
			strings.HasPrefix(nextTrimmed, "- ") ||
			strings.HasPrefix(nextTrimmed, "* ") ||
			strings.HasPrefix(nextTrimmed, "> ") ||
			strings.HasPrefix(nextTrimmed, "|") {
			out[i] = line
			continue
		}
		if strings.HasSuffix(line, "  ") {
			out[i] = line
		} else {
			out[i] = line + "  "
		}
	}
	return strings.Join(out, "\n")
}

func stripInlineMarkdownForCaption(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		cleaned := strings.ReplaceAll(line, "**", "")
		cleaned = strings.ReplaceAll(cleaned, "`", "")
		trimmed := strings.TrimSpace(cleaned)
		if strings.HasPrefix(trimmed, "- ") {
			cleaned = "• " + strings.TrimSpace(strings.TrimPrefix(trimmed, "- "))
		}
		if strings.HasPrefix(trimmed, "_") && strings.HasSuffix(trimmed, "_") && len(trimmed) > 2 {
			cleaned = strings.Trim(trimmed, "_")
		}
		out = append(out, cleaned)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func buildCaptionBodyComponent(rawText string) map[string]any {
	txt := stripInlineMarkdownForCaption(nonEmpty(rawText, "-"))
	isError := strings.HasPrefix(txt, "⚠️")
	isProgress := strings.HasPrefix(txt, "⏳")
	isSuccess := strings.HasPrefix(txt, "✅")
	isInfo := strings.HasPrefix(txt, "ℹ️")
	prominent := isError || isProgress || isSuccess || isInfo
	bodyColor := tileTextSecondaryColor
	switch {
	case isError:
		bodyColor = tileTextRedColor
	case isProgress || isInfo:
		bodyColor = tileTextOrangeColor
	case isSuccess:
		bodyColor = tileTextGreenColor
	}
	variant := "caption"
	if prominent {
		variant = "body"
	}
	return map[string]any{
		"id":         "body",
		"component":  "Text",
		"text":       txt,
		"maxLine":    60,
		"variant":    variant,
		"bold":       prominent,
		"colorToken": bodyColor,
	}
}

func buildFooterComponents(specs []CardButtonSpec) (components []map[string]any, childIDs []string) {
	components = make([]map[string]any, 0, len(specs)*2)
	childIDs = make([]string, 0, len(specs))
	for i, spec := range specs {
		label := strings.TrimSpace(spec.Label)
		if label == "" {
			continue
		}
		btnID := fmt.Sprintf("ft-b%d", i+1)
		lblID := fmt.Sprintf("ft-l%d", i+1)
		actName := nonEmpty(spec.Action, fmt.Sprintf("ft_%d", i+1))
		evObj := map[string]any{"name": actName}
		if len(spec.Context) > 0 {
			ctxCopy := make(map[string]any, len(spec.Context))
			for k, v := range spec.Context {
				ctxCopy[k] = v
			}
			evObj["context"] = ctxCopy
		}
		a11y := map[string]any{"label": label, "description": label}
		components = append(components,
			map[string]any{
				"id":            lblID,
				"component":     "Text",
				"text":          label,
				"variant":       "caption",
				"bold":          false,
				"colorToken":    tileTextPrimaryColor,
				"maxLine":       1,
				"accessibility": a11y,
			},
			map[string]any{
				"id":            btnID,
				"component":     "Row",
				"align":         "center",
				"padding":       4,
				"children":      []string{lblID},
				"accessibility": a11y,
				"action":        map[string]any{"event": evObj},
			},
		)
		childIDs = append(childIDs, btnID)
	}
	return components, childIDs
}

func buildA2UICardComponentsWithField(title, markdownBody string, buttons []CardButtonSpec, field *a2uiFieldSpec, captionBody bool) []map[string]any {
	children := make([]string, 0, 4+numActionSlots)
	children = append(children, "title", "body")

	var bodyComp map[string]any
	if captionBody {
		bodyComp = buildCaptionBodyComponent(markdownBody)
	} else {
		bodyComp = map[string]any{
			"id":        "body",
			"component": "Markdown",
			"content":   normalizeDingTalkMarkdown(nonEmpty(markdownBody, "-")),
		}
	}

	comps := []map[string]any{
		{
			"id":         "title",
			"component":  "Text",
			"text":       nonEmpty(title, "XTwin"),
			"bold":       true,
			"colorToken": tileTextDefaultColor,
		},
		bodyComp,
	}

	if field != nil {
		variant := "shortText"
		if field.LongText {
			variant = "longText"
		}
		children = append(children, "input")
		comps = append(comps, map[string]any{
			"id":        "input",
			"component": "TextField",
			"label":     nonEmpty(field.Label, "Edit Reply"),
			"value":     map[string]any{"path": "/value"},
			"variant":   variant,
		})
	}

	var mainBtns, footerBtns []CardButtonSpec
	for _, b := range buttons {
		if b.Footer {
			footerBtns = append(footerBtns, b)
		} else {
			mainBtns = append(mainBtns, b)
		}
	}

	var btnChildren []string
	if len(mainBtns) > 0 {
		var btnComps []map[string]any
		btnComps, btnChildren = LayoutActionButtons("act", mainBtns)
		comps = append(comps, btnComps...)
	}

	for i := 0; i < numActionSlots; i++ {
		slotID := fmt.Sprintf("act-slot-%d", i+1)
		children = append(children, slotID)
		slotChildren := []string{}
		if i < len(btnChildren) {
			if i == numActionSlots-1 && len(btnChildren) > numActionSlots {
				slotChildren = append(slotChildren, btnChildren[i:]...)
			} else {
				slotChildren = []string{btnChildren[i]}
			}
		}
		slotComp := map[string]any{
			"id":        slotID,
			"component": "Column",
			"children":  slotChildren,
		}
		if len(slotChildren) > 1 {
			slotComp["gap"] = 8
		}
		comps = append(comps, slotComp)
	}

	footerChildren := []string{}
	if len(footerBtns) > 0 {
		var ftComps []map[string]any
		ftComps, footerChildren = buildFooterComponents(footerBtns)
		comps = append(comps, ftComps...)
	}
	children = append(children, "footer")
	comps = append(comps, map[string]any{
		"id":        "footer",
		"component": "Row",
		"align":     "center",
		"gap":       16,
		"children":  footerChildren,
	})

	root := map[string]any{
		"id":        "root",
		"component": "Column",
		"gap":       8,
		"children":  children,
	}
	return append([]map[string]any{root}, comps...)
}

// BuildNewA2UICardMessages constructs a complete 3-message A2UI v1.0 card initialization array.
func BuildNewA2UICardMessages(surfaceID, title, markdownBody string, buttons []CardButtonSpec) []map[string]any {
	return buildNewA2UICardMessagesWithField(surfaceID, title, markdownBody, buttons, nil, false)
}

func buildNewA2UICardMessagesWithField(surfaceID, title, markdownBody string, buttons []CardButtonSpec, field *a2uiFieldSpec, captionBody bool) []map[string]any {
	sid := sanitizeSurfaceID(nonEmpty(surfaceID, "xtwin-card"))
	allComps := buildA2UICardComponentsWithField(title, markdownBody, buttons, field, captionBody)
	model := map[string]any{}
	if field != nil {
		model["value"] = field.InitialValue
	}

	return []map[string]any{
		{
			"version": a2uiProtocolVersion,
			"createSurface": map[string]any{
				"surfaceId": sid,
				"catalogId": a2uiPublicCatalogURL,
			},
		},
		{
			"version": a2uiProtocolVersion,
			"updateDataModel": map[string]any{
				"surfaceId": sid,
				"path":      "/",
				"value":     model,
			},
		},
		{
			"version": a2uiProtocolVersion,
			"updateComponents": map[string]any{
				"surfaceId":  sid,
				"components": allComps,
			},
		},
	}
}

// BuildDeltaA2UICardMessages constructs an in-place A2UI v1.0 delta update (`updateComponents` only, no `createSurface`).
func BuildDeltaA2UICardMessages(surfaceID, title, markdownBody string, buttons []CardButtonSpec) []map[string]any {
	return buildDeltaA2UICardMessagesWithField(surfaceID, title, markdownBody, buttons, nil, false)
}

func buildDeltaA2UICardMessagesWithField(surfaceID, title, markdownBody string, buttons []CardButtonSpec, field *a2uiFieldSpec, captionBody bool) []map[string]any {
	sid := sanitizeSurfaceID(nonEmpty(surfaceID, "xtwin-card"))
	allComps := buildA2UICardComponentsWithField(title, markdownBody, buttons, field, captionBody)
	msgs := make([]map[string]any, 0, 2)
	if field != nil {
		msgs = append(msgs, map[string]any{
			"version": a2uiProtocolVersion,
			"updateDataModel": map[string]any{
				"surfaceId": sid,
				"path":      "/",
				"value":     map[string]any{"value": field.InitialValue},
			},
		})
	}
	msgs = append(msgs, map[string]any{
		"version": a2uiProtocolVersion,
		"updateComponents": map[string]any{
			"surfaceId":  sid,
			"components": allComps,
		},
	})
	return msgs
}

func buildInitialAckDeltaMessages(surfaceID, title string) []map[string]any {
	sid := sanitizeSurfaceID(nonEmpty(surfaceID, "xtwin-card"))
	return []map[string]any{
		{
			"version": a2uiProtocolVersion,
			"updateComponents": map[string]any{
				"surfaceId": sid,
				"components": []map[string]any{
					{
						"id":         "title",
						"component":  "Text",
						"text":       nonEmpty(title, "XTwin"),
						"bold":       true,
						"colorToken": tileTextDefaultColor,
					},
				},
			},
		},
	}
}

// BuildSendA2UICardArgs builds `dws chat message send-a2ui-card` arguments for either a group conversation or direct openDingTalkId.
func BuildSendA2UICardArgs(cfg config.DingTalkChannelConfig, threadID, contentJSON string) ([]string, error) {
	target := strings.TrimSpace(threadID)
	if target == "" {
		target = strings.TrimSpace(cfg.DefaultChatID)
	}
	if target == "" {
		return nil, errcode.ErrParamMissing.WithMsg("dingtalk send-a2ui-card requires threadID or channels.dingtalk.default_chat_id")
	}

	args := []string{"chat", "message", "send-a2ui-card"}
	if dmID, isDM := resolveOpenDingTalkDMTarget(target); isDM {
		if dmID == "" {
			return nil, errcode.ErrParamMissing.WithMsg("empty dm: openDingTalkId target for send-a2ui-card")
		}
		if strings.HasPrefix(dmID, "cid") {
			return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid dm: target %q uses a group conversation ID instead of openDingTalkId", dmID))
		}
		args = append(args, "--open-dingtalk-id", dmID)
	} else {
		args = append(args, "--conversation-id", target)
	}
	args = append(args, "--content", contentJSON, "-y", "-f", "json")
	args = appendProfileFlag(args, cfg.Profile)
	return args, nil
}

// BuildUpdateA2UICardArgs builds `dws chat message update-a2ui-card` arguments.
func BuildUpdateA2UICardArgs(cfg config.DingTalkChannelConfig, bizID, contentJSON, flowStatus string) ([]string, error) {
	id := strings.TrimSpace(bizID)
	if id == "" {
		return nil, errcode.ErrParamMissing.WithMsg("dingtalk update-a2ui-card requires biz_id")
	}
	status := strings.ToUpper(strings.TrimSpace(flowStatus))
	if status == "" {
		status = flowStatusFinish
	}
	args := []string{
		"chat", "message", "update-a2ui-card",
		"--biz-id", id,
		"--content", contentJSON,
		"--flow-status", status,
		"-y", "-f", "json",
	}
	args = appendProfileFlag(args, cfg.Profile)
	return args, nil
}

func resolveOpenDingTalkDMTarget(target string) (string, bool) {
	t := strings.TrimSpace(target)
	if strings.HasPrefix(t, "dm:") {
		return strings.TrimSpace(strings.TrimPrefix(t, "dm:")), true
	}
	if !strings.HasPrefix(t, "cid") && (strings.HasPrefix(t, "Dd") || strings.HasPrefix(t, "odt_") || strings.HasPrefix(t, "$:")) {
		return t, true
	}
	return "", false
}

func buildApprovalCaptionBody(card sdk.ApprovalCard) string {
	view := sdk.BuildApprovalCardView(card)
	metaLine := fmt.Sprintf("%s: %s", view.IDLabel, view.IDValue)
	if view.AgentName != "" {
		metaLine += " · 智能体: " + view.AgentName
	}
	lines := []string{
		metaLine,
		"主题: " + view.Subject,
	}
	if view.SourceURL != "" {
		lines = append(lines, "来源: "+view.SourceURL)
	}
	if view.IsDraftReply {
		if view.HasReplyTarget && view.DeliveryTarget != "" {
			lines = append(lines, "将发送到: "+view.DeliveryTarget)
		} else if !view.HasReplyTarget {
			lines = append(lines, "投递目标: 仅确认结单（无外部会话，不重发消息）")
		}
	}
	if view.OriginalText != "" {
		lines = append(lines, "", "原消息: "+view.OriginalText)
	}
	if view.Question != "" {
		lines = append(lines, "", "问题: "+view.Question)
	}
	if view.Summary != "" {
		if view.IsDraftReply {
			label := "建议回复:"
			if !view.HasReplyTarget {
				label = "报告摘要:"
			}
			lines = append(lines, "", label, view.Summary)
		} else {
			lines = append(lines, "", view.Summary)
		}
	}
	if view.ConfirmURL != "" {
		lines = append(lines, "", fmt.Sprintf("[Open Confirm / Edit Page](%s)", view.ConfirmURL))
	}
	return strings.Join(lines, "\n")
}

func buildApprovalButtons(card sdk.ApprovalCard) []CardButtonSpec {
	if card.Metadata != nil {
		if rawMenu := strings.TrimSpace(card.Metadata[sdk.MetaKeyMenuButtonsJSON]); rawMenu != "" {
			var custom []CardButtonSpec
			if json.Unmarshal([]byte(rawMenu), &custom) == nil && len(custom) > 0 {
				return custom
			}
		}
	}
	if strings.EqualFold(strings.TrimSpace(card.Kind), "menu") {
		return nil
	}
	view := sdk.BuildApprovalCardView(card)
	out := make([]CardButtonSpec, 0, len(view.Actions))
	for _, act := range view.Actions {
		ctx := map[string]any{
			sdk.MetaKeyApprovalID: card.ApprovalID,
			"action":              act.ID,
		}
		for k, v := range act.Metadata {
			ctx[k] = v
		}
		out = append(out, CardButtonSpec{
			Label:        act.Label,
			Action:       act.ID,
			Primary:      act.Style == sdk.ApprovalCardStylePrimary,
			CollectInput: act.ID == sdk.ApprovalActionSendDraftReply && strings.EqualFold(strings.TrimSpace(card.Kind), sdk.ApprovalKindDraftReply) && strings.TrimSpace(card.Summary) != "",
			Context:      ctx,
		})
	}
	return out
}

func sanitizeSurfaceID(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "surface"
	}
	return out
}
