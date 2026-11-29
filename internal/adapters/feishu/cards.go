package feishu

import (
	"fmt"
	"strings"
)

// ProgressCardOpts configures a generic Feishu Card 2.0 progress / result card.
type ProgressCardOpts struct {
	Title       string
	Agent       string
	StatusLabel string
	Template    string // blue | green | orange | red
	IssueID     string
	IssueURL    string
	Body        string
}

// BuildProgressCard builds an official Feishu Card 2.0 JSON object with zero tenant hardcoding.
func BuildProgressCard(opts ProgressCardOpts) map[string]any {
	template := strings.TrimSpace(opts.Template)
	if template == "" {
		template = "blue"
	}
	status := strings.TrimSpace(opts.StatusLabel)
	if status == "" {
		status = "Running"
	}
	agent := strings.TrimSpace(opts.Agent)
	if agent == "" {
		agent = "assistant"
	}

	metaLine := fmt.Sprintf("**Agent**: `%s` · **Status**: `%s`", agent, status)
	if strings.TrimSpace(opts.IssueID) != "" {
		if strings.TrimSpace(opts.IssueURL) != "" {
			metaLine += fmt.Sprintf(" · **Ref**: [%s](%s)", opts.IssueID, opts.IssueURL)
		} else {
			metaLine += fmt.Sprintf(" · **Ref**: `%s`", opts.IssueID)
		}
	}

	elements := []any{
		map[string]any{"tag": "markdown", "content": metaLine},
	}
	if body := strings.TrimSpace(opts.Body); body != "" {
		elements = append(elements,
			map[string]any{"tag": "hr"},
			map[string]any{"tag": "markdown", "content": body},
		)
	}

	return map[string]any{
		"schema": "2.0",
		"config": map[string]any{"wide_screen_mode": true},
		"header": map[string]any{
			"template": template,
			"title": map[string]any{
				"tag":     "plain_text",
				"content": opts.Title,
			},
		},
		"body": map[string]any{
			"elements": elements,
		},
	}
}
